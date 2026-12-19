"""Lazy MCP daemon tests.

Run through scripts/test-e2e.py, which copies these cases and their fixtures
into the pinned upstream test tree and uses the supplied runtime binaries.
"""

import json
import sys
import time
import unittest
from pathlib import Path
from typing import Any

from harness import Albedo, Provider, alive, python, system_prompt, text

SERVER = Path(__file__).with_name("fake_mcp_server.py")
REMOTE = "REMOTE_SCHEMA_SENTINEL"


class LazyMcpTests(unittest.TestCase):
    markers: Path

    def setUp(self) -> None:
        self.code = None
        self.lazy = self._testMethodName != "test_eager_default_is_unchanged"

        def script(_request: dict[str, Any]) -> Any:
            if self.code is not None:
                code, self.code = self.code, None
                return python(code + "\nprint('LAZY_CELL_OK')")
            return text("done")

        self.provider = Provider(script)
        self.addCleanup(self.provider.release)

        def prepare(app: Albedo) -> None:
            self.markers = app.root / "mcp-markers"
            self.markers.mkdir()
            servers = {}
            for name in ("fake", "other", "disabled", "excluded", "filtered", "broken"):
                control = self.markers / name
                control.mkdir()
                tools = [
                    {
                        "name": tool,
                        "description": REMOTE + " " + tool,
                        "inputSchema": {
                            "type": "object",
                            "properties": {"message": {"type": "string"}},
                        },
                    }
                    for tool in ("echo", "denied", "unlisted")
                ]
                (control / "tools").write_text(json.dumps(tools))
                wrapper = Path(__file__).parent / "fixtures" / "mcp-server.py"
                servers[name] = {
                    "description": f"LOCAL_DESCRIPTION_{name}: load for test tasks",
                    "type": "stdio",
                    "command": sys.executable,
                    "args": [str(wrapper), str(control), str(SERVER)],
                    "startupTimeoutMs": 10000,
                }
            servers["disabled"]["enabled"] = False
            servers["filtered"].update(
                enabledTools=["echo", "denied"], disabledTools=["denied"]
            )
            # The timeout leaves a loaded host time to start the server and
            # write its marker; the held handshake still outlasts it.
            servers["broken"]["startupTimeoutMs"] = 4000
            (self.markers / "broken" / "delay").write_text("30")
            self.settings = {"mcp": {"servers": servers, "retryMs": 1}}
            if self.lazy:
                self.settings["mcp"]["lazy"] = True
            app.write_extensions(self.settings)

        self.app = Albedo(self.provider, protocol="responses", prepare=prepare)
        self.enterContext(self.app)
        self.session = self.app.session()
        self.selection({"extensions": {"mcp": True}, "mcp": {"excluded": False}})

    def selection(self, value: dict[str, dict[str, bool]]) -> None:
        route = f"/sessions/{self.session}/configuration"
        with self.app.api(route) as response:
            json.load(response)
            etag = response.headers["ETag"]
        self.app.api(
            route, {"selection": value}, method="PATCH", headers={"If-Match": etag}
        ).close()

    def idle_timeout(self, milliseconds: int, **servers: int) -> None:
        self.settings["mcp"]["idleTimeoutMs"] = milliseconds
        for name, value in servers.items():
            self.settings["mcp"]["servers"][name]["idleTimeoutMs"] = value
        self.app.write_extensions(self.settings)
        self.reload()

    def reload(self) -> None:
        with self.app.api(
            f"/sessions/{self.session}/reload", {"target": "session"}
        ) as response:
            result = json.load(response)
        self.assertEqual(result["session"]["state"], "applied")

    def starts(self, name: str) -> list[Path]:
        return sorted((self.markers / name).glob("pid-*"))

    def stopped(self, markers: list[Path]) -> None:
        deadline = time.monotonic() + 10
        while any(alive(int(path.name[4:])) for path in markers):
            self.assertLess(time.monotonic(), deadline, "MCP process leaked")
            time.sleep(0.02)  # noqa: AL030 -- bounded polling for process exit

    def turn(self, code: str | None = None) -> dict[str, Any]:
        self.code = code
        before = len(self.provider.requests)
        self.app.prompt(
            self.session, "run the regression cell" if code else "hello"
        ).close()
        self.app.idle(self.session, timeout=60)
        requests = [item["request"] for item in self.provider.requests[before:]]
        self.assertTrue(requests)
        if code is not None:
            self.assertEqual(len(requests), 2)
            outputs = [
                item["output"]
                for item in requests[-1]["input"]
                if item.get("type") == "function_call_output"
            ]
            self.assertTrue(outputs)
            result = json.loads(outputs[-1].split("\n", 1)[0])
            self.assertEqual(result["status"], "ok", outputs[-1])
            self.assertIn("LAZY_CELL_OK", outputs[-1])
        if self.lazy:
            for request in requests:
                self.assertFalse(
                    any(
                        tool["name"].startswith("mcp_")
                        for tool in request.get("tools", [])
                    )
                )
                self.assertNotIn(REMOTE, system_prompt(request))
                self.assertNotIn(REMOTE, json.dumps(request.get("tools", [])))
        return requests[0]

    def test_boot_listing_and_repeated_activity_never_dial(self) -> None:
        self.assertFalse(list(self.markers.glob("*/pid-*")))
        self.reload()
        initial = self.turn()
        context = system_prompt(initial)
        for name in ("fake", "other", "filtered", "broken"):
            self.assertIn(f"LOCAL_DESCRIPTION_{name}", context)
        for name in ("disabled", "excluded"):
            self.assertNotIn(f"LOCAL_DESCRIPTION_{name}", context)
        self.assertFalse(list(self.markers.glob("*/pid-*")))
        self.turn("""
servers = await mcp.servers()
assert {'fake', 'other', 'filtered', 'broken'} <= {s.name for s in servers}
assert all(not s.loaded for s in servers)
assert all(s.description.startswith("LOCAL_DESCRIPTION_") for s in servers)
assert await mcp.tools() == []
""")
        self.assertFalse(list(self.markers.glob("*/pid-*")))

    def test_load_and_reload_are_explicit(self) -> None:
        self.turn("assert await mcp.load('fake')")
        self.assertEqual(len(self.starts("fake")), 1)
        self.assertFalse(self.starts("other"))
        old = self.starts("fake")
        self.turn("assert not hasattr(mcp, 'unload')")
        self.reload()
        self.stopped(old)
        self.turn("""
assert await mcp.tools() == []
assert all(not s.loaded for s in await mcp.servers())
""")
        self.turn("assert await mcp.tools('fake')")
        self.assertEqual(len(self.starts("fake")), 2)
        self.assertFalse(self.starts("other"))

    def test_describe_and_call_load_only_the_requested_server(self) -> None:
        self.turn("""
schema = await mcp.describe('fake/echo')
assert schema.parameters['type'] == 'object'
assert 'REMOTE_SCHEMA_SENTINEL' in schema.description
result = await mcp.call('other/echo', message='direct call')
assert 'direct call' in result.content[0].text
assert {s.name for s in await mcp.servers() if s.loaded} == {'fake', 'other'}
""")
        self.assertEqual(len(self.starts("fake")), 1)
        self.assertEqual(len(self.starts("other")), 1)
        self.assertFalse(self.starts("filtered"))

    def test_filters_and_disabled_or_excluded_servers_cannot_be_bypassed(self) -> None:
        self.turn("""
ops = await mcp.load('filtered')
assert [op.tool for op in ops] == ['echo']
for name in ('disabled', 'excluded'):
    for action in (lambda: mcp.load(name), lambda: mcp.tools(name),
                   lambda: mcp.describe(name + '/echo'),
                   lambda: mcp.call(name + '/echo', message='must not start')):
        try:
            await action()
        except Exception:
            pass
        else:
            raise AssertionError('ineligible server was accepted: ' + name)
for tool in ('denied', 'unlisted'):
    try:
        await mcp.call('filtered/' + tool, message='must be rejected')
    except Exception:
        pass
    else:
        raise AssertionError('filter bypass: ' + tool)
assert 'echo' in [op.tool for op in await mcp.tools()]
""")
        self.assertFalse(self.starts("disabled"))
        self.assertFalse(self.starts("excluded"))
        self.assertEqual(len(self.starts("filtered")), 1)

    def test_failed_load_can_retry_and_idle_timeout_is_honored(self) -> None:
        self.turn("""
try:
    await mcp.load('broken')
except Exception as error:
    failure = str(error)
else:
    raise AssertionError('held handshake should time out')
assert "MCP server 'broken' is unavailable" in failure, failure
assert all(not s.loaded for s in await mcp.servers())
assert await mcp.tools() == []
""")
        failed = self.starts("broken")
        self.assertTrue(failed, "the timed-out load never started the server")
        self.stopped(failed)
        (self.markers / "broken" / "delay").unlink()
        self.turn("assert await mcp.load('broken')")
        self.assertEqual(len(self.starts("broken")), 2)
        self.idle_timeout(200, other=0)
        self.turn("""
import asyncio
await mcp.load('fake')
await mcp.load('other')
await asyncio.sleep(0.4)
state = {s.name: s for s in await mcp.servers()}
assert state['fake'].loaded and not state['fake'].connected
assert state['other'].loaded and state['other'].connected
""")
        self.stopped(self.starts("fake"))
        self.assertTrue(all(alive(int(p.name[4:])) for p in self.starts("other")))

    def test_eager_default_is_unchanged(self) -> None:
        self.turn()
        self.turn(
            "assert any('REMOTE_SCHEMA_SENTINEL' in item.description for item in "
            "await mcp.tools('fake'))"
        )
        self.assertTrue(self.starts("fake"))
        self.assertTrue(self.starts("other"))
        self.assertFalse(self.starts("disabled"))
        self.assertFalse(self.starts("excluded"))
