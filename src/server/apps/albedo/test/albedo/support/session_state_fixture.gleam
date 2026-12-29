//// A session actor's state for tests that drive `session_state` directly,
//// without an actor: an idle session with nothing loaded, whose own subject
//// receives its timers.

import albedo/agent/context/provider_request
import albedo/kernel/commands/tool_progress
import albedo/observation/active_output
import albedo/observation/event_buffer
import albedo/observation/output_pace
import albedo/observation/session_activity
import albedo/records/turn
import albedo/runtime
import albedo/session/session_state
import albedo_sdk/session_info
import gleam/dict
import gleam/erlang/process
import gleam/option.{None, Some}

pub fn state(
  home: String,
  host: runtime.Runtime,
  info: session_info.Info,
) -> session_state.State(Nil) {
  session_state.State(
    title_job: None,
    title_revision: 0,
    shell_commands: [],
    side_question: None,
    shell_worker: None,
    active_output: active_output.new(home, info.id, "fixture"),
    info: info,
    acp: False,
    host: host,
    kernel: None,
    released: None,
    prepared: None,
    rest_token: 0,
    home: home,
    self: process.new_subject(),
    history: Some([]),
    held_prefix: None,
    results_settled: False,
    latest_usage: None,
    spent: None,
    activity: turn.Resting,
    pending_switch: None,
    history_rewritten: False,
    shaken: [],
    admitting: 0,
    finishing: False,
    pending_agent_close: None,
    agent: None,
    active_submissions: [],
    sequence: 0,
    events: event_buffer.new(),
    watchers: [],
    notice: None,
    context: session_state.unprepared(),
    pin: provider_request.Unpinned,
    prepared_head: None,
    last_touch: 0,
    booting: None,
    boot_ticket: None,
    boot_token: 0,
    workspace_reset: None,
    workspace_probe: None,
    start_pending: False,
    releasing: None,
    checkpointing: None,
    closing: False,
    blocked_until: 0,
    blocking: None,
    safety_halted: None,
    holding_failure: False,
    composing_context: False,
    event_hold: None,
    inbox_changed_during_run: False,
    held: dict.new(),
    generation: "fixture",
    tool_progress: tool_progress.new(),
    progress_timer_token: 0,
    progress_timer: None,
    live_activity: session_activity.new(0),
    announced_status: None,
    announced_kernel: None,
    announced_glances: None,
    glances_due: Nil,
    kernel_changed: Nil,
    glance_timer: None,
    pending_output: [],
    output_timer: None,
    output_published_at: 0,
    publish_output: Nil,
    landed: fn(_) { Nil },
    writing: 0,
    captures: [],
    moved: None,
    live_output: None,
    output_pace: output_pace.new(),
  )
}
