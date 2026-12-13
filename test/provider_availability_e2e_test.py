"""Reversible profile disable: no deletion, discovery, routing, or secret leakage."""

import json
import unittest
import urllib.error
from typing import Any

from harness import Albedo, Provider, latest_user, python, text


class ProviderAvailabilityTests(unittest.TestCase):
    def setUp(self) -> None:
        def script(request: dict[str, Any]) -> Any:
            last = request["messages"][-1]
            if last.get("role") == "tool":
                return text("checked")
            prompt = latest_user(request)
            if prompt == "inspect models":
                return python("print(json.dumps(await agents.models()))")
            if prompt == "reject disabled":
                return python(
                    "try:\n"
                    "    await agents.self.spawn('no', name='disabled', "
                    "model='openrouter/router-model')\n"
                    "except AgentsError as error:\n"
                    "    print('REFUSED', error)"
                )
            return text("ok")

        self.provider = Provider(script)
        self.gateway = Provider(
            lambda _: text("unused"), catalog={"data": [{"id": "router-model"}]}
        )
        self.addCleanup(self.provider.release)
        self.addCleanup(self.gateway.release)
        self.app = Albedo(
            self.provider,
            providers={
                "fixture": {
                    "extension": "openai",
                    "baseUrl": self.provider.url,
                    "apiKey": "fixture-key",
                    "model": "fixture-model",
                    "protocol": "chat_completions",
                },
                "openrouter": {
                    "extension": "openai",
                    "baseUrl": self.gateway.url,
                    "apiKey": "router-secret",
                    "model": "router-model",
                    "protocol": "chat_completions",
                    "custom": "preserve",
                },
            },
        )
        self.enterContext(self.app)
        self.session = self.app.session()

    def results(self) -> list[dict[str, float | str]]:
        return [
            json.loads(part["value"])
            for entry in self.app.history(self.session)["items"]
            if entry["kind"] == "tool" and entry["tool"]["name"] == "python"
            for part in entry["content"]
            if part["kind"] == "json" and part["field"] == "result"
        ]

    def turn(self, prompt: str) -> str:
        before = len(self.results())
        self.app.prompt(self.session, prompt).close()
        self.app.idle(self.session)
        results = self.results()
        self.assertGreater(len(results), before, prompt)
        self.assertEqual(results[-1]["status"], "ok", results[-1])
        return results[-1]["output"]

    def models(self) -> list[str]:
        output = self.turn("inspect models")
        self.assertTrue(output.lstrip().startswith("["), output)
        models = json.loads(output)
        self.assertTrue(all("/" in model for model in models), models)
        self.assertIn("fixture/fixture-model", models)
        return models

    def toggle(
        self, enabled: bool | str, profile: str = "openrouter"
    ) -> dict[str, dict[str, Any] | str]:
        route = "/settings/providers"
        with self.app.api(route) as response:
            json.load(response)
            etag = response.headers["ETag"]
        with self.app.api(
            route,
            {"profiles": {profile: {"enabled": enabled}}},
            method="PATCH",
            headers={"If-Match": etag},
        ) as response:
            return json.load(response)

    def test_disable_hides_and_blocks_then_enable_restores_without_deletion(
        self,
    ) -> None:
        self.assertIn("openrouter/router-model", self.models())
        path = self.app.home / "config.json"
        before = json.loads(path.read_text())
        creds_path = self.app.home / "creds.json"
        creds = creds_path.read_bytes() if creds_path.exists() else None
        self.toggle(False)
        saved = json.loads(path.read_text())
        self.assertFalse(saved["providers"]["openrouter"]["enabled"])
        expected = dict(before["providers"]["openrouter"], enabled=False)
        self.assertEqual(saved["providers"]["openrouter"], expected)
        self.assertEqual(
            creds_path.read_bytes() if creds_path.exists() else None, creds
        )
        self.assertFalse(
            any(model.startswith("openrouter/") for model in self.models())
        )
        self.assertIn("disabled", self.turn("reject disabled"))
        self.toggle(True)
        self.assertIn("openrouter/router-model", self.models())

    def test_toggle_rejects_non_boolean_and_unknown_profile(self) -> None:
        path = self.app.home / "config.json"
        before = path.read_bytes()
        with self.assertRaises(urllib.error.HTTPError) as caught:
            self.toggle("false")
        self.assertEqual(caught.exception.code, 400)
        with self.assertRaises(urllib.error.HTTPError) as caught:
            self.toggle(False, "missing")
        self.assertEqual(caught.exception.code, 400)
        self.assertIn(
            "cannot toggle an unknown provider profile",
            caught.exception.read().decode(),
        )
        self.assertEqual(path.read_bytes(), before)
