//// Session inbox queue management, input holds/edits/cancellations, and turn
//// interruption/abort handlers.

import albedo/acp/acp
import albedo/acp/acp_session
import albedo/model_loop/loop
import albedo/observation/events as view
import albedo/refusal.{type Refusal}
import albedo/runtime
import albedo/session/inbox
import albedo/session/session_kernel_boot
import albedo/session/session_naming
import albedo/session/session_progress
import albedo/session/session_shared.{type Signals}
import albedo/session/session_state.{type State}
import albedo/session/session_submission
import albedo/session/turn.{type Submission}
import albedo/storage/mail
import albedo/storage/operations
import albedo_clock
import albedo_sdk/letter as mail_value
import albedo_sdk/store
import gleam/bool
import gleam/dict
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

/// How long an idle parent waits for more of its children to report failure.
const failure_hold_ms = 400

@internal
pub type CancelOutcomes(c) {
  CancelOutcomes(
    cancelled: c,
    interrupt_requested: c,
    shared_running: c,
    not_pending: c,
  )
}

@internal
pub type StopHooks(message) {
  StopHooks(
    signals: Signals(message),
    on_abort: fn(String) -> message,
    keep_parked_acquire: fn(message) -> Bool,
  )
}

/// Someone stored or withdrew a row in this session's inbox: clients read the
/// queue again, and a resting session starts a turn when a waiting row starts
/// one. A session that moved away leaves its rows to the dispatcher, which
/// settles them. Children that fail together land in one turn: a resting
/// parent waits briefly after a failure letter so its siblings' join it.
@internal
pub fn inbox_changed(
  state: State(message),
  signals: Signals(message),
  on_start_queued: fn(State(message)) -> State(message),
) -> State(message) {
  let state = session_state.queue_changed(state)
  case state.moved, state.holding_failure, turn.running(state.activity) {
    Some(_), _, _ -> {
      mail.waiting()
      session_shared.flush(state, turn.left_behind)
    }
    None, True, _ -> state
    None, False, None ->
      case !session_state.halted_for_safety(state) && failure_waits(state) {
        True -> {
          let _timer =
            albedo_clock.send_after(
              state.self,
              failure_hold_ms,
              signals.start_queued,
            )
          session_state.State(..state, holding_failure: True)
          |> session_state.announce
        }
        False -> on_start_queued(state)
      }
    None, False, Some(_) ->
      session_state.State(..state, inbox_changed_during_run: True)
      |> restart_for_waiting_event
      |> on_start_queued
  }
}

@internal
pub fn restart_for_waiting_event(state: State(message)) -> State(message) {
  case state.inbox_changed_during_run, turn.running(state.activity) {
    True, Some(run) -> {
      use <- bool.guard(!turn.request_restartable(run), state)
      case session_shared.queued(state) |> result.map(turn.event_steers) {
        Ok(True) -> turn.restart_request(run)
        _ -> Nil
      }
      session_state.State(..state, inbox_changed_during_run: False)
    }
    _, _ -> state
  }
}

/// Whether a child's failure letter waits in the inbox.
fn failure_waits(state: State(message)) -> Bool {
  session_shared.queued(state)
  |> result.unwrap([])
  |> list.any(fn(row) {
    case row.kind {
      mail_value.Stopped(..) -> True
      _ -> False
    }
  })
}

/// Rows waiting in the inbox that this session never took are dropped there
/// too; those its running turn took are not. A dropped row with a receipt is
/// cancelled, and its clients hear so.
@internal
pub fn drop_queued_in(
  state: State(message),
  ids: List(String),
  signals: Signals(message),
) -> #(State(message), Result(List(String), String)) {
  let ledger = runtime.ledger(state.host)
  let taken = turn.letters(state.active_submissions)
  let dropped = {
    use waiting <- result.try(mail.still_waiting(
      ledger,
      state.info.id,
      list.filter(ids, fn(id) { !list.contains(taken, id) }),
    ))
    use _ <- result.try(operations.cancel_inputs(ledger, state.info.id, waiting))
    use _ <- result.map(
      store.query(ledger, mail.drop_in(_, state.info.id, waiting)),
    )
    waiting
  }
  case dropped {
    Error(error) -> #(state, Error(error))
    Ok(dropped) -> #(
      state
        |> session_submission.refresh_ids(dropped)
        |> session_kernel_boot.withdraw_empty_queue_boot(signals)
        |> session_state.queue_changed
        |> session_state.announce,
      Ok(dropped),
    )
  }
}

@internal
pub fn hold_input_in(
  state: State(message),
  id: String,
  hold_ms: Int,
  on_lapsed: fn(String, Int) -> message,
) -> #(State(message), Result(Nil, Refusal)) {
  case waiting_message(state, id) {
    Error(reason) -> #(state, Error(reason))
    Ok(Nil) -> {
      let _held =
        mail.hold(
          runtime.ledger(state.host),
          state.info.id,
          id,
          albedo_clock.system_ms() + albedo_clock.delay_ms(hold_ms),
        )
      let deadline = albedo_clock.monotonic_ms() + hold_ms
      let _timer =
        albedo_clock.send_after(state.self, hold_ms, on_lapsed(id, deadline))
      #(
        session_state.State(
          ..state,
          held: dict.insert(state.held, id, deadline),
        )
          |> session_state.queue_changed,
        Ok(Nil),
      )
    }
  }
}

@internal
pub fn release_input_in(
  state: State(message),
  id: String,
  signals: Signals(message),
  on_start_queued: fn(State(message)) -> State(message),
) -> State(message) {
  let _released =
    mail.release_hold(runtime.ledger(state.host), state.info.id, id)
  session_state.State(..state, held: dict.delete(state.held, id))
  |> inbox_changed(signals, on_start_queued)
}

@internal
pub fn handle_hold_lapsed(
  state: State(message),
  id: String,
  deadline: Int,
  signals: Signals(message),
  on_start_queued: fn(State(message)) -> State(message),
) -> actor.Next(State(message), message) {
  case dict.get(state.held, id) {
    Ok(held) if held == deadline ->
      actor.continue(release_input_in(state, id, signals, on_start_queued))
    _ -> actor.continue(state)
  }
}

@internal
pub fn edit_input_in(
  state: State(message),
  submission: Submission,
  signals: Signals(message),
  on_start_queued: fn(State(message)) -> State(message),
) -> #(State(message), Result(Nil, Refusal)) {
  let id = option.unwrap(submission.submission_id, "")
  let #(state, edited) = case waiting_message(state, id) {
    Error(refused) -> #(state, Error(refused))
    Ok(Nil) ->
      case session_shared.refused_media(state, submission) {
        #(state, Some(refused)) -> #(state, Error(refused))
        #(state, None) -> #(state, replace_input(state, submission))
      }
  }
  case edited {
    // A hold the edit could not use stays until it is released or lapses.
    Error(refusal.InputNotWaiting) | Error(refusal.InputNotEditable) | Ok(_) -> #(
      release_input_in(state, id, signals, on_start_queued),
      edited,
    )
    Error(_) -> #(state, edited)
  }
}

fn replace_input(
  state: State(message),
  submission: Submission,
) -> Result(Nil, Refusal) {
  use replaced <- result.try(
    inbox.replace(runtime.ledger(state.host), state.info.id, submission)
    |> refusal.storage,
  )
  use <- bool.guard(when: !replaced, return: Error(refusal.InputNotWaiting))
  Ok(Nil)
}

/// Whether `id` is a person's typed message still waiting in this session's
/// inbox, one its running turn has not taken.
fn waiting_message(state: State(message), id: String) -> Result(Nil, Refusal) {
  use rows <- result.try(
    inbox.waiting(
      runtime.ledger(state.host),
      state.info.id,
      turn.letters(state.active_submissions),
      False,
    )
    |> refusal.storage,
  )
  case list.find(rows, fn(row) { row.id == id }) {
    Ok(turn.Queued(kind: mail_value.Input(mail_value.Typed), ..)) -> Ok(Nil)
    Ok(_) -> Error(refusal.InputNotEditable)
    Error(_) -> Error(refusal.InputNotWaiting)
  }
}

/// The inbox orders the queue; the session reads it in that order.
@internal
pub fn arrange_queue_in(
  state: State(message),
  ids: List(String),
) -> #(State(message), Result(Nil, String)) {
  let ledger = runtime.ledger(state.host)
  case store.query(ledger, mail.arrange_in(_, state.info.id, ids)) {
    Error(error) -> #(state, Error(error))
    Ok(_) -> #(session_state.queue_changed(state), Ok(Nil))
  }
}

@internal
pub fn handle_cancel_input(
  state: State(message),
  id: String,
  digest: Option(acp.Digest),
  reply: Subject(Result(c, Refusal)),
  outcomes: CancelOutcomes(c),
  signals: Signals(message),
  on_abort: fn(String) -> message,
) -> actor.Next(State(message), message) {
  case
    acp_session.authorize_cancellation(
      runtime.ledger(state.host),
      state.info.id,
      digest,
    )
  {
    Ok(_) ->
      actor.continue(cancel_input_in(
        state,
        id,
        reply,
        outcomes,
        signals,
        on_abort,
      ))
    Error(reason) -> session_shared.answer(state, reply, Error(reason))
  }
}

fn cancel_input_in(
  state: State(message),
  id: String,
  reply: Subject(Result(c, Refusal)),
  outcomes: CancelOutcomes(c),
  signals: Signals(message),
  on_abort: fn(String) -> message,
) -> State(message) {
  let ledger = runtime.ledger(state.host)
  let taken = turn.letters(state.active_submissions)
  let waiting = case list.contains(taken, id) {
    True -> Ok([])
    False -> mail.still_waiting(ledger, state.info.id, [id])
  }
  case waiting {
    Error(error) -> {
      process.send(reply, Error(refusal.Unavailable(error)))
      state
    }
    Ok([_, ..]) ->
      case operations.cancel_inputs(ledger, state.info.id, [id]) {
        Error(error) -> {
          process.send(reply, Error(refusal.Unavailable(error)))
          state
        }
        Ok(_) -> {
          process.send(reply, Ok(outcomes.cancelled))
          state
          |> session_submission.refresh_ids([id])
          |> session_kernel_boot.withdraw_empty_queue_boot(signals)
          |> session_state.queue_changed
          |> session_state.announce
        }
      }
    Ok([]) ->
      cancel_running_input(state, id, reply, outcomes, signals, on_abort)
  }
}

fn cancel_running_input(
  state: State(message),
  id: String,
  reply: Subject(Result(c, Refusal)),
  outcomes: CancelOutcomes(c),
  signals: Signals(message),
  on_abort: fn(String) -> message,
) -> State(message) {
  case session_shared.interruptible_run(state), state.active_submissions {
    // The turn's opening commit is still on the writer: once it lands,
    // the input is the open turn's or back in the queue, so decide then.
    // A write queued now lands after it.
    Some(run), [submission]
      if submission.operation_id == Some(id) && !run.opened
    ->
      session_state.write_then(state, fn() { Nil }, fn(state, _) {
        cancel_input_in(state, id, reply, outcomes, signals, on_abort)
      })
    Some(run), [submission] if submission.operation_id == Some(id) -> {
      session_shared.interrupt_kernel(state)
      let _timer = albedo_clock.send_after(state.self, 2500, on_abort(run.id))
      process.send(reply, Ok(outcomes.interrupt_requested))
      session_state.State(..state, activity: session_shared.cancel_turn(state))
      |> session_state.announce
    }
    Some(_), submissions -> {
      let shared =
        list.any(submissions, fn(submission) {
          submission.operation_id == Some(id)
        })
      process.send(
        reply,
        Ok(case shared {
          True -> outcomes.shared_running
          False -> outcomes.not_pending
        }),
      )
      state
    }
    _, _ -> {
      process.send(reply, Ok(outcomes.not_pending))
      state
    }
  }
}

@internal
pub fn handle_interrupt(
  state: State(message),
  reply: Subject(Bool),
  hooks: StopHooks(message),
) -> actor.Next(State(message), message) {
  let state = session_naming.cancel_initial(state)
  case operations.cancel(runtime.ledger(state.host), state.info.id) {
    Error(error) ->
      session_shared.answer(
        session_state.emit(state, view.error(error)),
        reply,
        False,
      )
    Ok(cancelled) -> {
      let #(state, stopped) = stop_waiting(state, cancelled, hooks)
      session_shared.answer(state, reply, stopped)
    }
  }
}

@internal
pub fn handle_interrupt_captured(
  state: State(message),
  observed: Option(#(Option(String), Int)),
  reply: Subject(Result(interruption, String)),
  make_interruption: fn(Option(String), Bool, List(String)) -> interruption,
  on_abort: fn(String) -> message,
) -> actor.Next(State(message), message) {
  // Without an observation, stop what runs now and every input accepted so
  // far; the actor handles one message at a time, so nothing lands between.
  let #(run_id, through_order) = case observed {
    Some(observed) -> observed
    None -> #(
      option.map(session_shared.interruptible_run(state), fn(run) { run.id }),
      9_007_199_254_740_991,
    )
  }
  case
    operations.cancel_through(
      runtime.ledger(state.host),
      state.info.id,
      through_order,
    )
  {
    Error(error) -> session_shared.answer(state, reply, Error(error))
    Ok(cancelled) -> {
      let state = session_naming.cancel_through(state, through_order)
      let requested = case session_shared.interruptible_run(state), run_id {
        Some(run), Some(id) if run.id == id -> {
          session_shared.interrupt_kernel(state)
          let _timer =
            albedo_clock.send_after(state.self, 2500, on_abort(run.id))
          True
        }
        _, _ -> False
      }
      let state = case requested {
        True ->
          session_state.State(
            ..session_progress.clear_tool_progress(state),
            activity: session_shared.cancel_turn(state),
          )
        False -> state
      }
      let state =
        session_submission.refresh_ids(state, cancelled)
        |> session_state.queue_changed
        |> session_state.announce
      session_shared.answer(
        state,
        reply,
        Ok(make_interruption(run_id, requested, cancelled)),
      )
    }
  }
}

/// Cancels the running turn, or the one waiting for the kernel to start
/// what waits in the inbox; the Bool says whether there was any. The caller
/// already cancelled a person's waiting inputs (`cancelled`); every other
/// row stays in the inbox and can start a later turn.
@internal
pub fn stop_waiting(
  state: State(message),
  cancelled: List(String),
  hooks: StopHooks(message),
) -> #(State(message), Bool) {
  let waiting =
    cancelled != []
    || session_shared.waiting_turn(state, hooks.signals)
    || session_shared.queue_starts(state)
  let state = session_submission.refresh_ids(state, cancelled)
  case session_shared.interruptible_run(state), waiting {
    None, True -> {
      let state = session_progress.clear_tool_progress(state)
      #(
        session_state.State(
          ..state,
          // A finishing run still reports its inputs when its end lands.
          active_submissions: case state.finishing {
            True -> state.active_submissions
            False -> []
          },
          blocked_until: 0,
          suite: session_state.Suite(..state.suite, awaiting_person: False),
          workspace_probe: None,
          booting: option.map(state.booting, fn(boot) {
            #(
              boot.0,
              list.filter(boot.1, fn(work) {
                work != hooks.signals.start_queued
                && work != hooks.signals.resume
              }),
            )
          }),
        )
          |> session_kernel_boot.withdraw_unused_boot
          |> session_state.queue_changed
          |> session_state.announce,
        True,
      )
    }
    None, False -> #(state, False)
    Some(run), _ -> {
      session_shared.interrupt_kernel(state)
      let _timer =
        albedo_clock.send_after(state.self, 2500, hooks.on_abort(run.id))
      #(
        session_state.State(
          ..session_progress.clear_tool_progress(
            session_kernel_boot.refuse_acquires(
              state,
              hooks.keep_parked_acquire,
            ),
          ),
          blocked_until: 0,
          suite: session_state.Suite(..state.suite, awaiting_person: False),
          activity: session_shared.cancel_turn(state),
        )
          |> session_state.queue_changed
          |> session_state.announce,
        True,
      )
    }
  }
}

@internal
pub fn handle_abort(
  state: State(message),
  id: String,
  on_finish_run: fn(
    State(message),
    turn.Run,
    Result(Option(String), loop.Failure),
  ) -> actor.Next(State(message), message),
) -> actor.Next(State(message), message) {
  case turn.owner(state.activity, id) {
    Some(run) if run.cancelled -> {
      // The Cancel-time interrupt may have landed on an idle kernel,
      // before the turn reached a tool; a stalled actor can delay this
      // Abort past a tool gate, so interrupt whatever runs now too.
      session_shared.interrupt_kernel(state)
      session_shared.kill(run.pid)
      on_finish_run(state, run, Error(loop.RunFailed("cancelled")))
    }
    _ -> actor.continue(state)
  }
}

@internal
pub fn handle_quiet_turn(
  state: State(message),
  reply: Subject(Result(Nil, String)),
) -> actor.Next(State(message), message) {
  session_shared.answer(state, reply, case turn.quiet(state.activity) {
    True -> Ok(Nil)
    False -> Error("no turn is running")
  })
}

@internal
pub fn handle_event_hold_lapsed(
  state: State(message),
  until: Int,
  on_start_queued: fn(State(message)) -> State(message),
) -> actor.Next(State(message), message) {
  case state.event_hold {
    Some(#(current, _)) if current == until ->
      actor.continue(
        session_state.State(..state, event_hold: None)
        |> on_start_queued
        |> session_state.announce,
      )
    _ -> actor.continue(state)
  }
}
