#!/usr/bin/env python3
"""Stage a pinned upstream Albedo update and merge the sparse overlay.

Conflicts are never written unless --apply-conflicts is given; then every other
step of the update is applied and the conflicted files carry diff3 markers.
"""

import argparse
import collections
import dataclasses
import difflib
import filecmp
import hashlib
import json
import re
import shutil
import subprocess
import sys
import tempfile
import tomllib
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parents[1]


def run(*args: str, cwd: Path | None = None) -> str:
    return subprocess.check_output(  # noqa: S603  # argv lists built in this script
        args, cwd=cwd, text=True
    ).strip()


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def files(root: Path) -> list[str]:
    return sorted(
        p.relative_to(root).as_posix()
        for p in root.rglob("*")
        if (not p.is_dir() or p.is_symlink())
        and "__pycache__" not in p.relative_to(root).parts
        and p.suffix != ".pyc"
    )


def regular(path: Path) -> bool:
    return path.is_file() and not any(p.is_symlink() for p in (path, *path.parents))


@dataclasses.dataclass
class MergePlan:
    """What merging the overlay would write, and what needs review."""

    conflicts: dict[Path, bytes]
    no_delta: list[str]
    deleted: list[tuple[str, Path]]
    # Suite files whose upstream path vanished or now collides: path -> reference.
    set_aside: dict[Path, Path]
    # Upstream renames the overlay follows: old label -> new label.
    renamed: dict[str, str]
    # Upstream Gleam modules that moved: old module path -> new module path.
    modules: dict[bytes, bytes]
    # A None content deletes the file.
    writes: dict[Path, bytes | None] = dataclasses.field(default_factory=dict)
    merged: list[str] = dataclasses.field(default_factory=list)
    unresolved: list[str] = dataclasses.field(default_factory=list)


def read_baseline(manifest: Path) -> dict[str, str]:
    baseline = {}
    for line in manifest.read_text().splitlines():
        checksum, name = line.split("  ", 1)
        if name.startswith("/") or ".." in Path(name).parts:
            raise ValueError(f"unsafe baseline path: {name}")
        baseline[name] = checksum
    return baseline


def collides(theirs: Path, new: Path) -> bool:
    return (
        theirs.exists()
        or theirs.is_symlink()
        or any(
            p.is_symlink() or (p.exists() and not p.is_dir())
            for p in theirs.parents
            if p != new.parent
        )
    )


@dataclasses.dataclass(frozen=True)
class Replacement:
    """One suite file with its old and candidate upstream paths."""

    label: str
    ours: Path
    base: Path
    theirs: Path
    # Where the suite file belongs after the update; ours unless upstream moved it.
    target: Path


def plan_addition(plan: MergePlan, item: Replacement, new: Path) -> None:
    """A suite-only file: upstream must not have gained the same path."""
    label, ours, base, theirs = item.label, item.ours, item.base, item.theirs
    if base.exists() or base.is_symlink():
        plan.unresolved.append(
            f"{label}: missing old baseline; refusing to bless drift"
        )
    elif collides(theirs, new):
        plan.unresolved.append(f"{label}: upstream collides with suite-only addition")
        if regular(theirs):
            plan.set_aside[ours] = theirs


IMPORT = re.compile(rb"import ([a-z0-9_/]+)[^\n{]*(?:\{[^}]*\})?[^\n]*\n")
IMPORTS = re.compile(rb"(?m)(?:^" + IMPORT.pattern + rb")+")
# A Gleam module as Erlang code and `@external` attributes name it.
COMPILED = re.compile(rb"\b[a-z][a-z0-9_]*(?:@[a-z0-9_]+)+\b")


def moved_modules(renames: dict[str, str]) -> dict[bytes, bytes]:
    """The Gleam module paths upstream's file moves changed."""
    modules = {}
    for before, after in renames.items():
        names = [
            re.fullmatch(r"(?:.*/)?(?:src|test)/(.+)\.gleam", path)
            for path in (before, after)
        ]
        if names[0] and names[1] and names[0][1] != names[1][1]:
            modules[names[0][1].encode()] = names[1][1].encode()
    return modules


def move_references(source: bytes, modules: dict[bytes, bytes]) -> bytes:
    """Point imports and compiled names (`app@bus`) at moved modules, sorting each
    changed import block as gleam format does, so that only real edits are left to
    merge."""

    def block(match: re.Match[bytes]) -> bytes:
        found = [(m[1], m[0]) for m in IMPORT.finditer(match[0])]
        if not any(name in modules for name, _ in found):
            return match[0]
        moved = [
            (modules.get(name, name), line.replace(name, modules.get(name, name), 1))
            for name, line in found
        ]
        return b"".join(line for _, line in sorted(moved))

    def compiled(match: re.Match[bytes]) -> bytes:
        name = match[0].replace(b"@", b"/")
        return modules.get(name, name).replace(b"/", b"@")

    return COMPILED.sub(compiled, IMPORTS.sub(block, source))


def merge_file(
    ours: bytes, base: bytes, theirs: bytes
) -> subprocess.CompletedProcess[bytes]:
    """Git merge-file over contents, with the markers the review tools expect."""
    with tempfile.TemporaryDirectory(prefix="albedo-merge-") as directory:
        paths = [Path(directory) / name for name in ("ours", "base", "theirs")]
        for path, content in zip(paths, (ours, base, theirs), strict=True):
            path.write_bytes(content)
        return subprocess.run(  # noqa: S603  # fixed git argv over temporary files
            [  # noqa: S607  # git from the caller's PATH, as for the other tools
                "git",
                "merge-file",
                "-p",
                "--diff3",
                *("-L", "suite", "-L", "old-upstream", "-L", "new-upstream"),
                *map(str, paths),
            ],
            capture_output=True,
            check=False,
        )


def plan_merge(plan: MergePlan, item: Replacement) -> None:
    """Three-way merge one replacement whose upstream file changed."""
    label, ours, base, theirs = item.label, item.ours, item.base, item.theirs
    if base.read_bytes() == theirs.read_bytes():
        if ours.read_bytes() == theirs.read_bytes():
            plan.no_delta.append(label)
        if item.target != ours:
            plan.writes[item.target] = ours.read_bytes()
        return
    if any(b"\0" in p.read_bytes() for p in (base, ours, theirs)):
        plan.unresolved.append(f"{label}: binary change requires review")
        return
    contents = [ours.read_bytes(), base.read_bytes()]
    if ours.suffix == ".gleam":
        contents = [move_references(content, plan.modules) for content in contents]
    result = merge_file(*contents, theirs.read_bytes())
    if result.returncode:
        plan.unresolved.append(
            f"{label}: overlapping three-way conflict ({result.returncode}); "
            "compare old/ours/candidate"
        )
        if result.returncode > 0:
            plan.conflicts[item.target] = result.stdout
    else:
        plan.writes[item.target] = result.stdout
        plan.merged.append(label)
        if result.stdout == theirs.read_bytes():
            plan.no_delta.append(label)


def plan_file(
    plan: MergePlan, item: Replacement, new: Path, checksum: str | None
) -> bool:
    """Plan one suite file; True when its new upstream file joins the baseline."""
    label, ours, base, theirs = item.label, item.ours, item.base, item.theirs
    if not regular(ours):
        plan.unresolved.append(
            f"{label}: suite symlink or non-regular file needs review"
        )
        return False
    if checksum is None:
        plan_addition(plan, item, new)
        return False
    if not regular(base) or digest(base) != checksum:
        plan.unresolved.append(f"{label}: old pristine baseline mismatch")
        return False
    if not regular(theirs):
        plan.unresolved.append(
            f"{label}: upstream deletion, rename or type change; review destination/API"
        )
        plan.deleted.append((label, base))
        if not (theirs.exists() or theirs.is_symlink()):
            plan.set_aside[ours] = base
        return False
    if (base.stat().st_mode & 0o111) != (theirs.stat().st_mode & 0o111):
        plan.unresolved.append(f"{label}: upstream executable mode change")
        return False
    return True


def upstream_renames(old: Path, new: Path) -> dict[str, str]:
    """Moved upstream files by git's rename detection: old path -> new path.

    Moves that keep the file name may change a lot (imports of a reorganised
    tree); any other pairing needs a close match."""
    result = subprocess.run(  # noqa: S603  # fixed git argv over pristine trees
        [  # noqa: S607  # git from the caller's PATH, as for the other tools
            "git",
            "diff",
            "--no-index",
            "--no-ext-diff",
            "--name-status",
            "--diff-filter=R",
            "-z",
            "-M40%",
            "-l0",
            str(old),
            str(new),
        ],
        capture_output=True,
        check=False,
        text=True,
    )
    if result.returncode not in (0, 1):
        raise ValueError(f"git rename detection failed: {result.stderr.strip()}")
    fields = result.stdout.split("\0")[:-1]
    renames = {}
    for status, before, after in zip(*[iter(fields)] * 3, strict=True):
        source_name = Path(before).relative_to(old)
        target_name = Path(after).relative_to(new)
        if source_name.name == target_name.name or int(status[1:]) >= 80:
            renames[source_name.as_posix()] = target_name.as_posix()
    return renames


def follow_rename(
    item: Replacement, overlay: Path, new: Path, moved: str | None
) -> Replacement:
    """Point a replacement at the new path of its moved upstream file, unless the
    old path still exists or the suite already has a file at the new one."""
    if (
        moved is None
        or item.theirs.exists()
        or item.theirs.is_symlink()
        or not regular(new / moved)
        or collides(overlay / moved, overlay)
    ):
        return item
    return dataclasses.replace(item, theirs=new / moved, target=overlay / moved)


def plan_suite_references(plan: MergePlan, suite: Path) -> None:
    """Point suite-only sources and tests at the modules upstream moved."""
    handled = {*plan.writes, *plan.conflicts, *plan.set_aside}
    for root in (suite / "src", suite / "test"):
        for path in sorted(root.rglob("*")):
            if path.suffix not in {".erl", ".gleam"}:
                continue
            if path in handled or not regular(path):
                continue
            source = path.read_bytes()
            if (moved := move_references(source, plan.modules)) != source:
                plan.writes[path] = moved


def merge_overlay(
    suite: Path, old: Path, new: Path, details: dict[str, Any] | None = None
) -> tuple[dict[Path, bytes | None], list[str], list[str]]:
    """Plan every replacement before writing anything. Return writes and diagnostics.

    When given, details collects diff3 text for conflicts and replacements whose
    merged bytes equal the candidate upstream file (retirement candidates).
    """
    details = {} if details is None else details
    renames = upstream_renames(old, new)
    plan = MergePlan(
        modules=moved_modules(renames),
        conflicts=details.setdefault("conflicts", {}),
        no_delta=details.setdefault("noDelta", []),
        deleted=details.setdefault("deleted", []),
        set_aside=details.setdefault("setAside", {}),
        renamed=details.setdefault("renamed", {}),
    )
    manifests = {}
    for component in ("server", "client"):
        overlay = suite / "src" / component
        manifest = suite / "upstream" / f"{component}.sha256"
        baseline = read_baseline(manifest)
        names = files(overlay)
        plan.unresolved += [
            f"{component}/{name}: baseline has no suite replacement"
            for name in sorted(set(baseline) - set(names))
        ]
        hashes = []
        for name in names:
            item = Replacement(
                f"{component}/{name}",
                overlay / name,
                old / name,
                new / name,
                overlay / name,
            )
            if name in baseline:
                item = follow_rename(item, overlay, new, renames.get(name))
            if plan_file(plan, item, new, baseline.get(name)):
                target = item.target.relative_to(overlay).as_posix()
                hashes.append((target, digest(item.theirs)))
                plan_merge(plan, item)
                if item.target != item.ours:
                    plan.writes[item.ours] = None
                    plan.renamed[item.label] = f"{component}/{target}"
        manifests[manifest] = "".join(
            f"{checksum}  {name}\n" for name, checksum in sorted(hashes)
        ).encode()
    plan_suite_references(plan, suite)
    return plan.writes | manifests, plan.merged, plan.unresolved


def upstream_changes(old: Path, new: Path) -> dict[str, list[str]]:
    """Paths added, removed or modified between two pristine sources."""
    before, after = set(files(old)), set(files(new))
    modified = [
        name
        for name in sorted(before & after)
        if (old / name).is_symlink()
        or (new / name).is_symlink()
        or not filecmp.cmp(old / name, new / name, shallow=False)
    ]
    return {
        "added": sorted(after - before),
        "removed": sorted(before - after),
        "modified": modified,
    }


IDENTIFIER = re.compile(rb"[A-Za-z_][A-Za-z0-9_]{6,}")
SOURCE_SUFFIXES = {".erl", ".gleam", ".go", ".mjs", ".py", ".rs", ".ts"}


def rename_hints(
    deleted: list[tuple[str, Path]], new: Path, limit: int = 3, rare: int = 20
) -> dict[str, list[Any]]:
    """Rank candidate files by the share of a deleted file's rare identifiers they
    contain. Works across Erlang-to-Gleam ports where line similarity fails."""
    tokens = {
        name: set(IDENTIFIER.findall((new / name).read_bytes()))
        for name in files(new)
        if Path(name).suffix in SOURCE_SUFFIXES and regular(new / name)
    }
    frequency = collections.Counter(t for found in tokens.values() for t in found)
    hints = {}
    for label, base in deleted:
        wanted = {
            t for t in IDENTIFIER.findall(base.read_bytes()) if frequency[t] <= rare
        }
        if not wanted:
            continue
        ranked = sorted(
            (
                (len(wanted & found) / len(wanted), name)
                for name, found in tokens.items()
            ),
            reverse=True,
        )
        hints[label] = [
            [round(score, 2), name] for score, name in ranked[:limit] if score
        ]
    return hints


def port_patch(reference: Path, ours: Path, label: str) -> str:
    """The suite delta still to port, as a unified diff from its reference."""
    return "".join(
        difflib.unified_diff(
            reference.read_text(errors="replace").splitlines(keepends=True),
            ours.read_text(errors="replace").splitlines(keepends=True),
            f"upstream/{label}",
            f"suite/{label}",
        )
    )


def write_review(
    directory: Path,
    conflicts: dict[Path, bytes],
    root: Path,
    changes: dict[str, list[str]],
    set_aside: dict[Path, Path] | None = None,
) -> None:
    """Write conflict merges, set-aside suite files with their port patches, and
    the upstream change list outside the checkout."""
    shutil.rmtree(directory, ignore_errors=True)
    directory.mkdir(parents=True)
    for ours, reference in (set_aside or {}).items():
        name = ours.relative_to(root)
        target = directory / "set-aside" / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(ours, target)
        Path(f"{target}.patch").write_text(port_patch(reference, ours, name.as_posix()))
    for path, content in conflicts.items():
        target = directory / path.relative_to(root)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(content)
    (directory / "upstream-changes.txt").write_text(
        "".join(
            f"{kind[0].upper()} {name}\n"
            for kind in ("added", "removed", "modified")
            for name in changes[kind]
        )
    )


def source_expr(root: Path) -> str:
    # The tack-locked upstream flake, without evaluating the suite packages.
    return f"(import {json.dumps(str(root / '.tack'))} {{ }}).albedo"


def source(root: Path) -> tuple[dict[str, str], Path]:
    expr = source_expr(root)
    identity = json.loads(
        run(
            "nix",
            "eval",
            "--impure",
            "--json",
            "--expr",
            f"let s = {expr}; in {{ inherit (s) rev narHash; }}",
        )
    )
    if not re.fullmatch(r"[0-9a-f]{40}", identity["rev"]):
        raise ValueError("the Albedo tack pin must lock an exact 40-character revision")
    path = Path(run("nix", "eval", "--impure", "--raw", "--expr", f"({expr}).outPath"))
    actual = run("nix", "hash", "path", str(path))
    if actual != identity["narHash"]:
        raise ValueError(
            "realized source NAR hash differs from the locked Albedo tack pin"
        )
    return identity, path


def check_lock(old: dict[str, Any], new: dict[str, Any]) -> None:
    """Reject changes to every tack pin except the explicitly updated Albedo pin."""

    def other_pins(lock: dict[str, Any]) -> dict[str, Any]:
        return {name: node for name, node in lock.items() if name != "albedo"}

    if other_pins(old) != other_pins(new):
        raise ValueError("Albedo update changed unrelated tack pins")


def apply(writes: dict[Path, bytes | None]) -> None:
    """Rollback all files if applying the fully resolved plan fails.

    A None content deletes the file."""
    saved = {p: p.read_bytes() for p in writes if p.exists()}
    try:
        for path, content in writes.items():
            if content is None:
                path.unlink()
            else:
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(content)
    except BaseException:
        for path in writes:
            if path not in saved:
                path.unlink(missing_ok=True)
        for path, content in saved.items():
            path.write_bytes(content)
        raise


def sync_manifests(root: Path) -> int:
    """Rewrite both manifests for the current overlay, hashing pristine files
    of the already pinned source. Run after porting a
    suite change into another upstream file or retiring a replacement."""
    pin = json.loads((root / "upstream/pin.json").read_text())
    identity, pristine = source(root)
    if any(pin[k] != identity[k] for k in ("rev", "narHash")):
        raise ValueError("current pin does not match the locked Albedo tack pin")
    writes = {}
    for component in ("server", "client"):
        writes[root / "upstream" / f"{component}.sha256"] = "".join(
            f"{digest(pristine / name)}  {name}\n"
            for name in files(root / "src" / component)
            if regular(pristine / name)
        ).encode()
    apply(writes)
    return 0


def attribution(
    root: Path, candidate: Path, old: dict[str, str], new: dict[str, str]
) -> dict[Path, bytes]:
    """The retained copies of upstream's notices (`LICENSES/albedo-<name>`) and the
    revision the suite's own notices name. Copies upstream dropped are kept."""
    notices = root / "THIRD_PARTY_NOTICES.md"
    writes = {
        copy: (candidate / name).read_bytes()
        for copy in sorted((root / "LICENSES").glob("albedo-*"))
        if regular(candidate / (name := copy.name.removeprefix("albedo-")))
    }
    if notices.exists():
        named = notices.read_text().replace(old["rev"], new["rev"])
        writes[notices] = named.encode()
    return writes


def require_clean(root: Path) -> None:
    if (root / ".jj").exists():
        dirty = run("jj", "diff", "--summary", cwd=root)
    else:
        dirty = run(
            "git", "status", "--porcelain", "--untracked-files=normal", cwd=root
        )
    if dirty:
        raise ValueError("working copy must be clean; preserve existing changes first")


def set_albedo_pin(
    config: str, *, url: str | None = None, frozen: str | None = None
) -> str:
    """Change only the URL or frozen revision in the top-level Albedo pin."""
    section = re.compile(r"(?ms)(^\[inputs\.albedo\]\s*\n)(.*?)(?=^\[|\Z)")
    match = section.search(config)
    if match is None or section.search(config, match.end()) is not None:
        raise ValueError("pins.toml must contain exactly one [inputs.albedo] section")
    body = match.group(2)
    if url is not None:
        body, count = re.subn(r'(?m)^url = "[^"\n]+"$', f'url = "{url}"', body, count=1)
        if count != 1:
            raise ValueError("Albedo pin must contain exactly one url")
    if frozen is not None:
        body, count = re.subn(
            r'(?m)^frozen = "[0-9a-f]{40}"$', f'frozen = "{frozen}"', body, count=1
        )
        if count != 1:
            raise ValueError(
                "Albedo pin must contain exactly one 40-character frozen revision"
            )
    return config[: match.start(2)] + body + config[match.end(2) :]


def stage_lock(
    root: Path, stage: Path, rev: str | None, old_lock: dict[str, Any]
) -> tuple[dict[str, Any], bytes]:
    """Copy the checkout and update only its tack-locked Albedo source."""
    shutil.copytree(
        root,
        stage,
        ignore=shutil.ignore_patterns(
            ".git",
            ".jj",
            ".workspaces",
            ".direnv",
            ".hypothesis",
            ".pytest_cache",
            "result*",
            "__pycache__",
        ),
    )
    pins_path = stage / ".tack/pins.toml"
    original_pins = pins_path.read_text()
    if rev:
        if not re.fullmatch(r"[0-9a-f]{40}", rev):
            raise ValueError("--rev must be an exact Albedo commit SHA")
        declared = tomllib.loads(original_pins)["inputs"]["albedo"]["url"]
        separator = "&" if "?" in declared else "?"
        pins_path.write_text(
            set_albedo_pin(original_pins, url=f"{declared}{separator}rev={rev}")
        )

    run("tack", "update", "albedo", cwd=stage)
    lock_path = stage / ".tack/pins.lock.json"
    new_lock = json.loads(lock_path.read_text())
    try:
        locked_rev = new_lock["albedo"]["rev"]
    except (KeyError, TypeError) as error:
        raise ValueError("tack did not lock an exact Albedo revision") from error
    if not re.fullmatch(r"[0-9a-f]{40}", locked_rev):
        raise ValueError("tack did not lock an exact 40-character Albedo revision")

    # Keep tack update's declared URL aligned with pins.toml after exact-rev staging.
    new_lock["$declared"] = old_lock.get("$declared", {})
    new_pins = set_albedo_pin(original_pins, frozen=locked_rev)
    pins_path.write_text(new_pins)
    lock_path.write_text(json.dumps(new_lock, indent=2) + "\n")
    check_lock(old_lock, new_lock)
    return new_lock, new_pins.encode()


def merge_update(
    root: Path, report: Path, old_source: Path, candidate: Path
) -> tuple[dict[Path, bytes | None], dict[str, Any]]:
    """Plan the overlay merge, write the review, and summarise both."""
    details = {}
    writes, merged, unresolved = merge_overlay(root, old_source, candidate, details)
    conflicts, set_aside = details["conflicts"], details["setAside"]
    changes = upstream_changes(old_source, candidate)
    review = report.parent / (report.stem + "-review")
    write_review(review, conflicts, root, changes, set_aside)
    return writes, {
        "merged": merged,
        "unresolved": unresolved,
        "oldSource": str(old_source),
        "candidateSource": str(candidate),
        "review": str(review),
        "conflicts": [str(p.relative_to(root)) for p in conflicts],
        "setAside": [str(p.relative_to(root)) for p in set_aside],
        "renamed": details["renamed"],
        "noDelta": details["noDelta"],
        "renameHints": rename_hints(details["deleted"], candidate),
        "upstreamChanges": {k: len(v) for k, v in changes.items()},
    } | {"_conflicts": conflicts, "_setAside": set_aside}


def update(
    root: Path, rev: str | None, report: Path, *, apply_conflicts: bool = False
) -> int:
    report = report.resolve()
    if report.is_relative_to(root.resolve()):
        raise ValueError("report must be outside the checkout")
    require_clean(root)
    pin = json.loads((root / "upstream/pin.json").read_text())
    old_identity, old_source = source(root)
    if any(pin[k] != old_identity[k] for k in ("rev", "narHash")):
        raise ValueError("current pin does not match the locked Albedo tack pin")
    with tempfile.TemporaryDirectory(prefix="albedo-update-") as temporary:
        stage = Path(temporary) / "suite"
        new_lock, new_pins = stage_lock(
            root,
            stage,
            rev,
            json.loads((root / ".tack/pins.lock.json").read_text()),
        )
        identity, candidate = source(stage)
        summary = {
            "oldAlbedo": old_identity,
            "candidateAlbedo": identity,
            "merged": [],
            "unresolved": [],
            "status": "no-change",
        }
        if identity != old_identity:
            writes, merge = merge_update(root, report, old_source, candidate)
            conflicts, set_aside = merge.pop("_conflicts"), merge.pop("_setAside")
            summary |= merge
            # Text conflicts are finished in place and vanished or colliding
            # replacements are set aside; any other reason needs review first.
            in_place = apply_conflicts and len(conflicts) + len(set_aside) == len(
                summary["unresolved"]
            )
            if in_place:
                writes |= dict.fromkeys(set_aside)
            if summary["unresolved"] and not in_place:
                summary["status"] = "review-required"
            else:
                writes[root / "upstream/pin.json"] = (
                    json.dumps(pin | identity, indent=2) + "\n"
                ).encode()
                writes[root / ".tack/pins.toml"] = new_pins
                writes[root / ".tack/pins.lock.json"] = (
                    json.dumps(new_lock, indent=2) + "\n"
                ).encode()
                writes |= attribution(root, candidate, old_identity, identity)
                apply(writes | conflicts)
                summary["status"] = (
                    "conflicts-written" if conflicts or set_aside else "updated"
                )
        report.write_text(json.dumps(summary, indent=2) + "\n")
        print(json.dumps(summary, indent=2))
        return 2 if summary["unresolved"] else 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--rev", help="exact Albedo commit; default resolves the Albedo tack pin once"
    )
    parser.add_argument(
        "--report", type=Path, default=Path("/tmp/albedo-upstream-update.json")
    )
    parser.add_argument(
        "--apply-conflicts",
        action="store_true",
        help="apply the update and leave diff3 markers in text-conflicted files",
    )
    parser.add_argument(
        "--sync-manifests",
        action="store_true",
        help="only rewrite the baselines for the current overlay",
    )
    args = parser.parse_args()
    try:
        if args.sync_manifests:
            return sync_manifests(ROOT)
        return update(
            ROOT, args.rev, args.report.resolve(), apply_conflicts=args.apply_conflicts
        )
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        if not args.report.resolve().is_relative_to(ROOT.resolve()):
            args.report.write_text(
                json.dumps({"status": "error", "error": str(error)}, indent=2) + "\n"
            )
        print(f"upstream update failed: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
