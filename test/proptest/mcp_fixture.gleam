//// The fake stdio MCP servers the lazy MCP tests drive, and the manager's
//// view of them. A server records each method it receives in
//// `<control>/seen` and its OS process id in `<control>/pid`.

import albedo_clock
import albedo_ext_mcp/lazy
import albedo_file
import albedo_sdk/capabilities
import gleam/bit_array
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/json
import gleam/list
import gleam/result
import gleam/string

/// Upstream's fake MCP server: the interpreter and the script path.
@external(erlang, "albedo_suite_test_support", "fake_mcp_server")
pub fn fake_server() -> #(String, String)

/// Preferences that turn no server off.
pub fn preferences() -> Result(capabilities.Preferences, String) {
  Ok(capabilities.unscoped())
}

/// How often the fake server under `control` received `method`.
pub fn seen(control: String, method: String) -> Int {
  read(control <> "/seen")
  |> result.unwrap("")
  |> string.split("\n")
  |> list.filter(fn(line) { line == method })
  |> list.length
}

pub fn server_pid(control: String) -> String {
  let assert Ok(pid) = read(control <> "/pid")
  string.trim(pid)
}

/// Whether OS process `pid` runs. A server that never started has no pid.
pub fn alive(pid: String) -> Bool {
  case pid == "" {
    // `/proc//stat` would read `/proc/stat`, which is never a server process.
    True -> False
    False ->
      case read("/proc/" <> pid <> "/stat") {
        Error(Nil) -> False
        // A zombie has exited.
        Ok(stat) -> !string.contains(stat, ") Z ")
      }
  }
}

/// Waits up to `tries` tenths of a second for OS process `pid` to exit.
pub fn await_dead(pid: String, tries: Int, reason: String) -> Nil {
  case alive(pid), tries {
    False, _ -> Nil
    True, 0 -> panic as reason
    True, _ -> {
      // nolint: albedo_test_sleep -- bounded polling helper for process exit
      process.sleep(100)
      await_dead(pid, tries - 1, reason)
    }
  }
}

pub fn kill(pid: String) -> Nil {
  let _ = os_cmd(charlist("kill -9 " <> pid))
  Nil
}

/// Each configured server's name, loaded and connected flags.
pub fn listing(source: lazy.Source) -> List(#(String, Bool, Bool)) {
  let assert Ok(listed) =
    json.parse(
      lazy.servers(source),
      decode.list({
        use name <- decode.field("name", decode.string)
        use loaded <- decode.field("loaded", decode.bool)
        use connected <- decode.field("connected", decode.bool)
        decode.success(#(name, loaded, connected))
      }),
    )
  listed
}

/// Waits until the manager reports `server` disconnected, or fails at
/// `deadline` (monotonic ms): a dropped transport is recorded when its
/// client observes the port's exit.
pub fn await_disconnected(
  source: lazy.Source,
  server: String,
  deadline: Int,
) -> Nil {
  case list.any(listing(source), fn(entry) { entry.0 == server && entry.2 }) {
    True -> {
      assert albedo_clock.monotonic_ms() < deadline
        as "the manager recorded a dropped MCP transport"
      // nolint: albedo_test_sleep -- polls until the transport drop is recorded, under a deadline
      process.sleep(10)
      await_disconnected(source, server, deadline)
    }
    False -> Nil
  }
}

/// The advertised name of `server`'s tool, if its schemas are loaded.
pub fn advertised(source: lazy.Source, server: String) -> Result(String, Nil) {
  let assert Ok(found) =
    json.parse(
      lazy.definitions(source),
      decode.list({
        use name <- decode.field("name", decode.string)
        use owner <- decode.field("server", decode.string)
        decode.success(#(name, owner))
      }),
    )
  list.find(found, fn(entry) { entry.1 == server })
  |> result.map(fn(entry) { entry.0 })
}

pub fn read(path: String) -> Result(String, Nil) {
  albedo_file.read(path) |> result.try(bit_array.to_string)
}

pub fn write(path: String, contents: String) -> Nil {
  let _ = albedo_file.write(path, <<contents:utf8>>)
  Nil
}

pub fn make_dir(path: String) -> Nil {
  let _ = albedo_file.make_directory(path)
  Nil
}

@external(erlang, "os", "cmd")
fn os_cmd(command: List(Int)) -> List(Int)

@external(erlang, "unicode", "characters_to_list")
fn charlist(text: String) -> List(Int)
