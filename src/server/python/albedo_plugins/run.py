"""Programs start as background jobs, and jobs are owned process groups.

run(program, *args) starts one program without a shell. A job runs in its own
session, so its program leads a process group and one signal reaches it plus
every descendant that stayed in that group. The group
is ended when the command ends, when its deadline passes, and at kernel
shutdown. What survives is reported, and unfinished work stays owned.
When the command ends on its own, members a process that left the group still
parents stay with it: ssh's ControlPersist master daemonizes out of the job
but leaves its ProxyCommand in the group, and ending that ends the master.

A job that finishes with its result unread wakes the session: the kernel tells
the host, the host stores a notice naming the job in the session's inbox, and
the model never has to poll or await. The notice waits there for a running
turn's next step. Reading the result (tail, poll, await, output.read) or stopping
the job withdraws it (`albedo_notices`); an await cut short by an interrupt or
a deadline read nothing, so it leaves the wake owed. Jobs that finish together
share one notice, and notices waiting together start one turn.
"""

import asyncio
import base64
import contextlib
import contextvars
import functools
import json
import os
import re
import secrets
import shlex
import sys
import time
from collections import OrderedDict
from collections.abc import Callable, Coroutine, Generator, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import NoReturn, NotRequired, TypedDict, TypeIs, override
lazy import shutil
lazy import tempfile

import albedo_capture
import albedo_hook as hook
import albedo_notices
import albedo_proc
import albedo_resources
import albedo_rtk
import albedo_shell
import albedo_trace
from albedo_api import (
    OUTPUT_PREVIEW,
    Host,
    OutputCapture,
    PartialSave,
    PythonApi,
    Send,
    Text,
    check_timeout,
)
from albedo_output import JobOutput, plain, read_window
from albedo_plugins import run_shell, run_shims


@dataclass
class _State:
    announcer: asyncio.Task[None] | None = None
    current_cell: Callable[[], str | None] | None = None
    environment_hooks: list[Callable[[], None]] = field(default_factory=list)
    shims: list[run_shims.Shim] = field(default_factory=list)


_STATE = _State()

loop: asyncio.AbstractEventLoop
capture_factory: Callable[[str], OutputCapture]
preview_limit: int  # internal file searches use the kernel preview budget
jobs: dict[str, Job] = {}  # every handle the session can address
active: dict[str, Job] = {}  # unfinished work: the bounded resource
retained: OrderedDict[str, Job] = OrderedDict()  # finished handles, completion order
owed: dict[str, Job] = {}  # finished with results unread, not yet announced
notices = albedo_notices.Notices("jobs")
send: Send
host: Host | None = None
watch_output: Callable[[str, Callable[[], None]], None] | None = None
forget_output: Callable[[str], None] | None = None

ACTIVE_LIMIT = 64  # active jobs in one kernel
MAX_LISTED = 100  # jobs one `job_list` names, newest first
RETAINED_LIMIT = 64  # finished handles still addressable through `jobs`
COMPLETION_GRACE = 0.1  # seconds to keep reading after the command exits
SHUTDOWN_TERM = 0.25  # shared by every live group at shutdown
SHUTDOWN_KILL = 1.0
NICENESS = 10
NOTICE_RETRY = 2.0  # seconds before announcing again to a host not ready yet
NOTICE_COMMAND_CAP = 200  # command characters a wake notice carries


@functools.cache
def _taskpolicy() -> str | None:
    # macOS runs utility-QoS work below the interface, so a busy swarm yields.
    return shutil.which("taskpolicy") if sys.platform == "darwin" else None


class Outlet:
    """A job's output on its way to other jobs' stdin, besides its capture."""

    def __init__(self) -> None:
        self.feeds: list[Feed] = []
        self.closed = False  # the program's output ended; feeds get EOF
        self.reading: asyncio.ReadTransport | None = None
        self.held: set[Feed] = set()  # readers whose stdin is full

    def write(self, data: bytes) -> None:
        for feed in self.feeds:
            feed.write(data)

    def close(self) -> None:
        if not self.closed:
            self.closed = True
            for feed in self.feeds:
                feed.end()

    def cut(self) -> None:
        """Stop reading the program's output once nothing wants it, so its
        next write fails the way it would into a closed shell pipe."""
        if self.reading is not None and not self.reading.is_closing():
            self.reading.close()

    def hold(self, feed: Feed) -> None:
        self.held.add(feed)
        if self.reading is not None:
            self.reading.pause_reading()

    def release(self, feed: Feed) -> None:
        self.held.discard(feed)
        if not self.held and self.reading is not None and not self.reading.is_closing():
            self.reading.resume_reading()


class Feed:
    """One job's output into another's stdin, the way a shell pipe carries it:
    bytes wait until the reader starts, a full reader pauses the writer, and
    once every reader has stopped, the writer's next write fails (SIGPIPE)."""

    def __init__(self, writer: Job, retained: bytes) -> None:
        self.writer = writer
        self.pending = bytearray(retained)
        self.pipe: asyncio.WriteTransport | None = None
        self.ended = False
        self.broken = False

    def write(self, data: bytes) -> None:
        if self.broken:
            return
        if self.pipe is None:
            self.pending.extend(data)
        else:
            self.pipe.write(data)

    def end(self) -> None:
        self.ended = True
        if self.pipe is not None and not self.pipe.is_closing():
            self.pipe.close()

    def connect(self, pipe: asyncio.WriteTransport) -> None:
        self.pipe = pipe
        pipe.write(self.pending.take_bytes())
        if self.ended:
            pipe.close()

    def lost(self) -> None:
        """The reader's stdin closed before the writer's output ended."""
        self.writer.outlet.release(self)
        if self.ended or self.broken:
            return
        self.broken = True
        if all(feed.broken for feed in self.writer.outlet.feeds):
            self.writer.outlet.cut()


class Command(asyncio.SubprocessProtocol):
    """Separate command exit from pipe EOF, without a timer per running job."""

    def __init__(
        self, capture: OutputCapture, outlet: Outlet, feed: Feed | None
    ) -> None:
        self.capture = capture
        self.outlet = outlet
        self.feed = feed  # what fills this program's stdin, if a job does
        self.exited: asyncio.Future[int] = loop.create_future()
        self.drained: asyncio.Future[None] = loop.create_future()
        self.transport: asyncio.SubprocessTransport
        self.pid: int

    @override
    def connection_made(self, transport: asyncio.BaseTransport) -> None:
        assert isinstance(transport, asyncio.SubprocessTransport)
        self.transport = transport
        self.pid = self.transport.get_pid()
        pipe = self.transport.get_pipe_transport(1)
        assert isinstance(pipe, asyncio.ReadTransport)
        self.outlet.reading = pipe

    @property
    def returncode(self) -> int | None:
        return self.transport.get_returncode()

    @override
    def pipe_data_received(self, fd: int, data: bytes) -> None:
        # Capture is bounded and synchronous; no unbounded reader queue.
        self.capture.write_bytes(data)
        self.outlet.write(data)

    @override
    def pipe_connection_lost(self, fd: int, exc: Exception | None) -> None:
        if fd == 0:
            if self.feed is not None:
                self.feed.lost()
            return  # stdin written and closed; output is still coming
        self.outlet.close()
        if not self.drained.done():
            self.drained.set_result(None)
        if self.exited.done():
            self.transport.close()

    @override
    def pause_writing(self) -> None:
        if self.feed is not None:
            self.feed.writer.outlet.hold(self.feed)

    @override
    def resume_writing(self) -> None:
        if self.feed is not None:
            self.feed.writer.outlet.release(self.feed)

    @override
    def process_exited(self) -> None:
        code = self.returncode
        assert code is not None
        self.exited.set_result(code)
        if self.drained.done():
            self.transport.close()


Data = str | bytes | os.PathLike[str]


async def spawn(
    argv: list[str],
    capture: OutputCapture,
    *,
    cwd: str | None,
    env: dict[str, str] | None,
    stdin: Data | None,
    outlet: Outlet,
    feed: Feed | None,
) -> Command:
    """Start argv at a lower priority than the person at the machine, with
    stdin fed from text, bytes, a file, or another job, and stdout and stderr
    joined."""
    if (policy := _taskpolicy()) is not None:
        argv = [policy, "-c", "utility", *argv]
    with contextlib.ExitStack() as stack:
        file = (
            stack.enter_context(await asyncio.to_thread(Path(stdin).open, "rb"))
            if isinstance(stdin, os.PathLike)
            else None
        )
        piped = stdin is not None or feed is not None
        source = file or (
            asyncio.subprocess.PIPE if piped else asyncio.subprocess.DEVNULL
        )
        _, process = await loop.subprocess_exec(
            lambda: Command(capture, outlet, feed),
            *argv,
            stdin=source,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
            cwd=cwd,
            env=env,
            start_new_session=True,
            preexec_fn=_lower_priority,
        )
    pipe = process.transport.get_pipe_transport(0)
    if isinstance(pipe, asyncio.WriteTransport):
        if feed is not None:
            feed.connect(pipe)
        elif isinstance(stdin, (str, bytes)):
            pipe.write(stdin.encode() if isinstance(stdin, str) else stdin)
            pipe.close()
    return process


def _lower_priority() -> None:
    with contextlib.suppress(OSError):
        os.nice(NICENESS)


WAIT_POLL = 0.1  # seconds between looks at a job's output in wait_for
FAILED_LINES = 30  # last lines a JobFailed quotes


def _shown(pattern: str | re.Pattern[str]) -> str:
    return repr(pattern.pattern if isinstance(pattern, re.Pattern) else pattern)


def _last(output: str) -> str:
    return "\n".join(output.rstrip("\n").split("\n")[-FAILED_LINES:])


class JobFailed(RuntimeError):
    """A job that exited nonzero or timed out when text() read it, or that
    ended before wait_for saw its pattern. `output` is what it printed."""

    def __init__(
        self,
        job: JobOutput,
        output: str,
        waiting: str | re.Pattern[str] | None = None,
    ) -> None:
        self.job, self.exit_code, self.output = job, job.exit_code, output
        how = (
            f"timed out after {job.duration or 0:.0f}s"
            if job.timed_out
            else f"exited {job.exit_code}"
        )
        head = f"{job.pipeline} {how}" + (
            f" without printing {_shown(waiting)}" if waiting is not None else ""
        )
        last = _last(output)
        super().__init__(f"{head}. Its last lines:\n{last}" if last.strip() else head)


class PendingText:
    """`job.text()` before it is awaited. `await` binds to everything after
    it, so `await job.text()[-2000:]` slices this object, not the text; each
    slice is kept and applied once the text arrives."""

    __slots__ = ("_read", "_keys")

    def __init__(
        self,
        read: Callable[[], Coroutine[object, object, Text]],
        keys: tuple[int | slice, ...] = (),
    ) -> None:
        self._read = read
        self._keys = keys

    def __getitem__(self, key: int | slice) -> PendingText:
        return PendingText(self._read, (*self._keys, key))

    def __await__(self) -> Generator[object, None, Text]:
        return self._text().__await__()

    async def _text(self) -> Text:
        text = await self._read()
        for key in self._keys:
            text = Text(text[key])
        return text

    @override
    def __repr__(self) -> str:
        return "<job output not read yet: await job.text()>"


class StageOutcome(TypedDict):
    id: str
    command: str
    exit_code: int | None
    timed_out: bool


class _SavedJob(TypedDict):
    id: str
    cell: NotRequired[str | None]
    timeout: NotRequired[float]
    argv: list[str]
    command: str
    exit_code: int | None
    timed_out: bool
    duration: float
    started: float
    service: bool
    traced: bool
    read: bool
    output: dict[str, object]


def _is_saved_job(value: object) -> TypeIs[_SavedJob]:
    if not isinstance(value, dict):
        return False
    argv = value.get("argv")
    output = value.get("output")
    return (
        isinstance(value.get("id"), str)
        and isinstance(value.get("cell"), str | None)
        and isinstance(argv, list)
        and all(isinstance(arg, str) for arg in argv)
        and isinstance(value.get("command"), str)
        and "exit_code" in value
        and isinstance(value["exit_code"], int | None)
        and isinstance(value.get("duration"), int | float)
        and isinstance(value.get("started"), int | float)
        and all(
            isinstance(value.get(key), bool)
            for key in ("timed_out", "service", "traced", "read")
        )
        and isinstance(output, dict)
        and all(isinstance(key, str) for key in output)
    )


class Job(JobOutput):
    """One background program and the process group it owns."""

    _stages_unavailable: bool = False

    def __init__(
        self,
        argv: list[str],
        timeout: float,
        *,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        stdin: Data | Job | None = None,
        traced: bool = True,
        service: bool = False,
        requested_argv: list[str] | None = None,
        hooked: hook.Call | None = None,
    ) -> None:
        self.service = service  # expected to run on; its end is not what we wait for
        self.traced = traced  # a plugin's own job is not the session's to list
        self.source: Job | None = (
            stdin if isinstance(stdin, Job) else None
        )  # whose output is our stdin
        self.feed = (
            self.source._reader()  # noqa: SLF001  # same-class pipeline handoff
            if self.source is not None
            else None
        )
        self.outlet = Outlet()
        self.id: str = secrets.token_hex(16)
        self.requested_argv = list(argv if requested_argv is None else requested_argv)
        self.requested_command = shlex.join(self.requested_argv)
        self._routed = requested_argv is not None and argv != requested_argv
        self._executed_argv = list(argv)
        self.argv: list[str] = list(self.requested_argv)
        self.command: str = self.requested_command
        self.process: Command | None = None
        self.group: albedo_proc.Group | None = None
        self.exit_code: int | None = None
        self.timed_out: bool = False
        self.timeout = timeout
        self.cell = (
            _STATE.current_cell() if _STATE.current_cell else None
        )  # the cell that started it
        self._hooked: hook.Call | None = hooked  # set by run()
        self.started: float = loop.time()
        self.duration: float | None = None  # seconds it ran, once it ended
        self.termination: albedo_proc.Termination | None = None
        self.capture: OutputCapture = capture_factory(self.id)
        self.ending: asyncio.Task[albedo_proc.Termination] | None = None
        self._awaited = False  # an await returned this job; its result reached them
        self._waiters = 0  # awaits still waiting; one cut short leaves the wake owed
        self._read = False  # the finished result was read; no wake is owed
        self._remote = os.environ.get("ALBEDO_REMOTE_TARGET") or None
        self._starting = (
            False  # the OS spawn began; from then on it must finish, not be cancelled
        )
        if watch_output is not None:
            watch_output(self.id, self._mark_read)
        self._done = albedo_trace.note("run", self.command) if traced else None
        data = None if isinstance(stdin, Job) else stdin
        with albedo_trace.unobserved():  # the cell ran argv, not the wrapper around it
            self.spawning = supervising(self._launch(cwd, env, data, self.feed))
        self.task: asyncio.Future[Job] = supervising(self._run(timeout))
        self.task.add_done_callback(self._cancelled)
        active[self.id] = self
        jobs[self.id] = self

    async def _launch(
        self,
        cwd: str | None,
        env: dict[str, str] | None,
        stdin: Data | None,
        feed: Feed | None,
    ) -> Command:
        self._starting = True
        return await spawn(
            self._executed_argv,
            self.capture,
            cwd=cwd,
            env=env,
            stdin=stdin,
            outlet=self.outlet,
            feed=feed,
        )

    def _reader(self) -> Feed:
        """A feed of this job's output for another job's stdin: what it wrote
        so far, then the rest as it comes. Piping it retires its own wake; the
        reader's notice names the pipeline."""
        if self._routed:
            if self._starting:
                raise RuntimeError(
                    "cannot pipe output after launch: attach the pipe before launch"
                )
            # Dataflow producers must emit original bytes, never RTK summaries.
            self._executed_argv = list(self.argv)
            self._routed = False
        replayable = len(self.capture.data)
        if self.capture.seen > replayable:
            retained = self.capture.retained
            recovery = (
                (
                    "All output written so far is retained. Once the job finishes, "
                    "use saved_path = await job.save(path), then pass the filename "
                    "to a program on the same host."
                )
                if retained == self.capture.seen
                else (
                    f"Only {retained} of {self.capture.seen} output bytes are retained."
                )
            )
            raise ValueError(
                f"job {self.id} exceeded the pipe replay limit "
                f"({replayable} bytes in memory). "
                f"{recovery} To stream from the start, attach the pipe in the same "
                "expression: run(...).pipe(...)."
            )
        feed = Feed(self, bytes(self.capture.data))
        self.outlet.feeds.append(feed)
        if self.outlet.closed:
            feed.end()
        self._read = True
        return feed

    def pipe(
        self,
        program: object,
        *args: object,
        cwd: str | os.PathLike[str] | None = None,
        env: dict[str, object] | None = None,
        timeout: float | None = None,
    ) -> Job:
        """Start a program reading this job's output, like a shell `|`:
        run("git", "log").pipe("rg", "fix"). Returns the reader's handle,
        which keeps this job's timeout unless given its own. Await
        stage_outcomes() on the returned handle to check every stage."""
        timeout = self.timeout if timeout is None else timeout
        return run(program, *args, cwd=cwd, env=env, stdin=self, timeout=timeout)

    @property
    @override
    def pipeline(self) -> str:
        """The command line this job ends, with every job piped into it."""
        return (
            f"{self.source.pipeline} | {self.command}"
            if self.source is not None
            else self.command
        )

    async def stage_outcomes(self) -> list[StageOutcome]:
        """Wait for every stage and return its status, first producer to last reader.

        Each entry has id, command, exit_code (None if unavailable), and
        timed_out. Nonzero exits and timeouts are reported, not raised.
        Unlike an ordinary await or text(), this waits on upstream jobs too.
        Cancelling the wait does not stop the pipeline. Restored jobs do not
        keep stage history and raise LookupError.
        """
        upstream: list[Job] = []
        source = self.source
        while source is not None:
            upstream.append(source)
            source = source.source
        upstream.reverse()
        stages = (*upstream, self)
        if any(
            job._stages_unavailable  # noqa: SLF001  # same-class pipeline stages
            for job in stages
        ):
            raise LookupError(
                "pipeline stage history is unavailable after kernel release"
            )
        await self._wait(upstream=upstream)
        return [
            StageOutcome(
                id=job.id,
                command=job.command,
                exit_code=job.exit_code,
                timed_out=job.timed_out,
            )
            for job in stages
        ]

    def claim(self) -> albedo_proc.Group | None:
        """The group this job owns, derived again when a late spawn beat the
        assignment."""
        if self.group is None and self.process is not None:
            self.group = albedo_proc.Group(
                self.process.pid, albedo_proc.leader_token(self.process.pid)
            )
            send(
                {
                    "type": "job_start",
                    "id": self.id,
                    "pid": self.process.pid,
                    "pgid": self.group.pgid,
                    "leader": self.group.leader,
                    "command": self.pipeline[:4096],
                    "service": self.service,
                    **({"cell": self.cell} if self.cell is not None else {}),
                }
            )
        return self.group

    def _cancelled(self, task: asyncio.Task[Job]) -> None:
        if task.cancelled():
            # Cancellation before _run starts skips its finally block.
            supervising(self._stop())

    async def _spawn(self) -> Command:
        process = await asyncio.shield(self.spawning)
        self.process = process
        self.claim()
        return process

    async def _finalize_run(self, timeout: float) -> None:  # noqa: ASYNC109
        self.outlet.close()
        if self.feed is not None and self.feed.pipe is None:
            self.feed.lost()  # never started, so never read
        ending = await self._stop(exited=self.exit_code is not None)
        if self.exit_code is None and self.process is not None:
            self.exit_code = await self._status(self.process)
        if self.process is not None and ending.gone:
            self.process.transport.close()
        self.duration = loop.time() - self.started
        if self.timed_out:
            self.capture.write(
                f"\n[deadline exceeded after {timeout:g}s; {ending.report()}]\n"
            )
        elif not ending.gone:
            self.capture.write(f"\n[cleanup failed: {ending.report()}]\n")
        if self._done is not None:
            self._done(ok=self.exit_code == 0 and not self.timed_out)
        if self._hooked is not None:
            self.capture.write(
                await hook.job_ended(
                    self._hooked, self.exit_code, timed_out=self.timed_out
                )
            )
        send(
            {
                "type": "job",
                "id": self.id,
                "exit_code": self.exit_code,
                "timed_out": self.timed_out,
                "cleanup": ending.as_json(),
            }
        )
        self.capture.finish()
        release(self)
        self._owe_unread()

    async def _run(self, timeout: float) -> Job:  # noqa: ASYNC109
        try:
            process = self.process = await self._spawn()
            await asyncio.wait_for(asyncio.shield(process.exited), timeout)
            self.exit_code = await self._drain(process)
        except TimeoutError:
            self.timed_out = True
        except asyncio.CancelledError:
            pass
        except Exception as error:  # noqa: BLE001  # record spawn/runtime failure in capture
            self.capture.write(f"{type(error).__name__}: {error}\n")
        finally:
            await self._finalize_run(timeout)
        return self

    async def _drain(self, process: Command) -> int:
        """Read output while the command runs; a descendant holding the pipe
        does not extend it."""
        code = await asyncio.shield(process.exited)
        await asyncio.wait({process.drained}, timeout=COMPLETION_GRACE)
        return code

    async def _status(self, process: Command, window: float = 1.0) -> int | None:
        """The command's exit status after its group is gone; bounded, never assumed."""
        try:
            return await asyncio.wait_for(asyncio.shield(process.exited), window)
        except TimeoutError:
            return process.returncode

    def __await__(self) -> Generator[object, None, Job]:
        return self._wait().__await__()

    async def _wait(self, *, upstream: Sequence[Job] = ()) -> Job:
        """Wait for the job. An await cut short (an interrupted cell, a
        wait_for deadline) never delivered the result and did not stop the
        job, so the cell says so, and the job still wakes the session when it
        ends."""
        self._waiters += 1
        try:
            # The upstream jobs already run concurrently. They owe no wakes:
            # attaching each reader marked its source as read.
            for job in upstream:
                await asyncio.shield(job.task)
            await asyncio.shield(self.task)
            self._awaited = True
            notices.poke()
        except KeyboardInterrupt, asyncio.CancelledError:
            if self.traced and not self.task.done():
                print(
                    f"\n[job {self.id} is still running: {self._facts()['command']}. "
                    "the interrupted await did not stop it, and it wakes the session "
                    f"when it ends; jobs[{self.id!r}] reaches it, "
                    f"await jobs[{self.id!r}].stop() ends it]"
                )
            raise
        finally:
            self._waiters -= 1
            if self.task.done():
                self._owe_unread()
        return self

    def poll(self) -> int | None:
        if self.exit_code is not None:
            self._read = True
        return self.exit_code

    def text(self, *, check: bool = True) -> PendingText:
        """Wait for the job and return its whole output as plain text: escape
        codes dropped, a redrawn line at its last draw. A job that exits
        nonzero or times out raises JobFailed with its last lines, unless
        check=False. A slice taken before the await applies to the text, so
        `await job.text()[-2000:]` is its last 2000 characters."""
        return PendingText(lambda: self._text(check=check))

    async def _text(self, *, check: bool) -> Text:
        await self
        output = plain(self.read())
        if check and (self.exit_code != 0 or self.timed_out):
            raise JobFailed(self, output)
        return Text(output)

    @staticmethod
    def _matches_wait_pattern(line: str, pattern: str | re.Pattern[str]) -> bool:
        if isinstance(pattern, re.Pattern):
            return pattern.search(line) is not None
        return str(pattern) in line

    @classmethod
    def _find_matching_line(
        cls, lines: list[str], carry: str, pattern: str | re.Pattern[str]
    ) -> Text | None:
        # The line still being written counts too: a prompt has no newline.
        for line in (*lines, carry):
            shown = plain(line)
            if cls._matches_wait_pattern(shown, pattern):
                return Text(shown)
        return None

    async def wait_for(
        self,
        pattern: str | re.Pattern[str],
        timeout: float = 60,  # noqa: ASYNC109
    ) -> Text:
        """Wait until a line of output contains `pattern` (text, or a compiled
        regex) and return that line; output already written counts. Raises
        TimeoutError after `timeout` seconds, and JobFailed when the job ends
        without it. Neither stops the job."""
        check_timeout(timeout)
        deadline = loop.time() + timeout
        scanned, carry = 0, ""
        while True:
            finished = self.task.done()
            previous = scanned
            try:
                _, scanned, chunk = read_window(
                    self.capture, scanned, OUTPUT_PREVIEW, finished=finished
                )
            except LookupError:
                # Past retention: carry on from what is still kept.
                scanned, carry = self.capture.seen - len(self.capture.tail()), ""
                continue
            *lines, carry = (carry + chunk).split("\n")
            matched = self._find_matching_line(lines, carry, pattern)
            if matched is not None:
                return matched
            if scanned < self.capture.seen and scanned > previous:
                continue
            if finished:
                # The caller learns the job ended, with its last lines: read.
                self._read = True
                raise JobFailed(self, self._plain_tail(), waiting=pattern)
            if loop.time() >= deadline:
                raise TimeoutError(
                    f"{self.pipeline} printed no {_shown(pattern)} in {timeout:g}s; "
                    f"it is still running. Its last lines:\n{_last(self._plain_tail())}"
                )
            await asyncio.sleep(WAIT_POLL)

    def _plain_tail(self) -> str:
        return plain(self.capture.tail().decode("utf-8", errors="replace"))

    @property
    def returncode(self) -> int | None:
        """`exit_code` under subprocess's name; both spellings answer."""
        return self.poll()

    def _mark_read(self) -> None:
        """output.read reached this job's channel; a finished result is read."""
        if self.exit_code is not None:
            self._read = True

    @property
    def _unreported(self) -> bool:
        """Finished, and its result has reached no one yet."""
        return not self._read and not self._awaited and not self._waiters

    def _owe_unread(self) -> None:
        """Queue the finished job's wake unless its result reached someone."""
        if host is not None and self._unreported:
            owe(self)

    @override
    def _satisfied(self) -> None:
        notices.poke()

    def _facts(self) -> dict[str, object]:
        """What a wake notice says about this job."""
        command = self.pipeline[:NOTICE_COMMAND_CAP] + (
            "..." if len(self.pipeline) > NOTICE_COMMAND_CAP else ""
        )
        outcome = (
            "timed out"
            if self.timed_out
            else f"exit_code={self.exit_code}"
            if self.exit_code is not None
            else "exit status unknown"
        )
        seconds = (
            f"ran {self.duration:.1f}s"
            if self.duration is not None
            else "unknown duration"
        )
        return {
            "id": self.id,
            "command": command,
            "where": f" on {self._remote}" if self._remote else "",
            "summary": f"{outcome}, {seconds}",
            "exit_code": self.exit_code,
            "timed_out": self.timed_out,
            "duration": self.duration,
            "host": self._remote,
        }

    async def stop(self) -> albedo_proc.Termination:
        """End the job's process group. A failed attempt stays retryable."""
        self._read = True  # an explicit stop is its own report; no wake is owed
        ending = await self._stop()
        if ending.gone and not self.task.done():
            with contextlib.suppress(  # noqa: AL010  # caller gets ending from _stop()
                Exception, asyncio.CancelledError
            ):
                await asyncio.shield(self.task)
        return ending

    async def _stop(self, *, exited: bool = False) -> albedo_proc.Termination:
        """End the group; once the command `exited` on its own, what a process
        that left the group still parents stays with that process."""
        if self.termination is not None and self.termination.gone:
            return self.termination
        if self.ending is None or self.ending.done():
            if self.process is None and not self._starting:
                self.spawning.cancel()
            self.ending = supervising(self._end_process_group(exited=exited))
        return await asyncio.shield(self.ending)

    async def _end_process_group(self, *, exited: bool) -> albedo_proc.Termination:
        process = self.process
        try:
            if process is None:
                process = await self._spawn()
        except (Exception, asyncio.CancelledError) as error:  # noqa: BLE001
            ending = albedo_proc.Termination(
                None, (), gone=True, failures=(f"spawn failed: {error}",)
            )
        else:
            group = self.claim()
            ending = (
                await albedo_proc.end(group, leave_adopted=exited)
                if group is not None
                else albedo_proc.Termination(
                    None, (), gone=True, failures=("process never started",)
                )
            )
        self.termination = ending
        release(self)
        if self.task.done():
            send(
                {
                    "type": "job",
                    "id": self.id,
                    "exit_code": process.returncode if process is not None else None,
                    "timed_out": self.timed_out,
                    "cleanup": ending.as_json(),
                }
            )
        return ending

    @override
    def __repr__(self) -> str:
        return (
            f"Job(id={self.id!r}, exit_code={self.exit_code!r}, "
            f"timed_out={self.timed_out!r}, duration={self.duration!r}, "
            f"bytes={self.capture.seen})"
        )

    def _saved(self) -> _SavedJob | None:
        """A finished job as a later kernel restores it, or None when its
        output cannot be kept."""
        # Older capture implementations may not support snapshotting.
        persist = getattr(self.capture, "persist", None)
        output = persist() if callable(persist) else None
        if not isinstance(output, dict) or self.duration is None:
            return None
        return {
            "id": self.id,
            "cell": self.cell,
            "argv": self.argv,
            "command": self.command,
            "exit_code": self.exit_code,
            "timed_out": self.timed_out,
            "duration": self.duration,
            "started": time.time() - (loop.time() - self.started),
            "service": self.service,
            "traced": self.traced,
            "read": self._read,
            "output": output,
            "timeout": self.timeout,
        }

    def _init_restored(self, saved: _SavedJob, capture: OutputCapture) -> None:
        self.service, self.traced = saved["service"], saved["traced"]
        self.source, self.feed, self.outlet = None, None, Outlet()
        self._stages_unavailable = True
        self.outlet.close()
        self.id, self.capture = saved["id"], capture
        self.cell = saved.get("cell")
        self.argv, self.command = list(saved["argv"]), saved["command"]
        # Nothing is left to route: the process went with the old kernel.
        self.requested_argv = list(self.argv)
        self.requested_command, self._executed_argv = self.command, list(self.argv)
        self._routed = False
        self.process, self.group, self._hooked = None, None, None
        self.exit_code = saved["exit_code"]
        self.timed_out = saved["timed_out"]
        self.timeout = float(saved.get("timeout", 300))
        self.duration = float(saved["duration"])
        self.started = loop.time() - (time.time() - float(saved["started"]))
        self.termination = albedo_proc.Termination(None, (), gone=True)
        self.ending, self._done, self._remote = None, None, None
        self._awaited, self._waiters, self._starting = True, 0, False
        self._read = saved["read"]
        self.task = loop.create_future()
        self.task.set_result(self)

    @classmethod
    def _restored(cls, saved: _SavedJob, capture: OutputCapture) -> Job:
        """A finished job from before the kernel was released: how it ended,
        with its output read back from disk."""
        job = cls.__new__(cls)
        job._init_restored(saved, capture)  # noqa: SLF001  # same-class factory
        return job

    @override
    def __reduce__(
        self,
    ) -> tuple[
        Callable[[str, str, int | None, bool, float | None], Job | EndedJob],
        tuple[str, str, int | None, bool, float | None],
    ]:
        # Saved kernel state keeps a variable holding a job: in this kernel it
        # resolves to the live handle, after a restart to how the job ended.
        return _revive, (
            self.id,
            self.pipeline,
            self.exit_code,
            self.timed_out,
            self.duration,
        )


def _revive(
    id: str,
    command: str,
    exit_code: int | None,
    timed_out: bool,  # noqa: FBT001  # pickle __reduce__ passes args positionally
    duration: float | None,
) -> Job | EndedJob:
    job = jobs.get(id)
    return (
        job
        if job is not None
        else EndedJob(id, command, exit_code, timed_out=timed_out, duration=duration)
    )


class EndedJob:
    """A job handle restored after the kernel restarted: what ran and how it
    ended. The process and its output went with the old kernel."""

    def __init__(
        self,
        id: str,
        command: str,
        exit_code: int | None,
        *,
        timed_out: bool,
        duration: float | None,
    ) -> None:
        self.id = id
        self.command = command
        self.exit_code = exit_code
        self.timed_out = timed_out
        self.duration = duration

    def poll(self) -> int | None:
        return self.exit_code

    @property
    def returncode(self) -> int | None:
        return self.exit_code

    def _gone(self, *_args: object, **_kwargs: object) -> NoReturn:
        raise LookupError(
            f"job {self.id} ran in a kernel that has since restarted; its output went "
            f"with it (exit_code={self.exit_code!r}). Run it again to read output."
        )

    tail = head = read = save = _gone

    @override
    def __repr__(self) -> str:
        return (
            f"EndedJob(id={self.id!r}, exit_code={self.exit_code!r}, "
            f"timed_out={self.timed_out!r}, duration={self.duration!r})"
        )


def supervising[Result](
    coroutine: Coroutine[object, object, Result],
) -> asyncio.Task[Result]:
    """A task of the job's own supervision. The cell's context reaches it, but
    the cell's interrupt does not: it would end the job instead of the await."""
    context = contextvars.copy_context()
    context.run(albedo_proc.SUPERVISING.set, True)  # noqa: FBT003  # ContextVar.set is positional-only
    return loop.create_task(coroutine, context=context)


def release(job: Job) -> None:
    """Retire active work only when its group is gone."""
    if (
        job.termination is None
        or not job.termination.gone
        or active.pop(job.id, None) is None
    ):
        return
    retained.pop(job.id, None)
    retained[job.id] = job
    trim_retained()


def trim_retained() -> None:
    while len(retained) > RETAINED_LIMIT:
        _, evicted = retained.popitem(last=False)
        if jobs.get(evicted.id) is evicted:
            del jobs[evicted.id]


def save_jobs(path: str) -> list[_SavedJob]:
    """The finished jobs, oldest first, and beside the state at `path` the
    listing the daemon serves while no kernel is attached (robot-docs/kernel.md)."""
    book, unsaved = [], []
    for job in retained.values():
        saved = job._saved()  # noqa: SLF001  # internal Job persistence
        if saved is None:
            unsaved.append(f"job {job.id}")
        else:
            book.append(saved)
    listing = []
    for saved in book:
        if not saved["traced"]:
            continue
        job = retained[saved["id"]]
        output = saved["output"]
        tail = output["tail"]
        listing.append(
            job_record(job)
            | {
                "spill": output["spill"],
                "spilled": output["spilled"],
                "tail": base64.b64encode(tail).decode()
                if isinstance(tail, bytes)
                else None,
            }
        )
    listing.reverse()  # newest first, as job_list answers
    sidecar = Path(path + ".jobs.json")
    # The first save of a home runs before the state file's own directory exists.
    sidecar.parent.mkdir(exist_ok=True, parents=True)
    fd, temporary = tempfile.mkstemp(dir=sidecar.parent, prefix=".jobs.")
    try:
        with os.fdopen(fd, "w") as file:
            json.dump({"jobs": listing[:MAX_LISTED]}, file)
        Path(temporary).replace(sidecar)
    except BaseException:
        with contextlib.suppress(OSError):
            Path(temporary).unlink()
        raise
    if unsaved:
        raise PartialSave(book, unsaved)
    return book


def restore_jobs(book: object, captures: Mapping[str, OutputCapture]) -> None:
    missing = []
    if not isinstance(book, list):
        raise TypeError("invalid saved job book")
    for saved in book:
        if not _is_saved_job(saved):
            raise ValueError("invalid saved job record")
        id = saved["id"]
        if id in jobs:
            continue
        output = saved["output"]
        capture = captures.get(id) or albedo_capture.Capture.revive(output)
        spill = output.get("spill")
        if isinstance(spill, str) and not Path(spill).exists():
            missing.append(id)
            continue
        job = Job._restored(saved, capture)  # noqa: SLF001  # internal Job restore
        jobs[id] = retained[id] = job
    trim_retained()
    if missing:
        raise OSError(f"retained output missing for jobs {', '.join(missing)}")


def job_record(job: Job) -> dict[str, object]:
    """What the daemon lists of one job, with wall-clock times in milliseconds."""
    begun = (time.time() - loop.time() + job.started) * 1000
    return {
        "id": job.id,
        "command": job.command[:4096],
        "state": "running" if job.duration is None else "exited",
        "exit_code": job.exit_code,
        "timed_out": job.timed_out,
        "service": job.service,
        "kind": "command",
        "parent_id": job.cell,
        "started_at": int(begun),
        "ended_at": None if job.duration is None else int(begun + job.duration * 1000),
        "bytes": job.capture.seen,
    }


def view_jobs(request: dict[str, object]) -> dict[str, object] | None:
    """The daemon's `job_list` and `job_read`. Reading here is not reading the job:
    watching a job's output must not withdraw the wake its result is owed."""
    if request["type"] == "job_list":
        shown = sorted(
            (job for job in jobs.values() if job.traced),
            key=lambda job: job.started,
            reverse=True,
        )
        return {"ok": True, "jobs": [job_record(job) for job in shown[:MAX_LISTED]]}
    job_id = request["job"]
    job = jobs.get(job_id) if isinstance(job_id, str) else None
    if job is None or not job.traced:
        return None
    offset, limit = request.get("offset"), request["limit"]
    assert isinstance(limit, int)
    if offset is not None:
        assert isinstance(offset, int)
    start, end, text = read_window(
        job.capture,
        offset,
        limit,
        finished=job.duration is not None,
    )
    return {
        "ok": True,
        "job": job_record(job),
        "offset": start,
        "next_offset": end,
        "text": text,
    }


def forget(job: Job) -> None:
    """Drop a finished job a plugin ran for its own purposes: it leaves `jobs`
    and the retained output channels, so internal work never shows up beside,
    or crowds out, the model's own jobs and cells."""
    if jobs.get(job.id) is job:
        del jobs[job.id]
    retained.pop(job.id, None)
    if forget_output is not None:
        forget_output(job.id)


def owe(job: Job) -> None:
    """Queue a finished job's wake. One announcer carries every owed result,
    so jobs that finish during a turn wake the session once, not once each."""
    owed[job.id] = job
    if _STATE.announcer is None or _STATE.announcer.done():
        _STATE.announcer = loop.create_task(_announce())


def _prune_reported_owed() -> None:
    reported = [
        job
        for job in owed.values()
        if not job._unreported  # noqa: SLF001  # internal Job notice state
    ]
    for job in reported:
        del owed[job.id]


async def _deliver_notice_batch(
    batch: list[Job], key: str
) -> tuple[Host | None, str | None]:
    while True:
        notify = host
        if notify is None:
            return None, None
        try:
            await notify(
                "jobs.completed",
                {
                    "key": key,
                    **notice(
                        [
                            job._facts()  # noqa: SLF001  # internal Job notice
                            for job in batch
                        ]
                    ),
                },
            )
        except Exception as error:  # noqa: BLE001  # notice delivery boundary
            # The daemon may have stored it before the call broke off; the
            # same key stores it once.
            if getattr(error, "code", "") in ("not_found", "unknown"):
                await asyncio.sleep(NOTICE_RETRY)
                continue
            for job in batch:
                job.capture.write(f"\n[completion notice not delivered: {error}]\n")
            return notify, None
        return notify, key


async def _announce() -> None:
    """Post a notice for every owed result to the session's inbox.

    Jobs owed together share one notice, which waits there for a running
    turn's next step; `notices` withdraws it once every job it names was read. A read or
    await before it is stored retires that job, which is also the
    creating-cell barrier: a cell that will await its own job suppresses the
    wake before any turn can start.
    """
    while True:
        _prune_reported_owed()
        if not owed or host is None:
            return
        batch = list(owed.values())
        notify, posted = await _deliver_notice_batch(batch, albedo_notices.key())
        if notify is None:
            return
        for job in batch:
            owed.pop(job.id, None)
        notices.watch(
            notify,
            posted,
            lambda batch=batch: (
                not any(
                    job._unreported  # noqa: SLF001  # internal Job notice state
                    for job in batch
                )
            ),
        )


# A job on a remote.connect() host lives in that kernel's `jobs`, not the
# model's, so its notice names the reference rem.run returned instead.
REMOTE_READING = (
    " a job on another host is read with .tail() on the reference rem.run"
    " returned, or await rem.output.read(id) on that connection."
)


def _name(job: dict[str, object]) -> str:
    """How a notice names a job: its `jobs` entry here, or a remote job's id."""
    return repr(job["id"]) if job["host"] else f"jobs[{job['id']!r}]"


def notice(facts: list[dict[str, object]]) -> dict[str, object]:
    """The wake turn's display text, model text, and the facts behind both."""
    advice = f" {albedo_notices.IDLE}</system-note>"
    if len(facts) == 1:
        [job] = facts
        reading = (
            f" read its output with .tail() or await rem.output.read({job['id']!r})."
            if job["host"]
            else (
                f" read its output with jobs[{job['id']!r}].tail() "
                f"or output.read({job['id']!r})."
            )
        )
        text = (
            "<system-note>a background job finished"
            f"{job['where']} ({job['summary']}): {job['command']}." + reading + advice
        )
    else:
        listed = "; ".join(
            f"{_name(job)}{job['where']} ({job['summary']}): {job['command']}"
            for job in facts
        )
        remote = any(job["host"] for job in facts)
        text = (
            f"<system-note>{len(facts)} background jobs finished: {listed}."
            " read output with jobs[id].tail() or output.read(id)."
            + (REMOTE_READING if remote else "")
            + advice
        )
    display = "\n".join(
        f"job finished{job['where']} ({job['summary']}): {job['command']}"
        for job in facts
    )
    return {"display": display, "text": text, "jobs": facts}


def on_prepare_environment(refresh: Callable[[], None]) -> None:
    """Register during plugin setup, before run() merges env or looks up PATH."""
    _STATE.environment_hooks.append(refresh)


def register_shim(shim: run_shims.Shim) -> None:
    """Register a wrapper during plugin setup. Jobs resolve it after merging env."""
    _STATE.shims.append(shim)


def run(
    program: object,
    *args: object,
    cwd: str | os.PathLike[str] | None = None,
    env: dict[str, object] | None = None,
    stdin: Data | Job | None = None,
    timeout: float = 300,
    service: bool = False,
) -> Job:
    """Start one program, without a shell, and return its handle immediately:
    run("go", "test", "./...", cwd="cli"). It starts at once, at low priority.
    The timeout, in seconds and at most a day, counts wall time after the
    program starts.

    argv/command identify the requested program. Attach pipes before launch
    to preserve dataflow; attaching a pipe after launch may fail.

    `env` adds to the kernel's environment. `stdin` is text or bytes to feed
    the program, a path to read, or another job, whose output streams in like
    a shell pipe (job.pipe(...) says the same). stderr joins stdout.

    Output stays on the handle: job.tail(lines=20) and job.head(lines=20) for
    its ends, output.read(job.id) for the retained whole. Jobs survive cell
    completion and each owns its process group. Only unfinished work counts
    against the concurrent quota; finished handles stay usable in `jobs` until
    newer ones displace them.

    A job that finishes with its result unread wakes the session by itself, so
    polling or trailing a handle is optional: leave it in a variable, end the
    cell, and the wake names the job when it lands. Awaiting the job, reading
    its result, or stopping it first means no wake.

    Pass service=True for a program that is meant to keep running (a dev
    server, a file watcher): you are not waiting for it to finish, so it
    does not keep your prompt cache warm while you are idle.
    """
    check_timeout(timeout)
    if not (stdin is None or isinstance(stdin, (str, bytes, os.PathLike, Job))):
        raise TypeError(
            "stdin is text, bytes, a path, or a job on this kernel, "
            f"not {type(stdin).__name__}"
        )
    argv = run_shell.words((program, *args))
    script = albedo_shell.shell_script(argv)
    if script is not None:
        raise run_shell.refusal(f"`{Path(argv[0]).name} -c`", script=script)
    for refresh in _STATE.environment_hooks:
        refresh()
    environment = run_shims.prepend(
        None
        if env is None
        else {**os.environ, **{str(k): str(v) for k, v in env.items()}},
        _STATE.shims,
    )
    directory = None if cwd is None else os.fsdecode(cwd)
    if os.sep not in argv[0]:
        found = shutil.which(argv[0], path=(environment or os.environ).get("PATH"))
        if found is None:
            if any(char.isspace() for char in argv[0]):
                raise run_shell.refusal(
                    "a whole command line as the program", script=argv[0]
                )
            raise FileNotFoundError(f"{argv[0]}: no such program on PATH")
    line = shlex.join(argv)
    hooked = hook.before("run", {"command": line})
    command = hooked.arguments.get("command")
    if isinstance(command, str) and command != line:
        argv = shlex.split(command)
    return _start_routed(
        argv,
        timeout,
        cwd=directory,
        env=environment,
        stdin=stdin,
        service=service,
        hooked=hooked,
    )


def _start_routed(
    argv: list[str],
    timeout: float,
    *,
    cwd: str | None,
    env: dict[str, str] | None,
    stdin: Data | Job | None,
    service: bool,
    hooked: hook.Call,
) -> Job:
    """run()'s job, with supported commands routed through RTK."""
    try:
        executed = albedo_rtk.route(argv, env, stdin=stdin is not None)
        return start(
            executed,
            timeout,
            cwd=cwd,
            env=env,
            stdin=stdin,
            service=service,
            requested_argv=argv,
            hooked=hooked,
        )
    except Exception as error:
        # Routing can refuse after the hooks saw the call; they hear how it ended.
        hook.after(hooked, f"{type(error).__name__}: {error}")
        raise


def start(
    argv: list[str],
    timeout: float,
    *,
    cwd: str | None = None,
    env: dict[str, str] | None = None,
    stdin: Data | Job | None = None,
    traced: bool = True,
    service: bool = False,
    requested_argv: list[str] | None = None,
    hooked: hook.Call | None = None,
) -> Job:
    """A job for argv as given, for run() and for plugins' own supervised work."""
    if len(active) >= ACTIVE_LIMIT:
        raise RuntimeError(f"{ACTIVE_LIMIT} jobs are active; await or stop one first")
    return Job(
        argv,
        timeout,
        cwd=cwd,
        env=env,
        stdin=stdin,
        traced=traced,
        service=service,
        requested_argv=requested_argv,
        hooked=hooked,
    )


async def close() -> None:
    """Kernel shutdown: end every live group inside one shared deadline."""
    owned = list(active.values())
    # Never spawn a pending command just to shut it down. In-flight OS spawns,
    # however, must finish transferring ownership before the shared ladder.
    for job in owned:
        if not job._starting:  # noqa: SLF001  # internal Job spawn state
            job.spawning.cancel()
    await asyncio.gather(
        *(
            job._spawn()  # noqa: SLF001  # internal Job spawn handoff
            for job in owned
            if job.process is None
        ),
        return_exceptions=True,
    )
    live = [(job, group) for job in owned if (group := job.claim()) is not None]
    if not live:
        return
    endings = await albedo_proc.terminate(
        [group for _, group in live], SHUTDOWN_TERM, SHUTDOWN_KILL
    )
    for (job, _), ending in zip(live, endings, strict=True):
        job.termination = ending
        release(job)
    failures = [ending.report() for ending in endings if not ending.gone]
    if failures:
        send({"type": "cleanup", "module": "run", "failures": failures})


def cell_jobs(cell: str) -> list[tuple[str, str]]:
    """The jobs `cell` started that still run, services aside: they are meant to."""
    return [
        (job.id, job.pipeline)
        for job in active.values()
        if job.cell == cell and job.duration is None and job.traced and not job.service
    ]


async def _local_job_groups() -> dict[str, int]:
    pending = [
        job._spawn()  # noqa: SLF001  # internal Job spawn handoff
        for job in list(active.values())
        if job.process is None
    ]
    await asyncio.gather(*pending, return_exceptions=True)
    return {job.id: group.pgid for job in active.values() if (group := job.claim())}


def setup(api: PythonApi) -> dict[str, object]:
    global loop, capture_factory, preview_limit, jobs, active, retained, send
    global host, watch_output, forget_output
    loop, capture_factory, preview_limit, send = (
        api.loop,
        api.capture,
        api.preview,
        api.send,
    )
    host, watch_output, forget_output = api.host, api.watch_output, api.forget_output
    albedo_shell.on_spawn_refused(
        run_shell.refusal, sleep_hint="run() for programs or "
    )
    _STATE.current_cell = api.cell

    async def stop_local_job(job_id: str) -> dict[str, object] | None:
        job = jobs.get(job_id)
        if job is None:
            return None
        ending = await job.stop()
        return {"ok": True} if ending.gone else {"ok": False, "error": ending.report()}

    jobs, active, retained = {}, {}, OrderedDict()
    albedo_resources.local_job_groups = _local_job_groups
    api.background_handle(Job)
    if api.on_state is not None:
        api.on_state("run", save_jobs, restore_jobs)
    api.on_shutdown(close)
    if api.on_stop_job is not None:
        api.on_stop_job(stop_local_job)
    if api.on_job_view is not None:
        api.on_job_view(view_jobs)
    if api.on_cell_jobs is not None:
        api.on_cell_jobs(cell_jobs)
    return {"run": run, "jobs": jobs}
