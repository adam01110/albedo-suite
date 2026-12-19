"""Temporary, explicit local stdio LSP support. Server output is untrusted data."""

import asyncio
import atexit
import contextlib
import fnmatch
import hashlib
import json
import os
import signal
import stat
from collections import OrderedDict
from collections.abc import Coroutine
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

MAX_BYTES = 8 * 1024 * 1024
MAX_RESULT = 1024 * 1024
REQUEST_SECONDS = 30
MAX_OPERATIONS = 4
IDLE_SECONDS = 60
_PROCESSES: set[int] = set()

# Untrusted server JSON, checked where each field is read.
type Message = dict[str, Any]  # noqa: AL021


# A validated server entry, read by key.
type Config = dict[str, Any]  # noqa: AL021


class LspError(RuntimeError):
    pass


def _kill(pid: int) -> None:
    with contextlib.suppress(ProcessLookupError):
        os.killpg(pid, signal.SIGKILL)


def _shutdown() -> None:
    for pid in tuple(_PROCESSES):
        _kill(pid)


atexit.register(_shutdown)


def _json(value: object, limit: int = MAX_RESULT) -> bytes:
    data = json.dumps(value, ensure_ascii=False, allow_nan=False).encode("utf-8")
    if len(data) > limit:
        raise LspError("LSP data exceeds byte limit")
    return data


def _string(value: object) -> bool:
    return isinstance(value, str) and 0 < len(value) <= 4096 and "\0" not in value


def _object(value: object, message: str) -> dict[str, Any]:  # noqa: AL021
    """`value` as a JSON object, or a ValueError naming what it should be."""
    match value:
        case dict():
            return value
        case _:
            raise ValueError(message)


def _validate_server(raw: object, ids: set[object]) -> Config:
    item = dict(_object(raw, "LSP server must be an object"))
    for key in ("id", "bin"):
        if not _string(item.get(key)):
            raise ValueError(f"invalid LSP {key}")
    if item["id"] in ids:
        raise ValueError("duplicate LSP server id")
    ids.add(item["id"])
    _validate_lists(item)
    _validate_scalars(item)
    for key in ("initializationOptions", "settings", "languageIdByExtension"):
        _json(_object(item.setdefault(key, {}), f"{key} must be an object"))
    if not all(
        _string(k) and k.startswith(".") and _string(v)
        for k, v in item["languageIdByExtension"].items()
    ):
        raise ValueError("invalid languageIdByExtension")
    return item


def _validate_lists(item: dict[str, Any]) -> None:  # noqa: AL021
    """The string lists of a server entry, defaulted in place."""
    for key, default in (("args", []), ("include", ["**/*"]), ("rootMarkers", [])):
        value = item.setdefault(key, default)
        if (
            not isinstance(value, list)
            or len(value) > 128
            or not all(_string(v) for v in value)
        ):
            raise ValueError(f"invalid LSP {key}")
    if any(Path(v).is_absolute() or ".." in Path(v).parts for v in item["rootMarkers"]):
        raise ValueError("rootMarkers must be relative without traversal")


def _validate_scalars(item: dict[str, Any]) -> None:  # noqa: AL021
    """The flags, cwd and timeouts of a server entry, defaulted in place."""
    if type(item.setdefault("enabled", True)) is not bool:
        raise ValueError("enabled must be boolean")
    if not _string(item.setdefault("cwd", "{root}")):
        raise ValueError("invalid cwd")
    for key, default, maximum in (
        ("startupTimeoutMs", 45000, 120000),
        ("requestTimeoutMs", 30000, 120000),
        ("diagnosticsWaitMs", 2000, 30000),
    ):
        value = item.setdefault(key, default)
        if type(value) is not int or not 1 <= value <= maximum:
            raise ValueError(f"invalid {key}")


def validate(config: object) -> list[Config]:
    if (
        not isinstance(config, dict)
        or type(config.get("version", 1)) is not int
        or config.get("version", 1) != 1
    ):
        raise ValueError("LSP configuration must be a version 1 object")
    servers = config.get("servers", [])
    if not isinstance(servers, list) or len(servers) > 64:
        raise ValueError("LSP servers must be a list of at most 64 entries")
    # Detach mutable host data and reject non-JSON values before storing it.
    try:
        servers = json.loads(_json(servers))
    except (TypeError, ValueError, LspError) as error:
        raise ValueError("invalid or oversized LSP configuration") from error
    ids: set[object] = set()
    result = [_validate_server(raw, ids) for raw in servers]
    _json(result)
    return result


def _includes(config: Config, relative: str) -> bool:
    """Whether a server's include globs name a workspace-relative path."""
    return any(
        fnmatch.fnmatchcase(relative, pattern)
        or (pattern.startswith("**/") and fnmatch.fnmatchcase(relative, pattern[3:]))
        for pattern in config["include"]
    )


async def _finish_cleanup[T](operation: Coroutine[object, object, T]) -> T:
    task = asyncio.create_task(operation)
    try:
        return await asyncio.shield(task)
    except asyncio.CancelledError:
        # Keep teardown alive and retain its ownership until it finishes.
        while not task.done():
            try:
                await asyncio.shield(task)
            except asyncio.CancelledError:
                continue
        if not task.cancelled():
            task.exception()
        raise


def _header_length(line: bytes, length: int | None) -> int | None:
    """Fold one LSP header line into the Content-Length seen so far."""
    key, sep, value = line.partition(b":")
    if not sep:
        raise LspError("malformed LSP header")
    if key.lower() != b"content-length":
        return length
    if length is not None:
        raise LspError("duplicate Content-Length")
    return int(value.strip())


def _position(text: str, line: object, character: object) -> dict[str, int]:
    """Validate a zero-based UTF-16 position against `text`."""
    lines = text.split("\n")
    if (
        type(line) is not int
        or type(character) is not int
        or not 0 <= line < len(lines)
        or character < 0
    ):
        raise ValueError("invalid zero-based UTF-16 position")
    units = 0
    for ch in lines[line].rstrip("\r"):
        units += 2 if ord(ch) > 0xFFFF else 1
        if units >= character:
            break
    if character not in {0, units}:
        raise ValueError("UTF-16 position outside line or splitting surrogate pair")
    return {"line": line, "character": character}


class _Client:
    def __init__(self, config: Config, root: Path, cwd: Path) -> None:
        self.config, self.root, self.cwd = config, root, cwd
        self.lock = asyncio.Lock()
        self.proc: asyncio.subprocess.Process | None = None
        self.reader: asyncio.Task[None] | None = None
        self.stderr_task: asyncio.Task[None] | None = None
        self.pending: dict[int, asyncio.Future[object]] = {}
        self.next_id = 0
        self.doc_version = 0
        self.docs: OrderedDict[str, tuple[int, bytes]] = OrderedDict()
        self.diagnostics: dict[str, tuple[int, list[object]]] = {}
        self.changed = asyncio.Event()
        self.failure: str | None = None
        self.capabilities: dict[str, object] = {}
        self.stderr = bytearray()

    async def send(self, value: Message) -> None:
        if self.failure:
            raise LspError(self.failure)
        data = _json({"jsonrpc": "2.0", **value}, MAX_BYTES)
        if self.proc is None or self.proc.stdin is None:
            raise LspError("LSP stdin is not available")
        stdin = self.proc.stdin
        stdin.write(f"Content-Length: {len(data)}\r\n\r\n".encode() + data)
        async with asyncio.timeout(REQUEST_SECONDS):
            await stdin.drain()

    async def request(
        self, method: str, params: object, seconds: float = REQUEST_SECONDS
    ) -> object:
        self.next_id += 1
        ident = self.next_id
        future = asyncio.get_running_loop().create_future()
        self.pending[ident] = future
        try:
            async with asyncio.timeout(seconds):
                await self.send({"id": ident, "method": method, "params": params})
                return await future
        except TimeoutError as error:
            raise LspError(f"LSP request timed out: {method}") from error
        finally:
            self.pending.pop(ident, None)

    async def start(self) -> None:
        self.proc = await asyncio.create_subprocess_exec(
            self.config["bin"],
            *self.config["args"],
            cwd=self.cwd,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            start_new_session=True,
            limit=16384,
        )
        _PROCESSES.add(self.proc.pid)
        self.reader = asyncio.create_task(self.read())
        self.stderr_task = asyncio.create_task(self.drain_stderr())
        response = await self.request(
            "initialize",
            {
                "processId": os.getpid(),
                "rootUri": self.root.as_uri(),
                "workspaceFolders": [
                    {"uri": self.root.as_uri(), "name": self.root.name}
                ],
                "capabilities": {
                    "general": {"positionEncodings": ["utf-16"]},
                    "workspace": {"configuration": True, "workspaceFolders": True},
                    "textDocument": {"publishDiagnostics": {"versionSupport": True}},
                },
                "initializationOptions": self.config["initializationOptions"],
            },
            self.config["startupTimeoutMs"] / 1000,
        )
        if not isinstance(response, dict) or not isinstance(
            response.get("capabilities"), dict
        ):
            raise LspError("invalid initialize result")
        self.capabilities = response["capabilities"]
        if self.capabilities.get("positionEncoding", "utf-16") != "utf-16":
            raise LspError("server selected unsupported position encoding")
        await self.send({"method": "initialized", "params": {}})
        await self.send(
            {
                "method": "workspace/didChangeConfiguration",
                "params": {"settings": self.config["settings"]},
            }
        )

    async def drain_stderr(self) -> None:
        assert self.proc is not None and self.proc.stderr is not None
        while data := await self.proc.stderr.read(4096):
            self.stderr.extend(data)
            del self.stderr[:-16384]

    async def frame(self) -> Message:
        """One framed JSON-RPC message from the server."""
        assert self.proc is not None and self.proc.stdout is not None
        length = await self.content_length()
        if length is None or not 0 < length <= MAX_BYTES:
            raise LspError("invalid LSP frame size")
        message = json.loads(await self.proc.stdout.readexactly(length))
        if not isinstance(message, dict) or message.get("jsonrpc") != "2.0":
            raise LspError("invalid LSP message")
        return message

    async def content_length(self) -> int | None:
        """Read one header block and return its Content-Length, if any."""
        assert self.proc is not None and self.proc.stdout is not None
        length = None
        total = 0
        while True:
            line = await self.proc.stdout.readline()
            total += len(line)
            if not line:
                raise LspError("LSP stdout closed (EOF)")
            if total > 16384:
                raise LspError("LSP header exceeds 16 KiB")
            if line == b"\r\n":
                return length
            length = _header_length(line, length)

    def publish(self, params: Message) -> None:
        """Keep a diagnostics publication for the open document version it names."""
        uri = params.get("uri")
        doc = self.docs.get(uri) if isinstance(uri, str) else None
        version = params.get("version")
        if not doc or (
            version is not None and (type(version) is not int or version != doc[0])
        ):
            return
        diagnostics = params.get("diagnostics")
        if not isinstance(diagnostics, list):
            raise LspError("invalid diagnostics")
        _json(diagnostics)
        # Bound aggregate retained diagnostics across open documents.
        projected = sum(
            len(_json(item[1])) for key, item in self.diagnostics.items() if key != uri
        ) + len(_json(diagnostics))
        if projected > 4 * MAX_RESULT:
            raise LspError("retained diagnostics exceed 4 MiB")
        self.diagnostics[str(uri)] = (doc[0], diagnostics)
        self.changed.set()

    def respond(self, message: Message) -> None:
        """Settle the pending request a response answers."""
        ident = message.get("id")
        future = self.pending.get(ident) if type(ident) is int else None
        if future is None or future.done():
            return
        if "error" in message:
            future.set_exception(
                LspError("LSP server error: " + _json(message["error"]).decode()[:2000])
            )
        elif "result" in message:
            _json(message["result"])
            future.set_result(message["result"])
        else:
            raise LspError("response missing result/error")

    async def dispatch(self, message: Message) -> None:
        if "method" not in message:
            self.respond(message)
        elif "id" in message:
            await self.server_request(message)
        elif message["method"] == "textDocument/publishDiagnostics":
            self.publish(message.get("params", {}))

    async def read(self) -> None:
        assert self.proc is not None
        try:
            while True:
                await self.dispatch(await self.frame())
        except asyncio.CancelledError:
            raise
        # Every transport failure is terminal.
        except Exception as error:  # noqa: BLE001 -- every transport failure is terminal.
            if self.failure is None:
                self.failure = f"LSP transport failed: {error}"
            for future in self.pending.values():
                if not future.done():
                    future.set_exception(LspError(self.failure))
            self.changed.set()
            _kill(self.proc.pid)

    async def server_request(self, message: Message) -> None:
        method = message["method"]
        params = message.get("params", {})
        reply: Message = {"id": message["id"]}
        fixed: Message = {
            "workspace/workspaceFolders": [
                {"uri": self.root.as_uri(), "name": self.root.name}
            ],
            "workspace/applyEdit": {
                "applied": False,
                "failureReason": "read-only LSP client",
            },
            "window/workDoneProgress/create": None,
        }
        if method == "workspace/configuration":
            reply["result"] = self.configuration(params)
        elif method in fixed:
            reply["result"] = fixed[method]
        else:
            reply["error"] = {"code": -32601, "message": "unsupported client method"}
        await self.send(reply)

    def configuration(self, params: Message) -> list[object]:
        """Answer workspace/configuration from the configured settings."""
        items = params.get("items", [])
        if not isinstance(items, list) or len(items) > 128:
            raise LspError("invalid configuration request")
        result = []
        for item in items:
            value = self.config["settings"]
            for part in (
                item.get("section", "").split(".") if item.get("section") else []
            ):
                value = value.get(part) if isinstance(value, dict) else None
            result.append(value)
        return result

    async def sync(self, path: Path, text: str) -> int:
        uri = path.as_uri()
        previous = self.docs.get(uri)
        digest = hashlib.sha256(text.encode("utf-8")).digest()
        if previous and previous[1] == digest:
            self.docs.move_to_end(uri)
            return previous[0]
        self.doc_version += 1
        version = self.doc_version
        if not previous and len(self.docs) >= 32:
            old, _ = self.docs.popitem(last=False)
            self.diagnostics.pop(old, None)
            await self.send(
                {
                    "method": "textDocument/didClose",
                    "params": {"textDocument": {"uri": old}},
                }
            )
        self.docs[uri] = (version, digest)
        self.diagnostics.pop(uri, None)
        if previous:
            sync = self.capabilities.get("textDocumentSync", 0)
            change = sync.get("change", 0) if isinstance(sync, dict) else sync
            if change not in (1, 2):
                raise LspError("server does not support document changes")
            params = {
                "textDocument": {"uri": uri, "version": version},
                "contentChanges": [{"text": text}],
            }
            method = "textDocument/didChange"
        else:
            params = {
                "textDocument": {
                    "uri": uri,
                    "version": version,
                    "languageId": self.config["languageIdByExtension"].get(
                        path.suffix, path.suffix.lstrip(".")
                    ),
                    "text": text,
                }
            }
            method = "textDocument/didOpen"
        await self.send({"method": method, "params": params})
        return version

    async def stop(self) -> None:
        await _finish_cleanup(self._stop())

    async def _stop(self) -> None:
        if not self.proc:
            return
        for future in self.pending.values():
            if not future.done():
                future.set_exception(LspError(self.failure or "LSP closed"))
        _kill(self.proc.pid)
        try:
            await asyncio.wait_for(self.proc.wait(), 3)
        finally:
            for task in (self.reader, self.stderr_task):
                if task:
                    task.cancel()
            await asyncio.gather(
                *(t for t in (self.reader, self.stderr_task) if t),
                return_exceptions=True,
            )
            _PROCESSES.discard(self.proc.pid)
            self.docs.clear()
            self.diagnostics.clear()


type Paths = str | os.PathLike[str]


@dataclass
class _Batch:
    """What one finish() checked."""

    feedback: str = ""
    checked: list[str] = field(default_factory=list)
    unmatched: list[str] = field(default_factory=list)
    versions: dict[Path, int] = field(default_factory=dict)


type Report = dict[str, object]


class Lsp:
    """One session. Explicit operations start servers; close permits a fresh start.

    Positions are zero-based UTF-16 code units, not Python string indices.
    No remote operations, automatic diagnostics, or edits are provided.
    """

    def __init__(self, config: object, cwd: str | None = None) -> None:
        self.config = validate(config)
        self.cwd = (Path(cwd) if cwd else Path.cwd()).resolve()
        self.clients: dict[str, _Client] = {}
        self.guard = asyncio.Lock()
        self.active_operations = 0
        self.pending: dict[Path, int] = {}
        self.edit_version = 0
        self.overflow = False
        self.finish_lock = asyncio.Lock()
        self.idle_timer: asyncio.TimerHandle | None = None
        self.idle_tasks: set[asyncio.Task[None]] = set()

    def cancel_idle(self) -> None:
        if self.idle_timer is not None:
            self.idle_timer.cancel()
            self.idle_timer = None

    def arm_idle(self) -> None:
        self.cancel_idle()
        if not self.active_operations and any(
            not client.failure for client in self.clients.values()
        ):
            self.idle_timer = asyncio.get_running_loop().call_later(
                IDLE_SECONDS, self.expire_idle
            )

    def expire_idle(self) -> None:
        self.idle_timer = None
        task = asyncio.create_task(self._close(None, idle=True))
        self.idle_tasks.add(task)
        task.add_done_callback(self.idle_done)

    def idle_done(self, task: asyncio.Task[None]) -> None:
        self.idle_tasks.discard(task)
        if not task.cancelled() and task.exception() is not None:
            asyncio.get_running_loop().call_exception_handler(
                {"message": "LSP idle shutdown failed", "exception": task.exception()}
            )

    def record(self, path: Paths) -> None:
        """Queue an edit without reading text or starting servers."""
        # Lexically absolute, so a symlink inside the workspace still counts.
        path = Path(os.path.normpath(Path.cwd() / Path(path).expanduser()))
        if not path.is_relative_to(self.cwd):
            return
        resolved = path.resolve()
        # Keep workspace escapes visible to the batch validator.
        if resolved.is_relative_to(self.cwd):
            path = resolved
        if path not in self.pending and len(self.pending) >= 1024:
            self.overflow = True
            return
        self.edit_version += 1
        self.pending[path] = self.edit_version

    def _servers_for(self, path: Path) -> list[Config]:
        relative = path.relative_to(self.cwd).as_posix()
        return [c for c in self.config if c["enabled"] and _includes(c, relative)]

    async def _check(
        self, path: Path, edit: int, servers: list[Config], room: int
    ) -> str:
        """Diagnostics of every matching server for one pending snapshot, at
        most `room` characters of them."""
        before = self.snapshot(path, "diagnostics", None, None)[0]
        reports = ""
        for config in servers:
            report = await self.diagnostics(path, server=config["id"])
            if report["diagnostics"] and len(reports) < room:
                text = json.dumps(report, ensure_ascii=True)
                reports += text[: room - len(reports)] + "\n"
        if (
            self.pending.get(path) != edit
            or self.snapshot(path, "diagnostics", None, None)[0] != before
        ):
            raise LspError(f"LSP file changed during check: {path}")
        return reports

    async def _finish(self, paths: set[Path] | None, batch: _Batch) -> None:
        if self.overflow:
            raise LspError("LSP tracking exceeds 1024 files")
        for path, edit in list(self.pending.items()):
            if paths is not None and path not in paths:
                continue
            servers = self._servers_for(path)
            if servers:
                room = 16384 - len(batch.feedback)
                reports = await self._check(path, edit, servers, room)
                batch.feedback = (batch.feedback + reports)[:16384]
            (batch.checked if servers else batch.unmatched).append(str(path))
            batch.versions[path] = edit
            del self.pending[path]

    async def finish(
        self, paths: set[Path] | None = None, *, details: bool = False
    ) -> Report:
        """Report diagnostics once per edited snapshot, retaining failed checks."""
        result: Report = {"ok": True, "error": "", "feedback": ""}
        batch = _Batch()
        async with self.finish_lock:
            try:
                async with asyncio.timeout(45):
                    await self._finish(paths, batch)
            except (OSError, ValueError, LspError, TimeoutError) as error:
                result["ok"] = False
                result["error"] = (str(error) or "LSP check timed out")[:16384]
        feedback = batch.feedback
        if feedback:
            result["feedback"] = feedback + (
                " [truncated]" if len(feedback) == 16384 else ""
            )
        if details:
            result["checked"] = batch.checked
            result["unmatched"] = batch.unmatched
            result["_versions"] = batch.versions
        return result

    def servers(self) -> list[dict[str, object]]:
        def state(ident: object) -> str:
            client = self.clients.get(ident) if isinstance(ident, str) else None
            if client is None:
                return "unloaded"
            return "failed" if client.failure else "loaded"

        return [
            {"id": c["id"], "enabled": c["enabled"], "state": state(c["id"])}
            for c in self.config
        ]

    def select(self, path: Paths, server: str | None) -> tuple[Path, Config]:
        path = (self.cwd / path).resolve(strict=True)
        if not path.is_relative_to(self.cwd) or not path.is_file():
            raise LspError("LSP path must be a regular file inside the workspace")
        matches = [
            c for c in self._servers_for(path) if server is None or c["id"] == server
        ]
        if len(matches) != 1:
            raise LspError(
                "no matching LSP server"
                if not matches
                else "ambiguous LSP servers; specify server id"
            )
        return path, matches[0]

    async def client(self, config: Config, path: Path) -> _Client:
        async with self.guard:
            ident = config["id"]
            root = self.cwd
            for candidate in (path.parent, *path.parent.parents):
                if not candidate.is_relative_to(self.cwd):
                    break
                if any(
                    (candidate / marker).exists() for marker in config["rootMarkers"]
                ):
                    root = candidate
                    break
            if ident in self.clients and self.clients[ident].root != root:
                raise LspError(
                    "server is attached to a different project root; "
                    "close(server) first"
                )
            if ident not in self.clients:
                if len(self.clients) >= 8:
                    raise LspError("LSP live client limit (8); close a server first")
                cwd = Path(config["cwd"].replace("{root}", str(root)))
                if not cwd.is_absolute():
                    cwd = root / cwd
                cwd = cwd.resolve(strict=True)
                if not cwd.is_relative_to(self.cwd) or not cwd.is_dir():
                    raise LspError("server cwd escapes workspace")
                self.clients[ident] = _Client(config, root, cwd)
            return self.clients[ident]

    def snapshot(
        self, path: Path, method: str, line: object, character: object
    ) -> tuple[str, dict[str, int] | None]:
        text = self.read_text(path)
        positioned = method in ("hover", "definition", "references")
        if positioned and (type(line) is not int or type(character) is not int):
            raise ValueError("line and character must be UTF-16 integers")
        if line is None and character is None:
            return text, None
        return text, _position(text, line, character)

    def read_text(self, path: Path) -> str:
        """Read a regular workspace file without following a final symlink."""
        fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW)
        with os.fdopen(fd, "rb") as handle:
            opened = Path(f"/proc/self/fd/{handle.fileno()}").resolve(strict=True)
            if not opened.is_relative_to(self.cwd) or not stat.S_ISREG(
                os.fstat(handle.fileno()).st_mode
            ):
                raise LspError("opened LSP file escapes workspace or is not regular")
            data = handle.read(MAX_BYTES + 1)
        if len(data) > MAX_BYTES:
            raise LspError("LSP file exceeds 8 MiB")
        return data.decode("utf-8")

    async def operation(
        self,
        path: Paths,
        method: str,
        *,
        server: str | None = None,
        line: int | None = None,
        character: int | None = None,
        include_declaration: object = True,
    ) -> Report:
        if self.active_operations >= MAX_OPERATIONS:
            raise LspError("LSP operation limit (4); await pending calls first")
        self.cancel_idle()
        self.active_operations += 1
        try:
            return await self._operation(
                path,
                method,
                server=server,
                position=(line, character),
                include_declaration=include_declaration,
            )
        finally:
            self.active_operations -= 1
            self.arm_idle()

    async def _operation(
        self,
        path: Paths,
        method: str,
        *,
        server: str | None,
        position: tuple[int | None, int | None],
        include_declaration: object,
    ) -> Report:
        # Reject caller arguments before startup, which is terminal on failure.
        if method == "references" and type(include_declaration) is not bool:
            raise ValueError("include_declaration must be boolean")
        target, config = self.select(path, server)
        # Validate before startup without retaining file text in the wait queue.
        self.snapshot(target, method, *position)
        client = await self.client(config, target)
        async with client.lock:
            if client.failure:
                raise LspError(
                    f"LSP server {config['id']!r} for {target}: {client.failure}; "
                    f"close explicitly with await lsp.close({config['id']!r}) "
                    "before restarting"
                )
            try:
                return await self._served(
                    client,
                    config,
                    target,
                    method,
                    position=position,
                    include_declaration=include_declaration,
                )
            except BaseException as error:
                await self._fail(client, config, target, error)
                raise

    async def _served(
        self,
        client: _Client,
        config: Config,
        path: Path,
        method: str,
        *,
        position: tuple[int | None, int | None],
        include_declaration: object,
    ) -> Report:
        if client.proc is None:
            await client.start()
        capability = {
            "hover": "hoverProvider",
            "definition": "definitionProvider",
            "references": "referencesProvider",
            "documentSymbol": "documentSymbolProvider",
        }.get(method)
        if capability and client.capabilities.get(capability) in (None, False):
            raise LspError(f"server does not support {method}")
        text, place = self.snapshot(path, method, *position)
        version = await client.sync(path, text)
        if method == "diagnostics":
            result = await self._published(client, config, path, version)
        else:
            params: dict[str, object] = {"textDocument": {"uri": path.as_uri()}}
            if place is not None:
                params["position"] = place
            if method == "references":
                params["context"] = {"includeDeclaration": include_declaration}
            result = await client.request(
                "textDocument/" + method, params, config["requestTimeoutMs"] / 1000
            )
        return {
            "server": config["id"],
            "path": str(path),
            "version": version,
            "diagnostics" if method == "diagnostics" else "result": result,
        }

    @staticmethod
    async def _published(
        client: _Client, config: Config, path: Path, version: int
    ) -> list[object]:
        """The diagnostics the server publishes for this document version."""

        async def wait() -> list[object]:
            while True:
                if client.failure:
                    raise LspError(client.failure)
                found = client.diagnostics.get(path.as_uri())
                if found and found[0] == version:
                    return found[1]
                client.changed.clear()
                await client.changed.wait()

        try:
            return await asyncio.wait_for(wait(), config["diagnosticsWaitMs"] / 1000)
        except TimeoutError as error:
            raise LspError("no fresh diagnostics publication before timeout") from error

    @staticmethod
    async def _fail(
        client: _Client, config: Config, path: Path, error: BaseException
    ) -> None:
        """Failure is terminal: there is no implicit reconnect or replay."""
        if client.failure is None:
            client.failure = f"{type(error).__name__}: {error}"
        await client.stop()
        if isinstance(error, Exception):
            stderr = client.stderr.decode("utf-8", errors="replace")[-4096:]
            detail = f"\nServer stderr (untrusted): {stderr}" if stderr else ""
            raise LspError(
                f"LSP server {config['id']!r} for {path}: "
                f"{client.failure}{detail}; "
                f"close explicitly with await lsp.close({config['id']!r}) "
                "before restarting"
            ) from error

    async def diagnostics(self, path: Paths, server: str | None = None) -> Report:
        return await self.operation(path, "diagnostics", server=server)

    async def hover(
        self, path: Paths, line: int, character: int, server: str | None = None
    ) -> Report:
        return await self.operation(
            path, "hover", server=server, line=line, character=character
        )

    async def definition(
        self, path: Paths, line: int, character: int, server: str | None = None
    ) -> Report:
        return await self.operation(
            path, "definition", server=server, line=line, character=character
        )

    async def references(
        self,
        path: Paths,
        line: int,
        character: int,
        server: str | None = None,
        *,
        include_declaration: bool = True,
    ) -> Report:
        return await self.operation(
            path,
            "references",
            server=server,
            line=line,
            character=character,
            include_declaration=include_declaration,
        )

    async def symbols(self, path: Paths, server: str | None = None) -> Report:
        return await self.operation(path, "documentSymbol", server=server)

    async def close(self, server: str | None = None) -> None:
        self.cancel_idle()
        try:
            await _finish_cleanup(self._close(server))
            if self.idle_tasks:
                await asyncio.gather(*self.idle_tasks)
        finally:
            # A rejected close must not disarm shutdown for the clients it kept.
            self.arm_idle()

    @staticmethod
    async def _goodbye(client: _Client) -> None:
        """Bounded graceful shutdown for an idle healthy client."""
        if not client.proc or client.lock.locked() or client.failure:
            return
        async with client.lock:
            # A server that cannot shut down gracefully is killed next anyway.
            with contextlib.suppress(OSError, LspError, TimeoutError):
                async with asyncio.timeout(2):
                    await client.request("shutdown", None, seconds=1)
                    await client.send({"method": "exit"})

    async def _close(self, server: str | None, *, idle: bool = False) -> None:
        async with self.guard:
            if idle and (self.active_operations or self.idle_timer is not None):
                return
            if server is not None and not any(c["id"] == server for c in self.config):
                raise LspError("unknown LSP server")
            for ident in list(self.clients):
                client = self.clients[ident]
                if (server is not None and ident != server) or (
                    idle and client.failure
                ):
                    continue
                await self._goodbye(client)
                # Abort in-flight work before waiting for its operation lock.
                client.failure = "LSP server explicitly closed"
                await client.stop()
                async with client.lock:
                    self.clients.pop(ident, None)
