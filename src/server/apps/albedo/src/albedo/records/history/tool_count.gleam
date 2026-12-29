//// The session's committed tool results, for the client's activity counter
//// (albedo-suite). A client attaches with only the newest history page, so it
//// cannot count calls in history it never loaded.

import albedo/generated/sql/records/history/tool_count_sql
import albedo_process/local
import albedo_sdk/store
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result

/// Tool result rows in the session; None when the ledger cannot be read.
/// Matching the packed `ToolOutput` tag at its fixed offset reads a few bytes
/// per row, and unlike a payload search ignores text that mentions the tag.
/// `test/suite_tool_count_test.gleam` pins the offset to the codec.
pub fn total(ledger: store.Store, session: String) -> Option(Int) {
  store.snapshot(ledger, tool_count_sql.total(db: _, session:))
  |> result.try(fn(rows) {
    list.first(rows) |> result.replace_error("no count")
  })
  |> option.from_result
}

/// `total` for a process that publishes every tool result of one run: the
/// first call counts the whole session, later ones only the rows committed
/// since, so a long run does not rescan its history per result. A run never
/// sees its own history cut, so the cached count cannot go stale within it.
pub fn running_total(ledger: store.Store, session: String) -> Option(Int) {
  let key = local.key("albedo_suite_tool_count", session)
  let #(after, counted) = local.get(key) |> option.unwrap(#(0, 0))
  case
    store.snapshot(ledger, tool_count_sql.since(db: _, session:, after:))
    |> result.try(fn(rows) {
      list.first(rows) |> result.replace_error("no count")
    })
  {
    Ok(tool_count_sql.SinceRow(count:, through:)) -> {
      let counted = counted + count
      local.put(key, #(option.unwrap(through, after), counted))
      Some(counted)
    }
    Error(_) -> None
  }
}
