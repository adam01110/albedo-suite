-- albedo: script
CREATE TABLE IF NOT EXISTS mcp_loads (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 server TEXT NOT NULL,
 loaded INTEGER NOT NULL,
 first_at INTEGER NOT NULL,
 last_at INTEGER NOT NULL,
 PRIMARY KEY(session, server)
) WITHOUT ROWID;
