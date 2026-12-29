//// A session's Events, channel and resource subscriptions move with it; MCP
//// catalogues are a daemon-wide cache keyed by server name. An editor's
//// subscriptions are segments of their own, in tables a build without
//// editor subscriptions does not carry. An editor's Events subscription
//// keeps a fingerprint keyed by the daemon it was saved on, so it arrives
//// unbound (`events_ledger.unbind_moved`).

import albedo_ext_mcp/events/events_ledger
import albedo_sdk/transfer.{Excluded, Table}
import gleam/list
import gleam/result

pub fn adapter() -> transfer.Adapter {
  transfer.Adapter(
    ..transfer.declare(
      "mcp",
      [
        Table("mcp_channel_subscriptions", 1, transfer.session_scope),
        Table("mcp_event_subscriptions", 1, transfer.session_scope),
        // Lazy sessions' MCP load history (albedo-suite loads.gleam).
        Table("mcp_loads", 1, transfer.session_scope),
        Table("mcp_resource_subscriptions", 1, transfer.session_scope),
        Table("mcp_editor_channel_subscriptions", 1, transfer.session_scope),
        Table("mcp_editor_event_subscriptions", 1, transfer.session_scope),
        Table("mcp_editor_resource_subscriptions", 1, transfer.session_scope),
      ],
      [
        Excluded(
          "mcp_catalogues",
          "daemon-wide cache keyed by server, refetched",
        ),
      ],
    ),
    activate: fn(context: transfer.Activation, connection) {
      list.try_each(context.sessions, events_ledger.unbind_moved(connection, _))
      |> result.replace([])
    },
  )
}
