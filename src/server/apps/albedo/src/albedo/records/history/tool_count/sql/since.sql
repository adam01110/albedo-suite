-- albedo: columns count:INTEGER, through:INTEGER?
SELECT COUNT(*) AS count, MAX(seq) AS through FROM transcript WHERE session = @session AND seq > @after AND substr(payload, 10, 11) = CAST('tool_output' AS BLOB)
