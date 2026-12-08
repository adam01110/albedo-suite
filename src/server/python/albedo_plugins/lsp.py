"""Local LSP binding and deferred diagnostics for successful files edits."""

import os
from dataclasses import dataclass
from pathlib import Path

from albedo_api import PythonApi
from albedo_lsp import Lsp


@dataclass
class _State:
    manager: Lsp | None = None


_STATE = _State()


def record(path: str | os.PathLike[str]) -> None:
    if _STATE.manager is not None:
        _STATE.manager.record(path)


def workspace() -> Path | None:
    return None if _STATE.manager is None else _STATE.manager.cwd


def pending_paths() -> tuple[Path, ...]:
    return () if _STATE.manager is None else tuple(_STATE.manager.pending)


def pending_versions() -> dict[Path, int]:
    return {} if _STATE.manager is None else dict(_STATE.manager.pending)


async def finish(
    paths: set[Path] | None = None, *, details: bool = False
) -> dict[str, object]:
    if _STATE.manager is None:
        return {"ok": True, "error": "", "feedback": ""}
    return await _STATE.manager.finish(paths, details=details)


async def setup(api: PythonApi) -> dict[str, object]:
    if os.environ.get("ALBEDO_REMOTE_TARGET"):
        return {}
    config = await api.host("lsp.config", {})
    if not isinstance(config, dict):
        raise TypeError("lsp.config must return an object")
    manager = _STATE.manager = Lsp(config)

    async def shutdown() -> None:
        if _STATE.manager is manager:
            _STATE.manager = None
        await manager.close()

    api.on_shutdown(shutdown)
    return {"lsp": manager}
