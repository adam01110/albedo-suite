"""The update-upstream.py module and a fake update run for its tests."""

import contextlib
import io
import json
from pathlib import Path
from typing import Any
from unittest.mock import patch

from suite_paths import load_script

updater = load_script("updater", "ALBEDO_UPDATER", "scripts/update-upstream.py")

IDENTITIES = [{"rev": char * 40, "narHash": f"sha256-{char}"} for char in ("a", "b")]

# The suite's flake.lock as the fixtures write it; a run moves the albedo
# input to "d" * 40.
LOCK = {
    "nodes": {
        "albedo": {
            "inputs": {},
            "locked": {"rev": "c" * 40},
            "original": {"url": "https://example.invalid/albedo"},
        },
        "nixpkgs": {"locked": {"rev": "fixed"}},
    }
}


def prepare_suite(suite: Path, identity: dict[str, str]) -> None:
    """Pin ``identity`` and write the fixture lock into ``suite``."""
    (suite / "upstream/pin.json").write_text(json.dumps(identity))
    (suite / "flake.lock").write_text(json.dumps(LOCK))


def execute(
    suite: Path,
    old: Path,
    new: Path,
    report: Path,
    pinned: dict[str, str],
    candidate: dict[str, str],
    apply_conflicts: bool = False,
) -> tuple[int, dict[str, Any]]:
    """Run ``updater.update`` from the ``pinned`` source in ``old`` to the
    ``candidate`` in ``new`` with no network, VCS or Nix, and return its exit
    status and report."""

    def fake_run(*args: str, cwd: Path | None = None) -> str:
        if args[:2] in (("git", "status"), ("jj", "diff")):
            return ""
        if args[:3] == ("nix", "flake", "update"):
            assert cwd is not None
            # The lock is updated in a copy without VCS metadata.
            assert not (Path(cwd) / ".jj").exists()
            lock_path = Path(cwd) / "flake.lock"
            lock = json.loads(lock_path.read_text())
            lock["nodes"]["albedo"]["locked"]["rev"] = "d" * 40
            lock_path.write_text(json.dumps(lock))
            return ""
        raise AssertionError(args)

    with (
        patch.object(
            updater,
            "source",
            side_effect=[(pinned, old)] + [(candidate, new)] * 4,
        ),
        patch.object(updater, "run", side_effect=fake_run),
        contextlib.redirect_stdout(io.StringIO()),
    ):
        status = updater.update(suite, None, report, apply_conflicts=apply_conflicts)
    return status, json.loads(report.read_text())
