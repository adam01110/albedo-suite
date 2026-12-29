//// Provider quota readings, polled per account and recorded raw.
////
//// One poller for the whole daemon owns the schedule. Every account albedo
//// can see is polled on its own cadence: each OAuth account in a provider's
//// rotation pool, and each API-key profile whose base url names a feed. Never
//// two polls of one account at once; a limit at or above 80 percent, or one
//// resetting within fifteen minutes, moves that account onto the busy
//// cadence; a failure backs off. Credentials come from the same readers and
//// refreshers the request path uses, so polling refreshes tokens the way
//// requests do.
////
//// Only readings are stored — percentages, windows, reset times, statuses and
//// errors exactly as the feed reported them, never anything derived. Phase 2
//// derives what it needs from these rows.

import albedo/generated/sql/platform/accounts/quota_sql
import albedo/platform/accounts/quota_metrics
import albedo/platform/accounts/quota_schedule as schedule
import albedo/telemetry/metrics
import albedo_bytes/scalars
import albedo_clock
import albedo_env/log
import albedo_process
import albedo_protect
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/network
import albedo_sdk/network_context
import albedo_sdk/profiles as configuration
import albedo_sdk/settings
import albedo_sdk/store
import albedo_sdk/usage_feed.{type Limit, type Report, type Target}
import albedo_wire/common
import albedo_wire/usage as wire
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic/decode
import gleam/erlang/atom
import gleam/erlang/process.{type Subject}
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result
import sqlight

/// The feed the poller polls through: the real one, or a fake in tests.
pub type Fetch =
  fn(String, json.Json, Int) -> Result(Report, String)

pub type Settings =
  schedule.Settings

const default_settings = schedule.Settings(600, 120, True)

/// `$ALBEDO_HOME/extensions.json` under `"quota"`, read like any extension's
/// settings, and re-read every round so changes apply without a restart.
fn load_settings() -> Settings {
  let decoder = {
    use poll_seconds <- decode.optional_field("pollSeconds", 600, decode.int)
    use busy_poll_seconds <- decode.optional_field(
      "busyPollSeconds",
      120,
      decode.int,
    )
    use enabled <- decode.optional_field("enabled", True, decode.bool)
    decode.success(schedule.Settings(poll_seconds, busy_poll_seconds, enabled))
  }
  settings.load("quota", decoder, default_settings)
  |> result.unwrap(default_settings)
  |> clamped
}

fn clamped(settings: Settings) -> Settings {
  let poll_seconds = int.clamp(settings.poll_seconds, 1, 86_400)
  schedule.Settings(
    poll_seconds,
    int.clamp(settings.busy_poll_seconds, 1, poll_seconds),
    settings.enabled,
  )
}

/// One account to poll, and the step its source runs after each report.
pub opaque type Watched {
  Watched(
    target: Target,
    heal: fn(String, String, List(Limit)) -> Nil,
    service: network.Service,
    /// The source's own reading, for a provider the core has no feed for
    /// (albedo-suite).
    fetch: Option(fn(json.Json) -> Result(Report, String)),
  )
}

/// Accumulate in reverse so a failed route can mark the whole discovery as
/// partial without losing targets from other sources or changing their order.
type Discovery {
  Discovery(reversed: List(Watched), partial: Bool)
}

fn collect(
  found: Discovery,
  extension: String,
  source: usage_feed.Source,
  targets: fn() -> List(Target),
) -> Discovery {
  let service = network.Extension(extension)
  case network_context.routed(service, fn() { Ok(targets()) }) {
    Error(_) -> Discovery(..found, partial: True)
    Ok(accounts) -> {
      let reversed =
        list.fold(accounts, found.reversed, fn(acc, target) {
          [Watched(target, source.heal, service, source.fetch), ..acc]
        })
      Discovery(..found, reversed:)
    }
  }
}

/// The accounts this daemon can poll, with credentials refreshed the way
/// requests refresh them: every source's sign-in accounts, then each saved
/// profile the source of its extension maps to a feed.
fn enumerate(
  home: String,
  sources: List(#(String, usage_feed.Source)),
  keys: KeyEnvironment,
) -> Discovery {
  let accounts =
    list.fold(sources, Discovery([], False), fn(found, entry) {
      let #(extension, source) = entry
      use <- collect(found, extension, source)
      source.accounts(home, keys)
    })
  case configuration.providers(home) {
    Error(_) -> Discovery(..accounts, partial: True)
    Ok(profiles) ->
      list.fold(profiles, accounts, fn(found, profile) {
        // Neither a missing quota source nor a profile without a feed is an error.
        case list.key_find(sources, profile.extension) {
          Error(Nil) -> found
          Ok(source) -> {
            use <- collect(found, profile.extension, source)
            result.values([source.profile(home, profile.name, keys)])
          }
        }
      })
  }
}

// ---- the poller ---------------------------------------------------------

pub type Message {
  Tick
  /// The timer armed for this generation; an older one was superseded by an
  /// earlier deadline and is ignored (albedo-suite).
  Due(generation: Int)
  /// A worker outlived its deadline (albedo-suite).
  WorkerTimedOut(process.Pid)
  /// The account list, as a spawn saw it.
  Enumerated(targets: List(Watched), partial: Bool)
  /// Scheduling uses the worker's own failed and busy flags, not the metrics.
  Polled(
    pid: process.Pid,
    failed: Bool,
    busy: Bool,
    outcome: quota_metrics.Outcome,
  )
  Down(process.Down)
}

type PollWorker {
  PollWorker(monitor: process.Monitor, attempt: quota_metrics.Attempt)
}

type State {
  State(
    home: String,
    database: store.Store,
    fetch: Fetch,
    /// Every installed extension's quota source, with its extension's name.
    sources: List(#(String, usage_feed.Source)),
    /// When each account polls; the rules live in `quota_schedule`.
    schedule: schedule.Schedule,
    /// What each scheduled account polls.
    watched: Dict(String, Watched),
    /// The process polling each account now, so a crash frees its slot.
    polls: Dict(process.Pid, PollWorker),
    snapshot: quota_metrics.Snapshot,
    self: Subject(Message),
    /// The pending tick, replaced when an earlier deadline appears; a tick of
    /// an older generation was already delivered and is ignored (albedo-suite).
    timer: Option(process.Timer),
    generation: Int,
    /// The process listing accounts now, so a crash cannot wedge it.
    enumerating: Option(process.Pid),
    /// The runtime's key environment, for sources that poll key accounts.
    keys: KeyEnvironment,
    settings: fn() -> Settings,
    worker_timeout_ms: Int,
  )
}

/// One poller for the whole daemon. It starts with the daemon, restarts under
/// its supervisor, and polls each account it can see on its own cadence.
pub fn start(
  home: String,
  database: store.Store,
  fetch: Fetch,
  sources: List(#(String, usage_feed.Source)),
  keys: KeyEnvironment,
) -> Result(actor.Started(Subject(Message)), actor.StartError) {
  start_with(home, database, fetch, sources, keys, load_settings, 120_000)
}

/// Dependency-injected poller for isolated lifecycle tests (albedo-suite).
pub fn start_with(
  home: String,
  database: store.Store,
  fetch: Fetch,
  sources: List(#(String, usage_feed.Source)),
  keys: KeyEnvironment,
  settings: fn() -> Settings,
  worker_timeout_ms: Int,
) -> Result(actor.Started(Subject(Message)), actor.StartError) {
  actor.new_with_initialiser(30_000, fn(self) {
    albedo_process.label(atom.create("albedo_quota"), home)
    let timer = albedo_clock.send_after(self, 0, Due(0))
    Ok(
      actor.initialised(State(
        home,
        database,
        fetch,
        sources,
        schedule.new(),
        dict.new(),
        dict.new(),
        quota_metrics.new(),
        self,
        Some(timer),
        0,
        None,
        keys,
        settings,
        worker_timeout_ms,
      ))
      |> actor.returning(self)
      |> actor.selecting(
        process.new_selector()
        |> process.select(self)
        |> process.select_monitors(Down),
      ),
    )
  })
  |> actor.on_message(handle)
  |> actor.start
}

/// Runs the schedule's step for each message and starts what it asks for.
fn handle(state: State, message: Message) -> actor.Next(State, Message) {
  let settings = state.settings()
  let now = albedo_clock.system_ms()
  case message {
    Due(generation) -> due(state, generation)
    WorkerTimedOut(pid) -> worker_timed_out(state, pid)
    Tick -> {
      let #(next, effects) = schedule.tick(state.schedule, settings, now)
      let snapshot =
        quota_metrics.refresh(
          state.snapshot,
          next,
          settings,
          quota_metrics.Tick,
          now,
        )
      let state = State(..state, schedule: next, timer: None, snapshot:)
      let state = case settings.enabled {
        False -> State(..state, watched: dict.new())
        True -> state
      }
      list.fold(effects, state, fn(state, effect) {
        run_effect(state, effect, now, settings)
      })
      |> retick(settings)
    }
    Enumerated(targets, partial) -> {
      let listed =
        list.map(targets, fn(watched) { #(key_of(watched.target), watched) })
      let #(next, accepted) =
        schedule.discovery_returned(
          state.schedule,
          settings,
          list.map(listed, fn(entry) { entry.0 }),
          now,
        )
      // Running polls already hold their targets. Keep only the live listing;
      // the discovery outcome still counts even when its listing was dropped.
      let watched = case accepted {
        True -> dict.from_list(listed)
        False -> dict.new()
      }
      let snapshot =
        quota_metrics.refresh(
          state.snapshot,
          next,
          settings,
          quota_metrics.Discovered(partial),
          now,
        )
      State(..state, schedule: next, watched:, enumerating: None, snapshot:)
      |> retick(settings)
    }
    Polled(pid, failed, busy, outcome) ->
      case dict.get(state.polls, pid) {
        Error(Nil) -> actor.continue(state)
        Ok(PollWorker(monitor, attempt)) -> {
          process.demonitor_process(monitor)
          finished(
            state,
            attempt.key,
            failed,
            busy,
            attempt.dispatched_at,
            settings,
          )
          |> settled(pid, attempt, outcome, settings, now)
        }
      }
    Down(process.ProcessDown(monitor, pid, reason)) ->
      worker_down(state, monitor, pid, reason, settings, now)
    // The poller monitors processes only; a port is never one of them.
    Down(process.PortDown(_, _, _)) -> actor.continue(state)
  }
}

fn due(state: State, generation: Int) -> actor.Next(State, Message) {
  use <- bool.guard(generation != state.generation, actor.continue(state))
  handle(state, Tick)
}

/// The monitor reports the kill, which frees the worker's slot.
fn worker_timed_out(
  state: State,
  pid: process.Pid,
) -> actor.Next(State, Message) {
  let running = state.enumerating == Some(pid) || dict.has_key(state.polls, pid)
  use <- bool.guard(!running, actor.continue(state))
  albedo_process.unlink_and_kill(pid)
  actor.continue(state)
}

fn worker_down(
  state: State,
  monitor: process.Monitor,
  pid: process.Pid,
  reason: process.ExitReason,
  settings: Settings,
  now: Int,
) -> actor.Next(State, Message) {
  case state.enumerating, dict.get(state.polls, pid) {
    Some(enumerating), _ if enumerating == pid ->
      State(
        ..state,
        schedule: schedule.enumeration_ended(state.schedule),
        snapshot: quota_metrics.refresh(
          state.snapshot,
          state.schedule,
          settings,
          quota_metrics.DiscoveryFailed,
          now,
        ),
        enumerating: None,
      )
      |> retick(settings)
    // A spawned poll that crashed never answers `Polled`: free its slot
    // and back the account off, so a crashing feed cannot wedge the
    // schedule.
    _, Ok(PollWorker(expected, attempt)) if monitor == expected -> {
      record_down(state, attempt.key, reason, now)
      finished(state, attempt.key, True, False, now, settings)
      |> settled(pid, attempt, quota_metrics.Crash, settings, now)
    }
    _, _ -> actor.continue(state)
  }
}

/// Files why a poll never answered, so the account's last reading does not
/// stand as current (albedo-suite). Only the deadline kills a worker.
fn record_down(
  state: State,
  key: String,
  reason: process.ExitReason,
  now: Int,
) -> Nil {
  let message = case reason {
    process.Killed -> "quota worker timed out"
    process.Normal | process.Abnormal(_) ->
      "quota worker exited before reporting"
  }
  case dict.get(state.watched, key) {
    Ok(watched) ->
      record(state.database, watched.target, None, [], Some(message), now)
    Error(Nil) -> Nil
  }
}

fn settled(
  state: State,
  pid: process.Pid,
  attempt: quota_metrics.Attempt,
  outcome: quota_metrics.Outcome,
  settings: Settings,
  now: Int,
) -> actor.Next(State, Message) {
  let snapshot =
    quota_metrics.finished(
      state.snapshot,
      attempt,
      outcome,
      state.schedule,
      settings,
      now,
    )
  State(..state, snapshot:, polls: dict.delete(state.polls, pid))
  |> retick(settings)
}

fn finished(
  state: State,
  key: String,
  failed: Bool,
  busy: Bool,
  attempted_at: Int,
  settings: Settings,
) -> State {
  let next =
    schedule.polled(state.schedule, key, failed, busy, attempted_at, settings)
  State(..state, schedule: next, watched: case dict.has_key(next.slots, key) {
    True -> state.watched
    False -> dict.delete(state.watched, key)
  })
}

/// Account discovery and each poll run off the poller: a refresh may wait on
/// the network. Each worker has a deadline after which it is killed.
fn run_effect(
  state: State,
  effect: schedule.Effect,
  now: Int,
  settings: Settings,
) -> State {
  let self = state.self
  case effect {
    schedule.Enumerate -> {
      let home = state.home
      let sources = state.sources
      let keys = state.keys
      let pid =
        process.spawn_unlinked(fn() {
          let found = enumerate(home, sources, keys)
          process.send(
            self,
            Enumerated(list.reverse(found.reversed), found.partial),
          )
        })
      let _monitor = process.monitor(pid)
      let _timer =
        albedo_clock.send_after(
          self,
          state.worker_timeout_ms * 5 / 2,
          WorkerTimedOut(pid),
        )
      State(..state, enumerating: Some(pid))
    }
    schedule.Poll(key) ->
      case dict.get(state.watched, key) {
        Error(Nil) -> finished(state, key, True, False, now, settings)
        Ok(watched) -> {
          let fetch = state.fetch
          let database = state.database
          let home = state.home
          let attempt = quota_metrics.Attempt(key, now, metrics.timer())
          let pid =
            process.spawn_unlinked(fn() {
              let #(failed, busy, outcome) = run(fetch, database, watched, home)
              process.send(self, Polled(process.self(), failed, busy, outcome))
            })
          let worker = PollWorker(process.monitor(pid), attempt)
          let _timer =
            albedo_clock.send_after(
              self,
              state.worker_timeout_ms,
              WorkerTimedOut(pid),
            )
          State(..state, polls: dict.insert(state.polls, pid, worker))
        }
      }
  }
}

/// Replace the timer as deadlines change; generations ignore already-delivered
/// ticks.
fn retick(state: State, settings: Settings) -> actor.Next(State, Message) {
  let _cancelled = option.map(state.timer, process.cancel_timer)
  let generation = state.generation + 1
  let delay =
    next_delay(
      settings,
      albedo_clock.system_ms(),
      state.schedule.last_enumerated,
      state.schedule.discovery != schedule.Idle,
      list.map(dict.values(state.schedule.slots), fn(slot) {
        #(slot.next_due, slot.polling)
      }),
    )
  let timer = albedo_clock.send_after(state.self, delay, Due(generation))
  actor.continue(State(..state, timer: Some(timer), generation: generation))
}

/// In-flight work has its own deadline, not an overdue idle-poll deadline:
/// upstream's `quota_schedule.delay` over the idle accounts, with discovery
/// counted from now while one runs.
pub fn next_delay(
  config: Settings,
  now: Int,
  last_enumerated: Int,
  enumerating: Bool,
  accounts: List(#(Int, Bool)),
) -> Int {
  let idle =
    list.filter(accounts, fn(account) { !account.1 })
    |> list.index_map(fn(account, index) {
      #(int.to_string(index), schedule.Slot(account.0, 0, False, True))
    })
    |> dict.from_list
  let last_enumerated = case enumerating {
    True -> now
    False -> last_enumerated
  }
  schedule.delay(
    schedule.Schedule(idle, schedule.Idle, last_enumerated),
    config,
    now,
  )
}

/// Seconds until an account's next poll; see `quota_schedule.wait_seconds`.
pub fn wait_seconds(settings: Settings, failures: Int, busy: Bool) -> Int {
  schedule.wait_seconds(settings, failures, busy)
}

/// One poll of one account, off the poller: whatever comes back is recorded
/// exactly as it came, then the account's source heals from the report, and
/// the schedule hears whether it failed and whether the account is busy.
fn run(
  fetch: Fetch,
  database: store.Store,
  watched: Watched,
  home: String,
) -> #(Bool, Bool, quota_metrics.Outcome) {
  let target = watched.target
  let now = albedo_clock.system_ms()
  let fetched =
    albedo_protect.attempt(fn() {
      network_context.routed(watched.service, fn() {
        case watched.fetch {
          Some(own) -> own(target.credential)
          None -> fetch(target.provider, target.credential, now)
        }
      })
    })
    |> result.unwrap(Error("quota feed worker crashed"))
  case fetched {
    Ok(report) -> {
      record(database, target, report.plan, report.limits, report.error, now)
      watched.heal(home, target.label, report.limits)
      #(
        report.error != None,
        is_busy(report, now),
        quota_metrics.report(report, now),
      )
    }
    Error(message) -> {
      record(database, target, None, [], Some(message), now)
      #(True, False, quota_metrics.DriverError)
    }
  }
}

fn is_busy(report: Report, now: Int) -> Bool {
  list.any(report.limits, fn(limit) {
    case limit.used_percent {
      Some(used) if used >=. 80.0 -> True
      _ ->
        case limit.resets_at {
          Some(resets_at) ->
            resets_at > now && resets_at - now <= 15 * 60 * 1000
          None -> False
        }
    }
  })
}

// ---- the readings -------------------------------------------------------

/// The table, before any session or poller starts.
pub fn initialise(database: store.Store) -> Result(Nil, String) {
  store.query(database, fn(db) {
    store.transaction(db, fn() { quota_sql.create_quota_samples(db: db) })
  })
}

/// Only readings: one row per limit the report carried, or one row carrying
/// the report's error when it carried none.
pub fn record(
  database: store.Store,
  target: Target,
  plan: Option(String),
  limits: List(Limit),
  error: Option(String),
  now: Int,
) -> Nil {
  let rows = case limits {
    [] -> [
      Row(
        target.label,
        target.provider,
        plan,
        "",
        "",
        None,
        None,
        None,
        None,
        None,
        "",
        error,
        now,
      ),
    ]
    _ ->
      list.map(limits, fn(limit) {
        Row(
          target.label,
          target.provider,
          plan,
          limit.id,
          limit.label,
          limit.used_percent,
          limit.window_label,
          limit.window_seconds,
          limit.resets_at,
          limit.scope,
          limit.status,
          error,
          now,
        )
      })
  }
  let outcome =
    store.query(database, fn(db) {
      store.transaction(db, fn() { list.try_each(rows, insert(db, _)) })
    })
  case outcome {
    Ok(_) -> Nil
    Error(message) -> log.warning("quota sample write failed: " <> message)
  }
}

type Row {
  Row(
    account: String,
    provider: String,
    plan: Option(String),
    limit_id: String,
    label: String,
    used_percent: Option(Float),
    window_label: Option(String),
    window_seconds: Option(Int),
    resets_at: Option(Int),
    scope: Option(String),
    status: String,
    error: Option(String),
    observed_at: Int,
  )
}

fn insert(db: sqlight.Connection, row: Row) -> Result(Nil, String) {
  quota_sql.insert(
    db: db,
    account: row.account,
    provider: row.provider,
    plan: row.plan,
    limit_id: row.limit_id,
    label: row.label,
    used_percent: row.used_percent,
    window_label: row.window_label,
    window_seconds: row.window_seconds,
    resets_at: row.resets_at,
    scope: row.scope,
    status: row.status,
    error: row.error,
    observed_at: row.observed_at,
  )
}

/// Only the newest complete report per account/provider is current. Failed polls
/// replace current windows too; historical readings remain available via history.
pub fn latest(
  database: store.Store,
) -> Result(List(wire.QuotaObservation), String) {
  store.reading(database, quota_sql.latest)
  |> result.map(list.map(_, observation))
}

/// A stored reading as clients read it: what the feed reported, with a long
/// error cut to what the contract allows.
fn observation(row: quota_sql.SampleRow) -> wire.QuotaObservation {
  wire.QuotaObservation(
    sequence: row.id,
    provider: row.provider,
    account_id: row.account,
    limit_id: row.limit_id,
    label: row.label,
    plan: row.plan,
    used_percent: row.used_percent,
    window_label: row.window_label,
    window_seconds: row.window_seconds,
    resets_at: option.map(row.resets_at, albedo_clock.format_rfc3339),
    scope: row.scope,
    status: row.status,
    source: row.source,
    error: option.map(row.error, fn(detail) {
      common.SafeReason(
        code: "quota_failed",
        detail: scalars.take(detail, 4096),
      )
    }),
    observed_at: albedo_clock.format_rfc3339(row.observed_at),
  )
}

pub type Filter {
  Everything
  Trail(provider: String, account: String, limit: String, since: Option(Int))
}

/// The history filter a request's parameters name: every reading, or one
/// account's limit when provider, account and limit all are given, from
/// `quota_since` when that is given too. Anything else is refused.
pub fn filter_from(
  parameters: List(#(String, String)),
) -> Result(Filter, String) {
  case
    list.key_find(parameters, "quota_provider"),
    list.key_find(parameters, "quota_account"),
    list.key_find(parameters, "quota_limit"),
    list.key_find(parameters, "quota_since")
  {
    Ok(provider), Ok(account), Ok(limit_id), Ok(since) ->
      case albedo_clock.parse_rfc3339(since) {
        Ok(since_ms) -> Ok(Trail(provider, account, limit_id, Some(since_ms)))
        Error(_) -> Error("invalid quota_since")
      }
    Ok(provider), Ok(account), Ok(limit_id), Error(_) ->
      Ok(Trail(provider, account, limit_id, None))
    Error(_), Error(_), Error(_), Error(_) -> Ok(Everything)
    Error(_), Error(_), Error(_), Ok(_) ->
      Error(
        "quota_since requires quota_provider, quota_account, and quota_limit",
      )
    _, _, _, _ ->
      Error(
        "quota_provider, quota_account, and quota_limit must all be provided together",
      )
  }
}

/// Readings newest-first with id keyset paging: `before` 0 starts at the
/// newest, any other value continues after that sequence.
pub fn history(
  database: store.Store,
  filter: Filter,
  before: Int,
  limit: Int,
) -> Result(List(wire.QuotaObservation), String) {
  let predicates = case filter {
    Everything -> []
    Trail(provider, account, limit_id, since) -> {
      let trail = #(quota_sql.trail_filter, [
        sqlight.text(account),
        sqlight.text(provider),
        sqlight.text(limit_id),
      ])
      case since {
        None -> [trail]
        Some(ms) -> [trail, #(quota_sql.since_filter, [sqlight.int(ms)])]
      }
    }
  }
  let predicates = case before > 0 {
    True -> [#(quota_sql.before_filter, [sqlight.int(before)]), ..predicates]
    False -> predicates
  }
  store.reading(database, quota_sql.history(
    db: _,
    predicates:,
    page_size: limit,
  ))
  |> result.map(list.map(_, observation))
}

fn key_of(target: Target) -> String {
  target.provider <> "/" <> target.label
}
