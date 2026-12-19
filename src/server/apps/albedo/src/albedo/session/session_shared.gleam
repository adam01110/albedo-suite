//// Shared internal state predicates, observation helpers, inbox reading, and
//// submission preparation used across session coordinator sibling modules.

import albedo/acp/acp_session
import albedo/composition/selection
import albedo/history/conversation
import albedo/history/projection as history_projection
import albedo/kernel/state_file
import albedo/observation/bus
import albedo/observation/context_snapshot
import albedo/observation/events as view
import albedo/observation/tool_progress as tool_progress_state
import albedo/refusal.{type Refusal}
import albedo/runtime
import albedo/session/inbox
import albedo/session/session_history
import albedo/session/session_last_call
import albedo/session/session_namespace
import albedo/session/session_provider
import albedo/session/session_run
import albedo/session/session_state.{type State}
import albedo/session/turn.{type Submission}
import albedo/storage/requests
import albedo/usage/session_cost
import albedo/usage/usage
import albedo_env/log
import albedo_file
import albedo_model as types
import albedo_process
import albedo_process/actor_call
import albedo_sdk/command
import albedo_sdk/compaction
import albedo_sdk/extension
import albedo_sdk/family as families
import albedo_sdk/history as stored_history
import albedo_sdk/storage
import albedo_sdk/transcript
import gleam/bit_array
import gleam/bool
import gleam/crypto
import gleam/dict
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

@internal
pub type Signals(message) {
  Signals(
    start_queued: message,
    resume: message,
    collect: message,
    call_in_background: fn(
      types.Request,
      requests.Prefix,
      Subject(Result(compaction.Answer, String)),
    ) -> message,
    refresh_requested: fn(String) -> message,
    read_awaited: fn(Subject(fn() -> Bool)) -> message,
    run_messages: session_run.Messages(message),
  )
}

@internal
pub fn answer(
  state: State(message),
  reply: Subject(a),
  value: a,
) -> actor.Next(State(message), message) {
  process.send(reply, value)
  actor.continue(state)
}

@internal
pub fn transition(
  reply: Subject(a),
  outcome: #(State(message), a),
) -> actor.Next(State(message), message) {
  process.send(reply, outcome.1)
  actor.continue(outcome.0)
}

/// `write` for `write_then`, answering also the history's boundary right
/// after it: the session publishes the rows that commit wrote, not ones a
/// commit queued after it already added.
@internal
pub fn with_boundary(
  state: State(message),
  write: fn() -> Result(a, String),
) -> fn() -> Result(#(a, conversation.Snapshot), String) {
  let #(ledger, session) = #(runtime.ledger(state.host), state.info.id)
  fn() {
    use value <- result.try(write())
    use boundary <- result.try(conversation.committed_snapshot(ledger, session))
    Ok(#(value, boundary))
  }
}

@internal
pub fn new_generation() -> String {
  crypto.strong_random_bytes(16) |> bit_array.base64_url_encode(False)
}

/// Remove the saved variables after a session has stopped.
@internal
pub fn discard_state(home: String, id: String) -> Nil {
  case state_file.path(home, id) {
    Some(path) -> discard(path)
    None -> Nil
  }
}

/// Delete the namespace checkpoint and its session-owned sidecars.
fn discard(path: String) -> Nil {
  albedo_file.delete(path)
  state_file.discard_sidecars(path)
}

@internal
pub fn kill(pid: process.Pid) -> Nil {
  albedo_process.unlink_and_kill(pid)
}

/// Whether a release or workspace reset is replacing the kernel. Each ends by
/// setting the kernel itself (a release keeps the handle it began with), which
/// would undo a reload applied meanwhile, so reloads park until it ends.
@internal
pub fn replacing_kernel(state: State(message)) -> Bool {
  state.workspace_reset != None || state.releasing != None
}

@internal
pub fn uses_kernel_transition(state: State(message)) -> Bool {
  replacing_kernel(state) || state.closing || state.checkpointing != None
}

/// Running, or booting a kernel that restores the saved state.
@internal
pub fn uses_kernel(state: State(message)) -> Bool {
  turn.running(state.activity) != None
  || state.booting != None
  || uses_kernel_transition(state)
}

/// Whether a turn is waiting for the kernel to boot before it can start.
@internal
pub fn waiting_turn(state: State(message), signals: Signals(message)) -> Bool {
  case state.booting {
    Some(#(_, parked)) ->
      list.contains(parked, signals.start_queued)
      || list.contains(parked, signals.resume)
    None -> False
  }
}

/// Running a turn, or about to once the kernel is up.
@internal
pub fn busy(state: State(message), signals: Signals(message)) -> Bool {
  turn.running(state.activity) != None || waiting_turn(state, signals)
}

/// Interrupt the live kernel, if there is one.
@internal
pub fn interrupt_kernel(state: State(message)) -> Nil {
  case state.kernel {
    Some(kernel) -> runtime.interrupt(kernel)
    None -> Nil
  }
}

/// The run an interrupt can still stop. Once its end is being committed the
/// outcome is fixed, so the run has already ended for an interrupt.
@internal
pub fn interruptible_run(state: State(message)) -> Option(turn.Run) {
  use <- bool.guard(when: state.finishing, return: None)
  turn.running(state.activity)
}

/// The running turn cancelled, keeping the tools of the calls the model was
/// still writing for the turn's salvage.
@internal
pub fn cancel_turn(state: State(message)) -> turn.Activity {
  turn.cancel(
    state.activity,
    tool_progress_state.generating(state.tool_progress),
  )
}

@internal
pub fn clear_event_hold(state: State(message)) -> State(message) {
  case state.event_hold {
    Some(#(_, timer)) -> {
      process.cancel_timer(timer)
      session_state.State(..state, event_hold: None)
    }
    None -> state
  }
}

@internal
pub fn answer_captures(state: State(message)) -> State(message) {
  case state.writing == 0 && state.admitting == 0, state.captures {
    True, [_, ..] as waiting -> {
      let state =
        session_state.flush_output(session_state.State(..state, captures: []))
      list.each(list.reverse(waiting), fn(capture) { capture(state) })
      state
    }
    _, _ -> state
  }
}

/// Wake every stream watching this stopping session, so each ends now rather
/// than at its next keepalive and its client reconnects to what serves next.
@internal
pub fn wake_watchers(state: State(message)) -> Nil {
  list.each(state.watchers, fn(watcher) { watcher.notify() })
}

/// Ask the actor to start what waits in the inbox once it has handled the
/// messages already queued; until then the session reads as preparing.
@internal
pub fn queue_start(
  state: State(message),
  signals: Signals(message),
) -> State(message) {
  process.send(state.self, signals.start_queued)
  session_state.State(..state, start_pending: True)
}

/// Whether this session's durable family member has been closed.
fn family_closed(state: State(message)) -> Result(Bool, String) {
  families.closed(storage.host(runtime.ledger(state.host)), state.info.id)
}

/// The rows waiting in this session's inbox that its running turn has not
/// taken, as the queue's rules see them. A closed agent's letters and job
/// notices are left out: it reads none of them.
@internal
pub fn queued(state: State(message)) -> Result(List(turn.Queued), String) {
  inbox.waiting(
    runtime.ledger(state.host),
    state.info.id,
    turn.letters(state.active_submissions),
    family_closed(state) == Ok(True),
  )
  |> result.map(
    list.take_while(_, fn(row) { !dict.has_key(state.held, row.id) }),
  )
}

/// Whether a row waiting in the inbox starts a turn.
@internal
pub fn queue_starts(state: State(message)) -> Bool {
  let check = case session_state.halted_for_safety(state) {
    True -> turn.starts_turn_while_halted
    False -> turn.starts_turn
  }
  queued(state) |> result.map(check) |> result.unwrap(False)
}

/// The waiting rows `pick` chooses, as submissions, in queue order.
@internal
pub fn take_queued(
  state: State(message),
  pick: fn(List(turn.Queued)) -> List(String),
) -> Result(List(Submission), String) {
  use waiting <- result.try(queued(state))
  inbox.take(runtime.ledger(state.host), state.info.id, pick(waiting))
}

@internal
pub fn wake_if_unhalted(
  state: State(message),
  was_halted: Bool,
  signals: Signals(message),
) -> State(message) {
  use <- bool.guard(
    when: !was_halted
      || session_state.halted_for_safety(state)
      || turn.running(state.activity) != None
      || !queue_starts(state),
    return: state,
  )
  queue_start(state, signals)
}

/// The total that the ledger holds for the session, per basis. The rows are the
/// record, and the ledger adds each call's figures into the total as it writes
/// them, so there is nothing else to read. A store that cannot be read says so,
/// and leaves the total that the actor already knew.
fn spend_of(state: State(message)) -> Option(types.Cost) {
  case conversation.load_spend(runtime.ledger(state.host), state.info.id) {
    Ok(spent) -> spent
    Error(error) -> {
      log.warning(
        "spend read failed for session " <> state.info.id <> ": " <> error,
      )
      state.spent
    }
  }
}

/// A run ended. The actor read the total as each committed response landed, so
/// this read is for the calls that committed nothing: a failed attempt, a
/// background call, a summary. Read the total and tell a client when it changed.
@internal
pub fn synced_spend(state: State(message)) -> State(message) {
  let spent = spend_of(state)
  use <- bool.guard(when: spent == state.spent, return: state)
  session_state.emit(
    session_state.State(..state, spent: spent),
    usage_event(state, state.latest_usage, spent),
  )
}

/// Usage a committed model response carried becomes the session's latest. The
/// call's row is in the ledger by now, so the total is read here too: a turn can
/// run for hours, and a client must see what it has spent while it runs, not
/// only once it ends.
@internal
pub fn remember_usage(
  state: State(message),
  metadata: Option(usage.Metadata),
) -> State(message) {
  case metadata {
    None -> state
    Some(metadata) -> {
      let state =
        session_state.State(
          ..state,
          latest_usage: Some(metadata),
          context: context_snapshot.with_usage(state.context, metadata),
          spent: spend_of(state),
        )
      session_state.emit(state, usage_event(state, Some(metadata), state.spent))
    }
  }
}

/// Tells the extensions this session composed about one of its events, those
/// of a released kernel too: its composition outlives it.
@internal
pub fn observe(
  state: State(message),
  event: extension.SessionEvent,
  signals: Signals(message),
) -> Nil {
  case session_state.composition(state) {
    Some(kernel) ->
      runtime.observe(
        kernel,
        background_handle(state.info.id, state.self, signals),
        event,
      )
    None -> Nil
  }
}

/// Any new activity, which the session's extensions hear.
@internal
pub fn stirred(
  state: State(message),
  signals: Signals(message),
) -> State(message) {
  observe(state, extension.Stirred, signals)
  state
}

/// Tells the extensions the last turn call, rebuilt, so warming picks up
/// where the restart left it.
@internal
pub fn restore_last_call(
  state: State(message),
  signals: Signals(message),
) -> State(message) {
  case session_last_call.restore(state) {
    #(state, Some(#(call, pings))) -> {
      observe(state, extension.Restored(call, pings), signals)
      state
    }
    #(state, None) -> state
  }
}

/// What an observer may ask of this session. It travels to the observer, so
/// it captures the actor's subject, never the state and its transcript.
fn background_handle(
  id: String,
  self: Subject(message),
  signals: Signals(message),
) -> extension.Session {
  extension.Session(
    id,
    fn(request, prefix) {
      case
        actor_call.try_call(self, 600_000, signals.call_in_background(
          request,
          prefix,
          _,
        ))
      {
        Ok(outcome) -> outcome
        Error(actor_call.TimedOut) ->
          Error("the background call went unanswered for ten minutes")
        Error(actor_call.CalleeDown) -> Error("the session stopped")
      }
    },
    fn(reason) { process.send(self, signals.refresh_requested(reason)) },
    fn() {
      actor_call.try_call(self, 5000, signals.read_awaited)
      |> result.map(fn(observe_fn) { observe_fn() })
      |> result.unwrap(False)
    },
  )
}

@internal
pub fn editor_ready(state: State(message)) -> Result(Nil, Refusal) {
  use <- bool.guard(!state.acp, Ok(Nil))
  let ledger = runtime.ledger(state.host)
  use selected <- result.try(
    selection.enabled(
      ledger,
      runtime.installed(state.host),
      runtime.base_defaults(state.host),
      state.info.id,
    )
    |> refusal.storage,
  )
  let enabled = list.any(selected, fn(item) { item.name == "editor-mcp" })
  use <- bool.guard(!enabled, Ok(Nil))
  use _ <- result.try(acp_session.ready(ledger, state.info.id, enabled))
  use marker <- result.try(
    stored_history.acp_marker(storage.host(ledger), state.info.id)
    |> refusal.storage,
  )
  acp_session.resolve_overlay(marker, state.info.id, enabled)
  |> result.replace(Nil)
}

/// Refuse a clip past the model's admission limits or the remaining budget.
@internal
pub fn refused_media(
  state: State(message),
  submission: Submission,
) -> #(State(message), Option(Refusal)) {
  let clips =
    list.filter(submission.images, fn(image) {
      types.media_kind(image) != types.Picture
    })
  case clips {
    [] -> #(state, None)
    images ->
      case session_provider.configured_client(state) {
        // Without a provider the turn is refused on its own when it starts.
        Error(_) -> #(state, None)
        Ok(#(state, client)) ->
          case
            list.find_map(images, fn(image) {
              types.media_refusal(client.images, image) |> option.to_result(Nil)
            })
          {
            Ok(reason) -> #(state, Some(refusal.ImageRejected(reason)))
            Error(Nil) -> over_clip_budget(state, client.images, images)
          }
      }
  }
}

fn over_clip_budget(
  state: State(message),
  limits: types.ImageLimits,
  images: List(types.Image),
) -> #(State(message), Option(Refusal)) {
  let adding =
    runtime.clips_held(state.host, limits, [types.UserImage("", images)])
  use <- bool.guard(adding == 0, #(state, None))
  case session_history.ensure_history(state) {
    // an unreadable history fails the turn when it starts instead.
    Error(_) -> #(state, None)
    Ok(state) -> {
      let held = limits.clip_budget - session_history.clip_room(state, limits)
      #(
        state,
        types.clip_budget_refusal(limits.clip_budget, held, adding)
          |> option.map(fn(reason) {
            refusal.MediaBudget(
              reason
              <> "; /shake lists the session's media and drops what it no longer needs",
            )
          }),
      )
    }
  }
}

@internal
pub fn prepare_submission(
  state: State(message),
) -> Result(#(State(message), runtime.Prepared, extension.Upstream), String) {
  use _ <- result.try(
    editor_ready(state)
    |> result.map_error(fn(error) {
      case error {
        refusal.OverlayReattachRequired | refusal.OverlayReloadFailed ->
          refusal.failure(error).code
        _ -> refusal.explain(error)
      }
    }),
  )
  use #(state, client) <- result.try(session_provider.configured_client(state))
  let #(state, _) = session_namespace.ready(state)
  case session_state.composition(state) {
    Some(prepared) -> Ok(#(state, prepared, client))
    None -> Error("the session python kernel is not ready")
  }
}

@internal
pub fn projected_entries(
  state: State(message),
) -> Result(List(transcript.Entry), String) {
  session_history.projected_entries(
    state.history,
    state.info.provider,
    state.info.protocol,
  )
  |> result.map_error(fn(error) { "cannot prepare model history: " <> error })
}

@internal
pub fn start_worker(
  state: State(message),
  kernel: runtime.Prepared,
  client: extension.Upstream,
  history: session_run.History,
  work: turn.Work,
  driver: session_run.Driver,
  run_id: String,
  signals: Signals(message),
) -> State(message) {
  bus.running(state.info.id, True)
  let state =
    stirred(
      session_state.State(..state, inbox_changed_during_run: False),
      signals,
    )
  session_run.start(
    state,
    kernel,
    client,
    history,
    work,
    driver,
    run_id,
    signals.run_messages,
  )
  |> session_state.announce
}

/// A resting session writes the rows waiting in its inbox to be attached
/// (shell receipts, a moved session's notes) into its transcript at once. It
/// never starts a model turn.
@internal
pub fn flush_attached(state: State(message)) -> State(message) {
  flush(state, turn.attached)
}

/// The rows `pick` chooses, written into the transcript while the session
/// rests.
@internal
pub fn flush(
  state: State(message),
  pick: fn(List(turn.Queued)) -> List(String),
) -> State(message) {
  case turn.running(state.activity), state.closing {
    None, False ->
      case take_queued(state, pick) {
        Error(error) -> session_state.emit(state, view.error(error))
        Ok([]) -> state
        Ok(attached) ->
          list.fold(attached, state, flush_one)
          |> session_state.queue_changed
      }
    _, _ -> state
  }
}

fn flush_one(state: State(message), receipt: Submission) -> State(message) {
  case receipt.source, receipt.submission_id {
    turn.Note(origin), Some(id) ->
      case
        conversation.commit_note(
          runtime.ledger(state.host),
          state.info.id,
          id,
          receipt.text,
          note_kind(origin, receipt.display),
          state.info.provider,
        )
      {
        Error(error) -> session_state.emit(state, view.error(error))
        Ok(timestamp) ->
          session_history.remember(state, [types.User(receipt.text)], timestamp)
      }
    _, _ -> flush_receipt(state, receipt)
  }
}

/// The kind of the row a note from `origin` is written as: the kernel's
/// notices show nothing, every other note shows its `display`.
fn note_kind(origin: String, display: String) -> transcript.Kind {
  use <- bool.guard(
    when: origin == session_namespace.notice_origin,
    return: transcript.Notice,
  )
  transcript.Note(origin, display)
}

fn flush_receipt(state: State(message), receipt: Submission) -> State(message) {
  case receipt.source {
    turn.Shell(id) ->
      case
        conversation.commit_shell(
          runtime.ledger(state.host),
          state.info.id,
          id,
          state.info.provider,
        )
      {
        Error(error) -> session_state.emit(state, view.error(error))
        Ok(committed) ->
          session_state.State(
            ..state,
            history: None,
            shell_commands: list.filter(state.shell_commands, fn(c) {
              c.id != committed.id
            }),
          )
          |> session_state.emit(
            view.Message(history_projection.shell_entry(committed, None), []),
          )
          |> session_state.emit(view.ShellCommand(committed))
      }
    _ -> state
  }
}

@internal
pub fn model_selection(info: conversation.Info) -> command.ModelSelection {
  command.ModelSelection(info.provider, info.model, info.protocol, info.effort)
}

/// The usage event with the suite's catalog-rate session estimate.
@internal
pub fn usage_event(
  state: State(message),
  metadata: Option(usage.Metadata),
  spent: Option(types.Cost),
) -> view.Event {
  view.CostedUsage(
    metadata,
    spent,
    session_cost.total(runtime.ledger(state.host), state.info.id),
  )
}
