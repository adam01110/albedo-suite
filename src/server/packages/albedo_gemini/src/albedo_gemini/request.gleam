//// Portable Gemini `generateContent` bodies with text, images and tool calls.
//// Replay sends the model's own parts back with the thought signatures it
//// issued, and no signature where it issued none (albedo-suite). Routes own
//// their URL, authentication and headers.

import albedo_gemini/generated/protocol.{type Content, Content}
import albedo_gemini/model_parts
import albedo_model.{
  type Error, type Input, type Request, Assistant, InvalidRequest, Replay,
  ToolOutput, User, UserImage,
} as types
import albedo_model/replay
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic/decode
import gleam/int
import gleam/json.{type Json}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import gleam/string_tree.{type StringTree}

type History {
  History(contents: List(Content), calls: Dict(String, String))
}

/// Encodes `request` into a portable Gemini `generateContent` JSON body.
pub fn encode_body(request: Request) -> Result(StringTree, Error) {
  use prompt <- result.map(prompt(request))
  protocol.GenerateRequest(
    tools: prompt.tools,
    tool_config: option.map(prompt.tools, fn(_) {
      tool_config(request.options.tool_choice)
    }),
    system_instruction: prompt.system_instruction,
    contents: prompt.contents,
    generation_config: generation_config(request),
    safety_settings: None,
    cached_content: None,
  )
  |> protocol.encode_generate_request
  |> json.to_string_tree
}

/// The fields of a Gemini `countTokens` request, which every route that
/// counts takes: the request's contents, system instruction and tools, and
/// not its generation settings. A route wraps them as its endpoint asks, in
/// a `generateContentRequest` or beside the model.
pub fn count_fields(request: Request) -> Result(List(#(String, Json)), Error) {
  result.map(prompt(request), protocol.encode_count_fields)
}

fn prompt(request: Request) -> Result(protocol.CountFields, Error) {
  use history <- result.map(
    list.try_fold(request.input, History([], dict.new()), fn(history, input) {
      add(request.model, history, input)
    }),
  )
  let instruction = case request.instructions {
    Some(text) if text != "" -> Some(Content("user", [text_part(text)]))
    _ -> None
  }
  let tools = case request.tools {
    [] -> None
    tools -> {
      let declarations =
        list.map(tools, fn(tool) {
          protocol.FunctionDeclaration(
            tool.name,
            tool.description,
            tool.parameters,
          )
        })
      Some([protocol.Tool(declarations)])
    }
  }
  protocol.CountFields(list.reverse(history.contents), instruction, tools)
}

fn generation_config(request: Request) -> protocol.GenerationConfig {
  let #(mime_type, schema) = case request.options.format {
    None -> #(None, None)
    Some(types.JsonObject) -> #(Some("application/json"), None)
    Some(types.JsonSchema(_, schema, _)) -> #(
      Some("application/json"),
      Some(schema),
    )
  }
  protocol.GenerationConfig(
    stop_sequences: case request.options.stop {
      [] -> None
      stops -> Some(stops)
    },
    top_p: request.options.top_p,
    temperature: request.options.temperature,
    max_output_tokens: request.max_output_tokens,
    thinking_config: thinking_config(
      request.model,
      request.options.effort,
      request.max_output_tokens,
    ),
    response_mime_type: mime_type,
    response_json_schema: schema,
  )
}

type Thinking {
  Budget(low: Int, medium: Int, high: Int, disable: Bool)
  Levels(efforts: List(types.Effort))
}

/// Google's documented thinking controls for each Gemini family, kept here
/// rather than importing a provider's catalog. Only known families and their
/// version suffixes match, and a model none matches gets no thinking control.
/// A budgeted model takes every effort as a budget, none and minimal turning
/// thinking off where the model allows it; a model with named levels gets the
/// nearest one it lists.
fn thinking_config(
  model: String,
  effort: Option(types.Effort),
  limit: Option(Int),
) -> Option(protocol.ThinkingConfig) {
  case thinking_policy(model), effort {
    Error(_), _ -> None
    Ok(_), None -> Some(protocol.ThinkingConfig(None, None, True))
    Ok(Budget(low, medium, high, disable)), Some(effort) -> {
      let budget = effort_budget(effort, low, medium, high, disable)
      Some(protocol.ThinkingConfig(Some(answer_room(budget, limit)), None, True))
    }
    Ok(Levels(efforts)), Some(effort) -> {
      let level =
        types.nearest_effort(effort, efforts)
        |> option.map(fn(level) { string.uppercase(types.effort_name(level)) })
      Some(protocol.ThinkingConfig(None, level, True))
    }
  }
}

fn thinking_policy(model: String) -> Result(Thinking, Nil) {
  let model = string.lowercase(model)
  let levels = Levels([types.Minimal, types.Low, types.Medium, types.High])
  let pro_levels = Levels([types.Low, types.Medium, types.High])
  let extra_high = Levels([types.Low, types.Medium, types.High, types.XHigh])
  let flash = Budget(1024, 8192, 24_576, True)
  list.find(
    [
      #("gemini-2.5-pro", Budget(1024, 8192, 32_768, False)),
      #("gemini-2.5-flash-lite", flash),
      #("gemini-2.5-flash", flash),
      #("gemini-3-pro", Levels([types.Low, types.High])),
      #("gemini-3-flash", levels),
      #("gemini-3.1-pro", pro_levels),
      #("gemini-3.1-flash-lite", levels),
      #("gemini-3.5-flash-lite", levels),
      #("gemini-3.5-flash", levels),
      #("gemini-3.6-flash", levels),
      #("gemini-3.7-flash", pro_levels),
      #("gemini-3.8-flash", pro_levels),
      #("gemini-4-argon", pro_levels),
      #("gemini-4-argon-contributor", pro_levels),
      #("gemini-4-carbon", pro_levels),
      #("gemini-4-hydrogen", extra_high),
      #("gemini-4-neon", extra_high),
    ],
    fn(entry) { matches_model_family(model, entry.0) },
  )
  |> result.map(fn(entry) { entry.1 })
}

fn matches_model_family(model: String, family: String) -> Bool {
  model == family
  || model == family <> "-001"
  || model == family <> "-preview"
  || string.starts_with(model, family <> "-preview-")
}

fn effort_budget(
  effort: types.Effort,
  low: Int,
  medium: Int,
  high: Int,
  disable: Bool,
) -> Int {
  case effort {
    types.NoReasoning | types.Minimal if disable -> 0
    types.NoReasoning | types.Minimal | types.Low -> low
    types.Medium -> medium
    types.High | types.XHigh | types.Max -> high
  }
}

/// A thinking budget that leaves `limit`, which counts thinking too, room for
/// an answer: at most the limit less 1024, though never under the 128 a
/// thinking model needs to think at all.
fn answer_room(budget: Int, limit: Option(Int)) -> Int {
  case limit {
    Some(limit) -> int.min(budget, int.max(limit - 1024, 128))
    None -> budget
  }
}

fn tool_config(tool_choice: Option(types.ToolChoice)) -> protocol.ToolConfig {
  let config = case tool_choice {
    Some(types.NoTool) -> protocol.FunctionCallingConfig(None, "NONE")
    Some(types.AnyTool) -> protocol.FunctionCallingConfig(None, "ANY")
    Some(types.NamedTool(name)) ->
      protocol.FunctionCallingConfig(Some([name]), "ANY")
    _ -> protocol.FunctionCallingConfig(None, "AUTO")
  }
  protocol.ToolConfig(config)
}

fn add(
  model: String,
  history: History,
  input: Input,
) -> Result(History, Error) {
  case input {
    User(text) -> Ok(push(history, "user", [text_part(text)]))
    UserImage(text, images) -> {
      let image_parts = list.map(images, inline_part)
      let parts = case text {
        "" -> image_parts
        _ -> [text_part(text), ..image_parts]
      }
      Ok(push(history, "user", parts))
    }
    Assistant(text) -> Ok(push(history, "model", [text_part(text)]))
    ToolOutput(id, output, images) -> {
      use name <- result.try(
        dict.get(history.calls, id)
        |> result.replace_error(InvalidRequest(
          "tool output " <> id <> " has no preceding call",
        )),
      )
      let text = case output, images {
        "", [_, ..] -> "(see attached image)"
        _, _ -> output
      }
      let media = list.map(images, inline_part)
      let response = model_parts.function_result(model, id, name, text, media)
      let history = push(history, "user", [response])
      Ok(case model_parts.sibling_media(model), images {
        True, [_, ..] ->
          push(history, "user", [
            text_part(types.attached_label(images)),
            ..media
          ])
        _, _ -> history
      })
    }
    Replay(item) -> {
      use <- bool.guard(
        types.replay_protocol(item) == types.Responses,
        Error(InvalidRequest("cannot replay output across protocols")),
      )
      use message <- result.try(
        types.inspect_item(
          item,
          replay.message_decoder(model_parts.detail_decoder()),
        )
        |> result.replace_error(InvalidRequest(
          "replayed assistant message is not portable",
        )),
      )
      let calls =
        list.fold(message.calls, history.calls, fn(calls, call) {
          dict.insert(calls, call.id, call.name)
        })
      Ok(push(
        History(..history, calls: calls),
        "model",
        portable_parts(message),
      ))
    }
  }
}

/// The model's own parts when the reducer recorded them, otherwise text and
/// unsigned tool calls.
fn portable_parts(message: replay.Message(List(Json))) -> List(Json) {
  use <- bool.lazy_guard(list.flatten(message.details) != [], fn() {
    list.flatten(message.details)
  })
  let text = case message.text {
    "" -> []
    text -> [text_part(text)]
  }
  let calls =
    list.map(message.calls, fn(call) {
      model_parts.call(call.id, call.name, arguments(call.arguments), None)
    })
  list.append(text, calls)
}

/// Gemini requires a JSON object for a replayed function call.
pub fn arguments(encoded: String) -> Json {
  case json.parse(encoded, decode.dynamic) {
    Ok(value) ->
      case decode.run(value, decode.dict(decode.string, decode.dynamic)) {
        Ok(_) -> types.encode_value(value)
        Error(_) ->
          protocol.encode_wrapped_argument(
            protocol.WrappedArgument(Some(types.encode_value(value))),
          )
      }
    Error(_) -> protocol.encode_wrapped_argument(protocol.WrappedArgument(None))
  }
}

/// Adjacent turns of one role merge: Gemini expects a run of tool results
/// in one turn, and repeated roles are otherwise rejected.
fn push(history: History, role: String, parts: List(Json)) -> History {
  case parts, history.contents {
    [], _ -> history
    _, [Content(last, previous), ..rest] if last == role ->
      History(..history, contents: [
        Content(role, list.append(previous, parts)),
        ..rest
      ])
    _, contents ->
      History(..history, contents: [Content(role, parts), ..contents])
  }
}

fn text_part(text: String) -> Json {
  protocol.encode_text_part(protocol.TextPart(text, None))
}

fn inline_part(image: types.Image) -> Json {
  let #(mime_type, _, _, _) = types.image_meta(image)
  protocol.MediaPart(
    protocol.InlineData(mime_type, types.base64_string(types.image_data(image))),
    option.map(types.clip_fps(image), protocol.VideoMetadata),
  )
  |> protocol.encode_media_part
}
