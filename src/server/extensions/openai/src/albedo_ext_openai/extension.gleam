//// Generic OpenAI-compatible provider authentication and client construction.

import albedo_ext_openai/accounts
import albedo_ext_openai/embeddings
import albedo_ext_openai/fast
import albedo_http/buffered
import albedo_model as types
import albedo_model/cost
import albedo_model/refusal
import albedo_models_dev as models
import albedo_models_dev/endpoint_models
import albedo_openai
import albedo_openai/catalog as model_catalog
import albedo_openai/count
import albedo_openai/headers
import albedo_openai/request as wire
import albedo_openai/request_coding
import albedo_openai/stream as reducer
import albedo_sdk/extension
import albedo_sdk/http
import albedo_sdk/key_accounts
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/network_context
import albedo_sdk/profiles as configuration
import albedo_sdk/retrieval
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
  Config(
    image_edge: Int,
    headers: dict.Dict(String, String),
    request_encodings: dict.Dict(String, String),
  )
}

pub fn extension() -> extension.Extension {
  extension.Extension(
    "openai",
    "API-key authentication for OpenAI-compatible Responses and Chat Completions providers",
    ["models"],
    [
      extension.ModelsPlugin(extension.ModelCatalog(lookup, list_models, None)),
      extension.ModelProviderPlugin(
        extension.ModelProvider(
          ..extension.chat_provider("openai", resolve),
          fast_mode: Some(fast_mode),
          embed: Some(embed),
        ),
      ),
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
        Ok(key) ->
          extension.Remote(
            key,
            fn() {
              endpoint_models.list(
                home,
                url,
                endpoint_models.discovery_key(home, "openai", url, keys),
                user_agent,
              )
            },
            [],
          )
        Error(Nil) -> extension.Unlisted
      }
    }
    _, _ -> extension.Unlisted
  }
}

fn lookup(
  model: String,
  endpoint: Option(String),
) -> Option(extension.ModelInfo) {
  endpoint_models.lookup("openai", model, endpoint)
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
      Ok(
        endpoint
        <> "\u{0000}"
        <> endpoint_models.discovery_key(home, "openai", endpoint, keys),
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
    use extra_headers <- result.try(own_headers(config))
    use codings <- result.try(request_coding.parse(config.request_encodings))
    let pool =
      pool_mode(
        context.home,
        context.profile,
        context.session,
        context.protocol,
        context.fast,
        context.keys,
        extra_headers,
        codings,
        fn() { lookup_session_name(context.storage, context.session) },
      )
    use connection <- result.map(pool.current())
    let features =
      rotation.Features(
        ..rotation.defaults(),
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
    key_accounts.configured(
      pool,
      connection,
      explain(connection.client.api_key == "", _),
      features,
    )
  })
}

fn own_headers(config: Config) -> Result(List(headers.Header), String) {
  headers.validate(config.headers, ["user-agent", "session-id"])
}

fn embed(
  context: extension.ModelContext,
  texts: retrieval.Texts,
) -> Result(List(retrieval.Vector), String) {
  use config <- result.try(configuration.settings(
    context.home,
    context.profile,
    config_decoder(),
  ))
  use extra_headers <- result.try(own_headers(config))
  let pool =
    pool(
      context.home,
      context.profile,
      context.session,
      context.protocol,
      context.keys,
    )
  use connection <- result.try(pool.current())
  let client = connection.client
  let authorization = case client.api_key {
    "" -> []
    key -> [#("authorization", "Bearer " <> key)]
  }
  let sent =
    list.flatten([
      authorization,
      headers.identity(user_agent, context.session),
      headers.expand(
        extra_headers,
        context.session,
        lookup_session_name(context.storage, context.session),
      ),
    ])
  embeddings.embed(
    fn(body) {
      http.post_json(
        model_catalog.root(client.base_url) <> "/embeddings",
        sent,
        body,
        buffered.Timeouts(60_000, 10_000),
      )
    },
    context.model,
    !fast.canonical(client.base_url),
    texts,
  )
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
      request_coding.none(),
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
  pool_mode(
    home,
    profile,
    session,
    protocol,
    False,
    keys,
    [],
    request_coding.none(),
    fn() { "" },
  )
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

/// Only Coding Plan profiles should send their key to Z.ai's quota API.
/// Standard API profiles use the same host and a different path.
fn feed_provider(base_url: String) -> Result(String, Nil) {
  use parsed <- result.try(uri.parse(base_url) |> result.replace_error(Nil))
  use host <- result.try(parsed.host |> option.to_result(Nil))
  case string.lowercase(host) {
    "hyper.charm.land" -> Ok("hyper")
    "api.deepseek.com" -> Ok("deepseek")
    "api.z.ai" ->
      case parsed.path {
        "/api/coding/paas/v4" | "/api/coding/paas/v4/" -> Ok("zai")
        _ -> Error(Nil)
      }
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
  codings: request_coding.Codings,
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
      use request <- result.try(prepare_request(client, request, fast_enabled))
      let custom = case extra_headers {
        [] -> []
        _ -> headers.expand(extra_headers, session, session_name())
      }
      use exchange <- result.try(albedo_openai.encode_request(
        client,
        request,
        encoder(client, custom, codings),
      ))
      albedo_openai.exchange(
        albedo_openai.Exchange(
          ..exchange,
          headers: list.flatten([
            exchange.headers,
            headers.identity(user_agent, session),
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

/// Applies the endpoint's `/models` facts, models.dev fallback, `model-facts.json`,
/// and Fast mode rules to `request` before encoding.
pub fn prepare_request(
  client: albedo_openai.Client,
  request: types.Request,
  fast_enabled: Bool,
) -> Result(types.Request, types.Error) {
  let request =
    lookup(request.model, Some(client.base_url))
    |> option.lazy_or(fn() {
      models.lookup(request.model, Some(client.base_url))
    })
    |> extension.with_model_facts(
      "openai",
      request.model,
      Some(client.base_url),
    )
    |> extension.within_listed_efforts(request, _)
  fast.request_for_mode(client.base_url, request, fast_enabled)
}

/// The user agent of every request this extension sends.
const user_agent = "albedo"

/// The body coding of a model request: none when profile headers set a
/// content-encoding, else the profile's coding for this base URL, else the
/// known endpoint's. Fireworks accepts gzip but rejects the zstd bodies OpenAI
/// accepts.
pub fn encoder(
  client: albedo_openai.Client,
  custom: List(#(String, String)),
  codings: request_coding.Codings,
) -> fn(types.Protocol, types.Request) -> Result(StringTree, types.Error) {
  let known = case
    client.protocol,
    fast.canonical(client.base_url),
    fireworks(client.base_url)
  {
    types.Responses, True, _ -> Some(request_coding.Zstd)
    types.Responses, False, True -> Some(request_coding.Gzip)
    _, _, _ -> None
  }
  let coding = case request_coding.sets_encoding(custom) {
    True -> None
    False -> request_coding.lookup(codings, client.base_url) |> option.or(known)
  }
  case coding {
    Some(coding) -> fn(protocol, request) {
      wire.encode(protocol, request)
      |> result.map(request_coding.encode(coding, _))
    }
    None -> wire.encode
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
  use request_encodings <- decode.optional_field(
    "requestEncodings",
    None,
    decode.optional(decode.dict(decode.string, decode.string)),
  )
  decode.success(Config(
    option.unwrap(image_edge, types.max_image_edge),
    option.unwrap(extra_headers, dict.new()),
    option.unwrap(request_encodings, dict.new()),
  ))
}

fn lookup_session_name(db: storage.Storage, session: String) -> String {
  case sessions.names(db, [session]) {
    Ok([names, ..]) ->
      headers.session_name(names.given, names.family, names.title)
    _ -> ""
  }
}
