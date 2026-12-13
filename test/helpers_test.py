"""Configuration and MCP launch regressions using isolated homes and fake secrets."""

import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from subprocess import CompletedProcess
from typing import Any

FIXTURES = Path(__file__).parent / "fixtures"


class HelperFixture(unittest.TestCase):
    def setUp(self) -> None:
        temporary = tempfile.TemporaryDirectory(prefix="albedo-suite-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.home = self.root / "home with spaces"
        self.home.mkdir()

    def write_json(self, path: Path, value: object) -> None:
        path.write_text(json.dumps(value))

    def run_helper(
        self, name: str, *arguments: object, cwd: Path | None = None
    ) -> CompletedProcess[str]:
        return subprocess.run(  # noqa: S603  # the helper under test, from the check's env
            [os.environ[name], *(str(argument) for argument in arguments)],
            capture_output=True,
            text=True,
            timeout=10,
            env={"HOME": str(self.home), "PATH": os.defpath},
            cwd=cwd,
            check=False,
        )

    def assert_succeeded(self, result: CompletedProcess[str]) -> None:
        self.assertEqual(result.returncode, 0, result.stderr)


class SettingsGuardTests(HelperFixture):
    def guard(self, home: Path | None = None) -> CompletedProcess[str]:
        return self.run_helper("ALBEDO_SETTINGS_GUARD", home or self.home)

    def test_free_or_missing_home_passes(self) -> None:
        self.assert_succeeded(self.guard())
        missing = self.root / "missing"
        self.assert_succeeded(self.guard(missing))
        self.assertFalse(missing.exists())

    def test_running_daemon_lock_refuses(self) -> None:
        connection = sqlite3.connect(self.home / "daemon.lock")
        try:
            connection.execute("BEGIN EXCLUSIVE")
            result = self.guard()
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Stop the Albedo daemon", result.stderr)
        finally:
            connection.close()
        self.assert_succeeded(self.guard())


class McpLauncherTests(HelperFixture):
    def launch_configuration(self) -> dict[str, Any]:
        return {
            "command": sys.executable,
            "args": [str(FIXTURES / "inspect-process.py")],
            "environment": {},
            "secrets": {},
            "runtimePath": "",
        }

    def launch(
        self, configuration: dict[str, Any], cwd: Path | None = None
    ) -> CompletedProcess[str]:
        launch_file = self.root / "launcher.json"
        self.write_json(launch_file, configuration)
        return self.run_helper("ALBEDO_MCP_LAUNCHER", launch_file, cwd=cwd)

    def write_probe(self, directory: Path, name: str, marker: str) -> Path:
        directory.mkdir(parents=True, exist_ok=True)
        probe = directory / name
        probe.write_text(f"#!/bin/sh\nprintf '%s\\n' {marker} \"$PATH\"\n")
        probe.chmod(0o755)
        return probe

    def test_arguments_and_secrets_are_literal_and_do_not_shadow_parser_locals(
        self,
    ) -> None:
        secret_value = "SECRET_SENTINEL_$literal\ninner-line"
        secret_file = self.root / "secret with spaces"
        secret_file.write_text(secret_value)
        arguments = ["arg with spaces", "$literal", "line\nbreak"]
        configuration = self.launch_configuration()
        configuration["args"].extend(arguments)
        configuration["environment"] = {
            "config": "PUBLIC_LOCAL_COLLISION",
            "command": "not a command",
            "KEY": "public",
        }
        configuration["secrets"] = {"KEY": str(secret_file)}

        result = self.launch(configuration)
        self.assert_succeeded(result)
        environment, received_arguments = json.loads(result.stdout)
        self.assertEqual(environment["KEY"], secret_value)
        self.assertEqual(environment["config"], "PUBLIC_LOCAL_COLLISION")
        self.assertEqual(environment["command"], "not a command")
        self.assertEqual(received_arguments, arguments)

    def test_invalid_metadata_does_not_execute_command(self) -> None:
        invalid_fields = [
            ("command", ""),
            ("command", "a\x00b"),
            ("args", ["a\x00b"]),
            ("args", "not a list"),
            ("environment", {"BAD-NAME": "x"}),
            ("secrets", {"KEY": "a\x00b"}),
            ("secrets", {"KEY": str(self.root / "missing")}),
        ]
        for field, value in invalid_fields:
            with self.subTest(field=field, value=value):
                configuration = self.launch_configuration()
                configuration[field] = value
                result = self.launch(configuration)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_empty_runtime_path_keeps_explicit_path_verbatim(self) -> None:
        configuration = self.launch_configuration()
        configuration["environment"] = {"PATH": "/first:/second"}

        result = self.launch(configuration)
        self.assert_succeeded(result)
        environment, _ = json.loads(result.stdout)
        self.assertEqual(environment["PATH"], "/first:/second")

        # An empty runtime path never adds the working directory to PATH.
        working_directory = self.root / "working directory"
        self.write_probe(working_directory, "albedo-hijack-probe", "HIJACKED")
        configuration = self.launch_configuration()
        configuration["command"] = "albedo-hijack-probe"
        configuration["args"] = []

        result = self.launch(configuration, cwd=working_directory)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("HIJACKED", result.stdout)

    def test_nonempty_runtime_path_precedes_the_base_path(self) -> None:
        runtime_directory = self.root / "runtime inputs"
        working_directory = self.root / "working directory"
        self.write_probe(runtime_directory, "albedo-probe", "RUNTIME_INPUTS")
        self.write_probe(working_directory, "albedo-probe", "HIJACKED")
        configuration = self.launch_configuration()
        configuration["command"] = "albedo-probe"
        configuration["args"] = []
        configuration["environment"] = {"PATH": "/base"}
        configuration["runtimePath"] = str(runtime_directory)

        result = self.launch(configuration, cwd=working_directory)
        self.assert_succeeded(result)
        self.assertEqual(
            result.stdout.splitlines(),
            ["RUNTIME_INPUTS", f"{runtime_directory}:/base"],
        )

    def test_runtime_path_alone_has_no_trailing_empty_entry(self) -> None:
        runtime_directory = self.root / "runtime inputs"
        self.write_probe(runtime_directory, "albedo-probe", "RUNTIME_INPUTS")
        configuration = self.launch_configuration()
        configuration["command"] = "albedo-probe"
        configuration["args"] = []
        configuration["environment"] = {"PATH": ""}
        configuration["runtimePath"] = str(runtime_directory)

        result = self.launch(configuration)
        self.assert_succeeded(result)
        self.assertEqual(
            result.stdout.splitlines(), ["RUNTIME_INPUTS", str(runtime_directory)]
        )


if __name__ == "__main__":
    unittest.main()
