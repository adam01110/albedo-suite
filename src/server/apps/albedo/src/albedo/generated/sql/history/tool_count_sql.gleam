import albedo_sqlite
import gleam/dynamic/decode
import sqlight

/// Generated from src/albedo/history/tool_count/sql/total.sql
pub fn total(
  db db: sqlight.Connection,
  session session: String,
) -> Result(List(Int), String) {
  albedo_sqlite.rows(
    "SELECT COUNT(*) AS total FROM transcript WHERE session = @session AND substr(payload, 10, 11) = CAST('tool_output' AS BLOB)",
    on: db,
    with: [sqlight.text(session)],
    expecting: decode.field(0, decode.int, decode.success),
  )
}
