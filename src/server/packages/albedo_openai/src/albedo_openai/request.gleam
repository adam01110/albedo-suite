import albedo_model.{
  type Error, type Input, type Protocol, type Request, type Tool, Assistant,
  ChatCompletions, InvalidRequest, Replay, Responses, ToolOutput, User,
  UserImage,
} as types
import albedo_openai/generated/protocol as api
import albedo_openai/replay
import albedo_openai/responses_input
import albedo_openai/strict_schema
import gleam/bool
import gleam/json.{type Json}
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/set
import gleam/string
import gleam/string_tree.{type StringTree}

/// Encode to iodata; each input's small fragments are coalesced as it is encoded.
pub fn encode(
  protocol: Protocol,
  request: Request,
) -> Result(StringTree, Error) {
  use fields <- result.map(fields(protocol, request))
  json.to_string_tree(json.object(fields))
}

/// Standard protocol fields, before an adapter applies its endpoint's rules.
pub fn fields(
  protocol: Protocol,
  request: Request,
) -> Result(List(#(String, Json)), Error) {
  fields_with(protocol, request, replay.call_id)
}

/// `fields` with `call_id` spelling each Responses `call_id`, for a server
/// that takes them longer than OpenAI does and pairs them with its own copy.
pub fn fields_with(
  protocol: Protocol,
  request: Request,
  call_id: fn(String) -> String,
) -> Result(List(#(String, Json)), Error) {
  use _ <- result.try(validate(request))
  use input <- result.try(encoded_inputs(protocol, request.input, call_id))
  let options = request.options
  let tools = case request.tools {
    [] -> None
    tools -> Some(encode_tools(protocol, tools))
  }
  let choice = option.map(options.tool_choice, tool_choice(protocol, _))
  let parallel = when_tools(request.tools != [], options.parallel_tool_calls)
  let format = option.map(options.format, response_format(protocol, _))
  let effort = option.map(options.effort, types.effort_name)
  Ok(case protocol {
    // GPT-6.2 and later place instructions after the input. A developer
    // message keeps the prompt in the cached prefix across turns.
    Responses ->
      api.encode_responses_fields(api.ResponsesFields(
        service_tier: options.service_tier,
        text: option.map(format, api.TextConfig),
        reasoning: option.map(effort, api.Reasoning),
        parallel_tool_calls: parallel,
        tool_choice: choice,
        top_p: options.top_p,
        temperature: options.temperature,
        tools:,
        max_output_tokens: request.max_output_tokens,
        input: case request.instructions {
          None | Some("") -> input
          Some(text) -> [message(Responses, "developer", text), ..input]
        },
        store: False,
        include: ["reasoning.encrypted_content"],
        model: request.model,
        stream: True,
      ))
      |> responses_input.without_unused_reasoning(request)
    ChatCompletions ->
      api.encode_chat_fields(api.ChatFields(
        service_tier: options.service_tier,
        response_format: format,
        reasoning_effort: effort,
        stop: case options.stop {
          [] -> None
          stop -> Some(stop)
        },
        parallel_tool_calls: parallel,
        tool_choice: choice,
        top_p: options.top_p,
        temperature: options.temperature,
        tools:,
        max_completion_tokens: request.max_output_tokens,
        messages: case request.instructions {
          None -> input
          Some(text) -> [message(ChatCompletions, "system", text), ..input]
        },
        stream_options: api.StreamOptions(True),
        model: request.model,
        stream: True,
      ))
  })
}

/// Encoded conversation items, shared with adapters that insert native roles.
pub fn inputs(
  protocol: Protocol,
  inputs: List(Input),
) -> Result(List(Json), Error) {
  encoded_inputs(protocol, inputs, replay.call_id)
}

fn encoded_inputs(
  protocol: Protocol,
  inputs: List(Input),
  call_id: fn(String) -> String,
) -> Result(List(Json), Error) {
  let reasoning = echoes_reasoning(protocol, inputs)
  encode_inputs(protocol, reasoning, call_id, inputs, [])
}

/// Validate request limits and tool identities before an adapter rewrites fields.
pub fn validate(request: Request) -> Result(Nil, Error) {
  case string.is_empty(string.trim(request.model)), request.max_output_tokens {
    True, _ -> Error(InvalidRequest("model must not be empty"))
    _, Some(n) if n <= 0 ->
      Error(InvalidRequest("max_output_tokens must be positive"))
    _, _ -> validate_tools(request.tools)
  }
}

fn validate_tools(tools: List(Tool)) -> Result(Nil, Error) {
  list.try_fold(tools, set.new(), fn(seen, tool) {
    case string.is_empty(tool.name), set.contains(seen, tool.name) {
      True, _ -> Error(InvalidRequest("tool name must not be empty"))
      _, True -> Error(InvalidRequest("duplicate tool name: " <> tool.name))
      _, _ -> Ok(set.insert(seen, tool.name))
    }
  })
  |> result.replace(Nil)
}

/// DeepSeek's thinking mode refuses a tools request whose assistant messages
/// lack `reasoning_content`, even one that never reasoned, so once the history
/// carries the field every assistant message does.
fn echoes_reasoning(protocol: Protocol, inputs: List(Input)) -> Bool {
  protocol == ChatCompletions
  && list.any(inputs, fn(input) {
    case input {
      Replay(item) -> types.replay_has(item, "reasoning_content")
      _ -> False
    }
  })
}

fn encode_inputs(
  protocol: Protocol,
  reasoning: Bool,
  call_id: fn(String) -> String,
  inputs: List(Input),
  encoded: List(Json),
) -> Result(List(Json), Error) {
  case protocol, inputs {
    _, [] -> Ok(list.reverse(encoded))
    // Chat Completions tool messages carry text only, and nothing may come
    // between an assistant's tool calls and their results. The images of a
    // whole run of results follow it in one user message, labelled per call.
    ChatCompletions, [ToolOutput(..), ..] -> {
      let #(encoded, images, rest) = chat_tool_run(inputs, encoded, [])
      let encoded = case images {
        [] -> encoded
        _ -> [flatten(parts_message(ChatCompletions, images)), ..encoded]
      }
      encode_inputs(protocol, reasoning, call_id, rest, encoded)
    }
    _, [input, ..rest] -> {
      use json <- result.try(encode_input(protocol, reasoning, call_id, input))
      encode_inputs(protocol, reasoning, call_id, rest, [
        flatten(json),
        ..encoded
      ])
    }
  }
}

fn chat_tool_run(
  inputs: List(Input),
  encoded: List(Json),
  images: List(Json),
) -> #(List(Json), List(Json), List(Input)) {
  case inputs {
    [ToolOutput(id, text, attached), ..rest] -> {
      let tool = chat_tool_message(id, text, attached)
      let images = case attached {
        [] -> images
        _ ->
          list.flatten([
            images,
            [text_part(ChatCompletions, "Images from tool call " <> id <> ":")],
            list.map(attached, image_part(ChatCompletions, _)),
          ])
      }
      chat_tool_run(rest, [flatten(tool), ..encoded], images)
    }
    rest -> #(encoded, images, rest)
  }
}

fn chat_tool_message(
  id: String,
  text: String,
  images: List(types.Image),
) -> Json {
  api.encode_tool_message(api.ToolMessage(id, tool_text(text, images)))
}

/// Some providers reject an empty tool result even when images accompany it.
fn tool_text(text: String, images: List(types.Image)) -> String {
  case text, images {
    "", [_, ..] -> "(see attached image)"
    _, _ -> text
  }
}

fn encode_input(
  protocol: Protocol,
  reasoning: Bool,
  call_id: fn(String) -> String,
  input: Input,
) -> Result(Json, Error) {
  case input {
    User(text) -> Ok(message(protocol, "user", text))
    UserImage(text, images) -> Ok(image_message(protocol, text, images))
    Assistant(text) -> Ok(encode_assistant(protocol, reasoning, text))
    ToolOutput(id, text, images) ->
      Ok(encode_tool_output(protocol, call_id(id), id, text, images))
    Replay(item) -> encode_replay(protocol, reasoning, call_id, item)
  }
}

fn encode_assistant(protocol: Protocol, reasoning: Bool, text: String) -> Json {
  use <- bool.guard(!reasoning, message(protocol, "assistant", text))
  api.encode_message(api.Message("assistant", json.string(text), Some("")))
}

fn encode_replay(
  protocol: Protocol,
  reasoning: Bool,
  call_id: fn(String) -> String,
  item: types.ReplayItem,
) -> Result(Json, Error) {
  let item = replay.repair_with(item, call_id)
  use <- bool.guard(
    when: types.replay_protocol(item) != protocol,
    return: Error(InvalidRequest("cannot replay output across protocols")),
  )
  case reasoning && !types.replay_has(item, "reasoning_content") {
    True ->
      Ok(types.replay_json_with(item, "reasoning_content", json.string("")))
    False -> Ok(types.replay_json(item))
  }
}

fn encode_tool_output(
  protocol: Protocol,
  call_id: String,
  id: String,
  text: String,
  images: List(types.Image),
) -> Json {
  case protocol {
    Responses -> {
      let output = case images {
        [] -> json.string(text)
        _ -> json.preprocessed_array(media_parts(Responses, text, images))
      }
      api.encode_function_output(api.FunctionOutput(call_id, output))
    }
    ChatCompletions -> chat_tool_message(id, text, images)
  }
}

fn message(protocol: Protocol, role: String, content: String) -> Json {
  case protocol {
    Responses -> responses_input.message(role, content)
    ChatCompletions ->
      api.encode_message(api.Message(role, json.string(content), None))
  }
}

fn parts_message(protocol: Protocol, parts: List(Json)) -> Json {
  case protocol {
    Responses -> responses_input.parts_message("user", parts)
    ChatCompletions ->
      api.encode_message(api.Message(
        "user",
        json.preprocessed_array(parts),
        None,
      ))
  }
}

fn image_message(
  protocol: Protocol,
  text: String,
  images: List(types.Image),
) -> Json {
  parts_message(protocol, media_parts(protocol, text, images))
}

fn media_parts(
  protocol: Protocol,
  text: String,
  images: List(types.Image),
) -> List(Json) {
  // An empty text part is rejected by some endpoints, and frame archives
  // attach images with no text by design.
  let images = list.map(images, image_part(protocol, _))
  case text {
    "" -> images
    _ -> [text_part(protocol, text), ..images]
  }
}

fn text_part(protocol: Protocol, text: String) -> Json {
  let kind = case protocol {
    Responses -> "input_text"
    ChatCompletions -> "text"
  }
  api.encode_text_part(api.TextPart(kind, text))
}

/// input_audio takes `types.chat_audio` on Chat Completions and
/// `types.responses_audio` on Responses. other clips become a note here
fn image_part(protocol: Protocol, image: types.Image) -> Json {
  let #(mime_type, _, _, _) = types.image_meta(image)
  let audio = case protocol {
    ChatCompletions -> types.chat_audio
    Responses -> types.responses_audio
  }
  case types.media_kind(image), list.contains(audio, mime_type) {
    types.Picture, _ -> picture_part(protocol, image)
    _, True -> audio_part(protocol, image, mime_type)
    _, False ->
      text_part(protocol, "[" <> mime_type <> " clip omitted: not sent here]")
  }
}

fn audio_part(
  protocol: Protocol,
  image: types.Image,
  mime_type: String,
) -> Json {
  let data = types.image_data(image)
  case protocol {
    Responses ->
      api.encode_response_audio(api.ResponseAudio(data_url(mime_type, data)))
    ChatCompletions -> {
      let format = case mime_type {
        "audio/mpeg" -> "mp3"
        _ -> "wav"
      }
      api.encode_chat_audio(
        api.ChatAudio(api.Audio(types.base64_string(data), format)),
      )
    }
  }
}

fn picture_part(protocol: Protocol, image: types.Image) -> Json {
  let #(mime_type, _, _, _) = types.image_meta(image)
  let url = data_url(mime_type, types.image_data(image))
  case protocol {
    Responses -> api.encode_response_image(api.ResponseImage(url))
    ChatCompletions -> api.encode_chat_image(api.ChatImage(api.ImageUrl(url)))
  }
}

/// The standard protocol tool schema array used by `encode`.
/// Context inspection can reuse this without rebuilding request policy.
pub fn encode_tools(protocol: Protocol, tools: List(Tool)) -> Json {
  json.array(tools, encode_tool(protocol, _))
}

fn encode_tool(protocol: Protocol, tool: Tool) -> Json {
  let types.Tool(name, description, parameters, strict) = tool
  // albedo-suite: a schema that breaks strict mode's rules is refused outright.
  let strict = strict && strict_schema.satisfied(parameters)
  case protocol {
    Responses ->
      api.encode_response_tool(api.ResponseTool(
        name,
        description,
        parameters,
        strict,
      ))
    ChatCompletions ->
      api.encode_chat_tool(
        api.ChatTool(api.Function(name, description, parameters, strict)),
      )
  }
}

/// OpenAI rejects `parallel_tool_calls` on a request without tools.
fn when_tools(tools: Bool, value: Option(Bool)) -> Option(Bool) {
  use <- bool.guard(when: !tools, return: None)
  value
}

pub fn tool_choice(protocol: Protocol, choice: types.ToolChoice) -> Json {
  case choice, protocol {
    types.AutoTool, _ -> json.string("auto")
    types.NoTool, _ -> json.string("none")
    types.AnyTool, _ -> json.string("required")
    types.NamedTool(name), Responses ->
      api.encode_named_choice(api.NamedChoice(name))
    types.NamedTool(name), ChatCompletions ->
      api.encode_chat_choice(api.ChatChoice(api.FunctionName(name)))
  }
}

/// Chat Completions nests a schema under `json_schema`; Responses flattens it
/// into `text.format`.
pub fn response_format(protocol: Protocol, format: types.Format) -> Json {
  case format, protocol {
    types.JsonObject, _ -> api.encode_object_format(api.ObjectFormat)
    types.JsonSchema(name, schema, strict), Responses ->
      api.encode_response_format(api.ResponseFormat(name, schema, strict))
    types.JsonSchema(name, schema, strict), ChatCompletions ->
      api.encode_chat_format(
        api.ChatFormat(api.JsonSchema(name, schema, strict)),
      )
  }
}

/// One encoded input with its small fragments coalesced while only that
/// input's fragments are live. The request then crosses to the HTTP connection
/// process as a short list of binaries, large ones shared rather than copied.
@external(erlang, "albedo_openai_ffi", "flatten")
fn flatten(json: Json) -> Json

/// A `data:` URL JSON string for an image payload; see `types.data_url`.
pub fn data_url(mime_type: String, data: types.ImageData) -> Json {
  types.data_url(mime_type, data)
}
