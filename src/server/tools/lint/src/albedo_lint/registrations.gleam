//// Process-wide registration facilities, and the reviewed uses of them across
//// the daemon (`apps/albedo/src`), SDK, extension, and workspace package code
//// (robot-docs/extensions.md, "SDK imports and native bindings"). SDK,
//// extension, and library code must not find a process, handler, or callback
//// that carries daemon or extension behavior through a registered name,
//// registry key, persistent term, or named table. It receives a capability in
//// a context instead. Caches, single-flight claims, subscriptions, locks, and
//// plain VM-wide settings may stay process-wide, and so may the fresh name an
//// opaque handle uses to reach its supervised process. Daemon-owned services
//// and host dispatch tables under `apps/albedo/src` are reviewed under
//// `DaemonService`.
////
//// Both the `albedo_process_registration` glinter rule and the Erlang source
//// check (`albedo-lint --erlang-registrations`) read this allow-list. Add an
//// entry only after review.

import albedo_lint/layout
import gleam/list

/// Why a reviewed use may stay process-wide.
pub type Reason {
  /// Remembers data so later callers skip work.
  Cache
  /// Lets one caller run a job while the others wait or skip.
  SingleFlight
  /// Wakes the processes that subscribed to a key.
  Subscriptions
  /// Serializes callers.
  Lock
  /// A plain value set once for the whole VM, such as a test's timer scale.
  /// It holds data, never a process, a handler, or a callback.
  Setting
  /// A fresh name from `process.new_name` that an opaque handle holds, so a
  /// supervised process keeps its address across restarts. The handle is the
  /// application interface. It does not isolate the process: the name is a
  /// registered atom, and any Erlang code can still find it in `registered()`.
  HandleName
  /// The module that implements a facility these checks flag at each use,
  /// such as `albedo_process/registry` creating the table a caller names. The
  /// use is reviewed where it happens.
  Facility
  /// A daemon-owned singleton service or host dispatch table under
  /// `apps/albedo/src`, such as the session actor table or host command
  /// dispatch. Never use this for SDK, extension, or library packages.
  DaemonService
}

/// One reviewed use: a call or binding of `target` in the file at `path`.
/// `target` is `module:function` for Erlang calls and bindings, and
/// `gleam/module.function` for Gleam APIs.
pub type Allowed {
  Allowed(path: String, target: String, reason: Reason, why: String)
}

const sdk = "packages/albedo_sdk/src/albedo_sdk/"

const discord_manager = "extensions/discord/src/albedo_ext_discord/manager.gleam"

const honcho_worker = "extensions/honcho/src/albedo_ext_honcho/worker.gleam"

const imagegen_calls = "extensions/imagegen/src/albedo_ext_imagegen/calls.gleam"

const photon_manager = "extensions/photon/src/albedo_ext_photon/manager.gleam"

const clock = "packages/albedo_clock/src/albedo_clock.gleam"

const memo = "packages/albedo_process/src/albedo_process/memo.gleam"

const lock = "packages/albedo_process/src/albedo_process/lock.gleam"

const once = "packages/albedo_process/src/albedo_process/once.gleam"

const pinned = "packages/albedo_process/src/albedo_process/pinned.gleam"

const subscriptions =
  "packages/albedo_process/src/albedo_process/subscriptions.gleam"

const registry = "packages/albedo_process/src/albedo_process/registry.gleam"

const process_table =
  "packages/albedo_process/src/albedo_process/internal/table.gleam"

const http_pool = "packages/albedo_http/src/albedo_http/pool.gleam"

const app = "apps/albedo/src/albedo/"

const acp_attachments = "apps/albedo/src/albedo/acp/acp_attachments.gleam"

const acp_bridge = "apps/albedo/src/albedo/acp_client/bridge.gleam"

const acp_enquiry = "apps/albedo/src/albedo/acp_client/enquiry.gleam"

const terminals = "apps/albedo/src/albedo/commands/terminals.gleam"

const kernel_driver = "apps/albedo/src/albedo/kernel/driver.gleam"

const kernel_native = "apps/albedo/src/albedo/kernel/native.gleam"

const signal_helper = "apps/albedo/src/albedo/kernel/signal_helper.gleam"

const boot_code = "apps/albedo/src/albedo/lifecycle/boot_code.gleam"

const standby_handover =
  "apps/albedo/src/albedo/lifecycle/standby_handover.gleam"

const bus_queues = "apps/albedo/src/albedo/observation/bus_queues.gleam"

const stalls = "apps/albedo/src/albedo/observation/stalls.gleam"

const admission = "apps/albedo/src/albedo/runtime/admission.gleam"

const runtime_shared = "apps/albedo/src/albedo/runtime/shared.gleam"

const session = "apps/albedo/src/albedo/session.gleam"

const command_state = "apps/albedo/src/albedo/session/command_state.gleam"

const session_registry = "apps/albedo/src/albedo/session/registry.gleam"

const session_control = "apps/albedo/src/albedo/session/session_control.gleam"

const storage_mail = "apps/albedo/src/albedo/storage/mail.gleam"

const forwarding = "apps/albedo/src/albedo/transfer/forwarding.gleam"

const moves = "apps/albedo/src/albedo/transfer/moves.gleam"

const transfer_files = "apps/albedo/src/albedo/transfer/transfer_files.gleam"

const workspace_ssh = "apps/albedo/src/albedo/workspace/ssh.gleam"

/// Reviewed uses that hand out no daemon or extension behavior.
const reviewed = [
  Allowed(
    "extensions/files/src/albedo_fff.erl",
    "gen_server:start",
    Cache,
    "albedo-suite: one daemon-owned FFF registry shares a worker per host across kernels",
  ),
  Allowed(
    "packages/albedo_sqlite/src/albedo_sqlite/marmot_script.gleam",
    "persistent_term:get",
    Setting,
    "fixed SQL overrides populated once by the isolated schema bootstrap VM",
  ),
  Allowed(
    "apps/albedo/src/albedo/runtime/albedo_runtime_admission.erl",
    "ets:lookup",
    Facility,
    "the admission pool reads its own unnamed ETS table inside a badarg guard",
  ),
  Allowed(
    honcho_worker,
    "gleam/otp/actor.named",
    HandleName,
    "the supervisor restarts the delivery worker under its fresh per-store name",
  ),
  Allowed(
    honcho_worker,
    "gleam/erlang/process.named_subject",
    HandleName,
    "published session callbacks wake the worker after supervisor restarts",
  ),
  Allowed(
    imagegen_calls,
    "gleam/otp/actor.named",
    HandleName,
    "the OneForAll supervisor restarts the imagegen admission gate under its fresh per-admission name",
  ),
  Allowed(
    imagegen_calls,
    "gleam/erlang/process.named_subject",
    HandleName,
    "the Admission handle and factory starter address the supervised gate across restarts",
  ),
  Allowed(
    imagegen_calls,
    "gleam/erlang/process.named",
    HandleName,
    "lease workers and gate_pid observe the gate's live pid to re-acquire session leases after a restart",
  ),
  Allowed(
    photon_manager,
    "gleam/otp/actor.named",
    HandleName,
    "registers the manager under its per-store handle's fresh name",
  ),
  Allowed(
    photon_manager,
    "gleam/erlang/process.named_subject",
    HandleName,
    "the Photon tool route captures the manager handle across supervisor restarts",
  ),
  Allowed(
    sdk
    <> "accounts.gleam",
    "albedo_process/registry.register",
    Cache,
    "rate-limit expiry times for accounts outside creds.json",
  ),
  Allowed(
    sdk
    <> "accounts.gleam",
    "albedo_process/registry.lookup",
    Cache,
    "rate-limit expiry times for accounts outside creds.json",
  ),
  Allowed(
    memo,
    "gleam/otp/actor.named",
    Cache,
    "memo's entry owner, started under the name albedo_process_memo on first use",
  ),
  Allowed(
    memo,
    "gleam/erlang/process.named",
    Cache,
    "memo checks whether its entry owner has started",
  ),
  Allowed(
    memo,
    "gleam/erlang/process.named_subject",
    Cache,
    "memo calls its entry owner by name",
  ),
  Allowed(
    lock,
    "erlang:register",
    Lock,
    "the lock owner registers as albedo_process_lock, so every caller finds the one owner of every key",
  ),
  Allowed(
    lock,
    "erlang:whereis",
    Lock,
    "a caller finds the lock owner, or starts it when there is none",
  ),
  Allowed(
    once,
    "ets:new",
    SingleFlight,
    "the claim table albedo_process_once, which holds the process running each claimed key",
  ),
  Allowed(
    subscriptions,
    "ets:new",
    Subscriptions,
    "the subscription table albedo_process_subscriptions, which holds the notifier that wakes each subscriber",
  ),
  Allowed(
    registry,
    "ets:new",
    Facility,
    "creates the table each registry names; every use of albedo_process/registry is reviewed where it is called",
  ),
  Allowed(
    http_pool,
    "gleam/erlang/process.register",
    Cache,
    "the connection pool registers as albedo_http_pool, so every request reuses one set of kept-alive connections",
  ),
  Allowed(
    http_pool,
    "gleam/erlang/process.named",
    Cache,
    "a request finds the connection pool, or starts it when there is none",
  ),
  Allowed(
    clock,
    "persistent_term:get",
    Setting,
    "every timer reads the VM's test time scale",
  ),
  Allowed(
    clock,
    "persistent_term:put",
    Setting,
    "set_scale gives the VM its test time scale",
  ),
  Allowed(
    clock,
    "persistent_term:erase",
    Setting,
    "set_scale restores real time",
  ),
  Allowed(
    sdk
    <> "model_lists.gleam",
    "albedo_process/registry.register",
    Cache,
    "fetched model lists and their fetch claims",
  ),
  Allowed(
    sdk
    <> "model_lists.gleam",
    "albedo_process/registry.lookup",
    Cache,
    "fetched model lists and their fetch claims",
  ),
  Allowed(
    pinned,
    "persistent_term:get",
    Cache,
    "pinned values derived from data, such as a parsed file revision",
  ),
  Allowed(
    pinned,
    "persistent_term:put",
    Cache,
    "pinned values derived from data, such as a parsed file revision",
  ),
  Allowed(
    pinned,
    "persistent_term:erase",
    Cache,
    "pinned drops a value its owner replaced",
  ),
  Allowed(
    discord_manager,
    "gleam/erlang/process.named",
    HandleName,
    "the manager handle's fresh name, its address across supervisor restarts",
  ),
  Allowed(
    discord_manager,
    "gleam/erlang/process.named_subject",
    HandleName,
    "the manager handle's fresh name, its address across supervisor restarts",
  ),
  Allowed(
    sdk
    <> "accounts.gleam",
    "ets:whereis",
    Cache,
    "checks whether the registry ETS table is available before cache reads",
  ),
  Allowed(
    discord_manager,
    "gleam/otp/actor.named",
    HandleName,
    "registers the manager under its handle's fresh name",
  ),
  Allowed(
    subscriptions,
    "ets:insert",
    Subscriptions,
    "inserts subscriber entries into albedo_process_subscriptions",
  ),
  Allowed(
    subscriptions,
    "ets:lookup",
    Subscriptions,
    "looks up subscriber entries in albedo_process_subscriptions",
  ),
  Allowed(
    registry,
    "ets:insert",
    Facility,
    "inserts keyed entries into a registry's named ETS table",
  ),
  Allowed(
    registry,
    "ets:lookup",
    Facility,
    "looks up keyed entries in a registry's named ETS table",
  ),
  Allowed(
    once,
    "ets:lookup",
    SingleFlight,
    "reads active claim entries from albedo_process_once",
  ),
  Allowed(
    process_table,
    "ets:whereis",
    Facility,
    "probes whether a named ETS facility table already exists before create",
  ),
  Allowed(
    acp_bridge,
    "albedo_process/registry.register",
    DaemonService,
    "registers the running turn that serves an agent conversation's python calls in albedo_acp_client_bridge",
  ),
  Allowed(
    acp_bridge,
    "albedo_process/registry.forget",
    DaemonService,
    "forgets a finished turn from albedo_acp_client_bridge",
  ),
  Allowed(
    acp_bridge,
    "albedo_process/registry.call_with",
    DaemonService,
    "runs a python call from the agent MCP route in the turn registered in albedo_acp_client_bridge",
  ),
  Allowed(
    acp_enquiry,
    "albedo_process/registry.register",
    DaemonService,
    "records how far asking a profile's agent what it offers got in albedo_acp_client_enquiries, for the setup form that follows it",
  ),
  Allowed(
    acp_enquiry,
    "albedo_process/registry.lookup",
    DaemonService,
    "reads an agent enquiry's progress and its asking process from albedo_acp_client_enquiries",
  ),
  Allowed(
    acp_enquiry,
    "ets:tab2list",
    DaemonService,
    "counts the agent enquiries still running in albedo_acp_client_enquiries to bound them",
  ),
  Allowed(
    acp_attachments,
    "gleam/erlang/process.named_subject",
    DaemonService,
    "reaches the daemon-lifetime ACP attachment actor across supervisor restarts",
  ),
  Allowed(
    acp_attachments,
    "gleam/otp/actor.named",
    DaemonService,
    "registers the ACP attachment actor under albedo_acp_attachments",
  ),
  Allowed(
    terminals,
    "gleam/erlang/process.named",
    DaemonService,
    "checks whether the daemon-lifetime terminal manager is running",
  ),
  Allowed(
    terminals,
    "gleam/erlang/process.named_subject",
    DaemonService,
    "reaches the daemon-lifetime terminal manager under albedo_terminals_manager",
  ),
  Allowed(
    terminals,
    "gleam/erlang/process.register",
    DaemonService,
    "registers the daemon-lifetime terminal manager under albedo_terminals_manager",
  ),
  Allowed(
    kernel_driver,
    "albedo_process/registry.register",
    Subscriptions,
    "registers job-fact change watchers in albedo_kernel_watch",
  ),
  Allowed(
    kernel_driver,
    "albedo_process/registry.forget",
    Subscriptions,
    "removes a dropped kernel's watcher from albedo_kernel_watch",
  ),
  Allowed(
    kernel_driver,
    "albedo_process/registry.call",
    Subscriptions,
    "notifies the watcher in albedo_kernel_watch when kernel job facts change",
  ),
  Allowed(
    kernel_driver,
    "ets:new",
    Cache,
    "creates a driver's unnamed observation cache table read without messaging the driver",
  ),
  Allowed(
    kernel_driver,
    "ets:insert",
    Cache,
    "publishes a driver's latest observation facts to its unnamed cache table",
  ),
  Allowed(
    kernel_driver,
    "ets:lookup",
    Cache,
    "reads a driver's latest observation facts from its unnamed cache table",
  ),
  Allowed(
    kernel_native,
    "erlang:whereis",
    Facility,
    "looks up the logger group leader and the registered kernel zygote process",
  ),
  Allowed(
    kernel_native,
    "erlang:register",
    Facility,
    "registers a kernel helper process under its fixed atom name",
  ),
  Allowed(
    signal_helper,
    "erlang:register",
    DaemonService,
    "registers the singleton termination helper port owner under albedo_signal_helper",
  ),
  Allowed(
    signal_helper,
    "erlang:whereis",
    DaemonService,
    "finds the running termination helper before starting a new one",
  ),
  Allowed(
    boot_code,
    "persistent_term:put",
    Setting,
    "records the boot code snapshot path, preload outcome ({albedo_code, preloaded} probed by e2e), and warmed modules once per VM",
  ),
  Allowed(
    boot_code,
    "persistent_term:get",
    Setting,
    "reads the boot code snapshot path recorded once at startup",
  ),
  Allowed(
    app
    <> "lifecycle/iroh.gleam",
    "gleam/otp/actor.named",
    HandleName,
    "registers the supervised iroh pairing actor under its fresh per-daemon name",
  ),
  Allowed(
    app
    <> "lifecycle/server.gleam",
    "gleam/erlang/process.named_subject",
    HandleName,
    "reaches the supervised session registry and iroh actors through their fresh names across restarts",
  ),
  Allowed(
    standby_handover,
    "gleam/erlang/process.register",
    DaemonService,
    "registers the standby stdout/stderr relay under albedo_standby_relay",
  ),
  Allowed(
    standby_handover,
    "gleam/erlang/process.named",
    DaemonService,
    "checks whether the standby stdout/stderr relay is running before handover or flush",
  ),
  Allowed(
    standby_handover,
    "gleam/erlang/process.named_subject",
    DaemonService,
    "sends sink handover and flush requests to albedo_standby_relay",
  ),
  Allowed(
    bus_queues,
    "albedo_process/registry.register",
    Subscriptions,
    "registers event bus queues, subscribers, active-turn owners, and progress notifiers",
  ),
  Allowed(
    bus_queues,
    "albedo_process/registry.lookup",
    Subscriptions,
    "looks up active-turn owners in albedo_running and progress notifiers in albedo_session_progress",
  ),
  Allowed(
    bus_queues,
    "ets:whereis",
    Subscriptions,
    "checks whether a bus's subscriber table exists before fanning out an event",
  ),
  Allowed(
    bus_queues,
    "ets:tab2list",
    Subscriptions,
    "enumerates current event bus subscribers when publishing an event",
  ),
  Allowed(
    bus_queues,
    "ets:lookup",
    Subscriptions,
    "reads a subscriber entry or its pending event queue from the bus's ETS tables",
  ),
  Allowed(
    stalls,
    "erlang:whereis",
    DaemonService,
    "checks whether the singleton stall monitor is already running",
  ),
  Allowed(
    stalls,
    "erlang:register",
    DaemonService,
    "registers the singleton BEAM stall monitor under albedo_stalls",
  ),
  Allowed(
    admission,
    "ets:new",
    Facility,
    "creates an admission pool's unnamed ETS reservation table",
  ),
  Allowed(
    admission,
    "ets:insert",
    Facility,
    "initializes free slot and counter rows in an admission pool's unnamed ETS table",
  ),
  Allowed(
    admission,
    "ets:lookup",
    Facility,
    "reads a slot or counter row from an admission pool's unnamed ETS table",
  ),
  Allowed(
    runtime_shared,
    "persistent_term:put",
    Facility,
    "stores a handle-released shared value in persistent_term under a fresh reference key",
  ),
  Allowed(
    runtime_shared,
    "persistent_term:get",
    Facility,
    "reads a handle-released shared value from persistent_term",
  ),
  Allowed(
    runtime_shared,
    "persistent_term:erase",
    Facility,
    "releases a handle-released shared value from persistent_term",
  ),
  Allowed(
    session,
    "albedo_process/registry.register",
    DaemonService,
    "registers a live session actor in albedo_sessions so a restarted registry adopts it",
  ),
  Allowed(
    session,
    "albedo_process/registry.forget",
    DaemonService,
    "forgets a closed session actor from albedo_sessions",
  ),
  Allowed(
    session,
    "albedo_process/registry.lookup",
    DaemonService,
    "looks up a live session actor in albedo_sessions",
  ),
  Allowed(
    command_state,
    "albedo_process/registry.register",
    DaemonService,
    "registers a session actor's state-op closure in albedo_commands",
  ),
  Allowed(
    command_state,
    "albedo_process/registry.forget",
    DaemonService,
    "forgets a stopped session actor's state-op closure from albedo_commands",
  ),
  Allowed(
    command_state,
    "albedo_process/registry.call_with",
    DaemonService,
    "routes host-bound command state operations to the target session actor via albedo_commands",
  ),
  Allowed(
    session_registry,
    "gleam/otp/actor.named",
    HandleName,
    "registers the supervised session registry under its fresh per-daemon name",
  ),
  Allowed(
    session_registry,
    "albedo_process/registry.register",
    DaemonService,
    "maps each session registry pid to its runtime host in albedo_registry_host",
  ),
  Allowed(
    session_registry,
    "albedo_process/registry.forget",
    DaemonService,
    "removes a stopped session registry's host entry from albedo_registry_host",
  ),
  Allowed(
    session_registry,
    "albedo_process/registry.lookup",
    DaemonService,
    "reads a session registry's runtime host from albedo_registry_host",
  ),
  Allowed(
    session_control,
    "albedo_process/registry.call_with",
    DaemonService,
    "routes host-bound session control operations to the coordinator via albedo_agents",
  ),
  Allowed(
    session_control,
    "albedo_process/registry.register",
    DaemonService,
    "installs the session registry's coordinator handler in albedo_agents",
  ),
  Allowed(
    app
    <> "storage/active_output_store.gleam",
    "global:trans",
    Lock,
    "serializes per-home and per-draft active-output disk updates and VM instance-id initialization",
  ),
  Allowed(
    storage_mail,
    "albedo_process/registry.register",
    Subscriptions,
    "registers a session actor's inbox wake closure in albedo_mailbox",
  ),
  Allowed(
    storage_mail,
    "albedo_process/registry.forget",
    Subscriptions,
    "forgets a stopped session actor from albedo_mailbox",
  ),
  Allowed(
    storage_mail,
    "albedo_process/registry.call",
    Subscriptions,
    "wakes a live session actor through albedo_mailbox after an inbox commit",
  ),
  Allowed(
    storage_mail,
    "albedo_process/registry.lookup",
    Subscriptions,
    "checks whether a session actor is registered in albedo_mailbox",
  ),
  Allowed(
    storage_mail,
    "persistent_term:get",
    DaemonService,
    "reads the daemon mailbox dispatcher wake callback stored in persistent_term",
  ),
  Allowed(
    storage_mail,
    "persistent_term:put",
    DaemonService,
    "installs the daemon mailbox dispatcher wake callback in persistent_term",
  ),
  Allowed(
    forwarding,
    "albedo_process/registry.call",
    Subscriptions,
    "wakes a peer's forwarding listener in albedo_forward_listeners",
  ),
  Allowed(
    forwarding,
    "albedo_process/registry.register",
    Subscriptions,
    "registers a peer's forwarding wake callback in albedo_forward_listeners",
  ),
  Allowed(
    forwarding,
    "albedo_process/registry.forget",
    Subscriptions,
    "forgets a stopped forwarding listener from albedo_forward_listeners",
  ),
  Allowed(
    forwarding,
    "global:whereis_name",
    SingleFlight,
    "checks whether a peer already has a running forwarding worker",
  ),
  Allowed(
    forwarding,
    "global:register_name",
    SingleFlight,
    "claims the single forwarding worker slot for a peer",
  ),
  Allowed(
    moves,
    "albedo_process/registry.call_with",
    Subscriptions,
    "notifies session watchers in albedo_session_moves after a move completes",
  ),
  Allowed(
    moves,
    "albedo_process/registry.register",
    Subscriptions,
    "registers a session move watcher in albedo_session_moves",
  ),
  Allowed(
    moves,
    "albedo_process/registry.forget",
    Subscriptions,
    "forgets a session move watcher from albedo_session_moves",
  ),
  Allowed(
    moves,
    "global:register_name",
    SingleFlight,
    "claims exclusive execution of a move by id",
  ),
  Allowed(
    transfer_files,
    "global:register_name",
    SingleFlight,
    "claims the single file-transfer worker slot per transfer key",
  ),
  Allowed(
    transfer_files,
    "global:unregister_name",
    SingleFlight,
    "releases a file-transfer worker slot on exit",
  ),
  Allowed(
    transfer_files,
    "global:whereis_name",
    SingleFlight,
    "finds an existing file-transfer worker for a transfer key",
  ),
  Allowed(
    workspace_ssh,
    "gleam/erlang/process.named",
    Cache,
    "checks whether the singleton SSH probe cache actor albedo_ssh has started",
  ),
  Allowed(
    workspace_ssh,
    "gleam/otp/actor.named",
    Cache,
    "registers the singleton SSH probe cache actor under albedo_ssh",
  ),
  Allowed(
    workspace_ssh,
    "gleam/erlang/process.named_subject",
    Cache,
    "reaches the singleton SSH probe cache actor albedo_ssh",
  ),
]

/// Every allow-list entry.
pub fn entries() -> List(Allowed) {
  reviewed
}

/// Whether the checks cover a file at this project path: every first-party
/// source file under `apps/*/src`, `packages/*/src`, `extensions/*/src`, or
/// root `src/` (skipping tests and `build/`).
pub fn in_scope(path: String) -> Bool {
  layout.is_source(path)
}

/// Whether this use was reviewed.
pub fn allowed(entries: List(Allowed), path: String, target: String) -> Bool {
  list.any(entries, fn(entry) { entry.path == path && entry.target == target })
}

/// Whether an Erlang call or binding to `module:function` reaches a
/// process-wide registration facility. `ets:new` counts only with the
/// `named_table` option, which callers check themselves.
pub fn erlang_facility(module: String, function: String) -> Bool {
  case module, function {
    "erlang", "register" | "erlang", "unregister" | "erlang", "whereis" -> True
    "erlang", "registered" -> True
    "global", _ | "persistent_term", _ | "albedo_process@registry", _ -> True
    "pg", _ | "sqlight_ffi", _ -> True
    "ets", "new"
    | "ets", "lookup"
    | "ets", "insert"
    | "ets", "whereis"
    | "ets", "tab2list"
    -> True
    "application", "get_env" | "application", "set_env" -> True
    "application", "unset_env" -> True
    _, _ -> False
  }
}

/// Whether an Erlang call to `module:function` can start a process under a
/// name. The calls count only when their first argument is a `{local, _}`,
/// `{global, _}`, or `{via, _, _}` name, which callers check themselves. A
/// supervisor child-spec id is not a name.
pub fn erlang_named_start(module: String, function: String) -> Bool {
  case module, function {
    "gen_server", "start"
    | "gen_server", "start_link"
    | "gen_server", "start_monitor"
    | "gen_statem", "start"
    | "gen_statem", "start_link"
    | "gen_statem", "start_monitor"
    | "gen_event", "start"
    | "gen_event", "start_link"
    | "gen_event", "start_monitor"
    | "supervisor", "start_link"
    | "supervisor_bridge", "start_link"
    -> True
    _, _ -> False
  }
}

/// Whether a Gleam API registers or looks up a process name, or keeps or
/// reads a keyed registry entry. Building a registry handle reaches nothing.
pub fn gleam_facility(module: String, function: String) -> Bool {
  case module, function {
    "albedo_process/registry", "new" -> False
    "albedo_process/registry", _ -> True
    "gleam/erlang/process", "register"
    | "gleam/erlang/process", "unregister"
    | "gleam/erlang/process", "named"
    | "gleam/erlang/process", "named_subject"
    -> True
    "gleam/otp/actor", "named"
    | "gleam/otp/factory_supervisor", "named"
    | "gleam/otp/factory_supervisor", "get_by_name"
    -> True
    _, _ -> False
  }
}
