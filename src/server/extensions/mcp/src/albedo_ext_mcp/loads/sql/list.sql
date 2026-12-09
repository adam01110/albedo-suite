-- returns: LoadRow
SELECT server AS server!, loaded AS loaded! FROM mcp_loads WHERE session = @session ORDER BY first_at, server LIMIT 256
