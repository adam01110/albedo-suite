//// Generic OpenAI-compatible provider authentication and client construction.

import albedo_bytes/digest
import albedo_ext_openai/accounts
import albedo_ext_openai/fast
import albedo_file
import albedo_http/body as request_body
import albedo_model as types
import albedo_model/cost
import albedo_model/refusal
import albedo_models_dev as models
import albedo_openai
import albedo_openai/catalog as model_catalog
import albedo_openai/count
import albedo_openai/headers
import albedo_openai/request as wire
import albedo_openai/stream as reducer
import albedo_sdk/extension
import albedo_sdk/key_accounts
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/model_lists
import albedo_sdk/network_context
import albedo_sdk/profiles as configuration
import albedo_sdk/rotation
import albedo_sdk/sessions
import albedo_sdk/settings
import albedo_sdk/storage
import albedo_sdk/token_count
import albedo_sdk/usage_feed
import gleam/bool
import gleam/dict
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import gleam/string_tree.{type StringTree}
import gleam/uri

pub type Config {
  Config(image_edge: Int, headers: dict.Dict(String, String))
}

pub fn extension() -> extension.Extension {
  extension.Extension(
    "openai",
    "API-key authentication for OpenAI-compatible Responses and Chat Completions providers",
    ["models"],
    [
      extension.ModelsPlugin(extension.ModelCatalog(lookup, list_models, None)),
      extension.ModelProviderPlugin(extension.ModelProvider(
        "openai",
        resolve,
        Some(fast_mode),
      )),
      extension.QuotaPlugin(usage_feed.Source(
        accounts: fn(_, _) { [] },
        profile: profile_quota,
        heal: fn(_, _, _) { Nil },
        fetch: None,
      )),
    ],
    extension.no_initialise,
    tables: [],
    uses: [],
  )
}

/// The ids the profile's own endpoint lists at `/models`. Until it first
/// answers, the models.dev list stays in place.
fn list_models(
  provider: String,
  endpoint: Option(String),
  keys: KeyEnvironment,
) -> extension.Listing {
  case provider, endpoint {
    "openai", Some(url) -> {
      let home = settings.home()
      case listing_key(home, url, keys) {
        Ok(key) -> extension.Remote(key, fn() { models(home, url, keys) }, [])
        Error(Nil) -> extension.Unlisted
      }
    }
    _, _ -> extension.Unlisted
  }
}

fn listing_key(
  home: String,
  endpoint: String,
  keys: KeyEnvironment,
) -> Result(String, Nil) {
  let endpoint = model_catalog.root(endpoint)
  let host =
    uri.parse(endpoint)
    |> result.map(fn(url) { url.host })
    |> result.unwrap(None)
  case host {
    Some("api.openai.com") | Some("chatgpt.com") -> Error(Nil)
    _ ->
      Ok(endpoint <> "\u{0000}" <> accounts.discovery_key(home, endpoint, keys))
  }
}

fn fetch_models(
  home: String,
  endpoint: String,
  keys: KeyEnvironment,
) -> Result(#(Int, BitArray), String) {
  let endpoint = model_catalog.root(endpoint)
  case endpoint {
    "" -> Error("no endpoint")
    _ ->
      model_lists.fetch(
        endpoint,
        accounts.discovery_key(home, endpoint, keys),
        user_agent,
        45_000,
      )
  }
}

fn resolve(
  context: extension.ModelContext,
) -> Option(Result(extension.Upstream, String)) {
  use <- bool.guard(context.provider != "openai", None)
  Some({
    use config <- result.try(configuration.settings(
      context.home,
      context.profile,
      config_decoder(),
    ))
    use <- bool.guard(
      config.image_edge < 1,
      Error("imageEdge in config.json must be a positive number of pixels"),
    )
    use extra_headers <- result.try(
      headers.validate(config.headers, ["user-agent", "session-id"]),
    )
    let pool =
      pool_mode(
        context.home,
        context.profile,
        context.session,
        context.protocol,
        context.fast,
        context.keys,
        extra_headers,
        fn() { lookup_session_name(context.storage, context.session) },
      )
    use connection <- result.map(pool.current())
    let upstream =
      key_accounts.upstream(pool, connection, explain(
        connection.client.api_key == "",
        _,
      ))
    extension.Upstream(
      ..upstream,
      images: types.ImageLimits(
        int.min(config.image_edge, types.max_image_edge),
        None,
        vision_profile(connection.client.base_url),
        case connection.client.protocol {
          types.ChatCompletions -> types.chat_audio
          types.Responses -> []
        },
        False,
        types.request_clip_budget,
        max_clip_bytes(connection.client.base_url),
        types.full_fidelity,
      ),
      output: output_ceiling(connection.client.base_url),
      count: case connection.client.protocol {
        types.Responses ->
          Some(key_accounts.count(
            pool,
            token_count.responses_endpoint(_, refusal.openai),
            count.responses_body,
          ))
        types.ChatCompletions -> None
      },
    )
  })
}

/// OpenRouter skips every upstream whose own cap is below a request's output
/// limit, so a catalogued ceiling it was not asked for narrows the route; it
/// gets only a limit the caller names.
pub fn output_ceiling(base_url: String) -> extension.OutputCeiling {
  case is_openrouter(host_of(base_url)) {
    True -> extension.ProviderCeiling
    False -> extension.NoCeiling
  }
}

/// OpenAI's own endpoint is read by OpenAI's vision stack. OpenRouter fronts
/// any vendor's, so it states none but takes Anthropic's request budget; any
/// other host is unmeasured.
fn vision_profile(base_url: String) -> types.VisionProfile {
  let host = host_of(base_url)
  case host == "api.openai.com", is_openrouter(host) {
    True, _ -> types.openai_vision
    _, True -> types.VisionProfile(types.DefaultGeometry, False, 90)
    False, False -> types.default_vision
  }
}

/// openai publishes no input_audio limit. azure takes audio files of at most
/// 20 MB.
/// https://learn.microsoft.com/en-us/azure/foundry/openai/audio-completions-quickstart
fn max_clip_bytes(base_url: String) -> Int {
  let host = host_of(base_url)
  case
    list.any(
      [
        ".openai.azure.com",
        ".cognitiveservices.azure.com",
        ".services.ai.azure.com",
      ],
      string.ends_with(host, _),
    )
  {
    True -> 20_000_000
    False -> types.max_clip_bytes
  }
}

fn is_openrouter(host: String) -> Bool {
  host == "openrouter.ai" || string.ends_with(host, ".openrouter.ai")
}

fn host_of(base_url: String) -> String {
  uri.parse(base_url)
  |> result.map(fn(parsed) { option.unwrap(parsed.host, "") })
  |> result.unwrap("")
  |> string.lowercase
}

fn fast_mode(context: extension.ModelContext) -> extension.FastMode {
  let pool =
    pool_mode(
      context.home,
      context.profile,
      context.session,
      context.protocol,
      context.fast,
      context.keys,
      [],
      fn() { "" },
    )
  use connection <- key_accounts.fast_mode(
    pool,
    selection_error_prefix: "could not select an OpenAI API key account to check its endpoint: ",
  )
  case fast.supports(context.model, connection.client.base_url) {
    True -> extension.FastAvailable(mode: fast.mode, source: fast.source)
    False ->
      extension.FastUnavailable(
        "OpenAI Fast mode is documented only for listed models on https://api.openai.com/v1",
      )
  }
}

/// The profile's chosen keys; a plain profile never includes sibling accounts.
pub fn pool(
  home: String,
  profile: String,
  session: String,
  protocol: types.Protocol,
  keys: KeyEnvironment,
) -> rotation.Pool(key_accounts.Connection) {
  pool_mode(home, profile, session, protocol, False, keys, [], fn() { "" })
}

/// A compatible profile polls the feed its endpoint host names, with the key
/// its requests would send. Alibaba's feed is its `bl` CLI, which needs none.
fn profile_quota(
  home: String,
  name: String,
  keys: KeyEnvironment,
) -> Result(usage_feed.Target, Nil) {
  use #(base_url, _) <- result.try(
    configuration.settings(home, name, quota_profile_decoder())
    |> result.replace_error(Nil),
  )
  use provider <- result.try(feed_provider(base_url))
  case provider {
    "alibaba" ->
      Ok(usage_feed.Target(
        "alibaba",
        "alibaba",
        json.object([#("kind", json.string("cli"))]),
      ))
    _ -> {
      let pool = pool(home, name, "quota", types.Responses, keys)
      use connection <- result.try(pool.current() |> result.replace_error(Nil))
      usage_feed.key_target(
        provider,
        name,
        key_accounts.key(connection.account),
      )
    }
  }
}

fn quota_profile_decoder() -> decode.Decoder(#(String, String)) {
  use base_url <- decode.optional_field("baseUrl", "", decode.string)
  use api_key <- decode.optional_field("apiKey", "", decode.string)
  decode.success(#(base_url, api_key))
}

/// The usage feed an endpoint host names. Alibaba's hosts share one feed.
fn feed_provider(base_url: String) -> Result(String, Nil) {
  use parsed <- result.try(uri.parse(base_url) |> result.replace_error(Nil))
  use host <- result.try(parsed.host |> option.to_result(Nil))
  case string.lowercase(host) {
    "hyper.charm.land" -> Ok("hyper")
    "api.deepseek.com" -> Ok("deepseek")
    "token-plan.ap-southeast-1.maas.aliyuncs.com"
    | "dashscope.aliyuncs.com"
    | "dashscope-intl.aliyuncs.com"
    | "coding.dashscope.aliyuncs.com"
    | "coding-intl.dashscope.aliyuncs.com" -> Ok("alibaba")
    _ -> Error(Nil)
  }
}

fn pool_mode(
  home: String,
  profile: String,
  session: String,
  protocol: types.Protocol,
  fast_enabled: Bool,
  keys: KeyEnvironment,
  extra_headers: List(headers.Header),
  session_name: fn() -> String,
) -> rotation.Pool(key_accounts.Connection) {
  let account_profile = key_accounts.Profile(home, "openai", profile, keys)
  key_accounts.pool(
    fn() { accounts.select(account_profile, session) },
    fn(account) {
      let endpoint = key_accounts.endpoint(account)
      let key = key_accounts.key(account)
      use <- bool.guard(
        endpoint == ""
          || string.contains(key, "\r")
          || string.contains(key, "\n"),
        Error("OpenAI provider configuration is invalid; run /login"),
      )
      Ok(albedo_openai.client(protocol, endpoint, key))
    },
    fn(client, request, on_event) {
      // The endpoint's own facts, else models.dev's, as the catalog reads them.
      let request =
        lookup(request.model, Some(client.base_url))
        |> option.lazy_or(fn() {
          models.lookup(request.model, Some(client.base_url))
        })
        |> extension.within_listed_efforts(request, _)
      use request <- result.try(fast.request_for_mode(
        client.base_url,
        request,
        fast_enabled,
      ))
      let custom = case extra_headers {
        [] -> []
        _ -> headers.expand(extra_headers, session, session_name())
      }
      use exchange <- result.try(albedo_openai.encode_request(
        client,
        request,
        encoder(client, custom),
      ))
      albedo_openai.exchange(
        albedo_openai.Exchange(
          ..exchange,
          headers: list.flatten([
            exchange.headers,
            identity_headers(session),
            custom,
          ]),
        ),
        network_context.transport(),
        reducer.reducer_with(client.protocol, cost.gateway),
        on_event,
      )
    },
  )
}

/// What a model request says about its sender: albedo's user agent, as the
/// endpoint's `/models` request names it, and the session in `session-id`,
/// which a gateway keeps a conversation on one upstream account and prompt
/// cache by. An empty id, or one that is not plain header text, sends no
/// session.
pub fn identity_headers(session: String) -> List(#(String, String)) {
  let plain =
    session != ""
    && string.to_utf_codepoints(session)
    |> list.all(is_plain_session_codepoint)
  case plain {
    True -> [#("user-agent", user_agent), #("session-id", session)]
    False -> [#("user-agent", user_agent)]
  }
}

fn is_plain_session_codepoint(codepoint: UtfCodepoint) -> Bool {
  let value = string.utf_codepoint_to_int(codepoint)
  is_ascii_alnum_code(value) || value == 45 || value == 46 || value == 95
}

fn is_ascii_alnum_code(value: Int) -> Bool {
  { value >= 48 && value <= 57 }
  || { value >= 65 && value <= 90 }
  || { value >= 97 && value <= 122 }
}

/// The user agent of every request this extension sends.
const user_agent = "albedo"

/// Fireworks accepts gzip but rejects the zstd bodies OpenAI accepts.
pub fn encoder(
  client: albedo_openai.Client,
  custom: List(#(String, String)),
) -> fn(types.Protocol, types.Request) -> Result(StringTree, types.Error) {
  let responses = client.protocol == types.Responses
  let encoded =
    list.any(custom, fn(header) {
      string.lowercase(header.0) == "content-encoding"
    })
  case responses && fast.canonical(client.base_url) {
    True -> fn(protocol, request) {
      wire.encode(protocol, request) |> result.map(request_body.zstd)
    }
    False ->
      case responses && fireworks(client.base_url) && !encoded {
        True -> fn(protocol, request) {
          wire.encode(protocol, request) |> result.map(request_body.gzip)
        }
        False -> wire.encode
      }
  }
}

fn fireworks(endpoint: String) -> Bool {
  endpoint == "https://api.fireworks.ai/inference/v1"
  || endpoint == "https://api.fireworks.ai/inference/v1/"
}

fn explain(keyless: Bool, error: types.Error) -> Option(String) {
  case error {
    types.Refused(types.CredentialRejected, ..) ->
      Some(case keyless {
        True -> "This endpoint requires an API key; add a key in /login"
        False -> "The provider rejected this API key; update it in /login"
      })
    types.Refused(types.RateLimited(_), _, detail) ->
      Some("Provider limit reached: " <> detail)
    _ -> None
  }
}

pub fn config_decoder() -> decode.Decoder(Config) {
  // An endpoint that takes smaller images than albedo's own bound says so, and
  // images over it are refused or scaled like they are for Claude.
  use image_edge <- decode.optional_field(
    "imageEdge",
    None,
    decode.optional(decode.int),
  )
  use extra_headers <- decode.optional_field(
    "headers",
    None,
    decode.optional(decode.dict(decode.string, decode.string)),
  )
  decode.success(Config(
    option.unwrap(image_edge, types.max_image_edge),
    option.unwrap(extra_headers, dict.new()),
  ))
}

fn lookup_session_name(db: storage.Storage, session: String) -> String {
  case sessions.names(db, [session]) {
    Ok([names, ..]) ->
      headers.session_name(names.given, names.family, names.title)
    _ -> ""
  }
}

fn models(
  home: String,
  endpoint: String,
  keys: KeyEnvironment,
) -> Result(List(String), String) {
  use #(status, body) <- result.try(fetch_models(home, endpoint, keys))
  case status {
    200 -> {
      let produces = model_catalog.output_modalities(body)
      use ids <- result.map(
        model_catalog.ids(body, fn(id) { is_chat_model(id, produces) }),
      )
      save_facts(
        home,
        endpoint,
        model_catalog.input_modalities(body),
        model_catalog.efforts(body),
      )
      ids
    }
    _ -> Error("endpoint returned HTTP " <> int.to_string(status))
  }
}

/// What the endpoint's own /models list says about one model: the input
/// modalities it reads and the reasoning effort names it takes.
pub type ModelFact {
  ModelFact(modalities: List(String), efforts: List(String))
}

/// What the endpoint's own /models list says a model reads and the efforts it
/// takes, saved when the list is fetched; a text-only model then gets no
/// images. Other facts come from models.dev as before.
pub fn lookup(
  model: String,
  endpoint: Option(String),
) -> Option(extension.ModelInfo) {
  use url <- option.then(endpoint)
  use saved <- option.then(read_facts(settings.home(), url))
  use facts <- option.then(dict.get(saved, model) |> option.from_result)
  Some(models.complete_model(
    extension.ModelInfo(
      ..extension.blank_model(model, "openai"),
      input_modalities: facts.modalities,
      efforts: types.parse_efforts(facts.efforts),
      endpoint: Some(url),
      source: "the endpoint's /models list",
    ),
    Some(url),
  ))
}

/// The saved facts for `endpoint`, keyed by model id. Older files hold a
/// bare modality list per model, which still loads with no efforts.
pub fn read_facts(
  home: String,
  endpoint: String,
) -> Option(dict.Dict(String, ModelFact)) {
  albedo_file.read(albedo_file.join(home, facts_file(endpoint)))
  |> result.try(fn(bytes) {
    json.parse_bits(bytes, facts_decoder()) |> result.replace_error(Nil)
  })
  |> option.from_result
}

pub fn save_facts(
  home: String,
  endpoint: String,
  modalities: List(#(String, List(String))),
  efforts: List(#(String, List(String))),
) -> Nil {
  let path = albedo_file.join(home, facts_file(endpoint))
  let text = facts_json(modalities, efforts) |> json.to_string
  let _saved = albedo_file.write_private(path, <<text:utf8>>)
  Nil
}

fn facts_decoder() -> decode.Decoder(dict.Dict(String, ModelFact)) {
  decode.dict(
    decode.string,
    decode.one_of(model_fact_decoder(), [
      decode.map(decode.list(decode.string), fn(modalities) {
        ModelFact(modalities: modalities, efforts: [])
      }),
    ]),
  )
}

fn model_fact_decoder() -> decode.Decoder(ModelFact) {
  use modalities <- decode.field("modalities", decode.list(decode.string))
  use efforts <- decode.field("efforts", decode.list(decode.string))
  decode.success(ModelFact(modalities: modalities, efforts: efforts))
}

fn facts_json(
  modalities: List(#(String, List(String))),
  efforts: List(#(String, List(String))),
) -> json.Json {
  let modalities = dict.from_list(modalities)
  let efforts = dict.from_list(efforts)
  let ids =
    dict.keys(modalities)
    |> list.append(dict.keys(efforts))
    |> list.unique
    |> list.sort(string.compare)
  json.object(
    list.map(ids, fn(id) {
      #(
        id,
        json.object([
          #(
            "modalities",
            json.array(
              dict.get(modalities, id) |> result.unwrap([]),
              json.string,
            ),
          ),
          #(
            "efforts",
            json.array(dict.get(efforts, id) |> result.unwrap([]), json.string),
          ),
        ]),
      )
    }),
  )
}

/// One file per endpoint, named by a hash of its root url. The prefix stays
/// `openai-modalities-` so endpoints fetched before efforts existed keep
/// their saved modalities.
pub fn facts_file(endpoint: String) -> String {
  let id = digest.hex(digest.sha256(<<model_catalog.root(endpoint):utf8>>))
  "openai-modalities-" <> id <> ".json"
}

// Keep non-chat entitlements out of every compatible endpoint's picker: a
// model that lists its outputs is a chat model when it produces text, and the
// id name filter judges only the models whose row lists none.
pub fn is_chat_model(
  id: String,
  produces: List(#(String, List(String))),
) -> Bool {
  id != "auto"
  && case list.key_find(produces, id) {
    Ok(outputs) -> list.contains(outputs, "text")
    Error(Nil) ->
      !list.any(
        ["audio", "tts", "realtime", "image", "wan", "asr", "livetranslate"],
        fn(marker) { string.contains(string.lowercase(id), marker) },
      )
  }
}
