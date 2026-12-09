import albedo_sqlite
import gleam/dynamic/decode
import gleam/option.{type Option}
import sqlight

/// Generated from src/albedo/usage/usage_profile/sql/hours.sql
pub type HoursRow {
  HoursRow(day: Int, input_tokens: Int, output_tokens: Int, calls: Int)
}

/// Generated from src/albedo/usage/usage_profile/sql/hours.sql
pub fn hours(
  db db: sqlight.Connection,
  offset_ms offset_ms: Int,
) -> Result(List(HoursRow), String) {
  albedo_sqlite.rows(
    "SELECT (hour_ms + @offset_ms) / 86400000 AS day, CAST(input_tokens AS INTEGER) AS input_tokens, CAST(output_tokens AS INTEGER) AS output_tokens, CAST(calls AS INTEGER) AS calls FROM usage_hours ORDER BY 1",
    on: db,
    with: [sqlight.int(offset_ms)],
    expecting: {
      use day <- decode.field(0, decode.int)
      use input_tokens <- decode.field(1, decode.int)
      use output_tokens <- decode.field(2, decode.int)
      use calls <- decode.field(3, decode.int)
      decode.success(HoursRow(day:, input_tokens:, output_tokens:, calls:))
    },
  )
}

/// Generated from src/albedo/usage/usage_profile/sql/longest_turn.sql
pub fn longest_turn(
  db db: sqlight.Connection,
) -> Result(List(Option(Int)), String) {
  albedo_sqlite.rows(
    "SELECT CAST(MAX(ended_at - started_at) AS INTEGER) AS longest FROM input_turns WHERE state = 'completed' AND ended_at IS NOT NULL",
    on: db,
    with: [],
    expecting: decode.field(0, decode.optional(decode.int), decode.success),
  )
}
