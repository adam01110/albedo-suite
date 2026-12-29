//// Turn pipeline preparation, start/open/finish lifecycle, requester answers,
//// turn salvage, background calls, tail summary completion, and rewarming.

import albedo/agent/model_loop/loop
import albedo/kernel as python
import albedo/observation/context_snapshot
import albedo/observation/events as view
import albedo/platform/bus/bus
import albedo/records/history/conversation
import albedo/records/storage/inbox
import albedo/records/storage/mail
import albedo/records/storage/operations
import albedo/records/storage/requests
import albedo/records/storage/submission.{type Submission, Submission}
import albedo/records/turn
import albedo/records/usage/cache_fade
import albedo/records/usage/usage
import albedo/runtime
import albedo/runtime/state as runtime_state
import albedo/session/history/session_history
import albedo/session/history/session_namespace
import albedo/session/history/session_provider
import albedo/session/routing/session_extensions
import albedo/session/routing/session_shake
import albedo/session/routing/session_switch
import albedo/session/session_state.{type State}
import albedo/session/turns/session_kernel_boot.{type BootMessages}
import albedo/session/turns/session_kernel_ops.{type ReleaseMessages}
import albedo/session/turns/session_progress
import albedo/session/turns/session_queue
import albedo/session/turns/session_shared.{type Signals}
import albedo/session/turns/session_shell
import albedo/session/turns/session_workspace_ops.{
  type ProbeHooks, type WorkspaceMessages, ForQueue, ProbeHooks,
}
import albedo/session/work/child_failure
import albedo/session/work/session_run
import albedo/session/work/session_salvage
import albedo/session/work/session_submission
import albedo/telemetry/metric
import albedo/telemetry/metrics
import albedo_clock
import albedo_model as types
import albedo_model/size
import albedo_sdk/compaction
import albedo_sdk/extension
import albedo_sdk/family as families
import albedo_sdk/input
import albedo_sdk/letter as mail_value
import albedo_sdk/session_info
import albedo_sdk/storage
import albedo_sdk/store
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result
import sqlight

/// What a turn resumed after a daemon restart tells the model, and the
/// transcript's marker for the restart.
const restart_text =
  "albedo restarted while this turn was running. Tool calls that were in flight are marked interrupted with an unknown outcome; check their effects before retrying anything, then continue the task."

fn restart_note() -> Submission {
  Submission(
    restart_text,
    restart_text,
    "daemon",
    submission.Note("daemon restart"),
    [],
    Some(mail.new_id()),
    None,
    None,
    [],
    None,
  )
}

@internal
pub type TurnHooks(message) {
  TurnHooks(
    signals: Signals(message),
    boot: BootMessages(message),
    workspace: WorkspaceMessages(message),
    release: ReleaseMessages(message),
    on_start_queued: fn(State(message)) -> State(message),
    on_hold_events: fn(State(message), Int, Int) -> State(message),
    on_report_compaction: fn(
      State(message),
      turn.Run,
      Result(Nil, String),
      Result(Int, String),
    ) -> State(message),
    on_background_finished: fn(String, Int, Result(compaction.Answer, String)) ->
      message,
  )
}

/// A turn ready to start: what its worker runs on, and the write that
/// commits its inputs before the worker may begin.
type Opening {
  Opening(
    kernel: runtime.Prepared,
    client: extension.Upstream,
    driver: session_run.Driver,
    run_id: String,
    submissions: List(Submission),
    accepted: List(types.Input),
    commit: fn() -> Result(#(Int, conversation.Snapshot), String),
  )
}

@internal
pub fn probe_hooks(hooks: TurnHooks(message)) -> ProbeHooks(message) {
  ProbeHooks(
    workspace: hooks.workspace,
    on_failed_queued: fn(state, error) {
      failed_queued(state, error, hooks.signals)
    },
    on_held_queued: held_queued,
    on_start_in_workspace: start_in_workspace(_, hooks),
    on_resume: resume(_, hooks),
  )
}

/// The resumed turn reads the restart notice first, ahead of everything that
/// waited in the inbox.
@internal
pub fn resume(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  let #(state, posted) = session_state.post_restart(state, restart_note())
  case posted {
    Error(error) -> failed_queued(state, error, hooks.signals)
    Ok(_) -> open_queued(state, hooks)
  }
}

@internal
pub fn start_waiting(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  case state.booting {
    Some(_) -> start_waiting_in_workspace(state, hooks)
    None ->
      case session_workspace_ops.apply_workspace_state(state, hooks.workspace) {
        Error(#(state, error)) -> failed_queued(state, error, hooks.signals)
        Ok(state) -> start_waiting_in_workspace(state, hooks)
      }
  }
}

fn start_waiting_in_workspace(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  // `kernel_or_park` asks for a kernel as a side effect, so it only runs when
  // its answer is kept: a Gleam `case` evaluates both subjects before
  // matching, so parking behind a False `starts_turn` started a swap whose
  // arriving kernel was then dropped with no notice, killing the old kernel
  // and the wakes it still owed.
  case session_shared.queue_starts(state) {
    False -> session_queue.clear_event_hold(state) |> session_state.announce
    True ->
      // Remote readiness can wait for SSH. Probe outside the actor so status,
      // capture, and summary requests continue to be answered while it waits.
      session_workspace_ops.begin_workspace_probe(
        state,
        ForQueue,
        probe_hooks(hooks),
      )
  }
}

fn start_in_workspace(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  let refreshed = case session_shared.uses_kernel(state) {
    True -> Ok(state)
    False -> session_extensions.refresh_settings(state)
  }
  case refreshed {
    Error(#(state, error)) -> failed_queued(state, error, hooks.signals)
    Ok(state) -> open_in_workspace(state, hooks)
  }
}

fn open_in_workspace(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  case
    session_kernel_boot.turn_or_park(
      state,
      hooks.signals.start_queued,
      hooks.boot,
    )
  {
    Error(state) -> state
    Ok(state) -> open_queued(state, hooks)
  }
}

fn open_queued(
  state: State(message),
  hooks: TurnHooks(message),
) -> State(message) {
  case session_shared.queued(state) {
    Error(error) ->
      failed_queued(session_queue.clear_event_hold(state), error, hooks.signals)
    Ok(waiting) -> {
      let opening = turn.opening(waiting)
      let now = albedo_clock.system_ms()
      let delay =
        turn.opening_delay(
          opening,
          now,
          albedo_clock.delay_ms(input.event_hold_max_ms),
        )
      case delay {
        0 -> open_batch(session_queue.clear_event_hold(state), opening, hooks)
        _ -> hooks.on_hold_events(state, now + delay, delay)
      }
    }
  }
}

fn open_batch(
  state: State(message),
  opening: List(submission.Queued),
  hooks: TurnHooks(message),
) -> State(message) {
  let ids = list.map(opening, fn(row) { row.id })
  case inbox.take(runtime.ledger(state.host), state.info.id, ids) {
    Error(error) -> failed_queued(state, error, hooks.signals)
    Ok([]) -> state
    Ok(batch) ->
      case prepare_turn_pipeline(state, batch, hooks.workspace) {
        Error(#(state, err)) -> failed_queued(state, err, hooks.signals)
        Ok(#(state, opening)) -> start_turn(state, opening, hooks)
      }
  }
}

fn prepare_turn_pipeline(
  state: State(message),
  submissions: List(Submission),
  workspace: WorkspaceMessages(message),
) -> Result(#(State(message), Opening), #(State(message), String)) {
  use state <- result.try(case turn.running(state.activity) {
    Some(_) -> Ok(state)
    None -> session_workspace_ops.apply_workspace_state(state, workspace)
  })
  use #(state, kernel, client) <- result.try(
    session_shared.prepare_submission(state)
    |> result.map_error(fn(err) { #(state, err) }),
  )
  // A profile that names an agent it cannot launch refuses the turn here,
  // with its inputs still waiting.
  use driver <- result.try(
    session_provider.configured_agent(state.host, state.home, state.info)
    |> result.map(fn(agent) {
      option.map(agent, session_run.Agent)
      |> option.unwrap(session_run.ModelLoop)
    })
    |> result.map_error(fn(err) { #(state, err) }),
  )
  // `turn_ready` holds the turn for a kernel when calls need recovering.
  let recovered = case state.kernel {
    Some(_) if state.results_settled -> []
    Some(held) ->
      session_history.recover_pending(
        state,
        session_history.unanswered(state),
        held,
        client.images,
      )
    None -> []
  }
  let accepted =
    list.append(
      list.map(recovered, fn(entry) { entry.0 }),
      session_submission.inputs(submissions),
    )
  let run_id = mail.new_id()
  let #(ledger, session, provider, cwd) = #(
    runtime.ledger(state.host),
    state.info.id,
    Some(state.info.provider),
    state.info.cwd,
  )
  let letters = turn.letters(submissions)
  let commits = session_submission.commits(submissions, list.length(recovered))
  let shells = session_submission.shells(submissions, list.length(recovered))
  let outcomes =
    list.filter_map(recovered, fn(entry) {
      case entry.0 {
        types.ToolOutput(id, _, _) -> Ok(#(id, entry.1))
        _ -> Error(Nil)
      }
    })
  let commit = fn() {
    conversation.commit_operations(
      ledger,
      session,
      accepted,
      session_info.Model,
      provider,
      letters,
      commits,
      shells,
      session_submission.kinds(submissions, list.length(recovered)),
      run_id,
      cwd,
      outcomes,
    )
    |> result.map(fn(committed) { committed.0 })
  }
  let state = session_state.take_opening(state, submissions)
  Ok(#(
    state,
    Opening(
      kernel,
      client,
      driver,
      run_id,
      submissions,
      accepted,
      session_shared.with_boundary(state, commit),
    ),
  ))
}

/// Starts the turn's worker and queues the commit of its inputs; the worker
/// waits for that commit, so the session goes on answering meanwhile.
fn start_turn(
  state: State(message),
  opening: Opening,
  hooks: TurnHooks(message),
) -> State(message) {
  let Opening(kernel, client, driver, run_id, submissions, accepted, commit) =
    opening
  let state =
    session_shared.start_worker(
      state,
      kernel,
      client,
      session_run.ThroughOpening,
      turn.Turn(None),
      driver,
      run_id,
      hooks.signals,
    )
  // Both writes include the writer queue and delivery back to this actor.
  let opening = metrics.timer()
  session_state.write_then(state, commit, fn(state, committed) {
    metrics.elapsed(metric.TurnOpening, opening)
    case committed {
      Error(_) -> metrics.count(metric.TurnOpenFailed)
      Ok(_) -> Nil
    }
    opened(state, run_id, submissions, accepted, committed, hooks)
  })
}

/// The turn's inputs are committed: its worker may begin. A failed commit
/// ends the worker before it did anything and puts the inputs back. When it
/// failed because a row was withdrawn after the turn took it, the turn starts
/// again with the rows that still wait.
fn opened(
  state: State(message),
  run_id: String,
  submissions: List(Submission),
  accepted: List(types.Input),
  committed: Result(#(Int, conversation.Snapshot), String),
  hooks: TurnHooks(message),
) -> State(message) {
  case committed, turn.owner(state.activity, run_id) {
    Ok(#(timestamp, boundary)), run -> {
      let state = case run {
        Some(run) -> {
          let run = turn.Run(..run, opened_at_us: metrics.timer())
          metrics.count(metric.TurnOpened)
          // Extensions hear the turn begin before its worker may act.
          session_shared.observe(
            state,
            extension.TurnStarted(turn.isolated_event(submissions)),
            hooks.signals,
          )
          session_state.open_worker(state, run, boundary)
        }
        None -> state
      }
      state
      |> session_namespace.notice_read(submissions)
      |> session_history.remember_committed(accepted, timestamp, boundary)
      |> session_submission.emit(submissions, timestamp)
      |> session_shell.publish_turn_shells(submissions)
      |> session_state.queue_changed
      |> session_state.announce
    }
    Error(error), Some(run) -> {
      process.demonitor_process(run.monitor)
      session_shared.kill(run.pid)
      let state = session_state.opening_failed(state)
      case withdrawn_since_taken(state, submissions) {
        True ->
          session_state.State(..state, active_submissions: [])
          |> hooks.on_start_queued
          |> session_state.announce
        False ->
          failed_queued(state, error, hooks.signals) |> session_state.announce
      }
    }
    Error(_), None -> state
  }
}

/// Whether a stored inbox row these submissions deliver has stopped waiting,
/// as a job notice does when the kernel withdraws it.
fn withdrawn_since_taken(
  state: State(message),
  submissions: List(Submission),
) -> Bool {
  let ledger = runtime.ledger(state.host)
  let taken = turn.letters(submissions)
  {
    use waiting <- result.try(mail.still_waiting(ledger, state.info.id, taken))
    let gone = list.filter(taken, fn(id) { !list.contains(waiting, id) })
    use stored <- result.map(
      store.query(ledger, fn(db) { list.try_map(gone, mail.exists(db, _)) }),
    )
    gone != [] && list.all(stored, fn(exists) { exists })
  }
  |> result.unwrap(False)
}

/// What waits in the inbox could not start a turn: its people's inputs say
/// why, the agents that wrote to it hear once, and the session tries again in
/// 15 s.
fn failed_queued(
  state: State(message),
  error: String,
  signals: Signals(message),
) -> State(message) {
  blocked_queued(state, error, session_state.block_queue(
    _,
    error,
    signals.start_queued,
  ))
}

/// The same, but the inputs wait for the person to act again or the workspace
/// to change instead of a timer (albedo-suite).
@internal
pub fn held_queued(state: State(message), error: String) -> State(message) {
  blocked_queued(state, error, session_state.hold_queue(_, error))
}

fn blocked_queued(
  state: State(message),
  error: String,
  block: fn(State(message)) -> State(message),
) -> State(message) {
  let told = state.blocked_until != 0 && state.blocking == Some(error)
  let state = session_state.State(..state, active_submissions: [])
  let waiting =
    session_shared.queued(state)
    |> result.map(list.map(_, fn(row: submission.Queued) { row.id }))
    |> result.unwrap([])
  let _blocked = operations.block(runtime.ledger(state.host), waiting, error)
  let state =
    block(state)
    |> session_submission.refresh_ids(waiting)
  use <- bool.guard(when: told, return: state)
  report_unstarted(state, waiting, error)
}

/// A child or peer that cannot start a turn would leave whoever wrote to it
/// waiting in silence, where a turn that failed on its provider says why: each
/// agent with a waiting task, request or message hears the reason.
fn report_unstarted(
  state: State(message),
  waiting: List(String),
  error: String,
) -> State(message) {
  let db = runtime.ledger(state.host)
  let session = state.info.id
  let name = families.name_of(storage.host(db), session)
  let reason = child_failure.not_started(error)
  let body = child_failure.format(reason, None)
  mail.queued_rows(db, session, waiting)
  |> result.unwrap([])
  |> list.filter_map(fn(row) {
    case row.letter.kind, row.letter.sender {
      mail_value.Task, Some(sender)
      | mail_value.RequestLetter, Some(sender)
      | mail_value.Message, Some(sender)
      -> Ok(sender)
      _, _ -> Error(Nil)
    }
  })
  |> list.unique
  |> list.map(mail.post(
    db,
    mail.new_id(),
    _,
    Some(session),
    name,
    mail_value.Stopped(name, reason),
    body,
  ))
  |> answered(state, _)
}

/// A session that ends still owing replies sends each requester the last words
/// of the turn that ended, marked unreviewed. Letters already queued here mean
/// it is not done yet.
fn session_awaits_wake(state: State(message)) -> Bool {
  case state.kernel {
    Some(kernel) ->
      runtime.kernel_observation(kernel)
      |> result.map(python.awaits_wake)
      |> result.unwrap(False)
    None ->
      case runtime.observe_loaded(state.host, state.info.id, waiting: 5000) {
        Ok(runtime_state.LoadedObservation(kernel: Some(observed), ..)) ->
          python.awaits_wake(observed)
        _ -> False
      }
  }
}

fn answer_parent(
  state: State(message),
  run_id: String,
  outcome: Result(Option(String), loop.Failure),
) -> #(State(message), Option(fn() -> List(Result(mail_value.Letter, String)))) {
  let db = runtime.ledger(state.host)
  let owed = answer_requesters(state, db, outcome)
  case owed {
    [] -> #(state, None)
    requesters -> {
      let #(state, words) = last_words(state, run_id)
      let #(session, name) = #(
        state.info.id,
        families.name_of(storage.host(db), state.info.id),
      )
      let #(kind, body) = case outcome, words {
        Ok(_), Some(text) -> #(mail_value.Answer(unreviewed: True), text)
        Ok(_), None -> #(
          mail_value.Answer(unreviewed: True),
          "(finished without writing anything)",
        )
        Error(failure), _ -> {
          let reason = child_failure.reason(failure)
          #(
            mail_value.Stopped(name, reason),
            child_failure.format(reason, words),
          )
        }
      }
      #(
        state,
        Some(fn() {
          list.map(requesters, fn(requester) {
            mail.post(
              db,
              mail.new_id(),
              requester,
              Some(session),
              name,
              kind,
              body,
            )
          })
        }),
      )
    }
  }
}

fn answer_requesters(
  state: State(message),
  db: store.Store,
  outcome: Result(Option(String), loop.Failure),
) -> List(String) {
  let awaits = case outcome {
    Ok(_) -> session_awaits_wake(state)
    Error(_) -> False
  }
  let owed = case awaits || session_shared.queue_starts(state) {
    True -> []
    False -> mail.owed_requesters(db, state.info.id) |> result.unwrap([])
  }
  case outcome, owed {
    Error(_), _ | _, [] -> owed
    Ok(_), _ -> {
      let parent =
        families.get(storage.host(db), state.info.id)
        |> result.unwrap(None)
        |> option.map(fn(member) { member.parent })
      list.filter(owed, fn(requester) {
        Some(requester) == parent
        || !{
          mail.crossed(db, state.info.id, requester) |> result.unwrap(False)
        }
      })
    }
  }
}

/// Says why an answer to a requester was not posted; one that was reaches its
/// requester once it commits.
fn answered(
  state: State(message),
  posted: List(Result(mail_value.Letter, String)),
) -> State(message) {
  list.fold(posted, state, fn(state, posted) {
    case posted {
      Ok(_) -> state
      Error(error) ->
        session_state.emit(
          state,
          view.error("could not answer requester: " <> error),
        )
    }
  })
}

/// The newest assistant text `run_id` wrote.
fn last_words(
  state: State(message),
  run_id: String,
) -> #(State(message), Option(String)) {
  #(
    state,
    conversation.last_assistant_text(
      runtime.ledger(state.host),
      state.info.id,
      run_id,
    )
      |> result.unwrap(None),
  )
}

fn turn_state(
  run: turn.Run,
  outcome: Result(Nil, String),
) -> operations.TurnState {
  case run.cancelled, outcome {
    True, _ -> operations.Interrupted
    _, Error(_) -> operations.Failed
    _, Ok(_) -> operations.Completed
  }
}

@internal
pub fn finish_run(
  state: State(message),
  run: turn.Run,
  failure: Result(Option(String), loop.Failure),
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  let outcome =
    failure |> result.map_error(loop.failure_message) |> result.replace(Nil)
  case run.work {
    // A background call holds the session like a compaction run does, but
    // commits nothing and never reaches the transcript.
    turn.Background(reply) ->
      background_finish(
        state,
        run,
        reply,
        result.replace(
          outcome,
          compaction.Answer(None, Error(compaction.empty_summary)),
        ),
        hooks,
      )
    turn.Summary(_, _, reply) ->
      summary_finish(state, run, reply, outcome, hooks)
    _ -> finish_turn(state, run, failure, hooks)
  }
}

fn finish_turn(
  state: State(message),
  run: turn.Run,
  failure: Result(Option(String), loop.Failure),
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(state.finishing, actor.continue(state))
  let outcome =
    failure |> result.map_error(loop.failure_message) |> result.replace(Nil)
  process.demonitor_process(run.monitor)
  let state = session_shake.release(state)
  let state = salvage_failed_turn(state, run, outcome)
  let ledger = runtime.ledger(state.host)
  let turn_outcome = case run.cancelled, outcome {
    False, Error(error) -> Some(#("turn_failed", error))
    _, _ -> None
  }
  let completion =
    conversation.RunCompletion(
      state.info.id,
      run.id,
      turn.final_stage(run, outcome),
      turn_state(run, outcome),
      turn_outcome,
    )
  let record_answer = external_answer_recorder(state, run, failure)
  let state = case run.work, run.cancelled, state.closing, failure {
    turn.Turn(..),
      False,
      False,
      Error(loop.ProviderFailed(types.Refused(types.ContentRefused(..), ..), _))
    ->
      session_state.State(
        ..state,
        safety_halted: Some(session_state.SafetyHalt(
          state.info.provider,
          state.info.model,
          state.info.cyber_access,
        )),
      )
      |> session_state.emit(view.note(
        "daemon",
        "auto-wake on mail paused after safety refusal on "
          <> state.info.provider
          <> "/"
          <> state.info.model
          <> "; switch models, compact, or send a message to continue",
      ))
    _, _, _, _ -> state
  }
  // The run holds the session until its end is durable, so nothing starts
  // behind a turn the store still calls running.
  let settling = case run.work {
    turn.Turn(..) -> metrics.timer()
    _ -> None
  }
  session_state.State(..state, finishing: True)
  |> session_state.write_then(
    fn() { conversation.finish_turn(ledger, completion, record_answer) },
    fn(state, persisted) {
      observe_settlement(state, run, outcome, persisted, settling)
      // Its requesters' answers are posted before the session reads idle, so
      // whoever waits on it sees them once it does.
      let #(state, answers) = case run.work, run.cancelled, persisted {
        turn.Turn(..), False, Ok(_) -> answer_parent(state, run.id, failure)
        _, _, _ -> #(state, None)
      }
      case answers {
        None -> finished_turn(state, run, outcome, persisted, hooks)
        Some(post) ->
          session_state.write_then(state, post, fn(state, posted) {
            answered(state, posted)
            |> finished_turn(run, outcome, persisted, hooks)
          })
      }
    },
  )
  |> actor.continue
}

// A stop can wake the worker before the opening write has landed. By the
// time this write lands, the actor knows whether the turn actually opened.
fn observe_settlement(
  state: State(message),
  run: turn.Run,
  outcome: Result(Nil, String),
  persisted: Result(Int, String),
  settling: Option(Int),
) -> Nil {
  case turn.owner(state.activity, run.id) {
    Some(turn.Run(opened: True, work: turn.Turn(..), ..)) -> {
      metrics.elapsed(metric.TurnSettlement, settling)
      metrics.count(case run.cancelled, outcome {
        True, _ -> metric.TurnCancelled
        False, Ok(_) -> metric.TurnSucceeded
        False, Error(_) -> metric.TurnFailed
      })
      case persisted {
        Ok(_) -> Nil
        Error(_) -> metrics.count(metric.TurnFinishFailed)
      }
    }
    _ -> Nil
  }
}

fn external_answer_recorder(
  state: State(message),
  run: turn.Run,
  failure: Result(Option(String), loop.Failure),
) -> fn(sqlight.Connection) -> Result(Nil, String) {
  case
    run.work,
    run.cancelled,
    state.closing,
    failure,
    turn.isolated_event(state.active_submissions),
    session_state.composition(state)
  {
    turn.Turn(..), False, False, Ok(Some(text)), Some(letter_id), Some(prepared)
    -> {
      let answer = extension.ExternalAnswer(state.info.id, letter_id, text)
      let recorders = runtime.external_answer_recorders(prepared)
      fn(conn) { list.try_each(recorders, fn(record) { record(conn, answer) }) }
    }
    _, _, _, _, _, _ -> fn(_) { Ok(Nil) }
  }
}

fn salvage_failed_turn(
  state: State(message),
  run: turn.Run,
  outcome: Result(Nil, String),
) -> State(message) {
  // A session closing for deletion keeps nothing of the turn.
  case run.work, run.cancelled, outcome {
    _, _, _ if state.closing -> state
    turn.Turn(..), True, Error(_) ->
      salvage(state, run, session_salvage.Stopped)
    turn.Turn(..), False, Error(error) ->
      salvage(state, run, session_salvage.Failed(error))
    _, _, _ -> state
  }
}

fn finished_turn(
  state: State(message),
  run: turn.Run,
  outcome: Result(Nil, String),
  persisted: Result(Int, String),
  hooks: TurnHooks(message),
) -> State(message) {
  // The calls of the run are rows now, so the store knows their cost: read the
  // total once more, so a call that no committed response followed still reaches
  // a client.
  let state = session_shared.synced_spend(state)
  let state = session_state.State(..state, finishing: False)
  let state =
    session_progress.clear_tool_progress(session_state.flush_output(state))
  turn.owner(state.activity, run.id)
  |> option.then(fn(active) { active.opened_at_us })
  |> metrics.elapsed(metric.TurnLifetime, _)
  let state =
    session_state.retire_run(state, run.work)
    |> session_workspace_ops.follow_up(hooks.workspace)
  let #(state, _) = session_switch.apply_pending(state)
  bus.running(state.info.id, False)
  let state =
    session_state.State(
      ..state,
      results_settled: case run.work, run.cancelled, outcome, persisted {
        turn.Turn(..), False, Ok(_), Ok(_) -> True
        _, _, _, _ -> state.results_settled
      },
    )
  let state = case run.work, run.cancelled, outcome, persisted {
    _, _, _, Error(error) ->
      session_state.emit(
        state,
        view.Failure(Some(run.id), view.TurnPersistenceFailed, error),
      )
    _, True, _, Ok(_) -> state
    _, _, Error(error), _ ->
      session_state.emit(
        state,
        view.Failure(Some(run.id), view.TurnFailed, error),
      )
    // Compaction makes no provider request, so the footer's last real
    // usage is stale, and the estimate of the strategy replaces it. The total
    // cost of the session is not a measurement of a call, so it stays.
    turn.Compaction(..), _, Ok(_), Ok(_) -> {
      case context_snapshot.request_size(state.context) {
        Some(total) -> {
          let metadata =
            usage.Metadata(
              state.info.model,
              albedo_clock.system_ms(),
              Some(usage.Tokens(
                size.total_tokens(total),
                0,
                None,
                None,
                None,
                None,
                None,
              )),
              None,
              None,
              None,
              Some(total),
            )
          session_state.publish_usage(state, metadata)
        }
        None -> state
      }
    }
    _, _, _, _ -> state
  }
  let state = unanswered_usage(state, run, outcome)
  let state = hooks.on_report_compaction(state, run, outcome, persisted)
  let state = case run.work, persisted {
    turn.Turn(..), Ok(_) -> {
      let ids = turn.operations(state.active_submissions)
      let turn_outcome = case run.cancelled, outcome {
        False, Error(error) -> Some(#("turn_failed", error))
        _, _ -> None
      }
      state
      |> session_submission.refresh_ids(ids)
      |> session_state.emit(view.TurnCompleted(
        run.id,
        turn_state(run, outcome),
        ids,
        turn_outcome,
      ))
    }
    _, _ -> state
  }
  let state = case run.work, run.cancelled, outcome, persisted {
    turn.Compaction(_, _, turn.CompactionReport(observation: Some(_), ..)),
      False,
      Ok(_),
      Ok(_)
    -> session_state.State(..state, safety_halted: None)
    _, _, _, _ -> state
  }
  let state =
    session_state.State(..state, active_submissions: [])
    |> session_state.announce
  report_end(state, run, outcome, hooks.signals)
  process.send(state.self, hooks.signals.collect)
  hooks.on_start_queued(state)
  |> session_kernel_ops.request_resting_release(hooks.release)
}

/// A failed or stopped run commits no response, so the suite's session cost
/// is published here (albedo-suite).
fn unanswered_usage(
  state: State(message),
  run: turn.Run,
  outcome: Result(Nil, String),
) -> State(message) {
  case run.cancelled, outcome {
    False, Ok(_) -> state
    _, _ -> session_state.emit(state, session_state.usage_event(state))
  }
}

/// Commits what a stopped or failed turn left unfinished.
fn salvage(
  state: State(message),
  run: turn.Run,
  ending: session_salvage.Ending,
) -> State(message) {
  let #(state, write) = session_salvage.gather(state, run, ending)
  let run_id = run.id
  session_state.write_then(state, write, fn(state, written) {
    case written {
      Ok(salvaged) -> session_salvage.remember(state, salvaged)
      Error(error) ->
        session_state.emit(
          state,
          view.Failure(Some(run_id), view.SalvageFailed, error),
        )
    }
  })
}

/// A run that held the session ended: its extensions hear that a turn
/// ended, or that a compaction rewrote the history.
fn report_end(
  state: State(message),
  run: turn.Run,
  outcome: Result(Nil, String),
  signals: Signals(message),
) -> Nil {
  case run.work {
    turn.Turn(..) -> {
      case run.cancelled, outcome {
        False, Error(reason) ->
          session_shared.observe(state, extension.TurnFailed(reason), signals)
        _, _ -> Nil
      }
      session_shared.observe(state, extension.TurnEnded(run.cancelled), signals)
    }
    turn.Compaction(_, _, turn.CompactionReport(observation: Some(_), ..)) ->
      session_shared.observe(state, extension.Compacted, signals)
    turn.Compaction(..) -> Nil
    turn.Background(_) | turn.Summary(..) -> Nil
  }
}

@internal
pub fn handle_rewarm(
  state: State(message),
  rewarm_work: message,
  signals: Signals(message),
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(
    when: session_shared.busy(state, signals)
      || session_shared.queue_starts(state),
    return: actor.continue(state),
  )
  // Rewarming rebuilds the last request, which needs only the
  // composition a turn would start from.
  case session_kernel_boot.turn_or_park(state, rewarm_work, boot) {
    Error(state) -> actor.continue(state)
    Ok(state) ->
      actor.continue(session_shared.restore_last_call(state, signals))
  }
}

/// An extension's background call starts only while nothing else holds the
/// session; otherwise the caller hears why. The request is complete, so it
/// needs no kernel: a released one does not stop it.
@internal
pub fn start_background(
  state: State(message),
  request: types.Request,
  prefix: requests.Prefix,
  reply: Subject(Result(compaction.Answer, String)),
  hooks: TurnHooks(message),
) -> State(message) {
  let refused = fn(state, reason) {
    process.send(reply, Error(reason))
    state
  }
  case turn.running(state.activity) {
    Some(_) -> refused(state, "the session is busy")
    None ->
      // The request repeats one a model was sent, and an agent's turns send
      // none: its prompt cache is the agent's own.
      case session_provider.runs_agent(state.host, state.home, state.info) {
        True ->
          refused(
            state,
            "this session's turns run through an external agent, which takes no background call",
          )
        False ->
          case session_provider.configured_client(state) {
            Ok(#(primed, client)) ->
              session_run.start_background(
                primed,
                client,
                request,
                prefix,
                reply,
                hooks.on_background_finished,
              )
              |> session_state.announce
            Error(error) -> refused(state, error)
          }
      }
  }
}

@internal
pub fn handle_background_finished(
  state: State(message),
  id: String,
  started: Int,
  outcome: Result(compaction.Answer, String),
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  case turn.owner(state.activity, id) {
    Some(turn.Run(work: turn.Background(reply), ..) as run) -> {
      // The call is a row now. Read what it added before the client is told.
      let state = session_shared.synced_spend(state)
      let state = case run.cancelled, outcome {
        False, Ok(_) -> rewarmed(state, started)
        _, _ -> state
      }
      background_finish(state, run, reply, outcome, hooks)
    }
    _ -> actor.continue(state)
  }
}

/// A background call repeats the session's last turn call, so the provider's
/// cache clock starts over from it, warm or cold: the cached count fades from
/// there now, and clients receive the steps that changed. The caller synced the
/// spend first, so the frame carries the cost of the call.
fn rewarmed(state: State(message), started: Int) -> State(message) {
  case state.latest_usage {
    Some(usage.Metadata(cache: Some(fade), ..) as metadata) -> {
      let fade = cache_fade.reanchor(fade, started, albedo_clock.system_ms())
      let metadata = usage.Metadata(..metadata, cache: Some(fade))
      case
        conversation.record_usage(
          runtime.ledger(state.host),
          state.info.id,
          metadata,
        )
      {
        Ok(_) -> session_state.publish_usage(state, metadata)
        Error(_) -> state
      }
    }
    _ -> state
  }
}

/// A background call ended. It never touched the transcript, so nothing
/// commits and nothing is announced; its caller gets the outcome, and the
/// submissions it held back start now.
@internal
pub fn background_finish(
  state: State(message),
  run: turn.Run,
  reply: Subject(Result(compaction.Answer, String)),
  outcome: Result(compaction.Answer, String),
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  process.demonitor_process(run.monitor)
  process.send(reply, case run.cancelled {
    True -> Error("cancelled")
    False -> outcome
  })
  resume_after_call(state, run.work, hooks)
}

/// A summary worker ended. It answers its caller itself, so only a worker
/// that died without answering is reported here. Like a background call it
/// commits nothing; the submissions it held back start now.
@internal
pub fn summary_finish(
  state: State(message),
  run: turn.Run,
  reply: Subject(Result(#(String, Int), String)),
  outcome: Result(Nil, String),
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  process.demonitor_process(run.monitor)
  // The summary is a provider call, so it added to the total cost of the
  // session.
  let state = session_shared.synced_spend(state)
  case outcome {
    Error(reason) ->
      process.send(
        reply,
        Error(case run.cancelled {
          True -> "cancelled"
          False -> reason
        }),
      )
    Ok(_) -> Nil
  }
  resume_after_call(state, run.work, hooks)
}

fn resume_after_call(
  state: State(message),
  work: turn.Work,
  hooks: TurnHooks(message),
) -> actor.Next(State(message), message) {
  let state =
    session_state.retire_run(state, work)
    |> session_workspace_ops.follow_up(hooks.workspace)
    |> session_state.announce
  let #(state, _) = session_switch.apply_pending(state)
  actor.continue(hooks.on_start_queued(state))
}
