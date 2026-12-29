"""Supervised-job regressions in the overlaid run plugin: wait_for over split
UTF-8 output, and finished jobs a restarted kernel restores (albedo-suite)."""

import asyncio
import importlib.util
import os
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import patch

SOURCE = Path(
    os.environ.get(
        "ALBEDO_PYTHON_SOURCE",
        Path(__file__).resolve().parents[1] / "src/server/python",
    )
)
sys.path.insert(0, str(SOURCE))
import albedo_api  # noqa: E402, F401  # puts upstream's runtime/ and bindings/ roots on the path
import albedo_capture  # noqa: E402  # imports from the tree put on sys.path above

spec = importlib.util.spec_from_file_location(
    "run_under_test", SOURCE / "bindings/execution/albedo_plugins/run.py"
)
assert spec is not None and spec.loader is not None
plugin: Any = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = plugin
spec.loader.exec_module(plugin)


class PluginCase(unittest.IsolatedAsyncioTestCase):
    """The run plugin with a fresh job book and no daemon behind it."""

    async def asyncSetUp(self) -> None:
        self.plugin = plugin
        state = patch.multiple(
            plugin,
            create=True,
            loop=asyncio.get_running_loop(),
            preview_limit=65536,
        )
        state.start()
        self.addCleanup(state.stop)
        # Upstream keeps the job book and announcer in `_STATE`; the module
        # names alias the book's dicts.
        fresh = plugin._State()  # isolates the plugin's state per test
        fresh.api = SimpleNamespace(
            capture=lambda id: albedo_capture.Capture(id, "job"),
            cell=lambda: None,
            cell_ended=lambda: False,
            forget_output=lambda _id: None,
            host=None,
            send=lambda _frame: None,
            watch_output=lambda _id, _mark: None,
        )
        book = patch.multiple(
            plugin,
            _STATE=fresh,
            jobs=fresh.book.jobs,
            active=fresh.book.active,
            retained=fresh.book.retained,
        )
        book.start()
        self.addCleanup(book.stop)

    async def asyncTearDown(self) -> None:
        await self.plugin.close()
        announcer = self.plugin._STATE.announcer  # the test's own state
        if announcer is not None:
            announcer.cancel()
            await asyncio.gather(announcer, return_exceptions=True)


class JobWaitForTests(PluginCase):
    async def partial_job(self, after: str) -> Any:
        job = self.plugin.start(
            [
                sys.executable,
                "-u",
                "-c",
                "import os, time; os.write(1, b'\\xc3'); " + after,
            ],
            timeout=5,
            traced=False,
        )

        async def captured() -> None:
            while job.capture.seen == 0:  # noqa: ASYNC110  # polls subprocess output bytes
                await asyncio.sleep(0.001)

        await asyncio.wait_for(captured(), 2)
        self.assertEqual(job.capture.tail(), b"\xc3")
        return job

    async def test_wait_for_partial_utf8_times_out_without_stopping_job(self) -> None:
        job = await self.partial_job("time.sleep(3)")
        with self.assertRaisesRegex(TimeoutError, "it is still running"):
            await job.wait_for("ready", timeout=0.02)
        self.assertIsNone(job.exit_code)
        self.assertFalse(job.task.done())
        await job.stop()

    async def test_wait_for_split_utf8_yields_until_character_completes(self) -> None:
        job = await self.partial_job("time.sleep(0.2); os.write(1, b'\\xa9 ready\\n')")
        self.assertEqual(await job.wait_for("é ready", timeout=2), "é ready")
        await job
        self.assertEqual(job.exit_code, 0)


class RestoredJobTests(PluginCase):
    """A finished job that a restarted kernel restored from its spill file."""

    async def asyncSetUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory(prefix="restored job ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        # The kernel's own step: job output outlives it in this directory.
        albedo_capture.prune_spills(str(self.root / "spill"))
        self.addCleanup(albedo_capture.prune_spills, "")
        await super().asyncSetUp()

    async def restored_job(self) -> Any:
        job = self.plugin.run(
            sys.executable,
            "-u",
            "-c",
            "print('hello')",
            env=dict(os.environ),
            timeout=30,
        )
        await job
        self.assertEqual(job.exit_code, 0, job.tail())
        book = self.plugin.save_jobs(str(self.root / "state"))
        self.assertEqual([saved["id"] for saved in book], [job.id])
        # What a kernel restart does to the finished jobs it kept.
        self.plugin.jobs.clear()
        self.plugin.active.clear()
        self.plugin.retained.clear()
        self.plugin.restore_jobs(book, {})
        restored = self.plugin.jobs[job.id]
        self.assertEqual(restored.exit_code, 0)
        self.assertEqual(restored.tail().strip(), "hello")
        return restored

    async def test_restored_job_keeps_its_timeout(self) -> None:
        job = await self.restored_job()
        self.assertEqual(job.timeout, 30)
        self.assertEqual(job.priority, "low")
        self.assertIsNone(job.cell)

    async def test_legacy_record_uses_default_pipeline_timeout(self) -> None:
        job = await self.restored_job()
        saved = job._saved()
        saved.pop("timeout")
        restored = self.plugin.Job._restored(saved, job.capture)
        self.assertEqual(restored.timeout, 300)
        self.assertIsNone(restored.cell)

    async def test_restored_job_pipe_and_stdin_report_retention(self) -> None:
        job = await self.restored_job()
        with self.assertRaisesRegex(ValueError, "exceeded the pipe replay limit"):
            job.pipe(sys.executable, "-c", "pass", env=dict(os.environ))
        with self.assertRaisesRegex(ValueError, "exceeded the pipe replay limit"):
            self.plugin.run(
                sys.executable, "-c", "pass", stdin=job, env=dict(os.environ)
            )
        self.assertEqual(list(self.plugin.jobs), [job.id])


if __name__ == "__main__":
    unittest.main()
