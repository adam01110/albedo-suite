from typing import cast

import albedo_trace
from albedo_api import Host, HostError, PythonApi, Record, scoped_host


class SkillResources(Record):
    """resources.resources and resources["resources"] both work."""

    resources: list[str]
    truncated: bool
    diagnostics: list[str]


class SkillPage(Record):
    """page.content and page["content"] both work."""

    path: str
    encoding: str
    content: str
    next_offset: int
    truncated: bool
    size: int

    def __str__(self) -> str:
        text = f"# Skill resource: {self.path} ({self.encoding})\n\n{self.content}"
        if self.truncated:
            text += (
                f"\n[continued at offset={self.next_offset}; total size={self.size}; "
                "read the same skill/resource with this offset]"
            )
        return text

    def __repr__(self) -> str:
        return str(self)


host: Host


class Skills:
    async def resources(self, name: str) -> SkillResources:
        """List resource names without reading or executing their contents."""
        return SkillResources(
            cast("dict[str, object]", await host("skills.resources", {"name": name}))
        )

    async def read(
        self,
        name: str,
        resource: str = "SKILL.md",
        *,
        offset: int = 0,
        limit: int = 16_384,
    ) -> SkillPage:
        """Read one bounded page from a cataloged skill resource."""
        page = cast(
            "dict[str, object]",
            await host(
                "skills.read",
                {"name": name, "resource": resource, "offset": offset, "limit": limit},
            ),
        )
        # the daemon names the skill when this read loads it
        loaded = page.pop("skill", None)
        if loaded is not None:
            albedo_trace.skill(cast("dict[str, str]", loaded))
        return SkillPage(page)


class SkillsError(HostError):
    pass


def setup(api: PythonApi) -> dict[str, object]:
    global host
    host = scoped_host(api.host, SkillsError)
    return {"skills": Skills(), "SkillsError": SkillsError}
