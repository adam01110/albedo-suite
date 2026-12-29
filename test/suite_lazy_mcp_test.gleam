//// Lazy MCP lifecycle against the fake stdio server: preparation contacts
//// nothing, loads start one client, calls are never replayed, per-server
//// idle cleanup, catalogue drift, dropped transports, adoption and owner
//// death.

import albedo/assembly/composition/mcp_owner_support
import albedo/lifecycle/host_install
import albedo/runtime/services/core_store
import albedo_env
import albedo_ext_mcp/lazy
import albedo_ext_mcp/loads
import albedo_ext_mcp/servers/endpoint
import albedo_sdk/capabilities
import albedo_sdk/extension
import albedo_sdk/page
import albedo_sdk/storage
import albedo_sdk/store
import albedo_sdk/worktree
import albedo_sqlite
import gleam/dict
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/int
import gleam/io
import gleam/json
import gleam/list
import gleam/string
import mcp_fixture
import proptest

pub fn main() -> Nil {
  host_install.install()
  let home = home_name()
  assert_run_is_private(home)
  prepare_home(home)
  assert_reused_home_starts_clean(home)
  proptest.putenv("ALBEDO_HOME", home)
  let assert Ok(ledger) =
    store.start(
      home <> "/preferences.db",
      fn(_) { Ok(Nil) },
      core_store.tables(),
    )
  let scope = storage.host(ledger)
  let assert Ok(Nil) =
    storage.query(scope, fn(db) {
      albedo_sqlite.exec(
        "CREATE TABLE sessions(id TEXT PRIMARY KEY);INSERT INTO sessions(id) VALUES('session');",
        on: db,
      )
    })
  let assert Ok(Nil) = storage.query(scope, loads.initialise_schema)
  loads_keep_order_within_one_second(scope)
  descriptions_are_validated(scope)
  startup_contacts_nothing_and_loads_once(home, scope)
  idle_cleanup_reconnects_and_refuses_drift(home, scope)
  dead_idle_transport_refuses_calls(home, scope)
  owner_death_ends_the_manager(scope)
  assert store.close(ledger) == Ok(Nil)
  proptest.remove_tree(home)
  io.println(
    "Lazy MCP: load order, validation, startup, adoption, single load, no replay, sidebar, per-server idle, drift, dropped transport and owner death passed",
  )
}

/// This run's own home: the OS process id separates neighbouring runs, because
/// erlang's counter only distinguishes calls inside one runtime.
fn home_name() -> String {
  "/tmp/albedo-suite-lazy-mcp-"
  <> albedo_env.os_pid()
  <> "-"
  <> int.to_string(proptest.unique())
}

/// A run that died leaves its home and database behind at the name a later run
/// reuses.
fn prepare_home(home: String) -> Nil {
  proptest.remove_tree(home)
  mcp_fixture.make_dir(home)
}

fn assert_run_is_private(home: String) -> Nil {
  assert string.contains(home, albedo_env.os_pid())
}

fn assert_reused_home_starts_clean(home: String) -> Nil {
  let assert Ok(stale) =
    store.start(
      home <> "/preferences.db",
      fn(_) { Ok(Nil) },
      core_store.tables(),
    )
  let stale_scope = storage.host(stale)
  let assert Ok(Nil) =
    storage.query(stale_scope, fn(db) {
      albedo_sqlite.exec("CREATE TABLE sessions(id TEXT PRIMARY KEY);", on: db)
    })
  assert store.close(stale) == Ok(Nil)
  prepare_home(home)
  let assert Ok(ledger) =
    store.start(
      home <> "/preferences.db",
      fn(_) { Ok(Nil) },
      core_store.tables(),
    )
  let scope = storage.host(ledger)
  let assert Ok(Nil) =
    storage.query(scope, fn(db) {
      albedo_sqlite.exec("CREATE TABLE sessions(id TEXT PRIMARY KEY);", on: db)
    })
  assert store.close(ledger) == Ok(Nil)
  prepare_home(home)
}

/// Loads in reverse name order, far faster than one per second: at most one
/// second boundary falls among them, so ordering ties by name would reorder
/// some, and the list must keep load order instead.
fn loads_keep_order_within_one_second(scope: storage.Storage) -> Nil {
  let assert Ok(Nil) =
    storage.query(scope, fn(db) {
      albedo_sqlite.exec(
        "INSERT INTO sessions(id) VALUES('load-order');",
        on: db,
      )
    })
  let names = string.to_graphemes("zyxwvutsrqponmlkjihgfedcba")
  list.each(names, fn(name) {
    let assert Ok(Nil) = loads.record(scope, "load-order", name, True)
  })
  // A later record keeps the first place.
  let assert Ok(Nil) = loads.record(scope, "load-order", "z", False)
  let assert Ok(found) = loads.list(scope, "load-order")
  assert list.map(found, fn(load) { load.server }) == names
  let assert Ok(Nil) =
    storage.query(scope, fn(db) { loads.forget(db, "load-order") })
  Nil
}

fn descriptions_are_validated(scope: storage.Storage) -> Nil {
  let runtime = mcp_owner_support.start_runtime()
  let owner = extension.preparation_owner(runtime.pid)
  list.each(["null", "42", "\"" <> string.repeat("x", 1025) <> "\""], fn(bad) {
    let config =
      "{\"retryMs\":30000,\"servers\":{\"a\":{\"type\":\"http\",\"url\":\"https://example.invalid/mcp\",\"description\":"
      <> bad
      <> "}}}"
    let assert Error(_) =
      lazy.prepare(config, preferences, scope, "session", owner)
  })
  list.each(["-1", "3600001", "1.5", "\"60\""], fn(bad) {
    let config =
      "{\"retryMs\":30000,\"servers\":{\"a\":{\"type\":\"http\",\"url\":\"https://example.invalid/mcp\",\"idleTimeoutMs\":"
      <> bad
      <> "}}}"
    let assert Error(_) =
      lazy.prepare(config, preferences, scope, "session", owner)
  })
  let assert Ok(#(empty, context)) =
    lazy.prepare(
      "{\"retryMs\":30000,\"servers\":{}}",
      preferences,
      scope,
      "session",
      owner,
    )
  assert context == ""
  lazy.close(empty)
  mcp_owner_support.kill_wait(runtime.pid)
}

fn startup_contacts_nothing_and_loads_once(
  home: String,
  scope: storage.Storage,
) -> Nil {
  let control = home <> "/a"
  mcp_fixture.make_dir(control)
  let servers = [
    #(
      "a",
      server(
        Ok(control),
        "Load for API docs. \"quoted\"\n</extension-context>",
        True,
      ),
    ),
    #("b", server(Error(Nil), "", True)),
    #("blocked", server(Error(Nil), "", True)),
    #("disabled", server(Error(Nil), "", False)),
  ]
  let runtime = mcp_owner_support.start_runtime()
  let assert Ok(#(manager, context)) =
    lazy.prepare(
      config(servers, 0),
      preferences,
      scope,
      "session",
      extension.preparation_owner(runtime.pid),
    )
  let source = lazy.Managed(manager)

  // Preparation reads no credentials and starts nothing.
  assert mcp_fixture.read(control <> "/pid") == Error(Nil)
  let assert [_, catalog] = string.split(context, "\n")
  let assert Ok(listed) =
    json.parse(
      catalog,
      decode.list({
        use name <- decode.field("name", decode.string)
        use description <- decode.field("description", decode.string)
        decode.success(#(name, description))
      }),
    )
  assert listed
    == [
      #("a", "Load for API docs. \"quoted\"\n</extension-context>"),
      #("b", ""),
    ]
  assert !string.contains(context, "fake_mcp_server")

  // Only the runtime adopts it.
  let assert Error(_) = lazy.adopt(manager)
  let assert Ok(Nil) =
    mcp_owner_support.on_runtime(runtime, fn() { lazy.adopt(manager) })
  assert lazy.definitions(source) == "[]"
  assert mcp_fixture.listing(source)
    == [#("a", False, False), #("b", False, False)]
  let assert Error(_) = lazy.load(source, "disabled")
  let assert Error(_) = lazy.load(source, "blocked")
  // A server/tool name of a server the session lacks is unknown, so the
  // next MCP source may know it.
  let assert Error(#("unknown", _)) = lazy.describe(source, "blocked/echo")
  // As an eager session answers it, so an editor's server may be asked.
  let assert Error(#("not_found", _)) =
    lazy.with_server(source, "blocked", fn(_) { Ok(json.null()) })
  assert mcp_fixture.read(control <> "/pid") == Error(Nil)

  // Concurrent first loads start one client.
  let answers = process.new_subject()
  list.each([1, 2, 3, 4, 5, 6, 7, 8], fn(_) {
    process.spawn_unlinked(fn() {
      process.send(answers, lazy.load(source, "a"))
    })
  })
  let loaded =
    list.map([1, 2, 3, 4, 5, 6, 7, 8], fn(_) {
      let assert Ok(answer) = process.receive(answers, 15_000)
      answer
    })
    |> list.unique
  let assert [Ok(definitions)] = loaded
  assert mcp_fixture.seen(control, "initialize") == 1
  assert sidebar(scope) == [#("a", "loaded", page.Active)]
  let assert Ok([tool]) =
    json.parse(definitions, decode.list(decode.at(["name"], decode.string)))
  assert mcp_fixture.listing(source)
    == [#("a", True, True), #("b", False, False)]

  // A resource or skill request runs over the loaded server's connection.
  let named = fn(opened: endpoint.Endpoint) { Ok(json.string(opened.name)) }
  assert lazy.with_server(source, "a", named) == Ok(json.string("a"))
  assert lazy.with_server(source, "a", fn(_) { Error("refused") })
    == Error(#("mcp", "refused"))
  assert mcp_fixture.seen(control, "initialize") == 1

  // A server/tool name of a loaded operation does not reload its server.
  let assert Ok(_) = lazy.describe(source, "a/echo")
  assert mcp_fixture.seen(control, "initialize") == 1

  // A failed call is reported, never replayed.
  let assert Ok(echoed) = lazy.call(source, tool, "{\"message\":\"hi\"}")
  assert string.contains(echoed, "hi")
  let assert Error(unknown) = lazy.call(source, tool, "{\"message\":\"fail\"}")
  assert string.contains(unknown, "outcome unknown")
  assert mcp_fixture.seen(control, "tools/call") == 2
  assert mcp_fixture.seen(control, "initialize") == 1

  // A loaded server's repeated load reuses its client.
  let assert Ok(_) = lazy.load(source, "a")
  assert mcp_fixture.seen(control, "initialize") == 1

  // A dropped transport refuses calls unrun; an explicit load redials.
  let pid = mcp_fixture.server_pid(control)
  mcp_fixture.kill(pid)
  mcp_fixture.await_dead(pid, 50, "the fake MCP server outlived its client")
  // The manager learns of the exit from its port, after the process is gone.
  await_state(source, [#("a", True, False), #("b", False, False)], 50)
  let assert Error(dropped) = lazy.call(source, tool, "{\"message\":\"hi\"}")
  assert string.contains(dropped, "mcp.load")
  let assert Ok(_) = lazy.describe(source, "a/echo")
  assert mcp_fixture.seen(control, "tools/call") == 2
  assert mcp_fixture.seen(control, "initialize") == 1
  let assert Ok(_) = lazy.load(source, "a")
  assert mcp_fixture.seen(control, "initialize") == 2
  assert mcp_fixture.listing(source)
    == [#("a", True, True), #("b", False, False)]
  assert sidebar(scope) == [#("a", "loaded", page.Active)]

  // Close ends the manager and its client.
  let pid = mcp_fixture.server_pid(control)
  let watched = process.monitor(lazy.manager(manager))
  lazy.close(manager)
  let _ = mcp_owner_support.down(watched)
  mcp_fixture.await_dead(pid, 100, "the fake MCP server outlived its client")
  lazy.close(manager)
  mcp_owner_support.kill_wait(runtime.pid)
}

fn idle_cleanup_reconnects_and_refuses_drift(
  home: String,
  scope: storage.Storage,
) -> Nil {
  let control = home <> "/idle"
  mcp_fixture.make_dir(control)
  let kept = home <> "/kept"
  mcp_fixture.make_dir(kept)
  let runtime = mcp_owner_support.start_runtime()
  // A new manager starts empty, so earlier loads are history.
  assert sidebar(scope) == [#("a", "loaded", page.Active)]
  let assert Ok(#(manager, _)) =
    lazy.prepare(
      config(
        [
          #("a", server(Ok(control), "", True)),
          #("kept", idle_server(Ok(kept), 0)),
        ],
        300,
      ),
      preferences,
      scope,
      "session",
      extension.preparation_owner(runtime.pid),
    )
  let assert Ok(Nil) =
    mcp_owner_support.on_runtime(runtime, fn() { lazy.adopt(manager) })
  assert sidebar(scope) == [#("a", "unloaded", page.Plain)]
  let source = lazy.Managed(manager)
  let assert Ok(_) = lazy.load(source, "kept")
  let assert Ok(definitions) = lazy.load(source, "a")
  let assert Ok([tool]) =
    json.parse(definitions, decode.list(decode.at(["name"], decode.string)))
  let pid = mcp_fixture.server_pid(control)
  mcp_fixture.await_dead(pid, 100, "the fake MCP server outlived its client")
  // Idle cleanup keeps the schemas; an explicit call reconnects. A server
  // whose own timeout is zero stays connected past the section's timeout.
  assert mcp_fixture.listing(source)
    == [#("a", True, False), #("kept", True, True)]
  assert mcp_fixture.alive(mcp_fixture.server_pid(kept))
  let assert Ok(_) = lazy.call(source, tool, "{\"message\":\"again\"}")
  assert mcp_fixture.seen(control, "initialize") == 2
  // A catalogue that changed while idle refuses the first call unrun.
  mcp_fixture.await_dead(
    mcp_fixture.server_pid(control),
    100,
    "the fake MCP server outlived its client",
  )
  mcp_fixture.write(
    control <> "/tools",
    "[{\"name\":\"other\",\"inputSchema\":{\"type\":\"object\"}}]",
  )
  let assert Error(changed) = lazy.call(source, tool, "{\"message\":\"x\"}")
  assert string.contains(changed, "catalogue changed")
  assert mcp_fixture.seen(control, "tools/call") == 1
  let assert Error(_) = lazy.call(source, tool, "{\"message\":\"x\"}")
  assert mcp_fixture.seen(control, "tools/call") == 1
  lazy.close(manager)
  mcp_owner_support.kill_wait(runtime.pid)
}

/// A transport that dies before its idle deadline stays a dropped
/// transport: the deadline passing is not cleanup, so a call is refused
/// instead of silently reaching a fresh server.
fn dead_idle_transport_refuses_calls(
  home: String,
  scope: storage.Storage,
) -> Nil {
  let control = home <> "/dead-idle"
  mcp_fixture.make_dir(control)
  let runtime = mcp_owner_support.start_runtime()
  let assert Ok(#(manager, _)) =
    lazy.prepare(
      config([#("a", idle_server(Ok(control), 150))], 0),
      preferences,
      scope,
      "dead",
      extension.preparation_owner(runtime.pid),
    )
  let assert Ok(Nil) =
    mcp_owner_support.on_runtime(runtime, fn() { lazy.adopt(manager) })
  let source = lazy.Managed(manager)
  let assert Ok(definitions) = lazy.load(source, "a")
  let assert Ok([tool]) =
    json.parse(definitions, decode.list(decode.at(["name"], decode.string)))
  let pid = mcp_fixture.server_pid(control)
  mcp_fixture.kill(pid)
  mcp_fixture.await_dead(pid, 50, "the fake MCP server outlived its client")
  await_state(source, [#("a", True, False)], 50)
  // Outlast the idle deadline, so the manager's own cleanup has run.
  // nolint: albedo_test_sleep -- negative settle window past the idle deadline
  process.sleep(400)
  assert mcp_fixture.listing(source) == [#("a", True, False)]
  // The call is refused rather than redialling the dead transport.
  let assert Error(dropped) = lazy.call(source, tool, "{\"message\":\"hi\"}")
  assert string.contains(dropped, "mcp.load")
  assert mcp_fixture.seen(control, "initialize") == 1
  assert mcp_fixture.seen(control, "tools/call") == 0
  // An explicit load still redials, and its call dispatches once.
  let assert Ok(_) = lazy.load(source, "a")
  let assert Ok(_) = lazy.call(source, tool, "{\"message\":\"again\"}")
  assert mcp_fixture.seen(control, "initialize") == 2
  assert mcp_fixture.seen(control, "tools/call") == 1
  lazy.close(manager)
  mcp_owner_support.kill_wait(runtime.pid)
}

/// A preparer that dies before adoption ends the manager, and the runtime's
/// death ends an adopted one.
fn owner_death_ends_the_manager(scope: storage.Storage) -> Nil {
  let config = config([#("a", server(Error(Nil), "", True))], 0)
  let runtime = mcp_owner_support.start_runtime()
  let prepared = process.new_subject()
  let preparer =
    process.spawn_unlinked(fn() {
      process.send(
        prepared,
        lazy.prepare(
          config,
          preferences,
          scope,
          "session",
          extension.preparation_owner(runtime.pid),
        ),
      )
      process.sleep_forever()
    })
  let assert Ok(Ok(#(orphan, _))) = process.receive(prepared, 15_000)
  let watched = process.monitor(lazy.manager(orphan))
  mcp_owner_support.kill_wait(preparer)
  let _ = mcp_owner_support.down(watched)

  let assert Ok(#(adopted, _)) =
    lazy.prepare(
      config,
      preferences,
      scope,
      "session",
      extension.preparation_owner(runtime.pid),
    )
  let assert Ok(Nil) =
    mcp_owner_support.on_runtime(runtime, fn() { lazy.adopt(adopted) })
  let watched = process.monitor(lazy.manager(adopted))
  mcp_owner_support.kill_wait(runtime.pid)
  let _ = mcp_owner_support.down(watched)
  Nil
}

// Fixtures.

fn server(
  control: Result(String, Nil),
  description: String,
  enabled: Bool,
) -> json.Json {
  fixture(control, [
    #("description", json.string(description)),
    #("enabled", json.bool(enabled)),
  ])
}

/// A fixture server with its own idle timeout.
fn idle_server(control: Result(String, Nil), idle: Int) -> json.Json {
  fixture(control, [#("idleTimeoutMs", json.int(idle))])
}

fn fixture(
  control: Result(String, Nil),
  fields: List(#(String, json.Json)),
) -> json.Json {
  let #(python, script) = mcp_fixture.fake_server()
  let env = case control {
    Ok(dir) -> [#("FAKE_MCP_CONTROL", json.string(dir))]
    Error(Nil) -> []
  }
  json.object([
    #("type", json.string("stdio")),
    #("command", json.string(python)),
    #("args", json.array([script], json.string)),
    #("env", json.object(env)),
    #("startupTimeoutMs", json.int(5000)),
    #("callTimeoutMs", json.int(5000)),
    ..fields
  ])
}

fn config(servers: List(#(String, json.Json)), idle: Int) -> String {
  json.object([
    #("servers", json.object(servers)),
    #("retryMs", json.int(30_000)),
    #("idleTimeoutMs", json.int(idle)),
  ])
  |> json.to_string
}

/// The session's sidebar rows: name, badge and tone.
fn sidebar(scope: storage.Storage) -> List(#(String, String, page.Tone)) {
  let assert Ok(glance) =
    loads.sidebar(extension.Sidebar("session", "", worktree.no_origins(), scope))
  assert glance.title == "mcp"
  list.map(glance.rows, fn(row) { #(row.text, row.badge, row.tone) })
}

fn await_state(
  source: lazy.Source,
  expected: List(#(String, Bool, Bool)),
  tries: Int,
) -> Nil {
  case mcp_fixture.listing(source) == expected, tries {
    True, _ -> Nil
    False, 0 -> panic as "the lazy MCP manager never reached the expected state"
    False, _ -> {
      // nolint: albedo_test_sleep -- bounded polling helper for the manager state
      process.sleep(100)
      await_state(source, expected, tries - 1)
    }
  }
}

/// What the host's capabilities.json and session selection would answer:
/// only the server named "blocked" is turned off.
fn preferences() -> Result(capabilities.Preferences, String) {
  let assert Ok(config) =
    json.parse("{\"global\":{\"mcp\":{\"blocked\":false}}}", decode.dynamic)
  Ok(capabilities.scoped(config, dict.new()))
}
