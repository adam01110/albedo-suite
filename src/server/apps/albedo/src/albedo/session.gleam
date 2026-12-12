//// One coordinator per session. Workers own model/tool loops; clients never own workers.

import albedo/lifecycle/lifecycle
import albedo_sdk/family as families
import albedo_sdk/hosts
import albedo_sdk/session_control as agents
import albedo_sdk/session_info

import albedo_clock
import albedo_process/actor_call
import albedo_sqlite

import albedo/acp/acp
import albedo/acp/acp_session
import albedo/commands/shell_commands
import albedo/composition/selection
import albedo/generated/sql/commands/shell_commands_sql
import albedo/history/conversation
import albedo/history/history
import albedo/kernel as python
import albedo/model_loop/history_prefix
import albedo/model_loop/loop
import albedo/observation/active_output
import albedo/observation/bus
import albedo/observation/context_snapshot
import albedo/observation/event_buffer
import albedo/observation/events as view
import albedo/observation/tool_progress as tool_progress_state
import albedo/refusal.{type Refusal}
import albedo/runtime
import albedo/runtime/catalog as session_catalog
import albedo/runtime/clip_cost
import albedo/runtime/state as runtime_state
import albedo/session/command_state
import albedo/session/family
import albedo/session/inbox
import albedo/session/session_activity
import albedo/session/session_admission
import albedo/session/session_configuration
import albedo/session/session_control
import albedo/session/session_extensions
import albedo/session/session_kernel_boot
import albedo/session/session_kernel_ops
import albedo/session/session_last_call
import albedo/session/session_namespace
import albedo/session/session_naming
import albedo/session/session_progress
import albedo/session/session_provider
import albedo/session/session_queue
import albedo/session/session_run
import albedo/session/session_salvage
import albedo/session/session_shared
import albedo/session/session_shell
import albedo/session/session_side
import albedo/session/session_side_question
import albedo/session/session_state
import albedo/session/session_turn
import albedo/session/session_worker
import albedo/session/session_workspace
import albedo/session/session_workspace_ops
import albedo/session/side_question
import albedo/session/turn.{type Submission, Submission}
import albedo/storage/mail
import albedo/storage/operations
import albedo/storage/requests
import albedo/transfer/moves
import albedo/usage/session_cost
import albedo/usage/usage
import albedo/workspace/ssh
import albedo_env/log
import albedo_model as types
import albedo_process
import albedo_process/flag
import albedo_process/registry.{type Registry}
import albedo_sdk/auth_accounts
import albedo_sdk/command
import albedo_sdk/compaction
import albedo_sdk/extension
import albedo_sdk/history as stored_history
import albedo_sdk/location
import albedo_sdk/storage
import albedo_sdk/store
import gleam/bool
import gleam/dict
import gleam/dynamic.{type Dynamic}
import gleam/erlang/atom
import gleam/erlang/process.{type Subject}
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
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

fn submission_error(error: SubmissionError) -> String {
  case error {
    WorkspaceMissing(path) -> "workspace not found: " <> path
    Rejected(message) -> message
  }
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
  SwitchModel(String, String, String, Subject(Result(Bool, String)))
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
  QuietTurn(Subject(Result(Nil, String)))
  /// Put an edited message in place of the waiting one under its id.
  EditInput(Submission, Subject(Result(Nil, Refusal)))
  /// A person's command-routed turn reached the inbox. It is the person acting
  /// again, so it clears a workspace block that mail, job wakes and notes wait out.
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
  /// A model switch for this session. Profile defaults are saved separately.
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
  ChangeEffort(String, Subject(Result(json.Json, String)))
  ReadCompactAt(Subject(Result(json.Json, String)))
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
  /// Unflushed text deltas are due for crash-recovery draft persistence.
  FlushDraft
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
    Subject(Result(#(Int, Option(Int)), String)),
    Subject(Nil),
  )
  /// The worker's stream broke for this reason after it showed output, and
  /// the turn goes on from that output.
  Salvage(
    String,
    String,
    Subject(Result(#(Int, List(types.Input)), String)),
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
    Subject(Result(#(Int, List(types.Input)), String)),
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
  /// composition (albedo-suite); see `context_read`.
  ContextComposed(Result(runtime.Prepared, python.Error))
  /// A context read's rebuild of the last request finished (albedo-suite).
  ContextRebuilt(context_snapshot.Snapshot)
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
    Subject(Result(Nil, acp_session.Failure)),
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

type State =
  session_state.State(Message)

/// A capture finished by its caller with the session's composition and, when
/// it holds no kernel, what the runtime has loaded. The runtime observes
/// composition on worker slots that kernel boots share, and stops kernels
/// inline, so it can take seconds; the caller waits for it, never the actor.
type Unobserved =
  fn() -> Result(Capture, Refusal)

type ClosureEvent {
  Stopped
  StopAcknowledged(Result(Nil, String))
}

/// Starting a session costs no Python process; the first run opens the kernel.
pub fn start(
  host: runtime.Runtime,
  info: conversation.Info,
  home: String,
) -> Result(Session, actor.StartError) {
  actor.new_with_initialiser(10_000, fn(self) {
    initialise_session(host, info, home, self)
  })
  |> actor.on_message(fn(state, message) {
    case message {
      CollectQuiet -> Nil
      _ -> activity(state.self, CollectQuiet)
    }
    handle(state, message)
  })
  |> actor.start
  |> result.map(fn(p) {
    process.unlink(p.pid)
    p.data
  })
}

fn register_session(
  host: runtime.Runtime,
  id: String,
  self: Session,
) -> Result(Bool, String) {
  store.query(runtime.ledger(host), fn(db) {
    use active <- result.try(operations.active_compaction_in(db, id))
    use _ <- result.try(
      family.open_in(db, id) |> result.map_error(refusal.explain),
    )
    live_register(id, self)
    use _ <- result.try(shell_commands_sql.interrupt_orphans_in(
      db:,
      session: id,
    ))
    use _ <- result.try(operations.interrupt_compactions_in(db, id))
    Ok(active)
  })
}

fn recover_session_history(
  host: runtime.Runtime,
  home: String,
  info: conversation.Info,
) -> Result(conversation.CapturedInfo, String) {
  use captured <- result.try(
    conversation.capture(runtime.ledger(host), info.id)
    |> result.map_error(refusal.explain),
  )
  let recovered = case info.stage {
    session_info.Idle | session_info.Importing -> {
      active_output.finish_recovery(home, info.id, [])
      False
    }
    _ ->
      session_salvage.recover_crashed(
        runtime.ledger(host),
        home,
        info,
        captured.history_high_water,
      )
  }
  use <- bool.guard(when: !recovered, return: Ok(captured))
  conversation.capture(runtime.ledger(host), info.id)
  |> result.map_error(refusal.explain)
}

fn restore_input_holds(
  host: runtime.Runtime,
  id: String,
  self: Session,
) -> dict.Dict(String, Int) {
  let now_sys = albedo_clock.system_ms()
  let now_mono = albedo_clock.monotonic_ms()
  let active_holds = case mail.active_holds(runtime.ledger(host), id, now_sys) {
    Ok(rows) -> rows
    Error(reason) -> {
      log.warning("active holds load skipped: " <> reason)
      []
    }
  }
  let max_hold = albedo_clock.delay_ms(hold_ms)
  list.fold(active_holds, dict.new(), fn(acc, entry) {
    let #(id, until) = entry
    let remaining = int.clamp(until - now_sys, 1, max_hold)
    let deadline = now_mono + remaining
    let _timer = process.send_after(self, remaining, HoldLapsed(id, deadline))
    dict.insert(acc, id, deadline)
  })
}

fn schedule_waiting_inputs(
  host: runtime.Runtime,
  id: String,
  self: Session,
  held_map: dict.Dict(String, Int),
) -> Result(Bool, String) {
  let closed =
    families.closed(storage.host(runtime.ledger(host)), id) == Ok(True)
  use waiting <- result.try(inbox.waiting(runtime.ledger(host), id, [], closed))
  let unheld =
    list.take_while(waiting, fn(row) { !dict.has_key(held_map, row.id) })
  let start_pending = turn.starts_turn(unheld)
  case start_pending {
    False -> Nil
    True -> process.send(self, StartQueued)
  }
  Ok(start_pending)
}

fn register_session_observers(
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

fn optional_session_data(
  saved: Result(Option(a), String),
  name: String,
) -> Option(a) {
  case saved {
    Ok(found) -> found
    Error(reason) -> {
      log.warning(name <> " load skipped: " <> reason)
      None
    }
  }
}

fn initialise_session(
  host: runtime.Runtime,
  info: conversation.Info,
  home: String,
  self: Session,
) -> Result(actor.Initialised(State, Message, Session), String) {
  albedo_process.label(atom.create("albedo_session"), info.id)
  // The one write a start waits for: registration is ordered with deletion
  // claims on the writer. Orphaned shell commands end in the same turn.
  use interrupted <- result.try(register_session(host, info.id, self))
  let info = case interrupted {
    True -> session_info.Info(..info, stage: session_info.Interrupted)
    False -> info
  }
  // Watched before the read, so a move finishing in between still lands.
  moves.watch(info.id, fn(record) {
    process.send(self, MovedAway(moves.refusal(record).detail))
  })
  let moved =
    moves.moved(runtime.ledger(host), info.id)
    |> result.unwrap(None)
    |> option.map(fn(record) { moves.refusal(record).detail })
  use latest_usage <- result.try(conversation.load_usage(
    runtime.ledger(host),
    info.id,
  ))
  use spent <- result.try(conversation.load_spend(runtime.ledger(host), info.id))
  use captured <- result.try(recover_session_history(host, home, info))
  let saved_switch =
    optional_session_data(
      conversation.pending_switch(runtime.ledger(host), info.id),
      "pending switch",
    )
  let saved_side =
    optional_session_data(
      session_side_question.load(runtime.ledger(host), info.id),
      "side question",
    )
  let held_map = restore_input_holds(host, info.id, self)
  use marker <- result.try(stored_history.acp_marker(
    storage.host(runtime.ledger(host)),
    info.id,
  ))
  use pinned <- result.try(conversation.prompt_pin(
    runtime.ledger(host),
    info.id,
  ))
  use prepared_head <- result.try(conversation.prepared_head(
    runtime.ledger(host),
    info.id,
  ))
  use shells <- result.try(shell_commands.pending(runtime.ledger(host), info.id))
  process.send(self, FlushAttached)
  case conversation.resumable(info.stage) {
    True -> process.send(self, Resume)
    False -> Nil
  }
  let activity = case info.stage {
    session_info.Idle -> turn.Resting
    _ -> turn.Interrupted
  }
  // A finished command's receipt waits in the inbox; one that finished
  // before this session loaded is posted now (once: its key is its id).
  session_shell.post_finished_shell_receipts(host, info.id, shells)
  // What waits in the inbox starts a turn once the session is up. A closed
  // agent leaves the letters it was sent there.
  use start_pending <- result.try(schedule_waiting_inputs(
    host,
    info.id,
    self,
    held_map,
  ))
  case saved_switch, conversation.resumable(info.stage) {
    Some(_), False -> process.send(self, ApplyPendingSwitch)
    _, _ -> Nil
  }
  case captured.history_high_water > 0 {
    True -> process.send(self, ResumeTitle)
    False -> Nil
  }
  let generation = session_shared.new_generation()
  let state =
    session_state.State(
      title_job: None,
      title_revision: 0,
      active_output: active_output.new(home, info.id, generation)
        |> active_output.set_high_water(captured.history_high_water),
      side_question: saved_side,
      shell_commands: shells,
      shell_worker: None,
      info: info,
      acp: option.is_some(marker),
      host: host,
      kernel: None,
      released: None,
      prepared: None,
      composing_context: False,
      rest_token: 0,
      home: home,
      self: self,
      history: None,
      held_prefix: None,
      results_settled: False,
      latest_usage: latest_usage,
      spent: spent,
      activity: activity,
      pending_switch: option.map(saved_switch, fn(p) {
        session_state.PendingSwitch(p.0, p.1, p.2)
      }),
      history_rewritten: False,
      shaken: [],
      admitting: 0,
      finishing: False,
      pending_agent_close: None,
      active_submissions: [],
      sequence: 0,
      events: event_buffer.new(),
      watchers: [],
      notice: None,
      context: session_state.unprepared(),
      pin: case pinned {
        Some(#(prompt, head)) -> loop.Pinned(prompt, Some(head))
        None -> loop.Unpinned
      },
      prepared_head: prepared_head,
      last_touch: albedo_clock.monotonic_ms(),
      booting: None,
      boot_ticket: None,
      boot_token: 0,
      workspace_reset: None,
      workspace_probe: None,
      start_pending:,
      releasing: None,
      checkpointing: None,
      closing: False,
      blocked_until: 0,
      kernel_blocked: False,
      blocking: None,
      safety_halted: None,
      holding_failure: False,
      event_hold: None,
      inbox_changed_during_run: False,
      held: held_map,
      generation: generation,
      tool_progress: tool_progress_state.new(),
      progress_timer_token: 0,
      progress_timer: None,
      live_activity: session_activity.request(
        session_activity.new(usage.now()),
        captured.current_request,
      ),
      announced_status: None,
      announced_kernel: None,
      announced_glances: None,
      glances_due: GlancesDue,
      kernel_changed: KernelJobs,
      glance_timer: None,
      pending_output: [],
      output_timer: None,
      output_published_at: albedo_clock.monotonic_ms(),
      publish_output: PublishOutput,
      draft_timer: None,
      flush_draft: FlushDraft,
      landed: Landed,
      writing: 0,
      captures: [],
      moved: moved,
    )
  register_session_observers(info.id, self, host, home)
  Ok(
    actor.initialised(state)
    |> actor.returning(self)
    |> actor.selecting(
      process.new_selector()
      |> process.select(self)
      |> process.select_monitors(Down),
    ),
  )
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

/// The window this session compacts against and where it comes from.
pub fn read_compact_at(session: Session) -> Result(json.Json, String) {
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
) -> Result(Bool, String) {
  actor_call.try_call(session, 30_000, SwitchModel(caller, provider, model, _))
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

pub fn publish_acp_overlay(
  worker: Session,
  digest: acp.Digest,
  generation: Int,
  candidate: Option(acp_session.Candidate),
) -> Result(Nil, acp_session.Failure) {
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
    turn.Continue,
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

fn signals() -> session_shared.Signals(Message) {
  session_shared.Signals(
    start_queued: StartQueued,
    resume: Resume,
    collect: Collect,
    call_in_background: CallInBackground,
    refresh_requested: RefreshRequested,
    read_awaited: ReadAwaited,
    run_messages: run_messages(),
  )
}

fn boot_messages() -> session_kernel_boot.BootMessages(Message) {
  session_kernel_boot.BootMessages(
    kernel_opened: KernelOpened,
    prepared_opened: PreparedOpened,
  )
}

fn release_messages() -> session_kernel_ops.ReleaseMessages(Message) {
  session_kernel_ops.ReleaseMessages(
    released: Released,
    checkpoint_kernel: CheckpointKernel,
    idle_kernel: IdleKernel,
    release_resting: ReleaseResting,
    rest_kernel: RestKernel,
  )
}

fn workspace_messages() -> session_workspace_ops.WorkspaceMessages(Message) {
  session_workspace_ops.WorkspaceMessages(
    signals: signals(),
    boot: boot_messages(),
    workspace_reset: WorkspaceReset,
    workspace_ready: fn(token, kind, outcome) {
      WorkspaceReady(token, probe_from_kind(kind), outcome)
    },
    check_ready: fn(host, id, cwd, held) {
      check_workspace_ready_values(host, id, cwd, held)
      |> result.map_error(submission_error)
    },
  )
}

fn turn_hooks() -> session_turn.TurnHooks(Message) {
  session_turn.TurnHooks(
    signals: signals(),
    boot: boot_messages(),
    workspace: workspace_messages(),
    release: release_messages(),
    on_hold_events: hold_events,
    on_report_compaction: fn(state, run, outcome, persisted) {
      session_worker.report_finished_compaction(
        state,
        run,
        outcome,
        persisted,
        PersistCompaction,
      )
    },
    on_background_finished: BackgroundFinished,
  )
}

fn opened_hooks() -> session_kernel_boot.OpenedHooks(Message) {
  let hooks = turn_hooks()
  session_kernel_boot.OpenedHooks(
    signals: signals(),
    boot: boot_messages(),
    fail_parked: fail_parked_work,
    on_start_queued: session_turn.start_queued(_, hooks),
    on_resume: session_turn.resume(_, hooks),
  )
}

fn stop_hooks() -> session_queue.StopHooks(Message) {
  session_queue.StopHooks(
    signals: signals(),
    on_abort: Abort,
    keep_parked_acquire: keep_parked_acquire,
  )
}

fn admission_hooks() -> session_admission.AdmissionHooks(Message, Admission) {
  session_admission.AdmissionHooks(
    decided: Decided,
    committing: Committing,
    on_committed: AdmissionCommitted,
  )
}

fn cancel_outcomes() -> session_queue.CancelOutcomes(InputCancellation) {
  session_queue.CancelOutcomes(
    cancelled: Cancelled,
    interrupt_requested: InterruptRequested,
    shared_running: SharedRunning,
    not_pending: NotPending,
  )
}

fn shell_messages() -> session_shell.Messages(Message) {
  session_shell.Messages(changed: ShellChanged, ended: ShellEnded)
}

/// The messages a run's worker sends this actor.
fn run_messages() -> session_run.Messages(Message) {
  session_run.Messages(
    Publish,
    ToolProgressDelta,
    ToolProgressRunning,
    ToolProgressReset,
    ToolProgressFinish,
    Commit,
    Salvage,
    RecordContext,
    DrainSteering,
    ReportPin,
    ReportPrefix,
    ReportSent,
    ReportShellDelivery,
    ReportCompacting,
    Finished,
    Collect,
    AcquireKernel,
    RequestBoundary,
  )
}

fn probe_from_kind(kind: session_workspace_ops.ProbeKind) -> WorkspaceProbe {
  case kind {
    session_workspace_ops.ForQueue -> QueueStart
    session_workspace_ops.ForResume -> ResumeStart
  }
}

fn kind_from_probe(probe: WorkspaceProbe) -> session_workspace_ops.ProbeKind {
  case probe {
    QueueStart -> session_workspace_ops.ForQueue
    ResumeStart -> session_workspace_ops.ForResume
  }
}

fn summary_state(state: State) -> Summary {
  Summary(
    Cursor(state.generation, state.sequence),
    session_state.current_status(state),
    tool_progress_state.snapshots(state.tool_progress),
    state.live_activity,
    state.latest_usage,
    state.spent,
  )
}

/// Footer facts without a composition read. The caller prices the durable
/// request ledger and finishes the kernel observation. `glances` is what the
/// stream last published; a caller that finds none observes the composition.
fn status_state(state: State) -> fn() -> Result(StatusRead, String) {
  let ledger = runtime.ledger(state.host)
  let kernel = session_namespace.kernel_observer(state)
  // Bind the facts, not `state`, so the transcript stays in the actor.
  let #(id, cursor, status, usage, spent, glances) = #(
    state.info.id,
    Cursor(state.generation, state.sequence),
    session_state.current_status(state),
    state.latest_usage,
    state.spent,
    state.announced_glances,
  )
  fn() {
    use observed <- result.map(kernel())
    StatusRead(
      id,
      cursor,
      status,
      observed,
      usage,
      spent,
      session_cost.total(ledger, id),
      glances,
    )
  }
}

/// Queue reader admission in the caller, without retaining the actor's state.
fn capture_state(state: State) -> Result(Unobserved, Refusal) {
  let #(ledger, self) = #(runtime.ledger(state.host), state.self)
  Ok(fn() {
    use observe <- result.try(
      store.capture_snapshot(ledger, request_capture_in(self, _)),
    )
    observe()
  })
}

fn request_capture_in(
  self: Session,
  db: Option(sqlight.Connection),
) -> Result(Unobserved, Refusal) {
  // A queued request can still use db after a timeout. Keep the exclusive
  // loan until the actor replies or dies, never recycle a live connection.
  case process.subject_owner(self) {
    Error(_) -> Error(refusal.Unavailable("session capture unavailable"))
    Ok(owner) -> {
      let monitor = process.monitor(owner)
      let reply = process.new_subject()
      process.send(self, CaptureIn(db, reply))
      let outcome =
        process.new_selector()
        |> process.select(reply)
        |> process.select_specific_monitor(monitor, fn(_) {
          Error(refusal.Unavailable("session capture unavailable"))
        })
        |> process.selector_receive_forever
      process.demonitor_process(monitor)
      outcome
    }
  }
}

/// Capture metadata and live facts together while the caller holds its reader.
fn capture_in(
  state: State,
  db: Option(sqlight.Connection),
) -> Result(Unobserved, Refusal) {
  use durable <- result.try(case db {
    Some(db) -> conversation.capture_in(db, state.info.id)
    None -> conversation.capture(runtime.ledger(state.host), state.info.id)
  })
  let summary = summary_state(state)
  let shells = state.shell_commands
  use active_output <- result.try(active_output.capture(state.active_output))
  let side = state.side_question
  let kernel = session_namespace.kernel_observer(state)
  let #(host, home, id) = #(state.host, state.home, state.info.id)
  Ok(fn() {
    use kernel <- result.try(kernel() |> refusal.storage)
    use composition <- result.try(
      runtime.observe_composition(host, home, id)
      |> result.map_error(session_catalog.refuse),
    )
    Ok(Capture(
      durable.info,
      summary.cursor,
      summary.status,
      durable.pending_inputs,
      durable.input_order,
      summary.current_progress,
      durable.history_high_water,
      summary.usage,
      summary.spent,
      kernel,
      summary.activity,
      durable.created_at,
      durable.activity_at,
      durable.revision,
      durable.family,
      durable.continuation_high_water,
      durable.automatic_name,
      durable.configuration,
      composition,
      durable.preview,
      active_output,
      side,
      shells,
    ))
  })
}

fn handle_capture_in(
  state: State,
  db: Option(sqlight.Connection),
  reply: Subject(Result(Unobserved, Refusal)),
) -> actor.Next(State, Message) {
  actor.continue(session_shared.answer_captures(
    session_state.State(..state, captures: [
      fn(state) {
        let captured = capture_in(state, db)
        // The capture lane's reader owns db; finalize the statements
        // this actor left on it before the loan ends, so the reader's
        // close is complete.
        case db {
          Some(db) -> albedo_sqlite.release(db)
          None -> Nil
        }
        process.send(reply, captured)
      },
      ..state.captures
    ]),
  ))
}

fn handle_read(
  state: State,
  after: Option(Cursor),
  reply: Subject(
    Result(#(Cursor, List(json.Json), Option(Unobserved)), Refusal),
  ),
) -> actor.Next(State, Message) {
  let cursor = Cursor(state.generation, state.sequence)
  let replay = case after {
    Some(after) if after.generation == state.generation ->
      event_buffer.since(state.events, after.sequence, state.sequence)
    _ -> Error(Nil)
  }
  let page = case replay {
    Ok(events) -> Ok(#(cursor, events, None))
    Error(_) ->
      capture_state(state)
      |> result.map(fn(observe) { #(cursor, [], Some(observe)) })
  }
  session_shared.answer(state, reply, page)
}

fn cleanup_registrations(id: String) -> Nil {
  command_state.forget(id)
  mail.forget(id)
  moves.unwatch(id)
  live_forget(id)
}

fn handle(
  state: State,
  message: Message,
) -> actor.Next(session_state.State(Message), Message) {
  // Anything a client sends counts as attention; a detached session goes quiet.
  // Listing sessions reads their summaries and is not attention.
  let state = case message {
    ReadCapture(..)
    | ReadStatus(..)
    | ChangeConfiguration(..)
    | GenerateTitle(..)
    | InterruptCaptured(..)
    | ReadCommands(..)
    | Interrupt(..)
    | CancelInput(..)
    | HoldInput(..)
    | ReleaseInput(..)
    | EditInput(..)
    | Read(..)
    | ReadContext(..)
    | ChangeModel(..)
    | Compact(..)
    | ReloadData(..)
    | ChangeWorkspace(..)
    | ApplyWorkspace(..) ->
      session_state.State(..state, last_touch: albedo_clock.monotonic_ms())
    _ -> state
  }
  // Runs end in finish_turn and background_finish, which follow at once; this
  // catches a turn that never started, such as one whose kernel failed to boot.
  // Read-only requests must not apply a pending workspace here: that path
  // acknowledges the move with a writer query and can queue behind storage.
  let state = case read_only(message) {
    True -> state
    False -> session_workspace_ops.settle(state, workspace_messages())
  }
  case message {
    StartShell(id, command, reply) ->
      session_shell.start_shell(state, id, command, reply, shell_messages())
    StopShell(id, reply) -> session_shell.handle_stop_shell(state, id, reply)
    ShellEnded(id, status, code, error, reply) ->
      session_shell.handle_shell_ended(state, id, status, code, error, reply)
    ShellChanged(command, reply) ->
      session_shell.handle_shell_changed(state, command, reply)
    FlushAttached -> actor.continue(session_shared.flush_attached(state))
    ReadCapture(reply) ->
      session_shared.answer(state, reply, capture_state(state))
    CaptureIn(db, reply) -> handle_capture_in(state, db, reply)
    ReadSummary(reply) ->
      session_shared.answer(state, reply, summary_state(state))
    ReadStatus(reply) ->
      session_shared.answer(state, reply, status_state(state))
    KernelJobs ->
      actor.continue(
        session_kernel_ops.request_resting_release(state, release_messages())
        |> session_namespace.announce_kernel,
      )
    WorkspaceReset(pending, outcome) ->
      actor.continue(session_workspace_ops.workspace_reset(
        state,
        pending,
        outcome,
        workspace_messages(),
        fail_workspace_reset_parked,
      ))
    GlancesDue ->
      actor.continue(session_progress.glances_due(state, GlancesObserved))
    GlancesObserved(result) ->
      session_progress.handle_glances_observed(state, result)
    ReadAwaited(reply) ->
      session_shared.answer(
        state,
        reply,
        session_kernel_ops.awaited_observer(state),
      )
    ReadKernel(reply) ->
      session_shared.answer(
        state,
        reply,
        option.map(state.kernel, fn(session) { session.kernel }),
      )
    InboxChanged ->
      actor.continue(
        session_queue.inbox_changed(state, signals(), session_turn.start_queued(
          _,
          turn_hooks(),
        )),
      )
    MovedAway(detail) ->
      actor.continue(
        session_state.State(..session_naming.cancel(state), moved: Some(detail))
        |> session_shared.clear_event_hold,
      )
    ShakeMedia(selectors, reply) ->
      session_admission.handle_shake_media(state, selectors, reply, signals())
    SwitchModel(caller, provider, model, reply) ->
      session_admission.handle_switch_model(
        state,
        caller,
        provider,
        model,
        reply,
        signals(),
      )
    RequestBoundary(id, reply) ->
      session_worker.handle_request_boundary(state, id, reply, RestKernel)
    ChangeConfiguration(expected, patch, attachment, reply) ->
      session_admission.handle_change_configuration(
        state,
        expected,
        patch,
        attachment,
        reply,
        signals(),
        capture_state,
      )
    Resume ->
      actor.continue(session_workspace_ops.begin_workspace_probe(
        state,
        session_workspace_ops.ForResume,
        session_turn.probe_hooks(turn_hooks()),
      ))
    Rewarm ->
      session_turn.handle_rewarm(state, Rewarm, signals(), boot_messages())
    ChatNameChanged ->
      actor.continue(session_state.invalidate(
        state,
        view.StaleSettings,
        "/settings/ui",
      ))
    RenameProfiles(renames) ->
      session_admission.handle_rename_profiles(state, renames)
    KernelOpened(token, result) ->
      session_kernel_boot.handle_kernel_opened(
        state,
        token,
        result,
        opened_hooks(),
      )
    PreparedOpened(token, result) ->
      session_kernel_boot.handle_prepared_opened(
        state,
        token,
        result,
        opened_hooks(),
      )
    ContextComposed(result) -> actor.continue(context_composed(state, result))
    ContextRebuilt(snapshot) -> actor.continue(context_rebuilt(state, snapshot))
    AcquireKernel(id, reply) ->
      session_kernel_boot.acquire_kernel(
        state,
        id,
        reply,
        AcquireKernel(id, reply),
        boot_messages(),
      )
    EnsureKernel(reply) ->
      session_kernel_boot.ensure_kernel(
        state,
        reply,
        EnsureKernel(reply),
        boot_messages(),
      )
    RestKernel(id, token) ->
      session_kernel_ops.handle_rest_kernel(
        state,
        id,
        token,
        release_messages(),
      )
    IdleKernel(token) ->
      session_kernel_ops.handle_idle_kernel(state, token, release_messages())
    WorkspaceReady(token, purpose, result) ->
      actor.continue(session_workspace_ops.workspace_ready(
        state,
        token,
        kind_from_probe(purpose),
        result,
        session_turn.probe_hooks(turn_hooks()),
      ))
    StartQueued ->
      actor.continue(session_turn.start_queued(
        session_state.State(..state, start_pending: False),
        turn_hooks(),
      ))
    UserTurnQueued ->
      actor.continue(session_turn.start_queued(
        session_state.State(..state, kernel_blocked: False),
        turn_hooks(),
      ))
    EventHoldLapsed(until) ->
      session_queue.handle_event_hold_lapsed(
        state,
        until,
        session_turn.start_queued(_, turn_hooks()),
      )
    AdmitOperation(operation, submission, observed_answer, committed, reply) ->
      session_admission.admit_operation(
        state,
        operation,
        submission,
        observed_answer,
        committed,
        reply,
        admission_hooks(),
      )
    AdmitACP(operation, submission, digest, committed, reply) ->
      session_admission.handle_admit_acp(
        state,
        operation,
        submission,
        digest,
        committed,
        reply,
        admission_hooks(),
      )
    AdmissionCommitted(submission, result, committed) ->
      session_admission.admission_committed(
        state,
        submission,
        result,
        committed,
        signals(),
        TitleFinished,
      )
    PublishACPOverlay(digest, generation, candidate, reply) ->
      session_admission.handle_publish_acp_overlay(
        state,
        digest,
        generation,
        candidate,
        reply,
        signals(),
      )
    Abort(id) ->
      session_queue.handle_abort(state, id, fn(state, run, failure) {
        session_turn.finish_run(state, run, failure, turn_hooks())
      })
    DropQueued(ids, reply) ->
      session_shared.transition(
        reply,
        session_queue.drop_queued_in(state, ids, signals()),
      )
    ArrangeQueue(ids, reply) ->
      session_shared.transition(
        reply,
        session_queue.arrange_queue_in(state, ids),
      )
    HoldInput(id, reply) ->
      session_shared.transition(
        reply,
        session_queue.hold_input_in(state, id, hold_ms, HoldLapsed),
      )
    HoldLapsed(id, deadline) ->
      session_queue.handle_hold_lapsed(
        state,
        id,
        deadline,
        signals(),
        session_turn.start_queued(_, turn_hooks()),
      )
    ReleaseInput(id, reply) ->
      session_shared.answer(
        session_queue.release_input_in(
          state,
          id,
          signals(),
          session_turn.start_queued(_, turn_hooks()),
        ),
        reply,
        Nil,
      )
    QuietTurn(reply) -> session_queue.handle_quiet_turn(state, reply)
    EditInput(submission, reply) ->
      session_shared.transition(
        reply,
        session_queue.edit_input_in(
          state,
          submission,
          signals(),
          session_turn.start_queued(_, turn_hooks()),
        ),
      )
    ReadCommands(reply) -> handle_read_commands(state, reply)
    ReadSelection(reply) ->
      session_shared.answer(
        state,
        reply,
        session_shared.model_selection(state.info),
      )
    CancelInput(id, digest, reply) ->
      session_queue.handle_cancel_input(
        state,
        id,
        digest,
        reply,
        cancel_outcomes(),
        signals(),
        Abort,
      )
    InterruptCaptured(observed, reply) ->
      session_queue.handle_interrupt_captured(
        state,
        observed,
        reply,
        Interruption,
        Abort,
      )
    Interrupt(reply) ->
      session_queue.handle_interrupt(state, reply, stop_hooks())
    ChangeWorkspace(request, reply) ->
      session_workspace_ops.handle_change_workspace(
        state,
        request,
        reply,
        signals(),
      )
    ApplyWorkspace(reply) ->
      session_workspace_ops.handle_apply_workspace(
        state,
        reply,
        ApplyWorkspace(reply),
        workspace_messages(),
      )
    ChangeModel(model, provider_name, effort, reply) ->
      session_admission.handle_change_model(
        state,
        model,
        provider_name,
        effort,
        reply,
        signals(),
      )
    UpgradeKernel(reply) ->
      session_kernel_ops.begin_upgrade(
        state,
        reply,
        UpgradeKernel(reply),
        UpgradeCompletion,
        signals(),
        boot_messages(),
      )
    UpgradeCompletion(outcome, reply) ->
      session_kernel_ops.upgraded_kernel(state, outcome, reply, signals())
    RestartKernel(by, reply) ->
      session_kernel_ops.begin_restart(
        state,
        by,
        reply,
        RestartKernel(by, reply),
        KernelRestart,
        KernelRestarted,
        stop_hooks(),
        boot_messages(),
      )
    KernelRestarted(stopped, report, reply) ->
      session_shared.answer(state, reply, result.replace(stopped, report))
    ReadFast(reply) -> session_admission.handle_read_fast(state, reply)
    ReadEffort(reply) ->
      session_shared.answer(state, reply, session_provider.read_effort(state))
    ChangeEffort(level, reply) ->
      session_admission.handle_change_effort(state, level, reply, signals())
    ReadCompactAt(reply) ->
      session_shared.answer(
        state,
        reply,
        session_provider.read_compact_at(state),
      )
    ChangeCompactAt(tokens, reply) ->
      session_admission.handle_change_compact_at(
        state,
        tokens,
        reply,
        signals(),
      )
    ExtensionChanged(url, reply) ->
      session_shared.answer(
        session_state.invalidate(state, view.StaleExtension, url),
        reply,
        Nil,
      )
    ReadName(reply) ->
      session_shared.answer(state, reply, session_naming.read(state))
    AskSideQuestion(id, question, reply) ->
      session_side.ask_side(
        state,
        id,
        question,
        reply,
        AskSideQuestion(id, question, reply),
        SideQuestionFinished(id, _),
        boot_messages(),
      )
    SideQuestionFinished(id, outcome) ->
      session_side.finish_side(state, id, outcome)
    CancelSideQuestion(id, reply) ->
      session_side.handle_cancel_side_question(state, id, reply)
    DismissSideQuestion(id, dismissed, reply) ->
      session_side.handle_dismiss_side_question(state, id, dismissed, reply)
    ClaimSideContinuation(id, target, reply) ->
      session_side.handle_claim_side_continuation(state, id, target, reply)
    SettleSideContinuation(id, target, created) ->
      session_side.handle_settle_side_continuation(state, id, target, created)
    GenerateTitle(reply) ->
      session_shared.transition(
        reply,
        session_naming.regenerate(state, TitleFinished),
      )
    TitleFinished(revision, outcome) ->
      actor.continue(session_naming.finish(
        state,
        revision,
        outcome,
        session_shared.synced_spend,
      ))
    ChangeName(name, reply) ->
      session_shared.transition(reply, session_naming.select(state, name))
    SuggestName(name, reply) ->
      session_shared.transition(reply, session_naming.suggest(state, name))
    ReloadData(reply) ->
      session_admission.handle_reload_data(
        state,
        reply,
        ReloadData(reply),
        boot_messages(),
      )
    RefreshRequested(reason) ->
      session_admission.handle_refresh_requested(
        state,
        reason,
        RefreshRequested(reason),
        boot_messages(),
      )
    PersistCompaction(id, response) ->
      actor.continue(session_worker.persist_compaction(
        state,
        id,
        response,
        PersistCompaction,
      ))
    AdmitCompaction(id, strategy, reply) ->
      session_worker.handle_admit_compaction(
        state,
        id,
        strategy,
        reply,
        signals(),
        fn(state, strategy, action_id, compact_reply) {
          handle(state, Compact(strategy, action_id, compact_reply))
        },
      )
    Compact(strategy, action_id, reply) ->
      session_worker.handle_compact(
        state,
        strategy,
        action_id,
        reply,
        Compact(strategy, action_id, reply),
        signals(),
        boot_messages(),
        PersistCompaction,
      )
    StopJob(id, reply) -> handle_stop_job(state, id, reply)
    Watch(owner, key, notify) ->
      session_progress.handle_watch(state, owner, key, notify)
    Unwatch(owner, key) -> session_progress.handle_unwatch(state, owner, key)
    Consumed(owner, key, cursor, wake_consumed) ->
      session_progress.handle_consumed(
        state,
        owner,
        key,
        cursor.generation,
        cursor.sequence,
        wake_consumed,
      )
    Read(after, reply) -> handle_read(state, after, reply)
    CatalogLoaded -> session_admission.handle_catalog_loaded(state)
    AgentProgress(text) ->
      actor.continue(session_state.emit(state, view.Note("agent", text)))
    Publish(id, event, reply) ->
      session_worker.handle_publish(state, id, event, reply, signals())
    ToolProgressDelta(id, step, attempt, output_index, name, fragment, reply) ->
      session_progress.tool_progress_delta(
        state,
        id,
        step,
        attempt,
        output_index,
        name,
        fragment,
        reply,
        ProgressFlush,
      )
    ToolProgressRunning(
      id,
      step,
      attempt,
      output_index,
      tool_call_id,
      name,
      reply,
    ) ->
      session_progress.tool_progress_running(
        state,
        id,
        step,
        attempt,
        output_index,
        tool_call_id,
        name,
        reply,
        ProgressFlush,
      )
    ToolProgressReset(id, attempt, reply) ->
      session_progress.tool_progress_reset(state, id, attempt, reply)
    ToolProgressFinish(id, progress_id, reply) ->
      session_progress.tool_progress_finish(
        state,
        id,
        progress_id,
        reply,
        ProgressFlush,
      )
    ProgressFlush(token) -> session_progress.tool_progress_flush(state, token)
    PublishOutput ->
      actor.continue(session_state.flush_output(
        session_state.State(..state, output_timer: None),
      ))
    FlushDraft ->
      actor.continue(
        session_state.State(
          ..state,
          draft_timer: None,
          active_output: active_output.flush_text(state.active_output),
        ),
      )
    CheckpointKernel(token) ->
      session_kernel_ops.handle_checkpoint_kernel(state, token, Checkpointed)
    Checkpointed -> session_kernel_ops.handle_checkpointed(state)
    ApplyPendingSwitch -> session_admission.handle_apply_pending_switch(state)
    ResumeTitle ->
      actor.continue(session_naming.resume_initial(state, TitleFinished))
    Commit(
      id,
      [],
      stage,
      _,
      _,
      conversation.Follow(None, None, None, _, []),
      answer,
      ack,
    ) -> session_worker.commit_empty_step(state, id, stage, answer, ack)
    Commit(id, inputs, stage, thought_ms, tool, follow, answer, ack) ->
      session_worker.handle_commit(
        state,
        id,
        inputs,
        stage,
        thought_ms,
        tool,
        follow,
        answer,
        ack,
      )
    Salvage(id, reason, answer, ack) ->
      session_worker.handle_salvage(state, id, reason, answer, ack)
    Landed(continue) -> handle_landed(state, continue)
    // The running turn takes what steers it from the inbox at each step; what
    // waits for the turn to end stays there and starts the next one.
    DrainSteering(id, answer, ack) ->
      session_worker.handle_drain_steering(state, id, answer, ack)
    ReportPin(id, head, reply) ->
      session_worker.handle_report_pin(state, id, head, reply)
    ReportPrefix(id, prefix, reply) ->
      session_worker.handle_report_prefix(state, id, prefix, reply)
    ReportShellDelivery(id, texts, reply) ->
      session_shell.handle_report_shell_delivery(state, id, texts, reply)
    ReportSent(id, call, reply) ->
      session_worker.handle_report_sent(state, id, call, reply, signals())
    ReportCompacting(id, update, reply) ->
      session_worker.handle_report_compacting(state, id, update, reply)
    CallInBackground(request, prefix, reply) ->
      actor.continue(session_turn.start_background(
        state,
        request,
        prefix,
        reply,
        turn_hooks(),
      ))
    BackgroundFinished(id, started, outcome) ->
      session_turn.handle_background_finished(
        state,
        id,
        started,
        outcome,
        turn_hooks(),
      )
    RecordContext(id, snapshot, compacted, reply) ->
      session_progress.handle_record_context(
        state,
        id,
        snapshot,
        compacted,
        reply,
      )
    ReadContext(reply) -> session_shared.transition(reply, context_read(state))
    Finished(id, outcome) ->
      session_worker.handle_finished(state, id, outcome, turn_hooks())
    Down(process.ProcessDown(_, pid, _)) ->
      session_worker.session_process_down(state, pid, turn_hooks())
    Down(_) -> actor.continue(state)
    Idle(reply) -> session_kernel_ops.handle_idle(state, reply, Report)
    // Expiry decides on reports taken earlier in its sweep; deciding again
    // here, where boots start, keeps the file for one begun since.
    ExpireState(reply) -> session_kernel_ops.handle_expire_state(state, reply)
    Release(reply, automatic, budget) ->
      session_kernel_ops.begin_release(
        state,
        Some(reply),
        automatic,
        budget,
        release_messages(),
      )
    ReleaseResting ->
      session_kernel_ops.begin_release(
        state,
        None,
        True,
        False,
        release_messages(),
      )
    Released(kernel, saved, reply, automatic, budget) ->
      session_kernel_ops.handle_released(
        state,
        kernel,
        saved,
        reply,
        automatic,
        budget,
        Collect,
      )
    EvictHistory(reply) ->
      session_kernel_ops.handle_evict_history(state, reply, Collect)
    Collect -> {
      collect()
      actor.continue(state)
    }
    CollectQuiet -> {
      quiet(state.self, CollectQuiet)
      actor.continue(state)
    }
    ClaimDeletion(request, token, deadline, reply) ->
      session_kernel_ops.handle_claim_deletion(
        state,
        request,
        token,
        deadline,
        reply,
        signals(),
      )
    CloseAgent(reply) ->
      session_kernel_ops.handle_close_agent(
        state,
        reply,
        CloseAgent(reply),
        Deleted,
        stop_hooks(),
        boot_messages(),
      )
    CloseForDeletion(reply) ->
      session_kernel_ops.handle_close_for_deletion(state, reply, Deleted)
    Deleted(outcome, reply) ->
      session_kernel_ops.handle_deleted(
        state,
        outcome,
        reply,
        cleanup_registrations,
      )
    Close(reply) ->
      session_kernel_ops.handle_close(state, reply, cleanup_registrations)
    Unload(_) | StartSummary(..) | RewindHistory(..) ->
      session_kernel_ops.check_children(
        state,
        message,
        signals(),
        ChildrenObserved,
        finish_idle_work,
      )
    ChildrenObserved(work, children_busy) ->
      finish_idle_work(state, work, children_busy)
  }
}

fn handle_read_commands(
  state: State,
  reply: Subject(
    Result(#(List(command.Command(command.Context)), command.Context), String),
  ),
) -> actor.Next(State, Message) {
  let host = state.host
  let id = state.info.id
  let cwd = state.info.cwd
  runtime.peek_commands_async(host, id, cwd, process.send(reply, _))
  actor.continue(state)
}

fn handle_stop_job(
  state: State,
  id: String,
  reply: Subject(Result(Nil, command.StateError)),
) -> actor.Next(State, Message) {
  case state.kernel {
    Some(kernel) ->
      session_shared.answer(
        state,
        reply,
        runtime.stop_job(kernel, id)
          |> result.map_error(fn(error) {
            case error {
              python.JobNotFound -> command.JobNotFound
              python.StopFailed(detail) -> command.Other(detail)
            }
          }),
      )
    // A kernel is released only with no live job, so none runs now.
    None -> session_shared.answer(state, reply, Error(command.JobNotFound))
  }
}

fn handle_landed(
  state: State,
  continue: fn(State) -> State,
) -> actor.Next(State, Message) {
  let state = continue(session_state.State(..state, writing: state.writing - 1))
  actor.continue(session_shared.answer_captures(state))
}

fn finish_idle_work(
  state: State,
  work: Message,
  children_busy: Bool,
) -> actor.Next(State, Message) {
  // The actor may have admitted new work while the family was observed.
  case work {
    Unload(reply) ->
      session_kernel_ops.finish_unload(
        state,
        children_busy,
        reply,
        signals(),
        cleanup_registrations,
      )
    StartSummary(checkpoint, instructions, out, ack) ->
      session_kernel_ops.finish_start_summary(
        state,
        children_busy,
        ack,
        work,
        signals(),
        boot_messages(),
        session_worker.start_summary(
          _,
          checkpoint,
          instructions,
          out,
          ack,
          signals(),
        ),
      )
    RewindHistory(archive_id, checkpoint, summary, expected_last, reply) ->
      session_kernel_ops.finish_rewind_history(
        state,
        children_busy,
        archive_id,
        checkpoint,
        summary,
        expected_last,
        reply,
        signals(),
        cleanup_registrations,
      )
    _ -> actor.continue(state)
  }
}

fn keep_parked_acquire(work: Message) -> Bool {
  case work {
    AcquireKernel(_, reply) -> {
      process.send(reply, Error(session_kernel_boot.acquire_refused))
      False
    }
    EnsureKernel(reply) -> {
      process.send(reply, Error(session_kernel_boot.ensure_closing))
      False
    }
    _ -> True
  }
}

fn fail_parked_work(state: State, work: Message, why: String) -> State {
  case work {
    StartQueued ->
      session_turn.blocked_queued(
        state,
        why
          <> "; queued inputs are retained. Fix the startup problem and send another message, or use /cd to change workspace",
        None,
      )
    Resume ->
      session_state.State(..state, activity: turn.Resting)
      |> session_state.emit(view.error(why))
    Compact(_, action_id, reply) -> {
      session_worker.finish_compaction(
        state,
        action_id,
        reply,
        Error(refusal.Unavailable(why)),
        PersistCompaction,
      )
      state
    }
    AcquireKernel(_, reply) | EnsureKernel(reply) -> {
      process.send(reply, Error(why))
      state
    }
    UpgradeKernel(reply) -> {
      process.send(reply, Error(refusal.Unavailable(why)))
      state
    }
    // Nothing booted, so the restart has only saved variables to drop.
    RestartKernel(_, _) | CloseAgent(_) -> {
      process.send(state.self, work)
      state
    }
    StartSummary(_, _, _, ack) -> {
      process.send(ack, Error(refusal.Unavailable(why)))
      state
    }
    AskSideQuestion(_, _, reply) -> {
      process.send(reply, Error(side_question.NoContext(why)))
      state
    }
    _ -> state
  }
}

fn fail_workspace_reset_parked(
  state: State,
  message: Message,
  error: String,
) -> State {
  case message {
    ApplyWorkspace(reply) -> {
      process.send(reply, Error(error))
      state
    }
    StartQueued -> session_turn.failed_queued(state, error, signals())
    Compact(_, action_id, reply) -> {
      session_worker.finish_compaction(
        state,
        action_id,
        reply,
        Error(refusal.Unavailable(error)),
        PersistCompaction,
      )
      state
    }
    _ -> {
      process.send(state.self, message)
      state
    }
  }
}

fn hold_events(state: State, until: Int, delay: Int) -> State {
  case state.event_hold {
    Some(#(current, _)) if current == until -> state
    _ -> {
      let state = session_shared.clear_event_hold(state)
      let timer = process.send_after(state.self, delay, EventHoldLapsed(until))
      session_state.State(..state, event_hold: Some(#(until, timer)))
      |> session_state.announce
    }
  }
}

/// Whether a message must bypass normal turn and workspace-move settlement.
fn read_only(message: Message) -> Bool {
  case message {
    SideQuestionFinished(..)
    | CancelSideQuestion(..)
    | DismissSideQuestion(..)
    | ClaimSideContinuation(..)
    | SettleSideContinuation(..)
    | CollectQuiet
    | ShellEnded(_, _, _, _, _)
    | ShellChanged(_, _)
    | StopShell(_, _)
    | StartShell(_, _, _)
    | FlushAttached
    | ReadCapture(_)
    | CaptureIn(_, _)
    | Released(..)
    | Deleted(_, _)
    | ChildrenObserved(_, _)
    | WorkspaceReset(_, _)
    | ReadSummary(_)
    | ReadStatus(_)
    | ReadAwaited(_)
    | ReadKernel(_)
    | ReadCommands(_)
    | ReadSelection(_)
    | ReadEffort(_)
    | ReadFast(_)
    | ReadCompactAt(_)
    | ExtensionChanged(..)
    | ReadName(_)
    | Read(_, _)
    | ReadContext(_)
    | QuietTurn(_)
    | Idle(_) -> True
    _ -> False
  }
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
    command.EffortSelect(level) ->
      call_json_state(session, ChangeEffort(level, _))
    command.ExtensionChanged(url) ->
      actor_call.try_call(session, 5000, ExtensionChanged(url, _))
      |> result.replace(command.JsonState(json.null()))
      |> result.replace_error(command.SessionUnavailable)
    command.NameGet -> call_json_state(session, ReadName)
    command.NameSelect(name) -> call_json_state(session, ChangeName(name, _))
    command.NameSuggest(name) -> call_json_state(session, SuggestName(name, _))
    command.CompactAtGet ->
      read_compact_at(session)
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
        command.JsonState(
          json.object([
            #("state", json.string(report.state)),
            #("strategy", json.nullable(report.effective_strategy, json.string)),
            #(
              "message",
              json.string(option.unwrap(
                report.failure,
                "Compaction " <> report.state,
              )),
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
    command.ReloadCatalogs ->
      runtime.reload_catalogs(host, id)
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
    // again: it clears a workspace block instead of waiting for one.
    command.Submit(display, text, client) ->
      inbox.post(
        runtime.ledger(host),
        id,
        "command",
        Submission(
          display,
          text,
          client,
          turn.Chat,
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
    command.QuietTurn ->
      actor_call.try_call(session, 15_000, QuietTurn)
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
            #("state", json.string(report.state)),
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

fn check_workspace_ready_values(
  host: runtime.Runtime,
  session_id: String,
  cwd: String,
  kernel_held: Bool,
) -> Result(Nil, SubmissionError) {
  case location.parse(cwd) {
    // A kernel the session holds (attached, or reattaching through its
    // outbox) needs nothing from here: a dropped connection is its bridge's
    // to recover, and a host only matters again once that gives up.
    Ok(location.Remote(..)) if kernel_held -> Ok(Nil)
    Ok(location.Remote(..) as at) ->
      case location.ssh_target(at) {
        Error(Nil) -> Ok(Nil)
        Ok(target) -> {
          // A record can be attached even when provisioning a new bundle fails.
          use <- bool.guard(
            python.recorded_for(runtime.ledger(host), session_id),
            Ok(Nil),
          )
          case ssh.ready(target, 3000) {
            Ok(_) | Error(hosts.Warming) -> Ok(Nil)
            // The turn waits blocked with ssh's words, and a sign-in (the
            // tui's ctrl+l) lets the next try through.
            Error(failure) -> Error(Rejected(hosts.describe(target, failure)))
          }
        }
      }
    _ ->
      case lifecycle.directory(cwd) {
        True -> Ok(Nil)
        False -> Error(WorkspaceMissing(cwd))
      }
  }
}

fn collect() -> Nil {
  let _collected = garbage_collect()
  Nil
}

/// Marks the actor active. One timer follows a burst: messages only mark it
/// dirty and never add timers. The flags live in the process dictionary, so
/// marking costs no state update on every message.
fn activity(subject: Subject(Message), message: Message) -> Nil {
  flag.set(AlbedoSessionDirty)
  case flag.is_set(AlbedoSessionCollecting) {
    True -> Nil
    False -> {
      flag.set(AlbedoSessionCollecting)
      later(subject, message)
    }
  }
}

/// The burst timer fired. Wait for another quiet period when messages arrived
/// since. Otherwise hibernate, which collects the heap.
fn quiet(subject: Subject(Message), message: Message) -> Nil {
  case flag.clear(AlbedoSessionDirty) {
    True -> later(subject, message)
    False -> {
      let _cleared = flag.clear(AlbedoSessionCollecting)
      let _hibernated = hibernate()
      Nil
    }
  }
}

fn later(subject: Subject(Message), message: Message) -> Nil {
  let _timer = albedo_clock.send_after(subject, 100, message)
  Nil
}

/// The session actor's process dictionary keys.
type Flag {
  AlbedoSessionDirty
  AlbedoSessionCollecting
}

@external(erlang, "erlang", "hibernate")
fn hibernate() -> Dynamic

@external(erlang, "erlang", "garbage_collect")
fn garbage_collect() -> Bool

/// Live session actors by id. A session registers itself when it starts and is
/// forgotten when it closes, so a registry that restarts after a crash adopts
/// the sessions still running instead of starting a second actor for one.
/// The table is `albedo_sessions`.
fn live_sessions() -> Registry(String, Session) {
  registry.new(atom.create("albedo_sessions"))
}

fn live_register(session: String, subject: Session) -> Nil {
  registry.register(live_sessions(), session, subject)
}

fn live_forget(session: String) -> Nil {
  registry.forget(live_sessions(), session)
}

fn live_find(session: String) -> Result(Session, Nil) {
  registry.lookup(live_sessions(), session)
}

fn owner_alive(session: Session) -> Bool {
  case process.subject_owner(session) {
    Ok(pid) -> process.is_alive(pid)
    Error(_) -> False
  }
}

/// The session's actor when one is already running, so nobody starts another.
pub fn live(id: String) -> Option(Session) {
  case live_find(id) {
    Ok(session) ->
      case owner_alive(session) {
        True -> Some(session)
        False -> None
      }
    Error(_) -> None
  }
}

/// The prepared request a client reads at rest. A released session holds none
/// (its actor keeps no request sections), so the last turn call is rebuilt from
/// the transcript, as the cache warmer does after a restart, and kept until the
/// next release or history eviction so a polling client does not rebuild it.
/// The rebuild projects the whole history and can outlast a reader's wait, so
/// it runs beside the actor and readers see a pending snapshot until it lands
/// (albedo-suite). A session without a composition, as after a daemon
/// restart, asks for one first.
fn context_read(state: State) -> #(State, context_snapshot.Snapshot) {
  case
    context_snapshot.identity(state.context),
    turn.running(state.activity),
    state.kernel
  {
    None, None, None ->
      case state.composing_context, session_state.composition(state) {
        True, _ -> #(state, rebuilding_context())
        False, Some(composition) -> #(
          rebuild_context(state, composition),
          rebuilding_context(),
        )
        False, None -> {
          let self = state.self
          runtime.prepare_session_async(
            state.host,
            state.info.id,
            state.info.cwd,
            fn(result) { process.send(self, ContextComposed(result)) },
          )
          #(
            session_state.State(..state, composing_context: True),
            rebuilding_context(),
          )
        }
      }
    _, _, _ -> #(state, state.context)
  }
}

fn rebuilding_context() -> context_snapshot.Snapshot {
  context_snapshot.pending("rebuilding the last request; reading again shortly")
}

/// Rebuilds the last request, or previews the first, in a process of its own
/// that answers with `ContextRebuilt`. The worker's copy of the state is its
/// own: the history it loads and any credentials it refreshes go with it.
fn rebuild_context(state: State, composition: runtime.Prepared) -> State {
  let self = state.self
  process.spawn_unlinked(fn() {
    process.send(self, ContextRebuilt(rebuilt_context(state, composition)))
  })
  session_state.State(..state, composing_context: True)
}

fn rebuilt_context(
  state: State,
  composition: runtime.Prepared,
) -> context_snapshot.Snapshot {
  case session_last_call.restore_context(state) {
    #(state, Some(#(request, observation, protocol, route))) -> {
      let rebuilt =
        context_snapshot.from_request(
          Some(usage.now()),
          state.info.provider,
          conversation.protocol(protocol),
          protocol,
          route,
          request,
          observation,
        )
      case state.latest_usage {
        Some(metadata) -> context_snapshot.with_usage(rebuilt, metadata)
        None -> rebuilt
      }
    }
    #(state, None) -> preview_context(state, composition)
  }
}

/// What a session that has sent nothing would send first: its instructions
/// and tools around an empty conversation (albedo-suite). Kept like a rebuilt
/// request until the first turn records the real one. A session whose last
/// turn used another model stays pending: an empty conversation would
/// misstate it.
fn preview_context(
  state: State,
  composition: runtime.Prepared,
) -> context_snapshot.Snapshot {
  let unsent = fn(reason) {
    context_snapshot.pending("cannot preview the first request: " <> reason)
  }
  case requests.last_turn(runtime.ledger(state.host), state.info.id) {
    Ok(None) ->
      case session_provider.configured_client(state) {
        Error(reason) -> unsent(reason)
        Ok(#(state, upstream)) ->
          case
            loop.rebuild_observed(
              state.host,
              composition,
              state.info.model,
              upstream.resolved_effort,
              state.pin,
              upstream,
              [],
              None,
              None,
            )
          {
            Error(reason) -> unsent(reason)
            Ok(#(request, _, observation)) ->
              context_snapshot.from_request(
                Some(usage.now()),
                state.info.provider,
                conversation.protocol(upstream.protocol),
                upstream.protocol,
                clip_cost.route(
                  upstream.endpoint,
                  request.model,
                  upstream.images,
                ),
                request,
                observation,
              )
          }
      }
    _ ->
      context_snapshot.pending(
        "no provider request to rebuild: the last turn used another model or provider",
      )
  }
}

/// Keeps a rebuilt snapshot unless a turn, a kernel or another snapshot came
/// meanwhile, and has readers read again.
fn context_rebuilt(state: State, snapshot: context_snapshot.Snapshot) -> State {
  let state = session_state.State(..state, composing_context: False)
  case
    context_snapshot.identity(state.context),
    turn.running(state.activity),
    state.kernel
  {
    None, None, None -> session_state.State(..state, context: snapshot)
    _, _, _ -> state
  }
  |> session_state.invalidate(
    view.StaleContext,
    "/sessions/" <> state.info.id <> "/context",
  )
}

/// Keeps the composition a context read asked for, unless a kernel or turn
/// brought one meanwhile, and has readers read again.
fn context_composed(
  state: State,
  result: Result(runtime.Prepared, python.Error),
) -> State {
  let state = session_state.State(..state, composing_context: False)
  case result, session_state.composition(state) {
    Ok(prepared), None if prepared.cwd == state.info.cwd ->
      session_state.State(..state, prepared: Some(prepared))
    _, _ -> state
  }
  |> session_state.invalidate(
    view.StaleContext,
    "/sessions/" <> state.info.id <> "/context",
  )
}
