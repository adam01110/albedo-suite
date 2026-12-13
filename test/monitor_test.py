import contextlib
import importlib.util
import json
import os
import subprocess
import tempfile
import threading
import time
import unittest
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any
from unittest.mock import patch

SOURCE = os.environ.get(
    "ALBEDO_MONITOR_SOURCE",
    str(Path(__file__).resolve().parents[1] / "scripts/albedo-monitor.py"),
)
spec = importlib.util.spec_from_file_location("monitor", SOURCE)
monitor = importlib.util.module_from_spec(spec)
spec.loader.exec_module(monitor)


class MonitorTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.home = Path(self.temp.name)
        self.requests = []
        self.server_value = {
            "protocol": 5,
            "state": "ready",
            "instance_id": "test",
        }
        self.quota_value = {"items": []}
        self.auth_value = {"accounts": []}
        self.sessions = {"items": [], "next": None}
        self.status = 200
        self.delay = 0
        self.raw = None
        owner = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                owner.requests.append(
                    (self.command, self.path, self.headers.get("Authorization"))
                )
                if owner.delay:
                    threading.Event().wait(owner.delay)
                value = (
                    owner.server_value
                    if self.path == "/server"
                    else owner.auth_value
                    if self.path == "/auth"
                    else owner.quota_value
                    if self.path == "/usage/quota"
                    else owner.sessions
                )
                data = (
                    owner.raw if owner.raw is not None else json.dumps(value).encode()
                )
                self.send_response(owner.status)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                with contextlib.suppress(BrokenPipeError):
                    self.wfile.write(data)

            def log_message(self, *args: str) -> None:
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(
            target=self.server.serve_forever,
            kwargs={"poll_interval": 0.01},
            daemon=True,
        )
        thread.start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.discovery = {
            "version": 5,
            "pid": os.getpid(),
            "port": self.server.server_port,
            "token": "credential-canary",
            "instance_id": "test",
        }
        self.write("daemon.json", self.discovery)
        self.write("creds.json", {"accounts": {}})

    def write(self, name: str, value: dict[str, Any]) -> None:
        (self.home / name).write_text(json.dumps(value))

    def snapshot(self, **kwargs: float) -> dict[str, Any]:
        return monitor.snapshot(self.home, **kwargs)

    def test_start_only_when_discovery_missing_or_pid_dead(self) -> None:
        with patch.object(monitor.subprocess, "run") as launch:
            self.assertTrue(self.snapshot(start=True)["online"])
            launch.assert_not_called()
            self.write("daemon.json", {**self.discovery, "port": 1})
            self.assertEqual(self.snapshot(start=True)["error"], "daemon_unreachable")
            self.write("daemon.json", {**self.discovery, "pid": 10**400})
            self.assertEqual(self.snapshot(start=True)["error"], "invalid_discovery")
            self.write("daemon.json", {})
            self.assertEqual(self.snapshot(start=True)["error"], "invalid_discovery")
            launch.assert_not_called()
            (self.home / "daemon.json").unlink()
            self.assertEqual(self.snapshot()["error"], "daemon_not_running")
            launch.assert_not_called()
        self.write("daemon.json", self.discovery)
        with (
            patch.object(monitor.os, "kill", side_effect=ProcessLookupError),
            patch.object(monitor.subprocess, "run") as launch,
        ):
            self.assertTrue(self.snapshot(start=True)["online"])
            launch.assert_called_once()

    def test_native_start_argv_home_and_budget(self) -> None:
        (self.home / "daemon.json").unlink()

        def started(*args: list[str], **kwargs: float | dict[str, str]) -> None:
            self.write("daemon.json", self.discovery)

        with patch.object(monitor.subprocess, "run", side_effect=started) as launch:
            self.assertTrue(self.snapshot(start=True, timeout=0.8)["online"])
        args, kwargs = launch.call_args
        self.assertEqual(args, ([monitor.ALBEDO_CLI, "daemon"],))
        self.assertEqual(kwargs["env"]["ALBEDO_HOME"], str(self.home))
        self.assertGreater(kwargs["timeout"], 0)
        self.assertLessEqual(kwargs["timeout"], 0.8)
        self.assertEqual(
            {key: kwargs[key] for key in ("stdin", "stdout", "stderr")},
            dict.fromkeys(("stdin", "stdout", "stderr"), subprocess.DEVNULL),
        )
        self.assertTrue(kwargs["check"])

    def test_failed_native_start_is_redacted(self) -> None:
        (self.home / "daemon.json").unlink()
        for error in (
            FileNotFoundError("credential-canary"),
            subprocess.CalledProcessError(1, "secret", stderr="credential-canary"),
            subprocess.TimeoutExpired("credential-canary", 0.01),
            monitor.MonitorError("timeout"),
        ):
            with (
                self.subTest(error=type(error)),
                patch.object(monitor.subprocess, "run", side_effect=error),
            ):
                result = self.snapshot(start=True)
                self.assertFalse(result["online"])
                self.assertEqual(result["error"], "daemon_start_failed")
                self.assertNotIn("credential-canary", json.dumps(result))

    def test_start_serialized_and_rechecks_discovery(self) -> None:
        (self.home / "daemon.json").unlink()
        with (
            (self.home / "monitor-start.lock").open("a") as lock,
            patch.object(monitor.subprocess, "run") as launch,
        ):
            monitor.fcntl.flock(lock, monitor.fcntl.LOCK_EX | monitor.fcntl.LOCK_NB)
            self.assertEqual(
                self.snapshot(start=True)["error"], "daemon_start_in_progress"
            )
            launch.assert_not_called()
        with (
            patch.object(monitor, "daemon_absent", side_effect=[True, False]),
            patch.object(monitor.subprocess, "run") as launch,
        ):
            monitor.start_daemon(self.home, time.monotonic() + 1)
            launch.assert_not_called()

    def test_start_deadline_is_shared_with_requests(self) -> None:
        (self.home / "daemon.json").unlink()
        with patch.object(monitor.subprocess, "run") as launch:
            with self.assertRaisesRegex(monitor.MonitorError, "daemon_start_failed"):
                monitor.start_daemon(self.home, time.monotonic() - 1)
            launch.assert_not_called()

    def test_reset_epoch_utc_offsets_and_malformed(self) -> None:
        for value in (
            "2026-05-02T14:00:00Z",
            "2026-05-02T16:00:00+02:00",
            "2026-05-02T09:00:00-05:00",
        ):
            row = monitor.account_rows(
                [{"provider": "p", "account_id": "a", "resets_at": value}]
            )[0]
            self.assertEqual(row["windows"][0]["resets_at_epoch"], 1777730400)
        for value in (
            None,
            "",
            "bad",
            "2026-05-02T14:00:00",
            42,
            True,
            float("nan"),
            float("inf"),
        ):
            row = monitor.account_rows(
                [{"provider": "p", "account_id": "a", "resets_at": value}]
            )[0]
            self.assertIsNone(row["windows"][0]["resets_at_epoch"])
            json.dumps(row, allow_nan=False)

    def test_unparseable_quota_timestamps_are_null(self) -> None:
        for value in ("yesterday", "2026-05-02", "", 42, "x" * 5000):
            with self.subTest(value=str(value)[:12]):
                window = monitor.account_rows(
                    [
                        {
                            "provider": "p",
                            "account_id": "a",
                            "used_percent": 50,
                            "status": "ok",
                            "observed_at": value,
                            "resets_at": value,
                        }
                    ]
                )[0]["windows"][0]
                self.assertIsNone(window["observed_at"])
                self.assertIsNone(window["resets_at"])
        observed = "2026-05-02T12:00:00Z"
        window = monitor.account_rows(
            [
                {
                    "provider": "p",
                    "account_id": "a",
                    "used_percent": 50,
                    "status": "ok",
                    "observed_at": observed,
                    "resets_at": observed,
                }
            ]
        )[0]["windows"][0]
        self.assertEqual(
            (window["observed_at"], window["resets_at"]), (observed, observed)
        )

    def test_discovery_absent_and_invalid(self) -> None:
        (self.home / "daemon.json").unlink()
        self.assertEqual(self.snapshot()["error"], "daemon_not_running")
        for value in (
            {},
            {**self.discovery, "port": True},
            {**self.discovery, "token": "secret\nheader"},
            {**self.discovery, "version": 2},
        ):
            self.write("daemon.json", value)
            self.assertEqual(self.snapshot()["error"], "invalid_discovery")
        (self.home / "daemon.json").write_text("{broken credential-canary")
        self.assertEqual(self.snapshot()["error"], "invalid_discovery")
        self.assertEqual(self.requests, [])

    def test_discovery_fifo_and_oversize(self) -> None:
        (self.home / "daemon.json").unlink()
        os.mkfifo(self.home / "daemon.json")
        self.assertEqual(self.snapshot()["error"], "invalid_discovery")
        (self.home / "daemon.json").unlink()
        (self.home / "daemon.json").write_bytes(b"x" * 65537)
        self.assertEqual(self.snapshot()["error"], "invalid_discovery")

    def test_authentication_and_body_redaction(self) -> None:
        for status in (401, 403, 500, 302):
            self.status = status
            self.raw = b"credential-canary prompt transcript"
            result = self.snapshot()
            self.assertFalse(result["online"])
            self.assertNotIn("credential-canary", json.dumps(result))
            self.assertEqual(
                result["error"],
                "authentication_failed"
                if status in (401, 403)
                else "http_" + str(status),
            )
        self.assertTrue(
            all(row[2] == "Bearer credential-canary" for row in self.requests)
        )

    def test_identity_mismatch(self) -> None:
        self.server_value["instance_id"] = "other"
        self.assertEqual(self.snapshot()["error"], "daemon_identity_changed")
        self.assertEqual(len(self.requests), 1)

    def test_invalid_json(self) -> None:
        self.raw = b"credential-canary"
        self.assertEqual(self.snapshot()["error"], "invalid_response")

    def test_sessions_subagents_and_privacy(self) -> None:
        self.sessions["items"] = [
            {
                "id": str(i),
                "name": "Agent",
                "workspace": "/workspace",
                "model": "test",
                "parent_id": "root",
                "status": {"phase": phase, "blocking_reason": blocked},
                "preview": {"text": "secret-prompt"},
                "transcript": "secret-prompt",
            }
            for i, (phase, blocked) in enumerate(
                (
                    ("running", None),
                    ("idle", {"detail": "secret-prompt"}),
                    ("idle", None),
                    ("future", None),
                )
            )
        ]
        result = self.snapshot()
        self.assertEqual(
            [row["status"] for row in result["sessions"]],
            ["working", "waiting", "idle", "unknown"],
        )
        self.assertTrue(
            all(
                row["clients"] is None and row["parent_id"] == "root"
                for row in result["sessions"]
            )
        )
        self.assertNotIn("secret-prompt", json.dumps(result))
        self.assertIn("scope=all", self.requests[-1][1])
        self.assertTrue(all(row[0] == "GET" for row in self.requests))
        self.assertEqual(
            [row[1].split("?")[0] for row in self.requests],
            ["/server", "/auth", "/usage/quota", "/sessions"],
        )

    def test_multiaccount_exact_join(self) -> None:
        self.auth_value["accounts"] = [
            {"id": "one", "provider": "claude", "label": "Claude Pro/Max"},
            {"id": "two", "provider": "claude", "label": "Claude Pro/Max"},
            {"id": "three", "provider": "colab", "label": "GPU"},
        ]
        self.write(
            "creds.json",
            {
                "accounts": {
                    "anthropic": [
                        {
                            "_albedo_account_id": "one",
                            "accountId": "a",
                            "access": "credential-canary",
                        },
                        {
                            "_albedo_account_id": "two",
                            "accountId": "b",
                            "refresh": "credential-canary",
                        },
                    ]
                },
                "mcp": {"secret": "credential-canary"},
            },
        )
        self.quota_value["items"] = [
            {
                "provider": "anthropic",
                "account_id": identity,
                "used_percent": used,
                "status": "ok",
                "label": "Daily",
                "observed_at": "2099-01-01T00:00:00Z",
                "resets_at": None,
            }
            for identity, used in (("a", 20), ("b", 70), ("disconnected", 90))
        ]
        result = self.snapshot()
        self.assertEqual(
            [a["windows"][0]["remaining_percent"] for a in result["accounts"][:2]],
            [80, 30],
        )
        self.assertEqual(result["accounts"][2]["error"], "quota_unavailable")
        self.assertEqual(len(result["accounts"]), 3)
        self.assertNotIn("credential-canary", json.dumps(result))
        self.assertNotIn("disconnected", json.dumps(result))
        self.assertEqual(result["accounts_error"], "")

    def test_ambiguous_and_missing_identity(self) -> None:
        auth = {
            "accounts": [
                {"id": "one", "provider": "claude", "label": "same"},
                {"id": "two", "provider": "claude", "label": "same"},
            ]
        }
        reading = [
            {"provider": "anthropic", "account_id": "shared", "used_percent": 20}
        ]
        rows = monitor.connected_accounts(
            auth,
            reading,
            {("anthropic", "one"): "shared", ("anthropic", "two"): "shared"},
        )
        self.assertTrue(all(row["error"] == "quota_identity_ambiguous" for row in rows))
        (self.home / "creds.json").write_text("credential-canary")
        self.assertEqual(
            monitor.identity_index(self.home), ({}, "account_identity_unavailable")
        )

    def test_remaining_unknown_errors_and_staleness(self) -> None:
        for used in (None, "50", -1, 101, float("nan"), True):
            row = monitor.account_rows(
                [{"provider": "p", "account_id": "a", "used_percent": used}]
            )[0]
            self.assertIsNone(row["windows"][0]["remaining_percent"])
            self.assertTrue(row["windows"][0]["stale"])
        row = monitor.account_rows(
            [
                {
                    "provider": "p",
                    "account_id": "a",
                    "used_percent": 20,
                    "error": {"detail": "credential-canary"},
                }
            ]
        )[0]
        self.assertIsNone(row["windows"][0]["remaining_percent"])
        self.assertNotIn("credential-canary", json.dumps(row))
        observed = datetime.fromtimestamp(time.time(), UTC).isoformat()
        for used, status, remaining in ((91, "warning", 9), (100, "exhausted", 0)):
            with self.subTest(status=status):
                row = monitor.account_rows(
                    [
                        {
                            "provider": "openai-codex",
                            "account_id": "account",
                            "used_percent": used,
                            "status": status,
                            "observed_at": observed,
                        }
                    ]
                )[0]
                self.assertEqual(row["error"], "")
                self.assertEqual(row["windows"][0]["remaining_percent"], remaining)
                self.assertEqual(row["windows"][0]["status"], status)
                self.assertFalse(row["windows"][0]["stale"])

    def test_only_newest_account_report_is_current(self) -> None:
        now = time.time()

        def stamp(n: float) -> str:
            return datetime.fromtimestamp(n, UTC).isoformat()

        base = {"provider": "openai-codex", "account_id": "a", "status": "ok"}
        old = dict(
            base, limit_id="primary", used_percent=100, observed_at=stamp(now - 60)
        )
        new = dict(base, limit_id="secondary", used_percent=47, observed_at=stamp(now))
        for readings in ([old, new], [new, old]):
            windows = monitor.account_rows(readings)[0]["windows"]
            self.assertEqual([w["label"] for w in windows], ["secondary"])
            self.assertEqual(
                windows[0]["observed_at_epoch"], monitor.timestamp(stamp(now))
            )
            self.assertEqual(windows[0]["stale_reason"], "")
        same_report = dict(old, observed_at=stamp(now))
        self.assertEqual(len(monitor.account_rows([same_report, new])[0]["windows"]), 2)
        # Sequence identifies the newest completed report even after clock rollback.
        rolled_back = dict(new, sequence=3, observed_at=stamp(now - 120))
        sequenced_old = dict(old, sequence=2)
        result = monitor.account_rows([rolled_back, sequenced_old])[0]
        self.assertEqual([w["label"] for w in result["windows"]], ["secondary"])
        failure = dict(
            base,
            limit_id="",
            used_percent=None,
            observed_at=stamp(now + 1),
            error="credential-canary",
        )
        result = monitor.account_rows([old, new, failure])[0]
        self.assertNotEqual(result["error"], "")
        self.assertTrue(all(w["remaining_percent"] is None for w in result["windows"]))
        self.assertNotIn("credential-canary", json.dumps(result))
        recovery = dict(new, observed_at=stamp(now + 2), used_percent=0)
        result = monitor.account_rows([old, failure, recovery])[0]
        self.assertEqual(result["error"], "")
        self.assertEqual(result["windows"][0]["remaining_percent"], 100)

    def test_stale_reason_distinguishes_expired_and_missing_observations(self) -> None:
        now = time.time()

        def stamp(n: float) -> str:
            return datetime.fromtimestamp(n, UTC).isoformat()

        for observed, resets, reason in (
            (None, None, "observation_missing"),
            (now - 1801, None, "observation_old"),
            (now + 61, None, "clock_skew"),
            (now - 60, now - 1, "reset_passed"),
            (now - 60, now + 60, ""),
        ):
            with (
                self.subTest(reason=reason),
                patch.object(monitor.time, "time", return_value=now),
            ):
                row = monitor.account_rows(
                    [
                        {
                            "provider": "p",
                            "account_id": "a",
                            "used_percent": 50,
                            "status": "ok",
                            "observed_at": stamp(observed) if observed else None,
                            "resets_at": stamp(resets) if resets else None,
                        }
                    ]
                )[0]["windows"][0]
                self.assertEqual(row["stale_reason"], reason)
                self.assertEqual(row["stale"], bool(reason))

    def test_timeout_and_unreachable(self) -> None:
        self.delay = 0.2
        started = time.monotonic()
        self.assertEqual(self.snapshot(timeout=0.03)["error"], "timeout")
        self.assertLess(time.monotonic() - started, 0.18)
        self.write("daemon.json", {**self.discovery, "port": 1})
        self.assertEqual(self.snapshot()["error"], "daemon_unreachable")

    def test_pagination_cycle_and_partial(self) -> None:
        self.sessions["next"] = "again"
        result = self.snapshot()
        self.assertTrue(result["online"])
        self.assertEqual(result["error"], "invalid_pagination")

    def test_deep_json_and_large_numbers(self) -> None:
        self.raw = b"[" * 2000 + b"0" + b"]" * 2000
        self.assertEqual(self.snapshot()["error"], "invalid_response")
        (self.home / "creds.json").write_bytes(self.raw)
        self.assertEqual(
            monitor.identity_index(self.home), ({}, "account_identity_unavailable")
        )
        row = monitor.account_rows(
            [{"provider": "p", "account_id": "a", "used_percent": 10**400}]
        )[0]
        self.assertIsNone(row["windows"][0]["remaining_percent"])
        self.assertTrue(monitor.stale_window("9999-99-99", None, time.time()))

    def test_provider_identity_formats(self) -> None:
        self.write(
            "creds.json",
            {
                "accounts": {
                    "openai-codex": {
                        "_albedo_account_id": "codex",
                        "email": "User@Example.com",
                    },
                    "google-antigravity": {
                        "_albedo_account_id": "google",
                        "email": "google-email",
                    },
                    "opencode-go": {
                        "_albedo_account_id": "go",
                        "email": "go-email",
                        "orgName": "org",
                    },
                }
            },
        )
        index, error = monitor.identity_index(self.home)
        self.assertEqual(error, "")
        self.assertEqual(
            index,
            {
                ("openai-codex", "codex"): "user@example.com",
                ("google-antigravity", "google"): "google-email",
                ("opencode-go", "go"): "go-email · org",
            },
        )

    def test_codex_mixed_case_email_matches_daemon_label(self) -> None:
        self.auth_value["accounts"] = [
            {"id": "pub1", "provider": "codex", "label": "ChatGPT"}
        ]
        self.write(
            "creds.json",
            {
                "accounts": {
                    "openai-codex": {
                        "_albedo_account_id": "pub1",
                        "email": "User@Example.com",
                        "accountId": "acct-uuid",
                    }
                }
            },
        )
        # The daemon publishes the lowercased stored email as the quota identity.
        self.quota_value["items"] = [
            {
                "provider": "openai-codex",
                "account_id": "user@example.com",
                "used_percent": 40,
                "status": "ok",
                "limit_id": "primary",
                "observed_at": "2099-01-01T00:00:00Z",
            }
        ]
        result = self.snapshot()
        account = result["accounts"][0]
        self.assertEqual(account["error"], "")
        self.assertEqual(account["windows"][0]["remaining_percent"], 60)
        self.assertEqual(result["accounts_error"], "")

    def test_key_accounts_match_quota_by_profile_name(self) -> None:
        self.auth_value["accounts"] = [
            {
                "id": "go",
                "provider": "opencode-go",
                "label": "opencode-go",
                "kind": "key",
                "selected_by_profiles": ["go-profile"],
            },
            {
                "id": "router",
                "provider": "openai",
                "label": "openrouter",
                "kind": "key",
                "selected_by_profiles": ["openrouter"],
            },
        ]
        self.write(
            "creds.json",
            {
                "accounts": {
                    "opencode-go": {
                        "_albedo_account_id": "go",
                        "type": "key",
                        "apiKey": "credential-canary",
                    }
                }
            },
        )
        # Key-profile quota is filed under the profile name, not the key.
        self.quota_value["items"] = [
            {
                "provider": "opencode-go",
                "account_id": "go-profile",
                "used_percent": used,
                "status": "ok",
                "limit_id": limit,
                "observed_at": "2099-01-01T00:00:00Z",
            }
            for limit, used in (("rolling", 43), ("weekly", 28))
        ]
        result = self.snapshot()
        go, router = result["accounts"]
        self.assertEqual(go["error"], "")
        self.assertEqual(
            [window["remaining_percent"] for window in go["windows"]], [57, 72]
        )
        self.assertEqual(router["error"], "quota_unavailable")
        self.assertNotIn("credential-canary", json.dumps(result))

    def test_key_accounts_sharing_a_profile_are_ambiguous(self) -> None:
        auth = {
            "accounts": [
                {
                    "id": key,
                    "provider": "opencode-go",
                    "label": key,
                    "kind": "key",
                    "rotated_by_profiles": ["pool"],
                }
                for key in ("one", "two")
            ]
        }
        reading = [
            {"provider": "opencode-go", "account_id": "pool", "used_percent": 20}
        ]
        rows = monitor.connected_accounts(auth, reading, {})
        self.assertTrue(all(row["error"] == "quota_identity_ambiguous" for row in rows))

    def test_identity_error_survives_quota_truncation_warning(self) -> None:
        self.auth_value["accounts"] = [
            {"id": "pub1", "provider": "codex", "label": "ChatGPT"}
        ]
        self.quota_value["items"] = [
            {
                "provider": "openai-codex",
                "account_id": "acct",
                "limit_id": "limit-" + str(index),
                "used_percent": 10,
                "status": "ok",
                "sequence": index,
                "observed_at": "2099-01-01T00:00:00Z",
            }
            for index in range(200)
        ]
        (self.home / "creds.json").write_text("credential-canary")
        result = self.snapshot()
        self.assertTrue(result["online"])
        self.assertEqual(result["accounts_error"], "account_identity_unavailable")
        self.assertEqual(
            [account["error"] for account in result["accounts"]],
            ["quota_identity_unavailable"],
        )
        json.dumps(result, allow_nan=False)
        self.write("creds.json", {"accounts": {}})
        self.assertEqual(self.snapshot()["accounts_error"], "quota_may_be_truncated")

    def test_auth_failure_preserves_sessions(self) -> None:
        with patch.object(
            monitor.Client,
            "get",
            side_effect=[
                self.server_value,
                monitor.MonitorError("authentication_failed"),
                self.sessions,
            ],
        ):
            result = self.snapshot()
        self.assertTrue(result["online"])
        self.assertEqual(result["error"], "")
        self.assertEqual(result["accounts_error"], "authentication_failed")
        self.assertEqual(result["accounts"], [])

    def test_local_files_unchanged(self) -> None:
        before = {path.name: path.read_bytes() for path in self.home.iterdir()}
        self.snapshot()
        self.assertEqual(
            before, {path.name: path.read_bytes() for path in self.home.iterdir()}
        )


if __name__ == "__main__":
    unittest.main()
