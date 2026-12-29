import albedo_sqlite
import albedo_sqlite/marmot_script
import gleam/dynamic/decode
import gleam/option.{type Option}
import sqlight

/// Shared return type for queries in this directory:
///   src/albedo/records/usage/session_cost/sql/cached_all.sql
///   src/albedo/records/usage/session_cost/sql/cached_sessions.sql
pub type CachedRow {
  CachedRow(
    session: String,
    valid: Int,
    usd: Option(Float),
    requests: Int,
    through: Int,
  )
}

fn cached_row_decoder() -> decode.Decoder(CachedRow) {
  use session <- decode.field(0, decode.string)
  use valid <- decode.field(1, decode.int)
  use usd <- decode.field(2, decode.optional(decode.float))
  use requests <- decode.field(3, decode.int)
  use through <- decode.field(4, decode.int)
  decode.success(CachedRow(session:, valid:, usd:, requests:, through:))
}

/// Generated from src/albedo/records/usage/session_cost/sql/cached_all.sql
pub fn cached_all(
  db db: sqlight.Connection,
  catalog catalog: String,
) -> Result(List(CachedRow), String) {
  albedo_sqlite.rows(
    "WITH target(session) AS (SELECT DISTINCT session FROM provider_requests) SELECT t.session AS session, c.session IS NOT NULL AND c.requests = ( SELECT COUNT(*) FROM provider_requests p WHERE p.session = t.session AND p.id <= c.through ) AS valid, c.usd AS usd, COALESCE(c.requests, 0) AS requests, COALESCE(c.through, 0) AS through FROM target t LEFT JOIN suite_session_costs c ON c.session = t.session AND c.catalog = @catalog",
    on: db,
    with: [sqlight.text(catalog)],
    expecting: cached_row_decoder(),
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/cached_sessions.sql
pub fn cached_sessions(
  db db: sqlight.Connection,
  sessions sessions: String,
  catalog catalog: String,
) -> Result(List(CachedRow), String) {
  albedo_sqlite.rows(
    "WITH target(session) AS (SELECT DISTINCT value FROM json_each(@sessions)) SELECT t.session AS session, c.session IS NOT NULL AND c.requests = ( SELECT COUNT(*) FROM provider_requests p WHERE p.session = t.session AND p.id <= c.through ) AS valid, c.usd AS usd, COALESCE(c.requests, 0) AS requests, COALESCE(c.through, 0) AS through FROM target t LEFT JOIN suite_session_costs c ON c.session = t.session AND c.catalog = @catalog",
    on: db,
    with: [sqlight.text(sessions), sqlight.text(catalog)],
    expecting: cached_row_decoder(),
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/initialise_schema.sql
pub fn initialise_schema(db db: sqlight.Connection) -> Result(Nil, String) {
  albedo_sqlite.exec(
    marmot_script.source(
      "src/albedo/records/usage/session_cost/sql/initialise_schema.sql",
      "CREATE TABLE IF NOT EXISTS suite_session_costs(session TEXT PRIMARY KEY, catalog TEXT NOT NULL, usd REAL, requests INTEGER NOT NULL, through INTEGER NOT NULL);",
    ),
    on: db,
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/pending_counts.sql
pub type PendingCountsRow {
  PendingCountsRow(session: String, count: Int, through: Int)
}

/// Generated from src/albedo/records/usage/session_cost/sql/pending_counts.sql
pub fn pending_counts(
  db db: sqlight.Connection,
  after after: String,
) -> Result(List(PendingCountsRow), String) {
  albedo_sqlite.rows(
    "WITH after(session, id) AS ( SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(@after) ) SELECT p.session AS session, COUNT(*) AS count, MAX(p.id) AS through FROM after a JOIN provider_requests p ON p.session = a.session AND p.id > a.id GROUP BY p.session",
    on: db,
    with: [sqlight.text(after)],
    expecting: {
      use session <- decode.field(0, decode.string)
      use count <- decode.field(1, decode.int)
      use through <- decode.field(2, decode.int)
      decode.success(PendingCountsRow(session:, count:, through:))
    },
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/pending_rows.sql
pub type PendingRowsRow {
  PendingRowsRow(
    session: String,
    profile: String,
    provider: String,
    model: String,
    input_tokens: Option(Int),
    cached_input_tokens: Option(Int),
    cache_creation_tokens: Option(Int),
    cache_write_5m_tokens: Option(Int),
    cache_write_1h_tokens: Option(Int),
    output_tokens: Option(Int),
    outcome: String,
    cost: Option(String),
    count: Int,
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/pending_rows.sql
pub fn pending_rows(
  db db: sqlight.Connection,
  after after: String,
) -> Result(List(PendingRowsRow), String) {
  albedo_sqlite.rows(
    "WITH after(session, id) AS ( SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(@after) ) SELECT p.session AS session, p.profile, p.provider, p.model, p.input_tokens, p.cached_input_tokens, p.cache_creation_tokens, p.cache_write_5m_tokens, p.cache_write_1h_tokens, p.output_tokens, p.outcome, p.cost, COUNT(*) AS count FROM after a JOIN provider_requests p ON p.session = a.session AND p.id > a.id GROUP BY p.session, p.profile, p.provider, p.model, p.input_tokens, p.cached_input_tokens, p.cache_creation_tokens, p.cache_write_5m_tokens, p.cache_write_1h_tokens, p.output_tokens, p.outcome, p.cost",
    on: db,
    with: [sqlight.text(after)],
    expecting: {
      use session <- decode.field(0, decode.string)
      use profile <- decode.field(1, decode.string)
      use provider <- decode.field(2, decode.string)
      use model <- decode.field(3, decode.string)
      use input_tokens <- decode.field(4, decode.optional(decode.int))
      use cached_input_tokens <- decode.field(5, decode.optional(decode.int))
      use cache_creation_tokens <- decode.field(6, decode.optional(decode.int))
      use cache_write_5m_tokens <- decode.field(7, decode.optional(decode.int))
      use cache_write_1h_tokens <- decode.field(8, decode.optional(decode.int))
      use output_tokens <- decode.field(9, decode.optional(decode.int))
      use outcome <- decode.field(10, decode.string)
      use cost <- decode.field(11, decode.optional(decode.string))
      use count <- decode.field(12, decode.int)
      decode.success(PendingRowsRow(
        session:,
        profile:,
        provider:,
        model:,
        input_tokens:,
        cached_input_tokens:,
        cache_creation_tokens:,
        cache_write_5m_tokens:,
        cache_write_1h_tokens:,
        output_tokens:,
        outcome:,
        cost:,
        count:,
      ))
    },
  )
}

/// Generated from src/albedo/records/usage/session_cost/sql/save.sql
pub fn save(
  db db: sqlight.Connection,
  session session: String,
  catalog catalog: String,
  usd usd: Option(Float),
  requests requests: Int,
  through through: Int,
) -> Result(Nil, String) {
  albedo_sqlite.run(
    "INSERT INTO suite_session_costs(session, catalog, usd, requests, through) VALUES(@session, @catalog, @usd, @requests, @through) ON CONFLICT(session) DO UPDATE SET catalog = excluded.catalog, usd = excluded.usd, requests = excluded.requests, through = excluded.through WHERE excluded.catalog <> suite_session_costs.catalog OR excluded.through >= suite_session_costs.through",
    on: db,
    with: [
      sqlight.text(session),
      sqlight.text(catalog),
      sqlight.nullable(sqlight.float, usd),
      sqlight.int(requests),
      sqlight.int(through),
    ],
  )
}
