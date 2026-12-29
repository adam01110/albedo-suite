SELECT COUNT(*) AS total! FROM transcript WHERE session = @session AND substr(payload, 10, 11) = CAST('tool_output' AS BLOB)
