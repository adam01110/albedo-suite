//// Actor-owned session data and its bounded event stream.

import albedo/agent/acp_client/keeper
import albedo/agent/context/provider_request
import albedo/agent/model_loop/history_prefix
import albedo/assembly/composition/selection
import albedo/kernel/commands/tool_progress
import albedo/observation/active_output
import albedo/observation/context_snapshot
import albedo/observation/event_buffer
import albedo/observation/events as view
import albedo/observation/output_pace
import albedo/observation/session_activity
import albedo/platform/bus/bus
import albedo/platform/settings/live_output
import albedo/records/commands/shell_commands
import albedo/records/history/conversation
import albedo/records/history/queued_switch
import albedo/records/side_question
import albedo/records/storage/active_output_store
import albedo/records/storage/inbox
import albedo/records/storage/mail
import albedo/records/storage/operations
import albedo/records/storage/submission.{type Submission}
import albedo/records/turn
import albedo/records/usage/session_cost
import albedo/records/usage/usage
import albedo/runtime
import albedo/runtime/admission
import albedo_clock
import albedo_model as types
import albedo_sdk/queue
import albedo_sdk/session_info
import albedo_sdk/store
import albedo_sdk/transcript
import albedo_wire/sessions as wire
import albedo_wire/unreferenced as stream
import albedo_wire_router as router
import gleam/bool
import gleam/dict
import gleam/erlang/process.{type Subject}
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/string

pub type Watcher {
  Watcher(
    owner: process.Pid,
    key: String,
    monitor: process.Monitor,
    notify: fn() -> Nil,
    notified: Bool,
  )
}

pub type TitleJob {
  TitleJob(
    revision: Int,
    initial_order: Option(Int),
    worker: process.Pid,
    stop: turn.Latch,
  )
}

pub type KernelNotice {
  KernelNotice(text: String, resets: Bool)
}

/// Why mail wakes are paused until the model, safety tier, or history
/// changes.
pub type SafetyHalt {
  SafetyHalt(provider: String, model: String, cyber_access: Option(String))
}

pub type State(message) {
  State(
    title_job: Option(TitleJob),
    title_revision: Int,
    active_output: active_output.Projection,
    side_question: Option(side_question.Exchange),
    shell_commands: List(shell_commands.Command),
    shell_worker: Option(#(String, process.Pid)),
    info: conversation.Info,
    acp: Bool,
    host: runtime.Runtime,
    kernel: Option(runtime.Session),
    /// The kernel the idle sweep released, whose composition stays prepared
    /// for the next open: its extensions keep hearing the session meanwhile.
    released: Option(runtime.Session),
    /// The composition the runtime prepared without a kernel, for a turn
    /// that starts while the session holds none.
    prepared: Option(runtime.Prepared),
    /// Bumped at each model request and tool call; a rest timer armed under
    /// an older value is stale.
    rest_token: Int,
    home: String,
    self: Subject(message),
    history: Option(List(transcript.Entry)),
    /// The rows before the cut of the last turn that read them, as its
    /// strategy no longer reads them; a turn under the same cut and rows
    /// reads only the rows after it, and a later cut adds the rows between.
    held_prefix: Option(history_prefix.Prefix),
    /// No tool call in the transcript lacks its result: known once a turn
    /// ends cleanly, until the next turn starts. While False, admission scans
    /// the transcript for calls a crash cut off.
    results_settled: Bool,
    latest_usage: Option(usage.Metadata),
    /// The total cost of every call that the session made, as the request
    /// ledger totalled it. It belongs to the session and not to a call: it
    /// survives a reload that clears `latest_usage`, and a call that no turn
    /// committed still adds to it. Read it when a run ends.
    spent: Option(types.Cost),
    activity: turn.Activity,
    pending_switch: Option(queued_switch.PendingSwitch),
    history_rewritten: Bool,
    /// a retry resends the request already built, which can still read these.
    shaken: List(String),
    /// Admitted inputs whose receipts the store has not committed yet.
    admitting: Int,
    /// The run ended and its end is being committed; it holds the session
    /// until then.
    finishing: Bool,
    /// Agent close waits for cancellation and durable turn completion.
    pending_agent_close: Option(message),
    /// The external agent that runs this session's turns, once a turn
    /// needed one (`session_agent`).
    agent: Option(keeper.Keeper),
    active_submissions: List(Submission),
    sequence: Int,
    events: event_buffer.Buffer,
    watchers: List(Watcher),
    /// What the kernel last told the model about itself (restored, lost,
    /// restarted), until a turn reads it; it waits in the inbox meanwhile
    /// (`session_namespace.set_notice`).
    notice: Option(KernelNotice),
    context: context_snapshot.Snapshot,
    pin: provider_request.Pin,
    /// Inputs evicted by the last prepared projection; the next live reload
    /// starts its pin at this baseline, even if its first turn compacts.
    prepared_head: Option(Int),
    last_touch: Int,
    /// While the kernel boots: boot attempts so far, and the work waiting for
    /// it, re-sent to the actor once the kernel is ready.
    booting: Option(#(Int, List(message))),
    boot_ticket: Option(admission.Ticket),
    boot_token: Int,
    /// Work parked until the previous workspace's kernel is confirmed stopped.
    workspace_reset: Option(List(message)),
    /// A remote workspace readiness probe running outside the actor.
    workspace_probe: Option(String),
    /// A `StartQueued` the actor sent itself and has not handled yet. Reads
    /// answered before it report the session preparing, not idle, so a
    /// client never hears that an input waiting to start is done.
    start_pending: Bool,
    releasing: Option(List(message)),
    checkpointing: Option(List(message)),
    closing: Bool,
    /// What this session answers to new input once it moved to another
    /// daemon (`moves.watch`), or None while it lives here.
    moved: Option(String),
    blocked_until: Int,
    /// A context read's composition request or rebuild is under way
    /// (albedo-suite).
    composing_context: Bool,
    /// Why waiting inputs could not start a turn, until `blocked_until`.
    blocking: Option(String),
    safety_halted: Option(SafetyHalt),
    /// A child's failure letter waits briefly for its siblings' before its
    /// turn starts; the session reports itself preparing meanwhile.
    holding_failure: Bool,
    event_hold: Option(#(Int, process.Timer)),
    inbox_changed_during_run: Bool,
    /// People's waiting inputs held while they edit them, by input id, with
    /// the monotonic deadline of each hold. The queue stops at the first held
    /// row, so neither it nor what waits behind it is read until the hold ends.
    held: dict.Dict(String, Int),
    generation: String,
    tool_progress: tool_progress.Projection,
    progress_timer_token: Int,
    progress_timer: Option(process.Timer),
    live_activity: session_activity.Projection,
    announced_status: Option(session_activity.Status),
    /// What the stream last carried about the kernel and the extension
    /// sidebars. A client that keeps them needs no status read, so these are
    /// published only when they differ.
    announced_kernel: Option(view.KernelFacts),
    announced_glances: Option(List(selection.Glance)),
    /// The actor's own messages: ask for the next sidebar read, and report a
    /// kernel the port owner saw change.
    glances_due: message,
    kernel_changed: message,
    /// The pending sidebar timer, armed only while a client watches.
    glance_timer: Option(process.Timer),
    /// The session's own live output mode, or None to follow the home's
    /// default (`live_output.effective`).
    live_output: Option(live_output.Mode),
    /// How fast the block streaming now arrives, which sets how long its
    /// deltas are held and whether they are published at all.
    output_pace: output_pace.Pace,
    /// Text and thinking deltas held for the end of the frame, newest first,
    /// the timer that publishes them, when output was last published, and
    /// the actor's own message that publishes them.
    pending_output: List(view.Event),
    output_timer: Option(process.Timer),
    output_published_at: Int,
    publish_output: message,
    /// Wraps what goes on after a write `write_then` queued.
    landed: fn(fn(State(message)) -> State(message)) -> message,
    /// Writes `write_then` queued whose `landed` step has not run yet, and
    /// captures waiting to read the store and the stream at one boundary.
    writing: Int,
    captures: List(fn(State(message)) -> Nil),
  )
}

/// Queues `write` on the store's writer and goes on; `landed` takes the
/// session up again with its result once the store has committed it, in the
/// order the writes were queued. Neither closure may capture the state: both
/// cross to the writer's process.
pub fn write_then(
  state: State(message),
  write: fn() -> a,
  landed: fn(State(message), a) -> State(message),
) -> State(message) {
  let #(self, wrap) = #(state.self, state.landed)
  store.query_then(runtime.ledger(state.host), fn(_) { write() }, fn(value) {
    process.send(self, wrap(landed(_, value)))
  })
  State(..state, writing: state.writing + 1)
}

/// A capture waits for both the actor's writes and its admitted inputs.
pub fn capture_when_ready(
  state: State(message),
  capture: fn(State(message)) -> Nil,
) -> State(message) {
  State(..state, captures: [capture, ..state.captures]) |> answer_captures
}

pub fn answer_captures(state: State(message)) -> State(message) {
  case state.writing, state.admitting, state.captures {
    0, 0, [_, ..] as waiting -> {
      let state = flush_output(State(..state, captures: []))
      list.each(list.reverse(waiting), fn(capture) { capture(state) })
      state
    }
    _, _, _ -> state
  }
}

/// Streaming clients are woken as each event is published. A text or thinking
/// delta after a quiet interval goes out at once; later ones wait for the
/// interval to end and go out merged. The interval is a frame, or a second
/// for a block too fast to read or one not published (`output_pace`). Every
/// other event publishes the waiting deltas first, so the stream keeps its
/// order.
pub fn emit(state: State(message), event: view.Event) -> State(message) {
  case event {
    // Internal worker signals never receive public stream sequence numbers.
    view.Checkpoint | view.ProviderStarted | view.Responding -> state
    view.Text(..) | view.Thinking(..) -> hold(state, event)
    view.Status(status) ->
      publish(
        State(..flush_output(state), announced_status: Some(status)),
        event,
      )
    _ -> publish(announce(state), event)
  }
}

fn hold(state: State(message), event: view.Event) -> State(message) {
  let now = albedo_clock.monotonic_ms()
  let pace =
    pace_of(
      state.output_pace,
      live_output.effective(state.home, state.live_output),
      event,
      now,
    )
  let state = case output_pace.changed(state.output_pace, pace) {
    True -> flush_output(state)
    False -> state
  }
  let state = State(..state, output_pace: pace)
  let interval = output_pace.interval(pace)
  case state.pending_output, now - state.output_published_at >= interval {
    [], True -> publish_output(State(..state, output_published_at: now), event)
    pending, _ -> {
      let timer = case state.output_timer {
        Some(timer) -> timer
        None ->
          albedo_clock.send_after(
            state.self,
            int.max(0, state.output_published_at + interval - now),
            state.publish_output,
          )
      }
      State(
        ..state,
        pending_output: [event, ..pending],
        output_timer: Some(timer),
      )
    }
  }
}

fn pace_of(
  pace: output_pace.Pace,
  mode: live_output.Mode,
  event: view.Event,
  now: Int,
) -> output_pace.Pace {
  case event {
    view.Text(run, id, text) | view.Thinking(run, id, text, _) ->
      output_pace.observe(pace, mode, run, id, now, string.code_unit_size(text))
    _ -> pace
  }
}

/// The frame timer fired: publish the held deltas, unless the timer that sent
/// this was cancelled too late and a newer one is armed for them.
pub fn publish_due(state: State(message)) -> State(message) {
  case state.output_timer {
    Some(timer) ->
      case albedo_clock.pending(timer) {
        True -> state
        False -> flush_output(State(..state, output_timer: None))
      }
    None -> flush_output(state)
  }
}

/// Publish the deltas held for the frame, consecutive ones of the same kind
/// and message merged. Call it before anything that reads or retires the
/// active output.
pub fn flush_output(state: State(message)) -> State(message) {
  case state.pending_output {
    [] -> state
    pending -> {
      let _cancelled = option.map(state.output_timer, process.cancel_timer)
      let state =
        State(
          ..state,
          pending_output: [],
          output_timer: None,
          output_published_at: albedo_clock.monotonic_ms(),
        )
      list.fold(merge(pending, []), state, publish_output)
    }
  }
}

/// Newest-first deltas, oldest first with neighbours of one message merged.
/// Each merged text is joined once, so a long backlog costs its length.
@internal
pub fn merge(
  newest: List(view.Event),
  merged: List(view.Event),
) -> List(view.Event) {
  case newest {
    [] -> merged
    [view.Text(run, id, text), ..rest] -> {
      let #(texts, rest) = older_text(rest, run, id, [text])
      merge(rest, [view.Text(run, id, string.concat(texts)), ..merged])
    }
    [view.Thinking(run, id, text, elapsed), ..rest] -> {
      let #(texts, elapsed, rest) =
        older_thinking(rest, run, id, [text], elapsed)
      merge(rest, [
        view.Thinking(run, id, string.concat(texts), elapsed),
        ..merged
      ])
    }
    [event, ..rest] -> merge(rest, [event, ..merged])
  }
}

/// The texts of the text deltas of message `id` right before `texts`, oldest
/// first, and the deltas before those.
fn older_text(
  newest: List(view.Event),
  run: String,
  id: String,
  texts: List(String),
) -> #(List(String), List(view.Event)) {
  case newest {
    [view.Text(r, i, text), ..rest] if r == run && i == id ->
      older_text(rest, run, id, [text, ..texts])
    _ -> #(texts, newest)
  }
}

/// `older_text` for thinking, with the latest thinking time among them.
fn older_thinking(
  newest: List(view.Event),
  run: String,
  id: String,
  texts: List(String),
  elapsed: Option(Int),
) -> #(List(String), Option(Int), List(view.Event)) {
  case newest {
    [view.Thinking(r, i, text, earlier), ..rest] if r == run && i == id ->
      older_thinking(
        rest,
        run,
        id,
        [text, ..texts],
        option.or(elapsed, earlier),
      )
    _ -> #(texts, elapsed, newest)
  }
}

fn publish_output(state: State(message), event: view.Event) -> State(message) {
  case event {
    view.Text(run_id, message_id, text) -> {
      let message_id = active_output.namespace(state.active_output, message_id)
      let output =
        active_output.observe(
          state.active_output,
          run_id,
          message_id,
          active_output_store.Text,
          text,
          None,
        )
      let state = announce_status(State(..state, active_output: output))
      use <- bool.guard(output_pace.silent(state.output_pace), state)
      list.fold(chunks(text), state, fn(state, text) {
        publish(state, view.Text(run_id, message_id, text))
      })
    }
    view.Thinking(run_id, message_id, text, elapsed) -> {
      let message_id = active_output.namespace(state.active_output, message_id)
      let output =
        active_output.observe(
          state.active_output,
          run_id,
          message_id,
          active_output_store.Thinking,
          text,
          elapsed,
        )
      let state = announce_status(State(..state, active_output: output))
      use <- bool.guard(output_pace.silent(state.output_pace), state)
      let pieces = chunks(text)
      let last = list.length(pieces) - 1
      pieces
      |> list.index_map(fn(text, index) { #(index, text) })
      |> list.fold(state, fn(state, piece) {
        let #(index, text) = piece
        publish(
          state,
          view.Thinking(run_id, message_id, text, case index == last {
            True -> elapsed
            False -> None
          }),
        )
      })
    }
    _ -> publish(state, event)
  }
}

/// Text in pieces of at most 32768 scalars; one piece when it has no more
/// bytes than that.
fn chunks(text: String) -> List(String) {
  case string.code_unit_size(text) <= 32_768 {
    True -> [text]
    False -> scalar_chunks(string.to_utf_codepoints(text), []) |> list.reverse
  }
}

fn scalar_chunks(
  scalars: List(UtfCodepoint),
  acc: List(String),
) -> List(String) {
  case scalars {
    [] -> acc
    _ ->
      scalar_chunks(list.drop(scalars, 32_768), [
        string.from_utf_codepoints(list.take(scalars, 32_768)),
        ..acc
      ])
  }
}

/// Flush the old message identities before starting a retry with fresh pacing.
pub fn retry_output(state: State(message)) -> State(message) {
  let state = flush_output(state)
  State(
    ..state,
    active_output: active_output.retry(state.active_output),
    output_pace: output_pace.new(),
  )
}

/// The receipt is in history even if reading its new position failed.
/// It no longer belongs in captures or keeps the session loaded.
pub fn shell_attached(
  state: State(message),
  id: String,
  receipt: Result(shell_commands.Command, String),
) -> State(message) {
  let pending =
    list.filter(state.shell_commands, fn(command) { command.id != id })
  let event = case receipt {
    Ok(command) -> view.ShellCommand(command)
    Error(error) -> view.error(error)
  }
  emit(State(..state, shell_commands: pending), event)
}

pub fn response_usage(
  state: State(message),
  metadata: usage.Metadata,
  spent: Option(types.Cost),
) -> State(message) {
  State(
    ..state,
    context: context_snapshot.with_usage(state.context, metadata),
    spent:,
  )
  |> publish_usage(metadata)
}

pub fn publish_usage(
  state: State(message),
  metadata: usage.Metadata,
) -> State(message) {
  let state = State(..state, latest_usage: Some(metadata))
  emit(state, usage_event(state))
}

/// The usage event with the suite's catalog-rate session estimate
/// (albedo-suite).
pub fn usage_event(state: State(message)) -> view.Event {
  view.CostedUsage(
    state.latest_usage,
    state.spent,
    session_cost.total(runtime.ledger(state.host), state.info.id),
  )
}

/// The turn holds its rows until the opening commit delivers them. A failed
/// write leaves them in the inbox.
pub fn take_opening(
  state: State(message),
  submissions: List(Submission),
) -> State(message) {
  State(
    ..state,
    active_submissions: submissions,
    blocked_until: 0,
    safety_halted: None,
  )
}

pub fn take_steering(
  state: State(message),
  submissions: List(Submission),
) -> State(message) {
  State(
    ..state,
    active_submissions: list.append(state.active_submissions, submissions),
  )
}

pub fn release_steering(
  state: State(message),
  letters: List(String),
) -> State(message) {
  State(
    ..state,
    active_submissions: turn.without_letters(state.active_submissions, letters),
  )
}

/// Cancellation may clear the progress shown to watchers first. Salvage
/// still needs the calls the model was writing before that clear.
pub fn cancel_turn(
  state: State(message),
  before_clear progress: tool_progress.Projection,
) -> State(message) {
  let activity = turn.cancel(state.activity, tool_progress.generating(progress))
  State(..state, activity:)
}

pub fn tool_started(
  state: State(message),
  run_id: String,
  tool_call_id: String,
  progress: tool_progress.Projection,
) -> State(message) {
  State(
    ..state,
    activity: turn.started(state.activity, run_id, tool_call_id),
    tool_progress: progress,
  )
}

/// An interrupt while preparing invalidates a probe already in flight. A
/// finishing run still reports its inputs when its end lands.
pub fn cancel_preparation(state: State(message)) -> State(message) {
  State(
    ..state,
    active_submissions: case state.finishing {
      True -> state.active_submissions
      False -> []
    },
    blocked_until: 0,
    workspace_probe: None,
  )
}

/// Once a restart is no longer pending, the inbox can open a new turn even
/// if posting the notice failed.
pub fn post_restart(
  state: State(message),
  notice: Submission,
) -> #(State(message), Result(Submission, String)) {
  let posted =
    inbox.post_first(
      runtime.ledger(state.host),
      state.info.id,
      "daemon",
      notice,
    )
  #(State(..state, activity: turn.Resting), posted)
}

pub fn resume_failed(state: State(message), reason: String) -> State(message) {
  emit(State(..state, activity: turn.Resting), view.error(reason))
}

/// A new worker starts watching for changes to the inbox from here on.
pub fn begin_work(state: State(message)) -> State(message) {
  bus.running(state.info.id, True)
  State(..state, inbox_changed_during_run: False)
}

/// Only a background worker runs without taking over the loaded transcript.
/// Only a turn can leave unanswered calls and needs a fresh request snapshot.
pub fn start_run(state: State(message), run: turn.Run) -> State(message) {
  case run.work {
    turn.Turn(..) ->
      State(
        ..state,
        history: None,
        activity: turn.Running(run),
        results_settled: False,
        context: unprepared(),
      )
    turn.Compaction(..) | turn.Summary(..) ->
      State(..state, history: None, activity: turn.Running(run))
    turn.Background(_) -> State(..state, activity: turn.Running(run))
  }
}

/// Wake the worker with the committed boundary; a failed opening never
/// released the worker and has no live output to retire.
pub fn open_worker(
  state: State(message),
  run: turn.Run,
  boundary: conversation.Snapshot,
) -> State(message) {
  let opened = turn.open(run, boundary.upper)
  State(..state, activity: turn.Running(opened))
}

pub fn opening_failed(state: State(message)) -> State(message) {
  bus.running(state.info.id, False)
  State(..state, activity: turn.Resting)
}

pub fn retire_run(state: State(message), work: turn.Work) -> State(message) {
  let output = case work {
    turn.Background(_) | turn.Summary(..) -> state.active_output
    turn.Turn(..) | turn.Compaction(..) ->
      active_output.retire(state.active_output)
  }
  State(..state, activity: turn.Resting, active_output: output)
}

/// The block streaming in ended while the response goes on, as when a call's
/// arguments start: what it streamed goes to the crash-recovery draft.
pub fn end_block(state: State(message)) -> State(message) {
  let state = flush_output(state)
  State(..state, active_output: active_output.flush_blocks(state.active_output))
}

/// A status transition is observed at the same owner boundary as the event
/// that caused it. Repeated deltas do not allocate repeated status events.
pub fn announce(state: State(message)) -> State(message) {
  announce_status(flush_output(state))
}

/// What waits in the session's inbox, or its order, changed: a client showing
/// the queue reads it again (`queue.url`).
pub fn queue_changed(state: State(message)) -> State(message) {
  publish(
    state,
    view.Invalidate(view.stale_extension(queue.url(state.info.id))),
  )
}

fn announce_status(state: State(message)) -> State(message) {
  let status = current_status(state)
  case state.announced_status {
    Some(previous) if previous == status -> state
    _ ->
      publish(
        State(..state, announced_status: Some(status)),
        view.Status(status),
      )
  }
}

/// The kernel's facts changed: a job started or ended, or the kernel itself
/// attached, booted, or went stale. A client keeps its job count from this, so
/// it is published once per change and never on a timer.
pub fn announce_kernel(
  state: State(message),
  facts: view.KernelFacts,
) -> State(message) {
  case state.announced_kernel {
    Some(previous) if previous == facts -> state
    _ ->
      publish(State(..state, announced_kernel: Some(facts)), view.Kernel(facts))
  }
}

/// The extension sidebars changed; published once per change.
pub fn announce_glances(
  state: State(message),
  glances: List(selection.Glance),
) -> State(message) {
  case state.announced_glances {
    Some(previous) if previous == glances -> state
    _ ->
      publish(
        State(..state, announced_glances: Some(glances)),
        view.Glances(glances),
      )
  }
}

/// Another session's work, a vent, or a scheduled prompt changes a sidebar
/// with no event here to hang off, so a watching session re-reads them at this
/// pace. Nobody watching means nobody asks.
const glance_ms = 10_000

pub fn update_watchers(
  state: State(message),
  watchers: List(Watcher),
) -> State(message) {
  watch_glances(State(..state, watchers:))
}

/// Keep asking for sidebar reads while a client watches the stream. A timer
/// already pending is left alone: a follow acknowledges every batch it
/// delivers, and rearming here would push the read past every batch.
pub fn watch_glances(state: State(message)) -> State(message) {
  case state.watchers, state.glance_timer {
    [], _ -> unwatch_glances(state)
    [_, ..], None ->
      State(
        ..state,
        glance_timer: Some(albedo_clock.send_after(
          state.self,
          glance_ms,
          state.glances_due,
        )),
      )
    [_, ..], Some(_) -> state
  }
}

/// The timer fired: the read that follows arms the next one.
pub fn glance_fired(state: State(message)) -> State(message) {
  State(..state, glance_timer: None)
}

/// The last client left: the session stops reading what nobody shows.
fn unwatch_glances(state: State(message)) -> State(message) {
  case state.glance_timer {
    None -> state
    Some(timer) -> {
      let _cancelled = process.cancel_timer(timer)
      State(..state, glance_timer: None)
    }
  }
}

/// A changed model or access level can accept history the old one refused.
pub fn reconfigure(
  state: State(message),
  info: conversation.Info,
  history: Option(List(transcript.Entry)),
  live_output: Option(live_output.Mode),
  model_changed: Bool,
  context_changed: Bool,
) -> State(message) {
  State(
    ..state,
    info:,
    history:,
    live_output:,
    safety_halted: case
      model_changed || info.cyber_access != state.info.cyber_access
    {
      True -> None
      False -> state.safety_halted
    },
    context: case model_changed || context_changed {
      True -> unprepared()
      False -> state.context
    },
  )
}

/// The next request reads the rewritten rows. A retry of the current request
/// can still read the removed media until the worker reaches that boundary.
pub fn media_removed(
  state: State(message),
  running: Bool,
  held_back: List(String),
) -> State(message) {
  State(
    ..state,
    history: None,
    history_rewritten: running,
    safety_halted: None,
    shaken: list.append(state.shaken, held_back),
  )
}

/// Whether automatic mail/job wakes are paused after a content/safety refusal
/// on the current provider, model, and cyber-access tier.
pub fn halted_for_safety(state: State(message)) -> Bool {
  case state.safety_halted {
    Some(halt) ->
      halt.provider == state.info.provider
      && halt.model == state.info.model
      && halt.cyber_access == state.info.cyber_access
    None -> False
  }
}

/// Ask the actor to start what waits in the inbox once it has handled the
/// messages already queued; until then the session reads as preparing.
pub fn queue_start(state: State(message), start: message) -> State(message) {
  process.send(state.self, start)
  State(..state, start_pending: True)
}

pub fn finish_probe(
  state: State(message),
  resume_failed failed: Bool,
) -> State(message) {
  case failed {
    True -> State(..state, workspace_probe: None, activity: turn.Resting)
    False -> State(..state, workspace_probe: None)
  }
}

/// A workspace or editor change can unblock a start before its timer fires.
pub fn retry_after_change(
  state: State(message),
  waiting: Bool,
  start: message,
) -> State(message) {
  let state = case waiting {
    False -> state
    True -> queue_start(state, start)
  }
  State(..state, blocked_until: 0)
}

pub fn workspace_applied(
  state: State(message),
  cwd: String,
  waiting: Bool,
  start: message,
) -> State(message) {
  let state = retry_after_change(state, waiting, start)
  State(..state, info: session_info.Info(..state.info, cwd:))
}

const retry_ms = 15_000

pub fn block_queue(
  state: State(message),
  error: String,
  start: message,
) -> State(message) {
  let _timer = albedo_clock.send_after(state.self, retry_ms, start)
  State(
    ..state,
    blocked_until: albedo_clock.monotonic_ms() + retry_ms,
    blocking: Some(error),
  )
  |> emit(view.error("waiting inputs are blocked: " <> error))
}

/// A `blocked_until` no clock reaches, so everything upstream does with a
/// blocked queue, including what clears it, holds for a queue without a timer.
const held_until = 9_007_199_254_740_991

/// Blocks the queue until the person acts again or the workspace changes,
/// where `block_queue` retries on a timer (albedo-suite).
pub fn hold_queue(state: State(message), error: String) -> State(message) {
  State(..state, blocked_until: held_until, blocking: Some(error))
  |> emit(view.error("waiting inputs are blocked: " <> error))
}

/// The person acted again, which ends a hold but not a timed retry
/// (albedo-suite).
pub fn release_hold(state: State(message)) -> State(message) {
  use <- bool.guard(state.blocked_until != held_until, state)
  State(..state, blocked_until: 0)
}

/// A zero deadline means no retry wait, even when monotonic time is negative.
pub fn retry_pending(deadline: Int, monotonic_now: Int) -> Bool {
  deadline != 0 && monotonic_now < deadline
}

pub fn current_status(state: State(message)) -> session_activity.Status {
  let blocking = case
    retry_pending(state.blocked_until, albedo_clock.monotonic_ms())
  {
    True -> state.blocking
    False -> None
  }
  session_activity.status(
    state.activity,
    state.booting != None
      || state.workspace_reset != None
      || state.holding_failure
      || state.event_hold != None
      || state.start_pending,
    blocking,
  )
}

fn publish(state: State(message), event: view.Event) -> State(message) {
  let seq = state.sequence + 1
  let encoded = view.encode(seq, event)
  let events = event_buffer.push(state.events, seq, encoded)
  let watchers =
    list.map(state.watchers, fn(watcher) {
      case watcher.notified {
        True -> watcher
        False -> {
          watcher.notify()
          Watcher(..watcher, notified: True)
        }
      }
    })
  let observed =
    view.observe(state.live_activity, event, albedo_clock.system_ms())
  let committed_mail = case event {
    view.Input(outcome, _) ->
      outcome.receipt.delivery == Some(operations.Committed)
    view.Message(entry, _) -> entry.letter != None
    _ -> False
  }
  let observed = case committed_mail {
    True -> {
      let request =
        store.snapshot(runtime.ledger(state.host), fn(db) {
          mail.parent_request_in(db, state.info.id)
        })
      case request {
        Ok(request) -> session_activity.request(observed, request)
        Error(_) -> observed
      }
    }
    False -> observed
  }
  bus.activity(state.info.id, fn() {
    stream.encode_activity_event(
      stream.ActivityEvent(stream.ActivityEventData(
        session_id: state.info.id,
        cursor: wire.Cursor(generation: state.generation, sequence: seq),
        status: view.status(current_status(state)),
        current_progress: list.map(
          tool_progress.snapshots(state.tool_progress),
          view.progress,
        ),
        activity: view.activity(observed),
      )),
    )
    |> json.to_string
  })
  State(
    ..state,
    sequence: seq,
    events: events,
    watchers: watchers,
    live_activity: observed,
  )
}

pub fn invalidate(
  state: State(message),
  data: stream.SessionInvalidateEventData,
) -> State(message) {
  emit(state, view.Invalidate(data))
}

pub fn record_context(
  state: State(message),
  id: String,
  snapshot: context_snapshot.Snapshot,
) -> State(message) {
  let was = turn.running(state.activity)
  let activity = turn.clear_compaction(state.activity, id)
  let state = State(..state, context: snapshot, activity:)
  case was == turn.running(activity) {
    True -> state
    False -> announce(state)
  }
}

pub fn unprepared() -> context_snapshot.Snapshot {
  context_snapshot.pending(
    "runtime session has not prepared a provider request",
  )
}

/// A resting session without a kernel may have rebuilt its request for a
/// reader. It drops that copy on release and when evicting its history.
pub fn forget_recomputed_context(state: State(message)) -> State(message) {
  case state.kernel {
    None -> State(..state, context: unprepared())
    Some(_) -> state
  }
}

pub fn evict_history(state: State(message)) -> State(message) {
  State(..state, history: None) |> forget_recomputed_context
}

/// The old composition is stale after a workspace reset or reload. Even a
/// failed reload can leave a different kernel, or none at all.
pub fn replace_composition(
  state: State(message),
  kernel: Option(runtime.Session),
) -> State(message) {
  State(..state, kernel:, released: None, prepared: None, context: unprepared())
}

/// A restart drops the kernel. An idle release keeps its composition.
/// Neither invalidates a composition prepared without a kernel.
pub fn kernel_stopped(
  state: State(message),
  released: Option(runtime.Session),
) -> State(message) {
  State(..state, kernel: None, released:, context: unprepared())
}

pub fn composition_ready(
  state: State(message),
  prepared: runtime.Prepared,
) -> State(message) {
  State(..state, prepared: Some(prepared), booting: None)
}

/// The prompt change released the durable pin. Drop the old identity's
/// in-memory history and provider cache before reloading its composition.
pub fn prompts_changed(state: State(message)) -> State(message) {
  State(..state, history: None, context: unprepared())
  |> invalidate_prompt_cache(provider_request.Unpinned)
}

pub fn invalidate_prompt_cache(
  state: State(message),
  pin: provider_request.Pin,
) -> State(message) {
  State(..state, pin:, prepared_head: None, latest_usage: None)
}

fn park_once(parked: List(message), work: message) -> List(message) {
  use <- bool.guard(list.contains(parked, work), parked)
  list.append(parked, [work])
}

/// Work waits for a transition already in progress before it requests a boot.
pub fn park_during_transition(
  state: State(message),
  work: message,
) -> Option(State(message)) {
  case state.checkpointing, state.releasing, state.workspace_reset {
    Some(parked), _, _ ->
      Some(State(..state, checkpointing: Some(park_once(parked, work))))
    _, Some(parked), _ ->
      Some(State(..state, releasing: Some(park_once(parked, work))))
    _, _, Some(parked) ->
      Some(State(..state, workspace_reset: Some(park_once(parked, work))))
    None, None, None -> None
  }
}

pub fn retain_kernel_requests(
  state: State(message),
  keep: fn(message) -> Bool,
) -> State(message) {
  let retain = fn(parked) { list.filter(parked, keep) }
  State(
    ..state,
    booting: option.map(state.booting, fn(boot) { #(boot.0, retain(boot.1)) }),
    releasing: option.map(state.releasing, retain),
    checkpointing: option.map(state.checkpointing, retain),
  )
}

/// A kernel upgrade starts with no waiters. A new boot starts with the work
/// that requested it. Later arrivals share the attempt.
pub fn await_boot(
  state: State(message),
  work: Option(message),
) -> State(message) {
  let #(attempt, parked) = option.unwrap(state.booting, #(1, []))
  let parked = case work {
    Some(work) -> park_once(parked, work)
    None -> parked
  }
  State(..state, booting: Some(#(attempt, parked))) |> announce
}

pub fn take_boot_work(
  state: State(message),
) -> #(State(message), List(message)) {
  let #(_, parked) = option.unwrap(state.booting, #(0, []))
  #(State(..state, booting: None), parked)
}

pub fn publish_title(state: State(message), title: String) -> State(message) {
  let state = State(..state, info: session_info.Info(..state.info, title:))
  let resource = view.stale_session(state.info.id)
  bus.invalidate(
    [router.path(router.ListSessions), resource.url],
    [state.info.id],
    False,
  )
  invalidate(state, resource)
}

/// Invalidate a title result still on its way from a worker.
pub fn advance_title_revision(state: State(message)) -> State(message) {
  State(..state, title_revision: state.title_revision + 1)
}

/// Invalidate every timer armed before this acquisition or model wait.
pub fn advance_rest_token(state: State(message)) -> State(message) {
  State(..state, rest_token: state.rest_token + 1)
}

/// What a turn composes from: the held kernel's, else the released one's,
/// else one prepared without a kernel, each only for the current workspace.
pub fn composition(state: State(message)) -> Option(runtime.Prepared) {
  let current = fn(prepared: runtime.Prepared) {
    case prepared.cwd == state.info.cwd {
      True -> Some(prepared)
      False -> None
    }
  }
  case state.kernel, state.released {
    Some(kernel), _ | None, Some(kernel) -> current(runtime.prepared(kernel))
    None, None -> option.then(state.prepared, current)
  }
}
