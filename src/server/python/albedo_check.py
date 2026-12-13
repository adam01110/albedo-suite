"""`files.check`: one explicit formatting, diagnostics and linting batch.

The optional formatter, LSP and linter plugins register their edit trackers
here when imported; files edits are recorded with each registered tracker.
Retiring a checker removes its plugin and registration only.
"""

import asyncio
import hashlib
import os
import stat
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol

CHECK_LIMIT = 1024
CHECK_BYTES = 16 * 1024 * 1024


class Checker(Protocol):
    """An edit tracker: which local files changed since they were checked."""

    def workspace(self) -> Path | None: ...

    def record(self, path: Path) -> None: ...

    def pending_paths(self) -> tuple[Path, ...]: ...


class Formatter(Checker, Protocol):
    """The formatting stage, which publishes new file generations."""

    def version(self, path: Path) -> int | None: ...

    def settle(self, path: Path) -> None: ...

    # The stage report, with private snapshot fields read by the batch.
    async def finish(
        self, paths: set[Path] | None = None, *, adopt: bool, details: bool
    ) -> dict[str, Any]: ...  # noqa: AL021


class Reader(Checker, Protocol):
    """A stage that only reads the snapshot formatting published."""

    def pending_versions(self) -> dict[Path, int]: ...

    # The stage report, with private version fields read by the batch.
    async def finish(
        self, paths: set[Path] | None = None, *, details: bool
    ) -> dict[str, Any]: ...  # noqa: AL021


@dataclass
class Checkers:
    """The trackers registered by the loaded checker plugins."""

    formatting: Formatter | None = None
    diagnostics: Reader | None = None
    linting: Reader | None = None


CHECKERS = Checkers()


def record(path: Path) -> None:
    """Mark a written file pending for every registered checker."""
    for checker in (CHECKERS.formatting, CHECKERS.linting, CHECKERS.diagnostics):
        if checker is not None:
            checker.record(path)


def _image(path: Path) -> tuple[bytes, tuple[int, ...]]:
    if path.resolve(strict=True) != path:
        raise ValueError(f"check refuses a symlink: {path}")
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(descriptor, "rb") as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or before.st_size > CHECK_BYTES:
            raise ValueError(f"check requires a regular file <=16MiB: {path}")
        data = stream.read(CHECK_BYTES + 1)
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
        len(data) > CHECK_BYTES
        or identity(before) != identity(after)
        or identity(after) != identity(path.stat())
    ):
        raise ValueError(f"check file changed while reading: {path}")
    return hashlib.sha256(data).digest(), identity(after)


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


def _local_checkers() -> tuple[Formatter | None, Reader | None, Reader | None]:
    """The registered formatter, LSP and linter that have a workspace."""
    return (
        _local(CHECKERS.formatting),
        _local(CHECKERS.diagnostics),
        _local(CHECKERS.linting),
    )


def _local[C: Checker](checker: C | None) -> C | None:
    return None if checker is None or checker.workspace() is None else checker


def _check_paths(paths: object, root: Path, checkers: list[Checker]) -> set[Path]:
    """The pending paths, or the explicit ones, each an in-workspace regular
    file without symlinks."""
    if paths is None:
        selected = set().union(*(stage.pending_paths() for stage in checkers))
    else:
        selected = _explicit_check_paths(paths, root)
    if len(selected) > CHECK_LIMIT:
        raise ValueError(f"files.check is limited to {CHECK_LIMIT} paths")
    for path in selected:
        _require_check_file(path, root)
    return selected


def _explicit_check_paths(paths: object, root: Path) -> set[Path]:
    raw = [paths] if isinstance(paths, (str, Path)) else paths
    if not isinstance(raw, Sequence) or len(raw) > CHECK_LIMIT:
        raise ValueError(
            f"paths must be a path or sequence of at most {CHECK_LIMIT} paths"
        )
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
        formatter: Formatter | None,
        lsp: Reader | None,
        linter: Reader | None,
    ) -> None:
        self.result = result
        self.formatter, self.lsp, self.linter = formatter, lsp, linter
        self.stages: tuple[tuple[str, Checker | None], ...] = (
            ("formatting", formatter),
            ("diagnostics", lsp),
            ("linting", linter),
        )
        self.checkers: list[Checker] = [
            stage for _, stage in self.stages if stage is not None
        ]
        self.images: dict[Path, tuple[bytes, tuple[int, ...]]] = {}
        self.format_versions: dict[Path, int | None] = {}
        self.diagnostic_versions: dict[Path, int] = {}
        self.lint_versions: dict[Path, int] = {}
        self.completed = False

    async def run(self, paths: object) -> None:
        roots = {stage.workspace() for stage in self.checkers}
        root = roots.pop() if len(roots) == 1 else None
        if root is None:
            raise ValueError("configured checkers use different workspaces")
        selected = _check_paths(paths, root, self.checkers)
        for name, stage in (
            ("formatter", self.formatter),
            ("LSP", self.lsp),
            ("linter", self.linter),
        ):
            if (
                stage is not None
                and len(set(stage.pending_paths()) | selected) > CHECK_LIMIT
            ):
                raise ValueError(
                    f"{name} tracking capacity exceeded; "
                    "check existing pending paths before enrolling more"
                )
        self.images = {path: _image(path) for path in selected}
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
            if _image(path) != expected:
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
                record(path)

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
                record(path)
        if self.formatter is not None:
            for path in self.images:
                self.formatter.settle(path)
        self.result["pending"] = {
            name: list(map(str, stage.pending_paths()))
            for name, stage in self.stages
            if stage is not None
        }


async def run(
    paths: str | Path | Sequence[str | Path] | None = None,
) -> dict[str, object]:
    """The `files.check` report; see its docstring."""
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
