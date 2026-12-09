-- albedo: columns session:TEXT, count:INTEGER, through:INTEGER
WITH after(session, id) AS (
  SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(@after)
)
SELECT p.session AS session, COUNT(*) AS count, MAX(p.id) AS through
FROM after a JOIN provider_requests p ON p.session = a.session AND p.id > a.id
GROUP BY p.session
