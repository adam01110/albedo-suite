//// The suite's rules for a Responses request (albedo-suite): its messages are
//// typed items, and encrypted reasoning is requested only when it will be
//// replayed. `request` applies them.

import albedo_model.{type Input, type Request, Replay, Responses} as types
import albedo_openai/generated/protocol as api
import gleam/json.{type Json}
import gleam/list
import gleam/option.{None, Some}

/// A message carrying `text` as a typed content part rather than a bare
/// string. An assistant turn is output text, as the provider wrote it; every
/// other role is input text.
pub fn message(role: String, text: String) -> Json {
  parts_message(role, [
    case role {
      "assistant" ->
        json.object([
          #("type", json.string("output_text")),
          #("text", json.string(text)),
          #("annotations", json.preprocessed_array([])),
        ])
      _ -> api.encode_text_part(api.TextPart("input_text", text))
    },
  ])
}

/// A message of already typed content parts. Every input item names its type.
pub fn parts_message(role: String, parts: List(Json)) -> Json {
  json.object([
    #("type", json.string("message")),
    #("role", json.string(role)),
    #("content", json.preprocessed_array(parts)),
  ])
}

/// Asks for encrypted reasoning only when `request` reasons or replays a
/// reasoning item the provider issued, as the provider charges for it either
/// way.
pub fn without_unused_reasoning(
  fields: List(#(String, Json)),
  request: Request,
) -> List(#(String, Json)) {
  let reasons = case request.options.effort {
    None | Some(types.NoReasoning) -> list.any(request.input, replays_reasoning)
    Some(_) -> True
  }
  case reasons {
    True -> fields
    False -> list.filter(fields, fn(field) { field.0 != "include" })
  }
}

fn replays_reasoning(input: Input) -> Bool {
  case input {
    Replay(item) ->
      types.replay_protocol(item) == Responses
      && types.replay_has(item, "encrypted_content")
    _ -> False
  }
}
