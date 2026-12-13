"""The update-upstream.py module and a fake update run for its tests."""

import contextlib
import io
import json
import re
import tomllib
from pathlib import Path
from typing import Any
from unittest.mock import patch

from suite_paths import load_script

updater = load_script("updater", "ALBEDO_UPDATER", "scripts/update-upstream.py")

IDENTITIES = [{"rev": char * 40, "narHash": f"sha256-{char}"} for char in ("a", "b")]

# The suite's tack lock; a run moves the albedo pin to "d" * 40.
LOCK = {
    "$declared": {
        "albedo": "git+https://example.invalid/albedo",
        "nixpkgs": "github:NixOS/nixpkgs",
    },
    "albedo": {
        "type": "git",
        "url": "https://example.invalid/albedo",
        "rev": "c" * 40,
        "narHash": "sha256-c",
    },
    "nixpkgs": {"type": "github", "rev": "n" * 40, "narHash": "sha256-n"},
}


def prepare_suite(suite: Path, identity: dict[str, str]) -> None:
    """Pin ``identity`` and write the tack fixture into ``suite``."""
    (suite / "upstream/pin.json").write_text(json.dumps(identity))
    tack = suite / ".tack"
    tack.mkdir(exist_ok=True)
    (tack / "pins.toml").write_text(
        "[inputs.albedo]\n"
        'url = "git+https://example.invalid/albedo"\n'
        'group = "upstream"\n'
        f'frozen = "{identity["rev"]}"\n\n'
        "[inputs.nixpkgs]\n"
        'url = "github:NixOS/nixpkgs"\n'
        'group = "core"\n'
    )
    (tack / "pins.lock.json").write_text(json.dumps(LOCK))


def execute(
    suite: Path,
    old: Path,
    new: Path,
    report: Path,
    pinned: dict[str, str],
    candidate: dict[str, str],
    apply_conflicts: bool = False,
    rev: str | None = None,
) -> tuple[int, dict[str, Any]]:
    """Run ``updater.update`` from the ``pinned`` source in ``old`` to the
    ``candidate`` in ``new`` with no network, VCS or Nix, and return its exit
    status and report."""

    def fake_run(*args: str, cwd: Path | None = None) -> str:
        if args[:2] in (("git", "status"), ("jj", "diff")):
            return ""
        if args[:3] == ("tack", "update", "albedo"):
            assert cwd is not None
            # The lock is updated in a copy without VCS metadata.
            assert not (Path(cwd) / ".jj").exists()
            root = Path(cwd)
            lock_path = root / ".tack/pins.lock.json"
            lock = json.loads(lock_path.read_text())
            pins = tomllib.loads((root / ".tack/pins.toml").read_text())
            url = pins["inputs"]["albedo"]["url"]
            match = re.search(r"[?&]rev=([0-9a-f]{40})", url)
            lock["albedo"]["rev"] = match.group(1) if match else "d" * 40
            lock["$declared"]["albedo"] = url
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
        status = updater.update(suite, rev, report, apply_conflicts=apply_conflicts)
    return status, json.loads(report.read_text())
