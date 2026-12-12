"""Bounded reads, exact edits, and FFF-backed search over workspace files.

Production searches use the daemon-owned FFF worker shared by host sessions.
"""

import asyncio
import base64
import bisect
import codecs
import collections
import fnmatch
import hashlib
import os
import re
import stat
import sys
from collections.abc import Awaitable, Callable, Generator, Iterable, Sequence
from dataclasses import dataclass, field
from io import BufferedReader
from pathlib import Path
from types import ModuleType
from typing import Any, NoReturn, override
lazy import difflib  # only a failed edit or missing path asks
lazy import tempfile

import albedo_hook as hook
import albedo_trace
from albedo_api import Host, HostError, PythonApi, Text, scoped_host
from albedo_file_values import Rows, refuse_listing
from albedo_plugins import run as jobs


def _record_edit(path: Path) -> None:
    # Disabled and remote kernels do not configure local checks; each plugin
    # imports its tracker, so a loaded plugin's module is in sys.modules.
    for plugin, tracker in (
        ("albedo_plugins.formatter", "albedo_formatter"),
        ("albedo_plugins.linter", "albedo_linter"),
        ("albedo_plugins.lsp", "albedo_plugins.lsp"),
    ):
        module = sys.modules.get(tracker) if plugin in sys.modules else None
        if module is not None:
            module.record(path)


@dataclass
class _State:
    host: Host | None = None


_STATE = _State()

READ_LIMIT = 16_000
READ_CHUNK_BYTES = 64 * 1024
CAT_LIMIT = 4 * 1024 * 1024
LINE_SEPARATORS = "\n\r\v\f\x1c\x1d\x1e\x85\u2028\u2029"
LINE_BOUNDARIES = re.compile(rf"\r\n|[{re.escape(LINE_SEPARATORS)}]")
# The view plugin's own supervised searches (`_run`).
SEARCH_TIMEOUT = 30
LINE_WIDTH = 160
CANDIDATES = 4
LISTED = 10
CONTEXT = 2
PREVIEW_LINES = 2


@dataclass(frozen=True)
class Match:
    """One matching line, or with `context=` a surrounding line that prints
    grep-style as `path-line- text`."""

    path: str
    line: int
    text: str
    context: bool = False

    @override
    def __str__(self) -> str:
        mark = "-" if self.context else ":"
        return f"{self.path}{mark}{self.line}{mark} {self.text}"

    def to_dict(self) -> dict[str, str | int | bool]:
        fields: dict[str, str | int | bool] = {
            "path": self.path,
            "line": self.line,
            "text": self.text,
        }
        if self.context:
            fields["context"] = True
        return fields


class Search[Result]:
    """Work that runs a supervised job, so its result exists only once awaited:
    `Search[Rows]` awaits to Rows. Using it without `await` explains that
    instead of printing a coroutine."""

    def __init__(
        self, call: str, run: Callable[[], Awaitable[Result]], result: str = "rows"
    ) -> None:
        self._call = call
        self._run = run
        self._result = result

    def __await__(self) -> Generator[object, None, Result]:
        return self._run().__await__()

    def __getitem__(self: Search[Rows], index: int | slice) -> Search[object]:
        """`await files.find(...)[:10]` slices before it awaits; apply the
        slice to the rows instead of failing on precedence."""

        async def run() -> object:
            rows = await self._run()
            picked = rows[index]
            if isinstance(rows, Rows) and isinstance(index, slice):
                return Rows(picked, truncated=rows.truncated, note=rows.note)
            return picked

        return Search(self._call, run, self._result)

    def _unawaited(self) -> TypeError:
        return TypeError(
            f"{self._call}(...) runs in the background; "
            f"use `await {self._call}(...)` to get its {self._result}"
        )

    @override
    def __repr__(self) -> str:
        return (
            f"<{self._call}(...) has not run: "
            f"use `await {self._call}(...)` for its {self._result}>"
        )

    __str__ = __repr__

    def __iter__(self) -> NoReturn:
        raise self._unawaited()

    def __len__(self) -> int:
        raise self._unawaited()


class _FFF:
    """Daemon-owned RPC worker; no per-kernel transport or search fallback."""

    def __init__(self, host: Host | None = None) -> None:
        self.host = host
        self.target = os.environ.get("ALBEDO_REMOTE_TARGET")
        # Which shared worker answered last, for the backend tests.
        self.worker_pid: object = None

    async def close(self) -> None:
        # Session cleanup must not stop another session's host worker.
        pass

    # The worker's JSON reply, read field by field by the searches.
    async def request(self, payload: dict[str, object]) -> dict[str, Any]:  # noqa: AL021
        if self.host is None:
            raise RuntimeError(
                "FFF daemon RPC unavailable: files plugin is not initialized"
            )
        if self.target:
            payload = {**payload, "_fff_target": self.target}
        result = await self.host("files.fff", payload)
        if not isinstance(result, dict):
            raise TypeError(
                f"expected dict from files.fff, got {type(result).__name__}"
            )
        self.worker_pid = result.pop("workerPid", None)
        return result


_fff = _FFF()

GLOB_ERROR = (
    "FFF compatibility glob supports *, ?, [], **; braces and escapes are unsupported"
)


def _class_regex(part: str, start: int) -> tuple[int, str]:
    """Translate one [...] class; a leading ']' is a member, as in a shell."""
    j = start + 1
    negate = part[j : j + 1] in ("!", "^")
    if negate:
        j += 1
    members = []
    if part[j : j + 1] == "]":
        members.append(r"\]")
        j += 1
    while j < len(part) and part[j] != "]":
        char = part[j]
        if char in "{}\\":
            raise ValueError(GLOB_ERROR)
        # '-' stays a range operator only between two members.
        is_range = char == "-" and members and part[j + 1 : j + 2] not in ("", "]")
        members.append(char if is_range else re.escape(char))
        j += 1
    if j >= len(part):
        raise ValueError("unclosed glob character class")
    # A negated class still cannot cross a directory separator.
    regex = "[" + ("^/" if negate else "") + "".join(members) + "]"
    try:
        re.compile(regex)
    except re.error:
        raise ValueError(f"invalid glob character class in {part}") from None
    return j, regex


_QUERY_SEPARATORS = set(" \t\v\f/\"'")
# Escaped characters FFF's query parser strips the backslash from or splits on.
_QUERY_ESCAPED = _QUERY_SEPARATORS | set("*!")


def _query_hex(char: str) -> str:
    return f"\\x{{{ord(char):x}}}"


def _fff_query(pattern: str) -> str:
    r"""Rewrite a pattern so FFF's query parser cannot reinterpret it.

    FFF splits terms on whitespace and strips a token-initial backslash
    before `*`, `/` or `!`, so separators and those escaped characters are
    passed in hex form, which means the same to the regex engine. Every other
    escape, such as `\\d` or the word boundary `\\<`, is kept verbatim.
    """
    query = []
    index = 0
    while index < len(pattern):
        char = pattern[index]
        if char == "\\" and index + 1 < len(pattern):
            escaped = pattern[index + 1]
            if escaped in _QUERY_ESCAPED or escaped.isspace():
                query.append(_query_hex(escaped))
            else:
                query.append(char + escaped)
            index += 2
            continue
        query.append(_query_hex(char) if char in _QUERY_SEPARATORS else char)
        index += 1
    return "".join(query)


def _path_regex(pattern: str) -> str:
    """Segment-aware root-relative globs; ** crosses directory boundaries."""
    rooted = "/" in pattern
    pattern = pattern.removeprefix("./")
    pattern = pattern.removeprefix("/")
    prefix = "" if rooted else "(?:.*/)?"
    parts = pattern.split("/")
    body = ""
    for i, part in enumerate(parts):
        if part == "**":
            body += "(?:[^/]+/)*" if i < len(parts) - 1 else ".*"
        else:
            body += _segment_regex(part)
            if i < len(parts) - 1:
                body += "/"
    return "^" + prefix + body + "$"


def _segment_regex(part: str) -> str:
    """One path segment of a glob, without `**`, as JavaScript regex source."""
    body = ""
    j = 0
    while j < len(part):
        char = part[j]
        if char == "*":
            body += "[^/]*"
        elif char == "?":
            # One character, not one UTF-16 unit: a JavaScript
            # regex without the u flag splits non-BMP characters.
            body += "(?:[\\ud800-\\udbff][\\udc00-\\udfff]|[^/\\ud800-\\udfff])"
        elif char == "[":
            j, translated = _class_regex(part, j)
            body += translated
        elif char in "{}\\":
            raise ValueError(GLOB_ERROR)
        else:
            body += re.escape(char)
        j += 1
    return body


def _fff_scope(
    target: Path, glob: str | Sequence[str] | None, *, hidden: bool, limit: int
) -> dict[str, object]:
    if hidden:
        raise ValueError(
            "hidden=True is unsupported by FFF 0.11: its index excludes hidden files"
        )
    if not 1 <= limit <= 10000:
        raise ValueError("1 <= max_results <= 10000")
    globs = _globs(glob)
    native_glob = None
    if len(globs) == 1 and re.fullmatch(r"[A-Za-z0-9_./ -]+", globs[0]):
        exact = globs[0].removeprefix("./").removeprefix("/")
        native_glob = exact if "/" in globs[0] else "**/" + exact
    file_glob = (
        target.name
        if target.is_file() and re.fullmatch(r"[A-Za-z0-9_. -]+", target.name)
        else None
    )
    return {
        "root": str((target.parent if target.is_file() else target).resolve()),
        "file": target.name if target.is_file() else None,
        "hidden": hidden,
        "limit": limit,
        "nativeGlob": native_glob,
        "fileGlob": file_glob,
        "filters": [
            {
                "regex": _path_regex(g.removeprefix("!")),
                "include": not g.startswith("!"),
            }
            for g in globs
        ],
    }


async def _run(command: str | list[str]) -> tuple[int | None, str, bool]:
    """One supervised search job, awaited to completion, with its bounded output.
    The plugin's own work, so neither traced as the cell's command nor refused."""
    argv = ["/bin/sh", "-c", command] if isinstance(command, str) else command
    job = jobs.start(argv, SEARCH_TIMEOUT, traced=False)
    try:
        await job
        limit = min(jobs.preview_limit, job.capture.retained)
        return (
            job.exit_code,
            str(job.read(offset=0, limit=limit)),
            job.capture.seen > limit,
        )
    except asyncio.CancelledError:
        await job.stop()
        raise
    finally:
        if job.exit_code is not None or job.timed_out or job.termination is not None:
            jobs.forget(job)


def _readable(path: str | os.PathLike[str]) -> Path:
    """The file at `path`, or the error saying why `read` and `cat` refuse it."""
    target = Path(path).expanduser()
    _refuse_secrets([target])
    if not target.is_file():
        if target.is_dir():
            raise IsADirectoryError(
                f"{path} is a directory; files.ls({os.fspath(path)!r}) lists it"
            )
        raise FileNotFoundError(_missing(target, path))
    return target


def _numbered(number: int, lines: Sequence[str]) -> str:
    text = lines[number - 1] if 0 < number <= len(lines) else ""
    return f"{number:>6} | {text[:LINE_WIDTH]}"


class _ReadWindow:
    """Track selected lines, the current line, and the first rejected row."""

    def __init__(self, start_line: int, last_line: int | None, max_chars: int) -> None:
        self.start_line = start_line
        self.last_line = last_line
        self.max_chars = max_chars
        self.lines: list[str] = []
        self.used_chars = 0
        self.stopped_line: int | None = None
        self.stopped_row_chars = 0
        self.number = 1
        self.line_chars = 0
        self.fragments: list[str] = []

    def wants_line(self) -> bool:
        return (
            self.stopped_line is None
            and self.number >= self.start_line
            and (self.last_line is None or self.number <= self.last_line)
        )

    def extend(self, text: str, start: int, end: int) -> None:
        self.line_chars += end - start
        if self.wants_line():
            row_chars = max(6, len(str(self.number))) + 3 + self.line_chars
            if self.used_chars + row_chars + 1 <= self.max_chars:
                if start < end:
                    self.fragments.append(text[start:end])
            else:
                # Keep counting a giant line, but release its retained prefix.
                self.fragments.clear()

    def finish_line(self) -> None:
        if self.wants_line():
            row_chars = max(6, len(str(self.number))) + 3 + self.line_chars
            if self.used_chars + row_chars + 1 > self.max_chars:
                self.stopped_line = self.number
                self.stopped_row_chars = row_chars
            else:
                self.lines.append("".join(self.fragments))
                self.used_chars += row_chars + 1
        self.number += 1
        self.line_chars = 0
        self.fragments.clear()


def _count_line_separators(text: str) -> int:
    if not any(separator in text for separator in LINE_SEPARATORS):
        return 0
    return sum(text.count(separator) for separator in LINE_SEPARATORS) - text.count(
        "\r\n"
    )


def _scan_chunk(text: str, window: _ReadWindow, end_line: int | None) -> int | None:
    separator_count = _count_line_separators(text)
    window_complete = window.stopped_line is not None or (
        window.last_line is not None and window.number > window.last_line
    )
    if not separator_count:
        window.extend(text, 0, len(text))
        return None
    if window_complete or window.number + separator_count < window.start_line:
        window.number += separator_count
        if end_line is not None and window.number > end_line:
            return end_line
        # Skipped lines need only an unfinished-line flag for EOF.
        # A requested line begins after a separator resets this state.
        window.line_chars = int(text[-1] not in LINE_SEPARATORS)
        return None
    position = 0
    for boundary in LINE_BOUNDARIES.finditer(text):
        window.extend(text, position, boundary.start())
        window.finish_line()
        if end_line is not None and window.number > end_line:
            return end_line
        position = boundary.end()
    window.extend(text, position, len(text))
    return None


def _validate_read_args(
    start_line: int,
    end_line: int | None,
    limit: int | None,
    max_chars: int,
) -> None:
    invalid_range = start_line < 1 or (end_line is not None and end_line < start_line)
    invalid_limit = (limit is not None and limit < 1) or not 0 < max_chars <= 200_000
    if invalid_range or invalid_limit:
        raise ValueError(
            "start_line >= 1, end_line >= start_line, limit >= 1 line, "
            "0 < max_chars <= 200000"
        )


def _scan_ascii_lines(text: str, window: _ReadWindow) -> int:
    lines = text.splitlines()
    total = len(lines)
    last = total if window.last_line is None else min(total, window.last_line)
    window.lines = lines[window.start_line - 1 : last]
    return total


def _scan_stream(
    source: BufferedReader,
    window: _ReadWindow,
    end_line: int | None,
    *,
    first_chunk: bytes,
    first_text: str,
    at_eof: bool,
) -> int:
    decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
    text = first_text if at_eof else decoder.decode(first_chunk)
    skip_lf = False
    while True:
        if skip_lf and text.startswith("\n"):
            text = text[1:]
        reached = _scan_chunk(text, window, end_line)
        if reached is not None:
            return reached
        skip_lf = text.endswith("\r")
        if at_eof:
            if window.line_chars:
                window.finish_line()
            return window.number - 1
        chunk = source.read(READ_CHUNK_BYTES)
        at_eof = not chunk
        text = decoder.decode(chunk, final=at_eof)


HELD_CHARS = 1024 * 1024


_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")


def _ascii_folded(text: str) -> str:
    return text.translate(_ASCII_LOWER)


def _python_boundaries(pattern: str) -> str:
    r"""FFF's start and end of word escapes, `\<` and `\>`, as Python lookarounds."""
    out = []
    index = 0
    while index < len(pattern):
        pair = pattern[index : index + 2]
        if pair == "\\<":
            out.append(r"\b(?=\w)")
        elif pair == "\\>":
            out.append(r"\b(?<=\w)")
        elif pair.startswith("\\"):
            out.append(pair)
        else:
            out.append(pattern[index])
            index += 1
            continue
        index += 2
    return "".join(out)


def _part_test(
    pattern: str, *, literal: bool, case_sensitive: bool | None
) -> Callable[[str], bool] | None:
    """Which read lines of a widened FFF line hold the match.

    A literal folds ASCII case alone, as FFF's unicode(false) engine does.
    Python approximates FFF's regex engine; a pattern it cannot compile names
    the first read line of each widened FFF line instead."""
    if literal:
        if case_sensitive is False:
            needle = _ascii_folded(pattern)
            return lambda text: needle in _ascii_folded(text)
        return lambda text: pattern in text
    flags = re.ASCII | (re.IGNORECASE if case_sensitive is False else 0)
    try:
        compiled = re.compile(_python_boundaries(pattern), flags)
    except re.error, OverflowError:
        return None
    return lambda text: compiled.search(text) is not None


@dataclass
class _Provisional:
    """The first read line of a widened hit, its context, and the lines after
    it, kept until the FFF line ends without a read line `holds` accepts."""

    number: int
    text: str
    preceding: list[tuple[int, str]]
    following: list[tuple[int, str]] = field(default_factory=list)


class _HitScan:
    """One pass of `_hits_in_read_numbering` over a file; see its docstring."""

    def __init__(
        self,
        name: str,
        hits: set[int],
        context: int,
        holds: Callable[[str], bool] | None,
        room: int,
    ) -> None:
        self.name, self.hits, self.context, self.holds, self.room = (
            name,
            hits,
            context,
            holds,
            room,
        )
        self.order = sorted(hits)
        self.rows: dict[int, Match] = {}
        self.width = LINE_WIDTH * 4
        self.before: collections.deque[tuple[int, str]] = collections.deque(
            maxlen=context
        )
        self.fff = 1
        self.read = 1
        self.first = True
        self.picked_here = False
        self.after = 0
        self.count = 0
        self.dropped = False
        self.provisional: _Provisional | None = None
        self.fragment: list[str] = []
        self.held = 0

    def context_row(self, number: int, text: str) -> None:
        row = Match(self.name, number, text[: self.width], context=True)
        self.rows.setdefault(number, row)

    def report(
        self,
        number: int,
        text: str,
        preceding: Iterable[tuple[int, str]],
        following: Sequence[tuple[int, str]] = (),
    ) -> bool:
        if self.count >= self.room:
            self.dropped = True
            return False
        for row in preceding:
            self.context_row(*row)
        self.rows[number] = Match(self.name, number, text[: self.width])
        for row in following:
            self.context_row(*row)
        self.count += 1
        self.after = max(self.after, self.context - len(following))
        return True

    def settle(self) -> None:
        held = self.provisional
        if held is not None and not self.picked_here:
            self.report(held.number, held.text, held.preceding, held.following)
        self.provisional = None

    def line(self, text: str, *, ends_fff: bool) -> None:
        number, in_hit = self.read, self.fff in self.hits
        picked = False
        if in_hit and (
            (self.first and ends_fff) or (self.holds is not None and self.holds(text))
        ):
            picked = self.report(number, text, self.before)
            self.picked_here = self.picked_here or picked
            if picked:
                self.provisional = None
        elif in_hit and self.first:
            self.provisional = _Provisional(number, text, list(self.before))
        if not picked:
            self.trail(number, text)
        self.before.append((number, text))
        self.read += 1
        self.first = ends_fff
        if ends_fff:
            if in_hit:
                self.settle()
            self.picked_here = False
            self.fff += 1

    def trail(self, number: int, text: str) -> None:
        """A line that is not a match: context after a match, or after a
        provisional one."""
        if self.after:
            self.context_row(number, text)
            self.after -= 1
        held = self.provisional
        if (
            held is not None
            and held.number != number
            and len(held.following) < self.context
        ):
            held.following.append((number, text))

    def finished(self) -> bool:
        return self.dropped or (
            self.fff > self.order[-1] and not self.after and self.provisional is None
        )

    def hold(self, piece: str) -> None:
        self.fragment.append(piece[: max(0, HELD_CHARS - self.held)])
        self.held += len(piece)

    def skip(self, text: str, position: int) -> int:
        """Count past FFF lines that hold no hit context, without splitting them.

        Every FFF line holds a read line, so the context of the next hit lies in
        FFF lines from `upcoming - context` on."""
        index = bisect.bisect_left(self.order, self.fff)
        if self.after or self.provisional is not None or index == len(self.order):
            return position
        lines = self.order[index] - self.context - self.fff
        if lines <= 0:
            return position
        end = len(text)
        if text.count("\n", position) >= lines:
            end = position - 1
            for _ in range(lines):
                end = text.find("\n", end + 1)
            end += 1
        segment = text[position:end]
        boundaries = sum(segment.count(sep) for sep in LINE_SEPARATORS)
        boundaries -= segment.count("\r\n")
        if boundaries:
            last = max(segment.rfind(sep) for sep in LINE_SEPARATORS)
            self.fragment, self.held = [], 0
            self.hold(segment[last + 1 :])
            self.read += boundaries
            self.fff += segment.count("\n")
            self.first = segment[last] == "\n"
            self.picked_here = False
            self.before.clear()
        else:
            self.hold(segment)
        return end

    def lines(self, text: str) -> None:
        """Feed one decoded chunk's complete lines; the rest is held."""
        position = self.skip(text, 0)
        while not self.finished():
            boundary = LINE_BOUNDARIES.search(text, position)
            if boundary is None:
                self.hold(text[position:])
                return
            self.hold(text[position : boundary.start()])
            self.line("".join(self.fragment), ends_fff="\n" in boundary.group())
            self.fragment, self.held = [], 0
            position = self.skip(text, boundary.end())

    def scan(self) -> tuple[list[Match], bool]:
        decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        carry = ""
        with Path(self.name).open("rb") as source:
            while not self.finished():
                chunk = source.read(READ_CHUNK_BYTES)
                at_eof = not chunk
                text = carry + decoder.decode(chunk, final=at_eof)
                carry = ""
                if not at_eof and text.endswith("\r"):
                    # A CRLF split across chunks stays one boundary.
                    text, carry = text[:-1], "\r"
                self.lines(text)
                if at_eof:
                    if self.held:
                        self.line("".join(self.fragment), ends_fff=True)
                    self.settle()
                    break
        return sorted(self.rows.values(), key=lambda m: m.line), self.dropped


def _hits_in_read_numbering(
    name: str,
    hits: set[int],
    context: int,
    holds: Callable[[str], bool] | None,
    room: int,
) -> tuple[list[Match], bool]:
    r"""Matches and context for FFF's hit lines, numbered and cut as `read` does.

    FFF splits on "\n" alone, while `read` splits on every separator, so one
    FFF line can hold several read lines. A single pass stops after the last
    hit's context and counts past FFF lines far from any hit without
    splitting them. A one-line FFF hit is a match as is; a widened one reports
    the read lines `holds` accepts, or its first read line. Returns the rows
    and whether `room` cut matches off; OSError propagates."""
    return _HitScan(name, hits, context, holds, room).scan()


# FFF's JSON items, read field by field.
def _fff_rows(name: str, items: list[dict[str, Any]]) -> list[Match]:  # noqa: AL021
    """FFF's own rows and numbers, for a file that can no longer be read."""
    rows: dict[int, Match] = {}
    width = LINE_WIDTH * 4
    for item in items:
        number = item["lineNumber"]
        before = item.get("contextBefore", [])
        for n, text in enumerate(before, number - len(before)):
            rows.setdefault(n, Match(name, n, text[:width], context=True))
        rows[number] = Match(name, number, item["lineContent"][:width])
        for n, text in enumerate(item.get("contextAfter", []), number + 1):
            rows.setdefault(n, Match(name, n, text[:width], context=True))
    return list(rows.values())


def _fff_find_query(
    pattern: str,
    *,
    literal: bool,
    case_sensitive: bool | None,
    context: int,
    max_results: int,
    ignored: bool,
) -> str:
    """The FFF line query for a `find`, refusing what FFF cannot answer."""
    if ignored:
        raise ValueError(
            "ignored=True is unsupported by FFF 0.11: its index excludes ignored files"
        )
    if "\n" in pattern or "\r" in pattern:
        raise ValueError("FFF line search does not support multiline patterns")
    # Hex-escape FFF query separators, keeping the caller's own escapes.
    query = _fff_query(re.escape(pattern) if literal else pattern)
    # FFF collapses non-ASCII whitespace into a space and cannot carry
    # U+2028/U+2029 on its line protocol, so pass them as hex, replacing
    # the caller's escaping backslash if there is one.
    query = re.sub(
        r"(?<!\\)((?:\\\\)*)\\?([^\S\x00-\x7f])",
        lambda match: match[1] + f"\\x{{{ord(match[2]):x}}}",
        query,
    )
    if (max_results + 1) * (context * 2 + 1) * LINE_WIDTH * 4 > 4 * 1024 * 1024:
        raise ValueError(
            "FFF result exceeds 4 MiB bound; reduce max_results or context"
        )
    return "(?i)" + query if case_sensitive is False else query


# FFF's JSON items, grouped by the file they name.
def _found_by_file(
    found: list[tuple[Path, dict[str, Any]]],  # noqa: AL021
) -> dict[str, list[dict[str, Any]]]:  # noqa: AL021
    by_file: dict[str, list[dict[str, Any]]] = {}  # noqa: AL021
    for target, item in found:
        name = str(
            target if target.is_file() else target / item["relativePath"]
        ).removeprefix("./")
        if not _secret(name):
            by_file.setdefault(name, []).append(item)
    return by_file


def _found_rows(
    by_file: dict[str, list[dict[str, Any]]],  # noqa: AL021
    context: int,
    holds: Callable[[str], bool] | None,
    max_results: int,
) -> tuple[list[Match], bool]:
    """Rows numbered as `read` numbers them, and whether any were cut off."""
    lines: list[Match] = []
    matched = 0
    dropped = False
    for name, items in by_file.items():
        try:
            rows, cut = _hits_in_read_numbering(
                name,
                {item["lineNumber"] for item in items},
                context,
                holds,
                max_results - matched,
            )
        except OSError:
            # A file gone since FFF indexed it keeps FFF's own numbers.
            rows, cut = _fff_rows(name, items), False
        lines.extend(rows)
        matched += sum(not row.context for row in rows)
        dropped = dropped or cut
    return lines, dropped


def _check_image(path: Path) -> tuple[bytes, tuple[int, ...]]:
    if path.resolve(strict=True) != path:
        raise ValueError(f"check refuses a symlink: {path}")
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(descriptor, "rb") as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or before.st_size > 16 * 1024 * 1024:
            raise ValueError(f"check requires a regular file <=16MiB: {path}")
        data = stream.read(16 * 1024 * 1024 + 1)
        after = os.fstat(stream.fileno())

    def identity(info: os.stat_result) -> tuple[int, ...]:
        return (
            info.st_dev,
            info.st_ino,
            info.st_mode,
            info.st_size,
            info.st_mtime_ns,
            info.st_ctime_ns,
        )

    if (
        len(data) > 16 * 1024 * 1024
        or identity(before) != identity(after)
        or identity(after) != identity(path.stat())
    ):
        raise ValueError(f"check file changed while reading: {path}")
    return hashlib.sha256(data).digest(), identity(after)


CHECK_LIMIT = 1024
CHECK_BYTES = 16 * 1024 * 1024


@dataclass
class _CheckGate:
    """One files.check at a time per event loop."""

    loop: asyncio.AbstractEventLoop | None = None
    gate: asyncio.Lock | None = None

    def lock(self) -> asyncio.Lock:
        loop = asyncio.get_running_loop()
        if self.loop is not loop or self.gate is None:
            self.loop, self.gate = loop, asyncio.Lock()
        return self.gate


_CHECK_GATE = _CheckGate()


def _inactive(status: str, reason: str) -> dict[str, object]:
    return {"status": status, "reason": reason, "checked": []}


def _local_checkers() -> tuple[ModuleType | None, ModuleType | None, ModuleType | None]:
    """The configured local formatter, LSP and linter modules."""
    formatter = sys.modules.get("albedo_formatter")
    if (
        "albedo_plugins.formatter" not in sys.modules
        or formatter is None
        or formatter.workspace() is None
    ):
        formatter = None
    lsp = sys.modules.get("albedo_plugins.lsp")
    if lsp is not None and lsp.workspace() is None:
        lsp = None
    linter = sys.modules.get("albedo_linter")
    if (
        "albedo_plugins.linter" not in sys.modules
        or linter is None
        or linter.workspace() is None
    ):
        linter = None
    return formatter, lsp, linter


def _check_paths(paths: object, root: Path, checkers: list[ModuleType]) -> set[Path]:
    """The pending paths, or the explicit ones, each an in-workspace regular
    file without symlinks."""
    if paths is None:
        selected = set().union(*(stage.pending_paths() for stage in checkers))
    else:
        selected = _explicit_check_paths(paths, root)
    if len(selected) > CHECK_LIMIT:
        raise ValueError("files.check is limited to 1024 paths")
    for path in selected:
        _require_check_file(path, root)
    return selected


def _explicit_check_paths(paths: object, root: Path) -> set[Path]:
    raw = [paths] if isinstance(paths, (str, Path)) else paths
    if not isinstance(raw, Sequence) or len(raw) > CHECK_LIMIT:
        raise ValueError("paths must be a path or sequence of at most 1024 paths")
    selected = set()
    for value in raw:
        if not isinstance(value, (str, Path)):
            raise TypeError("each check path must be a string or Path")
        target = Path(value).expanduser()
        selected.add(Path(os.path.normpath(root / target)))
    return selected


def _require_check_file(path: Path, root: Path) -> None:
    resolved = path.resolve(strict=True)
    if (
        resolved != path
        or not resolved.is_relative_to(root)
        or not path.is_file()
        or path.stat().st_size > CHECK_BYTES
    ):
        raise ValueError(
            "check requires an in-workspace regular file <=16MiB "
            f"without symlinks: {path}"
        )


def _stage_status(stage: dict[str, object], findings: str | None = None) -> str:
    if not stage["ok"]:
        return "failed"
    if findings is not None and stage[findings]:
        return "findings"
    return "ok" if stage["checked"] else "unmatched"


class _CheckBatch:
    """One files.check over the configured checkers; `result` is its report."""

    def __init__(
        self,
        result: dict[str, Any],  # noqa: AL021 -- the JSON report files.check returns.
        formatter: ModuleType | None,
        lsp: ModuleType | None,
        linter: ModuleType | None,
    ) -> None:
        self.result = result
        self.formatter, self.lsp, self.linter = formatter, lsp, linter
        self.stages = (
            ("formatting", formatter),
            ("diagnostics", lsp),
            ("linting", linter),
        )
        self.checkers = [stage for _, stage in self.stages if stage is not None]
        self.images: dict[Path, tuple[bytes, tuple[int, ...]]] = {}
        self.format_versions: dict[Path, int | None] = {}
        self.diagnostic_versions: dict[Path, int] = {}
        self.lint_versions: dict[Path, int] = {}
        self.completed = False

    async def run(self, paths: object) -> None:
        roots = {stage.workspace() for stage in self.checkers}
        if len(roots) != 1:
            raise ValueError("configured checkers use different workspaces")
        selected = _check_paths(paths, roots.pop(), self.checkers)
        for name, stage in (
            ("formatter", self.formatter),
            ("LSP", self.lsp),
            ("linter", self.linter),
        ):
            if stage is not None and len(set(stage.pending_paths()) | selected) > 1024:
                raise ValueError(
                    f"{name} tracking capacity exceeded; "
                    "check existing pending paths before enrolling more"
                )
        self.images = {path: _check_image(path) for path in selected}
        self.result["paths"] = sorted(map(str, selected))
        if not selected:
            self.result.update(ok=True, status="idle")
            return
        # Enroll LSP before formatting so failed/unprocessed paths remain pending.
        if self.lsp is not None:
            for path in selected:
                self.lsp.record(path)
            self.diagnostic_versions = self.lsp.pending_versions()
        if self.linter is not None:
            for path in selected:
                self.linter.record(path)
            self.lint_versions = self.linter.pending_versions()
        await self.format(selected)
        await self.inspect(selected)
        self.reconcile()
        self.summarize()
        self.completed = True

    async def format(self, selected: set[Path]) -> None:
        if self.formatter is None:
            return
        stage = await self.formatter.finish(selected, adopt=True, details=True)
        for path, (image, generation) in stage.pop("_snapshots", {}).items():
            self.images[path] = (image.digest, image.identity)
            self.format_versions[path] = generation
        stage["status"] = _stage_status(stage)
        self.result["formatting"] = stage

    async def inspect(self, selected: set[Path]) -> None:
        """Diagnostics and linting, which both only read the published snapshot."""
        result = self.result
        if not result["formatting"].get("ok", True):
            skipped = "formatting failed; {} were not run"
            if self.lsp is not None:
                result["diagnostics"] = _inactive(
                    "skipped", skipped.format("diagnostics")
                )
            if self.linter is not None:
                result["linting"] = _inactive("skipped", skipped.format("linters"))
            return
        readers = [
            (name, stage, enrolled, findings)
            for name, stage, enrolled, findings in (
                ("diagnostics", self.lsp, self.diagnostic_versions, "feedback"),
                ("linting", self.linter, self.lint_versions, "findings"),
            )
            if stage is not None
        ]
        finished = await asyncio.gather(
            *(stage.finish(selected, details=True) for _, stage, _, _ in readers)
        )
        for (name, _, enrolled, findings), stage in zip(readers, finished, strict=True):
            for path, generation in stage.pop("_versions", {}).items():
                if enrolled.get(path) != generation:
                    result["conflicts"].append(str(path))
            stage["status"] = _stage_status(stage, findings)
            result[name] = stage

    def stable(self, path: Path, expected: tuple[bytes, tuple[int, ...]]) -> bool:
        """Whether `path` is still the snapshot every checker saw."""
        try:
            if _check_image(path) != expected:
                return False
        except OSError, ValueError:
            return False
        if path in self.format_versions:
            assert self.formatter is not None
            if self.formatter.version(path) != self.format_versions[path]:
                return False
        for stage, versions in (
            (self.lsp, self.diagnostic_versions),
            (self.linter, self.lint_versions),
        ):
            pending = {} if stage is None else stage.pending_versions()
            if path in pending and pending[path] != versions.get(path):
                return False
        return True

    def reconcile(self) -> None:
        conflicts = self.result["conflicts"]
        for path, expected in self.images.items():
            if not self.stable(path, expected) or str(path) in conflicts:
                if str(path) not in conflicts:
                    conflicts.append(str(path))
                _record_edit(path)

    def summarize(self) -> None:
        result = self.result
        ok = (
            result["formatting"].get("ok", True)
            and result["diagnostics"].get("ok", True)
            and result["linting"].get("ok", True)
            and not result["conflicts"]
        )
        findings = bool(result["diagnostics"].get("feedback")) or bool(
            result["linting"].get("findings")
        )
        checked = any(
            result[key].get("checked")
            for key in ("formatting", "diagnostics", "linting")
        )
        if not ok:
            status = "failed"
        elif findings:
            status = "findings"
        else:
            status = "ok" if checked else "unmatched"
        result.update(
            ok=ok if checked or not ok else None,
            clean=ok and not findings if checked else None,
            status=status,
        )

    def close(self) -> None:
        if not self.completed:
            for path in self.images:
                _record_edit(path)
        if self.formatter is not None:
            for path in self.images:
                self.formatter.settle(path)
        self.result["pending"] = {
            name: list(map(str, stage.pending_paths()))
            for name, stage in self.stages
            if stage is not None
        }


def _scan_read(
    source: BufferedReader, window: _ReadWindow, end_line: int | None
) -> int:
    chunk = source.read(READ_CHUNK_BYTES)
    at_eof = len(chunk) < READ_CHUNK_BYTES or not source.peek(1)
    text = chunk.decode("utf-8", errors="replace") if at_eof else ""
    # Native splitting is cheap for a bounded ASCII file. Unicode uses spans
    # instead, so dense replacement characters never build a list of substrings.
    if at_eof and text.isascii():
        return _scan_ascii_lines(text, window)
    return _scan_stream(
        source,
        window,
        end_line,
        first_chunk=chunk,
        first_text=text,
        at_eof=at_eof,
    )


def _format_numbered_rows(
    window: _ReadWindow, *, start_line: int, max_chars: int
) -> tuple[list[str], int | None, int]:
    body: list[str] = []
    used = 0
    number = window.stopped_line
    row_chars = window.stopped_row_chars
    for current, text in enumerate(window.lines, start_line):
        row = f"{current:>6} | {text}"
        if used + len(row) + 1 > max_chars:
            number, row_chars = current, len(row)
            break
        used += len(row) + 1
        body.append(row)
    return body, number, row_chars


def _read_truncation_note(
    *,
    body_empty: bool,
    number: int | None,
    row_chars: int,
    last: int,
    requested: int,
    limit: int | None,
    max_chars: int,
) -> str | None:
    if number is not None:
        if body_empty:
            retry = (
                (
                    f"read it alone with start_line={number}, "
                    f"end_line={number}, max_chars={row_chars + 1}"
                )
                if row_chars + 1 <= 200_000
                else "it exceeds the 200000-character maximum"
            )
            return (
                f"[line {number} is {row_chars} characters with its number, over "
                f"max_chars={max_chars}; {retry}]"
            )
        return (
            f"[stopped at max_chars={max_chars} characters; "
            f"lines {number}-{last} not shown; "
            f"read again with start_line={number}, or raise max_chars]"
        )
    if last < requested:
        return (
            f"[limit={limit} lines reached; {requested - last} more through line "
            f"{requested}; read again with start_line={last + 1}]"
        )
    return None


class Files:
    """Workspace file access with the diagnostics an exact edit needs."""

    async def image(self, index: int = 0, *, entry: int | None = None) -> bytes:
        """Original bytes of this session's uploaded image, ready for an image library,
        or of an uploaded audio or video clip.

        Index is zero-based. Without entry, use the latest user message with
        images, looking past later text-only messages. Otherwise entry is that
        message's transcript position. Unavailable uploads raise FilesError with
        code image_unavailable; invalid arguments raise ValueError.

        Assign the bytes before opening them, for example:
        data = await files.image()
        picture = Image.open(io.BytesIO(data))

        The host reads the upload, including for remote kernels. Do not search
        the daemon database or infer a path in the daemon's home.
        """
        if type(index) is not int or index < 0:
            raise ValueError("index must be a nonnegative integer")
        if entry is not None and (type(entry) is not int or entry < 1):
            raise ValueError("entry must be a positive transcript position")
        host_call = _STATE.host
        if host_call is None:
            raise RuntimeError("files plugin not initialized")
        before = 0
        while True:
            result = await host_call(
                "files.image", {"entry": entry, "index": index, "before": before}
            )
            if not isinstance(result, dict):
                raise TypeError(
                    f"expected dict from files.image, got {type(result).__name__}"
                )
            data = result.get("data")
            if isinstance(data, str):
                return base64.b64decode(data, validate=True)
            next_before = result["before"]
            if not isinstance(next_before, int):
                raise TypeError("files.image before must be int")
            before = next_before

    async def check(
        self, paths: str | Path | Sequence[str | Path] | None = None
    ) -> dict[str, object]:
        """Check current pending files, or enroll/select explicit local paths.

        Formatting precedes LSP diagnostics and linting in one call. Current
        bytes are adopted at batch start; changes during the check are
        conflicts, not silently overwritten.
        This is explicit verification, never a final-response veto.
        """
        # The JSON report files.check returns.
        result: dict[str, Any] = {  # noqa: AL021
            "ok": None,
            "clean": None,
            "status": "disabled",
            "paths": [],
            "formatting": _inactive("disabled", "formatter is not configured"),
            "diagnostics": _inactive("disabled", "LSP is not configured"),
            "linting": _inactive("disabled", "linter is not configured"),
            "pending": {},
            "conflicts": [],
        }
        if os.environ.get("ALBEDO_REMOTE_TARGET"):
            result.update(status="unsupported", error="files.check is local-only")
            return result
        async with _CHECK_GATE.lock():
            batch = _CheckBatch(result, *_local_checkers())
            if not batch.checkers:
                return result
            for name, stage in batch.stages:
                if stage is not None:
                    result[name] = _inactive("idle", "no selected pending files")
            try:
                await batch.run(paths)
            except (OSError, ValueError, RuntimeError, TypeError) as error:
                result.update(
                    ok=False, clean=False, status="failed", error=str(error)[:16384]
                )
            finally:
                batch.close()
            return result

    def read(
        self,
        path: str | os.PathLike[str],
        start_line: int = 1,
        end_line: int | None = None,
        *,
        limit: int | None = None,
        max_chars: int = READ_LIMIT,
    ) -> Text:
        """Numbered lines from start_line through end_line, at most `limit` lines.

        The result is for reading: `cat` returns the text for code to change.

        `limit` counts lines. `max_chars` is a separate character budget (at
        most 200000) that keeps a huge window from flooding the context; when it
        stops a read early, the result says so and names the line to resume
        from. Lines are never shortened. The numbers are what `edit(line_hint=)`
        takes. `$ALBEDO_HOME/creds.json` is refused: `commands.accounts()`
        lists its accounts without secrets.
        """
        _validate_read_args(start_line, end_line, limit, max_chars)
        target = _readable(path)
        last = end_line
        if limit is not None:
            limited_last = start_line + limit - 1
            last = limited_last if last is None else min(last, limited_last)
        window = _ReadWindow(start_line, last, max_chars)
        with target.open("rb") as source:
            total = _scan_read(source, window, end_line)
        if start_line > total:
            return Text(f"[{path} has {total} lines; nothing at line {start_line}]")
        requested = total if end_line is None else min(end_line, total)
        last = requested if last is None else min(last, requested)
        body, number, row_chars = _format_numbered_rows(
            window, start_line=start_line, max_chars=max_chars
        )
        note = _read_truncation_note(
            body_empty=not body,
            number=number,
            row_chars=row_chars,
            last=last,
            requested=requested,
            limit=limit,
            max_chars=max_chars,
        )
        if note is not None:
            body.append(note)
        result = "\n".join(body)
        # Release numbered rows before Text copies the joined Unicode buffer.
        body.clear()
        return Text(result)

    def cat(self, path: str | os.PathLike[str]) -> Text:
        """The whole file as text, unnumbered and with its line endings kept,
        for code to transform and `write` back. Raises rather than shorten: over
        4 MiB or not UTF-8 is a ValueError. `read` is the bounded view."""
        target = _readable(path)
        with target.open("rb") as source:
            data = source.read(CAT_LIMIT + 1)
        if len(data) > CAT_LIMIT:
            raise ValueError(
                f"{path} is over files.cat's {CAT_LIMIT}-byte limit; iterate "
                "open(path), or files.read a window of it"
            )
        try:
            return Text(data.decode("utf-8"))
        except UnicodeDecodeError:
            raise ValueError(
                f"{path} is not UTF-8; Path(path).read_bytes() returns its bytes"
            ) from None

    def ls(
        self,
        path: str | os.PathLike[str] = ".",
        pattern: str | None = None,
        *,
        hidden: bool = False,
    ) -> Rows:
        """One directory, directories suffixed with `/`."""
        directory = Path(path).expanduser()
        entries = []
        for entry in sorted(directory.iterdir(), key=lambda item: item.name):
            if not hidden and entry.name.startswith("."):
                continue
            if pattern and not fnmatch.fnmatch(entry.name, pattern):
                continue
            entries.append(entry.name + ("/" if entry.is_dir() else ""))
        return Rows(entries)

    def find(
        self,
        pattern: str,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]] = ".",
        *,
        glob: str | Sequence[str] | None = None,
        context: int = 0,
        max_results: int = 50,
        literal: bool = False,
        case_sensitive: bool | None = None,
        hidden: bool = False,
        ignored: bool = False,
    ) -> Search[Rows]:
        """Content search through the native FFF index, with a rescan barrier.
        `path` may be one path or a list; `context=N` adds N lines around each
        match. Lines and their numbers are the ones `read` shows. A missing path
        raises. Ignore files and hidden files are skipped always; hidden=True
        and ignored=True are unsupported and raise. An empty result says what
        was searched and skipped. Await it: `await files.find(pattern)`."""
        if not 0 <= context <= 50:
            raise ValueError("0 <= context <= 50")
        return Search(
            "files.find",
            lambda: albedo_trace.noted(
                "search",
                pattern,
                self._find(
                    pattern,
                    path,
                    glob=glob,
                    context=context,
                    max_results=max_results,
                    literal=literal,
                    case_sensitive=case_sensitive,
                    hidden=hidden,
                    ignored=ignored,
                ),
            ),
        )

    async def _find(
        self,
        pattern: str,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
        *,
        glob: str | Sequence[str] | None,
        context: int,
        max_results: int,
        literal: bool,
        case_sensitive: bool | None,
        hidden: bool,
        ignored: bool,
    ) -> Rows:
        query = _fff_find_query(
            pattern,
            literal=literal,
            case_sensitive=case_sensitive,
            context=context,
            max_results=max_results,
            ignored=ignored,
        )
        targets = _targets(path)
        _require_roots(targets)
        _refuse_secrets(targets)
        found = []
        total = searched = 0
        for target in targets:
            result = await _fff.request(
                {
                    **_fff_scope(target, glob, hidden=hidden, limit=max_results),
                    "op": "find",
                    "query": query,
                    "context": context,
                }
            )
            searched += result["searched"]
            total += result["total"]
            for item in result["items"]:
                if len(found) < max_results:
                    found.append((target, item))
        holds = _part_test(pattern, literal=literal, case_sensitive=case_sensitive)
        lines, dropped = _found_rows(_found_by_file(found), context, holds, max_results)

        skipped = ["FFF ignore rules", "binary files", "files above 1 GiB"]
        if not hidden:
            skipped.append("hidden files")
        return Rows(
            sorted(lines, key=lambda m: (m.path, m.line)),
            truncated=dropped or total > max_results,
            note=_empty_note(
                pattern, targets, searched, skipped=skipped, glob=glob, withheld=[]
            )
            if not lines
            else "",
        )

    def paths(
        self,
        pattern: str | None = None,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]] = ".",
        *,
        glob: str | Sequence[str] | None = None,
        max_results: int = 100,
        hidden: bool = False,
    ) -> Search[Rows]:
        """File names, not contents; enumerated by the native FFF index. A pattern
        with *, ? or [ is a case-sensitive glob over names, or over the path from
        the search root when it has a /; other text uses ranked fuzzy filename matching.
        `path` may be one path or a list. Await it: `await files.paths(pattern)`."""
        return Search(
            "files.paths",
            lambda: self._paths(
                pattern, path, glob=glob, max_results=max_results, hidden=hidden
            ),
        )

    async def _paths(
        self,
        pattern: str | None,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
        *,
        glob: str | Sequence[str] | None,
        max_results: int,
        hidden: bool,
    ) -> Rows:
        mode = "fuzzy" if pattern and not any(c in pattern for c in "*?[") else "paths"
        return await self._names(
            mode, pattern, path, glob=glob, max_results=max_results, hidden=hidden
        )

    async def _names(
        self,
        op: str,
        pattern: str | None,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
        *,
        glob: str | Sequence[str] | None,
        max_results: int,
        hidden: bool,
    ) -> Rows:
        targets = _targets(path)
        _require_roots(targets)
        rows = []
        total = 0
        for target in targets:
            name = None
            base = False
            if op == "paths" and pattern:
                base = "/" not in pattern and any(c in pattern for c in "*?[")
                name = (
                    _path_regex(pattern)
                    if any(c in pattern for c in "*?[")
                    else re.escape(pattern)
                )
            result = await _fff.request(
                {
                    **_fff_scope(target, glob, hidden=hidden, limit=max_results),
                    "op": op,
                    "query": pattern or "",
                    "name": name,
                    "nameBase": base,
                }
            )
            total += result["total"]
            rows.extend(
                str(
                    target if target.is_file() else target / item["relativePath"]
                ).removeprefix("./")
                for item in result["items"]
            )
        return Rows(rows[:max_results], truncated=total > max_results)

    async def close(self) -> None:
        """Release session access without stopping the daemon-owned shared worker."""
        await _fff.close()

    @hook.reported(
        "files.edit",
        {"path": "file_path", "old_str": "old_string", "new_str": "new_string"},
    )
    def edit(
        self,
        path: str | os.PathLike[str],
        old_str: str | Sequence[tuple[str, str]],
        new_str: str | None = None,
        line_hint: int | None = None,
    ) -> Text:
        """Replace one exact, unique string, or apply a list of (old, new)
        pairs in order: all of them or, when one misses, none. A miss reports
        what is actually there. `$ALBEDO_HOME/creds.json` is refused, as for
        `read`."""
        edits = _parse_edit_args(old_str, new_str, line_hint)
        target = Path(path).expanduser()
        _refuse_secrets([target])
        if not target.exists():
            raise FileNotFoundError(_missing(target, path))
        target = target.resolve()
        snapshot = _snapshot(target)
        content = _apply_edits(
            snapshot[0].decode("utf-8"), edits, line_hint=line_hint, path=path
        )
        _replace(target, snapshot, content.encode("utf-8"))
        _record_edit(Path(path).expanduser())
        return Text(
            f"Edited {target}"
            + (f" ({len(edits)} replacements)" if len(edits) > 1 else "")
        )

    @hook.reported("files.write", {"path": "file_path", "content": "content"})
    def write(self, path: str | os.PathLike[str], content: str) -> Text:
        """Create or replace a whole file. Use `edit` to change part of one.
        A `read` listing is refused: `cat` returns the text to write back.
        `$ALBEDO_HOME/creds.json` is refused, as for `read`."""
        refuse_listing(content)
        target = Path(path).expanduser()
        _refuse_secrets([target])
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content)
        _record_edit(target)
        return Text(f"Wrote {target.resolve()} ({len(content.encode())} bytes)")


def _parse_edit_args(
    old_str: str | Sequence[tuple[str, str]],
    new_str: str | None,
    line_hint: int | None,
) -> list[tuple[str, str]]:
    if isinstance(old_str, str):
        if new_str is None:
            raise ValueError("new_str is required with one old_str")
        edits = [(old_str, new_str)]
    else:
        if new_str is not None or line_hint is not None:
            raise ValueError("a list of (old, new) pairs takes no new_str or line_hint")
        edits = _pairs(old_str)
    if line_hint is not None and (
        isinstance(line_hint, bool) or not isinstance(line_hint, int)
    ):
        raise ValueError(
            f"line_hint must be a line number, not {type(line_hint).__name__}"
        )
    return edits


def _apply_edits(
    content: str,
    edits: list[tuple[str, str]],
    *,
    line_hint: int | None,
    path: str | os.PathLike[str],
) -> str:
    for number, (old, new) in enumerate(edits, 1):
        try:
            content = _replace_one(content, old, new, line_hint, path)
        except ValueError as error:
            if len(edits) == 1:
                raise
            raise ValueError(
                f"edit {number} of {len(edits)} failed, so none were made: {error}"
            ) from None
    return content


def _pairs(edits: object) -> list[tuple[str, str]]:
    """The (old, new) pairs of a multi-edit, checked before anything is read."""
    if not isinstance(edits, (list, tuple)) or not edits:
        raise ValueError("old_str is a string, or a non-empty list of (old, new) pairs")
    pairs = []
    for number, pair in enumerate(edits, 1):
        if not (
            isinstance(pair, (list, tuple))
            and len(pair) == 2
            and all(isinstance(part, str) for part in pair)
        ):
            raise ValueError(f"edit {number} is not an (old, new) pair of strings")
        pairs.append((pair[0], pair[1]))
    return pairs


def _replace_one(
    content: str,
    old_str: str,
    new_str: str,
    line_hint: int | None,
    path: str | os.PathLike[str],
) -> str:
    """`content` with the one occurrence of `old_str` replaced, or ValueError
    saying why there is not exactly one."""
    if not old_str:
        raise ValueError("old_str must be non-empty")
    found = _occurrences(content, old_str)
    if not found:
        closest = _closest(content, old_str)
        raise ValueError(
            f"string not found in {path}"
            + (
                "; the text is there, but whitespace differs (indentation, "
                "tabs, trailing spaces or line endings)"
                if _words(old_str) in _words(content) and _words(old_str)
                else ""
            )
            + (f"\n{closest}" if closest else "")
        )
    chosen = _choose(content, found, line_hint, path)
    return content[: chosen.index] + new_str + content[chosen.index + len(old_str) :]


def _secret(path: str | Path) -> bool:
    """Whether a path is the daemon's secret store, however it is spelled."""
    home = Path(os.environ.get("ALBEDO_HOME") or "~/.albedo").expanduser()
    return Path(path).expanduser().resolve() == (home / "creds.json").resolve()


def _refuse_secrets(targets: list[Path]) -> None:
    if any(_secret(target) for target in targets):
        raise PermissionError(
            "creds.json holds long-lived OAuth refresh tokens and API keys; "
            "await commands.accounts() lists accounts without secrets."
        )


def _require_roots(targets: list[Path]) -> None:
    for target in targets:
        if not target.exists():
            raise FileNotFoundError(_missing(target, str(target)))


def _empty_note(
    pattern: str,
    targets: list[Path],
    searched: int,
    *,
    skipped: list[str],
    glob: str | Sequence[str] | None,
    withheld: list[str],
) -> str:
    """Why a search came back empty: where it looked, what it left out, and
    which skipped files would have matched."""
    roots = ", ".join(str(target.resolve()) for target in targets)
    left_out = [*skipped, *([f"files outside glob {_globs(glob)}"] if glob else [])]
    note = f"no matches for {pattern!r} in {roots}: {searched} files searched"
    if left_out:
        note += f"; skipped {', '.join(left_out)}"
    if withheld:
        note += (
            f"; it matches in skipped files ({', '.join(withheld)}): "
            "rerun with hidden=True and/or ignored=True"
        )
    return note


def _targets(
    path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
) -> list[Path]:
    items = [path] if isinstance(path, (str, os.PathLike)) else path
    return [Path(item).expanduser() for item in items]


def _globs(glob: str | Sequence[str] | None) -> list[str]:
    return [glob] if isinstance(glob, str) else list(glob or [])


_MAX_EDIT_BYTES = 8 * 1024 * 1024


def _snapshot(target: Path) -> tuple[bytes, tuple[int, int, int, int, int]]:
    """Bytes plus identity: an edit refuses to publish over a concurrent change."""
    for _ in range(3):
        before = target.stat()
        if not stat.S_ISREG(before.st_mode):
            raise ValueError(f"cannot edit {target}: expected a regular file")
        if before.st_size > _MAX_EDIT_BYTES:
            raise ValueError(
                f"cannot edit {target}: file exceeds {_MAX_EDIT_BYTES} bytes"
            )
        with target.open("rb") as stream:
            data = stream.read(_MAX_EDIT_BYTES + 1)
        if len(data) > _MAX_EDIT_BYTES:
            raise ValueError(
                f"cannot edit {target}: file exceeds {_MAX_EDIT_BYTES} bytes"
            )
        after = target.stat()
        identity = (
            after.st_dev,
            after.st_ino,
            stat.S_IMODE(after.st_mode),
            after.st_size,
            after.st_mtime_ns,
        )
        if identity == (
            before.st_dev,
            before.st_ino,
            stat.S_IMODE(before.st_mode),
            before.st_size,
            before.st_mtime_ns,
        ):
            return data, identity
    raise ValueError(f"file changed while reading {target}; refusing to edit it")


def _replace(
    target: Path,
    snapshot: tuple[bytes, tuple[int, int, int, int, int]],
    replacement: bytes,
) -> None:
    descriptor, name = tempfile.mkstemp(
        dir=target.parent, prefix=f".{target.name}.", suffix=".tmp"
    )
    temporary = Path(name)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            os.fchmod(stream.fileno(), snapshot[1][2])
            stream.write(replacement)
            stream.flush()
            os.fsync(stream.fileno())
        if _snapshot(target) != snapshot:
            raise ValueError(
                f"file changed while editing {target}; "
                "refusing to overwrite concurrent changes"
            )
        Path(temporary).replace(target)
    finally:
        temporary.unlink(missing_ok=True)


@dataclass(frozen=True)
class _Occurrence:
    index: int
    start_line: int
    end_line: int

    @property
    def label(self) -> str:
        return (
            str(self.start_line)
            if self.start_line == self.end_line
            else f"{self.start_line}-{self.end_line}"
        )


def _occurrences(content: str, needle: str) -> list[_Occurrence]:
    found, start = [], 0
    while True:
        index = content.find(needle, start)
        if index < 0:
            return found
        # Line numbers count the same boundaries `read` numbers its rows with,
        # so the numbers it printed are the ones `line_hint` takes here.
        first = len(LINE_BOUNDARIES.findall(content, 0, index)) + 1
        last = len(LINE_BOUNDARIES.findall(content, 0, index + len(needle))) + 1
        found.append(_Occurrence(index, first, last))
        start = index + len(needle)


def _choose(
    content: str,
    found: list[_Occurrence],
    line_hint: int | None,
    path: str | os.PathLike[str],
) -> _Occurrence:
    if len(found) == 1:
        return found[0]
    listed = ", ".join(one.label for one in found[:LISTED]) + (
        f", ... ({len(found)} total)" if len(found) > LISTED else ""
    )
    if line_hint is None:
        raise ValueError(
            f"found {len(found)} occurrences in {path}: lines {listed}. "
            "Nothing was changed. Retry with "
            "line_hint=<a line inside the range you want>, "
            "or widen old_str until it is unique.\n" + _candidates(content, found)
        )
    inside = next(
        (one for one in found if one.start_line <= line_hint <= one.end_line), None
    )
    if inside is None:
        raise ValueError(
            f"line_hint={line_hint} is inside none of the {len(found)} occurrences "
            f"in {path}: lines {listed}. "
            f"Nothing was changed.\n{_candidates(content, found)}"
        )
    return inside


def _candidates(content: str, found: list[_Occurrence]) -> str:
    lines = content.splitlines()
    blocks = []
    for position, occurrence in enumerate(found[:CANDIDATES], 1):
        matched = occurrence.end_line - occurrence.start_line + 1
        preview = min(matched, PREVIEW_LINES)
        first = max(1, occurrence.start_line - CONTEXT)
        last = min(len(lines), occurrence.end_line + CONTEXT)
        body = [
            _numbered(number, lines) for number in range(first, occurrence.start_line)
        ]
        body += [
            _numbered(number, lines)
            for number in range(occurrence.start_line, occurrence.start_line + preview)
        ]
        if matched > preview:
            body.append(f"{'...':>6} | ({matched - preview} further matching lines)")
        body += [
            _numbered(number, lines)
            for number in range(occurrence.end_line + 1, last + 1)
        ]
        blocks.append(
            f"candidate {position} of {len(found)}: lines {occurrence.label}\n"
            + "\n".join(body)
        )
    if len(found) > CANDIDATES:
        blocks.append(f"... {len(found) - CANDIDATES} further occurrences not shown")
    return "\n\n".join(blocks)


def _words(text: str) -> str:
    """Return `text` with whitespace runs collapsed to one space, to detect a
    whitespace-only miss."""
    return " ".join(text.split())


def _closest(content: str, needle: str) -> str:
    lines, needle_lines = content.splitlines(), needle.splitlines()
    head = next((line.strip() for line in needle_lines if line.strip()), "")
    if not lines or not head:
        return ""
    ranked = sorted(
        (
            (
                difflib.SequenceMatcher(
                    None, head, line.strip(), autojunk=False
                ).ratio(),
                index,
            )
            for index, line in enumerate(lines)
            if line.strip()
        ),
        reverse=True,
    )[:12]
    width = max(1, len(needle_lines))
    scored = []
    for _, start in ranked:
        end = min(len(lines), start + width)
        current = "\n".join(lines[start:end]).strip()
        scored.append(
            (
                difflib.SequenceMatcher(
                    None, needle.strip(), current, autojunk=False
                ).ratio(),
                start,
                end,
            )
        )
    blocks = []
    for score, start, end in sorted(scored, reverse=True):
        if score < 0.25:
            continue
        body = "\n".join(_numbered(number + 1, lines) for number in range(start, end))
        blocks.append(
            f"closest candidate lines {start + 1}-{end} "
            f"(similarity {score:.0%}):\n{body}"
        )
        if len(blocks) == 3:
            break
    return "\n\n".join(blocks)


def _missing(target: Path, original: str | os.PathLike[str]) -> str:
    message = f"{original} not found (cwd: {Path.cwd()})"
    parent = target.parent
    if not parent.is_dir():
        return message
    close = difflib.get_close_matches(
        target.name, [entry.name for entry in parent.iterdir()], n=3, cutoff=0.35
    )
    return message + (
        f"; nearby paths: {', '.join(str(parent / name) for name in close)}"
        if close
        else ""
    )


class FilesError(HostError):
    pass


def setup(api: PythonApi) -> dict[str, object]:
    _STATE.host = scoped_host(api.host, FilesError)
    _fff.host = api.host
    _fff.target = os.environ.get("ALBEDO_REMOTE_TARGET")
    api.on_shutdown(_fff.close)
    return {"files": Files(), "FilesError": FilesError}
