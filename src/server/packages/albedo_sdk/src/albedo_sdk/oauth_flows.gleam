//// The provider sign-in service. The host creates one `Service`, starts it,
//// and passes it to whatever starts, reads, answers, or cancels a sign-in.
//// Nothing finds the service by name.
////
//// One owner process serializes admission, input, cancellation, and
//// completion. Each sign-in runs in a flow process that owns its loopback
//// callback listener and asks the owner to store its credential. The owner
//// keeps durable records in `oauth-logins.json` under the settings lock:
//// only a keyed digest of the submitted intent and safe flow metadata,
//// never submitted values. A restart keeps the records but not the flows.

import albedo_bytes/digest
import albedo_bytes/ids
import albedo_clock
import albedo_file
import albedo_file/info as file_info
import albedo_json
import albedo_oauth/listener
import albedo_process
import albedo_process/local
import albedo_protect
import albedo_sdk/auth_accounts
import albedo_sdk/credential_store
import albedo_sdk/editor_mcp
import albedo_sdk/http_api
import albedo_sdk/log
import albedo_sdk/network
import albedo_sdk/network_context
import albedo_sdk/oauth.{type Account, type Keep, type Login}
import albedo_sdk/oauth_answer
import albedo_sdk/oauth_confirmation
import albedo_sdk/oauth_page
import albedo_sdk/settings_store
import albedo_web/etag
import gleam/bit_array
import gleam/bool
import gleam/crypto
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/atom.{type Atom}
import gleam/erlang/process.{type Pid, type Subject}
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/otp/actor
import gleam/result
import gleam/string

/// How long a sign-in waits for the browser or a pasted code.
const flow_timeout_ms = 300_000

/// What the browser shows when a sign-in's redirect reaches the listener.
fn pages() -> listener.Pages {
  listener.Pages(
    title: "albedo",
    completed: listener.Html(oauth_page.completed()),
    failed: listener.Html(oauth_page.failed()),
  )
}

/// How long a caller waits for the owner, which may be queued behind
/// durable writes on a slow disk.
const call_ms = 60_000

/// How long a finished sign-in stays readable.
const retain_ms = 900_000

/// How long the owner waits for a new flow to publish its url.
const start_ms = 10_000

/// The most sign-ins that may be active at once.
const capacity = 8

/// A failure as `#(HTTP status, code, detail)`.
pub type Failure =
  #(Int, String, String)

/// The handle to one running sign-in service.
pub opaque type Service {
  Service(owner: Subject(Message))
}

/// Start a sign-in service, linked to the caller. The host starts one and
/// passes the handle to its consumers. A failed request keeps the current flows.
pub fn start() -> Result(Service, actor.StartError) {
  actor.new_with_initialiser(5000, fn(owner) {
    let selector =
      process.new_selector()
      |> process.select(owner)
      |> process.select_monitors(Stopped)
      |> process.select_other(fn(_) { Ignored })
    actor.initialised(Owner(owner, dict.new()))
    |> actor.selecting(selector)
    |> actor.returning(Service(owner))
    |> Ok
  })
  |> actor.on_message(handle)
  |> actor.start
  |> result.map(fn(started) { started.data })
}

/// How a sign-in started: `Browser` opens the authorization page and waits
/// for its redirect, `Manual` shows it and waits for what the person pastes,
/// which may be the code alone. Both take a pasted redirect address.
pub type Flow {
  Browser
  Manual
}

/// Start sign-in `id` for `provider`, or return the one already started for
/// the same intent. Its JSON and the log name it as `shown`, which a resolver
/// sets when `provider` holds a secret. `login` is the provider's
/// declaration, `None` when no extension names it. `keep` stores the
/// credential when the login's resolver supplies one. `first_profile` names
/// the model and protocol of the profile a model sign-in creates when no
/// profile uses its extension (see `auth_accounts.joined`); the flow asks it
/// outside the settings lock, and only then. Returns whether it was created, and its JSON.
pub fn start_identified(
  service: Service,
  home: String,
  id: String,
  provider: String,
  shown: String,
  login: Option(Login),
  keep: Option(Keep),
  intent: String,
  flow: Flow,
  first_profile: FirstProfile,
) -> Result(#(Bool, String), Failure) {
  call(service, Create(
    home,
    id,
    provider,
    shown,
    login,
    keep,
    intent,
    flow,
    first_profile,
    _,
  ))
}

/// The model and protocol a first profile of a sign-in's extension starts
/// with, `None` when there is none to offer.
pub type FirstProfile =
  fn() -> Option(#(String, String))

/// How a completed sign-in joins its service's profiles: not at all (a
/// service sign-in, or one a resolver keeps), or as a model sign-in with the
/// first profile to create when no profile uses the extension.
type Join {
  NoJoin
  Joins(first: Option(#(String, String)))
}

/// Whether sign-in `id` for `intent` was started already, with the refusals
/// `start_identified` would give it. A caller that resolves its login over
/// the network asks first, and passes no login for a started one.
pub fn has_started(
  home: String,
  id: String,
  intent: String,
) -> Result(Bool, Failure) {
  locked(home, fn() {
    use all <- result.try(records(home))
    use current <- result.try(prune(all))
    use digest <- result.try(intent_digest(home, intent))
    admits(all, current, id, digest)
  })
}

/// Read sign-in `id` as JSON, describing its accounts through `logins`.
pub fn get_identified(
  service: Service,
  home: String,
  id: String,
  logins: List(Login),
) -> Result(String, Failure) {
  call(service, Read(home, id, logins, _))
}

/// Submit a pasted code or callback URL to sign-in `id`. `match` is the
/// flow ETag precondition. Returns the accepted flow's JSON, or a failure
/// for stale input.
pub fn input_identified(
  service: Service,
  home: String,
  id: String,
  match: String,
  text: String,
  logins: List(Login),
) -> Result(String, Failure) {
  call(service, Input(home, id, match, text, logins, _))
}

/// Show `identity` with the provider's `instructions` and wait until the
/// person types `confirm`, before a `Device` sign-in returns its credential.
/// Call it from the sign-in's own completion: nothing is stored unless it
/// returns `Ok`, and a cancelled or expired sign-in never confirms.
pub fn confirm(identity: String, instructions: String) -> Result(Nil, String) {
  case flow_context() {
    None -> Error("Confirmation requires a sign-in flow")
    Some(FlowContext(owner:, direct:, id:)) -> {
      let monitor = process.monitor(owner)
      let reply = process.new_subject()
      process.send(
        direct,
        Confirming(id, process.self(), identity, instructions, reply),
      )
      let answer =
        process.new_selector()
        |> process.select(reply)
        |> process.select_specific_monitor(monitor, fn(_) { Error(login_ended) })
        |> process.selector_receive(call_ms)
      process.demonitor_process(monitor)
      oauth_confirmation.awaited(answer)
    }
  }
}

/// The sign-in a `Device` completion runs for, kept in its process.
type FlowContext {
  FlowContext(owner: Pid, direct: Subject(Message), id: String)
}

fn flow_context() -> Option(FlowContext) {
  local.get(flow_key())
}

fn flow_key() -> local.Key(String, FlowContext) {
  local.key("albedo_oauth_flow", "context")
}

/// Cancel sign-in `id` and return its JSON.
pub fn cancel_identified(
  service: Service,
  home: String,
  id: String,
  logins: List(Login),
) -> Result(String, Failure) {
  call(service, Cancel(home, id, logins, _))
}

pub opaque type Message {
  Create(
    home: String,
    id: String,
    provider: String,
    shown: String,
    login: Option(Login),
    keep: Option(Keep),
    intent: String,
    flow: Flow,
    first_profile: FirstProfile,
    reply: Subject(Result(#(Bool, String), Failure)),
  )
  Read(
    home: String,
    id: String,
    logins: List(Login),
    reply: Subject(Result(String, Failure)),
  )
  Input(
    home: String,
    id: String,
    match: String,
    text: String,
    logins: List(Login),
    reply: Subject(Result(String, Failure)),
  )
  Cancel(
    home: String,
    id: String,
    logins: List(Login),
    reply: Subject(Result(String, Failure)),
  )
  /// A flow's credential, to commit with its completion.
  Store(
    id: String,
    home: String,
    store: String,
    credential: Dict(String, Dynamic),
    account: fn(Dynamic) -> Account,
    keep: Option(Keep),
    join: Join,
    reply: Subject(Result(String, Failure)),
  )
  /// A flow's terminal outcome. The flow waits for the reply, so a read
  /// never mistakes mailbox delay for a sign-in that stopped.
  Settled(id: String, status: Status, reply: Subject(Nil))
  Progressed(id: String, status: Status)
  /// A flow's identity to confirm before its credential is kept.
  Confirming(
    id: String,
    flow: Pid,
    identity: String,
    instructions: String,
    reply: Subject(Result(Int, Failure)),
  )
  Forget(id: String)
  Stopped(process.Down)
  Ignored
}

/// What a flow reports about itself. A `Failed` reason is logged and
/// clients are told only that the authorization failed; a `Misdirected`
/// one is albedo's own words, shown as they are.
type Status {
  Waiting(String)
  Exchanging(String)
  Done(String)
  Failed(String)
  Misdirected(String)
}

/// How a new flow started, sent once to the owner.
type Started {
  /// The url to open, with the instructions a device flow shows.
  Ready(url: String, instructions: Option(String))
  /// The provider refused to authorize this attempt.
  Refused(String)
  StartFailed(String)
}

type Owner {
  Owner(direct: Subject(Message), flows: Dict(String, Active))
}

type Active {
  /// `confirmed` once the person typed `confirm` for a confirming record.
  Active(home: String, pid: Pid, record: Record, confirmed: Bool)
}

/// A sign-in's durable record in `oauth-logins.json`, a `0600` file. `shown`
/// is the provider clients and the log see; `provider` stays private. `url`
/// is the authorization link, which may name a server's full URL as its
/// `resource`: it is kept because a client polling the login must be able to
/// show it, and it is never logged.
type Record {
  Record(
    id: String,
    provider: String,
    shown: String,
    intent: String,
    url: Option(String),
    state: String,
    progress: String,
    instructions: String,
    expires: Int,
    account_ids: List(String),
    failure: Option(String),
    terminal_at: Option(Int),
    retain_until: Option(Int),
    /// Set while an identity awaits confirmation; it changes the ETag.
    confirmation: Option(String),
  )
}

// ---- callers ---------------------------------------------------------------

fn call(
  service: Service,
  message: fn(Subject(Result(a, Failure))) -> Message,
) -> Result(a, Failure) {
  let outcome = case process.subject_owner(service.owner) {
    Error(Nil) -> Error("sign-in service stopped")
    Ok(owner) -> {
      let reply = process.new_subject()
      // The owner serializes durable writes, so on a slow disk a request may
      // queue behind them. The bound only keeps a stuck owner from hanging it.
      let monitor = process.monitor(owner)
      process.send(service.owner, message(reply))
      let answer =
        process.new_selector()
        |> process.select_map(reply, Ok)
        |> process.select_specific_monitor(monitor, fn(_) {
          Error("sign-in service stopped")
        })
        |> process.selector_receive(call_ms)
      process.demonitor_process(monitor)
      case answer {
        Ok(answer) -> answer
        Error(Nil) -> Error("it did not answer within 60 s")
      }
    }
  }
  case outcome {
    Ok(result) -> result
    Error(reason) ->
      Error(#(
        503,
        "auth_unavailable",
        "Provider sign-in service is unavailable: " <> reason,
      ))
  }
}

// ---- owner -----------------------------------------------------------------

fn handle(owner: Owner, message: Message) -> actor.Next(Owner, Message) {
  let flows = case message {
    Create(
      home,
      id,
      provider,
      shown,
      login,
      keep,
      intent,
      flow,
      first_profile,
      reply,
    ) -> {
      use <- reply_with(owner, reply)
      create(
        owner,
        home,
        id,
        provider,
        shown,
        login,
        keep,
        intent,
        flow,
        first_profile,
      )
    }
    Read(home, id, logins, reply) -> {
      use <- reply_with(owner, reply)
      read_flow(owner, home, id, logins)
    }
    Input(home, id, match, text, logins, reply) -> {
      use <- reply_with(owner, reply)
      input(owner, home, id, match, text, logins)
    }
    Cancel(home, id, logins, reply) -> {
      use <- reply_with(owner, reply)
      cancel(owner, home, id, logins)
    }
    Store(id, home, store, credential, account, keep, join, reply) -> {
      use <- reply_with(owner, reply)
      store_credential(owner, id, home, store, credential, account, keep, join)
    }
    Settled(id, status, reply) -> {
      let flows = update(owner, id, status)
      process.send(reply, Nil)
      flows
    }
    Progressed(id, status) -> update(owner, id, status)
    Confirming(id, flow, identity, instructions, reply) -> {
      use <- reply_with(owner, reply)
      confirming(owner, id, flow, identity, instructions)
    }
    Forget(id) -> dict.delete(owner.flows, id)
    Stopped(process.ProcessDown(pid:, ..)) -> stopped(owner, pid)
    Stopped(process.PortDown(..)) | Ignored -> owner.flows
  }
  actor.continue(Owner(..owner, flows:))
}

fn reply_with(
  owner: Owner,
  reply: process.Subject(Result(a, Failure)),
  run: fn() -> Result(#(a, Dict(String, Active)), Failure),
) -> Dict(String, Active) {
  let #(answer, flows) = case run() {
    Ok(#(answer, next)) -> #(Ok(answer), next)
    Error(failure) -> #(Error(failure), owner.flows)
  }
  process.send(reply, answer)
  flows
}

fn read_flow(
  owner: Owner,
  home: String,
  id: String,
  logins: List(Login),
) -> Result(#(String, Dict(String, Active)), Failure) {
  use #(record, current) <- result.try(identified(owner, home, id))
  use encoded <- result.map(encode_login(home, record, logins))
  #(encoded, current)
}

const storage_unavailable = #(
  503,
  "auth_unavailable",
  "Provider sign-in storage is unavailable.",
)

fn ensure(
  condition: Bool,
  failure: Failure,
  next: fn() -> Result(a, Failure),
) -> Result(a, Failure) {
  use <- bool.guard(when: !condition, return: Error(failure))
  next()
}

/// A flow's next record after `status`. A terminal record never changes.
fn update(owner: Owner, id: String, status: Status) -> Dict(String, Active) {
  case dict.get(owner.flows, id) {
    Error(Nil) -> owner.flows
    Ok(active) -> update_active(owner, id, active, status)
  }
}

fn update_active(
  owner: Owner,
  id: String,
  active: Active,
  status: Status,
) -> Dict(String, Active) {
  let Active(home:, pid:, record:, ..) = active
  let next = case status {
    // Completion and credential publish share one commit.
    Done(_) -> record
    Failed(reason) -> {
      log_failure(record, reason)
      failed_record(owner, record, "Provider authorization failed.")
    }
    Misdirected(reason) -> {
      log_failure(record, reason)
      failed_record(owner, record, reason)
    }
    Waiting(text) ->
      Record(..record, state: "waiting", progress: bounded(text, 4096))
    Exchanging(text) ->
      Record(..record, state: "exchanging", progress: bounded(text, 4096))
  }
  use <- bool.guard(when: terminal(record), return: owner.flows)
  case persisted(home, id, next) {
    Ok(stored) -> dict.insert(owner.flows, id, Active(..active, record: stored))
    Error(Nil) -> {
      kill_flow(pid)
      owner.flows
    }
  }
}

/// Publish the identity a live flow asks the person to confirm, and answer
/// the time its sign-in has left.
fn confirming(
  owner: Owner,
  id: String,
  flow: Pid,
  identity: String,
  instructions: String,
) -> Result(#(Int, Dict(String, Active)), Failure) {
  use active <- result.try(
    dict.get(owner.flows, id) |> result.replace_error(login_ended),
  )
  use <- ensure(active.pid == flow && live(active.record), login_ended)
  let next =
    Record(
      ..active.record,
      state: "confirming",
      progress: bounded(identity, 1024),
      instructions: bounded(instructions, 1024),
      confirmation: Some(ids.random_hex(16)),
    )
  use stored <- result.map(
    persisted(active.home, id, next)
    |> result.replace_error(storage_unavailable),
  )
  #(
    stored.expires - albedo_clock.system_ms(),
    dict.insert(owner.flows, id, Active(..active, record: stored)),
  )
}

const login_ended = #(409, "login_ended", "Provider sign-in has ended.")

/// A sign-in that has neither settled nor expired.
fn live(record: Record) -> Bool {
  !terminal(record) && record.expires > albedo_clock.system_ms()
}

fn stopped(owner: Owner, pid: Pid) -> Dict(String, Active) {
  dict.map_values(owner.flows, fn(id, active) {
    case active.pid == pid && !terminal(active.record) {
      False -> active
      True -> {
        let next =
          failed_record(owner, active.record, "Provider sign-in stopped.")
        case persisted(active.home, id, next) {
          Ok(stored) -> Active(..active, record: stored)
          Error(Nil) -> active
        }
      }
    }
  })
}

type Admission {
  Existing
  New(record: Record, login: Login)
}

/// Whether sign-in `id` exists for the intent `digest`, True, or may start,
/// False: the identity is fresh and unused and fewer than `capacity` are
/// active.
fn admits(
  all: Dict(String, Dynamic),
  current: Dict(String, Dynamic),
  id: String,
  digest: String,
) -> Result(Bool, Failure) {
  case dict.get(current, id) {
    Ok(stored) -> {
      use stored <- result.try(decode_record(stored))
      use <- ensure(stored.intent == digest, #(
        409,
        "id_conflict",
        "Login identity has another intent.",
      ))
      Ok(True)
    }
    Error(Nil) -> {
      use <- fresh_identity(id)
      use <- ensure(!dict.has_key(all, id), identity_expired)
      use active <- result.try(active_count(current))
      use <- ensure(active < capacity, #(
        429,
        "login_capacity",
        "Too many provider sign-ins are active.",
      ))
      Ok(False)
    }
  }
}

fn create(
  owner: Owner,
  home: String,
  id: String,
  provider: String,
  shown: String,
  login: Option(Login),
  keep: Option(Keep),
  intent: String,
  flow: Flow,
  first_profile: FirstProfile,
) -> Result(#(#(Bool, String), Dict(String, Active)), Failure) {
  use admission <- result.try(
    locked(home, fn() {
      use all <- result.try(records(home))
      use current <- result.try(prune(all))
      use digest <- result.try(intent_digest(home, intent))
      use existing <- result.try(admits(all, current, id, digest))
      use <- bool.guard(when: existing, return: Ok(Existing))
      let unknown = #(400, "provider_unknown", "Unknown sign-in provider.")
      use login <- result.try(option.to_result(login, unknown))
      use <- ensure(login.provider == provider, unknown)
      let record =
        Record(
          id:,
          provider:,
          shown:,
          intent: digest,
          url: None,
          state: "waiting",
          progress: "Waiting for authorization.",
          instructions: "Paste the callback URL if the browser cannot reach the daemon.",
          expires: albedo_clock.system_ms() + flow_timeout_ms,
          account_ids: [],
          failure: None,
          terminal_at: None,
          retain_until: None,
          confirmation: None,
        )
      write_records(home, dict.insert(current, id, encode_record(record)))
      |> result.replace(New(record, login))
    }),
  )
  case admission {
    Existing -> {
      let logins = option.map(login, fn(login) { [login] }) |> option.unwrap([])
      use #(record, flows) <- result.try(identified(owner, home, id))
      use encoded <- result.map(encode_login(home, record, logins))
      #(#(False, encoded), flows)
    }
    New(record, login) ->
      start_new_flow(
        owner,
        home,
        id,
        provider,
        record,
        login,
        keep,
        flow,
        first_profile,
      )
  }
}

fn start_new_flow(
  owner: Owner,
  home: String,
  id: String,
  provider: String,
  record: Record,
  login: Login,
  keep: Option(Keep),
  flow: Flow,
  first_profile: FirstProfile,
) -> Result(#(#(Bool, String), Dict(String, Active)), Failure) {
  let ready = process.new_subject()
  let pid =
    spawn_flow(
      owner,
      home,
      id,
      provider,
      login,
      keep,
      flow,
      first_profile,
      ready,
    )
  process.monitor(pid)
  let started = await_started(owner, pid, record, ready)
  publish_started(owner, home, id, pid, started, login)
}

fn spawn_flow(
  owner: Owner,
  home: String,
  id: String,
  provider: String,
  login: Login,
  keep: Option(Keep),
  flow: Flow,
  first_profile: FirstProfile,
  ready: Subject(Started),
) -> Pid {
  let owner_pid = process.self()
  let save = fn(store, credential, account) {
    let join = flow_join(home, login, keep, first_profile, credential)
    store_with_owner(
      owner_pid,
      owner.direct,
      id,
      home,
      store,
      credential,
      account,
      keep,
      join,
    )
  }
  process.spawn_unlinked(fn() {
    start_flow_process(
      owner_pid,
      owner.direct,
      id,
      provider,
      login,
      flow,
      save,
      ready,
    )
  })
}

fn flow_join(
  home: String,
  login: Login,
  keep: Option(Keep),
  first_profile: FirstProfile,
  credential: Dict(String, Dynamic),
) -> Join {
  let lookup = case login.kind, keep {
    oauth.Model, None -> Some(first_profile)
    oauth.ModelWithCatalog(lookup), None ->
      Some(fn() { lookup(home, to_map(credential)) })
    _, _ -> None
  }
  case lookup {
    Some(lookup) -> {
      let config = credential_store.config(home) |> result.unwrap(dict.new())
      case profile_uses(config, login.provider) {
        True -> Joins(None)
        False -> Joins(lookup())
      }
    }
    None -> NoJoin
  }
}

/// The network service a sign-in for `provider` runs on: a configured MCP
/// server's and an ACP editor's MCP server's take the MCP route.
pub fn service(provider: String) -> network.Service {
  case provider {
    "mcp:" <> _ -> network.Mcp
    _ ->
      case string.starts_with(provider, editor_mcp.sign_in_prefix) {
        True -> network.Mcp
        False -> network.Extension(provider)
      }
  }
}

fn start_flow_process(
  owner_pid: Pid,
  direct: Subject(Message),
  id: String,
  provider: String,
  login: Login,
  flow: Flow,
  save: Save,
  ready: Subject(Started),
) -> Nil {
  case network.resolve(service(provider)) {
    Ok(route) ->
      network_context.with_route(route, fn() {
        run_flow(owner_pid, direct, id, login, flow, save, ready)
      })
    Error(reason) -> {
      process.send(ready, StartFailed(reason))
      report(owner_pid, direct, id, Failed(reason))
    }
  }
}

fn await_started(
  owner: Owner,
  pid: Pid,
  record: Record,
  ready: Subject(Started),
) -> Record {
  case process.receive(ready, start_ms) {
    Ok(Ready(url, instructions)) ->
      ready_record(owner, pid, record, url, instructions)
    Ok(Refused(reason)) ->
      finish(
        owner,
        Record(..record, state: "failed", failure: Some(bounded(reason, 4096))),
      )
    Ok(StartFailed(reason)) -> {
      let failure = case reason {
        "" -> "Provider sign-in did not start."
        reason -> bounded(reason, 4096)
      }
      finish(owner, Record(..record, state: "failed", failure: Some(failure)))
    }
    Error(Nil) -> {
      kill_flow(pid)
      finish(
        owner,
        Record(
          ..record,
          state: "failed",
          failure: Some("Provider sign-in did not start."),
        ),
      )
    }
  }
}

fn ready_record(
  owner: Owner,
  pid: Pid,
  record: Record,
  url: String,
  instructions: Option(String),
) -> Record {
  use <- bool.lazy_guard(when: string.code_unit_size(url) > 4096, return: fn() {
    kill_flow(pid)
    failed_record(owner, record, "Provider authorization URL is invalid.")
  })
  Record(..record, url: Some(url), instructions: case instructions {
    Some(text) -> bounded(text, 4096)
    None -> record.instructions
  })
}

fn publish_started(
  owner: Owner,
  home: String,
  id: String,
  pid: Pid,
  started: Record,
  login: Login,
) -> Result(#(#(Bool, String), Dict(String, Active)), Failure) {
  case persisted(home, id, started) {
    Error(Nil) -> {
      kill_flow(pid)
      Error(storage_unavailable)
    }
    Ok(published) ->
      case encode_login(home, published, [login]) {
        Ok(encoded) ->
          Ok(#(
            #(True, encoded),
            dict.insert(owner.flows, id, Active(home, pid, published, False)),
          ))
        // The flow runs and its record is saved, but the caller cannot
        // hear of it: stop the flow and settle the record, so it is
        // neither untracked nor left waiting on a flow nobody owns.
        Error(failure) -> {
          kill_flow(pid)
          let _settled =
            persisted(
              home,
              id,
              failed_record(
                owner,
                published,
                "Provider sign-in could not be described.",
              ),
            )
          Error(failure)
        }
      }
  }
}

/// Sign-in `id`'s current record, settled against the live flow: one past
/// its deadline expires, one whose flow stopped fails, and one no flow
/// serves fails as interrupted by a restart. A finished sign-in leaves the
/// live set.
fn identified(
  owner: Owner,
  home: String,
  id: String,
) -> Result(#(Record, Dict(String, Active)), Failure) {
  use record <- result.map(
    locked(home, fn() {
      use all <- result.try(records(home))
      case dict.get(all, id) {
        Error(Nil) -> {
          use <- fresh_identity(id)
          Error(#(404, "login_unknown", "Unknown provider sign-in."))
        }
        Ok(stored) -> {
          use stored <- result.try(decode_record(stored))
          settle_stored_record(owner, home, id, all, stored)
        }
      }
    }),
  )
  #(record, case terminal(record) {
    True -> dict.delete(owner.flows, id)
    False -> owner.flows
  })
}

fn settle_stored_record(
  owner: Owner,
  home: String,
  id: String,
  all: Dict(String, Dynamic),
  stored: Record,
) -> Result(Record, Failure) {
  case terminal(stored) {
    True -> retained_record(stored)
    False -> {
      let next = settle_active_record(owner, home, id, stored)
      case next == stored {
        True -> Ok(Nil)
        False -> write_records(home, dict.insert(all, id, encode_record(next)))
      }
      |> result.replace(next)
    }
  }
}

fn retained_record(stored: Record) -> Result(Record, Failure) {
  case stored.retain_until {
    Some(until) -> {
      use <- ensure(until > albedo_clock.system_ms(), identity_expired)
      Ok(stored)
    }
    None -> Error(storage_unavailable)
  }
}

fn settle_active_record(
  owner: Owner,
  home: String,
  id: String,
  stored: Record,
) -> Record {
  case dict.get(owner.flows, id) {
    Ok(Active(home: active_home, pid:, ..)) if active_home == home ->
      settle_live_flow(owner, pid, stored)
    _ ->
      finish(
        owner,
        Record(
          ..stored,
          state: "failed",
          failure: Some("daemon_restarted"),
          progress: "",
        ),
      )
  }
}

fn settle_live_flow(owner: Owner, pid: Pid, stored: Record) -> Record {
  use <- bool.lazy_guard(
    when: stored.expires <= albedo_clock.system_ms(),
    return: fn() {
      kill_flow(pid)
      finish(
        owner,
        Record(
          ..stored,
          state: "expired",
          failure: Some("Provider sign-in expired."),
          progress: "",
        ),
      )
    },
  )
  case process.is_alive(pid) {
    True -> stored
    False -> failed_record(owner, stored, "Provider sign-in stopped.")
  }
}

fn input(
  owner: Owner,
  home: String,
  id: String,
  match: String,
  text: String,
  logins: List(Login),
) -> Result(#(String, Dict(String, Active)), Failure) {
  use #(record, current) <- result.try(identified(owner, home, id))
  use value <- result.try(encode_login(home, record, logins))
  use <- ensure(match != "", #(
    428,
    "precondition_required",
    "If-Match is required",
  ))
  use <- ensure(match == etag.strong(value), #(
    412,
    "precondition_failed",
    "login flow changed",
  ))
  use confirmation <- result.try(oauth_confirmation.input_confirms(
    record.state,
    text,
  ))
  case dict.get(current, id), confirmation {
    Ok(active), False -> {
      oauth.send_input(active.pid, text)
      Ok(#(value, current))
    }
    Ok(active), True -> {
      use consumed <- result.try(persist(
        home,
        id,
        Record(..record, state: "exchanging"),
      ))
      oauth.send_input(active.pid, text)
      use encoded <- result.map(encode_login(home, consumed, logins))
      #(
        encoded,
        dict.insert(
          current,
          id,
          Active(..active, record: consumed, confirmed: True),
        ),
      )
    }
    Error(Nil), _ -> Error(storage_unavailable)
  }
}

fn cancel(
  owner: Owner,
  home: String,
  id: String,
  logins: List(Login),
) -> Result(#(String, Dict(String, Active)), Failure) {
  use #(record, current) <- result.try(identified(owner, home, id))
  case terminal(record) {
    True -> {
      use encoded <- result.map(encode_login(home, record, logins))
      #(encoded, current)
    }
    False -> {
      let cancelled =
        finish(
          owner,
          Record(..record, state: "cancelled", progress: "", failure: None),
        )
      use _ <- result.try(persist(home, id, cancelled))
      case dict.get(current, id) {
        Ok(active) -> kill_flow(active.pid)
        Error(Nil) -> Nil
      }
      use encoded <- result.map(encode_login(home, cancelled, logins))
      #(encoded, dict.delete(current, id))
    }
  }
}

/// Commit a flow's credential with its completion, in one settings group.
fn store_credential(
  owner: Owner,
  id: String,
  home: String,
  store: String,
  credential: Dict(String, Dynamic),
  account: fn(Dynamic) -> Account,
  keep: Option(Keep),
  join: Join,
) -> Result(#(String, Dict(String, Active)), Failure) {
  use active <- result.try(case dict.get(owner.flows, id) {
    Ok(active) if active.home == home -> Ok(active)
    _ -> Error(storage_unavailable)
  })
  use completed <- result.map(
    locked(home, fn() {
      use records <- result.try(records(home))
      use stored <- result.try(
        dict.get(records, id) |> result.replace_error(storage_unavailable),
      )
      use flow <- result.try(decode_record(stored))
      use <- ensure(live(flow), login_ended)
      use _ <- result.try(oauth_confirmation.ensure_confirmed(
        flow.confirmation,
        active.confirmed,
      ))
      let value = to_map(credential)
      use info <- result.try(auth_accounts.describe(account, value))
      let raw_id = info.id
      use <- ensure(raw_id != "", storage_unavailable)
      use creds <- result.try(
        settings_store.load(home, "creds.json")
        |> result.replace_error(storage_unavailable),
      )
      use #(public_id, next_creds) <- result.try(case keep {
        Some(keep) -> {
          use kept <- result.try(
            albedo_protect.attempt(fn() { keep(to_map(creds), value) })
            |> result.replace_error(storage_unavailable),
          )
          kept
          |> result.map(fn(next) { #(store, next) })
          |> result.map_error(fn(detail) {
            #(400, "invalid_credentials", detail)
          })
        }
        None ->
          auth_accounts.signed_in(
            to_map(creds),
            store,
            value,
            account,
            raw_id,
            flow.provider,
          )
      })
      // A new account joins its service's profiles in the same commit; a
      // sign-in again keeps the account's id and place.
      use config <- result.try(case join {
        NoJoin -> Ok(None)
        Joins(first) -> {
          use current <- result.try(
            settings_store.load(home, "config.json")
            |> result.replace_error(storage_unavailable),
          )
          let current = to_map(current)
          use saved <- result.try(
            settings_store.section(creds, "accounts")
            |> result.replace_error(storage_unavailable),
          )
          use updated <- result.map(auth_accounts.joined(
            current,
            known_account(saved, store, public_id),
            next_creds,
            store,
            flow.provider,
            public_id,
            first,
          ))
          case updated == current {
            True -> None
            False -> Some(updated)
          }
        }
      })
      let next =
        finish(
          owner,
          Record(
            ..flow,
            state: "complete",
            progress: "",
            failure: None,
            account_ids: [public_id],
          ),
        )
      settings_store.commit(
        home,
        dict.from_list([
          #("creds.json", next_creds),
          #(
            "oauth-logins.json",
            to_map(dict.insert(records, id, encode_record(next))),
          ),
          ..case config {
            Some(config) -> [#("config.json", config)]
            None -> []
          }
        ]),
      )
      |> result.replace_error(storage_unavailable)
      |> result.replace(next)
    }),
  )
  let public_id = list.first(completed.account_ids) |> result.unwrap("")
  #(
    public_id,
    dict.insert(owner.flows, id, Active(..active, record: completed)),
  )
}

// ---- one flow --------------------------------------------------------------

type Save =
  fn(String, Dict(String, Dynamic), fn(Dynamic) -> Account) ->
    Result(String, String)

fn run_flow(
  owner: Pid,
  direct: Subject(Message),
  id: String,
  login: Login,
  flow: Flow,
  save: Save,
  ready: Subject(Started),
) -> Nil {
  watch_owner(owner)
  local.put(flow_key(), FlowContext(owner:, direct:, id:))
  let settle = fn(status) { report(owner, direct, id, status) }
  case login.callback {
    oauth.Device(start) -> run_device_flow(login, save, settle, ready, start)
    oauth.Paste -> run_paste_flow(login, save, settle, ready)
    oauth.Callback(host:, port:, path:, fallbacks:) ->
      run_callback_flow(
        login,
        flow,
        save,
        settle,
        ready,
        host,
        port,
        path,
        fallbacks,
      )
  }
}

fn run_device_flow(
  login: Login,
  save: Save,
  settle: fn(Status) -> Nil,
  ready: Subject(Started),
  start: fn() ->
    Result(
      #(
        String,
        String,
        fn(fn(String) -> Nil) -> Result(Dict(String, Dynamic), String),
      ),
      String,
    ),
) -> Nil {
  case albedo_protect.attempt(start) {
    Ok(Ok(#(url, instructions, complete))) -> {
      process.send(ready, Ready(url, Some(instructions)))
      complete_with(login, save, settle, fn() {
        complete(fn(text) { settle(Waiting(text)) })
      })
    }
    Ok(Error(reason)) -> process.send(ready, StartFailed(reason))
    Error(crash) ->
      process.send(ready, StartFailed("sign-in failed: " <> crash))
  }
}

fn run_paste_flow(
  login: Login,
  save: Save,
  settle: fn(Status) -> Nil,
  ready: Subject(Started),
) -> Nil {
  let grant =
    oauth.Grant(
      redirect: "urn:ietf:wg:oauth:2.0:oob",
      state: ids.random_hex(16),
      verifier: "",
      challenge: "",
      issuer: None,
    )
  case albedo_protect.attempt(fn() { login.authorize(grant) }) {
    Ok(Ok(url)) -> paste_wait(login, save, settle, ready, grant, url)
    Ok(Error(reason)) -> process.send(ready, Refused(reason))
    Error(crash) ->
      process.send(ready, StartFailed("sign-in failed: " <> crash))
  }
}

fn paste_wait(
  login: Login,
  save: Save,
  settle: fn(Status) -> Nil,
  ready: Subject(Started),
  grant: oauth.Grant,
  url: String,
) -> Nil {
  process.send(
    ready,
    Ready(url, Some("Open the sign-in page and paste the code it shows.")),
  )
  let callbacks: Subject(Dict(String, String)) = process.new_subject()
  let timeout = process.new_subject()
  albedo_clock.send_after(timeout, flow_timeout_ms, TimedOut)
  case wait(grant.state, Manual, login.issuer, callbacks, timeout, settle) {
    Error(status) -> settle(status)
    Ok(#(code, issuer)) ->
      paste_exchange(login, save, settle, grant, code, issuer)
  }
}

fn paste_exchange(
  login: Login,
  save: Save,
  settle: fn(Status) -> Nil,
  grant: oauth.Grant,
  code: String,
  issuer: Option(String),
) -> Nil {
  settle(Exchanging("exchanging authorization code"))
  complete_with(login, save, settle, fn() {
    login.exchange(oauth.Grant(..grant, issuer:), code, fn(text) {
      settle(Exchanging(text))
    })
  })
}

fn run_callback_flow(
  login: Login,
  flow: Flow,
  save: Save,
  settle: fn(Status) -> Nil,
  ready: Subject(Started),
  host: String,
  port: Int,
  path: String,
  fallbacks: List(Int),
) -> Nil {
  let callbacks = process.new_subject()
  case
    listener.listen(host:, port:, fallbacks:, path:, pages: pages(), callbacks:)
  {
    Error(listener.ListenError(reason)) ->
      process.send(ready, StartFailed(unheard([port, ..fallbacks], reason)))
    Ok(open) -> {
      let verifier = digest.base64_url(crypto.strong_random_bytes(64))
      let grant =
        oauth.Grant(
          redirect: "http://"
            <> host
            <> ":"
            <> int.to_string(listener.port(open))
            <> path,
          state: ids.random_hex(16),
          verifier:,
          challenge: digest.base64_url(
            digest.sha256(bit_array.from_string(verifier)),
          ),
          issuer: None,
        )
      authorize_callback_flow(
        login,
        flow,
        save,
        settle,
        ready,
        open,
        callbacks,
        grant,
      )
    }
  }
}

/// Why no callback port could be opened. The person signing in may hold one
/// with another sign-in, so ports in use say how to free one.
fn unheard(ports: List(Int), reason: Atom) -> String {
  use <- bool.guard(
    reason != atom.create("eaddrinuse"),
    "Could not open a port for the sign-in's answer: "
      <> atom.to_string(reason)
      <> ".",
  )
  let named = string.join(list.map(ports, int.to_string), " and ")
  let #(subject, one) = case ports {
    [_] -> #("Port " <> named <> " is", "it")
    _ -> #("Ports " <> named <> " are", "one")
  }
  subject
  <> " in use on the machine running albedo. Finish or cancel the other sign-in, or close what is using "
  <> one
  <> ", then try again."
}

fn authorize_callback_flow(
  login: Login,
  flow: Flow,
  save: Save,
  settle: fn(Status) -> Nil,
  ready: Subject(Started),
  open: listener.Listener,
  callbacks: Subject(Dict(String, String)),
  grant: oauth.Grant,
) -> Nil {
  case login.authorize(grant) {
    Error(reason) -> {
      listener.close(open)
      process.send(ready, Refused(reason))
    }
    Ok(url) -> {
      process.send(ready, Ready(url, None))
      await_callback_flow(login, flow, save, settle, open, callbacks, grant)
    }
  }
}

fn await_callback_flow(
  login: Login,
  flow: Flow,
  save: Save,
  settle: fn(Status) -> Nil,
  open: listener.Listener,
  callbacks: Subject(Dict(String, String)),
  grant: oauth.Grant,
) -> Nil {
  let timeout = process.new_subject()
  albedo_clock.send_after(timeout, flow_timeout_ms, TimedOut)
  let outcome =
    wait(grant.state, flow, login.issuer, callbacks, timeout, settle)
  listener.close(open)
  case outcome {
    Error(status) -> settle(status)
    Ok(#(code, issuer)) -> {
      settle(Exchanging("exchanging authorization code"))
      complete_with(login, save, settle, fn() {
        login.exchange(oauth.Grant(..grant, issuer:), code, fn(text) {
          settle(Exchanging(text))
        })
      })
    }
  }
}

/// Run the step that yields the credential, then store it.
fn complete_with(
  login: Login,
  save: Save,
  settle: fn(Status) -> Nil,
  run: fn() -> Result(Dict(String, Dynamic), String),
) -> Nil {
  case albedo_protect.attempt(run) {
    Ok(Ok(credential)) ->
      case save(login.store, credential, login.account) {
        Ok(label) -> settle(Done(label))
        Error(reason) -> settle(Failed(reason))
      }
    Ok(Error(reason)) -> settle(Failed(reason))
    Error(crash) -> settle(Failed("sign-in failed: " <> crash))
  }
}

/// End the calling flow when the owner stops.
fn watch_owner(owner: Pid) -> Nil {
  let flow = process.self()
  process.spawn(fn() {
    let owner_monitor = process.monitor(owner)
    let flow_monitor = process.monitor(flow)
    let ended =
      process.new_selector()
      |> process.select_specific_monitor(owner_monitor, fn(_) { True })
      |> process.select_specific_monitor(flow_monitor, fn(_) { False })
      |> process.selector_receive_forever
    case ended {
      True -> albedo_process.unlink_and_kill(flow)
      False -> Nil
    }
  })
  Nil
}

fn kill_flow(pid: Pid) -> Nil {
  albedo_process.unlink_and_kill(pid)
}

fn report(
  owner: Pid,
  direct: Subject(Message),
  id: String,
  status: Status,
) -> Nil {
  case status {
    Done(_) | Failed(_) | Misdirected(_) -> {
      // Keep the flow alive until the owner has published its terminal fact.
      let monitor = process.monitor(owner)
      let reply = process.new_subject()
      process.send(direct, Settled(id, status, reply))
      process.new_selector()
      |> process.select(reply)
      |> process.select_specific_monitor(monitor, fn(_) { Nil })
      |> process.selector_receive_forever
      process.demonitor_process(monitor)
    }
    Waiting(_) | Exchanging(_) -> process.send(direct, Progressed(id, status))
  }
}

fn store_with_owner(
  owner: Pid,
  direct: Subject(Message),
  id: String,
  home: String,
  store: String,
  credential: Dict(String, Dynamic),
  account: fn(Dynamic) -> Account,
  keep: Option(Keep),
  join: Join,
) -> Result(String, String) {
  let monitor = process.monitor(owner)
  let reply = process.new_subject()
  process.send(
    direct,
    Store(id, home, store, credential, account, keep, join, reply),
  )
  let answer =
    process.new_selector()
    |> process.select_map(reply, fn(stored) {
      result.replace_error(stored, "Could not store provider account.")
    })
    |> process.select_specific_monitor(monitor, fn(_) {
      Error("Sign-in owner stopped.")
    })
    |> process.selector_receive(call_ms)
  process.demonitor_process(monitor)
  case answer {
    Ok(answer) -> answer
    Error(Nil) -> Error("Provider account storage timed out.")
  }
}

type Event {
  Callback(Dict(String, String))
  Pasted(String)
  TimedOut
}

/// The browser callback and a pasted code race; the first valid one wins.
/// Returns the code and the issuer the response named, or how the sign-in
/// ended.
fn wait(
  state: String,
  flow: Flow,
  issuer: Option(oauth.Issuer),
  callbacks: Subject(Dict(String, String)),
  timeout: Subject(Event),
  settle: fn(Status) -> Nil,
) -> Result(#(String, Option(String)), Status) {
  let event =
    process.new_selector()
    |> process.select_map(callbacks, Callback)
    |> process.select(timeout)
    |> oauth.select_input(Pasted)
    |> process.selector_receive_forever
  let answer = case event {
    Callback(query) -> oauth_answer.callback_answer(query, state, issuer)
    Pasted(text) ->
      oauth_answer.pasted_answer(text, state, issuer, flow == Manual)
    TimedOut -> oauth_answer.Ends("sign-in timed out waiting for the browser")
  }
  case answer {
    oauth_answer.Code(code, named) -> Ok(#(code, named))
    oauth_answer.Ends(reason) -> Error(Failed(reason))
    oauth_answer.Foreign ->
      Error(Misdirected("The answer came from another authorization server."))
    oauth_answer.Elsewhere ->
      wait(state, flow, issuer, callbacks, timeout, settle)
    oauth_answer.Again(reason) -> {
      settle(Waiting(reason))
      wait(state, flow, issuer, callbacks, timeout, settle)
    }
  }
}

// ---- records ---------------------------------------------------------------

fn terminal(record: Record) -> Bool {
  list.contains(["complete", "failed", "cancelled", "expired"], record.state)
}

fn failed_record(owner: Owner, record: Record, reason: String) -> Record {
  let expired = record.expires <= albedo_clock.system_ms()
  finish(
    owner,
    Record(
      ..record,
      state: case expired {
        True -> "expired"
        False -> "failed"
      },
      failure: Some(case expired {
        True -> "Provider sign-in expired."
        False -> reason
      }),
      progress: "",
    ),
  )
}

/// A terminal record, retained for a while and then dropped from the live set.
/// It keeps no authorization address or progress: nothing follows it once
/// the sign-in ended, and its query can name the resource.
fn finish(owner: Owner, record: Record) -> Record {
  albedo_clock.send_after(owner.direct, retain_ms, Forget(record.id))
  let now = albedo_clock.system_ms()
  Record(
    ..record,
    url: None,
    progress: "",
    terminal_at: Some(now),
    retain_until: Some(now + retain_ms),
  )
}

const identity_expired = #(
  410,
  "identity_expired",
  "Login identity has expired.",
)

/// A sign-in identity must be a current UUIDv7 no older than the retention.
fn fresh_identity(
  id: String,
  next: fn() -> Result(a, Failure),
) -> Result(a, Failure) {
  let now = albedo_clock.system_ms()
  case http_api.validate_id(id, now) {
    Ok(Nil) -> {
      // A UUIDv7's first 48 bits are its creation time in milliseconds.
      let created = case string.split(id, "-") {
        [low, high, ..] -> int.base_parse(low <> high, 16) |> result.unwrap(0)
        _ -> 0
      }
      use <- ensure(created >= now - retain_ms, identity_expired)
      next()
    }
    Error(http_api.IdentityExpired) -> Error(identity_expired)
    Error(http_api.IdentityInvalid) | Error(http_api.IdentityFuture) ->
      Error(#(
        400,
        "identity_invalid",
        "Login identity must be a current UUIDv7.",
      ))
  }
}

fn bounded(text: String, max: Int) -> String {
  string.to_utf_codepoints(text)
  |> list.take(max)
  |> string.from_utf_codepoints
}

/// Kept out of the API, which only says the sign-in failed.
fn log_failure(record: Record, reason: String) -> Nil {
  log.warning(
    "provider sign-in "
    <> record.id
    <> " ("
    <> record.shown
    <> ") failed: "
    <> json.to_string(json.string(reason)),
  )
}

fn decode_record(value: Dynamic) -> Result(Record, Failure) {
  decode.run(value, {
    use id <- decode.field("id", decode.string)
    use provider <- decode.field("provider", decode.string)
    use shown <- decode.optional_field("shown", provider, decode.string)
    use intent <- decode.field("intent", decode.string)
    use url <- decode.field("url", decode.optional(decode.string))
    use state <- decode.field("state", decode.string)
    use progress <- decode.field("progress", decode.string)
    use instructions <- decode.field("instructions", decode.string)
    use expires <- decode.field("expires", decode.int)
    use account_ids <- decode.field("account_ids", decode.list(decode.string))
    use failure <- decode.field("failure", decode.optional(decode.string))
    use terminal_at <- decode.optional_field(
      "terminal_at",
      None,
      decode.map(decode.int, Some),
    )
    use retain_until <- decode.optional_field(
      "retain_until",
      None,
      decode.map(decode.int, Some),
    )
    use confirmation <- decode.optional_field(
      "confirmation_revision",
      None,
      decode.map(decode.string, Some),
    )
    decode.success(Record(
      id:,
      provider:,
      shown:,
      intent:,
      url:,
      state:,
      progress:,
      instructions:,
      expires:,
      account_ids:,
      failure:,
      terminal_at:,
      retain_until:,
      confirmation:,
    ))
  })
  |> result.replace_error(storage_unavailable)
}

fn encode_record(record: Record) -> Dynamic {
  let optional = fn(value, encode) {
    option.map(value, encode) |> option.unwrap(null())
  }
  [
    #("id", dynamic.string(record.id)),
    #("provider", dynamic.string(record.provider)),
    #("shown", dynamic.string(record.shown)),
    #("intent", dynamic.string(record.intent)),
    #("url", optional(record.url, dynamic.string)),
    #("state", dynamic.string(record.state)),
    #("progress", dynamic.string(record.progress)),
    #("instructions", dynamic.string(record.instructions)),
    #("expires", dynamic.int(record.expires)),
    #("account_ids", dynamic.list(list.map(record.account_ids, dynamic.string))),
    #("failure", optional(record.failure, dynamic.string)),
  ]
  |> list.append(
    [
      #("terminal_at", record.terminal_at),
      #("retain_until", record.retain_until),
    ]
    |> list.filter_map(fn(field) {
      option.map(field.1, fn(value) { #(field.0, dynamic.int(value)) })
      |> option.to_result(Nil)
    }),
  )
  |> list.append(oauth_confirmation.field(record.confirmation))
  |> dict.from_list
  |> to_map
}

/// The sign-in as clients see it, with the saved accounts it created.
fn encode_login(
  home: String,
  record: Record,
  logins: List(Login),
) -> Result(String, Failure) {
  // A sign-in that created no saved account, such as an MCP server's, whose
  // id is its store key, reads no profiles, so a bad saved section cannot
  // fail it.
  use <- ensure(
    record.expires <= auth_accounts.last_rfc3339_ms,
    storage_unavailable,
  )
  use accounts <- result.map(case record.account_ids {
    [] -> Ok([])
    ids ->
      locked(home, fn() {
        use saved <- result.try(auth_accounts.saved_account_ids(home))
        case list.any(ids, list.contains(saved, _)) {
          True -> account_projection(home, logins)
          False -> Ok([])
        }
      })
  })
  let created =
    list.filter(accounts, fn(account) {
      case decode.run(account, decode.at(["id"], decode.string)) {
        Ok(id) -> list.contains(record.account_ids, id)
        Error(_) -> False
      }
    })
  let failure = case record.failure {
    Some(detail) ->
      to_map(
        dict.from_list([
          #("code", dynamic.string("sign_in_" <> record.state)),
          #("detail", dynamic.string(detail)),
        ]),
      )
    None -> null()
  }
  dict.from_list([
    #("id", dynamic.string(record.id)),
    #("provider", dynamic.string(record.shown)),
    #("url", option.map(record.url, dynamic.string) |> option.unwrap(null())),
    #("state", dynamic.string(record.state)),
    #("instructions", dynamic.string(record.instructions)),
    #("progress", dynamic.string(record.progress)),
    #("failure", failure),
    #("expires_at", dynamic.string(albedo_clock.format_rfc3339(record.expires))),
    #("accounts", dynamic.list(created)),
    ..oauth_confirmation.field(record.confirmation)
  ])
  |> to_map
  |> albedo_json.encode
}

fn null() -> Dynamic {
  atom.to_dynamic(atom.create("null"))
}

/// A string-keyed dict as the JSON object value the settings store encodes.
fn to_map(fields: Dict(String, Dynamic)) -> Dynamic {
  dict.to_list(fields)
  |> list.map(fn(field) { #(dynamic.string(field.0), field.1) })
  |> dynamic.properties
}

// ---- storage ---------------------------------------------------------------

fn locked(home: String, run: fn() -> Result(a, Failure)) -> Result(a, Failure) {
  settings_store.lock(home, run, fn(_) { Error(storage_unavailable) })
}

/// Every record in `oauth-logins.json`, keyed by sign-in id.
fn records(home: String) -> Result(Dict(String, Dynamic), Failure) {
  case private_bytes(home, "oauth-logins.json", 2_097_152) {
    Ok(None) -> Ok(dict.new())
    Ok(Some(bytes)) -> {
      use value <- result.try(
        albedo_json.decode(bytes) |> result.replace_error(storage_unavailable),
      )
      decode.run(value, decode.dict(decode.string, decode.dynamic))
      |> result.replace_error(storage_unavailable)
    }
    Error(_) -> Error(storage_unavailable)
  }
}

fn write_records(
  home: String,
  records: Dict(String, Dynamic),
) -> Result(Nil, Failure) {
  settings_store.commit(
    home,
    dict.from_list([#("oauth-logins.json", to_map(records))]),
  )
  |> result.replace_error(storage_unavailable)
}

/// Write `record` unless the stored one already finished. Recovery can
/// publish a committed terminal record before a failed caller observes it,
/// and a late progress or stop report cannot reverse that fact.
fn persist(
  home: String,
  id: String,
  record: Record,
) -> Result(Record, Failure) {
  locked(home, fn() {
    use all <- result.try(records(home))
    persist_into(home, id, record, all)
  })
}

fn persist_into(
  home: String,
  id: String,
  record: Record,
  all: Dict(String, Dynamic),
) -> Result(Record, Failure) {
  let write = fn() {
    write_records(home, dict.insert(all, id, encode_record(record)))
    |> result.replace(record)
  }
  case dict.get(all, id) {
    Error(_) -> write()
    Ok(value) -> {
      use stored <- result.try(decode_record(value))
      use <- bool.guard(terminal(stored), Ok(stored))
      write()
    }
  }
}

/// `persist`'s record, or an error when the login file is unavailable.
fn persisted(home: String, id: String, record: Record) -> Result(Record, Nil) {
  persist(home, id, record) |> result.replace_error(Nil)
}

/// Drop finished records past their retention.
fn prune(
  records: Dict(String, Dynamic),
) -> Result(Dict(String, Dynamic), Failure) {
  let now = albedo_clock.system_ms()
  dict.to_list(records)
  |> list.try_map(fn(entry) {
    use #(finished, retain_until) <- result.map(retention(entry.1))
    #(entry, !finished || retain_until > now)
  })
  |> result.map(fn(entries) {
    list.filter_map(entries, fn(entry) {
      case entry.1 {
        True -> Ok(entry.0)
        False -> Error(Nil)
      }
    })
    |> dict.from_list
  })
}

fn active_count(records: Dict(String, Dynamic)) -> Result(Int, Failure) {
  dict.values(records)
  |> list.try_map(retention)
  |> result.map(list.count(_, fn(entry) { !entry.0 }))
}

/// Whether a stored record finished, and until when it is retained.
fn retention(value: Dynamic) -> Result(#(Bool, Int), Failure) {
  use state <- result.try(
    decode.run(value, decode.at(["state"], decode.string))
    |> result.replace_error(storage_unavailable),
  )
  case list.contains(["complete", "failed", "cancelled", "expired"], state) {
    False -> Ok(#(False, 0))
    True ->
      decode.run(value, decode.at(["retain_until"], decode.int))
      |> result.map(fn(until) { #(True, until) })
      |> result.replace_error(storage_unavailable)
  }
}

/// The keyed digest of a submitted intent. Its key is created on first use.
fn intent_digest(home: String, intent: String) -> Result(String, Failure) {
  let path = home <> "/.oauth-intent-key"
  use key <- result.map(case private_bytes(home, ".oauth-intent-key", 32) {
    Ok(None) -> {
      let key = crypto.strong_random_bytes(32)
      albedo_file.write_private_durable(path, key)
      |> result.replace(key)
      |> result.replace_error(storage_unavailable)
    }
    Ok(Some(key)) ->
      case bit_array.byte_size(key) == 32 {
        True -> Ok(key)
        False -> Error(storage_unavailable)
      }
    Error(_) -> Error(storage_unavailable)
  })
  digest.hex(digest.hmac_sha256(bit_array.from_string(intent), key))
}

/// The bytes of `home/name`, at most `limit` of them, `None` when it does not
/// exist. It must be a regular file only its owner can read. The bytes come
/// from the descriptor `albedo_file.read_within` opened and checked against
/// the file it found, and the read stops one byte past `limit`, so a file
/// that grew or was replaced after its size was read is refused without
/// being read whole. A file that is not private reads as `NotRegular`.
@internal
pub fn private_bytes(
  home: String,
  name: String,
  limit: Int,
) -> Result(Option(BitArray), albedo_file.ContainedError) {
  case private_file(home <> "/" <> name) {
    Ok(None) -> Ok(None)
    Error(Nil) -> Error(albedo_file.NotRegular)
    Ok(Some(_)) ->
      albedo_file.read_within(home, name, limit) |> result.map(Some)
  }
}

/// The size of `path` when it is a regular file only its owner can read,
/// `None` when it does not exist, and an error when it exists any other way.
fn private_file(path: String) -> Result(Option(Int), Nil) {
  case file_info.read_link(path) {
    Error(file_info.Missing) -> Ok(None)
    Error(file_info.Unreadable(_)) -> Error(Nil)
    Ok(info) ->
      case
        info.kind == file_info.Regular && int.bitwise_and(info.mode, 0o077) == 0
      {
        True -> Ok(Some(info.size))
        False -> Error(Nil)
      }
  }
}

// ---- natives ---------------------------------------------------------------

/// Whether `creds` already holds the account with public ID `id` under
/// `store`.
fn known_account(
  saved: credential_store.Object,
  store: String,
  id: String,
) -> Bool {
  credential_store.values(saved, store)
  |> list.any(fn(value) {
    credential_store.text(value, "_albedo_account_id") == Ok(id)
  })
}

/// Whether a profile already uses this extension in the supplied settings.
fn profile_uses(config: credential_store.Object, extension: String) -> Bool {
  case dict.get(config, "providers") |> result.try(credential_store.object) {
    Ok(profiles) ->
      dict.values(profiles)
      |> list.any(fn(profile) {
        decode.run(
          profile,
          decode.optional_field(
            "extension",
            "openai",
            decode.string,
            decode.success,
          ),
        )
        == Ok(extension)
      })
    Error(_) -> False
  }
}

fn account_projection(
  home: String,
  logins: List(Login),
) -> Result(List(Dynamic), Failure) {
  auth_accounts.saved_accounts(home, logins)
}
