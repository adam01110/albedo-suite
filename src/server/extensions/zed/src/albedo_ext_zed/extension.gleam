import albedo_ext_zed/catalog
import albedo_ext_zed/quota
import albedo_ext_zed/stream
import albedo_ext_zed/wire
import albedo_model as types
import albedo_sdk/extension
import albedo_sdk/oauth
import albedo_sdk/rotation
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/option.{type Option, None, Some}
import gleam/result

pub fn extension() -> extension.Extension {
  extension.Extension(
    "zed",
    "Zed hosted models over its native streaming API",
    ["models"],
    [
      extension.ModelsPlugin(catalog.catalog()),
      extension.LoginPlugin(login()),
      extension.ModelProviderPlugin(extension.ModelProvider(
        "zed",
        resolve,
        None,
      )),
      extension.QuotaPlugin(quota.source()),
    ],
    extension.no_initialise,
    tables: [],
    uses: [],
  )
}

fn resolve(
  context: extension.ModelContext,
) -> Option(Result(extension.Upstream, String)) {
  use <- rotation.require_provider(context, "zed", "Zed", types.ChatCompletions)
  use #(endpoint, _) <- result.try(access(context.home, context.profile))
  Ok(extension.Upstream(
    endpoint:,
    protocol: types.ChatCompletions,
    stream: fn(request, on_event) {
      exchange(
        context.home,
        context.profile,
        fn(endpoint, token, on_event) {
          use provider <- result.try(
            route(context.home, endpoint, token, request.model)
            |> result.map_error(types.InvalidRequest),
          )
          use exchange <- result.try(wire.encode(
            provider,
            endpoint,
            token,
            context.session,
            request,
          ))
          stream.exchange(provider, exchange, request, on_event)
        },
        on_event,
      )
    },
    explain: fn(error) {
      case error {
        types.Refused(types.CredentialRejected, ..) ->
          Some("Zed rejected the token; sign in again with /login zed")
        types.Refused(_, Some(451), _) ->
          Some("Zed does not allow requests from this network region")
        _ -> None
      }
    },
    account: fn() { None },
    cache_marks: fn(_) { [] },
    images: types.anthropic_images,
    output: extension.NoCeiling,
    resolved_effort: None,
    model_info: None,
    count: None,
    files: None,
  ))
}

@external(erlang, "albedo_zed", "access")
fn access(home: String, profile: String) -> Result(#(String, String), String)

@external(erlang, "albedo_zed", "route")
fn route(
  home: String,
  endpoint: String,
  token: String,
  model: String,
) -> Result(String, String)

fn login() -> oauth.Login {
  oauth.Login(
    provider: "zed",
    label: "add Zed account",
    detail: "browser sign-in · automatically renewed inference tokens",
    kind: oauth.Model,
    store: "zed",
    callback: oauth.Device(native_start),
    authorize: fn(_) { Error("Zed uses native browser sign-in") },
    exchange: fn(_, _, _) { Error("Zed uses native browser sign-in") },
    account: native_account,
    terms: None,
    issuer: None,
  )
}

@external(erlang, "albedo_zed_auth", "start")
fn native_start() -> Result(
  #(
    String,
    String,
    fn(fn(String) -> Nil) -> Result(Dict(String, Dynamic), String),
  ),
  String,
)

@external(erlang, "albedo_zed_auth", "account")
fn native_account(credential: Dynamic) -> oauth.Account

@external(erlang, "albedo_zed", "exchange")
fn exchange(
  home: String,
  profile: String,
  run: fn(String, String, fn(types.Event) -> types.Control) ->
    Result(types.Turn, types.Error),
  on_event: fn(types.Event) -> types.Control,
) -> Result(types.Turn, types.Error)
