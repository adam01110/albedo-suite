//// Session workspace move recording, kernel reset, pending settlement, and
//// remote workspace readiness probing.

import albedo/observation/bus
import albedo/observation/events as view
import albedo/refusal
import albedo/runtime
import albedo/session/session_kernel_boot.{type BootMessages}
import albedo/session/session_namespace
import albedo/session/session_shared.{type Signals}
import albedo/session/session_state.{type State}
import albedo/session/session_workspace
import albedo/session/turn
import albedo/workspace/locations
import albedo_sdk/location
import albedo_sdk/session_info
import albedo_sdk/store
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

@internal
pub type ProbeKind {
  ForQueue
  ForResume
}

@internal
pub type WorkspaceMessages(message) {
  WorkspaceMessages(
    signals: Signals(message),
    boot: BootMessages(message),
    workspace_reset: fn(session_workspace.Pending, Result(Nil, String)) ->
      message,
    workspace_ready: fn(String, ProbeKind, Result(Nil, String)) -> message,
    check_ready: fn(runtime.Runtime, String, String, Bool) ->
      Result(Nil, String),
  )
}

@internal
pub type ProbeHooks(message) {
  ProbeHooks(
    workspace: WorkspaceMessages(message),
    on_failed_queued: fn(State(message), String) -> State(message),
    /// Blocks queued inputs until the person acts again (albedo-suite).
    on_blocked_queued: fn(State(message), String) -> State(message),
    on_start_in_workspace: fn(State(message)) -> State(message),
    on_resume: fn(State(message)) -> State(message),
  )
}

@internal
pub fn handle_change_workspace(
  state: State(message),
  request: session_workspace.Request,
  reply: Subject(
    Result(session_workspace.Recorded, session_workspace.ChangeFailure),
  ),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let state = session_shared.stirred(state, signals)
  let recorded = case
    session_shared.busy(state, signals)
    || session_shared.uses_kernel_transition(state)
    || state.booting != None
  {
    True ->
      Error(
        session_workspace.Native(refusal.Busy(
          "session must be idle to change workspace",
        )),
      )
    False -> {
      use destination <- result.try(
        locations.workspace(request.destination)
        |> result.map_error(session_workspace.Destination),
      )
      session_workspace.record(
        runtime.ledger(state.host),
        session_workspace.Request(
          ..request,
          session: state.info.id,
          destination: location.to_string(destination),
        ),
      )
      |> result.map_error(session_workspace.Native)
    }
  }
  let state = case recorded {
    Ok(_) -> workspace_changed(state)
    Error(_) -> state
  }
  session_shared.answer(state, reply, recorded)
}

@internal
pub fn handle_apply_workspace(
  state: State(message),
  reply: Subject(Result(Bool, String)),
  apply_work: message,
  workspace: WorkspaceMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: session_shared.busy(state, workspace.signals) || state.booting != None,
    return: fn() { session_shared.answer(state, reply, Ok(False)) },
  )
  case apply_workspace_state(state, workspace) {
    Error(#(state, error)) -> session_shared.answer(state, reply, Error(error))
    Ok(state) ->
      case state.workspace_reset {
        Some(_) ->
          actor.continue(session_kernel_boot.park(
            state,
            apply_work,
            workspace.boot,
          ))
        None -> session_shared.answer(state, reply, Ok(True))
      }
  }
}

fn workspace_changed(state: State(message)) -> State(message) {
  bus.invalidate(
    [
      "/sessions/" <> state.info.id,
      "/sessions/" <> state.info.id <> "/configuration",
    ],
    [state.info.id],
    False,
  )
  state
  |> session_state.invalidate(view.StaleSession, "/sessions/" <> state.info.id)
  |> session_state.invalidate(
    view.StaleSettings,
    "/sessions/" <> state.info.id <> "/configuration",
  )
}

@internal
pub fn apply_workspace_state(
  state: State(message),
  workspace: WorkspaceMessages(message),
) -> Result(State(message), #(State(message), String)) {
  use <- bool.guard(
    when: session_shared.uses_kernel_transition(state),
    return: Ok(state),
  )
  apply_pending_workspace(state, workspace)
}

fn apply_pending_workspace(
  state: State(message),
  workspace: WorkspaceMessages(message),
) -> Result(State(message), #(State(message), String)) {
  use pending <- result.try(
    store.snapshot(runtime.ledger(state.host), fn(db) {
      session_workspace.pending_in(db, state.info.id)
    })
    |> result.map_error(fn(error) { #(state, error) }),
  )
  case pending {
    None -> Ok(state)
    Some(pending) -> {
      use _ <- result.try(
        locations.workspace(pending.desired)
        |> result.map_error(fn(error) { #(state, error.detail) }),
      )
      case pending.desired == state.info.cwd {
        True -> finish_workspace(state, pending, False, workspace.signals)
        False -> start_workspace_reset(state, pending, workspace)
      }
    }
  }
}

fn start_workspace_reset(
  state: State(message),
  pending: session_workspace.Pending,
  workspace: WorkspaceMessages(message),
) -> Result(State(message), #(State(message), String)) {
  // The new workspace never keeps the old namespace; the reset's
  // delete stops the kernel and writes its line.
  let #(host, id, self) = #(state.host, state.info.id, state.self)
  let _resetter =
    process.spawn_unlinked(fn() {
      process.send(
        self,
        workspace.workspace_reset(pending, runtime.delete_session(host, id)),
      )
    })
  Ok(
    session_state.State(..state, workspace_reset: Some([]))
    |> session_state.announce,
  )
}

@internal
pub fn workspace_reset(
  state: State(message),
  pending: session_workspace.Pending,
  outcome: Result(Nil, String),
  workspace: WorkspaceMessages(message),
  on_failed_parked: fn(State(message), message, String) -> State(message),
) -> State(message) {
  let parked = option.unwrap(state.workspace_reset, [])
  let state = session_state.State(..state, workspace_reset: None)
  let applied = case outcome {
    Error(error) -> Error(#(state, error))
    Ok(_) -> {
      let _forgotten = option.map(state.kernel, session_namespace.forget)
      session_shared.discard_state(state.home, state.info.id)
      finish_workspace(
        session_state.State(
          ..state,
          kernel: None,
          released: None,
          prepared: None,
          context: session_state.unprepared(),
        )
          |> session_namespace.set_notice(
            Some(session_state.KernelNotice(session_namespace.lost_notice, True)),
          ),
        pending,
        True,
        workspace.signals,
      )
    }
  }
  case applied {
    Ok(state) -> {
      list.each(parked, process.send(state.self, _))
      state
      |> session_shared.queue_start(workspace.signals)
      |> follow_up(workspace)
      |> session_state.announce
    }
    Error(#(state, error)) ->
      list.fold(parked, state, fn(state, message) {
        on_failed_parked(state, message, error)
      })
      |> session_state.announce
  }
}

fn finish_workspace(
  state: State(message),
  pending: session_workspace.Pending,
  reset_namespace: Bool,
  signals: Signals(message),
) -> Result(State(message), #(State(message), String)) {
  let ledger = runtime.ledger(state.host)
  use applied <- result.try(
    session_workspace.applied(ledger, state.info.id, pending)
    |> result.map_error(fn(error) { #(state, error) }),
  )
  use <- bool.guard(when: !applied, return: Ok(state))
  // Inputs a missing folder blocked try the new one now, not when
  // their 15 s retry comes round.
  let state = case session_shared.queue_starts(state) {
    False -> state
    True -> session_shared.queue_start(state, signals)
  }
  let state =
    session_state.State(
      ..state,
      info: session_info.Info(..state.info, cwd: pending.desired),
      blocked_until: 0,
      suite: session_state.Suite(..state.suite, awaiting_person: False),
    )
    |> workspace_changed
  Ok(case reset_namespace {
    False -> state
    True ->
      session_state.emit(
        state,
        view.note(
          "workspace",
          "workspace changed; python variables were cleared, the transcript is intact",
        ),
      )
  })
}

/// A busy session makes the move it owes an ancestor when its run ends.
@internal
pub fn settle(
  state: State(message),
  workspace: WorkspaceMessages(message),
) -> State(message) {
  use <- bool.guard(
    when: session_shared.busy(state, workspace.signals) || state.booting != None,
    return: state,
  )
  follow_up(state, workspace)
}

/// Failed application leaves the destination durable. Turn admission reports
/// the failure before using an old kernel; a later attempt may apply it.
@internal
pub fn follow_up(
  state: State(message),
  workspace: WorkspaceMessages(message),
) -> State(message) {
  case apply_workspace_state(state, workspace) {
    Ok(state) -> state
    Error(#(state, _)) -> state
  }
}

@internal
pub fn begin_workspace_probe(
  state: State(message),
  purpose: ProbeKind,
  hooks: ProbeHooks(message),
) -> State(message) {
  case workspace_probe_target(state), state.workspace_probe {
    None, _ ->
      finish_workspace_probe(
        state,
        purpose,
        hooks.workspace.check_ready(
          state.host,
          state.info.id,
          state.info.cwd,
          state.kernel != None,
        ),
        hooks,
      )
    Some(_), Some(_) -> state
    Some(_), None -> {
      let token = session_shared.new_generation()
      let self = state.self
      let host = state.host
      let session_id = state.info.id
      let cwd = state.info.cwd
      let kernel_held = state.kernel != None
      let check = hooks.workspace.check_ready
      let ready = hooks.workspace.workspace_ready
      let _probe =
        process.spawn_unlinked(fn() {
          let outcome = check(host, session_id, cwd, kernel_held)
          process.send(self, ready(token, purpose, outcome))
        })
      session_state.State(..state, workspace_probe: Some(token))
    }
  }
}

fn workspace_probe_target(state: State(message)) -> Option(String) {
  case location.parse(state.info.cwd), state.kernel {
    Ok(location.Remote(..) as at), None ->
      case location.ssh_target(at) {
        Ok(target) -> Some(target)
        Error(_) -> None
      }
    _, _ -> None
  }
}

fn finish_workspace_probe(
  state: State(message),
  purpose: ProbeKind,
  outcome: Result(Nil, String),
  hooks: ProbeHooks(message),
) -> State(message) {
  let state = session_state.State(..state, workspace_probe: None)
  case outcome, purpose {
    Error(error), ForQueue ->
      hooks.on_blocked_queued(
        state,
        error
          <> "; queued inputs are retained. Restore the workspace or use /cd to select an existing directory, then send another message to retry",
      )
    Ok(Nil), ForQueue -> hooks.on_start_in_workspace(state)
    Error(error), ForResume ->
      hooks.on_failed_queued(
        session_state.State(..state, activity: turn.Resting),
        error,
      )
    Ok(Nil), ForResume ->
      case
        session_kernel_boot.turn_or_park(
          state,
          hooks.workspace.signals.resume,
          hooks.workspace.boot,
        )
      {
        Error(state) -> state
        Ok(state) -> hooks.on_resume(state)
      }
  }
}

@internal
pub fn workspace_ready(
  state: State(message),
  token: String,
  purpose: ProbeKind,
  outcome: Result(Nil, String),
  hooks: ProbeHooks(message),
) -> State(message) {
  case state.workspace_probe, state.closing {
    Some(current), False if current == token ->
      finish_workspace_probe(state, purpose, outcome, hooks)
    _, _ -> state
  }
}
