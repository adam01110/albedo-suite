"""Bounded reads, exact edits, and ripgrep-backed search over workspace files.

Every external command runs through the supervised `run` job plugin, so this
module never spawns a process of its own and every child stays in a job's group.
"""

import asyncio
import base64
import codecs
import fnmatch
import json
import os
import re
import stat
from collections import Counter
from collections.abc import Awaitable, Callable, Generator, Iterator, Sequence
from dataclasses import dataclass, replace
from io import BufferedReader
from pathlib import Path, PurePosixPath
from typing import NoReturn, override
lazy import difflib  # only a failed edit or missing path asks
lazy import shutil
lazy import tempfile

import albedo_check
import albedo_hook as hook
import albedo_trace
from albedo_api import HostError, HostSlot, PythonApi, Text, scoped_host
from albedo_file_values import Rows, refuse_listing
from albedo_plugins import run as jobs
lazy from albedo_passages import answer, asked, relevance, shown, stems

_STATE = HostSlot("files")

READ_LIMIT = 16_000
READ_CHUNK_BYTES = 64 * 1024
CAT_LIMIT = 4 * 1024 * 1024
LINE_SEPARATORS = "\n\r\v\f\x1c\x1d\x1e\x85\u2028\u2029"
LINE_BOUNDARIES = re.compile(rf"\r\n|[{re.escape(LINE_SEPARATORS)}]")
SEARCH_TIMEOUT = 30
LINE_WIDTH = 160
CANDIDATES = 4
LISTED = 10
CONTEXT = 2
PREVIEW_LINES = 2
WITHHELD = 3
ASK_FILES = 40
ASK_FILE_BYTES = 600_000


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


@dataclass(frozen=True)
class _Query:
    """One content search's pattern and options, as files.find takes them."""

    pattern: str
    glob: str | Sequence[str] | None
    context: int
    max_results: int
    literal: bool
    case_sensitive: bool | None
    hidden: bool
    ignored: bool

    @property
    def skipped(self) -> list[str]:
        return [
            *([] if self.hidden else ["hidden files"]),
            *([] if self.ignored else [".gitignore/.ignore rules"]),
        ]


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


async def _run(
    command: str | list[str], *, whole: bool = False
) -> tuple[int | None, str, bool]:
    """One supervised search job, awaited to completion, with its bounded output,
    or everything up to 1 MiB when `whole`.
    The plugin's own work, so neither traced as the cell's command nor refused."""
    argv = ["/bin/sh", "-c", command] if isinstance(command, str) else command
    job = jobs.start(argv, SEARCH_TIMEOUT, traced=False)
    try:
        await job
        if whole:
            return job.exit_code, str(job.read()), False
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
    return f"{number}: {text[:LINE_WIDTH]}"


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
            row_chars = len(str(self.number)) + 2 + self.line_chars
            if self.used_chars + row_chars + 1 <= self.max_chars:
                if start < end:
                    self.fragments.append(text[start:end])
            else:
                # Keep counting a giant line, but release its retained prefix.
                self.fragments.clear()

    def finish_line(self) -> None:
        if self.wants_line():
            row_chars = len(str(self.number)) + 2 + self.line_chars
            if self.used_chars + row_chars + 1 > self.max_chars:
                self.stopped_line = self.number
                self.stopped_row_chars = row_chars
            else:
                self.lines.append("".join(self.fragments))
                self.used_chars += row_chars + 1
        self.number += 1
        self.line_chars = 0
        self.fragments.clear()

    def _scan_chunk(self, text: str, end_line: int | None) -> int | None:
        separator_count = _count_line_separators(text)
        window_complete = self.stopped_line is not None or (
            self.last_line is not None and self.number > self.last_line
        )
        if not separator_count:
            self.extend(text, 0, len(text))
            return None
        if window_complete or self.number + separator_count < self.start_line:
            self.number += separator_count
            if end_line is not None and self.number > end_line:
                return end_line
            # Skipped lines need only an unfinished-line flag for EOF.
            # A requested line begins after a separator resets this state.
            self.line_chars = int(text[-1] not in LINE_SEPARATORS)
            return None
        position = 0
        for boundary in LINE_BOUNDARIES.finditer(text):
            self.extend(text, position, boundary.start())
            self.finish_line()
            if end_line is not None and self.number > end_line:
                return end_line
            position = boundary.end()
        self.extend(text, position, len(text))
        return None

    def _scan_ascii_lines(self, text: str) -> int:
        lines = text.splitlines()
        total = len(lines)
        last = total if self.last_line is None else min(total, self.last_line)
        self.lines = lines[self.start_line - 1 : last]
        return total

    def _scan_stream(
        self,
        source: BufferedReader,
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
            reached = self._scan_chunk(text, end_line)
            if reached is not None:
                return reached
            skip_lf = text.endswith("\r")
            if at_eof:
                if self.line_chars:
                    self.finish_line()
                return self.number - 1
            chunk = source.read(READ_CHUNK_BYTES)
            at_eof = not chunk
            text = decoder.decode(chunk, final=at_eof)

    def scan_read(self, source: BufferedReader, end_line: int | None) -> int:
        chunk = source.read(READ_CHUNK_BYTES)
        at_eof = len(chunk) < READ_CHUNK_BYTES or not source.peek(1)
        text = chunk.decode("utf-8", errors="replace") if at_eof else ""
        # Native splitting is cheap for a bounded ASCII file. Unicode uses spans
        # instead, so dense replacement characters never build a list of substrings.
        if at_eof and text.isascii():
            return self._scan_ascii_lines(text)
        return self._scan_stream(
            source,
            end_line,
            first_chunk=chunk,
            first_text=text,
            at_eof=at_eof,
        )

    def format_numbered_rows(self) -> tuple[list[str], int | None, int]:
        body: list[str] = []
        used = 0
        number = self.stopped_line
        row_chars = self.stopped_row_chars
        for current, text in enumerate(self.lines, self.start_line):
            row = f"{current}: {text}"
            if used + len(row) + 1 > self.max_chars:
                number, row_chars = current, len(row)
                break
            used += len(row) + 1
            body.append(row)
        return body, number, row_chars


def _count_line_separators(text: str) -> int:
    if not any(separator in text for separator in LINE_SEPARATORS):
        return 0
    return sum(text.count(separator) for separator in LINE_SEPARATORS) - text.count(
        "\r\n"
    )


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
        before = 0
        while True:
            result = await _STATE.dict_reply(
                "files.image", {"entry": entry, "index": index, "before": before}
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
        return await albedo_check.run(paths)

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
            total = window.scan_read(source, end_line)
        if start_line > total:
            return Text(f"[{path} has {total} lines; nothing at line {start_line}]")
        requested = total if end_line is None else min(end_line, total)
        last = requested if last is None else min(last, requested)
        body, number, row_chars = window.format_numbered_rows()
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
        """Content search through ripgrep when it is installed, else pure Python.
        `path` may be one path or a list; `context=N` adds N lines around each
        match. A missing path raises. Ignore files and hidden files are skipped
        unless `ignored=True` / `hidden=True`; an empty result says what was
        searched and skipped. Await it: `await files.find(pattern)`."""
        if not 0 <= context <= 50:
            raise ValueError("0 <= context <= 50")
        query = _Query(
            pattern,
            glob,
            context,
            max_results,
            literal,
            case_sensitive,
            hidden,
            ignored,
        )
        return Search(
            "files.find",
            lambda: albedo_trace.noted("search", pattern, self._find(query, path)),
        )

    def ask(
        self,
        question: str,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]] = ".",
        *,
        glob: str | Sequence[str] | None = None,
        max_chars: int = 4000,
    ) -> Search[Text]:
        """The lines of the files under `path` that answer `question`, numbered
        like `read`. The files that hold most of its words are looked in, so
        use the names the code would use. One question a call: `parallel` asks
        several."""
        asked(question, max_chars)
        return Search(
            "files.ask",
            lambda: self._ask(question, path, glob=glob, max_chars=max_chars),
            "text",
        )

    async def _ask(
        self,
        question: str,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
        *,
        glob: str | Sequence[str] | None,
        max_chars: int,
    ) -> Text:
        targets = _targets(path)
        _require_roots(targets)
        _refuse_secrets(targets)
        best = await self._matching(question, targets, glob)
        texts = {
            name: lines for name in best[:ASK_FILES] if (lines := _text_lines(name))
        }
        if _STATE.host is None:
            raise RuntimeError("files is not set up")
        picked = await answer(_STATE.host, question, "files", texts, max_chars)
        blocks = [
            line
            for name, kept in picked.kept.items()
            for line in (f"## {name}", *shown(texts[name], kept))
        ]
        if not blocks:
            blocks.append(f"[nothing under {', '.join(map(str, targets))} matched]")
        else:
            blocks.append("[the files' own lines as they are now, best file first]")
        if picked.note:
            blocks.append(f"[{picked.note}]")
        return Text("\n".join(blocks))

    async def _matching(
        self, question: str, targets: list[Path], glob: str | Sequence[str] | None
    ) -> list[str]:
        """The files that hold the question's words, best match first."""
        flags = [part for value in _globs(glob) for part in ("-g", value)]
        roots = ["--", *map(str, targets)]
        status, listing, _ = await _run(["rg", *flags, "--files", *roots], whole=True)
        if status not in (0, 1):
            raise FilesError("failed", f"search failed with exit status {status}")
        counts = {
            name: Counter(stems(name))
            for name in listing.splitlines()
            if not _secret(name)
        }
        words = sorted(set(stems(question)))
        hits = await asyncio.gather(
            *(
                _run(
                    ["rg", *flags, "-c", "-H", "-i", "-F", "-e", word, *roots],
                    whole=True,
                )
                for word in words
            )
        )
        for word, (_, output, _) in zip(words, hits, strict=True):
            for line in output.splitlines():
                name, _, count = line.rpartition(":")
                if name in counts:
                    counts[name][word] += int(count)
        scores = dict(zip(counts, relevance(counts.values(), question), strict=True))
        return sorted((n for n in scores if scores[n] > 0), key=lambda n: -scores[n])

    @staticmethod
    def _rg_flags(query: _Query) -> list[str]:
        flags: list[str] = []
        if query.literal:
            flags.append("-F")
        if query.case_sensitive is True:
            flags.append("-s")
        elif query.case_sensitive is False:
            flags.append("-i")
        for value in _globs(query.glob):
            flags += ["-g", value]
        return flags

    @staticmethod
    def _parse_rg_output(
        output: str, max_results: int
    ) -> tuple[list[Match], int, bool]:
        results: list[Match] = []
        matched, searched = 0, 0
        for line in output.splitlines():
            try:
                event = json.loads(line)
            except ValueError:
                continue
            kind = event.get("type")
            if kind == "summary":
                searched = event["data"]["stats"]["searches"]
            if kind not in ("match", "context"):
                continue
            data = event["data"]
            if _secret(data["path"]["text"]):
                continue
            if kind == "match" and matched >= max_results:
                return results, searched, True
            results.append(
                Match(
                    data["path"]["text"],
                    data["line_number"],
                    data["lines"]["text"].rstrip("\r\n")[: LINE_WIDTH * 4],
                    context=kind == "context",
                )
            )
            matched += kind == "match"
        return results, searched, False

    async def _find(
        self,
        query: _Query,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
    ) -> Rows:
        targets = _targets(path)
        _require_roots(targets)
        _refuse_secrets(targets)
        if not shutil.which("rg"):
            return _fallback_find(query, targets)
        flags = self._rg_flags(query)
        visible = [
            "--hidden" if query.hidden else "--no-hidden",
            "--no-ignore" if query.ignored else "--ignore",
        ]

        def search(*extra: str) -> list[str]:
            return ["rg", *flags, *extra, "-e", query.pattern, "--", *map(str, targets)]

        context = ["-C", str(query.context)] if query.context else []
        status, output, clipped = await _run(search("--json", *visible, *context))
        results, searched, limit_hit = self._parse_rg_output(output, query.max_results)
        if limit_hit:
            return Rows(results, truncated=True)
        partial = status == 2 and searched > 0
        if status not in (0, 1) and not partial:
            raise FilesError("failed", f"search failed with exit status {status}")
        if results:
            return Rows(results, truncated=clipped or partial)
        withheld: list[str] = []
        if query.skipped:
            _, listing, _ = await _run(search("-l", "--hidden", "--no-ignore"))
            withheld = listing.splitlines()[:WITHHELD]
        note = _empty_note(query, targets, searched, withheld)
        if partial:
            note += "; some files could not be searched"
        return Rows(truncated=clipped or partial, note=note)

    def paths(
        self,
        pattern: str | None = None,
        path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]] = ".",
        *,
        glob: str | Sequence[str] | None = None,
        max_results: int = 100,
        hidden: bool = False,
    ) -> Search[Rows]:
        """File names, not contents; the same ripgrep-or-Python split. A pattern
        with *, ? or [ is a glob over names, or over the path from the search
        root when it has a /; other text matches anywhere in the path.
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
        targets = _targets(path)
        globs = _globs(glob)
        if not shutil.which("rg"):
            return _fallback_paths(pattern, targets, globs, max_results, hidden=hidden)
        flags = ["--files", "--color=never"]
        if hidden:
            flags.append("--hidden")
        for value in globs:
            flags += ["-g", value]
        _, output, clipped = await _run(["rg", *flags, "--", *map(str, targets)])
        matches = _name_matcher(pattern)
        # rg lists "./x" under ".", where a path from the root is just "x"
        listed = (line.removeprefix("./") for line in output.splitlines() if line)
        found = [line for line in listed if matches(line)]
        return Rows(found[:max_results], truncated=len(found) > max_results or clipped)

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
        _refuse_secrets([target])
        target = target.resolve()
        snapshot = _snapshot(target)
        content = _apply_edits(
            snapshot[0].decode("utf-8"), edits, line_hint=line_hint, path=path
        )
        _replace(target, snapshot, content.encode("utf-8"))
        albedo_check.record(Path(path).expanduser())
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
        albedo_check.record(target)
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


def _text_lines(name: str) -> list[str]:
    """A text file's lines, or none for one that is binary, large or gone."""
    try:
        if Path(name).stat().st_size > ASK_FILE_BYTES:
            return []
        data = Path(name).read_bytes()
    except OSError:
        return []
    return [] if b"\0" in data else data.decode("utf-8", "replace").splitlines()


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
    query: _Query, targets: list[Path], searched: int, withheld: list[str]
) -> str:
    """Why a search came back empty: where it looked, what it left out, and
    which skipped files would have matched."""
    roots = ", ".join(str(target.resolve()) for target in targets)
    outside = [f"files outside glob {_globs(query.glob)}"] if query.glob else []
    left_out = [*query.skipped, *outside]
    note = f"no matches for {query.pattern!r} in {roots}: {searched} files searched"
    if left_out:
        note += f"; skipped {', '.join(left_out)}"
    if withheld:
        note += (
            f"; it matches in skipped files ({', '.join(withheld)}): "
            "rerun with hidden=True and/or ignored=True"
        )
    return note


def _fallback_find(query: _Query, targets: list[Path]) -> Rows:
    rows, searched = _fallback_scan(query, targets)
    if rows:
        return rows
    withheld = []
    if query.skipped:
        everything, _ = _fallback_scan(
            replace(query, context=0, max_results=WITHHELD, hidden=True, ignored=True),
            targets,
        )
        withheld = [match.path for match in everything]
    return Rows(note=_empty_note(query, targets, searched, withheld))


def _collect_file_matches(
    file: Path,
    lines: list[str],
    matcher: re.Pattern[str],
    *,
    context: int,
    remaining: int,
    results: list[Match],
) -> tuple[int, bool]:
    hits = [number for number, line in enumerate(lines, 1) if matcher.search(line)]
    hit = set(hits)
    shown = 0
    added = 0
    for number in hits:
        if added >= remaining:
            return added, True
        for around in range(
            max(number - context, shown + 1),
            min(number + context, len(lines)) + 1,
        ):
            results.append(
                Match(
                    str(file),
                    around,
                    lines[around - 1][: LINE_WIDTH * 4],
                    context=around not in hit,
                )
            )
            shown = around
        added += 1
    return added, False


def _fallback_scan(query: _Query, targets: list[Path]) -> tuple[Rows, int]:
    flags = 0 if query.case_sensitive else re.IGNORECASE
    pattern = re.escape(query.pattern) if query.literal else query.pattern
    matcher = re.compile(pattern, flags)
    globs = _globs(query.glob)
    results: list[Match] = []
    matched, searched = 0, 0
    for target in targets:
        for file in _walk(target, hidden=query.hidden, ignored=query.ignored):
            if not _globbed(file, globs) or _secret(file):
                continue
            try:
                lines = file.read_text(errors="replace").splitlines()
            except OSError:
                continue
            searched += 1
            added, truncated = _collect_file_matches(
                file,
                lines,
                matcher,
                context=query.context,
                remaining=query.max_results - matched,
                results=results,
            )
            matched += added
            if truncated:
                return Rows(results, truncated=True), searched
    return Rows(results), searched


def _targets(
    path: str | os.PathLike[str] | Sequence[str | os.PathLike[str]],
) -> list[Path]:
    items = [path] if isinstance(path, (str, os.PathLike)) else path
    return [Path(item).expanduser() for item in items]


def _globs(glob: str | Sequence[str] | None) -> list[str]:
    return [glob] if isinstance(glob, str) else list(glob or [])


def _glob_candidates(file: Path) -> list[Path]:
    candidates = [file]
    if file.is_absolute():
        try:
            cwd = Path.cwd()
        except OSError:
            cwd = None
        if cwd is not None and file.is_relative_to(cwd):
            candidates.append(file.relative_to(cwd))
    return candidates


def _matches_glob_pattern(file: Path, candidates: list[Path], value: str) -> bool:
    pattern = value.removeprefix("./")
    if "/" not in pattern:
        return PurePosixPath(file.name).full_match(pattern)
    for candidate in candidates:
        posix = candidate.as_posix().removeprefix("./")
        subject = (
            f"/{posix}"
            if pattern.startswith("/") and not candidate.is_absolute()
            else posix
        )
        if PurePosixPath(subject).full_match(pattern):
            return True
    return False


def _globbed(file: Path, globs: list[str]) -> bool:
    """True when there is no glob, or one matches the path or the file name."""
    if not globs:
        return True
    candidates = _glob_candidates(file)
    return any(_matches_glob_pattern(file, candidates, value) for value in globs)


def _name_matcher(pattern: str | None) -> Callable[[str], bool]:
    """A pattern with *, ? or [ is a glob over the file name (or the whole path
    when it has a /); anything else matches as case-insensitive text anywhere
    in the path, so "*.md" and "readme" both mean what they look like."""
    if not pattern:
        return lambda _path: True
    folded = pattern.lower().removeprefix("./")
    if any(char in pattern for char in "*?["):
        return lambda path: fnmatch.fnmatch(
            (path if "/" in pattern else Path(path).name).lower(), folded
        )
    return lambda path: folded in path.lower()


def _fallback_paths(
    pattern: str | None,
    targets: list[Path],
    globs: list[str],
    max_results: int,
    *,
    hidden: bool,
) -> Rows:
    matches = _name_matcher(pattern)
    found = [
        str(file)
        for target in targets
        for file in _walk(target, hidden=hidden, ignored=False)
        if _globbed(file, globs) and matches(str(file))
    ]
    return Rows(found[:max_results], truncated=len(found) > max_results)


def _walk(path: Path, *, hidden: bool, ignored: bool) -> Iterator[Path]:
    """Files under `path` as ripgrep would search them without ripgrep: hidden
    names and, unless `ignored`, what each directory's .gitignore and .ignore
    leave out (plain patterns; negations are not supported)."""
    if path.is_file():
        yield path
        return
    # ripgrep also honours the ignore files of the directories above the root.
    rules: dict[Path, list[tuple[Path, str, bool]]] = {
        path.parent: [
            rule
            for ancestor in reversed(path.absolute().parents)
            for rule in _ignore_rules(ancestor)
        ]
    }
    for root, directories, names in os.walk(path):
        root_path = Path(root)
        kept = names
        if not hidden:
            directories[:] = [name for name in directories if not name.startswith(".")]
            kept = [name for name in kept if not name.startswith(".")]
        if not ignored:
            rules[root_path] = rules[root_path.parent] + _ignore_rules(root_path)
            directories[:] = [
                name
                for name in directories
                if not _ignores(rules[root_path], root_path / name, directory=True)
            ]
            kept = [
                name
                for name in kept
                if not _ignores(rules[root_path], root_path / name, directory=False)
            ]
        for name in sorted(kept):
            yield root_path / name


def _ignore_rules(directory: Path) -> list[tuple[Path, str, bool]]:
    """(base, pattern, directories only) for each rule in a directory's
    .gitignore and .ignore."""
    found: list[tuple[Path, str, bool]] = []
    for source in (".gitignore", ".ignore"):
        try:
            lines = (directory / source).read_text(errors="replace").splitlines()
        except OSError:
            continue
        for line in lines:
            stripped = line.strip()
            if not stripped or stripped.startswith(("#", "!")):
                continue
            found.append((directory, stripped.rstrip("/"), stripped.endswith("/")))
    return found


def _ignores(
    rules: list[tuple[Path, str, bool]], path: Path, *, directory: bool
) -> bool:
    for base, pattern, directories_only in rules:
        if directories_only and not directory:
            continue
        relative = os.path.relpath(path, base)
        if "/" in pattern:
            if fnmatch.fnmatch(relative, pattern.lstrip("/")):
                return True
        elif fnmatch.fnmatch(path.name, pattern):
            return True
    return False


_MAX_EDIT_BYTES = 8 * 1024 * 1024


def _identity(found: os.stat_result) -> tuple[int, int, int, int, int]:
    mode = stat.S_IMODE(found.st_mode)
    return found.st_dev, found.st_ino, mode, found.st_size, found.st_mtime_ns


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
        if (identity := _identity(target.stat())) == _identity(before):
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
            body.append(f"... ({matched - preview} further matching lines)")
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
    return {"files": Files(), "FilesError": FilesError}
