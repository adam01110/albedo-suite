//// Vertex's foreign wire options, raw tool schemas, malformed SSE fields,
//// terminal-call safety and replay catch protocol regressions that the E2E
//// OpenAI-shaped fake provider cannot exercise. These tests need neither
//// Google credentials nor network calls; ADC tests cover shape selection only.

import albedo_ext_vertex/auth
import albedo_ext_vertex/wire
import albedo_gemini/stream
import albedo_model as types
import albedo_openai
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/json
import gleam/list
import gleam/option.{None, Some}
import gleam/result
import gleam/string
import gleam/string_tree

const project = "my-project"

const location = "us-central1"

fn request(model: String, input: List(types.Input)) -> types.Request {
  types.Request(model, None, input, [], Some(100), types.defaults)
}

fn gemini_request(input: List(types.Input)) -> types.Request {
  request("gemini-2.5-flash", input)
}

fn body(input: List(types.Input)) -> Dynamic {
  let assert Ok(albedo_openai.Exchange(body: body, ..)) =
    wire.encode("token", project, location, gemini_request(input))
  let assert Ok(value) = json.parse(string_tree.to_string(body), decode.dynamic)
  value
}

fn at(value: Dynamic, path: List(String), decoder: decode.Decoder(a)) -> a {
  let assert Ok(found) = decode.run(value, decode.at(path, decoder))
  found
}

pub fn encode_rejects_models_outside_the_gemini_family_test() -> Nil {
  let assert Error(types.InvalidRequest(message)) =
    wire.encode(
      "token",
      project,
      location,
      request("claude-opus-5@default", [types.User("hi")]),
    )
  assert string.contains(message, "Gemini")
}

pub fn encode_builds_the_project_and_location_scoped_url_and_bearer_header_test() -> Nil {
  let assert Ok(albedo_openai.Exchange(url: url, headers: headers, ..)) =
    wire.encode(
      "my-token",
      project,
      location,
      gemini_request([types.User("hi")]),
    )
  assert url
    == "https://us-central1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-central1/publishers/google/models/gemini-2.5-flash:streamGenerateContent?alt=sse"
  let assert Ok(#(_, authorization)) =
    list.find(headers, fn(h) { h.0 == "authorization" })
  assert authorization == "Bearer my-token"
}

pub fn encode_uses_the_bare_host_for_the_global_location_test() -> Nil {
  let assert Ok(albedo_openai.Exchange(url: url, ..)) =
    wire.encode("t", project, "global", gemini_request([types.User("hi")]))
  assert string.starts_with(url, "https://aiplatform.googleapis.com/")
}

pub fn tool_output_looks_up_its_calls_name_from_the_replayed_history_test() -> Nil {
  let assert Ok(item) =
    json.parse(
      "{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{}\"}}]}",
      types.replay_decoder(types.ChatCompletions),
    )
  let value =
    body([
      types.User("a"),
      types.Replay(item),
      types.ToolOutput("c1", "done", []),
    ])
  let assert [user, model, result] =
    at(value, ["contents"], decode.list(decode.dynamic))
  assert at(user, ["role"], decode.string) == "user"
  assert at(model, ["role"], decode.string) == "model"
  assert at(result, ["role"], decode.string) == "user"
  let assert [part] = at(result, ["parts"], decode.list(decode.dynamic))
  assert at(part, ["functionResponse", "name"], decode.string) == "bash"
  assert at(part, ["functionResponse", "response", "output"], decode.string)
    == "done"
}

pub fn tool_output_without_a_preceding_call_is_refused_test() -> Nil {
  let assert Error(types.InvalidRequest(message)) =
    wire.encode(
      "t",
      project,
      location,
      gemini_request([types.ToolOutput("missing", "x", [])]),
    )
  assert string.contains(message, "no preceding call")
}

// albedo-suite: replay sends no invented signature (docs/zed.md, "Gemini");
// upstream sends Google's `skip_thought_signature_validator` placeholder.
pub fn replayed_foreign_calls_carry_no_invented_signature_test() -> Nil {
  let assert Ok(item) =
    json.parse(
      "{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{}\"}}]}",
      types.replay_decoder(types.ChatCompletions),
    )
  let value = body([types.User("a"), types.Replay(item)])
  let assert [_, model] = at(value, ["contents"], decode.list(decode.dynamic))
  let assert [call] = at(model, ["parts"], decode.list(decode.dynamic))
  assert result.is_error(decode.run(
    call,
    decode.at(["thoughtSignature"], decode.dynamic),
  ))
  assert at(call, ["functionCall", "id"], decode.string) == "c1"
}

pub fn tool_choice_modes_map_to_function_calling_config_test() -> Nil {
  let tool = types.Tool("bash", "run", json.object([]), False)
  let named =
    types.Request(
      "gemini-2.5-flash",
      None,
      [types.User("hi")],
      [tool],
      Some(100),
      types.Options(
        ..types.defaults,
        tool_choice: Some(types.NamedTool("bash")),
      ),
    )
  let assert Ok(albedo_openai.Exchange(body: raw, ..)) =
    wire.encode("t", project, location, named)
  let assert Ok(value) = json.parse(string_tree.to_string(raw), decode.dynamic)
  assert at(
      value,
      ["toolConfig", "functionCallingConfig", "mode"],
      decode.string,
    )
    == "ANY"
  assert at(
      value,
      ["toolConfig", "functionCallingConfig", "allowedFunctionNames"],
      decode.list(decode.string),
    )
    == ["bash"]
}

/// Feeds every chunk, then ends the body: Gemini chunks carry no explicit
/// terminal event, so `finish` (not `feed`) settles the turn.
fn reduce(chunks: List(String)) -> Result(types.Turn, types.Error) {
  let final =
    list.fold(chunks, stream.reducer(), fn(state, data) {
      let assert Ok(#(next, _, None)) = state.feed(data)
      next
    })
  final.finish()
}

pub fn stream_decodes_text_thought_and_usage_test() -> Nil {
  let chunks = [
    "{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"thinking\",\"thought\":true}]}}]}",
    "{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"pong\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":1,\"thoughtsTokenCount\":2}}",
  ]
  let assert Ok(turn) = reduce(chunks)
  assert turn.finish == types.Complete
  let assert [item] = turn.output
  let assert Ok(value) =
    json.parse(json.to_string(types.replay_json(item)), decode.dynamic)
  assert at(value, ["content"], decode.string) == "pong"
  assert at(value, ["reasoning_content"], decode.string) == "thinking"
  let assert Some(usage) = turn.usage
  assert usage.input_tokens == 3
  assert usage.output_tokens == 3
  assert usage.reasoning_tokens == Some(2)
}

pub fn stream_decodes_a_function_call_with_a_unique_or_supplied_id_test() -> Nil {
  let chunks = [
    "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"bash\",\"args\":{\"cmd\":\"ls\"}}}]},\"finishReason\":\"STOP\"}]}",
  ]
  let assert Ok(first_turn) = reduce(chunks)
  let assert Ok(second_turn) = reduce(chunks)
  assert first_turn.finish == types.ToolCalls
  let assert [first] = first_turn.tool_calls
  let assert [second] = second_turn.tool_calls
  assert string.starts_with(first.id, "call_")
  assert string.starts_with(second.id, "call_")
  assert first.id != second.id
  assert first.name == "bash"
  assert first.arguments == "{\"cmd\":\"ls\"}"

  let named_chunks = [
    "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"id\":\"call_953749\",\"name\":\"python\",\"args\":{\"code\":\"1+1\"}}}]},\"finishReason\":\"STOP\"}]}",
  ]
  let assert Ok(named_turn) = reduce(named_chunks)
  let assert [named] = named_turn.tool_calls
  assert named.id == "call_953749"
  assert named.name == "python"
  assert named.arguments == "{\"code\":\"1+1\"}"
}

pub fn stream_maps_finish_reasons_to_albedo_finish_values_test() -> Nil {
  let finish = fn(reason) {
    let assert Ok(turn) =
      reduce([
        "{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"x\"}]},\"finishReason\":\""
        <> reason
        <> "\"}]}",
      ])
    turn.finish
  }
  assert finish("MAX_TOKENS") == types.LengthLimit
  assert finish("SAFETY") == types.ContentFiltered(Some("SAFETY"), None)
  assert finish("WEIRD") == types.OtherFinish("WEIRD")
}

pub fn stream_errors_surface_the_provider_message_test() -> Nil {
  let assert Error(types.Refused(types.Failed, None, message)) =
    stream.reducer().feed("{\"error\":{\"message\":\"quota\"}}")
  assert message == "quota"
}

pub fn stream_reports_blocked_prompts_test() -> Nil {
  let assert Error(types.Refused(types.ContentRefused(Some("SAFETY")), None, _)) =
    stream.reducer().feed("{\"promptFeedback\":{\"blockReason\":\"SAFETY\"}}")
  Nil
}

pub fn from_text_recognizes_a_service_account_key_test() -> Nil {
  assert auth.from_text(
      "{\"type\":\"service_account\",\"client_email\":\"sa@example.com\",\"private_key\":\"-----BEGIN PRIVATE KEY-----\\nkey\\n-----END PRIVATE KEY-----\\n\"}",
    )
    == Ok(auth.ServiceAccount(
      "sa@example.com",
      "-----BEGIN PRIVATE KEY-----\nkey\n-----END PRIVATE KEY-----\n",
      "https://oauth2.googleapis.com/token",
    ))
}

pub fn a_malformed_service_account_key_is_reported_before_any_request_test() -> Nil {
  assert auth.access_token(auth.ServiceAccount(
      "sa@example.com",
      "-----BEGIN PRIVATE KEY-----\nkey\n-----END PRIVATE KEY-----\n",
      "http://127.0.0.1:9/token",
    ))
    == Error("invalid Vertex service-account private key")
}

pub fn from_text_recognizes_a_plain_refresh_token_and_defaults_its_endpoint_test() -> Nil {
  assert auth.from_text(
      "{\"type\":\"authorized_user\",\"client_id\":\"client-id\",\"client_secret\":\"client-secret\",\"refresh_token\":\"refresh\"}",
    )
    == Ok(auth.RefreshToken(
      "client-id",
      "client-secret",
      "refresh",
      "https://oauth2.googleapis.com/token",
      False,
    ))
}

pub fn from_text_uses_basic_auth_only_when_the_file_names_its_own_token_url_test() -> Nil {
  assert auth.from_text(
      "{\"type\":\"external_account_authorized_user\",\"client_id\":\"id\",\"client_secret\":\"secret\",\"refresh_token\":\"r\",\"token_url\":\"https://sts.example.com/token\"}",
    )
    == Ok(auth.RefreshToken(
      "id",
      "secret",
      "r",
      "https://sts.example.com/token",
      True,
    ))
}

pub fn from_text_rejects_a_credential_with_neither_shape_test() -> Nil {
  let assert Error(message) = auth.from_text("{\"type\":\"authorized_user\"}")
  assert string.contains(
    message,
    "neither a service-account key nor a refresh-token credential",
  )
}

pub fn from_text_rejects_malformed_json_test() -> Nil {
  assert result.is_error(auth.from_text("not json"))
}

fn encoded(request: types.Request) -> Dynamic {
  let assert Ok(albedo_openai.Exchange(body: raw, ..)) =
    wire.encode("t", project, location, request)
  let assert Ok(value) = json.parse(string_tree.to_string(raw), decode.dynamic)
  value
}

pub fn raw_json_schema_keeps_refs_unions_and_constraints_test() -> Nil {
  // A realistic MCP tool input: named reusable definition, nullable union,
  // required properties and constraints must survive without normalization.
  let schema_text =
    "{\"type\":\"object\",\"$defs\":{\"path\":{\"type\":\"string\",\"minLength\":1}},\"properties\":{\"path\":{\"$ref\":\"#/$defs/path\"},\"limit\":{\"anyOf\":[{\"type\":\"integer\",\"minimum\":1},{\"type\":\"null\"}]}},\"required\":[\"path\"],\"additionalProperties\":false}"
  let assert Ok(schema_value) = json.parse(schema_text, decode.dynamic)
  let schema = types.encode_value(schema_value)
  let req =
    types.Request(..gemini_request([types.User("list")]), tools: [
      types.Tool("list_files", "List files", schema, False),
    ])
  let value = encoded(req)
  let assert [tool] = at(value, ["tools"], decode.list(decode.dynamic))
  let assert [declaration] =
    at(tool, ["functionDeclarations"], decode.list(decode.dynamic))
  assert at(declaration, ["parametersJsonSchema"], decode.dynamic)
    == schema_value
  assert result.is_error(decode.run(
    declaration,
    decode.at(["parameters"], decode.dynamic),
  ))
  let formatted =
    encoded(
      types.Request(
        ..req,
        tools: [],
        options: types.Options(
          ..types.defaults,
          format: Some(types.JsonSchema("files", schema, True)),
        ),
      ),
    )
  assert at(
      formatted,
      ["generationConfig", "responseJsonSchema"],
      decode.dynamic,
    )
    == schema_value
  assert at(formatted, ["generationConfig", "responseMimeType"], decode.string)
    == "application/json"
}

pub fn json_object_format_requests_json_mime_type_test() -> Nil {
  let value =
    encoded(
      types.Request(
        ..gemini_request([types.User("hi")]),
        options: types.Options(..types.defaults, format: Some(types.JsonObject)),
      ),
    )
  assert at(value, ["generationConfig", "responseMimeType"], decode.string)
    == "application/json"
}

fn with_effort(model: String, effort: types.Effort) -> types.Request {
  types.Request(
    ..request(model, [types.User("hi")]),
    options: types.Options(..types.defaults, effort: Some(effort)),
  )
}

pub fn effort_uses_budgets_for_25_and_levels_for_3_test() -> Nil {
  list.each(
    [
      #("gemini-2.5-pro", types.Low, 1024),
      #("gemini-2.5-pro", types.High, 32_768),
      #("gemini-2.5-flash", types.Medium, 8192),
      #("gemini-2.5-flash", types.Minimal, 0),
      #("gemini-2.5-flash-lite", types.Minimal, 0),
    ],
    fn(case_) {
      let value =
        encoded(
          types.Request(
            ..with_effort(case_.0, case_.1),
            max_output_tokens: Some(65_536),
          ),
        )
      assert at(
          value,
          ["generationConfig", "thinkingConfig", "thinkingBudget"],
          decode.int,
        )
        == case_.2
      assert at(value, ["generationConfig", "maxOutputTokens"], decode.int)
        == 65_536
    },
  )
  list.each(
    [
      #("gemini-3-pro-preview", types.Low, "LOW"),
      #("gemini-3-flash-preview", types.Minimal, "MINIMAL"),
      #("gemini-3-flash-preview", types.Medium, "MEDIUM"),
      #("gemini-3.1-pro-preview", types.Medium, "MEDIUM"),
      #("gemini-3.1-flash-lite", types.Minimal, "MINIMAL"),
      #("gemini-3.5-flash", types.Minimal, "MINIMAL"),
      #("gemini-3.8-flash", types.Medium, "MEDIUM"),
    ],
    fn(case_) {
      let value = encoded(with_effort(case_.0, case_.1))
      assert at(
          value,
          ["generationConfig", "thinkingConfig", "thinkingLevel"],
          decode.string,
        )
        == case_.2
    },
  )
}

/// Thinking counts against `maxOutputTokens`, so a budget at or above a
/// clamped limit would leave a thinking-heavy turn no answer.
pub fn a_thinking_budget_leaves_the_limit_room_for_an_answer_test() -> Nil {
  list.each(
    [
      #("gemini-2.5-pro", types.High, 4096, 3072),
      #("gemini-2.5-pro", types.Low, 1024, 128),
      #("gemini-2.5-flash", types.Minimal, 1024, 0),
    ],
    fn(case_) {
      let value =
        encoded(
          types.Request(
            ..with_effort(case_.0, case_.1),
            max_output_tokens: Some(case_.2),
          ),
        )
      assert at(
          value,
          ["generationConfig", "thinkingConfig", "thinkingBudget"],
          decode.int,
        )
        == case_.3
    },
  )
}

/// A level the model lacks goes out as the nearest named level it takes, a
/// budgeted model takes every level as a budget, and a model the table does
/// not know gets no thinking control.
pub fn an_effort_maps_onto_the_controls_the_model_takes_test() -> Nil {
  let level = decode.at(["thinkingConfig", "thinkingLevel"], decode.string)
  list.each(
    [
      #("gemini-3-pro-preview", types.Medium, "LOW"),
      #("gemini-3-flash-preview", types.XHigh, "HIGH"),
      #("gemini-3.8-flash", types.Minimal, "LOW"),
    ],
    fn(case_) {
      let value = encoded(with_effort(case_.0, case_.1))
      assert at(value, ["generationConfig"], level) == case_.2
    },
  )
  let pro =
    encoded(
      types.Request(
        ..with_effort("gemini-2.5-pro", types.Minimal),
        max_output_tokens: Some(65_536),
      ),
    )
  assert at(
      pro,
      ["generationConfig", "thinkingConfig", "thinkingBudget"],
      decode.int,
    )
    == 1024
  list.each(
    [
      #("gemini-2.0-flash", types.High),
      #("gemini-30-pro", types.High),
      #("gemini-3.1-flash-image", types.Medium),
    ],
    fn(case_) {
      let value = encoded(with_effort(case_.0, case_.1))
      assert result.is_error(decode.run(
        value,
        decode.at(["generationConfig", "thinkingConfig"], decode.dynamic),
      ))
    },
  )
}

pub fn malformed_present_fields_fail_instead_of_becoming_empty_output_test() -> Nil {
  list.each(
    [
      "null", "[]", "{\"candidates\":null}", "{\"candidates\":{}}",
      "{\"candidates\":[null]}", "{\"candidates\":[{\"content\":null}]}",
      "{\"candidates\":[{\"content\":{\"parts\":{}}}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[null]}}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[{\"text\":1}]}}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[{\"thought\":\"yes\"}]}}]}",
      "{\"candidates\":[{\"finishReason\":null}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":null}]}}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"args\":{}}}]}}]}",
      "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"run\",\"args\":[]}}]}}]}",
      "{\"usageMetadata\":null}",
      "{\"usageMetadata\":{\"thoughtsTokenCount\":\"2\"}}",
      "{\"promptFeedback\":false}", "{\"error\":{\"message\":12}}",
    ],
    fn(data) {
      let assert Error(types.InvalidEvent(_)) = stream.reducer().feed(data)
    },
  )
}

pub fn terminal_limits_and_errors_never_publish_executable_calls_test() -> Nil {
  list.each(
    [
      #("MAX_TOKENS", types.LengthLimit),
      #("SAFETY", types.ContentFiltered(Some("SAFETY"), None)),
      #("MALFORMED_FUNCTION_CALL", types.OtherFinish("MALFORMED_FUNCTION_CALL")),
    ],
    fn(case_) {
      let assert Ok(turn) =
        reduce([
          "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"run\",\"args\":{}}}]}}]}",
          "{\"candidates\":[{\"finishReason\":\"" <> case_.0 <> "\"}]}",
        ])
      assert turn.finish == case_.1
      assert turn.tool_calls == []
      assert turn.call_indices == []
    },
  )
}

pub fn streamed_parallel_calls_replay_into_second_step_test() -> Nil {
  let assert Ok(turn) =
    reduce([
      "{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"first\",\"args\":{\"path\":\"a\"}}},{\"functionCall\":{\"name\":\"second\",\"args\":{}}}]},\"finishReason\":\"STOP\"}]}",
      "{\"usageMetadata\":{\"candidatesTokenCount\":2,\"thoughtsTokenCount\":3}}",
    ])
  let assert [item] = turn.output
  let assert [first, second] = turn.tool_calls
  let value =
    body([
      types.User("do both"),
      types.Replay(item),
      types.ToolOutput(first.id, "one", []),
      types.ToolOutput(second.id, "two", []),
    ])
  let assert [_, model, results] =
    at(value, ["contents"], decode.list(decode.dynamic))
  let assert [a, b] = at(model, ["parts"], decode.list(decode.dynamic))
  assert at(a, ["functionCall", "name"], decode.string) == "first"
  assert at(b, ["functionCall", "name"], decode.string) == "second"
  assert at(a, ["functionCall", "args", "path"], decode.string) == "a"
  // albedo-suite: an unsigned streamed call replays unsigned.
  assert result.is_error(decode.run(
    b,
    decode.at(["thoughtSignature"], decode.dynamic),
  ))
  let assert [a, b] = at(results, ["parts"], decode.list(decode.dynamic))
  assert at(a, ["functionResponse", "name"], decode.string) == "first"
  assert at(b, ["functionResponse", "response", "output"], decode.string)
    == "two"
  let assert Some(usage) = turn.usage
  assert usage.output_tokens == 5
}
