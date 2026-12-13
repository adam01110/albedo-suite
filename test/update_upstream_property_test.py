"""Property tests for scripts/update-upstream.py and scripts/overlay-tree.sh.

The oracles are independent models of the documented contracts: overlay
discovery and upstream changes are recomputed from the generated trees, merge
plans from the three-way inputs, each overlay path's classification in a whole
update from the plan that built the fixtures, and the manifests from the
candidate pristine tree instead of from the code under test.

    ALBEDO_UPSTREAM_SOURCE=<pristine upstream> \
    python3 -m unittest discover -s test -p update_upstream_property_test.py -v
"""

import collections
import contextlib
import hashlib
import io
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import Any, ClassVar
from unittest.mock import patch

from hypothesis import HealthCheck, example, given, settings
from hypothesis import strategies as st

from suite_paths import hypothesis_profiles

cases = hypothesis_profiles().cases


from updater_support import (  # noqa: E402  # imports from the tree put on sys.path above
    IDENTITIES,
    LOCK,
    execute,
    prepare_suite,
    updater,
)

u = updater

QUICK = settings(
    max_examples=cases(200),
    suppress_health_check=[HealthCheck.too_slow, HealthCheck.function_scoped_fixture],
)


MARKERS = (b"<<<<<<<", b"|||||||", b">>>>>>>")
K = 8  # base line count, wide enough to keep edits out of one merge hunk

ROLES = [
    "pristine",
    "passthrough",
    "clean",
    "nochange",
    "adopted",
    "conflict",
    "drift",
    "deleted",
    "typechange",
    "mode",
    "binary",
    "addition",
    "collision",
    "unbaselined",
    "stale",
    "symlinked",
]

# Model reason for each unresolved class, keyed by the diagnostic the code emits.
REASONS = {
    "conflict": "overlapping three-way conflict",
    "drift": "old pristine baseline mismatch",
    "deleted": "deletion, rename",
    "typechange": "type change",
    "mode": "executable mode change",
    "binary": "binary change",
    "collision": "collides",
    "unbaselined": "missing old baseline",
    "stale": "baseline has no suite replacement",
    "symlinked": "symlink or non-regular",
}


def digest(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def base(name: str) -> bytes:
    return "".join(f"{name}:{index}\n" for index in range(K)).encode()


def patched(name: str, index: int, marker: str) -> bytes:
    lines = [f"{name}:{line}\n" for line in range(K)]
    lines[index] = marker
    return "".join(lines).encode()


def clash(name: str, target: str, other: str) -> bool:
    """Two fixture paths may not be equal or nest inside each other."""
    return (
        name == other
        or name.startswith(f"{other}/")
        or other.startswith(f"{name}/")
        or target == other
        or target.startswith(f"{other}/")
    )


def path_segment() -> Any:
    return st.text(alphabet="abcXYZ0189_- .éλ日", min_size=1, max_size=9).filter(
        lambda segment: (
            segment.strip() == segment
            and segment not in {".", ".."}
            and "__pycache__" not in segment
            and not segment.endswith(".pyc")
            and "/" not in segment
        )
    )


def plan_strategy() -> Any:
    return st.lists(
        st.tuples(
            st.sampled_from(["server", "client"]),
            st.lists(path_segment(), min_size=1, max_size=2).map("/".join),
            st.sampled_from(ROLES),
        ),
        min_size=1,
        max_size=6,
    )


class Fixture:
    """Materialize a generated plan and derive the expected classification."""

    def __init__(
        self,
        root: Path,
        plan: list[tuple[str, str, str]],
        apply_conflicts: bool = False,
    ) -> None:
        self.root = root
        self.suite = root / "suite"
        self.old = root / "old"
        self.new = root / "new"
        self.apply_conflicts = apply_conflicts
        self.identities = list(IDENTITIES)
        for path in (
            self.suite / "src/server",
            self.suite / "src/client",
            self.suite / "upstream",
            self.old,
            self.new,
        ):
            path.mkdir(parents=True)
        prepare_suite(self.suite, self.identities[0])
        self.lock = LOCK
        self.baselines = {"server": {}, "client": {}}
        self.plan = {}
        self.writes = {}
        self.merged = set()
        self.no_delta = set()
        self.conflicts = set()
        self.set_aside = set()
        self.unresolved = {}
        reserved = set()
        for component, name, role in plan:
            # One name is used once, and no name may be a directory of another:
            # the old and new pristine trees are shared by both components.
            if any(clash(name, name, other) for other in reserved):
                continue
            reserved.add(name)
            if role == "typechange":
                reserved.add(f"{name}~target")
            self.plan[name] = (component, role)
            self.materialize(component, name, role)
        for component in ("server", "client"):
            (self.suite / f"upstream/{component}.sha256").write_text(
                "".join(
                    f"{checksum}  {name}\n"
                    for name, checksum in sorted(self.baselines[component].items())
                )
            )

    def write(
        self,
        root: Path,
        name: str,
        content: bytes | tuple[None, str | Path],
        mode: int = 0o644,
    ) -> Path:
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, tuple):
            path.symlink_to(content[1])
        else:
            path.write_bytes(content)
            path.chmod(mode)
        return path

    def overlay(self, component: str, name: str, content: bytes) -> Path:
        return self.write(self.suite / "src" / component, name, content)

    def materialize(self, component: str, name: str, role: str) -> None:
        # ROLES is exhaustive: each role has its own method below.
        getattr(self, f"role_{role}")(component, name)

    def role_pristine(self, _component: str, name: str) -> None:
        pristine = base(name)
        self.write(self.old, name, pristine)
        self.write(self.new, name, pristine)

    def role_passthrough(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        self.write(self.old, name, pristine)
        middle = patched(name, K // 2, f"upstream:{name}\n")
        self.write(self.new, name, middle)
        self.overlay(component, name, pristine)
        self.baselines[component][name] = digest(pristine)
        self.writes[label] = middle
        self.merged.add(label)
        self.no_delta.add(label)

    def role_clean(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream)
        self.overlay(component, name, ours)
        self.baselines[component][name] = digest(pristine)
        lines = [f"{name}:{index}\n" for index in range(K)]
        lines[0] = f"suite:{name}\n"
        lines[K - 1] = f"upstream:{name}\n"
        self.writes[label] = "".join(lines).encode()
        self.merged.add(label)

    def role_nochange(self, component: str, name: str) -> None:
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, pristine)
        self.overlay(component, name, ours)
        self.baselines[component][name] = digest(pristine)

    def role_adopted(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream)
        self.overlay(component, name, upstream)
        self.baselines[component][name] = digest(pristine)
        self.writes[label] = upstream
        self.merged.add(label)
        self.no_delta.add(label)

    def role_conflict(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        self.write(self.old, name, pristine)
        self.write(self.new, name, patched(name, K // 2, f"upstream:{name}\n"))
        self.conflicts.add(
            self.overlay(component, name, patched(name, K // 2, f"suite:{name}\n"))
        )
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "conflict"

    def role_drift(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, patched(name, 1, f"tampered:{name}\n"))
        self.write(self.new, name, upstream)
        self.overlay(component, name, ours)
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "drift"

    def role_deleted(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        self.write(self.old, name, pristine)
        self.baselines[component][name] = digest(pristine)
        self.set_aside.add(self.overlay(component, name, ours))
        self.unresolved[label] = "deleted"

    def role_typechange(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        self.write(self.old, name, pristine)
        target = f"{name}~target"
        self.write(self.new, target, f"target:{name}\n".encode())
        self.write(self.new, name, (None, target))
        self.overlay(component, name, ours)
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "typechange"

    def role_mode(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream, mode=0o755)
        self.overlay(component, name, ours)
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "mode"

    def role_binary(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        self.write(self.old, name, pristine + b"\0")
        self.write(self.new, name, pristine[:-1] + b"\0x")
        self.overlay(component, name, pristine[:-1] + b"\0y")
        self.baselines[component][name] = digest(pristine + b"\0")
        self.unresolved[label] = "binary"

    def role_addition(self, component: str, name: str) -> None:
        ours = patched(name, 0, f"suite:{name}\n")
        self.overlay(component, name, ours)

    def role_collision(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        ours = patched(name, 0, f"suite:{name}\n")
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.set_aside.add(self.overlay(component, name, ours))
        self.write(self.new, name, upstream)
        self.unresolved[label] = "collision"

    def role_stale(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream)
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "stale"

    def role_symlinked(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream)
        self.write(self.suite / "src" / component, name, (None, self.old / name))
        self.baselines[component][name] = digest(pristine)
        self.unresolved[label] = "symlinked"

    def role_unbaselined(self, component: str, name: str) -> None:
        label = f"{component}/{name}"
        pristine = base(name)
        ours = patched(name, 0, f"suite:{name}\n")
        upstream = patched(name, K - 1, f"upstream:{name}\n")
        self.write(self.old, name, pristine)
        self.write(self.new, name, upstream)
        self.overlay(component, name, ours)
        self.unresolved[label] = "unbaselined"

    def manifest_names(self, component: str) -> list[str]:
        """Overlay paths whose pristine baseline is valid and usable."""
        return sorted(
            name
            for name, (owner, role) in self.plan.items()
            if owner == component
            and role
            in {"passthrough", "clean", "nochange", "adopted", "conflict", "binary"}
        )

    def writes_as_paths(self) -> dict[Path, bytes]:
        return {
            self.suite
            / "src"
            / label.split("/", 1)[0]
            / label.split("/", 1)[1]: content
            for label, content in self.writes.items()
        }

    def unresolved_count(self) -> int:
        return len(self.unresolved)

    def in_place(self) -> bool:
        """Only text conflicts and set-aside replacements need no human review."""
        return self.apply_conflicts and len(self.conflicts) + len(
            self.set_aside
        ) == len(self.unresolved)

    def status(self) -> str:
        if not self.unresolved:
            return "updated"
        return "conflicts-written" if self.in_place() else "review-required"

    def snapshot(self) -> dict[str, bytes]:
        return {
            path.relative_to(self.suite).as_posix(): path.read_bytes()
            for path in self.suite.rglob("*")
            if path.is_file() and not path.is_symlink()
        }

    def execute(self) -> tuple[int, dict[str, Any]]:
        return execute(
            self.suite,
            self.old,
            self.new,
            self.root / "report.json",
            self.identities[0],
            self.identities[1],
            self.apply_conflicts,
        )


class UpdateModelTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)

    @given(plan_strategy())
    @settings(max_examples=cases(200))
    def test_classification_matches_the_plan(
        self, plan: list[tuple[str, str, str]]
    ) -> None:
        fixture = Fixture(Path(tempfile.mkdtemp(dir=self.temp.name)), plan)
        before = fixture.snapshot()
        details = {}
        writes, merged, unresolved = u.merge_overlay(
            fixture.suite, fixture.old, fixture.new, details
        )
        self.assertEqual(before, fixture.snapshot())
        merged_writes = {
            path: content
            for path, content in writes.items()
            if "sha256" not in path.name
        }
        self.assertEqual(merged_writes, fixture.writes_as_paths())
        self.assertEqual(sorted(merged), sorted(fixture.merged))
        self.assertEqual(set(details["noDelta"]), fixture.no_delta)
        self.assertEqual(set(details["conflicts"]), fixture.conflicts)
        self.assertEqual(set(details["setAside"]), fixture.set_aside)
        self.assertEqual(len(unresolved), fixture.unresolved_count())
        for message in unresolved:
            label, reason = message.split(": ", 1)
            self.assertIn(REASONS[fixture.unresolved[label]], reason)

    @given(plan_strategy(), st.booleans())
    @settings(max_examples=cases(100))
    def test_update_transaction_matches_the_plan(
        self, plan: list[tuple[str, str, str]], apply_conflicts: bool
    ) -> None:
        fixture = Fixture(
            Path(tempfile.mkdtemp(dir=self.temp.name)), plan, apply_conflicts
        )
        before = fixture.snapshot()
        result, report = fixture.execute()
        self.assertEqual(report["status"], fixture.status())
        self.assertEqual(result, 2 if fixture.unresolved_count() else 0)
        if fixture.status() == "review-required":
            self.assertEqual(before, fixture.snapshot())
            return

        after = fixture.snapshot()
        changed = {
            name
            for name in set(before) | set(after)
            if before.get(name) != after.get(name)
        }
        expected_changed = {
            "upstream/server.sha256",
            "upstream/client.sha256",
            "upstream/pin.json",
            ".tack/pins.lock.json",
            ".tack/pins.toml",
        }
        for label, content in fixture.writes.items():
            component, name = label.split("/", 1)
            path = f"src/{component}/{name}"
            self.assertEqual(after[path], content)
            expected_changed.add(path)
        for path in fixture.conflicts:
            name = path.relative_to(fixture.suite).as_posix()
            self.assertTrue(any(marker in after[name] for marker in MARKERS))
            expected_changed.add(name)
        for path in fixture.set_aside:
            name = path.relative_to(fixture.suite).as_posix()
            self.assertNotIn(name, after)
            expected_changed.add(name)
        self.assertLessEqual(changed, expected_changed)

        for component in ("server", "client"):
            expected = "".join(
                f"{digest((fixture.new / name).read_bytes())}  {name}\n"
                for name in fixture.manifest_names(component)
            )
            self.assertEqual(after[f"upstream/{component}.sha256"], expected.encode())
        pin = json.loads(after["upstream/pin.json"])
        self.assertEqual(pin["rev"], fixture.identities[1]["rev"])
        self.assertEqual(
            json.loads(after[".tack/pins.lock.json"])["albedo"]["rev"],
            "d" * 40,
        )
        # A second plan against the same pristine tree has nothing left to write.
        writes, merged, unresolved = u.merge_overlay(
            fixture.suite, fixture.new, fixture.new
        )
        self.assertEqual([path for path in writes if "sha256" not in path.name], [])
        self.assertEqual(merged, [])
        self.assertEqual(unresolved, [])


def nested(name: str, other: str) -> bool:
    """One path is a directory of the other; equal names are allowed."""
    return name.startswith(f"{other}/") or other.startswith(f"{name}/")


def normalize(
    overlay: dict[str, bytes], pristine: dict[str, bytes]
) -> tuple[dict[str, bytes], dict[str, bytes]]:
    """Drop entries that would nest a file inside another, keeping both sides."""
    kept_pristine = {}
    for name, content in pristine.items():
        if any(nested(name, other) for other in kept_pristine):
            continue
        kept_pristine[name] = content
    kept_overlay = {}
    for name, content in overlay.items():
        if any(nested(name, other) for other in (*kept_pristine, *kept_overlay)):
            continue
        kept_overlay[name] = content
    return kept_overlay, kept_pristine


def contents_strategy() -> Any:
    return st.sampled_from(
        [b"pristine\n", b"overlay\n", b"", b"a\nb\n", "é\n".encode()]
    )


def file_map() -> Any:
    return st.dictionaries(
        st.lists(path_segment(), min_size=1, max_size=2).map("/".join),
        contents_strategy(),
        max_size=4,
    )


class ManifestTests(unittest.TestCase):
    """--sync-manifests must describe exactly the overlay it is given."""

    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)

    @given(overlay=file_map(), pristine=file_map(), again=st.booleans())
    @settings(max_examples=cases(100))
    def test_sync_manifests_describes_exactly_the_overlay(
        self, overlay: dict[str, bytes], pristine: dict[str, bytes], again: bool
    ) -> None:
        overlay, pristine = normalize(overlay, pristine)
        root = Path(tempfile.mkdtemp(dir=self.temp.name))
        suite = root / "suite"
        identity = IDENTITIES[1]
        (suite / "upstream").mkdir(parents=True)
        for component in ("server", "client"):
            (suite / "src" / component).mkdir(parents=True)
        (suite / "upstream/pin.json").write_text(json.dumps(identity))
        for name, content in pristine.items():
            path = root / "pristine" / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(content)
        for name, content in overlay.items():
            path = suite / "src/server" / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(content)
        before = {
            path.relative_to(suite).as_posix(): path.read_bytes()
            for path in suite.rglob("*")
            if path.is_file()
        }
        with (
            patch.object(u, "source", return_value=(identity, root / "pristine")),
            contextlib.redirect_stdout(io.StringIO()),
        ):
            self.assertEqual(u.sync_manifests(suite), 0)
            first = {
                path.relative_to(suite).as_posix(): path.read_bytes()
                for path in suite.rglob("*")
                if path.is_file()
            }
            if again:
                self.assertEqual(u.sync_manifests(suite), 0)
        after = {
            path.relative_to(suite).as_posix(): path.read_bytes()
            for path in suite.rglob("*")
            if path.is_file()
        }
        self.assertEqual(after, first)
        expected = "".join(
            f"{digest(pristine[name])}  {name}\n"
            for name in sorted(set(overlay) & set(pristine))
        )
        self.assertEqual(after["upstream/server.sha256"], expected.encode())
        self.assertEqual(after["upstream/client.sha256"], b"")
        pin = json.loads(after["upstream/pin.json"])
        self.assertEqual(pin["rev"], identity["rev"])
        self.assertEqual(
            set(before) | {"upstream/server.sha256", "upstream/client.sha256"},
            set(after),
        )


class OverlayTree:
    """A suite checkout, a pristine tree and an overlay-tree.sh state directory."""

    def __init__(
        self,
        root: Path,
        overlay: dict[str, bytes],
        pristine: dict[str, bytes],
        component: str = "server",
    ) -> None:
        self.root = root
        self.suite = root / "suite"
        self.pristine = root / "pristine"
        self.tree = root / "tree"
        self.state = root / "state"
        for path in (self.suite / "scripts", self.pristine, self.tree, self.state):
            path.mkdir(parents=True)
        shutil.copy(
            Path(
                os.environ.get(
                    "ALBEDO_OVERLAY_TREE",
                    Path(__file__).parents[1] / "scripts/overlay-tree.sh",
                )
            ),
            self.suite / "scripts/overlay-tree.sh",
        )
        self.component = component
        for name, content in overlay.items():
            self.write(self.suite / "src" / component, name, content)
        (self.suite / "src" / component).mkdir(parents=True, exist_ok=True)
        for name, content in pristine.items():
            # unpackPhase leaves the pristine sources in the build tree.
            self.write(self.pristine, name, content)
            self.write(self.tree, name, content)
        (self.state / ".root").write_text(f"{self.tree}\n")
        (self.state / ".src").write_text(f"{self.pristine}\n")
        (self.state / ".tree").write_text(f"{self.tree}\n")

    def write(self, root: Path, name: str, content: bytes) -> None:
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)

    def sync(self) -> int:
        result = subprocess.run(  # noqa: S603  # the script under test
            [  # noqa: S607  # bash from the check's PATH
                "bash",
                str(self.suite / "scripts/overlay-tree.sh"),
                "sync",
                self.component,
                str(self.state),
            ],
            capture_output=True,
            check=False,
        )
        return result.returncode

    def contents(self) -> dict[str, bytes]:
        return {
            path.relative_to(self.tree).as_posix(): path.read_bytes()
            for path in self.tree.rglob("*")
            if path.is_file()
        }


class OverlayTreeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)

    @given(overlay=file_map(), pristine=file_map())
    @settings(max_examples=cases(100))
    def test_copied_overlay_matches_the_named_files(
        self, overlay: dict[str, bytes], pristine: dict[str, bytes]
    ) -> None:
        overlay, pristine = normalize(overlay, pristine)
        root = Path(tempfile.mkdtemp(dir=self.temp.name))
        tree = OverlayTree(root, overlay, pristine)
        self.assertEqual(tree.sync(), 0)
        expected = dict(pristine) | dict(overlay)
        self.assertEqual(tree.contents(), expected)

    @given(
        overlay=file_map(),
        pristine=file_map(),
        retired=st.lists(
            st.integers(min_value=0, max_value=3), max_size=3, unique=True
        ),
    )
    @settings(max_examples=cases(100))
    def test_retired_overlay_files_fall_back_to_pristine(
        self, overlay: dict[str, bytes], pristine: dict[str, bytes], retired: list[int]
    ) -> None:
        """A file removed from the overlay must not survive in the tree."""
        overlay, pristine = normalize(overlay, pristine)
        root = Path(tempfile.mkdtemp(dir=self.temp.name))
        tree = OverlayTree(root, overlay, pristine)
        self.assertEqual(tree.sync(), 0)
        names = sorted(overlay)
        retired = [names[index] for index in sorted(set(retired)) if index < len(names)]
        for name in retired:
            (tree.suite / "src" / "server" / name).unlink()
        self.assertEqual(tree.sync(), 0)
        expected = dict(pristine)
        for name, content in overlay.items():
            if name not in retired:
                expected[name] = content
        self.assertEqual(tree.contents(), expected)


# ---- overlay discovery, merge plans and whole transactions on random trees ----

NAMES = [
    "a",
    "b",
    "c.py",
    "d/e",
    "d/f",
    "g/h/i",
    "l",
    "l/x",
    "m.pyc",
    "__pycache__/n",
    "p",
]

CONTENT = st.binary(max_size=40)


def node() -> Any:
    return st.one_of(
        st.tuples(st.just("file"), CONTENT),
        st.tuples(st.just("exec"), CONTENT),
        st.tuples(st.just("symlink"), st.sampled_from(["a", "d", "nowhere"])),
        st.tuples(st.just("dir"), st.just(b"")),
    )


TREE_SPEC = st.dictionaries(st.sampled_from(NAMES), node(), max_size=6)

# copytree dereferences links, so a suite overlay in these fixtures stays regular.
OVERLAY_SPEC = st.dictionaries(
    st.sampled_from(NAMES),
    st.one_of(
        st.tuples(st.just("file"), CONTENT),
        st.tuples(st.just("exec"), CONTENT),
        st.tuples(st.just("dir"), st.just(b"")),
    ),
    max_size=6,
)


def blocked(path: Path, root: Path) -> bool:
    """True when a parent of path cannot hold children in this tree."""
    while path not in (root, path.parent):
        if path.is_symlink() or (path.exists() and not path.is_dir()):
            return True
        path = path.parent
    return False


def materialize(root: Path, spec: dict[str, tuple[str, bytes | str]]) -> None:
    """Create spec entries, skipping any whose path collides with a parent."""
    for name in sorted(spec, key=lambda candidate: candidate.count("/")):
        kind, payload = spec[name]
        path = root / name
        if blocked(path.parent, root) or path.exists() or path.is_symlink():
            continue
        path.parent.mkdir(parents=True, exist_ok=True)
        if kind == "dir":
            path.mkdir()
        elif kind == "symlink":
            path.symlink_to(payload)
        else:
            path.write_bytes(payload)
            if kind == "exec":
                path.chmod(0o755)


def snapshot(root: Path) -> dict[str, tuple[Any, ...]]:
    """Comparable description of a tree, including modes and link targets."""
    entries = {}
    for path in sorted(root.rglob("*")):
        key = path.relative_to(root).as_posix()
        if path.is_symlink():
            entries[key] = ("link", path.readlink().as_posix())
        elif path.is_dir():
            entries[key] = ("dir", "")
        else:
            entries[key] = ("file", path.read_bytes(), path.stat().st_mode & 0o777)
    return entries


def overlay_files(root: Path) -> list[str]:
    """Independent model of the overlay inventory rule."""
    return sorted(
        path.relative_to(root).as_posix()
        for path in root.rglob("*")
        if (not path.is_dir() or path.is_symlink())
        and "__pycache__" not in path.relative_to(root).parts
        and path.suffix != ".pyc"
    )


def regular(path: Path) -> bool:
    """Independent model of "a plain file with no symlinked path component"."""
    return path.is_file() and not path.is_symlink()


def write_baseline(
    suite: Path, component: str, baseline: dict[str, str], old: Path
) -> None:
    lines = []
    for name in sorted(baseline):
        source = old / name
        if baseline[name] == "wrong":
            checksum = hashlib.sha256(b"wrong").hexdigest()
        elif source.is_file() and not source.is_symlink():
            checksum = hashlib.sha256(source.read_bytes()).hexdigest()
        else:
            checksum = hashlib.sha256(b"missing").hexdigest()
        lines.append(f"{checksum}  {name}\n")
    (suite / "upstream" / f"{component}.sha256").write_text("".join(lines))


class Tree:
    """One generated (old, new, overlay, baseline) fixture on disk."""

    def __init__(
        self,
        directory: str,
        old: dict[str, tuple[str, bytes | str]],
        new: dict[str, tuple[str, bytes | str]],
        overlay: dict[str, tuple[str, bytes | str]],
        baseline: dict[str, str],
        component: str,
    ) -> None:
        self.root = Path(directory)
        self.suite = self.root / "suite"
        self.old = self.root / "old"
        self.new = self.root / "new"
        self.component = component
        for path in (
            self.suite / "src/server",
            self.suite / "src/client",
            self.suite / "upstream",
            self.old,
            self.new,
        ):
            path.mkdir(parents=True)
        materialize(self.old, old)
        materialize(self.new, new)
        materialize(self.suite / "src" / component, overlay)
        for name in ("server", "client"):
            (self.suite / "upstream" / f"{name}.sha256").write_text("")
        write_baseline(self.suite, component, baseline, self.old)

    @property
    def overlay(self) -> Path:
        return self.suite / "src" / self.component

    @property
    def manifests(self) -> set[Path]:
        return {
            self.suite / "upstream/server.sha256",
            self.suite / "upstream/client.sha256",
        }

    def plan(
        self, details: dict[str, Any] | None = None
    ) -> tuple[dict[Path, bytes], list[str], list[str]]:
        return updater.merge_overlay(self.suite, self.old, self.new, details)


def parse_manifest(data: bytes) -> list[tuple[str, str]]:
    lines = data.decode().splitlines()
    parsed = []
    for line in lines:
        checksum, name = line.split("  ", 1)
        parsed.append((checksum, name))
    return parsed


class OverlayDiscoveryTests(unittest.TestCase):
    @QUICK
    @given(spec=TREE_SPEC)
    def test_inventory_matches_the_documented_rule(
        self, spec: dict[str, tuple[str, bytes | str]]
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            materialize(root, spec)
            self.assertEqual(updater.files(root), overlay_files(root))

    @QUICK
    @given(spec=TREE_SPEC)
    def test_inventory_is_sorted_and_unique(
        self, spec: dict[str, tuple[str, bytes | str]]
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            materialize(root, spec)
            names = updater.files(root)
            self.assertEqual(names, sorted(set(names)))
            for name in names:
                self.assertTrue((root / name).exists() or (root / name).is_symlink())

    @QUICK
    @given(old=TREE_SPEC, new=TREE_SPEC)
    def test_upstream_changes_match_set_differences(
        self,
        old: dict[str, tuple[str, bytes | str]],
        new: dict[str, tuple[str, bytes | str]],
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "t"
            root.mkdir()
            before, after = root / "old", root / "new"
            before.mkdir()
            after.mkdir()
            materialize(before, old)
            materialize(after, new)
            changes = updater.upstream_changes(before, after)
            old_names, new_names = set(overlay_files(before)), set(overlay_files(after))
            self.assertEqual(changes["added"], sorted(new_names - old_names))
            self.assertEqual(changes["removed"], sorted(old_names - new_names))
            expected = []
            for name in sorted(old_names & new_names):
                left, right = before / name, after / name
                if (
                    left.is_symlink()
                    or right.is_symlink()
                    or left.read_bytes() != right.read_bytes()
                ):
                    expected.append(name)
            self.assertEqual(changes["modified"], expected)
            self.assertEqual(set(changes), {"added", "removed", "modified"})


class MergePlanTests(unittest.TestCase):
    outcomes: ClassVar[collections.Counter[str]] = collections.Counter()

    @classmethod
    def tearDownClass(cls) -> None:
        print("\nmerge plan outcomes:", dict(cls.outcomes))
        for wanted in ("clean", "conflict"):
            assert cls.outcomes[wanted] > 0, (wanted, dict(cls.outcomes))

    @QUICK
    @given(
        old=TREE_SPEC,
        new=TREE_SPEC,
        overlay=TREE_SPEC,
        baseline=st.dictionaries(
            st.sampled_from(NAMES), st.sampled_from(["hash", "wrong"]), max_size=6
        ),
        component=st.sampled_from(["server", "client"]),
    )
    def test_plan_invariants(
        self,
        old: dict[str, tuple[str, bytes | str]],
        new: dict[str, tuple[str, bytes | str]],
        overlay: dict[str, tuple[str, bytes | str]],
        baseline: dict[str, str],
        component: str,
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tree = Tree(directory, old, new, overlay, baseline, component)
            before = snapshot(tree.root)
            details = {}
            writes, merged, unresolved = tree.plan(details)
            self.outcomes["conflict" if details["conflicts"] else "clean"] += 1
            self.assertEqual(before, snapshot(tree.root), "planning wrote to disk")
            names = overlay_files(tree.overlay)
            manifest = tree.suite / "upstream" / f"{component}.sha256"
            self.assertIn(manifest, writes)
            for path in set(writes) - tree.manifests:
                self.assertTrue(path.is_relative_to(tree.overlay), path)
                self.assertIn(path.relative_to(tree.overlay).as_posix(), names)
            self.assertEqual(tree.plan(), (writes, merged, unresolved))
            written = parse_manifest(writes[manifest])
            listed = [name for _, name in written]
            self.assertEqual(listed, sorted(set(listed)))
            for checksum, name in written:
                self.assertIn(name, baseline)
                source = tree.new / name
                self.assertTrue(regular(source), name)
                self.assertEqual(
                    checksum, hashlib.sha256(source.read_bytes()).hexdigest()
                )
            # Each manifest line hashes the pristine upstream file it names.
            self.assertEqual(
                [name for _, name in written],
                [
                    name
                    for name in listed
                    if hashlib.sha256((tree.new / name).read_bytes()).hexdigest()
                    == {entry: value for value, entry in written}[name]
                ],
            )
            labels = {text.split(": ", 1)[0] for text in unresolved}
            self.assertEqual(set(merged) & labels, set())
            for label in merged:
                component_name, name = label.split("/", 1)
                self.assertEqual(component_name, component)
                self.assertIn(name, baseline)
                self.assertIn(name, names)
            for path in details["conflicts"]:
                self.assertIn(path, {tree.overlay / name for name in names})
            for path, reference in details["setAside"].items():
                self.assertIn(path, {tree.overlay / name for name in names})
                self.assertTrue(regular(reference))
            for path in details["setAside"]:
                self.assertNotIn(f"  {path.name}\n", writes[manifest].decode())

    @QUICK
    @given(
        lines=st.integers(min_value=1, max_value=4),
        name=st.sampled_from(["a", "b", "d/e", "g/h/i"]),
    )
    def test_overlapping_deltas_are_withheld(self, lines: int, name: str) -> None:
        tail = b"base\n" * (lines - 1)
        tree_spec = {
            "old": {name: ("file", b"base\n" + tail)},
            "new": {name: ("file", b"upstream\n" + tail)},
            "overlay": {name: ("file", b"suite\n" + tail)},
        }
        with tempfile.TemporaryDirectory() as directory:
            tree = Tree(
                directory,
                tree_spec["old"],
                tree_spec["new"],
                tree_spec["overlay"],
                {name: "hash"},
                "server",
            )
            before = snapshot(tree.root)
            details = {}
            writes, merged, unresolved = tree.plan(details)
            self.outcomes["conflict"] += 1
            path = tree.overlay / name
            self.assertEqual(merged, [])
            self.assertEqual(list(details["conflicts"]), [path])
            marked = details["conflicts"][path]
            self.assertIn(b"<<<<<<< suite", marked)
            self.assertIn(b"||||||| old-upstream", marked)
            self.assertIn(b">>>>>>> new-upstream", marked)
            self.assertNotIn(path, writes)
            self.assertEqual(len(unresolved), 1, unresolved)
            self.assertTrue(unresolved[0].startswith(f"server/{name}: "), unresolved)
            self.assertIn("overlapping three-way conflict", unresolved[0])
            self.assertEqual(before, snapshot(tree.root))
            self.assertEqual(tree.plan()[0], writes)

    @QUICK
    @given(
        names=st.lists(
            st.sampled_from(["a", "b", "c.py", "d/e", "d/f", "g/h/i", "p"]),
            unique=True,
            max_size=5,
        ),
        base=st.lists(CONTENT, min_size=1, max_size=5),
        ours=st.lists(CONTENT, min_size=1, max_size=5),
        theirs=st.lists(CONTENT, min_size=1, max_size=5),
        modes=st.lists(st.sampled_from(["file", "exec"]), min_size=1, max_size=5),
    )
    def test_clean_merge_then_repin_is_a_no_op(
        self,
        names: list[str],
        base: list[bytes],
        ours: list[bytes],
        theirs: list[bytes],
        modes: list[str],
    ) -> None:
        old, new, overlay, baseline = {}, {}, {}, {}
        for index, name in enumerate(names):
            mode = modes[index % len(modes)]
            old[name] = (mode, base[index % len(base)].replace(b"\0", b""))
            new[name] = (mode, theirs[index % len(theirs)].replace(b"\0", b""))
            overlay[name] = ("file", ours[index % len(ours)].replace(b"\0", b""))
            baseline[name] = "hash"
        with tempfile.TemporaryDirectory() as directory:
            tree = Tree(directory, old, new, overlay, baseline, "server")
            details = {}
            writes, merged, unresolved = tree.plan(details)
            # Every refusal here is the three-way merge itself, never a
            # classification surprise: identical baselines and modes.
            self.assertTrue(
                all("overlapping three-way conflict" in text for text in unresolved),
                unresolved,
            )
            self.assertEqual(
                sorted(details["conflicts"]),
                sorted(
                    tree.overlay / text.split(": ", 1)[0].split("/", 1)[1]
                    for text in unresolved
                ),
            )
            for name in names:
                path = tree.overlay / name
                if old[name][1] == overlay[name][1] != new[name][1]:
                    # An unmodified suite copy adopts the upstream file.
                    self.assertEqual(writes[path], new[name][1])
                if path in writes:
                    self.assertNotIn(b"<<<<<<<", writes[path])
            if unresolved:
                return
            self.assertEqual(
                merged,
                [
                    f"server/{name}"
                    for name in sorted(names)
                    if old[name][1] != new[name][1]
                ],
            )
            repinned = Path(directory) / "repinned"
            (repinned / "upstream").mkdir(parents=True)
            (repinned / "src/server").mkdir(parents=True)
            for name in names:
                target = repinned / "src/server" / name
                target.parent.mkdir(parents=True, exist_ok=True)
                source = tree.overlay / name
                target.write_bytes(
                    writes[source] if source in writes else source.read_bytes()
                )
            for component in ("server", "client"):
                (repinned / "upstream" / f"{component}.sha256").write_bytes(
                    writes[tree.suite / "upstream" / f"{component}.sha256"]
                )
            again = updater.merge_overlay(repinned, tree.new, tree.new, {})
            self.assertEqual(again[2], [], "repin after a clean merge reported work")
            self.assertEqual(again[1], [], "repin after a clean merge rewrote a file")
            self.assertEqual(
                {
                    path.relative_to(repinned).as_posix(): text
                    for path, text in again[0].items()
                },
                {
                    path.relative_to(tree.suite).as_posix(): text
                    for path, text in writes.items()
                    if "upstream/" in path.as_posix()
                },
            )


def resolvable_refusal(report: str, new: Path) -> bool:
    """Whether --apply-conflicts can finish this refusal without a human.

    Conflicts are written with diff3 markers; vanished or replaced upstream
    paths can be set aside. A colliding non-file upstream path cannot.
    """
    if "overlapping three-way conflict" in report:
        return True
    name = report.split(": ", 1)[0].split("/", 1)[1]
    source = new / name
    if "deletion, rename or type change" in report:
        return not (source.exists() or source.is_symlink())
    if "upstream collides with suite-only addition" in report:
        return regular(source)
    return False


class UpdateTransactionTests(unittest.TestCase):
    outcomes: ClassVar[collections.Counter[str]] = collections.Counter()

    @classmethod
    def tearDownClass(cls) -> None:
        print("\ntransaction outcomes:", dict(cls.outcomes))
        for wanted in ("no-change", "review-required", "updated", "conflicts-written"):
            assert cls.outcomes[wanted] > 0, (wanted, dict(cls.outcomes))

    def prepare(self, tree: Tree, same_revision: bool = False) -> dict[str, str]:
        prepare_suite(tree.suite, IDENTITIES[0])
        return IDENTITIES[0 if same_revision else 1]

    def execute(
        self, tree: Tree, candidate: dict[str, str], apply_conflicts: bool
    ) -> tuple[int, dict[str, Any]]:
        return execute(
            tree.suite,
            tree.old,
            tree.new,
            tree.root / "report.json",
            IDENTITIES[0],
            candidate,
            apply_conflicts,
        )

    @QUICK
    @given(
        overlay=OVERLAY_SPEC,
        baseline=st.dictionaries(
            st.sampled_from(NAMES), st.sampled_from(["hash", "wrong"]), max_size=4
        ),
        old=TREE_SPEC,
        new=TREE_SPEC,
        apply_conflicts=st.booleans(),
        same_revision=st.booleans(),
    )
    @example(
        overlay={"a": ("file", b"O\n")},
        baseline={"a": "hash"},
        old={"a": ("file", b"B\n")},
        new={"a": ("file", b"T\n")},
        apply_conflicts=True,
        same_revision=False,
    )
    def test_update_is_atomic_and_idempotent(
        self,
        overlay: dict[str, tuple[str, bytes]],
        baseline: dict[str, str],
        old: dict[str, tuple[str, bytes | str]],
        new: dict[str, tuple[str, bytes | str]],
        apply_conflicts: bool,
        same_revision: bool,
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tree = Tree(directory, old, new, overlay, baseline, "server")
            candidate = self.prepare(tree, same_revision)
            details = {}
            _writes, _merged, unresolved = updater.merge_overlay(
                tree.suite, tree.old, tree.new, details
            )
            before = snapshot(tree.suite)
            status, report = self.execute(tree, candidate, apply_conflicts)
            self.outcomes[report["status"]] += 1
            after = snapshot(tree.suite)
            resolvable = all(resolvable_refusal(text, tree.new) for text in unresolved)
            if same_revision:
                self.assertEqual((status, report["status"]), (0, "no-change"))
                self.assertEqual(before, after)
                return
            self.assertEqual(status, 2 if unresolved else 0)
            if unresolved and not (apply_conflicts and resolvable):
                self.assertEqual(report["status"], "review-required")
                self.assertEqual(before, after, "a refused update touched the tree")
                return
            pin = json.loads((tree.suite / "upstream/pin.json").read_text())
            self.assertEqual(pin["rev"], candidate["rev"])
            lock = json.loads((tree.suite / ".tack/pins.lock.json").read_text())
            self.assertEqual(lock["albedo"]["rev"], "d" * 40)
            self.assertIn(b'frozen = "' + b"d" * 40 + b'"', after[".tack/pins.toml"][1])
            self.assertEqual(
                lock["$declared"]["albedo"],
                "git+https://example.invalid/albedo",
            )
            for path, content in details["conflicts"].items():
                self.assertEqual(
                    (tree.suite / path.relative_to(tree.suite)).read_bytes(), content
                )
            for path in details["setAside"]:
                self.assertFalse(path.exists(), "set-aside file was not removed")
            self.assertEqual(
                report["status"],
                "conflicts-written"
                if details["conflicts"] or details["setAside"]
                else "updated",
            )
            self.assertLessEqual(
                sum(
                    1
                    for name in overlay_files(tree.overlay)
                    if not (tree.overlay / name).exists()
                ),
                len(details["setAside"]),
            )


if __name__ == "__main__":
    unittest.main(verbosity=2)
