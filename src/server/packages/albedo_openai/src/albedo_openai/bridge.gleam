//// The bridge between portable Chat Completions replay items and the Responses
//// wire: a ChatCompletions history replayed as Responses input, and a Responses
//// stream reduced back into one portable chat message.
////
//// A provider whose portable protocol is ChatCompletions but whose upstream
//// speaks Responses keeps one history shape across its routes, so switching
//// models keeps the conversation. OpenCode Go and GitHub Copilot both need it.

import albedo_json/decoding
import albedo_model.{
  Assistant, ChatCompletions, InvalidRequest, Replay, Responses,
} as types
import albedo_model/cost
import albedo_model/replay
import albedo_model_stream.{type Reducer}
import albedo_openai/generated/protocol as api
import albedo_openai/recorded_reasoning
import albedo_openai/stream as reducer
import gleam/dynamic
import gleam/dynamic/decode
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

/// Replays portable input as the Responses items they correspond to: a
/// ChatCompletions assistant message becomes its text and one `function_call`
/// item per tool call, and anything else passes through unchanged.
pub fn responses_inputs(
  inputs: List(types.Input),
) -> Result(List(types.Input), types.Error) {
  list.try_fold(inputs, [], fn(acc, input) {
    use items <- result.map(responses_input(input))
    list.append(list.reverse(items), acc)
  })
  |> result.map(list.reverse)
}

fn responses_input(
  input: types.Input,
) -> Result(List(types.Input), types.Error) {
  case input {
    Replay(item) ->
      case types.replay_protocol(item) {
        Responses -> Ok([Replay(item)])
        ChatCompletions -> {
          use message <- result.try(
            types.inspect_item(
              item,
              replay.message_decoder(recorded_reasoning.detail_decoder()),
            )
            |> result.replace_error(InvalidRequest(
              "replayed assistant message is not portable",
            )),
          )
          use reasoning <- result.try(recorded_reasoning.inputs(message.details))
          let text_inputs = case message.text {
            "" -> []
            text -> [Assistant(text)]
          }
          use call_inputs <- result.map(list.try_map(message.calls, call_item))
          list.flatten([reasoning, text_inputs, call_inputs])
        }
      }
    other -> Ok([other])
  }
}

fn call_item(call: types.ToolCall) -> Result(types.Input, types.Error) {
  let raw =
    api.encode_function_call(api.FunctionCall(
      call.id,
      call.name,
      call.arguments,
    ))
    |> json.to_string
  json.parse(raw, types.replay_decoder(Responses))
  |> result.map(Replay)
  |> result.replace_error(InvalidRequest(
    "could not encode tool call for the Responses route",
  ))
}

type TurnState {
  TurnState(inner: Reducer, thinking: List(String))
}

/// Reduces an OpenAI `/responses` SSE stream into a Turn whose replay item is a
/// single portable `ChatCompletions` assistant message. `reader` reads the
/// price of this route. A route that names no price gives `cost.none`.
pub fn responses_reducer(reader: cost.Reader) -> Reducer {
  albedo_model_stream.wrap(
    TurnState(reducer.reducer_with(Responses, reader), []),
    step,
    fn(_) { Error(types.UnexpectedEnd) },
  )
}

fn step(
  state: TurnState,
  data: String,
) -> Result(#(TurnState, List(types.Event), Option(types.Turn)), types.Error) {
  use #(next_inner, events, turn) <- result.try(state.inner.feed(data))
  let thinking =
    list.fold(events, state.thinking, fn(acc, event) {
      case event {
        types.ThinkingDelta(delta) -> [delta, ..acc]
        _ -> acc
      }
    })
  let next_state = TurnState(next_inner, thinking)
  case turn {
    None -> Ok(#(next_state, events, None))
    Some(turn) -> {
      use converted <- result.map(turn_to_chat(turn, thinking))
      #(next_state, events, Some(converted))
    }
  }
}

fn turn_to_chat(
  turn: types.Turn,
  thinking_chunks: List(String),
) -> Result(types.Turn, types.Error) {
  let text =
    turn.output
    |> list.map(item_text)
    |> string.concat
  let thinking = case thinking_chunks {
    [] ->
      turn.output
      |> list.map(item_thinking)
      |> list.filter(fn(s) { s != "" })
      |> string.join("\n\n")
    chunks -> chunks |> list.reverse |> string.concat
  }
  let calls = case turn.finish {
    types.ToolCalls -> turn.tool_calls
    _ -> []
  }
  let content = case text {
    "" -> json.null()
    _ -> json.string(text)
  }
  use item <- result.map(
    types.replay_from_json(
      ChatCompletions,
      replay.message(
        content,
        thinking,
        recorded_reasoning.details(turn.output),
        calls,
      ),
    )
    |> result.map_error(fn(error) {
      types.InvalidEvent(
        "could not build a portable replay message: "
        <> decoding.json_error(error),
      )
    }),
  )
  types.Turn(..turn, output: [item], tool_calls: calls)
}

fn item_text(item: types.ReplayItem) -> String {
  types.inspect_item(item, api.content_decoder())
  |> result.map(fn(content) { list.filter_map(content.content, fragment) })
  |> result.unwrap([])
  |> string.concat
}

fn fragment(
  value: dynamic.Dynamic,
) -> Result(String, List(decode.DecodeError)) {
  decode.run(value, api.fragment_decoder())
  |> result.map(fn(part) { part.text })
}

fn item_thinking(item: types.ReplayItem) -> String {
  case types.inspect_item(item, api.kind_decoder()) {
    Ok(api.Kind("reasoning")) -> {
      let parts = case types.inspect_item(item, api.summary_decoder()) {
        Ok(api.Summary([_, ..] as summary)) ->
          list.map(summary, fn(part) { part.text })
        _ ->
          types.inspect_item(item, api.content_decoder())
          |> result.try(fn(content) { list.try_map(content.content, fragment) })
          |> result.unwrap([])
      }
      string.join(parts, "\n\n")
    }
    _ -> ""
  }
}
