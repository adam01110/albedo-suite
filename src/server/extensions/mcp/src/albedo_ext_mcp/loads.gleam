//// The configured MCP servers each lazy session loaded (albedo-suite): one
//// row per server name, kept until the session is deleted, so the sidebar
//// shows servers that are loaded and those that were loaded earlier. The
//// configuration bounds the names, so a session holds few rows.

import albedo_clock
import albedo_ext_mcp/generated/sql/loads_sql
import albedo_sdk/extension
import albedo_sdk/page
import albedo_sdk/storage
import gleam/list
import gleam/result
import gleam/uri
import sqlight

pub type Load {
  Load(server: String, loaded: Bool)
}

pub fn initialise_schema(db: sqlight.Connection) -> Result(Nil, String) {
  loads_sql.initialise_schema(db:)
}

pub fn forget(db: sqlight.Connection, session: String) -> Result(Nil, String) {
  loads_sql.forget(db:, session:)
}

/// Notes that `server` was loaded or unloaded; a server keeps the place its
/// first load gave it. `first_at` counts whole seconds, so a new row starts
/// past the session's latest one: loads within one second keep their order.
pub fn record(
  handle: storage.Storage,
  session: String,
  server: String,
  loaded: Bool,
) -> Result(Nil, String) {
  let now = albedo_clock.system_seconds()
  let loaded = case loaded {
    True -> 1
    False -> 0
  }
  storage.writing(handle, loads_sql.record(
    db: _,
    session:,
    server:,
    loaded:,
    now:,
  ))
}

/// A new manager starts with nothing loaded, so earlier loads become
/// history.
pub fn reset(handle: storage.Storage, session: String) -> Result(Nil, String) {
  storage.writing(handle, loads_sql.reset(db: _, session:))
}

/// The session's servers in the order it first loaded them.
pub fn list(
  handle: storage.Storage,
  session: String,
) -> Result(List(Load), String) {
  use rows <- result.map(
    storage.reading(handle, loads_sql.list(db: _, session:)),
  )
  list.map(rows, fn(row) { Load(row.server, row.loaded != 0) })
}

/// Loaded servers are active; unloaded ones stay listed, plain.
pub fn sidebar(sidebar: extension.Sidebar) -> Result(page.Glance, String) {
  use items <- result.map(list(sidebar.storage, sidebar.session))
  page.Glance(
    "mcp",
    list.map(items, fn(item) {
      case item.loaded {
        True -> page.Row(item.server, item.server, "loaded", page.Active, "")
        False -> page.Row(item.server, item.server, "unloaded", page.Plain, "")
      }
    }),
  )
}

pub fn resource_url(session: String, _workspace: String) -> String {
  "/sessions/" <> uri.percent_encode(session) <> "/catalog?kind=mcp"
}
