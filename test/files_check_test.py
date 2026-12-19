"""Explicit batch checks: scope, adoption, ordering and post-start conflicts."""

import asyncio
import importlib
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

sys.path.insert(0, os.environ["ALBEDO_FORMATTER_SOURCE"])
import albedo_api  # noqa: F401  # puts upstream's runtime/ and bindings/ roots on the path
import albedo_formatter as formatter
import albedo_linter as linter
from albedo_lsp import Lsp

file_plugin: Any = importlib.import_module("albedo_plugins.files")
# Importing the plugin is what enables the formatting stage in Files.check().
importlib.import_module("albedo_plugins.formatter")
lsp_plugin: Any = importlib.import_module("albedo_plugins.lsp")
importlib.import_module("albedo_plugins.linter")

FIXTURES = Path(__file__).parent / "fixtures"


class FilesCheckTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name).resolve()  # noqa: ASYNC240  # setup before the code under test runs
        self.fs = file_plugin.Files()
        self.control = self.root / "control.json"
        self.control.write_text(json.dumps({"mode": "uppercase"}))
        formatter.configure(
            {
                "formatters": {
                    "upper": {
                        "command": [
                            sys.executable,
                            str(FIXTURES / "formatter-unit.py"),
                            str(self.control),
                        ]
                    }
                },
                "chains": {".py": ["upper"]},
                "timeoutMs": 2000,
            },
            str(self.root),
        )
        self.old_manager = lsp_plugin._STATE.manager
        lsp_plugin._STATE.manager = None
        self.managers = []

    async def asyncTearDown(self) -> None:
        for manager in self.managers:
            await manager.close()
        lsp_plugin._STATE.manager = self.old_manager
        formatter._STATE.root = None
        formatter._STATE.pending.clear()
        linter._STATE.root = None
        linter._STATE.pending.clear()
        formatter._STATE.versions.clear()
        self.temp.cleanup()

    def write(self, name: str = "a.py", content: str = "lower\n") -> Path:
        path = self.root / name
        self.fs.write(str(path), content)
        return path

    def lsp(self) -> Lsp:
        self.log = self.root / "lsp.jsonl"
        manager = Lsp(
            {
                "version": 1,
                "servers": [
                    {
                        "id": "fixture",
                        "bin": sys.executable,
                        "args": [
                            str(FIXTURES / "lsp-server.py"),
                            "--log",
                            str(self.log),
                        ],
                        "include": ["**/*.py"],
                        "languageIdByExtension": {".py": "python"},
                        "diagnosticsWaitMs": 100,
                        "startupTimeoutMs": 1000,
                    }
                ],
            },
            self.root,
        )
        self.managers.append(manager)
        lsp_plugin._STATE.manager = manager
        return manager

    async def test_batch_edit_records_only_the_committed_result(self) -> None:
        manager = self.lsp()
        path = self.root / "batch.py"
        path.write_text("one two\n")
        self.fs.edit(str(path), [("one", "three"), ("two", "four")])
        self.assertEqual(path.read_text(), "three four\n")
        self.assertIn(path, formatter._STATE.pending)
        self.assertIn(path, manager.pending)
        result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertEqual(path.read_text(), "THREE FOUR\n")
        self.assertNotIn(path, formatter._STATE.pending)
        self.assertNotIn(path, manager.pending)

        other = self.write("other.py")
        before = (dict(formatter._STATE.pending), dict(manager.pending))
        with self.assertRaisesRegex(ValueError, "edit 2 of 2 failed"):
            self.fs.edit(str(path), [("THREE", "five"), ("missing", "six")])
        self.assertEqual(path.read_text(), "THREE FOUR\n")
        self.assertEqual((formatter._STATE.pending, manager.pending), before)
        self.assertIn(other, formatter._STATE.pending)

    async def test_completed_manual_formatter_is_adopted(self) -> None:
        path = self.write()
        path.write_text("EXTERNALLY FORMATTED\n")
        result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertFalse(result["formatting"]["changed"])
        self.assertEqual(result["formatting"]["reconciled"], [str(path)])
        self.assertEqual(path.read_text(), "EXTERNALLY FORMATTED\n")
        self.assertEqual((await self.fs.check())["status"], "idle")
        self.assertEqual((await self.fs.check())["formatting"]["status"], "idle")

    async def test_explicit_scope_enrolls_shell_paths_and_leaves_pending(self) -> None:
        first = self.write()
        second = self.write("b.py")
        shell = self.root / "shell.py"
        shell.write_text("shell\n")
        result = await self.fs.check(paths=[first, shell])
        self.assertTrue(result["ok"], result)
        self.assertEqual(
            set(result["formatting"]["changed_paths"]), {str(first), str(shell)}
        )
        self.assertEqual(second.read_text(), "lower\n")
        self.assertEqual(result["pending"]["formatting"], [str(second)])
        self.assertEqual(shell.read_text(), "SHELL\n")

    async def test_both_stages_check_formatted_bytes_in_one_call(self) -> None:
        self.lsp()
        path = self.write(content="bad\n")
        (self.root / "unrelated.py").write_text("BAD")
        result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertFalse(result["clean"])
        self.assertEqual(result["diagnostics"]["status"], "findings")
        self.assertTrue(result["formatting"]["changed"])
        self.assertIn("BAD", result["diagnostics"]["feedback"])
        events = [json.loads(line) for line in self.log.read_text().splitlines()]
        opened = [
            e["params"]["textDocument"]
            for e in events
            if e["event"] == "textDocument/didOpen"
        ]
        self.assertEqual([e["text"] for e in opened], ["BAD\n"])
        self.assertEqual(result["diagnostics"]["checked"], [str(path)])
        self.assertEqual((await self.fs.check())["status"], "idle")

    async def test_failed_formatting_skips_diagnostics_and_retains_work(self) -> None:
        manager = self.lsp()
        path = self.write()
        self.control.write_text(json.dumps({"mode": "failure", "diagnostic": "failed"}))
        result = await self.fs.check()
        self.assertFalse(result["ok"])
        self.assertEqual(result["diagnostics"]["status"], "skipped")
        self.assertIn(path, formatter._STATE.pending)
        self.assertIn(path, manager.pending)
        self.assertFalse(self.log.exists())
        # The retained entry is retried without recording the path again.
        self.control.write_text(json.dumps({"mode": "write", "text": "fixed"}))
        result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertEqual(path.read_text(), "fixed")
        self.assertFalse(formatter._STATE.pending)
        self.assertFalse(manager.pending)

    async def test_linting_reads_formatted_output_and_skips_failed_formatting(
        self,
    ) -> None:
        linter.configure(
            {
                "linters": {
                    "fake": {
                        "command": [
                            sys.executable,
                            str(FIXTURES / "linter-fixture.py"),
                            "regex",
                        ],
                        "pattern": (
                            r"^(?P<path>[^:\n]+):(?P<line>\d+):\d+: "
                            r"\w+\[[^\]]+\]: (?P<message>.*)$"
                        ),
                    }
                },
                "chains": {".py": ["fake"]},
            },
            str(self.root),
        )
        path = self.write(content="bad\n")
        result = await self.fs.check()
        self.assertEqual(path.read_text(), "BAD\n")
        # The fixture flags lowercase "bad", which formatting removed.
        self.assertEqual(result["linting"]["status"], "ok", result)
        self.assertEqual(result["status"], "ok")

        path = self.write(content="bad\n")
        self.control.write_text(json.dumps({"mode": "failure", "diagnostic": "failed"}))
        result = await self.fs.check()
        self.assertFalse(result["ok"])
        self.assertEqual(result["linting"]["status"], "skipped")
        self.assertEqual(result["pending"]["linting"], [str(path)])

    async def test_disabled_remote_and_unmatched_do_not_fabricate_passes(self) -> None:
        formatter._STATE.root = None
        result = await self.fs.check()
        self.assertEqual(result["status"], "disabled")
        self.assertIsNone(result["ok"])
        self.assertIsNone(result["clean"])
        with patch.dict(os.environ, {"ALBEDO_REMOTE_TARGET": "remote"}):
            self.assertEqual((await self.fs.check())["status"], "unsupported")
        formatter.configure({}, str(self.root))
        self.write("note.txt")
        result = await self.fs.check()
        self.assertEqual(result["status"], "unmatched")
        self.assertIsNone(result["clean"])

    async def test_post_start_external_edit_is_never_overwritten(self) -> None:
        path = self.write()

        async def edit(argv: list[str], cwd: Path, **kwargs: bool | None) -> None:
            Path(argv[-1]).write_text("FORMATTED")  # noqa: ASYNC240  # stand-in for the subprocess; blocking I/O keeps the batch deterministic
            path.write_text("USER EDIT")

        with patch.object(formatter, "_run", edit):
            result = await self.fs.check()
        self.assertFalse(result["ok"])
        self.assertEqual(path.read_text(), "USER EDIT")
        self.assertIn(path, formatter._STATE.pending)
        self.assertIn(str(path), result["conflicts"])
        self.assertFalse(list(self.root.glob("albedo-format-*")))

    async def test_same_bytes_new_edit_generation_is_not_lost(self) -> None:
        path = self.write()

        async def record_again(
            argv: list[str], cwd: Path, **kwargs: bool | None
        ) -> None:
            formatter.record(path)

        with patch.object(formatter, "_run", record_again):
            result = await self.fs.check()
        self.assertFalse(result["ok"])
        self.assertIn(path, formatter._STATE.pending)
        self.assertIn("edited during", result["formatting"]["error"])

    async def test_two_files_instances_serialize_whole_batches(self) -> None:
        self.write()
        entered, release = asyncio.Event(), asyncio.Event()

        async def blocked(argv: list[str], cwd: Path, **kwargs: bool | None) -> None:
            entered.set()
            await release.wait()

        with patch.object(formatter, "_run", blocked):
            first = asyncio.create_task(self.fs.check())
            await entered.wait()
            second = asyncio.create_task(file_plugin.Files().check())
            await asyncio.sleep(0)
            self.assertFalse(second.done())
            release.set()
            one, two = await asyncio.gather(first, second)
        self.assertTrue(one["ok"], one)
        self.assertEqual(two["status"], "idle")

    async def test_new_paths_arriving_during_batch_remain_pending(self) -> None:
        self.write()
        extra = self.root / "extra.py"

        async def write_extra(
            argv: list[str], cwd: Path, **kwargs: bool | None
        ) -> None:
            self.fs.write(str(extra), "new")

        with patch.object(formatter, "_run", write_extra):
            result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertEqual(result["pending"]["formatting"], [str(extra)])

    async def test_lsp_only_rechecks_entire_batch_stability(self) -> None:
        for timing in ("after_first", "before_second"):
            with self.subTest(timing=timing):
                formatter._STATE.root = None
                manager = self.lsp()
                self.write("a.py", "A")
                self.write("b.py", "B")
                order = list(manager.pending)
                target = order[0] if timing == "after_first" else order[1]

                async def diagnose(path: Path, **kwargs: str) -> dict[str, list[Any]]:
                    if path == (order[1] if timing == "after_first" else order[0]):  # noqa: B023  # called within this iteration
                        target.write_text("NEW UNCHECKED")  # noqa: B023  # called within this iteration
                    return {"diagnostics": []}

                with patch.object(manager, "diagnostics", diagnose):
                    result = await self.fs.check()
                self.assertFalse(result["ok"], result)
                self.assertFalse(result["clean"])
                self.assertIn(str(target), result["conflicts"])
                self.assertIn(target, manager.pending)
                await manager.close()

    async def test_cancel_after_formatting_requeues_and_cleans_versions(self) -> None:
        manager = self.lsp()
        first, second = self.write(), self.write("b.py")
        entered = asyncio.Event()

        async def blocked(path: Path, **kwargs: str) -> dict[str, list[Any]]:
            if path == list(manager.pending)[-1]:
                first.write_text("USER CHANGE")
                entered.set()
                await asyncio.Event().wait()
            return {"diagnostics": []}

        with patch.object(manager, "diagnostics", blocked):
            task = asyncio.create_task(self.fs.check())
            await entered.wait()
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task
        self.assertEqual(first.read_text(), "USER CHANGE")
        self.assertIn(first, formatter._STATE.pending)
        self.assertIn(first, manager.pending)
        self.assertIn(second, manager.pending)
        self.assertTrue(set(formatter._STATE.versions) <= set(formatter._STATE.pending))

    async def test_capacity_rejection_has_no_tracking_side_effects(self) -> None:
        path = self.root / "extra.py"
        path.write_text("extra")
        for index in range(1024):
            formatter._STATE.pending[self.root / f"existing{index}.py"] = "pending"
        before = dict(formatter._STATE.pending)
        result = await self.fs.check(paths=[path])
        self.assertFalse(result["ok"])
        self.assertIn("capacity", result["error"])
        self.assertEqual(formatter._STATE.pending, before)
        self.assertFalse(formatter._STATE.overflow)

        formatter._STATE.root = None
        manager = self.lsp()
        for index in range(1024):
            manager.pending[self.root / f"existing{index}.py"] = index
        before = dict(manager.pending)
        result = await self.fs.check(paths=[path])
        self.assertFalse(result["ok"])
        self.assertIn("capacity", result["error"])
        self.assertEqual(manager.pending, before)
        self.assertFalse(manager.overflow)

    async def test_partial_formatting_success_is_not_lost_on_later_failure(
        self,
    ) -> None:
        manager = self.lsp()
        first, second = self.write(), self.write("b.py")

        async def partial(argv: list[str], cwd: Path, **kwargs: bool | None) -> None:
            staged = Path(argv[-1])
            if staged.name == "b.py":
                raise ValueError("later formatter failed")
            staged.write_text(staged.read_text().upper())  # noqa: ASYNC240  # stand-in for the subprocess; blocking I/O keeps the batch deterministic

        with patch.object(formatter, "_run", partial):
            result = await self.fs.check()
        self.assertFalse(result["ok"])
        self.assertEqual(result["formatting"]["changed_paths"], [str(first)])
        self.assertEqual(result["pending"]["formatting"], [str(second)])
        self.assertEqual(result["diagnostics"]["status"], "skipped")
        self.assertEqual(set(manager.pending), {first, second})
        self.assertFalse(self.log.exists())

    async def test_secret_store_is_refused_by_edit_and_write(self) -> None:
        home = self.root / "albedo-home"
        home.mkdir()
        creds = home / "creds.json"
        creds.write_text(
            json.dumps({"fake": {"refresh": "rt-fake", "refresh2": "rt-fake"}})
        )
        link = self.root / "linked-creds.json"
        link.symlink_to(creds)
        plain = home / "settings.json"
        plain.write_text("keep\n")
        with patch.dict(os.environ, {"ALBEDO_HOME": str(home)}):
            # A duplicated match is what prints surrounding credential lines.
            with self.assertRaises(PermissionError):
                self.fs.edit(str(creds), "rt-fake", "replaced")
            with self.assertRaises(PermissionError):
                self.fs.edit(str(link), "rt-fake", "replaced")
            with self.assertRaises(PermissionError):
                self.fs.write(str(creds), "REPLACED\n")
            with self.assertRaises(PermissionError):
                self.fs.write(str(link), "REPLACED\n")
            self.fs.write(str(plain), "other\n")
            self.assertEqual(plain.read_text(), "other\n")
        self.assertEqual(creds.read_text().count("rt-fake"), 2)
        self.assertNotIn("REPLACED", creds.read_text())

    async def test_symlink_edit_and_write_track_the_canonical_file(self) -> None:
        manager = self.lsp()
        real = self.root / "real.py"
        real.write_text("alpha\n")
        link = self.root / "link.py"
        link.symlink_to(real)
        self.fs.edit(str(link), "alpha", "beta")
        self.assertEqual(real.read_text(), "beta\n")
        self.assertTrue(link.is_symlink())
        self.assertEqual(set(formatter._STATE.pending), {real})
        self.assertEqual(set(manager.pending), {real})
        result = await self.fs.check()
        self.assertTrue(result["ok"], result)
        self.assertEqual(result["paths"], [str(real)])
        self.assertEqual(real.read_text(), "BETA\n")
        self.assertFalse(formatter._STATE.pending)
        self.assertFalse(manager.pending)
        self.fs.write(str(link), "gamma\n")
        self.assertEqual(real.read_text(), "gamma\n")
        self.assertEqual(set(formatter._STATE.pending), {real})
        self.assertEqual(set(manager.pending), {real})

    async def test_symlink_escape_remains_visible_to_checks(self) -> None:
        manager = self.lsp()
        with tempfile.TemporaryDirectory() as outside:
            real = Path(outside) / "outside.py"
            real.write_text("before\n")
            link = self.root / "escape.py"
            link.symlink_to(real)
            self.fs.write(str(link), "after\n")
            self.assertIn(link, formatter._STATE.pending)
            self.assertIn(link, manager.pending)
            result = await self.fs.check()
            self.assertFalse(result["ok"], result)
            self.assertIn("without symlinks", result["error"])

    async def test_invalid_paths_rejected_without_enrollment(self) -> None:
        path = self.write()
        link = self.root / "link.py"
        link.symlink_to(path)
        before = dict(formatter._STATE.pending)
        for scope in ([link], [self.root / "missing.py"], list(range(1025))):
            result = await self.fs.check(paths=scope)
            self.assertFalse(result["ok"])
            self.assertEqual(formatter._STATE.pending, before)


if __name__ == "__main__":
    unittest.main()
