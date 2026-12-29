-- returns: CachedRow
-- albedo: columns session:TEXT, valid:INTEGER, usd:REAL?, requests:INTEGER, through:INTEGER
WITH target(session) AS (SELECT DISTINCT value FROM json_each(@sessions))
SELECT t.session AS session!,
       c.session IS NOT NULL AND c.requests = (
         SELECT COUNT(*) FROM provider_requests p
         WHERE p.session = t.session AND p.id <= c.through
       ) AS valid,
       c.usd AS usd,
       COALESCE(c.requests, 0) AS requests,
       COALESCE(c.through, 0) AS through
FROM target t
LEFT JOIN suite_session_costs c ON c.session = t.session AND c.catalog = @catalog
