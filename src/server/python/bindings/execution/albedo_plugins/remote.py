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
import contextlib
import json
import os
import secrets
import shlex
import struct
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from functools import partial
from pathlib import Path
from typing import Protocol, override
lazy from concurrent.futures import ThreadPoolExecutor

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
    PythonApi,
    ReadyList,
    Send,
    check_timeout,
)
from albedo_capture import MAX_CLIP_BYTES
from albedo_file_values import refuse_listing
from albedo_plugins import run_shell
from albedo_plugins.remote_commands import CommandJobs, FallbackJob, LiveJob
from albedo_plugins.remote_commands import live_job as _live_job
from albedo_plugins.remote_errors import (
    RemoteBootError,
    RemoteCancelled,
    RemoteError,
    RemoteExecutionError,
    RemoteLost,
    RemoteTimeout,
)
from albedo_plugins.run import NOTICE_RETRY, notice
from albedo_protocol import RemoteCall as RemoteHostCall
from albedo_protocol import RemoteMessage, parse_remote
lazy from albedo_plugins.remote_ref import (
    RemoteCall,
    RemoteRef,
    _encode_arg,
    decode_result,
)
lazy from albedo_plugins.remote_ref import _revive as _revive

CONNECT_TIMEOUT = 60  # seconds before an unreachable target gives up
HANDSHAKE_TIMEOUT = 60  # seconds for the remote kernel to say ready
MAX_LISTED_JOBS = 100  # as many rows as the supervisor lists for local jobs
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
    host_error: type[Exception] = HostError
    command_jobs: CommandJobs = field(init=False)


_STATE = _State()

loop: asyncio.AbstractEventLoop
host_call: Host


def _collect_live_jobs() -> list[LiveJob]:
    live = list(_STATE.command_jobs.live.values())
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
    with contextlib.suppress(OSError, RuntimeError, ValueError):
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


def _current_cell() -> str | None:
    return _STATE.current_cell() if _STATE.current_cell else None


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
    timeout: float | None = None,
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
            or _STATE.command_jobs.holds(self)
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
        timeout: float = HANDSHAKE_TIMEOUT,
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
        except Exception:  # noqa: BLE001, S110 -- reader failure invalidates outstanding work in finally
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

    async def _relay(self, frame: RemoteHostCall) -> None:
        """Answer one remote host-route call against this session's daemon."""
        self._calls += 1
        try:
            await self._relay_call(frame)
        finally:
            self._calls -= 1
            self._used_at = loop.time()

    async def _relay_call(self, frame: RemoteHostCall) -> None:
        try:
            if frame["method"] == "jobs.completed":
                value = await self._wake(frame["args"])
            else:
                value = await host_call(frame["method"], frame["args"])
            reply: dict[str, object] = {"ok": True, "value": value}
        except _STATE.host_error as error:
            reply = {
                "ok": False,
                "code": getattr(error, "code", "host"),
                "message": str(getattr(error, "message", error)),
            }
        except Exception as error:  # noqa: BLE001 -- daemon answer must always be returned as a reply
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
            except Exception as error:  # noqa: BLE001 -- notice delivery retries transient host errors and stops otherwise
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
        reference = RemoteRef(
            self, call_id=call_id, label=label or name, cell=_current_cell()
        )
        try:
            frame = self._frame(name, handle, pending, args, kwargs)
        except Exception as error:  # noqa: BLE001 -- defer sync frame encode error to awaited RemoteRef
            reference.reject(loop, error)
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
        reference.launch(
            loop,
            self._exchange(
                call_id,
                outgoing,
                name=name,
                handle=None,
                timeout=INVOKE_TIMEOUT,
                placeholder=reference,
            ),
            on_done=(lambda: self._unsendable(frame)) if outgoing is not None else None,
        )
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
        timeout: float = INVOKE_TIMEOUT,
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
        timeout: float,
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
        encoded = reply.get("value")
        if "handle" in reply:
            handle = str(reply["handle"])
            reference = (
                placeholder if placeholder is not None else self._refs.get(handle)
            )
            if reference is None:
                reference = RemoteRef(self, cell=_current_cell())
            reference.accept_result(handle, encoded)
            self._refs[handle] = reference
            return reference
        return decode_result(encoded)

    async def _interrupt(self, call_id: str) -> None:
        """Best-effort: tell the remote kernel this wait is over."""
        with contextlib.suppress(OSError, RuntimeError, ValueError):
            await self._send({"type": "interrupt", "id": call_id})

    async def invoke_release(self, handle: str) -> None:
        """Drop a live reference; no reply waits for it."""
        self.untrack_ref(handle)
        await self._send({"type": "release", "handle": handle})

    async def await_ref(self, handle: str) -> None:
        """Await a live object on its host."""
        await self.invoke(handle=handle, wait=True)

    def notify_read(self, handle: str) -> None:
        """Schedule a read of the mirrored result on its host."""
        with contextlib.suppress(RuntimeError):
            _ = loop.create_task(self.mark_read(handle))

    async def mark_read(self, handle: str) -> None:
        """Tell the remote object its result was read, retiring its wake.

        A local mirror read never crosses the channel on its own, so this one
        round trip (a poll, which the job counts as a read) is the only way a
        finished remote job learns the model already has its output.
        """
        with contextlib.suppress(OSError, RuntimeError, TimeoutError, ValueError):
            await self.invoke(handle=handle, name="poll", timeout=30)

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
        except Exception as error:  # noqa: BLE001 -- RPC error response boundary for remote job stop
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
        except Exception:  # noqa: BLE001 -- fall back to locally tracked live jobs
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
        timeout: float = COMMAND_TIMEOUT,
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
        timeout: float = COMMAND_TIMEOUT,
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
        timeout: float,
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
        timeout: float,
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
        timeout: float | None = None,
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
    def run(self) -> RemoteCall | _CommandRunner:
        """rem.run: the remote binding in kernel mode, command mode otherwise."""
        self._require_open()
        if self.degraded is None:
            return RemoteCall(self, None, "run")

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
                _STATE.command_jobs,
                self,
                argv,
                timeout,
                cell=_current_cell(),
                cwd=cwd,
                env=env,
                stdin=stdin,
                hooked=hooked,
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
                _STATE.command_jobs,
                self,
                ["bash", "-c", script],
                timeout,
                cell=_current_cell(),
                cwd=cwd,
                env=env,
                stdin=stdin,
                shell=script,
                hooked=hooked,
            )

        return shell

    # --- surface ---

    def __getattr__(self, name: str) -> RemoteCall:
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
        return RemoteCall(self, None, name)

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
        with contextlib.suppress(OSError, RuntimeError, ValueError):
            await self._send({"type": "shutdown"})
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
        timeout: float = HANDSHAKE_TIMEOUT,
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
    fallback = _STATE.command_jobs.active.get(job_id)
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


async def view_jobs(request: dict[str, object]) -> dict[str, object] | None:
    """The daemon's `job_list` and `job_read` for jobs on other hosts: the
    commands run here in ssh command mode, and each remote kernel's own book."""
    kernels = [c for c in connections if not c.closed and c.degraded is None]
    if request["type"] == "job_list":
        books = await asyncio.gather(*(c.list_jobs() for c in kernels))
        return {
            "ok": True,
            "jobs": [*_STATE.command_jobs.records(), *[*b for b in books]],
        }
    job_id = request["job"]
    assert isinstance(job_id, str)
    if (page := _STATE.command_jobs.read(job_id, request)) is not None:
        return page
    for connection in kernels:
        if (page := await connection.read_job(request)) is not None:
            return page
    return None


def cell_jobs(cell: str) -> list[tuple[str, str]]:
    """The remote jobs `cell` started that still run, on every host."""
    running = _STATE.command_jobs.running_in(cell)
    for connection in connections:
        if connection.closed:
            continue
        running.extend(connection.running_cell_jobs(cell))
    return running


def setup(api: PythonApi) -> dict[str, object]:
    global loop, host_call
    _STATE.settings_call = api.host_now
    loop, host_call = api.loop, api.host
    _STATE.host_error = api.HostError
    _STATE.command_jobs = CommandJobs(api, _report_live)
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
