//// Callers finish kernel and composition observations outside the actor.

import albedo/kernel/commands/tool_progress as tool_progress_state
import albedo/observation/active_output
import albedo/observation/event_buffer
import albedo/platform/refusal.{type Refusal}
import albedo/records/history/conversation
import albedo/records/usage/session_cost
import albedo/runtime
import albedo/runtime/catalog as session_catalog
import albedo/session.{type Message, type Session, type State, type Unobserved}
import albedo/session/history/session_namespace
import albedo/session/session_state
import albedo/session/turns/session_shared
import albedo_sdk/store
import albedo_sqlite
import gleam/erlang/process.{type Subject}
import gleam/json
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result
import sqlight

@internal
pub fn summary(state: State) -> session.Summary {
  session.Summary(
    session.Cursor(state.generation, state.sequence),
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
@internal
pub fn status(state: State) -> fn() -> Result(session.StatusRead, String) {
  let ledger = runtime.ledger(state.host)
  let kernel = session_namespace.kernel_observer(state)
  // Bind the facts, not `state`, so the transcript stays in the actor.
  let #(id, cursor, status, usage, spent, glances) = #(
    state.info.id,
    session.Cursor(state.generation, state.sequence),
    session_state.current_status(state),
    state.latest_usage,
    state.spent,
    state.announced_glances,
  )
  fn() {
    use observed <- result.map(kernel())
    session.StatusRead(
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
@internal
pub fn defer(state: State) -> Result(Unobserved, Refusal) {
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
      process.send(self, session.CaptureIn(db, reply))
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
  let summary = summary(state)
  let #(shells, pending_switch) = #(state.shell_commands, state.pending_switch)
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
    Ok(session.Capture(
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
      pending_switch,
    ))
  })
}

@internal
pub fn handle_capture_in(
  state: State,
  db: Option(sqlight.Connection),
  reply: Subject(Result(Unobserved, Refusal)),
) -> actor.Next(State, Message) {
  actor.continue(
    session_state.capture_when_ready(state, fn(state) {
      let captured = capture_in(state, db)
      // The capture lane's reader owns db; finalize the statements
      // this actor left on it before the loan ends, so the reader's
      // close is complete.
      case db {
        Some(db) -> albedo_sqlite.release(db)
        None -> Nil
      }
      process.send(reply, captured)
    }),
  )
}

@internal
pub fn handle_read(
  state: State,
  after: Option(session.Cursor),
  reply: Subject(
    Result(#(session.Cursor, List(json.Json), Option(Unobserved)), Refusal),
  ),
) -> actor.Next(State, Message) {
  let cursor = session.Cursor(state.generation, state.sequence)
  let replay = case after {
    Some(after) if after.generation == state.generation ->
      event_buffer.since(state.events, after.sequence, state.sequence)
    _ -> Error(Nil)
  }
  let page = case replay {
    Ok(events) -> Ok(#(cursor, events, None))
    Error(_) ->
      defer(state)
      |> result.map(fn(observe) { #(cursor, [], Some(observe)) })
  }
  session_shared.answer(state, reply, page)
}
