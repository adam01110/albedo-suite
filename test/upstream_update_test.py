"""Offline fixtures for sparse upstream merges and the complete pin transaction."""

import hashlib
import json
import os
import re
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

from updater_support import IDENTITIES, LOCK, execute, prepare_suite
from updater_support import updater as u


def suite_root() -> Path:
    """The checkout, when the runner copied only this file into a store path."""
    return Path(
        os.environ.get("ALBEDO_SUITE_SOURCE", Path(__file__).resolve().parents[1])
    )


class NoticeTests(unittest.TestCase):
    """The source attribution names the pinned upstream revision."""

    def test_notices_name_the_pinned_revision(self) -> None:
        root = suite_root()
        pin = json.loads((root / "upstream/pin.json").read_text())
        self.assertIn(pin["rev"], (root / "THIRD_PARTY_NOTICES.md").read_text())


class DocsTests(unittest.TestCase):
    """Removed sections, moved files and stale links fail here."""

    def test_links_and_overlay_paths_resolve(self) -> None:
        root = suite_root()
        pages = [root / "README.md", root / "AGENTS.md", *(root / "docs").glob("*.md")]
        broken = []
        for page in pages:
            text = page.read_text()
            for target in re.findall(r"\]\(([^)\s]+)\)", text):
                if re.match(r"[a-z]+:", target):
                    continue
                name, _, anchor = target.partition("#")
                linked = (page.parent / name) if name else page
                if not linked.exists() or (
                    anchor and anchor not in self.anchors(linked)
                ):
                    broken.append(f"{page.name}: {target}")
            broken += [
                f"{page.name}: {path}"
                for path in re.findall(r"`(src/[\w./-]+)`", text)
                if not (root / path).exists()
            ]
        self.assertEqual(broken, [])

    def anchors(self, page: Path) -> set[str]:
        headings = re.findall(r"^#+ (.+)$", page.read_text(), re.M)
        return {
            re.sub(r"[^\w\- ]", "", heading.lower()).replace(" ", "-")
            for heading in headings
        }


class UpdateTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.suite, self.old, self.new = [
            self.root / name for name in ("suite", "old", "new")
        ]
        for path in (
            self.suite / "src/server",
            self.suite / "src/client",
            self.suite / "upstream",
            self.old,
            self.new,
        ):
            path.mkdir(parents=True)
        self.identities = list(IDENTITIES)
        prepare_suite(self.suite, self.identities[0])
        self.lock = LOCK
        for component in ("server", "client"):
            (self.suite / f"upstream/{component}.sha256").write_text("")

    def write(self, root: Path, name: str, content: bytes) -> Path:
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
        return path

    def replacement(
        self,
        ours: bytes = b"suite\n",
        base: bytes = b"base\n",
        theirs: bytes = b"new\n",
        name: str = "file",
        component: str = "server",
    ) -> Path:
        self.write(self.old, name, base)
        self.write(self.new, name, theirs)
        p = self.write(self.suite / f"src/{component}", name, ours)
        with (self.suite / f"upstream/{component}.sha256").open("a") as file:
            file.write(f"{hashlib.sha256(base).hexdigest()}  {name}\n")
        return p

    def plan(self) -> tuple[dict[Path, bytes | None], list[str], list[str]]:
        return u.merge_overlay(self.suite, self.old, self.new)

    def test_clean_three_way_and_repeat(self) -> None:
        base = b"one\ntwo\nthree\nfour\nfive\n"
        p = self.replacement(
            b"suite\ntwo\nthree\nfour\nfive\n",
            base,
            b"one\ntwo\nthree\nfour\nupstream\n",
        )
        first = self.plan()
        self.assertEqual(first, self.plan())
        writes, merged, conflicts = first
        self.assertFalse(conflicts)
        self.assertEqual(merged, ["server/file"])
        self.assertEqual(writes[p], b"suite\ntwo\nthree\nfour\nupstream\n")
        self.assertIn(
            hashlib.sha256((self.new / "file").read_bytes()).hexdigest().encode(),
            writes[self.suite / "upstream/server.sha256"],
        )
        self.assertEqual(p.read_bytes(), b"suite\ntwo\nthree\nfour\nfive\n")

    def test_upstream_only_changes_remain_sparse(self) -> None:
        p = self.replacement(ours=b"base\n")
        self.write(self.new, "unrelated", b"new upstream file")
        writes, _, conflicts = self.plan()
        self.assertFalse(conflicts)
        self.assertEqual(writes[p], b"new\n")
        self.assertFalse((self.suite / "src/server/unrelated").exists())

    def test_generated_bytecode_is_not_an_overlay_addition(self) -> None:
        self.write(
            self.suite / "src/server", "priv/python/__pycache__/file.pyc", b"bytecode"
        )
        self.write(self.suite / "src/server", "priv/python/legacy.pyc", b"bytecode")
        self.replacement(ours=b"base\n")
        self.assertEqual(self.execute()[1]["status"], "updated")
        manifest = (self.suite / "upstream/server.sha256").read_text()
        self.assertEqual(
            [line.split("  ", 1)[1] for line in manifest.splitlines()], ["file"]
        )

    def test_suite_only_addition_is_preserved(self) -> None:
        p = self.write(self.suite / "src/server", "addition", b"suite")
        writes, _, conflicts = self.plan()
        self.assertFalse(conflicts)
        self.assertNotIn(p, writes)

    def test_collision_even_when_content_identical(self) -> None:
        self.write(self.suite / "src/client", "addition", b"suite")
        self.write(self.new, "addition", b"suite")
        self.assertIn("collides", self.plan()[2][0])

    def test_directory_and_parent_collisions(self) -> None:
        for name in ("dir", "parent/child"):
            self.write(self.suite / "src/server", name, b"suite")
        self.write(self.new, "dir/child", b"upstream")
        self.write(self.new, "parent", b"upstream")
        self.assertEqual(len(self.plan()[2]), 2)

    def test_deletion_or_rename_requires_review(self) -> None:
        self.replacement()
        (self.new / "file").rename(self.new / "renamed")
        self.assertIn("deletion, rename", self.plan()[2][0])
        (self.new / "renamed").rename(self.new / "file")
        (self.new / "file").unlink()
        (self.new / "file").symlink_to(self.old / "file")
        self.assertIn("type change", self.plan()[2][0])

    def test_moved_files_are_merged_at_their_new_path(self) -> None:
        base = "".join(f"line {i}\n" for i in range(12)).encode()
        ours = base.replace(b"line 0\n", b"suite\n")
        theirs = base.replace(b"line 11\n", b"upstream\n")
        moved = self.replacement(ours, base, theirs, name="old/a.gleam")
        exact = self.replacement(ours, base + b"x\n", base + b"x\n", name="old/b.gleam")
        clash = self.replacement(
            ours, base, base.replace(b"line 0\n", b"theirs\n"), name="old/c.gleam"
        )
        for name in "abc":
            target = self.new / f"deep/er/{name}.gleam"
            target.parent.mkdir(parents=True, exist_ok=True)
            (self.new / f"old/{name}.gleam").rename(target)
        result, report = self.execute(apply_conflicts=True)
        self.assertEqual((result, report["status"]), (2, "conflicts-written"))
        self.assertEqual(report["setAside"], [])
        self.assertEqual(
            report["renamed"],
            {f"server/old/{n}.gleam": f"server/deep/er/{n}.gleam" for n in "abc"},
        )
        for path in (moved, exact, clash):
            self.assertFalse(path.exists())
        destination = self.suite / "src/server/deep/er"
        self.assertEqual(
            (destination / "a.gleam").read_bytes(),
            ours.replace(b"line 11\n", b"upstream\n"),
        )
        self.assertEqual((destination / "b.gleam").read_bytes(), ours)
        self.assertIn(b"<<<<<<< suite", (destination / "c.gleam").read_bytes())
        self.assertEqual(report["conflicts"], ["src/server/deep/er/c.gleam"])
        manifest = (self.suite / "upstream/server.sha256").read_text().splitlines()
        self.assertEqual(
            [line.split("  ", 1)[1] for line in manifest],
            [f"deep/er/{n}.gleam" for n in "abc"],
        )

    def test_imports_follow_moved_modules(self) -> None:
        body = "".join(f"pub const c{i} = {i}\n" for i in range(12)).encode()
        self.write(self.old, "app/src/app/bus.gleam", body)
        self.write(self.new, "app/src/app/platform/bus.gleam", body)
        replaced = self.replacement(
            b"import app/bus.{type Bus,\n  Bus}\nimport app/cost\n\n" + body,
            b"import app/bus.{type Bus,\n  Bus}\n\n" + body,
            b"import app/platform/bus.{type Bus,\n  Bus}\n\n" + body + b"new\n",
            name="app/src/app/user.gleam",
        )
        own = self.write(
            self.suite / "src/server",
            "app/src/app/own.gleam",
            b"import app/bus as events\nimport app/busy\nimport app/cost\n",
        )
        test = self.write(self.suite, "test/own_test.gleam", b"import app/bus\n")
        erlang = self.write(
            self.suite, "test/own_ffi.erl", b"x() -> 'app@bus':new(), app@busy:x().\n"
        )
        writes, _, conflicts = self.plan()
        self.assertEqual(conflicts, [])
        self.assertEqual(
            writes[replaced],
            b"import app/cost\nimport app/platform/bus.{type Bus,\n  Bus}\n\n"
            + body
            + b"new\n",
        )
        self.assertEqual(
            writes[own],
            b"import app/busy\nimport app/cost\nimport app/platform/bus as events\n",
        )
        self.assertEqual(writes[test], b"import app/platform/bus\n")
        self.assertEqual(
            writes[erlang], b"x() -> 'app@platform@bus':new(), app@busy:x().\n"
        )

    def test_attribution_follows_the_new_revision(self) -> None:
        self.write(self.new, "THIRD_PARTY_NOTICES.md", b"new notices\n")
        copies = {
            name: self.write(self.suite, f"LICENSES/albedo-{name}", b"old\n")
            for name in ("THIRD_PARTY_NOTICES.md", "WTFPL.txt")
        }
        own = self.write(
            self.suite, "THIRD_PARTY_NOTICES.md", b"revision " + b"a" * 40 + b"\n"
        )
        self.replacement(theirs=b"base\n")
        self.execute()
        self.assertEqual(
            copies["THIRD_PARTY_NOTICES.md"].read_bytes(), b"new notices\n"
        )
        self.assertEqual(copies["WTFPL.txt"].read_bytes(), b"old\n")
        self.assertEqual(own.read_bytes(), b"revision " + b"b" * 40 + b"\n")

    def test_move_onto_a_suite_file_is_set_aside(self) -> None:
        base = "".join(f"line {i}\n" for i in range(12)).encode()
        self.replacement(base + b"suite\n", base, base, name="old/a.gleam")
        (self.new / "moved").mkdir()
        (self.new / "old/a.gleam").rename(self.new / "moved/a.gleam")
        self.write(self.suite / "src/server", "moved/a.gleam", b"suite only\n")
        _, report = self.execute(apply_conflicts=True)
        self.assertEqual(report["renamed"], {})
        self.assertEqual(
            sorted(report["setAside"]),
            ["src/server/moved/a.gleam", "src/server/old/a.gleam"],
        )

    def test_binary_and_mode_changes_require_review(self) -> None:
        self.replacement(base=b"base\0", theirs=b"new\0")
        self.assertIn("binary", self.plan()[2][0])
        (self.new / "file").chmod(0o755)
        self.assertIn("mode change", self.plan()[2][0])

    def test_bad_baseline_fails_closed(self) -> None:
        self.replacement()
        (self.old / "file").write_bytes(b"wrong")
        self.assertIn("baseline mismatch", self.plan()[2][0])

    def test_lock_rejects_unrelated_updates(self) -> None:
        other = json.loads(json.dumps(self.lock))
        other["nixpkgs"]["rev"] = "changed"
        with self.assertRaises(ValueError):
            u.check_lock(self.lock, other)

    def test_conflict_details_and_no_delta(self) -> None:
        conflicted = self.replacement()
        self.replacement(ours=b"new\n", name="adopted")
        self.replacement(ours=b"base\n", theirs=b"base\n", name="pristine")
        details = {}
        writes, _, unresolved = u.merge_overlay(self.suite, self.old, self.new, details)
        self.assertEqual(len(unresolved), 1)
        self.assertNotIn(conflicted, writes)
        marked = details["conflicts"][conflicted]
        self.assertIn(b"<<<<<<< suite", marked)
        self.assertIn(b"||||||| old-upstream", marked)
        self.assertIn(b">>>>>>> new-upstream", marked)
        self.assertEqual(details["noDelta"], ["server/adopted", "server/pristine"])

    def test_sync_manifests_hashes_pristine_files_for_the_overlay(self) -> None:
        self.write(self.new, "ported.gleam", b"pristine\n")
        self.write(self.suite / "src/server", "ported.gleam", b"suite edit\n")
        self.write(self.suite / "src/server", "suite_only.gleam", b"suite\n")
        self.write(self.suite / "src/client", "cli/x.go", b"suite\n")
        self.write(self.new, "cli/x.go", b"pristine go\n")
        (self.suite / "upstream/pin.json").write_text(json.dumps(self.identities[1]))
        with patch.object(u, "source", return_value=(self.identities[1], self.new)):
            self.assertEqual(u.sync_manifests(self.suite), 0)
        server = (self.suite / "upstream/server.sha256").read_text()
        expected = hashlib.sha256(b"pristine\n").hexdigest()
        self.assertEqual(server, f"{expected}  ported.gleam\n")
        self.assertIn(
            "  cli/x.go\n", (self.suite / "upstream/client.sha256").read_text()
        )
        pin = json.loads((self.suite / "upstream/pin.json").read_text())
        self.assertEqual(pin, self.identities[1])

    def test_rename_hints_follow_rare_identifiers_across_languages(self) -> None:
        base = self.write(
            self.old,
            "legacy.erl",
            b"lazy_catalogue_entry(X) -> discover_operations(X).",
        )
        self.write(
            self.new,
            "ported.gleam",
            b"fn lazy_catalogue_entry(x) { discover_operations(x) }",
        )
        self.write(self.new, "other.gleam", b"fn unrelated_function() { 1 }")
        hints = u.rename_hints([("server/legacy.erl", base)], self.new)
        self.assertEqual(hints["server/legacy.erl"][0], [1.0, "ported.gleam"])

    def test_upstream_changes_list_added_removed_modified(self) -> None:
        self.write(self.old, "same", b"x")
        self.write(self.new, "same", b"x")
        self.write(self.old, "gone", b"x")
        self.write(self.new, "added", b"x")
        self.write(self.old, "edited", b"x")
        self.write(self.new, "edited", b"y")
        self.assertEqual(
            u.upstream_changes(self.old, self.new),
            {"added": ["added"], "removed": ["gone"], "modified": ["edited"]},
        )

    def test_apply_conflicts_writes_markers_pin_and_review(self) -> None:
        p = self.replacement()
        clean = self.replacement(ours=b"base\n", name="clean")
        result, report = self.execute(apply_conflicts=True)
        self.assertEqual(result, 2)
        self.assertEqual(report["status"], "conflicts-written")
        self.assertIn(b"<<<<<<< suite", p.read_bytes())
        self.assertEqual(clean.read_bytes(), b"new\n")
        self.assertEqual(
            json.loads((self.suite / "upstream/pin.json").read_text())["rev"], "b" * 40
        )
        review = Path(report["review"])
        self.assertIn(b"<<<<<<< suite", (review / "src/server/file").read_bytes())
        self.assertEqual(report["conflicts"], ["src/server/file"])

    def test_apply_conflicts_sets_aside_vanished_and_colliding_files(self) -> None:
        gone = self.replacement(ours=b"base\nsuite delta\n")
        (self.new / "file").rename(self.new / "renamed")
        addition = self.write(self.suite / "src/client", "added.go", b"suite\n")
        self.write(self.new, "added.go", b"upstream\n")
        kept = self.replacement(ours=b"base\n", name="kept")
        result, report = self.execute(apply_conflicts=True)
        self.assertEqual((result, report["status"]), (2, "conflicts-written"))
        self.assertFalse(gone.exists())
        self.assertFalse(addition.exists())
        self.assertEqual(kept.read_bytes(), b"new\n")
        self.assertEqual(
            sorted(report["setAside"]), ["src/client/added.go", "src/server/file"]
        )
        review = Path(report["review"]) / "set-aside"
        patch = (review / "src/server/file.patch").read_text()
        self.assertIn("+suite delta", patch)
        self.assertEqual(
            (review / "src/server/file").read_bytes(), b"base\nsuite delta\n"
        )
        manifest = (self.suite / "upstream/server.sha256").read_text()
        self.assertNotIn("  file\n", manifest)

    def test_apply_conflicts_still_refuses_non_text_review(self) -> None:
        self.replacement()
        (self.new / "file").chmod(0o755)
        before = {p: p.read_bytes() for p in self.suite.rglob("*") if p.is_file()}
        result, report = self.execute(apply_conflicts=True)
        self.assertEqual((result, report["status"]), (2, "review-required"))
        self.assertEqual(before, {p: p.read_bytes() for p in before})

    def execute(
        self,
        candidate_identity: dict[str, str] | None = None,
        apply_conflicts: bool = False,
        rev: str | None = None,
    ) -> tuple[int, dict[str, Any]]:
        return execute(
            self.suite,
            self.old,
            self.new,
            self.root / "report.json",
            self.identities[0],
            candidate_identity or self.identities[1],
            apply_conflicts,
            rev,
        )

    def test_transaction_conflict_preserves_pin_lock_and_other_clean_files(
        self,
    ) -> None:
        self.replacement()
        self.replacement(ours=b"base\n", name="clean")
        before = {p: p.read_bytes() for p in self.suite.rglob("*") if p.is_file()}
        result, report = self.execute()
        self.assertEqual(result, 2)
        self.assertEqual(report["status"], "review-required")
        self.assertEqual(before, {p: p.read_bytes() for p in before})

    def test_success_and_noop_repeat(self) -> None:
        p = self.replacement(ours=b"base\n")
        self.assertEqual(self.execute()[1]["status"], "updated")
        self.assertEqual(p.read_bytes(), b"new\n")
        pin = json.loads((self.suite / "upstream/pin.json").read_text())
        self.assertEqual(pin, self.identities[1])
        self.identities[0] = self.identities[1]
        before = (self.suite / ".tack/pins.lock.json").read_bytes()
        result, report = self.execute()
        self.assertEqual(result, 0)
        self.assertEqual(report["status"], "no-change")
        self.assertEqual((self.suite / ".tack/pins.lock.json").read_bytes(), before)

    def test_exact_revision_moves_the_frozen_tack_pin(self) -> None:
        self.replacement(ours=b"base\n")
        rev = "f" * 40
        identity = {"rev": rev, "narHash": "sha256-f"}
        result, report = self.execute(candidate_identity=identity, rev=rev)
        self.assertEqual((result, report["status"]), (0, "updated"))
        lock = json.loads((self.suite / ".tack/pins.lock.json").read_text())
        self.assertEqual(lock["albedo"]["rev"], rev)
        self.assertEqual(
            lock["$declared"]["albedo"], "git+https://example.invalid/albedo"
        )
        self.assertIn(f'frozen = "{rev}"', (self.suite / ".tack/pins.toml").read_text())

    def test_clean_jj_checkout_updates_without_copying_metadata(self) -> None:
        (self.suite / ".jj").mkdir()
        (self.suite / ".jj" / "metadata").write_text("private")
        self.replacement(ours=b"base\n")
        self.assertEqual(self.execute()[1]["status"], "updated")
        self.assertTrue((self.suite / ".jj" / "metadata").exists())

    def test_report_cannot_overwrite_checkout(self) -> None:
        report = self.suite / ".tack/pins.lock.json"
        before = report.read_bytes()
        with (
            patch.object(u, "source") as source,
            self.assertRaisesRegex(ValueError, "outside"),
        ):
            u.update(self.suite, None, report)
        source.assert_not_called()
        self.assertEqual(report.read_bytes(), before)

    def test_report_symlink_cannot_overwrite_checkout(self) -> None:
        report = self.root / "linked-report"
        report.symlink_to(self.suite / ".tack/pins.lock.json")
        with self.assertRaisesRegex(ValueError, "outside"):
            u.update(self.suite, None, report)

    def test_dirty_jj_checkout_is_rejected_without_git(self) -> None:
        (self.suite / ".jj").mkdir()
        with (
            patch.object(u, "run", return_value="M src/server/file") as run,
            self.assertRaisesRegex(ValueError, "clean"),
        ):
            u.update(self.suite, None, self.root / "report.json")
        run.assert_called_once_with("jj", "diff", "--summary", cwd=self.suite)

    def test_apply_rolls_back_on_failure(self) -> None:
        p = self.write(self.suite, "one", b"before")
        q = self.write(self.suite, "two", b"before")
        original = Path.write_bytes
        calls = 0

        def fail_once(path: Path, data: bytes) -> int:
            nonlocal calls
            calls += 1
            if calls == 2:
                raise OSError("fixture disk error")
            return original(path, data)

        with patch.object(Path, "write_bytes", fail_once), self.assertRaises(OSError):
            u.apply({p: None, q: b"after", self.suite / "three": b"new"})
        self.assertEqual(p.read_bytes(), b"before")
        self.assertEqual(q.read_bytes(), b"before")
        self.assertFalse((self.suite / "three").exists())


if __name__ == "__main__":
    unittest.main()
