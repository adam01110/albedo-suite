//// Gemini `streamGenerateContent` SSE chunks reduced to albedo events and a
//// chat-shaped replay message, which also records the model's own parts with
//// each thought signature it issued (albedo-suite, see `model_parts`).

import albedo_gemini/generated/protocol.{type Part, Part}
import albedo_gemini/model_parts
import albedo_gemini/refusal
import albedo_gemini/request
import albedo_json/decoding
import albedo_json/fields
import albedo_model as types
import albedo_model/replay
import albedo_model_stream.{type Reducer}
import gleam/bit_array
import gleam/bool
import gleam/crypto
import gleam/dynamic
import gleam/dynamic/decode
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

type Block {
  Text(text: List(String), thought: Bool, signature: Option(String))
  Call(call: types.ToolCall, signature: Option(String))
}

type State {
  State(blocks: List(Block), usage: Option(types.Usage), finish: Option(Stop))
}

/// A candidate's `finishReason`, and the `finishMessage` that explains it.
type Stop {
  Stop(reason: String, message: Option(String))
}

type Chunk {
  Chunk(
    parts: List(Part),
    finish: Option(Stop),
    usage: Option(types.Usage),
    blocked: Option(String),
  )
}

pub fn reducer() -> Reducer {
  albedo_model_stream.wrap(State([], None, None), step, finish)
}

fn step(
  state: State,
  data: String,
) -> Result(#(State, List(types.Event), Option(types.Turn)), types.Error) {
  use #(state, events) <- result.map(feed(state, data))
  #(state, events, None)
}

fn feed(
  state: State,
  data: String,
) -> Result(#(State, List(types.Event)), types.Error) {
  use value <- result.try(
    json.parse(data, decode.dynamic)
    |> result.map_error(fn(error) {
      types.InvalidEvent("invalid Gemini JSON: " <> decoding.json_error(error))
    }),
  )
  case text_chunk(value) {
    Ok(chunk) -> apply(state, chunk)
    Error(Nil) -> decode_chunk(state, value)
  }
}

fn decode_chunk(
  state: State,
  value: dynamic.Dynamic,
) -> Result(#(State, List(types.Event)), types.Error) {
  use <- bool.lazy_guard(!fields.absent(value, "error"), fn() {
    case decode.run(value, protocol.error_envelope_decoder()) {
      Ok(_) -> Error(refusal.event(value, "unknown Gemini stream error"))
      Error(_) -> Error(types.InvalidEvent("invalid Gemini stream error"))
    }
  })
  use chunk <- result.try(
    decode.run(value, protocol.chunk_decoder())
    |> result.replace_error(types.InvalidEvent("invalid Gemini stream chunk")),
  )
  apply(state, project(chunk))
}

/// Validate every candidate, but publish only the first.
fn project(chunk: protocol.Chunk) -> Chunk {
  let #(parts, finish) = case chunk.candidates {
    Some([first, ..]) -> {
      let parts = option.then(first.content, fn(content) { content.parts })
      let message = option.flatten(first.finish_message)
      #(
        option.unwrap(parts, []),
        option.map(first.finish_reason, Stop(_, message)),
      )
    }
    _ -> #([], None)
  }
  let usage =
    option.map(chunk.usage_metadata, fn(value) {
      to_usage(
        option.unwrap(value.prompt_token_count, 0),
        option.unwrap(value.candidates_token_count, 0),
        value.cached_content_token_count,
        value.thoughts_token_count,
      )
    })
  let blocked =
    option.then(chunk.prompt_feedback, fn(feedback) { feedback.block_reason })
  Chunk(parts, finish, usage, blocked)
}

fn apply(
  state: State,
  chunk: Chunk,
) -> Result(#(State, List(types.Event)), types.Error) {
  case chunk.blocked {
    Some(reason) -> Error(refusal.blocked(reason))
    None -> {
      let #(blocks, events) =
        list.fold(chunk.parts, #(state.blocks, []), fn(acc, part) {
          let #(blocks, new) = add(acc.0, part)
          #(blocks, list.append(acc.1, new))
        })
      Ok(#(
        State(
          blocks,
          option.or(chunk.usage, state.usage),
          option.or(chunk.finish, state.finish),
        ),
        events,
      ))
    }
  }
}

fn add(blocks: List(Block), part: Part) -> #(List(Block), List(types.Event)) {
  let signature = signature(part)
  let thought = part.thought == Some(True)
  case part.function_call, option.unwrap(part.text, "") {
    Some(call), _ -> {
      let id = option.unwrap(call.id, "")
      let name = call.name
      let arguments =
        option.unwrap(call.args, dynamic.properties([]))
        |> types.encode_value
        |> json.to_string
      let existing = calls(blocks)
      let index = list.length(existing)
      let id = case id == "" || list.any(existing, fn(call) { call.id == id }) {
        True -> call_id()
        False -> id
      }
      #([Call(types.ToolCall(id, name, arguments), signature), ..blocks], [
        types.CallStarted(index, id, name),
        types.ArgumentsDelta(index, name, arguments),
      ])
    }
    None, "" if signature == None -> #(blocks, [])
    None, text -> {
      let blocks = case blocks, signature {
        [Text(previous, was_thought, None), ..rest], None
          if was_thought == thought
        -> [Text([text, ..previous], thought, None), ..rest]
        _, _ -> [Text([text], thought, signature), ..blocks]
      }
      #(blocks, case text, thought {
        "", _ -> []
        _, True -> [types.ThinkingDelta(text)]
        _, False -> [types.TextDelta(0, 0, text)]
      })
    }
  }
}

/// The signature Google issued with a part; the contract leaves its type
/// open, and only text can be sent back.
fn signature(part: Part) -> Option(String) {
  use value <- option.then(part.thought_signature)
  decode.run(value, decode.string) |> option.from_result
}

fn calls(blocks: List(Block)) -> List(types.ToolCall) {
  blocks
  |> list.filter_map(fn(block) {
    case block {
      Call(call, _) -> Ok(call)
      _ -> Error(Nil)
    }
  })
  |> list.reverse
}

fn finish(state: State) -> Result(types.Turn, types.Error) {
  let blocks = list.reverse(state.blocks)
  case state.finish {
    // Even a nonempty body can be truncated midway through a function call.
    None -> Error(types.UnexpectedEnd)
    Some(stop) -> {
      let all_calls = calls(state.blocks)
      let finish = finish_reason(stop, all_calls)
      // The loop executes any nonempty tool_calls regardless of finish.
      // Never publish calls from a limited, filtered or failed completion.
      let calls = case finish {
        types.ToolCalls -> all_calls
        _ -> []
      }
      let joined = fn(pick) { blocks |> list.filter_map(pick) |> string.concat }
      let text =
        joined(fn(block) {
          case block {
            Text(chunks, False, _) -> Ok(flat(chunks))
            _ -> Error(Nil)
          }
        })
      let thinking =
        joined(fn(block) {
          case block {
            Text(chunks, True, _) -> Ok(flat(chunks))
            _ -> Error(Nil)
          }
        })
      use item <- result.map(
        types.replay_from_json(
          types.ChatCompletions,
          message(text, thinking, recorded(blocks, finish), calls),
        )
        |> result.map_error(fn(error) {
          types.InvalidEvent(
            "could not build the Gemini replay message: "
            <> decoding.json_error(error),
          )
        }),
      )
      let call_indices =
        list.index_map(calls, fn(call, index) { #(call.id, index) })
      types.Turn(
        None,
        [item],
        calls,
        state.usage,
        finish,
        None,
        call_indices,
        None,
      )
    }
  }
}

fn finish_reason(stop: Stop, calls: List(types.ToolCall)) -> types.Finish {
  case stop.reason {
    "STOP" ->
      case calls {
        [] -> types.Complete
        _ -> types.ToolCalls
      }
    "MAX_TOKENS" -> types.LengthLimit
    "SAFETY"
    | "RECITATION"
    | "PROHIBITED_CONTENT"
    | "BLOCKLIST"
    | "SPII"
    | "IMAGE_SAFETY" -> types.content_filtered(Some(stop.reason), stop.message)
    other -> types.OtherFinish(other)
  }
}

fn message(
  text: String,
  thinking: String,
  details: Option(json.Json),
  calls: List(types.ToolCall),
) -> json.Json {
  let content = case text {
    "" -> json.null()
    text -> json.string(text)
  }
  replay.message(content, thinking, details, calls)
}

/// The model's own parts in arrival order; its calls only when they run.
fn recorded(blocks: List(Block), finish: types.Finish) -> Option(json.Json) {
  list.filter_map(blocks, fn(block) {
    case block {
      Text(chunks, thought, signature) ->
        model_parts.text(flat(chunks), thought, signature)
        |> option.to_result(Nil)
      Call(call, signature) if finish == types.ToolCalls ->
        Ok(model_parts.call(
          call.id,
          call.name,
          request.arguments(call.arguments),
          signature,
        ))
      Call(..) -> Error(Nil)
    }
  })
  |> model_parts.details
}

fn flat(chunks: List(String)) -> String {
  chunks |> list.reverse |> string.concat
}

fn call_id() -> String {
  "call_"
  <> {
    crypto.strong_random_bytes(9)
    |> bit_array.base16_encode
    |> string.lowercase
  }
}

/// What `chunk_decoder` reads from a chunk without an error, prompt
/// feedback, or function call and with at most one candidate, read with the
/// field readers. Error(Nil) for anything else, which the decoders then read.
fn text_chunk(value: dynamic.Dynamic) -> Result(Chunk, Nil) {
  use <- fields.require(
    fields.absent(value, "error") && fields.absent(value, "promptFeedback"),
  )
  use candidates <- result.try(fields.list_or_empty(value, "candidates"))
  use #(parts, finish) <- result.try(case candidates {
    [] -> Ok(#([], None))
    [candidate] -> text_candidate(candidate)
    _ -> Error(Nil)
  })
  use usage <- result.try(fields.present_object(value, "usageMetadata"))
  use usage <- result.map(case usage {
    Some(usage) -> read_usage(usage) |> result.map(Some)
    None -> Ok(None)
  })
  Chunk(parts, finish, usage, None)
}

fn text_candidate(
  candidate: dynamic.Dynamic,
) -> Result(#(List(Part), Option(Stop)), Nil) {
  use content <- result.try(fields.present_object(candidate, "content"))
  use parts <- result.try(case content {
    Some(content) ->
      fields.list_or_empty(content, "parts")
      |> result.try(list.try_map(_, text_part))
    None -> Ok([])
  })
  use finish <- result.try(fields.present_string(candidate, "finishReason"))
  use message <- result.map(fields.present_string(candidate, "finishMessage"))
  #(parts, option.map(finish, Stop(_, message)))
}

fn text_part(part: dynamic.Dynamic) -> Result(Part, Nil) {
  use <- fields.require(fields.absent(part, "functionCall"))
  use text <- result.try(fields.string_or(part, "text", ""))
  use thought <- result.try(fields.bool_or(part, "thought", False))
  use signature <- result.map(fields.present_string(part, "thoughtSignature"))
  Part(Some(text), Some(thought), None, option.map(signature, dynamic.string))
}

fn read_usage(usage: dynamic.Dynamic) -> Result(types.Usage, Nil) {
  use prompt <- result.try(fields.int_or(usage, "promptTokenCount", 0))
  use candidates <- result.try(fields.int_or(usage, "candidatesTokenCount", 0))
  use cached <- result.try(fields.present_int(usage, "cachedContentTokenCount"))
  use thoughts <- result.map(fields.present_int(usage, "thoughtsTokenCount"))
  to_usage(prompt, candidates, cached, thoughts)
}

/// Gemini reports candidate and thinking token counts separately.
fn to_usage(
  prompt: Int,
  candidates: Int,
  cached: Option(Int),
  thoughts: Option(Int),
) -> types.Usage {
  types.Usage(
    prompt,
    candidates + option.unwrap(thoughts, 0),
    cached,
    None,
    None,
    None,
    thoughts,
  )
}
