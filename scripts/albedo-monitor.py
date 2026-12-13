"""Read a bounded, non-attaching daemon snapshot; startup requires --start-daemon."""

import argparse
import fcntl
import http.client
import json
import math
import os
import signal
import stat
import subprocess
import time
from datetime import datetime
from pathlib import Path
from types import FrameType
from typing import Any, Never
from urllib.parse import urlencode

ALBEDO_CLI = "albedo"
# Daemon protocol of discovery and /server; quota moved to /usage/quota in 5.
PROTOCOL = 5


class MonitorError(Exception):
    pass


def text(value: object, fallback: str | None = "") -> str | None:
    return value[:4096] if isinstance(value, str) else fallback


def object_value(value: object) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise MonitorError("invalid_response")
    return value


def array(value: object) -> list[Any]:
    if not isinstance(value, list):
        raise MonitorError("invalid_response")
    return value


class Client:
    def __init__(self, discovery: dict[str, Any], timeout: float) -> None:
        self.discovery = discovery
        self.deadline = time.monotonic() + timeout

    def remaining(self) -> float:
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise MonitorError("timeout")
        return remaining

    def get(self, path: str) -> dict[str, Any]:
        conn = http.client.HTTPConnection(
            "127.0.0.1", self.discovery["port"], timeout=self.remaining()
        )
        try:
            return object_value(json.loads(self.body(conn, path)))
        except TimeoutError:
            raise MonitorError("timeout") from None
        except OSError, http.client.HTTPException:
            raise MonitorError("daemon_unreachable") from None
        except ValueError, UnicodeError, RecursionError, OverflowError:
            raise MonitorError("invalid_response") from None
        finally:
            conn.close()

    def body(self, conn: http.client.HTTPConnection, path: str) -> bytes:
        conn.request(
            "GET",
            path,
            headers={
                "Authorization": "Bearer " + self.discovery["token"],
                "Accept": "application/json",
            },
        )
        response = conn.getresponse()
        if response.status in (401, 403):
            raise MonitorError("authentication_failed")
        if response.status != 200:
            raise MonitorError("http_" + str(response.status))
        chunks = []
        size = 0
        while True:
            remaining = self.remaining()
            if conn.sock is not None:
                conn.sock.settimeout(remaining)
            chunk = response.read1(65536)
            if not chunk:
                return b"".join(chunks)
            size += len(chunk)
            if size > 8 * 1024 * 1024:
                raise MonitorError("response_too_large")
            chunks.append(chunk)


def read_local_json(path: Path, limit: int) -> dict[str, Any]:
    descriptor = os.open(path, os.O_RDONLY | os.O_NONBLOCK)
    with os.fdopen(descriptor, "rb") as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            raise ValueError("not a regular file")
        data = handle.read(limit + 1)
    if len(data) > limit:
        raise ValueError("file too large")
    try:
        return object_value(json.loads(data))
    except RecursionError:
        raise ValueError("invalid JSON") from None


def valid_token(token: object) -> bool:
    return (
        isinstance(token, str)
        and 0 < len(token) <= 4096
        and token.isascii()
        and all(32 < ord(c) != 127 for c in token)
    )


def positive_int(value: object, limit: float = math.inf) -> bool:
    return type(value) is int and 0 < value <= limit


def discover(home: Path | str) -> dict[str, Any]:
    try:
        value = read_local_json(Path(home) / "daemon.json", 65536)
    except FileNotFoundError:
        raise MonitorError("daemon_not_running") from None
    except OSError, ValueError, UnicodeError:
        raise MonitorError("invalid_discovery") from None
    version = value.get("version")
    if not (
        positive_int(value.get("port"), 65535)
        and positive_int(value.get("pid"))
        and type(version) is int
        and version == PROTOCOL
        and valid_token(value.get("token"))
    ):
        raise MonitorError("invalid_discovery")
    return value


def session_row(item: object) -> dict[str, str | None]:
    item = object_value(item)
    state = object_value(item.get("status"))
    phase = text(state.get("phase"), "unknown")
    status = "unknown"
    if phase in {"preparing", "generating", "running", "compacting", "interrupting"}:
        status = "working"
    elif phase == "idle":
        status = "waiting" if state.get("blocking_reason") else "idle"
    return {
        "id": text(item.get("id")),
        "title": text(item.get("name")) or text(item.get("automatic_name")),
        "workspace": text(item.get("workspace")),
        "model": text(item.get("model"), None),
        "status": status,
        "phase": phase,
        "parent_id": text(item.get("parent_id"), None),
        "clients": None,
    }


def timestamp(value: object) -> float | None:
    try:
        parsed = datetime.fromisoformat(value)
        epoch = parsed.timestamp() if parsed.tzinfo is not None else None
        return epoch if epoch is not None and math.isfinite(epoch) else None
    except AttributeError, ValueError, TypeError, OverflowError, OSError:
        return None


def stale_reason(observed_at: float | None, resets_at: float | None, now: float) -> str:
    if resets_at is not None and resets_at <= now:
        return "reset_passed"
    if observed_at is None:
        return "observation_missing"
    if observed_at > now + 60:
        return "clock_skew"
    if now - observed_at > 1800:
        return "observation_old"
    return ""


def stale_window(observed: object, resets: object, now: float) -> bool:
    return bool(stale_reason(timestamp(observed), timestamp(resets), now))


def account_rows(readings: object) -> list[dict[str, Any]]:
    accounts = {}
    now = time.time()
    readings = [object_value(reading) for reading in array(readings)]
    # Older daemons return the last row for each limit, even after a newer
    # account-wide failure or a report that no longer includes that limit.
    latest = {}
    for reading in readings:
        key = (text(reading.get("provider")), text(reading.get("account_id")))
        observed = timestamp(reading.get("observed_at"))
        sequence = reading.get("sequence")
        rank = (
            (1, sequence)
            if type(sequence) is int and sequence >= 0
            else (0, observed if observed is not None else float("-inf"))
        )
        if key not in latest or rank > latest[key][0]:
            latest[key] = (rank, observed)
    for reading in readings:
        key = (text(reading.get("provider")), text(reading.get("account_id")))
        if not all(key):
            raise MonitorError("invalid_response")
        observed = timestamp(reading.get("observed_at"))
        if observed != latest[key][1]:
            continue
        account = accounts.setdefault(
            key, {"provider": key[0], "account": key[1], "windows": [], "error": ""}
        )
        status = text(reading.get("status"), "unknown")
        if reading.get("error") is not None or status in {
            "error",
            "unsupported",
            "unknown",
        }:
            account["error"] = (
                "quota_" + status
                if status in {"error", "unsupported", "unknown"}
                else "quota_unavailable"
            )
        used = reading.get("used_percent")
        remaining = None
        if (
            reading.get("error") is None
            and type(used) in (int, float)
            and 0 <= used <= 100
            and math.isfinite(used)
        ):
            remaining = 100 - used
        resets = timestamp(reading.get("resets_at"))
        reason = stale_reason(observed, resets, now)
        account["windows"].append(
            {
                "label": text(reading.get("window_label"))
                or text(reading.get("label"))
                or text(reading.get("limit_id")),
                "remaining_percent": remaining,
                "resets_at": text(reading.get("resets_at"), None)
                if resets is not None
                else None,
                "resets_at_epoch": resets,
                "observed_at": text(reading.get("observed_at"), None)
                if observed is not None
                else None,
                "observed_at_epoch": observed,
                "stale_reason": reason,
                "status": status,
                "stale": bool(reason),
            }
        )
    for account in accounts.values():
        if not account["error"] and not any(
            window["remaining_percent"] is not None for window in account["windows"]
        ):
            account["error"] = "quota_unavailable"
    return list(accounts.values())


def credential_identity(provider: str, credential: dict[str, Any]) -> str | None:
    if provider == "anthropic":
        return text(credential.get("accountId", credential.get("email")))
    if provider == "openai-codex":
        # The daemon lowercases Codex's stored email into its label.
        return text(credential.get("email")).lower() or text(
            credential.get("accountId")
        )
    if provider == "google-antigravity":
        return text(credential.get("email"))
    if provider == "opencode-go":
        email = text(credential.get("email"))
        org = text(credential.get("orgName"))
        if email and org:
            return email + " · " + org
        return email or org or text(credential.get("accountId")) or "OpenCode Go"
    return ""


def identity_candidates(
    accounts: dict[str, Any],
) -> dict[tuple[str, str], list[str]]:
    index = {}
    stores = {
        "anthropic": "anthropic",
        "openai-codex": "openai-codex",
        "google-antigravity": "google-antigravity",
        "opencode-go": "opencode-go",
    }
    for store, provider in stores.items():
        stored = accounts.get(store, [])
        for credential in stored if isinstance(stored, list) else [stored]:
            if not isinstance(credential, dict):
                continue
            public_id = text(credential.get("_albedo_account_id"))
            identity = credential_identity(provider, credential)
            if public_id and identity:
                index.setdefault((provider, public_id), []).append(identity)
    return index


def identity_index(home: Path | str) -> tuple[dict[tuple[str, str], str], str]:
    try:
        accounts = object_value(
            read_local_json(Path(home) / "creds.json", 1024 * 1024).get("accounts", {})
        )
        index = identity_candidates(accounts)
    except OSError, ValueError, UnicodeError, MonitorError:
        return {}, "account_identity_unavailable"
    return {key: values[0] for key, values in index.items() if len(values) == 1}, ""


def connected_accounts(
    auth: dict[str, Any],
    readings: object,
    identities: dict[tuple[str, str], str],
) -> list[dict[str, Any]]:
    samples = {(row["provider"], row["account"]): row for row in account_rows(readings)}
    aliases = {
        "claude": "anthropic",
        "codex": "openai-codex",
        "antigravity": "google-antigravity",
    }
    inventory = array(auth.get("accounts"))
    keys = []
    for item in inventory:
        raw = object_value(item)
        provider = text(raw.get("provider"))
        canonical = aliases.get(provider, provider)
        if raw.get("kind") == "key":
            # Key-profile quota is filed under the polling profile's name.
            profiles = array(raw.get("selected_by_profiles", [])) + array(
                raw.get("rotated_by_profiles", [])
            )
            identity = next(
                (text(name) for name in profiles if (canonical, text(name)) in samples),
                None,
            )
        else:
            identity = identities.get((canonical, text(raw.get("id"))))
        keys.append((canonical, identity))
    result = []
    for raw, key in zip(inventory, keys, strict=False):
        provider = text(raw.get("provider"))
        label = text(raw.get("label"))
        public_id = text(raw.get("id"))
        if not provider or not public_id:
            raise MonitorError("invalid_response")
        sample = samples.get(key) if key[1] and keys.count(key) == 1 else None
        result.append(
            {
                "id": public_id,
                "provider": key[0],
                "account": label or public_id,
                "windows": sample["windows"] if sample else [],
                "error": (
                    sample["error"]
                    if sample
                    else "quota_identity_unavailable"
                    if not key[1]
                    and raw.get("kind") != "key"
                    and key[0]
                    in {
                        "anthropic",
                        "openai-codex",
                        "google-antigravity",
                        "opencode-go",
                    }
                    else "quota_identity_ambiguous"
                    if key[1] and keys.count(key) != 1
                    else "quota_unavailable"
                ),
            }
        )
    return result


def daemon_absent(home: Path | str) -> bool:
    try:
        discovery = discover(home)
    except MonitorError as exc:
        if str(exc) == "daemon_not_running":
            return True
        raise
    try:
        os.kill(discovery["pid"], 0)
    except ProcessLookupError:
        return True
    except PermissionError:
        pass
    except OSError, OverflowError:
        raise MonitorError("invalid_discovery") from None
    return False


def launch_daemon(home: Path, deadline: float) -> None:
    home.mkdir(mode=0o700, parents=True, exist_ok=True)
    # Keep concurrent monitor invocations out of the native startup command.
    with (home / "monitor-start.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise MonitorError("daemon_start_in_progress") from None
        if not daemon_absent(home):
            return
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise MonitorError("daemon_start_failed")
        subprocess.run(  # noqa: S603  # fixed argv naming the packaged CLI
            [ALBEDO_CLI, "daemon"],
            env={**os.environ, "ALBEDO_HOME": str(home)},
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=remaining,
            check=True,
        )


def start_daemon(home: Path | str, deadline: float) -> None:
    if not daemon_absent(home):
        return
    try:
        launch_daemon(Path(home).resolve(), deadline)
    except OSError, subprocess.SubprocessError:
        raise MonitorError("daemon_start_failed") from None
    except MonitorError as exc:
        if str(exc) == "timeout":
            raise MonitorError("daemon_start_failed") from None
        raise


def connect(home: Path | str, deadline: float, *, start: bool) -> Client:
    if start:
        start_daemon(home, deadline)
    discovery = discover(home)
    client = Client(discovery, max(0, deadline - time.monotonic()))
    server = client.get("/server")
    if server.get("protocol") != PROTOCOL or server.get("state") != "ready":
        raise MonitorError("incompatible_daemon")
    for field in ("instance_id", "build", "digest"):
        if discovery.get(field) and discovery[field] != server.get(field):
            raise MonitorError("daemon_identity_changed")
    return client


def account_fields(client: Client, home: Path | str) -> dict[str, Any]:
    try:
        auth = client.get("/auth")
        quota = array(client.get("/usage/quota").get("items"))
        identities, error = identity_index(home)
        accounts = connected_accounts(auth, quota, identities)
    except MonitorError as exc:
        return {"accounts_error": str(exc)}
    if len(quota) >= 200 and not error:
        error = "quota_may_be_truncated"
    return {"accounts": accounts, "accounts_error": error}


def collect_sessions(client: Client, sessions: list[dict[str, str | None]]) -> None:
    cursor = None
    seen = set()
    for _ in range(20):
        query = {"scope": "all", "archived": "false", "limit": 100}
        if cursor:
            query["next"] = cursor
        page = client.get("/sessions?" + urlencode(query))
        sessions.extend(
            [
                session_row(row)
                for row in array(page.get("items"))
                if not object_value(row).get("closed", False)
            ]
        )
        cursor = page.get("next")
        if cursor is None:
            return
        if not isinstance(cursor, str) or not cursor or cursor in seen:
            raise MonitorError("invalid_pagination")
        seen.add(cursor)
    raise MonitorError("sessions_truncated")


def snapshot(
    home: Path | str, timeout: float = 5.0, *, start: bool = False
) -> dict[str, Any]:
    result = {
        "version": 1,
        "online": False,
        "error": "",
        "sessions": [],
        "accounts": [],
        "accounts_error": "",
    }
    deadline = time.monotonic() + timeout
    try:
        client = connect(home, deadline, start=start)
        result["online"] = True
        result.update(account_fields(client, home))
        collect_sessions(client, result["sessions"])
    except MonitorError as exc:
        result["error"] = str(exc)
    return result


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--home", default=os.environ.get("ALBEDO_HOME") or str(Path.home() / ".albedo")
    )
    parser.add_argument("--timeout", type=float, default=5.0)
    parser.add_argument("--start-daemon", action="store_true")
    args = parser.parse_args()
    if not math.isfinite(args.timeout) or not 0 < args.timeout <= 30:
        parser.error("--timeout must be greater than zero and at most 30 seconds")

    def timed_out(_signum: int, _frame: FrameType | None) -> Never:
        raise MonitorError("timeout")

    signal.signal(signal.SIGALRM, timed_out)
    signal.setitimer(signal.ITIMER_REAL, args.timeout)
    try:
        result = snapshot(args.home, args.timeout, start=args.start_daemon)
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
    print(json.dumps(result, allow_nan=False, separators=(",", ":")))


if __name__ == "__main__":
    main()
