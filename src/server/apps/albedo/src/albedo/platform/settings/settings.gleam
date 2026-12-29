//// Daemon-owned persisted settings groups at the HTTP boundary. Reads project
//// the saved documents into groups. A patch is checked against the group's
//// ETag, applied to a candidate of the saved documents, validated, and
//// published as one group under the settings lock. Persisted names stay owned
//// by the harness, including callers from trusted model tools.
////
//// The saved documents and patches are native JSON terms. A patch value is
//// checked where it is used, in a fixed order, so a patch with several
//// faults reports the same one. A malformed value is
//// `400 invalid_request` with `invalid settings candidate`. A patch section
//// that is present but not an object, like a saved section that is not one,
//// is `503 settings_unavailable`. A changed MCP server that fails its
//// connection check is `422` with the code for what kind of failure it was,
//// and nothing is saved.

import albedo/platform/settings/live_output
import albedo/platform/settings/mcp_changes
import albedo/platform/settings/metrics_settings
import albedo/platform/settings/projection
import albedo_env/log
import albedo_json
import albedo_model as types
import albedo_protect
import albedo_sdk/capabilities
import albedo_sdk/credential_store
import albedo_sdk/extension
import albedo_sdk/key_accounts
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/mcp_check
import albedo_sdk/oauth
import albedo_sdk/profiles
import albedo_sdk/rotation
import albedo_sdk/settings/declared
import albedo_sdk/settings/patch.{Null, Present}
import albedo_sdk/settings/view
import albedo_sdk/settings_store
import albedo_web/etag
import albedo_wire
import albedo_wire/settings as wire
import gleam/bit_array
import gleam/bool
import gleam/crypto
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/atom
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

pub type Group {
  Providers
  MCP
  Extensions
  /// What installed extensions declare in their own sections.
  DeclaredSettings
  Capabilities
  Models
  UI
}

fn group_name(group: Group) -> String {
  case group {
    Providers -> "providers"
    MCP -> "mcp"
    Extensions -> "extensions"
    DeclaredSettings -> "extension_settings"
    Capabilities -> "capabilities"
    Models -> "models"
    UI -> "ui"
  }
}

/// Whether saving `group` can change a session's composition. These are the
/// groups `composition_revision` hashes. The rest never call for a reload.
pub fn composes(group: Group) -> Bool {
  case group {
    Extensions | MCP | Capabilities -> True
    Providers | Models | UI | DeclaredSettings -> False
  }
}

pub type GroupSnapshot {
  GroupSnapshot(value: Dynamic, etag: Option(String))
}

/// A refusal as the HTTP boundary reports it: status, code, detail.
pub type Refusal =
  #(Int, String, String)

/// A settings document or section as a native JSON object.
type Object =
  Dict(String, Dynamic)

/// Publish the new global choices together with any state that follows them.
/// It receives the choices and the save of the changed documents, which it
/// runs once, under the settings lock. It also runs for a patch that changes
/// no document, with a save that does nothing.
pub type CommitDefaults =
  fn(Dict(String, Bool), fn() -> Result(Nil, Refusal)) -> Result(Nil, Refusal)

/// What a patch needs from the running daemon.
type Inputs {
  Inputs(
    home: String,
    group: Group,
    providers: List(String),
    logins: List(oauth.Login),
    resolve: fn(Dynamic) ->
      Result(Dict(String, Dict(String, Option(Bool))), String),
    defaults: fn(List(#(String, Bool)), List(#(String, Option(Bool)))) ->
      Result(List(#(String, Bool)), Refusal),
    commit_defaults: CommitDefaults,
    declarations: List(declared.Declared),
    mcp: Option(extension.McpServers),
    keys: KeyEnvironment,
    chats: fn(String) -> Bool,
  )
}

/// A validated candidate: every document, changed or not, and the
/// `validation` the response reports.
type Candidate =
  #(Object, wire.SettingsApplicationValidation)

/// The projected, versioned resource that a settings patch published.
/// The HTTP handler adds the effects observed after publication.
pub type Publication {
  Publication(
    resource: Resource,
    validation: wire.SettingsApplicationValidation,
  )
}

pub type Resource {
  ProviderResource(wire.ProviderSettingsResource)
  MCPResource(wire.MCPSettingsResource)
  ExtensionResource(wire.ExtensionSettingsResource)
  DeclaredResource(wire.DeclaredSettingsResource)
  CapabilityResource(wire.CapabilitySettingsResource)
  ModelResource(wire.ModelSettingsResource)
  UIResource(wire.UISettingsResource)
}

/// The outcome of the first locked pass of a patch.
type Captured {
  /// Published with a new resource validator.
  Complete(Publication)
  /// An `mcp` patch whose changed servers must be probed outside the lock
  /// before it is checked and published again.
  Probe(patch: Object, checked: List(Checked))
}

/// A changed MCP server's name, definition and secrets as probed.
type Checked =
  #(String, Dynamic, Object)

/// The documents a group projection reads.
const projected_documents = [
  "config.json",
  "creds.json",
  "extensions.json",
  "capabilities.json",
  "picker.json",
]

const revisions_file = "settings-revisions.json"

// ---- observe ----------------------------------------------------------------

/// One group's value with its ETag, or every group with each one's validator
/// when `group` is None. `chats` says whether profiles of an extension can
/// run a session (`extension.runs_sessions`).
pub fn observe_group(
  home: String,
  group: Option(Group),
  declarations: List(declared.Declared),
  mcp: Option(extension.McpServers),
  chats: fn(String) -> Bool,
) -> Result(GroupSnapshot, Refusal) {
  use <- locked(home)
  use groups <- result.try(case group {
    Some(UI) -> {
      use picker <- result.try(load(home, "picker.json"))
      use ui <- result.try(
        projected(projection.ui_group(
          patch.dynamic_of(picker),
          metrics_settings.status(home),
        )),
      )
      Ok(dict.from_list([#("ui", ui)]))
    }
    _ -> {
      use documents <- result.try(documents(home))
      groups(home, documents, declarations, mcp, chats)
    }
  })
  use revisions <- result.try(load(home, revisions_file))
  case group {
    None -> {
      use resources <- result.try(
        dict.to_list(groups)
        |> list.try_map(fn(entry) {
          use resource <- result.try(validator(entry.0, entry.1, revisions))
          Ok(#(entry.0, patch.dynamic_of(resource)))
        }),
      )
      let value =
        dict.insert(
          groups,
          "group_resources",
          patch.dynamic_of(dict.from_list(resources)),
        )
      Ok(GroupSnapshot(patch.dynamic_of(value), None))
    }
    Some(selected) -> {
      let group = group_name(selected)
      use value <- result.try(group_value(group, groups))
      use tag <- result.try(group_etag(group, value, revisions))
      Ok(GroupSnapshot(value, Some(tag)))
    }
  }
}

// ---- patch ------------------------------------------------------------------

/// Apply a JSON merge patch to one group when `etag` matches it, and answer
/// the published group with its new validator. `mcp` names the installed
/// extensions' MCP server checks. `keys` is the runtime's key environment, and
/// `chats` is as `observe_group` takes it.
pub fn patch_group(
  home: String,
  group: Group,
  etag: String,
  patch: Dynamic,
  providers: List(String),
  logins: List(oauth.Login),
  resolve: fn(Dynamic) ->
    Result(Dict(String, Dict(String, Option(Bool))), String),
  defaults: fn(List(#(String, Bool)), List(#(String, Option(Bool)))) ->
    Result(List(#(String, Bool)), Refusal),
  commit_defaults: CommitDefaults,
  declarations: List(declared.Declared),
  mcp: Option(extension.McpServers),
  keys: KeyEnvironment,
  chats: fn(String) -> Bool,
) -> Result(Publication, Refusal) {
  let inputs =
    Inputs(
      home:,
      group:,
      providers:,
      logins:,
      resolve:,
      defaults:,
      commit_defaults:,
      declarations:,
      mcp:,
      keys:,
      chats:,
    )
  let captured = {
    use <- locked(inputs.home)
    use #(documents, revisions) <- result.try(matched(inputs, etag))
    use patch <- result.try(
      decode.run(patch, decode.dict(decode.string, patch_value()))
      |> result.replace_error(patch.invalid()),
    )
    use #(next, validation) <- result.try(candidate(inputs, patch, documents))
    use _ <- result.try(case inputs.group {
      Providers -> validate_provider_accounts(inputs, documents, next)
      _ -> Ok(Nil)
    })
    let probe =
      inputs.group == MCP
      && dict.get(patch, "validate_connection") != Ok(dynamic.bool(False))
    case probe {
      True -> {
        use checked <- result.try(checked_candidates(patch, next))
        Ok(Probe(patch, checked))
      }
      False -> {
        use response <- result.try(publish(
          inputs,
          documents,
          next,
          validation,
          revisions,
        ))
        follow_live_output(inputs.home, inputs.group, patch)
        Ok(Complete(response))
      }
    }
  }
  case captured {
    Error(refusal) -> Error(refusal)
    Ok(Complete(response)) -> Ok(response)
    Ok(Probe(patch, checked)) -> {
      // Candidate clients are closed by the check before publication.
      // Starting them must not hold the lock unrelated readers wait on.
      use _ <- result.try(
        list.try_each(checked, probe_mcp_server(inputs.mcp, _)),
      )
      use <- locked(inputs.home)
      use #(documents, revisions) <- result.try(matched(inputs, etag))
      use #(next, validation) <- result.try(candidate(inputs, patch, documents))
      // Redacted validators alone cannot detect direct secret changes.
      use again <- result.try(checked_candidates(patch, next))
      use _ <- result.try(
        patch.ensure(again == checked, #(
          412,
          "precondition_failed",
          "MCP candidate inputs changed during validation",
        )),
      )
      publish(inputs, documents, next, validation, revisions)
    }
  }
}

/// Settings schemas admit integral JSON numbers written with a fraction or an
/// exponent. Keep them as integers in the native settings documents.
fn patch_value() -> decode.Decoder(Dynamic) {
  decode.one_of(decode.map(albedo_wire.whole_number(), dynamic.int), [
    decode.map(
      decode.dict(decode.string, decode.recursive(patch_value)),
      patch.dynamic_of,
    ),
    decode.dynamic,
  ])
}

/// Sessions read the home's live output default from memory, so a saved
/// change replaces it there too.
fn follow_live_output(home: String, group: Group, patch: Object) -> Nil {
  case group, dict.get(patch, "live_output") {
    UI, Ok(value) ->
      case decode.run(value, live_output.decoder()) {
        Ok(mode) -> live_output.saved_default(home, mode)
        Error(_) -> Nil
      }
    _, _ -> Nil
  }
}

fn probe_mcp_server(
  mcp: Option(extension.McpServers),
  server: Checked,
) -> Result(Nil, Refusal) {
  use servers <- result.try(mcp_servers(mcp))
  case
    albedo_protect.rescue(fn() {
      servers.check(server.0, server.1, patch.dynamic_of(server.2))
    })
  {
    Ok(Ok(Nil)) -> Ok(Nil)
    Ok(Error(failure)) -> Error(unconnected(server.0, failure))
    Error(crash) -> Error(mcp_crashed("check", crash))
  }
}

fn mcp_crashed(callback: String, crash: albedo_protect.Crash) -> Refusal {
  // Exception payloads can contain the credentials passed to the callback.
  // Log the BEAM reason tag, never its arguments or a free-form panic message.
  let tag =
    decode.one_of(atom.decoder(), [
      decode.field(0, atom.decoder(), decode.success),
      decode.field(atom.create("gleam_error"), atom.decoder(), decode.success),
    ])
  let reason =
    decode.run(crash.reason, tag)
    |> result.map(atom.to_string)
    |> result.unwrap("exception")
  log.error(
    "MCP settings "
    <> callback
    <> " crashed: "
    <> atom.to_string(crash.class)
    <> " "
    <> reason,
  )
  #(503, "settings_unavailable", "MCP settings are unavailable")
}

/// The refusal of server `name`, which failed its connection check for
/// `failure`: `422` with the code for its kind and the extension's reason.
fn unconnected(name: String, failure: mcp_check.Failure) -> Refusal {
  let code = case failure.kind {
    mcp_check.Unstartable -> "mcp_server_unstartable"
    mcp_check.Unreachable -> "mcp_server_unreachable"
    mcp_check.TimedOut -> "mcp_server_timeout"
    mcp_check.Refused -> "mcp_server_refused"
    mcp_check.Malformed -> "mcp_server_malformed"
    mcp_check.Incompatible -> "mcp_server_incompatible"
  }
  #(
    422,
    code,
    "MCP server '"
      <> name
      <> "' failed its connection check, so nothing was saved: "
      <> failure.reason,
  )
}

/// The saved documents and revisions, once the group's ETag matches `etag`.
fn matched(inputs: Inputs, etag: String) -> Result(#(Object, Object), Refusal) {
  use documents <- result.try(documents(inputs.home))
  use groups <- result.try(groups(
    inputs.home,
    documents,
    inputs.declarations,
    inputs.mcp,
    inputs.chats,
  ))
  use prior <- result.try(group_value(group_name(inputs.group), groups))
  use revisions <- result.try(load(inputs.home, revisions_file))
  use _ <- result.try(case etag {
    "" ->
      Error(#(
        428,
        "precondition_required",
        "If-Match is required. Read this settings group and send its current ETag with the change.",
      ))
    _ -> {
      use current <- result.try(group_etag(
        group_name(inputs.group),
        prior,
        revisions,
      ))
      patch.ensure(etag == current, #(
        412,
        "precondition_failed",
        "These settings changed since you loaded them. Reload this settings group before applying your edits again.",
      ))
    }
  })
  Ok(#(documents, revisions))
}

fn mcp_inputs(next: Object) -> Result(#(Object, Object), Refusal) {
  use extensions <- result.try(document(next, "extensions.json"))
  use mcp <- result.try(patch.section(extensions, "mcp"))
  use definitions <- result.try(patch.section(mcp, "servers"))
  use creds <- result.try(document(next, "creds.json"))
  use secrets <- result.try(patch.section(creds, "mcp"))
  Ok(#(definitions, secrets))
}

/// The changed MCP servers of a patch as its candidate holds them. A probe
/// may record that a server asks for a sign-in, which is not a change.
fn checked_candidates(
  patch: Object,
  next: Object,
) -> Result(List(Checked), Refusal) {
  use #(definitions, secrets) <- result.try(mcp_inputs(next))
  use changes <- result.try(patch.section(patch, "definitions"))
  sorted(changes)
  |> list.filter(fn(change) { change.1 != patch.null() })
  |> list.try_map(fn(change) {
    use definition <- result.try(
      dict.get(definitions, change.0) |> result.replace_error(patch.invalid()),
    )
    use secret <- result.try(
      patch.object_or_invalid(patch.get_or(secrets, change.0, patch.empty())),
    )
    Ok(#(change.0, definition, dict.delete(secret, "oauth")))
  })
}

/// Runs `commit` for any group, and for `extensions` through
/// `commit_defaults` with the choices `value` holds.
fn with_defaults(
  inputs: Inputs,
  value: Dynamic,
  commit: fn() -> Result(Nil, Refusal),
) -> Result(Nil, Refusal) {
  case inputs.group {
    Extensions -> {
      use choices <- result.try(
        decode.run(
          value,
          decode.at(["defaults"], decode.dict(decode.string, decode.bool)),
        )
        |> result.replace_error(patch.invalid()),
      )
      inputs.commit_defaults(choices, commit)
    }
    _ -> commit()
  }
}

/// Publish the changed documents with the group's next revision, and answer
/// the group, its validator and the candidate's validation.
fn publish(
  inputs: Inputs,
  documents: Object,
  next: Object,
  validation: wire.SettingsApplicationValidation,
  revisions: Object,
) -> Result(Publication, Refusal) {
  let group = group_name(inputs.group)
  use groups <- result.try(groups(
    inputs.home,
    next,
    inputs.declarations,
    inputs.mcp,
    inputs.chats,
  ))
  use value <- result.try(group_value(group, groups))
  let changed =
    dict.filter(next, fn(file, value) { Ok(value) != dict.get(documents, file) })
  let unchanged = dict.is_empty(changed)
  use revisions <- result.try(case unchanged {
    True -> Ok(revisions)
    False -> {
      use counter <- result.try(
        decode.run(patch.get_or(revisions, group, dynamic.int(0)), decode.int)
        |> result.replace_error(patch.invalid()),
      )
      Ok(dict.insert(revisions, group, dynamic.int(counter + 1)))
    }
  })
  // Refuse an unrepresentable result before committing the documents.
  use fields <- result.try(validator(group, value, revisions))
  let projected = patch.dynamic_of(dict.insert(fields, "value", value))
  use resource <- result.try(published_resource(inputs.group, projected))
  use notify <- result.try(case resource, unchanged {
    MCPResource(resource), False -> {
      use #(prior, old_secrets) <- result.try(mcp_inputs(documents))
      use #(saved, secrets) <- result.try(mcp_inputs(next))
      let enabled =
        resource.value.definitions
        |> dict.filter(fn(_, server) { server.enabled })
        |> dict.keys
      Ok(fn() {
        mcp_changes.published(inputs.home, enabled, fn(name) {
          dict.get(prior, name) != dict.get(saved, name)
          || dict.get(old_secrets, name) != dict.get(secrets, name)
        })
      })
    }
    _, _ -> Ok(fn() { Nil })
  })
  // An unchanged extensions patch still publishes its defaults. SQLite may
  // lag a hand edit or a file whose previous publication failed.
  use _ <- result.try(
    with_defaults(inputs, value, fn() {
      case unchanged {
        True -> Ok(Nil)
        False -> commit_changed(inputs.home, changed, revisions)
      }
    }),
  )
  notify()
  Ok(Publication(resource:, validation:))
}

fn published_resource(
  group: Group,
  value: Dynamic,
) -> Result(Resource, Refusal) {
  let decoder = case group {
    Providers ->
      decode.map(wire.provider_settings_resource_decoder(), ProviderResource)
    MCP -> decode.map(wire.mcp_settings_resource_decoder(), MCPResource)
    Extensions ->
      decode.map(wire.extension_settings_resource_decoder(), ExtensionResource)
    DeclaredSettings ->
      decode.map(wire.declared_settings_resource_decoder(), DeclaredResource)
    Capabilities ->
      decode.map(
        wire.capability_settings_resource_decoder(),
        CapabilityResource,
      )
    Models -> decode.map(wire.model_settings_resource_decoder(), ModelResource)
    UI -> decode.map(wire.ui_settings_resource_decoder(), UIResource)
  }
  decode.run(value, decoder)
  |> result.replace_error(#(
    503,
    "settings_unavailable",
    "updated settings could not be represented",
  ))
}

fn commit_changed(
  home: String,
  changed: Object,
  updated: Object,
) -> Result(Nil, Refusal) {
  settings_store.commit(
    home,
    dict.insert(changed, revisions_file, patch.dynamic_of(updated)),
  )
  |> result.map_error(fn(error) {
    case error {
      settings_store.Unavailable(_) -> patch.unpublished()
      settings_store.Refused -> patch.invalid()
    }
  })
}

// ---- candidates -------------------------------------------------------------

fn candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  case inputs.group {
    Providers -> providers_candidate(inputs, patch, documents)
    Extensions -> extensions_candidate(inputs, patch, documents)
    DeclaredSettings -> declared_candidate(inputs, patch, documents)
    Models -> models_candidate(patch, documents)
    UI -> ui_candidate(patch, documents)
    Capabilities -> capabilities_candidate(inputs, patch, documents)
    MCP -> mcp_candidate(inputs, patch, documents)
  }
}

fn providers_candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(
    patch.fields(patch, ["profiles", "default_profile", "renames"]),
  )
  use config <- result.try(saved_config(documents))
  use creds <- result.try(document(documents, "creds.json"))
  use changes <- result.try(patch.section(patch, "profiles"))
  use saved_keys <- result.try(patch.section(creds, "providers"))
  use saved <- result.try(patch.section(config, "providers"))
  // A key still in config.json moves to creds.json with its profile.
  use #(saved_profiles, saved_keys) <- result.try(
    dict.fold(saved, Ok(#(dict.new(), saved_keys)), fn(acc, name, profile) {
      use #(profiles, keys) <- result.try(acc)
      use profile <- result.try(patch.object_or_invalid(profile))
      let keys = case dict.get(profile, "apiKey") {
        Ok(key) ->
          case decode.run(key, decode.string) {
            Ok(text) if text != "" -> dict.insert(keys, name, key_document(key))
            _ -> keys
          }
        Error(Nil) -> keys
      }
      Ok(#(
        dict.insert(
          profiles,
          name,
          patch.dynamic_of(dict.delete(profile, "apiKey")),
        ),
        keys,
      ))
    }),
  )
  use renames <- result.try(patch.section(patch, "renames"))
  use #(renamed_profiles, renamed_keys, active) <- result.try(rename_profiles(
    renames,
    saved_profiles,
    saved_keys,
    nonempty(patch.get_or(config, "active", patch.null())),
  ))
  use accounts <- result.try(patch.section(creds, "accounts"))
  use #(profiles, keys, accounts) <- result.try(
    dict.fold(
      changes,
      Ok(#(renamed_profiles, renamed_keys, accounts)),
      fn(acc, name, change) {
        use #(profiles, keys, accounts) <- result.try(acc)
        use _ <- result.try(patch.text(dynamic.string(name), 1, 64))
        case change == patch.null() {
          True ->
            Ok(#(dict.delete(profiles, name), dict.delete(keys, name), accounts))
          False ->
            profile_change(inputs, name, change, profiles, keys, accounts)
        }
      },
    ),
  )
  use _ <- result.try(known_fallbacks(changes, profiles))
  let default = patch.get_or(patch, "default_profile", active)
  use _ <- result.try(
    patch.ensure(
      default == patch.null()
        || {
        case decode.run(default, decode.string) {
          Ok(name) -> dict.has_key(profiles, name)
          Error(_) -> False
        }
      },
      #(409, "invalid_default_profile", "replace or clear the selected profile"),
    ),
  )
  use _ <- result.try(chatting_default(
    inputs,
    patch,
    changes,
    profiles,
    default,
  ))
  let config =
    config
    |> dict.insert("accountsVersion", dynamic.int(2))
    |> dict.insert("providers", patch.dynamic_of(profiles))
    |> dict.insert("active", case default == patch.null() {
      True -> dynamic.string("")
      False -> default
    })
  let creds =
    creds
    |> dict.insert("providers", patch.dynamic_of(keys))
    |> dict.insert("accounts", patch.dynamic_of(accounts))
  Ok(#(
    documents
      |> dict.insert("config.json", patch.dynamic_of(config))
      |> dict.insert("creds.json", patch.dynamic_of(creds)),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

/// Refuses a patch that makes a profile that cannot chat the default. One
/// written by hand does not block edits to the other profiles.
fn chatting_default(
  inputs: Inputs,
  patch: Object,
  changes: Object,
  profiles: Object,
  default: Dynamic,
) -> Result(Nil, Refusal) {
  let name = decode.run(default, decode.string) |> result.unwrap("")
  let touched =
    dict.has_key(patch, "default_profile") || dict.has_key(changes, name)
  let profile = patch.get_or(profiles, name, patch.empty())
  let chats =
    decode.run(profile, {
      use chat <- decode.optional_field("chat", True, decode.bool)
      use owner <- decode.optional_field(
        "extension",
        profiles.default_extension(),
        decode.string,
      )
      decode.success(chat && inputs.chats(owner))
    })
    |> result.unwrap(True)
  patch.ensure(!touched || chats, #(
    409,
    "invalid_default_profile",
    name <> " cannot chat, so it cannot be the default",
  ))
}

/// Availability toggles only a saved profile; a new one also needs a model.
fn check_availability(
  name: String,
  change: Object,
  profiles: Object,
) -> Result(Nil, Refusal) {
  use _ <- result.try(case dict.get(change, "enabled") {
    Ok(enabled) ->
      patch.ensure(
        result.is_ok(decode.run(enabled, decode.bool)),
        patch.invalid(),
      )
    Error(Nil) -> Ok(Nil)
  })
  patch.ensure(
    dict.has_key(profiles, name)
      || !dict.has_key(change, "enabled")
      || dict.has_key(change, "model"),
    #(400, "invalid_request", "cannot toggle an unknown provider profile"),
  )
}

/// One profile's change merged over its saved fields, with its key bound.
fn profile_change(
  inputs: Inputs,
  name: String,
  change: Dynamic,
  profiles: Object,
  keys: Object,
  accounts: Object,
) -> Result(#(Object, Object, Object), Refusal) {
  use change <- result.try(
    patch.fields_of(change, [
      "enabled", "extension", "api", "endpoint", "protocol", "model", "effort",
      "image_edge", "account_id", "account_ids", "rotation", "project",
      "location", "api_key", "agent", "chat",
    ]),
  )
  use _ <- result.try(check_availability(name, change, profiles))
  use old <- result.try(
    patch.object_or_invalid(patch.get_or(profiles, name, patch.empty())),
  )
  let public =
    patch.translate(dict.delete(change, "api_key"), provider_fields())
  use complete <- result.try(agent_change(change, dict.merge(old, public)))
  let endpoint = patch.get_or(complete, "baseUrl", dynamic.string(""))
  let endpoint = case patch.is_null(endpoint) {
    True -> dynamic.string("")
    False -> endpoint
  }
  let standard =
    complete
    |> dict.insert("baseUrl", endpoint)
    |> dict.insert(
      "protocol",
      patch.get_or(complete, "protocol", dynamic.string("responses")),
    )
  use validated <- result.try(normalized(name, patch.dynamic_of(standard)))
  let valid =
    dict.merge(
      dict.delete(standard, "apiKey"),
      dict.delete(validated, "apiKey"),
    )
  use #(bound, keys, accounts) <- result.try(profile_key(
    inputs,
    change,
    name,
    valid,
    keys,
    accounts,
  ))
  let effort = patch.get_or(bound, "effort", patch.null())
  use _ <- result.try(patch.nullable_text(effort, 100))
  use _ <- result.try(case decode.run(effort, decode.string) {
    Ok("inherit") | Ok("default") | Error(_) -> Ok(Nil)
    Ok(level) ->
      patch.ensure(result.is_ok(types.parse_effort(level)), #(
        400,
        "invalid_request",
        "unsupported reasoning effort: " <> level,
      ))
  })
  use _ <- result.try(patch.nullable_text(
    patch.get_or(bound, "accountId", patch.null()),
    512,
  ))
  let account_ids = patch.get_or(bound, "accountIds", patch.null())
  use _ <- result.try(case account_ids == patch.null() {
    True -> Ok(Nil)
    False -> {
      use ids <- result.try(strings(account_ids, 50, 512))
      patch.ensure(ids != [], #(
        400,
        "invalid_request",
        "account_ids must contain at least one account ID. Send null to clear the list.",
      ))
    }
  })
  use _ <- result.try(
    patch.ensure(
      patch.get_or(bound, "accountId", patch.null()) == patch.null()
        || account_ids == patch.null(),
      #(
        400,
        "credential_conflict",
        "Set account_id to null when selecting an account rotation.",
      ),
    ),
  )
  use _ <- result.try({
    let rotation = patch.get_or(bound, "rotation", patch.null())
    case patch.is_null(rotation) || list.contains(rotations(), rotation) {
      True -> Ok(Nil)
      False ->
        Error(#(
          400,
          "invalid_request",
          "rotation must be failover, spread or first",
        ))
    }
  })
  use _ <- result.try(patch.nullable_text(
    patch.get_or(bound, "project", patch.null()),
    256,
  ))
  use _ <- result.try(patch.nullable_text(
    patch.get_or(bound, "location", patch.null()),
    256,
  ))
  use _ <- result.try({
    let edge = patch.get_or(bound, "imageEdge", patch.null())
    case patch.is_null(edge) {
      True -> Ok(Nil)
      False -> patch.counter(edge, 1, 65_536)
    }
  })
  Ok(#(dict.insert(profiles, name, patch.dynamic_of(bound)), keys, accounts))
}

/// `profile` with the `agent` of `change` merged into its saved one. Null
/// removes the agent, and a change without one keeps what is saved.
fn agent_change(change: Object, profile: Object) -> Result(Object, Refusal) {
  case dict.get(change, "agent") |> result.map(patch.classify) {
    Error(Nil) -> Ok(profile)
    Ok(Null) -> Ok(dict.delete(profile, "agent"))
    Ok(Present(agent)) -> {
      use saved <- result.try(
        patch.object_or_invalid(patch.get_or(profile, "agent", patch.empty())),
      )
      use merged <- result.map(merged_agent(agent, saved))
      dict.insert(profile, "agent", patch.dynamic_of(merged))
    }
  }
}

/// The profile `name` as a providers patch that changes its `agent` by
/// `change` would save it, without saving anything: the saved profile with
/// the change merged into its agent, or a new profile of `extension`
/// holding the change. Without a change it is the saved profile. A profile
/// that is neither saved nor described is `404 profile_not_found`.
pub fn profile_with_agent(
  home: String,
  name: String,
  extension: Option(String),
  change: Option(Dynamic),
) -> Result(profiles.Provider, Refusal) {
  let saved =
    profiles.settings(home, name, decode.dynamic)
    |> result.replace_error(Nil)
    |> result.try(fn(profile) {
      patch.object_or_invalid(profile) |> result.replace_error(Nil)
    })
  case saved, extension, change {
    Ok(_), _, None ->
      profiles.named(home, name) |> result.replace_error(patch.invalid())
    Ok(profile), _, Some(agent) -> changed(name, profile, agent)
    // The decoder wants a model and a protocol, which a profile gets once
    // its agent has been asked for one.
    Error(Nil), Some(extension), Some(agent) ->
      changed(
        name,
        dict.from_list([
          #("extension", dynamic.string(extension)),
          #("model", dynamic.string("unset")),
          #("protocol", dynamic.string("responses")),
        ]),
        agent,
      )
    Error(Nil), _, _ ->
      Error(#(404, "profile_not_found", "no profile is named " <> name))
  }
}

fn changed(
  name: String,
  profile: Object,
  agent: Dynamic,
) -> Result(profiles.Provider, Refusal) {
  use profile <- result.try(agent_change(
    dict.from_list([#("agent", agent)]),
    profile,
  ))
  profiles.decode_saved(name, patch.dynamic_of(profile))
  |> result.replace_error(patch.invalid())
}

/// `saved`, an `agent` as `config.json` holds it, with a patch's members
/// over it: a null member is removed, and so is a null variable of
/// `environment`, which is saved as `env` with a reference written as
/// `{"env": NAME}`. The profile's owner validates the result.
fn merged_agent(agent: Dynamic, saved: Object) -> Result(Object, Refusal) {
  use agent <- result.try(
    patch.fields_of(agent, [
      "command", "environment", "mode", "flavor", "models", "fallback",
    ]),
  )
  let merged =
    dict.fold(dict.delete(agent, "environment"), saved, fn(merged, name, value) {
      case patch.is_null(value) {
        True -> dict.delete(merged, name)
        False -> dict.insert(merged, name, value)
      }
    })
  case dict.get(agent, "environment") |> result.map(patch.classify) {
    Error(Nil) -> Ok(merged)
    Ok(Null) -> Ok(dict.delete(merged, "env"))
    Ok(Present(variables)) -> {
      use variables <- result.try(patch.object_or_invalid(variables))
      use held <- result.try(
        patch.object_or_invalid(patch.get_or(saved, "env", patch.empty())),
      )
      use env <- result.map(
        list.try_fold(dict.to_list(variables), held, fn(env, variable) {
          use <- bool.guard(
            patch.is_null(variable.1),
            Ok(dict.delete(env, variable.0)),
          )
          use value <- result.map(saved_variable(variable.1))
          dict.insert(env, variable.0, value)
        }),
      )
      dict.insert(merged, "env", patch.dynamic_of(env))
    }
  }
}

/// A patch's `{source, value}` as an agent's `env` saves it.
fn saved_variable(variable: Dynamic) -> Result(Dynamic, Refusal) {
  use variable <- result.try(patch.fields_of(variable, ["source", "value"]))
  case
    dict.get(variable, "source") |> result.try(patch.text_of),
    dict.get(variable, "value") |> result.try(patch.text_of)
  {
    Ok("literal"), Ok(value) -> Ok(dynamic.string(value))
    Ok("env"), Ok(name) ->
      Ok(patch.dynamic_of(dict.from_list([#("env", dynamic.string(name))])))
    _, _ -> Error(patch.invalid())
  }
}

/// Refuses a patch that gives a profile an agent whose fallback is not
/// among `profiles`, the candidate after every change.
fn known_fallbacks(changes: Object, profiles: Object) -> Result(Nil, Refusal) {
  list.try_each(dict.values(changes), fn(change) {
    case decode.run(change, decode.at(["agent", "fallback"], decode.string)) {
      Ok(fallback) ->
        patch.ensure(dict.has_key(profiles, fallback), #(
          409,
          "unknown_profile",
          "no profile is named " <> fallback,
        ))
      Error(_) -> Ok(Nil)
    }
  })
}

/// `profile` with its agent's fallback renamed when it named `from`.
fn fallback_renamed(profile: Dynamic, from: String, to: String) -> Dynamic {
  let renamed = {
    use fields <- result.try(patch.object_or_invalid(profile))
    use agent <- result.try(
      patch.object_or_invalid(patch.get_or(fields, "agent", patch.null())),
    )
    use <- bool.guard(
      dict.get(agent, "fallback") != Ok(dynamic.string(from)),
      Error(patch.invalid()),
    )
    let agent = dict.insert(agent, "fallback", dynamic.string(to))
    Ok(patch.dynamic_of(dict.insert(fields, "agent", patch.dynamic_of(agent))))
  }
  result.unwrap(renamed, profile)
}

/// A rename moves the profile, its key and the default to the new name, and
/// an agent profile that fell back to it follows. The sessions on it are the
/// daemon's to move once this is published.
fn rename_profiles(
  renames: Object,
  profiles: Object,
  keys: Object,
  default: Dynamic,
) -> Result(#(Object, Object, Dynamic), Refusal) {
  let targets = dict.values(renames)
  use _ <- result.try(
    patch.ensure(list.length(usort(targets)) == list.length(targets), #(
      400,
      "invalid_request",
      "two profiles cannot take one name",
    )),
  )
  let saved = profiles
  sorted(renames)
  |> list.try_fold(#(profiles, keys, default), fn(acc, rename) {
    let #(profiles, keys, default) = acc
    let #(from, to) = rename
    use profile <- result.try(
      dict.get(profiles, from)
      |> result.replace_error(#(
        409,
        "unknown_profile",
        "no profile is named " <> from,
      )),
    )
    use to <- result.try(patch.text(to, 1, 64))
    use _ <- result.try(
      patch.ensure(!dict.has_key(saved, to), #(
        409,
        "profile_exists",
        "a profile is already named " <> to,
      )),
    )
    use _ <- result.try(normalized(to, profile))
    let keys = case dict.get(keys, from) {
      Ok(key) -> dict.delete(keys, from) |> dict.insert(to, key)
      Error(Nil) -> keys
    }
    Ok(
      #(
        dict.delete(profiles, from)
          |> dict.insert(to, profile)
          |> dict.map_values(fn(_, other) { fallback_renamed(other, from, to) }),
        keys,
        case default == dynamic.string(from) {
          True -> dynamic.string(to)
          False -> default
        },
      ),
    )
  })
}

/// The saved values of a profile's `rotation`.
fn rotations() -> List(Dynamic) {
  list.map(["failover", "spread", "first"], dynamic.string)
}

/// Patch fields by their saved names.
fn provider_fields() -> List(#(String, String)) {
  [
    #("enabled", "enabled"),
    #("extension", "extension"),
    #("api", "api"),
    #("endpoint", "baseUrl"),
    #("protocol", "protocol"),
    #("model", "model"),
    #("effort", "effort"),
    #("image_edge", "imageEdge"),
    #("account_id", "accountId"),
    #("account_ids", "accountIds"),
    #("rotation", "rotation"),
    #("project", "project"),
    #("location", "location"),
    #("chat", "chat"),
  ]
}

/// A profile's `api_key` change. A key provider saves the key as an account
/// and pins the profile to it. Another provider keeps it by profile name.
/// Removing a key unpins a key account but keeps an OAuth pin.
fn profile_key(
  inputs: Inputs,
  change: Object,
  name: String,
  profile: Object,
  keys: Object,
  accounts: Object,
) -> Result(#(Object, Object, Object), Refusal) {
  let extension =
    patch.get_or(
      profile,
      "extension",
      dynamic.string(profiles.default_extension()),
    )
    |> decode.run(decode.string)
    |> result.unwrap("")
  let key_provider = list.contains(key_accounts.providers(), extension)
  let endpoint =
    patch.get_or(profile, "baseUrl", dynamic.string(""))
    |> decode.run(decode.string)
    |> result.unwrap("")
  case dict.get(change, "api_key") |> result.map(patch.classify) {
    Error(Nil) -> Ok(#(profile, keys, accounts))
    Ok(Null) ->
      case key_provider {
        False -> Ok(#(profile, dict.delete(keys, name), accounts))
        True -> {
          let id = patch.get_or(profile, "accountId", patch.null())
          let values =
            list.append(
              credential_store.values(accounts, extension),
              key_accounts.environment_values(
                inputs.home,
                extension,
                endpoint,
                inputs.keys,
              ),
            )
          let is_key =
            list.any(values, fn(value) {
              patch.get_or(value, "_albedo_account_id", patch.null()) == id
              && patch.get_or(value, "type", patch.null())
              == dynamic.string("key")
            })
          let bound = case is_key {
            True -> dict.delete(profile, "accountId")
            False -> profile
          }
          Ok(#(bound, dict.delete(keys, name), accounts))
        }
      }
    Ok(Present(key)) -> {
      use key <- result.try(patch.text(key, 1, 16_384))
      use _ <- result.try(normalized(
        name,
        patch.dynamic_of(dict.insert(profile, "apiKey", dynamic.string(key))),
      ))
      case key_provider {
        False ->
          Ok(#(
            profile,
            dict.insert(keys, name, key_document(dynamic.string(key))),
            accounts,
          ))
        True ->
          upsert_key_account(
            profile,
            name,
            key,
            extension,
            endpoint,
            keys,
            accounts,
          )
      }
    }
  }
}

fn upsert_key_account(
  profile: Object,
  name: String,
  key: String,
  extension: String,
  endpoint: String,
  keys: Object,
  accounts: Object,
) -> Result(#(Object, Object, Object), Refusal) {
  let values = credential_store.values(accounts, extension)
  let existing =
    list.filter(values, fn(value) {
      patch.get_or(value, "type", patch.null()) == dynamic.string("key")
      && patch.get_or(value, "apiKey", patch.null()) == dynamic.string(key)
      && patch.get_or(value, "endpoint", patch.null())
      == dynamic.string(endpoint)
    })
  use #(id, accounts) <- result.try(case existing {
    [found, ..] ->
      dict.get(found, "_albedo_account_id")
      |> result.map(fn(id) { #(id, accounts) })
      |> result.replace_error(patch.invalid())
    [] -> {
      let id =
        crypto.strong_random_bytes(16)
        |> bit_array.base16_encode
        |> string.lowercase
        |> dynamic.string
      let credential =
        dict.from_list([
          #("type", dynamic.string("key")),
          #("apiKey", dynamic.string(key)),
          #("endpoint", dynamic.string(endpoint)),
          #("label", dynamic.string(rotation.key_label(key))),
          #("_albedo_account_id", id),
        ])
      Ok(#(
        id,
        credential_store.put_values(
          accounts,
          extension,
          list.append(values, [credential]),
        ),
      ))
    }
  })
  Ok(#(
    profile
      |> dict.insert("accountId", id)
      |> dict.delete("accountIds"),
    dict.delete(keys, name),
    accounts,
  ))
}

/// Every credential choice the candidate makes names an account its provider
/// holds, and a profile with a saved key selects no account. A choice `saved`
/// already held stays even when its account is gone: a request on it says so,
/// and it must not block other edits. A profile held as it is, under an
/// extension that is no longer installed, is left alone for the same reason.
fn validate_provider_accounts(
  inputs: Inputs,
  saved: Object,
  next: Object,
) -> Result(Nil, Refusal) {
  use before <- result.try(
    saved_config(saved) |> result.try(patch.section(_, "providers")),
  )
  use config <- result.try(saved_config(next))
  use creds <- result.try(document(next, "creds.json"))
  use accounts <- result.try(patch.section(creds, "accounts"))
  use keys <- result.try(patch.section(creds, "providers"))
  use profiles <- result.try(patch.section(config, "providers"))
  dict.to_list(profiles)
  |> list.try_each(fn(entry) {
    let #(name, profile) = entry
    use normalized <- result.try(normalized(name, profile))
    let text_field = fn(field) {
      patch.get_or(normalized, field, dynamic.string(""))
      |> decode.run(decode.string)
      |> result.unwrap("")
    }
    let extension = text_field("extension")
    use <- bool.guard(
      !list.contains(inputs.providers, extension)
        && dict.get(before, name) == Ok(profile),
      Ok(Nil),
    )
    use _ <- result.try(
      patch.ensure(list.contains(inputs.providers, extension), #(
        400,
        "provider_unknown",
        "Provider extension is not installed",
      )),
    )
    let key_provider = list.contains(key_accounts.providers(), extension)
    let stores =
      inputs.logins
      |> list.filter(fn(login) { login.provider == extension })
      |> list.map(fn(login) { login.store })
      |> list.append(case key_provider {
        True -> [extension]
        False -> []
      })
      |> list.unique
      |> list.sort(string.compare)
    let environment = case key_provider {
      True ->
        key_accounts.environment_values(
          inputs.home,
          extension,
          text_field("baseUrl"),
          inputs.keys,
        )
      False -> []
    }
    let values =
      list.flat_map(stores, credential_store.values(accounts, _))
      |> list.append(environment)
    let known = fn(id) {
      list.any(values, fn(credential) {
        patch.get_or(credential, "_albedo_account_id", patch.null()) == id
      })
    }
    use fields <- result.try(patch.object_or_invalid(profile))
    let pin = patch.get_or(fields, "accountId", patch.null())
    let rotation = patch.get_or(fields, "accountIds", patch.null())
    let unknown = #(
      400,
      "account_unknown",
      "Account does not belong to this provider",
    )
    use _ <- result.try(
      patch.ensure(pin == patch.null() || rotation == patch.null(), #(
        400,
        "credential_conflict",
        "Choose either account_id or account_ids",
      )),
    )
    let kept = case dict.get(before, name) {
      Ok(held) ->
        credential_choice(name, held) == credential_choice(name, profile)
      Error(Nil) -> False
    }
    let accepted = fn(id) { kept || known(id) }
    use _ <- result.try(case pin == patch.null() {
      True -> Ok(Nil)
      False -> patch.ensure(accepted(pin), unknown)
    })
    use _ <- result.try(validate_rotation_accounts(rotation, accepted, unknown))
    patch.ensure(
      { pin == patch.null() && rotation == patch.null() }
        || !dict.has_key(keys, name),
      #(
        400,
        "credential_conflict",
        "Clear the API key before selecting accounts",
      ),
    )
  })
}

/// What decides which accounts a profile can use, and which it chose.
fn credential_choice(
  name: String,
  profile: Dynamic,
) -> Result(Object, Refusal) {
  normalized(name, profile)
  |> result.map(
    dict.take(_, [
      "extension",
      "baseUrl",
      "accountId",
      "accountIds",
    ]),
  )
}

fn validate_rotation_accounts(
  rotation: Dynamic,
  known: fn(Dynamic) -> Bool,
  unknown: Refusal,
) -> Result(Nil, Refusal) {
  use <- bool.guard(when: rotation == patch.null(), return: Ok(Nil))
  case decode.run(rotation, decode.list(decode.dynamic)) {
    Ok([_, ..] as ids) -> {
      use _ <- result.try(strings(rotation, 50, 512))
      list.try_each(ids, fn(id) { patch.ensure(known(id), unknown) })
    }
    _ ->
      Error(#(
        400,
        "invalid_request",
        "account_ids must be null or a list with at least one account ID.",
      ))
  }
}

fn extensions_candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(patch.fields(patch, ["defaults"]))
  use extensions <- result.try(document(documents, "extensions.json"))
  use current <- result.try(patch.section(extensions, "enabled"))
  use changes <- result.try(patch.section(patch, "defaults"))
  use _ <- result.try(boolean_choices(current, changes))
  use current <- result.try(
    sorted(current)
    |> list.try_map(fn(choice) {
      decode.run(choice.1, decode.bool)
      |> result.map(fn(enabled) { #(choice.0, enabled) })
      |> result.replace_error(patch.invalid())
    }),
  )
  let changes =
    sorted(changes)
    |> list.map(fn(change) {
      #(change.0, decode.run(change.1, decode.bool) |> option.from_result)
    })
  use choices <- result.try(inputs.defaults(current, changes))
  let enabled =
    list.map(choices, fn(choice) { #(choice.0, dynamic.bool(choice.1)) })
    |> dict.from_list
  Ok(#(
    dict.insert(
      documents,
      "extensions.json",
      patch.dynamic_of(dict.insert(
        extensions,
        "enabled",
        patch.dynamic_of(enabled),
      )),
    ),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

fn declared_candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(patch.fields(patch, ["values"]))
  use values <- result.try(
    dict.get(patch, "values")
    |> result.replace_error(#(
      400,
      "invalid_request",
      "Include a values object with the settings to change, grouped by section name.",
    )),
  )
  use extensions <- result.try(
    dict.get(documents, "extensions.json")
    |> result.replace_error(patch.invalid()),
  )
  use next <- result.try(declared.patch(inputs.declarations, extensions, values))
  Ok(#(
    dict.insert(documents, "extensions.json", next),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

fn models_candidate(
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(patch.fields(patch, ["raised_caps", "compact_at"]))
  use extensions <- result.try(document(documents, "extensions.json"))
  use saved <- result.try(patch.section(extensions, "raisedCaps"))
  use changes <- result.try(patch.section(patch, "raised_caps"))
  use raised <- result.try(boolean_choices(saved, changes))
  use next <- result.try(case dict.has_key(patch, "compact_at") {
    False -> Ok(extensions)
    True -> {
      use saved <- result.try(patch.section(extensions, "compactAt"))
      use changes <- result.try(patch.section(patch, "compact_at"))
      use windows <- result.try(window_choices(saved, changes))
      Ok(dict.insert(extensions, "compactAt", patch.dynamic_of(windows)))
    }
  })
  Ok(#(
    dict.insert(
      documents,
      "extensions.json",
      patch.dynamic_of(dict.insert(next, "raisedCaps", patch.dynamic_of(raised))),
    ),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

fn ui_candidate(
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(
    patch.fields(patch, [
      "assistant_name", "thinking", "tools", "dismissed_notices", "web_allow",
      "proxy_allow", "live_output", "prometheus",
    ]),
  )
  use _ <- result.try(
    dict.to_list(patch)
    |> list.try_each(fn(field) {
      case field.0 {
        "assistant_name" -> validate_assistant_name(field.1)
        "dismissed_notices" ->
          strings(field.1, 1000, 512) |> result.replace(Nil)
        "web_allow" | "proxy_allow" ->
          strings(field.1, 64, 64) |> result.replace(Nil)
        "live_output" ->
          decode.run(field.1, live_output.decoder())
          |> result.replace(Nil)
          |> result.replace_error(patch.invalid())
        _ ->
          decode.run(field.1, decode.bool)
          |> result.replace(Nil)
          |> result.replace_error(patch.invalid())
      }
    }),
  )
  use picker <- result.try(document(documents, "picker.json"))
  Ok(#(
    dict.insert(
      documents,
      "picker.json",
      patch.dynamic_of(dict.merge(picker, patch)),
    ),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

fn capabilities_candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(
    patch.fields(patch, ["catalog_session_id", "catalog_revision", "choices"]),
  )
  use resolved <- result.try(
    inputs.resolve(patch.dynamic_of(patch))
    |> result.map_error(fn(detail) { #(409, "catalog_changed", detail) }),
  )
  use saved <- result.try(document(documents, "capabilities.json"))
  use global <- result.try(patch.section(saved, "global"))
  use global <- result.try(
    dict.fold(resolved, Ok(global), fn(acc, kind, changes) {
      use global <- result.try(acc)
      merge_capability_changes(global, kind, changes)
    }),
  )
  let updated = dict.insert(saved, "global", patch.dynamic_of(global))
  use _ <- result.try(
    capabilities.validate(patch.dynamic_of(updated))
    |> result.replace_error(patch.unpublished()),
  )
  use _ <- result.try(
    patch.ensure(
      string.code_unit_size(albedo_json.encode(patch.dynamic_of(updated)))
        <= settings_store.capability_bytes,
      #(
        409,
        "settings_capacity",
        "capability preferences exceed their saved byte limit",
      ),
    ),
  )
  Ok(#(
    dict.insert(documents, "capabilities.json", patch.dynamic_of(updated)),
    wire.SettingsApplicationValidationNotApplicable,
  ))
}

fn mcp_candidate(
  inputs: Inputs,
  patch: Object,
  documents: Object,
) -> Result(Candidate, Refusal) {
  use _ <- result.try(
    patch.fields(patch, ["definitions", "validate_connection"]),
  )
  use probe <- result.try(
    decode.run(
      patch.get_or(patch, "validate_connection", dynamic.bool(True)),
      decode.bool,
    )
    |> result.replace_error(patch.invalid()),
  )
  use extensions <- result.try(document(documents, "extensions.json"))
  use mcp <- result.try(patch.section(extensions, "mcp"))
  use creds <- result.try(document(documents, "creds.json"))
  use definitions <- result.try(patch.section(mcp, "servers"))
  use secrets <- result.try(patch.section(creds, "mcp"))
  use changes <- result.try(patch.section(patch, "definitions"))
  use #(definitions, secrets) <- result.try(
    dict.fold(changes, Ok(#(definitions, secrets)), fn(acc, name, change) {
      use #(definitions, secrets) <- result.try(acc)
      apply_mcp_change(inputs, definitions, secrets, name, change)
    }),
  )
  let extensions =
    dict.insert(
      extensions,
      "mcp",
      patch.dynamic_of(dict.insert(
        mcp,
        "servers",
        patch.dynamic_of(definitions),
      )),
    )
  let creds = dict.insert(creds, "mcp", patch.dynamic_of(secrets))
  Ok(
    #(
      documents
        |> dict.insert("extensions.json", patch.dynamic_of(extensions))
        |> dict.insert("creds.json", patch.dynamic_of(creds)),
      case probe {
        True -> wire.SettingsApplicationValidationPassed
        False -> wire.SettingsApplicationValidationSkipped
      },
    ),
  )
}

/// The MCP extension checks server definitions. Without it no server can be
/// saved, while removing one still works.
fn mcp_servers(
  mcp: Option(extension.McpServers),
) -> Result(extension.McpServers, Refusal) {
  case mcp {
    Some(servers) -> Ok(servers)
    None ->
      Error(#(
        503,
        "mcp_unavailable",
        "no installed extension checks MCP servers",
      ))
  }
}

fn window_choices(prior: Object, changes: Object) -> Result(Object, Refusal) {
  dict.fold(changes, Ok(prior), fn(acc, name, value) {
    use windows <- result.try(acc)
    case value == patch.null() {
      True -> Ok(dict.delete(windows, name))
      False -> {
        use _ <- result.try(patch.text(dynamic.string(name), 1, 512))
        use _ <- result.try(patch.counter(value, 1, 100_000_000))
        Ok(dict.insert(windows, name, value))
      }
    }
  })
}

fn boolean_choices(prior: Object, changes: Object) -> Result(Object, Refusal) {
  dict.fold(changes, Ok(prior), fn(acc, name, value) {
    use choices <- result.try(acc)
    case value == patch.null(), decode.run(value, decode.bool) {
      True, _ -> Ok(dict.delete(choices, name))
      False, Ok(_) -> {
        use _ <- result.try(patch.text(dynamic.string(name), 1, 512))
        Ok(dict.insert(choices, name, value))
      }
      False, Error(_) -> Error(patch.invalid())
    }
  })
}

// ---- documents and groups ---------------------------------------------------

/// Every document a group projection reads.
fn documents(home: String) -> Result(Object, Refusal) {
  list.try_map(projected_documents, fn(file) {
    use document <- result.try(load(home, file))
    Ok(#(file, patch.dynamic_of(document)))
  })
  |> result.map(dict.from_list)
}

fn load(home: String, file: String) -> Result(Object, Refusal) {
  settings_store.load(home, file) |> result.replace_error(patch.unpublished())
}

/// A saved document of a candidate. Every candidate holds every document.
fn document(documents: Object, file: String) -> Result(Object, Refusal) {
  dict.get(documents, file)
  |> result.unwrap(patch.empty())
  |> patch.object_or_invalid
}

/// `config.json` with legacy flat profiles named.
fn saved_config(documents: Object) -> Result(Object, Refusal) {
  dict.get(documents, "config.json")
  |> result.unwrap(patch.empty())
  |> profiles.named_config
  |> result.replace_error(patch.unpublished())
}

fn groups(
  home: String,
  documents: Object,
  declarations: List(declared.Declared),
  mcp: Option(extension.McpServers),
  chats: fn(String) -> Bool,
) -> Result(Object, Refusal) {
  use groups <- result.try(
    projected(projection.groups(
      documents,
      declarations,
      mcp,
      chats,
      metrics_settings.status(home),
    )),
  )
  patch.object_or_invalid(groups)
}

fn projected(value: Result(Dynamic, view.Error)) -> Result(Dynamic, Refusal) {
  case value {
    Ok(value) -> Ok(value)
    Error(view.InvalidSection) -> Error(patch.unpublished())
    Error(view.InvalidValue) -> Error(patch.invalid())
  }
}

fn group_value(name: String, groups: Object) -> Result(Dynamic, Refusal) {
  dict.get(groups, name)
  |> result.replace_error(#(400, "invalid_request", "unknown settings group"))
}

fn validator(
  name: String,
  value: Dynamic,
  revisions: Object,
) -> Result(Object, Refusal) {
  use etag <- result.try(group_etag(name, value, revisions))
  Ok(
    dict.from_list([
      #("url", dynamic.string("/settings/" <> name)),
      #("etag", dynamic.string(etag)),
    ]),
  )
}

/// A group's ETag covers its value and its revision counter, which each
/// publication of the group advances.
fn group_etag(
  name: String,
  value: Dynamic,
  revisions: Object,
) -> Result(String, Refusal) {
  use revision <- result.try(
    decode.run(patch.get_or(revisions, name, dynamic.int(0)), decode.int)
    |> result.replace_error(patch.invalid()),
  )
  use _ <- result.try(patch.ensure(revision >= 0, patch.invalid()))
  Ok(
    etag.strong(
      albedo_json.encode(
        patch.dynamic_of(
          dict.from_list([
            #("value", value),
            #("revision", dynamic.int(revision)),
          ]),
        ),
      ),
    ),
  )
}

/// Run `run` under the settings lock. A busy lock or an incomplete recovery
/// is `503 settings_unavailable` with its reason.
fn locked(home: String, run: fn() -> Result(a, Refusal)) -> Result(a, Refusal) {
  settings_store.lock(home, run, fn(failure) {
    Error(#(
      503,
      "settings_unavailable",
      settings_store.reason(failure, busy: "settings store is busy"),
    ))
  })
}

// ---- values -----------------------------------------------------------------

fn strings(
  value: Dynamic,
  max: Int,
  width: Int,
) -> Result(List(String), Refusal) {
  case decode.run(value, decode.list(decode.dynamic)) {
    Ok(items) ->
      case list.length(items) <= max {
        True -> list.try_map(items, patch.text(_, 1, width))
        False -> Error(patch.invalid())
      }
    Error(_) -> Error(patch.invalid())
  }
}

/// A saved profile normalized by its owner, or an invalid candidate.
fn normalized(name: String, profile: Dynamic) -> Result(Object, Refusal) {
  profiles.normalize_profile(name, profile)
  |> result.replace_error(patch.invalid())
}

/// `fields` renamed from patch names to saved names, dropping the rest.
/// The `creds.json` entry holding a profile's key.
fn key_document(key: Dynamic) -> Dynamic {
  patch.dynamic_of(dict.from_list([#("apiKey", key)]))
}

/// An empty string as null, as the saved default profile reads.
fn nonempty(value: Dynamic) -> Dynamic {
  use <- bool.guard(when: value == dynamic.string(""), return: patch.null())
  value
}

/// An object's entries in name order.
fn sorted(fields: Object) -> List(#(String, Dynamic)) {
  dict.to_list(fields)
  |> list.sort(fn(first, second) { string.compare(first.0, second.0) })
}

fn validate_assistant_name(value: Dynamic) -> Result(Nil, Refusal) {
  use name <- result.try(patch.text(value, 0, 320))
  let points = string.to_utf_codepoints(name)
  case
    list.length(points) <= 80
    && list.all(points, fn(cp) {
      let code = string.utf_codepoint_to_int(cp)
      code >= 32 && { code < 127 || code > 159 }
    })
  {
    True -> Ok(Nil)
    False -> Error(patch.invalid())
  }
}

fn merge_capability_changes(
  global: Object,
  kind: String,
  changes: Dict(String, Option(Bool)),
) -> Result(Object, Refusal) {
  use <- bool.guard(when: dict.is_empty(changes), return: Ok(global))
  let changes =
    dict.map_values(changes, fn(_, choice) {
      case choice {
        Some(enabled) -> dynamic.bool(enabled)
        None -> patch.null()
      }
    })
  use prior <- result.try(patch.section(global, kind))
  use choices <- result.try(boolean_choices(prior, changes))
  Ok(dict.insert(global, kind, patch.dynamic_of(choices)))
}

fn apply_mcp_change(
  inputs: Inputs,
  definitions: Object,
  secrets: Object,
  name: String,
  change: Dynamic,
) -> Result(#(Object, Object), Refusal) {
  use <- bool.lazy_guard(when: change == patch.null(), return: fn() {
    Ok(#(dict.delete(definitions, name), dict.delete(secrets, name)))
  })
  use servers <- result.try(mcp_servers(inputs.mcp))
  use #(definition, secret) <- result.try(servers.patch(
    change,
    patch.get_or(definitions, name, patch.empty()),
    patch.get_or(secrets, name, patch.empty()),
  ))
  use _ <- result.try(
    case
      albedo_protect.rescue(fn() {
        servers.validate(
          name,
          patch.dynamic_of(definition),
          patch.dynamic_of(secret),
        )
      })
    {
      Ok(Ok(Nil)) -> Ok(Nil)
      Ok(Error(_)) -> Error(patch.invalid())
      Error(crash) -> Error(mcp_crashed("validate", crash))
    },
  )
  Ok(#(
    dict.insert(definitions, name, patch.dynamic_of(definition)),
    dict.insert(secrets, name, patch.dynamic_of(secret)),
  ))
}

/// Distinct values by Erlang's term order, where `1` and `1.0` are equal.
@external(erlang, "lists", "usort")
fn usort(values: List(Dynamic)) -> List(Dynamic)
