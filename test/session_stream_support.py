"""One session event subscription, read in the background so a test can wait
(from upstream's former e2e/session_status_test.py)."""

import http.client
import json
import queue
import threading
import time
from collections.abc import Callable
from typing import Any

from harness import Albedo

# Long enough for the daemon's sidebar pace plus a loaded test host.
PUSH_SECONDS = 25


class Stream:
    """One session subscription, read in the background so a test can wait."""

    def __init__(self, app: Albedo, session: str) -> None:
        self.connection = http.client.HTTPConnection(
            "127.0.0.1", app.connection["port"]
        )
        self.connection.request(
            "GET",
            f"/sessions/{session}/events?tail=0",
            headers={
                "Authorization": "Bearer " + app.connection["token"],
                "Accept": "text/event-stream",
            },
        )
        self.response = self.connection.getresponse()
        self.batches: queue.Queue[dict[str, Any]] = queue.Queue()
        self._pending_events: Any = iter(())
        self.reader = threading.Thread(target=self._read, daemon=True)
        self.reader.start()

    def _read(self) -> None:
        try:
            for line in self.response:
                if line.startswith(b"data: "):
                    self.batches.put(json.loads(line[6:]))
        except OSError, ValueError, AttributeError:
            # The stream was closed under the reader at cleanup; http.client
            # reports that as a missing buffer rather than a socket error.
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
        self.connection.close()
