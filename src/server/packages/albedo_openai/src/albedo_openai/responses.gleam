import albedo_json/decoding
import albedo_json/fields
import albedo_model as types
import albedo_model/cost
import albedo_model/replay
import albedo_openai/generated/protocol as api
import albedo_openai/refusal
import albedo_openai/stream_failure
import gleam/dict.{type Dict}
import gleam/dynamic
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

pub opaque type State {
  State(
    response_id: Option(String),
    streamed_output: Dict(Int, dynamic.Dynamic),
    terminal: Bool,
    /// Each streaming call's tool name, by output index, from when it was
    /// added; its argument deltas carry only the index.
    call_names: Dict(Int, String),
    /// Output index by item id, for servers that leave `output_index` off
    /// their events but name the item on each delta.
    item_indices: Dict(String, Int),
    /// The index an item added without an `output_index` takes.
    next_index: Int,
    /// How the frames of this route name a price, when they name one.
    cost: cost.Reader,
  )
}

pub fn new(reader: cost.Reader) -> State {
  State(None, dict.new(), False, dict.new(), dict.new(), 0, reader)
}

pub fn feed(
  state: State,
  data: String,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let State(terminal:, ..) = state
  case terminal {
    True -> Error(types.InvalidEvent("response event after terminal event"))
    False ->
      case fields.event(data) {
        Ok(#(kind, value)) -> dispatch(state, kind, value)
        Error(Nil) ->
          json.parse(data, {
            use event <- decode.then(api.kind_decoder())
            decode.map(decode.dynamic, fn(value) { #(event.type_, value) })
          })
          |> result.map_error(fn(error) {
            types.InvalidEvent(
              "invalid Responses event: " <> decoding.json_error(error),
            )
          })
          |> result.try(fn(event) { dispatch(state, event.0, event.1) })
      }
  }
}

fn dispatch(
  state: State,
  kind: String,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use #(state, events, turn) <- result.try(dispatch_kind(state, kind, value))
  // A frame that carries usage can also carry a charge. Copilot names the
  // charge in the terminal frame.
  Ok(#(state, list.append(events, cost.event(state.cost, value)), turn))
}

fn dispatch_kind(
  state: State,
  kind: String,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  case kind {
    "response.created" -> created(state, value)
    "response.output_text.delta" -> text_delta(state, value)
    "response.reasoning_summary_part.added" -> summary_part_added(state, value)
    "response.reasoning_summary_text.delta" ->
      reasoning_delta(state, value, "response.reasoning_summary_text.delta")
    // Open Responses, which albedo's proxy speaks, names it without `_text`.
    "response.reasoning_text.delta" | "response.reasoning.delta" ->
      reasoning_delta(state, value, kind)
    "response.output_item.added" -> output_item_added(state, value)
    "response.function_call_arguments.delta" -> arguments_delta(state, value)
    "response.output_item.done" -> output_item_done(state, value)
    "response.completed" -> completed(state, value)
    "response.incomplete" -> incomplete(state, value)
    "response.failed" -> failed(value)
    "error" -> provider_error(value)
    "response.audio.delta"
    | "response.audio_transcript.delta"
    | "response.custom_tool_call_input.delta" ->
      Error(types.Unsupported("unsupported Responses semantic event: " <> kind))
    _ -> Ok(#(state, [], None))
  }
}

fn created(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use event <- result.try(run(value, api.created_decoder(), "response.created"))
  let id = option.flatten(event.response.id)
  let #(state, events) = record_id(state, id)
  Ok(#(state, events, None))
}

fn text_delta(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let decoder =
    decode.map(api.text_delta_decoder(), fn(event) {
      #(
        option.flatten(event.output_index),
        option.flatten(event.item_id),
        option.unwrap(event.content_index, 0),
        event.delta,
      )
    })
  let context = "response.output_text.delta"
  let fast = {
    use #(output_index, item_id, delta) <- result.try(delta_fields(value))
    use content_index <- result.map(fields.int_or(value, "content_index", 0))
    #(output_index, item_id, content_index, delta)
  }
  use #(output_index, item_id, content_index, delta) <- result.try(read(
    fast,
    value,
    decoder,
    context,
  ))
  use index <- result.try(resolve_index(state, output_index, item_id, context))
  Ok(#(state, [types.TextDelta(index, content_index, delta)], None))
}

fn arguments_delta(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let decoder =
    decode.map(api.arguments_delta_decoder(), fn(event) {
      #(
        option.flatten(event.output_index),
        option.flatten(event.item_id),
        event.delta,
      )
    })
  let context = "response.function_call_arguments.delta"
  use #(output_index, item_id, delta) <- result.try(read(
    delta_fields(value),
    value,
    decoder,
    context,
  ))
  use index <- result.try(resolve_index(state, output_index, item_id, context))
  let name = dict.get(state.call_names, index) |> result.unwrap("")
  Ok(#(state, [types.ArgumentsDelta(index, name, delta)], None))
}

/// A delta event's `output_index`, `item_id` and `delta`, read without a
/// decoder when they have the types the delta decoders require.
fn delta_fields(
  value: dynamic.Dynamic,
) -> Result(#(Option(Int), Option(String), String), Nil) {
  use output_index <- result.try(fields.optional_int(value, "output_index"))
  use item_id <- result.try(fields.optional_string(value, "item_id"))
  use delta <- result.map(fields.string(value, "delta"))
  #(output_index, item_id, delta)
}

/// A function call's item opens with its name and call id, before any of its
/// arguments.
fn output_item_added(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use event <- result.try(run(
    value,
    api.item_added_decoder(),
    "response.output_item.added",
  ))
  let index =
    option.unwrap(option.flatten(event.output_index), state.next_index)
  let item = event.item
  let id = option.flatten(item.id)
  let name = option.unwrap(item.name, "")
  let call_id = option.unwrap(option.flatten(item.call_id), "")
  let item_indices = case id {
    Some(id) -> dict.insert(state.item_indices, id, index)
    None -> state.item_indices
  }
  let state =
    State(
      ..state,
      item_indices:,
      next_index: int.max(state.next_index, index + 1),
    )
  case item.type_, name {
    "function_call", name if name != "" -> {
      let call_names = dict.insert(state.call_names, index, name)
      let events = case call_id {
        "" -> []
        call_id -> [types.CallStarted(index, call_id, name)]
      }
      Ok(#(State(..state, call_names:), events, None))
    }
    _, _ -> Ok(#(state, [], None))
  }
}

fn output_item_done(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let context = "response.output_item.done"
  use event <- result.try(run(value, api.item_done_decoder(), context))
  use index <- result.try(resolve_index(
    state,
    option.flatten(event.output_index),
    option.flatten(event.item.id),
    context,
  ))
  let streamed_output =
    dict.insert(state.streamed_output, index, event.raw_item)
  Ok(#(State(..state, streamed_output: streamed_output), [], None))
}

/// The output index an event is about: the one it carries, else the one its
/// item was added at. Some servers (llama.cpp's) send only the item id.
fn resolve_index(
  state: State,
  output_index: Option(Int),
  item_id: Option(String),
  context: String,
) -> Result(Int, types.Error) {
  let by_id = case item_id {
    Some(id) -> dict.get(state.item_indices, id) |> option.from_result
    None -> None
  }
  case output_index, by_id {
    Some(index), _ | None, Some(index) -> Ok(index)
    None, None ->
      Error(types.InvalidEvent(
        context <> ": no output_index, and no known item_id to place it by",
      ))
  }
}

/// Summary parts arrive as separate paragraphs with no separator in their
/// deltas; every part after the first opens with a paragraph break.
fn summary_part_added(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use index <- result.try(run(
    value,
    api.summary_part_decoder(),
    "response.reasoning_summary_part.added",
  ))
  case index.summary_index > 0 {
    True -> Ok(#(state, [types.ThinkingDelta("\n\n")], None))
    False -> Ok(#(state, [], None))
  }
}

fn reasoning_delta(
  state: State,
  value: dynamic.Dynamic,
  context: String,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let decoder =
    decode.map(api.reasoning_delta_decoder(), fn(event) {
      types.ThinkingDelta(event.delta)
    })
  let fast = fields.string(value, "delta") |> result.map(types.ThinkingDelta)
  use event <- result.try(read(fast, value, decoder, context))
  Ok(#(state, [event], None))
}

fn completed(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use response <- result.try(run(value, terminal(False), "response.completed"))
  let #(state, started) = record_id(state, option.flatten(response.id))
  let authoritative = case response.output {
    [] ->
      state.streamed_output
      |> dict.to_list
      |> list.sort(fn(a, b) { int.compare(a.0, b.0) })
    output -> list.index_map(output, fn(value, index) { #(index, value) })
  }
  use output <- result.try(
    replay_output(list.map(authoritative, fn(entry) { entry.1 })),
  )
  use #(tools, call_indices) <- result.try(function_calls(authoritative))
  let finish = case tools {
    [] -> types.Complete
    _ -> types.ToolCalls
  }
  Ok(#(
    State(..state, terminal: True),
    list.append(started, served(response)),
    Some(types.Turn(
      state.response_id,
      output,
      tools,
      response.usage,
      finish,
      None,
      call_indices,
      None,
    )),
  ))
}

fn incomplete(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use response <- result.try(run(value, terminal(True), "response.incomplete"))
  let #(state, started) = record_id(state, option.flatten(response.id))
  let #(finish, output) = case option.flatten(response.incomplete_details) {
    Some(api.IncompleteDetails("max_output_tokens")) -> #(
      types.LengthLimit,
      response.output,
    )
    Some(api.IncompleteDetails("content_filter")) -> {
      let #(output, explanation) = split_refusals(response.output)
      #(types.content_filtered(None, Some(explanation)), output)
    }
    Some(details) -> #(types.OtherFinish(details.reason), response.output)
    None -> #(types.OtherFinish("incomplete"), response.output)
  }
  use output <- result.try(replay_output(output))
  Ok(#(
    State(..state, terminal: True),
    list.append(started, served(response)),
    Some(types.Turn(
      state.response_id,
      output,
      [],
      response.usage,
      finish,
      None,
      [],
      None,
    )),
  ))
}

/// The output without its `refusal` parts, and the text of those parts. In a
/// response a content filter ended they explain the block. The model did not
/// say them, so they are not replayed as its words.
fn split_refusals(
  output: List(dynamic.Dynamic),
) -> #(List(dynamic.Dynamic), String) {
  let #(explanation, items) =
    list.map_fold(output, "", fn(explanation, item) {
      let parts =
        decode.run(item, api.content_decoder())
        |> result.map(fn(content) { content.content })
        |> result.unwrap([])
      let refusal = fn(part) {
        decode.run(part, api.refusal_decoder())
        |> result.map(fn(found) { found.refusal })
      }
      let kept = list.filter(parts, fn(part) { result.is_error(refusal(part)) })
      let explanation =
        explanation <> string.concat(list.filter_map(parts, refusal))
      case kept {
        _ if kept == parts -> #(explanation, [item])
        [] -> #(explanation, [])
        _ -> #(explanation, [with_content(item, kept)])
      }
    })
  #(list.flatten(items), explanation)
}

fn with_content(
  item: dynamic.Dynamic,
  parts: List(dynamic.Dynamic),
) -> dynamic.Dynamic {
  decode.run(item, decode.dict(decode.string, decode.dynamic))
  |> result.unwrap(dict.new())
  |> dict.insert("content", dynamic.list(parts))
  |> dict.to_list
  |> list.map(fn(field) { #(dynamic.string(field.0), field.1) })
  |> dynamic.properties
}

fn failed(value: dynamic.Dynamic) -> Result(a, types.Error) {
  let response =
    decode.run(value, api.failed_decoder())
    |> result.map(fn(event) { event.response })
    |> result.unwrap(value)
  provider_failure(response, "response.failed")
}

/// An `error` event carries its fields at the top, as the Responses stream
/// documents, or nested under `error` the way an error body nests it.
fn provider_error(value: dynamic.Dynamic) -> Result(a, types.Error) {
  provider_failure(value, "error")
}

/// An event of an unknown shape is reported without its raw payload.
fn provider_failure(
  error: dynamic.Dynamic,
  context: String,
) -> Result(a, types.Error) {
  Error(refusal.event(error, stream_failure.describe(error, context)))
}

fn terminal(incomplete: Bool) -> decode.Decoder(api.Response) {
  let usage =
    types.usage_decoder(
      "input_tokens",
      "output_tokens",
      "input_tokens_details",
      "output_tokens_details",
    )
  let response =
    api.response_decoder(usage, fn(response) {
      case incomplete, option.flatten(response.incomplete_details) {
        True, None -> decode.failure(response, "incomplete_details")
        _, _ -> decode.success(response)
      }
    })
  decode.map(api.terminal_decoder(response), fn(event) { event.response })
}

fn run(
  value: dynamic.Dynamic,
  decoder: decode.Decoder(a),
  context: String,
) -> Result(a, types.Error) {
  decode.run(value, decoder)
  |> result.map_error(fn(error) {
    types.InvalidEvent(context <> ": " <> decoding.decode_errors(error))
  })
}

/// `fast` when it read the event, else what `decoder` makes of it.
fn read(
  fast: Result(a, Nil),
  value: dynamic.Dynamic,
  decoder: decode.Decoder(a),
  context: String,
) -> Result(a, types.Error) {
  case fast {
    Ok(read) -> Ok(read)
    Error(Nil) -> run(value, decoder, context)
  }
}

/// The model a finished response names. `response.created` can still repeat
/// the requested one, so only an end is believed.
fn served(response: api.Response) -> List(types.Event) {
  case option.flatten(response.model) {
    Some(_) as model -> [types.Served(model, None)]
    None -> []
  }
}

fn record_id(
  state: State,
  incoming: Option(String),
) -> #(State, List(types.Event)) {
  let #(id, events) = types.merge_response_id(state.response_id, incoming)
  #(State(..state, response_id: id), events)
}

fn replay_output(
  values: List(dynamic.Dynamic),
) -> Result(List(types.ReplayItem), types.Error) {
  list.try_map(values, run(
    _,
    types.replay_decoder(types.Responses),
    "invalid response output item",
  ))
}

fn function_calls(
  values: List(#(Int, dynamic.Dynamic)),
) -> Result(#(List(types.ToolCall), List(#(String, Int))), types.Error) {
  list.try_fold(values, #([], []), fn(acc, indexed_value) {
    let #(calls, call_indices) = acc
    let #(index, value) = indexed_value
    use kind <- result.try(run(
      value,
      api.kind_decoder(),
      "response output item",
    ))
    case kind.type_ {
      "function_call" -> {
        use call <- result.try(run(
          value,
          replay.function_call_decoder(),
          "function_call output item",
        ))
        Ok(#([call, ..calls], [#(call.id, index), ..call_indices]))
      }
      _ -> Ok(acc)
    }
  })
  |> result.map(fn(acc) { #(list.reverse(acc.0), list.reverse(acc.1)) })
}
