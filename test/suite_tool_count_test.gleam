//// The session tool count: committed tool results only, per session, and a
//// message that merely mentions the packed tag does not count.

import albedo/records/history/conversation
import albedo/records/history/tool_count
import albedo_model as types
import albedo_sdk/session_info
import albedo_sdk/store
import gleam/io
import gleam/option.{Some}
import proptest

pub fn main() -> Nil {
  let ledger = proptest.daemon_ledger(":memory:")
  proptest.create_session(
    ledger,
    "busy",
    "provider",
    "model",
    session_info.Idle,
  )
  proptest.create_session(
    ledger,
    "quiet",
    "provider",
    "model",
    session_info.Idle,
  )
  assert tool_count.total(ledger, "busy") == Some(0)
  assert tool_count.running_total(ledger, "busy") == Some(0)
  let assert Ok(_) =
    conversation.commit(
      ledger,
      "busy",
      [
        types.User("why does tool_output appear here?"),
        types.Assistant("tool_output is the tag"),
        types.ToolOutput("call-1", "{\"status\":\"ok\"}", []),
      ],
      session_info.Tool,
    )
  let assert Ok(_) =
    conversation.commit(
      ledger,
      "busy",
      [types.ToolOutput("call-2", "done", [])],
      session_info.Tool,
    )
  assert tool_count.total(ledger, "busy") == Some(2)
  assert tool_count.total(ledger, "quiet") == Some(0)
  // The running count adds only rows past its cached position, and agrees.
  assert tool_count.running_total(ledger, "busy") == Some(2)
  let assert Ok(_) =
    conversation.commit(
      ledger,
      "busy",
      [types.ToolOutput("call-3", "again", [])],
      session_info.Tool,
    )
  assert tool_count.running_total(ledger, "busy") == Some(3)
  assert tool_count.running_total(ledger, "busy") == Some(3)
  assert tool_count.total(ledger, "busy") == Some(3)
  assert tool_count.running_total(ledger, "quiet") == Some(0)
  assert store.close(ledger) == Ok(Nil)
  io.println(
    "Tool count: committed results per session, mentions of the tag ignored passed",
  )
}
