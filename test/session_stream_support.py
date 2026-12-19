"""One session follow on the daemon's ``GET /events`` socket, read in the
background so a test can wait (from upstream's former
e2e/session_status_test.py, moved onto protocol 5's WebSocket stream)."""

import queue
import threading
import time
from collections.abc import Callable
from typing import Any

from harness import Albedo
from scenario_support._ws_support import EventSocket

# Long enough for the daemon's sidebar pace plus a loaded test host.
PUSH_SECONDS = 25
KEY = "session"


class Stream:
    """One session follow, read in the background so a test can wait."""

    def __init__(self, app: Albedo, session: str) -> None:
        self.socket = EventSocket(app)
        self.socket.follow_session(KEY, session, tail=0)
        # Keepalives arrive every 15 seconds; the reader blocks between them.
        self.socket.socket.settimeout(None)
        self.batches: queue.Queue[dict[str, Any]] = queue.Queue()
        self._pending_events: Any = iter(())
        self.reader = threading.Thread(target=self._read, daemon=True)
        self.reader.start()

    def _read(self) -> None:
        try:
            while (batch := self.socket.next_batch(KEY)) is not None:
                self.batches.put(batch)
        except OSError, ValueError, AttributeError:
            # The socket was closed under the reader at cleanup.
            return

    def batch(self, seconds: float = PUSH_SECONDS) -> dict[str, Any]:
        try:
            return self.batches.get(timeout=seconds)
        except queue.Empty:
            raise AssertionError(f"no stream batch within {seconds}s") from None

    def pushed(
        self, matches: Callable[[dict[str, Any]], object], seconds: float = PUSH_SECONDS
    ) -> dict[str, Any]:
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            for event in self._pending_events:
                if matches(event):
                    return event
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            self._pending_events = iter(self.batch(remaining)["events"])
        raise AssertionError(f"no pushed event within {seconds}s")

    def close(self) -> None:
        self.socket.close()
