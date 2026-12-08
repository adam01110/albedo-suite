"""Full, session-scoped extension instructions without startup prompt duplication."""

from albedo_api import Host, PythonApi, Text


class ApiDocs:
    def __init__(self, host: Host) -> None:
        self._host = host

    async def catalog(self) -> list[str]:
        """List active documentation topics without enabling any capability."""
        topics = await self._host("api_docs.catalog", {})
        if not isinstance(topics, list):
            raise TypeError("api_docs.catalog must return a list")
        return [str(topic) for topic in topics]

    async def read(self, topic: str) -> Text:
        """Return complete original instructions for an active extension."""
        text = await self._host("api_docs.read", {"topic": topic})
        if not isinstance(text, str):
            raise TypeError("api_docs.read must return text")
        return Text(text)


def setup(api: PythonApi) -> dict[str, object]:
    return {"api_docs": ApiDocs(api.host), "ApiDocsError": api.HostError}
