-- albedo: binds session:TEXT, catalog:TEXT, usd:REAL?, requests:INTEGER, through:INTEGER
INSERT INTO suite_session_costs(session, catalog, usd, requests, through)
VALUES(@session, @catalog, @usd, @requests, @through)
ON CONFLICT(session) DO UPDATE SET
  catalog = excluded.catalog,
  usd = excluded.usd,
  requests = excluded.requests,
  through = excluded.through
WHERE excluded.catalog <> suite_session_costs.catalog
   OR excluded.through >= suite_session_costs.through
