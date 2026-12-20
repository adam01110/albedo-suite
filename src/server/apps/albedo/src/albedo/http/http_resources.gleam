//// Daemon catalogs, workspace browsing, host observations, storage reports,
//// and usage totals.

import albedo/accounts/quota
import albedo/acp_client/offers
import albedo/acp_client/wire
import albedo/composition/selection
import albedo/http/http_api
import albedo/http/http_wire
import albedo/refusal
import albedo/runtime
import albedo/session/registry.{type Config, type Message}
import albedo/session/session_collection
import albedo/session/session_lookup
import albedo/session/session_provider
import albedo/storage/storage_report
import albedo/usage/stats
import albedo/usage/usage
import albedo/usage/usage_hours
import albedo/usage/usage_profile
import albedo/usage/wrapped
import albedo/workspace/changes
import albedo/workspace/folders
import albedo/workspace/hosts
import albedo/workspace/ssh
import albedo_bytes/scalars
import albedo_bytes/term_codec
import albedo_clock
import albedo_model as types
import albedo_process/within
import albedo_sdk/cache_ttl
import albedo_sdk/extension
import albedo_sdk/hosts as sdk_hosts
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/location
import albedo_sdk/model_facts
import albedo_sdk/profiles as configuration
import albedo_sdk/storage
import albedo_web/etag
import albedo_wire/common
import albedo_wire/hosts as wire_hosts
import albedo_wire/models
import albedo_wire/sessions as wire_sessions
import albedo_wire/storage as wire_storage
import albedo_wire/usage as wire_usage
import albedo_wire/workspaces as wire_workspaces
import gleam/bytes_tree
import gleam/dict
import gleam/dynamic/decode
import gleam/erlang/process.{type Subject}
import gleam/http
import gleam/http/request
import gleam/http/response
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/order
import gleam/result
import gleam/string
import gleam/uri
import mist

pub fn hosts(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, ["target", "limit", "next"]),
    )
    use limit <- result.try(http_api.limit_parameter(parameters, 50))
    use sessions <- result.try(
      registry.list(registry) |> result.map_error(refusal.unavailable),
    )
    let targets = case list.key_find(parameters, "target") {
      Ok(target) -> [target]
      Error(_) -> hosts.targets(list.map(sessions, fn(info) { info.cwd }))
    }
    let revision = etag.strong(json.to_string(json.array(targets, json.string)))
    use offset <- result.try(http_api.page_offset(
      config.token,
      req,
      parameters,
      revision,
      0,
    ))
    let shown = list.drop(targets, offset) |> list.take(limit)
    let next = case offset + list.length(shown) < list.length(targets) {
      True ->
        Some(http_api.continuation_token(
          config.token,
          req,
          parameters,
          revision,
          offset + list.length(shown),
        ))
      False -> None
    }
    Ok(sdk_http_api.reply(
      200,
      wire_hosts.encode_host_page(wire_hosts.HostPage(
        items: list.map(shown, fn(target) {
          host_observation(ssh.observe(target, False))
        }),
        next:,
      )),
    ))
  }
  http_api.answer(outcome)
}

fn host_observation(observation: sdk_hosts.Observation) -> common.Host {
  common.Host(
    step: option.then(observation.step, fn(step) {
      common.host_step_from_string(step) |> option.from_result
    }),
    target: observation.target,
    state: common.host_state_from_string(observation.state)
      |> result.unwrap(common.HostStateUnknown),
    detail: option.map(observation.detail, fn(detail) {
      common.SafeReason(
        code: observation.state,
        detail: scalars.take(detail, 4096),
      )
    }),
    observed_at: None,
    os: option.map(observation.host, fn(host) { host.os }),
    architecture: option.map(observation.host, fn(host) { host.arch }),
    home: option.map(observation.host, fn(host) { host.home }),
    authentication: option.map(observation.control, fn(control) {
      common.HostAuthentication(
        instructions: "Authenticate this SSH target in a terminal, then start a new probe.",
        ssh_target: observation.target,
        control_path: Some(control),
      )
    }),
  )
}

/// `GET /usage`: what the provider calls used over the last `days` days (7 by
/// default, at most 90), a day being the client's own: `utc_offset_minutes` is
/// how far ahead of UTC its clock runs. `days` has one total for each, `lines`
/// one for each profile, account and model over the whole window, and `scopes`
/// every provider and account the window saw, which is what `provider` and
/// `account` choose from. `provider` narrows the days and lines to one
/// provider's rows, and `account` to one account of it; neither narrows
/// `scopes`, so a client still learns what it could show. An empty `account` is
/// a provider without an account pool, and an account needs the provider it
/// belongs to.
/// The newest reading of every limit of every account the daemon polls.
pub fn quota_latest(
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use _ <- result.try(http_api.json_parameters(req, []))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use readings <- result.try(
      quota.latest(runtime.ledger(host))
      |> result.map_error(refusal.unavailable),
    )
    Ok(sdk_http_api.reply(
      200,
      wire_usage.encode_quota_latest(wire_usage.QuotaLatest(
        items: list.take(readings, 200) |> list.map(quota_observation),
      )),
    ))
  })
}

/// Saved readings newest first, optionally of one limit of one account.
pub fn quota_history(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  http_api.answer({
    use parameters <- result.try(
      http_api.json_parameters(req, [
        "limit",
        "next",
        "quota_provider",
        "quota_account",
        "quota_limit",
        "quota_since",
      ]),
    )
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use limit <- result.try(http_api.limit_parameter(parameters, 50))
    use before <- result.try(http_api.page_offset(
      config.token,
      req,
      parameters,
      "",
      0,
    ))
    use filter <- result.try(
      quota.filter_from(parameters) |> result.map_error(sdk_http_api.invalid),
    )
    use samples <- result.try(
      quota.history(runtime.ledger(host), filter, before, limit + 1)
      |> result.map_error(refusal.unavailable),
    )
    let shown = list.take(samples, limit)
    let next = case list.length(samples) > limit, list.last(shown) {
      True, Ok(last) ->
        Some(http_api.continuation_token(
          config.token,
          req,
          parameters,
          "",
          last.id,
        ))
      _, _ -> None
    }
    Ok(sdk_http_api.reply(
      200,
      wire_usage.encode_quota_page(wire_usage.QuotaPage(
        items: list.map(shown, quota_observation),
        next:,
      )),
    ))
  })
}

fn quota_observation(sample: quota.Sample) -> wire_usage.QuotaObservation {
  wire_usage.QuotaObservation(
    sequence: sample.id,
    provider: sample.provider,
    account_id: sample.account,
    limit_id: sample.limit_id,
    label: sample.label,
    plan: sample.plan,
    used_percent: sample.used_percent,
    window_label: sample.window_label,
    window_seconds: sample.window_seconds,
    resets_at: option.map(sample.resets_at, albedo_clock.format_rfc3339),
    scope: sample.scope,
    status: sample.status,
    source: sample.source,
    error: option.map(sample.error, fn(detail) {
      common.SafeReason(
        code: "quota_failed",
        detail: scalars.take(detail, 4096),
      )
    }),
    observed_at: albedo_clock.format_rfc3339(sample.observed_at),
  )
}

pub fn usage_summary(
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, [
        "days",
        "utc_offset_minutes",
        "provider",
        "account",
      ]),
    )
    use days <- result.try(sdk_http_api.integer_parameter(
      parameters,
      "days",
      7,
      // A year of whole weeks, enough for the profile's calendar.
      371,
    ))
    use _ <- result.try(case days > 0 {
      True -> Ok(Nil)
      False ->
        Error(sdk_http_api.invalid("query integer is outside its allowed range"))
    })
    use offset <- result.try(utc_offset(parameters))
    use filter <- result.try(usage_filter(parameters))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    let now = albedo_clock.system_ms()
    use summary <- result.try(
      usage_hours.summary(
        runtime.ledger(host),
        now,
        days,
        offset * 60_000,
        filter,
      )
      |> result.map_error(refusal.unavailable),
    )
    use profile <- result.try(
      usage_profile.read(runtime.ledger(host), now, offset * 60_000)
      |> result.map_error(refusal.unavailable),
    )
    Ok(sdk_http_api.reply(
      200,
      wire_usage.encode_usage_summary(wire_usage.UsageSummary(
        generated_at: albedo_clock.format_rfc3339(now),
        utc_offset_minutes: offset,
        days: list.map(summary.days, usage_day),
        lines: list.map(summary.lines, usage_line),
        scopes: list.map(summary.scopes, usage_scope),
        lines_truncated: summary.lines_truncated,
        scopes_truncated: summary.scopes_truncated,
        profile: Some(usage_profile.to_wire(profile)),
      )),
    ))
  }
  http_api.answer(outcome)
}

/// `GET /stats`: the facts of a calendar year of the client's, or of all time.
pub fn stats_report(
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, ["year", "utc_offset_minutes"]),
    )
    use year <- result.try(case list.key_find(parameters, "year") {
      Ok(value) -> year_value(value) |> result.map(Some)
      Error(Nil) -> Ok(None)
    })
    use offset <- result.try(utc_offset(parameters))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use report <- result.try(
      stats.report(
        runtime.ledger(host),
        runtime.stats_contributions(host),
        albedo_clock.system_ms(),
        year,
        offset,
      )
      |> result.map_error(refusal.unavailable),
    )
    Ok(sdk_http_api.reply(200, wire_usage.encode_stats_report(report)))
  }
  http_api.answer(outcome)
}

/// `GET /wrapped`: a year's wrapped snapshot, starting the job that computes
/// it when it has none fresh for the client's clock.
pub fn wrapped_state(
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, ["year", "utc_offset_minutes"]),
    )
    use offset <- result.try(utc_offset(parameters))
    let now = albedo_clock.system_ms()
    use year <- result.try(case list.key_find(parameters, "year") {
      Ok(value) -> year_value(value)
      Error(Nil) -> Ok(stats.current_year(now, offset))
    })
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use state <- result.try(
      wrapped.state(
        runtime.ledger(host),
        runtime.stats_contributions(host),
        now,
        year,
        offset,
      )
      |> result.map_error(refusal.unavailable),
    )
    Ok(sdk_http_api.reply(200, wire_usage.encode_wrapped_state(state)))
  }
  http_api.answer(outcome)
}

/// `PUT` and `DELETE /wrapped/{year}/seen`: whether a year's wrapped was
/// shown. Both are idempotent.
pub fn wrapped_seen(
  registry: Subject(Message),
  year: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use _ <- result.try(http_api.json_parameters(req, []))
    use _ <- result.try(sdk_http_api.empty_body(req))
    use year <- result.try(year_value(year))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    let ledger = runtime.ledger(host)
    use _ <- result.map(
      case req.method {
        http.Delete -> wrapped.clear_seen(ledger, year)
        _ -> wrapped.mark_seen(ledger, albedo_clock.system_ms(), year)
      }
      |> result.map_error(refusal.unavailable),
    )
    sdk_http_api.no_content()
  }
  http_api.answer(outcome)
}

fn year_value(value: String) -> Result(Int, sdk_http_api.Failure) {
  case int.parse(value) {
    Ok(year) if year >= 2000 && year <= 9999 -> Ok(year)
    _ -> Error(sdk_http_api.invalid("year must be between 2000 and 9999"))
  }
}

fn usage_day(day: usage_hours.Day) -> wire_usage.UsageDay {
  let total = day.total
  wire_usage.UsageDay(
    start: albedo_clock.format_rfc3339(day.start_ms),
    calls: total.calls,
    errors: total.errors,
    input_tokens: total.input_tokens,
    cached_input_tokens: total.cached_input_tokens,
    cache_creation_tokens: total.cache_creation_tokens,
    output_tokens: total.output_tokens,
    reasoning_tokens: total.reasoning_tokens,
  )
}

fn usage_line(line: usage_hours.Line) -> wire_usage.UsageLine {
  let total = line.total
  wire_usage.UsageLine(
    profile: line.profile,
    provider: line.provider,
    account: usage_account(line.account),
    model: line.model,
    calls: total.calls,
    errors: total.errors,
    input_tokens: total.input_tokens,
    cached_input_tokens: total.cached_input_tokens,
    cache_creation_tokens: total.cache_creation_tokens,
    output_tokens: total.output_tokens,
    reasoning_tokens: total.reasoning_tokens,
  )
}

/// One provider and account a usage window saw: what a selector chooses from.
fn usage_scope(scope: usage_hours.Scope) -> wire_usage.UsageScope {
  wire_usage.UsageScope(
    provider: scope.provider,
    account: usage_account(scope.account),
  )
}

/// An empty account is a provider without an account pool, null on the wire.
fn usage_account(account: String) -> Option(String) {
  case account {
    "" -> None
    account -> Some(account)
  }
}

/// What `GET /usage` was asked to count: one provider's rows, and one account of
/// them when `account` is given. An empty account is a provider without an
/// account pool, and an account with no provider to belong to is a mistake,
/// because two providers can label accounts the same way.
fn usage_filter(
  parameters: List(#(String, String)),
) -> Result(usage_hours.Filter, sdk_http_api.Failure) {
  case list.key_find(parameters, "provider") {
    Ok("") -> Error(sdk_http_api.invalid("provider must not be empty"))
    Ok(provider) ->
      Ok(usage_hours.OfProvider(
        provider,
        list.key_find(parameters, "account") |> option.from_result,
      ))
    Error(_) ->
      case list.key_find(parameters, "account") {
        Ok(_) ->
          Error(sdk_http_api.invalid("account needs the provider it belongs to"))
        Error(_) -> Ok(usage_hours.AllScopes)
      }
  }
}

fn utc_offset(
  parameters: List(#(String, String)),
) -> Result(Int, sdk_http_api.Failure) {
  case list.key_find(parameters, "utc_offset_minutes") {
    Error(_) -> Ok(0)
    Ok(value) ->
      case int.parse(value) {
        Ok(minutes) if minutes >= -720 && minutes <= 840 -> Ok(minutes)
        _ ->
          Error(sdk_http_api.invalid(
            "utc_offset_minutes must be between -720 and 840",
          ))
      }
  }
}

/// `target` is the raw path segment: a bracketed IPv6 host arrives
/// percent-encoded (`%5B::1%5D`), so it is decoded before it is parsed.
pub fn probe(
  target: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use _ <- result.try(http_api.json_parameters(req, []))
    use _ <- result.try(sdk_http_api.empty_body(req))
    use target <- result.try(
      uri.percent_decode(target)
      |> result.replace_error(sdk_http_api.invalid(
        "host is not validly encoded",
      )),
    )
    use _ <- result.try(
      location.parse(target <> ":/")
      |> result.replace(Nil)
      |> result.map_error(sdk_http_api.invalid),
    )
    Ok(sdk_http_api.reply(
      202,
      common.encode_host(host_observation(ssh.observe(target, True))),
    ))
  }
  http_api.answer(outcome)
}

/// Longer than the ssh round trip a remote workspace already bounds itself
/// with, so it only ends a local read stuck in the system call.
const folder_read_ms = 30_000

/// A folder read that does not finish is a refused request: a hung mount or a
/// disk under pressure holds the system call, and the request would hold with it.
fn folder_read(
  read: fn() -> Result(a, e),
  refuse: fn(e) -> sdk_http_api.Failure,
) -> Result(a, sdk_http_api.Failure) {
  case within.run(folder_read_ms, read) {
    Ok(found) -> result.map_error(found, refuse)
    Error(Nil) ->
      Error(
        refusal.failure(refusal.WorkspaceUnavailable(
          "the folder did not answer in time",
        )),
      )
  }
}

fn folder_failure(failure: folders.Failure) -> sdk_http_api.Failure {
  let detail =
    json.parse(
      json.to_string(failure.1),
      decode.field("error", decode.string, decode.success),
    )
    |> result.unwrap("workspace is unavailable")
  refusal.failure(case failure.0 {
    400 -> refusal.WorkspaceUnavailableRequest(detail)
    404 -> refusal.WorkspaceNotFound(detail)
    502 -> refusal.WorkspaceGatewayFailed(detail)
    _ -> refusal.WorkspaceUnavailable(detail)
  })
}

pub fn workspaces(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, [
        "location",
        "include",
        "worktree",
        "limit",
        "next",
      ]),
    )
    use limit <- result.try(http_api.limit_parameter(parameters, 50))
    case list.key_find(parameters, "location") {
      Error(_) -> recent_workspaces(config, registry, req, parameters, limit)
      Ok(at) -> workspace_directory(config, req, parameters, limit, at)
    }
  }
  http_api.answer(outcome)
}

fn recent_workspaces(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
  parameters: List(#(String, String)),
  limit: Int,
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use _ <- result.try(case list.key_find(parameters, "include") {
    Error(_) -> Ok(Nil)
    _ -> Error(sdk_http_api.invalid("include requires location"))
  })
  use worktree <- result.try(http_api.boolean_parameter(parameters, "worktree"))
  use host <- result.try(
    registry.host(registry) |> result.map_error(refusal.failure),
  )
  use workspaces <- result.try(
    session_collection.workspaces(runtime.ledger(host), worktree)
    |> result.map_error(refusal.unavailable),
  )
  let revision = etag.strong_bytes(term_codec.encode_deterministic(workspaces))
  use offset <- result.try(http_api.page_offset(
    config.token,
    req,
    parameters,
    revision,
    0,
  ))
  let shown = list.drop(workspaces, offset) |> list.take(limit)
  let next = case offset + list.length(shown) < list.length(workspaces) {
    True ->
      Some(http_api.continuation_token(
        config.token,
        req,
        parameters,
        revision,
        offset + list.length(shown),
      ))
    False -> None
  }
  Ok(sdk_http_api.reply(
    200,
    wire_workspaces.encode_recent_workspace_page(
      wire_workspaces.RecentWorkspacePage(
        items: list.map(shown, fn(entry) {
          wire_workspaces.RecentWorkspace(
            location: entry.location,
            use_count: entry.use_count,
            activity_at: option.map(entry.activity_at, fn(seconds) {
              albedo_clock.format_rfc3339(seconds * 1000)
            }),
          )
        }),
        next:,
      ),
    ),
  ))
}

fn workspace_directory(
  config: Config,
  req: request.Request(BitArray),
  parameters: List(#(String, String)),
  limit: Int,
  at: String,
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use _ <- result.try(case list.key_find(parameters, "worktree") {
    Error(_) -> Ok(Nil)
    _ -> Error(sdk_http_api.invalid("worktree only filters recent workspaces"))
  })
  use #(preview, files) <- result.try(
    workspace_include(list.key_find(parameters, "include")),
  )
  use directory <- result.try(folder_read(
    fn() { folders.directory(at, files) },
    folder_failure,
  ))
  let revision = etag.strong_bytes(term_codec.encode_deterministic(directory))
  use offset <- result.try(http_api.page_offset(
    config.token,
    req,
    parameters,
    revision,
    0,
  ))
  let shown = list.drop(directory.items, offset) |> list.take(limit)
  let next = case offset + list.length(shown) < list.length(directory.items) {
    True ->
      http_api.continuation(
        config.token,
        req,
        parameters,
        revision,
        offset + list.length(shown),
      )
    False -> json.null()
  }
  let host =
    location.parse(directory.location)
    |> result.map(location.ssh_target)
    |> result.unwrap(Error(Nil))
    |> option.from_result
  let fields = [
    #("directory", json.string(directory.location)),
    #("parent", json.nullable(directory.parent, json.string)),
    #("home", json.string(directory.home)),
    #(
      "host",
      json.nullable(host, fn(target) {
        sdk_http_api.host(ssh.observe(target, False))
      }),
    ),
    #("items", json.array(shown, directory_item_json(_, files))),
    #("next", next),
  ]
  use fields <- result.try(case preview {
    False -> Ok(fields)
    True ->
      folder_read(
        fn() { folders.observe_preview(directory.location) },
        folder_failure,
      )
      |> result.map(fn(preview) {
        [
          #("preview", http_wire.workspace_preview(preview, directory.location)),
          ..fields
        ]
      })
  })
  Ok(sdk_http_api.reply(200, json.object(fields)))
}

fn directory_item_json(item: folders.DirectoryItem, files: Bool) -> json.Json {
  let listed = case files {
    False -> []
    True -> [
      #(
        "kind",
        json.string(case item.file {
          True -> "file"
          False -> "directory"
        }),
      ),
      #("size", case item.file {
        True -> json.int(item.size)
        False -> json.null()
      }),
      #("ignored", json.nullable(item.ignored, json.bool)),
    ]
  }
  json.object([
    #("name", json.string(item.name)),
    #("location", json.string(item.location)),
    #("vcs", json.nullable(item.vcs, json.string)),
    #("modified_at", http_wire.timestamp(item.modified * 1000)),
    #("hidden", json.bool(item.hidden)),
    ..listed
  ])
}

/// Whether `include` asks for the preview and for files: `preview`,
/// `files`, or both comma-separated.
fn workspace_include(
  include: Result(String, Nil),
) -> Result(#(Bool, Bool), sdk_http_api.Failure) {
  case include {
    Error(Nil) -> Ok(#(False, False))
    Ok(include) ->
      string.split(include, ",")
      |> list.try_fold(#(False, False), fn(wanted, part) {
        case part {
          "preview" -> Ok(#(True, wanted.1))
          "files" -> Ok(#(wanted.0, True))
          _ -> Error(sdk_http_api.invalid("unknown workspace include"))
        }
      })
  }
}

/// A session checkout's changes against a base, read on the machine the
/// workspace is on. The ETag hashes the answer, so a client polling with
/// `If-None-Match` gets 304 while nothing changed.
pub fn changes(
  registry: Subject(Message),
  id: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(http_api.json_parameters(req, ["base"]))
    use base <- result.try(case list.key_find(parameters, "base") {
      Error(Nil) | Ok("uncommitted") -> Ok(changes.Uncommitted)
      Ok("upstream") -> Ok(changes.Upstream)
      Ok(_) ->
        Error(sdk_http_api.invalid("base must be uncommitted or upstream"))
    })
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use info <- result.try(
      session_lookup.info(storage.host(runtime.ledger(host)), id)
      |> result.map_error(refusal.failure),
    )
    use workspace <- result.try(
      location.parse(info.cwd)
      |> result.map_error(fn(why) {
        refusal.failure(refusal.WorkspaceUnavailable(why))
      }),
    )
    use found <- result.try(
      changes.read(workspace, base) |> result.map_error(changes_failure),
    )
    let body = fitted(found)
    let encoded = json.to_string(body)
    let etag = etag.strong(encoded)
    Ok(
      case request.get_header(req, "if-none-match") == Ok(etag) {
        True ->
          response.new(304)
          |> response.set_header("cache-control", "no-store")
          |> response.set_body(mist.Bytes(bytes_tree.new()))
        False -> sdk_http_api.raw(200, encoded)
      }
      |> response.set_header("etag", etag),
    )
  }
  http_api.answer(outcome)
}

/// The answer's JSON, with the diff budget cut further when paths and
/// escaping would carry it past the response limit.
fn fitted(found: changes.Changes) -> json.Json {
  let body = changes_json(found)
  let over = sdk_http_api.encoded_size(body) - sdk_http_api.response_limit
  case over > 0 {
    False -> body
    True -> {
      let spent = changes.spend(found, changes.budget - over - 65_536)
      changes_json(spent)
    }
  }
}

fn changes_json(found: changes.Changes) -> json.Json {
  wire_sessions.encode_checkout_changes(wire_sessions.CheckoutChanges(
    checkout: wire_sessions.CheckoutChangesCheckout(
      kind: wire_sessions.checkout_changes_checkout_kind_from_string(found.kind)
        |> result.unwrap(wire_sessions.CheckoutChangesCheckoutKindGit),
      root: found.root,
      head: found.head,
      branch: found.branch,
    ),
    base: wire_sessions.CheckoutChangesBase(
      spec: case found.base {
        changes.Uncommitted -> wire_sessions.CheckoutChangesBaseSpecUncommitted
        changes.Upstream -> wire_sessions.CheckoutChangesBaseSpecUpstream
      },
      label: found.label,
      commit: found.commit,
    ),
    files: list.map(found.files, fn(file) {
      wire_sessions.ChangedFile(
        path: file.path,
        old_path: file.old_path,
        status: case file.status {
          changes.Modified -> wire_sessions.ChangedFileStatusModified
          changes.Added -> wire_sessions.ChangedFileStatusAdded
          changes.Deleted -> wire_sessions.ChangedFileStatusDeleted
          changes.Renamed -> wire_sessions.ChangedFileStatusRenamed
          changes.Untracked -> wire_sessions.ChangedFileStatusUntracked
        },
        added: file.added,
        removed: file.removed,
        binary: file.binary,
        diff: option.from_result(file.diff),
        omitted: case file.diff {
          Ok(_) -> None
          Error(changes.Binary) -> Some(wire_sessions.ChangedFileOmittedBinary)
          Error(changes.TooLarge) ->
            Some(wire_sessions.ChangedFileOmittedTooLarge)
          Error(changes.OverBudget) ->
            Some(wire_sessions.ChangedFileOmittedBudget)
        },
      )
    }),
    truncated: found.truncated,
  ))
}

fn changes_failure(failure: changes.Failure) -> sdk_http_api.Failure {
  case failure {
    changes.NotARepository(detail) ->
      refusal.failure(refusal.NotARepository(detail))
    changes.NoUpstream(detail) -> refusal.failure(refusal.NoUpstream(detail))
    changes.TimedOut(detail) -> refusal.failure(refusal.VcsTimeout(detail))
    changes.CommandFailed(detail) -> refusal.failure(refusal.VcsFailed(detail))
    changes.Unavailable(failure) -> folder_failure(failure)
  }
}

/// A UTF-8 text file in a session's workspace, read on the machine the
/// workspace is on.
pub fn file(
  registry: Subject(Message),
  id: String,
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(http_api.json_parameters(req, ["path"]))
    use path <- result.try(
      list.key_find(parameters, "path")
      |> result.replace_error(sdk_http_api.invalid("path is required")),
    )
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use info <- result.try(
      session_lookup.info(storage.host(runtime.ledger(host)), id)
      |> result.map_error(refusal.failure),
    )
    use workspace <- result.try(
      location.parse(info.cwd)
      |> result.map_error(fn(why) {
        refusal.failure(refusal.WorkspaceUnavailable(why))
      }),
    )
    use file <- result.try(folder_read(
      fn() { folders.read_file(workspace, path) },
      file_failure,
    ))
    let body =
      wire_sessions.encode_session_file(wire_sessions.SessionFile(
        path: file.location,
        size: file.size,
        modified_at: albedo_clock.format_rfc3339(file.modified * 1000),
        text: file.text,
      ))
    // Escaping can carry a file within the read limit past the response one.
    case sdk_http_api.encoded_size(body) > sdk_http_api.response_limit {
      True ->
        Error(
          refusal.failure(refusal.FileTooLarge(
            file.location <> " is too large to answer as JSON",
          )),
        )
      False -> Ok(sdk_http_api.reply(200, body))
    }
  }
  http_api.answer(outcome)
}

fn file_failure(failure: folders.FileFailure) -> sdk_http_api.Failure {
  case failure {
    folders.BadPath(detail) -> sdk_http_api.invalid(detail)
    folders.NotAFile(location, why) ->
      refusal.failure(refusal.FileNotFound(location <> " " <> why))
    folders.TooLarge(location, size) ->
      refusal.failure(refusal.FileTooLarge(
        location
        <> " is "
        <> int.to_string(size)
        <> " bytes, over the "
        <> int.to_string(folders.file_limit)
        <> " byte limit",
      ))
    folders.NotText(location) -> refusal.failure(refusal.FileNotText(location))
    folders.FileUnavailable(failure) -> folder_failure(failure)
  }
}

pub fn models(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, [
        "view",
        "extension",
        "host",
        "model",
        "provider_profile",
        "session",
        "initial",
        "provider",
        "endpoint",
        "limit",
        "next",
      ]),
    )
    use limit <- result.try(http_api.limit_parameter(parameters, 50))
    let view = list.key_find(parameters, "view") |> result.unwrap("catalogue")
    case view {
      "cache-policy" -> models_cache_policy(config, req, parameters, limit)
      "catalogue" -> models_catalogue(config, registry, req, parameters, limit)
      _ -> Error(sdk_http_api.invalid("unknown model view"))
    }
  }
  http_api.answer(outcome)
}

fn models_cache_policy(
  config: Config,
  req: request.Request(BitArray),
  parameters: List(#(String, String)),
  limit: Int,
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use _ <- result.try(
    case
      list.any(parameters, fn(pair) {
        list.contains(["provider", "provider_profile", "endpoint"], pair.0)
      })
    {
      True ->
        Error(sdk_http_api.invalid(
          "cache-policy does not accept provider parameters",
        ))
      False -> Ok(Nil)
    },
  )
  let table = cache_ttl.table()
  let revision = etag.strong(json.to_string(cache_ttl.table_json(table)))
  use offset <- result.try(http_api.page_offset(
    config.token,
    req,
    parameters,
    revision,
    0,
  ))
  let shown = list.drop(table.entries, offset) |> list.take(limit)
  let next = case offset + list.length(shown) < list.length(table.entries) {
    True ->
      Some(http_api.continuation_token(
        config.token,
        req,
        parameters,
        revision,
        offset + list.length(shown),
      ))
    False -> None
  }
  let matched =
    cache_ttl.lookup(
      list.key_find(parameters, "extension") |> result.unwrap(""),
      list.key_find(parameters, "host") |> result.unwrap(""),
      list.key_find(parameters, "model") |> result.unwrap(""),
    )
  Ok(sdk_http_api.reply(
    200,
    models.encode_cache_policy_page(models.CachePolicyPage(
      entries: list.map(shown, cache_policy_entry),
      layers: list.map(table.layers, cache_policy_layer),
      matched: option.map(matched, cache_policy_entry),
      next:,
    )),
  ))
}

// The layer names are the fixed list `model_facts` loads, which the contract
// enumerates, so the fallbacks below are not reached.

fn cache_policy_layer(layer: model_facts.Layer) -> models.CachePolicyLayer {
  models.CachePolicyLayer(
    name: models.cache_policy_layer_name_from_string(layer.name)
      |> result.unwrap(models.CachePolicyLayerNameLocal),
    path: layer.path,
    loaded: layer.loaded,
    error: option.map(layer.error, fn(detail) {
      common.SafeReason(
        code: "cache_policy_layer_failed",
        detail: scalars.take(detail, 4096),
      )
    }),
  )
}

fn cache_policy_entry(entry: cache_ttl.Entry) -> models.CachePolicyEntry {
  let model_facts.Match(extension:, host:, model:) = entry.match
  models.CachePolicyEntry(
    id: entry.id,
    layer: models.cache_policy_layer_name_from_string(entry.layer)
      |> result.unwrap(models.CachePolicyLayerNameLocal),
    match: models.CachePolicyEntryMatch(extension:, host:, model:),
    policy: case entry.policy {
      cache_ttl.Refresh -> models.CachePolicyEntryPolicyRefresh
      cache_ttl.Fixed -> models.CachePolicyEntryPolicyFixed
      cache_ttl.Evict -> models.CachePolicyEntryPolicyEvict
      cache_ttl.Unknown -> models.CachePolicyEntryPolicyUnknown
    },
    clock: case entry.clock {
      cache_ttl.Request -> models.CachePolicyEntryClockRequest
      cache_ttl.Response -> models.CachePolicyEntryClockResponse
    },
    tiers: option.map(entry.tiers, fn(tiers) {
      list.map(tiers, fn(tier) {
        models.CachePolicyEntryTiersItem(
          seconds: tier.seconds,
          write: tier.write,
        )
      })
    }),
    read: entry.read,
    survival: option.map(entry.survival, fn(survival) {
      models.CachePolicyEntrySurvival(
        typical: survival.typical,
        max: survival.max,
      )
    }),
    evidence: case entry.evidence {
      cache_ttl.Documented -> models.CachePolicyEntryEvidenceDocumented
      cache_ttl.Measured -> models.CachePolicyEntryEvidenceMeasured
      cache_ttl.Implemented -> models.CachePolicyEntryEvidenceImplemented
      cache_ttl.Folklore -> models.CachePolicyEntryEvidenceFolklore
      cache_ttl.Unverified -> models.CachePolicyEntryEvidenceUnknown
    },
    source: entry.source,
    checked: entry.checked,
    note: entry.note,
  )
}

fn models_catalogue(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
  parameters: List(#(String, String)),
  limit: Int,
) -> Result(response.Response(mist.ResponseData), sdk_http_api.Failure) {
  use _ <- result.try(
    case
      list.any(parameters, fn(pair) {
        list.contains(["extension", "host"], pair.0)
      })
    {
      True ->
        Error(sdk_http_api.invalid("catalogue does not accept cache selectors"))
      False -> Ok(Nil)
    },
  )
  use host <- result.try(
    registry.host(registry) |> result.map_error(refusal.failure),
  )
  use provider <- result.try(catalogue_provider(config.home, parameters))
  let profile =
    list.key_find(parameters, "provider_profile") |> option.from_result
  let listed = catalogue_models(host, config, provider, parameters, profile)
  let session = list.key_find(parameters, "session") |> result.unwrap("")
  let initial = list.key_find(parameters, "initial") |> result.unwrap("")
  use _ <- result.try(validate_catalogue_session(
    host,
    initial,
    session,
    profile,
  ))
  // Resolve the selected account/bearer once: legacy rows trigger at
  // most one unconditional refresh for this page, not one per model.
  let catalog = case profile, provider.2 {
    Some(profile_name), Some(protocol) ->
      runtime.cyber_catalog(
        host,
        session,
        config.home,
        profile_name,
        provider.0,
        protocol,
      )
    _, _ -> None
  }
  let catalog =
    option.map(catalog, fn(snapshot) { result.map(snapshot, dict.from_list) })
  let items =
    list.map(listed, fn(model) {
      catalogue_model(
        model,
        provider.0,
        provider.1,
        model_cyber_access(catalog, model.id),
      )
    })
  let revision =
    etag.strong(json.to_string(json.array(items, models.encode_model)))
  use offset <- result.try(http_api.page_offset(
    config.token,
    req,
    parameters,
    revision,
    0,
  ))
  let shown = list.drop(items, offset) |> list.take(limit)
  let next = case offset + list.length(shown) < list.length(items) {
    True ->
      Some(http_api.continuation_token(
        config.token,
        req,
        parameters,
        revision,
        offset + list.length(shown),
      ))
    False -> None
  }
  Ok(sdk_http_api.reply(
    200,
    models.encode_model_page(models.ModelPage(items: shown, next:)),
  ))
}

fn catalogue_models(
  host: runtime.Runtime,
  config: Config,
  provider: #(String, Option(String), Option(types.Protocol)),
  parameters: List(#(String, String)),
  profile: Option(String),
) -> List(runtime.ListedModel) {
  let asked = list.key_find(parameters, "model") |> option.from_result
  let offered =
    option.then(profile, fn(name) {
      configuration.named(config.home, name)
      |> option.from_result
      |> option.then(fn(saved) {
        // Only a listing asks an agent nothing was reported for. A read
        // about one model is made often, and must not start a program.
        case asked {
          None -> session_provider.asked_agent_offers(host, config.home, saved)
          Some(_) -> session_provider.agent_offers(host, config.home, saved)
        }
      })
    })
  let models = case offered, asked {
    Some(offers), _ -> agent_models(provider.0, offers, asked)
    None, None -> runtime.listed_models(host, provider.0, provider.1)
    None, Some(id) -> {
      let info =
        extension.model_info(
          runtime.global(host) |> result.unwrap([]),
          provider.0,
          id,
          provider.1,
        )
      [
        runtime.ListedModel(
          id,
          info,
          option.map(info, fn(info) { info.efforts }) |> option.unwrap([]),
        ),
      ]
    }
  }

  list.map(models, fn(model) {
    let override =
      option.then(profile, fn(profile) {
        runtime.profile_effort_override(host, config.home, profile, model.id)
      })
    let efforts = option.unwrap(override, model.efforts)
    runtime.ListedModel(..model, efforts: case offered {
      Some(offers) -> offers.efforts(offers, model.id, efforts)
      None -> efforts
    })
  })
}

/// The models of an agent profile, or the one `asked` for: each named as the
/// agent names it, with no other fact. A window, a default effort or a price
/// another catalog lists for the same id belongs to another provider.
fn agent_models(
  provider: String,
  offers: offers.Offers,
  asked: Option(String),
) -> List(runtime.ListedModel) {
  let named = fn(model: wire.Choice) {
    runtime.ListedModel(
      model.value,
      Some(
        extension.ModelInfo(
          ..extension.blank_model(model.value, provider),
          source: "acp profile",
          display_name: Some(model.name),
        ),
      ),
      [],
    )
  }
  case asked {
    None -> list.map(offers.models, named)
    Some(id) -> [
      list.find(offers.models, fn(model) { model.value == id })
      |> result.unwrap(wire.Choice(id, id))
      |> named,
    ]
  }
}

fn catalogue_provider(
  home: String,
  parameters: List(#(String, String)),
) -> Result(
  #(String, Option(String), Option(types.Protocol)),
  sdk_http_api.Failure,
) {
  case
    list.key_find(parameters, "provider_profile"),
    list.key_find(parameters, "provider"),
    list.key_find(parameters, "endpoint")
  {
    Ok(profile), Error(_), Error(_) ->
      configuration.named(home, profile)
      |> result.map(fn(profile) {
        #(
          profile.extension,
          session_provider.profile_endpoint(home, profile.name),
          Some(profile.protocol),
        )
      })
      |> result.map_error(fn(why) {
        refusal.failure(refusal.ProviderUnconfigured(why))
      })
    Error(_), Ok(provider), endpoint ->
      Ok(#(provider, option.from_result(endpoint), None))
    _, _, _ ->
      Error(sdk_http_api.invalid(
        "choose exactly one of provider_profile or provider; endpoint requires provider",
      ))
  }
}

fn validate_catalogue_session(
  host: runtime.Runtime,
  initial: String,
  session: String,
  profile: Option(String),
) -> Result(Nil, sdk_http_api.Failure) {
  case initial, session {
    "", "" -> Ok(Nil)
    "", id ->
      session_lookup.info(storage.host(runtime.ledger(host)), id)
      |> result.map(fn(_) { Nil })
      |> result.map_error(refusal.failure)
    "true", id if id != "" && profile != None ->
      case session_lookup.info(storage.host(runtime.ledger(host)), id) {
        Ok(_) ->
          Error(sdk_http_api.invalid(
            "initial preview requires a new session ID",
          ))
        Error(refusal.SessionNotFound) -> Ok(Nil)
        Error(reason) -> Error(refusal.failure(reason))
      }
    _, _ ->
      Error(sdk_http_api.invalid(
        "initial=true requires session and provider_profile",
      ))
  }
}

fn model_cyber_access(
  catalog: Option(Result(dict.Dict(String, Option(Bool)), String)),
  model_id: String,
) -> Option(Result(Bool, String)) {
  case catalog {
    None -> None
    Some(Error(reason)) -> Some(Error(reason))
    Some(Ok(rows)) ->
      Some(case dict.get(rows, model_id) {
        Error(_) -> Ok(False)
        Ok(Some(available)) -> Ok(available)
        Ok(None) ->
          Error("account catalog does not advertise cyber-access metadata")
      })
  }
}

fn catalogue_model(
  model: runtime.ListedModel,
  provider: String,
  endpoint: Option(String),
  access: Option(Result(Bool, String)),
) -> models.Model {
  let fact = fn(read) { option.then(model.info, read) }
  models.Model(
    cyber_access: Some(cyber_access(access)),
    id: model.id,
    label: model_label(model),
    efforts: list.map(model.efforts, types.effort_name),
    default_effort_source: Some(
      case option.map(model.info, fn(info) { info.default_effort_source }) {
        Some("albedo") -> models.ModelDefaultEffortSourceAlbedo
        _ -> models.ModelDefaultEffortSourceProvider
      },
    ),
    default_effort: option.then(model.info, fn(info) { info.default_effort })
      |> option.map(types.effort_name),
    default_context_tokens: fact(fn(info) { info.context_tokens }),
    effective_context_tokens: selection.window(model.id, model.info),
    max_context_tokens: fact(fn(info) { info.max_context_tokens }),
    max_output_tokens: fact(fn(info) { info.max_output_tokens }),
    input_modalities: option.map(model.info, fn(info) { info.input_modalities })
      |> option.unwrap([]),
    raised: list.contains(selection.raised_caps(), model.id),
    compact_at: selection.compact_at(model.id),
    cache_policy: model_cache_policy(provider, endpoint, model),
    source: option.map(model.info, fn(info) { info.source })
      |> option.unwrap("unknown"),
  )
}

fn cyber_access(
  access: Option(Result(Bool, String)),
) -> models.ModelCyberAccess {
  case access {
    Some(Ok(True)) ->
      models.ModelCyberAccess(
        status: models.ModelCyberAccessStatusSupported,
        detail: None,
      )
    Some(Ok(False)) ->
      models.ModelCyberAccess(
        status: models.ModelCyberAccessStatusUnsupported,
        detail: Some("this account/model does not advertise Daybreak Blue"),
      )
    Some(Error(reason)) ->
      models.ModelCyberAccess(
        status: models.ModelCyberAccessStatusUnknown,
        detail: Some(reason),
      )
    None ->
      models.ModelCyberAccess(
        status: models.ModelCyberAccessStatusUnsupported,
        detail: Some(
          "select a Codex profile to inspect account-specific access",
        ),
      )
  }
}

fn model_label(model: runtime.ListedModel) -> String {
  option.then(model.info, fn(info) { info.display_name })
  |> option.map(string.trim)
  |> option.then(fn(name) {
    case name {
      "" -> None
      _ -> Some(name)
    }
  })
  |> option.unwrap(model.id)
}

fn model_cache_policy(
  provider: String,
  endpoint: Option(String),
  model: runtime.ListedModel,
) -> models.ModelCachePolicy {
  let host =
    option.then(endpoint, fn(endpoint) {
      uri.parse(endpoint)
      |> result.map(fn(uri) { uri.host })
      |> result.unwrap(None)
    })
    |> option.unwrap("")
  let policy = cache_ttl.lookup(provider, host, model.id)
  models.ModelCachePolicy(
    ttl_seconds: option.then(policy, cache_ttl.clock_tier)
      |> option.map(fn(tier) { tier.seconds }),
    source: option.map(policy, fn(policy) { policy.source }),
  )
}

/// One page of `items`, which are ordered by `id`: up to `limit` of those
/// after the id `after` names, and whether more follow. A page resumes after
/// the last id shown, so an item added or deleted between pages cannot void
/// the cursor, repeat an item, or skip one that stayed.
pub fn page_after(
  items: List(a),
  id: fn(a) -> String,
  after: Option(String),
  limit: Int,
) -> #(List(a), Bool) {
  let rest = case after {
    None -> items
    Some(last) ->
      list.drop_while(items, fn(item) {
        string.compare(id(item), last) != order.Gt
      })
  }
  #(list.take(rest, limit), list.length(rest) > limit)
}

pub fn storage(
  config: Config,
  registry: Subject(Message),
  req: request.Request(BitArray),
) -> response.Response(mist.ResponseData) {
  let outcome = {
    use parameters <- result.try(
      http_api.json_parameters(req, ["limit", "sessions_next", "files_next"]),
    )
    use limit <- result.try(http_api.limit_parameter(parameters, 50))
    use host <- result.try(
      registry.host(registry) |> result.map_error(refusal.failure),
    )
    use observed <- result.try(
      storage_report.observe(runtime.ledger(host), config.home)
      |> result.map_error(refusal.unavailable),
    )
    let base = list.filter(parameters, fn(pair) { pair.0 == "limit" })
    let session_parameters =
      storage_page_parameters(parameters, base, "sessions_next")
    // Sessions come ordered by id, so a page resumes after the last id shown:
    // a session written, added or deleted meanwhile cannot void the token.
    use after <- result.try(http_api.page_cursor(
      config.token,
      req,
      session_parameters,
      "sessions",
    ))
    let db = observed.database
    let files = observed.files
    let #(shown, more) =
      page_after(db.sessions, fn(session) { session.id }, after, limit)
    let next = case more, list.last(shown) {
      True, Ok(session) ->
        Some(sdk_http_api.page_token(
          config.token,
          http_api.page_binding(req, base) <> "sessions",
          session.id,
        ))
      _, _ -> None
    }
    let total =
      list.fold(db.sessions, 0, fn(sum, session) { sum + session.bytes })
    let file_items = storage_file_items(files)
    let file_revision =
      etag.strong_bytes(term_codec.encode_deterministic(file_items))
    let file_parameters =
      storage_page_parameters(parameters, base, "files_next")
    use file_offset <- result.try(http_api.page_offset(
      config.token,
      req,
      file_parameters,
      "files" <> file_revision,
      0,
    ))
    let file_shown = list.drop(file_items, file_offset) |> list.take(limit)
    let files_next = case
      file_offset + list.length(file_shown) < list.length(file_items)
    {
      True ->
        Some(http_api.continuation_token(
          config.token,
          req,
          base,
          "files" <> file_revision,
          file_offset + list.length(file_shown),
        ))
      False -> None
    }
    Ok(sdk_http_api.reply(
      200,
      wire_storage.encode_storage_report(wire_storage.StorageReport(
        database: wire_storage.StorageReportDatabase(
          main_file_bytes: files.database,
          wal_bytes: files.wal,
          page_size_bytes: db.page_size,
          page_count: db.page_count,
          free_page_count: db.free_pages,
          used_bytes: { db.page_count - db.free_pages } * db.page_size,
        ),
        sessions: wire_storage.StorageSessionPage(
          items: list.map(shown, fn(session) {
            wire_storage.StorageSession(
              id: session.id,
              title: session.title,
              workspace: session.workspace,
              created_at: option.map(
                session.created_at,
                albedo_clock.format_rfc3339,
              ),
              activity_at: option.map(
                session.activity_at,
                albedo_clock.format_rfc3339,
              ),
              estimated_content_bytes: session.bytes,
            )
          }),
          next:,
          total_count: list.length(db.sessions),
          total_estimated_content_bytes: total,
        ),
        images: wire_storage.StorageReportImages(
          count: db.image_count,
          bytes: db.images,
        ),
        files: wire_storage.StorageFilePage(
          items: list.map(file_shown, fn(item) {
            wire_storage.StorageFile(
              path: item.0.path,
              category: item.1,
              bytes: item.0.bytes,
              modified_at: None,
              cleanup_candidate: True,
              cleanup_reason: Some(item.2),
            )
          }),
          next: files_next,
          totals: wire_storage.StorageFilePageTotals(
            kernel_bytes: files.kernels,
            backup_bytes: files.backups,
            other_bytes: files.other,
            shell_output_bytes: files.shell_output,
            recent_backup_bytes: files.recent_backups,
            recent_backup_count: files.recent_backup_count,
          ),
        ),
        measured_at: albedo_clock.format_rfc3339(usage.now()),
      )),
    ))
  }
  http_api.answer(outcome)
}

fn storage_file_items(
  files: storage_report.Filesystem,
) -> List(#(storage_report.FileBytes, wire_storage.StorageFileCategory, String)) {
  list.map(files.old_kernels, fn(file) {
    #(file, wire_storage.StorageFileCategoryKernel, "old_kernel")
  })
  |> list.append(
    list.map(files.old_backups, fn(file) {
      #(file, wire_storage.StorageFileCategoryBackup, "old_backup")
    }),
  )
}

fn storage_page_parameters(
  parameters: List(#(String, String)),
  base: List(#(String, String)),
  key: String,
) -> List(#(String, String)) {
  case list.key_find(parameters, key) {
    Ok(token) -> [#("next", token), ..base]
    Error(_) -> base
  }
}
