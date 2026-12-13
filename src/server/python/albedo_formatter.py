"""Staged formatting for explicit checks of bounded workspace edits."""

import asyncio
import contextlib
import hashlib
import os
import re
import signal
import stat
from dataclasses import dataclass, field
from pathlib import Path
lazy import tempfile

MAX_FILES = 1024
MAX_BYTES = 16 * 1024 * 1024
MAX_OUTPUT = 16 * 1024
MAX_CONTEXT_FILES = 20000
_OVERFLOW_WRITES = (
    "formatter tracking exceeds 1024 files; finish pending files before further writes"
)


@dataclass(frozen=True)
class Postimage:
    digest: bytes
    identity: tuple[int, ...]


@dataclass
class _State:
    root: Path | None = None
    # Host-supplied configuration, validated where each key is read.
    config: dict[str, object] = field(default_factory=dict)  # noqa: AL026
    pending: dict[Path, Postimage | str] = field(default_factory=dict)
    overflow: str = ""
    versions: dict[Path, int] = field(default_factory=dict)
    generation: int = 0
    lock: asyncio.Lock | None = None


_STATE = _State()


def configure(config: dict[str, object], workspace: str | None = None) -> None:
    """Enable local tracking without adding a model-visible binding."""
    timeout = config.get("timeoutMs", 120000)
    if (
        isinstance(timeout, bool)
        or not isinstance(timeout, int)
        or not 0 < timeout <= 120000
    ):
        raise ValueError("formatter timeoutMs must be in 1..120000")
    _STATE.root = (Path(workspace) if workspace else Path.cwd()).resolve(strict=True)
    _STATE.config = config
    _STATE.pending.clear()
    _STATE.versions.clear()
    _STATE.generation = 0
    _STATE.overflow = ""
    _STATE.lock = asyncio.Lock()


def _timeout_ms() -> int:
    timeout = _STATE.config.get("timeoutMs", 120000)
    return timeout if isinstance(timeout, int) else 120000


def _canonical(path: Path) -> Path:
    resolved = path.resolve(strict=True)
    if _STATE.root is None or not resolved.is_relative_to(_STATE.root):
        raise ValueError(f"formatter path outside workspace: {path}")
    return resolved


def _read(path: Path, *, boundary: Path | None = None) -> tuple[bytes, Postimage]:
    resolved = _canonical(path) if boundary is None else path.resolve(strict=True)
    if resolved != path or (
        boundary is not None and not resolved.is_relative_to(boundary)
    ):
        raise ValueError(f"formatter path changed or became a symlink: {path}")
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(descriptor, "rb") as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or before.st_size > MAX_BYTES:
            raise ValueError(f"formatter requires regular file <=16MiB: {path}")
        data = stream.read(MAX_BYTES + 1)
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
        len(data) > MAX_BYTES
        or identity(before) != identity(after)
        or identity(after) != identity(path.stat())
    ):
        raise ValueError(f"formatter file changed while reading: {path}")
    return data, Postimage(hashlib.sha256(data).digest(), identity(after))


def _next_generation() -> int:
    _STATE.generation += 1
    return _STATE.generation


def record(path: str | Path) -> None:
    """Remember the postimage, not a command to run after each write."""
    if _STATE.root is None:
        return
    # Lexically absolute, so a symlink inside the workspace still counts.
    target = Path(os.path.normpath(Path.cwd() / Path(path).expanduser()))
    if not target.is_relative_to(_STATE.root):
        return
    pending = _STATE.pending
    try:
        target = _canonical(target)
        if target not in pending and len(pending) >= MAX_FILES:
            _STATE.overflow = _OVERFLOW_WRITES
            return
        _STATE.versions[target] = _next_generation()
        pending[target] = _read(target)[1]
    except (OSError, ValueError) as error:
        if target in pending or len(pending) < MAX_FILES:
            pending[target] = str(error)[:MAX_OUTPUT]
        else:
            _STATE.overflow = "formatter tracking exceeds 1024 files"


def _argv(value: object) -> list[str]:
    if (
        not isinstance(value, list)
        or not value
        or not all(isinstance(x, str) and x and "\x00" not in x for x in value)
    ):
        raise ValueError("formatter command must be a nonempty argv list")
    return [str(item) for item in value]


def _commands(
    path: Path, staged: Path, context: Path | None = None, *, project_only: bool = False
) -> list[tuple[list[str], Path]]:
    root = _STATE.root
    assert root is not None
    directory = path.parent
    while True:
        commands = _project_commands(directory, staged, context)
        if commands is not None:
            return commands
        if directory == root:
            break
        directory = directory.parent
    return [] if project_only else _file_commands(path, staged)


def _project_commands(
    directory: Path, staged: Path, context: Path | None
) -> list[tuple[list[str], Path]] | None:
    """The project formatter configured in `directory`, if it has one."""
    for name in ("treefmt.toml", ".treefmt.toml"):
        config = directory / name
        if config.is_file():
            return [_treefmt_command(config, directory, staged, context)]
    if (directory / "flake.nix").is_file():
        _canonical(directory / "flake.nix")
        command = _argv(_STATE.config.get("nix"))
        return [([*command, "fmt", "--", str(staged)], directory)]
    return None


def _treefmt_command(
    config: Path, directory: Path, staged: Path, context: Path | None
) -> tuple[list[str], Path]:
    root = _STATE.root
    assert root is not None
    _canonical(config)
    command = _argv(_STATE.config.get("treefmt"))
    config_file = context / config.relative_to(root) if context else config
    return (
        [
            *command,
            "--no-cache",
            "--config-file",
            str(config_file),
            "--tree-root",
            str(context or root),
            "--",
            str(staged),
        ],
        context / directory.relative_to(root) if context else directory,
    )


def _snapshot(destination: Path, paths: list[Path]) -> None:
    """Stage tracked targets; expose other project context through read-through
    links."""
    root = _STATE.root
    assert root is not None
    directories = _context_directories(root, paths)
    targets = set(paths)
    count = 0
    for directory in sorted(directories):
        target_directory = destination / directory.relative_to(root)
        target_directory.mkdir(parents=True, exist_ok=True)
        for source in directory.iterdir():
            if source in directories:
                continue
            count += 1
            if count > MAX_CONTEXT_FILES:
                raise ValueError("formatter project context exceeds 20000 entries")
            _stage_entry(
                source, target_directory / source.name, staged=source in targets
            )


def _context_directories(root: Path, paths: list[Path]) -> set[Path]:
    """The root and every directory between it and a target."""
    directories = {root}
    for path in paths:
        directory = path.parent
        while directory.is_relative_to(root):
            directories.add(directory)
            if directory == root:
                break
            directory = directory.parent
    return directories


def _stage_entry(source: Path, target: Path, *, staged: bool) -> None:
    """Copy a tracked target's postimage; link anything else read-through."""
    if staged:
        data, postimage = _read(source)
        target.write_bytes(data)
        target.chmod(stat.S_IMODE(postimage.identity[2]))
    else:
        target.symlink_to(source)


def _file_commands(path: Path, staged: Path) -> list[tuple[list[str], Path]]:
    chains = _STATE.config.get("chains")
    formatters = _STATE.config.get("formatters")
    names = chains.get(path.suffix, []) if isinstance(chains, dict) else []
    commands = []
    for name in names:
        match formatters.get(name) if isinstance(formatters, dict) else None:
            case dict() as formatter:
                command = _argv(formatter.get("command"))
                commands.append(([*command, str(staged)], path.parent))
            case _:
                raise ValueError(f"formatter chain refers to unknown formatter: {name}")
    return commands


class MissingFormatter(ValueError):
    pass


def _missing_formatter(output: str) -> bool:
    # Match Nix's absent-attribute diagnostic, never build/evaluation failures.
    return (
        re.search(
            r"error: flake '[^\n]+' does not provide attribute "
            r"(?:'packages\.[^'.]+\.formatter', "
            r"'legacyPackages\.[^'.]+\.formatter' or )?'formatter\.[^']+'(?:\n|$)",
            output,
        )
        is not None
    )


async def _run(
    argv: list[str], cwd: Path, *, nix_fmt: bool = False, tree_root: Path | None = None
) -> None:
    """Drain output in chunks; cancellation kills the complete process group."""
    spawn = asyncio.create_task(
        asyncio.create_subprocess_exec(
            *argv,
            cwd=cwd,
            env=(
                {**os.environ, "TREEFMT_WORKING_DIR": str(tree_root)}
                if tree_root is not None
                else None
            ),
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
            start_new_session=True,
        )
    )
    try:
        process = await asyncio.shield(spawn)
    except asyncio.CancelledError:
        process = await spawn
        _kill(process)
        # Do not capture unbounded output while reaping a cancelled spawn.
        if process.stdout is not None:
            while await process.stdout.read(4096):
                pass
        await process.wait()
        raise
    output = bytearray()

    async def drain() -> int:
        assert process.stdout is not None
        while chunk := await process.stdout.read(4096):
            output.extend(chunk[: max(0, MAX_OUTPUT - len(output))])
        return await process.wait()

    task = asyncio.create_task(drain())
    try:
        code = await asyncio.wait_for(asyncio.shield(task), _timeout_ms() / 1000)
    except BaseException:
        _kill(process)
        await process.wait()
        await task
        raise
    if code:
        diagnostic = output.decode(errors="replace")
        if nix_fmt and _missing_formatter(diagnostic):
            raise MissingFormatter(diagnostic)
        raise ValueError(f"formatter exited {code}: {diagnostic}")


def _kill(process: asyncio.subprocess.Process) -> None:
    with contextlib.suppress(ProcessLookupError):
        os.killpg(process.pid, signal.SIGKILL)


def _publish(path: Path, staged: Path, expected: Postimage) -> bool:
    data, _ = _read(staged, boundary=staged.parent)
    if _read(path)[1] != expected:
        raise ValueError(f"formatter refuses concurrent change: {path}")
    if hashlib.sha256(data).digest() == expected.digest:
        return False
    descriptor, name = tempfile.mkstemp(dir=path.parent, prefix=".albedo-publish-")
    temporary = Path(name)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            os.fchmod(stream.fileno(), stat.S_IMODE(expected.identity[2]))
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        if _read(path)[1] != expected:
            raise ValueError(f"formatter refuses concurrent change: {path}")
        Path(temporary).replace(path)
    finally:
        temporary.unlink(missing_ok=True)
    return True


def workspace() -> Path | None:
    return _STATE.root


def pending_paths() -> tuple[Path, ...]:
    return tuple(_STATE.pending)


def version(path: Path) -> int | None:
    """The generation the last recorded write of `path` got."""
    return _STATE.versions.get(path)


def settle(path: Path) -> None:
    """Forget a checked file's generation once it is no longer pending."""
    if path not in _STATE.pending:
        _STATE.versions.pop(path, None)


@dataclass
class _Batch:
    """What one finish() did, as its report names it."""

    details: bool
    changed: bool = False
    checked: list[str] = field(default_factory=list)
    unmatched: list[str] = field(default_factory=list)
    changed_paths: list[str] = field(default_factory=list)
    reconciled: list[str] = field(default_factory=list)
    snapshots: dict[Path, tuple[Postimage, int | None]] = field(default_factory=dict)

    def report(self, *, ok: bool, error: str = "") -> dict[str, object]:
        result: dict[str, object] = {"ok": ok, "error": error, "changed": self.changed}
        if self.details:
            result.update(
                checked=self.checked,
                unmatched=self.unmatched,
                changed_paths=self.changed_paths,
                reconciled=self.reconciled,
                _snapshots=self.snapshots,
            )
        return result


def _postimage(entry: Postimage | str) -> Postimage:
    """A tracked postimage; a recorded failure is raised as the batch's error."""
    if isinstance(entry, Postimage):
        return entry
    raise ValueError(entry)


async def _apply(
    command: tuple[list[str], Path],
    *,
    path: Path,
    staged: Path,
    original: bytes,
    context: Path | None,
) -> None:
    """Run one command on the staged copy; a flake without a formatter falls
    back to the file's own formatter chain."""
    argv, cwd = command
    nix = _argv_or_empty(_STATE.config.get("nix"))
    nix_fmt = argv == [*nix, "fmt", "--", str(staged)]
    try:
        await _run(argv, cwd, nix_fmt=nix_fmt, tree_root=context if nix_fmt else None)
    except MissingFormatter:
        # An absent flake formatter is not a formatter failure.
        _restore(staged, original)
        for fallback, fallback_cwd in _file_commands(path, staged):
            await _run(fallback, fallback_cwd)


def _restore(staged: Path, original: bytes) -> None:
    _read(staged, boundary=staged.parent)
    staged.write_bytes(original)


def _stage(
    staged: Path, original: bytes, expected: Postimage, context: Path | None
) -> None:
    if context is not None:
        _read(staged, boundary=context)
    staged.write_bytes(original)
    staged.chmod(stat.S_IMODE(expected.identity[2]))


def _argv_or_empty(value: object) -> list[str]:
    return [str(item) for item in value] if isinstance(value, list) else []


@dataclass(frozen=True)
class _Work:
    path: Path
    expected: Postimage
    generation: int | None
    original: bytes


async def _format(
    batch: _Batch, work: _Work, staged: Path, context: Path | None
) -> None:
    """Format `path` on its staged copy, then publish it unless it changed."""
    path, expected, generation = work.path, work.expected, work.generation
    _stage(staged, work.original, expected, context)
    commands = _commands(path, staged, context)
    for command in commands:
        await _apply(
            command, path=path, staged=staged, original=work.original, context=context
        )
    # A write during the await must not be confused with this snapshot.
    if _STATE.pending.get(path) != expected or _STATE.versions.get(path) != generation:
        raise ValueError(f"formatter file edited during check: {path}")
    if commands:
        if _publish(path, staged, expected):
            batch.changed = True
            batch.changed_paths.append(str(path))
    elif _read(path)[1] != expected:
        raise ValueError(f"formatter refuses concurrent change: {path}")
    batch.snapshots[path] = (_read(path)[1], generation)
    (batch.checked if commands else batch.unmatched).append(str(path))
    del _STATE.pending[path]
    if not batch.details:
        _STATE.versions.pop(path, None)


def _adopt(batch: _Batch, selected: set[Path]) -> None:
    """Enroll the selected files, reporting those changed since tracking."""
    pending = _STATE.pending
    for path in sorted(selected):
        current = _read(path)[1]
        if path in pending and pending[path] != current:
            batch.reconciled.append(str(path))
        record(path)


def _job(path: Path, entry: Postimage | str, generation: int | None) -> _Work:
    """Format work for a file whose disk state still matches its postimage."""
    expected = _postimage(entry)
    original, current = _read(path)
    if current != expected:
        raise ValueError(f"formatter refuses concurrent change: {path}")
    return _Work(path, expected, generation, original)


async def _batch(batch: _Batch, paths: set[Path] | None, *, adopt: bool) -> None:
    root = _STATE.root
    assert root is not None
    pending = _STATE.pending
    if _STATE.overflow:
        raise ValueError(_STATE.overflow)
    selected = set(pending) if paths is None else paths
    if len(set(pending) | selected) > MAX_FILES:
        raise ValueError("formatter tracking capacity exceeded before enrollment")
    if adopt:
        _adopt(batch, selected)
    work = [
        (path, expected, _STATE.versions.get(path))
        for path, expected in list(pending.items())
        if path in selected
    ]
    with tempfile.TemporaryDirectory(prefix="albedo-project-format-") as project:
        project_context = None
        for path, entry, generation in work:
            job = _job(path, entry, generation)
            if _commands(path, path, project_only=True):
                if project_context is None:
                    project_context = Path(project) / "workspace"
                    _snapshot(project_context, [item[0] for item in work])
                staged = project_context / path.relative_to(root)
                await _format(batch, job, staged, project_context)
                continue
            with tempfile.TemporaryDirectory(
                dir=path.parent, prefix="albedo-format-"
            ) as directory:
                await _format(batch, job, Path(directory) / path.name, None)


async def finish(
    paths: set[Path] | None = None, *, adopt: bool = False, details: bool = False
) -> dict[str, object]:
    """Format staged copies, revalidate postimages, then atomically publish."""
    batch = _Batch(details)
    if _STATE.root is None:
        return batch.report(ok=True)
    assert _STATE.lock is not None
    async with _STATE.lock:
        try:
            async with asyncio.timeout(min(_timeout_ms(), 45000) / 1000):
                await _batch(batch, paths, adopt=adopt)
        except (TimeoutError, OSError, ValueError) as error:
            message = str(error) or "formatter timed out"
            return batch.report(ok=False, error=message[:MAX_OUTPUT])
        return batch.report(ok=True)
