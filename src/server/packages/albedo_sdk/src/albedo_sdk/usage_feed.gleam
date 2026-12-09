//// provide-usage as a stateless one-shot CLI. The core (usage-core, Zig)
//// decides which requests to send and nothing else: each round is one fresh
//// `usage advance -` process fed the whole history on stdin, so a credential
//// never reaches argv, and every byte of I/O is albedo's - `http` requests
//// through `sdk/http`, `command` requests through `albedo_ports/subprocess`
//// with a PATH, HOME, locale, timezone and proxy environment, a timeout and
//// a stdout cap. Nothing the envelope or a response carries is ever logged:
//// both can hold credentials.
////
//// `Error` from `fetch` means the driver itself failed: the binary is
//// missing, its output is unparseable, or the feed did not finish in
//// `max_rounds` rounds. A provider failure (a 4xx, an unknown provider, a
//// flaky CLI) is data: it comes back as `Ok(Report(error: Some(..)))`.

import albedo_bytes
import albedo_env
import albedo_file
import albedo_http/buffered
import albedo_http/route
import albedo_ports/subprocess
import albedo_sdk/http
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/network_context
import albedo_sdk/priv
import gleam/bit_array
import gleam/bool
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

/// The usage process receives an access token and non-secret provider metadata,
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

/// One polled account: a provide-usage provider id, the account's non-secret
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
    /// The source's own reading of one of its targets, for a provider the
    /// usage core has no feed for (albedo-suite); `None` uses the core's.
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

/// A feed that needs more round trips than this is stuck, not slow: the
/// deepest feed today (hyper) is three rounds.
const max_rounds = 6

const advance_timeout_ms = 15_000

/// One round. The envelope line is the whole message: the CLI stops reading
/// at the first newline, which is what a port needs (it cannot half-close
/// stdin), and stdout is read to exit. The last output line is the step.
fn advance(envelope: String) -> Result(String, String) {
  case resolve() {
    Error(Nil) -> Error("usage is not built; run nix build or put it on PATH")
    Ok(usage) ->
      case
        subprocess.run(
          usage,
          ["advance", "-"],
          Some(envelope <> "\n"),
          [],
          advance_timeout_ms,
          None,
        )
      {
        subprocess.Exited(0, output) -> Ok(output)
        subprocess.Exited(status, _) ->
          Error("the usage CLI exited with status " <> int.to_string(status))
        subprocess.TimedOut -> Error("the usage CLI timed out")
      }
  }
}

/// ALBEDO_USAGE_CORE overrides resolution, so tests can point at a fake; the
/// shipped binary sits in apps/albedo/priv/bin beside albedo-render, and PATH is the last
/// resort. An override that names no file is looked up on PATH, never
/// replaced by the shipped binary.
fn resolve() -> Result(String, Nil) {
  case albedo_env.lookup("ALBEDO_USAGE_CORE") {
    Some(override) if override != "" ->
      case albedo_file.is_file(override) {
        True -> Ok(override)
        False -> subprocess.on_path(override)
      }
    _ -> {
      let shipped = case priv.directory() {
        Ok(priv) -> Ok(albedo_file.join(priv, "bin/usage"))
        _ -> Error(Nil)
      }
      case shipped {
        Ok(path) ->
          case albedo_file.is_file(path) {
            True -> Ok(path)
            False -> subprocess.on_path("usage")
          }
        Error(Nil) -> subprocess.on_path("usage")
      }
    }
  }
}

/// An `http` request as the feed answers it. A transport failure is data for
/// the feed, not a driver failure: the protocol says "no response" with
/// status 0, and the native reason travels in the body. The body's content
/// type moves out of the headers, defaulting to `application/json`. Response
/// bytes pass to the core unchanged.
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

/// A quota response as the core reads it: its status and body when the body
/// is UTF-8, else status 0, the core's transport failure, with a short lossy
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

/// Runs a provider's feed to completion. Each round is one `usage advance -`
/// process fed one envelope line on stdin (never argv: it carries the
/// credential); `http` requests go through albedo's HTTP client, `command`
/// requests (alibaba's `bl`) run with only PATH, HOME, locale, timezone and
/// proxy variables, a timeout, and a stdout cap.
pub fn fetch(
  provider: String,
  credential: json.Json,
  now_ms: Int,
) -> Result(Report, String) {
  loop(provider, credential, now_ms, [])
}

/// `rounds` is the whole history so far, one entry per answered round, so
/// every `usage advance -` process replays the feed from scratch and the core
/// stays stateless: the host keeps the state, the core keeps the rules.
fn loop(
  provider: String,
  credential: json.Json,
  now_ms: Int,
  rounds: List(json.Json),
) -> Result(Report, String) {
  use <- bool.lazy_guard(when: list.length(rounds) >= max_rounds, return: fn() {
    Error(
      "usage feed for "
      <> provider
      <> " did not finish in "
      <> int.to_string(max_rounds)
      <> " rounds",
    )
  })
  let envelope =
    json.object([
      #("provider", json.string(provider)),
      #("credential", credential),
      #("responses", json.array(rounds, fn(round) { round })),
      #("nowMs", json.int(now_ms)),
    ])
    |> json.to_string
  use output <- result.try(advance(envelope))
  use step <- result.try(step(output))
  case step {
    Reported(report) -> Ok(report)
    // The core answers an unknown provider (or its own parse failure)
    // with an error step, which is still the provider's answer, not a
    // driver failure.
    Failed(message) -> Ok(Report(None, None, None, [], Some(message)))
    Requests(requests) -> {
      let round = json.array(requests, answer)
      loop(provider, credential, now_ms, list.append(rounds, [round]))
    }
  }
}

fn answer(request: Request) -> json.Json {
  // A transport failure or a command that could not run is already folded
  // into the status by the Erlang half, so both request kinds answer the
  // same way: one `{"status", "body"}` object per request.
  let #(status, body) = case request {
    HttpRequest(method, url, headers, body) ->
      http_request(method, url, headers, body)
    CommandRequest(command, args, stdin, timeout_ms) ->
      case network_context.current() {
        route.Direct -> subprocess.execute(command, args, stdin, timeout_ms)
        route.Proxy(..) -> #(
          126,
          "quota commands cannot use a selected proxy route",
        )
      }
  }
  json.object([
    #("status", json.int(status)),
    #("body", json.string(body)),
  ])
}

/// One step is printed per replayed round; the last line is the answer.
fn step(output: String) -> Result(Step, String) {
  let last =
    output
    |> string.split("\n")
    |> list.map(string.trim)
    |> list.filter(fn(line) { line != "" })
    |> list.last
  case last {
    Error(Nil) -> Error("the usage CLI printed no step")
    Ok(last) ->
      json.parse(last, step_decoder())
      |> result.replace_error("the usage CLI printed an unparseable step")
  }
}

type Request {
  HttpRequest(
    method: String,
    url: String,
    headers: List(#(String, String)),
    body: Option(String),
  )
  CommandRequest(
    command: String,
    args: List(String),
    stdin: Option(String),
    timeout_ms: Option(Int),
  )
}

type Step {
  Requests(List(Request))
  Reported(Report)
  Failed(String)
}

fn step_decoder() -> decode.Decoder(Step) {
  decode.one_of(
    decode.field("report", report_decoder(), fn(report) {
      decode.success(Reported(report))
    }),
    or: [
      decode.field("requests", decode.list(request_decoder()), fn(requests) {
        decode.success(Requests(requests))
      }),
      decode.field("error", decode.string, fn(message) {
        decode.success(Failed(message))
      }),
    ],
  )
}

fn request_decoder() -> decode.Decoder(Request) {
  use kind <- decode.field("kind", decode.string)
  case kind {
    "command" -> command_decoder()
    _ -> http_decoder()
  }
}

fn command_decoder() -> decode.Decoder(Request) {
  use command <- decode.field("command", decode.string)
  use args <- decode.optional_field("args", [], decode.list(decode.string))
  use stdin <- decode.optional_field("stdin", None, optional_string())
  use timeout_ms <- decode.optional_field("timeoutMs", None, optional_int())
  decode.success(CommandRequest(command, args, stdin, timeout_ms))
}

fn http_decoder() -> decode.Decoder(Request) {
  use method <- decode.optional_field("method", "GET", decode.string)
  use url <- decode.field("url", decode.string)
  use headers <- decode.optional_field("headers", [], decode.list(pair()))
  use body <- decode.optional_field("body", None, optional_string())
  decode.success(HttpRequest(method, url, headers, body))
}

fn report_decoder() -> decode.Decoder(Report) {
  use account_id <- decode.optional_field("accountId", None, optional_string())
  use email <- decode.optional_field("email", None, optional_string())
  use plan <- decode.optional_field("planType", None, optional_string())
  use limits <- decode.optional_field(
    "limits",
    [],
    decode.list(limit_decoder()),
  )
  use error <- decode.optional_field("error", None, optional_string())
  decode.success(Report(account_id, email, plan, limits, error))
}

fn limit_decoder() -> decode.Decoder(Limit) {
  use id <- decode.field("id", decode.string)
  use label <- decode.field("label", decode.string)
  use used_percent <- decode.optional_field(
    "usedPercent",
    None,
    optional_float(),
  )
  use window_label <- decode.optional_field(
    "windowLabel",
    None,
    optional_string(),
  )
  use window_seconds <- decode.optional_field(
    "windowSeconds",
    None,
    optional_int(),
  )
  use resets_at <- decode.optional_field("resetsAt", None, optional_int())
  use scope <- decode.optional_field("scope", None, optional_string())
  use status <- decode.field("status", decode.string)
  decode.success(Limit(
    id,
    label,
    used_percent,
    window_label,
    window_seconds,
    resets_at,
    scope,
    status,
  ))
}

fn optional_string() -> decode.Decoder(Option(String)) {
  decode.optional(decode.string)
}

fn optional_int() -> decode.Decoder(Option(Int)) {
  decode.optional(decode.int)
}

/// The core clamps percentages but emits whole numbers without a decimal
/// point, which arrive as integers; a percentage is a float either way.
fn optional_float() -> decode.Decoder(Option(Float)) {
  decode.optional(
    decode.one_of(decode.float, or: [
      decode.map(decode.int, int.to_float),
    ]),
  )
}

fn pair() -> decode.Decoder(#(String, String)) {
  decode.then(decode.list(decode.string), fn(parts) {
    case parts {
      [name, value] -> decode.success(#(name, value))
      _ -> decode.failure(#("", ""), "a two-element header pair")
    }
  })
}
