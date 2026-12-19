"""RTK argv grammar and supervised-job output regressions."""

import asyncio
import os
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

sys.path.insert(
    0,
    os.environ.get(
        "ALBEDO_RTK_SOURCE",
        str(Path(__file__).resolve().parents[1] / "src/server/python"),
    ),
)
import albedo_rtk


class RtkRoutingTests(unittest.TestCase):
    def test_agent_instructions_do_not_expose_routing(self) -> None:
        # The run instructions are upstream's, with the suite's wording applied
        # by the prompt_docs overrides.
        prompt_docs = (
            Path(__file__).resolve().parents[1]
            / "src/server/apps/albedo/src/albedo/composition/prompt_docs.gleam"
        )
        if not prompt_docs.exists():
            self.skipTest("source overlay is unavailable")
        _, marker, overrides = prompt_docs.read_text().partition(
            "pub const overrides ="
        )
        self.assertTrue(marker, "instruction overrides moved")
        self.assertNotIn("rtk", overrides.partition("\n]\n")[0].lower())

    def test_supported_grammar(self) -> None:
        for argv in (
            ["cargo", "test", "a b", "--", "--nocapture"],
            ["go", "build", "./..."],
            ["git", "diff", "--", "a b"],
            ["rg", "-F", "$(touch PWN);*"],
            ["wc", "-l"],
            ["ls", "-lah", "a b"],
            ["pytest", "tests/a b.py"],
        ):
            with (
                self.subTest(argv=argv),
                patch("albedo_rtk.shutil.which", return_value="/tools/rtk"),
            ):
                self.assertEqual(albedo_rtk.route(argv, None), ["/tools/rtk", *argv])

    def test_native_identity_and_unsupported_grammar(self) -> None:
        for argv in (
            ["rtk", "ls"],
            ["/tools/rtk", "ls"],
            ["/tools/cargo", "test"],
            ["cargo", "+nightly", "test"],
            ["cargo", "metadata"],
            ["git", "-C", "a b", "status"],
            ["jj", "status"],
            ["ls", "--", "-file"],
            ["ls", "--sort", "size"],
            ["pytest", "--", "-file"],
            ["wc", "-"],
            ["rg", "--help"],
            ["ls", "--ultra-compact"],
            ["rg", "--json", "x"],
            ["cargo", "check", "--message-format=json"],
            ["git", "status", "--porcelain"],
        ):
            with (
                self.subTest(argv=argv),
                patch(
                    "albedo_rtk.shutil.which",
                    side_effect=AssertionError("unexpected RTK probe"),
                ),
            ):
                self.assertEqual(albedo_rtk.route(argv, {}), argv)

    def test_missing_required_rtk_is_not_native_fallback(self) -> None:
        with patch("albedo_rtk.shutil.which", return_value=None) as which:
            with self.assertRaisesRegex(FileNotFoundError, "no native fallback"):
                albedo_rtk.route(["ls"], {"PATH": "/empty"})
            which.assert_called_once_with("rtk", path="/empty")

    def test_stdin_grammar(self) -> None:
        self.assertTrue(albedo_rtk.supported(["rg", "match"], stdin=True))
        self.assertTrue(albedo_rtk.supported(["wc", "-l"], stdin=True))
        for argv in (["cargo", "test"], ["go", "build"], ["ls"], ["pytest"]):
            self.assertFalse(albedo_rtk.supported(argv, stdin=True))


class JobWaitForTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        from rtk_e2e_test import albedo_capture, plugin

        self.plugin = plugin
        state = patch.multiple(
            plugin,
            create=True,
            loop=asyncio.get_running_loop(),
            capture_factory=lambda id: albedo_capture.Capture(id, "job"),
            preview_limit=65536,
            send=lambda _frame: None,
            host=None,
            watch_output=None,
            forget_output=None,
            owed={},
        )
        state.start()
        self.addCleanup(state.stop)
        # Upstream keeps the job book and announcer in `_STATE`; the module
        # names alias the book's dicts.
        fresh = plugin._State()  # isolates the plugin's state per test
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


class RestoredJobTests(unittest.IsolatedAsyncioTestCase):
    """A finished job that a restarted kernel restored from its spill file."""

    async def asyncSetUp(self) -> None:
        from rtk_e2e_test import albedo_capture, plugin

        self.plugin = plugin
        self.temp = tempfile.TemporaryDirectory(prefix="restored job ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        # The kernel's own step: job output outlives it in this directory.
        albedo_capture.prune_spills(str(self.root / "spill"))
        self.addCleanup(albedo_capture.prune_spills, "")
        state = patch.multiple(
            plugin,
            create=True,
            loop=asyncio.get_running_loop(),
            capture_factory=lambda id: albedo_capture.Capture(id, "job"),
            preview_limit=65536,
            send=lambda _frame: None,
            host=None,
            watch_output=None,
            forget_output=None,
            owed={},
        )
        state.start()
        self.addCleanup(state.stop)
        # Upstream keeps the job book and announcer in `_STATE`; the module
        # names alias the book's dicts.
        fresh = plugin._State()  # isolates the plugin's state per test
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

    async def test_restored_job_keeps_inert_routing_state(self) -> None:
        job = await self.restored_job()
        self.assertFalse(job._routed)
        self.assertEqual(job.timeout, 30)
        self.assertIsNone(job.cell)
        self.assertEqual(job.requested_argv, job.argv)
        self.assertEqual(job.requested_command, job.command)
        self.assertEqual(job._executed_argv, job.argv)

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
