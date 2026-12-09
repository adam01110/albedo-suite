-- The estimate cache session_cost creates on first use; no migration creates it.
CREATE TABLE IF NOT EXISTS suite_session_costs(session TEXT PRIMARY KEY, catalog TEXT NOT NULL, usd REAL, requests INTEGER NOT NULL, through INTEGER NOT NULL);
