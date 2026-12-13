"""FFF-backed `files.find` and `files.paths` through the daemon-owned worker.

The worker is shared by host sessions; there is no per-kernel transport or
search fallback. Hits are renumbered as `files.read` numbers lines.
"""

import bisect
import codecs
import collections
import os
import re
from collections.abc import Callable, Iterable, Sequence
from dataclasses import dataclass, field
from functools import cached_property
from pathlib import Path
from typing import Any, NamedTuple

from albedo_api import Host

RESULT_BYTES = 4 * 1024 * 1024
# What the FFF index never searches; hidden=True and ignored=True raise.
SKIPPED = ("FFF ignore rules", "binary files", "files above 1 GiB", "hidden files")


class Worker:
    """The daemon's `files.fff` route to the shared worker of this host."""

    def __init__(self, host: Host | None = None) -> None:
        self.host = host
        # Which shared worker answered last, for the backend tests.
        self.worker_pid: object = None

    # The worker's JSON reply, read field by field by the searches.
    async def request(self, payload: dict[str, object]) -> dict[str, Any]:  # noqa: AL021
        if self.host is None:
            raise RuntimeError(
                "FFF daemon RPC unavailable: files plugin is not initialized"
            )
        if target := os.environ.get("ALBEDO_REMOTE_TARGET"):
            payload = {**payload, "_fff_target": target}
        result = await self.host("files.fff", payload)
        if not isinstance(result, dict):
            raise TypeError(
                f"expected dict from files.fff, got {type(result).__name__}"
            )
        self.worker_pid = result.pop("workerPid", None)
        return result


worker = Worker()


class Hit(NamedTuple):
    """One row of a search: a match, or with `context` a line around one."""

    path: str
    line: int
    text: str
    context: bool = False


@dataclass(frozen=True)
class Numbering:
    """How `files.read` splits and cuts lines, which hits must agree with."""

    separators: str
    chunk_bytes: int
    width: int

    @cached_property
    def boundaries(self) -> re.Pattern[str]:
        return re.compile(rf"\r\n|[{re.escape(self.separators)}]")


@dataclass
class Found:
    hits: list[Hit]
    truncated: bool
    searched: int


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


def _query(pattern: str) -> str:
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


def path_regex(pattern: str) -> str:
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


def scope(
    target: Path, globs: list[str], *, hidden: bool, limit: int
) -> dict[str, object]:
    """The worker's search scope: root, explicit file, limit and path filters."""
    if hidden:
        raise ValueError(
            "hidden=True is unsupported by FFF 0.11: its index excludes hidden files"
        )
    if not 1 <= limit <= 10000:
        raise ValueError("1 <= max_results <= 10000")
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
        "limit": limit,
        "nativeGlob": native_glob,
        "fileGlob": file_glob,
        "filters": [
            {
                "regex": path_regex(g.removeprefix("!")),
                "include": not g.startswith("!"),
            }
            for g in globs
        ],
    }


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
        *,
        numbering: Numbering,
    ) -> None:
        self.name, self.hits, self.context, self.holds, self.room = (
            name,
            hits,
            context,
            holds,
            room,
        )
        self.numbering = numbering
        self.order = sorted(hits)
        self.rows: dict[int, Hit] = {}
        self.width = numbering.width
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
        row = Hit(self.name, number, text[: self.width], context=True)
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
        self.rows[number] = Hit(self.name, number, text[: self.width])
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
        separators = self.numbering.separators
        boundaries = sum(segment.count(sep) for sep in separators)
        boundaries -= segment.count("\r\n")
        if boundaries:
            last = max(segment.rfind(sep) for sep in separators)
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
            boundary = self.numbering.boundaries.search(text, position)
            if boundary is None:
                self.hold(text[position:])
                return
            self.hold(text[position : boundary.start()])
            self.line("".join(self.fragment), ends_fff="\n" in boundary.group())
            self.fragment, self.held = [], 0
            position = self.skip(text, boundary.end())

    def scan(self) -> tuple[list[Hit], bool]:
        decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        carry = ""
        with Path(self.name).open("rb") as source:
            while not self.finished():
                chunk = source.read(self.numbering.chunk_bytes)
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
    *,
    numbering: Numbering,
) -> tuple[list[Hit], bool]:
    r"""Matches and context for FFF's hit lines, numbered and cut as `read` does.

    FFF splits on "\n" alone, while `read` splits on every separator, so one
    FFF line can hold several read lines. A single pass stops after the last
    hit's context and counts past FFF lines far from any hit without
    splitting them. A one-line FFF hit is a match as is; a widened one reports
    the read lines `holds` accepts, or its first read line. Returns the rows
    and whether `room` cut matches off; OSError propagates."""
    return _HitScan(name, hits, context, holds, room, numbering=numbering).scan()


# FFF's JSON items, read field by field.
def _fff_rows(
    name: str,
    items: list[dict[str, Any]],  # noqa: AL021
    width: int,
) -> list[Hit]:
    """FFF's own rows and numbers, for a file that can no longer be read."""
    rows: dict[int, Hit] = {}
    for item in items:
        number = item["lineNumber"]
        before = item.get("contextBefore", [])
        for n, text in enumerate(before, number - len(before)):
            rows.setdefault(n, Hit(name, n, text[:width], context=True))
        rows[number] = Hit(name, number, item["lineContent"][:width])
        for n, text in enumerate(item.get("contextAfter", []), number + 1):
            rows.setdefault(n, Hit(name, n, text[:width], context=True))
    return list(rows.values())


def find_query(
    pattern: str,
    *,
    literal: bool,
    case_sensitive: bool | None,
    context: int,
    max_results: int,
    ignored: bool,
    width: int,
) -> str:
    """The FFF line query for a `find`, refusing what FFF cannot answer."""
    if ignored:
        raise ValueError(
            "ignored=True is unsupported by FFF 0.11: its index excludes ignored files"
        )
    if "\n" in pattern or "\r" in pattern:
        raise ValueError("FFF line search does not support multiline patterns")
    # Hex-escape FFF query separators, keeping the caller's own escapes.
    query = _query(re.escape(pattern) if literal else pattern)
    # FFF collapses non-ASCII whitespace into a space and cannot carry
    # U+2028/U+2029 on its line protocol, so pass them as hex, replacing
    # the caller's escaping backslash if there is one.
    query = re.sub(
        r"(?<!\\)((?:\\\\)*)\\?([^\S\x00-\x7f])",
        lambda match: match[1] + f"\\x{{{ord(match[2]):x}}}",
        query,
    )
    if (max_results + 1) * (context * 2 + 1) * width > RESULT_BYTES:
        raise ValueError(
            "FFF result exceeds 4 MiB bound; reduce max_results or context"
        )
    return "(?i)" + query if case_sensitive is False else query


# FFF's JSON items, grouped by the file they name.
def _found_by_file(
    found: list[tuple[Path, dict[str, Any]]],  # noqa: AL021
    secret: Callable[[str], bool],
) -> dict[str, list[dict[str, Any]]]:  # noqa: AL021
    by_file: dict[str, list[dict[str, Any]]] = {}  # noqa: AL021
    for target, item in found:
        name = str(
            target if target.is_file() else target / item["relativePath"]
        ).removeprefix("./")
        if not secret(name):
            by_file.setdefault(name, []).append(item)
    return by_file


def _found_rows(
    by_file: dict[str, list[dict[str, Any]]],  # noqa: AL021
    context: int,
    holds: Callable[[str], bool] | None,
    max_results: int,
    numbering: Numbering,
) -> tuple[list[Hit], bool]:
    """Rows numbered as `read` numbers them, and whether any were cut off."""
    lines: list[Hit] = []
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
                numbering=numbering,
            )
        except OSError:
            # A file gone since FFF indexed it keeps FFF's own numbers.
            rows, cut = _fff_rows(name, items, numbering.width), False
        lines.extend(rows)
        matched += sum(not row.context for row in rows)
        dropped = dropped or cut
    return lines, dropped


async def find(
    query: str,
    pattern: str,
    targets: list[Path],
    *,
    globs: list[str],
    context: int,
    max_results: int,
    literal: bool,
    case_sensitive: bool | None,
    hidden: bool,
    secret: Callable[[str], bool],
    numbering: Numbering,
) -> Found:
    """Content hits for a `find_query` over existing, permitted targets."""
    found = []
    total = searched = 0
    for target in targets:
        result = await worker.request(
            {
                **scope(target, globs, hidden=hidden, limit=max_results),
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
    hits, dropped = _found_rows(
        _found_by_file(found, secret), context, holds, max_results, numbering
    )
    return Found(
        sorted(hits, key=lambda hit: (hit.path, hit.line)),
        dropped or total > max_results,
        searched,
    )


async def names(
    pattern: str | None,
    targets: list[Path],
    *,
    globs: list[str],
    max_results: int,
    hidden: bool,
) -> tuple[list[str], bool]:
    """Paths under existing targets, and whether more matched than fit.

    A pattern with *, ? or [ filters by glob; other text is a fuzzy query."""
    wildcard = pattern is not None and any(c in pattern for c in "*?[")
    op = "fuzzy" if pattern and not wildcard else "paths"
    rows = []
    total = 0
    for target in targets:
        result = await worker.request(
            {
                **scope(target, globs, hidden=hidden, limit=max_results),
                "op": op,
                "query": pattern or "",
                "name": path_regex(pattern) if pattern and wildcard else None,
                "nameBase": wildcard and "/" not in (pattern or ""),
            }
        )
        total += result["total"]
        rows.extend(
            str(
                target if target.is_file() else target / item["relativePath"]
            ).removeprefix("./")
            for item in result["items"]
        )
    return rows[:max_results], total > max_results
