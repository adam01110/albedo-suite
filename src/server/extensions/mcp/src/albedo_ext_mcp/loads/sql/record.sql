INSERT INTO mcp_loads(session, server, loaded, first_at, last_at)
SELECT @session, @server, @loaded, MAX(@now, COALESCE(MAX(first_at) + 1, 0)), @now
FROM mcp_loads WHERE session = @session
ON CONFLICT(session, server) DO UPDATE SET
  loaded = excluded.loaded,
  last_at = excluded.last_at
