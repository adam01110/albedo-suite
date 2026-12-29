"""The E2E runner's fixture patches, case selection and retry."""

import importlib.util
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

RUNNER = Path(
    os.environ.get(
        "ALBEDO_E2E_RUNNER", Path(__file__).parents[1] / "scripts/test-e2e.py"
    )
)
spec = importlib.util.spec_from_file_location("suite_e2e_runner", RUNNER)
assert spec is not None and spec.loader is not None
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)
FIXTURES = Path(__file__).parent / "fixtures"


class RunnerTests(unittest.TestCase):
    def test_typed_response_adapters_preserve_assertions_and_reject_drift(self) -> None:
        specifications = json.loads(
            (FIXTURES / "typed-response-fixtures.json").read_text()
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, replacements in specifications.items():
                source = "\n".join(old for old, _ in replacements)
                source += "\nassert original_checks\n"
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text(source)
            runner.patch_fixtures(root, specifications)
            snapshots = {name: (root / name).read_text() for name in specifications}
            self.assertTrue(
                all("assert original_checks" in text for text in snapshots.values())
            )
            self.assertIn(
                "harness.message_text(item)",
                snapshots["e2e/scenarios/runtime/kernel_detach_test.py"],
            )
            # A reworded passage in the last file leaves every file unwritten.
            *_, last = specifications
            snapshots[last] = "reworded"
            (root / last).write_text("reworded")
            with self.assertRaisesRegex(RuntimeError, "fixture changed"):
                runner.patch_fixtures(root, specifications)
            self.assertEqual(
                snapshots, {name: (root / name).read_text() for name in specifications}
            )

    def test_fixture_patches_match_the_pinned_upstream(self) -> None:
        source = os.environ.get("ALBEDO_UPSTREAM_SOURCE")
        if source is None:
            self.skipTest("ALBEDO_UPSTREAM_SOURCE names no upstream tree")
        for fixture in ("typed-response-fixtures.json", "shipment-fixtures.json"):
            patches = json.loads((FIXTURES / fixture).read_text())
            for name, replacements in patches.items():
                text = (Path(source) / name).read_text()
                for old, _ in replacements:
                    with self.subTest(fixture=fixture, name=name):
                        self.assertIn(old, text)

    def test_typed_response_text_helper_preserves_string_and_content_part_text(
        self,
    ) -> None:
        specifications = json.loads(
            (FIXTURES / "typed-response-fixtures.json").read_text()
        )
        old, source = specifications["e2e/harness.py"][0]
        namespace = {}
        exec(source.removesuffix(old), namespace)  # noqa: S102  # loads the runner's own source under test
        message_text = namespace["message_text"]
        self.assertEqual(message_text({"content": "plain"}), "plain")
        self.assertEqual(
            message_text(
                {
                    "content": [
                        {"type": "input_text", "text": "first"},
                        {"type": "input_image", "image_url": "fixture"},
                        {"type": "input_text", "text": "second"},
                    ]
                }
            ),
            "firstsecond",
        )

    def test_scenarios_name_core_extension_and_suite_files_by_basename(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name in [
                "e2e/a_test.py",
                "e2e/harness.py",
                "extensions/mcp/e2e/b_test.py",
            ]:
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text("")
            self.assertEqual(
                runner.scenarios(root),
                {
                    "a_test.py": "e2e/a_test.py",
                    "b_test.py": "extensions/mcp/e2e/b_test.py",
                },
            )

    def test_unsupported_scenarios_name_upstream_files(self) -> None:
        source = os.environ.get("ALBEDO_UPSTREAM_SOURCE")
        if source is None:
            self.skipTest("ALBEDO_UPSTREAM_SOURCE names no upstream tree")
        self.assertLessEqual(
            runner.UNSUPPORTED.keys(), runner.scenarios(Path(source)).keys()
        )

    def test_run_cases_spreads_the_first_run_and_retries_failures_serially(
        self,
    ) -> None:
        with mock.patch.object(runner.subprocess, "run") as run:
            run.return_value.returncode = 1
            self.assertEqual(runner.run_cases("src", {}, ["e2e/a_test.py"], 3), 1)
            self.assertEqual(
                runner.run_cases("src", {}, ["e2e/a_test.py"], 1, retry=True), 1
            )
        first, retry = (call.args[0][3:] for call in run.call_args_list)
        self.assertEqual(
            first, ["pytest", "-n", "3", "--dist", "worksteal", "e2e/a_test.py"]
        )
        self.assertEqual(
            retry,
            [
                "pytest",
                "-n",
                "1",
                "--lf",
                "--last-failed-no-failures",
                "none",
                "e2e/a_test.py",
            ],
        )


if __name__ == "__main__":
    unittest.main()
