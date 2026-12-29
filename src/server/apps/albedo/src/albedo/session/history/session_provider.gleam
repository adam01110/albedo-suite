//// Provider selection, reasoning effort, and on-demand upstream binding.

import albedo_sdk/session_info

import albedo/agent/acp_client/enquiry
import albedo/agent/acp_client/offers
import albedo/agent/acp_client/sign_in
import albedo/agent/acp_client/wire
import albedo/assembly/composition/selection
import albedo/platform/refusal.{type Refusal}
import albedo/records/storage/sessions/agent_conversations
import albedo/records/storage/sessions/session_configuration
import albedo/runtime
import albedo/session/history/session_history
import albedo/session/session_state
import albedo_env/log
import albedo_model as albedo_types
import albedo_process/within
import albedo_sdk/extension
import albedo_sdk/profiles as configuration
import albedo_wire/sessions as wire_sessions
import gleam/dict
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option
import gleam/result
import gleam/string

pub fn configured_client(
  state: session_state.State(message),
) -> Result(#(session_state.State(message), extension.Upstream), String) {
  use #(state, provider) <- result.try(case state.info.provider {
    "" -> {
      use provider <- result.try(
        configuration.legacy(state.home)
        |> result.map_error(configuration.explain),
      )
      use state <- result.map(session_history.assign_provider(
        state,
        provider.name,
      ))
      #(state, provider)
    }
    name -> {
      use provider <- result.map(
        configuration.named(state.home, name)
        |> result.map_error(configuration.explain),
      )
      #(state, provider)
    }
  })
  use route <- result.map(route_through(
    state.host,
    state.home,
    state.info,
    provider,
    state.info.effort,
  ))
  #(state, route.upstream)
}

/// Where a session's own model requests go: the saved profile they go
/// through and are recorded under, with its model and protocol.
pub type Route {
  Route(
    profile: String,
    model: String,
    protocol: albedo_types.Protocol,
    upstream: extension.Upstream,
  )
}

/// The route of the requests `info`'s session makes outside its turns, such
/// as a title or a side question, with reasoning `effort`. It is the
/// session's own profile and model, except for a profile whose turns an
/// agent runs: that one's requests go to the fallback profile it names,
/// with the fallback's model, and to an upstream that refuses each request
/// when it names none.
pub fn route(
  host: runtime.Runtime,
  home: String,
  info: session_info.Info,
  effort: option.Option(String),
) -> Result(Route, String) {
  use profile <- result.try(
    case info.provider {
      "" -> configuration.legacy(home)
      name -> configuration.named(home, name)
    }
    |> result.map_error(configuration.explain),
  )
  route_through(host, home, info, profile, effort)
}

fn route_through(
  host: runtime.Runtime,
  home: String,
  info: session_info.Info,
  profile: configuration.Provider,
  effort: option.Option(String),
) -> Result(Route, String) {
  use fallback <- result.try(case agent_run(host, info.id, profile) {
    True -> agent_fallback(host, home, profile)
    False -> Ok(option.None)
  })
  case fallback {
    option.None ->
      runtime.upstream(
        host,
        info.id,
        home,
        profile.name,
        profile.extension,
        info.model,
        info.protocol,
        effort,
        info.tier,
        info.fast,
        info.cyber_access,
      )
      |> result.map(Route(profile.name, info.model, info.protocol, _))
    // The fallback is asked as its own profile saves it; the session's
    // effort, fast mode and access are the agent's to honour.
    option.Some(other) ->
      runtime.upstream(
        host,
        info.id,
        home,
        other.name,
        other.extension,
        other.model,
        other.protocol,
        option.then(effort, fn(_) { other.effort }),
        option.None,
        False,
        option.None,
      )
      |> result.map(Route(other.name, other.model, other.protocol, _))
  }
  |> result.map_error(runtime.upstream_error_text)
}

/// Whether an external agent runs the turns of `session` on `profile`: its
/// extension launches one and the session enables it. A launch that cannot
/// be resolved still makes the profile an agent's.
fn agent_run(
  host: runtime.Runtime,
  session: String,
  profile: configuration.Provider,
) -> Bool {
  runtime.agent_launch(host, session, profile) != Ok(option.None)
}

/// Whether an external agent runs the turns of `info`'s session. A session
/// whose profile cannot be read has none.
pub fn runs_agent(
  host: runtime.Runtime,
  home: String,
  info: session_info.Info,
) -> Bool {
  case info.provider {
    "" -> configuration.legacy(home)
    name -> configuration.named(home, name)
  }
  |> result.map(agent_run(host, info.id, _))
  |> result.unwrap(False)
}

/// Whether a switch of `info`'s session to the profile `to` would hand its
/// turns to an external agent it is not on now: `to` is another profile,
/// and an agent runs it. A turn stays with whoever began it, so such a
/// switch waits for the turn's end.
pub fn starts_agent(
  host: runtime.Runtime,
  home: String,
  info: session_info.Info,
  to: String,
) -> Bool {
  to != info.provider
  && {
    configuration.named(home, to)
    |> result.map(agent_run(host, info.id, _))
    |> result.unwrap(False)
  }
}

/// What the agent of `profile` offers, as it last reported it: when a
/// conversation opened on the profile, or when it was asked
/// (`enquiry.ask`). Until it has reported, the ids the profile's
/// `agent.models` lists. None for a profile no installed extension runs
/// through an agent. This starts no agent, so it answers at once.
pub fn agent_offers(
  host: runtime.Runtime,
  home: String,
  profile: configuration.Provider,
) -> option.Option(offers.Offers) {
  use agent <- option.then(profile.agent)
  use _ <- option.map(extension.agent_launch(
    runtime.installed(host),
    profile.extension,
  ))
  offers.read(home, profile.name, agent.command)
  |> option.lazy_unwrap(fn() { written(agent) })
}

/// The models a profile's `agent.models` lists by hand, with no levels.
fn written(agent: configuration.Agent) -> offers.Offers {
  offers.Offers(
    command: agent.command,
    models: list.map(agent.models, fn(id) { wire.Choice(id, id) }),
    levels: dict.new(),
  )
}

/// How long a model picker waits for an agent to say what it offers.
const ask_wait_ms = 20_000

/// `agent_offers` for a model picker, which asks the agent when nothing it
/// reported is kept: a profile written by hand, or one whose command
/// changed. The agent is not asked to sign anyone in, since a read must not
/// open a browser. An agent that cannot be asked, does not answer in
/// `ask_wait_ms` or wants a sign-in leaves the ids `agent.models` lists.
pub fn asked_agent_offers(
  host: runtime.Runtime,
  home: String,
  profile: configuration.Provider,
) -> option.Option(offers.Offers) {
  use agent <- option.then(profile.agent)
  use launch <- option.map(extension.agent_launch(
    runtime.installed(host),
    profile.extension,
  ))
  use <- option.lazy_unwrap(offers.read(home, profile.name, agent.command))
  case ask_agent(host, home, profile, agent, launch) {
    Ok(offers.Offers(models: [], ..)) -> written(agent)
    Ok(told) -> told
    Error(why) -> {
      log.warning("profile " <> profile.name <> "'s agent: " <> why)
      written(agent)
    }
  }
}

/// Asks the agent of every saved agent profile what it offers and keeps the
/// answer, so a picker stops listing what an agent reported before it gained
/// or dropped a model. Returns one outcome per agent profile; a failed one
/// keeps the profile's previous record.
pub fn reask_agents(
  host: runtime.Runtime,
  home: String,
) -> List(#(String, Result(Nil, String))) {
  configuration.providers(home)
  |> result.unwrap([])
  |> list.filter_map(fn(profile) {
    use agent <- result.try(option.to_result(profile.agent, Nil))
    use launch <- result.map(option.to_result(
      extension.agent_launch(runtime.installed(host), profile.extension),
      Nil,
    ))
    #(
      "agent " <> profile.name,
      ask_agent(host, home, profile, agent, launch) |> result.replace(Nil),
    )
  })
}

/// What the agent of `profile` offers, asked of it now within `ask_wait_ms`
/// and recorded by `enquiry.ask`. The agent is not asked to sign anyone in.
fn ask_agent(
  host: runtime.Runtime,
  home: String,
  profile: configuration.Provider,
  agent: configuration.Agent,
  launch: fn(configuration.Provider) -> Result(extension.AgentLaunch, String),
) -> Result(offers.Offers, String) {
  let asked =
    within.run(ask_wait_ms, fn() {
      use launch <- result.try(launch(profile))
      enquiry.ask(
        home,
        runtime.ledger(host),
        enquiry.Agent(profile.name, agent.command, launch),
        sign_in.ByHand(sign_in.advice(agent.flavor)),
      )
    })
  case asked {
    Ok(told) ->
      result.map_error(told, fn(why) { "not asked its models: " <> why })
    Error(Nil) -> Error("did not say what it offers in time")
  }
}

/// The external agent that runs a session's turns, as its profile names it.
pub type AgentChoice {
  AgentChoice(
    /// The profile's command as it is saved, which names the agent among
    /// those a profile has had (`offers`).
    command: List(String),
    /// The path of the agent's program.
    executable: String,
    arguments: List(String),
    /// Variables added to the agent's environment.
    environment: List(#(String, String)),
    /// The value of the agent's `mode` option. None keeps the agent's own.
    mode: option.Option(String),
    flavor: configuration.AgentFlavor,
    /// The session's model, the value of the agent's `model` option.
    model: String,
    /// The session's effort, one the profile accepts. Its
    /// `albedo_types.effort_name` is the value of the agent's
    /// `thought_level` option. None keeps the agent's own.
    effort: option.Option(albedo_types.Effort),
    /// The profile for model requests made outside a turn, when the agent's
    /// profile names one.
    fallback: option.Option(configuration.Provider),
  )
}

/// The agent that runs the turns of `info`'s session. `Ok(None)` when its
/// profile is an ordinary provider's, or names an agent extension the
/// session does not enable. An error names what the profile lacks: its agent
/// command, the program, an environment variable, or a usable fallback.
pub fn configured_agent(
  host: runtime.Runtime,
  home: String,
  info: session_info.Info,
) -> Result(option.Option(AgentChoice), String) {
  use profile <- result.try(
    case info.provider {
      "" -> configuration.legacy(home)
      name -> configuration.named(home, name)
    }
    |> result.map_error(configuration.explain),
  )
  use launch <- result.try(runtime.agent_launch(host, info.id, profile))
  case launch {
    option.None -> Ok(option.None)
    option.Some(launch) -> {
      use fallback <- result.try(agent_fallback(host, home, profile))
      let accepted =
        runtime.profile_efforts(
          host,
          home,
          profile.name,
          profile.extension,
          info.model,
        )
      // An agent's default level is its own, whatever a catalog says of a
      // model another provider serves under the same id.
      use effort <- result.map(
        runtime.decide_effort(
          info.effort,
          profile.effort,
          fn() { accepted },
          fn() { option.None },
          profile.extension,
        )
        |> result.map_error(runtime.effort_error_text),
      )
      option.Some(AgentChoice(
        command: option.map(profile.agent, fn(agent) { agent.command })
          |> option.unwrap([]),
        executable: launch.executable,
        arguments: launch.arguments,
        environment: launch.environment,
        mode: launch.mode,
        flavor: launch.flavor,
        model: info.model,
        effort: option.then(effort, albedo_types.nearest_effort(_, accepted)),
        fallback:,
      ))
    }
  }
}

/// The profile an agent profile falls back to: a usable saved profile whose
/// extension runs no agent.
fn agent_fallback(
  host: runtime.Runtime,
  home: String,
  profile: configuration.Provider,
) -> Result(option.Option(configuration.Provider), String) {
  case option.then(profile.agent, fn(agent) { agent.fallback }) {
    option.None -> Ok(option.None)
    option.Some(name) -> {
      let unusable = fn(why) {
        "profile "
        <> profile.name
        <> " falls back to profile "
        <> name
        <> ", which "
        <> why
      }
      use fallback <- result.try(
        configuration.named(home, name)
        |> result.replace_error(unusable("is not a usable saved profile")),
      )
      case extension.agent_launch(runtime.installed(host), fallback.extension) {
        option.None -> Ok(option.Some(fallback))
        option.Some(_) ->
          Error(unusable(
            "runs an agent itself. A fallback is an ordinary provider profile",
          ))
      }
    }
  }
}

/// The endpoint a profile is configured with, if any.
pub fn profile_endpoint(
  home: String,
  provider: String,
) -> option.Option(String) {
  configuration.settings(home, provider, endpoint_fields())
  |> result.unwrap(#("", ""))
  |> catalog_endpoint(provider, _)
}

/// `profile_endpoint` for every saved profile, by name, from one read.
pub fn profile_endpoints(
  home: String,
) -> dict.Dict(String, option.Option(String)) {
  configuration.every_settings(home, endpoint_fields())
  |> result.unwrap(dict.new())
  |> dict.map_values(fn(profile, fields) {
    catalog_endpoint(profile, result.unwrap(fields, #("", "")))
  })
}

/// A Zed profile has no base URL: its catalog follows the profile's own
/// account, so it is keyed by profile (albedo-suite).
fn catalog_endpoint(
  profile: String,
  fields: #(String, String),
) -> option.Option(String) {
  case fields {
    #(_, "zed") -> option.Some("albedo:zed:profile:" <> profile)
    #(url, _) -> extension.clean_endpoint(url)
  }
}

fn endpoint_fields() -> decode.Decoder(#(String, String)) {
  use url <- decode.optional_field("baseUrl", "", decode.string)
  use owner <- decode.optional_field("extension", "", decode.string)
  decode.success(#(url, owner))
}

/// The reasoning efforts a session on `provider` accepts for `model`.
pub fn model_efforts(
  host: runtime.Runtime,
  home: String,
  provider: String,
  model: String,
) -> List(albedo_types.Effort) {
  runtime.profile_efforts(
    host,
    home,
    provider,
    profile_extension(home, provider),
    model,
  )
}

/// The extension a saved profile uses, with `configuration.default_extension` for
/// profiles saved before the field existed.
fn profile_extension(home: String, provider: String) -> String {
  configuration.settings(
    home,
    provider,
    decode.optional_field(
      "extension",
      configuration.default_extension(),
      decode.string,
      decode.success,
    ),
  )
  |> result.unwrap(configuration.default_extension())
}

/// Read only provider/account/model capability; this never prepares a kernel or sends inference.
pub fn fast_mode(
  state: session_state.State(message),
  provider: String,
  model: String,
  protocol: albedo_types.Protocol,
  effort: option.Option(String),
) -> extension.FastMode {
  case configuration.named(state.home, provider) {
    Error(failure) -> extension.FastUnknown(configuration.explain(failure))
    Ok(profile) ->
      runtime.fast_mode(
        state.host,
        state.info.id,
        state.home,
        provider,
        profile.extension,
        model,
        protocol,
        effort,
      )
  }
}

/// The tiers `profile` offers for `model`, as `session`'s extensions report
/// them.
pub fn tiers(
  host: runtime.Runtime,
  home: String,
  session: String,
  profile: configuration.Provider,
  model: String,
  effort: option.Option(String),
  tier: option.Option(String),
) -> extension.Tiers {
  runtime.tiers(
    host,
    session,
    home,
    profile.name,
    profile.extension,
    model,
    profile.protocol,
    effort,
    tier,
  )
}

/// Whether `offered` lists the tier `id`; a refusal names the ones it does.
pub fn check_tier(
  offered: extension.Tiers,
  id: String,
) -> Result(Nil, Refusal) {
  case offered {
    extension.TiersUnavailable(reason) -> Error(refusal.TierUnsupported(reason))
    extension.TiersUnknown(reason) -> Error(refusal.TierUnknown(reason))
    extension.Tiers(list: [], ..) ->
      Error(refusal.TierUnsupported("this model offers no tiers"))
    extension.Tiers(list:, ..) ->
      case list.any(list, fn(item) { item.id == id }) {
        True -> Ok(Nil)
        False ->
          Error(refusal.TierUnsupported(
            "this model does not offer the tier "
            <> id
            <> "; available: "
            <> string.join(list.map(list, fn(item) { item.id }), ", "),
          ))
      }
  }
}

pub fn read_tier(
  state: session_state.State(message),
) -> Result(json.Json, String) {
  let support = case configuration.named(state.home, state.info.provider) {
    Error(failure) -> extension.TiersUnknown(configuration.explain(failure))
    Ok(profile) ->
      tiers(
        state.host,
        state.home,
        state.info.id,
        profile,
        state.info.model,
        state.info.effort,
        state.info.tier,
      )
  }
  let #(fields, detail) = case support {
    extension.Tiers(list, default, source) -> #(
      [
        #("status", json.string("supported")),
        #(
          "list",
          json.array(list, fn(item) {
            json.object([
              #("id", json.string(item.id)),
              #("label", json.string(item.label)),
              #("detail", json.nullable(item.detail, json.string)),
            ])
          }),
        ),
        #("default", json.nullable(default, json.string)),
        #("source", json.string(source)),
      ],
      case list {
        [] -> "this model offers no tiers"
        _ -> "choose a tier, or clear it for the default"
      },
    )
    extension.TiersUnavailable(reason) -> #(
      [
        #("status", json.string("unsupported")),
        #("detail", json.string(reason)),
      ],
      reason,
    )
    extension.TiersUnknown(reason) -> #(
      [
        #("status", json.string("unknown")),
        #("detail", json.string(reason)),
      ],
      "support cannot be verified: " <> reason,
    )
  }
  let chosen = case state.info.tier {
    option.Some(id) -> id
    option.None -> "default"
  }
  Ok(
    json.object([
      #("tier", json.nullable(state.info.tier, json.string)),
      #("support", json.object(fields)),
      #("message", json.string("tier is " <> chosen <> " (" <> detail <> ").")),
    ]),
  )
}

pub fn read_fast(
  state: session_state.State(message),
) -> Result(json.Json, String) {
  let support =
    fast_mode(
      state,
      state.info.provider,
      state.info.model,
      state.info.protocol,
      state.info.effort,
    )
  let #(fields, detail) = case support {
    extension.FastAvailable(mode, source) -> #(
      [
        #("status", json.string("supported")),
        #("mode", json.string(mode)),
        #("source", json.string(source)),
      ],
      "supported; premium usage or pricing may apply",
    )
    extension.FastUnavailable(reason) -> #(
      [
        #("status", json.string("unsupported")),
        #("detail", json.string(reason)),
      ],
      reason,
    )
    extension.FastUnknown(reason) -> #(
      [
        #("status", json.string("unknown")),
        #("detail", json.string(reason)),
      ],
      "support cannot be verified: " <> reason,
    )
  }
  let enabled = case state.info.fast {
    True -> "on"
    False -> "off"
  }
  Ok(
    json.object([
      #("fast", json.bool(state.info.fast)),
      #("support", json.object(fields)),
      #(
        "message",
        json.string(
          "fast mode is "
          <> enabled
          <> " ("
          <> detail
          <> "). Subagents start with fast mode off.",
        ),
      ),
    ]),
  )
}

pub fn read_effort(
  state: session_state.State(message),
) -> Result(json.Json, String) {
  let efforts =
    model_efforts(state.host, state.home, state.info.provider, state.info.model)
  let current = state.info.effort
  use effective <- result.try(
    runtime.resolve_effort(
      state.host,
      state.home,
      state.info.provider,
      profile_extension(state.home, state.info.provider),
      state.info.model,
      current,
    )
    |> result.map_error(runtime.effort_error_text),
  )
  use default <- result.try(
    runtime.resolve_effort(
      state.host,
      state.home,
      state.info.provider,
      profile_extension(state.home, state.info.provider),
      state.info.model,
      option.Some("default"),
    )
    |> result.map_error(runtime.effort_error_text),
  )
  let configured =
    configuration.named(state.home, state.info.provider)
    |> result.map(fn(p) { p.effort })
    |> result.unwrap(option.None)
  let source = case current, configured {
    option.Some("inherit"), option.Some(level)
      if level != "default" && level != "inherit"
    -> "profile"
    option.Some("inherit"), _ | option.Some("default"), _ -> {
      let endpoint = profile_endpoint(state.home, state.info.provider)
      runtime.global(state.host)
      |> result.unwrap([])
      |> extension.model_info(
        profile_extension(state.home, state.info.provider),
        state.info.model,
        endpoint,
      )
      |> option.map(fn(info) { info.default_effort_source })
      |> option.unwrap("provider")
    }
    option.None, _ -> "legacy"
    _, _ -> "session"
  }
  let names = list.map(efforts, albedo_types.effort_name)
  let available = string.join(names, ", ")
  let choice = case current {
    option.Some("inherit") -> "automatic"
    option.Some("default") -> "model default"
    option.Some(level) -> level
    option.None -> "unset (legacy)"
  }
  let message =
    "reasoning effort is "
    <> choice
    <> ": "
    <> option.map(effective, albedo_types.effort_name)
    |> option.unwrap("provider decides")
    <> " (source: "
    <> source
    <> "; available: "
    <> available
    <> ")"
  Ok(
    json.object([
      #("effort", json.nullable(current, json.string)),
      #("available", json.array(names, json.string)),
      #("default_effort", json.nullable(default, effort_json)),
      #("effective_effort", json.nullable(effective, effort_json)),
      #("source", json.string(source)),
      #("message", json.string(message)),
    ]),
  )
}

pub fn read_compact_at(
  state: session_state.State(message),
) -> Result(wire_sessions.ContextWindow, String) {
  use session_window <- result.try(session_configuration.context_window(
    runtime.ledger(state.host),
    state.info.id,
  ))
  let endpoint = profile_endpoint(state.home, state.info.provider)
  let info =
    runtime.global(state.host)
    |> result.unwrap([])
    |> extension.model_info(
      profile_extension(state.home, state.info.provider),
      state.info.model,
      endpoint,
    )
  // An agent names its window when it reports on a conversation, which no
  // catalog knows.
  let model_window =
    selection.window(state.info.model, info)
    |> option.lazy_or(fn() {
      case agent_conversations.load(runtime.ledger(state.host), state.info.id) {
        Ok(option.Some(agent_conversations.Conversation(profile:, context:, ..)))
          if profile == state.info.provider
        -> option.map(context, fn(context) { context.size })
        _ -> option.None
      }
    })
  let effective = option.or(session_window, model_window)
  let #(source, message) = case session_window, model_window {
    option.Some(tokens), option.Some(default_tokens) -> #(
      wire_sessions.ContextWindowSourceSession,
      "This session compacts against a "
        <> int.to_string(tokens)
        <> "-token window (model default: "
        <> int.to_string(default_tokens)
        <> "); /compact-at default restores the model's window.",
    )
    option.Some(tokens), option.None -> #(
      wire_sessions.ContextWindowSourceSession,
      "This session compacts against a "
        <> int.to_string(tokens)
        <> "-token window.",
    )
    option.None, option.Some(tokens) -> {
      let origin = case selection.compact_at(state.info.model) {
        option.Some(saved) if saved == tokens ->
          " (saved for this model in /model)"
        _ -> ""
      }
      #(
        wire_sessions.ContextWindowSourceModel,
        "This session uses "
          <> state.info.model
          <> "'s "
          <> int.to_string(tokens)
          <> "-token window"
          <> origin
          <> "; /compact-at <tokens> overrides it for this session.",
      )
    }
    option.None, option.None -> #(
      wire_sessions.ContextWindowSourceUnknown,
      "No context window is configured or catalogued for "
        <> state.info.model
        <> "; /compact-at <tokens> sets one for this session.",
    )
  }
  Ok(wire_sessions.ContextWindow(
    context_window: session_window,
    effective_context_tokens: effective,
    model_context_tokens: model_window,
    source:,
    message:,
  ))
}

/// Whether `level`, as a session or profile saves it, names one of `efforts`.
pub fn lists_effort(efforts: List(albedo_types.Effort), level: String) -> Bool {
  albedo_types.parse_effort(level)
  |> result.map(list.contains(efforts, _))
  == Ok(True)
}

fn effort_json(effort: albedo_types.Effort) -> json.Json {
  json.string(albedo_types.effort_name(effort))
}

/// Validate intent using the same resolution used at the provider boundary.
pub fn validate_effort(
  host: runtime.Runtime,
  home: String,
  provider: String,
  model: String,
  choice: option.Option(String),
) -> Result(Nil, Refusal) {
  use resolved <- result.try(
    runtime.resolve_effort(
      host,
      home,
      provider,
      profile_extension(home, provider),
      model,
      choice,
    )
    |> result.map_error(fn(error) {
      case error {
        runtime.SavedEffortUnsupported -> refusal.SavedEffortUnsupported
        runtime.EffortUnknown(_) ->
          refusal.Unavailable(runtime.effort_error_text(error))
        runtime.EffortProfile(failure) -> refusal.ProviderUnconfigured(failure)
      }
    }),
  )
  case choice, resolved {
    option.Some("inherit"), _ | option.Some("default"), _ -> Ok(Nil)
    _, option.None -> Ok(Nil)
    _, option.Some(level) ->
      case list.contains(model_efforts(host, home, provider, model), level) {
        True -> Ok(Nil)
        False ->
          Error(refusal.Unavailable(
            "unsupported reasoning effort: " <> albedo_types.effort_name(level),
          ))
      }
  }
}
