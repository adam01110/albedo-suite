//// A host context for route-level property tests of suite extensions: real
//// capability values over a temporary store, so a suite route can be called
//// the way the host calls it, and the fields a route under test does not read
//// get inert stand-ins.
////
//// The route under test is the one an extension declares in its ToolPlugin,
//// called as `#(namespace, route)`. A route that needs the store gets
//// `storage.host(ledger)`, which is unscoped, so a capability refusal cannot
//// stand in for the behaviour under test.

import albedo/kernel/resources
import albedo/records/storage/inbox
import albedo/records/storage/mail
import albedo/records/storage/sessions/family as daemon_family
import albedo/runtime/services/command_state
import albedo/runtime/services/session_control
import albedo/workspace/worktree
import albedo_sdk/host
import albedo_sdk/peers
import albedo_sdk/storage
import albedo_sdk/store
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/json
import gleam/option.{None}

/// A route as an extension declares it: its method namespace and handler.
pub type Handle =
  fn(host.Context, String, Dynamic) -> Result(json.Json, #(String, String))

/// A context for `session` working in `workspace`, over `ledger`.
pub fn context(
  ledger: store.Store,
  session: String,
  workspace: String,
) -> host.Context {
  host.Context(
    inbox: inbox.extension_inbox(),
    letters: mail.letters(),
    session:,
    workspace:,
    searches: [],
    worktrees: worktree.capability([], []),
    imagegens: [],
    progress: fn(_) { Nil },
    read_shell_output: fn(_, _, _) {
      Error("property tests read no shell output")
    },
    send_mail: fn(_, _, _) { Error("property tests send no mail") },
    ask_moved: fn(_, _, _) { Ok(None) },
    correspondents: daemon_family.correspondents(ledger),
    session_state: command_state.context(session),
    control: session_control.call,
    stage_media: fn(_, _) { Error("property tests stage no media") },
    kernel_resources: resources.capability(),
    origins: worktree.origins(),
    peers: peers.empty(),
    invalidate: fn(_, _, _) { Nil },
    storage: storage.host(ledger),
    intake_port: fn() { Error(Nil) },
    finders: fn() { Error("property tests score no lines") },
  )
}

/// Calls `route` on a JSON argument, as the kernel's RPC boundary does.
pub fn call(
  route: Handle,
  context: host.Context,
  method: String,
  args: json.Json,
) -> Result(json.Json, #(String, String)) {
  let assert Ok(dynamic) = json.parse(json.to_string(args), decode.dynamic)
  route(context, method, dynamic)
}
