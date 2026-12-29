//// One coordinator per session. Workers own model/tool loops; clients never own workers.

import albedo/agent/context/provider_request
import albedo/kernel as python
import albedo/kernel/commands/tool_progress as tool_progress_state
import albedo/observation/active_output
import albedo/observation/event_buffer
import albedo/observation/events as view
import albedo/observation/output_pace
import albedo/observation/session_activity
import albedo/platform/refusal
import albedo/records/commands/shell_commands
import albedo/records/history/conversation
import albedo/records/history/prompt_pins
import albedo/records/history/queued_switch
import albedo/records/side_question
import albedo/records/storage/inbox
import albedo/records/storage/mail
import albedo/records/storage/sessions/session_configuration
import albedo/records/transfer/moves
import albedo/records/turn
import albedo/runtime
import albedo/session.{type Message, type Session, type State}
import albedo/session/actor/capture
import albedo/session/history/session_namespace
import albedo/session/history/session_provider
import albedo/session/session_state
import albedo/session/turns/session_admission
import albedo/session/turns/session_context_read
import albedo/session/turns/session_kernel_boot
import albedo/session/turns/session_kernel_ops
import albedo/session/turns/session_naming
import albedo/session/turns/session_progress
import albedo/session/turns/session_queue
import albedo/session/turns/session_shared
import albedo/session/turns/session_shell
import albedo/session/turns/session_side
import albedo/session/turns/session_side_question
import albedo/session/turns/session_turn
import albedo/session/turns/session_worker
import albedo/session/turns/session_workspace_ops
import albedo/session/work/session_run
import albedo/session/work/session_salvage
import albedo/workspace/ssh
import albedo_clock
import albedo_env/log
import albedo_file
import albedo_process
import albedo_process/flag
import albedo_sdk/command
import albedo_sdk/family as families
import albedo_sdk/history as stored_history
import albedo_sdk/hosts
import albedo_sdk/location
import albedo_sdk/session_info
import albedo_sdk/storage
import gleam/bool
import gleam/dict
import gleam/dynamic.{type Dynamic}
import gleam/erlang/atom
import gleam/erlang/process.{type Subject}
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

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
      session.CollectQuiet -> Nil
      _ -> activity(state.self, session.CollectQuiet)
    }
    handle(state, message)
  })
  |> actor.start
  |> result.map(fn(p) {
    process.unlink(p.pid)
    p.data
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
  let max_hold = albedo_clock.delay_ms(session.hold_ms)
  list.fold(active_holds, dict.new(), fn(acc, entry) {
    let #(id, until) = entry
    let remaining = int.clamp(until - now_sys, 1, max_hold)
    let deadline = now_mono + remaining
    let _timer =
      process.send_after(self, remaining, session.HoldLapsed(id, deadline))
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
    True -> process.send(self, session.StartQueued)
  }
  Ok(start_pending)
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
  // Read before the write: a profile is settings, which the writer must not
  // wait on.
  let foreign =
    conversation.resumable(info.stage)
    && session_provider.runs_agent(host, home, info)
  use interrupted <- result.try(session.register(host, info.id, self, foreign))
  let info = case interrupted {
    True -> session_info.Info(..info, stage: session_info.Interrupted)
    False -> info
  }
  // Watched before the read, so a move finishing in between still lands.
  moves.watch(info.id, fn(record) {
    process.send(self, session.MovedAway(moves.refusal(record).detail))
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
      queued_switch.pending_switch(runtime.ledger(host), info.id),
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
  use pinned <- result.try(prompt_pins.prompt_pin(runtime.ledger(host), info.id))
  use prepared_head <- result.try(prompt_pins.prepared_head(
    runtime.ledger(host),
    info.id,
  ))
  use shells <- result.try(shell_commands.pending(runtime.ledger(host), info.id))
  use chosen_output <- result.try(session_configuration.live_output(
    runtime.ledger(host),
    info.id,
  ))
  process.send(self, session.FlushAttached)
  case conversation.resumable(info.stage) {
    True -> process.send(self, session.Resume)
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
    Some(_), False -> process.send(self, session.ApplyPendingSwitch)
    _, _ -> Nil
  }
  case captured.history_high_water > 0 {
    True -> process.send(self, session.ResumeTitle)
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
      rest_token: 0,
      home: home,
      self: self,
      history: None,
      held_prefix: None,
      results_settled: False,
      latest_usage: latest_usage,
      spent: spent,
      activity: activity,
      pending_switch: saved_switch,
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
      pin: case pinned {
        Some(#(prompt, head)) -> provider_request.Pinned(prompt, Some(head))
        None -> provider_request.Unpinned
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
      composing_context: False,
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
        session_activity.new(albedo_clock.system_ms()),
        captured.current_request,
      ),
      announced_status: None,
      announced_kernel: None,
      announced_glances: None,
      glances_due: session.GlancesDue,
      kernel_changed: session.KernelJobs,
      glance_timer: None,
      live_output: chosen_output,
      output_pace: output_pace.new(),
      pending_output: [],
      output_timer: None,
      output_published_at: albedo_clock.monotonic_ms(),
      publish_output: session.PublishOutput,
      landed: session.Landed,
      writing: 0,
      captures: [],
      moved: moved,
    )
  session.register_observers(info.id, self, host, home)
  Ok(
    actor.initialised(state)
    |> actor.returning(self)
    |> actor.selecting(
      process.new_selector()
      |> process.select(self)
      |> process.select_monitors(session.Down),
    ),
  )
}

fn signals() -> session_shared.Signals(Message) {
  session_shared.Signals(
    start_queued: session.StartQueued,
    resume: session.Resume,
    collect: session.Collect,
    call_in_background: session.CallInBackground,
    refresh_requested: session.RefreshRequested,
    read_awaited: session.ReadAwaited,
    run_messages: run_messages(),
  )
}

fn boot_messages() -> session_kernel_boot.BootMessages(Message) {
  session_kernel_boot.BootMessages(
    kernel_opened: session.KernelOpened,
    prepared_opened: session.PreparedOpened,
  )
}

fn release_messages() -> session_kernel_ops.ReleaseMessages(Message) {
  session_kernel_ops.ReleaseMessages(
    released: session.Released,
    checkpoint_kernel: session.CheckpointKernel,
    idle_kernel: session.IdleKernel,
    release_resting: session.ReleaseResting,
    rest_kernel: session.RestKernel,
  )
}

fn workspace_messages() -> session_workspace_ops.WorkspaceMessages(Message) {
  session_workspace_ops.WorkspaceMessages(
    signals: signals(),
    boot: boot_messages(),
    workspace_reset: session.WorkspaceReset,
    workspace_ready: fn(token, kind, outcome) {
      session.WorkspaceReady(token, probe_from_kind(kind), outcome)
    },
    check_ready: fn(host, id, cwd, held) {
      check_workspace_ready_values(host, id, cwd, held)
      |> result.map_error(submission_error)
    },
  )
}

/// A deferred close takes precedence over starting another turn. A withdrawn
/// opening retries here immediately, before the actor handles more messages.
fn start_queued(state: State) -> State {
  case session_kernel_ops.resume_agent_close(state) {
    Some(closing) -> closing
    None ->
      session_queue.start_if_ready(state, fn(state) {
        session_turn.start_waiting(state, turn_hooks())
      })
  }
}

fn turn_hooks() -> session_turn.TurnHooks(Message) {
  session_turn.TurnHooks(
    signals: signals(),
    boot: boot_messages(),
    workspace: workspace_messages(),
    release: release_messages(),
    on_start_queued: start_queued,
    on_hold_events: fn(state, until, delay) {
      // The inbox deadline already includes the clock scale.
      session_queue.hold_events(state, until, fn(self) {
        process.send_after(self, delay, session.EventHoldLapsed(until))
      })
    },
    on_report_compaction: fn(state, run, outcome, persisted) {
      session_worker.report_finished_compaction(
        state,
        run,
        outcome,
        persisted,
        session.PersistCompaction,
      )
    },
    on_background_finished: session.BackgroundFinished,
  )
}

fn opened_hooks() -> session_kernel_boot.OpenedHooks(Message) {
  let hooks = turn_hooks()
  session_kernel_boot.OpenedHooks(
    signals: signals(),
    boot: boot_messages(),
    fail_parked: fail_parked_work,
    on_start_queued: start_queued,
    on_resume: session_turn.resume(_, hooks),
  )
}

fn stop_hooks() -> session_queue.StopHooks(Message) {
  session_queue.StopHooks(
    signals: signals(),
    on_abort: session.Abort,
    keep_parked_acquire: keep_parked_acquire,
  )
}

fn cancel_outcomes() -> session_queue.CancelOutcomes(session.InputCancellation) {
  session_queue.CancelOutcomes(
    cancelled: session.Cancelled,
    interrupt_requested: session.InterruptRequested,
    shared_running: session.SharedRunning,
    not_pending: session.NotPending,
  )
}

fn shell_messages() -> session_shell.Messages(Message) {
  session_shell.Messages(
    changed: session.ShellChanged,
    ended: session.ShellEnded,
  )
}

/// The messages a run's worker sends this actor.
fn run_messages() -> session_run.Messages(Message) {
  session_run.Messages(
    session.Publish,
    session.ToolProgressDelta,
    session.ToolProgressRunning,
    session.ToolProgressReset,
    session.ToolProgressFinish,
    session.Commit,
    session.Salvage,
    session.RecordContext,
    session.DrainSteering,
    session.ReportPin,
    session.ReportPrefix,
    session.ReportSent,
    session.ReportShellDelivery,
    session.ReportCompacting,
    session.Finished,
    session.Collect,
    session.AcquireKernel,
    session.RequestBoundary,
  )
}

fn probe_from_kind(
  kind: session_workspace_ops.ProbeKind,
) -> session.WorkspaceProbe {
  case kind {
    session_workspace_ops.ForQueue -> session.QueueStart
    session_workspace_ops.ForResume -> session.ResumeStart
  }
}

fn kind_from_probe(
  probe: session.WorkspaceProbe,
) -> session_workspace_ops.ProbeKind {
  case probe {
    session.QueueStart -> session_workspace_ops.ForQueue
    session.ResumeStart -> session_workspace_ops.ForResume
  }
}

fn handle(state: State, message: Message) -> actor.Next(State, Message) {
  // Anything a client sends counts as attention; a detached session goes quiet.
  // Listing sessions reads their summaries and is not attention.
  let state = case message {
    session.ReadCapture(..)
    | session.ReadStatus(..)
    | session.ChangeConfiguration(..)
    | session.GenerateTitle(..)
    | session.InterruptCaptured(..)
    | session.ReadCommands(..)
    | session.Interrupt(..)
    | session.CancelInput(..)
    | session.HoldInput(..)
    | session.ReleaseInput(..)
    | session.EditInput(..)
    | session.Read(..)
    | session.ReadContext(..)
    | session.ChangeModel(..)
    | session.Compact(..)
    | session.ReloadData(..)
    | session.ChangeWorkspace(..)
    | session.ApplyWorkspace(..) ->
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
    session.StartShell(id, command, reply) ->
      session_shell.start_shell(state, id, command, reply, shell_messages())
    session.StopShell(id, reply) ->
      session_shell.handle_stop_shell(state, id, reply)
    session.ShellEnded(id, status, code, error, reply) ->
      session_shell.handle_shell_ended(state, id, status, code, error, reply)
    session.ShellChanged(command, reply) ->
      session_shell.handle_shell_changed(state, command, reply)
    session.FlushAttached ->
      actor.continue(session_shared.flush_attached(state))
    session.ReadCapture(reply) ->
      session_shared.answer(state, reply, capture.defer(state))
    session.CaptureIn(db, reply) -> capture.handle_capture_in(state, db, reply)
    session.ReadSummary(reply) ->
      session_shared.answer(state, reply, capture.summary(state))
    session.ReadStatus(reply) ->
      session_shared.answer(state, reply, capture.status(state))
    session.KernelJobs ->
      actor.continue(
        session_kernel_ops.request_resting_release(state, release_messages())
        |> session_namespace.announce_kernel,
      )
    session.WorkspaceReset(pending, outcome) ->
      actor.continue(session_workspace_ops.workspace_reset(
        state,
        pending,
        outcome,
        workspace_messages(),
        fail_workspace_reset_parked,
      ))
    session.GlancesDue ->
      actor.continue(session_progress.glances_due(
        state,
        session.GlancesObserved,
      ))
    session.GlancesObserved(result) ->
      session_progress.handle_glances_observed(state, result)
    session.ReadAwaited(reply) ->
      session_shared.answer(
        state,
        reply,
        session_kernel_ops.awaited_observer(state),
      )
    session.ReadKernel(reply) ->
      session_shared.answer(
        state,
        reply,
        option.map(state.kernel, fn(session) { session.kernel }),
      )
    session.InboxChanged ->
      actor.continue(session_queue.inbox_changed(state, signals(), start_queued))
    session.MovedAway(detail) ->
      actor.continue(
        session_state.State(..session_naming.cancel(state), moved: Some(detail))
        |> session_queue.clear_event_hold,
      )
    session.ShakeMedia(selectors, reply) ->
      session_admission.handle_shake_media(state, selectors, reply, signals())
    session.SwitchModel(caller, provider, model, tier, reply) ->
      session_admission.handle_switch_model(
        state,
        caller,
        provider,
        model,
        tier,
        reply,
        signals(),
      )
    session.RequestBoundary(id, reply) ->
      session_worker.handle_request_boundary(
        state,
        id,
        reply,
        session.RestKernel,
      )
    session.ChangeConfiguration(expected, patch, attachment, reply) ->
      session_admission.handle_change_configuration(
        state,
        expected,
        patch,
        attachment,
        reply,
        signals(),
        capture.defer,
      )
    session.Resume ->
      actor.continue(session_workspace_ops.begin_workspace_probe(
        state,
        session_workspace_ops.ForResume,
        session_turn.probe_hooks(turn_hooks()),
      ))
    session.Rewarm ->
      session_turn.handle_rewarm(
        state,
        session.Rewarm,
        signals(),
        boot_messages(),
      )
    session.ChatNameChanged ->
      actor.continue(session_state.invalidate(state, view.stale_ui_settings()))
    session.RenameProfiles(renames) ->
      session_admission.handle_rename_profiles(state, renames)
    session.KernelOpened(token, result) ->
      session_kernel_boot.handle_kernel_opened(
        state,
        token,
        result,
        opened_hooks(),
      )
    session.PreparedOpened(token, result) ->
      session_kernel_boot.handle_prepared_opened(
        state,
        token,
        result,
        opened_hooks(),
      )
    session.ContextComposed(result) ->
      actor.continue(session_context_read.composed(state, result))
    session.AcquireKernel(id, reply) ->
      session_kernel_boot.acquire_kernel(
        state,
        id,
        reply,
        session.AcquireKernel(id, reply),
        boot_messages(),
      )
    session.EnsureKernel(reply) ->
      session_kernel_boot.ensure_kernel(
        state,
        reply,
        session.EnsureKernel(reply),
        boot_messages(),
      )
    session.RestKernel(id, token) ->
      session_kernel_ops.handle_rest_kernel(
        state,
        id,
        token,
        release_messages(),
      )
    session.IdleKernel(token) ->
      session_kernel_ops.handle_idle_kernel(state, token, release_messages())
    session.WorkspaceReady(token, purpose, result) ->
      actor.continue(session_workspace_ops.workspace_ready(
        state,
        token,
        kind_from_probe(purpose),
        result,
        session_turn.probe_hooks(turn_hooks()),
      ))
    session.StartQueued ->
      actor.continue(start_queued(
        session_state.State(..state, start_pending: False),
      ))
    session.UserTurnQueued ->
      actor.continue(start_queued(session_state.release_hold(state)))
    session.EventHoldLapsed(until) ->
      session_queue.handle_event_hold_lapsed(state, until, start_queued)
    session.AdmitOperation(
      operation,
      submission,
      observed_answer,
      committed,
      reply,
    ) ->
      session_admission.admit_operation(
        state,
        operation,
        submission,
        observed_answer,
        committed,
        reply,
        session.admission_hooks(),
      )
    session.AdmitACP(operation, submission, digest, committed, reply) ->
      session_admission.handle_admit_acp(
        state,
        operation,
        submission,
        digest,
        committed,
        reply,
        session.admission_hooks(),
      )
    session.AdmissionCommitted(submission, result, committed) ->
      session_admission.admission_committed(
        state,
        submission,
        result,
        committed,
        signals(),
        session.TitleFinished,
      )
    session.PublishACPOverlay(digest, generation, candidate, reply) ->
      session_admission.handle_publish_acp_overlay(
        state,
        digest,
        generation,
        candidate,
        reply,
        signals(),
      )
    session.Abort(id) ->
      session_queue.handle_abort(state, id, fn(state, run, failure) {
        session_turn.finish_run(state, run, failure, turn_hooks())
      })
    session.DropQueued(ids, reply) ->
      session_shared.transition(
        reply,
        session_queue.drop_queued_in(state, ids, signals()),
      )
    session.ArrangeQueue(ids, reply) ->
      session_shared.transition(
        reply,
        session_queue.arrange_queue_in(state, ids),
      )
    session.HoldInput(id, reply) ->
      session_shared.transition(
        reply,
        session_queue.hold_input_in(
          state,
          id,
          session.hold_ms,
          session.HoldLapsed,
        ),
      )
    session.HoldLapsed(id, deadline) ->
      session_queue.handle_hold_lapsed(
        state,
        id,
        deadline,
        signals(),
        start_queued,
      )
    session.ReleaseInput(id, reply) ->
      session_shared.answer(
        session_queue.release_input_in(state, id, signals(), start_queued),
        reply,
        Nil,
      )
    session.QuietTurn(turn, waits, reply) ->
      session_queue.handle_quiet_turn(state, turn, waits, reply)
    session.EditInput(submission, reply) ->
      session_shared.transition(
        reply,
        session_queue.edit_input_in(state, submission, signals(), start_queued),
      )
    session.ReadCommands(reply) -> handle_read_commands(state, reply)
    session.ReadSelection(reply) ->
      session_shared.answer(
        state,
        reply,
        session_shared.model_selection(state.info),
      )
    session.CancelInput(id, digest, reply) ->
      session_queue.handle_cancel_input(
        state,
        id,
        digest,
        reply,
        cancel_outcomes(),
        signals(),
        session.Abort,
      )
    session.InterruptCaptured(observed, reply) ->
      session_queue.handle_interrupt_captured(
        state,
        observed,
        reply,
        session.Interruption,
        session.Abort,
      )
    session.Interrupt(reply) ->
      session_queue.handle_interrupt(state, reply, stop_hooks())
    session.ChangeWorkspace(request, reply) ->
      session_workspace_ops.handle_change_workspace(
        state,
        request,
        reply,
        signals(),
      )
    session.ApplyWorkspace(reply) ->
      session_workspace_ops.handle_apply_workspace(
        state,
        reply,
        session.ApplyWorkspace(reply),
        workspace_messages(),
      )
    session.ChangeModel(model, provider_name, effort, reply) ->
      session_admission.handle_change_model(
        state,
        model,
        provider_name,
        effort,
        reply,
        signals(),
      )
    session.UpgradeKernel(reply) ->
      session_kernel_ops.begin_upgrade(
        state,
        reply,
        session.UpgradeKernel(reply),
        session.UpgradeCompletion,
        signals(),
        boot_messages(),
      )
    session.UpgradeCompletion(outcome, reply) ->
      session_kernel_ops.upgraded_kernel(state, outcome, reply, signals())
    session.RestartKernel(by, reply) ->
      session_kernel_ops.begin_restart(
        state,
        by,
        reply,
        session.RestartKernel(by, reply),
        session.KernelRestart,
        session.KernelRestarted,
        stop_hooks(),
        boot_messages(),
      )
    session.KernelRestarted(stopped, report, reply) ->
      session_shared.answer(state, reply, result.replace(stopped, report))
    session.ReadFast(reply) -> session_admission.handle_read_fast(state, reply)
    session.ReadTier(reply) -> session_admission.handle_read_tier(state, reply)
    session.ReadEffort(reply) ->
      session_shared.answer(state, reply, session_provider.read_effort(state))
    session.ChangeEffort(level, caller, reply) ->
      session_admission.handle_change_effort(
        state,
        level,
        caller,
        reply,
        signals(),
      )
    session.ChangeTier(tier, caller, reply) ->
      session_admission.handle_change_tier(
        state,
        tier,
        caller,
        reply,
        signals(),
      )
    session.ReadCompactAt(reply) ->
      session_shared.answer(
        state,
        reply,
        session_provider.read_compact_at(state),
      )
    session.ChangeCompactAt(tokens, reply) ->
      session_admission.handle_change_compact_at(
        state,
        tokens,
        reply,
        signals(),
      )
    session.ExtensionChanged(url, reply) ->
      session_shared.answer(
        session_state.invalidate(state, view.stale_extension(url)),
        reply,
        Nil,
      )
    session.ReadName(reply) ->
      session_shared.answer(state, reply, session_naming.read(state))
    session.AskSideQuestion(id, question, reply) ->
      session_side.ask_side(
        state,
        id,
        question,
        reply,
        session.AskSideQuestion(id, question, reply),
        session.SideQuestionFinished(id, _),
        boot_messages(),
      )
    session.SideQuestionFinished(id, outcome) ->
      session_side.finish_side(state, id, outcome)
    session.CancelSideQuestion(id, reply) ->
      session_side.handle_cancel_side_question(state, id, reply)
    session.DismissSideQuestion(id, dismissed, reply) ->
      session_side.handle_dismiss_side_question(state, id, dismissed, reply)
    session.ClaimSideContinuation(id, target, reply) ->
      session_side.handle_claim_side_continuation(state, id, target, reply)
    session.SettleSideContinuation(id, target, created) ->
      session_side.handle_settle_side_continuation(state, id, target, created)
    session.GenerateTitle(reply) ->
      session_shared.transition(
        reply,
        session_naming.regenerate(state, session.TitleFinished),
      )
    session.TitleFinished(revision, outcome) ->
      actor.continue(session_naming.finish(
        state,
        revision,
        outcome,
        session_shared.synced_spend,
      ))
    session.ChangeName(name, reply) ->
      session_shared.transition(reply, session_naming.select(state, name))
    session.SuggestName(name, reply) ->
      session_shared.transition(reply, session_naming.suggest(state, name))
    session.ReloadData(reply) ->
      session_admission.handle_reload_data(
        state,
        reply,
        session.ReloadData(reply),
        boot_messages(),
      )
    session.RefreshRequested(reason) ->
      session_admission.handle_refresh_requested(
        state,
        reason,
        session.RefreshRequested(reason),
        boot_messages(),
      )
    session.PersistCompaction(id, response) ->
      actor.continue(session_worker.persist_compaction(
        state,
        id,
        response,
        session.PersistCompaction,
      ))
    session.AdmitCompaction(id, strategy, reply) ->
      session_worker.handle_admit_compaction(
        state,
        id,
        strategy,
        reply,
        signals(),
        fn(state, strategy, action_id, compact_reply) {
          handle(state, session.Compact(strategy, action_id, compact_reply))
        },
      )
    session.Compact(strategy, action_id, reply) ->
      session_worker.handle_compact(
        state,
        strategy,
        action_id,
        reply,
        session.Compact(strategy, action_id, reply),
        signals(),
        boot_messages(),
        session.PersistCompaction,
      )
    session.StopJob(id, reply) -> handle_stop_job(state, id, reply)
    session.Watch(owner, key, notify) ->
      session_progress.handle_watch(state, owner, key, notify)
    session.Unwatch(owner, key) ->
      session_progress.handle_unwatch(state, owner, key)
    session.Consumed(owner, key, cursor, wake_consumed) ->
      session_progress.handle_consumed(
        state,
        owner,
        key,
        cursor.generation,
        cursor.sequence,
        wake_consumed,
      )
    session.Read(after, reply) -> capture.handle_read(state, after, reply)
    session.CatalogLoaded -> session_admission.handle_catalog_loaded(state)
    session.AgentProgress(text) ->
      actor.continue(session_state.emit(state, view.Note("agent", text)))
    session.Publish(id, event, reply) ->
      session_worker.handle_publish(state, id, event, reply, signals())
    session.ToolProgressDelta(
      id,
      step,
      attempt,
      output_index,
      name,
      fragment,
      reply,
    ) ->
      session_progress.tool_progress_delta(
        state,
        id,
        step,
        attempt,
        output_index,
        name,
        fragment,
        reply,
        session.ProgressFlush,
        signals(),
      )
    session.ToolProgressRunning(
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
        session.ProgressFlush,
        signals(),
      )
    session.ToolProgressReset(id, attempt, reply) ->
      session_progress.tool_progress_reset(state, id, attempt, reply)
    session.ToolProgressFinish(id, progress_id, reply) ->
      session_progress.tool_progress_finish(
        state,
        id,
        progress_id,
        reply,
        session.ProgressFlush,
      )
    session.ProgressFlush(token) ->
      session_progress.tool_progress_flush(state, token, signals())
    session.PublishOutput -> actor.continue(session_state.publish_due(state))
    session.CheckpointKernel(token) ->
      session_kernel_ops.handle_checkpoint_kernel(
        state,
        token,
        session.Checkpointed,
      )
    session.Checkpointed -> session_kernel_ops.handle_checkpointed(state)
    session.ApplyPendingSwitch ->
      session_admission.handle_apply_pending_switch(state)
    session.ResumeTitle ->
      actor.continue(session_naming.resume_initial(state, session.TitleFinished))
    session.Commit(
      id,
      [],
      stage,
      _,
      _,
      conversation.Follow(None, None, None, _, []),
      answer,
      ack,
    ) -> session_worker.commit_empty_step(state, id, stage, answer, ack)
    session.Commit(id, inputs, stage, thought_ms, tool, follow, answer, ack) ->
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
    session.Salvage(id, note, answer, ack) ->
      session_worker.handle_salvage(state, id, note, answer, ack)
    session.Landed(continue) -> handle_landed(state, continue)
    // The running turn takes what steers it from the inbox at each step; what
    // waits for the turn to end stays there and starts the next one.
    session.DrainSteering(id, riders, answer, ack) ->
      session_worker.handle_drain_steering(state, id, riders, answer, ack)
    session.ReportPin(id, head, reply) ->
      session_worker.handle_report_pin(state, id, head, reply)
    session.ReportPrefix(id, prefix, reply) ->
      session_worker.handle_report_prefix(state, id, prefix, reply)
    session.ReportShellDelivery(id, texts, reply) ->
      session_shell.handle_report_shell_delivery(state, id, texts, reply)
    session.ReportSent(id, call, reply) ->
      session_worker.handle_report_sent(state, id, call, reply, signals())
    session.ReportCompacting(id, update, reply) ->
      session_worker.handle_report_compacting(state, id, update, reply)
    session.CallInBackground(request, prefix, reply) ->
      actor.continue(session_turn.start_background(
        state,
        request,
        prefix,
        reply,
        turn_hooks(),
      ))
    session.BackgroundFinished(id, started, outcome) ->
      session_turn.handle_background_finished(
        state,
        id,
        started,
        outcome,
        turn_hooks(),
      )
    session.RecordContext(id, snapshot, compacted, reply) ->
      session_progress.handle_record_context(
        state,
        id,
        snapshot,
        compacted,
        reply,
      )
    session.ReadContext(reply) ->
      session_shared.transition(
        reply,
        session_context_read.read(state, session.ContextComposed),
      )
    session.Finished(id, outcome) ->
      session_worker.handle_finished(state, id, outcome, turn_hooks())
    session.Down(process.ProcessDown(_, pid, reason)) ->
      session_worker.session_process_down(state, pid, reason, turn_hooks())
    session.Down(_) -> actor.continue(state)
    session.Idle(reply) ->
      session_kernel_ops.handle_idle(state, reply, session.Report)
    // Expiry decides on reports taken earlier in its sweep; deciding again
    // here, where boots start, keeps the file for one begun since.
    session.ExpireState(reply) ->
      session_kernel_ops.handle_expire_state(state, reply)
    session.Release(reply, automatic, budget) ->
      session_kernel_ops.begin_release(
        state,
        Some(reply),
        automatic,
        budget,
        release_messages(),
      )
    session.ReleaseResting ->
      session_kernel_ops.begin_release(
        state,
        None,
        True,
        False,
        release_messages(),
      )
    session.Released(kernel, saved, reply, automatic, budget) ->
      session_kernel_ops.handle_released(
        state,
        kernel,
        saved,
        reply,
        automatic,
        budget,
        session.Collect,
      )
    session.EvictHistory(reply) ->
      session_kernel_ops.handle_evict_history(state, reply, session.Collect)
    session.Collect -> {
      collect()
      actor.continue(state)
    }
    session.CollectQuiet -> {
      quiet(state.self, session.CollectQuiet)
      actor.continue(state)
    }
    session.ClaimDeletion(request, token, deadline, reply) ->
      session_kernel_ops.handle_claim_deletion(
        state,
        request,
        token,
        deadline,
        reply,
        signals(),
      )
    session.CloseAgent(reply) ->
      session_kernel_ops.handle_close_agent(
        state,
        reply,
        session.CloseAgent(reply),
        session.Deleted,
        stop_hooks(),
        boot_messages(),
      )
    session.CloseForDeletion(reply) ->
      session_kernel_ops.handle_close_for_deletion(
        state,
        reply,
        session.Deleted,
      )
    session.Deleted(outcome, reply) ->
      session_kernel_ops.handle_deleted(
        state,
        outcome,
        reply,
        session.cleanup_registrations,
      )
    session.Close(reply) ->
      session_kernel_ops.handle_close(
        state,
        reply,
        session.cleanup_registrations,
      )
    session.Unload(_) | session.StartSummary(..) | session.RewindHistory(..) ->
      session_kernel_ops.check_children(
        state,
        message,
        signals(),
        session.ChildrenObserved,
        finish_idle_work,
      )
    session.ChildrenObserved(work, children_busy) ->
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
  actor.continue(session_state.answer_captures(state))
}

fn finish_idle_work(
  state: State,
  work: Message,
  children_busy: Bool,
) -> actor.Next(State, Message) {
  // The actor may have admitted new work while the family was observed.
  case work {
    session.Unload(reply) ->
      session_kernel_ops.finish_unload(
        state,
        children_busy,
        reply,
        signals(),
        session.cleanup_registrations,
      )
    session.StartSummary(checkpoint, instructions, out, ack) ->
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
    session.RewindHistory(archive_id, checkpoint, summary, expected_last, reply) ->
      session_kernel_ops.finish_rewind_history(
        state,
        children_busy,
        archive_id,
        checkpoint,
        summary,
        expected_last,
        reply,
        signals(),
        session.cleanup_registrations,
      )
    _ -> actor.continue(state)
  }
}

fn keep_parked_acquire(work: Message) -> Bool {
  case work {
    session.AcquireKernel(_, reply) -> {
      process.send(reply, Error(session_kernel_boot.acquire_refused))
      False
    }
    session.EnsureKernel(reply) -> {
      process.send(reply, Error(session_kernel_boot.ensure_closing))
      False
    }
    _ -> True
  }
}

fn fail_parked_work(state: State, work: Message, why: String) -> State {
  case work {
    session.StartQueued ->
      session_turn.held_queued(
        state,
        why
          <> "; queued inputs are retained. Fix the startup problem and send another message, or use /cd to change workspace",
      )
    session.Resume -> session_state.resume_failed(state, why)
    session.Compact(_, action_id, reply) -> {
      session_worker.finish_compaction(
        state,
        action_id,
        reply,
        Error(refusal.Unavailable(why)),
        session.PersistCompaction,
      )
      state
    }
    session.AcquireKernel(_, reply) | session.EnsureKernel(reply) -> {
      process.send(reply, Error(why))
      state
    }
    session.UpgradeKernel(reply) -> {
      process.send(reply, Error(refusal.Unavailable(why)))
      state
    }
    // Nothing booted, so the restart has only saved variables to drop.
    session.RestartKernel(_, _) | session.CloseAgent(_) -> {
      process.send(state.self, work)
      state
    }
    session.StartSummary(_, _, _, ack) -> {
      process.send(ack, Error(refusal.Unavailable(why)))
      state
    }
    session.AskSideQuestion(_, _, reply) -> {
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
    session.ApplyWorkspace(reply) -> {
      process.send(reply, Error(error))
      state
    }
    session.StartQueued | session.Compact(..) ->
      fail_parked_work(state, message, error)
    _ -> {
      process.send(state.self, message)
      state
    }
  }
}

/// Whether a message must bypass normal turn and workspace-move settlement.
fn read_only(message: Message) -> Bool {
  case message {
    session.SideQuestionFinished(..)
    | session.CancelSideQuestion(..)
    | session.DismissSideQuestion(..)
    | session.ClaimSideContinuation(..)
    | session.SettleSideContinuation(..)
    | session.CollectQuiet
    | session.ShellEnded(_, _, _, _, _)
    | session.ShellChanged(_, _)
    | session.StopShell(_, _)
    | session.StartShell(_, _, _)
    | session.FlushAttached
    | session.ReadCapture(_)
    | session.CaptureIn(_, _)
    | session.Released(..)
    | session.Deleted(_, _)
    | session.ChildrenObserved(_, _)
    | session.WorkspaceReset(_, _)
    | session.ReadSummary(_)
    | session.ReadStatus(_)
    | session.ReadAwaited(_)
    | session.ReadKernel(_)
    | session.ReadCommands(_)
    | session.ReadSelection(_)
    | session.ReadEffort(_)
    | session.ReadFast(_)
    | session.ReadTier(_)
    | session.ReadCompactAt(_)
    | session.ExtensionChanged(..)
    | session.ReadName(_)
    | session.Read(_, _)
    | session.ReadContext(_)
    | session.QuietTurn(..)
    | session.Idle(_) -> True
    _ -> False
  }
}

fn submission_error(error: session.SubmissionError) -> String {
  case error {
    session.WorkspaceMissing(path) -> "workspace not found: " <> path
    session.Rejected(message) -> message
  }
}

fn check_workspace_ready_values(
  host: runtime.Runtime,
  session_id: String,
  cwd: String,
  kernel_held: Bool,
) -> Result(Nil, session.SubmissionError) {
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
            Error(failure) ->
              Error(session.Rejected(hosts.describe(target, failure)))
          }
        }
      }
    _ ->
      case albedo_file.is_absolute(cwd) && albedo_file.is_directory(cwd) {
        True -> Ok(Nil)
        False -> Error(session.WorkspaceMissing(cwd))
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
