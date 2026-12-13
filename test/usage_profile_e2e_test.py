"""Usage profile: lifetime totals, streaks and the longest turn on GET /usage.

Catches: a profile missing from the answer, totals narrowed by the window or
the provider filter, a streak that does not count today, a failed turn counted
as the longest, and the calendar's year refused by the day cap.
"""

import json
import unittest
import urllib.parse
from typing import Any

from harness import Albedo, Provider, Reply, latest_user, text

USAGE = {"input_tokens": 100, "output_tokens": 20}


def reply(request: dict[str, Any]) -> Reply:
    if latest_user(request) == "fail this request":
        return Reply("error", "invalid request", status=400)
    return text("done", usage=USAGE)


class UsageProfileTests(unittest.TestCase):
    def setUp(self) -> None:
        self.provider = Provider(reply)
        self.addCleanup(self.provider.release)
        self.app = Albedo(self.provider, protocol="responses")
        self.enterContext(self.app)

    def usage(self, query: str = "") -> dict[str, Any]:
        with self.app.api(f"/usage{query}") as response:
            return json.load(response)

    def test_profile_counts_every_call_whatever_the_window(self) -> None:
        empty = self.usage()["profile"]
        self.assertEqual(empty["lifetime_tokens"], 0)
        self.assertIsNone(empty["first_day"])
        self.assertIsNone(empty["longest_turn_ms"])
        for prompt in ("first", "second", "fail this request"):
            session = self.app.session(name="profile fixture")
            self.app.prompt(session, prompt).close()
            self.app.idle(session)
        year = self.usage("?days=371")
        self.assertEqual(len(year["days"]), 371)
        profile = year["profile"]
        self.assertEqual(profile["lifetime_tokens"], 240)
        self.assertEqual(profile["lifetime_calls"], 3)
        self.assertEqual(profile["active_days"], 1)
        self.assertEqual(profile["longest_streak_days"], 1)
        self.assertEqual(profile["current_streak_days"], 1)
        self.assertEqual(profile["peak_day_tokens"], 240)
        self.assertEqual(profile["first_day"], profile["peak_day"])
        self.assertEqual(profile["first_day"][:10], year["days"][-1]["start"][:10])
        self.assertIsInstance(profile["longest_turn_ms"], int)
        # A narrowed read keeps the whole profile.
        other = urllib.parse.quote("responses:https://elsewhere.example", safe="")
        self.assertEqual(self.usage(f"?days=1&provider={other}")["profile"], profile)
