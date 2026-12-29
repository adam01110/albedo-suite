//// Quota sources, readings and the shared HTTP transport. The native feeds
//// in usage_feed/poll use this transport under the poller's network route.
//// Never log credentials, requests or response bodies.

import albedo_bytes
import albedo_http/buffered
import albedo_sdk/http
import albedo_sdk/key_environment.{type KeyEnvironment}
import gleam/bit_array
import gleam/json
import gleam/list
import gleam/option.{type Option, None}
import gleam/result
import gleam/string

/// A feed receives an access token and non-secret provider metadata,
/// never a refresh token or a mutable credential-store representation.
pub fn oauth_credential(
  access: String,
  metadata: List(#(String, String)),
  extra: List(#(String, json.Json)),
) -> json.Json {
  let fields = [
    #("kind", json.string("oauth")),
    #("access", json.string(access)),
    ..list.filter_map(metadata, fn(field) {
      case field.1 {
        "" -> Error(Nil)
        _ -> Ok(#(field.0, json.string(field.1)))
      }
    })
  ]
  case extra {
    [] -> json.object(fields)
    _ -> json.object([#("extra", json.object(extra)), ..fields])
  }
}

/// One polled account: a provider id, the account's non-secret
/// label, and the credential to poll it with.
pub type Target {
  Target(provider: String, label: String, credential: json.Json)
}

/// The accounts one provider extension offers the daemon's quota poller.
pub type Source {
  Source(
    /// The extension's own sign-in accounts under `home`, with credentials
    /// refreshed the way requests refresh them. The runtime's key environment
    /// names the environment key accounts a source may also poll.
    accounts: fn(String, KeyEnvironment) -> List(Target),
    /// The account a saved profile of this extension polls, given `home`,
    /// the profile name, and the runtime's key environment, or `Error(Nil)`
    /// when the profile has no feed.
    profile: fn(String, String, KeyEnvironment) -> Result(Target, Nil),
    /// Runs after every report the feed returns for one of this source's
    /// targets, given `home`, the target's label, and the report's limits.
    heal: fn(String, String, List(Limit)) -> Nil,
    /// The source's own reading of one of its targets, for a provider without
    /// a native feed (albedo-suite); `None` uses the native feed.
    fetch: Option(fn(json.Json) -> Result(Report, String)),
  )
}

/// A source that polls only `provider` sign-in accounts: `quota` lists each
/// account's label and credential.
pub fn accounts_source(
  provider: String,
  quota: fn(String) -> List(#(String, json.Json)),
) -> Source {
  Source(
    accounts: fn(home, _) {
      list.map(quota(home), fn(value) { Target(provider, value.0, value.1) })
    },
    profile: fn(_, _, _) { Error(Nil) },
    heal: fn(_, _, _) { Nil },
    fetch: None,
  )
}

/// The target for an API key, or `Error(Nil)` when the key is blank.
pub fn key_target(
  provider: String,
  label: String,
  api_key: String,
) -> Result(Target, Nil) {
  case string.trim(api_key) {
    "" -> Error(Nil)
    key ->
      Ok(Target(
        provider,
        label,
        json.object([
          #("kind", json.string("apiKey")),
          #("apiKey", json.string(key)),
        ]),
      ))
  }
}

pub type Limit {
  Limit(
    id: String,
    label: String,
    used_percent: Option(Float),
    window_label: Option(String),
    window_seconds: Option(Int),
    resets_at: Option(Int),
    scope: Option(String),
    status: String,
  )
}

pub type Report {
  Report(
    account_id: Option(String),
    email: Option(String),
    plan: Option(String),
    limits: List(Limit),
    error: Option(String),
  )
}

/// A transport failure returns status zero and the native reason. A body
/// carries its content type separately, defaulting to application/json.
pub fn http_request(
  method: String,
  url: String,
  headers: List(#(String, String)),
  body: Option(String),
) -> #(Int, String) {
  let content_type = fn(header: #(String, String)) {
    string.lowercase(header.0) == "content-type"
  }
  let body =
    option.map(body, fn(payload) {
      buffered.Body(
        list.find(headers, content_type)
          |> result.map(fn(header) { header.1 })
          |> result.unwrap("application/json"),
        bit_array.from_string(payload),
      )
    })
  let headers = list.filter(headers, fn(header) { !content_type(header) })
  case buffered.supported_method(method) {
    // httpc's own answer for a method it does not send.
    False -> #(0, "invalid_method")
    True ->
      case
        http.request(
          method,
          url,
          headers,
          body,
          buffered.Timeouts(30_000, 10_000),
        )
      {
        Ok(response) -> response_text(response.status, response.body)
        Error(reason) -> #(0, reason)
      }
  }
}

/// Bytes of a refused body quoted in its error.
const preview_bytes = 200

/// A quota response as the feed reads it: its status and body when the body
/// is UTF-8, else status 0, the feed's transport failure, with a short lossy
/// preview. Only the preview is decoded lossily: replacing every invalid byte
/// of a large hostile body costs far more time and memory than refusing it.
@internal
pub fn response_text(status: Int, body: BitArray) -> #(Int, String) {
  case bit_array.to_string(body) {
    Ok(text) -> #(status, text)
    Error(Nil) -> {
      let preview = albedo_bytes.utf8_lossy_prefix(body, preview_bytes)
      #(0, "quota response is not UTF-8: " <> preview)
    }
  }
}
