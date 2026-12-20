//// Read-only projections at the native settings document boundary.
//// Values not validated by the original reader remain raw until encoding.

import albedo/settings/live_output
import albedo_model as types
import albedo_sdk/credential_store
import albedo_sdk/extension
import albedo_sdk/profiles as configuration
import albedo_sdk/settings/declared
import albedo_sdk/settings/view.{type Error, InvalidSection, InvalidValue}
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

type Profile {
  Profile(
    saved: configuration.SavedProfile,
    enabled: Dynamic,
    effort: Dynamic,
    image_edge: Dynamic,
    account_id: Dynamic,
    account_ids: Dynamic,
    rotation: Dynamic,
    project: Dynamic,
    location: Dynamic,
    has_key: Bool,
  )
}

type UI {
  UI(
    assistant_name: String,
    thinking: Bool,
    tools: Bool,
    dismissed_notices: List(String),
    web_allow: List(String),
    proxy_allow: List(String),
    live_output: live_output.Mode,
  )
}

fn section(
  value: Dynamic,
  name: String,
) -> Result(Dict(String, Dynamic), Error) {
  use parent <- result.try(view.fields(value))
  view.section_fields(parent, name)
}

fn value(
  fields: Dict(String, Dynamic),
  name: String,
  default: Dynamic,
) -> Dynamic {
  dict.get(fields, name) |> result.unwrap(default)
}

fn nonempty(value: Dynamic) -> Dynamic {
  case decode.run(value, decode.string) {
    Ok("") -> view.null()
    _ -> value
  }
}

pub fn ui_group(picker: Dynamic) -> Result(Dynamic, Error) {
  let text = {
    use text <- decode.then(decode.string)
    case
      string.code_unit_size(text) >= 1 && string.code_unit_size(text) <= 512
    {
      True -> decode.success(text)
      False -> decode.failure("", "notice identifier")
    }
  }
  let decoder = {
    use assistant_name <- decode.optional_field(
      "assistant_name",
      "",
      decode.string,
    )
    use thinking <- decode.optional_field("thinking", False, decode.bool)
    use tools <- decode.optional_field("tools", False, decode.bool)
    use notices <- decode.optional_field(
      "dismissed_notices",
      [],
      decode.list(text),
    )
    use web_allow <- decode.optional_field("web_allow", [], decode.list(text))
    use proxy_allow <- decode.optional_field(
      "proxy_allow",
      [],
      decode.list(text),
    )
    use mode <- decode.optional_field(
      "live_output",
      live_output.default_mode,
      live_output.decoder(),
    )
    decode.success(UI(
      assistant_name,
      thinking,
      tools,
      notices,
      web_allow,
      proxy_allow,
      mode,
    ))
  }
  use ui <- result.try(
    decode.run(picker, decoder) |> result.replace_error(InvalidValue),
  )
  case
    list.length(ui.dismissed_notices) <= 1000
    && list.length(ui.web_allow) <= 64
    && list.length(ui.proxy_allow) <= 64
  {
    False -> Error(InvalidValue)
    True ->
      Ok(
        view.object([
          #("assistant_name", dynamic.string(ui.assistant_name)),
          #("thinking", dynamic.bool(ui.thinking)),
          #("tools", dynamic.bool(ui.tools)),
          #(
            "dismissed_notices",
            dynamic.list(list.map(ui.dismissed_notices, dynamic.string)),
          ),
          #("web_allow", dynamic.list(list.map(ui.web_allow, dynamic.string))),
          #(
            "proxy_allow",
            dynamic.list(list.map(ui.proxy_allow, dynamic.string)),
          ),
          #("live_output", dynamic.string(live_output.name(ui.live_output))),
        ]),
      )
  }
}

pub fn groups(
  documents: Dict(String, Dynamic),
  declarations: List(declared.Declared),
  mcp: Option(extension.McpServers),
) -> Result(Dynamic, Error) {
  use config <- result.try(
    dict.get(documents, "config.json") |> result.replace_error(InvalidSection),
  )
  use creds <- result.try(
    dict.get(documents, "creds.json") |> result.replace_error(InvalidSection),
  )
  use extensions <- result.try(
    dict.get(documents, "extensions.json")
    |> result.replace_error(InvalidSection),
  )
  use picker <- result.try(
    dict.get(documents, "picker.json") |> result.replace_error(InvalidSection),
  )
  use named <- result.try(
    configuration.named_config(config) |> result.replace_error(InvalidSection),
  )
  use saved_profiles <- result.try(
    dict.get(named, "providers") |> result.replace_error(InvalidSection),
  )
  use saved_profiles <- result.try(view.fields(saved_profiles))
  use profiles <- result.try(
    list.try_map(dict.to_list(saved_profiles), fn(entry) {
      use profile <- result.try(profile(entry.0, entry.1, creds))
      Ok(#(entry.0, profile))
    }),
  )
  use composition <- result.try(composition_groups(documents, mcp))
  use raised <- result.try(section(extensions, "raisedCaps"))
  use compact_at <- result.try(section(extensions, "compactAt"))
  use ui <- result.try(ui_group(picker))
  let providers =
    view.object([
      #("default_profile", nonempty(value(named, "active", view.null()))),
      #(
        "profiles",
        view.object(
          list.map(profiles, fn(entry) { #(entry.0, profile_value(entry.1)) }),
        ),
      ),
    ])
  Ok(
    view.object(
      list.append(dict.to_list(composition), [
        #("providers", providers),
        #(
          "models",
          view.object([
            #("raised_caps", view.object(dict.to_list(raised))),
            #("compact_at", view.object(dict.to_list(compact_at))),
          ]),
        ),
        #("extension_settings", declared.project(declarations, extensions)),
        #("ui", ui),
      ]),
    ),
  )
}

fn profile(
  name: String,
  raw: Dynamic,
  creds: Dynamic,
) -> Result(Profile, Error) {
  use saved <- result.try(
    configuration.validate_profile(name, raw)
    |> result.replace_error(InvalidValue),
  )
  use fields <- result.try(view.fields(raw))
  let has_inline_key = case
    decode.run(value(fields, "apiKey", view.null()), decode.string)
  {
    Ok(key) -> key != ""
    _ -> False
  }
  use has_key <- result.try(case has_inline_key {
    True -> Ok(True)
    False -> {
      use keys <- result.try(section(creds, "providers"))
      let stored_key = dict.get(keys, name) |> result.unwrap(view.object([]))
      // Non-map credential entries previously counted as missing keys.
      Ok(
        case
          decode.run(stored_key, {
            use key <- decode.field("apiKey", decode.string)
            decode.success(key)
          })
        {
          Ok(key) -> key != ""
          Error(_) -> False
        },
      )
    }
  })
  Ok(Profile(
    saved,
    value(fields, "enabled", dynamic.bool(True)),
    value(fields, "effort", view.null()),
    value(fields, "imageEdge", view.null()),
    value(fields, "accountId", view.null()),
    value(fields, "accountIds", view.null()),
    rotation(value(fields, "rotation", view.null())),
    value(fields, "project", view.null()),
    value(fields, "location", view.null()),
    has_key || pinned_key(creds, saved),
  ))
}

/// A saved rotation as the API names it: `failover` unless it is `spread` or
/// `first`.
fn rotation(saved: Dynamic) -> Dynamic {
  dynamic.string(
    credential_store.rotation_name(credential_store.rotation(saved)),
  )
}

fn pinned_key(creds: Dynamic, profile: configuration.SavedProfile) -> Bool {
  case profile.account_id {
    None -> False
    Some(id) -> {
      let accounts = section(creds, "accounts") |> result.unwrap(dict.new())
      let stored = value(accounts, profile.extension, view.null())
      let values =
        decode.run(stored, decode.list(decode.dynamic))
        |> result.unwrap([stored])
      list.any(values, fn(credential) {
        decode.run(credential, {
          use kind <- decode.field("type", decode.string)
          use account_id <- decode.field("_albedo_account_id", decode.string)
          use key <- decode.field("apiKey", decode.string)
          decode.success(kind == "key" && account_id == id && key != "")
        })
        |> result.unwrap(False)
      })
    }
  }
}

fn profile_value(profile: Profile) -> Dynamic {
  view.object([
    #("enabled", profile.enabled),
    #("extension", dynamic.string(profile.saved.extension)),
    #("api", case profile.saved.api {
      None -> view.null()
      Some(api) -> dynamic.string(api)
    }),
    #("endpoint", nonempty(dynamic.string(profile.saved.endpoint))),
    #("protocol", dynamic.string(types.protocol_name(profile.saved.protocol))),
    #("model", dynamic.string(profile.saved.model)),
    #("effort", profile.effort),
    #("image_edge", profile.image_edge),
    #("account_id", profile.account_id),
    #("account_ids", profile.account_ids),
    #("rotation", profile.rotation),
    #("project", profile.project),
    #("location", profile.location),
    #("has_key", dynamic.bool(profile.has_key)),
    #("agent", case profile.saved.agent {
      None -> view.null()
      Some(agent) -> agent_value(agent)
    }),
  ])
}

/// An agent as the API names it: every field present, and each variable of
/// its environment a literal or a reference by `source`.
fn agent_value(agent: configuration.Agent) -> Dynamic {
  let text = fn(value) {
    option.map(value, dynamic.string) |> option.unwrap(view.null())
  }
  view.object([
    #("command", dynamic.list(list.map(agent.command, dynamic.string))),
    #(
      "environment",
      view.object(
        list.map(agent.env, fn(variable) {
          let #(source, value) = case variable.1 {
            configuration.Literal(value) -> #("literal", value)
            configuration.FromEnvironment(name) -> #("env", name)
          }
          #(
            variable.0,
            view.object([
              #("source", dynamic.string(source)),
              #("value", dynamic.string(value)),
            ]),
          )
        }),
      ),
    ),
    #("mode", text(agent.mode)),
    #("flavor", case agent.flavor {
      configuration.GenericAgent -> view.null()
      configuration.Antigravity -> dynamic.string("antigravity")
    }),
    #("models", dynamic.list(list.map(agent.models, dynamic.string))),
    #("fallback", text(agent.fallback)),
  ])
}

pub fn composition_groups(
  documents: Dict(String, Dynamic),
  mcp: Option(extension.McpServers),
) -> Result(Dict(String, Dynamic), Error) {
  use extensions <- result.try(
    dict.get(documents, "extensions.json")
    |> result.replace_error(InvalidSection),
  )
  use capabilities <- result.try(
    dict.get(documents, "capabilities.json")
    |> result.replace_error(InvalidSection),
  )
  use creds <- result.try(
    dict.get(documents, "creds.json") |> result.replace_error(InvalidSection),
  )
  use views <- result.try(case mcp {
    None -> Ok([])
    Some(owner) -> {
      use mcp <- result.try(section(extensions, "mcp"))
      use definitions <- result.try(view.section_fields(mcp, "servers"))
      list.try_map(dict.to_list(definitions), fn(entry) {
        use secrets <- result.try(section(creds, "mcp"))
        let secret =
          dict.get(secrets, entry.0) |> result.unwrap(view.object([]))
        use view <- result.try(owner.view(entry.1, secret))
        Ok(#(entry.0, view))
      })
    }
  })
  use defaults <- result.try(section(extensions, "enabled"))
  use global <- result.try(section(capabilities, "global"))
  use preferences <- result.try(
    list.try_fold(dict.to_list(global), [], fn(preferences, kind) {
      use choices <- result.try(
        view.fields(kind.1) |> result.replace_error(InvalidValue),
      )
      Ok(list.append(
        preferences,
        list.map(dict.to_list(choices), fn(choice) {
          #(kind.0 <> ":" <> choice.0, choice.1)
        }),
      ))
    }),
  )
  Ok(
    dict.from_list([
      #("mcp", view.object([#("definitions", view.object(views))])),
      #(
        "extensions",
        view.object([#("defaults", view.object(dict.to_list(defaults)))]),
      ),
      #(
        "capabilities",
        view.object([#("preferences", view.object(preferences))]),
      ),
    ]),
  )
}
