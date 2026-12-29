//// Portable Anthropic Messages bodies with text, images and tool calls.
//// `encode_body` replays a same-model turn with the signed thinking blocks
//// Claude recorded; `fields` replays natively only under an explicit detail
//// tag. Routes own their URL, authentication and headers.

import albedo_anthropic/content
import albedo_anthropic/generated/protocol as api
import albedo_anthropic/schema
import albedo_anthropic/thread
import albedo_model.{
  type Error, type Input, type Request, Assistant, InvalidRequest, Replay,
  ToolOutput, User, UserImage,
} as types
import albedo_model/replay
import albedo_model/thread as threads
import gleam/bool
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/int
import gleam/json.{type Json}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import gleam/string_tree.{type StringTree}

type Message {
  Message(role: String, blocks: List(content.Block))
}

/// Encodes `request` into a portable Anthropic Messages JSON body. A replayed
/// turn from the same model carries the signed thinking blocks the reducer
/// recorded; any other turn carries text, images and tool calls.
pub fn encode_body(request: Request) -> Result(StringTree, Error) {
  encode_with_marks(request, None)
}

/// `encode_body` with the prefixes a provider can serve from its prompt cache
/// marked, so a repeated history reads instead of paying for the write: the
/// last tool, the system prompt (or the start every session shares and the
/// rest after it), and the last input. `ttl_seconds` is the lease the route
/// honours; a request that asks for no cache write carries no marks.
pub fn encode_body_cached(
  request: Request,
  ttl_seconds: Int,
) -> Result(StringTree, Error) {
  encode_with_marks(request, Some(ttl_seconds))
}

/// Shared adaptive-thinking fields for Messages providers.
pub fn adaptive_thinking_fields(effort: types.Effort) -> List(#(String, Json)) {
  [adaptive_thinking(Some("summarized")), output_effort(effort)]
}

/// Bedrock Converse omits the display field from its Anthropic controls.
pub fn adaptive_thinking(display: Option(String)) -> #(String, Json) {
  #("thinking", api.encode_adaptive(api.Adaptive(display)))
}

pub fn output_effort(effort: types.Effort) -> #(String, Json) {
  #(
    "output_config",
    api.encode_output_config(api.OutputConfig(types.effort_name(effort))),
  )
}

/// The detail type `anthropic_api/stream` records Claude's blocks under; the
/// stream module imports this one, so the name is repeated here.
const blocks_detail = "claude.blocks"

fn encode_with_marks(
  request: Request,
  ttl: Option(Int),
) -> Result(StringTree, Error) {
  use fields <- result.map(fields(request, ttl, Some(blocks_detail)))
  let fields = case request.options.effort {
    Some(effort) -> list.append(adaptive_thinking_fields(effort), fields)
    None -> fields
  }
  json.to_string_tree(json.object(fields))
}

/// What `encode_body_cached` marks, in the order the body carries them, as the
/// request ledger records it: exactly the `cache_control` breakpoints sent.
pub fn cache_marks(
  request: Request,
  ttl_seconds: Int,
) -> List(types.CacheMark) {
  use <- bool.guard(!request.options.cache, [])
  let tools = case request.tools {
    [] -> []
    _ -> [types.CacheMark(types.ToolsSpan, ttl_seconds)]
  }
  let shared = case types.split_instructions(request) {
    Some(_) -> [types.CacheMark(types.SharedSystemSpan, ttl_seconds)]
    None -> []
  }
  let system = case request.instructions {
    Some(text) if text != "" -> [types.CacheMark(types.SystemSpan, ttl_seconds)]
    _ -> []
  }
  let tail = case list.last(request.input) {
    Ok(input) ->
      case content.marks_tail(input) {
        True -> [
          types.CacheMark(
            types.InputSpan(list.length(request.input) - 1),
            ttl_seconds,
          ),
        ]
        False -> []
      }
    Error(Nil) -> []
  }
  list.flatten([tools, shared, system, tail])
}

/// Standard Messages fields, before a provider adds its thinking policy.
/// Cache marks require both an enabled cache and a TTL. Native replay requires
/// the same model and the supplied detail tag; other replay remains portable.
pub fn fields(
  request: Request,
  ttl: Option(Int),
  detail_tag: Option(String),
) -> Result(List(#(String, Json)), Error) {
  attempt_fields(request, ttl, detail_tag, inline, None)
  |> result.map(fn(encoded) { encoded.1 })
}

/// The `source` of an image the provider already holds as an uploaded file,
/// or `Error(Nil)` to send the image inline.
pub type Uploaded =
  fn(types.ImageData) -> Result(Json, Nil)

/// Every image inline.
pub fn inline(_data: types.ImageData) -> Result(Json, Nil) {
  Error(Nil)
}

/// Encode the thread requested by the original call.
pub fn threaded_fields(
  request: Request,
  ttl: Option(Int),
  detail_tag: Option(String),
  uploaded: Uploaded,
) -> Result(#(Option(types.Thread), List(#(String, Json))), Error) {
  attempt_fields(request, ttl, detail_tag, uploaded, request.options.thread)
}

/// Encode the thread mode for this attempt. A retry may replay the entire
/// input even when the original request asked to continue a thread.
pub fn attempt_fields(
  request: Request,
  ttl: Option(Int),
  detail_tag: Option(String),
  uploaded: Uploaded,
  mode: Option(types.Thread),
) -> Result(#(Option(types.Thread), List(#(String, Json))), Error) {
  use max_tokens <- result.try(types.required_output_limit(
    request,
    "Anthropic Messages",
  ))
  prompt_fields(request, ttl, detail_tag, uploaded, Some(max_tokens), mode)
}

/// The fields `/messages/count_tokens` takes: what the model reads, without
/// the output limit or streaming.
pub fn count_fields(
  request: Request,
  detail_tag: Option(String),
) -> Result(List(#(String, Json)), Error) {
  prompt_fields(request, None, detail_tag, inline, None, None)
  |> result.map(fn(encoded) { encoded.1 })
}

fn prompt_fields(
  request: Request,
  ttl: Option(Int),
  detail_tag: Option(String),
  uploaded: Uploaded,
  max_tokens: Option(Int),
  mode: Option(types.Thread),
) -> Result(#(Option(types.Thread), List(#(String, Json))), Error) {
  let ttl = case request.options.cache {
    True -> ttl
    False -> None
  }
  use <- bool.guard(
    request.model == "",
    Error(InvalidRequest("invalid Anthropic Messages model")),
  )
  use messages <- result.try(
    list.try_fold(
      mark_last(request.input, fn(input, last) {
        #(input, last && content.marks_tail(input))
      }),
      [],
      fn(acc, pair) {
        add(
          acc,
          pair.0,
          case pair.1 {
            True -> ttl
            False -> None
          },
          request.model,
          detail_tag,
          uploaded,
        )
      },
    ),
  )
  let #(mode, messages) =
    threads.select(mode, messages, fn(message) { message.role == "assistant" })
  let #(tools, system) = case mode {
    Some(types.ContinueThread(_)) -> #(None, None)
    _ -> #(create_tools(request.tools, ttl), system_field(request, ttl))
  }
  let choice = case request.options.tool_choice {
    Some(types.NoTool) -> Some(api.ToolChoice(None, "none"))
    Some(types.AnyTool) -> Some(api.ToolChoice(None, "any"))
    Some(types.NamedTool(name)) -> Some(api.ToolChoice(Some(name), "tool"))
    _ -> None
  }
  let fields =
    api.encode_messages_fields(api.MessagesFields(
      thinking: None,
      output_config: None,
      thread: thread.control(mode),
      tool_choice: choice,
      tools:,
      system:,
      model: request.model,
      messages: list.map(messages, fn(message) {
        api.Message(message.role, list.map(message.blocks, content.to_json))
      }),
      max_tokens:,
      stream: option.map(max_tokens, fn(_) { True }),
    ))
  Ok(#(mode, fields))
}

fn create_tools(
  tools: List(types.Tool),
  ttl: Option(Int),
) -> Option(List(api.Tool)) {
  case tools {
    [] -> None
    _ ->
      Some(
        mark_last(tools, fn(tool, last) {
          let cache = case last {
            True -> option.map(ttl, control)
            False -> None
          }
          api.Tool(
            tool.name,
            tool.description,
            schema.normalize(tool.parameters),
            cache,
          )
        }),
      )
  }
}

fn add(
  acc: List(Message),
  input: Input,
  mark: Option(Int),
  model: String,
  detail_tag: Option(String),
  uploaded: Uploaded,
) -> Result(List(Message), Error) {
  use #(role, blocks) <- result.map(input_blocks(
    input,
    model,
    detail_tag,
    uploaded,
  ))
  push(acc, role, content.mark(blocks, option.map(mark, cache_control)))
}

/// The role and blocks `input` is sent as.
fn input_blocks(
  input: Input,
  model: String,
  detail_tag: Option(String),
  uploaded: Uploaded,
) -> Result(#(String, List(content.Block)), Error) {
  let image_block = image_block(_, uploaded)
  case input {
    User(text) -> Ok(#("user", content.text(text)))
    Assistant(text) -> Ok(#("assistant", content.text(text)))
    UserImage(text, images) ->
      Ok(#(
        "user",
        list.append(content.text(text), list.map(images, image_block)),
      ))
    ToolOutput(id, output, images) ->
      Ok(
        #("user", [
          content.tool_result(
            id,
            list.append(content.text(output), list.map(images, image_block)),
          ),
        ]),
      )
    Replay(item) -> {
      use <- bool.guard(
        types.replay_protocol(item) == types.Responses,
        Error(InvalidRequest("cannot replay output across protocols")),
      )
      use message <- result.map(
        types.inspect_item(
          item,
          replay.message_decoder(case detail_tag {
            Some(tag) -> native_detail(tag)
            None -> decode.success(None)
          }),
        )
        |> result.replace_error(InvalidRequest(
          "replayed assistant message is not portable",
        )),
      )
      let blocks = case
        native_blocks(
          message.details,
          model,
          message.text,
          message.calls,
          fn(name) { name },
        )
      {
        Some(blocks) -> blocks
        None ->
          list.append(
            content.text(message.text),
            list.map(message.calls, fn(call) {
              tool_use_block(call.id, call.name, call.arguments)
            }),
          )
      }
      #("assistant", blocks)
    }
  }
}

/// A replay detail's native blocks, as a Messages stream recorded them under
/// `tag`, with the model that wrote them; None for any other detail.
pub fn native_detail(
  tag: String,
) -> decode.Decoder(Option(#(String, List(Dynamic)))) {
  use detail <- decode.then(api.detail_tag_decoder())
  case option.unwrap(detail.type_, "") == tag {
    True -> {
      use value <- decode.then(api.recorded_detail_decoder())
      decode.success(
        Some(#(option.unwrap(value.model, ""), option.unwrap(value.blocks, []))),
      )
    }
    False -> decode.success(None)
  }
}

/// The blocks to replay an assistant message with as it was sent: those of its
/// first native detail, when `model` wrote them and they still hold the
/// message's text and calls, named as `wire_name` sends them. None after a
/// model change or a transcript edit; the message is then replayed portably.
pub fn native_blocks(
  details: List(#(String, List(Dynamic))),
  model: String,
  text: String,
  calls: List(types.ToolCall),
  wire_name: fn(String) -> String,
) -> Option(List(content.Block)) {
  case details {
    [#(original, [_, ..] as blocks), ..] if original == model ->
      case native_matches(blocks, text, calls, wire_name) {
        True -> Some(list.flat_map(blocks, content.recorded))
        False -> None
      }
    _ -> None
  }
}

// A stream records text, calls, and signed or redacted thinking; the text and
// calls must still be the transcript's.
fn native_matches(
  blocks: List(Dynamic),
  text: String,
  calls: List(types.ToolCall),
  wire_name: fn(String) -> String,
) -> Bool {
  let decoder = native_block_decoder()
  let native = list.try_map(blocks, decode.run(_, decoder))
  let portable =
    list.try_map(calls, fn(call) {
      use input <- result.map(json.parse(call.arguments, decode.dynamic))
      #(call.id, wire_name(call.name), input)
    })
  case native, portable {
    Ok(native), Ok(portable) -> {
      let #(texts, native_calls) = list.unzip(native)
      string.concat(texts) == text && option.values(native_calls) == portable
    }
    _, _ -> False
  }
}

fn native_block_decoder() -> decode.Decoder(
  #(String, Option(#(String, String, Dynamic))),
) {
  use block <- decode.then(api.kind_decoder())
  case block.type_ {
    "tool_use" -> {
      use tool <- decode.then(api.recorded_tool_decoder())
      case tool.id != "" && tool.name != "" {
        True -> decode.success(#("", Some(#(tool.id, tool.name, tool.input))))
        False -> decode.failure(#("", None), "native call with an identity")
      }
    }
    "thinking" -> {
      use thinking <- decode.then(api.recorded_thinking_decoder())
      case thinking.signature != "" {
        True -> decode.success(#("", None))
        False -> decode.failure(#("", None), "signed thinking block")
      }
    }
    "redacted_thinking" -> {
      use redacted <- decode.then(api.recorded_redaction_decoder())
      case redacted.data != "" {
        True -> decode.success(#("", None))
        False -> decode.failure(#("", None), "redacted thinking data")
      }
    }
    "text" ->
      decode.map(api.recorded_text_decoder(), fn(text) { #(text.text, None) })
    _ -> decode.failure(#("", None), "native Anthropic block")
  }
}

/// Adjacent turns of one role merge: Anthropic rejects back-to-back messages
/// of the same role, and a run of tool results arrives as separate inputs.
fn push(
  acc: List(Message),
  role: String,
  blocks: List(content.Block),
) -> List(Message) {
  case blocks, acc {
    [], _ -> acc
    _, [Message(last, previous), ..rest] if last == role -> [
      Message(role, list.append(previous, blocks)),
      ..rest
    ]
    _, _ -> [Message(role, blocks), ..acc]
  }
}

/// The `system` field: one string, or, when the request marks its cache, the
/// blocks whose breakpoints `cache_marks` reports.
fn system_field(request: Request, ttl: Option(Int)) -> Option(Json) {
  case ttl, request.instructions {
    Some(seconds), Some(text) if text != "" ->
      Some(
        case types.split_instructions(request) {
          Some(#(shared, rest)) -> [shared, rest]
          None -> [text]
        }
        |> list.flat_map(fn(part) {
          content.mark(content.text(part), Some(cache_control(seconds)))
        })
        |> list.map(content.to_json)
        |> json.preprocessed_array,
      )
    _, Some(text) if text != "" -> Some(json.string(text))
    _, _ -> None
  }
}

/// Anthropic's cache breakpoint. Without a lease the route's own default
/// applies, which is the five minutes every Messages route accepts; an hour
/// is sent only where a route honours it.
fn control(seconds: Int) -> api.CacheControl {
  api.CacheControl(case seconds >= 3600 {
    True -> Some("1h")
    False -> None
  })
}

fn cache_control(seconds: Int) -> #(String, Json) {
  #("cache_control", api.encode_cache_control(control(seconds)))
}

/// Maps a list, telling the mapper when it is holding the final item.
fn mark_last(items: List(a), mapper: fn(a, Bool) -> b) -> List(b) {
  case items {
    [] -> []
    [last] -> [mapper(last, True)]
    [first, ..rest] -> [mapper(first, False), ..mark_last(rest, mapper)]
  }
}

fn image_block(image: types.Image, uploaded: Uploaded) -> content.Block {
  let #(mime_type, _, _, _) = types.image_meta(image)
  content.image(case uploaded(types.image_data(image)) {
    Ok(source) -> source
    Error(Nil) ->
      api.encode_inline_source(api.InlineSource(
        mime_type,
        types.base64_string(types.image_data(image)),
      ))
  })
}

/// Builds a native tool call with the supplied wire name unchanged. Arguments
/// that are not a JSON object, which a provider sent and the tool refused,
/// replay as empty input: Messages takes only an object, and would refuse
/// every later request that replays them.
pub fn tool_use_block(
  id: String,
  name: String,
  arguments: String,
) -> content.Block {
  let input = case
    json.parse(arguments, decode.dict(decode.string, decode.dynamic))
  {
    Ok(fields) -> json.dict(fields, fn(key) { key }, types.encode_value)
    Error(_) -> json.object([])
  }
  content.tool_use(id, name, input)
}

/// Validate and encode the Messages budgeted-thinking controls.
pub fn budget_thinking_fields(
  request: types.Request,
  effort: types.Effort,
  include_output_effort: Bool,
) -> Result(List(#(String, json.Json)), types.Error) {
  use <- bool.guard(
    case request.options.tool_choice {
      Some(types.AnyTool) | Some(types.NamedTool(_)) -> True
      _ -> False
    },
    Error(types.InvalidRequest(
      "Budgeted Anthropic thinking does not support forced tool_choice (any or tool); use auto or none",
    )),
  )
  let desired = case effort {
    types.NoReasoning | types.Minimal -> 1024
    types.Low -> 4096
    types.Medium -> 8192
    types.High -> 16_384
    types.XHigh | types.Max -> 32_768
  }
  use max_tokens <- result.try(types.required_output_limit(
    request,
    "Anthropic Messages",
  ))
  // Reserve output capacity after thinking, without changing the caller's cap.
  let tokens = int.min(desired, max_tokens - 4000)
  use <- bool.guard(
    tokens < 1024,
    Error(types.InvalidRequest(
      "Budgeted Anthropic thinking requires max_tokens of at least 5024",
    )),
  )
  let fields = [#("thinking", api.encode_budget(api.Budget(tokens)))]
  Ok(case include_output_effort {
    True -> [output_effort(effort), ..fields]
    False -> fields
  })
}
