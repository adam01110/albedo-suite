import albedo_sqlite
import gleam/dynamic/decode
import gleam/option.{type Option}
import sqlight

/// Generated from src/albedo/records/history/tool_count/sql/total.sql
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

/// Generated from src/albedo/records/history/tool_count/sql/since.sql
pub type SinceRow {
  SinceRow(count: Int, through: Option(Int))
}

/// Generated from src/albedo/records/history/tool_count/sql/since.sql
pub fn since(
  db db: sqlight.Connection,
  session session: String,
  after after: Int,
) -> Result(List(SinceRow), String) {
  albedo_sqlite.rows(
    "SELECT COUNT(*) AS count, MAX(seq) AS through FROM transcript WHERE session = @session AND seq > @after AND substr(payload, 10, 11) = CAST('tool_output' AS BLOB)",
    on: db,
    with: [sqlight.text(session), sqlight.int(after)],
    expecting: {
      use count <- decode.field(0, decode.int)
      use through <- decode.field(1, decode.optional(decode.int))
      decode.success(SinceRow(count:, through:))
    },
  )
}
