//// The kernel's `files.fff` route (albedo-suite): searches go to the
//// daemon-owned FFF worker of the session's host, or of the host a remote
//// kernel names; every other files method goes to upstream's route.

import albedo_json
import albedo_sdk/host
import albedo_sdk/hosts
import albedo_sdk/location
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/json
import gleam/option.{type Option, None, Some}
import gleam/result

/// `files.fff` here, anything else through `fallback`.
pub fn route(
  fallback: fn(host.Context, String, Dynamic) ->
    Result(json.Json, #(String, String)),
) -> fn(host.Context, String, Dynamic) -> Result(json.Json, #(String, String)) {
  fn(context: host.Context, method: String, args: Dynamic) {
    case method {
      "files.fff" -> {
        let target = case location.parse(context.workspace) {
          Ok(location.Remote(..) as at) ->
            location.ssh_target(at) |> option.from_result
          _ -> None
        }
        search(target, args)
        |> result.map_error(fn(message) { #("fff", message) })
      }
      _ -> fallback(context, method, args)
    }
  }
}

fn search(
  default_target: Option(String),
  args: Dynamic,
) -> Result(json.Json, String) {
  use target <- result.try(
    decode.run(
      args,
      decode.optional_field(
        "_fff_target",
        default_target,
        decode.optional(decode.string),
        decode.success,
      ),
    )
    |> result.replace_error("invalid FFF host"),
  )
  let connection = case target {
    None -> Ok(#("local", [], None))
    Some(target) -> {
      remote_host(target) |> result.map_error(hosts.describe(target, _))
    }
  }
  use #(key, argv, auth) <- result.try(connection)
  use value <- result.try(native_search(key, argv, auth, args))
  json.parse(value, decode.dynamic)
  |> result.map(albedo_json.to_json)
  |> result.replace_error("FFF worker returned invalid JSON")
}

@external(erlang, "albedo_fff", "remote")
fn remote_host(
  target: String,
) -> Result(#(String, List(String), Option(String)), hosts.Failure)

@external(erlang, "albedo_fff", "search")
fn native_search(
  key: String,
  argv: List(String),
  auth: Option(String),
  args: Dynamic,
) -> Result(String, String)
