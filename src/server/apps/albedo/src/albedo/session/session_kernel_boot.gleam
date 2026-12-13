//// Kernel and composition acquisition, boot retries, work parking, rest timers,
//// and boot withdrawal for the session coordinator.

import albedo/history/conversation
import albedo/kernel as python
import albedo/observation/events as view
import albedo/runtime
import albedo/session/session_history
import albedo/session/session_namespace
import albedo/session/session_prompt
import albedo/session/session_shared.{type Signals}
import albedo/session/session_state.{type State}
import albedo/session/turn
import albedo_clock
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{None, Some}
import gleam/otp/actor
import gleam/result
import gleam/string

@internal
pub const acquire_refused = "the turn ended before its python kernel was ready"

@internal
pub const ensure_closing = "the session is ending and starts no kernel"

/// How long a turn waits on its model before its idle kernel is released.
/// Releasing at once cost a fast tool loop 132 ms per step; at 3 s a fast loop
/// never releases.
const rest_ms = 3000

@internal
pub type BootMessages(message) {
  BootMessages(
    kernel_opened: fn(Int, Result(runtime.Session, python.Error)) -> message,
    prepared_opened: fn(Int, Result(runtime.Prepared, python.Error)) -> message,
  )
}

@internal
pub type OpenedHooks(message) {
  OpenedHooks(
    signals: Signals(message),
    boot: BootMessages(message),
    fail_parked: fn(State(message), message, String) -> State(message),
    on_start_queued: fn(State(message)) -> State(message),
    on_resume: fn(State(message)) -> State(message),
  )
}

/// Whether a turn can start now. It needs only the composition, since it
/// acquires its kernel at its first tool call, unless it owes results for calls
/// a crash interrupted, which only the kernel can recover.
fn turn_ready(state: State(message)) -> #(State(message), Bool) {
  let #(state, kernel) = session_namespace.ready(state)
  case kernel, session_state.composition(state) {
    Some(_), Some(_) -> #(state, True)
    kernel, composition ->
      case owes_results(state) {
        True -> #(state, kernel != None)
        False -> #(state, composition != None)
      }
  }
}

fn owes_results(state: State(message)) -> Bool {
  !state.results_settled && session_history.unanswered(state) != []
}

/// `kernel_or_park` for a turn: the state when it can start now, else `work`
/// parked until the composition, or the kernel a turn owes results to, is here.
@internal
pub fn turn_or_park(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> Result(State(message), State(message)) {
  case state.closing, session_shared.uses_kernel_transition(state) {
    True, _ -> Error(state)
    _, True -> Error(park(state, work, boot))
    _, False ->
      case turn_ready(state) {
        #(state, True) -> Ok(state)
        #(state, False) ->
          case option.is_none(state.booting) && !owes_results(state) {
            True -> Error(request_composition(state, work, boot))
            False -> Error(park(state, work, boot))
          }
      }
  }
}

/// Asks the runtime for the session's composition without a kernel, parking
/// `work` in `booting` until it arrives.
@internal
pub fn request_composition(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> State(message) {
  let self = state.self
  let token = state.boot_token + 1
  let ticket =
    runtime.prepare_session_request(
      state.host,
      state.info.id,
      state.info.cwd,
      fn(outcome) { process.send(self, boot.prepared_opened(token, outcome)) },
    )
  session_state.State(
    ..state,
    booting: Some(#(1, [work])),
    boot_ticket: option.from_result(ticket),
    boot_token: token,
  )
  |> session_state.announce
}

@internal
pub fn handle_prepared_opened(
  state: State(message),
  token: Int,
  outcome: Result(runtime.Prepared, python.Error),
  hooks: OpenedHooks(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(
    when: token != state.boot_token,
    return: actor.continue(state),
  )
  actor.continue(prepared_opened(
    session_state.State(..state, boot_ticket: None),
    outcome,
    hooks,
  ))
}

fn prepared_opened(
  state: State(message),
  outcome: Result(runtime.Prepared, python.Error),
  hooks: OpenedHooks(message),
) -> State(message) {
  case state.booting, outcome {
    None, Ok(prepared) -> session_state.State(..state, prepared: Some(prepared))
    None, Error(_) -> state
    Some(_), Error(error) -> kernel_opened(state, Error(error), hooks)
    Some(#(_, parked)), Ok(prepared) ->
      session_state.State(..state, prepared: Some(prepared), booting: None)
      |> session_prompt.reconcile_prompt
      |> warn(runtime.prepared_warnings(prepared))
      |> run_parked(parked, hooks)
  }
}

@internal
pub fn handle_kernel_opened(
  state: State(message),
  token: Int,
  outcome: Result(runtime.Session, python.Error),
  hooks: OpenedHooks(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(
    when: token != state.boot_token,
    return: actor.continue(state),
  )
  actor.continue(kernel_opened(
    session_state.State(..state, boot_ticket: None),
    outcome,
    hooks,
  ))
}

/// Answers a run's worker with the kernel for its next tool call and the
/// notice the kernel's arrival left, booting or adopting one if none is held.
@internal
pub fn acquire_kernel(
  state: State(message),
  id: String,
  reply: Subject(Result(runtime.Session, String)),
  work: message,
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  let state = session_state.State(..state, rest_token: state.rest_token + 1)
  use <- bool.lazy_guard(
    when: !turn.live(state.activity, id) || state.closing,
    return: fn() { session_shared.answer(state, reply, Error(acquire_refused)) },
  )
  case state.kernel {
    // A stale bundle is swapped between turns, not under one; a kernel
    // being released or reset is waited out.
    Some(kernel) ->
      case
        runtime.alive(kernel) && !session_shared.uses_kernel_transition(state)
      {
        True -> hand_kernel(state, kernel, reply)
        False -> acquire_parked(state, reply, work, boot)
      }
    None -> acquire_parked(state, reply, work, boot)
  }
}

/// Work outside a turn, such as another extension posting an event frame to
/// the session's kernel, asks for it here. A live kernel is handed back at
/// once; otherwise the request parks and boots one the same way a tool call's
/// kernel arrives (`park` -> `request_kernel` -> `kernel_opened`).
@internal
pub fn ensure_kernel(
  state: State(message),
  reply: Subject(Result(runtime.Session, String)),
  work: message,
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: state.closing || state.moved != None,
    return: fn() { session_shared.answer(state, reply, Error(ensure_closing)) },
  )
  case kernel_or_park(state, work, boot) {
    Error(state) -> actor.continue(state)
    Ok(state) ->
      case state.kernel {
        Some(kernel) -> session_shared.answer(state, reply, Ok(kernel))
        None -> session_shared.answer(state, reply, Error(ensure_closing))
      }
  }
}

fn acquire_parked(
  state: State(message),
  reply: Subject(Result(runtime.Session, String)),
  work: message,
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  case kernel_or_park(state, work, boot) {
    Error(state) -> actor.continue(state)
    Ok(state) ->
      case state.kernel {
        Some(kernel) -> hand_kernel(state, kernel, reply)
        None -> session_shared.answer(state, reply, Error(acquire_refused))
      }
  }
}

/// Adopting loaded the history the running worker already holds; the actor
/// drops its copy again.
fn hand_kernel(
  state: State(message),
  kernel: runtime.Session,
  reply: Subject(Result(runtime.Session, String)),
) -> actor.Next(State(message), message) {
  session_shared.answer(
    session_state.State(..state, history: None),
    reply,
    Ok(kernel),
  )
}

/// A turn about to wait on its model releases its kernel if the wait outlasts
/// `rest_ms`; its next tool call reacquires one. A tool call or the next
/// request makes the timer stale.
@internal
pub fn arm_rest(
  state: State(message),
  id: String,
  on_rest: fn(String, Int) -> message,
) -> State(message) {
  case state.kernel {
    Some(_) -> {
      let token = state.rest_token + 1
      let _timer =
        albedo_clock.send_after(state.self, rest_ms, on_rest(id, token))
      session_state.State(..state, rest_token: token)
    }
    None -> state
  }
}

/// Checks a turn's kernel again while its model wait lasts.
@internal
pub fn rest_later(
  self: Subject(message),
  id: String,
  token: Int,
  on_rest: fn(String, Int) -> message,
) -> Nil {
  let _timer = albedo_clock.send_after(self, 1000, on_rest(id, token))
  Nil
}

/// The resting release's guards, for a kernel under a live turn waiting on
/// its model since the timer `token` was armed.
@internal
pub fn restable(state: State(message), id: String, token: Int) -> Bool {
  token == state.rest_token
  && turn.live(state.activity, id)
  && !session_shared.uses_kernel_transition(state)
  && state.booting == None
  && option.map(state.kernel, runtime.live_work) == Some(Ok(0))
}

/// Refuses the kernel requests a cancelled run left parked, so its worker
/// stops now instead of when the kernel arrives.
@internal
pub fn refuse_acquires(
  state: State(message),
  keep_parked: fn(message) -> Bool,
) -> State(message) {
  let refuse = fn(parked: List(message)) { list.filter(parked, keep_parked) }
  session_state.State(
    ..state,
    booting: option.map(state.booting, fn(boot) { #(boot.0, refuse(boot.1)) }),
    releasing: option.map(state.releasing, refuse),
    checkpointing: option.map(state.checkpointing, refuse),
  )
  |> withdraw_unused_boot
}

/// The state when a live kernel is here; otherwise `work` is parked until one
/// arrives and the state that asked for it comes back as the error.
fn kernel_or_park(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> Result(State(message), State(message)) {
  case state.closing, session_shared.uses_kernel_transition(state) {
    True, _ -> Error(state)
    _, True -> Error(park(state, work, boot))
    _, False ->
      case session_namespace.ready(state) {
        #(state, Some(_)) -> Ok(state)
        #(state, None) -> Error(park(state, work, boot))
      }
  }
}

/// Keep `work` for when the kernel is ready, asking for one if nobody has.
@internal
pub fn park(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> State(message) {
  case state.checkpointing {
    Some(parked) ->
      session_state.State(
        ..state,
        checkpointing: Some(case list.contains(parked, work) {
          True -> parked
          False -> list.append(parked, [work])
        }),
      )
    None ->
      case state.releasing {
        Some(parked) ->
          session_state.State(
            ..state,
            releasing: Some(case list.contains(parked, work) {
              True -> parked
              False -> list.append(parked, [work])
            }),
          )
        None -> park_workspace(state, work, boot)
      }
  }
}

fn park_workspace(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> State(message) {
  case state.workspace_reset {
    Some(parked) ->
      session_state.State(
        ..state,
        workspace_reset: Some(case list.contains(parked, work) {
          True -> parked
          False -> list.append(parked, [work])
        }),
      )
    None -> park_kernel(state, work, boot)
  }
}

@internal
pub fn park_kernel(
  state: State(message),
  work: message,
  boot: BootMessages(message),
) -> State(message) {
  case state.booting {
    Some(#(attempts, parked)) ->
      case list.contains(parked, work) {
        True -> state
        False ->
          session_state.State(
            ..state,
            booting: Some(#(attempts, list.append(parked, [work]))),
          )
      }
    None -> {
      let state = request_kernel(state, boot)
      session_state.State(..state, booting: Some(#(1, [work])))
    }
  }
  |> session_state.announce
}

fn request_kernel(
  state: State(message),
  boot: BootMessages(message),
) -> State(message) {
  let self = state.self
  // A released session waking is what spares are kept for.
  case state.released {
    Some(_) -> runtime.want_spares(state.host)
    None -> Nil
  }
  let token = state.boot_token + 1
  let ticket =
    runtime.open_session_request(
      state.host,
      state.info.id,
      state.info.cwd,
      fn(outcome) { process.send(self, boot.kernel_opened(token, outcome)) },
    )
  session_state.State(
    ..state,
    boot_ticket: option.from_result(ticket),
    boot_token: token,
  )
}

/// Adopting revives saved variables only for a session with history, so the
/// transcript is asked what it holds first.
fn adopt(state: State(message), kernel: runtime.Session) -> State(message) {
  let held =
    conversation.held(runtime.ledger(state.host), state.info.id)
    |> result.unwrap(conversation.Held(False, False))
  session_namespace.adopt(state, kernel, held)
  |> session_prompt.reconcile_prompt
}

/// Shows what preparing the session's composition warned about.
fn warn(state: State(message), warnings: List(String)) -> State(message) {
  list.fold(warnings, state, fn(state, warning) {
    session_state.emit(state, view.note("daemon", "Warning: " <> warning))
  })
}

/// The kernel arrived or failed. Parked work runs again on success; a lost
/// kernel is reset and asked for once more; any other failure fails only the
/// parked work. Queued letters are not lost: they stay undelivered, and the
/// dispatcher offers them again.
fn kernel_opened(
  state: State(message),
  outcome: Result(runtime.Session, python.Error),
  hooks: OpenedHooks(message),
) -> State(message) {
  case state.booting, outcome {
    None, Ok(kernel) ->
      case state.kernel {
        None -> adopt(state, kernel)
        // The held kernel is gone, so this arrival is its replacement: adopt
        // it, so its notice reaches the model, instead of dropping both the
        // kernel and the story about what the swap ended.
        Some(existing) ->
          case runtime.alive(existing) {
            False -> adopt(state, kernel)
            // An arrival nobody asked for while a live kernel serves: the
            // runtime still holds it for the session's next open.
            True -> state
          }
      }
    None, Error(_) -> state
    Some(#(attempts, parked)), Error(python.Lost) if attempts < 2 -> {
      runtime.reset_session_async(state.host, state.info.id)
      let state = request_kernel(state, hooks.boot)
      session_state.State(..state, booting: Some(#(attempts + 1, parked)))
    }
    Some(#(_, parked)), Ok(kernel) ->
      adopt(session_state.State(..state, booting: None), kernel)
      |> warn(runtime.warnings(kernel))
      |> run_parked(parked, hooks)
    Some(#(attempts, parked)), Error(error) ->
      case attempts < 2 && stale_composition(error) {
        // Composition inputs moved while the kernel prepared, as when a
        // generated title renames the session; preparing again sees the new
        // inputs, while a real startup problem still pauses the inputs.
        True -> {
          let state = request_kernel(state, hooks.boot)
          session_state.State(..state, booting: Some(#(attempts + 1, parked)))
        }
        False -> boot_failed(state, parked, error, hooks)
      }
  }
}

/// Whether a failed start only lost a race with changed composition inputs.
/// The runtime reports that only as text (`runtime/catalog.failure_text` and
/// `runtime/preparation`); `test/proptest/kernel_boot_retry_prop.gleam` pins
/// the catalog's wording.
@internal
pub fn stale_composition(error: python.Error) -> Bool {
  case error {
    python.Unavailable(message) | python.Invalid(message) ->
      // nolint: albedo_text_decisions -- The runtime reports a superseded composition only as this text.
      string.contains(message, "composition inputs changed during")
    _ -> False
  }
}

fn boot_failed(
  state: State(message),
  parked: List(message),
  error: python.Error,
  hooks: OpenedHooks(message),
) -> State(message) {
  let why =
    "could not start the session python kernel: "
    <> case error {
      python.Unavailable(message) | python.Invalid(message) -> message
      python.Lost -> "the kernel exited while starting"
      python.Busy | python.Detached -> "the kernel is busy"
    }
  list.fold(
    parked,
    session_state.State(..state, booting: None),
    fn(state, work) { hooks.fail_parked(state, work, why) },
  )
}

/// Turns start here and now, so no status read can fall between the kernel
/// or composition arriving and its turn starting; work that answers a caller
/// is handled as a message again.
fn run_parked(
  state: State(message),
  parked: List(message),
  hooks: OpenedHooks(message),
) -> State(message) {
  list.fold(parked, state, fn(state, work) {
    case work == hooks.signals.start_queued, work == hooks.signals.resume {
      True, _ -> hooks.on_start_queued(state)
      _, True -> hooks.on_resume(state)
      False, False -> {
        process.send(state.self, work)
        state
      }
    }
  })
}

/// A cancelled turn may share preparation with commands still parked here.
@internal
pub fn withdraw_unused_boot(state: State(message)) -> State(message) {
  case state.booting, state.boot_ticket {
    Some(#(_, [])), Some(_) -> withdraw_boot(state)
    _, _ -> state
  }
}

@internal
pub fn withdraw_empty_queue_boot(
  state: State(message),
  signals: Signals(message),
) -> State(message) {
  case session_shared.queue_starts(state), turn.running(state.activity) {
    False, None ->
      session_state.State(
        ..state,
        booting: option.map(state.booting, fn(boot) {
          #(
            boot.0,
            list.filter(boot.1, fn(work) {
              work != signals.start_queued && work != signals.resume
            }),
          )
        }),
      )
      |> withdraw_unused_boot
    _, _ -> state
  }
}

@internal
pub fn withdraw_boot(state: State(message)) -> State(message) {
  case state.boot_ticket {
    Some(ticket) -> runtime.cancel_request_ticket(ticket)
    None -> Nil
  }
  session_state.State(
    ..state,
    booting: None,
    boot_ticket: None,
    boot_token: state.boot_token + 1,
  )
}
