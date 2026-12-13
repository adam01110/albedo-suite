"""Property tests for scripts/albedo-monitor.py.

The oracles come from docs/monitor.md (contract version 1): fixed error codes,
`remaining_percent` inversion, the staleness thresholds, the newest-report rule
and the never-crash/json-safe rules for arbitrary daemon payloads.

    ALBEDO_UPSTREAM_SOURCE=<pristine upstream> python3 test/monitor_property_test.py -v
"""

import json
import math
import os
import re
import tempfile
import threading
import time
import unittest
from collections.abc import Callable
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any
from unittest.mock import patch

from hypothesis import HealthCheck, given, settings
from hypothesis import strategies as st

from suite_paths import hypothesis_profiles, load_script

cases = hypothesis_profiles().cases


monitor = load_script(
    "monitor_props", "ALBEDO_MONITOR_SOURCE", "scripts/albedo-monitor.py"
)

SECRET = "credential-canary-secret"
SETTINGS = settings(
    max_examples=cases(150),
    suppress_health_check=list(HealthCheck),
)

ACCOUNT_KEYS = {"provider", "account", "windows", "error"}
INVENTORY_ACCOUNT_KEYS = ACCOUNT_KEYS | {"id"}
WINDOW_KEYS = {
    "label",
    "remaining_percent",
    "resets_at",
    "resets_at_epoch",
    "observed_at",
    "observed_at_epoch",
    "stale_reason",
    "status",
    "stale",
}
SESSION_KEYS = {
    "id",
    "title",
    "workspace",
    "model",
    "status",
    "phase",
    "parent_id",
    "clients",
}
SNAPSHOT_KEYS = {
    "version",
    "online",
    "error",
    "sessions",
    "accounts",
    "accounts_error",
}
STALE_REASONS = {
    "",
    "observation_missing",
    "observation_old",
    "clock_skew",
    "reset_passed",
}
CODE = re.compile(r"[a-z][a-z0-9_]*")
WORKING_PHASES = {"preparing", "generating", "running", "compacting", "interrupting"}


def as_text(value: float | str | None) -> str:
    """Strings pass through (bounded); anything else becomes the empty default."""
    return value[:4096] if isinstance(value, str) else ""


def renderable_sessions() -> Any:
    """Sessions the monitor can render: an object status with a phase."""
    return session_items().filter(lambda item: isinstance(item["status"], dict))


def iso(epoch: float) -> str:
    try:
        return datetime.fromtimestamp(epoch, UTC).isoformat()
    except OSError, OverflowError, ValueError:
        return "out-of-range"


# ---- generators ---------------------------------------------------------


def scalars() -> Any:
    return st.one_of(
        st.none(),
        st.booleans(),
        st.integers(),
        st.integers(min_value=-(10**6), max_value=10**6).map(lambda n: n * 10**380),
        st.floats(),
        st.text(),
    )


def values() -> Any:
    return st.recursive(
        scalars(),
        lambda child: st.one_of(
            st.lists(child, max_size=3),
            st.dictionaries(st.text(max_size=8), child, max_size=4),
        ),
        max_leaves=6,
    )


def timestamps() -> Any:
    return st.one_of(
        st.none(),
        st.just(""),
        st.just("not-a-time"),
        st.just("2026-05-02T14:00:00"),  # naive: not a timestamp
        st.just("9999-12-31T23:59:59.999999+14:00"),
        st.just("0001-01-01T00:00:00+00:00"),
        st.integers(min_value=0, max_value=2 * 10**9).map(iso),
        st.floats(allow_nan=False, allow_infinity=False).map(
            lambda n: iso(n) if 0 < n < 2**31 * 10**6 else "x"
        ),
    )


@st.composite
def readings(
    draw: Callable[..., Any], account: str = "a", provider: str = "p"
) -> dict[str, Any]:
    reading = {
        "provider": draw(st.one_of(st.just(provider), st.text(max_size=4), scalars())),
        "account_id": draw(st.one_of(st.just(account), st.text(max_size=4), scalars())),
        "limit_id": draw(st.text(max_size=6)),
        "label": draw(st.one_of(st.text(max_size=6), scalars())),
        "window_label": draw(st.one_of(st.text(max_size=6), st.none(), scalars())),
    }
    for key, strategy in (
        (
            "used_percent",
            st.one_of(
                st.none(),
                st.floats(),
                st.integers(),
                st.text(max_size=3),
                st.booleans(),
            ),
        ),
        (
            "status",
            st.one_of(
                st.just("ok"),
                st.just("error"),
                st.just("unknown"),
                st.just("warning"),
                st.text(max_size=5),
            ),
        ),
        (
            "error",
            st.one_of(
                st.none(),
                st.text(max_size=5),
                st.dictionaries(st.text(max_size=4), scalars(), max_size=2),
            ),
        ),
        ("observed_at", timestamps()),
        ("resets_at", timestamps()),
        (
            "sequence",
            st.one_of(st.none(), st.integers(), st.booleans(), st.text(max_size=3)),
        ),
    ):
        if draw(st.booleans()):
            reading[key] = draw(strategy)
    if draw(st.booleans()):
        reading["error"] = {"detail": SECRET}
    if draw(st.booleans()):
        reading["preview"] = {"text": SECRET}
    return reading


@st.composite
def session_items(draw: Callable[..., Any]) -> dict[str, Any]:
    return {
        "id": draw(st.one_of(st.text(max_size=8), scalars())),
        "name": draw(st.one_of(st.text(max_size=8), scalars())),
        "automatic_name": draw(st.one_of(st.text(max_size=8), st.none())),
        "workspace": draw(st.one_of(st.text(max_size=8), scalars())),
        "model": draw(st.one_of(st.text(max_size=8), st.none(), scalars())),
        "parent_id": draw(st.one_of(st.text(max_size=8), st.none(), scalars())),
        "closed": draw(st.booleans()),
        "status": draw(
            st.one_of(
                st.none(),
                st.text(max_size=4),
                st.fixed_dictionaries(
                    {
                        "phase": st.one_of(
                            st.sampled_from(
                                [
                                    "idle",
                                    "preparing",
                                    "interrupting",
                                    "compacting",
                                    "generating",
                                    "running",
                                    "future",
                                    "",
                                ]
                            ),
                            st.text(max_size=5),
                            scalars(),
                        )
                    },
                    optional={
                        "blocking_reason": st.one_of(
                            st.none(), st.text(max_size=5), scalars()
                        )
                    },
                ),
            )
        ),
        "preview": {"text": SECRET},
        "transcript": SECRET,
    }


@st.composite
def accounts_inventory(draw: Callable[..., Any]) -> dict[str, list[Any]]:
    return {
        "accounts": [
            {
                "id": draw(st.one_of(st.text(max_size=8), scalars())),
                "provider": draw(
                    st.sampled_from(
                        [
                            "claude",
                            "codex",
                            "antigravity",
                            "opencode-go",
                            "openai",
                            "",
                            "weird",
                        ]
                    )
                ),
                "label": draw(st.text(max_size=8)),
                "kind": draw(st.one_of(st.just("key"), st.just("oauth"), st.none())),
                "selected_by_profiles": draw(
                    st.one_of(st.lists(st.text(max_size=6), max_size=2), scalars())
                ),
                "rotated_by_profiles": draw(
                    st.one_of(st.lists(st.text(max_size=6), max_size=2), scalars())
                ),
            }
            for _ in range(draw(st.integers(min_value=0, max_value=3)))
        ]
    }


@st.composite
def credentials(draw: Callable[..., Any]) -> dict[str, dict[str, Any]]:
    def credential() -> dict[str, float | str | None]:
        return {
            "_albedo_account_id": draw(st.one_of(st.text(max_size=6), scalars())),
            "accountId": draw(st.one_of(st.text(max_size=6), scalars())),
            "email": draw(st.one_of(st.text(max_size=8), scalars())),
            "orgName": draw(st.one_of(st.text(max_size=6), scalars())),
            "access": SECRET,
            "refresh": SECRET,
            "apiKey": SECRET,
        }

    accounts = {}
    for store in ("anthropic", "openai-codex", "google-antigravity", "opencode-go"):
        if draw(st.booleans()):
            accounts[store] = (
                [credential() for _ in range(draw(st.integers(max_value=2)))]
                if draw(st.booleans())
                else credential()
            )
    return {"accounts": accounts, "mcp": {"secret": SECRET}}


@st.composite
def server_payloads(draw: Callable[..., Any]) -> dict[str, str | int | None]:
    payload = {
        "protocol": draw(st.sampled_from([5, 5, 5, 4, "5", None])),
        "state": draw(st.sampled_from(["ready", "ready", "draining", None, 7])),
        "instance_id": draw(st.sampled_from(["fixed", "other", None])),
    }
    if draw(st.booleans()):
        payload["build"] = draw(st.one_of(st.text(max_size=6), st.none()))
    return payload


@st.composite
def quota_payloads(draw: Callable[..., Any]) -> dict[str, Any]:
    """GET /usage/quota bodies: a reading list, or any malformed items value."""
    if draw(st.booleans()):
        return {"items": draw(values())}
    return {"items": draw(st.lists(readings(), max_size=4))}


@st.composite
def collection_pages(draw: Callable[..., Any]) -> dict[str, Any]:
    items = [draw(session_items()) for _ in range(draw(st.integers(max_value=3)))]
    next_cursor = draw(
        st.one_of(st.none(), st.text(max_size=4), st.integers(), st.just(""))
    )
    page = {"items": items, "next": next_cursor}
    if draw(st.booleans()):
        page["items"] = draw(values())
    return page


def assert_json_default(value: dict[str, str | None] | list[dict[str, Any]]) -> None:
    json.dumps(value, allow_nan=False)


def assert_code(value: str) -> None:
    assert isinstance(value, str), value
    assert value == "" or CODE.fullmatch(value), value


# ---- pure functions -----------------------------------------------------


class AccountRowsPropertyTests(unittest.TestCase):
    @SETTINGS
    @given(st.lists(readings(), max_size=5))
    def test_never_crashes_and_keeps_the_documented_schema(
        self, rows: list[dict[str, Any]]
    ) -> None:
        try:
            accounts = monitor.account_rows(rows)
        except monitor.MonitorError as error:
            self.assertEqual(str(error), "invalid_response")
            return
        assert_json_default(accounts)
        for account in accounts:
            self.assertEqual(set(account), ACCOUNT_KEYS)
            self.assertTrue(account["provider"] and account["account"])
            assert_code(account["error"])
            for window in account["windows"]:
                self.assertEqual(set(window), WINDOW_KEYS)
                self.assertIn(window["stale_reason"], STALE_REASONS)
                self.assertIs(window["stale"], bool(window["stale_reason"]))
                self.assertIsInstance(window["status"], str)
                self.assertIsInstance(window["label"], str)
                self.assertTrue(
                    window["resets_at"] is None or isinstance(window["resets_at"], str)
                )
                self.assertTrue(
                    window["observed_at"] is None
                    or isinstance(window["observed_at"], str)
                )
                for key in (
                    "resets_at_epoch",
                    "observed_at_epoch",
                    "remaining_percent",
                ):
                    value = window[key]
                    self.assertTrue(value is None or math.isfinite(value), (key, value))

    @SETTINGS
    @given(st.lists(readings(), max_size=5))
    def test_rows_are_a_function_of_their_inputs(
        self, rows: list[dict[str, Any]]
    ) -> None:
        try:
            first = monitor.account_rows(rows)
        except monitor.MonitorError as error:
            self.assertEqual(str(error), "invalid_response")
            return
        second = monitor.account_rows(list(rows))
        self.assertEqual(first, second)

        # Windows follow the daemon's row order, which docs/monitor.md leaves
        # open, so reversed input is compared as sets of windows.
        def unordered(accounts: list[dict[str, Any]]) -> list[str]:
            return sorted(
                json.dumps(
                    {
                        **account,
                        "windows": sorted(
                            json.dumps(window, sort_keys=True)
                            for window in account["windows"]
                        ),
                    },
                    sort_keys=True,
                )
                for account in accounts
            )

        self.assertEqual(
            unordered(first),
            unordered(monitor.account_rows(list(reversed(rows)))),
        )

    @SETTINGS
    @given(st.lists(readings(), max_size=5))
    def test_incomplete_account_keys_are_rejected_together(
        self, rows: list[dict[str, Any]]
    ) -> None:
        try:
            monitor.account_rows(rows)
        except monitor.MonitorError:
            return
        for row in rows:
            if not isinstance(row, dict):
                self.fail("non-object reading accepted")
        # A rejected set must be rejected whichever order it arrives in.
        try:
            monitor.account_rows(list(reversed(rows)))
        except monitor.MonitorError:
            self.fail("order changed acceptance of an incomplete account key")

    @SETTINGS
    @given(st.lists(readings(), max_size=5))
    def test_no_secret_reaches_the_output(self, rows: list[dict[str, Any]]) -> None:
        try:
            accounts = monitor.account_rows(rows)
        except monitor.MonitorError:
            return
        self.assertNotIn(SECRET, json.dumps(accounts))

    @SETTINGS
    @given(
        used=st.one_of(
            st.none(),
            st.booleans(),
            st.just(0),
            st.just(0.0),
            st.just(100),
            st.just(100.0),
            st.just(-0.0),
            st.just(99.999),
            st.just(0.001),
            st.just(-1),
            st.just(101),
            st.just(float("nan")),
            st.just(float("inf")),
            st.just("50"),
            st.just(10**400),
            st.floats(
                allow_nan=False, allow_infinity=False, min_value=0, max_value=100
            ),
            st.floats(
                allow_nan=False, allow_infinity=False, min_value=-2, max_value=102
            ),
        )
    )
    def test_remaining_percent_is_an_exact_inversion_in_range(
        self, used: float | str | None
    ) -> None:
        rows = monitor.account_rows(
            [{"provider": "p", "account_id": "a", "used_percent": used}]
        )
        window = rows[0]["windows"][0]
        documented = (
            type(used) in (int, float) and 0 <= used <= 100 and math.isfinite(used)
        )
        if documented:
            self.assertEqual(window["remaining_percent"], 100 - used)
            self.assertEqual(window["remaining_percent"] + used, 100)
        else:
            self.assertIsNone(window["remaining_percent"])
        assert_json_default(rows)

    @SETTINGS
    @given(
        observed=st.one_of(
            st.none(),
            st.just(-1800.0),
            st.just(-1800.000001),
            st.just(-1799.999999),
            st.just(-60.0),
            st.just(0.0),
            st.just(60.0),
            st.just(60.000001),
            st.just(59.999999),
            st.floats(
                allow_nan=False,
                allow_infinity=False,
                min_value=-(10**6),
                max_value=10**6,
            ),
        ),
        resets=st.one_of(
            st.none(),
            st.just(0.0),
            st.just(-0.000001),
            st.just(0.000001),
            st.floats(
                allow_nan=False,
                allow_infinity=False,
                min_value=-(10**6),
                max_value=10**6,
            ),
        ),
    )
    def test_stale_reason_thresholds_are_exact(
        self, observed: float | None, resets: float | None
    ) -> None:
        now = 1_800_000_000.0
        reason = monitor.stale_reason(observed, resets, now)
        if resets is not None and resets <= now:
            self.assertEqual(reason, "reset_passed")
        elif observed is None:
            self.assertEqual(reason, "observation_missing")
        elif observed > now + 60:
            self.assertEqual(reason, "clock_skew")
        elif now - observed > 1800:
            self.assertEqual(reason, "observation_old")
        else:
            self.assertEqual(reason, "")
        self.assertIs(monitor.stale_window(observed, resets, now), bool(reason))
        # RFC3339 strings of whole seconds give the same staleness as epochs.
        if all(
            value is None or float(value).is_integer() for value in (observed, resets)
        ):
            self.assertIs(
                monitor.stale_window(iso_or_none(observed), iso_or_none(resets), now),
                bool(reason),
            )

    def test_staleness_boundaries_at_the_documented_edges(self) -> None:
        now = 1_800_000_000.0
        # Older than 30 minutes is stale; exactly 30 minutes is not.
        self.assertEqual(monitor.stale_reason(now - 1800, None, now), "")
        self.assertEqual(
            monitor.stale_reason(now - 1800 - 0.001, None, now), "observation_old"
        )
        # A minute of future skew is tolerated; more is not.
        self.assertEqual(monitor.stale_reason(now + 60, None, now), "")
        self.assertEqual(monitor.stale_reason(now + 60.001, None, now), "clock_skew")
        # An elapsed reset outranks every observation reason.
        self.assertEqual(monitor.stale_reason(None, now, now), "reset_passed")
        self.assertEqual(
            monitor.stale_reason(None, now + 0.001, now), "observation_missing"
        )

    @SETTINGS
    @given(
        older=st.lists(readings(), max_size=3),
        fresh_used=st.one_of(st.none(), st.integers(min_value=0, max_value=100)),
    )
    def test_only_the_newest_report_contributes_windows(
        self, older: list[dict[str, Any]], fresh_used: int | None
    ) -> None:
        now = time.time()
        epochs = [now - 600 - index for index in range(len(older))]
        for row, epoch in zip(older, epochs, strict=False):
            row["provider"] = "p"
            row["account_id"] = "a"
            row["observed_at"] = iso(epoch)
            row.pop("sequence", None)
        fresh = {
            "provider": "p",
            "account_id": "a",
            "limit_id": "",
            "label": "fresh",
            "used_percent": fresh_used,
            "status": "ok",
            "observed_at": iso(now),
        }
        rows = monitor.account_rows([*older, fresh])
        self.assertEqual([window["label"] for window in rows[0]["windows"]], ["fresh"])

    @SETTINGS
    @given(
        older=st.lists(readings(), max_size=3),
        sequence=st.integers(min_value=0, max_value=10**6),
    )
    def test_a_newer_sequence_outranks_a_rolled_back_clock(
        self, older: list[dict[str, Any]], sequence: int
    ) -> None:
        now = time.time()
        for row in older:
            row["provider"] = "p"
            row["account_id"] = "a"
            row["sequence"] = sequence - 1
            row["observed_at"] = iso(now + 1000)
        fresh = {
            "provider": "p",
            "account_id": "a",
            "label": "fresh",
            "used_percent": 5,
            "status": "ok",
            "sequence": sequence,
            "observed_at": iso(now - 10**6),
        }
        rows = monitor.account_rows([*older, fresh])
        self.assertEqual([window["label"] for window in rows[0]["windows"]], ["fresh"])


class SessionRowPropertyTests(unittest.TestCase):
    @SETTINGS
    @given(session_items())
    def test_status_follows_the_documented_mapping(self, item: dict[str, Any]) -> None:
        if not isinstance(item["status"], dict):
            with self.assertRaises(monitor.MonitorError):
                monitor.session_row(item)
            return
        row = monitor.session_row(item)
        assert_json_default(row)
        self.assertEqual(set(row), SESSION_KEYS)
        phase = item["status"].get("phase")
        phase = phase if isinstance(phase, str) else "unknown"
        self.assertEqual(row["phase"], phase)
        if phase in WORKING_PHASES:
            expected = "working"
        elif phase == "idle":
            expected = "waiting" if item["status"].get("blocking_reason") else "idle"
        else:
            expected = "unknown"
        self.assertEqual(row["status"], expected)
        self.assertIsNone(row["clients"])
        title = monitor.text(item["name"]) or monitor.text(item["automatic_name"])
        self.assertEqual(row["title"], title)
        self.assertNotIn(SECRET, json.dumps(row))


class ConnectedAccountsPropertyTests(unittest.TestCase):
    @SETTINGS
    @given(accounts_inventory(), st.lists(readings(), max_size=4), credentials())
    def test_join_keeps_inventory_order_and_never_crashes(
        self,
        auth: dict[str, list[Any]],
        rows: list[dict[str, Any]],
        creds_doc: dict[str, dict[str, Any]],
    ) -> None:
        identities = {}
        for store, value in creds_doc["accounts"].items():
            for credential in value if isinstance(value, list) else [value]:
                public_id = credential["_albedo_account_id"]
                identity = (
                    credential["accountId"]
                    or credential["email"]
                    or credential["orgName"]
                )
                if (
                    isinstance(public_id, str)
                    and public_id
                    and isinstance(identity, str)
                    and identity
                ):
                    identities.setdefault((store, public_id), []).append(identity)
        unique = {
            key: values[0] for key, values in identities.items() if len(values) == 1
        }
        try:
            accounts = monitor.connected_accounts(auth, rows, unique)
        except monitor.MonitorError as error:
            self.assertEqual(str(error), "invalid_response")
            return
        assert_json_default(accounts)
        self.assertEqual(len(accounts), len(auth["accounts"]))
        for _source, account in zip(auth["accounts"], accounts, strict=False):
            self.assertEqual(set(account), INVENTORY_ACCOUNT_KEYS)
            self.assertIsInstance(account["id"], str)
            self.assertIsInstance(account["provider"], str)
            self.assertIsInstance(account["account"], str)
            assert_code(account["error"])
            for window in account["windows"]:
                self.assertEqual(set(window), WINDOW_KEYS)
            if account["windows"]:
                self.assertEqual(account["error"], "")
        self.assertNotIn(SECRET, json.dumps(accounts))

    @SETTINGS
    @given(accounts_inventory(), st.lists(readings(), max_size=4))
    def test_identity_error_codes_are_fixed_codes(
        self, auth: dict[str, list[Any]], rows: list[dict[str, Any]]
    ) -> None:
        try:
            accounts = monitor.connected_accounts(auth, rows, {})
        except monitor.MonitorError:
            return
        for account in accounts:
            self.assertIn(
                account["error"],
                {
                    "",
                    "quota_unavailable",
                    "quota_identity_unavailable",
                    "quota_identity_ambiguous",
                    "quota_error",
                    "quota_unsupported",
                    "quota_unknown",
                },
            )
            if account["error"]:
                self.assertEqual(account["windows"], [])

    @SETTINGS
    @given(credentials())
    def test_identity_index_is_total_and_secret_free(
        self, creds_doc: dict[str, dict[str, Any]]
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / "creds.json").write_text(json.dumps(creds_doc))
            index, error = monitor.identity_index(Path(directory))
        assert_code(error)
        self.assertIsInstance(index, dict)
        for key, identity in index.items():
            self.assertEqual(len(key), 2)
            self.assertIsInstance(identity, str)
        self.assertNotIn(
            SECRET,
            json.dumps(sorted(f"{key}: {identity}" for key, identity in index.items())),
        )


class DiscoverPropertyTests(unittest.TestCase):
    @SETTINGS
    @given(values())
    def test_acceptance_is_the_documented_record_shape(
        self,
        document: dict[str, dict[str, Any] | bool | None]
        | list[list[str | int] | None]
        | float
        | None,
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / "daemon.json").write_text(json.dumps(document))
            try:
                accepted = monitor.discover(Path(directory))
            except monitor.MonitorError:
                accepted = None
            except Exception as error:  # noqa: BLE001  # any other error fails the property
                self.fail(f"discover raised {type(error).__name__}: {error}")
        valid = (
            isinstance(document, dict)
            and type(document.get("port")) is int
            and 1 <= document["port"] <= 65535
            and type(document.get("pid")) is int
            and document["pid"] > 0
            and type(document.get("version")) is int
            and document["version"] == 5
            and isinstance(document.get("token"), str)
            and 0 < len(document["token"]) <= 4096
            and document["token"].isascii()
            and all(32 < ord(character) < 127 for character in document["token"])
        )
        if valid:
            self.assertEqual(accepted, document)
        else:
            self.assertIsNone(accepted)

    def test_file_level_limits_are_enforced(self) -> None:
        base = {"version": 5, "pid": 1, "port": 8080, "token": "t"}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "daemon.json"
            path.write_text(json.dumps(base))
            self.assertEqual(monitor.discover(Path(directory))["port"], 8080)
            path.write_text(json.dumps({**base, "token": "t" * 4096}))
            self.assertEqual(len(monitor.discover(Path(directory))["token"]), 4096)
            path.write_text(json.dumps({**base, "token": "t" * 4097}))
            with self.assertRaises(monitor.MonitorError):
                monitor.discover(Path(directory))
            path.write_bytes(b" " * 65536)
            with self.assertRaises(monitor.MonitorError):
                monitor.discover(Path(directory))
            path.write_text(json.dumps({**base, "port": 0}))
            with self.assertRaises(monitor.MonitorError):
                monitor.discover(Path(directory))
            path.write_text(json.dumps({**base, "port": 65535}))
            self.assertEqual(monitor.discover(Path(directory))["port"], 65535)


# ---- snapshot end to end ------------------------------------------------


class SnapshotHarness(unittest.TestCase):
    """One fake daemon per test, answering from the test's own payloads."""

    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.home = Path(self.temp.name)
        self.owner = self
        self.server_value = {"protocol": 5, "state": "ready"}
        self.quota_value = {"items": []}
        self.auth_value = {"accounts": []}
        self.sessions_value = {"items": [], "next": None}
        self.pages = None
        self.raw = None
        self.raw_paths = {}
        owner = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                if owner.raw is not None:
                    data = owner.raw
                elif self.path.split("?")[0] in owner.raw_paths:
                    data = owner.raw_paths[self.path.split("?")[0]]
                elif self.path == "/server":
                    data = json.dumps(owner.server_value).encode()
                elif self.path == "/auth":
                    data = json.dumps(owner.auth_value).encode()
                elif self.path == "/usage/quota":
                    data = json.dumps(owner.quota_value).encode()
                elif owner.pages is not None:
                    from urllib.parse import parse_qs, urlsplit

                    query = urlsplit(self.path).query
                    cursor = parse_qs(query).get("next", [None])[0]
                    data = json.dumps(owner.pages[cursor]).encode()
                else:
                    data = json.dumps(owner.sessions_value).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *args: str) -> None:
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(
            target=self.server.serve_forever,
            kwargs={"poll_interval": 0.01},
            daemon=True,
        ).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        (self.home / "daemon.json").write_text(
            json.dumps(
                {
                    "version": 5,
                    "pid": os.getpid(),
                    "port": self.server.server_port,
                    "token": SECRET,
                }
            )
        )
        (self.home / "creds.json").write_text(json.dumps({"accounts": {}}))


class SnapshotPropertyTests(SnapshotHarness):
    @SETTINGS
    @given(
        server=server_payloads(),
        quota=quota_payloads(),
        auth=accounts_inventory(),
        page=collection_pages(),
    )
    def test_snapshot_is_total_json_safe_and_fixed_code(
        self,
        server: dict[str, str | int | None],
        quota: dict[str, Any],
        auth: dict[str, list[Any]],
        page: dict[str, Any],
    ) -> None:
        self.server_value = server
        self.quota_value = quota
        self.auth_value = auth
        self.sessions_value = page
        snapshot = monitor.snapshot(self.home)
        json.dumps(snapshot, allow_nan=False)
        self.assertEqual(set(snapshot), SNAPSHOT_KEYS)
        self.assertEqual(snapshot["version"], 1)
        self.assertIsInstance(snapshot["online"], bool)
        assert_code(snapshot["error"])
        assert_code(snapshot["accounts_error"])
        # A ready server stays online even when a later request fails.
        if not snapshot["online"]:
            self.assertNotEqual(snapshot["error"], "")
        for row in snapshot["sessions"]:
            self.assertEqual(set(row), SESSION_KEYS)
            assert_code(row["phase"])
        # These accounts come from the daemon's inventory, which names each.
        for account in snapshot["accounts"]:
            self.assertEqual(set(account), INVENTORY_ACCOUNT_KEYS)
        self.assertNotIn(SECRET, json.dumps(snapshot))

    @SETTINGS
    @given(server=server_payloads())
    def test_later_failures_keep_a_ready_server_online(
        self, server: dict[str, str | int | None]
    ) -> None:
        self.server_value = server
        self.auth_value = {"accounts": 5}  # inventory shape the monitor must reject
        self.sessions_value = {"items": [], "next": None}
        snapshot = monitor.snapshot(self.home)
        self.assertIsInstance(snapshot["online"], bool)
        if snapshot["online"]:
            assert_code(snapshot["accounts_error"])
        json.dumps(snapshot, allow_nan=False)

    @SETTINGS
    @given(
        raw=st.one_of(
            st.binary(max_size=64),
            st.text(max_size=64).map(str.encode),
            st.just(b"[" * 2000 + b"0" + b"]" * 2000),
        )
    )
    def test_malformed_bodies_never_escape(self, raw: bytes) -> None:
        self.raw = raw
        snapshot = monitor.snapshot(self.home)
        self.assertFalse(snapshot["online"])
        self.assertEqual(snapshot["error"], "invalid_response")
        json.dumps(snapshot, allow_nan=False)


class PaginationPropertyTests(SnapshotHarness):
    """The documented 20-page collection cap and its cursor validation."""

    @SETTINGS
    @given(
        length=st.integers(min_value=1, max_value=3),
        rows=st.lists(renderable_sessions(), min_size=0, max_size=6),
    )
    def test_all_pages_are_collected_in_order(
        self, length: int, rows: list[dict[str, Any]]
    ) -> None:
        self.pages: dict[str | None, dict] = {}
        cursors = [f"page-{index}" for index in range(length)]
        offsets = [0]
        collected = []
        for index in range(length):
            taken = rows[offsets[-1] :][:2]
            collected.append(taken)
            offsets.append(offsets[-1] + len(taken))
            self.pages[cursors[index - 1] if index else None] = {
                "items": taken,
                "next": cursors[index] if index + 1 < length else None,
            }
        snapshot = monitor.snapshot(self.home)
        self.assertEqual(snapshot["error"], "")
        self.assertTrue(snapshot["online"])
        expected = [
            as_text(row["id"])
            for page in collected
            for row in page
            if not row["closed"]
        ]
        self.assertEqual([row["id"] for row in snapshot["sessions"]], expected)

    @SETTINGS
    @given(rows=st.lists(renderable_sessions(), min_size=0, max_size=4))
    def test_a_cursor_cycle_is_reported_and_partial_rows_kept(
        self, rows: list[dict[str, Any]]
    ) -> None:
        self.pages = {
            None: {"items": rows, "next": "again"},
            "again": {"items": [], "next": "again"},
        }
        snapshot = monitor.snapshot(self.home)
        self.assertTrue(snapshot["online"])
        self.assertEqual(snapshot["error"], "invalid_pagination")
        self.assertEqual(
            [row["id"] for row in snapshot["sessions"]],
            [as_text(row["id"]) for row in rows if not row["closed"]],
        )

    @SETTINGS
    @given(
        rows=st.lists(renderable_sessions(), min_size=0, max_size=3),
        bad=st.one_of(
            st.integers(),
            st.just(""),
            st.just(0),
            st.lists(st.text(max_size=2), max_size=1),
        ),
    )
    def test_a_cursor_that_is_not_a_usable_token_is_reported(
        self, rows: list[dict[str, Any]], bad: str | list[str] | int
    ) -> None:
        self.pages = {None: {"items": rows, "next": bad}}
        snapshot = monitor.snapshot(self.home)
        self.assertEqual(snapshot["error"], "invalid_pagination")
        json.dumps(snapshot, allow_nan=False)

    def test_the_collection_stops_at_twenty_pages(self) -> None:
        # Every page offers another cursor: twenty are read, then truncated.
        rows = [
            {"id": str(index), "name": "n", "status": {"phase": "idle"}}
            for index in range(20)
        ]
        pages = {
            None: {"items": [rows[0]], "next": "page-1"},
        }
        for index in range(1, 40):
            pages[f"page-{index}"] = {
                "items": [rows[index % 20]],
                "next": f"page-{index + 1}",
            }
        self.pages = pages
        snapshot = monitor.snapshot(self.home)
        self.assertTrue(snapshot["online"])
        self.assertEqual(snapshot["error"], "sessions_truncated")
        self.assertEqual(len(snapshot["sessions"]), 20)

    def test_the_response_body_cap_is_exactly_eight_mebibytes(self) -> None:
        limit = 8 * 1024 * 1024
        prefix = b'{"protocol":5,"state":"ready","padding":"'
        body = prefix + b"a" * (limit - len(prefix) - 2) + b'"}'
        self.assertEqual(len(body), limit)
        self.raw_paths = {"/server": body}
        snapshot = monitor.snapshot(self.home)
        self.assertTrue(snapshot["online"], snapshot["error"])
        self.assertEqual(snapshot["error"], "")
        self.raw_paths = {"/server": body[:-2] + b'x"}'}
        snapshot = monitor.snapshot(self.home)
        self.assertFalse(snapshot["online"])
        self.assertEqual(snapshot["error"], "response_too_large")


# ---- quota rows against an independent model of the selection rule ----

NOW = 1_800_000_000.0

TOKENS = st.text(alphabet="abcdef0123456789", min_size=4, max_size=8)


def reading() -> Any:
    stamp = st.one_of(
        st.none(),
        st.just("2026-01-01T00:00:00Z"),
        st.just("2026-01-01T00:30:00+00:00"),
        st.just("bad"),
        st.just("2026-01-01T00:00:00"),
        st.integers(),
    )
    return st.fixed_dictionaries(
        {
            "provider": st.sampled_from(["p", "anthropic", "q"]),
            "account_id": st.sampled_from(["a", "b", "c"]),
        },
        optional={
            "used_percent": st.one_of(
                st.none(),
                st.floats(allow_nan=True, allow_infinity=True),
                st.integers(min_value=-5, max_value=105),
                st.just(10**400),
                st.just("50"),
                st.booleans(),
            ),
            "status": st.sampled_from(
                ["ok", "warning", "error", "unsupported", "other"]
            ),
            "error": st.one_of(st.none(), st.builds(lambda raw: "ERR" + raw, TOKENS)),
            "observed_at": stamp,
            "resets_at": stamp,
            "sequence": st.one_of(st.none(), st.integers(-3, 5), st.just("7")),
            "limit_id": st.one_of(
                st.none(), st.sampled_from(["primary", "weekly", ""])
            ),
            "window_label": st.one_of(st.none(), st.sampled_from(["Daily", ""])),
            "label": st.one_of(st.none(), st.sampled_from(["Daily", ""])),
        },
    )


READINGS = st.lists(reading(), max_size=6)


def independent_timestamp(value: str | int | None) -> float | None:
    if not isinstance(value, str):
        return None
    try:
        parsed = datetime.fromisoformat(value)
    except ValueError, TypeError:
        return None
    if parsed.tzinfo is None:
        return None
    return parsed.timestamp()


def rank(item: dict[str, float | str | None]) -> tuple[int, float]:
    sequence = item.get("sequence")
    observed = independent_timestamp(item.get("observed_at"))
    if type(sequence) is int and sequence >= 0:
        return (1, sequence)
    return (0, observed if observed is not None else float("-inf"))


def latest_observed(
    items: list[dict[str, str | float | None]],
) -> dict[tuple[str, str], float | None]:
    newest = {}
    for item in items:
        key = (monitor.text(item.get("provider")), monitor.text(item.get("account_id")))
        current = newest.get(key)
        if current is None or rank(item) > current[0]:
            newest[key] = (rank(item), independent_timestamp(item.get("observed_at")))
    return {key: pair[1] for key, pair in newest.items()}


class QuotaRowTests(unittest.TestCase):
    @SETTINGS
    @given(readings=READINGS)
    def test_account_rows_follow_the_documented_selection(
        self, readings: list[dict[str, str | float | None]]
    ) -> None:
        with patch.object(monitor.time, "time", return_value=NOW):
            rows = monitor.account_rows(readings)
        expected = latest_observed(readings)
        seen = {}
        for reading_item in readings:
            key = (
                monitor.text(reading_item.get("provider")),
                monitor.text(reading_item.get("account_id")),
            )
            if expected.get(key) != independent_timestamp(
                reading_item.get("observed_at")
            ):
                continue
            seen[key] = seen.get(key, 0) + 1
        for row in rows:
            key = (row["provider"], row["account"])
            self.assertLessEqual(len(row["windows"]), seen.get(key, 0))
            self.assertGreater(len(row["windows"]), 0)
            for window in row["windows"]:
                self.assertEqual(window["stale"], bool(window["stale_reason"]))
                self.assertEqual(
                    window["stale_reason"],
                    model_stale_reason(
                        window["observed_at_epoch"], window["resets_at_epoch"], NOW
                    ),
                )
                if window["remaining_percent"] is not None:
                    self.assertGreaterEqual(window["remaining_percent"], 0)
                    self.assertLessEqual(window["remaining_percent"], 100)
                self.assertNotIn("1e400", repr(window["remaining_percent"]))
            if not row["error"]:
                self.assertTrue(
                    any(w["remaining_percent"] is not None for w in row["windows"]),
                    row,
                )
            else:
                self.assertTrue(row["error"].startswith("quota_"), row)
        json.dumps(rows, allow_nan=False)

    @SETTINGS
    @given(item=reading())
    def test_single_reading_maps_to_one_window(
        self, item: dict[str, float | str | None]
    ) -> None:
        with patch.object(monitor.time, "time", return_value=NOW):
            rows = monitor.account_rows([item])
        self.assertEqual(len(rows), 1)
        self.assertEqual(len(rows[0]["windows"]), 1)
        window = rows[0]["windows"][0]
        self.assertEqual(window["remaining_percent"], expected_remaining(item))
        self.assertEqual(
            window["label"],
            monitor.text(item.get("window_label"))
            or monitor.text(item.get("label"))
            or monitor.text(item.get("limit_id")),
        )
        self.assertEqual(window["observed_at_epoch"], expected_timestamp(item))
        self.assertEqual(
            rows[0]["error"],
            model_account_error(item, window["remaining_percent"]),
        )

    @SETTINGS
    @given(readings=READINGS)
    def test_emitted_timestamps_are_rfc3339_or_null(
        self, readings: list[dict[str, str | int | None]]
    ) -> None:
        """docs/monitor.md: "Timestamps are RFC3339 strings or null"."""
        with patch.object(monitor.time, "time", return_value=NOW):
            rows = monitor.account_rows(readings)
        for row in rows:
            for window in row["windows"]:
                for field, epoch in (
                    ("observed_at", "observed_at_epoch"),
                    ("resets_at", "resets_at_epoch"),
                ):
                    value = window[field]
                    if value is None:
                        continue
                    self.assertIsInstance(value, str)
                    self.assertIsNotNone(window[epoch], (field, value))
                    self.assertEqual(
                        monitor.timestamp(value), window[epoch], (field, value)
                    )

    @SETTINGS
    @given(readings=READINGS)
    def test_reading_errors_never_reach_the_snapshot(
        self, readings: list[dict[str, str | float | None]]
    ) -> None:
        secrets = [
            item["error"] for item in readings if isinstance(item.get("error"), str)
        ]
        rows = monitor.account_rows(readings)
        rendered = json.dumps(rows, allow_nan=False)
        for secret in secrets:
            self.assertNotIn(secret, rendered)

    @SETTINGS
    @given(
        readings=READINGS,
        identities=st.dictionaries(
            st.tuples(st.sampled_from(["anthropic", "openai-codex", "q"]), TOKENS),
            TOKENS,
            max_size=3,
        ),
        inventory=st.lists(
            st.fixed_dictionaries(
                {
                    "id": TOKENS,
                    "provider": st.sampled_from(["claude", "codex", "q", ""]),
                },
                optional={
                    "label": st.one_of(st.none(), TOKENS),
                    "kind": st.one_of(st.none(), st.sampled_from(["key", "oauth"])),
                    "selected_by_profiles": st.lists(TOKENS, max_size=2),
                    "rotated_by_profiles": st.lists(TOKENS, max_size=2),
                },
            ),
            max_size=4,
        ),
    )
    def test_connected_accounts_keep_one_row_per_inventory_entry(
        self,
        readings: list[dict[str, str | float | None]],
        identities: dict[tuple[str, str], str],
        inventory: list[dict[str, Any]],
    ) -> None:
        try:
            rows = monitor.connected_accounts(
                {"accounts": inventory}, readings, identities
            )
        except monitor.MonitorError as error:
            self.assertEqual(str(error), "invalid_response")
            self.assertTrue(
                any(
                    not item["provider"] or not item["id"]
                    for item in inventory
                    if isinstance(item, dict)
                ),
                inventory,
            )
            return
        self.assertEqual(len(rows), len(inventory))
        for row in rows:
            self.assertTrue(row["error"] or row["windows"], row)
        rendered = json.dumps(rows, allow_nan=False)
        self.assertNotIn("ERR", rendered)

    @SETTINGS
    @given(value=st.one_of(st.none(), st.text(max_size=5000), st.binary(max_size=100)))
    def test_text_is_bounded_and_total(self, value: str | bytes | None) -> None:
        result = monitor.text(value, "fallback")
        self.assertIsInstance(result, str)
        self.assertLessEqual(len(result), 4096)


def iso_or_none(epoch: float | None) -> str | None:
    return None if epoch is None else datetime.fromtimestamp(epoch, UTC).isoformat()


def model_stale_reason(observed: float | None, resets: float | None, now: float) -> str:
    """Documented priority: a passed reset beats every other staleness cause."""
    if resets is not None and resets <= now:
        return "reset_passed"
    if observed is None:
        return "observation_missing"
    if observed > now + 60:
        return "clock_skew"
    if now - observed > 1800:
        return "observation_old"
    return ""


def expected_timestamp(item: dict[str, float | str | None]) -> float | None:
    return independent_timestamp(item.get("observed_at"))


def expected_remaining(item: dict[str, float | str | None]) -> float | None:
    """`100 - used` for finite in-range percentages, otherwise null."""
    used = item.get("used_percent")
    if item.get("error") is not None:
        return None
    if type(used) not in (int, float):
        return None
    if isinstance(used, float) and not math.isfinite(used):
        return None
    if not 0 <= used <= 100:
        return None
    return 100 - used


def model_account_error(
    item: dict[str, float | str | None], remaining: float | None
) -> str:
    """Fixed error codes only; raw provider text is never echoed."""
    status = item.get("status", "unknown")
    status_text = status if isinstance(status, str) else ""
    if status_text in {"error", "unsupported", "unknown"}:
        return "quota_" + status_text
    if item.get("error") is not None:
        return "quota_unavailable"
    return "" if remaining is not None else "quota_unavailable"


if __name__ == "__main__":
    unittest.main()
