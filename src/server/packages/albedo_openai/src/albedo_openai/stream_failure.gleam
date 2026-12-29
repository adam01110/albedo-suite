//// What a Responses stream failure said when upstream's refusal decoder finds
//// no message in it (albedo-suite).

import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/string

/// Codex may name its failure only as a bare string, a `detail` or a code;
/// none of these, nor an unknown shape, has its raw payload dumped. Messages
/// come before codes at either level: the refusal decoder reads a message
/// only from the nested error object, so a top-level message is preferred
/// over a nested code. An unknown shape is reported by its decode error.
pub fn describe(error: Dynamic, context: String) -> String {
  let decoder =
    decode.one_of(decode.at(["error", "message"], said()), or: [
      decode.at(["message"], said()),
      decode.at(["error"], said()),
      decode.at(["detail"], said()),
      decode.at(["error", "code"], decode.string),
      decode.at(["code"], decode.string),
    ])
  case decode.run(error, decoder) {
    Ok(message) -> message
    Error(errors) -> "malformed " <> context <> ": " <> string.inspect(errors)
  }
}

/// A name a provider actually said: an empty one names nothing.
fn said() -> decode.Decoder(String) {
  use text <- decode.then(decode.string)
  case string.trim(text) {
    "" -> decode.failure(text, "non-empty string")
    _ -> decode.success(text)
  }
}
