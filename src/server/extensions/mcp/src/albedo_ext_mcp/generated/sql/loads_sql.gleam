import albedo_sqlite
import albedo_sqlite/marmot_script
import gleam/dynamic/decode
import sqlight

/// Shared return type for queries in this directory:
///   src/albedo_ext_mcp/loads/sql/list.sql
pub type LoadRow {
  LoadRow(server: String, loaded: Int)
}

fn load_row_decoder() -> decode.Decoder(LoadRow) {
  use server <- decode.field(0, decode.string)
  use loaded <- decode.field(1, decode.int)
  decode.success(LoadRow(server:, loaded:))
}

/// Generated from src/albedo_ext_mcp/loads/sql/forget.sql
pub fn forget(
  db db: sqlight.Connection,
  session session: String,
) -> Result(Nil, String) {
  albedo_sqlite.run(
    "DELETE FROM mcp_loads WHERE session = @session",
    on: db,
    with: [sqlight.text(session)],
  )
}

/// Generated from src/albedo_ext_mcp/loads/sql/initialise_schema.sql
pub fn initialise_schema(db db: sqlight.Connection) -> Result(Nil, String) {
  albedo_sqlite.exec(
    marmot_script.source(
      "src/albedo_ext_mcp/loads/sql/initialise_schema.sql",
      "CREATE TABLE IF NOT EXISTS mcp_loads (\n session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,\n server TEXT NOT NULL,\n loaded INTEGER NOT NULL,\n first_at INTEGER NOT NULL,\n last_at INTEGER NOT NULL,\n PRIMARY KEY(session, server)\n) WITHOUT ROWID;",
    ),
    on: db,
  )
}

/// Generated from src/albedo_ext_mcp/loads/sql/list.sql
pub fn list(
  db db: sqlight.Connection,
  session session: String,
) -> Result(List(LoadRow), String) {
  albedo_sqlite.rows(
    "SELECT server AS server, loaded AS loaded FROM mcp_loads WHERE session = @session ORDER BY first_at, server LIMIT 256",
    on: db,
    with: [sqlight.text(session)],
    expecting: load_row_decoder(),
  )
}

/// Generated from src/albedo_ext_mcp/loads/sql/record.sql
pub fn record(
  db db: sqlight.Connection,
  session session: String,
  server server: String,
  loaded loaded: Int,
  now now: Int,
) -> Result(Nil, String) {
  albedo_sqlite.run(
    "INSERT INTO mcp_loads(session, server, loaded, first_at, last_at) SELECT @session, @server, @loaded, MAX(@now, COALESCE(MAX(first_at) + 1, 0)), @now FROM mcp_loads WHERE session = @session ON CONFLICT(session, server) DO UPDATE SET loaded = excluded.loaded, last_at = excluded.last_at",
    on: db,
    with: [
      sqlight.text(session),
      sqlight.text(server),
      sqlight.int(loaded),
      sqlight.int(now),
    ],
  )
}

/// Generated from src/albedo_ext_mcp/loads/sql/reset.sql
pub fn reset(
  db db: sqlight.Connection,
  session session: String,
) -> Result(Nil, String) {
  albedo_sqlite.run(
    "UPDATE mcp_loads SET loaded = 0 WHERE session = @session AND loaded = 1",
    on: db,
    with: [sqlight.text(session)],
  )
}
