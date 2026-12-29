//// The reasoning items a bridged Responses turn issued, kept in its portable
//// chat message (albedo-suite): encrypted reasoning only continues a
//// conversation if the next request sends it back.

import albedo_model.{type Error, type Input, type ReplayItem} as types
import albedo_openai/generated/protocol as api
import gleam/dynamic/decode
import gleam/json.{type Json}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result

/// The detail type retained by earlier OpenCode Go histories.
const reasoning_detail = "openai.reasoning"

/// A replay message's details holding the reasoning items of `output`, whole.
pub fn details(output: List(ReplayItem)) -> Option(Json) {
  let reasoning =
    list.filter(output, fn(item) {
      types.inspect_item(item, api.kind_decoder()) == Ok(api.Kind("reasoning"))
    })
  case reasoning {
    [] -> None
    items ->
      Some(
        json.preprocessed_array([
          json.object([
            #("type", json.string(reasoning_detail)),
            #(
              "items",
              json.preprocessed_array(list.map(items, types.replay_json)),
            ),
          ]),
        ]),
      )
  }
}

/// Reads the items `details` recorded; any other detail is skipped.
pub fn detail_decoder() -> decode.Decoder(Option(List(Json))) {
  use kind <- decode.field("type", decode.string)
  use items <- decode.optional_field("items", [], decode.list(decode.dynamic))
  decode.success(case kind == reasoning_detail {
    True -> Some(list.map(items, types.encode_value))
    False -> None
  })
}

/// The recorded items as Responses input, in the order the provider issued
/// them: a reasoning item comes before the message it precedes.
pub fn inputs(details: List(List(Json))) -> Result(List(Input), Error) {
  use item <- list.try_map(list.flatten(details))
  json.parse(json.to_string(item), types.replay_decoder(types.Responses))
  |> result.map(types.Replay)
  |> result.replace_error(types.InvalidRequest(
    "could not replay a recorded reasoning item",
  ))
}
