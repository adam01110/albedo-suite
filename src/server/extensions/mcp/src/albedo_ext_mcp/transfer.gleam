//// A session's Events, channel and resource subscriptions move with it; MCP
//// catalogues are a daemon-wide cache keyed by server name.

import albedo_sdk/transfer.{Excluded, Table}

pub fn adapter() -> transfer.Adapter {
  transfer.declare(
    "mcp",
    [
      Table("mcp_channel_subscriptions", 1, transfer.session_scope),
      Table("mcp_event_subscriptions", 1, transfer.session_scope),
      // Lazy sessions' MCP load history (albedo-suite loads.gleam).
      Table("mcp_loads", 1, transfer.session_scope),
      Table("mcp_resource_subscriptions", 1, transfer.session_scope),
    ],
    [
      Excluded("mcp_catalogues", "daemon-wide cache keyed by server, refetched"),
    ],
  )
}
