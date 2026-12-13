"""Read-only linting of tracked workspace files for explicit files.check() batches."""

import asyncio
import contextlib
import json
import os
import re
import signal
from dataclasses import dataclass, field
from pathlib import Path
lazy from urllib.parse import unquote, urlparse

MAX_FILES = 1024
MAX_OUTPUT = 4 * 1024 * 1024
MAX_FINDINGS = 200
MAX_ERROR = 16384
CONCURRENCY = 4
BATCH_SECONDS = 45
DEFAULT_ROOT_MARKERS = (".git", ".jj")
STDIN_NAMES = {"-", "stdin", "<stdin>", "/dev/stdin"}
GROUPS = {
    "path",
    "line",
    "column",
    "endLine",
    "endColumn",
    "severity",
    "code",
    "message",
}
SEVERITIES = {
    "e": "error",
    "err": "error",
    "error": "error",
    "fatal": "error",
    "w": "warning",
    "warn": "warning",
    "warning": "warning",
    "i": "info",
    "info": "info",
    "information": "info",
    "note": "info",
    "h": "hint",
    "hint": "hint",
    "none": "hint",
    "style": "hint",
}


type Finding = dict[str, str | int]


@dataclass(frozen=True)
class Linter:
    name: str
    command: tuple[str, ...]
    format: str
    pattern: re.Pattern[str] | None
    stdin: bool
    ignore_exit_code: bool
    root_markers: tuple[str, ...]


@dataclass
class _State:
    root: Path | None = None
    linters: dict[str, Linter] = field(default_factory=dict)
    chains: dict[str, tuple[str, ...]] = field(default_factory=dict)
    timeout: float = 30.0
    pending: dict[Path, int] = field(default_factory=dict)
    generation: int = 0
    overflow: bool = False
    lock: asyncio.Lock | None = None


_STATE = _State()


def _strings(value: object, what: str, *, empty: bool = False) -> tuple[str, ...]:
    if (
        not isinstance(value, list)
        or (not value and not empty)
        or not all(isinstance(x, str) and x and "\x00" not in x for x in value)
    ):
        raise ValueError(
            f"{what} must be a {'' if empty else 'nonempty '}list of strings"
        )
    return tuple(value)


def _linter(name: str, value: object) -> Linter:
    if not isinstance(value, dict):
        raise TypeError(f"linter {name} must be an object")
    unknown = set(value) - {
        "command",
        "format",
        "pattern",
        "stdin",
        "ignoreExitCode",
        "rootMarkers",
    }
    if unknown:
        raise ValueError(f"linter {name} has unknown keys: {sorted(unknown)}")
    kind = value.get("format", "regex")
    pattern = None
    if kind == "regex":
        raw = value.get("pattern")
        if not isinstance(raw, str):
            raise ValueError(f"linter {name} needs a pattern for regex output")
        try:
            pattern = re.compile(raw, re.MULTILINE)
        except re.error as error:
            raise ValueError(f"linter {name} pattern is invalid: {error}") from None
        groups = set(pattern.groupindex)
        if not {"line", "message"} <= groups or groups - GROUPS:
            raise ValueError(
                f"linter {name} pattern needs line and message groups "
                f"and may only name {sorted(GROUPS)}"
            )
    elif kind != "sarif":
        raise ValueError(f"linter {name} format must be regex or sarif")
    flags = {key: value.get(key, False) for key in ("stdin", "ignoreExitCode")}
    if not all(isinstance(flag, bool) for flag in flags.values()):
        raise ValueError(f"linter {name} stdin and ignoreExitCode must be booleans")
    return Linter(
        name,
        _strings(value.get("command"), f"linter {name} command"),
        kind,
        pattern,
        flags["stdin"],
        flags["ignoreExitCode"],
        _strings(
            value.get("rootMarkers", list(DEFAULT_ROOT_MARKERS)),
            f"linter {name} rootMarkers",
            empty=True,
        ),
    )


def configure(config: dict[str, object], workspace: str | None = None) -> None:
    """Validate linter declarations and enable local tracking."""
    timeout = config.get("timeoutMs", 30000)
    if (
        isinstance(timeout, bool)
        or not isinstance(timeout, int)
        or not 0 < timeout <= 45000
    ):
        raise ValueError("linter timeoutMs must be in 1..45000")
    linters = config.get("linters", {})
    chains = config.get("chains", {})
    if not isinstance(linters, dict) or not isinstance(chains, dict):
        raise TypeError("linter linters and chains must be objects")
    parsed = {name: _linter(name, value) for name, value in linters.items()}
    parsed_chains = {}
    for key, value in chains.items():
        names = _strings(value, f"linter chain {key}", empty=True)
        missing = [name for name in names if name not in parsed]
        if missing:
            raise ValueError(f"linter chain {key} refers to unknown linters: {missing}")
        parsed_chains[key] = names
    _STATE.root = (Path(workspace) if workspace else Path.cwd()).resolve(strict=True)
    _STATE.linters, _STATE.chains = parsed, parsed_chains
    _STATE.timeout = timeout / 1000
    _STATE.pending.clear()
    _STATE.generation = 0
    _STATE.overflow = False
    _STATE.lock = asyncio.Lock()


def workspace() -> Path | None:
    return _STATE.root


def pending_paths() -> tuple[Path, ...]:
    return tuple(_STATE.pending)


def pending_versions() -> dict[Path, int]:
    return dict(_STATE.pending)


def record(path: str | Path) -> None:
    """Queue an edit without running anything."""
    root = _STATE.root
    if root is None:
        return
    # Lexically absolute, so a symlink inside the workspace still counts.
    target = Path.cwd() / Path(path).expanduser()
    target = Path(os.path.normpath(target))
    if not target.is_relative_to(root):
        return
    resolved = target.resolve()
    # Keep workspace escapes visible to the batch validator.
    if resolved.is_relative_to(root):
        target = resolved
    if target not in _STATE.pending and len(_STATE.pending) >= MAX_FILES:
        _STATE.overflow = True
        return
    _STATE.generation += 1
    _STATE.pending[target] = _STATE.generation


def chain(path: Path) -> tuple[Linter, ...]:
    """Linters for an exact file name (such as Dockerfile) then its suffix."""
    names = dict.fromkeys(
        [
            *_STATE.chains.get(path.name, ()),
            *(_STATE.chains.get(path.suffix, ()) if path.suffix else ()),
        ]
    )
    return tuple(_STATE.linters[name] for name in names)


def _cwd(path: Path, markers: tuple[str, ...]) -> Path:
    root = _STATE.root
    assert root is not None
    directory = path.parent
    while directory.is_relative_to(root):
        if any((directory / marker).exists() for marker in markers):
            return directory
        if directory == root:
            break
        directory = directory.parent
    return root


def _identity(path: Path) -> tuple[int, ...]:
    info = path.stat()
    return (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)


async def _run(linter: Linter, path: Path, cwd: Path) -> tuple[int, str, str, bool]:
    """Bounded capture; cancellation and timeouts kill the whole process group."""
    data = await asyncio.to_thread(path.read_bytes) if linter.stdin else None
    spawn = asyncio.create_task(
        asyncio.create_subprocess_exec(
            *linter.command,
            *(() if linter.stdin else (str(path),)),
            cwd=cwd,
            stdin=asyncio.subprocess.PIPE
            if linter.stdin
            else asyncio.subprocess.DEVNULL,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            start_new_session=True,
        )
    )
    try:
        process = await asyncio.shield(spawn)
    except asyncio.CancelledError:
        process = await spawn
        _kill(process)
        await process.communicate()
        raise
    truncated = False

    async def drain(stream: asyncio.StreamReader | None) -> bytes:
        nonlocal truncated
        output = bytearray()
        assert stream is not None
        while chunk := await stream.read(65536):
            room = MAX_OUTPUT - len(output)
            truncated |= len(chunk) > room
            output.extend(chunk[: max(0, room)])
        return bytes(output)

    async def feed() -> None:
        if process.stdin is None:
            return
        try:
            process.stdin.write(data or b"")
            await process.stdin.drain()
        except BrokenPipeError, ConnectionResetError:
            pass
        finally:
            process.stdin.close()

    try:
        async with asyncio.timeout(_STATE.timeout):
            stdout, stderr, _ = await asyncio.gather(
                drain(process.stdout), drain(process.stderr), feed()
            )
            code = await process.wait()
    except BaseException:
        _kill(process)
        await process.wait()
        raise
    return (
        code,
        stdout.decode(errors="replace"),
        stderr.decode(errors="replace"),
        truncated,
    )


def _kill(process: asyncio.subprocess.Process) -> None:
    with contextlib.suppress(ProcessLookupError):
        os.killpg(process.pid, signal.SIGKILL)


def _int(value: object) -> int | None:
    try:
        number = int(str(value))
    except TypeError, ValueError:
        return None
    return number if number > 0 else None


def _finding(
    linter: Linter, path: Path, cwd: Path, reported: str | None, **fields: object
) -> Finding | None:
    """Attribute a finding to the target, dropping findings about other files."""
    root = _STATE.root
    assert root is not None
    if reported and reported not in STDIN_NAMES:
        location = Path(reported)
        if not location.is_absolute():
            location = cwd / location
        if Path(os.path.realpath(location)) != path:
            return None
    line = _int(fields.get("line"))
    message = str(fields.get("message") or "").strip()
    if line is None or not message:
        return None
    severity = str(fields.get("severity") or "warning").strip().lower()
    finding = {
        "path": path.relative_to(root).as_posix(),
        "line": line,
        "column": _int(fields.get("column")),
        "endLine": _int(fields.get("endLine")),
        "endColumn": _int(fields.get("endColumn")),
        "severity": SEVERITIES.get(severity, severity),
        "code": str(fields["code"]) if fields.get("code") else None,
        "message": message[:2000],
        "source": linter.name,
    }
    return {key: value for key, value in finding.items() if value is not None}


def _sarif_path(uri: object) -> str | None:
    if not isinstance(uri, str) or not uri:
        return None
    parsed = urlparse(uri)
    return unquote(parsed.path if parsed.scheme == "file" else uri)


def parse(
    linter: Linter, path: Path, cwd: Path, stdout: str, stderr: str
) -> tuple[int, list[Finding]]:
    """Return the raw result count and the findings that describe `path`."""
    if linter.format == "regex":
        return _parse_regex(linter, path, cwd, stdout + "\n" + stderr)
    if not stdout.strip():
        return 0, []
    return _parse_sarif(linter, path, cwd, stdout)


def _parse_regex(
    linter: Linter, path: Path, cwd: Path, output: str
) -> tuple[int, list[Finding]]:
    assert linter.pattern is not None
    raw = 0
    findings: list[Finding] = []
    for match in linter.pattern.finditer(output):
        raw += 1
        groups = match.groupdict()
        finding = _finding(linter, path, cwd, groups.pop("path", None), **groups)
        if finding is not None:
            findings.append(finding)
    return raw, findings


def _parse_sarif(
    linter: Linter, path: Path, cwd: Path, stdout: str
) -> tuple[int, list[Finding]]:
    document = json.loads(stdout)
    results = [
        result
        for run in document.get("runs") or []
        for result in run.get("results") or []
    ]
    findings: list[Finding] = []
    for result in results:
        location = ((result.get("locations") or [{}])[0] or {}).get(
            "physicalLocation"
        ) or {}
        region = location.get("region") or {}
        message = result.get("message") or {}
        finding = _finding(
            linter,
            path,
            cwd,
            _sarif_path((location.get("artifactLocation") or {}).get("uri")),
            line=region.get("startLine"),
            column=region.get("startColumn"),
            endLine=region.get("endLine"),
            endColumn=region.get("endColumn"),
            severity=result.get("level") or "warning",
            code=result.get("ruleId"),
            message=message.get("text") or message.get("markdown"),
        )
        if finding is not None:
            findings.append(finding)
    return len(results), findings


async def lint(linter: Linter, path: Path) -> list[Finding]:
    """Run one linter on one file; errors are failures, findings are results."""
    cwd = _cwd(path, linter.root_markers)
    code, stdout, stderr, truncated = await _run(linter, path, cwd)
    if truncated:
        raise ValueError(f"{linter.name} output exceeds {MAX_OUTPUT} bytes")
    try:
        raw, findings = parse(linter, path, cwd, stdout, stderr)
    except (ValueError, AttributeError, TypeError) as error:
        raise ValueError(
            f"{linter.name} output is not valid {linter.format}: {error}"
        ) from None
    # Linters exit nonzero when they report findings; silence plus failure is an error.
    if code < 0 or (code and not raw and not linter.ignore_exit_code):
        output = (stderr.strip() or stdout.strip())[-2000:]
        raise ValueError(f"{linter.name} exited {code}: {output}")
    return findings


async def _one(
    gate: asyncio.Semaphore, linter: Linter, path: Path
) -> list[Finding] | Exception:
    async with gate:
        try:
            return await lint(linter, path)
        except (OSError, ValueError, TimeoutError) as failure:
            return failure


def _failure(path: Path, error: str, linter: Linter | None = None) -> dict[str, str]:
    root = _STATE.root
    assert root is not None
    named = {} if linter is None else {"linter": linter.name}
    return {"path": path.relative_to(root).as_posix(), **named, "error": error}


@dataclass
class _Report:
    findings: list[Finding] = field(default_factory=list)
    failures: list[dict[str, str]] = field(default_factory=list)
    checked: list[str] = field(default_factory=list)
    unmatched: list[str] = field(default_factory=list)
    versions: dict[Path, int] = field(default_factory=dict)


def _collect(
    jobs: list[tuple[Path, Linter]],
    outcomes: list[list[Finding] | Exception],
    report: _Report,
) -> set[Path]:
    """Add each linter's findings or failure to `report`; return failed paths."""
    failed = set()
    for (path, linter), outcome in zip(jobs, outcomes, strict=True):
        if isinstance(outcome, BaseException):
            failed.add(path)
            message = (str(outcome) or "linter timed out")[:MAX_ERROR]
            report.failures.append(_failure(path, message, linter))
        else:
            report.findings.extend(outcome)
    return failed


async def _batch(paths: set[Path] | None, report: _Report) -> None:
    """Lint the selected pending files into `report`; files that failed or
    changed while their linters ran stay pending."""
    if _STATE.overflow:
        raise ValueError("linter tracking exceeds 1024 files")
    pending = _STATE.pending
    work = sorted(
        (path, version)
        for path, version in pending.items()
        if paths is None or path in paths
    )
    for path, version in work:
        if not chain(path):
            report.unmatched.append(str(path))
            report.versions[path] = version
            del pending[path]
    before = {path: _identity(path) for path, _ in work if path in pending}
    jobs = [
        (path, linter) for path, _ in work if path in before for linter in chain(path)
    ]
    gate = asyncio.Semaphore(CONCURRENCY)
    outcomes = await asyncio.gather(
        *(_one(gate, linter, path) for path, linter in jobs)
    )
    failed = _collect(jobs, outcomes, report)
    for path, version in work:
        if path not in before:
            continue
        if pending.get(path) != version or _identity(path) != before[path]:
            failed.add(path)
            report.failures.append(_failure(path, "file changed during linting"))
        if path not in failed:
            report.checked.append(str(path))
            report.versions[path] = version
            del pending[path]


async def finish(
    paths: set[Path] | None = None, *, details: bool = False
) -> dict[str, object]:
    """Lint selected pending files; failed and changed files stay pending."""
    report = _Report()
    error = ""
    if _STATE.root is None or _STATE.lock is None:
        return {"ok": True, "error": "", "findings": []}
    async with _STATE.lock:
        try:
            async with asyncio.timeout(BATCH_SECONDS):
                await _batch(paths, report)
        except (OSError, ValueError, TimeoutError) as failure:
            error = (str(failure) or "linting timed out")[:MAX_ERROR]
    findings, failures = report.findings, report.failures
    if failures and not error:
        error = "; ".join(
            f"{item['path']}: {item.get('linter', 'linter')}: {item['error']}"
            for item in failures
        )[:MAX_ERROR]
    result: dict[str, object] = {
        "ok": not error,
        "error": error,
        "findings": findings[:MAX_FINDINGS],
        "truncated": len(findings) > MAX_FINDINGS,
    }
    if details:
        result.update(
            checked=report.checked,
            unmatched=report.unmatched,
            failures=failures,
            _versions=report.versions,
        )
    return result
