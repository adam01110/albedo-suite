"""Session cost uses durable requests and the same wire field on every view."""

import json
import os
import unittest
from typing import Any

from harness import Albedo, Provider, Reply, error, text

from session_stream_support import Stream


class SessionCostTests(unittest.TestCase):
    def setUp(self) -> None:
        self.metered = True
        self.failed = False

        def reply(_: dict[str, Any]) -> Reply:
            if self.failed:
                return error(400)
            return text("ok") if self.metered else Reply("text", "ok", usage=None)

        self.provider = Provider(reply)
        self.addCleanup(self.provider.release)

        def prepare(app: Albedo) -> None:
            app.write_extensions({"models": {"refreshHours": 0}})
            (app.home / "models.json").write_text(
                json.dumps(
                    {
                        "openai": {
                            "models": {
                                "fixture-model": {
                                    "id": "fixture-model",
                                    "limit": {"context": 1000000},
                                    "cost": {"input": 2, "output": 10},
                                }
                            }
                        }
                    }
                )
            )

        self.app = Albedo(self.provider, prepare=prepare, protocol="responses")
        self.enterContext(self.app)
        self.session = self.app.session()

    def cost(self, status: bool = False) -> float | None:
        route = "/status" if status else "?tail=0"
        with self.app.api(f"/sessions/{self.session}{route}") as response:
            return json.load(response)["usage"]["session_cost_usd"]

    def listed_cost(self) -> float | None:
        with self.app.api("/sessions") as response:
            items = json.load(response)["items"]
        return next(item for item in items if item["id"] == self.session)[
            "session_cost_usd"
        ]

    def total_cost(
        self, query: str = "children=false&archived=false"
    ) -> dict[str, float]:
        with self.app.api(f"/sessions?{query}") as response:
            return json.load(response)["total_cost"]

    def test_total_stream_status_and_restart(self) -> None:
        self.assertEqual(self.cost(), 0)
        self.assertEqual(self.listed_cost(), 0)
        stream = Stream(self.app, self.session)
        try:
            self.app.prompt(self.session, "one").close()
            self.app.idle(self.session)
            self.assertEqual(
                len(self.provider.requests), 1, self.app.history(self.session)
            )
            event = stream.pushed(lambda e: e["type"] == "usage")
            self.assertAlmostEqual(event["data"]["session_cost_usd"], 0.00022)
        finally:
            stream.close()
        self.assertAlmostEqual(self.cost(), 0.00022)
        self.assertAlmostEqual(self.cost(status=True), 0.00022)
        self.assertAlmostEqual(self.listed_cost(), 0.00022)
        self.app.prompt(self.session, "two").close()
        self.app.idle(self.session)
        self.assertAlmostEqual(self.cost(), 0.00044)
        self.app.restart()
        self.assertAlmostEqual(self.cost(), 0.00044)
        # The first page totals every stored session, archived ones included.
        self.app.patch_session(self.session, {"preferences": {"archived": True}})
        other = self.app.session()
        self.app.prompt(other, "three").close()
        self.app.idle(other)
        for query in (
            "children=false&archived=false",
            "archived=true",
            "search=no-such-session",
        ):
            total = self.total_cost(query)
            self.assertAlmostEqual(total["usd"], 0.00066, msg=query)
            self.assertFalse(total["partial"], query)
        self.failed = True
        stream = Stream(self.app, self.session)
        try:
            self.app.prompt(self.session, "failed attempt").close()
            self.app.idle(self.session)
            event = stream.pushed(lambda e: e["type"] == "usage")
            # An unmetered rejection is not billed and keeps the known total.
            self.assertAlmostEqual(event["data"]["session_cost_usd"], 0.00044)
            self.assertAlmostEqual(self.cost(), 0.00044)
        finally:
            stream.close()

    def test_catalog_change_reprices_cached_estimate(self) -> None:
        self.app.prompt(self.session, "one").close()
        self.app.idle(self.session)
        self.assertAlmostEqual(self.cost(), 0.00022)
        self.assertAlmostEqual(self.listed_cost(), 0.00022)
        catalog = self.app.home / "models.json"
        written = catalog.stat().st_mtime
        catalog.write_text(
            json.dumps(
                {
                    "openai": {
                        "models": {
                            "fixture-model": {
                                "id": "fixture-model",
                                "limit": {"context": 1000000},
                                "cost": {"input": 4, "output": 20},
                            }
                        }
                    }
                }
            )
        )
        # A catalog's revision is its size and mtime in seconds, so a
        # same-size rewrite within the second would keep the old prices.
        os.utime(catalog, (written + 2, written + 2))
        self.assertAlmostEqual(self.cost(), 0.00044)
        self.assertAlmostEqual(self.listed_cost(), 0.00044)

    def test_missing_usage_is_not_free(self) -> None:
        self.metered = False
        self.app.prompt(self.session, "one").close()
        self.app.idle(self.session)
        self.assertIsNone(self.cost())
        self.assertIsNone(self.cost(status=True))
        self.assertIsNone(self.listed_cost())
        self.assertEqual(self.total_cost(), {"usd": 0, "partial": True})
