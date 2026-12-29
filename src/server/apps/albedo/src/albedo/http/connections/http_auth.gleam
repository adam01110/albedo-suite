//// Provider settings, account resources, and sign-in operations.

import albedo/assembly/composition/capability_catalog
import albedo/assembly/composition/selection
import albedo/http/connections/http_catalog
import albedo/http/http_api
import albedo/observation/events
import albedo/platform/bus/bus
import albedo/platform/refusal
import albedo/platform/settings/composition
import albedo/platform/settings/core_settings
import albedo/platform/settings/settings
import albedo/records/history/profile_names
import albedo/runtime
import albedo/runtime/catalog as session_catalog
import albedo/session/registry.{type Config, type Message}
import albedo_env/log
import albedo_sdk/auth_accounts
import albedo_sdk/editor_mcp
import albedo_sdk/extension
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/oauth
import albedo_sdk/oauth_flows
import albedo_web/etag
import albedo_wire/auth as wire_auth
import albedo_wire/common
import albedo_wire/settings as wire_settings
import albedo_wire_params as params
import albedo_wire_router as router
import gleam/bit_array
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/process.{type Subject}
import gleam/http.{Delete, Get, Patch, Put}
import gleam/http/request
import gleam/http/response
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import mist

pub fn get_settings(
  config: Config,
  group: Option(settings.Group),
  registry: Subject(Message),
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    // Reading the settings is where a hand edit of extensions.json is
    // usually checked first; deliveries follow it from here on.
    case runtime.reconcile_defaults(host) {
      Ok(Nil) -> Nil
      Error(reason) ->
        log.warning("extension defaults were not published: " <> reason)
    }
    use observed <- result.try(
      settings.observe_group(
        config.home,
        group,
        core_settings.all(runtime.installed(host)),
        extension.mcp_servers(runtime.installed(host)),
        extension.runs_sessions(runtime.installed(host), _),
      )
      |> result.map_error(http_api.native_failure),
    )
    use body <- result.try(settings_body(host, group, observed.value))
    let response = sdk_http_api.reply(200, body)
    Ok(case observed.etag {
      None -> response
      Some(etag) -> response |> response.set_header("etag", etag)
    })
  })
}

fn settings_body(
  host: runtime.Runtime,
  group: Option(settings.Group),
  value: Dynamic,
) -> Result(json.Json, sdk_http_api.Failure) {
  case group {
    None ->
      read_setting(
        value,
        wire_settings.settings_decoder(),
        wire_settings.encode_settings,
      )
    Some(settings.Providers) ->
      read_setting(
        value,
        wire_settings.provider_settings_decoder(),
        wire_settings.encode_provider_settings,
      )
    Some(settings.MCP) ->
      read_setting(
        value,
        wire_settings.mcp_settings_decoder(),
        wire_settings.encode_mcp_settings,
      )
    Some(settings.DeclaredSettings) ->
      read_setting(
        value,
        wire_settings.declared_settings_decoder(),
        wire_settings.encode_declared_settings,
      )
    Some(settings.Capabilities) ->
      read_setting(
        value,
        wire_settings.capability_settings_decoder(),
        wire_settings.encode_capability_settings,
      )
    Some(settings.Models) ->
      read_setting(
        value,
        wire_settings.model_settings_decoder(),
        wire_settings.encode_model_settings,
      )
    Some(settings.UI) ->
      read_setting(
        value,
        wire_settings.ui_settings_decoder(),
        wire_settings.encode_ui_settings,
      )
    Some(settings.Extensions) -> {
      // Include the installed inventory only on the individual group read.
      use enabled <- result.try(
        runtime.global(host) |> result.map_error(refusal.unavailable),
      )
      read_setting(value, wire_settings.extension_settings_decoder(), fn(saved) {
        wire_settings.encode_extension_settings_read(
          wire_settings.ExtensionSettingsRead(
            defaults: saved.defaults,
            inventory: http_catalog.global_extensions(host, enabled),
          ),
        )
      })
    }
  }
}

fn read_setting(
  value: Dynamic,
  decoder: decode.Decoder(a),
  encode: fn(a) -> json.Json,
) -> Result(json.Json, sdk_http_api.Failure) {
  decode.run(value, decoder)
  |> result.map(encode)
  |> result.replace_error(
    refusal.failure(refusal.SettingsUnavailable(
      "saved settings could not be represented",
    )),
  )
}

type PatchEffect {
  Profiles(wire_settings.ProviderSettingsPatch)
  ChatName
  NoEffect
}

fn patch_decoder(
  group: settings.Group,
) -> decode.Decoder(#(Dynamic, PatchEffect)) {
  use raw <- decode.then(decode.dynamic)
  let effect = case group {
    settings.Providers ->
      decode.map(wire_settings.provider_settings_patch_decoder(), Profiles)
    settings.MCP ->
      decode.map(wire_settings.mcp_settings_patch_decoder(), fn(_) { NoEffect })
    settings.Extensions ->
      decode.map(wire_settings.extension_settings_patch_decoder(), fn(_) {
        NoEffect
      })
    settings.DeclaredSettings ->
      decode.map(wire_settings.declared_settings_patch_decoder(), fn(_) {
        NoEffect
      })
    settings.Capabilities ->
      decode.map(wire_settings.capability_settings_patch_decoder(), fn(_) {
        NoEffect
      })
    settings.Models ->
      decode.map(wire_settings.model_settings_patch_decoder(), fn(_) {
        NoEffect
      })
    settings.UI ->
      decode.map(wire_settings.ui_settings_patch_decoder(), fn(ui) {
        case ui.assistant_name {
          Some(_) -> ChatName
          None -> NoEffect
        }
      })
  }
  decode.map(effect, fn(effect) { #(raw, effect) })
}

fn settings_validator(
  req: request.Request(BitArray),
  group: settings.Group,
) -> Result(String, sdk_http_api.Failure) {
  sdk_http_api.decode_headers(req, fn(fields) {
    case group {
      settings.Providers ->
        params.decode_patch_provider_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.MCP ->
        params.decode_patch_mcp_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.Extensions ->
        params.decode_patch_extension_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.DeclaredSettings ->
        params.decode_patch_declared_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.Capabilities ->
        params.decode_patch_capability_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.Models ->
        params.decode_patch_model_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
      settings.UI ->
        params.decode_patch_ui_settings_headers(fields)
        |> result.map(fn(headers) { headers.if_match })
    }
  })
}

pub fn patch_settings_group(
  config: Config,
  registry: Subject(Message),
  group: settings.Group,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use #(patch, effect) <- result.try(sdk_http_api.schema_body(
      req,
      patch_decoder(group),
    ))
    use observed <- result.try(settings_validator(req, group))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    let composes = settings.composes(group)
    let revision = fn() {
      case composes {
        True ->
          composition.composition_revision(
            config.home,
            extension.mcp_servers(runtime.installed(host)),
          )
          |> result.map(Some)
          |> result.map_error(refusal.unavailable)
        False -> Ok(None)
      }
    }
    use before <- result.try(revision())
    use changed <- result.try(
      apply_settings_patch(config, host, group, observed, patch)
      |> result.map_error(http_api.native_failure),
    )
    let warnings = case effect {
      Profiles(value) -> follow_renames(registry, host, value)
      NoEffect | ChatName -> []
    }
    use after <- result.try(revision())
    // GET /sessions?needs_reload=true observes which loaded sessions are behind.
    let application =
      wire_settings.SettingsApplication(
        composition_changed: before != after,
        validation: changed.validation,
        warnings:,
      )
    case effect {
      ChatName -> registry.chat_name_changed(registry)
      NoEffect | Profiles(_) -> Nil
    }
    bus.invalidate(
      [router.path(router.GetSettings), router.path(router.ListSessions)],
      [],
      True,
    )
    Ok(sdk_http_api.reply(200, settings_change(changed.resource, application)))
  })
}

fn settings_change(
  resource: settings.Resource,
  application: wire_settings.SettingsApplication,
) -> json.Json {
  case resource {
    settings.ProviderResource(value) ->
      wire_settings.encode_provider_settings_change(
        wire_settings.ProviderSettingsChange(resource: value, application:),
      )
    settings.MCPResource(value) ->
      wire_settings.encode_mcp_settings_change(wire_settings.MCPSettingsChange(
        resource: value,
        application:,
      ))
    settings.ExtensionResource(value) ->
      wire_settings.encode_extension_settings_change(
        wire_settings.ExtensionSettingsChange(resource: value, application:),
      )
    settings.DeclaredResource(value) ->
      wire_settings.encode_declared_settings_change(
        wire_settings.DeclaredSettingsChange(resource: value, application:),
      )
    settings.CapabilityResource(value) ->
      wire_settings.encode_capability_settings_change(
        wire_settings.CapabilitySettingsChange(resource: value, application:),
      )
    settings.ModelResource(value) ->
      wire_settings.encode_model_settings_change(
        wire_settings.ModelSettingsChange(resource: value, application:),
      )
    settings.UIResource(value) ->
      wire_settings.encode_ui_settings_change(wire_settings.UISettingsChange(
        resource: value,
        application:,
      ))
  }
}

fn provider_extensions(host: runtime.Runtime) -> List(String) {
  runtime.installed(host)
  |> list.filter(fn(item) {
    list.any(item.plugins, fn(plugin) {
      case plugin {
        extension.ModelProviderPlugin(_) -> True
        _ -> False
      }
    })
  })
  |> list.map(fn(item) { item.name })
}

fn apply_settings_patch(
  config: Config,
  host: runtime.Runtime,
  group: settings.Group,
  observed: String,
  patch: Dynamic,
) -> Result(settings.Publication, #(Int, String, String)) {
  let patch_group = fn(commit_defaults) {
    settings.patch_group(
      config.home,
      group,
      observed,
      patch,
      provider_extensions(host),
      runtime.logins(host),
      fn(patch) { resolve_global_capabilities(config.home, host, patch) },
      fn(current, changes) {
        selection.change_defaults(
          runtime.installed(host),
          runtime.base_defaults(host),
          current,
          changes,
        )
        |> result.map_error(selection_patch_error)
      },
      commit_defaults,
      core_settings.all(runtime.installed(host)),
      extension.mcp_servers(runtime.installed(host)),
      runtime.key_environment(host),
      extension.runs_sessions(runtime.installed(host), _),
    )
  }
  case group {
    // Even an unchanged patch republishes the saved selection.
    settings.Extensions ->
      patch_group(fn(choices, save) {
        let installed = runtime.installed(host)
        let built_in = runtime.base_defaults(host)
        selection.save_then_publish(
          runtime.ledger(host),
          config.home,
          fn() { selection.defaults_with(installed, built_in, choices) },
          save,
        )
        |> result.map_error(fn(stopped) {
          case stopped {
            selection.Unpublished(_) -> #(
              503,
              "settings_unavailable",
              "extension selection saved. Delivery settings are pending.",
            )
            selection.Unsaved(refusal) -> refusal
          }
        })
      })
    _ -> patch_group(fn(_, publish) { publish() })
  }
}

fn selection_patch_error(
  error: selection.SelectionError,
) -> #(Int, String, String) {
  case error {
    selection.ConflictingStrategies -> #(
      400,
      "selection_conflict",
      "choose one compaction strategy in each patch",
    )
    selection.InvalidSelection(detail) -> #(400, "selection_invalid", detail)
  }
}

/// Sessions on a renamed profile take its new name, once the settings that
/// rename it are published. Rows of a deleted profile are retired, so a
/// profile that later takes its name does not take them over.
fn follow_renames(
  registry: Subject(Message),
  host: runtime.Runtime,
  patch: wire_settings.ProviderSettingsPatch,
) -> List(common.SafeReason) {
  let renames = option.map(patch.renames, dict.to_list) |> option.unwrap([])
  // A profile a rename moved away is not deleted by a null under its old name.
  let deleted =
    option.map(patch.profiles, dict.to_list)
    |> option.unwrap([])
    |> list.filter_map(fn(change) {
      case change.1, list.key_find(renames, change.0) {
        None, Error(Nil) -> Ok(#(change.0, profile_names.retired))
        _, _ -> Error(Nil)
      }
    })
  let changes = list.append(renames, deleted)
  let ledger = runtime.ledger(host)
  let failed =
    list.filter_map(changes, fn(change) {
      let saved = case change.1 == profile_names.retired {
        True -> profile_names.retire_provider(ledger, change.0)
        False -> profile_names.rename_provider(ledger, change.0, change.1)
      }
      case saved {
        Ok(Nil) -> Error(Nil)
        Error(_) -> Ok(change.0)
      }
    })
  case changes {
    [] -> Nil
    _ -> registry.rename_profiles(registry, changes)
  }
  list.map(failed, fn(name) {
    events.reason(
      "sessions_not_renamed",
      "sessions on " <> name <> " still name it; choose their profile again",
    )
  })
}

pub fn keys(
  config: Config,
  req: request.Request(BitArray),
  id: String,
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use submitted <- result.try(sdk_http_api.schema_body(
      req,
      wire_auth.key_account_request_decoder(),
    ))
    use value <- result.try(
      auth_accounts.put_key(
        config.home,
        submitted.provider,
        id,
        submitted.endpoint,
        submitted.api_key,
        option.unwrap(submitted.label, ""),
      )
      |> result.map_error(http_api.native_failure),
    )
    Ok(sdk_http_api.raw(
      case value.0 {
        True -> 201
        False -> 200
      },
      value.1,
    ))
  }
  http_api.answer(outcome)
}

pub fn auth(
  config: Config,
  registry: Subject(Message),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use value <- result.try(
      auth_accounts.auth_snapshot(
        config.home,
        runtime.logins(host),
        runtime.key_environment(host),
      )
      |> result.map_error(http_api.native_failure),
    )
    Ok(sdk_http_api.raw(200, value))
  }
  http_api.answer(outcome)
}

/// the catalog is read when the flow asks for a profile, outside the settings lock.
fn first_profile(
  host: runtime.Runtime,
  provider: String,
) -> oauth_flows.FirstProfile {
  let installed = runtime.installed(host)
  let keys = runtime.key_environment(host)
  fn() {
    case extension.provider_model_choices(installed, provider, None, keys, []) {
      [model, ..] -> Some(#(model, "chat_completions"))
      [] -> None
    }
  }
}

pub fn login(
  config: Config,
  registry: Subject(Message),
  id: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use logins <- result.try(
      registry.logins(registry) |> result.map_error(refusal.unavailable),
    )
    case req.method {
      Put -> {
        use #(provider, flow) <- result.try(login_request(req))
        use <- bool.guard(
          when: string.starts_with(provider, editor_mcp.sign_in_prefix),
          return: Error(
            refusal.failure(refusal.SignInUnavailable(
              "an editor's MCP server signs in from its session: PUT /sessions/{session_id}/acp-mcp-sign-ins/{login_id}",
            )),
          ),
        )
        start(config, registry, id, provider, flow, logins)
      }
      Get -> {
        use value <- result.try(
          oauth_flows.get_identified(config.oauth, config.home, id, logins)
          |> result.map_error(http_api.native_failure),
        )
        Ok(
          sdk_http_api.raw(200, value)
          |> response.set_header("etag", etag.strong(value)),
        )
      }
      Patch -> {
        use wire_auth.LoginPatch(response: supplied) <- result.try(
          sdk_http_api.schema_body(req, wire_auth.login_patch_decoder()),
        )
        use <- bool.guard(
          bit_array.byte_size(bit_array.from_string(supplied)) > 16_384,
          Error(sdk_http_api.invalid(
            "response must contain at most 16384 bytes",
          )),
        )
        use headers <- result.try(sdk_http_api.decode_headers(
          req,
          params.decode_answer_login_headers,
        ))
        use value <- result.try(
          oauth_flows.input_identified(
            config.oauth,
            config.home,
            id,
            headers.if_match,
            supplied,
            logins,
          )
          |> result.map_error(http_api.native_failure),
        )
        Ok(
          sdk_http_api.raw(200, value)
          |> response.set_header("etag", etag.strong(value)),
        )
      }
      _ -> {
        use _ <- result.try(
          oauth_flows.cancel_identified(config.oauth, config.home, id, logins)
          |> result.map_error(http_api.native_failure),
        )
        Ok(sdk_http_api.no_content())
      }
    }
  }
  http_api.answer(outcome)
}

/// The provider and flow a login request names. Only browser and manual
/// flows, with no form values, are served.
fn login_request(
  req: request.Request(BitArray),
) -> Result(#(String, String), sdk_http_api.Failure) {
  use submitted <- result.try(sdk_http_api.schema_body(
    req,
    wire_auth.login_request_decoder(),
  ))
  let flow = option.unwrap(submitted.flow, wire_auth.LoginRequestFlowBrowser)
  case
    list.contains(
      [wire_auth.LoginRequestFlowBrowser, wire_auth.LoginRequestFlowManual],
      flow,
    )
    && dict.size(submitted.values) == 0
  {
    True ->
      Ok(#(submitted.provider, wire_auth.login_request_flow_to_string(flow)))
    False ->
      Error(sdk_http_api.invalid(
        "provider supports browser and manual flows with no form values",
      ))
  }
}

/// Start login `id` for `provider` with a browser or manual `flow`, or
/// answer the one already started for the same intent: the login's JSON,
/// 201 with its `/auth/logins/{id}` location when it is new.
fn start(
  config: Config,
  registry: Subject(Message),
  id: String,
  provider: String,
  flow: String,
  logins: List(oauth.Login),
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use #(login, keep, shown) <- result.try(resolve_login_provider(
    config,
    registry,
    logins,
    provider,
  ))
  started(config, registry, id, provider, flow, #(login, keep, shown))
}

/// `start` for a sign-in of `provider` its caller resolves, such as an editor
/// server's, with how its credential is kept. `resolve` may use the network,
/// so it runs only once the sign-in's identity, intent and capacity allow a
/// new one; a sign-in that already started is answered without it.
pub fn start_resolved(
  config: Config,
  registry: Subject(Message),
  id: String,
  provider: String,
  flow: String,
  resolve: fn() -> Result(#(oauth.Resolved, oauth.Keep), sdk_http_api.Failure),
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use requested <- result.try(intent(provider, flow))
  use existing <- result.try(
    oauth_flows.has_started(config.home, id, requested)
    |> result.map_error(http_api.native_failure),
  )
  case existing {
    True ->
      started(config, registry, id, provider, flow, #(None, None, provider))
    False -> {
      use #(oauth.Resolved(login:, shown:), keep) <- result.try(resolve())
      started(config, registry, id, login.provider, flow, #(
        Some(login),
        Some(keep),
        shown,
      ))
    }
  }
}

fn started(
  config: Config,
  registry: Subject(Message),
  id: String,
  provider: String,
  flow: String,
  resolved: #(Option(oauth.Login), Option(oauth.Keep), String),
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  let #(login, keep, shown) = resolved
  use intent <- result.try(intent(provider, flow))
  use _ <- result.try(case login {
    Some(login) ->
      case list.contains(oauth.flows(login), flow) {
        True -> Ok(Nil)
        False ->
          Error(sdk_http_api.invalid(
            "this provider does not offer the " <> flow <> " flow",
          ))
      }
    None -> Ok(Nil)
  })
  use host <- result.try(
    registry.host(registry) |> result.map_error(refusal.failure),
  )
  use created <- result.try(
    oauth_flows.start_identified(
      config.oauth,
      config.home,
      id,
      provider,
      shown,
      login,
      keep,
      intent,
      case flow {
        "manual" -> oauth_flows.Manual
        _ -> oauth_flows.Browser
      },
      first_profile(host, provider),
    )
    |> result.map_error(http_api.native_failure),
  )
  let response =
    sdk_http_api.raw(
      case created.0 {
        True -> 201
        False -> 200
      },
      created.1,
    )
    |> response.set_header("etag", etag.strong(created.1))
  Ok(case created.0 {
    True ->
      response
      |> response.set_header("location", router.path(router.GetLogin(id)))
    False -> response
  })
}

/// The intent a sign-in of `provider` by `flow` is identified with.
fn intent(
  provider: String,
  flow: String,
) -> Result(String, sdk_http_api.Failure) {
  use flow <- result.map(
    wire_auth.login_request_flow_from_string(flow)
    |> result.replace_error(sdk_http_api.invalid("unsupported sign-in flow")),
  )
  wire_auth.encode_login_request(wire_auth.LoginRequest(
    provider:,
    flow: Some(flow),
    values: dict.new(),
  ))
  |> json.to_string
}

/// The sign-in `provider` names, how it keeps its credential, and the
/// provider its record shows.
fn resolve_login_provider(
  config: Config,
  registry: Subject(Message),
  logins: List(oauth.Login),
  provider: String,
) -> Result(
  #(Option(oauth.Login), Option(oauth.Keep), String),
  sdk_http_api.Failure,
) {
  case list.find(logins, fn(login) { login.provider == provider }) {
    Ok(login) -> Ok(#(Some(login), None, provider))
    Error(Nil) -> resolved_login(config, registry, provider)
  }
}

/// A sign-in an extension names at request time, such as an MCP server's,
/// how it keeps the credential, and the provider its record shows. One it
/// names but cannot start yet is refused with its reason.
fn resolved_login(
  config: Config,
  registry: Subject(Message),
  provider: String,
) -> Result(
  #(Option(oauth.Login), Option(oauth.Keep), String),
  sdk_http_api.Failure,
) {
  use host <- result.try(
    registry.host(registry) |> result.map_error(refusal.failure),
  )
  case extension.resolve_login(runtime.installed(host), config.home, provider) {
    None -> Ok(#(None, None, provider))
    Some(Ok(#(resolved, keep))) ->
      Ok(#(Some(resolved.login), Some(keep), resolved.shown))
    Some(Error(reason)) ->
      Error(refusal.failure(refusal.SignInUnavailable(reason)))
  }
}

pub fn account(
  config: Config,
  registry: Subject(Message),
  id: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = case req.method {
    Patch -> {
      use wire_auth.AccountPatch(label:, enabled:) <- result.try(
        sdk_http_api.schema_body(req, wire_auth.account_patch_decoder()),
      )
      use host <- result.try(
        registry.host(registry) |> result.map_error(refusal.failure),
      )
      use value <- result.try(
        auth_accounts.patch_account(
          config.home,
          runtime.logins(host),
          id,
          label,
          enabled,
          runtime.key_environment(host),
        )
        |> result.map_error(http_api.native_failure),
      )
      Ok(sdk_http_api.raw(200, value))
    }
    Delete -> {
      use host <- result.try(
        registry.host(registry) |> result.map_error(refusal.failure),
      )
      use _ <- result.try(
        auth_accounts.remove_account(
          config.home,
          runtime.logins(host),
          id,
          runtime.key_environment(host),
        )
        |> result.map_error(http_api.native_failure),
      )
      Ok(sdk_http_api.no_content())
    }
    _ -> Error(sdk_http_api.invalid("method not allowed"))
  }
  http_api.answer(outcome)
}

/// `DELETE /auth/accounts/{account_id}/limit`: drops the account's recorded
/// limits and answers the account as it now is.
pub fn account_limit(
  config: Config,
  registry: Subject(Message),
  id: String,
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use value <- result.try(
      auth_accounts.clear_limit(
        config.home,
        runtime.logins(host),
        id,
        runtime.key_environment(host),
      )
      |> result.map_error(http_api.native_failure),
    )
    Ok(sdk_http_api.raw(200, value))
  })
}

fn resolve_global_capabilities(
  home: String,
  host: runtime.Runtime,
  submitted: Dynamic,
) -> Result(Dict(String, Dict(String, Option(Bool))), String) {
  use
    wire_settings.CapabilitySettingsPatch(
      catalog_session_id: id,
      catalog_revision: revision,
      choices:,
    )
  <- result.try(
    decode.run(submitted, wire_settings.capability_settings_patch_decoder())
    |> result.replace_error("invalid capability choices"),
  )
  use catalog <- result.try(
    session_catalog.inspect(home, runtime.inventory(host), id)
    |> result.map_error(session_catalog.failure_text),
  )
  use _ <- result.try(case catalog.revision == revision {
    True -> Ok(Nil)
    False ->
      Error(
        "The capability catalog changed. Refresh it before changing a capability.",
      )
  })
  use resolved <- result.try(
    list.try_map(dict.to_list(choices), fn(choice) {
      use candidate <- result.try(
        list.find(catalog.candidates, fn(candidate) { candidate.id == choice.0 })
        |> result.replace_error("candidate was not found"),
      )
      use key <- result.try(option.to_result(
        candidate.preference_key,
        "candidate has no preference key",
      ))
      use kind <- result.try(case candidate.kind {
        capability_catalog.Skill -> Ok("skills")
        capability_catalog.Instruction -> Ok("instructions")
        capability_catalog.Mcp -> Ok("mcp")
        _ ->
          Error("Change extension defaults in the extensions settings group.")
      })
      use _ <- result.try(case choice.1 {
        Some(True) ->
          case candidate.valid && candidate.shadowed_by == None {
            True -> Ok(Nil)
            False -> Error("candidate is invalid or shadowed")
          }
        _ -> Ok(Nil)
      })
      Ok(#(kind, key, choice.1))
    }),
  )
  Ok(
    dict.from_list(
      list.map(["skills", "instructions", "mcp"], fn(kind) {
        #(
          kind,
          dict.from_list(
            list.filter_map(resolved, fn(change) {
              case change.0 == kind {
                True -> Ok(#(change.1, change.2))
                False -> Error(Nil)
              }
            }),
          ),
        )
      }),
    ),
  )
}
