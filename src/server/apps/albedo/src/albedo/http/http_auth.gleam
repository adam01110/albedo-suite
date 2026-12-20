//// Provider settings, account resources, and sign-in operations.

import albedo/composition/capability_catalog
import albedo/composition/selection
import albedo/history/conversation
import albedo/http/http_api
import albedo/http/http_catalog
import albedo/observation/bus
import albedo/refusal
import albedo/runtime
import albedo/runtime/catalog as session_catalog
import albedo/session/registry.{type Config, type Message}
import albedo/settings/composition
import albedo/settings/core_settings
import albedo/settings/settings
import albedo_bytes/scalars
import albedo_env/log
import albedo_json
import albedo_sdk/auth_accounts
import albedo_sdk/editor_mcp
import albedo_sdk/extension
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/oauth
import albedo_sdk/oauth_flows
import albedo_web/etag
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

pub fn settings(
  config: Config,
  group: String,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use _ <- result.try(http_api.json_parameters(req, []))
    use _ <- result.try(case group {
      "" if req.method == Get -> Ok(Nil)
      _ ->
        settings.parse_group(group)
        |> result.replace(Nil)
        |> result.map_error(sdk_http_api.invalid)
    })
    case req.method {
      Get -> {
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
          )
          |> result.map_error(http_api.native_failure),
        )
        use body <- result.try(case group {
          "extensions" -> extension_settings(host, observed.value)
          _ -> Ok(observed.value)
        })
        let response = sdk_http_api.raw(200, body)
        Ok(case observed.etag {
          None -> response
          Some(etag) -> response |> response.set_header("etag", etag)
        })
      }
      _ -> patch_settings_group(config, registry, group, req)
    }
  }
  http_api.answer(outcome)
}

/// The saved defaults beside the installed extensions they resolve to, so a
/// client reads the rows and the validator for saving them in one answer.
fn extension_settings(
  host: runtime.Runtime,
  value: String,
) -> Result(String, sdk_http_api.Failure) {
  use enabled <- result.try(
    runtime.global(host) |> result.map_error(refusal.unavailable),
  )
  use defaults <- result.try(
    json.parse(value, decode.at(["defaults"], decode.dynamic))
    |> result.replace_error(refusal.unavailable("extension settings")),
  )
  Ok(
    json.object([
      #("defaults", albedo_json.to_json(defaults)),
      #("inventory", http_catalog.global_extensions(host, enabled)),
    ])
    |> json.to_string,
  )
}

fn patch_settings_group(
  config: Config,
  registry: Subject(Message),
  group: String,
  req: request.Request(BitArray),
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  let allowed = settings_patch_fields(group)
  use patch <- result.try(sdk_http_api.body(req, allowed, decode.dynamic))
  use host <- result.try(
    registry.host(registry) |> result.map_error(refusal.failure),
  )
  let logins = runtime.logins(host)
  let providers = provider_extensions(host)
  let composes =
    settings.parse_group(group)
    |> result.map(settings.composes)
    |> result.unwrap(False)
  use before <- result.try(case composes {
    True ->
      composition.composition_revision(
        config.home,
        extension.mcp_servers(runtime.installed(host)),
      )
      |> result.map(Some)
      |> result.map_error(refusal.unavailable)
    False -> Ok(None)
  })
  use changed <- result.try(
    apply_settings_patch(config, host, group, req, patch, providers, logins)
    |> result.map_error(http_api.native_failure),
  )
  use fields <- result.try(sdk_http_api.fields(changed))
  let warnings = case group {
    "providers" -> follow_renames(registry, host, patch)
    _ -> []
  }
  use after <- result.try(case composes {
    True ->
      composition.composition_revision(
        config.home,
        extension.mcp_servers(runtime.installed(host)),
      )
      |> result.map(Some)
      |> result.map_error(refusal.unavailable)
    False -> Ok(None)
  })
  let application =
    json.object([
      // Which sessions are behind is asked separately, through
      // GET /sessions?needs_reload=true: it observes every loaded one.
      #("composition_changed", json.bool(composes && before != after)),
      #(
        "validation",
        list.key_find(fields, "validation")
          |> result.unwrap(json.string("not_applicable")),
      ),
      #("warnings", json.array(warnings, fn(value) { value })),
    ])
  let fields = list.filter(fields, fn(field) { field.0 != "validation" })
  case
    group,
    decode.run(
      patch,
      decode.field("assistant_name", decode.string, decode.success),
    )
  {
    "ui", Ok(_) -> registry.chat_name_changed(registry)
    _, _ -> Nil
  }
  bus.invalidate(["/settings", "/sessions"], [], True)
  Ok(sdk_http_api.reply(
    200,
    json.object([#("application", application), ..fields]),
  ))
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

fn settings_patch_fields(group: String) -> List(String) {
  case group {
    "providers" -> ["default_profile", "profiles", "renames"]
    "mcp" -> ["definitions", "validate_connection"]
    "extensions" -> ["defaults"]
    "extension_settings" -> ["values"]
    "capabilities" -> ["catalog_session_id", "catalog_revision", "choices"]
    "models" -> ["raised_caps", "compact_at"]
    _ -> [
      "assistant_name",
      "thinking",
      "tools",
      "dismissed_notices",
      "web_allow",
      "proxy_allow",
      "live_output",
    ]
  }
}

fn apply_settings_patch(
  config: Config,
  host: runtime.Runtime,
  group: String,
  req: request.Request(BitArray),
  patch: Dynamic,
  providers: List(String),
  logins: List(oauth.Login),
) -> Result(String, #(Int, String, String)) {
  let patch_group = fn(commit_defaults) {
    settings.patch_group(
      config.home,
      group,
      request.get_header(req, "if-match") |> result.unwrap(""),
      albedo_json.encode(patch),
      providers,
      logins,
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
    )
  }
  case group {
    // Even an unchanged patch republishes the saved selection.
    "extensions" ->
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
  patch: Dynamic,
) -> List(json.Json) {
  let renames =
    decode.run(
      patch,
      decode.optional_field(
        "renames",
        dict.new(),
        decode.dict(decode.string, decode.string),
        decode.success,
      ),
    )
    |> result.unwrap(dict.new())
    |> dict.to_list
  // A profile a rename moved away is not deleted by a null under its old name.
  let deleted =
    decode.run(
      patch,
      decode.optional_field(
        "profiles",
        dict.new(),
        decode.dict(decode.string, decode.optional(decode.dynamic)),
        decode.success,
      ),
    )
    |> result.unwrap(dict.new())
    |> dict.to_list
    |> list.filter_map(fn(change) {
      case change.1, list.key_find(renames, change.0) {
        None, Error(Nil) -> Ok(#(change.0, conversation.retired))
        _, _ -> Error(Nil)
      }
    })
  let changes = list.append(renames, deleted)
  let ledger = runtime.ledger(host)
  let failed =
    list.filter_map(changes, fn(change) {
      let saved = case change.1 == conversation.retired {
        True -> conversation.retire_provider(ledger, change.0)
        False -> conversation.rename_provider(ledger, change.0, change.1)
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
    json.object([
      #("code", json.string("sessions_not_renamed")),
      #(
        "detail",
        json.string(
          "sessions on " <> name <> " still name it; choose their profile again",
        ),
      ),
    ])
  })
}

pub fn keys(
  config: Config,
  req: request.Request(BitArray),
  id: String,
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use _ <- result.try(http_api.json_parameters(req, []))
    use submitted <- result.try(
      sdk_http_api.body(req, ["provider", "endpoint", "api_key", "label"], {
        use provider <- decode.field("provider", decode.string)
        use endpoint <- decode.field("endpoint", decode.string)
        use api_key <- decode.field("api_key", decode.string)
        use label <- decode.optional_field("label", "", decode.string)
        decode.success(#(provider, endpoint, api_key, label))
      }),
    )
    let #(provider, endpoint, api_key, label) = submitted
    use value <- result.try(
      auth_accounts.put_key(config.home, provider, id, endpoint, api_key, label)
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
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use _ <- result.try(http_api.json_parameters(req, []))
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

/// The model and protocol of the profile a first model sign-in to
/// `provider` creates: the first model its catalog lists, as clients pick
/// when they create one, and the protocol its adapter takes. The sign-in asks
/// only when no profile uses the extension, outside the settings lock.
fn first_profile(
  host: runtime.Runtime,
  provider: String,
) -> oauth_flows.FirstProfile {
  let installed = runtime.installed(host)
  let keys = runtime.key_environment(host)
  fn() {
    case extension.provider_model_names(installed, provider, None, keys) {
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
    use _ <- result.try(http_api.json_parameters(req, []))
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
        use supplied <- result.try(sdk_http_api.body(
          req,
          ["response"],
          decode.field("response", decode.string, decode.success),
        ))
        use _ <- result.try(
          case
            scalars.length(supplied) > 0
            && bit_array.byte_size(bit_array.from_string(supplied)) <= 16_384
          {
            True -> Ok(Nil)
            False ->
              Error(sdk_http_api.invalid(
                "response must contain at most 16384 bytes",
              ))
          },
        )
        use value <- result.try(
          oauth_flows.input_identified(
            config.oauth,
            config.home,
            id,
            request.get_header(req, "if-match") |> result.unwrap(""),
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
        use _ <- result.try(sdk_http_api.empty_body(req))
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
  use submitted <- result.try(
    sdk_http_api.body(req, ["provider", "flow", "values"], {
      use provider <- decode.field("provider", decode.string)
      use flow <- decode.optional_field("flow", "browser", decode.string)
      use values <- decode.field(
        "values",
        decode.dict(decode.string, decode.dynamic),
      )
      decode.success(#(provider, flow, values))
    }),
  )
  let #(provider, flow, values) = submitted
  case list.contains(["browser", "manual"], flow) && dict.size(values) == 0 {
    True -> Ok(#(provider, flow))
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
  use existing <- result.try(
    oauth_flows.has_started(config.home, id, intent(provider, flow))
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
  let intent = intent(provider, flow)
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
    True -> response |> response.set_header("location", "/auth/logins/" <> id)
    False -> response
  })
}

/// The intent a sign-in of `provider` by `flow` is identified with.
fn intent(provider: String, flow: String) -> String {
  json.object([
    #("provider", json.string(provider)),
    #("flow", json.string(flow)),
    #("values", json.object([])),
  ])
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
      use #(label, enabled) <- result.try(
        sdk_http_api.body(req, ["label", "enabled"], {
          use label <- decode.optional_field(
            "label",
            None,
            decode.map(decode.string, Some),
          )
          use enabled <- decode.optional_field(
            "enabled",
            None,
            decode.map(decode.bool, Some),
          )
          decode.success(#(label, enabled))
        }),
      )
      use _ <- result.try(http_api.json_parameters(req, []))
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
      use _ <- result.try(http_api.json_parameters(req, []))
      use _ <- result.try(sdk_http_api.empty_body(req))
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
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use _ <- result.try(http_api.json_parameters(req, []))
    use _ <- result.try(sdk_http_api.empty_body(req))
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
  let decoder = {
    use id <- decode.field("catalog_session_id", decode.string)
    use revision <- decode.field("catalog_revision", decode.string)
    use choices <- decode.field(
      "choices",
      decode.dict(decode.string, decode.optional(decode.bool)),
    )
    decode.success(#(id, revision, choices))
  }
  use #(id, revision, choices) <- result.try(
    decode.run(submitted, decoder)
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
