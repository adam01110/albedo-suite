//// The model's own Gemini parts (albedo-suite): a reduced turn records them
//// with each thought signature Google issued, and a replay returns them
//// unmodified, with no signature where it issued none. Function results name
//// the call they answer and carry their media where the model reads it. See
//// docs/zed.md, "Gemini".

import albedo_gemini/generated/protocol
import albedo_model as types
import gleam/dynamic/decode
import gleam/json.{type Json}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/string

/// The detail type a replayed turn carries its model parts under.
const parts_detail = "vertex.parts"

/// Models that take tool-result media as sibling parts of the function
/// response; every other model nests it under `functionResponse.parts`, as
/// Google documents for Gemini 3 and later.
const sibling_media_models = [
  "gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.5-flash-lite",
]

/// One text or thought part, or None for an empty one without a signature.
pub fn text(
  text: String,
  thought: Bool,
  signature: Option(String),
) -> Option(Json) {
  case text, signature {
    "", None -> None
    _, _ ->
      Some(
        json.object([
          #("text", json.string(text)),
          ..list.append(
            case thought {
              True -> [#("thought", json.bool(True))]
              False -> []
            },
            signed(signature),
          )
        ]),
      )
  }
}

/// One function call part; `arguments` is a JSON object.
pub fn call(
  id: String,
  name: String,
  arguments: Json,
  signature: Option(String),
) -> Json {
  json.object([
    #(
      "functionCall",
      json.object([
        #("name", json.string(name)),
        #("args", arguments),
        #("id", json.string(id)),
      ]),
    ),
    ..signed(signature)
  ])
}

fn signed(signature: Option(String)) -> List(#(String, Json)) {
  case signature {
    Some(signature) -> [#("thoughtSignature", json.string(signature))]
    None -> []
  }
}

/// A replay message's details holding `parts`, in arrival order.
pub fn details(parts: List(Json)) -> Option(Json) {
  case parts {
    [] -> None
    parts ->
      Some(
        json.preprocessed_array([
          json.object([
            #("type", json.string(parts_detail)),
            #("parts", json.preprocessed_array(parts)),
          ]),
        ]),
      )
  }
}

/// Reads the parts `details` recorded; any other detail is skipped.
pub fn detail_decoder() -> decode.Decoder(Option(List(Json))) {
  use kind <- decode.field("type", decode.string)
  use parts <- decode.optional_field("parts", [], decode.list(decode.dynamic))
  decode.success(case kind == parts_detail {
    True -> Some(list.map(parts, types.encode_value))
    False -> None
  })
}

/// Whether `model` reads a tool result's media beside the function response
/// rather than inside it.
pub fn sibling_media(model: String) -> Bool {
  list.contains(sibling_media_models, string.lowercase(model))
}

/// The function response to call `id`, with `media` nested in it unless
/// `model` reads media beside it.
pub fn function_result(
  model: String,
  id: String,
  name: String,
  output: String,
  media: List(Json),
) -> Json {
  let nested = case sibling_media(model) {
    True -> []
    False -> [#("parts", json.preprocessed_array(media))]
  }
  json.object([
    #(
      "functionResponse",
      json.object([
        #("name", json.string(name)),
        #("id", json.string(id)),
        #("response", protocol.encode_output(protocol.Output(output))),
        ..nested
      ]),
    ),
  ])
}
