"""Targeted subprocess tests for the temporary LSP runtime."""

import asyncio
import importlib.util
import json
import os
import sys
import tempfile
import types
import unittest
from collections.abc import Callable
from pathlib import Path
from typing import Any, ClassVar
from unittest.mock import AsyncMock, patch

SOURCE = Path(
    os.environ.get(
        "ALBEDO_LSP_SOURCE",
        Path(__file__).resolve().parents[1] / "src/server/python",
    )
)
sys.path.insert(0, str(SOURCE))
import albedo_lsp  # noqa: E402  # imports from the tree put on sys.path above
from albedo_lsp import Lsp, LspError  # noqa: E402  # imports from the tree put on sys.path above

FIXTURE = Path(__file__).resolve().parent / "fixtures/lsp-server.py"


class LspTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.path = self.root / "test.nix"
        self.path.write_text("BAD😀x\n")
        self.log = self.root / "log"
        self.managers = []

    def manager(self, mode: str = "normal", **overrides: list[str] | int | str) -> Lsp:
        server = {
            "id": "fixture",
            "bin": sys.executable,
            "args": [str(FIXTURE), "--mode", mode, "--log", str(self.log)],
            "include": ["**/*.nix"],
            "languageIdByExtension": {".nix": "nix"},
            # Parallel flake checks can delay interpreter start by seconds.
            "startupTimeoutMs": 3000,
            "diagnosticsWaitMs": 100,
            "rootMarkers": [".git"],
            "settings": {"fixture": {"hello": True}},
        }
        server.update(overrides)
        manager = Lsp({"version": 1, "servers": [server]}, self.root)
        self.managers.append(manager)
        return manager

    def logs(self) -> list[dict[str, Any]]:
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    async def asyncTearDown(self) -> None:
        for manager in self.managers:
            await manager.close()
        self.temp.cleanup()

    async def test_deferred_diagnostics_and_edit_scope(self) -> None:
        manager = self.manager()
        manager.record(self.path)
        self.assertFalse(self.log.exists())
        first = await manager.finish()
        self.assertTrue(first["ok"], first)
        self.assertIn("BAD", first["feedback"])
        self.assertNotIn("stale", first["feedback"])
        self.assertEqual((await manager.finish())["feedback"], "")
        self.path.write_text("clean")
        manager.record(self.path)
        self.assertEqual((await manager.finish())["feedback"], "")
        self.assertEqual(
            len([e for e in self.logs() if e["event"] == "textDocument/didChange"]), 1
        )
        ignored = self.root / "ignored.txt"
        ignored.write_text("BAD")
        manager.record(ignored)
        self.assertTrue((await manager.finish())["ok"])
        self.assertEqual(manager.pending, {})

    async def test_deferred_all_matching_servers(self) -> None:
        manager = self.manager()
        manager.config.append({**manager.config[0], "id": "other"})
        manager.record(self.path)
        result = await manager.finish()
        self.assertTrue(result["ok"], result)
        self.assertIn('"server": "fixture"', result["feedback"])
        self.assertIn('"server": "other"', result["feedback"])

    async def test_failed_retries_preserve_cause_and_do_not_replay(self) -> None:
        manager = self.manager("death")
        manager.record(self.path)
        first = await manager.finish()
        self.assertFalse(first["ok"])
        self.assertIn("fixture", first["error"])
        self.assertIn(str(self.path), first["error"])
        self.assertIn("stdout closed (EOF)", first["error"])
        self.assertIn("fixture startup failed", first["error"])
        cause = manager.clients["fixture"].failure
        log_count = len(self.logs())
        reports = [(await manager.finish())["error"] for _ in range(10)]
        self.assertEqual(len(set(reports)), 1)
        self.assertEqual(reports[0].count("close explicitly"), 1)
        self.assertIn("await lsp.close('fixture')", reports[0])
        self.assertEqual(manager.clients["fixture"].failure, cause)
        self.assertEqual(len(self.logs()), log_count)
        self.assertIn(self.path, manager.pending)
        await manager.close("fixture")
        manager.config[0]["args"][2] = "normal"
        self.assertTrue((await manager.finish())["ok"])

    async def test_deferred_concurrent_edit(self) -> None:
        manager = self.manager()
        manager.record(self.path)
        original = manager.diagnostics

        async def changed(*args: Path, **kwargs: str) -> dict[str, Any]:
            result = await original(*args, **kwargs)
            self.path.write_text("clean")
            manager.record(self.path)
            return result

        with patch.object(manager, "diagnostics", changed):
            result = await manager.finish()
        self.assertFalse(result["ok"])
        self.assertIn("changed during", result["error"])
        self.assertIn(self.path, manager.pending)
        self.assertEqual((await manager.finish())["feedback"], "")

    async def test_deferred_tracking_and_feedback_caps(self) -> None:
        manager = self.manager()
        manager.record(self.path)
        self.assertTrue((await manager.finish())["ok"])
        self.assertTrue(self.log.exists())
        manager.record(self.path)
        report = {
            "server": "fixture",
            "path": str(self.path),
            "version": 1,
            "diagnostics": [{"message": "x" * 100000}],
        }
        with patch.object(manager, "diagnostics", AsyncMock(return_value=report)):
            result = await manager.finish()
        self.assertLessEqual(len(result["feedback"]), 16400)
        self.assertIn("truncated", result["feedback"])
        for index in range(1025):
            manager.record(self.root / f"queued{index}.nix")
        self.assertEqual(len(manager.pending), 1024)
        result = await manager.finish()
        self.assertFalse(result["ok"])
        self.assertIn("1024", result["error"])

    async def test_invalid_reference_argument_keeps_live_server(self) -> None:
        manager = self.manager()
        first = await manager.diagnostics("test.nix")
        self.assertTrue(first["diagnostics"])
        client = manager.clients["fixture"]
        pid = client.proc.pid
        self.assertEqual(manager.servers()[0]["state"], "loaded")
        with self.assertRaises(ValueError):
            await manager.references("test.nix", 0, 0, include_declaration="yes")
        self.assertEqual(manager.servers()[0]["state"], "loaded")
        self.assertIsNone(client.failure)
        self.assertEqual(client.proc.pid, pid)
        self.assertEqual(
            len([e for e in self.logs() if e["event"] == "textDocument/references"]), 0
        )
        references = await manager.references(
            "test.nix", 0, 0, include_declaration=False
        )
        self.assertTrue(references["result"])
        self.assertEqual(manager.clients["fixture"].proc.pid, pid)
        self.assertEqual(sum(e["event"] == "START" for e in self.logs()), 1)
        context = next(
            e for e in self.logs() if e["event"] == "textDocument/references"
        )
        self.assertFalse(context["params"]["context"]["includeDeclaration"])

    async def test_deferred_disabled_and_scope(self) -> None:
        manager = self.manager(enabled=False)
        manager.record(self.path)
        self.assertTrue((await manager.finish())["ok"])
        self.assertFalse(self.log.exists())
        with tempfile.TemporaryDirectory() as outside:
            target = Path(outside) / "outside.nix"
            target.write_text("BAD")
            manager.record(target)
            self.assertEqual(manager.pending, {})

    async def test_operation_admission_bounds_snapshot_queue(self) -> None:
        manager = self.manager()
        await manager.diagnostics("test.nix")
        client = manager.clients["fixture"]
        await client.lock.acquire()
        tasks = []
        try:
            with patch.object(manager, "snapshot", wraps=manager.snapshot) as snapshot:
                tasks = [
                    asyncio.create_task(manager.diagnostics("test.nix"))
                    for _ in range(albedo_lsp.MAX_OPERATIONS)
                ]
                await asyncio.sleep(0)
                self.assertEqual(manager.active_operations, albedo_lsp.MAX_OPERATIONS)
                self.assertEqual(snapshot.call_count, albedo_lsp.MAX_OPERATIONS)
                with self.assertRaisesRegex(LspError, "operation limit"):
                    await manager.diagnostics("test.nix")
                self.assertEqual(snapshot.call_count, albedo_lsp.MAX_OPERATIONS)
                for task in tasks:
                    task.cancel()
                await asyncio.gather(*tasks, return_exceptions=True)
                self.assertEqual(manager.active_operations, 0)
        finally:
            client.lock.release()
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
        self.assertTrue((await manager.diagnostics("test.nix"))["diagnostics"])

    async def test_cancelled_graceful_close_reaps_process(self) -> None:
        manager = self.manager("shutdown-timeout")
        await manager.diagnostics("test.nix")
        pid = manager.clients["fixture"].proc.pid
        closing = asyncio.create_task(manager.close())
        try:
            async with asyncio.timeout(2):
                while not any(e["event"] == "shutdown" for e in self.logs()):  # noqa: ASYNC110  # polls the fixture server's log
                    await asyncio.sleep(0.01)
            closing.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await asyncio.wait_for(closing, 4)
            self.assertEqual(manager.clients, {})
            self.assertNotIn(pid, albedo_lsp._PROCESSES)
            with self.assertRaises(ProcessLookupError):
                os.kill(pid, 0)
        finally:
            if not closing.done():
                closing.cancel()
                await asyncio.gather(closing, return_exceptions=True)

    async def test_idle_shutdown_and_lazy_restart_with_fresh_documents(self) -> None:
        manager = self.manager()
        with patch.object(albedo_lsp, "IDLE_SECONDS", 0.05):
            first = await manager.diagnostics("test.nix")
            client = manager.clients["fixture"]
            proc = client.proc
            manager.record(self.path)
            await asyncio.wait_for(proc.wait(), 3)
            await asyncio.gather(*manager.idle_tasks)
            self.assertEqual(manager.servers()[0]["state"], "unloaded")
            self.assertNotIn(proc.pid, albedo_lsp._PROCESSES)
            self.assertIn(self.path, manager.pending)
            self.assertEqual(client.docs, {})
            self.path.write_text("clean")
            checked = await manager.finish()
            self.assertTrue(checked["ok"], checked)
            self.assertEqual(checked["feedback"], "")
            second = manager.clients["fixture"].proc
            self.assertNotEqual(second.pid, proc.pid)
            self.assertEqual(first["version"], 1)
            self.assertEqual(len([e for e in self.logs() if e["event"] == "START"]), 2)
            opened = [e for e in self.logs() if e["event"] == "textDocument/didOpen"]
            self.assertEqual(
                [e["params"]["textDocument"]["version"] for e in opened], [1, 1]
            )

    async def test_idle_shutdown_does_not_interrupt_active_or_queued_requests(
        self,
    ) -> None:
        manager = self.manager()
        await manager.diagnostics("test.nix")
        client = manager.clients["fixture"]
        timer = manager.idle_timer
        async with client.lock:
            task = asyncio.create_task(manager.hover("test.nix", 0, 0))
            await asyncio.sleep(0)
            self.assertTrue(timer.cancelled())
            self.assertEqual(manager.active_operations, 1)
            await manager._close(None, idle=True)
            self.assertIsNone(client.proc.returncode)
        await task
        self.assertIsNotNone(manager.idle_timer)
        # An expiry queued before newer activity must not consume its new grace.
        await manager._close(None, idle=True)
        self.assertIsNone(client.proc.returncode)

    async def test_idle_shutdown_kills_unresponsive_server_and_close_cancels_timer(
        self,
    ) -> None:
        manager = self.manager("shutdown-timeout")
        with patch.object(albedo_lsp, "IDLE_SECONDS", 0.05):
            await manager.diagnostics("test.nix")
            proc = manager.clients["fixture"].proc
            await asyncio.wait_for(proc.wait(), 3)
            await asyncio.gather(*manager.idle_tasks)
        self.assertEqual(manager.clients, {})
        manager.config[0]["args"][2] = "normal"
        await manager.diagnostics("test.nix")
        timer = manager.idle_timer
        await manager.close()
        self.assertTrue(timer.cancelled())
        self.assertIsNone(manager.idle_timer)
        self.assertEqual(manager.idle_tasks, set())

    async def test_rejected_close_keeps_idle_shutdown_armed(self) -> None:
        manager = self.manager()
        await manager.diagnostics("test.nix")
        self.assertIsNotNone(manager.idle_timer)
        with self.assertRaisesRegex(LspError, "unknown LSP server"):
            await manager.close("typo")
        self.assertEqual(manager.servers()[0]["state"], "loaded")
        self.assertIsNotNone(
            manager.idle_timer, "a rejected close disarmed idle shutdown"
        )
        self.assertFalse(manager.idle_timer.cancelled())
        # The retained client still shuts itself down when that grace expires.
        with patch.object(albedo_lsp, "IDLE_SECONDS", 0.05):
            manager.cancel_idle()
            manager.arm_idle()
            proc = manager.clients["fixture"].proc
            await asyncio.wait_for(proc.wait(), 3)
            await asyncio.gather(*manager.idle_tasks)
        self.assertEqual(manager.clients, {})

    async def test_lazy_refresh_and_navigation(self) -> None:
        manager = self.manager()
        self.assertEqual(manager.servers()[0]["state"], "unloaded")
        self.assertFalse(self.log.exists())
        result = await manager.diagnostics("test.nix")
        self.assertEqual(result["diagnostics"][0]["message"], "BAD😀x\n")
        hover = await manager.hover("test.nix", 0, 5)
        self.assertEqual(hover["result"]["position"]["character"], 5)
        with self.assertRaises(ValueError):
            await manager.hover("test.nix", 0, 4)
        self.assertTrue((await manager.definition("test.nix", 0, 0))["result"])
        self.assertTrue(
            (await manager.references("test.nix", 0, 0, include_declaration=False))[
                "result"
            ]
        )
        self.assertTrue((await manager.symbols("test.nix"))["result"])
        self.path.write_text("clean\n")
        refreshed = await manager.diagnostics("test.nix")
        self.assertEqual(refreshed["version"], 2)
        self.assertEqual(refreshed["diagnostics"], [])
        events = self.logs()
        self.assertEqual(sum(e["event"] == "START" for e in events), 1)
        self.assertEqual(
            next(e for e in events if e["event"] == "START")["cwd"], str(self.root)
        )
        config = next(
            e
            for e in events
            if e["event"] == "response" and e["message"]["id"] == "config"
        )
        self.assertEqual(config["message"]["result"][0], {"hello": True})
        edit = next(
            e
            for e in events
            if e["event"] == "response" and e["message"]["id"] == "edit"
        )
        self.assertFalse(edit["message"]["result"]["applied"])

    async def test_failure_modes_no_replay(self) -> None:
        async def attempt(manager: Lsp, mode: str) -> None:
            if mode in ("unsupported", "error", "request-timeout"):
                await manager.hover("test.nix", 0, 0)
            else:
                await manager.diagnostics("test.nix")

        for mode in (
            "death",
            "malformed",
            "oversized",
            "timeout",
            "no-diagnostics",
            "request-timeout",
            "unsupported",
            "error",
        ):
            with self.subTest(mode=mode):
                if mode == "request-timeout":
                    manager = self.manager(mode, requestTimeoutMs=300)
                    with self.assertRaisesRegex(LspError, "timed out"):
                        await attempt(manager, mode)
                else:
                    manager = self.manager(mode)
                    with self.assertRaises(LspError):
                        await attempt(manager, mode)
                self.assertEqual(manager.servers()[0]["state"], "failed")
                before = len(self.logs())
                with self.assertRaises(LspError):
                    await manager.diagnostics("test.nix")
                self.assertEqual(len(self.logs()), before)
                await manager.close()
        # An idle sweep never revives or rewrites a failed server.
        manager = self.manager("death")
        with self.assertRaises(LspError):
            await manager.diagnostics("test.nix")
        cause = manager.clients["fixture"].failure
        self.assertIsNone(manager.idle_timer)
        await manager._close(None, idle=True)
        self.assertEqual(manager.clients["fixture"].failure, cause)
        before = len(self.logs())
        with self.assertRaisesRegex(LspError, "close explicitly"):
            await manager.diagnostics("test.nix")
        self.assertEqual(len(self.logs()), before)

    async def test_cancel_reaps_process(self) -> None:
        manager = self.manager("timeout", startupTimeoutMs=5000)
        task = asyncio.create_task(manager.diagnostics("test.nix"))
        # Synchronize on actual process creation, without depending on log flushing.
        for _ in range(1000):
            if manager.clients and manager.clients["fixture"].proc:
                break
            await asyncio.sleep(0.001)
        proc = manager.clients["fixture"].proc
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await task
        self.assertIsNotNone(proc.returncode)
        with self.assertRaises(ProcessLookupError):
            os.kill(proc.pid, 0)
        # Combining close() with an in-flight start reaps without reviving either.
        manager = self.manager("timeout", startupTimeoutMs=5000)
        task = asyncio.create_task(manager.diagnostics("test.nix"))
        for _ in range(1000):
            if manager.clients and manager.clients["fixture"].proc:
                break
            await asyncio.sleep(0.001)
        await asyncio.wait_for(manager.close(), 2)
        with self.assertRaises(LspError):
            await task
        self.assertEqual(manager.servers()[0]["state"], "unloaded")

    async def test_path_and_config_rejections(self) -> None:
        manager = self.manager()
        with tempfile.TemporaryDirectory() as outside:
            target = Path(outside) / "outside.nix"
            target.write_text("BAD")
            (self.root / "link.nix").symlink_to(target)
            for path in (target, "link.nix"):
                with self.assertRaises(LspError):
                    await manager.diagnostics(path)
        self.assertFalse(self.log.exists())
        for config in ([], {"version": True}, {"servers": [None]}, {"servers": [{}]}):
            with self.assertRaises(ValueError):
                Lsp(config, self.root)
        for overrides in (
            {"enabled": 1},
            {"args": "oops"},
            {"diagnosticsWaitMs": 0},
            {"requestTimeoutMs": 0},
            {"settings": []},
            {"rootMarkers": ["../escape"]},
        ):
            with self.assertRaises(ValueError):
                self.manager(**overrides)

    async def test_caps_ambiguity_and_eviction(self) -> None:
        manager = self.manager()
        manager.config.append({**manager.config[0], "id": "other"})
        with self.assertRaisesRegex(LspError, "ambiguous"):
            await manager.diagnostics("test.nix")
        self.assertFalse(self.log.exists())
        manager.config.pop()
        for index in range(34):
            path = self.root / f"file{index}.nix"
            path.write_text("clean")
            await manager.diagnostics(path.name)
        self.assertEqual(len(manager.clients["fixture"].docs), 32)
        self.assertEqual(
            sum(e["event"] == "textDocument/didClose" for e in self.logs()), 2
        )
        big = self.root / "big.nix"
        with big.open("wb") as handle:
            handle.truncate(albedo_lsp.MAX_BYTES + 1)
        with self.assertRaisesRegex(LspError, "8 MiB"):
            await manager.diagnostics(big.name)
        manager.clients.update(
            {f"placeholder{i}": manager.clients["fixture"] for i in range(7)}
        )
        manager.config.append({**manager.config[0], "id": "ninth"})
        with self.assertRaisesRegex(LspError, "limit"):
            await manager.diagnostics("test.nix", server="ninth")
        for key in list(manager.clients):
            if key.startswith("placeholder"):
                del manager.clients[key]

    async def test_root_and_stderr_bound(self) -> None:
        nested = self.root / "project"
        nested.mkdir()
        (nested / ".git").mkdir()
        (nested / "inner").mkdir()
        (nested / "inner/test.nix").write_text("clean")
        manager = self.manager("stderr")
        await manager.diagnostics("project/inner/test.nix")
        start = next(e for e in self.logs() if e["event"] == "START")
        initialize = next(e for e in self.logs() if e["event"] == "initialize")
        self.assertEqual(start["cwd"], str(nested))
        self.assertEqual(initialize["params"]["rootUri"], nested.as_uri())
        self.assertLessEqual(len(manager.clients["fixture"].stderr), 16384)

    async def test_other_project_root_requires_close(self) -> None:
        manager = self.manager()
        for name in ("first", "second"):
            folder = self.root / name
            folder.mkdir()
            (folder / ".git").mkdir()
            (folder / "file.nix").write_text("clean")
        await manager.diagnostics("first/file.nix")
        with self.assertRaisesRegex(LspError, "different project root"):
            await manager.diagnostics("second/file.nix")
        self.assertEqual(sum(e["event"] == "START" for e in self.logs()), 1)
        await manager.close("fixture")
        await manager.diagnostics("second/file.nix")
        self.assertEqual(sum(e["event"] == "START" for e in self.logs()), 2)

    async def test_plugin_remote_and_cleanup(self) -> None:
        spec = importlib.util.spec_from_file_location(
            "temporary_lsp_plugin", SOURCE / "albedo_plugins/lsp.py"
        )
        assert spec is not None and spec.loader is not None
        plugin = importlib.util.module_from_spec(spec)
        # This source overlay may lack the upstream API; supply only its interface.
        stub = types.ModuleType("albedo_api")
        stub.PythonApi = object
        with patch.dict(sys.modules, {"albedo_api": stub}):
            spec.loader.exec_module(plugin)

        class Api:
            callbacks: ClassVar[list[Any]] = []

            async def host(self, name: str, _params: dict[str, Any]) -> dict[str, Any]:
                self.name = name
                return {}

            def on_shutdown(self, callback: Callable[..., Any]) -> None:
                self.callbacks.append(callback)

        api = Api()
        with patch.dict(os.environ, {"ALBEDO_REMOTE_TARGET": "remote"}):
            self.assertEqual(await plugin.setup(api), {})
        with patch.dict(os.environ, {}, clear=True):
            exports = await plugin.setup(api)
        self.assertEqual(api.name, "lsp.config")
        self.assertIn("lsp", exports)
        self.assertEqual(len(api.callbacks), 1)
        await api.callbacks[0]()


if __name__ == "__main__":
    unittest.main()
