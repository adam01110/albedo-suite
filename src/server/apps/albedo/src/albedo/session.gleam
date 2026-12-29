//// Session messages, client calls, and registration of live actors.

import albedo/agent/model_loop/history_prefix
import albedo/agent/model_loop/loop
import albedo/assembly/acp/acp
import albedo/assembly/acp/acp_session
import albedo/assembly/composition/selection
import albedo/generated/sql/records/commands/shell_commands_sql
import albedo/kernel as python
import albedo/kernel/commands/tool_progress as tool_progress_state
import albedo/observation/active_output
import albedo/observation/context_snapshot
import albedo/observation/events as view
import albedo/observation/session_activity
import albedo/platform/bus/bus
import albedo/platform/refusal.{type Refusal}
import albedo/records/commands/shell_commands
import albedo/records/history/conversation
import albedo/records/history/history
import albedo/records/history/queued_switch
import albedo/records/side_question
import albedo/records/storage/inbox
import albedo/records/storage/mail
import albedo/records/storage/operations
import albedo/records/storage/requests
import albedo/records/storage/sessions/family
import albedo/records/storage/sessions/session_configuration
import albedo/records/storage/sessions/session_workspace
import albedo/records/storage/submission.{type Submission, Submission} as submitted
import albedo/records/transfer/moves
import albedo/records/turn
import albedo/records/usage/usage
import albedo/runtime
import albedo/runtime/services/command_state
import albedo/runtime/services/session_control
import albedo/runtime/state as runtime_state
import albedo/session/history/session_namespace
import albedo/session/history/session_provider
import albedo/session/routing/session_extensions
import albedo/session/session_state
import albedo/session/turns/session_admission
import albedo/session/turns/session_kernel_ops
import albedo/session/turns/session_shared
import albedo/session/turns/session_side_question
import albedo/session/work/session_run
import albedo_clock
import albedo_model as types
import albedo_process/actor_call
import albedo_process/registry.{type Registry}
import albedo_sdk/auth_accounts
import albedo_sdk/command
import albedo_sdk/compaction
import albedo_sdk/extension
import albedo_sdk/family as families
import albedo_sdk/session_control as agents
import albedo_sdk/storage
import albedo_sdk/store
import albedo_sdk/transcript
import albedo_wire/sessions as wire_sessions
import gleam/bool
import gleam/erlang/atom
import gleam/erlang/process.{type Subject}
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import sqlight

const continue_prompt =
  "<system-notice>
continue your unfinished task, by resuming the most recent intent.
if interrupted mid-step, just pick it back up from where it stopped.
never pause to summarize progress, re-confirm the plan, or ask whether to proceed.
just continue.
</system-notice>"

/// How long a hold on a person's waiting message lasts unless they ask again.
pub const hold_ms = 30_000

/// How long a client's read of a session waits for the actor to answer.
pub const read_timeout_ms = 5000

pub type Session =
  Subject(Message)

/// A replay position belongs to exactly one session actor lifetime.
pub type Cursor {
  Cursor(generation: String, sequence: Int)
}

pub type Page {
  Page(cursor: Cursor, events: List(json.Json), snapshot: Option(Capture))
}

pub type Capture {
  Capture(
    info: conversation.Info,
    cursor: Cursor,
    status: session_activity.Status,
    pending_inputs: List(operations.Pending),
    input_order: Int,
    current_progress: List(tool_progress_state.Snapshot),
    history_high_water: Int,
    usage: Option(usage.Metadata),
    spent: Option(types.Cost),
    kernel: session_namespace.KernelObservation,
    activity: session_activity.Projection,
    created_at: Option(Int),
    activity_at: Option(Int),
    revision: Int,
    family: family.Facts,
    continuation_high_water: Int,
    automatic_name: String,
    configuration: session_configuration.Configuration,
    composition: runtime.CompositionObservation,
    preview: conversation.Preview,
    active_output: List(active_output.Snapshot),
    side_question: Option(side_question.Exchange),
    shell_commands: List(shell_commands.Command),
    pending_switch: Option(queued_switch.PendingSwitch),
  )
}

pub type Summary {
  Summary(
    cursor: Cursor,
    status: session_activity.Status,
    current_progress: List(tool_progress_state.Snapshot),
    activity: session_activity.Projection,
    usage: Option(usage.Metadata),
    spent: Option(types.Cost),
  )
}

/// The live facts a watching client keeps current: no configuration, no
/// history, and no composition read once the stream has published the
/// sidebars. What `GET /sessions/{id}/status` answers.
pub type StatusRead {
  StatusRead(
    id: String,
    cursor: Cursor,
    status: session_activity.Status,
    kernel: session_namespace.KernelObservation,
    usage: Option(usage.Metadata),
    spent: Option(types.Cost),
    cost_usd: Option(Float),
    glances: Option(List(selection.Glance)),
  )
}

pub type InputCancellation {
  Cancelled
  InterruptRequested
  SharedRunning
  NotPending
}

pub type Interruption {
  Interruption(
    run_id: Option(String),
    requested: Bool,
    cancelled_input_ids: List(String),
  )
}

/// What `/kernel restart` stopped: the kernel the session held (None when it
/// held none), its background jobs, and the cells that were still running.
pub type KernelRestart {
  KernelRestart(
    old_kernel_id: Option(String),
    stopped_jobs: List(String),
    ended_cells: List(String),
  )
}

/// What a sweep needs to decide whether this session's kernel can be released.
pub type Report {
  Report(
    running: Bool,
    kernel: Option(Int),
    history_loaded: Bool,
    idle_ms: Int,
    jobs: Int,
  )
}

pub type ModelSelection =
  command.ModelSelection

/// Why waiting inputs could not start a turn.
pub type SubmissionError {
  WorkspaceMissing(String)
  Rejected(String)
}

pub type Message {
  StartShell(String, String, Subject(Result(shell_commands.Command, Refusal)))
  StopShell(String, Subject(Result(shell_commands.Command, Refusal)))
  ShellChanged(shell_commands.Command, Subject(Nil))
  ShellEnded(
    String,
    shell_commands.Status,
    Option(Int),
    Option(String),
    Subject(Result(Nil, String)),
  )
  FlushAttached
  Resume
  /// An idle session started after a daemon restart because it waits on
  /// work that will wake it: its extensions hear its last turn call again.
  Rewarm
  /// Saved profiles were renamed, old name first.
  ChatNameChanged
  RenameProfiles(List(#(String, String)))
  ReadCapture(Subject(Result(Unobserved, Refusal)))
  CaptureIn(Option(sqlight.Connection), Subject(Result(Unobserved, Refusal)))
  ReadSummary(Subject(Summary))
  /// The live facts alone, for a client that keeps its history over the stream.
  ReadStatus(Subject(fn() -> Result(StatusRead, String)))
  /// The kernel's port owner saw its job facts change.
  KernelJobs
  /// A watching client is due a read of the extension sidebars.
  GlancesDue
  GlancesObserved(Result(runtime.CompositionObservation, String))
  /// See `extension.Session.awaited`.
  ReadAwaited(Subject(fn() -> Bool))
  /// The kernel handle, for a read that must wait on it outside the actor.
  ReadKernel(Subject(Option(python.Kernel)))
  /// A commit stored or withdrew a row in this session's inbox
  /// (`mail.register`): clients reread the queue, and a resting session
  /// starts a turn if a waiting row starts one.
  InboxChanged
  /// A move of this session finished; the words name where it went.
  MovedAway(String)
  SwitchModel(
    String,
    String,
    String,
    Option(String),
    Subject(Result(Bool, String)),
  )
  RequestBoundary(String, Subject(Result(loop.Refresh, String)))
  ShakeMedia(List(String), Subject(Result(json.Json, String)))
  ChangeConfiguration(
    session_configuration.Version,
    session_configuration.Patch,
    Option(acp.Digest),
    Subject(Result(Unobserved, Refusal)),
  )
  InterruptCaptured(
    Option(#(Option(String), Int)),
    Subject(Result(Interruption, String)),
  )
  Abort(String)
  DropQueued(List(String), Subject(Result(List(String), String)))
  ArrangeQueue(List(String), Subject(Result(Nil, String)))
  /// Hold a person's waiting message while they edit it, or renew the hold.
  HoldInput(String, Subject(Result(Nil, Refusal)))
  /// The hold on this input reached this deadline without a renewal.
  HoldLapsed(String, Int)
  ReleaseInput(String, Subject(Nil))
  /// Let the running turn end without user-facing output (`turn.quiet`).
  QuietTurn(
    turn: Option(String),
    waits: Bool,
    reply: Subject(Result(Nil, String)),
  )
  /// Put an edited message in place of the waiting one under its id.
  EditInput(Submission, Subject(Result(Nil, Refusal)))
  /// A person's command-routed turn reached the inbox. It is the person acting
  /// again, so it ends a hold that mail, job wakes and notes wait out.
  UserTurnQueued
  CancelInput(
    String,
    Option(acp.Digest),
    Subject(Result(InputCancellation, Refusal)),
  )
  ReadCommands(
    Subject(
      Result(#(List(command.Command(command.Context)), command.Context), String),
    ),
  )
  ReadSelection(Subject(ModelSelection))
  ChangeWorkspace(
    session_workspace.Request,
    Subject(Result(session_workspace.Recorded, session_workspace.ChangeFailure)),
  )
  ApplyWorkspace(Subject(Result(Bool, String)))
  Interrupt(Subject(Bool))
  /// A model switch for this session alone; clients save the default.
  ChangeModel(
    String,
    Option(String),
    Option(String),
    Subject(Result(ModelSelection, String)),
  )
  ReadEffort(Subject(Result(json.Json, String)))
  ReadFast(
    Subject(Result(#(json.Json, session_configuration.Configuration), String)),
  )
  ReadTier(
    Subject(Result(#(json.Json, session_configuration.Configuration), String)),
  )
  ChangeEffort(String, command.Caller, Subject(Result(json.Json, String)))
  ChangeTier(Option(String), command.Caller, Subject(Result(json.Json, String)))
  ReadCompactAt(Subject(Result(wire_sessions.ContextWindow, String)))
  ChangeCompactAt(Option(Int), Subject(Result(json.Json, String)))
  ExtensionChanged(String, Subject(Nil))
  ReadName(Subject(Result(json.Json, String)))
  AskSideQuestion(
    String,
    String,
    Subject(Result(side_question.Exchange, side_question.Refusal)),
  )
  SideQuestionFinished(
    String,
    session_run.Supervised(session_side_question.Answer),
  )
  CancelSideQuestion(
    String,
    Subject(Result(side_question.Exchange, side_question.Refusal)),
  )
  DismissSideQuestion(
    String,
    Bool,
    Subject(Result(side_question.Exchange, side_question.Refusal)),
  )
  ClaimSideContinuation(
    String,
    String,
    Subject(Result(side_question.Promotion, side_question.Refusal)),
  )
  SettleSideContinuation(String, String, Bool)
  GenerateTitle(Subject(Result(Nil, Refusal)))
  TitleFinished(Int, Result(String, String))
  /// The person's name for the session, or None to clear it.
  ChangeName(Option(String), Subject(Result(json.Json, String)))
  /// The model's name for the session.
  SuggestName(String, Subject(Result(json.Json, String)))
  StopJob(String, Subject(Result(Nil, command.StateError)))
  /// Report on the kernel's staleness, or (True) force its swap now.
  UpgradeKernel(Subject(Result(runtime.KernelUpgrade, Refusal)))
  UpgradeCompletion(
    Result(runtime.KernelUpgrade, String),
    Subject(Result(runtime.KernelUpgrade, Refusal)),
  )
  /// `/kernel restart`, by the user (None) or by the named agent that
  /// started this session.
  RestartKernel(Option(String), Subject(Result(KernelRestart, String)))
  /// The runtime stopped the old kernel, or says why it could not.
  KernelRestarted(
    Result(Nil, String),
    KernelRestart,
    Subject(Result(KernelRestart, String)),
  )
  Read(
    Option(Cursor),
    Subject(Result(#(Cursor, List(json.Json), Option(Unobserved)), Refusal)),
  )
  Watch(process.Pid, String, fn() -> Nil)
  Unwatch(process.Pid, String)
  Consumed(process.Pid, String, Cursor, Bool)
  Publish(String, view.Event, Subject(Bool))
  CatalogLoaded
  AgentProgress(String)
  ToolProgressDelta(String, Int, Int, Int, String, String, Subject(Bool))
  ToolProgressRunning(String, Int, Int, Int, String, String, Subject(Bool))
  ToolProgressReset(String, Int, Subject(Nil))
  ToolProgressFinish(String, String, Subject(Nil))
  ProgressFlush(Int)
  /// The frame's held text and thinking deltas are due.
  PublishOutput
  /// A debounced background Python state checkpoint is due.
  CheckpointKernel(Int)
  /// The background Python state checkpoint completed.
  Checkpointed
  /// Apply a persisted pending model switch on reload when idle.
  ApplyPendingSwitch
  /// Retry an interrupted initial title generation after a crash.
  ResumeTitle
  Commit(
    String,
    List(types.Input),
    conversation.Stage,
    Option(Int),
    Option(conversation.ToolIdentity),
    conversation.Follow,
    Subject(Result(List(transcript.Entry), String)),
    Subject(Nil),
  )
  /// The worker's stream broke after it showed output, and the turn goes on
  /// from that output and this note.
  Salvage(
    String,
    String,
    Subject(Result(List(transcript.Entry), String)),
    Subject(Nil),
  )
  /// A write `write_then` queued has committed; this goes on from it.
  Landed(fn(State) -> State)
  RecordContext(String, context_snapshot.Snapshot, Bool, Subject(Nil))
  ReportPin(String, Option(Int), Subject(Nil))
  /// What a run that read its whole history leaves the next turn to hold in
  /// place of the rows its strategy no longer reads, if anything.
  ReportPrefix(String, Option(history_prefix.Prefix), Subject(Nil))
  /// The worker's turn call succeeded; the session's extensions hear it.
  /// Fire-and-forget, like the pin report.
  ReportSent(String, extension.SentCall, Subject(Nil))
  ReportShellDelivery(String, List(String), Subject(Nil))
  /// Live compaction progress; the prepared request clears it.
  ReportCompacting(String, compaction.ProgressUpdate, Subject(Nil))
  /// An extension asks for a background call; see `extension.Session`.
  CallInBackground(
    types.Request,
    requests.Prefix,
    Subject(Result(compaction.Answer, String)),
  )
  /// A background call's worker finished.
  BackgroundFinished(String, Int, Result(compaction.Answer, String))
  Compact(
    Option(String),
    Option(String),
    Subject(Result(turn.CompactionReport, Refusal)),
  )
  PersistCompaction(String, String)
  AdmitCompaction(
    String,
    Option(String),
    Subject(Result(operations.Receipt, Refusal)),
  )
  ReloadData(Subject(Result(session_extensions.Reloaded, String)))
  /// An extension asks for a refresh and gives its reason; see
  /// `extension.Session`.
  RefreshRequested(String)
  DrainSteering(
    String,
    Bool,
    Subject(Result(turn.Joined, String)),
    Subject(Nil),
  )
  ReadContext(Subject(context_snapshot.Snapshot))
  Finished(String, Result(Option(String), loop.Failure))
  Down(process.Down)
  Idle(Subject(Report))
  /// An automatic release keeps a kernel whose save missed names; the sweep
  /// sends a lossy one while the kernel budget is pressed, as closing an
  /// agent always does. `budget` says the kernel budget asked for it, rather
  /// than the session's own rest timer.
  Release(Subject(Bool), automatic: Bool, budget: Bool)
  ReleaseResting
  Released(
    runtime.Session,
    Result(python.Saved, String),
    Option(Subject(Bool)),
    automatic: Bool,
    budget: Bool,
  )
  Deleted(Result(Nil, String), Subject(Result(Nil, String)))
  CloseAgent(Subject(Result(Nil, String)))
  ExpireState(Subject(Bool))
  EvictHistory(Subject(Bool))
  /// Queued behind a handler that dropped a large part of the state. An idle
  /// actor never collects on its own, so without this the dropped history and
  /// the binaries it references stay resident until the next message.
  Collect
  CollectQuiet
  Close(Subject(Nil))
  /// Stop the actor if nothing runs, waits, watches, or holds a live job or a
  /// running child, whose report will wake it. True when it stopped.
  Unload(Subject(Bool))
  ChildrenObserved(Message, Bool)
  /// Archive the whole transcript, cut it back before a user message, and
  /// stop, so each stream ends and its client reconnects to a reset.
  RewindHistory(
    String,
    Int,
    Option(String),
    Option(Int),
    Subject(Result(history.Rewound, Refusal)),
  )
  /// Summarize the rows from a user message on, for a rewind that keeps a
  /// summary. The worker answers the first subject with the text and the last
  /// row it covers; the second answers at once, whether the run started.
  StartSummary(
    Int,
    Option(String),
    Subject(Result(#(String, Int), String)),
    Subject(Result(Nil, Refusal)),
  )
  CloseForDeletion(Subject(Result(Nil, String)))
  ClaimDeletion(
    family.DeletionRequest,
    String,
    Int,
    Subject(Result(family.DeletionClaim, Refusal)),
  )
  /// The runtime answered this session's kernel request.
  KernelOpened(Int, Result(runtime.Session, python.Error))
  /// The runtime answered this session's request for a kernel-free composition.
  PreparedOpened(Int, Result(runtime.Prepared, python.Error))
  /// The runtime answered a context read's request for a kernel-free
  /// composition (albedo-suite); see `session_context_read`.
  ContextComposed(Result(runtime.Prepared, python.Error))
  /// The model wait a rest timer measured has passed; see `arm_rest`.
  RestKernel(String, Int)
  /// The kernel went unused for `idle_release_ms` since the timer `token`
  /// was armed; see `request_resting_release`.
  IdleKernel(Int)
  /// A run's worker asks for the kernel its next tool call runs in.
  AcquireKernel(String, Subject(Result(runtime.Session, String)))
  /// Work outside a turn asks for the session's kernel, booting one when the
  /// session keeps none; a closing session starts nothing.
  EnsureKernel(Subject(Result(runtime.Session, String)))
  WorkspaceReset(session_workspace.Pending, Result(Nil, String))
  /// A workspace probe completed outside the actor; stale generations are ignored.
  WorkspaceReady(String, WorkspaceProbe, Result(Nil, String))
  /// Start a turn for what waits in the queue, now that the kernel is here.
  StartQueued
  EventHoldLapsed(until: Int)
  /// The receipt goes to the first subject once the store commits it.
  AdmitOperation(
    operations.Request,
    Submission,
    Option(String),
    Subject(Result(operations.Receipt, Refusal)),
    Subject(Admission),
  )
  /// Recheck the ACP lease at admission, inside its ordering authority.
  AdmitACP(
    operations.Request,
    Submission,
    acp.Digest,
    Subject(Result(operations.Receipt, Refusal)),
    Subject(Admission),
  )
  /// The store committed an admission; its receipt goes to the subject.
  AdmissionCommitted(
    Submission,
    Result(operations.Receipt, Refusal),
    Subject(Result(operations.Receipt, Refusal)),
  )
  PublishACPOverlay(
    acp.Digest,
    Int,
    Option(acp_session.Candidate),
    Subject(Result(List(String), acp_session.Failure)),
  )
}

pub type WorkspaceProbe {
  QueueStart
  ResumeStart
}

/// What the session decided about an input before any write.
pub opaque type Admission {
  Decided(Result(operations.Receipt, Refusal))
  /// The receipt arrives on the caller's subject once this store commits it.
  Committing(store.Store)
}

@internal
pub type State =
  session_state.State(Message)

/// A capture finished by its caller with the session's composition and, when
/// it holds no kernel, what the runtime has loaded. The runtime observes
/// composition on worker slots that kernel boots share, and stops kernels
/// inline, so it can take seconds; the caller waits for it, never the actor.
@internal
pub type Unobserved =
  fn() -> Result(Capture, Refusal)

type ClosureEvent {
  Stopped
  StopAcknowledged(Result(Nil, String))
}

/// Take these rows out of the session's queue for good and return the ones
/// it took. A person's input is cancelled, as `cancel_input` would; a row the
/// running turn already took is left alone.
fn drop_queued(
  session: Session,
  ids: List(String),
) -> Result(List(String), String) {
  actor_call.try_call(session, 15_000, DropQueued(ids, _))
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

/// Put these waiting rows first in the session's queue, in this order; the
/// rest keep their order after them.
fn arrange_queue(session: Session, ids: List(String)) -> Result(Nil, String) {
  actor_call.try_call(session, 15_000, ArrangeQueue(ids, _))
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

/// Hold `input_id`, a person's message still waiting, while they edit it:
/// neither it nor what waits behind it is read until the edit is saved, the
/// hold is released, or `hold_ms` pass without asking again.
pub fn hold_input(session: Session, input_id: String) -> Result(Nil, Refusal) {
  actor_call.try_call(session, 15_000, HoldInput(input_id, _))
  |> result.replace_error(refusal.Unavailable("the session did not answer"))
  |> result.flatten
}

/// Let a held input be read again as it is.
pub fn release_input(
  session: Session,
  input_id: String,
) -> Result(Nil, String) {
  actor_call.try_call(session, 15_000, ReleaseInput(input_id, _))
  |> result.replace_error("the session did not answer")
}

/// Put `submission` in place of the person's message still waiting under its
/// id, and release any hold on it. Errors with `input_not_waiting` once the
/// session read it or it was cancelled.
pub fn edit_input(
  session: Session,
  submission: Submission,
) -> Result(Nil, Refusal) {
  actor_call.try_call(session, 15_000, EditInput(submission, _))
  |> result.replace_error(refusal.Unavailable("the session did not answer"))
  |> result.flatten
}

pub fn cancel_input(
  session: Session,
  input_id: String,
  digest: Option(acp.Digest),
) -> Result(InputCancellation, Refusal) {
  actor_call.try_call(session, 5000, CancelInput(input_id, digest, _))
  |> result.replace_error(refusal.Unavailable("the session did not answer"))
  |> result.flatten
}

/// This session's materialized command catalog and the context that runs them.
/// Answered through the kernel's session, so the list matches its bindings.
pub fn commands(
  session: Session,
) -> Result(#(List(command.Command(command.Context)), command.Context), String) {
  actor_call.try_call(session, 15_000, ReadCommands)
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

/// The fast-mode body and validator captured together inside the session owner.
pub fn read_fast_resource(
  session: Session,
) -> Result(#(json.Json, session_configuration.Configuration), String) {
  actor_call.try_call(session, 30_000, ReadFast)
  |> result.replace_error("fast mode status unavailable")
  |> result.flatten
}

/// the validator and body must come from the same snapshot
pub fn read_tier_resource(
  session: Session,
) -> Result(#(json.Json, session_configuration.Configuration), String) {
  actor_call.try_call(session, 30_000, ReadTier)
  |> result.replace_error("tier status unavailable")
  |> result.flatten
}

/// The window this session compacts against and where it comes from.
pub fn read_compact_at(
  session: Session,
) -> Result(wire_sessions.ContextWindow, String) {
  actor_call.try_call(session, 5000, ReadCompactAt)
  |> result.replace_error("context window unavailable")
  |> result.flatten
}

pub fn interrupt(session: Session) -> Bool {
  actor_call.try_call(session, 5000, Interrupt)
  |> result.unwrap(False)
}

/// The observed run and input prefix are the full scope of this request.
/// Stop the run and inputs a caller observed, or with `None` whatever runs
/// and every input accepted when the session handles the request.
pub fn interrupt_captured(
  session: Session,
  observed: Option(#(Option(String), Int)),
) -> Result(Interruption, String) {
  actor_call.try_call(session, 5000, InterruptCaptured(observed, _))
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

pub fn capture(session: Session) -> Result(Capture, Refusal) {
  actor_call.try_call(session, read_timeout_ms, ReadCapture)
  |> result.replace_error(refusal.Unavailable("session capture unavailable"))
  |> result.flatten
  |> result.try(fn(observe) { observe() })
}

/// Reload desired composition and wait for the runtime's actual result.
pub fn reload(session: Session) -> Result(session_extensions.Reloaded, String) {
  actor_call.try_call(session, 185_000, ReloadData)
  |> result.replace_error(
    "reload response unavailable; inspect session composition",
  )
  |> result.flatten
}

/// Capture collection facts without inspecting a kernel or composing plugins.
pub fn summary(session: Session) -> Result(Summary, String) {
  actor_call.try_call(session, read_timeout_ms, ReadSummary)
  |> result.replace_error("session summary unavailable")
}

/// The live facts alone: what a watching client's footer draws.
pub fn status_read(session: Session) -> Result(StatusRead, String) {
  actor_call.try_call(session, read_timeout_ms, ReadStatus)
  |> result.replace_error("session status unavailable")
  |> result.try(fn(observe) { observe() })
}

/// Queue a parent switch; False means it applied to an idle session now.
pub fn switch_model(
  session: Session,
  caller: String,
  provider: String,
  model: String,
  tier: Option(String),
) -> Result(Bool, String) {
  actor_call.try_call(session, 30_000, SwitchModel(
    caller,
    provider,
    model,
    tier,
    _,
  ))
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

pub fn change_configuration(
  session: Session,
  expected: session_configuration.Version,
  patch: session_configuration.Patch,
  attachment: Option(acp.Digest),
) -> Result(Capture, Refusal) {
  actor_call.try_call(session, 30_000, ChangeConfiguration(
    expected,
    patch,
    attachment,
    _,
  ))
  |> result.replace_error(refusal.Unavailable("the session did not answer"))
  |> result.flatten
  |> result.try(fn(observe) { observe() })
}

/// Register one keyed follow for a streaming client. The callback runs in the
/// session process and must only notify; dead owners are dropped.
pub fn watch(
  session: Session,
  owner: process.Pid,
  key: String,
  notify: fn() -> Nil,
) -> Nil {
  process.send(session, Watch(owner, key, notify))
}

/// Stop one keyed follow and its monitor.
pub fn unwatch(session: Session, owner: process.Pid, key: String) -> Nil {
  process.send(session, Unwatch(owner, key))
}

/// A successful frame consumed this cursor. Timers can overtake a queued wake,
/// so only handling that wake rearms its notification.
pub fn consumed(
  session: Session,
  owner: process.Pid,
  key: String,
  cursor: Cursor,
  wake_consumed: Bool,
) -> Nil {
  process.send(session, Consumed(owner, key, cursor, wake_consumed))
}

/// Events after the fully consumed actor cursor. A reset returns a captured
/// session state; the HTTP owner reads history through its durable boundary.
/// Returns `Ok(None)` when the session actor has stopped or does not answer.
pub fn read(
  session: Session,
  after: Option(Cursor),
) -> Result(Option(Page), Refusal) {
  case actor_call.try_call(session, 5000, Read(after, _)) {
    Error(_) -> Ok(None)
    Ok(Error(refusal)) -> Error(refusal)
    Ok(Ok(#(cursor, events, None))) -> Ok(Some(Page(cursor, events, None)))
    Ok(Ok(#(_, _, Some(observe)))) ->
      observe()
      |> result.map(fn(capture) {
        Some(Page(capture.cursor, [], Some(capture)))
      })
  }
}

/// Capture the latest prepared request without triggering model work.
/// An observed identity pins navigation to that request.
pub fn prepared_context(
  session: Session,
  expected: Option(String),
) -> Result(context_snapshot.Snapshot, Refusal) {
  use snapshot <- result.try(
    actor_call.try_call(session, 5000, ReadContext)
    |> result.replace_error(refusal.Unavailable("the session did not answer")),
  )
  case expected, context_snapshot.identity(snapshot) {
    Some(id), actual if actual != Some(id) -> Error(refusal.ContextChanged)
    _, _ -> Ok(snapshot)
  }
}

fn context(session: Session) -> Result(json.Json, command.StateError) {
  actor_call.try_call(session, 5000, ReadContext)
  |> result.map(context_snapshot.summary)
  |> result.replace_error(command.SessionUnavailable)
}

fn context_page(
  session: Session,
  section: String,
  page: Int,
) -> Result(json.Json, command.StateError) {
  use snapshot <- result.try(
    actor_call.try_call(session, 5000, ReadContext)
    |> result.replace_error(command.SessionUnavailable),
  )
  context_snapshot.page(snapshot, section, page)
  |> result.map(fn(part) {
    json.object([
      #("snapshot_id", json.string(part.snapshot_id)),
      #("section_id", json.string(part.section_id)),
      #("page", json.int(part.page)),
      #("page_count", json.int(part.page_count)),
      #("text", json.string(part.text)),
      #("omitted", json.nullable(part.omitted, json.string)),
    ])
  })
  |> result.map_error(command.Other)
}

/// Remove the saved variables after a session has stopped.
pub fn discard_state(home: String, id: String) -> Nil {
  session_shared.discard_state(home, id)
}

pub fn claim_deletion(
  session: Session,
  request: family.DeletionRequest,
  token: String,
) -> Result(family.DeletionClaim, Refusal) {
  actor_call.try_call(session, 5000, ClaimDeletion(
    request,
    token,
    albedo_clock.monotonic_ms() + 5000,
    _,
  ))
  |> result.map_error(fn(error) {
    case error {
      actor_call.CalleeDown ->
        refusal.Unavailable("session owner stopped before deletion admission")
      actor_call.TimedOut ->
        refusal.Unavailable("deletion admission deadline reached")
    }
  })
  |> result.flatten
}

/// Wait for termination, not just the close acknowledgment. A timeout leaves
/// the durable row intact so deletion can report it as remaining.
pub fn close_for_deletion(
  session: Session,
  timeout_ms: Int,
) -> Result(Nil, String) {
  case process.subject_owner(session) {
    Error(_) -> Ok(Nil)
    Ok(owner) -> {
      let deadline = albedo_clock.monotonic_ms() + timeout_ms
      let monitor = process.monitor(owner)
      let reply = process.new_subject()
      process.send(session, CloseForDeletion(reply))
      let outcome =
        process.new_selector()
        |> process.select_map(reply, StopAcknowledged)
        |> process.select_specific_monitor(monitor, fn(_) { Stopped })
        |> process.selector_receive(timeout_ms)
      let stopped = case outcome {
        Error(_) -> Error("session did not stop before deletion deadline")
        Ok(Stopped) -> Ok(Nil)
        Ok(StopAcknowledged(Error(error))) -> Error(error)
        Ok(StopAcknowledged(Ok(_))) -> await_deletion_exit(monitor, deadline)
      }
      process.demonitor_process(monitor)
      stopped
    }
  }
}

fn await_deletion_exit(
  monitor: process.Monitor,
  deadline: Int,
) -> Result(Nil, String) {
  let remaining = deadline - albedo_clock.monotonic_ms()
  use <- bool.guard(
    when: remaining <= 0,
    return: Error("session did not stop before deletion deadline"),
  )
  process.new_selector()
  |> process.select_specific_monitor(monitor, fn(_) { Nil })
  |> process.selector_receive(remaining)
  |> result.replace_error("session did not stop before deletion deadline")
}

/// Whether the session's actor still runs; an unloaded one stops before its
/// registry hears of it.
pub fn alive(session: Session) -> Bool {
  process.subject_owner(session)
  |> result.map(process.is_alive)
  |> result.unwrap(False)
}

/// Asks an idle session to take its kernel and let its extensions pick up
/// warming where a daemon restart left it.
pub fn rewarm(session: Session) -> Nil {
  process.send(session, Rewarm)
}

pub fn chat_name_changed(session: Session) -> Nil {
  process.send(session, ChatNameChanged)
}

pub fn rename_profiles(
  session: Session,
  renames: List(#(String, String)),
) -> Nil {
  process.send(session, RenameProfiles(renames))
}

pub fn close(session: Session) -> Nil {
  let _closed = actor_call.try_call(session, 30_000, Close)
  Nil
}

/// Close an agent without deleting its transcript, files or saved namespace.
/// A timeout leaves cleanup running; the durable closed row blocks new mail.
pub fn close_agent(session: Session) -> Result(Nil, String) {
  actor_call.try_call(session, 100_000, CloseAgent)
  |> result.replace_error(
    "agent is closed but cleanup is unconfirmed; repeat close to reconcile",
  )
  |> result.flatten
}

/// Save a live kernel before confirmed shutdown, including one whose session
/// actor was lost. Reattachment must not start a fresh kernel in its place.
/// Run outside actors: both snapshotting and runtime shutdown can wait.
pub fn close_agent_kernel(
  host: runtime.Runtime,
  home: String,
  id: String,
  known: Option(runtime.Session),
) -> Result(Nil, String) {
  session_kernel_ops.close_agent_kernel(host, home, id, known)
}

/// Delete the saved variables unless a kernel, turn or boot uses them now.
/// True when they were deleted.
pub fn expire_state(session: Session) -> Bool {
  actor_call.try_call(session, waiting: 5000, sending: ExpireState)
  |> result.unwrap(False)
}

/// Cut an idle session back to before the user message at `checkpoint`, after
/// copying all of it into the archived session `archive_id`. The actor stops on
/// success; the next lookup starts one that reads what is left.
pub fn rewind(
  session: Session,
  archive_id: String,
  checkpoint: Int,
  summary: Option(#(String, Int)),
) -> Result(history.Rewound, Refusal) {
  actor_call.try_call(session, 30_000, RewindHistory(
    archive_id,
    checkpoint,
    option.map(summary, fn(done) { done.0 }),
    option.map(summary, fn(done) { done.1 }),
    _,
  ))
  |> result.replace_error(refusal.Unavailable(
    "rewind response unavailable; inspect the session",
  ))
  |> result.flatten
}

/// The summary of what a rewind to `checkpoint` would remove, and the last row
/// it covers, which `rewind` checks is still the last. Nothing changes; the
/// session is only held while the model writes it.
pub fn summarize_tail(
  session: Session,
  checkpoint: Int,
  instructions: Option(String),
) -> Result(#(String, Int), Refusal) {
  let out = process.new_subject()
  use _ <- result.try(
    actor_call.try_call(session, 60_000, StartSummary(
      checkpoint,
      instructions,
      out,
      _,
    ))
    |> result.replace_error(refusal.Unavailable(
      "summary response unavailable; inspect the session",
    ))
    |> result.flatten,
  )
  case process.receive(out, 600_000) {
    Ok(outcome) -> outcome |> refusal.storage
    Error(Nil) ->
      Error(refusal.Unavailable("the summary went unanswered for ten minutes"))
  }
}

pub fn upgrade_kernel(
  session: Session,
) -> Result(runtime.KernelUpgrade, Refusal) {
  actor_call.try_call(session, 185_000, UpgradeKernel)
  |> result.replace_error(refusal.Unavailable(
    "kernel upgrade response unavailable; inspect the session kernel",
  ))
  |> result.flatten
}

/// Replace the session's kernel with an empty one, stopping what runs first.
/// `by` names the agent that asked, None for the user.
pub fn restart_kernel(
  session: Session,
  by: Option(String),
) -> Result(KernelRestart, String) {
  actor_call.try_call(session, 185_000, RestartKernel(by, _))
  |> result.replace_error(
    "kernel restart response unavailable; inspect the session kernel",
  )
  |> result.flatten
}

/// The restart report as the HTTP route and `/kernel restart` return it.
pub fn kernel_restart_json(report: KernelRestart) -> json.Json {
  json.object([
    #("old_kernel_id", json.nullable(report.old_kernel_id, json.string)),
    #(
      "stopped_jobs",
      json.array(list.take(report.stopped_jobs, 200), json.string),
    ),
    #(
      "ended_cells",
      json.array(list.take(report.ended_cells, 200), json.string),
    ),
  ])
}

pub fn start_shell_command(
  worker: Session,
  id: String,
  command: String,
) -> Result(shell_commands.Command, Refusal) {
  actor_call.try_call(worker, 5000, StartShell(id, command, _))
  |> result.replace_error(refusal.Unavailable("shell_command_unavailable"))
  |> result.flatten
}

pub fn stop_shell_command(
  worker: Session,
  id: String,
) -> Result(shell_commands.Command, Refusal) {
  actor_call.try_call(worker, 5000, StopShell(id, _))
  |> result.replace_error(refusal.Unavailable("shell_command_unavailable"))
  |> result.flatten
}

pub fn shake(
  session: Session,
  selectors: List(String),
) -> Result(json.Json, String) {
  actor_call.try_call(session, 60_000, ShakeMedia(selectors, _))
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

/// Wait for the compaction worker's observed outcome without retrying the action.
pub fn compact_session(
  session: Session,
  strategy: Option(String),
) -> Result(turn.CompactionReport, Refusal) {
  actor_call.try_call(session, 185_000, Compact(strategy, None, _))
  |> result.replace_error(refusal.Unavailable(
    "compaction response unavailable; inspect session context",
  ))
  |> result.flatten
}

/// Commit the desired destination for the captured family before kernel work.
pub fn change_workspace(
  session: Session,
  request: session_workspace.Request,
) -> Result(session_workspace.Recorded, session_workspace.ChangeFailure) {
  actor_call.try_call(session, 20_000, ChangeWorkspace(request, _))
  |> result.replace_error(
    session_workspace.Native(refusal.Unavailable("the session did not answer")),
  )
  |> result.flatten
}

/// Apply a recorded destination, or report that an existing run still owns it.
pub fn apply_workspace(session: Session) -> Result(Bool, String) {
  actor_call.try_call(session, 20_000, ApplyWorkspace)
  |> result.replace_error("the session did not answer")
  |> result.flatten
}

/// Admission commits before kernel or provider preparation begins. The
/// session decides at once and the store commits the receipt off the actor:
/// the caller waits for that commit while the session and its store live.
pub fn admit_durable(
  worker: Session,
  operation: operations.Request,
  submission: Submission,
  observed_answer: Option(String),
) -> Result(operations.Receipt, Refusal) {
  let committed = process.new_subject()
  actor_call.try_call(worker, 15_000, AdmitOperation(
    operation,
    submission,
    observed_answer,
    committed,
    _,
  ))
  |> result.map_error(admission_call_error)
  |> result.try(admitted(_, worker, committed))
}

pub fn admit_acp(
  worker: Session,
  operation: operations.Request,
  submission: Submission,
  digest: acp.Digest,
) -> Result(operations.Receipt, Refusal) {
  let committed = process.new_subject()
  actor_call.try_call(worker, 15_000, AdmitACP(
    operation,
    submission,
    digest,
    committed,
    _,
  ))
  |> result.map_error(admission_call_error)
  |> result.try(admitted(_, worker, committed))
}

@internal
pub fn admission_hooks() -> session_admission.AdmissionHooks(Message, Admission) {
  session_admission.AdmissionHooks(
    decided: Decided,
    committing: Committing,
    on_committed: AdmissionCommitted,
  )
}

fn admission_call_error(error: actor_call.CallError) -> Refusal {
  case error {
    actor_call.CalleeDown -> refusal.AdmissionInterrupted
    actor_call.TimedOut -> refusal.Unavailable("the session did not answer")
  }
}

fn admitted(
  admission: Admission,
  worker: Session,
  committed: Subject(Result(operations.Receipt, Refusal)),
) -> Result(operations.Receipt, Refusal) {
  case admission {
    Decided(result) -> result
    Committing(ledger) -> {
      use owner <- result.try(
        process.subject_owner(worker)
        |> result.replace_error(refusal.AdmissionInterrupted),
      )
      store.await_delivery(ledger, committed, owner)
      |> result.replace_error(refusal.AdmissionInterrupted)
      |> result.flatten
    }
  }
}

/// Installs the editor's overlay at the session's idle boundary: the warnings
/// of the reload it made, empty when there was none to make.
pub fn publish_acp_overlay(
  worker: Session,
  digest: acp.Digest,
  generation: Int,
  candidate: Option(acp_session.Candidate),
) -> Result(List(String), acp_session.Failure) {
  actor_call.try_call(worker, 15_000, PublishACPOverlay(
    digest,
    generation,
    candidate,
    _,
  ))
  |> result.replace_error(acp_session.Uncertain)
  |> result.flatten
}

pub fn continuation(client: String, operation_id: String) -> Submission {
  Submission(
    "",
    continue_prompt,
    client,
    submitted.Continue,
    [],
    Some(operation_id),
    Some(operation_id),
    None,
    [],
    None,
  )
}

pub fn generate_title(session: Session) -> Result(Nil, Refusal) {
  actor_call.try_call(session, 5000, GenerateTitle)
  |> result.replace_error(refusal.Unavailable("session unavailable"))
  |> result.flatten
}

pub fn ask_side_question(
  worker: Session,
  id: String,
  question: String,
) -> Result(side_question.Exchange, side_question.Refusal) {
  actor_call.try_call(worker, 5000, AskSideQuestion(id, question, _))
  |> result.unwrap(Error(side_question.Unavailable))
}

pub fn cancel_side_question(
  worker: Session,
  id: String,
) -> Result(side_question.Exchange, side_question.Refusal) {
  actor_call.try_call(worker, 5000, CancelSideQuestion(id, _))
  |> result.unwrap(Error(side_question.Unavailable))
}

pub fn dismiss_side_question(
  worker: Session,
  id: String,
  dismissed: Bool,
) -> Result(side_question.Exchange, side_question.Refusal) {
  actor_call.try_call(worker, 5000, DismissSideQuestion(id, dismissed, _))
  |> result.unwrap(Error(side_question.Unavailable))
}

pub fn claim_side_continuation(
  worker: Session,
  id: String,
  target: String,
) -> Result(side_question.Promotion, side_question.Refusal) {
  actor_call.try_call(worker, 5000, ClaimSideContinuation(id, target, _))
  |> result.unwrap(Error(side_question.Unavailable))
}

pub fn settle_side_continuation(
  worker: Session,
  id: String,
  target: String,
  created: Bool,
) -> Nil {
  process.send(worker, SettleSideContinuation(id, target, created))
}

/// Admission returns before the worker finishes. The durable receipt owns
/// recovery, so losing this caller does not cancel accepted compaction.
pub fn admit_compaction(
  session: Session,
  id: String,
  strategy: Option(String),
) -> Result(operations.Receipt, Refusal) {
  actor_call.try_call(session, 5000, AdmitCompaction(id, strategy, _))
  |> result.replace_error(refusal.Unavailable(
    "compaction admission response unavailable; read the action receipt",
  ))
  |> result.flatten
}

/// `/kernel restart <session>`: the user may name any session, the model only
/// its own children and peers. The registry reaches the other session.
fn restart_another(
  db: store.Store,
  id: String,
  to: String,
  caller: command.Caller,
) -> Result(json.Json, String) {
  use address <- result.try(families.resolve(storage.host(db), id, to))
  let by = case caller {
    command.UserCall -> Ok(None)
    command.ModelCall ->
      case families.owns(storage.host(db), id, address.session) {
        True -> Ok(Some(families.name_of(storage.host(db), id)))
        False ->
          Error(
            "you can only restart the kernels of your own children or peers",
          )
      }
  }
  use by <- result.try(by)
  case session_control.call(agents.RestartKernel(address.session, by)) {
    Ok(agents.RestartedKernel(report)) -> Ok(report)
    Ok(_) -> Error("kernel restart answered unexpectedly")
    Error(reason) -> Error(reason)
  }
}

/// The registered command state seam: one operation in, session state out.
///
/// Runs on whichever process invoked the command (the kernel's host-call
/// process or an HTTP request process), so every branch that reads session
/// state is one actor call that reuses the ordinary message handlers instead
/// of duplicating their logic.
fn command_op(
  session: Session,
  host: runtime.Runtime,
  home: String,
  id: String,
  op: command.StateOp,
) -> Result(command.StateResult, command.StateError) {
  case op {
    command.ModelGet ->
      actor_call.try_call(session, 5000, ReadSelection)
      |> result.map(command.SelectedModel)
      |> result.replace_error(command.SessionUnavailable)
    command.ModelSelect(model, provider, effort) ->
      actor_call.try_call(session, 5000, ChangeModel(model, provider, effort, _))
      |> result.replace_error(command.SessionUnavailable)
      |> result.try(fn(outcome) {
        outcome
        |> result.map(command.SelectedModel)
        |> result.map_error(command.Other)
      })
    command.EffortGet -> call_json_state(session, ReadEffort)
    command.EffortSelect(level, caller) ->
      call_json_state(session, ChangeEffort(level, caller, _))
    command.TierGet ->
      read_tier_resource(session)
      |> result.map(fn(value) { command.JsonState(value.0) })
      |> result.map_error(command.Other)
    command.TierSelect(tier, caller) ->
      call_json_state(session, ChangeTier(tier, caller, _))
    command.ExtensionChanged(url) ->
      actor_call.try_call(session, 5000, ExtensionChanged(url, _))
      |> result.replace(command.JsonState(json.null()))
      |> result.replace_error(command.SessionUnavailable)
    command.NameGet -> call_json_state(session, ReadName)
    command.NameSelect(name) -> call_json_state(session, ChangeName(name, _))
    command.NameSuggest(name) -> call_json_state(session, SuggestName(name, _))
    command.CompactAtGet ->
      read_compact_at(session)
      |> result.map(wire_sessions.encode_context_window)
      |> result.map(command.JsonState)
      |> result.map_error(command.Other)
    command.CompactAtSet(tokens) ->
      call_json_state(session, ChangeCompactAt(tokens, _))
    command.ContextSummary ->
      context(session)
      |> result.map(command.JsonState)
    // Switching strategy reloads the session's extensions first.
    command.Compact(strategy) ->
      compact_session(session, strategy)
      |> result.map_error(refusal.explain)
      |> result.map(fn(report) {
        let state =
          wire_sessions.compaction_result_state_to_string(report.state)
        command.JsonState(
          json.object([
            #("state", json.string(state)),
            #("strategy", json.nullable(report.effective_strategy, json.string)),
            #(
              "message",
              json.string(option.unwrap(report.failure, "Compaction " <> state)),
            ),
          ]),
        )
      })
      |> result.map_error(command.Other)
    command.Shake(selectors) ->
      shake(session, selectors)
      |> result.map(command.JsonState)
      |> result.map_error(command.Other)
    command.Refresh ->
      reload(session)
      |> result.map(fn(reloaded) {
        command.JsonState(
          json.object([
            #("reloaded", json.string("session")),
            #("warnings", json.array(reloaded.warnings, json.string)),
          ]),
        )
      })
      |> result.map_error(command.Other)
    // Catalog fetches read no session state, so they stay off the actor.
    // An agent profile's offers are asked again too: they are kept until
    // replaced, so an agent's new model would otherwise stay unlisted.
    command.ReloadCatalogs ->
      runtime.reload_catalogs(host, id)
      |> result.map(list.append(_, session_provider.reask_agents(host, home)))
      |> result.map(command.CatalogsReloaded)
      |> result.map_error(command.Other)
    command.Accounts ->
      auth_accounts.account_overview(
        home,
        runtime.logins(host),
        runtime.key_environment(host),
      )
      |> result.map(command.JsonState)
      |> result.map_error(command.Other)
    command.ContextPage(section, page) ->
      context_page(session, section, page)
      |> result.map(command.JsonState)
    // Only a user invocation submits a turn, so this post is the person acting
    // again: it ends a hold instead of waiting for one.
    command.Submit(display, text, client) ->
      inbox.post(
        runtime.ledger(host),
        id,
        "command",
        Submission(
          display,
          text,
          client,
          submitted.Chat,
          [],
          Some(mail.new_id()),
          None,
          None,
          [],
          None,
        ),
      )
      |> result.map(fn(_) { process.send(session, UserTurnQueued) })
      |> result.replace(
        command.JsonState(json.object([#("submitted", json.bool(True))])),
      )
      |> result.map_error(command.Other)
    command.QueueRead(limit) ->
      inbox.items(runtime.ledger(host), id, limit)
      |> result.map(fn(read) { command.Queued(read.0, read.1) })
      |> result.map_error(command.Other)
    command.QueueDrop(ids) ->
      drop_queued(session, ids)
      |> result.map(command.QueueDropped)
      |> result.map_error(command.Other)
    command.QueueArrange(ids) ->
      arrange_queue(session, ids)
      |> result.replace(
        command.JsonState(json.object([#("arranged", json.bool(True))])),
      )
      |> result.map_error(command.Other)
    command.QuietTurn(turn, waits) ->
      actor_call.try_call(session, 15_000, QuietTurn(turn, waits, _))
      |> result.replace_error("the session did not answer")
      |> result.flatten
      |> result.replace(
        command.JsonState(json.object([#("quiet", json.bool(True))])),
      )
      |> result.map_error(command.Other)
    command.KernelReport -> command_kernel_report(session)
    command.KernelUpgrade ->
      upgrade_kernel(session)
      |> result.map_error(refusal.explain)
      |> result.map(fn(report) {
        command.JsonState(
          json.object([
            #(
              "state",
              wire_sessions.encode_kernel_upgrade_result_state(report.state),
            ),
            #("warnings", json.array(report.warnings, json.string)),
            #("failure", json.nullable(report.failure, json.string)),
          ]),
        )
      })
      |> result.map_error(command.Other)
    command.KernelRestart ->
      restart_kernel(session, None)
      |> result.map(kernel_restart_json)
      |> result.map(command.JsonState)
      |> result.map_error(command.Other)
    command.KernelRestartOf(to, caller) ->
      restart_another(runtime.ledger(host), id, to, caller)
      |> result.map(command.JsonState)
      |> result.map_error(command.Other)
    command.KernelJobs -> command_running_jobs(session)
    command.KernelStopJob(id) ->
      actor_call.try_call(session, 5000, StopJob(id, _))
      |> result.replace_error(command.SessionUnavailable)
      |> result.flatten
      |> result.map(fn(_) {
        command.JsonState(json.object([#("stopped", json.bool(True))]))
      })
    command.KernelRead ->
      actor_call.try_call(session, 5000, ReadKernel)
      |> result.replace_error(command.SessionUnavailable)
      |> result.map(command.AttachedKernel)
    command.KernelEnsure -> command_ensure_kernel(session)
  }
}

fn command_ensure_kernel(
  session: Session,
) -> Result(command.StateResult, command.StateError) {
  actor_call.try_call(session, 185_000, EnsureKernel)
  |> result.replace_error(command.SessionUnavailable)
  |> result.try(fn(result) {
    result
    |> result.map(fn(session) { command.AttachedKernel(Some(session.kernel)) })
    |> result.map_error(command.Other)
  })
}

fn command_running_jobs(
  session: Session,
) -> Result(command.StateResult, command.StateError) {
  capture(session)
  |> result.map_error(refusal.explain)
  |> result.try(fn(captured) {
    case captured.kernel.running_jobs {
      Some(jobs) ->
        Ok(command.RunningJobs(jobs, captured.kernel.live_job_count))
      None -> Error("kernel job observation unavailable")
    }
  })
  |> result.map_error(command.Other)
}

fn command_kernel_report(
  session: Session,
) -> Result(command.StateResult, command.StateError) {
  capture(session)
  |> result.map_error(refusal.explain)
  |> result.map(fn(captured) {
    command.JsonState(
      json.object([
        #(
          "state",
          json.string(runtime_state.kernel_state_name(captured.kernel.state)),
        ),
        #(
          "instance_id",
          json.nullable(captured.kernel.instance_id, json.string),
        ),
        #("build", json.nullable(captured.kernel.build, json.string)),
        #(
          "live_job_count",
          json.nullable(captured.kernel.live_job_count, json.int),
        ),
      ]),
    )
  })
  |> result.map_error(command.Other)
}

fn call_json_state(
  session: Session,
  make: fn(Subject(Result(json.Json, String))) -> Message,
) -> Result(command.StateResult, command.StateError) {
  actor_call.try_call(session, 5000, make)
  |> result.replace_error(command.SessionUnavailable)
  |> result.try(fn(outcome) {
    outcome
    |> result.map(command.JsonState)
    |> result.map_error(command.Other)
  })
}

/// Registers the session and answers whether what it was doing when the
/// daemon stopped is interrupted for good: a compaction, or, for `foreign`,
/// a turn an external agent ran.
@internal
pub fn register(
  host: runtime.Runtime,
  id: String,
  self: Session,
  foreign: Bool,
) -> Result(Bool, String) {
  store.query(runtime.ledger(host), fn(db) {
    use _ <- result.try(case foreign {
      True -> conversation.interrupt_turn_in(db, id)
      False -> Ok(Nil)
    })
    use active <- result.try(operations.active_compaction_in(db, id))
    use _ <- result.try(
      family.open_in(db, id) |> result.map_error(refusal.explain),
    )
    registry.register(live_sessions(), id, self)
    use _ <- result.try(shell_commands_sql.interrupt_orphans_in(
      db:,
      session: id,
    ))
    use _ <- result.try(operations.interrupt_compactions_in(db, id))
    Ok(active || foreign)
  })
}

@internal
pub fn register_observers(
  id: String,
  self: Session,
  host: runtime.Runtime,
  home: String,
) -> Nil {
  command_state.register(id, fn(op) { command_op(self, host, home, id, op) })
  bus.register_owner(
    id,
    process.self(),
    fn(text) { process.send(self, AgentProgress(text)) },
    fn() { process.send(self, CatalogLoaded) },
  )
  // Whoever stores a row in this session's inbox, it hears after the
  // commit.
  let actor_pid = process.self()
  mail.register(id, fn() {
    process.send(self, InboxChanged)
    process.is_alive(actor_pid)
  })
}

@internal
pub fn cleanup_registrations(id: String) -> Nil {
  command_state.forget(id)
  mail.forget(id)
  moves.unwatch(id)
  registry.forget(live_sessions(), id)
}

/// Live session actors by id. A session registers itself when it starts and is
/// forgotten when it closes, so a registry that restarts after a crash adopts
/// the sessions still running instead of starting a second actor for one.
/// The table is `albedo_sessions`.
fn live_sessions() -> Registry(String, Session) {
  registry.new(atom.create("albedo_sessions"))
}

/// The session's actor when one is already running, so nobody starts another.
pub fn live(id: String) -> Option(Session) {
  case registry.lookup(live_sessions(), id) {
    Ok(session) ->
      case alive(session) {
        True -> Some(session)
        False -> None
      }
    Error(_) -> None
  }
}
