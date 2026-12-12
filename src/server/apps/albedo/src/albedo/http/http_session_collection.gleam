//// Session listing and the bounded invalidation follow the `/events` socket
//// opens.

import albedo/http/http_acp
import albedo/http/http_api
import albedo/http/http_wire
import albedo/observation/bus
import albedo/refusal
import albedo/runtime
import albedo/session
import albedo/session/registry.{type Config, type Message}
import albedo/session/session_collection
import albedo/transfer/moves
import albedo/usage/session_cost
import albedo/usage/usage
import albedo_sdk/http_api as sdk_http_api
import gleam/dict.{type Dict}
import gleam/dynamic/decode
import gleam/erlang/process.{type Subject}
import gleam/http/request
import gleam/http/response
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import mist

fn collection_filter(
  config: Config,
  host: runtime.Runtime,
  parameters: List(#(String, String)),
) -> Result(session_collection.Filter, sdk_http_api.Failure) {
  let value = fn(name) { list.key_find(parameters, name) |> option.from_result }
  let parent = value("parent_id")
  let family = value("family_id")
  let scope = default_scope(value("scope"), parent, family)
  let sort = option.unwrap(value("sort"), "activity")
  use children <- result.try(http_api.boolean_parameter(parameters, "children"))
  use empty <- result.try(http_api.boolean_parameter(parameters, "empty"))
  use _ <- result.try(validate_scope_and_sort(
    scope,
    sort,
    parent,
    family,
    children,
  ))
  use _ <- result.try(validate_parameter_lengths(parameters))
  use archived <- result.try(http_api.boolean_parameter(parameters, "archived"))
  use acp <- result.try(http_api.boolean_parameter(parameters, "acp"))
  use worktree <- result.try(http_api.boolean_parameter(parameters, "worktree"))
  use pinned <- result.try(http_api.boolean_parameter(parameters, "pinned"))
  use needs_reload <- result.try(http_api.boolean_parameter(
    parameters,
    "needs_reload",
  ))
  use #(include_reload, exclude_reload) <- result.try(reload_lists(
    config,
    host,
    needs_reload,
  ))
  Ok(session_collection.Filter(
    scope == "roots",
    parent,
    family,
    value("workspace"),
    value("search"),
    archived,
    acp,
    worktree,
    pinned,
    children,
    empty,
    sort == "frequent",
    include_reload,
    exclude_reload,
  ))
}

fn default_scope(
  explicit: Option(String),
  parent: Option(String),
  family: Option(String),
) -> String {
  option.unwrap(explicit, case parent != None || family != None {
    True -> "all"
    False -> "roots"
  })
}

fn validate_scope_and_sort(
  scope: String,
  sort: String,
  parent: Option(String),
  family: Option(String),
  children: Option(Bool),
) -> Result(Nil, sdk_http_api.Failure) {
  let has_relation = parent != None || family != None
  let bad_relation = parent != None && family != None
  let bad_scope =
    !list.contains(["roots", "all"], scope)
    || { scope == "roots" && { has_relation || children == Some(True) } }
  let bad_sort = !list.contains(["activity", "frequent"], sort)
  case bad_relation || bad_scope || bad_sort {
    True ->
      Error(sdk_http_api.invalid(
        "choose roots/all, one parent or family filter, and an activity/frequent sort; children needs all",
      ))
    False -> Ok(Nil)
  }
}

fn validate_parameter_lengths(
  parameters: List(#(String, String)),
) -> Result(Nil, sdk_http_api.Failure) {
  list.try_each(parameters, fn(parameter) {
    let maximum = case parameter.0 {
      "search" -> 256
      "workspace" -> 4096
      _ -> 16_384
    }
    case sdk_http_api.scalar_prefix(parameter.1, maximum) == parameter.1 {
      True -> Ok(Nil)
      False -> Error(sdk_http_api.invalid(parameter.0 <> " is too long"))
    }
  })
}

fn reload_lists(
  config: Config,
  host: runtime.Runtime,
  needs_reload: Option(Bool),
) -> Result(#(Option(List(String)), List(String)), sdk_http_api.Failure) {
  case needs_reload {
    None -> Ok(#(None, []))
    Some(required) -> {
      use pending <- result.try(
        runtime.needs_reload(host, config.home)
        |> result.map_error(refusal.unavailable),
      )
      case required {
        True -> Ok(#(Some(pending), []))
        False -> Ok(#(None, pending))
      }
    }
  }
}

fn collection_key() -> decode.Decoder(session_collection.Key) {
  use opens <- decode.field("opens", decode.int)
  use activity <- decode.field("activity", decode.int)
  use id <- decode.field("id", decode.string)
  decode.success(session_collection.key(id:, opens:, activity:))
}

pub fn read(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      sdk_http_api.parameters(req, [
        "scope",
        "parent_id",
        "family_id",
        "workspace",
        "search",
        "archived",
        "acp",
        "worktree",
        "pinned",
        "children",
        "empty",
        "needs_reload",
        "sort",
        "limit",
        "next",
      ]),
    )
    use _ <- result.try(sdk_http_api.accepts_json(req))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use filter <- result.try(collection_filter(config, host, parameters))
    page_collection(config, registry, host, req, parameters, filter)
  }
  http_api.answer(outcome)
}

fn page_collection(
  config: Config,
  registry: Subject(Message),
  host: runtime.Runtime,
  req: request.Request(BitArray),
  parameters: List(#(String, String)),
  filter: session_collection.Filter,
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use limit <- result.try(http_api.limit_parameter(parameters, 50))
  let binding = http_api.page_binding(req, parameters)
  use cursor <- result.try(parse_collection_cursor(
    config.token,
    binding,
    parameters,
  ))
  use page <- result.try(
    session_collection.page(runtime.ledger(host), filter, cursor, limit)
    |> result.map_error(refusal.failure),
  )
  let ids = list.map(page.items, fn(item) { item.info.id })
  use workers <- result.try(
    registry.existing_many(registry, ids) |> result.map_error(refusal.failure),
  )
  let now = usage.now()
  let cost = session_cost.totals(runtime.ledger(host), ids)
  use items <- result.try(
    list.try_map(page.items, collection_summary(workers, now, cost, _)),
  )
  let next =
    json.nullable(page.next, fn(key) {
      json.string(sdk_http_api.page_token(
        config.token,
        binding,
        json.to_string(
          json.object([
            #("opens", json.int(key.opens)),
            #("activity", json.int(key.activity)),
            #("id", json.string(key.id)),
          ]),
        ),
      ))
    })
  // The first page carries the cost of every stored session, so a client
  // walking all pages reads the ledger total once.
  let total = case cursor {
    Some(_) -> []
    None -> [
      #(
        "total_cost",
        json.nullable(session_cost.overall(runtime.ledger(host)), fn(total) {
          json.object([
            #("usd", json.float(total.0)),
            #("partial", json.bool(total.1)),
          ])
        }),
      ),
    ]
  }
  let family = case page.family {
    None -> []
    Some(family) -> [
      #(
        "family",
        json.object([
          #("root_id", json.string(family.root_id)),
          #(
            "revision",
            json.string(
              "family-"
              <> family.root_id
              <> "-"
              <> int.to_string(family.revision),
            ),
          ),
        ]),
      ),
    ]
  }
  Ok(sdk_http_api.reply(
    200,
    json.object([
      #("items", json.array(items, fn(value) { value })),
      #("next", next),
      ..list.append(family, total)
    ]),
  ))
}

fn parse_collection_cursor(
  token_secret: String,
  binding: String,
  parameters: List(#(String, String)),
) -> Result(Option(session_collection.Key), sdk_http_api.Failure) {
  case list.key_find(parameters, "next") {
    Error(_) -> Ok(None)
    Ok(token) -> {
      use state <- result.try(
        sdk_http_api.page_state(token_secret, binding, token)
        |> result.replace_error(sdk_http_api.invalid(
          "session continuation does not belong to this query",
        )),
      )
      json.parse(state, collection_key())
      |> result.map(Some)
      |> result.replace_error(sdk_http_api.invalid(
        "invalid session continuation",
      ))
    }
  }
}

fn collection_summary(
  workers: Dict(String, session.Session),
  now: Int,
  cost: fn(String) -> Option(Float),
  durable: session_collection.Item,
) -> Result(json.Json, sdk_http_api.Failure) {
  use live <- result.try(case dict.get(workers, durable.info.id) {
    Error(Nil) -> Ok(None)
    Ok(worker) ->
      case session.summary(worker) {
        Ok(summary) -> Ok(Some(summary))
        Error(reason) ->
          // An unloading session can stop after the lookup.
          case session.alive(worker) {
            True -> Error(refusal.unavailable(reason))
            False -> Ok(None)
          }
      }
  })
  let acp = case durable.acp {
    True -> http_acp.state_field(durable.info.id)
    False -> []
  }
  let moved = moves.moved_fields_from(durable.moved, durable.pending_move)
  let cost = [
    #("session_cost_usd", json.nullable(cost(durable.info.id), json.float)),
  ]
  Ok(http_wire.summary(durable, live, now, list.flatten([acp, cost, moved])))
}

pub fn overflow_batch() -> String {
  json.object([
    #(
      "events",
      json.array(
        [
          json.object([
            #("type", json.string("overflow")),
            #("data", json.object([])),
          ]),
        ],
        fn(value) { value },
      ),
    ),
  ])
  |> json.to_string
}

/// A collection subscription owned by the process that opens it.
pub opaque type Follow {
  Follow(
    config: Config,
    host: runtime.Runtime,
    parameters: List(#(String, String)),
    subscription: bus.Subscription,
  )
}

pub fn open(
  config: Config,
  host: runtime.Runtime,
  parameters: List(#(String, String)),
  notify: fn() -> Nil,
) -> Result(Follow, sdk_http_api.Failure) {
  let subscription = bus.subscribe_filtered(process.self(), notify, [])
  let follow = Follow(config, host, parameters, subscription)
  case refresh(follow) {
    Ok(_) -> Ok(follow)
    Error(reason) -> {
      close(follow)
      Error(reason)
    }
  }
}

fn refresh(follow: Follow) -> Result(Nil, sdk_http_api.Failure) {
  let revision = bus.filter_revision(follow.subscription)
  use filter <- result.try(collection_filter(
    follow.config,
    follow.host,
    follow.parameters,
  ))
  use ids <- result.try(
    session_collection.ids(runtime.ledger(follow.host), filter)
    |> result.map_error(refusal.failure),
  )
  bus.set_filter(follow.subscription, revision, ids)
  Ok(Nil)
}

/// Return the initial batch or queued events; an empty drain returns None.
pub fn next(
  follow: Follow,
  initial: Bool,
) -> Result(Option(String), sdk_http_api.Failure) {
  let batch = case initial {
    True ->
      Ok(Some(
        json.object([
          #(
            "events",
            json.array(
              [
                json.object([
                  #("type", json.string("ready")),
                  #("data", json.object([])),
                ]),
                json.object([
                  #("type", json.string("reset")),
                  #("data", json.object([#("reason", json.string("initial"))])),
                ]),
              ],
              fn(value) { value },
            ),
          ),
        ])
        |> json.to_string,
      ))
    False ->
      case bus.drain(follow.subscription) {
        bus.Overflow -> Error(refusal.unavailable("collection_overflow"))
        bus.Batch(encoded, invalidated) -> {
          use _ <- result.try(case invalidated {
            True -> refresh(follow)
            False -> Ok(Nil)
          })
          // Bus events are already encoded; the batch only joins them.
          Ok(case encoded {
            [] -> None
            _ -> Some("{\"events\":[" <> string.join(encoded, ",") <> "]}")
          })
        }
      }
  }
  use batch <- result.try(batch)
  case
    string.code_unit_size(option.unwrap(batch, ""))
    <= sdk_http_api.response_limit - 1024
  {
    True -> Ok(batch)
    False -> Error(refusal.unavailable("collection_overflow"))
  }
}

pub fn ack(follow: Follow, wake_consumed: Bool) -> Nil {
  bus.rearm(follow.subscription, wake_consumed)
}

pub fn close(follow: Follow) -> Nil {
  bus.unsubscribe(follow.subscription)
}
