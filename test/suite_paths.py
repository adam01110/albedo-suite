"""Where the suite's Python tests find the code under test.

``ALBEDO_PYTHON_SOURCE`` names the overlaid ``python/`` tree (upstream's
``python/`` with ``src/server/python`` copied over it); without it the
suite's own ``src/server/python`` is used. ``ALBEDO_UPSTREAM_SOURCE`` names a
pristine upstream checkout, whose ``test/hypothesis_profiles.py`` sets the
seed and budget convention for every property file.
"""

import importlib
import importlib.util
import os
import sys
from pathlib import Path
from types import ModuleType

ROOT = Path(__file__).resolve().parents[1]
PYTHON_SOURCE = Path(
    os.environ.get("ALBEDO_PYTHON_SOURCE") or ROOT / "src/server/python"
)


def use_python_source() -> Path:
    """Put the overlaid python/ tree first on the import path."""
    if str(PYTHON_SOURCE) not in sys.path:
        sys.path.insert(0, str(PYTHON_SOURCE))
    # albedo_api puts upstream's runtime/ and bindings/ roots on the path.
    importlib.import_module("albedo_api")
    return PYTHON_SOURCE


def load_script(name: str, variable: str, relative: str) -> ModuleType:
    """Import a suite script by path; ``variable`` may name another copy."""
    path = Path(os.environ.get(variable) or ROOT / relative)
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def hypothesis_profiles() -> ModuleType:
    """Load upstream's gate and discovery hypothesis profiles.

    Import this before any ``@settings`` decorator runs, so explicit settings
    inherit the loaded profile.
    """
    upstream = os.environ.get("ALBEDO_UPSTREAM_SOURCE")
    if not upstream:
        raise RuntimeError(
            "ALBEDO_UPSTREAM_SOURCE must name a pristine upstream tree for its "
            "test/hypothesis_profiles.py, for example "
            "$(nix eval --raw .#albedo-defaults.upstream)"
        )
    tests = str(Path(upstream) / "test")
    if tests not in sys.path:
        sys.path.append(tests)
    return importlib.import_module("hypothesis_profiles")
