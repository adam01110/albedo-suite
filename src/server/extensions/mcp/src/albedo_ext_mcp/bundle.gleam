//// A session's prepared MCP servers: their catalogue, one connector per
//// joined server, and the watcher. Preparation returns the bundle unadopted;
//// the composition adopts it from the runtime and closes it when the
//// contribution closes. See extensions/mcp/README.md.

import albedo_clock
import albedo_ext_mcp/catalogue
import albedo_ext_mcp/client
import albedo_ext_mcp/connection.{type Link}
import albedo_ext_mcp/dispatch
import albedo_ext_mcp/endpoint.{type Seams}
import albedo_ext_mcp/preparation.{type Joined}
import albedo_ext_mcp/secrets
import albedo_ext_mcp/servers
import albedo_ext_mcp/watcher.{type Watcher}
import albedo_model as types
import albedo_protect
import albedo_sdk/capabilities
import albedo_sdk/editor_mcp
import albedo_sdk/extension
import albedo_sdk/network_context
import albedo_sdk/worker
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/json
import gleam/list
import gleam/option.{type Option, None}
import gleam/result
import gleam/string

/// Precomputed in-memory tool definitions and operation lookup for one bundle.
pub opaque type Definitions {
  Definitions(
    operations: List(catalogue.Operation),
    encoded: Result(json.Json, String),
  )
}

pub opaque type Bundle {
  Bundle(
    links: List(Link),
    definitions: Definitions,
    offline: List(String),
    sign_in: List(String),
    watcher: Watcher,
    context: String,
  )
}

/// What adoption and close need: the processes, not the catalogue, since
/// each closure is copied into every process that holds it.
pub opaque type Closer {
  Closer(links: List(Link), watcher: Watcher)
}

pub type Lookup =
  fn(String, String) -> Option(BitArray)

const invalid_configuration = "MCP configuration is invalid"

const invalid_overlay = "editor MCP servers are invalid"

const invalid_definitions = "MCP discovery returned invalid tool definitions"

const invalid_catalogue_error = #("mcp", "MCP catalogue is invalid")

const unknown_operation_error = #(
  "unknown",
  "unknown MCP operation; mcp.tools() lists them",
)

/// The extra time close gives every stopping worker together.
const close_slack_ms = 500

/// Configured servers for one session. `lookup(name, fingerprint)` answers a
/// server's last saved catalogue and `save(name, fingerprint, catalogue)`
/// replaces it. A server with a saved catalogue is advertised from it at
/// once and dials in the background; one without connects here, since
/// nothing else can say what it offers.
pub fn prepare(
  config: String,
  preferences: fn() -> Result(capabilities.Preferences, String),
  lookup: Lookup,
  save: preparation.Save,
  owner: extension.PreparationOwner,
  session: Option(client.Identity),
) -> Result(Bundle, String) {
  use <- guarded(invalid_configuration)
  use #(candidates, retry) <- result.try(
    servers.configured_candidates(config)
    |> result.replace_error(invalid_configuration),
  )
  // No configured server chooses among nothing, so it reads no preferences.
  use preferences <- result.try(case candidates {
    [] -> Ok(capabilities.unscoped())
    _ -> preferences()
  })
  let seams = endpoint.seams()
  use #(joined, offline) <- result.try(
    preparation.configured(
      candidates,
      preferences,
      #(lookup, save),
      endpoint.Preparing(owner),
      fn(name, config, cache, owners) {
        configured_join(name, config, cache, owners, session, seams)
      },
    ),
  )
  finish(
    joined,
    offline,
    retry,
    "Configured MCP servers",
    owner,
    session,
    seams,
    invalid_configuration,
  )
}

/// An editor's servers for one session (see robot-docs/acp.md). Every one
/// must start and answer discovery, or none is kept: unlike configured
/// servers, a partial overlay is a failure. `env` values are literal and
/// stay in memory, passed through the same secrets map creds.json fills.
pub fn prepare_overlay(
  servers: String,
  workspace: String,
  lookup: Lookup,
  save: preparation.Save,
  owner: extension.PreparationOwner,
  session: Option(client.Identity),
) -> Result(Bundle, String) {
  prepare_overlay_with(
    endpoint.seams(),
    servers,
    workspace,
    lookup,
    save,
    owner,
    session,
  )
}

/// `prepare_overlay` with the lifecycle seams the ownership tests hold.
pub fn prepare_overlay_with(
  seams: Seams,
  servers: String,
  workspace: String,
  lookup: Lookup,
  save: preparation.Save,
  owner: extension.PreparationOwner,
  session: Option(client.Identity),
) -> Result(Bundle, String) {
  use <- guarded(invalid_overlay)
  use candidates <- result.try(
    servers.overlay_candidates(servers, workspace)
    |> result.replace_error(invalid_overlay),
  )
  use joined <- result.try(
    preparation.overlay(
      candidates,
      [],
      #(lookup, save),
      endpoint.Preparing(owner),
      fn(name, config, secrets, cache, owners) {
        join(name, config, secrets, cache, owners, session, seams)
      },
    ),
  )
  finish(
    joined,
    [],
    servers.default_retry(),
    "The editor's MCP servers",
    owner,
    session,
    seams,
    invalid_overlay,
  )
}

/// Probes with no saved catalogue or global writes. A rejected candidate
/// owns no cache entries, and every connection closes before this returns.
pub fn probe_overlay(
  servers: String,
  workspace: String,
) -> Result(editor_mcp.Catalogues, String) {
  use <- guarded(invalid_overlay)
  use candidates <- result.try(
    servers.overlay_candidates(servers, workspace)
    |> result.replace_error(invalid_overlay),
  )
  let seams = endpoint.seams()
  use joined <- result.try(
    preparation.overlay(
      candidates,
      [],
      #(fn(_, _) { None }, fn(_, _, _) { Nil }),
      endpoint.Owner(process.self()),
      fn(name, config, secrets, cache, owners) {
        join(name, config, secrets, cache, owners, None, seams)
      },
    ),
  )
  let catalogues =
    list.try_map(joined, fn(server) {
      let #(name, config, secrets, found, _) = server
      use fingerprint <- result.map(servers.fingerprint(config, secrets))
      #(name, fingerprint, catalogue.encode(found))
    })
  preparation.close_joined(joined)
  result.replace_error(catalogues, invalid_overlay)
}

/// Settings' connection check. A server that asks for a sign-in is saved,
/// so the user can sign in to it.
pub fn check_candidate(
  name: String,
  config: Dynamic,
  secrets: Dynamic,
) -> Result(Nil, String) {
  case decode.run(config, decode.at(["enabled"], decode.bool)) {
    Ok(False) -> Ok(Nil)
    _ ->
      case
        endpoint.open_candidate(
          name,
          config,
          secrets,
          endpoint.Owner(process.self()),
          None,
        )
      {
        Ok(server) -> {
          endpoint.close(server)
          Ok(Nil)
        }
        Error(endpoint.SignIn(_)) -> Ok(Nil)
        Error(endpoint.Unreachable) -> Error(dispatch.unavailable(name))
      }
  }
}

/// A crash anywhere in preparation is the preparation's invalid message.
fn guarded(
  message: String,
  run: fn() -> Result(value, String),
) -> Result(value, String) {
  albedo_protect.attempt(run) |> result.unwrap(Error(message))
}

fn configured_join(
  name: String,
  config: Dynamic,
  cache: preparation.Cache,
  owners: endpoint.Owners,
  session: Option(client.Identity),
  seams: Seams,
) -> Result(Joined, preparation.Failure) {
  let joined =
    albedo_protect.attempt(fn() {
      case servers.valid_name(name) {
        False -> Error(preparation.Invalid("MCP server name is invalid"))
        True ->
          case secrets.server(name) {
            Error(reason) -> Error(preparation.Invalid(reason))
            Ok(secrets) ->
              join(name, config, secrets, cache, owners, session, seams)
          }
      }
    })
  result.unwrap(joined, Error(preparation.Invalid(invalid_configuration)))
}

/// A joined server is its catalogue and how its connector starts: from the
/// client this preparation connected, or by dialling to check a saved one.
fn join(
  name: String,
  config: Dynamic,
  secrets: Dynamic,
  cache: preparation.Cache,
  owners: endpoint.Owners,
  session: Option(client.Identity),
  seams: Seams,
) -> Result(Joined, preparation.Failure) {
  let connect = fn(name, config, secrets, owners) {
    endpoint.connect(name, config, secrets, owners, session, seams)
    |> result.map_error(fn(refusal) {
      case refusal {
        endpoint.Unreachable -> preparation.Unavailable
        endpoint.SignIn(reason) -> preparation.NeedsSignIn(reason)
      }
    })
  }
  albedo_protect.attempt(fn() {
    preparation.join(name, config, secrets, cache, owners, connect)
  })
  |> result.unwrap(Error(preparation.Invalid(invalid_configuration)))
}

fn finish(
  joined: List(Joined),
  offline: List(preparation.Offline),
  retry: Int,
  label: String,
  owner: extension.PreparationOwner,
  session: Option(client.Identity),
  seams: Seams,
  invalid: String,
) -> Result(Bundle, String) {
  let offline =
    list.sort(offline, fn(left, right) { string.compare(left.0, right.0) })
  use #(operations, context, unavailable, sign_in) <- result.try(
    preparation.describe(joined, offline, label),
  )
  let offline = list.map(offline, fn(server) { #(server.0, server.1) })
  case watcher.start(owner, offline, retry, session) {
    Error(Nil) -> {
      preparation.close_joined(joined)
      Error(invalid)
    }
    Ok(watcher) -> {
      let link = fn(server: Joined) {
        let #(name, config, secrets, found, start) = server
        albedo_protect.attempt(fn() {
          seams.before_link(name)
          connection.start(
            name,
            config,
            secrets,
            found,
            start,
            watcher,
            owner,
            session,
            seams,
          )
        })
        |> result.unwrap(Error(Nil))
        |> result.replace_error("MCP connector did not start")
      }
      let close_links = fn(links) { close(Closer(links, watcher)) }
      let compiled = compile_definitions(operations)
      case preparation.links(joined, link, close_links) {
        Ok(links) ->
          Ok(Bundle(
            links:,
            definitions: compiled,
            offline: unavailable,
            sign_in:,
            watcher:,
            context:,
          ))
        Error(_) -> Error(invalid)
      }
    }
  }
}

/// Validates `operations` and builds their JSON definition list once in
/// memory so `mcp.list` and `mcp.call` never serialize and re-parse the
/// full catalogue.
pub fn compile_definitions(
  operations: List(catalogue.Operation),
) -> Definitions {
  let encoded =
    albedo_protect.attempt(fn() {
      list.try_map(operations, operation_definition)
      |> result.map(json.preprocessed_array)
    })
    |> result.unwrap(Error(invalid_definitions))
  Definitions(operations:, encoded:)
}

fn operation_definition(
  operation: catalogue.Operation,
) -> Result(json.Json, String) {
  case
    decode.run(operation.schema, decode.dict(decode.string, decode.dynamic))
  {
    Error(_) -> Error(invalid_definitions)
    Ok(_) -> {
      let parameters = types.encode_value(operation.schema)
      Ok(
        json.object([
          #("name", json.string(operation.advertised)),
          #("server", json.string(operation.server)),
          #("kind", json.string(catalogue.kind_name(operation.kind))),
          #("tool", json.string(operation.raw)),
          #("description", json.string(operation.description)),
          #("parameters", parameters),
        ]),
      )
    }
  }
}

/// Validates a bundle's precomputed definitions once before exposing routes.
pub fn validate_definitions(bundle: Bundle) -> Result(Nil, String) {
  validate_compiled_definitions(bundle.definitions)
}

/// Validates precomputed `Definitions`.
pub fn validate_compiled_definitions(
  definitions: Definitions,
) -> Result(Nil, String) {
  definitions.encoded |> result.replace(Nil)
}

/// Returns the precomputed JSON definition list for `mcp.list`.
pub fn definitions_json(
  bundle: Bundle,
) -> Result(json.Json, #(String, String)) {
  compiled_definitions_json(bundle.definitions)
}

/// Returns the precomputed JSON definition list from compiled `Definitions`.
pub fn compiled_definitions_json(
  definitions: Definitions,
) -> Result(json.Json, #(String, String)) {
  definitions.encoded |> result.replace_error(invalid_catalogue_error)
}

/// Resolves `name` (an exact advertised operation name or `server/tool`)
/// directly from the bundle's in-memory operations.
pub fn resolve_name(
  bundle: Bundle,
  name: String,
) -> Result(String, #(String, String)) {
  resolve_definition_name(bundle.definitions, name)
}

/// Resolves `name` against compiled in-memory `Definitions`, returning
/// `"unknown"` when missing or ambiguous.
pub fn resolve_definition_name(
  definitions: Definitions,
  name: String,
) -> Result(String, #(String, String)) {
  use _ <- result.try(
    definitions.encoded |> result.replace_error(unknown_operation_error),
  )
  let matches = case string.split(name, "/") {
    [server, tool] ->
      list.filter(definitions.operations, fn(operation) {
        operation.advertised == name
        || { operation.server == server && operation.raw == tool }
      })
    _ ->
      list.filter(definitions.operations, fn(operation) {
        operation.advertised == name
      })
  }
  case matches {
    [operation] -> Ok(operation.advertised)
    _ -> Error(unknown_operation_error)
  }
}

/// Builds a bundle directly from `operations` for tests of `Bundle` definition
/// validation and lookup without external servers.
@internal
pub fn test_bundle(
  operations: List(catalogue.Operation),
  owner: extension.PreparationOwner,
) -> Result(Bundle, Nil) {
  use watcher <- result.map(watcher.start(owner, [], 30_000, None))
  Bundle(
    links: [],
    definitions: compile_definitions(operations),
    offline: [],
    sign_in: [],
    watcher:,
    context: "",
  )
}

pub fn definitions(bundle: Bundle) -> String {
  case bundle.definitions.encoded {
    Ok(encoded) -> json.to_string(encoded)
    Error(_) -> catalogue.definitions(bundle.definitions.operations)
  }
}

pub fn context(bundle: Bundle) -> String {
  bundle.context
}

/// The servers that were configured and enabled but could not be reached.
pub fn offline(bundle: Bundle) -> List(String) {
  bundle.offline
}

/// The servers left out because they need the user to sign in.
pub fn sign_in(bundle: Bundle) -> List(String) {
  bundle.sign_in
}

pub fn observer(bundle: Bundle) -> watcher.Observer {
  watcher.observer(bundle.watcher)
}

pub fn closer(bundle: Bundle) -> Closer {
  Closer(bundle.links, bundle.watcher)
}

/// The connectors and the watcher, for the ownership tests.
pub fn workers(closer: Closer) -> #(List(Link), Watcher) {
  #(closer.links, closer.watcher)
}

fn handles(closer: Closer) -> List(worker.Handle) {
  list.append(list.map(closer.links, connection.handle), [
    watcher.handle(closer.watcher),
  ])
}

/// Adopts every connector, then the watcher, for the calling runtime. The
/// first refusal stops adoption and is the answer.
pub fn adopt(closer: Closer) -> Result(Nil, String) {
  list.try_each(handles(closer), worker.adopt_handle)
}

/// Stops the connectors and the watcher with one bounded wait. Idempotent.
pub fn close(closer: Closer) -> Nil {
  worker.close_all(handles(closer), endpoint.close_ms + close_slack_ms)
}

/// Calls one advertised operation with `arguments`, a JSON object's text,
/// and answers the server's result as JSON.
pub fn call(
  bundle: Bundle,
  advertised: String,
  arguments: String,
) -> Result(String, String) {
  let found = {
    use operation <- result.try(catalogue.find(
      bundle.definitions.operations,
      advertised,
    ))
    use link <- result.map(
      list.find(bundle.links, fn(link) {
        connection.name(link) == operation.server
      }),
    )
    #(operation, link)
  }
  case found {
    Error(Nil) ->
      Error(
        "This MCP tool is unavailable in the current session. The request did not run.",
      )
    Ok(#(operation, link)) ->
      albedo_protect.attempt(fn() { call_link(link, operation, arguments) })
      |> result.unwrap(Error("MCP request failed before dispatch"))
  }
}

fn call_link(
  link: Link,
  operation: catalogue.Operation,
  arguments: String,
) -> Result(String, String) {
  let name = connection.name(link)
  let decoded =
    json.parse(arguments, decode.dynamic)
    |> result.replace_error(Nil)
    |> result.try(fn(value) {
      decode.run(value, decode.dict(decode.dynamic, decode.dynamic))
      |> result.replace(value)
      |> result.replace_error(Nil)
    })
  case decoded {
    Error(Nil) -> Error("MCP request failed before dispatch")
    Ok(arguments) ->
      case connection.request(link) {
        connection.Available(server) ->
          case timed_dispatch(operation, server, arguments) {
            Ok(value) -> dispatch.encode_result(value)
            Error(client.Timeout) ->
              Error(
                "MCP request timed out; outcome unknown. Inspect effects before any retry.",
              )
            Error(client.Unauthorized(reason)) ->
              Error(dispatch.needs_sign_in(name, reason))
            Error(_) ->
              Error(
                "MCP request failed; outcome unknown. Inspect effects before any retry.",
              )
          }
        connection.NeedsSignIn(reason) ->
          Error(dispatch.needs_sign_in(name, reason))
        connection.Unavailable -> Error(dispatch.unavailable(name))
      }
  }
}

/// Runs the call in a worker this caller kills at the operation's deadline,
/// closing the server's client with it: a request the server never answered
/// leaves its connection in an unknown state.
pub fn timed_dispatch(
  operation: catalogue.Operation,
  server: endpoint.Endpoint,
  arguments: Dynamic,
) -> Result(Dynamic, client.Failure) {
  let results = process.new_subject()
  let worker =
    network_context.spawn_unlinked(fn() {
      albedo_protect.attempt(fn() {
        dispatch.dispatch(operation, server.client, arguments)
      })
      |> result.unwrap(Error(lost))
      |> process.send(results, _)
    })
  let monitor = process.monitor(worker)
  let outcome =
    process.new_selector()
    |> process.select_map(results, Ok)
    |> process.select_specific_monitor(monitor, fn(_) { Error(Nil) })
    |> process.selector_receive(albedo_clock.delay_ms(operation.timeout + 250))
  case outcome {
    Ok(Ok(result)) -> {
      process.demonitor_process(monitor)
      result
    }
    Ok(Error(Nil)) -> Error(lost)
    Error(Nil) -> {
      process.kill(worker)
      let _down =
        process.new_selector()
        |> process.select_specific_monitor(monitor, fn(_) { Nil })
        |> process.selector_receive(albedo_clock.delay_ms(100))
      process.demonitor_process(monitor)
      let _stale_result = process.receive(results, 0)
      endpoint.close(server)
      Error(client.Timeout)
    }
  }
}

const lost = client.Lost("the MCP call worker exited")
