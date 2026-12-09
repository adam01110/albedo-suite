//// The session's committed tool results, for the client's activity counter
//// (albedo-suite). A client attaches with only the newest history page, so it
//// cannot count calls in history it never loaded.

import albedo/generated/sql/history/tool_count_sql
import albedo_sdk/store
import gleam/list
import gleam/option.{type Option}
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
