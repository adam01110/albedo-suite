"""Private linter setup; it exports no model namespace bindings."""

import os

import albedo_check
import albedo_linter
from albedo_api import PythonApi

# A loaded plugin tracks files edits for files.check.
albedo_check.CHECKERS.linting = albedo_linter


async def setup(api: PythonApi) -> dict[str, object]:
    if os.environ.get("ALBEDO_REMOTE_TARGET"):
        return {}
    config = await api.host("linter.config", {})
    if not isinstance(config, dict):
        raise TypeError("linter.config must return an object")
    albedo_linter.configure(config)
    return {}
