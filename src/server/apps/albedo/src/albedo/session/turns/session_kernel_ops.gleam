//// Kernel release, checkpointing, upgrade, restart, and session closing,
//// deletion, unloading, rewinding, and idle reporting.

import albedo/kernel as python
import albedo/kernel/link
import albedo/kernel/process/restart_log
import albedo/observation/active_output
import albedo/observation/events as view
import albedo/platform/bus/bus
import albedo/platform/refusal.{type Refusal}
import albedo/records/history/history
import albedo/records/storage/active_output_store
import albedo/records/storage/operations
import albedo/records/storage/sessions/family
import albedo/records/turn
import albedo/runtime
import albedo/session/history/session_namespace
import albedo/session/session_state.{type State}
import albedo/session/turns/awaited
import albedo/session/turns/session_kernel_boot.{type BootMessages}
import albedo/session/turns/session_naming
import albedo/session/turns/session_queue.{type StopHooks}
import albedo/session/turns/session_shared.{type Signals}
import albedo/session/turns/session_shell
import albedo/session/turns/session_side
import albedo_clock
import albedo_protect
import albedo_sdk/accounts as account_pools
import albedo_sdk/family as families
import albedo_sdk/storage
import albedo_wire_router as router
import gleam/bool
import gleam/erlang/process.{type Subject}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result

/// How long a resting session keeps a kernel it no longer uses: past the
/// pause between one person's prompts, short enough that a crowd of idle
/// agents holds none.
const idle_release_ms = 120_000

/// How long a resting session waits after settling before checkpointing its
/// Python namespace in the background.
const checkpoint_idle_ms = 2000

@internal
pub type ReleaseMessages(message) {
  ReleaseMessages(
    released: fn(
      runtime.Session,
      Result(python.Saved, String),
      Option(Subject(Bool)),
      Bool,
      Bool,
    ) -> message,
    checkpoint_kernel: fn(Int) -> message,
    idle_kernel: fn(Int) -> message,
    release_resting: message,
    rest_kernel: fn(String, Int) -> message,
  )
}

@internal
pub fn handle_rest_kernel(
  state: State(message),
  id: String,
  token: Int,
  messages: ReleaseMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.guard(
    when: token != state.rest_token || !turn.live(state.activity, id),
    return: actor.continue(state),
  )
  case session_kernel_boot.restable(state, id, token), state.kernel {
    True, Some(kernel) ->
      actor.continue(release_kernel(state, kernel, None, True, False, messages))
    // Work still running or a transition: look again.
    _, _ -> {
      session_kernel_boot.rest_later(
        state.self,
        id,
        token,
        messages.rest_kernel,
      )
      actor.continue(state)
    }
  }
}

@internal
pub fn handle_idle_kernel(
  state: State(message),
  token: Int,
  messages: ReleaseMessages(message),
) -> actor.Next(State(message), message) {
  case
    token == state.rest_token,
    session_shared.uses_kernel_transition(state) || state.booting != None
  {
    // A turn, a cell or a job ending since armed a newer timer.
    False, _ -> actor.continue(state)
    // A swap or boot under way: look again once it settles.
    True, True -> {
      let _timer =
        albedo_clock.send_after(state.self, 1000, messages.idle_kernel(token))
      actor.continue(state)
    }
    True, False -> begin_release(state, None, True, False, messages)
  }
}

/// Released now: live kernels are near the memory budget, or this one holds
/// more than its memory cap, which only a new process gives back.
fn when_release_allowed(state: State(message), answer: fn(Bool) -> Nil) -> Nil {
  case option.map(state.kernel, runtime.bloated) {
    Some(True) -> answer(True)
    _ -> runtime.when_pressed(state.host, answer)
  }
}

/// Arms both a background namespace checkpoint after `checkpoint_idle_ms` and
/// an idle release after `idle_release_ms` (or at once under memory pressure)
/// when the kernel is resting with no live work.
@internal
pub fn request_resting_release(
  state: State(message),
  messages: ReleaseMessages(message),
) -> State(message) {
  case
    state.kernel,
    turn.running(state.activity),
    state.releasing == None
    && state.checkpointing == None
    && option.map(state.kernel, runtime.live_work) == Some(Ok(0))
  {
    Some(_), None, True -> {
      let state = session_state.advance_rest_token(state)
      let token = state.rest_token
      let self = state.self
      let _checkpoint_timer =
        albedo_clock.send_after(
          self,
          checkpoint_idle_ms,
          messages.checkpoint_kernel(token),
        )
      let _idle_timer =
        albedo_clock.send_after(
          self,
          idle_release_ms,
          messages.idle_kernel(token),
        )
      let release_resting = messages.release_resting
      when_release_allowed(state, fn(available) {
        case available {
          True -> process.send(self, release_resting)
          False -> Nil
        }
      })
      state
    }
    _, _, _ -> state
  }
}

fn release_answer(
  state: State(message),
  reply: Option(Subject(Bool)),
  released: Bool,
) -> actor.Next(State(message), message) {
  case reply {
    Some(reply) -> session_shared.answer(state, reply, released)
    None -> actor.continue(state)
  }
}

@internal
pub fn begin_release(
  state: State(message),
  reply: Option(Subject(Bool)),
  automatic: Bool,
  budget: Bool,
  messages: ReleaseMessages(message),
) -> actor.Next(State(message), message) {
  let settled =
    !session_shared.uses_kernel_transition(state) && state.booting == None
  case state.kernel, turn.running(state.activity) {
    // Only published facts: unknown work retains the kernel without calling its owner.
    Some(kernel), None ->
      case settled && runtime.live_work(kernel) == Ok(0) {
        True ->
          actor.continue(release_kernel(
            state,
            kernel,
            reply,
            automatic,
            budget,
            messages,
          ))
        False -> release_answer(state, reply, False)
      }
    // A resting session that never opened a kernel still drops the request
    // it prepared, as a release would.
    None, None if settled ->
      session_state.forget_recomputed_context(state)
      |> release_answer(reply, False)
    _, _ -> release_answer(state, reply, False)
  }
}

/// Saves the namespace outside the actor and answers `Released`; work that
/// needs the kernel meanwhile parks behind `releasing`.
fn release_kernel(
  state: State(message),
  kernel: runtime.Session,
  reply: Option(Subject(Bool)),
  automatic: Bool,
  budget: Bool,
  messages: ReleaseMessages(message),
) -> State(message) {
  let #(home, id, self) = #(state.home, state.info.id, state.self)
  let wrap = messages.released
  let _releaser =
    process.spawn_unlinked(fn() {
      process.send(
        self,
        wrap(
          kernel,
          albedo_protect.guarded(fn() {
            session_namespace.save_state(home, id, kernel)
          }),
          reply,
          automatic,
          budget,
        ),
      )
    })
  session_state.State(..state, releasing: Some([]))
}

@internal
pub fn handle_released(
  state: State(message),
  kernel: runtime.Session,
  saved: Result(python.Saved, String),
  reply: Option(Subject(Bool)),
  automatic: Bool,
  budget: Bool,
  collect: message,
) -> actor.Next(State(message), message) {
  let parked = option.unwrap(state.releasing, [])
  let state = session_state.State(..state, releasing: None)
  use <- bool.lazy_guard(
    when: !session_namespace.may_release(
      saved,
      automatic:,
      resting: turn.running(state.activity) == None,
    ),
    return: fn() {
      list.each(parked, process.send(state.self, _))
      release_answer(state, reply, False)
    },
  )
  session_namespace.log_release(state.info.id, kernel, automatic)
  kernel_stop_line(state, kernel, budget)
  session_namespace.forget(kernel)
  // Reset and any subsequent Open are sent by this actor, in that order.
  runtime.reset_session_async(state.host, state.info.id)
  process.send(state.self, collect)
  list.each(parked, process.send(state.self, _))
  release_answer(
    kernel_released(state, kernel)
      |> session_namespace.noted(session_namespace.released_text(
        saved,
        "nothing was attached",
      )),
    reply,
    True,
  )
}

/// A turn resting on its model still sends the request the context snapshot
/// shows (albedo-suite); only a resting session drops it on release.
fn kernel_released(
  state: State(message),
  kernel: runtime.Session,
) -> State(message) {
  let stopped = session_state.kernel_stopped(state, Some(kernel))
  case turn.running(state.activity) {
    Some(_) -> session_state.State(..stopped, context: state.context)
    None -> stopped
  }
}

/// One restart-log line for a kernel this session stopped or let go. The
/// session does not keep how long its kernel ran, so the line says the cause
/// and the instance it knew, and leaves uptime unknown.
fn kernel_stop_line(
  state: State(message),
  kernel: runtime.Session,
  budget: Bool,
) -> Nil {
  restart_log.log(restart_log.describe(
    state.info.id,
    kernel_instance(kernel),
    None,
    case budget {
      True -> restart_log.Budget
      False -> restart_log.Idle
    },
    None,
  ))
}

fn kernel_instance(kernel: runtime.Session) -> Option(String) {
  python.instance(kernel.kernel)
}

@internal
pub fn handle_checkpoint_kernel(
  state: State(message),
  token: Int,
  checkpointed: message,
) -> actor.Next(State(message), message) {
  let eligible =
    token == state.rest_token
    && turn.running(state.activity) == None
    && !session_shared.uses_kernel_transition(state)
    && state.booting == None
    && !state.closing
    && option.map(state.kernel, runtime.live_work) == Some(Ok(0))
  case eligible, state.kernel {
    True, Some(kernel) -> {
      let #(home, id, self) = #(state.home, state.info.id, state.self)
      let _worker =
        process.spawn_unlinked(fn() {
          let _saved =
            albedo_protect.attempt(fn() {
              session_namespace.save_state_within(
                home,
                id,
                kernel,
                session_namespace.close_state_timeout,
              )
            })
          process.send(self, checkpointed)
        })
      actor.continue(session_state.State(..state, checkpointing: Some([])))
    }
    _, _ -> actor.continue(state)
  }
}

@internal
pub fn handle_checkpointed(
  state: State(message),
) -> actor.Next(State(message), message) {
  let parked = option.unwrap(state.checkpointing, [])
  list.each(parked, process.send(state.self, _))
  actor.continue(session_state.State(..state, checkpointing: None))
}

@internal
pub fn begin_upgrade(
  state: State(message),
  reply: Subject(Result(runtime.KernelUpgrade, Refusal)),
  upgrade_work: message,
  on_complete: fn(
    Result(runtime.KernelUpgrade, String),
    Subject(Result(runtime.KernelUpgrade, Refusal)),
  ) -> message,
  signals: Signals(message),
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  case
    session_shared.busy(state, signals)
    || session_shared.uses_kernel_transition(state),
    state.booting
  {
    True, _ ->
      session_shared.answer(
        state,
        reply,
        Error(refusal.Busy("session must be idle to upgrade the kernel")),
      )
    // A kernel or composition still on its way (a restart reattaching it, say)
    // is waited out: the upgrade runs once it arrives.
    False, Some(_) ->
      actor.continue(session_kernel_boot.park_kernel(state, upgrade_work, boot))
    False, None -> {
      let self = state.self
      runtime.upgrade_async(state.host, state.info.id, fn(outcome) {
        process.send(self, on_complete(outcome, reply))
      })
      actor.continue(session_state.await_boot(state, None))
    }
  }
}

@internal
pub fn upgraded_kernel(
  state: State(message),
  outcome: Result(runtime.KernelUpgrade, String),
  reply: Subject(Result(runtime.KernelUpgrade, Refusal)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let #(state, parked) = session_state.take_boot_work(state)
  let state = case outcome {
    Ok(report) -> session_namespace.upgrade(state, report)
    Error(_) -> state
  }
  let state =
    session_state.announce(state)
    |> session_state.invalidate(view.stale_session(state.info.id))
  list.each(parked, process.send(state.self, _))
  session_shared.answer(
    session_state.queue_start(state, signals.start_queued),
    reply,
    refusal.storage(outcome),
  )
}

/// Stops the running turn and cancels queued inputs as esc does, then
/// restarts once a boot, release or workspace move under way has settled.
@internal
pub fn begin_restart(
  state: State(message),
  by: Option(String),
  reply: Subject(Result(restart, String)),
  restart_work: message,
  make_restart: fn(Option(String), List(String), List(String)) -> restart,
  on_restarted: fn(
    Result(Nil, String),
    restart,
    Subject(Result(restart, String)),
  ) -> message,
  stop_hooks: StopHooks(message),
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(state.closing, fn() {
    session_shared.answer(state, reply, Error("session is closing"))
  })
  case operations.cancel(runtime.ledger(state.host), state.info.id) {
    Error(error) -> session_shared.answer(state, reply, Error(error))
    Ok(cancelled) -> {
      let #(state, _) = session_queue.stop_waiting(state, cancelled, stop_hooks)
      case session_shared.replacing_kernel(state) || state.booting != None {
        True ->
          actor.continue(session_kernel_boot.park(state, restart_work, boot))
        False -> restart_now(state, by, reply, make_restart, on_restarted)
      }
    }
  }
}

/// Discards the saved variables and asks the runtime to stop the kernel; the
/// next turn boots an empty one. The reply waits for the stop.
fn restart_now(
  state: State(message),
  by: Option(String),
  reply: Subject(Result(restart, String)),
  make_restart: fn(Option(String), List(String), List(String)) -> restart,
  on_restarted: fn(
    Result(Nil, String),
    restart,
    Subject(Result(restart, String)),
  ) -> message,
) -> actor.Next(State(message), message) {
  let old = state.kernel
  let observed =
    option.then(old, fn(kernel) {
      runtime.kernel_observation(kernel) |> option.from_result
    })
  let jobs =
    option.map(observed, fn(observed) { observed.running_jobs })
    |> option.unwrap([])
  // `/kernel restart`: the line names the kernel that goes, with no
  // replacement yet; the next boot is the session's own open.
  restart_log.log(restart_log.describe(
    state.info.id,
    option.then(old, kernel_instance),
    None,
    restart_log.User,
    None,
  ))
  let _forgotten = option.map(old, session_namespace.forget)
  session_shared.discard_state(state.home, state.info.id)
  let #(state, cells) = session_namespace.restarted(state, jobs, by)
  let report =
    make_restart(
      option.map(observed, fn(observed) { observed.instance_id }),
      list.map(jobs, fn(job) { job.id }),
      cells,
    )
  let self = state.self
  // The restart and any later Open are sent by this actor, in that order.
  runtime.restart_session_async(state.host, state.info.id, fn(stopped) {
    process.send(self, on_restarted(stopped, report, reply))
  })
  actor.continue(
    session_state.kernel_stopped(state, None)
    |> session_state.announce
    |> session_state.invalidate(view.stale_session(state.info.id)),
  )
}

/// Save a live kernel before confirmed shutdown, including one whose session
/// actor was lost. Reattachment must not start a fresh kernel in its place.
/// Run outside actors: both snapshotting and runtime shutdown can wait.
@internal
pub fn close_agent_kernel(
  host: runtime.Runtime,
  home: String,
  id: String,
  known: Option(runtime.Session),
) -> Result(Nil, String) {
  albedo_protect.guarded(fn() {
    use recorded <- result.try(link.lookup(runtime.ledger(host), id))
    let known =
      option.then(known, fn(kernel) {
        case runtime.alive(kernel) {
          True -> Some(kernel)
          False -> None
        }
      })
    case known, recorded {
      None, Some(record) -> runtime.reattach_session(host, id, record.cwd)
      _, _ -> Nil
    }
    let kernel = case known {
      Some(kernel) -> Some(kernel)
      None ->
        runtime.held_kernels(host)
        |> list.find(fn(entry) { entry.0 == id })
        |> result.map(fn(entry) { entry.1 })
        |> option.from_result
    }
    use _ <- result.try(save_closing_agent_kernel(host, home, id, kernel))
    runtime.delete_session(host, id)
  })
}

fn save_closing_agent_kernel(
  host: runtime.Runtime,
  home: String,
  id: String,
  kernel: Option(runtime.Session),
) -> Result(Nil, String) {
  case kernel {
    Some(kernel) ->
      case runtime.alive(kernel) {
        True ->
          session_namespace.save_state_within(
            home,
            id,
            kernel,
            session_namespace.close_state_timeout,
          )
          |> result.replace(Nil)
        False -> {
          use recorded <- result.try(link.lookup(runtime.ledger(host), id))
          case recorded {
            None -> Ok(Nil)
            Some(_) ->
              Error(
                "agent is closed but its kernel owner stopped before saving; repeat close to reconcile",
              )
          }
        }
      }
    None -> {
      use recorded <- result.try(link.lookup(runtime.ledger(host), id))
      case recorded {
        Some(_) ->
          Error(
            "agent is closed but its recorded kernel could not be attached for saving; repeat close to reconcile",
          )
        None -> Ok(Nil)
      }
    }
  }
}

@internal
pub fn handle_idle(
  state: State(message),
  reply: Subject(report),
  make_report: fn(Bool, Option(Int), Bool, Int, Int) -> report,
) -> actor.Next(State(message), message) {
  let #(kernel, jobs) = case state.kernel {
    Some(kernel) -> #(
      option.from_result(runtime.kernel_pid(kernel)),
      runtime.job_count(kernel),
    )
    None -> #(None, 0)
  }
  // Live background jobs keep their kernel: releasing it would kill work
  // the session still owes a wake for, so the reaper counts them.
  session_shared.answer(
    state,
    reply,
    make_report(
      session_shared.uses_kernel(state),
      kernel,
      state.history != None,
      albedo_clock.monotonic_ms() - state.last_touch,
      jobs,
    ),
  )
}

@internal
pub fn handle_expire_state(
  state: State(message),
  reply: Subject(Bool),
) -> actor.Next(State(message), message) {
  case state.kernel, session_shared.uses_kernel(state) {
    None, False -> {
      session_shared.discard_state(state.home, state.info.id)
      session_shared.answer(state, reply, True)
    }
    _, _ -> session_shared.answer(state, reply, False)
  }
}

@internal
pub fn handle_evict_history(
  state: State(message),
  reply: Subject(Bool),
  collect: message,
) -> actor.Next(State(message), message) {
  case turn.running(state.activity) {
    Some(_) -> session_shared.answer(state, reply, False)
    None -> {
      let evicted = state.history != None
      process.send(state.self, collect)
      session_shared.answer(session_state.evict_history(state), reply, evicted)
    }
  }
}

@internal
pub fn handle_claim_deletion(
  state: State(message),
  request: family.DeletionRequest,
  token: String,
  deadline: Int,
  reply: Subject(Result(family.DeletionClaim, Refusal)),
  signals: Signals(message),
) -> actor.Next(State(message), message) {
  let claimed = case
    !request.subtree
    && { session_shared.busy(state, signals) || state.booting != None }
  {
    True -> Error(refusal.Busy("session must be idle to delete"))
    False ->
      family.claim_deletion(
        runtime.ledger(state.host),
        request,
        token,
        deadline,
      )
  }
  session_shared.answer(state, reply, claimed)
}

fn close_waits_for_turn(state: State(message)) -> Bool {
  turn.running(state.activity) != None || state.finishing
}

/// Once cancellation has committed, retry a parked close before starting a turn.
@internal
pub fn resume_agent_close(state: State(message)) -> Option(State(message)) {
  case state.pending_agent_close {
    None -> None
    Some(close_work) -> {
      use <- bool.guard(close_waits_for_turn(state), None)
      process.send(state.self, close_work)
      Some(session_state.State(..state, pending_agent_close: None))
    }
  }
}

@internal
pub fn handle_close_agent(
  state: State(message),
  reply: Subject(Result(Nil, String)),
  close_work: message,
  on_deleted: fn(Result(Nil, String), Subject(Result(Nil, String))) -> message,
  stop_hooks: StopHooks(message),
  boot: BootMessages(message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    state.closing || state.pending_agent_close != None,
    fn() {
      session_shared.answer(
        state,
        reply,
        Error("agent is closed; cleanup is still pending"),
      )
    },
  )
  let cancelled = operations.cancel(runtime.ledger(state.host), state.info.id)
  use <- bool.lazy_guard(result.is_error(cancelled), fn() {
    session_shared.answer(state, reply, Error("could not cancel agent inputs"))
  })
  let #(state, _) =
    session_queue.stop_waiting(state, result.unwrap(cancelled, []), stop_hooks)
  use <- bool.lazy_guard(close_waits_for_turn(state), fn() {
    actor.continue(
      session_state.State(..state, pending_agent_close: Some(close_work)),
    )
  })
  case session_shared.replacing_kernel(state) || state.booting != None {
    True -> actor.continue(session_kernel_boot.park(state, close_work, boot))
    False -> close_agent_now(state, reply, on_deleted)
  }
}

fn close_agent_now(
  state: State(message),
  reply: Subject(Result(Nil, String)),
  on_deleted: fn(Result(Nil, String), Subject(Result(Nil, String))) -> message,
) -> actor.Next(State(message), message) {
  let state = session_naming.cancel(state)
  session_side.cancel_side_worker(state)
  session_shell.stop_shell_worker(state)
  let #(home, host, id, kernel, self) = #(
    state.home,
    state.host,
    state.info.id,
    state.kernel,
    state.self,
  )
  let _closer =
    process.spawn_unlinked(fn() {
      let stopped = close_agent_kernel(host, home, id, kernel)
      process.send(self, on_deleted(stopped, reply))
    })
  actor.continue(session_state.State(..state, closing: True))
}

@internal
pub fn handle_close_for_deletion(
  state: State(message),
  reply: Subject(Result(Nil, String)),
  on_deleted: fn(Result(Nil, String), Subject(Result(Nil, String))) -> message,
) -> actor.Next(State(message), message) {
  let state = session_kernel_boot.withdraw_boot(state)
  let state = session_naming.cancel(state)
  session_side.cancel_side_worker(state)
  session_shell.stop_shell_worker(state)
  let state =
    session_state.cancel_turn(state, before_clear: state.tool_progress)
  case turn.running(state.activity) {
    Some(run) -> {
      session_shared.interrupt_kernel(state)
      session_shared.kill(run.pid)
    }
    None -> Nil
  }
  // The runtime's delete stops the kernel and writes its line; the
  // session only reports the outcome.
  let #(host, id, self) = #(state.host, state.info.id, state.self)
  let _deleter =
    process.spawn_unlinked(fn() {
      process.send(self, on_deleted(runtime.delete_session(host, id), reply))
    })
  actor.continue(session_state.State(..state, closing: True))
}

@internal
pub fn handle_deleted(
  state: State(message),
  outcome: Result(Nil, String),
  reply: Subject(Result(Nil, String)),
  cleanup_registrations: fn(String) -> Nil,
) -> actor.Next(State(message), message) {
  case outcome {
    Error(error) ->
      session_shared.answer(
        session_state.State(..state, closing: False),
        reply,
        Error(error),
      )
    Ok(_) -> {
      active_output_store.revoke(state.home, state.info.id)
      cleanup_registrations(state.info.id)
      account_pools.forget_session(state.info.id)
      session_shared.wake_watchers(state)
      process.send(reply, Ok(Nil))
      actor.stop()
    }
  }
}

@internal
pub fn handle_close(
  state: State(message),
  reply: Subject(Nil),
  cleanup_registrations: fn(String) -> Nil,
) -> actor.Next(State(message), message) {
  let state = session_naming.cancel(state)
  session_side.cancel_side_worker(state)
  session_shell.stop_shell_worker(state)
  case turn.running(state.activity) {
    Some(run) -> {
      let state = session_state.flush_output(state)
      let _flushed = active_output.flush_blocks(state.active_output)
      session_shared.interrupt_kernel(state)
      session_shared.kill(run.pid)
      stop_line(state, restart_log.User)
      forget(state, cleanup_registrations)
    }
    None -> close_idle(state, cleanup_registrations)
  }
  session_shared.wake_watchers(state)
  process.send(reply, Nil)
  actor.stop()
}

@internal
pub fn check_children(
  state: State(message),
  work: message,
  signals: Signals(message),
  on_observed: fn(message, Bool) -> message,
  on_finish_idle: fn(State(message), message, Bool) ->
    actor.Next(State(message), message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(when: occupied(state, signals), return: fn() {
    on_finish_idle(state, work, True)
  })
  let #(host, id, self) = #(state.host, state.info.id, state.self)
  let _observer =
    process.spawn_unlinked(fn() {
      process.send(self, on_observed(work, children_working(host, id)))
    })
  actor.continue(state)
}

@internal
pub fn finish_unload(
  state: State(message),
  children_busy: Bool,
  reply: Subject(Bool),
  signals: Signals(message),
  cleanup_registrations: fn(String) -> Nil,
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: children_busy || occupied(state, signals) || state.watchers != [],
    return: fn() { session_shared.answer(state, reply, False) },
  )
  // Unloading is automatic: it keeps a kernel an idle release would.
  case
    save_on_close(state)
    |> option.map(session_namespace.may_release(
      _,
      automatic: True,
      resting: option.map(state.kernel, runtime.live_work) == Some(Ok(0)),
    ))
  {
    Some(False) -> session_shared.answer(state, reply, False)
    _ -> {
      // Unloading drops an idle kernel too, as a rest release would.
      stop_line(state, restart_log.Idle)
      forget(state, cleanup_registrations)
      process.send(reply, True)
      actor.stop()
    }
  }
}

@internal
pub fn finish_start_summary(
  state: State(message),
  children_busy: Bool,
  ack: Subject(Result(Nil, Refusal)),
  summary_work: message,
  signals: Signals(message),
  boot: BootMessages(message),
  on_start_summary: fn(State(message)) -> actor.Next(State(message), message),
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: children_busy || occupied(state, signals),
    return: fn() {
      session_shared.answer(
        state,
        ack,
        Error(refusal.Busy("session must be idle to rewind")),
      )
    },
  )
  // A summary needs the composition, not a kernel.
  case session_kernel_boot.turn_or_park(state, summary_work, boot) {
    Error(state) -> actor.continue(state)
    Ok(state) -> on_start_summary(state)
  }
}

@internal
pub fn finish_rewind_history(
  state: State(message),
  children_busy: Bool,
  archive_id: String,
  checkpoint: Int,
  summary: Option(String),
  expected_last: Option(Int),
  reply: Subject(Result(history.Rewound, Refusal)),
  signals: Signals(message),
  cleanup_registrations: fn(String) -> Nil,
) -> actor.Next(State(message), message) {
  use <- bool.lazy_guard(
    when: children_busy || occupied(state, signals),
    return: fn() {
      session_shared.answer(
        state,
        reply,
        Error(refusal.Busy("session must be idle to rewind")),
      )
    },
  )
  case
    history.rewind(
      runtime.ledger(state.host),
      runtime.followers(state.host),
      state.info.id,
      archive_id,
      checkpoint,
      summary,
      expected_last,
    )
  {
    Error(error) -> session_shared.answer(state, reply, Error(error))
    Ok(rewound) -> {
      let base = router.path(router.GetSession(state.info.id))
      bus.invalidate(
        [
          router.path(router.ListSessions),
          base,
          router.path(router.GetContext(state.info.id)),
          base <> "/context-window",
        ],
        [state.info.id, archive_id],
        False,
      )
      close_idle(state, cleanup_registrations)
      session_shared.wake_watchers(state)
      process.send(reply, Ok(rewound))
      actor.stop()
    }
  }
}

/// This session's own work prevents stopping. Children are checked off-actor.
fn occupied(state: State(message), signals: Signals(message)) -> Bool {
  let jobs = option.map(state.kernel, runtime.job_count) |> option.unwrap(0)
  session_shared.busy(state, signals)
  || state.shell_commands != []
  || state.shell_worker != None
  || state.booting != None
  || session_shared.uses_kernel_transition(state)
  || jobs > 0
}

/// Stop an idle session, keeping its kernel's variables first: a clean stop is
/// the other moment they are worth saving.
fn close_idle(
  state: State(message),
  cleanup_registrations: fn(String) -> Nil,
) -> Nil {
  let _saved = save_on_close(state)
  stop_line(state, restart_log.User)
  forget(state, cleanup_registrations)
}

/// One restart-log line for the kernel this session is about to drop, when it
/// holds one.
fn stop_line(state: State(message), cause: restart_log.Cause) -> Nil {
  case state.kernel {
    Some(kernel) ->
      restart_log.log(restart_log.describe(
        state.info.id,
        kernel_instance(kernel),
        None,
        cause,
        None,
      ))
    None -> Nil
  }
}

/// The save of the kernel's variables before the session stops, if it has one.
fn save_on_close(
  state: State(message),
) -> Option(Result(python.Saved, String)) {
  option.map(state.kernel, session_namespace.save_state_within(
    state.home,
    state.info.id,
    _,
    session_namespace.close_state_timeout,
  ))
}

fn forget(
  state: State(message),
  cleanup_registrations: fn(String) -> Nil,
) -> Nil {
  runtime.forget_session_async(state.host, state.info.id)
  cleanup_registrations(state.info.id)
}

/// Whether work that will wake this session is under way: a job of its own,
/// or one of its children's.
@internal
pub fn awaited_observer(state: State(message)) -> fn() -> Bool {
  let #(host, id) = #(state.host, state.info.id)
  let held =
    option.map(state.kernel, fn(kernel) {
      runtime.kernel_observation(kernel)
      |> result.map(python.awaits_jobs)
      |> result.unwrap(False)
    })
  fn() {
    let own = case held {
      Some(jobs) -> jobs
      None -> runtime.awaiting_jobs(host, id)
    }
    own || children_working(host, id)
  }
}

/// Whether an open child of `id`, or one beneath it, has work under way that
/// ends in a report; see `awaited`.
fn children_working(host: runtime.Runtime, id: String) -> Bool {
  awaited.children_working(
    awaited.Family(
      children: fn(parent) {
        case families.children(storage.host(runtime.ledger(host)), parent) {
          Ok(children) ->
            list.map(children, fn(child) { #(child.session, child.closed) })
          Error(_) -> []
        }
      },
      running: bus.is_running,
      awaiting_jobs: runtime.awaiting_jobs(host, _),
    ),
    id,
  )
}
