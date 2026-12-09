-- albedo: columns day:INTEGER, input_tokens:INTEGER, output_tokens:INTEGER, calls:INTEGER
-- A bucket past int64 holds a REAL; CAST saturates it to the int64 range.
SELECT (hour_ms + @offset_ms) / 86400000 AS day,
       CAST(input_tokens AS INTEGER) AS input_tokens,
       CAST(output_tokens AS INTEGER) AS output_tokens,
       CAST(calls AS INTEGER) AS calls
FROM usage_hours
ORDER BY 1
