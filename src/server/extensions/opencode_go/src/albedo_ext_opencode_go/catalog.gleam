//// OpenCode Go catalog: model context limits, modalities, reasoning effort,
//// live /models entitlement discovery, and the api each listed model is
//// served on.

import albedo_bytes/digest
import albedo_ext_opencode_go/accounts
import albedo_ext_opencode_go/routing
import albedo_file
import albedo_models_dev as models
import albedo_openai/catalog as model_catalog
import albedo_sdk/extension
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/model_lists
import albedo_sdk/settings
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

const default_base_url = "https://opencode.ai/inference/go/v1"

pub fn catalog() -> extension.ModelCatalog {
  extension.ModelCatalog(lookup, list_models, None)
}

fn lookup(id: String, at: Option(String)) -> Option(extension.ModelInfo) {
  let is_opencode_go_endpoint = case at {
    None -> True
    Some(url) -> routing.owns_endpoint(settings.home(), url)
  }
  use <- bool.guard(!is_opencode_go_endpoint, None)

  let target_endpoint = option.unwrap(at, default_base_url)
  let listed = model_lists.saved("opencode-go", list_key(at))
  let base =
    extension.ModelInfo(
      ..extension.blank_model(id, "opencode-go"),
      endpoint: Some(target_endpoint),
      environment: ["OPENCODE_GO_API_KEY", "OPENCODE_API_KEY"],
      source: "OpenCode Go catalog",
    )
  case models.lookup_provider("opencode-go", id) {
    Some(found) -> {
      use <- bool.guard(
        at == None
          && models.lookup_provider("anthropic", id) != None
          && result.is_error(listed),
        None,
      )
      Some(
        extension.ModelInfo(
          ..found,
          provider: "opencode-go",
          endpoint: Some(target_endpoint),
          environment: ["OPENCODE_GO_API_KEY", "OPENCODE_API_KEY"],
        ),
      )
    }
    None -> {
      use <- bool.guard(!list.contains(result.unwrap(listed, []), id), None)
      Some(models.complete_model(base, Some(target_endpoint)))
    }
  }
}

fn list_models(
  provider: String,
  endpoint: Option(String),
  keys: KeyEnvironment,
) -> extension.Listing {
  case provider {
    "opencode-go" -> {
      let home = settings.home()
      extension.Remote(
        list_key(endpoint),
        fn() { models(home, option.unwrap(endpoint, ""), keys) },
        models.list("opencode-go", None),
      )
    }
    _ -> extension.Unlisted
  }
}

/// Lists are kept per endpoint; no endpoint means the default one.
fn list_key(endpoint: Option(String)) -> String {
  model_catalog.root(option.unwrap(endpoint, default_base_url))
}

fn models(
  home: String,
  endpoint: String,
  keys: KeyEnvironment,
) -> Result(List(String), String) {
  use #(url, key) <- result.try(accounts.discovery(home, endpoint, keys))
  // Lists are cached per endpoint, so fetch the requested one, keyless when
  // discovery only found another endpoint's key.
  let #(url, key) = case
    endpoint == "" || model_catalog.root(url) == model_catalog.root(endpoint)
  {
    True -> #(url, key)
    False -> #(endpoint, "")
  }
  use #(status, body) <- result.try(model_lists.fetch(
    url,
    key,
    "albedo/1.0",
    10_000,
  ))
  case status {
    200 -> {
      // A 200 that is not a list keeps the routes the last good fetch wrote;
      // the ids are read first so a broken body can never reach the save.
      use ids <- result.try(model_catalog.ids(body, is_chat_model))
      // Keyed by the endpoint the list came from, which is the one a request
      // resolves to: a listing asked for without an endpoint is answered for
      // the profile's.
      save_apis(home, url, apis(body))
      Ok(ids)
    }
    _ -> Error("endpoint returned HTTP " <> int.to_string(status))
  }
}

/// The API each listed model says it is served on, as the OpenCode gateway
/// lists it: `recommended_api` when the row names one, otherwise the model's
/// only `api` key. A row that names neither, or several apis without
/// recommending one, is left out. The fields are the gateway's own extension
/// of the OpenAI list shape — no other gateway sends them — so they are read
/// here rather than in the shared `albedo_openai/catalog`.
pub fn apis(body: BitArray) -> List(#(String, String)) {
  let row = {
    use id <- decode.field("id", decode.string)
    use recommended <- decode.optional_field(
      "recommended_api",
      None,
      decode.optional(decode.string),
    )
    use api <- decode.optional_field(
      "api",
      dict.new(),
      decode.dict(decode.string, decode.dynamic),
    )
    decode.success(#(id, recommended, api))
  }
  json.parse_bits(body, decode.at(["data"], decode.list(decode.dynamic)))
  |> result.unwrap([])
  |> list.filter_map(fn(item) { decode.run(item, row) })
  |> list.filter_map(fn(entry) {
    let #(id, recommended, api) = entry
    let named = case recommended {
      Some(name) ->
        case string.trim(name) {
          "" -> None
          trimmed -> Some(trimmed)
        }
      None -> None
    }
    let name = case named {
      Some(name) -> Some(name)
      None ->
        case dict.keys(api) {
          [only] -> Some(only)
          _ -> None
        }
    }
    case name {
      Some(name) -> Ok(#(id, name))
      None -> Error(Nil)
    }
  })
}

/// What the last fetch from `endpoint` said each model is served on, saved
/// per endpoint so a route survives a restart; empty until one lands.
pub fn saved_apis(home: String, endpoint: String) -> Dict(String, String) {
  albedo_file.read(albedo_file.join(home, routes_file(endpoint)))
  |> result.try(fn(bytes) {
    json.parse_bits(bytes, decode.dict(decode.string, decode.string))
    |> result.replace_error(Nil)
  })
  |> result.unwrap(dict.new())
}

/// Saves what the last fetch from `endpoint` said each model is served on.
fn save_apis(
  home: String,
  endpoint: String,
  apis: List(#(String, String)),
) -> Nil {
  let text =
    json.object(list.map(apis, fn(entry) { #(entry.0, json.string(entry.1)) }))
    |> json.to_string
  let _saved =
    albedo_file.write_private(albedo_file.join(home, routes_file(endpoint)), <<
      text:utf8,
    >>)
  Nil
}

/// The route table for `endpoint`, named by a hash of its root url like the
/// other per-endpoint facts a /models fetch saves. One file per gateway, so
/// two endpoints in one home never share an answer.
fn routes_file(endpoint: String) -> String {
  "opencode-go-routes-"
  <> digest.hex(digest.sha256(<<model_catalog.root(endpoint):utf8>>))
  <> ".json"
}

// Exclude image generation, TTS, audio, realtime, and speech routes.
fn is_chat_model(id: String) -> Bool {
  id != "auto"
  && !list.any(["audio", "tts", "realtime", "image", "asr"], fn(marker) {
    string.contains(id, marker)
  })
}
