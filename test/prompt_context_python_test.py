"""Presentation changes retain original records and complete documentation."""

import asyncio
import importlib
import unittest
from types import SimpleNamespace

from suite_paths import use_python_source

SOURCE = use_python_source()
import albedo_plugins  # noqa: E402  # imports from the tree put on sys.path above

albedo_plugins.__path__.insert(0, str(SOURCE / "albedo_plugins"))
setup = importlib.import_module("albedo_plugins.api_docs").setup
from albedo_plugins.skills import (  # noqa: E402  # imports from the tree put on sys.path above
    SkillPage,  # imports from the tree put on sys.path above
)


class ContextPresentationTests(unittest.TestCase):
    def test_documentation_read_returns_full_text_without_rewriting_it(self) -> None:
        original = 'full reference\n"quotes" and 秘密' * 10000
        calls = []

        async def host(method: str, args: dict[str, str]) -> str | list[str]:
            calls.append((method, args))
            return original if method.endswith("read") else ["fixture"]

        docs = setup(SimpleNamespace(host=host, HostError=RuntimeError))["api_docs"]
        self.assertEqual(asyncio.run(docs.catalog()), ["fixture"])
        self.assertEqual(asyncio.run(docs.read("fixture")), original)
        self.assertEqual(
            calls, [("api_docs.catalog", {}), ("api_docs.read", {"topic": "fixture"})]
        )

    def test_page_print_is_readable_without_changing_mapping_or_json(self) -> None:
        values = {
            "path": "/skills/a/SKILL.md",
            "encoding": "utf-8",
            "content": 'first\n"quoted" 秘密',
            "next_offset": 22,
            "truncated": False,
            "size": 22,
        }
        page = SkillPage(values)
        self.assertIn(values["content"], str(page))
        self.assertIn(values["path"], repr(page))
        self.assertNotIn("\\n", repr(page))
        self.assertNotIn("continued", str(page))
        page["truncated"] = True
        self.assertIn("continued at offset=22", str(page))


if __name__ == "__main__":
    unittest.main()
