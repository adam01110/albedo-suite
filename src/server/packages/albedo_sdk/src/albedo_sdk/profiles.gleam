//// Provider profile decoding, validation, and named reads shared by the daemon
//// and provider extensions. The settings store owns persistence and locking.

import albedo_model as types
import albedo_sdk/credential_store
import albedo_sdk/settings_documents
import albedo_sdk/settings_store
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/atom
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import gleam/uri

/// Why a provider profile could not be read.
pub type Failure {
  /// No provider configuration is saved.
  NotConfigured
  /// The saved configuration or profile cannot be used.
  InvalidConfig
  /// The active profile is missing.
  ActiveMissing
  /// The profile a session names is missing or unusable.
  SessionMissing
  /// The profile is saved but disabled in the providers menu.
  Disabled
}

/// The sentence shown to the person, which tells them to sign in.
pub fn explain(failure: Failure) -> String {
  case failure {
    NotConfigured -> "provider is not configured; run /login"
    InvalidConfig -> "provider configuration is invalid; run /login"
    ActiveMissing -> "active provider is not configured; run /login"
    SessionMissing -> "session provider is not configured; run /login"
    Disabled -> "provider is disabled; re-enable it in the providers menu"
  }
}

pub type Provider {
  Provider(
    name: String,
    extension: String,
    model: String,
    protocol: types.Protocol,
    effort: Option(String),
    image_edge: Option(Int),
    account_id: Option(String),
    account_ids: Option(List(String)),
    api: Option(String),
    /// The external agent that runs this profile's turns, when it names one.
    agent: Option(Agent),
    /// False when the profile was saved as one that only embeds text or
    /// scores lines. `extension.chats` also asks its extension.
    chat: Bool,
  )
}

/// How a saved profile starts the external agent that runs its turns. It is
/// the profile's `agent` object.
pub type Agent {
  Agent(
    /// The program and its arguments. The first item is the executable, a
    /// path or a name found on `PATH`.
    command: List(String),
    /// Variables added to the agent's environment, sorted by name.
    env: List(#(String, AgentValue)),
    /// The value of the agent's `mode` option. None keeps the agent's own.
    mode: Option(String),
    flavor: AgentFlavor,
    /// The model ids the agent offers, in the saved order. Empty when the
    /// profile lists none.
    models: List(String),
    /// Another saved profile, for model requests made outside a turn.
    fallback: Option(String),
  )
}

/// One value of an agent's environment.
pub type AgentValue {
  /// The value itself. `config.json` is not a secret store, so a secret is a
  /// `FromEnvironment` reference instead.
  Literal(value: String)
  /// The value of the daemon's environment variable `name`, saved as
  /// `{"env": name}`.
  FromEnvironment(name: String)
}

/// Which agent a profile runs, for features only that agent has.
pub type AgentFlavor {
  /// Any agent that speaks the Agent Client Protocol. A profile with no
  /// `flavor` is one.
  GenericAgent
  /// Google's `agy acp`, saved as `"antigravity"`.
  Antigravity
  /// `omp acp`, saved as `"omp"`.
  OhMyPi
}

/// The name `flavor` is saved under, None for an agent of no flavor.
pub fn agent_flavor_name(flavor: AgentFlavor) -> Option(String) {
  case flavor {
    GenericAgent -> None
    Antigravity -> Some("antigravity")
    OhMyPi -> Some("omp")
  }
}

/// Each saved profile decodes on its own, so one malformed entry makes only
/// that profile unusable.
type Configuration {
  Configuration(
    active: String,
    providers: Dict(String, Result(Provider, Failure)),
  )
}

/// Read the active provider profile. Missing configuration, a missing active
/// profile, or malformed required fields return an error directing the user
/// to sign in. This does not resolve or renew credentials.
pub fn active(home: String) -> Result(Provider, Failure) {
  use config <- result.try(load(home))
  configured(config, config.active)
}

/// Read one named profile. Missing or unusable entries return a session
/// provider error and disabled ones say so. Configuration read failures
/// retain their own diagnostic.
pub fn named(home: String, name: String) -> Result(Provider, Failure) {
  use config <- result.try(load(home))
  configured(config, name)
  |> result.map_error(fn(failure) {
    case failure {
      Disabled -> Disabled
      _ -> SessionMissing
    }
  })
}

/// Every valid saved profile, by name.
pub fn providers(home: String) -> Result(List(Provider), Failure) {
  profiles(home) |> result.map(result.values)
}

/// Every saved profile by name: usable, or the profile name and why not.
pub fn profiles(
  home: String,
) -> Result(List(Result(Provider, #(String, Failure))), Failure) {
  use config <- result.map(load(home))
  listed(config)
}

/// Decode the profile listing and retain its raw settings from the same read.
pub fn profiles_with_settings(
  home: String,
) -> Result(
  #(List(Result(Provider, #(String, Failure))), Dict(String, Dynamic)),
  Failure,
) {
  use raw <- result.try(read_for_listing(home))
  use config <- result.map(
    decode.run(raw, configuration_decoder())
    |> result.replace_error(InvalidConfig),
  )
  let settings =
    decode.run(
      raw,
      decode.at(["providers"], decode.dict(decode.string, decode.dynamic)),
    )
    |> result.unwrap(dict.from_list([#("default", raw)]))
  #(listed(config), settings)
}

fn listed(config: Configuration) -> List(Result(Provider, #(String, Failure))) {
  config.providers
  |> dict.keys
  |> list.sort(string.compare)
  |> list.map(fn(name) {
    configured(config, name) |> result.map_error(fn(error) { #(name, error) })
  })
}

// A migrated flat config remains "default" even if login selected a new provider.
/// Read the default profile when present, otherwise the active profile.
/// This preserves the meaning of sessions created with a legacy flat config.
pub fn legacy(home: String) -> Result(Provider, Failure) {
  use config <- result.try(load(home))
  case dict.has_key(config.providers, "default") {
    True -> configured(config, "default")
    False -> configured(config, config.active)
  }
}

fn configured(
  config: Configuration,
  name: String,
) -> Result(Provider, Failure) {
  use provider <- result.try(
    dict.get(config.providers, name)
    |> result.replace_error(ActiveMissing),
  )
  use provider <- result.try(provider)
  case
    string.trim(name) == ""
    || string.trim(provider.extension) == ""
    || string.trim(provider.model) == ""
    || falls_back_to_itself(name, provider.agent)
  {
    True -> Error(InvalidConfig)
    False -> Ok(Provider(..provider, name: name))
  }
}

fn load(home: String) -> Result(Configuration, Failure) {
  use raw <- result.try(read_for_listing(home))
  decode.run(raw, configuration_decoder())
  |> result.replace_error(InvalidConfig)
}

fn read_for_listing(home: String) -> Result(Dynamic, Failure) {
  read_config(home)
  |> result.map_error(fn(error) {
    case error {
      Missing -> NotConfigured
      Invalid -> InvalidConfig
    }
  })
}

/// Decode and validate an already read saved profile.
pub fn decode_saved(
  name: String,
  settings: Dynamic,
) -> Result(Provider, Failure) {
  configured(
    Configuration(name, dict.from_list([#(name, saved_provider(settings))])),
    name,
  )
}

fn configuration_decoder() -> decode.Decoder(Configuration) {
  decode.one_of(named_decoder(), or: [legacy_decoder()])
}

fn named_decoder() -> decode.Decoder(Configuration) {
  use active <- decode.optional_field("active", "", decode.string)
  use providers <- decode.field(
    "providers",
    decode.dict(decode.string, decode.dynamic |> decode.map(saved_provider)),
  )
  decode.success(Configuration(active, providers))
}

/// A missing `enabled` means enabled; a disabled profile stays saved.
fn saved_provider(value: Dynamic) -> Result(Provider, Failure) {
  use enabled <- result.try(
    decode.run(value, {
      use enabled <- decode.optional_field("enabled", True, decode.bool)
      decode.success(enabled)
    })
    |> result.replace_error(InvalidConfig),
  )
  case enabled {
    False -> Error(Disabled)
    True ->
      decode.run(value, provider_decoder())
      |> result.replace_error(InvalidConfig)
  }
}

fn legacy_decoder() -> decode.Decoder(Configuration) {
  provider_decoder()
  |> decode.map(fn(provider) {
    Configuration("default", dict.from_list([#("default", Ok(provider))]))
  })
}

fn provider_decoder() -> decode.Decoder(Provider) {
  use provider_extension <- decode.optional_field(
    "extension",
    "openai",
    decode.string,
  )
  use model <- decode.field("model", decode.string)
  use protocol <- decode.field("protocol", types.protocol_decoder())
  use effort <- decode.optional_field(
    "effort",
    None,
    decode.optional(decode.string),
  )
  use image_edge <- decode.optional_field(
    "imageEdge",
    None,
    decode.optional(decode.int),
  )
  use account_id <- decode.optional_field(
    "accountId",
    None,
    decode.optional(decode.string),
  )
  use account_ids <- decode.optional_field(
    "accountIds",
    None,
    decode.optional(decode.list(decode.string)),
  )
  use api <- decode.optional_field(
    "api",
    None,
    decode.string |> decode.map(Some),
  )
  use agent <- decode.optional_field(
    "agent",
    None,
    decode.optional(agent_decoder()),
  )
  use chat <- decode.optional_field("chat", True, decode.bool)
  let provider =
    Provider(
      "",
      provider_extension,
      model,
      protocol,
      effort,
      image_edge,
      account_id,
      account_ids,
      api,
      agent,
      chat,
    )
  case valid_api(provider_extension, api) {
    False -> decode.failure(provider, "Bedrock API mode messages or converse")
    True -> decode.success(provider)
  }
}

/// Decode one provider's extension-owned settings without exposing credentials
/// through the generic configuration type.
pub fn settings(
  home: String,
  name: String,
  decoder: decode.Decoder(a),
) -> Result(a, String) {
  use providers <- result.try(raw_providers(home))
  use value <- result.try(
    dict.get(providers, name) |> result.replace_error(explain(NotConfigured)),
  )
  decode.run(value, decoder)
  |> result.replace_error(explain(InvalidConfig))
}

/// `settings` for every saved profile from one read of the file, by name;
/// `Error(Nil)` for a profile `decoder` rejects.
pub fn every_settings(
  home: String,
  decoder: decode.Decoder(a),
) -> Result(Dict(String, Result(a, Nil)), String) {
  use providers <- result.map(raw_providers(home))
  dict.map_values(providers, fn(_, value) {
    decode.run(value, decoder) |> result.replace_error(Nil)
  })
}

/// Each saved profile's raw settings by name; a legacy flat file is the one
/// profile "default".
fn raw_providers(home: String) -> Result(Dict(String, Dynamic), String) {
  use raw <- result.try(
    read_config(home)
    |> result.map_error(fn(error) {
      explain(case error {
        Missing -> NotConfigured
        Invalid -> InvalidConfig
      })
    }),
  )
  use root <- result.try(
    decode.run(raw, decode.dict(decode.string, decode.dynamic))
    |> result.replace_error(explain(InvalidConfig)),
  )
  case dict.get(root, "providers") {
    Ok(providers) ->
      decode.run(providers, decode.dict(decode.string, decode.dynamic))
      |> result.replace_error(explain(InvalidConfig))
    Error(_) -> Ok(dict.from_list([#("default", raw)]))
  }
}

/// Validate saved configuration, select an existing profile, and update its
/// default model under the settings lock. Unrelated fields survive.
/// The caller is responsible for choosing a model supported by that profile.
pub fn select_default(
  home: String,
  provider: String,
  model: String,
) -> Result(Nil, String) {
  use <- settings_store.with_lock(home)
  use document <- result.try(settings_documents.read(home, "config.json"))
  use config <- result.try(validate_saved_config(document))
  use profiles <- result.try(settings_store.section(config, "providers"))
  use selected_raw <- result.try(
    dict.get(profiles, provider)
    |> result.replace_error(explain(ActiveMissing)),
  )
  use selected <- result.try(
    decode.run(selected_raw, decode.dict(decode.string, decode.dynamic))
    |> result.replace_error(explain(InvalidConfig)),
  )
  let selected =
    dict.insert(selected, "model", settings_store.to_dynamic(model))
  let config =
    config
    |> dict.insert("active", settings_store.to_dynamic(provider))
    |> dict.insert(
      "providers",
      settings_store.to_dynamic(dict.insert(
        profiles,
        provider,
        settings_store.to_dynamic(selected),
      )),
    )
  settings_documents.commit_group(
    home,
    dict.from_list([#("config.json", settings_store.to_dynamic(config))]),
  )
}

type ConfigFile {
  Missing
  Invalid
}

/// Saved config.json for profile reads: invalid when it does not parse,
/// missing otherwise.
fn read_config(home: String) -> Result(Dynamic, ConfigFile) {
  case credential_store.config(home) {
    Ok(config) ->
      case dict.size(config) {
        0 -> Error(Missing)
        _ -> Ok(credential_store.to_dynamic(config))
      }
    Error(reason) ->
      case reason == atom.create("invalid") {
        True -> Error(Invalid)
        False -> Error(Missing)
      }
  }
}

/// Validate profiles at the daemon boundary without reporting secret values.
pub fn validate_profile(
  name: String,
  profile: Dynamic,
) -> Result(SavedProfile, String) {
  let invalid =
    "invalid provider name, model, protocol, endpoint, API mode, API key, or agent"
  use profile <- result.try(
    decode.run(profile, saved_profile_decoder())
    |> result.replace_error(invalid),
  )
  use <- bool.guard(
    when: falls_back_to_itself(name, profile.agent),
    return: Error(invalid),
  )
  let model = string.trim(profile.model)
  let endpoint = string.trim(profile.endpoint)
  let key_valid = case profile.api_key {
    None -> True
    Some(key) -> valid_api_key(key)
  }
  case
    valid_provider_name(name)
    && string.code_unit_size(model) > 0
    && string.code_unit_size(model) <= 512
    && !has_control_characters(model, including_space: False)
    && profile.extension != ""
    && valid_api(profile.extension, profile.api)
    && valid_endpoint(endpoint, profile.extension)
    && key_valid
  {
    False -> Error(invalid)
    True -> {
      Ok(
        SavedProfile(
          ..profile,
          endpoint: trim_endpoint_slashes(endpoint),
          model: model,
        ),
      )
    }
  }
}

pub type SavedProfile {
  SavedProfile(
    extension: String,
    endpoint: String,
    model: String,
    protocol: types.Protocol,
    api_key: Option(String),
    account_id: Option(String),
    account_ids: Option(List(String)),
    api: Option(String),
    agent: Option(Agent),
    chat: Bool,
  )
}

/// The native publisher keeps raw documents so unrelated fields survive edits.
pub fn named_config(config: Dynamic) -> Result(Dict(String, Dynamic), String) {
  use fields <- result.try(
    decode.run(config, decode.dict(decode.string, decode.dynamic))
    |> result.replace_error("invalid settings section"),
  )
  case dict.get(fields, "providers") {
    Ok(providers) -> {
      use _ <- result.try(
        decode.run(providers, decode.dict(decode.string, decode.dynamic))
        |> result.replace_error("invalid settings section"),
      )
      Ok(fields)
    }
    Error(_) ->
      case dict.size(dict.delete(fields, "accountsVersion")) {
        0 -> Ok(dict.insert(fields, "providers", dynamic.properties([])))
        _ ->
          Ok(
            fields
            |> dict.delete("apiKey")
            |> dict.insert("active", dynamic.string("default"))
            |> dict.insert(
              "providers",
              dynamic.properties([
                #(dynamic.string("default"), config),
              ]),
            ),
          )
      }
  }
}

/// Validate one saved profile and return its normalized supported fields.
/// This projection trims model and endpoint text and drops unrelated fields.
/// It is not an overlay that preserves unknown configuration keys.
pub fn normalize_profile(
  name: String,
  saved: Dynamic,
) -> Result(Dict(String, Dynamic), String) {
  use profile <- result.map(validate_profile(name, saved))
  let fields =
    dict.from_list([
      #("extension", dynamic.string(profile.extension)),
      #("baseUrl", dynamic.string(profile.endpoint)),
      #("model", dynamic.string(profile.model)),
      #("protocol", dynamic.string(types.protocol_name(profile.protocol))),
    ])
  let fields = case profile.account_id {
    None -> fields
    Some(id) -> dict.insert(fields, "accountId", dynamic.string(id))
  }
  let fields = case profile.account_ids {
    None -> fields
    Some(ids) ->
      dict.insert(
        fields,
        "accountIds",
        dynamic.list(list.map(ids, dynamic.string)),
      )
  }
  let fields = case profile.api {
    None -> fields
    Some(api) -> dict.insert(fields, "api", dynamic.string(api))
  }
  let fields = case profile.agent {
    None -> fields
    Some(agent) -> dict.insert(fields, "agent", saved_agent(agent))
  }
  case profile.api_key {
    None -> fields
    Some(key) -> dict.insert(fields, "apiKey", dynamic.string(key))
  }
}

/// Convert a legacy flat configuration to named profiles and validate every
/// profile. Return the named raw document, retaining unrelated fields.
/// Invalid profiles return a diagnostic without credential values.
pub fn validate_saved_config(
  config: Dynamic,
) -> Result(Dict(String, Dynamic), String) {
  use named <- result.try(named_config(config))
  use providers <- result.try(
    dict.get(named, "providers")
    |> result.replace_error("invalid settings section"),
  )
  use profiles <- result.try(
    decode.run(providers, decode.dict(decode.string, decode.dynamic))
    |> result.replace_error("invalid settings section"),
  )
  use _ <- result.try(
    list.try_each(dict.to_list(profiles), fn(entry) {
      validate_profile(entry.0, entry.1)
      |> result.map(fn(_) { Nil })
      |> result.replace_error("invalid config.json provider profile")
    }),
  )
  Ok(named)
}

/// The extension of a saved profile with no `extension` field. Profiles saved
/// before the field existed were OpenAI-compatible profiles. Read a profile's
/// extension with this default rather than naming the extension again.
pub fn default_extension() -> String {
  "openai"
}

fn saved_profile_decoder() -> decode.Decoder(SavedProfile) {
  use extension <- decode.optional_field(
    "extension",
    default_extension(),
    decode.string,
  )
  use endpoint <- decode.optional_field("baseUrl", "", decode.string)
  use model <- decode.field("model", decode.string)
  use protocol <- decode.field("protocol", types.protocol_decoder())
  use api_key <- decode.optional_field(
    "apiKey",
    None,
    decode.string |> decode.map(Some),
  )
  use account_id <- decode.optional_field(
    "accountId",
    None,
    decode.optional(decode.string),
  )
  use account_ids <- decode.optional_field(
    "accountIds",
    None,
    decode.optional(decode.list(decode.string)),
  )
  use api <- decode.optional_field(
    "api",
    None,
    decode.string |> decode.map(Some),
  )
  use agent <- decode.optional_field(
    "agent",
    None,
    decode.optional(agent_decoder()),
  )
  use chat <- decode.optional_field("chat", True, decode.bool)
  decode.success(SavedProfile(
    extension,
    endpoint,
    model,
    protocol,
    api_key,
    account_id,
    account_ids,
    api,
    agent,
    chat,
  ))
}

/// The fields an `agent` object may hold. Another field is refused, so a
/// misspelt one is not silently ignored.
const agent_fields = ["command", "env", "mode", "flavor", "models", "fallback"]

/// The most items an agent's `command`, `env` or `models` may hold.
const agent_items = 256

/// The longest command item or environment value, in bytes.
const agent_text_bytes = 4096

fn agent_decoder() -> decode.Decoder(Agent) {
  use fields <- decode.then(decode.dict(decode.string, decode.dynamic))
  case list.all(dict.keys(fields), list.contains(agent_fields, _)) {
    True -> known_agent_decoder()
    False ->
      decode.failure(
        Agent([], [], None, GenericAgent, [], None),
        "agent fields",
      )
  }
}

fn known_agent_decoder() -> decode.Decoder(Agent) {
  use command <- decode.field("command", decode.list(decode.string))
  use env <- decode.optional_field(
    "env",
    dict.new(),
    decode.dict(decode.string, agent_value_decoder()),
  )
  use mode <- decode.optional_field(
    "mode",
    None,
    decode.optional(decode.string),
  )
  use flavor <- decode.optional_field(
    "flavor",
    GenericAgent,
    agent_flavor_decoder(),
  )
  use models <- decode.optional_field("models", [], decode.list(decode.string))
  use fallback <- decode.optional_field(
    "fallback",
    None,
    decode.optional(decode.string),
  )
  let env =
    dict.to_list(env)
    |> list.sort(fn(a, b) { string.compare(a.0, b.0) })
  let agent = Agent(command, env, mode, flavor, list.unique(models), fallback)
  case valid_agent(agent) {
    True -> decode.success(agent)
    False -> decode.failure(agent, "agent")
  }
}

fn agent_value_decoder() -> decode.Decoder(AgentValue) {
  decode.one_of(decode.map(decode.string, Literal), [
    {
      use reference <- decode.then(decode.dict(decode.string, decode.string))
      case dict.to_list(reference) {
        [#("env", name)] -> decode.success(FromEnvironment(name))
        _ -> decode.failure(FromEnvironment(""), "environment reference")
      }
    },
  ])
}

fn agent_flavor_decoder() -> decode.Decoder(AgentFlavor) {
  use flavor <- decode.then(decode.string)
  case flavor {
    "antigravity" -> decode.success(Antigravity)
    "omp" -> decode.success(OhMyPi)
    _ -> decode.failure(GenericAgent, "agent flavor")
  }
}

/// Whether an agent's fields are ones a launch can use. The profile's own
/// name is not known here: see `falls_back_to_itself`.
fn valid_agent(agent: Agent) -> Bool {
  valid_agent_command(agent.command)
  && valid_agent_environment(agent.env)
  && absent_or(agent.mode, valid_agent_name)
  && list.length(agent.models) <= agent_items
  && list.all(agent.models, valid_agent_name)
  && absent_or(agent.fallback, valid_provider_name)
}

fn absent_or(value: Option(String), valid: fn(String) -> Bool) -> Bool {
  option.map(value, valid) |> option.unwrap(True)
}

fn valid_agent_command(command: List(String)) -> Bool {
  case command {
    [] -> False
    [executable, ..] ->
      string.trim(executable) != ""
      && list.length(command) <= agent_items
      && list.all(command, valid_agent_text)
  }
}

fn valid_agent_environment(env: List(#(String, AgentValue))) -> Bool {
  list.length(env) <= agent_items
  && list.all(env, fn(entry) {
    valid_variable_name(entry.0)
    && case entry.1 {
      Literal(value) -> valid_agent_text(value)
      FromEnvironment(name) -> valid_variable_name(name)
    }
  })
}

/// Whether `value` can be a command item or an environment value.
fn valid_agent_text(value: String) -> Bool {
  string.code_unit_size(value) <= agent_text_bytes
  && !string.contains(value, "\u{0}")
}

/// Whether `name` can be a mode or a model id: trimmed, up to 512 bytes, and
/// free of control characters, as a profile's `model` is.
fn valid_agent_name(name: String) -> Bool {
  name != ""
  && string.trim(name) == name
  && string.code_unit_size(name) <= 512
  && !has_control_characters(name, including_space: False)
}

/// Whether `name` is an environment variable's name: ASCII letters, digits
/// and underscores, not starting with a digit.
fn valid_variable_name(name: String) -> Bool {
  case string.to_utf_codepoints(name) {
    [] -> False
    [first, ..rest] -> {
      let first = string.utf_codepoint_to_int(first)
      { ascii_alphanumeric(first) && first > 57 || first == 95 }
      && string.code_unit_size(name) <= 256
      && list.all(rest, fn(codepoint) {
        let value = string.utf_codepoint_to_int(codepoint)
        ascii_alphanumeric(value) || value == 95
      })
    }
  }
}

/// Whether the profile named `name` names itself as its agent's fallback.
fn falls_back_to_itself(name: String, agent: Option(Agent)) -> Bool {
  case agent {
    Some(Agent(fallback: Some(fallback), ..)) -> fallback == name
    _ -> False
  }
}

/// An agent as `config.json` saves it, absent fields left out.
fn saved_agent(agent: Agent) -> Dynamic {
  let optional = fn(fields, name, value) {
    case value {
      None -> fields
      Some(value) -> [#(dynamic.string(name), dynamic.string(value)), ..fields]
    }
  }
  let fields = [
    #(
      dynamic.string("command"),
      dynamic.list(list.map(agent.command, dynamic.string)),
    ),
  ]
  let fields = case agent.env {
    [] -> fields
    env -> [
      #(
        dynamic.string("env"),
        dynamic.properties(
          list.map(env, fn(entry) {
            #(dynamic.string(entry.0), case entry.1 {
              Literal(value) -> dynamic.string(value)
              FromEnvironment(name) ->
                dynamic.properties([
                  #(dynamic.string("env"), dynamic.string(name)),
                ])
            })
          }),
        ),
      ),
      ..fields
    ]
  }
  let fields = optional(fields, "mode", agent.mode)
  let fields = optional(fields, "flavor", agent_flavor_name(agent.flavor))
  let fields = case agent.models {
    [] -> fields
    models -> [
      #(
        dynamic.string("models"),
        dynamic.list(list.map(models, dynamic.string)),
      ),
      ..fields
    ]
  }
  dynamic.properties(optional(fields, "fallback", agent.fallback))
}

fn valid_api(extension: String, api: Option(String)) -> Bool {
  case extension, api {
    "bedrock", Some("messages") | "bedrock", Some("converse") -> True
    "bedrock", Some(_) -> False
    _, _ -> True
  }
}

fn valid_provider_name(name: String) -> Bool {
  case string.to_utf_codepoints(name) {
    [] -> False
    [first, ..rest] ->
      string.code_unit_size(name) <= 64
      && ascii_alphanumeric(string.utf_codepoint_to_int(first))
      && list.all(rest, fn(codepoint) {
        let value = string.utf_codepoint_to_int(codepoint)
        ascii_alphanumeric(value) || value == 46 || value == 95 || value == 45
      })
  }
}

fn ascii_alphanumeric(value: Int) -> Bool {
  value >= 48
  && value <= 57
  || value >= 65
  && value <= 90
  || value >= 97
  && value <= 122
}

fn has_control_characters(
  value: String,
  including_space include_space: Bool,
) -> Bool {
  value
  |> string.to_utf_codepoints
  |> list.any(fn(codepoint) {
    let value = string.utf_codepoint_to_int(codepoint)
    value < 32 || value == 127 || include_space && value == 32
  })
}

/// Whether a key account's endpoint is one a profile could send to: an http or
/// https URL with a host and no credentials, query or fragment.
pub fn valid_key_endpoint(endpoint: String) -> Bool {
  valid_endpoint(string.trim(endpoint), "openai")
}

/// Whether an API key holds no spaces or control characters.
pub fn valid_api_key(key: String) -> Bool {
  !has_control_characters(key, including_space: True)
}

fn valid_endpoint(endpoint: String, extension: String) -> Bool {
  case endpoint {
    "" -> extension != "openai" && extension != "anthropic-api"
    _ -> {
      // uri.parse lowercases the scheme; saved profiles require its original
      // spelling to be http or https, as the previous validator did.
      let scheme_valid =
        string.starts_with(endpoint, "http:")
        || string.starts_with(endpoint, "https:")
      case uri.parse(endpoint) {
        Ok(parsed) ->
          scheme_valid
          && parsed.host != None
          && parsed.host != Some("")
          && parsed.userinfo == None
          && parsed.query == None
          && parsed.fragment == None
        Error(_) -> False
      }
    }
  }
}

fn trim_endpoint_slashes(endpoint: String) -> String {
  use <- bool.guard(when: !string.ends_with(endpoint, "/"), return: endpoint)
  trim_endpoint_slashes(string.remove_suffix(endpoint, "/"))
}
