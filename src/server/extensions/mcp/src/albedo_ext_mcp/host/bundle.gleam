//// A session's prepared MCP servers: one connector per joined server, which
//// holds that server's catalogue, and the watcher. Preparation returns the bundle unadopted;
//// the composition adopts it from the runtime and closes it when the
//// contribution closes. See extensions/mcp/README.md.

import albedo_clock
import albedo_ext_mcp/catalog/catalogue
import albedo_ext_mcp/catalog/dispatch
import albedo_ext_mcp/client
import albedo_ext_mcp/client/client_progress
import albedo_ext_mcp/configuration/secrets
import albedo_ext_mcp/oauth/editor_oauth
import albedo_ext_mcp/protocol/progress
import albedo_ext_mcp/servers/connection.{type Link}
import albedo_ext_mcp/servers/endpoint.{type Seams}
import albedo_ext_mcp/servers/preparation.{type Joined}
import albedo_ext_mcp/servers/servers
import albedo_ext_mcp/servers/watcher.{type Watcher}
import albedo_process
import albedo_protect
import albedo_sdk/capabilities
import albedo_sdk/editor_mcp
import albedo_sdk/extension
import albedo_sdk/mcp_check
import albedo_sdk/network_context
import albedo_sdk/settings
import albedo_sdk/worker
import gleam/bool
import gleam/dict
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

pub opaque type Bundle {
  Bundle(
    links: List(Link),
    advice: dispatch.Advice,
    notes: List(String),
    warnings: List(String),
    watcher: Watcher,
    context: String,
    /// The servers that did not open, each with why, in name order.
    unopened: List(#(String, preparation.Failure)),
  )
}

/// What the routes need: the connectors, which hold the catalogue and answer
/// lookups in their own processes. The composition is copied into each
/// process that holds it, so a route that captured the operations would copy
/// every schema with it; 5,000 tools cost 11 MiB a copy that way.
pub opaque type Servers {
  Servers(links: List(Link), advice: dispatch.Advice)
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
    dispatch.settings_advice(),
    owner,
    fn(name, config) { fn() { endpoint.probe(name, config, session) } },
    session,
    seams,
    invalid_configuration,
  )
}

/// An editor's servers for one session (see robot-docs/acp.md). One that does
/// not open is offline and joins when it connects, as a configured server
/// does: the watcher first probes it `retry` ms after preparation. `env`
/// values are literal and stay in memory, passed through the same secrets map
/// creds.json fills. A server whose editor credentials a 401 refused is
/// offline for that reason rather than needing a sign-in. The challenge a
/// server without a sign-in answers goes to `challenged(name, challenge)`.
pub fn prepare_overlay(
  servers: String,
  workspace: String,
  retry: Int,
  lookup: Lookup,
  save: preparation.Save,
  challenged: fn(String, editor_mcp.Challenge) -> Nil,
  owner: extension.PreparationOwner,
  session: Option(client.Identity),
) -> Result(Bundle, String) {
  prepare_overlay_with(
    endpoint.Seams(
      ..endpoint.seams(),
      transport: servers.editor_transport(challenged),
    ),
    servers,
    workspace,
    retry,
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
  retry: Int,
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
  use #(joined, offline) <- result.try(
    preparation.overlay(
      candidates,
      #(lookup, save),
      endpoint.Preparing(owner),
      fn(name, config, secrets, cache, owners) {
        join(name, config, secrets, cache, owners, session, seams)
        |> editor_refused(servers.editor_http(config, secrets))
      },
    ),
  )
  let editor_servers =
    list.filter_map(candidates, fn(server) {
      use #(url, authorised) <- result.map(servers.editor_http(
        server.1,
        server.2,
      ))
      #(server.0, url, authorised)
    })
  let literals =
    dict.from_list(list.map(candidates, fn(server) { #(server.0, server.2) }))
  finish(
    joined,
    offline,
    retry,
    "The editor's MCP servers",
    editor_oauth.advice(settings.home(), workspace, editor_servers),
    owner,
    fn(name, config) {
      let secrets = dict.get(literals, name) |> result.unwrap(dynamic.nil())
      fn() { endpoint.probe_with(name, config, secrets, session) }
    },
    session,
    seams,
    invalid_overlay,
  )
}

/// A join of an editor server whose `Authorization` header the editor gave
/// that ended for want of a sign-in: the server refused the editor's
/// credentials, which albedo never signs in over.
fn editor_refused(
  joined: Result(Joined, preparation.Failure),
  server: Result(#(String, Bool), Nil),
) -> Result(Joined, preparation.Failure) {
  case joined, server {
    Error(preparation.NeedsSignIn(reason)), Ok(#(_, True)) ->
      Error(
        preparation.Unavailable(mcp_check.Failure(mcp_check.Refused, reason)),
      )
    _, _ -> joined
  }
}

/// The catalogues of the editor's servers that open, with no saved catalogue
/// or global writes; one that does not open has none. A rejected candidate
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
  use #(joined, _) <- result.try(
    preparation.overlay(
      candidates,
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
) -> Result(Nil, mcp_check.Failure) {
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
        Error(endpoint.Unavailable(failure)) -> Error(failure)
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
        endpoint.Unavailable(failure) -> preparation.Unavailable(failure)
        endpoint.SignIn(reason) -> preparation.NeedsSignIn(reason)
      }
    })
  }
  albedo_protect.attempt(fn() {
    preparation.join(name, config, secrets, cache, owners, connect)
  })
  |> result.unwrap(Error(preparation.Invalid(invalid_configuration)))
}

/// The bundle of `joined`, with a watcher that asks `probe(name, config)`
/// whether each `offline` server opens now.
fn finish(
  joined: List(Joined),
  offline: List(preparation.Offline),
  retry: Int,
  label: String,
  advice: dispatch.Advice,
  owner: extension.PreparationOwner,
  probe: fn(String, Dynamic) -> fn() -> Bool,
  session: Option(client.Identity),
  seams: Seams,
  invalid: String,
) -> Result(Bundle, String) {
  let offline =
    list.sort(offline, fn(left, right) { string.compare(left.0, right.0) })
  let described = preparation.describe(joined, offline, label, advice.context)
  let probes =
    list.map(offline, fn(server) { #(server.0, probe(server.0, server.1)) })
  case watcher.start(owner, probes, retry) {
    Error(Nil) -> {
      preparation.close_joined(joined)
      Error(invalid)
    }
    Ok(watcher) -> {
      let link = fn(server: Joined) {
        let #(name, config, secrets, found, start) = server
        let limit = dict.get(described.limits, name) |> result.unwrap(0)
        albedo_protect.attempt(fn() {
          seams.before_link(name)
          connection.start(
            name,
            config,
            secrets,
            found,
            limit,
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
      case preparation.links(joined, link, close_links) {
        Ok(links) ->
          Ok(Bundle(
            links:,
            advice:,
            notes: list.append(
              list.map(described.unavailable, preparation.unavailable_warning),
              list.map(described.sign_in, advice.warning),
            ),
            warnings: described.warnings,
            watcher:,
            context: described.context,
            unopened: list.map(offline, fn(server) { #(server.0, server.2) }),
          ))
        Error(_) -> Error(invalid)
      }
    }
  }
}

pub fn context(bundle: Bundle) -> String {
  bundle.context
}

/// The servers that did not open, each with why, in name order.
pub fn unopened(bundle: Bundle) -> List(#(String, preparation.Failure)) {
  bundle.unopened
}

/// Why servers lost operations to the catalogue bounds.
pub fn warnings(bundle: Bundle) -> List(String) {
  bundle.warnings
}

pub fn servers(bundle: Bundle) -> Servers {
  Servers(bundle.links, bundle.advice)
}

/// Where a listing continues: a server's name, an offset into its
/// operations, and the generation of the catalogue the offset counts in.
pub type Cursor {
  Cursor(server: String, offset: Int, generation: Int)
}

/// One page of the operations the servers offer, or only `server`'s, from
/// `cursor`, as `mcp.list` answers it: `operations`, with each `parameters`
/// schema when `schemas` and else only the argument names, and the `next`
/// cursor, null after the last page. The whole reply is at most
/// `catalogue.page_bytes`. A timeout when the one server asked for does not
/// answer; listing every server leaves out one that does not. `changed`
/// when the cursor's catalogue was replaced since, so its offset could skip
/// or repeat operations: the listing starts again.
pub fn definitions(
  served: Servers,
  schemas: Bool,
  server: Option(String),
  cursor: Option(Cursor),
) -> Result(json.Json, #(String, String)) {
  definitions_within(served, schemas, server, cursor, catalogue.page_bytes)
}

/// `definitions` with replies of at most `bytes`, wrapper and cursor
/// included. A page holds at least one entry, so a reply is larger only when
/// one entry alone is, which the catalogue bounds keep under
/// `catalogue.page_bytes`.
pub fn definitions_within(
  served: Servers,
  schemas: Bool,
  server: Option(String),
  cursor: Option(Cursor),
  bytes: Int,
) -> Result(json.Json, #(String, String)) {
  let asked = list.filter(served.links, asked(_, server))
  let links = case cursor {
    None -> asked
    Some(cursor) ->
      list.drop_while(asked, fn(link) { connection.name(link) != cursor.server })
  }
  let budget = bytes - reply_bytes(asked)
  use #(entries, next) <- result.map(
    listing(links, cursor, schemas, server, budget, []),
  )
  reply(entries, next)
}

fn reply(entries: List(json.Json), next: Option(Cursor)) -> json.Json {
  json.object([
    #("operations", json.preprocessed_array(entries)),
    #(
      "next",
      json.nullable(next, fn(cursor: Cursor) {
        json.object([
          #("server", json.string(cursor.server)),
          #("offset", json.int(cursor.offset)),
          #("generation", json.int(cursor.generation)),
        ])
      }),
    ),
  ])
}

/// The bytes of a reply with no operations and the widest cursor `links`
/// can give: the longest name and the widest numbers.
fn reply_bytes(links: List(Link)) -> Int {
  let name =
    list.fold(links, "", fn(longest, link) {
      let name = connection.name(link)
      case string.code_unit_size(name) > string.code_unit_size(longest) {
        True -> name
        False -> longest
      }
    })
  reply([], Some(Cursor(name, widest, widest)))
  |> json.to_string
  |> string.code_unit_size
}

/// No catalogue holds this many operations, and no generation reaches it.
const widest = 99_999_999_999_999_999_999

const catalogue_changed = #(
  "changed",
  "the MCP catalogue changed while it was listed; list it again from the start",
)

/// The entries `links` add to a page from `cursor` in the first of them,
/// within `budget` bytes, and where the next page starts.
fn listing(
  links: List(Link),
  cursor: Option(Cursor),
  schemas: Bool,
  server: Option(String),
  budget: Int,
  taken: List(json.Json),
) -> Result(#(List(json.Json), Option(Cursor)), #(String, String)) {
  case links {
    [] -> Ok(#(taken, None))
    [link, ..rest] -> {
      let first = taken == []
      let offset = option.map(cursor, fn(cursor) { cursor.offset })
      let answer =
        connection.inspect_generation(link, fn(operations, generation) {
          use <- bool.guard(
            when: replaced(cursor, generation),
            return: Error(Nil),
          )
          let page =
            catalogue.page(
              operations,
              option.unwrap(offset, 0),
              schemas,
              budget,
              first,
            )
          Ok(#(page, generation))
        })
      case answer, server {
        Error(Nil), Some(_) -> Error(not_answering([connection.name(link)]))
        Error(Nil), None -> listing(rest, None, schemas, server, budget, taken)
        Ok(Error(Nil)), _ -> Error(catalogue_changed)
        Ok(Ok(#(#(entries, _, Some(next)), generation))), _ ->
          Ok(#(
            list.append(taken, entries),
            Some(Cursor(connection.name(link), next, generation)),
          ))
        Ok(Ok(#(#(entries, used, None), _))), _ ->
          listing(
            rest,
            None,
            schemas,
            server,
            budget - used,
            list.append(taken, entries),
          )
      }
    }
  }
}

/// Whether `cursor` counts in a catalogue the connector has replaced since.
fn replaced(cursor: Option(Cursor), generation: Int) -> Bool {
  case cursor {
    Some(cursor) -> cursor.generation != generation
    None -> False
  }
}

/// The `limit` operations best matching `query` across the servers, or
/// across only `server`'s, as `catalogue.search` ranks them. A timeout as
/// for `definitions`.
pub fn search(
  served: Servers,
  query: String,
  server: Option(String),
  limit: Int,
) -> Result(json.Json, #(String, String)) {
  use found <- result.map(
    gather(served, server, catalogue.search(_, query, limit)),
  )
  catalogue.rank(found, limit) |> json.array(catalogue.found_json)
}

/// `run`'s answers from every connector, or only `server`'s. A connector
/// that does not answer is left out when every server is asked, and is the
/// answer when only it is.
fn gather(
  served: Servers,
  server: Option(String),
  run: fn(List(catalogue.Operation)) -> List(a),
) -> Result(List(a), #(String, String)) {
  let asked = list.filter(served.links, asked(_, server))
  let answers =
    list.map(asked, fn(link) { #(link, connection.inspect(link, run)) })
  case server, silent(answers) {
    Some(_), [_, ..] as names -> Error(not_answering(names))
    _, _ ->
      Ok(list.flat_map(answers, fn(answer) { result.unwrap(answer.1, []) }))
  }
}

/// Whether a lookup limited to `server` asks `link`.
fn asked(link: Link, server: Option(String)) -> Bool {
  case server {
    Some(name) -> name == connection.name(link)
    None -> True
  }
}

/// The servers whose connectors gave no answer.
fn silent(answers: List(#(Link, Result(a, Nil)))) -> List(String) {
  list.filter_map(answers, fn(answer) {
    case answer.1 {
      Ok(_) -> Error(Nil)
      Error(Nil) -> Ok(connection.name(answer.0))
    }
  })
}

fn not_answering(servers: List(String)) -> #(String, String) {
  let names = list.map(servers, fn(name) { "'" <> name <> "'" })
  #(
    "timeout",
    "MCP server "
      <> string.join(names, ", ")
      <> " did not answer; its operations could not be looked up. Try again.",
  )
}

/// One operation with its `parameters` schema, by advertised name or
/// `server/tool`.
pub fn describe(
  served: Servers,
  name: String,
) -> Result(json.Json, #(String, String)) {
  use #(operation, _) <- result.map(resolve(served, name))
  catalogue.definition(operation, True)
}

/// The operation `name` means and the connector serving it. A `server/tool`
/// name asks only that server's connector. Unknown only when every
/// connector asked answered and none knew it; a timeout when one that
/// might have known it did not answer.
fn resolve(
  served: Servers,
  name: String,
) -> Result(#(catalogue.Operation, Link), #(String, String)) {
  use candidates <- result.try(case string.split_once(name, "/") {
    Ok(#(server, _)) ->
      find_server(served, server) |> result.map(fn(link) { [link] })
    Error(Nil) -> Ok(served.links)
  })
  let answers =
    list.map(candidates, fn(link) {
      #(link, connection.inspect(link, catalogue.named(_, name)))
    })
  let found =
    list.find_map(answers, fn(answer) {
      let #(link, named) = answer
      named
      |> result.flatten
      |> result.map(fn(operation) { #(operation, link) })
    })
  case found, silent(answers) {
    Ok(found), _ -> Ok(found)
    Error(Nil), [] -> Error(unknown_operation_error)
    Error(Nil), names -> Error(not_answering(names))
  }
}

/// A configured route with these connectors, empty before the first server.
pub fn with_links(links: List(Link)) -> Servers {
  Servers(links, dispatch.settings_advice())
}

/// The session's warning for each server that could not be reached, with
/// why, and for each that needs the user to sign in, with how.
pub fn notes(bundle: Bundle) -> List(String) {
  bundle.notes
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

/// A call's answer: the server's result as JSON, the operation called, and
/// whether the server speaks a revision before 2026-07-28, which returns
/// `structuredContent` as a JSON object (2025-11-25
/// server/tools#structured-content).
pub type Called {
  Called(result: String, operation: catalogue.Operation, legacy: Bool)
}

/// Calls the operation `name` means with `arguments`, a JSON object's text.
/// `key` lets the caller `cancel` the call while it runs, and the progress its
/// server reports goes to `forward`, at most once a second
/// (`client_progress.report_gap_ms`).
pub fn call(
  served: Servers,
  name: String,
  arguments: String,
  key: String,
  forward: fn(progress.Progress) -> Nil,
) -> Result(Called, #(String, String)) {
  use #(operation, link) <- result.try(resolve(served, name))
  albedo_protect.attempt(fn() {
    call_link(link, operation, arguments, key, forward, served.advice)
  })
  |> result.unwrap(Error("MCP request failed before dispatch"))
  |> result.map(fn(answer) { Called(answer.0, operation, answer.1) })
  |> result.map_error(fn(message) { #("mcp", message) })
}

/// Cancels the running call to the operation `name` means, made with `key`:
/// the server is told, and the call answers that it failed. False when the
/// operation's server is not connected; a call that already ended is left
/// alone.
pub fn cancel(served: Servers, name: String, key: String) -> Bool {
  case resolve(served, name) {
    Ok(#(_, link)) ->
      case connection.current(link) {
        Some(server) -> {
          client.cancel_call(server.client, key)
          True
        }
        None -> False
      }
    Error(_) -> False
  }
}

/// The server's result as JSON, and whether the server is legacy (`Called`).
fn call_link(
  link: Link,
  operation: catalogue.Operation,
  arguments: String,
  key: String,
  forward: fn(progress.Progress) -> Nil,
  advice: dispatch.Advice,
) -> Result(#(String, Bool), String) {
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
          case timed_dispatch(operation, server, arguments, key, forward) {
            Ok(value) ->
              dispatch.encode_result(value)
              |> result.map(fn(text) { #(text, !client.modern(server.client)) })
            Error(client.Timeout) ->
              Error(
                "MCP request timed out; outcome unknown. Inspect effects before any retry.",
              )
            Error(client.Unauthorized(reason)) ->
              Error(advice.call(name, reason))
            Error(_) ->
              Error(
                "MCP request failed; outcome unknown. Inspect effects before any retry.",
              )
          }
        connection.NeedsSignIn(reason) -> Error(advice.call(name, reason))
        connection.Unavailable -> Error(dispatch.unavailable(name))
      }
  }
}

/// `name`'s opened server in this bundle, for a request beside its
/// operations, waiting while its connector dials. `not_found` when the
/// bundle has no server of that name.
pub fn server(
  served: Servers,
  name: String,
) -> Result(endpoint.Endpoint, #(String, String)) {
  use link <- result.try(find_server(served, name))
  case connection.request(link) {
    connection.Available(server) -> Ok(server)
    connection.NeedsSignIn(reason) ->
      Error(#("mcp", served.advice.call(name, reason)))
    connection.Unavailable -> Error(#("mcp", dispatch.unavailable(name)))
  }
}

fn find_server(
  served: Servers,
  name: String,
) -> Result(Link, #(String, String)) {
  list.find(served.links, fn(link) { connection.name(link) == name })
  |> result.replace_error(#(
    "not_found",
    "MCP server " <> name <> " is not available in this session",
  ))
}

/// What the caller of a dispatched call hears while it waits.
type Heard {
  Finished(Result(Dynamic, client.Failure))
  Progressed(progress.Progress)
  WorkerDown
}

/// Runs the call in a worker this caller kills, closing the server's client
/// with it, once the worker has gone the operation's timeout without an
/// answer or progress, or past the server's ceiling: a request the server never
/// answered leaves its connection in an unknown state. The client expires the
/// request itself just before, so this stops a client that stopped answering.
pub fn timed_dispatch(
  operation: catalogue.Operation,
  server: endpoint.Endpoint,
  arguments: Dynamic,
  key: String,
  forward: fn(progress.Progress) -> Nil,
) -> Result(Dynamic, client.Failure) {
  let ceiling = int.max(operation.timeout, servers.call_ceiling(server.config))
  let results = process.new_subject()
  let progressed = process.new_subject()
  let report = process.send(progressed, _)
  let reporting = client_progress.Reporting(ceiling:, key:, report:)
  let worker =
    network_context.spawn_unlinked(fn() {
      albedo_protect.attempt(fn() {
        dispatch.dispatch(operation, server.client, arguments, reporting)
      })
      |> result.unwrap(Error(lost))
      |> process.send(results, _)
    })
  let monitor = process.monitor(worker)
  let selector =
    process.new_selector()
    |> process.select_map(results, Finished)
    |> process.select_map(progressed, Progressed)
    |> process.select_specific_monitor(monitor, fn(_) { WorkerDown })
  // Reports come at most a gap apart however often the server reports, so
  // the wait between them is never shorter than one.
  let idle =
    albedo_clock.delay_ms(
      int.max(operation.timeout, client_progress.report_gap_ms) + 250,
    )
  let deadline =
    albedo_clock.monotonic_ms() + albedo_clock.delay_ms(ceiling + 250)
  let waiting = Waiting(selector, idle, deadline, forward)
  case await_dispatch(waiting) {
    Ok(result) -> {
      process.demonitor_process(monitor)
      result
    }
    Error(Nil) -> {
      albedo_process.unlink_and_kill(worker)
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

/// What a dispatching caller waits on: the worker's messages, how long it may
/// go without one, the monotonic time it gives up at in all, and where the
/// progress it hears goes.
type Waiting {
  Waiting(
    selector: process.Selector(Heard),
    idle: Int,
    deadline: Int,
    forward: fn(progress.Progress) -> Nil,
  )
}

/// The dispatched call's result, waiting `idle` ms again after each progress
/// report, which it forwards, and never past `deadline`. Error when the wait
/// runs out.
fn await_dispatch(
  waiting: Waiting,
) -> Result(Result(Dynamic, client.Failure), Nil) {
  let left = waiting.deadline - albedo_clock.monotonic_ms()
  let wait = int.max(int.min(waiting.idle, left), 0)
  case process.selector_receive(waiting.selector, wait) {
    Ok(Progressed(update)) -> {
      waiting.forward(update)
      await_dispatch(waiting)
    }
    Ok(Finished(result)) -> Ok(result)
    Ok(WorkerDown) -> Ok(Error(lost))
    Error(Nil) -> Error(Nil)
  }
}

const lost = client.Lost("the MCP call worker exited")
