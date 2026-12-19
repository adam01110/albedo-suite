//// Durable input admission, ACP overlay installation, and session
//// configuration, model, profile, and extension update handlers.

import albedo/acp/acp
import albedo/acp/acp_attachments
import albedo/acp/acp_session
import albedo/observation/bus
import albedo/observation/events as view
import albedo/refusal.{type Refusal}
import albedo/runtime
import albedo/session/inbox
import albedo/session/session/creation as session_creation
import albedo/session/session_activity
import albedo/session/session_configuration
import albedo/session/session_configure
import albedo/session/session_extensions
import albedo/session/session_history
import albedo/session/session_kernel_boot.{type BootMessages}
import albedo/session/session_naming
import albedo/session/session_provider
import albedo/session/session_shake
import albedo/session/session_shared.{type Signals}
import albedo/session/session_state.{type State}
import albedo/session/session_submission
import albedo/session/session_switch
import albedo/session/turn.{type Submission}
import albedo/storage/operations
import albedo_sdk/command
import albedo_sdk/location
import albedo_sdk/store
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

@internal
pub type AdmissionHooks(message, admission) {
  AdmissionHooks(
    decided: fn(Result(operations.Receipt, Refusal)) -> admission,
    committing: fn(store.Store) -> admission,
    on_committed: fn(
      Submission,
      Result(operations.Receipt, Refusal),
      Subject(Result(operations.Receipt, Refusal)),
    ) -> message,
  )
}

// Actor state covers admitted writes that have yet to appear in the inbox.
fn observed_answer_matches(
  state: State(message),
  observed_answer: String,
) -> Result(Bool, Refusal) {
  let status = session_state.current_status(state)
  case state.live_activity.latest_answer {
    Some(answer)
      if answer.id == observed_answer
      && state.live_activity.answer_current
      && status.phase == session_activity.Idle
      && status.blocking_reason == None
      && state.admitting == 0
      && state.writing == 0
      && !state.finishing
      && !state.closing
    ->
      inbox.waiting(runtime.ledger(state.host), state.info.id, [], False)
      |> result.map(list.is_empty)
      |> result.map_error(refusal.Unavailable)
    _ -> Ok(False)
  }
}

@internal
pub fn admit_operation(
  state: State(message),
  operation: operations.Request,
  submission: Submission,
  observed_answer: Option(String),
  committed: Subject(Result(operations.Receipt, Refusal)),
  reply: Subject(admission),
  hooks: AdmissionHooks(message, admission),
) -> actor.Next(State(message), message) {
  let db = runtime.ledger(state.host)
  case operations.check(db, operation) {
    Error(error) ->
      session_shared.answer(state, reply, hooks.decided(Error(error)))
    Ok(Some(receipt)) ->
      session_shared.answer(state, reply, hooks.decided(Ok(receipt)))
    Ok(None) ->
      admit_new_operation(
        state,
        db,
        operation,
        submission,
        observed_answer,
        committed,
        reply,
        hooks,
      )
  }
}

fn admit_new_operation(
  state: State(message),
  db: store.Store,
  operation: operations.Request,
  submission: Submission,
  observed_answer: Option(String),
  committed: Subject(Result(operations.Receipt, Refusal)),
  reply: Subject(admission),
  hooks: AdmissionHooks(message, admission),
) -> actor.Next(State(message), message) {
  let matches = case observed_answer {
    None -> Ok(True)
    Some(id) -> observed_answer_matches(state, id)
  }
  use <- bool.lazy_guard(matches != Ok(True), fn() {
    case matches {
      Error(error) ->
        session_shared.answer(state, reply, hooks.decided(Error(error)))
      Ok(_) -> {
        operations.reject_then(
          db,
          operation,
          operations.Rejection(
            409,
            "observed_answer_changed",
            "the session no longer waits for a reply to the observed answer",
          ),
          process.send(committed, _),
        )
        session_shared.answer(state, reply, hooks.committing(db))
      }
    }
  })
  let #(state, image_error) = session_shared.refused_media(state, submission)
  let refusal = submission_rejection(state, submission, image_error)
  case refusal {
    Some(reason) -> {
      operations.reject_then(db, operation, reason, process.send(committed, _))
      session_shared.answer(state, reply, hooks.committing(db))
    }
    None -> {
      let self = state.self
      let session = state.info.id
      let wrap = hooks.on_committed
      operations.admit_pending_then(
        db,
        operation,
        fn(db) {
          case inbox.insert(db, session, "you", submission) {
            Ok(True) -> Ok(Nil)
            Ok(False) -> Error(refusal.QueueFull)
            Error(error) -> Error(refusal.Unavailable(error))
          }
        },
        202,
        "",
        fn(outcome) { process.send(self, wrap(submission, outcome, committed)) },
      )
      session_shared.answer(
        session_state.State(..state, admitting: state.admitting + 1),
        reply,
        hooks.committing(db),
      )
    }
  }
}

fn submission_rejection(
  state: State(message),
  submission: Submission,
  image_error: Option(Refusal),
) -> Option(operations.Rejection) {
  // Preparation saved the files for a local workspace; the actor orders
  // this check after any workspace change that won the race.
  let remote_files =
    submission.files != []
    && case location.parse(state.info.cwd) {
      Ok(location.Remote(..)) -> True
      _ -> False
    }
  case remote_files, image_error, turn.admit(state.activity, submission) {
    True, _, _ ->
      Some(session_creation.rejection(refusal.AttachmentWorkspaceUnsupported))
    _, Some(refused), _ -> Some(session_creation.rejection(refused))
    _, _, turn.Reject(turn.Oversized) ->
      Some(operations.Rejection(
        413,
        "input_too_large",
        "prompt or activation exceeds its bounded size",
      ))
    _, _, _ -> None
  }
}

/// A committed admission waits in the inbox unless a cancellation that ran
/// after its commit (an interrupt, a close) already dropped it there.
@internal
pub fn admission_committed(
  state: State(message),
  submission: Submission,
  outcome: Result(operations.Receipt, Refusal),
  committed: Subject(Result(operations.Receipt, Refusal)),
  signals: Signals(message),
  on_title_finished: fn(Int, Result(String, String)) -> message,
) -> actor.Next(State(message), message) {
  let state = session_state.State(..state, admitting: state.admitting - 1)
  let state = case outcome {
    Error(_) -> state
    Ok(receipt) -> {
      let id = receipt.operation.id
      let held = turn.holds_letter(state.active_submissions, id)
      case operations.input_outcome(runtime.ledger(state.host), id), held {
        Ok(Some(input_outcome)), False
          if input_outcome.receipt.delivery == Some(operations.Awaiting)
        -> {
          let state =
            session_naming.maybe_start(
              state,
              submission,
              input_outcome.acceptance_order,
              on_title_finished,
            )
          session_state.State(
            ..state,
            suite: session_state.Suite(
              ..state.suite,
              awaiting_person: still_blocked(state, submission),
            ),
          )
          |> session_shared.queue_start(signals)
          |> session_state.emit(view.Input(
            input_outcome,
            Some(session_submission.display(submission)),
          ))
          |> session_state.queue_changed
          |> session_state.announce
        }
        _, _ -> state
      }
    }
  }
  process.send(committed, outcome)
  actor.continue(session_shared.answer_captures(state))
}

@internal
pub fn handle_admit_acp(
  state: State(message),
  operation: operations.Request,
  submission: Submission,
  digest: acp.Digest,
  committed: Subject(Result(operations.Receipt, Refusal)),
  reply: Subject(admission),
  hooks: AdmissionHooks(message, admission),
) -> actor.Next(State(message), message) {
  case
    acp_attachments.holds(state.info.id, digest),
    session_shared.editor_ready(state)
  {
    False, _ ->
      session_shared.answer(
        state,
        reply,
        hooks.decided(Error(refusal.AttachmentLost)),
      )
    True, Error(reason) ->
      session_shared.answer(state, reply, hooks.decided(Error(reason)))
    True, Ok(_) ->
      admit_operation(
        state,
        operation,
        submission,
        None,
        committed,
        reply,
        hooks,
      )
  }
}

@internal
pub fn handle_publish_acp_overlay(
  state: State(message),
  digest: acp.Digest,
  generation: Int,
  candidate: Option(acp_session.Candidate),
  reply: Subject(Result(List(String), acp_session.Failure)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let pending =
    acp_attachments.read(state.info.id).0.readiness != acp_attachments.Ready
  case
    acp_session.publication(
      option.is_some(candidate),
      pending,
      session_shared.busy(state, signals)
        || state.booting != None
        || session_shared.replacing_kernel(state),
    )
  {
    acp_session.AlreadyCurrent -> session_shared.answer(state, reply, Ok([]))
    acp_session.Refuse ->
      session_shared.answer(state, reply, Error(acp_session.Busy))
    acp_session.Install ->
      install_acp_overlay(state, digest, generation, candidate, reply, signals)
  }
}

fn install_acp_overlay(
  state: State(message),
  digest: acp.Digest,
  generation: Int,
  candidate: Option(acp_session.Candidate),
  reply: Subject(Result(List(String), acp_session.Failure)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let published = case candidate {
    Some(candidate) ->
      acp_session.publish(
        runtime.ledger(state.host),
        state.info.id,
        digest,
        generation,
        candidate,
      )
    None ->
      case acp_attachments.holds(state.info.id, digest) {
        True -> Ok(Nil)
        False -> Error(acp_session.AttachmentChanged)
      }
  }
  case published {
    Error(reason) -> session_shared.answer(state, reply, Error(reason))
    Ok(_) -> {
      let #(state, outcome) =
        session_extensions.reload(state, "editor MCP overlay replaced")
      case outcome {
        Ok(reloaded) -> {
          acp_attachments.reloaded(state.info.id)
          session_shared.answer(
            session_state.State(
              ..session_shared.queue_start(state, signals),
              blocked_until: 0,
            ),
            reply,
            Ok(reloaded.warnings),
          )
        }
        Error(reason) ->
          session_shared.answer(
            state,
            reply,
            Error(acp_session.ReloadFailed(reason)),
          )
      }
    }
  }
}

@internal
pub fn handle_change_configuration(
  state: State(message),
  expected: session_configuration.Version,
  patch: session_configuration.Patch,
  attachment: Option(acp.Digest),
  reply: Subject(Result(unobserved, Refusal)),
  signals: Signals(message),
  capture_state: fn(State(message)) -> Result(unobserved, Refusal),
) -> actor.Next(State(message), message) {
  // Recheck ownership in the actor: the lease can expire after HTTP validation.
  case option.map(attachment, acp_attachments.holds(state.info.id, _)) {
    Some(False) ->
      session_shared.answer(state, reply, Error(refusal.AttachmentLost))
    _ -> {
      use <- bool.lazy_guard(
        when: prompt_update_busy(state, patch, signals),
        return: fn() {
          session_shared.answer(
            state,
            reply,
            Error(refusal.Busy("session_busy")),
          )
        },
      )
      let was_halted = session_state.halted_for_safety(state)
      let #(state, changed) =
        session_configure.change(
          state,
          session_configure.Conditional(expected, patch),
        )
      case changed {
        Error(error) -> session_shared.answer(state, reply, Error(error))
        Ok(_) ->
          session_shared.answer(
            session_shared.wake_if_unhalted(state, was_halted, signals),
            reply,
            capture_state(state),
          )
      }
    }
  }
}

fn prompt_update_busy(
  state: State(message),
  patch: session_configuration.Patch,
  signals: Signals(message),
) -> Bool {
  { patch.prompts != None || patch.assistant_name != None }
  && {
    session_shared.busy(state, signals)
    || session_shared.uses_kernel_transition(state)
    || state.booting != None
    || state.finishing
    || state.admitting > 0
  }
}

@internal
pub fn handle_change_model(
  state: State(message),
  model: String,
  provider_name: Option(String),
  effort: Option(String),
  reply: Subject(Result(command.ModelSelection, String)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let was_halted = session_state.halted_for_safety(state)
  let #(state, outcome) =
    session_configure.change(
      session_shared.stirred(state, signals),
      session_configure.SelectModel(model, provider_name, effort),
    )
  let state = session_shared.wake_if_unhalted(state, was_halted, signals)
  session_shared.answer(
    state,
    reply,
    result.map(outcome, fn(_) { session_shared.model_selection(state.info) })
      |> result.map_error(refusal.explain),
  )
}

@internal
pub fn handle_read_fast(
  state: State(message),
  reply: Subject(
    Result(#(json.Json, session_configuration.Configuration), String),
  ),
) -> actor.Next(State(message), message) {
  let value = {
    use body <- result.try(session_provider.read_fast(state))
    use configuration <- result.map(
      store.snapshot(runtime.ledger(state.host), session_configuration.read_in(
        _,
        state.info.id,
      )),
    )
    #(body, configuration)
  }
  session_shared.answer(state, reply, value)
}

@internal
pub fn handle_change_effort(
  state: State(message),
  level: String,
  reply: Subject(Result(json.Json, String)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let #(state, changed) =
    session_configure.change(
      session_shared.stirred(state, signals),
      session_configure.SelectEffort(level),
    )
  session_shared.answer(
    state,
    reply,
    changed
      |> result.map_error(refusal.explain)
      |> result.try(fn(saved) {
        use effort <- result.map(option.to_result(
          saved.effort,
          "reasoning effort was not saved",
        ))
        json.object([
          #("effort", json.string(effort)),
          #("message", json.string("reasoning effort set to " <> effort)),
        ])
      }),
  )
}

@internal
pub fn handle_change_compact_at(
  state: State(message),
  tokens: Option(Int),
  reply: Subject(Result(json.Json, String)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let #(state, changed) =
    session_configure.change(
      session_shared.stirred(state, signals),
      session_configure.SelectContextWindow(tokens),
    )
  session_shared.answer(
    state,
    reply,
    result.map(changed, fn(saved) {
      let message = case saved.context_window {
        Some(window) ->
          "context window for this session set to "
          <> int.to_string(window)
          <> " tokens"
        None -> "restored the model's default context window for this session"
      }
      json.object([
        #("context_window", json.nullable(saved.context_window, json.int)),
        #("message", json.string(message)),
      ])
    })
      |> result.map_error(refusal.explain),
  )
}

@internal
pub fn handle_shake_media(
  state: State(message),
  selectors: List(String),
  reply: Subject(Result(json.Json, String)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let was_halted = session_state.halted_for_safety(state)
  let #(state, shaken) = session_shake.shake(state, selectors)
  let state = session_shared.wake_if_unhalted(state, was_halted, signals)
  session_shared.answer(state, reply, shaken)
}

@internal
pub fn handle_switch_model(
  state: State(message),
  caller: String,
  provider: String,
  model: String,
  reply: Subject(Result(Bool, String)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let was_halted = session_state.halted_for_safety(state)
  let #(state, changed) = session_switch.queue(state, caller, provider, model)
  let state = session_shared.wake_if_unhalted(state, was_halted, signals)
  session_shared.answer(state, reply, changed)
}

@internal
pub fn handle_rename_profiles(
  state: State(message),
  renames: List(#(String, String)),
) -> actor.Next(State(message), message) {
  let previous = state.info.provider
  let state = session_history.rename_profiles(state, renames)
  use <- bool.guard(
    when: state.info.provider == previous,
    return: actor.continue(state),
  )
  let base = "/sessions/" <> state.info.id
  bus.invalidate(["/sessions", base], [state.info.id], False)
  actor.continue(state |> session_state.invalidate(view.StaleSession, base))
}

@internal
pub fn handle_reload_data(
  state: State(message),
  reply: Subject(Result(session_extensions.Reloaded, String)),
  reload_work: message,
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: session_shared.replacing_kernel(state),
    return: fn() {
      actor.continue(session_kernel_boot.park(state, reload_work, boot))
    },
  )
  session_shared.transition(
    reply,
    session_extensions.reload(state, "session data reloaded"),
  )
}

@internal
pub fn handle_refresh_requested(
  state: State(message),
  reason: String,
  refresh_work: message,
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: session_shared.replacing_kernel(state),
    return: fn() {
      actor.continue(session_kernel_boot.park(state, refresh_work, boot))
    },
  )
  actor.continue(session_extensions.refresh_requested(state, reason))
}

@internal
pub fn handle_apply_pending_switch(
  state: State(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(
    when: turn.running(state.activity) != None || state.booting != None,
    return: actor.continue(state),
  )
  let #(state, _) = session_switch.apply_pending(state)
  actor.continue(state)
}

@internal
pub fn handle_catalog_loaded(
  state: State(message),
) -> actor.Next(State(message), message) {
  let url = "/sessions/" <> state.info.id <> "/catalog"
  bus.invalidate([url], [state.info.id], False)
  actor.continue(session_state.invalidate(state, view.StaleCatalog, url))
}

/// A person's chat or continue clears a workspace block; other sources wait
/// it out.
fn still_blocked(state: State(message), submission: Submission) -> Bool {
  case submission.source {
    turn.Chat | turn.Continue -> False
    _ -> state.suite.awaiting_person
  }
}
