//// Tool progress projection, stream watcher tracking, glances, and context
//// snapshot management for the session coordinator.

import albedo/observation/active_output
import albedo/observation/context_snapshot
import albedo/observation/events as view
import albedo/observation/tool_progress as tool_progress_state
import albedo/runtime
import albedo/runtime/catalog as session_catalog
import albedo/session/session_shared
import albedo/session/session_state.{type State}
import albedo/session/turn
import albedo/storage/images
import albedo_clock
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

@internal
pub fn tool_progress_delta(
  state: State(message),
  run_id: String,
  step: Int,
  attempt: Int,
  output_index: Int,
  name: String,
  fragment: String,
  reply: Subject(Bool),
  on_flush: fn(Int) -> message,
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(when: !turn.live(state.activity, run_id), return: fn() {
    session_shared.answer(state, reply, False)
  })
  let was_enabled = tool_progress_state.enabled(state.tool_progress)
  let had_calls = tool_progress_state.has_calls(state.tool_progress)
  let tool_progress_state.Update(progress, snapshot, invalidates_progress) =
    tool_progress_state.update(
      state.tool_progress,
      generation: state.generation,
      run_id: run_id,
      step: step,
      attempt: attempt,
      output_index: output_index,
      incoming_name: name,
      fragment: fragment,
    )
  let overflow = was_enabled && !tool_progress_state.enabled(progress)
  let clear_previous = { invalidates_progress && had_calls } || overflow
  let state =
    apply_tool_progress(state, progress, snapshot, clear_previous, on_flush)
  session_shared.answer(state, reply, True)
}

@internal
pub fn tool_progress_running(
  state: State(message),
  run_id: String,
  step: Int,
  attempt: Int,
  output_index: Int,
  tool_call_id: String,
  name: String,
  reply: Subject(Bool),
  on_flush: fn(Int) -> message,
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(when: !turn.live(state.activity, run_id), return: fn() {
    session_shared.answer(state, reply, False)
  })
  let had_calls = tool_progress_state.has_calls(state.tool_progress)
  let tool_progress_state.Update(progress, snapshot, invalidates_progress) =
    tool_progress_state.running(
      state.tool_progress,
      generation: state.generation,
      run_id: run_id,
      step: step,
      attempt: attempt,
      output_index: output_index,
      tool_call_id: tool_call_id,
      name: name,
    )
  let state =
    apply_tool_progress(
      session_state.State(
        ..state,
        activity: turn.started(state.activity, run_id, tool_call_id),
      ),
      progress,
      snapshot,
      invalidates_progress && had_calls,
      on_flush,
    )
  session_shared.answer(state, reply, True)
}

fn apply_tool_progress(
  state: State(message),
  progress: tool_progress_state.Projection,
  snapshot: Option(tool_progress_state.Snapshot),
  clear_previous: Bool,
  on_flush: fn(Int) -> message,
) -> State(message) {
  let state = case clear_previous {
    True -> invalidate_progress_timer(state)
    False -> state
  }
  let state = session_state.State(..state, tool_progress: progress)
  let state = case clear_previous {
    True -> session_state.emit(state, view.clear_tool_progress())
    False -> state
  }
  let state = case snapshot {
    Some(snapshot) ->
      session_state.emit(state, view.tool_progress_event(snapshot))
    None -> state
  }
  schedule_progress_flush(state, on_flush)
}

@internal
pub fn tool_progress_reset(
  state: State(message),
  run_id: String,
  attempt: Int,
  reply: Subject(Nil),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(when: !turn.live(state.activity, run_id), return: fn() {
    session_shared.answer(state, reply, Nil)
  })
  let state = invalidate_progress_timer(state)
  let progress = tool_progress_state.reset_attempt(attempt)
  let state = session_state.State(..state, tool_progress: progress)
  session_shared.answer(
    session_state.emit(state, view.clear_tool_progress()),
    reply,
    Nil,
  )
}

@internal
pub fn tool_progress_finish(
  state: State(message),
  run_id: String,
  progress_id: String,
  reply: Subject(Nil),
  on_flush: fn(Int) -> message,
) -> actor.Next(State(message), message) {
  case turn.owner(state.activity, run_id) {
    None -> session_shared.answer(state, reply, Nil)
    Some(_) -> {
      let progress =
        tool_progress_state.finish_call(state.tool_progress, progress_id)
      let state = session_state.State(..state, tool_progress: progress)
      session_shared.answer(
        schedule_progress_flush(state, on_flush),
        reply,
        Nil,
      )
    }
  }
}

fn invalidate_progress_timer(state: State(message)) -> State(message) {
  let _cancelled = case state.progress_timer {
    Some(timer) -> process.cancel_timer(timer)
    None -> process.TimerNotFound
  }
  session_state.State(
    ..state,
    progress_timer_token: state.progress_timer_token + 1,
    progress_timer: None,
  )
}

fn schedule_progress_flush(
  state: State(message),
  on_flush: fn(Int) -> message,
) -> State(message) {
  case
    tool_progress_state.has_dirty(state.tool_progress),
    state.progress_timer
  {
    False, Some(_) -> invalidate_progress_timer(state)
    False, None | True, Some(_) -> state
    True, None -> {
      let token = state.progress_timer_token + 1
      let timer = albedo_clock.send_after(state.self, 100, on_flush(token))
      session_state.State(
        ..state,
        progress_timer_token: token,
        progress_timer: Some(timer),
      )
    }
  }
}

@internal
pub fn tool_progress_flush(
  state: State(message),
  token: Int,
) -> actor.Next(State(message), message) {
  case state.progress_timer, state.progress_timer_token == token {
    Some(_), True -> {
      let #(progress, snapshots) =
        tool_progress_state.flush_dirty(state.tool_progress)
      let state =
        session_state.State(
          ..state,
          tool_progress: progress,
          progress_timer: None,
        )
      let state =
        list.fold(snapshots, state, fn(state, snapshot) {
          session_state.emit(state, view.tool_progress_event(snapshot))
        })
      actor.continue(state)
    }
    _, _ -> actor.continue(state)
  }
}

@internal
pub fn clear_tool_progress(state: State(message)) -> State(message) {
  let had_calls = tool_progress_state.has_calls(state.tool_progress)
  let state = invalidate_progress_timer(state)
  let state =
    session_state.State(
      ..state,
      tool_progress: tool_progress_state.clear(state.tool_progress),
    )
  use <- bool.guard(when: !had_calls, return: state)
  session_state.emit(state, view.clear_tool_progress())
}

@internal
pub fn handle_watch(
  state: State(message),
  owner: process.Pid,
  key: String,
  notify: fn() -> Nil,
) -> actor.Next(State(message), message) {
  let watchers = case
    list.any(state.watchers, fn(watcher) {
      watcher.owner == owner && watcher.key == key
    })
  {
    True -> state.watchers
    False -> {
      let monitor = process.monitor(owner)
      [
        session_state.Watcher(owner, key, monitor, notify, False),
        ..state.watchers
      ]
    }
  }
  actor.continue(session_state.watch_glances(
    session_state.State(..state, watchers: watchers),
  ))
}

@internal
pub fn handle_unwatch(
  state: State(message),
  owner: process.Pid,
  key: String,
) -> actor.Next(State(message), message) {
  let watchers =
    list.filter(state.watchers, fn(watcher) {
      case watcher.owner == owner && watcher.key == key {
        True -> {
          process.demonitor_process(watcher.monitor)
          False
        }
        False -> True
      }
    })
  actor.continue(session_state.watch_glances(
    session_state.State(..state, watchers: watchers),
  ))
}

@internal
pub fn handle_consumed(
  state: State(message),
  owner: process.Pid,
  key: String,
  cursor_generation: String,
  cursor_sequence: Int,
  wake_consumed: Bool,
) -> actor.Next(State(message), message) {
  let watchers = case
    cursor_generation == state.generation
    && cursor_sequence >= 0
    && cursor_sequence <= state.sequence
  {
    False -> state.watchers
    True ->
      list.map(state.watchers, fn(watcher) {
        update_consumed_watcher(
          watcher,
          owner,
          key,
          cursor_sequence,
          wake_consumed,
          state.sequence,
        )
      })
  }
  actor.continue(session_state.watch_glances(
    session_state.State(..state, watchers: watchers),
  ))
}

fn update_consumed_watcher(
  watcher: session_state.Watcher,
  owner: process.Pid,
  key: String,
  cursor_sequence: Int,
  wake_consumed: Bool,
  sequence: Int,
) -> session_state.Watcher {
  use <- bool.guard(
    when: watcher.owner != owner || watcher.key != key,
    return: watcher,
  )
  let notified = watcher.notified && !wake_consumed
  case !notified && cursor_sequence < sequence {
    True -> {
      watcher.notify()
      session_state.Watcher(..watcher, notified: True)
    }
    False -> session_state.Watcher(..watcher, notified: notified)
  }
}

/// Another session may have written the work ledger or a vent since the last
/// read; the observation runs off the actor because it queues behind kernel
/// boots. A change publishes itself on the stream.
@internal
pub fn glances_due(
  state: State(message),
  on_observed: fn(Result(runtime.CompositionObservation, String)) -> message,
) -> State(message) {
  let state = session_state.glance_fired(state)
  let #(host, home, id, self) = #(
    state.host,
    state.home,
    state.info.id,
    state.self,
  )
  let _observer =
    process.spawn_unlinked(fn() {
      process.send(
        self,
        on_observed(
          runtime.observe_composition(host, home, id)
          |> result.map_error(session_catalog.failure_text),
        ),
      )
    })
  session_state.watch_glances(state)
}

@internal
pub fn handle_glances_observed(
  state: State(message),
  observed: Result(runtime.CompositionObservation, String),
) -> actor.Next(State(message), message) {
  actor.continue(case observed {
    Error(_) -> state
    Ok(observed) -> session_state.announce_glances(state, observed.glances)
  })
}

@internal
pub fn publish_active(
  state: State(message),
  event: view.Event,
) -> State(message) {
  case event {
    // A retry starts new message identities; deltas of the failed attempt
    // are published under the old ones first.
    view.Retry(..) -> {
      let state = session_state.flush_output(state)
      session_state.emit(
        session_state.State(
          ..state,
          active_output: active_output.retry(state.active_output),
        ),
        event,
      )
    }
    _ -> session_state.emit(state, event)
  }
}

/// A snapshot rebuilt for a session without a kernel goes with its history.
@internal
pub fn forget_recomputed_context(state: State(message)) -> State(message) {
  case state.kernel {
    None -> session_state.State(..state, context: session_state.unprepared())
    Some(_) -> state
  }
}

@internal
pub fn handle_record_context(
  state: State(message),
  id: String,
  snapshot: context_snapshot.Snapshot,
  compacted: Bool,
  reply: Subject(Nil),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(when: !turn.live(state.activity, id), return: fn() {
    session_shared.answer(state, reply, Nil)
  })
  let was = turn.running(state.activity)
  let activity = turn.clear_compaction(state.activity, id)
  let state = session_state.State(..state, context: snapshot, activity:)
  let state = case was == turn.running(activity) {
    True -> state
    False -> session_state.announce(state)
  }
  let state =
    case compacted {
      True -> elide_compacted_images(state)
      False -> state
    }
    |> session_state.invalidate(
      view.StaleContext,
      "/sessions/" <> state.info.id <> "/context",
    )
  session_shared.answer(state, reply, Nil)
}

/// The plugin has committed its new projection. Clean up before the next
/// provider request, while the session actor serializes transcript writes.
fn elide_compacted_images(state: State(message)) -> State(message) {
  let elided = case context_snapshot.retained_tool_calls(state.context) {
    Some(calls) ->
      images.elide_evicted(runtime.ledger(state.host), state.info.id, calls)
    None -> Ok(0)
  }
  case elided {
    Ok(0) -> state
    Ok(_) -> session_state.State(..state, history: None)
    Error(error) ->
      session_state.emit(state, view.error("image cleanup skipped: " <> error))
  }
}
