//// An incremental Server-Sent Events parser. `feed` takes the bytes of a
//// response body as they arrive, split anywhere, and returns the events they
//// complete; `finish` flushes the last one when the body ends. Only newly
//// received bytes are searched for line endings, and an event larger than
//// the parser's limit is refused rather than buffered.

import albedo_bytes as byte_ops
import gleam/bit_array
import gleam/bool
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

pub opaque type Parser {
  Parser(
    fragments: List(BitArray),
    line_bytes: Int,
    pending_cr: Bool,
    bom_prefix: BitArray,
    bom_handled: Bool,
    name: String,
    data: List(String),
    event_bytes: Int,
    limit: Int,
    ndjson: Bool,
    /// The `id` field of the event being read, and of the last one dispatched.
    pending_id: String,
    last_id: String,
    retry: Option(Int),
  )
}

pub type Event {
  Event(name: String, data: String)
}

pub type Error {
  EventTooLarge
  InvalidUtf8
  Malformed(String)
}

fn field(line: String) -> #(String, String) {
  // Only these fields are consumed. Byte prefixes also match a colon followed
  // by a combining mark, which grapheme-aware string splitting would skip.
  let #(name, value) = case line {
    "data:" <> value -> #("data", value)
    "event:" <> value -> #("event", value)
    "id:" <> value -> #("id", value)
    "retry:" <> value -> #("retry", value)
    _ -> #(line, "")
  }
  #(name, case value {
    " " <> rest -> rest
    _ -> value
  })
}

pub fn new(max_event_bytes: Int) -> Parser {
  case max_event_bytes < 1 {
    True -> {
      // nolint: avoid_panic -- Public non-Result constructor rejects invalid static limit < 1.
      panic as "max_event_bytes must be >= 1"
    }
    False -> Nil
  }
  Parser(
    [],
    0,
    False,
    <<>>,
    False,
    "",
    [],
    0,
    max_event_bytes,
    False,
    "",
    "",
    None,
  )
}

/// Frames one JSON value per line with the same UTF-8 and size bounds as SSE.
pub fn new_ndjson(max_event_bytes: Int) -> Parser {
  Parser(..new(max_event_bytes), ndjson: True)
}

/// The id of the last event dispatched, "" before any; a stream resumes from
/// it with `Last-Event-ID`.
pub fn last_event_id(parser: Parser) -> String {
  parser.last_id
}

/// The reconnection delay in ms the stream's last `retry` field set.
pub fn retry(parser: Parser) -> Option(Int) {
  parser.retry
}

pub fn feed(
  parser: Parser,
  chunk: BitArray,
) -> Result(#(Parser, List(Event)), Error) {
  use _ <- result.try(case bit_array.bit_size(chunk) % 8 {
    0 -> Ok(Nil)
    _ -> Error(InvalidUtf8)
  })
  case parser.bom_handled {
    True -> resume(parser, chunk, [])
    False -> {
      let bytes = case parser.bom_prefix {
        <<>> -> chunk
        prefix -> bit_array.append(prefix, chunk)
      }
      case bytes {
        <<>> | <<0xEF>> | <<0xEF, 0xBB>> ->
          Ok(#(Parser(..parser, bom_prefix: byte_ops.compact(bytes)), []))
        <<0xEF, 0xBB, 0xBF, rest:bytes>> ->
          resume(
            Parser(..parser, bom_prefix: <<>>, bom_handled: True),
            rest,
            [],
          )
        _ ->
          resume(
            Parser(..parser, bom_prefix: <<>>, bom_handled: True),
            bytes,
            [],
          )
      }
    }
  }
}

fn resume(
  parser: Parser,
  chunk: BitArray,
  events: List(Event),
) -> Result(#(Parser, List(Event)), Error) {
  case parser.pending_cr, chunk {
    True, <<>> -> Ok(#(parser, list.reverse(events)))
    True, _ -> {
      use #(parser, events) <- result.try(complete_line(parser, events))
      let chunk = case chunk {
        <<10, rest:bytes>> -> rest
        _ -> chunk
      }
      scan(parser, chunk, events)
    }
    False, _ -> scan(parser, chunk, events)
  }
}

fn scan(
  parser: Parser,
  chunk: BitArray,
  events: List(Event),
) -> Result(#(Parser, List(Event)), Error) {
  let offset = byte_ops.newline(chunk)
  let length = case offset {
    -1 -> bit_array.byte_size(chunk)
    _ -> offset
  }
  use <- bool.guard(
    when: parser.line_bytes + length > parser.limit,
    return: Error(EventTooLarge),
  )
  case chunk {
    <<prefix:bytes-size(length), rest:bytes>> ->
      scan_rest(parser, prefix, length, rest, events)
    _ -> Error(InvalidUtf8)
  }
}

fn scan_rest(
  parser: Parser,
  prefix: BitArray,
  length: Int,
  rest: BitArray,
  events: List(Event),
) -> Result(#(Parser, List(Event)), Error) {
  let fragments = case prefix {
    <<>> -> parser.fragments
    _ -> [byte_ops.compact(prefix), ..parser.fragments]
  }
  let parser =
    Parser(
      ..parser,
      fragments: fragments,
      line_bytes: parser.line_bytes + length,
    )
  case rest {
    <<>> -> Ok(#(parser, list.reverse(events)))
    <<13>> -> Ok(#(Parser(..parser, pending_cr: True), list.reverse(events)))
    _ -> {
      use #(parser, events) <- result.try(complete_line(parser, events))
      let rest = case rest {
        <<13, 10, tail:bytes>> -> tail
        <<_, tail:bytes>> -> tail
        _ -> <<>>
      }
      scan(parser, rest, events)
    }
  }
}

fn complete_line(
  parser: Parser,
  events: List(Event),
) -> Result(#(Parser, List(Event)), Error) {
  // A line that arrived in one chunk, as most do, is used without a copy.
  let bytes = case parser.fragments {
    [fragment] -> fragment
    fragments -> fragments |> list.reverse |> bit_array.concat
  }
  use line <- result.try(
    byte_ops.utf8(bytes) |> result.replace_error(InvalidUtf8),
  )
  // Comments are free; every other line counts toward the event budget.
  let bytes = parser.event_bytes + parser.line_bytes
  let parser = Parser(..parser, fragments: [], line_bytes: 0, pending_cr: False)
  case parser.ndjson {
    True -> ndjson_line(parser, events, line, bytes)
    False -> sse_line(parser, events, line, bytes)
  }
}

/// Each non-blank NDJSON line is one event; blank lines are skipped.
fn ndjson_line(
  parser: Parser,
  events: List(Event),
  line: String,
  bytes: Int,
) -> Result(#(Parser, List(Event)), Error) {
  case line {
    _ if bytes > parser.limit -> Error(EventTooLarge)
    "" -> Ok(#(parser, events))
    _ -> Ok(#(parser, [Event("", line), ..events]))
  }
}

fn sse_line(
  parser: Parser,
  events: List(Event),
  line: String,
  bytes: Int,
) -> Result(#(Parser, List(Event)), Error) {
  case line {
    "" -> Ok(dispatch(parser, events))
    ":" <> _ -> Ok(#(parser, events))
    _ if bytes > parser.limit -> Error(EventTooLarge)
    _ -> apply_field(Parser(..parser, event_bytes: bytes), events, line)
  }
}

fn apply_field(
  parser: Parser,
  events: List(Event),
  line: String,
) -> Result(#(Parser, List(Event)), Error) {
  case field(line) {
    #("data", value) ->
      Ok(#(Parser(..parser, data: [value, ..parser.data]), events))
    #("event", value) ->
      case string.contains(value, "\u{0000}") {
        True -> Error(Malformed("invalid SSE field: event"))
        False -> Ok(#(Parser(..parser, name: value), events))
      }
    // The SSE standard ignores an id with NUL and a retry that is not
    // all digits.
    #("id", value) ->
      case string.contains(value, "\u{0000}") {
        True -> Ok(#(parser, events))
        False -> Ok(#(Parser(..parser, pending_id: value), events))
      }
    #("retry", value) ->
      case all_digits(value), int.parse(value) {
        True, Ok(ms) -> Ok(#(Parser(..parser, retry: Some(ms)), events))
        _, _ -> Ok(#(parser, events))
      }
    _ -> Ok(#(parser, events))
  }
}

fn all_digits(value: String) -> Bool {
  value != ""
  && list.all(string.to_utf_codepoints(value), fn(point) {
    let code = string.utf_codepoint_to_int(point)
    code >= 48 && code <= 57
  })
}

fn dispatch(parser: Parser, events: List(Event)) -> #(Parser, List(Event)) {
  let parser = Parser(..parser, last_id: parser.pending_id)
  let events = case parser.data {
    [] -> events
    [data] -> [Event(parser.name, data), ..events]
    data -> [
      Event(parser.name, data |> list.reverse |> string.join("\n")),
      ..events
    ]
  }
  #(Parser(..parser, name: "", data: [], event_bytes: 0), events)
}

/// EOF flushes a final unterminated event; reducers still require a terminal event.
pub fn finish(parser: Parser) -> Result(List(Event), Error) {
  let parser = case parser.bom_prefix {
    <<>> -> parser
    prefix ->
      Parser(
        ..parser,
        fragments: [prefix],
        line_bytes: bit_array.byte_size(prefix),
      )
  }
  case parser.line_bytes > 0 || parser.pending_cr {
    True -> {
      use #(parser, events) <- result.try(complete_line(parser, []))
      Ok(dispatch(parser, events).1 |> list.reverse)
    }
    False -> Ok(dispatch(parser, []).1 |> list.reverse)
  }
}
