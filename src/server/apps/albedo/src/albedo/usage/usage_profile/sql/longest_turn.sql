-- albedo: columns longest:INTEGER?
SELECT CAST(MAX(ended_at - started_at) AS INTEGER) AS longest
FROM input_turns
WHERE state = 'completed' AND ended_at IS NOT NULL
