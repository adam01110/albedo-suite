-- albedo: script
CREATE TABLE IF NOT EXISTS suite_session_costs(session TEXT PRIMARY KEY, catalog TEXT NOT NULL, usd REAL, requests INTEGER NOT NULL, through INTEGER NOT NULL);
