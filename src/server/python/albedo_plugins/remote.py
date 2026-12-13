"""Remote kernels over SSH: every harness tool, on another machine.

connect() stages albedo's python bundle on the target, boots the same kernel
over one long-lived ssh connection, and answers its host-route calls against
this session's daemon, so session tools (work, skills, cells) keep running
where the daemon runs while machine tools (run, files) run on the target.
Both kernels load the same content-hashed bundle, so a tool's remote shape
matches its local one and results cross as real objects.

Every call is one reference: the reply inlines the value when it can cross and
keeps the object live over there otherwise, so methods can be called on the
remote object either way. If the kernel cannot boot, the connection degrades
to command mode -- only rem.run() -- and says so at connect.
"""

import asyncio
import base64
import contextlib
import json
import os
import secrets
import shlex
import struct
import time
from collections.abc import Callable, Generator, Iterator, Mapping
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from functools import partial
from pathlib import Path
from typing import Any, NotRequired, Protocol, TypedDict, override

import albedo_hook as hook
import albedo_notices
import albedo_rtk
import albedo_shell
import albedo_ssh
from albedo_api import (
    AttachMedia,
    Host,
    HostError,
    HostNow,
    OutputCapture,
    PythonApi,
    ReadyList,
    Send,
    Text,
    check_timeout,
    excerpt,
)
from albedo_capture import MAX_CLIP_BYTES
from albedo_file_values import refuse_listing
from albedo_output import JobOutput, plain, read_window
from albedo_plugins import run_shell
from albedo_plugins.run import (
    NOTICE_RETRY,
    RETAINED_LIMIT,
    JobFailed,
    PendingText,
    notice,
    notices,
)
from albedo_protocol import RemoteCall, RemoteMessage, parse_remote
from albedo_values import InvalidValue, decode

CONNECT_TIMEOUT = 60  # seconds before an unreachable target gives up
HANDSHAKE_TIMEOUT = 60  # seconds for the remote kernel to say ready
INVOKE_TIMEOUT = 3600  # anti-wedge bound; the cell deadline is the real limit
COMMAND_TIMEOUT = 120  # degraded-mode command default
WRITE_BYTES_PER_SECOND = 128 * 1024  # conservative floor for upload deadlines
MAX_FRAME = 8 * 1024 * 1024  # control-frame ceiling, as in the kernel
STDERR_TAIL = 65536  # bytes of ssh diagnostics kept for failures
VIEW_TIMEOUT = 3.0  # seconds a host has to list or page its jobs; the daemon waits 10
# one byte past the clip limit. an oversized file comes back over it.
READ = MAX_CLIP_BYTES + 1


@dataclass
class _State:
    settings_call: HostNow | None = None
    send_frame: Send | None = None
    attach_media: AttachMedia | None = None
    session_modules: list[str] = field(default_factory=list)
    current_cell: Callable[[], str | None] | None = None


_STATE = _State()

loop: asyncio.AbstractEventLoop
host_call: Host
HostErrorType: type[Exception]
capture_factory: Callable[[str], OutputCapture]


class LiveJob(TypedDict):
    """A job still running over ssh, as the supervisor lists it."""

    id: str
    command: str
    service: bool  # nothing waits on its end
    started: int  # wall-clock milliseconds
    cell: NotRequired[str | None]


MAX_LISTED_JOBS = 100  # as many rows as the supervisor lists for local jobs
COMMAND_SCALARS = 4096  # a command's preview, as local jobs report it

_fallback_live: dict[str, LiveJob] = {}  # degraded-mode jobs still running over ssh
_fallback_jobs: dict[str, FallbackJob] = {}
_fallback_done: dict[str, FallbackJob] = {}  # finished degraded-mode jobs, oldest first


def _live_job(
    id: str,
    command: str,
    *,
    service: bool,
    cell: str | None = None,
) -> LiveJob:
    return {
        "id": id,
        "command": command[:COMMAND_SCALARS],
        "service": service,
        "started": time.time_ns() // 1_000_000,
        **({"cell": cell} if cell is not None else {}),
    }


def _collect_live_jobs() -> list[LiveJob]:
    live = [*_fallback_live.values()]
    for c in connections:
        if not c.closed:
            live.extend(c.live_jobs())
    return live


def _report_live() -> None:
    """Tell the local supervisor which remote jobs are still live, so it lists
    them beside its own and knows which will wake the session: every one not
    started as a service.

    Releasing the kernel would kill every ssh client and with them the remote
    kernels, so the idle sweep keeps a kernel alive while remote work runs,
    and the cache warmer keeps an idle session warm while one it awaits does.
    """
    try:
        live = _collect_live_jobs()
        if _STATE.send_frame is not None:
            _STATE.send_frame(
                {
                    "type": "jobs",
                    "live": len(live),
                    "awaited": sum(not job["service"] for job in live),
                    "items": live[:MAX_LISTED_JOBS],
                }
            )
    except Exception:  # noqa: BLE001, S110
        pass  # no channel or shutdown; the supervisor keeps the last count


def idle_seconds() -> int:
    """Remote connection idle limit, clamped to one second through one week."""
    try:
        return max(
            1, min(604800, int(os.environ.get("ALBEDO_REMOTE_IDLE_SECONDS", "3600")))
        )
    except ValueError:
        return 3600


configured: dict[str, str | None] = {}
connections: list[RemoteConnection] = []


_UNSET = sentinel("_UNSET")  # a value result that has not settled yet


class RemoteError(RuntimeError):
    """A remote operation failed; the message names what happened."""


class RemoteBootError(RemoteError):
    """The remote kernel could not start; the connection degrades to commands."""


class RemoteLost(RemoteError):
    """The ssh channel is gone; every reference it held is invalid."""


class RemoteTimeout(RemoteError):
    """A remote call did not answer; an interrupt was sent."""


class RemoteCancelled(RemoteError):
    """The wait was cancelled; the remote effect may continue."""


class RemoteExecutionError(RemoteError):
    """A remote tool call raised; its traceback crossed the connection."""

    def __init__(self, ename: str, evalue: str, traceback: list[str]) -> None:
        lines = "\n".join(traceback[-4:])
        super().__init__(f"{ename}: {evalue}" + (f"\n{lines}" if lines else ""))
        self.ename = ename
        self.evalue = evalue
        self.traceback = tuple(traceback)


def parse_target(arg: str) -> dict[str, str | None]:
    """Split `user@host[:/path]` or `ssh://user@host[:port][/path]`. ssh takes
    the URI as its target, path left out; in the scp form a colon not followed
    by a path stays in the host."""
    if arg.startswith("ssh://"):
        authority, slash, path = arg.removeprefix("ssh://").partition("/")
        return {
            "host": f"ssh://{authority}",
            "remote_cwd": f"/{path}" if slash else None,
        }
    head, separator, tail = arg.partition(":")
    remote_cwd = tail if separator and tail.startswith("/") else None
    return {"host": arg if remote_cwd is None else head, "remote_cwd": remote_cwd}


def _settings() -> dict[str, str]:
    if _STATE.settings_call is None:
        return {}
    try:
        section = _STATE.settings_call("remote.settings", {})
    except HostError as error:
        raise RemoteError(str(error)) from error
    if not isinstance(section, dict):
        return {}
    return {
        k: v for k, v in section.items() if isinstance(k, str) and isinstance(v, str)
    }


def _resolve_host(
    host: str | None,
) -> tuple[str, dict[str, str] | None]:
    if host is not None:
        return host, None
    env_host = os.environ.get("ALBEDO_SSH") or None
    if env_host is not None:
        return env_host, None
    settings = _settings()
    settings_host = settings.get("host")
    if settings_host is None:
        raise RemoteError(
            "no remote target: pass host=, call remote.configure(), "
            'set $ALBEDO_SSH, or add a "remote" section to extensions.json'
        )
    return settings_host, settings


def _apply_settings_defaults(
    target: dict[str, str | None],
    settings: dict[str, str] | None,
    *,
    fill_cwd: bool,
    python: str | None,
) -> str | None:
    if not fill_cwd and python is not None:
        return python
    resolved_settings = _settings() if settings is None else settings
    if fill_cwd:
        target["remote_cwd"] = resolved_settings.get("remoteCwd")
    if python is None:
        return resolved_settings.get("python")
    return python


def resolve(
    host: str | None = None, remote_cwd: str | None = None, python: str | None = None
) -> dict[str, str | None]:
    """The target a connection runs against, or a misuse error naming every source."""
    settings: dict[str, str] | None = None
    use_configured_target = host is None and bool(configured)
    if use_configured_target:
        target = dict(configured)
    else:
        resolved_host, settings = _resolve_host(host)
        target = parse_target(resolved_host)
    if remote_cwd is not None:
        target["remote_cwd"] = remote_cwd
    use_settings_cwd = not use_configured_target and target["remote_cwd"] is None
    target["python"] = _apply_settings_defaults(
        target, settings, fill_cwd=use_settings_cwd, python=python
    )
    return target


def refusal(host: str, stderr: str) -> str:
    """Why ssh could not reach `host`; a sign-in only a person can give names
    the command that opens the master this connection would ride."""
    if albedo_ssh.failure(stderr)[0] != "needs_auth":
        return f"ssh target {host!r} is unreachable: {stderr.strip()[:300]}"
    return (
        f"ssh target {host!r} needs a person to sign in: {stderr.strip()[:300]}\n"
        f"ask the user to run `{shlex.join(albedo_ssh.sign_in(host))}` in a terminal,"
        " then connect again; the master it opens carries this connection"
    )


ssh_env = albedo_ssh.env
in_login_shell = albedo_ssh.in_login_shell
ssh_base = albedo_ssh.base


def _transfer_timeout(size: int) -> float:
    """Scale an upload deadline with payload size while keeping small runs bounded."""
    return min(
        float(INVOKE_TIMEOUT),
        COMMAND_TIMEOUT + max(0, size) / WRITE_BYTES_PER_SECOND,
    )


async def ssh_run(
    target: str,
    script: str,
    *,
    timeout: float | None = None,  # noqa: ASYNC109
    stdin: bytes | None = None,
) -> tuple[int | None, bytes, str]:
    """One command over the control connection; its exit code is data."""
    effective = (
        _transfer_timeout(len(stdin) if stdin is not None else 0)
        if timeout is None
        else timeout
    )
    check_timeout(effective)
    process = await asyncio.create_subprocess_exec(
        *ssh_base(target),
        target,
        script,
        stdin=asyncio.subprocess.PIPE
        if stdin is not None
        else asyncio.subprocess.DEVNULL,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        env=ssh_env(target),
    )
    try:
        stdout, stderr = await asyncio.wait_for(process.communicate(stdin), effective)
    except TimeoutError:
        with contextlib.suppress(ProcessLookupError):
            process.kill()
        with contextlib.suppress(OSError):
            await process.wait()
        raise RemoteTimeout(
            f"ssh command did not finish in {effective:g}s: {script}"
        ) from None
    return process.returncode, stdout, stderr.decode(errors="replace")


def _revive[T](value: T) -> T:
    """Pickle hook target: a reference with a crossed value saves as its value."""
    return value


class RemoteRef:
    """One remote reference: pending, live, or settled into its value.

    A call returns this immediately -- the invoke is already in flight, no
    round trip blocks the call -- and the reference settles on first await.
    Methods called before the reply lands target the pending call, so
    `rem.run(program, ...)` behaves like local run: the handle exists now, `await`
    waits for the object, and mirrored job state answers tail() and poll()
    locally, with no round trip. A result whose value crossed reads and
    iterates like that value; its local methods run locally, and attributes
    that only exist remotely are remote calls.
    """

    def __init__(
        self,
        connection: RemoteConnection,
        *,
        handle: str | None = None,
        value: object = None,
        task: asyncio.Future[object] | None = None,
        call_id: str | None = None,
        label: str = "",
    ) -> None:
        self._connection = connection
        self._handle = handle
        self._value = value
        self._task = task
        self._call_id = call_id
        self._label = label
        self._settled: object = _UNSET
        self._withdrawn: bool = False
        self._awaited = False  # an await here returned, so its result reached this cell
        self._waiters = 0  # awaits here still waiting on it
        self._cell = (
            _STATE.current_cell() if _STATE.current_cell else None
        )  # the cell that made it

    # --- mirrored job state: sync, like the local handle ---

    def tail(self, n: int = 4000, *, lines: int | None = None) -> Text:
        """The recent output of the remote job this reference holds: the last
        n characters, or its last `lines` lines."""
        state = self._mirror(read=False)
        text = str(state.get("tail", "")) if state else ""
        raw_size = state.get("tail_bytes") if state else None
        size = raw_size if isinstance(raw_size, int) else len(text.encode())
        raw_seen = state.get("seen") if state else None
        seen = raw_seen if isinstance(raw_seen, int) else 0
        result = excerpt(
            text,
            n,
            lines,
            end=True,
            clipped=bool(state and seen > size),
        )
        self._mirror()
        return result

    def poll(self) -> int | None:
        """The remote job's exit status so far, from the mirrored stream. A job
        whose connection died says so instead of running forever."""
        state = self._mirror()
        if state is None or state.get("exit_code") is None:
            lost = self._connection.lost
            if lost:
                raise RemoteLost(lost)
        code = state.get("exit_code") if state else None
        return code if isinstance(code, int) else None

    @property
    def exit_code(self) -> int | None:
        """The remote job's exit status; the mirror keeps it current."""
        return self.poll()

    @property
    def returncode(self) -> int | None:
        """`exit_code` under subprocess's name; both spellings answer."""
        return self.poll()

    @property
    def timed_out(self) -> bool:
        """Whether the remote job lost its deadline."""
        state = self._mirror()
        return bool(state.get("timed_out")) if state else False

    @property
    def duration(self) -> float | None:
        """The seconds the remote job ran, known once it ended."""
        state = self._mirror()
        dur = state.get("duration") if state else None
        return float(dur) if isinstance(dur, (int, float)) else None

    @property
    def id(self) -> str | None:
        """The remote job's id, for output.read on the remote side."""
        state = self._mirror()
        job_id = state.get("job") if state else None
        return job_id if isinstance(job_id, str) else None

    def _mirror(self, *, read: bool = True) -> dict[str, object] | None:
        if (failure := self._failure()) is not None:
            raise failure
        if self._handle is None:
            return None
        state = self._connection.mirror_for(self._handle)
        # A finished job read through its mirror is consumed on the remote side
        # too, or its kernel would keep retrying a wake this read satisfies.
        if (
            read
            and state is not None
            and state.get("exit_code") is not None
            and not self._withdrawn
        ):
            self._withdrawn = True
            # the loop is closing; the notice dies with the kernel
            with contextlib.suppress(RuntimeError):
                _ = loop.create_task(self._connection.mark_read(self._handle))
        return state

    def _failure(self) -> BaseException | None:
        """The error of a call that failed before anything awaited it. A ref
        nobody awaits (a long build left to wake the session) has no other way
        to say it never started."""
        task = self._task
        if task is None or not task.done() or task.cancelled():
            return None
        return task.exception()

    @property
    def is_claimed(self) -> bool:
        """Its result reached this side, or an await here is about to take it,
        so the job's wake is not owed."""
        return self._awaited or self._waiters > 0 or self._withdrawn

    @property
    def owner_cell(self) -> str | None:
        """The local cell that created this reference, if known."""
        return self._cell

    def bind_handle(self, handle: str) -> None:
        """Attach the remote handle once the invoke reply carries one."""
        self._handle = handle

    def bind_result(self, handle: str, value: object) -> None:
        """Adopt the final handle and inline value from an invoke reply."""
        self._handle = handle
        self._value = value

    def attach_task(self, task: asyncio.Future[object]) -> None:
        """Associate the in-flight invoke task or failed future with this ref."""
        self._task = task

    def wire_arg(self) -> object:
        """Encode this reference as an argument to another remote call."""
        if self._connection.closed:
            raise RemoteLost("cannot pass a reference from a closed connection")
        if self._handle is not None:
            return {"__ref__": self._handle}
        if self._task is not None:
            return {"pending": self._call_id}
        if self._settled is not _UNSET:
            return _encode_arg(self._settled)
        raise RemoteError("cannot pass an unusable remote reference")

    # --- the value surface: identical output to the local tool ---

    @override
    def __repr__(self) -> str:
        if (failure := self._failure()) is not None:
            return f"<failed remote {self._label or 'call'}: {failure}>"
        if self._value is not None:
            return repr(self._value)
        if self._handle is not None:
            return f"<remote reference {self._handle[:8]} on {self._connection.host}>"
        return f"<pending remote {self._label or 'call'}; await it>"

    __str__ = __repr__

    def _wanted(self) -> Any:  # noqa: ANN401
        if self._value is None and self._handle is None:
            raise TypeError(
                f"the remote {self._label or 'result'} is still pending; await it first"
            )
        if self._value is None:
            raise TypeError(
                "a live remote reference is not a value; await it or call its methods"
            )
        return self._value

    def __iter__(self) -> Iterator[object]:
        return iter(self._wanted())

    def __len__(self) -> int:
        return len(self._wanted())

    def __getitem__(self, key: object) -> Any:  # noqa: ANN401
        return self._wanted()[key]

    def __contains__(self, key: object) -> bool:
        return key in self._wanted()

    @override
    def __eq__(self, other: object) -> bool:
        return self._value == other if self._value is not None else self is other

    @override
    def __dir__(self) -> list[str]:
        return sorted(
            set(dir(type(self)))
            | (set(dir(self._value)) if self._value is not None else set())
        )

    @override
    def __reduce__(self) -> tuple[Callable[[object], object], tuple[object]]:
        if self._value is None:
            raise TypeError(
                "a live remote reference cannot be saved; await or release it first"
            )
        return _revive, (self._value,)

    # --- the remote surface ---

    def __getattr__(self, name: str) -> Any:  # noqa: ANN401
        if name.startswith("_"):
            raise AttributeError(name)
        if self._value is not None and hasattr(self._value, name):
            return getattr(self._value, name)
        if self._connection.closed:
            raise RemoteLost(
                f"the connection for reference {self._label or '?'} is closed"
            )
        if self._handle is not None:
            return _RemoteCall(self._connection, self._handle, name)
        return _RemoteCall(
            self._connection,
            None,
            name,
            pending=self._call_id,
            label=f"{self._label}.{name}" if self._label else name,
        )

    def __await__(self) -> Generator[object, None, object]:
        return self._wait().__await__()

    async def _wait(self) -> object:
        # Counted now, like a local job: the await crosses the connection only
        # after the reply to the call, and a quick job is done before that. An
        # await cut short interrupts the remote one too, so the remote job owes
        # its wake again and this reference no longer claims it.
        self._waiters += 1
        try:
            result = await self._settle()
            self._awaited = True
        finally:
            self._waiters -= 1
        return result

    async def _settle(self) -> object:
        """Resolve the in-flight call; awaiting a live object awaits the object."""
        if self._task is not None:
            task, self._task = self._task, None
            result = await task
            if result is not self:
                self._settled = result
                return result
        if self._settled is not _UNSET:
            return self._settled
        if self._handle is not None and self._value is None:
            await self._connection.invoke(handle=self._handle, wait=True)
        return self

    async def release(self) -> None:
        """Drop the live reference; the object itself is the remote plugin's to keep."""
        if self._task is not None:
            self._task.cancel()
            self._task = None
            return
        if self._handle is not None:
            self._connection.untrack_ref(self._handle)
            await self._connection.invoke_release(self._handle)
        self._value = None


class _RemoteCall:
    """A method of the remote namespace, of one live reference, or of a pending call."""

    def __init__(
        self,
        connection: RemoteConnection,
        handle: str | None,
        name: str,
        pending: str | None = None,
        label: str | None = None,
    ) -> None:
        self._connection = connection
        self._handle = handle
        self._name = name
        self._pending = pending
        self._label = label or name

    def __call__(self, *args: object, **kwargs: object) -> RemoteRef:
        """Start the call now; the reference it produces settles on first await."""
        return self._connection.start(
            self._name,
            args,
            kwargs,
            handle=self._handle,
            pending=self._pending,
            label=self._label,
        )

    def __await__(self) -> Generator[object, None, object]:
        """Awaiting an uncalled method runs it with no arguments, like a property."""
        return self().__await__()

    def __getattr__(self, name: str) -> _RemoteCall:
        if name.startswith("_"):
            raise AttributeError(name)
        return _RemoteCall(
            self._connection,
            self._handle,
            f"{self._name}.{name}",
            pending=self._pending,
        )

    @override
    def __repr__(self) -> str:
        where = (
            self._handle[:8]
            if self._handle
            else (self._pending[:8] if self._pending else "namespace")
        )
        return f"<remote call {self._name} on {where}>"


SHELL_ONLY_DEGRADED = (
    "rem.shell is only available in degraded SSH command mode; "
    "use rem.run(...).pipe(...) instead"
)


class _CommandRunner(Protocol):
    def __call__(
        self,
        program: object,
        *args: object,
        cwd: str | None = None,
        env: dict[str, object] | None = None,
        stdin: object = None,
        timeout: float = 300,
    ) -> FallbackJob: ...


class _ShellRunner(Protocol):
    def __call__(
        self,
        script: str,
        *,
        cwd: str | None = None,
        env: dict[str, object] | None = None,
        stdin: object = None,
        timeout: float = 300,
    ) -> FallbackJob: ...


class RemoteConnection:
    """One ssh channel owning one remote kernel, or degraded to plain commands."""

    def __init__(self, target: dict[str, str | None]) -> None:
        self.target = target
        self._process: asyncio.subprocess.Process | None = None
        self._stdin = None
        self._stdout = None
        self._write_lock = asyncio.Lock()
        self._pending: dict[str, asyncio.Future[dict[str, object]]] = {}
        self._placeholders: dict[str, RemoteRef] = {}
        # Invoke frames built this step and not yet written, by every call id
        # they carry; a call on one of those ids joins the frame's `then`.
        self._unsent: dict[str, dict[str, object]] = {}
        self._refs: dict[str, RemoteRef] = {}
        self._mirrors: dict[str, dict[str, object]] = {}
        self._handshake: asyncio.Future[dict[str, object]] | None = None
        self._live: dict[str, LiveJob] = {}
        # Job list and read requests in flight, apart from `_pending`: watching
        # the jobs never counts as using the connection.
        self._views: dict[str, asyncio.Future[dict[str, object]]] = {}
        # Every job this host started that its book may still hold, oldest first.
        self._started: dict[str, None] = {}
        self._stderr_tail = bytearray()
        self._reader: asyncio.Task[None] | None = None
        self._drain: asyncio.Task[None] | None = None
        self.closed = False
        # Why the channel is gone, once it is: a dead connection's references
        # say so rather than reporting a job that never ended.
        self.lost: str | None = None
        self.degraded: RemoteBootError | None = None
        self._idle_seconds = idle_seconds()
        # connect() stamps this when it starts the idle watch.
        self._used_at = 0.0
        self._calls = 0
        self._idle_watch: asyncio.Task[None] | None = None

    def _require_open(self) -> None:
        if self.closed:
            raise RemoteLost(
                self.lost or f"the connection to {self.host} is closed; connect again"
            )

    def touch(self) -> None:
        """Record activity so the idle timer starts fresh from now."""
        self._used_at = loop.time()

    def mirror_for(self, handle: str) -> dict[str, object] | None:
        """Return the mirrored job state for `handle`, if one has arrived."""
        return self._mirrors.get(handle)

    def untrack_ref(self, handle: str) -> None:
        """Remove a live reference handle from the local tracking map."""
        self._refs.pop(handle, None)

    def has_live_job(self, job_id: str) -> bool:
        """Return whether this connection currently tracks `job_id` as live."""
        return job_id in self._live

    def live_jobs(self) -> list[LiveJob]:
        """Return live remote jobs enriched with the local cell that started them."""
        job_cells = self._job_cells()
        items: list[LiveJob] = []
        for job in self._live.values():
            cell = job_cells.get(job["id"])
            items.append({**job, "cell": cell} if cell is not None else job)
        return items

    def running_cell_jobs(self, cell: str) -> list[tuple[str, str]]:
        """Return non-service remote jobs started by `cell` that are still running."""
        running: list[tuple[str, str]] = []
        for handle, reference in self._refs.items():
            mirror = self._mirrors.get(handle, {})
            job = self._live.get(str(mirror.get("job")))
            if reference.owner_cell == cell and job is not None and not job["service"]:
                running.append((job["id"], f"{job['command']} on {self.host}"))
        return running

    async def enter_degraded(self, error: RemoteBootError) -> None:
        """Drop a failed kernel process and switch to SSH command mode."""
        self.degraded = error
        if self._process is not None:
            if self._reader is not None:
                self._reader.cancel()
                with contextlib.suppress(asyncio.CancelledError):
                    await self._reader
            if self._drain is not None:
                self._drain.cancel()
            if self._process.returncode is None:
                self._process.terminate()
        self._process = None
        self._stdin = self._stdout = None
        self.closed = False

    def start_idle_watch(self) -> None:
        """Stamp the last-used clock and start the idle expiration task."""
        self._used_at = loop.time()
        self._idle_watch = loop.create_task(self._expire_idle())

    def _idle_delay(self, now: float) -> float:
        busy = (
            self._calls
            or self._pending
            or self._unsent
            or self._live
            or self._refs
            or any(
                getattr(job, "_connection", None) is self
                for job in _fallback_jobs.values()
            )
        )
        if busy:
            self._used_at = now
        return max(0.0, self._idle_seconds - (now - self._used_at))

    async def _expire_idle(self) -> None:
        while not self.closed:
            delay = self._idle_delay(loop.time())
            if delay > 0:
                await asyncio.sleep(delay)
                continue
            self.lost = (
                f"the connection to {self.host} was closed after "
                f"{self._idle_seconds / 60:g} minutes idle; "
                "connect again with remote.connect()"
            )
            await self.close()

    @override
    def __reduce__(
        self,
    ) -> tuple[
        Callable[[dict[str, str | None], str | None], RemoteConnection],
        tuple[dict[str, str | None], str | None],
    ]:
        if not self.closed:
            raise TypeError("a live remote connection cannot be saved; close it first")
        return _closed_connection, (self.target, self.lost)

    # --- boot ---

    async def boot(
        self,
        modules: list[str] | None = None,
        timeout: float = HANDSHAKE_TIMEOUT,  # noqa: ASYNC109
    ) -> None:
        """Stage, spawn, and wait for ready; a failure raises RemoteBootError."""
        # A persistent executor thread would keep the kernel from going idle.
        executor = ThreadPoolExecutor(max_workers=1)
        probe = partial(
            albedo_ssh.probe,
            self.host,
            candidate=self.target.get("python"),
            remote_cwd=self.target.get("remote_cwd"),
        )
        try:
            prepared = await asyncio.get_running_loop().run_in_executor(executor, probe)
        finally:
            executor.shutdown(wait=False, cancel_futures=True)
        python = prepared.get("executable")
        if prepared["state"] != "ready" or not isinstance(python, str):
            raise RemoteBootError(str(prepared["detail"]))
        script_path = f"{prepared['bundle']}/albedo_kernel.py"
        # The stamp reaches the remote kernel's plugins, so a finished remote
        # job's wake notice names the machine it ran on.
        encoded_modules = json.dumps(
            modules if modules is not None else default_modules()
        )
        inner = albedo_shell.sh(
            t"ALBEDO_REMOTE_TARGET={self.host} exec "
            t"{python} -E -u {script_path} {encoded_modules}"
        )
        remote_cwd = self.target.get("remote_cwd")
        if remote_cwd:
            inner = albedo_shell.sh(t"CDPATH= cd -- {remote_cwd} && {inner:raw}")
        script = in_login_shell(inner)
        self._handshake = loop.create_future()
        self._process = await asyncio.create_subprocess_exec(
            *ssh_base(self.host),
            self.host,
            script,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            env=ssh_env(self.host),
        )
        self._stdin, self._stdout = self._process.stdin, self._process.stdout
        self._drain = loop.create_task(self._drain_stderr())
        self._reader = loop.create_task(self._read_frames())
        try:
            frame = await asyncio.wait_for(asyncio.shield(self._handshake), timeout)
        except TimeoutError:
            raise RemoteBootError(f"kernel did not say ready in {timeout:g}s") from None
        if frame.get("type") != "ready":
            raise RemoteBootError(str(frame.get("message", "invalid kernel handshake")))
        self._handshake = None

    async def _drain_stderr(self) -> None:
        """Keep a bounded tail of ssh diagnostics; a banner must not wedge the pipe."""
        assert self._process is not None and self._process.stderr is not None
        while True:
            chunk = await self._process.stderr.read(4096)
            if not chunk:
                return
            self._stderr_tail.extend(chunk)
            del self._stderr_tail[:-STDERR_TAIL]

    # --- frames ---

    async def _read_frame_loop(self) -> None:
        while True:
            assert self._stdout is not None
            header = await self._stdout.readexactly(4)
            size = struct.unpack(">I", header)[0]
            if size > MAX_FRAME:
                raise RemoteLost("remote control frame exceeds the ceiling")
            frame = parse_remote(json.loads(await self._stdout.readexactly(size)))
            self._dispatch(frame)

    async def _read_frames(self) -> None:
        try:
            await self._read_frame_loop()
        except asyncio.CancelledError:
            raise
        except Exception:  # noqa: BLE001, S110
            pass  # Every reader failure invalidates its outstanding work below.
        finally:
            self._lost()

    def _resolve_view(self, view_id: str, payload: dict[str, object]) -> None:
        view = self._views.get(view_id)
        if view is not None and not view.done():
            view.set_result(payload)

    def _record_invoked_handle(self, call_id: str, handle: str, state: object) -> None:
        if isinstance(state, dict):
            self._mirrors[handle] = dict(state)
        placeholder = self._placeholders.get(call_id)
        if placeholder is not None:
            placeholder.bind_handle(handle)
            self._refs[handle] = placeholder
        if isinstance(state, dict) and "job" in state:
            _report_live()

    def _resolve_pending(self, call_id: str, payload: dict[str, object]) -> None:
        future = self._pending.get(call_id)
        if future is not None and not future.done():
            future.set_result(payload)

    def _resolve_handshake(self, payload: dict[str, object]) -> None:
        if self._handshake is not None and not self._handshake.done():
            self._handshake.set_result(payload)

    def _record_mirror(self, handle: str, payload: dict[str, object]) -> None:
        self._mirrors[handle] = payload
        if "job" in payload:
            _report_live()

    def _dispatch_job_start(self, job_id: str, command: str, *, service: bool) -> None:
        self._started[job_id] = None
        for id in list(self._started)[: -4 * MAX_LISTED_JOBS]:
            del self._started[id]
        self._live[job_id] = _live_job(job_id, command, service=service)
        _report_live()

    def _dispatch(self, frame: RemoteMessage) -> None:
        if frame["type"] == "job_list" or frame["type"] == "job_read":
            self._resolve_view(frame["id"], dict(frame))
            return
        self._used_at = loop.time()
        if (
            frame["type"] == "invoked"
            or frame["type"] == "introspected"
            or frame["type"] == "job_stop"
        ):
            if (
                frame["type"] == "invoked"
                and frame.get("ok") is True
                and "handle" in frame
            ):
                self._record_invoked_handle(
                    frame["id"], str(frame["handle"]), frame.get("state")
                )
            self._resolve_pending(frame["id"], dict(frame))
        elif frame["type"] in ("ready", "startup_error"):
            self._resolve_handshake(dict(frame))
        elif frame["type"] == "call":
            _ = loop.create_task(self._relay(frame))
        elif frame["type"] == "mirror":
            self._record_mirror(frame["handle"], dict(frame))
        elif frame["type"] == "job_start":
            self._dispatch_job_start(
                frame["id"],
                str(frame.get("command", "")),
                service=frame.get("service") is True,
            )
        elif frame["type"] == "job":
            self._live.pop(frame["id"], None)
            _report_live()
        # trace, done, cleanup describe remote cells; those are addressed
        # through references, not events on this side.

    async def _relay(self, frame: RemoteCall) -> None:
        """Answer one remote host-route call against this session's daemon."""
        self._calls += 1
        try:
            await self._relay_call(frame)
        finally:
            self._calls -= 1
            self._used_at = loop.time()

    async def _relay_call(self, frame: RemoteCall) -> None:
        try:
            if frame["method"] == "jobs.completed":
                value = await self._wake(frame["args"])
            else:
                value = await host_call(frame["method"], frame["args"])
            reply: dict[str, object] = {"ok": True, "value": value}
        except HostErrorType as error:
            reply = {
                "ok": False,
                "code": getattr(error, "code", "host"),
                "message": str(getattr(error, "message", error)),
            }
        except Exception as error:  # noqa: BLE001  # the daemon's answer must always be a reply
            reply = {
                "ok": False,
                "code": "host",
                "message": f"{type(error).__name__}: {error}",
            }
        await self._send({"type": "reply", "id": frame["id"], "value": reply})

    async def _wake(self, args: Mapping[str, object]) -> object:
        """Pass on a remote job's wake unless a reference here already awaited
        or read the job, which the remote kernel may not have heard yet."""
        raw_jobs = args.get("jobs")
        facts = [
            fact
            for fact in (raw_jobs if isinstance(raw_jobs, list) else [])
            if isinstance(fact, dict) and not self._claimed_here(fact.get("id"))
        ]
        if not facts:
            return None
        return await host_call("jobs.completed", {"key": args["key"], **notice(facts)})

    def _claimed_here(self, job: object) -> bool:
        return any(
            reference.is_claimed
            for handle, reference in self._refs.items()
            if self._mirrors.get(handle, {}).get("job") == job
        )

    async def _send(self, frame: Mapping[str, object]) -> None:
        self._require_open()
        self._used_at = loop.time()
        await self._write(frame)

    async def _write(self, frame: Mapping[str, object]) -> None:
        if self._stdin is None:
            raise RemoteLost(f"the connection to {self.host} is closed")
        data = json.dumps(frame).encode()
        if len(data) > MAX_FRAME:
            raise RemoteError(
                f"remote call payload is {len(data)} bytes, "
                f"over the {MAX_FRAME}-byte ceiling"
            )
        async with self._write_lock:
            self._stdin.write(struct.pack(">I", len(data)) + data)
            await self._stdin.drain()

    def _lost(self) -> None:
        """The channel died: every pending call and reference learns it once,
        and the jobs nobody here claimed wake the session instead of running
        forever in a supervisor that no longer has a connection."""
        if self._idle_watch is not None:
            self._idle_watch.cancel()
            self._idle_watch = None
        if self._handshake is not None and not self._handshake.done():
            self._handshake.set_exception(
                RemoteBootError(
                    "the ssh channel closed at startup: "
                    + bytes(self._stderr_tail).decode(errors="replace").strip()[:500]
                )
            )
        for future in [*self._pending.values(), *self._views.values()]:
            if not future.done():
                future.set_exception(
                    RemoteLost(f"the connection to {self.host} was lost")
                )
        self.closed = True
        self.lost = self.lost or f"the connection to {self.host} was lost"
        orphaned = [job for id, job in self._live.items() if not self._claimed_here(id)]
        if self._live:
            self._live.clear()
            _report_live()
        if orphaned:
            # the loop is closing; no turn is left to wake
            with contextlib.suppress(RuntimeError):
                loop.create_task(self._announce_lost(orphaned))

    async def _announce_lost(self, jobs: list[LiveJob]) -> None:
        """Wake the session for the jobs a dead connection took with it; their
        results are no longer readable, so this notice is all there is."""
        facts = [
            {
                "id": job["id"],
                "command": job["command"],
                "where": f" on {self.host}",
                "summary": "connection lost, exit status unknown",
                "exit_code": None,
                "timed_out": False,
                "duration": None,
                "host": self.host,
            }
            for job in jobs
        ]
        # Nothing withdraws it; one key keeps a retry from posting it twice.
        posted = albedo_notices.key()
        while True:
            try:
                await self._wake({"key": posted, "jobs": facts})
            except Exception as error:  # noqa: BLE001  # notice delivery boundary
                # The host route may not be up yet; anything else means the
                # daemon is gone, or the session is shutting down.
                if getattr(error, "code", "") not in ("not_found", "unknown"):
                    return
                await asyncio.sleep(NOTICE_RETRY)
            else:
                return

    # --- calls ---

    def start(
        self,
        name: str,
        args: tuple[object, ...],
        kwargs: dict[str, object],
        *,
        handle: str | None = None,
        pending: str | None = None,
        label: str = "",
    ) -> RemoteRef:
        """Fire one call and return its reference immediately; it settles on await.

        A call on a pending reference whose frame has not gone out yet rides
        in that frame's `then` list, and the remote side makes it right after
        the call it names, with nothing scheduled between them. So
        run(...).pipe(...) attaches the pipe before the job's output can
        outgrow the replay limit, as it does locally, however the two calls'
        bytes cross the channel.
        """
        self._require_open()
        call_id = secrets.token_hex(16)
        reference = RemoteRef(self, call_id=call_id, label=label or name)
        try:
            frame = self._frame(name, handle, pending, args, kwargs)
        except Exception as error:  # noqa: BLE001  # defer sync encode error to await
            failed: asyncio.Future[object] = loop.create_future()
            failed.set_exception(error)
            reference.attach_task(failed)
            return reference
        frame["id"] = call_id
        root = self._unsent.get(pending) if pending is not None else None
        self._expect(call_id, reference)
        if root is None:
            self._unsent[call_id] = frame
            outgoing: dict[str, object] | None = frame
        else:
            del frame["type"]
            then = root.setdefault("then", [])
            assert isinstance(then, list)
            then.append(frame)
            self._unsent[call_id] = root
            outgoing = None
        task = loop.create_task(
            self._exchange(
                call_id,
                outgoing,
                name=name,
                handle=None,
                timeout=INVOKE_TIMEOUT,
                placeholder=reference,
            )
        )
        reference.attach_task(task)
        if outgoing is not None:
            task.add_done_callback(lambda _: self._unsendable(frame))
        return reference

    def _unsendable(self, frame: dict[str, object]) -> None:
        """A frame whose call ended before writing it, cancelled before it
        started, fails the calls riding in it."""
        if not any(held is frame for held in self._unsent.values()):
            return
        for key in [key for key, held in self._unsent.items() if held is frame]:
            del self._unsent[key]
        then = frame.get("then")
        if isinstance(then, list):
            for entry in then:
                if isinstance(entry, dict) and isinstance(
                    entry_id := entry.get("id"), str
                ):
                    waiting = self._pending.get(entry_id)
                    if waiting is not None and not waiting.done():
                        waiting.set_exception(
                            RemoteLost("the call it follows was never sent")
                        )

    async def invoke(
        self,
        name: str = "",
        *,
        handle: str | None = None,
        pending: str | None = None,
        args: tuple[object, ...] = (),
        kwargs: dict[str, object] | None = None,
        wait: bool = False,
        timeout: float = INVOKE_TIMEOUT,  # noqa: ASYNC109
        call_id: str | None = None,
        placeholder: RemoteRef | None = None,
    ) -> object:
        """One remote call; the answer is a value, or a reference to the live object.

        A `pending` target names an earlier call whose result this one uses, so
        method calls raced ahead of their own reply still resolve in order. The
        `placeholder` is the reference the caller already holds; a handle reply
        adopts into it rather than minting a second object.
        """
        self._require_open()
        frame = self._frame(name, handle, pending, args, kwargs or {})
        call_id = call_id or secrets.token_hex(16)
        frame["id"] = call_id
        if wait:
            frame["await"] = True
        self._expect(call_id, placeholder)
        return await self._exchange(
            call_id,
            frame,
            name=name,
            handle=handle,
            timeout=timeout,
            placeholder=placeholder,
        )

    def _frame(
        self,
        name: str,
        handle: str | None,
        pending: str | None,
        args: tuple[object, ...],
        kwargs: dict[str, object],
    ) -> dict[str, object]:
        """An invoke frame without its id."""
        if self.degraded is not None:
            raise RemoteError(
                f"degraded to ssh command mode ({self.degraded}); "
                "only rem.run() is available"
            )
        frame: dict[str, object] = {
            "type": "invoke",
            "args": [_encode_arg(item) for item in args],
            "kwargs": {key: _encode_arg(item) for key, item in kwargs.items()},
        }
        if name:
            frame["name"] = name
        if handle is not None:
            frame["target"] = {"handle": handle}
        elif pending is not None:
            frame["target"] = {"pending": pending}
        return frame

    def _expect(self, call_id: str, placeholder: RemoteRef | None) -> None:
        self._pending[call_id] = loop.create_future()
        if placeholder is not None:
            self._placeholders[call_id] = placeholder

    def _fail_chained_calls(
        self, frame: dict[str, object], error: BaseException
    ) -> None:
        then = frame.get("then")
        if not isinstance(then, list):
            return
        for entry in then:
            if not isinstance(entry, dict):
                continue
            entry_id = entry.get("id")
            if not isinstance(entry_id, str):
                continue
            waiting = self._pending.get(entry_id)
            if waiting is not None and not waiting.done():
                waiting.set_exception(
                    RemoteLost(f"the call it follows was not sent: {error}")
                )

    async def _exchange(
        self,
        call_id: str,
        frame: dict[str, object] | None,
        *,
        name: str,
        handle: str | None,
        timeout: float,  # noqa: ASYNC109
        placeholder: RemoteRef | None,
    ) -> object:
        """Write `frame`, unless this call rides in another's, and await the
        reply to `call_id`. A frame that never goes out fails every call it
        carries, so none waits for a reply that cannot come."""
        future = self._pending[call_id]
        try:
            if frame is not None:
                for key in [key for key, held in self._unsent.items() if held is frame]:
                    del self._unsent[key]
                try:
                    await self._send(frame)
                except BaseException as error:
                    self._fail_chained_calls(frame, error)
                    raise
            try:
                reply = await asyncio.wait_for(future, timeout)
            except TimeoutError:
                await self._interrupt(call_id)
                raise RemoteTimeout(
                    f"remote call {name or ('await ' + str(handle))!r} did not answer "
                    f"in {timeout:g}s; an interrupt was sent"
                ) from None
            except asyncio.CancelledError:
                await self._interrupt(call_id)
                raise
        finally:
            self._pending.pop(call_id, None)
            self._placeholders.pop(call_id, None)
            if self._unsent.get(call_id) is frame and frame is not None:
                del self._unsent[call_id]
        return self._result(reply, placeholder)

    def _result(
        self, reply: dict[str, object], placeholder: RemoteRef | None = None
    ) -> object:
        """One reply into a value or a reference, or the error it names."""
        if reply.get("ok") is not True:
            raw_error = reply.get("error")
            error = raw_error if isinstance(raw_error, dict) else {}
            if reply.get("cancelled"):
                raise RemoteCancelled(str(error.get("evalue", "cancelled remotely")))
            raw_tb = error.get("traceback")
            tb = [str(line) for line in raw_tb] if isinstance(raw_tb, list) else []
            raise RemoteExecutionError(
                str(error.get("ename", "RemoteError")),
                str(error.get("evalue", "")),
                tb,
            )
        try:
            value = decode(reply.get("value"))
        except InvalidValue as error:
            raise RemoteError(str(error)) from error
        if "handle" in reply:
            handle = str(reply["handle"])
            reference = (
                placeholder if placeholder is not None else self._refs.get(handle)
            )
            if reference is None:
                reference = RemoteRef(self, handle=handle, value=value)
            else:
                reference.bind_result(handle, value)
            self._refs[handle] = reference
            return reference
        return value

    async def _interrupt(self, call_id: str) -> None:
        """Best-effort: tell the remote kernel this wait is over."""
        try:  # noqa: SIM105
            await self._send({"type": "interrupt", "id": call_id})
        except Exception:  # noqa: BLE001, S110
            pass  # the channel is already gone; the caller has that error

    async def invoke_release(self, handle: str) -> None:
        """Drop a live reference; no reply waits for it."""
        self._refs.pop(handle, None)
        await self._send({"type": "release", "handle": handle})

    async def mark_read(self, handle: str) -> None:
        """Tell the remote object its result was read, retiring its wake.

        A local mirror read never crosses the channel on its own, so this one
        round trip (a poll, which the job counts as a read) is the only way a
        finished remote job learns the model already has its output.
        """
        try:  # noqa: SIM105
            await self.invoke(handle=handle, name="poll", timeout=30)
        except Exception:  # noqa: BLE001, S110
            pass  # the channel is already gone; the notice fails its own way

    async def tools(self) -> dict[str, object]:
        """What the remote namespace holds, and the live references it kept."""
        self._require_open()
        if self.degraded is not None:
            return {"names": ["run"], "handles": [], "degraded": str(self.degraded)}
        call_id = secrets.token_hex(16)
        future: asyncio.Future[dict[str, object]] = loop.create_future()
        self._pending[call_id] = future
        await self._send({"type": "introspect", "id": call_id})
        try:
            frame = await asyncio.wait_for(future, CONNECT_TIMEOUT)
        finally:
            self._pending.pop(call_id, None)
        return {"names": frame.get("names", []), "handles": frame.get("handles", [])}

    async def stop_job(self, job_id: str) -> dict[str, object]:
        """Stop a background job running on the remote kernel."""
        if self.closed or self.degraded is not None:
            return {
                "ok": False,
                "error": "the remote kernel is closed or degraded",
            }
        future: asyncio.Future[dict[str, object]] = loop.create_future()
        self._pending[job_id] = future
        try:
            await self._send({"type": "job_stop", "id": job_id})
            reply = await asyncio.wait_for(future, 15.0)
            return {
                "ok": reply.get("ok") is True,
                **({"error": reply["error"]} if "error" in reply else {}),
                **({"code": reply["code"]} if "code" in reply else {}),
            }
        except TimeoutError:
            return {
                "ok": False,
                "error": (
                    "Albedo could not confirm that the remote job stopped within "
                    "15 seconds. It may still be running. Check the job before "
                    "starting the work again."
                ),
            }
        except Exception as error:  # noqa: BLE001  # RPC error response boundary
            return {
                "ok": False,
                "error": str(error).lower() or "could not stop remote job",
            }
        finally:
            self._pending.pop(job_id, None)

    def _job_cells(self) -> dict[str, str]:
        """The local cell behind each remote job a reference here holds."""
        return {
            str(self._mirrors[h]["job"]): ref.owner_cell
            for h, ref in self._refs.items()
            if h in self._mirrors
            and ref.owner_cell is not None
            and "job" in self._mirrors[h]
        }

    async def _ask_book(self, request: dict[str, object]) -> dict[str, object]:
        """The remote kernel's answer to a `job_list` or `job_read`, refused
        after VIEW_TIMEOUT so a slow or dead link never holds the daemon's ask."""
        view = secrets.token_hex(16)
        future: asyncio.Future[dict[str, object]] = loop.create_future()
        self._views[view] = future
        try:
            async with asyncio.timeout(VIEW_TIMEOUT):
                await self._write({**request, "id": view})
                return await future
        except TimeoutError:
            raise RemoteTimeout(
                f"{self.host} did not answer within {VIEW_TIMEOUT:g}s"
            ) from None
        finally:
            self._views.pop(view, None)

    async def list_jobs(self) -> list[dict[str, object]]:
        """The remote kernel's job book, or the jobs it still runs when it
        cannot say in time."""
        if self.closed or self.degraded is not None:
            return []
        cells = self._job_cells()
        try:
            reply = await self._ask_book({"type": "job_list"})
        except Exception:  # noqa: BLE001  # fall back to locally tracked live jobs
            reply = {}
        listed = reply.get("jobs")
        if reply.get("ok") is not True or not isinstance(listed, list):
            return [
                _live_record(job, cells.get(job["id"])) for job in self._live.values()
            ]
        return [
            {**job, "parent_id": cells.get(str(job["id"]))}
            for job in listed
            if job.get("kind", "command") == "command"
        ]

    async def read_job(self, request: dict[str, object]) -> dict[str, object] | None:
        """A page of a job this host started, or None for another's."""
        if (
            self.closed
            or self.degraded is not None
            or request["job"] not in self._started
        ):
            return None
        reply = await self._ask_book(request)
        if reply.get("ok") is True and isinstance(job := reply.get("job"), dict):
            return {
                **reply,
                "job": {**job, "parent_id": self._job_cells().get(str(job["id"]))},
            }
        error = str(reply.get("error", ""))
        match reply.get("code"):
            case "not_found":
                return None
            case "lost":
                raise LookupError(error)
            case "invalid":
                raise ValueError(error)
        raise RemoteError(error or f"{self.host} could not read the job")

    # --- ssh conveniences, both modes ---

    async def read(
        self,
        path: str,
        *,
        timeout: float = COMMAND_TIMEOUT,  # noqa: ASYNC109
    ) -> str | bytes:
        """A remote file over the control connection, not the kernel: its
        text, or its bytes when it is not UTF-8."""
        remote = _remote_path(self, path)
        data = await self._ssh(albedo_shell.sh(t"cat {remote}"), timeout)
        try:
            return data.decode()
        except UnicodeDecodeError:
            return data

    async def show_media(
        self,
        source: bytes | str | os.PathLike[str],
        *,
        fps: float | None = None,
        timeout: float = COMMAND_TIMEOUT,  # noqa: ASYNC109
    ) -> str:
        """Return a remote image or audio or video clip to yourself with this
        cell's result, under the same limits as local show_media, a video
        sampled at `fps` frames a second when given. The remote kernel has no
        cell of its own to carry one, so the bytes come here over the control
        connection."""
        if _STATE.attach_media is None:
            raise RemoteError("this kernel cannot attach images or clips")
        return _STATE.attach_media(await self._attachment(source, timeout), fps)

    show_image = show_media

    async def _attachment(
        self,
        source: bytes | str | os.PathLike[str],
        timeout: float,  # noqa: ASYNC109
    ) -> bytes:
        if isinstance(source, (bytes, bytearray, memoryview)):
            return bytes(source)
        if isinstance(source, (str, os.PathLike)):
            remote = _remote_path(self, os.fspath(source))
            return await self._ssh(albedo_shell.sh(t"head -c {READ} {remote}"), timeout)
        raise TypeError(
            f"show_media takes bytes or a remote path, not {type(source).__name__}"
        )

    async def _ssh(
        self,
        script: str,
        timeout: float,  # noqa: ASYNC109
        stdin: bytes | None = None,
    ) -> bytes:
        self._require_open()
        self._calls += 1
        try:
            code, stdout, stderr = await ssh_run(
                self.host, in_login_shell(script), timeout=timeout, stdin=stdin
            )
        finally:
            self._calls -= 1
            self._used_at = loop.time()
        if code != 0:
            raise RemoteError(f"SSH failed ({code}): {stderr.strip()}")
        return stdout

    async def write(
        self,
        path: str,
        content: str | bytes | bytearray | memoryview,
        *,
        timeout: float | None = None,  # noqa: ASYNC109
    ) -> None:
        """Replace a remote file, text or binary. The content travels on
        stdin, never in the command line, which a host caps (128 KiB per
        argument on Linux). A `files.read` listing is refused."""
        if timeout is not None:
            check_timeout(timeout)
        if isinstance(content, str):
            refuse_listing(content)
        data = content.encode() if isinstance(content, str) else bytes(content)
        shown = content if isinstance(content, str) else f"<{len(data)} bytes>"

        async def write(given: dict[str, object]) -> None:
            text = given["content"]
            body = data if text == shown else str(text).encode()
            remote = _remote_path(self, str(given["file_path"]))
            effective = _transfer_timeout(len(body)) if timeout is None else timeout
            await self._ssh(albedo_shell.sh(t"cat > {remote}"), effective, body)

        arguments: dict[str, object] = {
            "file_path": path,
            "content": shown,
            "host": self.host,
        }
        await hook.around("files.write", arguments, write)

    # --- degraded mode ---

    @property
    def run(self) -> _RemoteCall | _CommandRunner:
        """rem.run: the remote binding in kernel mode, command mode otherwise."""
        self._require_open()
        if self.degraded is None:
            return _RemoteCall(self, None, "run")

        def run(
            program: object,
            *args: object,
            cwd: str | None = None,
            env: dict[str, object] | None = None,
            stdin: object = None,
            timeout: float = 300,
        ) -> FallbackJob:
            self._require_open()
            check_timeout(timeout)
            if not (stdin is None or isinstance(stdin, (str, bytes))):
                raise TypeError("in ssh command mode stdin is text or bytes")
            argv = run_shell.words((program, *args))
            script = albedo_shell.shell_script(argv)
            if script is not None:
                raise run_shell.refusal(f"`{Path(argv[0]).name} -c`", script=script)
            line = shlex.join(argv)
            hooked = hook.before("run", {"command": line, "host": self.host})
            command = str(hooked.arguments.get("command", line))
            argv = argv if command == line else shlex.split(command)
            if albedo_rtk.supported(argv, stdin=stdin is not None):
                raise RemoteError(
                    "RTK routing requires the remote Python kernel; degraded SSH "
                    "mode cannot verify remote RTK resolution (no native fallback "
                    "for supported commands)"
                )
            return FallbackJob(
                self, argv, timeout, cwd=cwd, env=env, stdin=stdin, hooked=hooked
            )

        return run

    @property
    def shell(self) -> _ShellRunner:
        """A shell escape hatch only when the remote kernel could not boot."""
        if self.degraded is None:
            raise AttributeError(SHELL_ONLY_DEGRADED)
        self._require_open()

        def shell(
            script: str,
            *,
            cwd: str | None = None,
            env: dict[str, object] | None = None,
            stdin: object = None,
            timeout: float = 300,
        ) -> FallbackJob:
            self._require_open()
            if not isinstance(script, str):
                raise TypeError("shell script must be text")
            check_timeout(timeout)
            if not (stdin is None or isinstance(stdin, (str, bytes))):
                raise TypeError("in ssh command mode stdin is text or bytes")
            hooked = hook.before("run", {"command": script, "host": self.host})
            script = str(hooked.arguments.get("command", script))
            return FallbackJob(
                self,
                ["bash", "-c", script],
                timeout,
                cwd=cwd,
                env=env,
                stdin=stdin,
                shell=script,
                hooked=hooked,
            )

        return shell

    # --- surface ---

    def __getattr__(self, name: str) -> _RemoteCall:
        if name.startswith("_"):
            raise AttributeError(name)
        if name == "shell" and self.degraded is None:
            raise AttributeError(SHELL_ONLY_DEGRADED)
        if self.degraded is not None:
            raise AttributeError(
                f"{name!r} is unavailable: this connection is degraded to ssh command "
                f"mode ({self.degraded}); only rem.run(), rem.shell(), "
                "rem.read, and rem.write work"
            )
        self._require_open()
        return _RemoteCall(self, None, name)

    @override
    def __repr__(self) -> str:
        state = (
            "degraded"
            if self.degraded is not None
            else ("closed" if self.closed else "kernel")
        )
        return f"<remote {self.host} ({state})>"

    async def _stop_process(self) -> None:
        if self._process is None or self._process.returncode is not None:
            return
        try:  # noqa: SIM105
            await self._send({"type": "shutdown"})
        except Exception:  # noqa: BLE001, S110
            pass
        try:
            await asyncio.wait_for(self._process.wait(), 1.0)
        except TimeoutError:
            self._process.terminate()
            try:
                await asyncio.wait_for(self._process.wait(), 1.0)
            except TimeoutError:
                self._process.kill()
                await self._process.wait()

    def _fail_pending(self) -> None:
        for future in self._pending.values():
            if not future.done():
                future.set_exception(
                    RemoteLost(f"the connection to {self.host} closed")
                )
        self._pending.clear()

    async def close(self) -> None:
        """End the kernel and its channel: shutdown frame, then the signal ladder."""
        watch, self._idle_watch = self._idle_watch, None
        if watch is not None and watch is not asyncio.current_task():
            watch.cancel()
        if self.closed and self._process is None:
            return
        await self._stop_process()
        self.closed = True
        self.lost = self.lost or f"the connection to {self.host} was closed"
        self._live.clear()
        _report_live()
        self._fail_pending()
        for task in (self._reader, self._drain):
            if task is not None:
                task.cancel()
        await asyncio.gather(
            *(task for task in (self._reader, self._drain) if task is not None),
            return_exceptions=True,
        )
        if self in connections:
            connections.remove(self)

    async def __aenter__(self) -> RemoteConnection:
        return self

    async def __aexit__(self, *_: object) -> None:
        await self.close()

    @property
    def host(self) -> str:
        return str(self.target["host"])


# The key sets the remote's argument reader takes for something else.
_ARG_MARKERS = {
    frozenset(keys) for keys in (["__ref__"], ["pending"], ["__bytes__"], ["__dict__"])
}


def _encode_dict_arg(value: dict[object, object]) -> dict[str, object]:
    if all(isinstance(key, str) for key in value) and (
        frozenset(value) not in _ARG_MARKERS
    ):
        return {str(key): _encode_arg(item) for key, item in value.items()}
    # Keys a JSON object cannot hold, or a key set the remote reads as a
    # reference, a pending call or bytes: the pairs.
    pairs = []
    for key, item in value.items():
        if not (isinstance(key, (str, int, float, bytes)) or key is None):
            raise RemoteError(
                f"cannot pass a dict keyed by {type(key).__name__} to a remote call"
            )
        pairs.append([_encode_arg(key), _encode_arg(item)])
    return {"__dict__": pairs}


def _encode_arg(value: object) -> object:
    """References pass as references; everything else must already be wire data."""
    if isinstance(value, RemoteRef):
        return value.wire_arg()
    if isinstance(value, (str, int, float, bool)) or value is None:
        return value
    if isinstance(value, (bytes, bytearray)):
        return {"__bytes__": base64.b64encode(bytes(value)).decode("ascii")}
    if isinstance(value, list):
        return [_encode_arg(item) for item in value]
    if isinstance(value, dict) and type(value) is dict:
        return _encode_dict_arg(value)
    try:
        json.dumps(value)
    except (TypeError, ValueError) as error:
        raise RemoteError(
            f"cannot pass {type(value).__name__} to a remote call: only wire data "
            "and remote references cross"
        ) from error
    else:
        return value


def _remote_path(connection: RemoteConnection, path: str) -> str:
    """The remote spelling of a workspace path; anything else passes through.

    `..` segments are resolved before the workspace test, so a path that
    leaves the workspace keeps its meaning. A workspace at the filesystem root
    maps nothing, since every absolute path is under root. A relative path is
    already relative to the remote kernel's cwd, the workspace.
    """
    remote_cwd = connection.target.get("remote_cwd")
    if not remote_cwd:
        return path
    candidate = Path(path)
    if not candidate.is_absolute():
        return path  # the remote kernel's cwd is the workspace already
    workspace = Path.cwd()
    if workspace == Path(workspace.anchor):
        return path
    try:
        inside = Path(os.path.normpath(candidate)).relative_to(workspace)
    except ValueError:
        return path  # a path outside the workspace keeps its meaning
    return str(Path(remote_cwd) / inside)


class FallbackProcess(asyncio.SubprocessProtocol):
    """Observe ssh's exit separately from EOF held by a surviving descendant."""

    def __init__(self, capture: OutputCapture) -> None:
        self.capture = capture
        self.exited: asyncio.Future[int] = loop.create_future()
        self.drained: asyncio.Future[None] = loop.create_future()
        self.transport: asyncio.SubprocessTransport

    @override
    def connection_made(self, transport: asyncio.BaseTransport) -> None:
        assert isinstance(transport, asyncio.SubprocessTransport)
        self.transport = transport

    @override
    def pipe_data_received(self, fd: int, data: bytes) -> None:
        self.capture.write_bytes(data)

    @override
    def pipe_connection_lost(self, fd: int, exc: Exception | None) -> None:
        if fd == 1 and not self.drained.done():
            self.drained.set_result(None)

    @override
    def process_exited(self) -> None:
        code = self.transport.get_returncode()
        assert code is not None
        self.exited.set_result(code)


class FallbackJob(JobOutput):
    """One command over the control connection when no kernel could boot.

    The same shape as a run job: await it, tail() it, stop() it. Killing the
    ssh client cannot stop the remote side, so a deadline reports timed_out
    and says the remote effect is unknown rather than ended.
    """

    def __init__(
        self,
        connection: RemoteConnection,
        argv: list[str],
        timeout: float,
        *,
        cwd: str | None = None,
        env: dict[str, object] | None = None,
        stdin: str | bytes | None = None,
        shell: str | None = None,
        hooked: hook.Call | None = None,
    ) -> None:
        self.id = secrets.token_hex(16)
        self._hooked = hooked
        self.argv = argv
        self.command = shell if shell is not None else shlex.join(argv)
        self.timed_out = False
        self.exit_code: int | None = None
        self.started: float = loop.time()
        self.duration: float | None = None
        self.capture = capture_factory(self.id)
        self.cell = _STATE.current_cell() if _STATE.current_cell else None
        self._awaited = False  # an await returned this job; its result reached them
        self._waiters = 0  # awaits still waiting; one cut short leaves the wake owed
        self._read = False
        self._announcer: asyncio.Task[None] | None = None
        self._connection = connection
        _fallback_live[self.id] = _live_job(
            self.id, self.command, service=False, cell=self.cell
        )
        _fallback_jobs[self.id] = self
        _report_live()
        # the remote login shell reads this line; everything in it is quoted
        steps = [
            albedo_shell.sh(t"cd {where}")
            for where in (connection.target.get("remote_cwd"), cwd)
            if where
        ]
        assignments = [f"{name}={value}" for name, value in (env or {}).items()]
        steps.append(
            shlex.join(["exec", *(["env", *assignments] if assignments else []), *argv])
        )
        data = stdin.encode() if isinstance(stdin, str) else stdin
        self._task = loop.create_task(
            self._run(
                connection.host, in_login_shell(" && ".join(steps)), timeout, data
            )
        )

    async def _run(
        self,
        host: str,
        script: str,
        timeout: float,  # noqa: ASYNC109
        stdin: bytes | None,
    ) -> FallbackJob:
        transport, process = await loop.subprocess_exec(
            lambda: FallbackProcess(self.capture),
            *ssh_base(host),
            host,
            script,
            stdin=asyncio.subprocess.DEVNULL
            if stdin is None
            else asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
            env=ssh_env(host),
        )
        self._process = process
        pipe = transport.get_pipe_transport(0)
        if stdin is not None and isinstance(pipe, asyncio.WriteTransport):
            pipe.write(stdin)
            pipe.close()
        try:
            self.exit_code = await asyncio.wait_for(
                asyncio.shield(process.exited), timeout
            )
            with contextlib.suppress(asyncio.TimeoutError):
                await asyncio.wait_for(asyncio.shield(process.drained), timeout=1.0)
        except TimeoutError:
            self.timed_out = True
            transport.kill()
            self.exit_code = await asyncio.shield(process.exited)
            self.capture.write(
                f"\n[deadline exceeded after {timeout:g}s; the ssh client was killed; "
                f"the remote command may still be running]"
            )
        finally:
            transport.close()
            if self._hooked is not None:
                self.capture.write(
                    await hook.job_ended(
                        self._hooked, self.exit_code, timed_out=self.timed_out
                    )
                )
            self.capture.finish()
            self.duration = loop.time() - self.started
            _fallback_live.pop(self.id, None)
            _fallback_jobs.pop(self.id, None)
            _fallback_done[self.id] = self
            for id in list(_fallback_done)[:-RETAINED_LIMIT]:
                del _fallback_done[id]
            self._connection.touch()
            _report_live()
            self._owe_unread()
        return self

    @property
    def host(self) -> str:
        """The SSH host this fallback command runs on."""
        return self._connection.host

    @property
    def _unreported(self) -> bool:
        """Finished, and its result has reached no one yet."""
        return not self._read and not self._awaited and not self._waiters

    def _owe_unread(self) -> None:
        """Start the finished command's wake unless its result reached someone."""
        if host_call is None or not self._unreported:
            return
        if self._announcer is None or self._announcer.done():
            self._announcer = loop.create_task(self._announce())

    async def _announce(self) -> None:
        """Post this command's notice to the session's inbox, withdrawn
        (`notices`) once its result is read."""
        call = host_call
        while self._unreported and call is not None:
            posted = albedo_notices.key()
            try:
                await call("jobs.completed", {"key": posted, **self._notice()})
            except HostErrorType as error:
                if getattr(error, "code", "") in ("not_found", "unknown"):
                    await asyncio.sleep(NOTICE_RETRY)
                    continue
                self.capture.write(f"\n[completion notice not delivered: {error}]\n")
                return
            except Exception:  # noqa: BLE001
                return  # the kernel is going away; the result stays on the handle
            notices.watch(call, posted, lambda: not self._unreported)
            return

    @override
    def _satisfied(self) -> None:
        notices.poke()

    def _notice(self) -> dict[str, object]:
        """The wake turn's display text, model text, and the facts behind both."""
        command = self.command[:200] + ("..." if len(self.command) > 200 else "")
        outcome = (
            "timed out"
            if self.timed_out
            else f"exit_code={self.exit_code}"
            if self.exit_code is not None
            else "exit status unknown"
        )
        seconds = (
            f"{self.duration:.1f}s" if self.duration is not None else "unknown duration"
        )
        display = (
            f"job finished on {self._connection.host} ({outcome}, {seconds}): {command}"
        )
        text = (
            f"<system-note>a background command finished on {self._connection.host}"
            f" (ssh command mode, {outcome}, {seconds}): {command}."
            f" read its output with .tail() or output.read({self.id!r});"
            f" {albedo_notices.IDLE}</system-note>"
        )
        return {
            "display": display,
            "text": text,
            "id": self.id,
            "exit_code": self.exit_code,
            "timed_out": self.timed_out,
            "duration": self.duration,
            "host": self._connection.host,
        }

    def __await__(self) -> Generator[object, None, FallbackJob]:
        return self._wait().__await__()

    async def _wait(self) -> FallbackJob:
        """Wait for the command; an await cut short leaves its wake owed."""
        self._waiters += 1
        try:
            await asyncio.shield(self._task)
            self._awaited = True
            notices.poke()
        finally:
            self._waiters -= 1
            if self._task.done():
                self._owe_unread()
        return self

    def text(self, *, check: bool = True) -> PendingText:
        """Wait for the command and return its whole output as plain text:
        escape codes dropped, a redrawn line at its last draw. Nonzero
        exits and timeouts raise JobFailed unless check=False."""
        return PendingText(lambda: self._text(check=check))

    async def _text(self, *, check: bool) -> Text:
        await self
        output = plain(self.read())
        if check and (self.exit_code != 0 or self.timed_out):
            raise JobFailed(self, output)
        return Text(output)

    def poll(self) -> int | None:
        if self.exit_code is not None:
            self._read = True
        return self.exit_code

    @property
    def returncode(self) -> int | None:
        """`exit_code` under subprocess's name; both spellings answer."""
        return self.poll()

    async def stop(self) -> None:
        """End the ssh client; the remote command's fate is reported, not assumed."""
        self._read = True  # an explicit stop is its own report; no wake is owed
        # A stop can arrive before the spawn produced a process, but a spawn
        # that never does must not spin here forever.
        for _ in range(500):
            if getattr(self, "_process", None) is not None or self._task.done():
                break
            await asyncio.sleep(0.01)
        process = getattr(self, "_process", None)
        if process is not None and process.transport.get_returncode() is None:
            process.transport.terminate()
            try:
                await asyncio.wait_for(asyncio.shield(process.exited), 2.0)
            except TimeoutError:
                process.transport.kill()
            self.capture.write(
                "\n[stopped locally; the remote command may still be running]"
            )
        if hasattr(self, "_task"):
            with contextlib.suppress(Exception):  # noqa: AL010  # draining stopped job
                await self._task

    @override
    def __repr__(self) -> str:
        return (
            f"FallbackJob(id={self.id!r}, exit_code={self.exit_code!r}, "
            f"timed_out={self.timed_out!r}, duration={self.duration!r}, "
            f"bytes={self.capture.seen})"
        )


def default_modules() -> list[str]:
    """The session's tool selection, minus this plugin: what boots remotely."""
    return [name for name in _STATE.session_modules if name != "remote"]


class Remote:
    """The namespace bound into the kernel as `remote`."""

    @staticmethod
    def configure(host: str, remote_cwd: str | None = None) -> dict[str, str | None]:
        """Resolve `user@host[:/path]` once and keep it for later connections."""
        target = parse_target(host)
        if remote_cwd is not None:
            target["remote_cwd"] = remote_cwd
        configured.clear()
        configured.update(target)
        return dict(target)

    @staticmethod
    async def connect(
        host: str | None = None,
        *,
        remote_cwd: str | None = None,
        python: str | None = None,
        modules: list[str] | None = None,
        timeout: float = HANDSHAKE_TIMEOUT,  # noqa: ASYNC109
    ) -> RemoteConnection:
        """Boot this session's kernel on a remote host, or degrade to commands.

        The target resolves per call: an explicit `host=`, then the value
        `remote.configure` stored, then `$ALBEDO_SSH`, then the `remote`
        section of extensions.json. If the host is reachable but the kernel
        cannot boot, the connection still returns, prints a warning, and
        answers `rem.run()`, degraded-only `rem.shell()`, `rem.read`, `rem.write`,
        and `rem.show_image`.
        """
        target = resolve(host, remote_cwd, python)
        code, _, stderr = await ssh_run(
            str(target["host"]), "true", timeout=CONNECT_TIMEOUT
        )
        if code != 0:
            raise RemoteError(refusal(str(target["host"]), stderr))
        if target["remote_cwd"] is None:
            code, stdout, _ = await ssh_run(
                str(target["host"]), "pwd", timeout=CONNECT_TIMEOUT
            )
            if code == 0:
                target["remote_cwd"] = stdout.decode(errors="replace").strip() or None
        connection = RemoteConnection(target)
        try:
            await connection.boot(modules, timeout)
        except RemoteBootError as error:
            await connection.enter_degraded(error)
            print(
                f"[remote] kernel boot failed on {target['host']}: {error}; "
                "degraded to ssh command mode: rem.run(program, *args) still works; "
                "for pipes or shell syntax use rem.shell('git log --oneline | rg fix') "
                "(bash on the host; no remote process supervision)"
            )
        connections.append(connection)
        connection.start_idle_watch()
        return connection

    @staticmethod
    def connections() -> ReadyList[RemoteConnection]:
        """Every open connection, kernel or degraded."""
        return ReadyList([c for c in connections if not c.closed])

    @staticmethod
    async def close_all() -> None:
        """Kernel shutdown: end every connection inside the cleanup deadline."""
        for connection in list(connections):
            await connection.close()


def _closed_connection(
    target: dict[str, str | None], reason: str | None
) -> RemoteConnection:
    connection = RemoteConnection(target)
    connection.closed = True
    connection.lost = reason
    return connection


remote = Remote()


async def stop_remote_job(job_id: str) -> dict[str, object] | None:
    """Stop a remote background job across open remote connections and fallbacks."""
    fallback = _fallback_jobs.get(job_id)
    if fallback is not None:
        await fallback.stop()
        return {"ok": True}
    for connection in connections:
        if not connection.closed and connection.has_live_job(job_id):
            return await connection.stop_job(job_id)
    return None


def _live_record(job: LiveJob, cell: str | None) -> dict[str, object]:
    """A running remote job as the job book lists it, from what its start said."""
    return {
        "id": job["id"],
        "command": job["command"],
        "state": "running",
        "exit_code": None,
        "timed_out": False,
        "service": job["service"],
        "kind": "command",
        "parent_id": cell,
        "started_at": job["started"],
        "ended_at": None,
        "bytes": 0,
    }


def _fallback_record(job: FallbackJob) -> dict[str, object]:
    """An ssh command-mode job as the job book lists it, like a local run job."""
    begun = (time.time() - loop.time() + job.started) * 1000
    return {
        "id": job.id,
        "command": job.command[:COMMAND_SCALARS],
        "state": "running" if job.duration is None else "exited",
        "exit_code": job.exit_code,
        "timed_out": job.timed_out,
        "service": False,
        "kind": "command",
        "parent_id": job.cell,
        "started_at": int(begun),
        "ended_at": None if job.duration is None else int(begun + job.duration * 1000),
        "bytes": job.capture.seen,
    }


async def view_jobs(request: dict[str, object]) -> dict[str, object] | None:
    """The daemon's `job_list` and `job_read` for jobs on other hosts: the
    commands run here in ssh command mode, and each remote kernel's own book."""
    kernels = [c for c in connections if not c.closed and c.degraded is None]
    if request["type"] == "job_list":
        books = await asyncio.gather(*(c.list_jobs() for c in kernels))
        commands = [*_fallback_jobs.values(), *_fallback_done.values()]
        return {
            "ok": True,
            "jobs": [*map(_fallback_record, commands), *[*b for b in books]],
        }
    job_id = request["job"]
    assert isinstance(job_id, str)
    job = _fallback_jobs.get(job_id) or _fallback_done.get(job_id)
    if job is None:
        for connection in kernels:
            if (page := await connection.read_job(request)) is not None:
                return page
        return None
    offset = request.get("offset")
    if offset is not None:
        assert isinstance(offset, int)
    limit = request["limit"]
    assert isinstance(limit, int)
    start, end, text = read_window(
        job.capture,
        offset,
        limit,
        finished=job.duration is not None,
    )
    return {
        "ok": True,
        "job": _fallback_record(job),
        "offset": start,
        "next_offset": end,
        "text": text,
    }


def cell_jobs(cell: str) -> list[tuple[str, str]]:
    """The remote jobs `cell` started that still run, on every host."""
    running = [
        (job.id, f"{job.command} on {job.host}")
        for job in _fallback_jobs.values()
        if job.cell == cell and job.exit_code is None
    ]
    for connection in connections:
        if connection.closed:
            continue
        running.extend(connection.running_cell_jobs(cell))
    return running


def setup(api: PythonApi) -> dict[str, object]:
    global loop, host_call, HostErrorType, capture_factory
    _STATE.settings_call = api.host_now
    loop, host_call = api.loop, api.host
    HostErrorType, capture_factory = api.HostError, api.capture
    _STATE.send_frame = api.send
    _STATE.attach_media = api.attach_media
    _STATE.session_modules = list(api.modules)
    api.on_shutdown(Remote.close_all)
    if api.owns_resources is not None:
        api.owns_resources(
            lambda: any(not connection.closed for connection in connections)
        )
    if api.on_stop_job is not None:
        api.on_stop_job(stop_remote_job)
    if api.on_job_view is not None:
        api.on_job_view(view_jobs)
    _STATE.current_cell = api.cell
    if api.on_cell_jobs is not None:
        api.on_cell_jobs(cell_jobs)
    return {"remote": remote, "RemoteError": RemoteError}
