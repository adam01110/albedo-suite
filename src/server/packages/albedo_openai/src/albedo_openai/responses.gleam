import albedo_json/decoding
import albedo_json/fields
import albedo_model as types
import albedo_model/cost
import albedo_model/replay
import albedo_openai/refusal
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

type Envelope {
  Envelope(kind: String, value: dynamic.Dynamic)
}

type Response {
  Response(
    id: Option(String),
    output: List(dynamic.Dynamic),
    usage: Option(types.Usage),
    incomplete_reason: Option(String),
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
        Ok(#(kind, value)) -> dispatch(state, Envelope(kind, value))
        Error(Nil) ->
          json.parse(data, envelope_decoder())
          |> result.map_error(fn(error) {
            types.InvalidEvent(
              "invalid Responses event: " <> decoding.json_error(error),
            )
          })
          |> result.try(dispatch(state, _))
      }
  }
}

fn envelope_decoder() -> decode.Decoder(Envelope) {
  use value <- decode.then(decode.dynamic)
  use kind <- decode.field("type", decode.string)
  decode.success(Envelope(kind, value))
}

fn dispatch(
  state: State,
  envelope: Envelope,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let Envelope(kind, value) = envelope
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
    "response.reasoning_text.delta" ->
      reasoning_delta(state, value, "response.reasoning_text.delta")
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
  let decoder =
    decode.at(
      ["response"],
      decode.optional_field(
        "id",
        None,
        decode.optional(decode.string),
        decode.success,
      ),
    )
  use id <- result.try(run(value, decoder, "response.created"))
  let #(state, events) = record_id(state, id)
  Ok(#(state, events, None))
}

fn text_delta(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let decoder = {
    use output_index <- decode.optional_field(
      "output_index",
      None,
      decode.optional(decode.int),
    )
    use item_id <- decode.optional_field(
      "item_id",
      None,
      decode.optional(decode.string),
    )
    use content_index <- decode.optional_field("content_index", 0, decode.int)
    use delta <- decode.field("delta", decode.string)
    decode.success(#(output_index, item_id, content_index, delta))
  }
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
  let decoder = {
    use output_index <- decode.optional_field(
      "output_index",
      None,
      decode.optional(decode.int),
    )
    use item_id <- decode.optional_field(
      "item_id",
      None,
      decode.optional(decode.string),
    )
    use delta <- decode.field("delta", decode.string)
    decode.success(#(output_index, item_id, delta))
  }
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
  let decoder = {
    use output_index <- decode.optional_field(
      "output_index",
      None,
      decode.optional(decode.int),
    )
    use #(kind, name, id, call_id) <- decode.field("item", {
      use kind <- decode.field("type", decode.string)
      use name <- decode.optional_field("name", "", decode.string)
      use id <- decode.optional_field(
        "id",
        None,
        decode.optional(decode.string),
      )
      use call_id <- decode.optional_field(
        "call_id",
        "",
        decode.optional(decode.string) |> decode.map(option.unwrap(_, "")),
      )
      decode.success(#(kind, name, id, call_id))
    })
    decode.success(#(output_index, kind, name, id, call_id))
  }
  use #(output_index, kind, name, id, call_id) <- result.try(run(
    value,
    decoder,
    "response.output_item.added",
  ))
  let index = option.unwrap(output_index, state.next_index)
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
  case kind, name {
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
  let decoder = {
    use output_index <- decode.optional_field(
      "output_index",
      None,
      decode.optional(decode.int),
    )
    use item <- decode.field("item", decode.dynamic)
    use item_id <- decode.subfield(
      ["item"],
      decode.optional_field(
        "id",
        None,
        decode.optional(decode.string),
        decode.success,
      ),
    )
    decode.success(#(output_index, item_id, item))
  }
  let context = "response.output_item.done"
  use #(output_index, item_id, item) <- result.try(run(value, decoder, context))
  use index <- result.try(resolve_index(state, output_index, item_id, context))
  let streamed_output = dict.insert(state.streamed_output, index, item)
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
    decode.at(["summary_index"], decode.int),
    "response.reasoning_summary_part.added",
  ))
  case index > 0 {
    True -> Ok(#(state, [types.ThinkingDelta("\n\n")], None))
    False -> Ok(#(state, [], None))
  }
}

fn reasoning_delta(
  state: State,
  value: dynamic.Dynamic,
  context: String,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  let decoder = {
    use delta <- decode.field("delta", decode.string)
    decode.success(types.ThinkingDelta(delta))
  }
  let fast = fields.string(value, "delta") |> result.map(types.ThinkingDelta)
  use event <- result.try(read(fast, value, decoder, context))
  Ok(#(state, [event], None))
}

fn completed(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use response <- result.try(run(
    value,
    decode.at(["response"], response_decoder(False)),
    "response.completed",
  ))
  let #(state, started) = record_id(state, response.id)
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
    started,
    Some(types.Turn(
      state.response_id,
      output,
      tools,
      response.usage,
      finish,
      None,
      call_indices,
    )),
  ))
}

fn incomplete(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use response <- result.try(run(
    value,
    decode.at(["response"], response_decoder(True)),
    "response.incomplete",
  ))
  let #(state, started) = record_id(state, response.id)
  use output <- result.try(replay_output(response.output))
  let finish = case response.incomplete_reason {
    Some("max_output_tokens") -> types.LengthLimit
    Some("content_filter") -> types.ContentFiltered
    Some(reason) -> types.OtherFinish(reason)
    None -> types.OtherFinish("incomplete")
  }
  Ok(#(
    State(..state, terminal: True),
    started,
    Some(
      types.Turn(
        state.response_id,
        output,
        [],
        response.usage,
        finish,
        None,
        [],
      ),
    ),
  ))
}

fn failed(value: dynamic.Dynamic) -> Result(a, types.Error) {
  let response =
    decode.run(value, decode.at(["response"], decode.dynamic))
    |> result.unwrap(value)
  provider_failure(response, "response.failed")
}

/// An `error` event carries its fields at the top, as the Responses stream
/// documents, or nested under `error` the way an error body nests it.
fn provider_error(value: dynamic.Dynamic) -> Result(a, types.Error) {
  provider_failure(value, "error")
}

/// A name a provider actually said: an empty one names nothing.
fn said() -> decode.Decoder(String) {
  use text <- decode.then(decode.string)
  case string.trim(text) {
    "" -> decode.failure(text, "non-empty string")
    _ -> decode.success(text)
  }
}

/// An event of an unknown shape is reported by its decode error rather than
/// its raw payload.
fn provider_failure(
  error: dynamic.Dynamic,
  context: String,
) -> Result(a, types.Error) {
  // Codex may name its failure only as a bare string or a code; neither shape,
  // nor an unknown one, has its raw payload dumped. Messages come before codes
  // at either level: the refusal decoder reads a message only from the nested
  // error object, so a top-level message is preferred over a nested code.
  let fallback =
    decode.one_of(decode.at(["error", "message"], said()), or: [
      decode.at(["message"], said()),
      decode.at(["error"], said()),
      decode.at(["error", "code"], decode.string),
      decode.at(["code"], decode.string),
    ])
  let fallback = case decode.run(error, fallback) {
    Ok(message) -> message
    Error(errors) -> "malformed " <> context <> ": " <> string.inspect(errors)
  }
  Error(refusal.event(error, fallback))
}

fn response_decoder(incomplete: Bool) -> decode.Decoder(Response) {
  use id <- decode.optional_field("id", None, decode.optional(decode.string))
  use output <- decode.field("output", decode.list(decode.dynamic))
  use usage <- decode.optional_field(
    "usage",
    None,
    decode.optional(types.usage_decoder(
      "input_tokens",
      "output_tokens",
      "input_tokens_details",
      "output_tokens_details",
    )),
  )
  use details <- decode.optional_field(
    "incomplete_details",
    None,
    decode.optional(decode.at(["reason"], decode.string)),
  )
  case incomplete, details {
    True, None ->
      decode.failure(Response(id, output, usage, details), "incomplete_details")
    _, _ -> decode.success(Response(id, output, usage, details))
  }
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
      decode.at(["type"], decode.string),
      "response output item",
    ))
    case kind {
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
