"""Python surface tests; point PYTHONPATH at the integrated server's priv/python."""

import importlib
import unittest
from types import SimpleNamespace
from typing import Any

from albedo_api import HostError as ApiHostError
from albedo_api import Record

mcp_module: Any = importlib.import_module("albedo_plugins.mcp")
Mcp, setup = mcp_module.Mcp, mcp_module.setup


def plugin_api(host: Any) -> Any:
    """What the plugin's setup reads of the kernel's `PythonApi`."""

    def host_now(method: str, args: dict[str, Any]) -> Any:
        """The blocking route: these fakes answer without waiting."""
        try:
            host(method, args).send(None)
        except StopIteration as done:
            return done.value
        raise AssertionError("the fake host waited")

    return SimpleNamespace(
        host=host,
        host_now=host_now,
        bounded=None,
        namespace={},
        HostError=HostError,
        on_event=lambda _name, _handler: None,
        owns_resources=lambda _: None,
        on_shutdown=lambda _: None,
    )


class HostError(ApiHostError):
    def __init__(self, code: str) -> None:
        super().__init__(code, code)


def page(operations: list[dict[str, Any]], args: dict[str, Any]) -> dict[str, Any]:
    """One `<source>.list` page holding every operation, or one server's."""
    server = args.get("server")
    return {
        "operations": [
            item for item in operations if server is None or item["server"] == server
        ],
        "next": None,
    }


def named(operations: list[dict[str, Any]], name: str) -> dict[str, Any]:
    """The operation `name` means, as `<source>.describe` answers it."""
    for item in operations:
        if name in (item["name"], f"{item['server']}/{item['tool']}"):
            return item
    raise HostError("unknown")


def result(text: str) -> dict[str, Any]:
    """A `<source>.call` answer without an outputSchema."""
    return {"result": {"isError": False, "content": [{"type": "text", "text": text}]}}


class LazyMcpPythonTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.calls = []
        self.operation = {
            "name": "mcp_docs_echo_hash",
            "server": "docs",
            "kind": "tool",
            "tool": "echo",
            "description": "untrusted description",
            "parameters": {
                "type": "object",
                "properties": {"message": {"type": "string"}},
            },
        }
        self.loaded = False
        self.mcp = Mcp(self.host, HostError)

    async def host(
        self, method: str, args: dict[str, str | dict[str, str]]
    ) -> dict[str, bool | list[Any]] | list[dict[str, Any]]:
        self.calls.append((method, args))
        if method == "mcp.servers":
            return [{"name": "docs", "loaded": self.loaded}]
        if method == "mcp.list":
            return page([self.operation] if self.loaded else [], args)
        if method == "mcp.load":
            self.loaded = True
            return {"server": args["server"]}
        if method == "mcp.describe":
            # The lazy daemon loads the server a server/tool name names.
            self.loaded = self.loaded or str(args["name"]).startswith("docs/")
            return named([self.operation] if self.loaded else [], str(args["name"]))
        if method == "mcp.call":
            return result("echoed")
        if method.startswith("editor_mcp."):
            raise HostError("unavailable")
        raise AssertionError(method)

    async def test_setup_and_listing_never_load(self) -> None:
        api = plugin_api(self.host)
        bindings = await setup(api)
        self.assertFalse(hasattr(bindings["mcp"], "docs"))
        self.assertEqual(await self.mcp.tools(), [])
        servers = await self.mcp.servers()
        self.assertIsInstance(servers[0], Record)
        self.assertFalse(servers[0].loaded)
        self.assertEqual(
            [m for m, _ in self.calls],
            [
                "mcp.list",
                "editor_mcp.list",
                "mcp.list",
                "editor_mcp.list",
                "mcp.servers",
            ],
        )

    async def test_tools_load_only_the_named_server(self) -> None:
        tools = await self.mcp.tools("docs")
        self.assertIn(("mcp.load", {"server": "docs"}), self.calls)
        self.assertEqual(tools[0].tool, "echo")

    async def test_tools_of_a_server_an_eager_session_lacks_are_empty(self) -> None:
        # Upstream lists nothing for it; only an explicit load is refused.
        async def host(method: str, args: dict[str, Any]) -> object:
            if method == "mcp.load":
                raise HostError("not_found")
            return await self.host(method, args)

        mcp = Mcp(host, HostError)
        self.assertEqual(await mcp.tools("missing"), [])
        with self.assertRaises(HostError):
            await mcp.load("missing")

    async def test_tools_report_a_failed_lazy_load(self) -> None:
        async def host(method: str, args: dict[str, Any]) -> object:
            if method == "mcp.load":
                raise HostError("mcp")
            return await self.host(method, args)

        with self.assertRaises(HostError):
            await Mcp(host, HostError).tools("docs")

    async def test_load_returns_schemas(self) -> None:
        schemas = await self.mcp.load("docs")
        self.assertIn(("mcp.load", {"server": "docs"}), self.calls)
        self.assertEqual(schemas[0].parameters["type"], "object")

    async def test_describe_and_call_leave_loading_to_the_daemon(self) -> None:
        schema = await self.mcp.describe("docs/echo")
        self.assertEqual(schema.parameters["type"], "object")
        result = await self.mcp.call("docs/echo", {"message": "old"}, message="new")
        self.assertFalse(result.isError)
        self.assertNotIn("mcp.load", [m for m, _ in self.calls])

    async def test_known_operations_are_not_reloaded(self) -> None:
        await self.mcp.load("docs")
        self.calls.clear()
        await self.mcp.describe("docs/echo")
        await self.mcp.call("docs/echo", message="hi")
        self.assertNotIn("mcp.load", [m for m, _ in self.calls])

    async def test_no_unload_and_unknown_name(self) -> None:
        self.assertFalse(hasattr(self.mcp, "unload"))
        with self.assertRaises(LookupError):
            await self.mcp.describe("unknown_advertised_name")


def operation(server: str, tool: str, name: str) -> dict[str, object]:
    """One advertised operation, as `mcp.list` returns it."""
    return {
        "name": name,
        "server": server,
        "kind": "tool",
        "tool": tool,
        "description": "untrusted description",
        "parameters": {
            "type": "object",
            "properties": {"message": {"type": "string"}},
        },
    }


class Catalogue:
    """A fake host whose catalogue names every operation explicitly."""

    def __init__(self, operations: list[dict[str, object]]) -> None:
        self.operations = operations
        self.calls: list[tuple[str, dict[str, object]]] = []

    async def __call__(self, method: str, args: dict[str, object]) -> object:
        self.calls.append((method, args))
        if method == "mcp.list":
            return page(self.operations, args)
        if method == "mcp.load":
            return {"server": args["server"]}
        if method == "mcp.call":
            return result(str(named(self.operations, str(args["name"]))["name"]))
        if method.startswith("editor_mcp."):
            raise HostError("unavailable")
        raise AssertionError(method)


class McpSetupTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.catalogue = Catalogue([operation("docs", "echo", "mcp_docs_echo_hash")])
        self.api = plugin_api(self.catalogue)

    async def minted(self) -> Mcp:
        return (await setup(self.api))["mcp"]

    async def test_colliding_servers_never_share_a_handle(self) -> None:
        collisions = {
            "shared tool": [
                operation("my-server", "echo", "mcp_my_server_echo_aaa"),
                operation("my_server", "echo", "mcp_my_server_echo_bbb"),
            ],
            "disjoint tools": [
                operation("my-server", "echo", "mcp_my_server_echo_aaa"),
                operation("my_server", "search", "mcp_my_server_search_bbb"),
            ],
        }
        for name, collision in collisions.items():
            with self.subTest(name):
                self.catalogue.operations = [
                    *collision,
                    operation("docs", "echo", "mcp_docs_echo_hash"),
                ]
                mcp = await self.minted()
                # Upstream gives the identifier to the first server listed.
                self.assertEqual(mcp.my_server.name, "my-server")
                echoed = await mcp.my_server.echo()
                self.assertEqual(echoed.content[0].text, collision[0]["name"])
                self.assertFalse(hasattr(mcp.my_server, "search"))
                for item in collision:
                    result = await mcp.call(str(item["name"]))
                    self.assertEqual(result.content[0].text, item["name"])
                self.assertEqual(mcp.docs.name, "docs")


class EditorMcpTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.calls = []
        self.editor = operation("editor", "echo", "editor_echo")
        self.failure = "unknown"

        async def host(
            method: str, args: dict[str, dict[str, Any] | str]
        ) -> dict[str, bool | list[Any]] | list[dict[str, Any]]:
            self.calls.append((method, args))
            if method == "editor_mcp.list":
                return page([self.editor], args)
            if method == "mcp.list":
                return page([], args)
            if method in ("mcp.describe", "mcp.call"):
                raise HostError(self.failure)
            if method == "editor_mcp.describe":
                return named([self.editor], str(args["name"]))
            if method == "mcp.search":
                return []
            if method == "editor_mcp.search":
                return [{**self.editor, "score": 2}]
            if method == "editor_mcp.call":
                return result("editor")
            raise AssertionError(method)

        self.mcp = (await setup(plugin_api(host)))["mcp"]
        self.calls.clear()

    async def test_editor_discovery_and_minted_call_do_not_load_configured_servers(
        self,
    ) -> None:
        self.assertEqual((await self.mcp.tools("editor"))[0].tool, "echo")
        self.assertIn("parameters", await self.mcp.describe("editor/echo"))
        self.assertEqual((await self.mcp.editor.echo()).content[0].text, "editor")
        self.assertEqual((await self.mcp.call("editor/echo")).content[0].text, "editor")
        self.assertNotIn("mcp.load", [method for method, _ in self.calls])

    async def test_search_reads_live_catalog_without_loading(self) -> None:
        self.assertEqual((await self.mcp.search("echo"))[0].name, "editor/echo")
        self.assertNotIn("mcp.load", [method for method, _ in self.calls])

    async def test_real_call_failure_does_not_retry_on_editor_route(self) -> None:
        self.failure = "mcp"
        with self.assertRaises(mcp_module.McpError):
            await self.mcp.call("editor_echo")
        self.assertEqual([method for method, _ in self.calls], ["mcp.call"])


if __name__ == "__main__":
    unittest.main()
