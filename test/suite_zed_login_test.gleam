import albedo/platform/accounts/oauth_test
import albedo_clock
import albedo_ext_zed/extension as zed
import albedo_ext_zed/quota as zed_quota
import albedo_ext_zed/stream as zed_stream
import albedo_ext_zed/wire
import albedo_model as types
import albedo_openai as openai_api
import albedo_sdk/extension
import albedo_sdk/oauth
import albedo_sdk/oauth_confirmation
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/json
import gleam/list
import gleam/option.{None, Some}
import gleeunit/should

@external(erlang, "albedo_zed_login_test", "run")
fn native() -> Nil

pub fn main() -> Nil {
  let plugins = zed.extension().plugins
  let assert Some(extension.LoginPlugin(login)) =
    list.find(plugins, fn(plugin) {
      case plugin {
        extension.LoginPlugin(_) -> True
        _ -> False
      }
    })
    |> option.from_result
  // The extension's own record, not a fixture copy: a regression in the Zed
  // wiring has to fail here, and the shared-engine cases below cannot see it.
  login.provider |> should.equal("zed")
  login.store |> should.equal("zed")
  login.label |> should.equal("add Zed account")
  login.kind |> should.equal(oauth.Model)
  let assert oauth.Device(_) = login.callback
  // Account naming is the native one: user and organization from the callback.
  let assert Ok(credential) =
    json.parse(
      "{\"user_id\":\"42\",\"github_login\":\"github-user\",\"organization_id\":\"org-42\"}",
      decode.dynamic,
    )
  let account = login.account(credential)
  account.id |> should.equal("42:org-42")
  account.label |> should.equal("github-user")
  oauth_test.a_pasted_redirect_races_the_callback_test()
  oauth_test.a_paste_the_sign_in_cannot_take_asks_for_another_test()
  oauth_test.a_device_code_flow_publishes_instructions_and_completes_test()
  stray_input_keeps_the_confirmation_deadline()
  native()
}

/// Input other than `confirm` does not extend the wait past the sign-in's
/// expiry: twelve stray inputs 40 ms apart would keep a resetting 200 ms wait
/// open for about 680 ms.
fn stray_input_keeps_the_confirmation_deadline() -> Nil {
  let flow = process.self()
  process.spawn(fn() { stray(flow, 12) })
  let started = albedo_clock.monotonic_ms()
  oauth_confirmation.awaited(Ok(Ok(200)))
  |> should.equal(Error("Confirmation expired"))
  { albedo_clock.monotonic_ms() - started < 400 } |> should.be_true
  // The rest of the stray input must not reach the cases that follow.
  // nolint: albedo_test_sleep -- settle window that drains the remaining stray input
  process.sleep(400)
  flush_input()
}

fn flush_input() -> Nil {
  case
    process.new_selector()
    |> oauth.select_input(fn(_) { Nil })
    |> process.selector_receive(0)
  {
    Ok(Nil) -> flush_input()
    Error(Nil) -> Nil
  }
}

fn stray(flow: process.Pid, left: Int) -> Nil {
  case left {
    0 -> Nil
    _ -> {
      // nolint: albedo_test_sleep -- spaces stray inputs to test the confirmation deadline
      process.sleep(40)
      oauth.send_input(flow, "not confirm")
      stray(flow, left - 1)
    }
  }
}

pub fn header_case(endpoint: String) -> Nil {
  let request = openai_api.request("fixture-model", [types.User("hello")])
  let request = types.Request(..request, max_output_tokens: Some(512))
  let assert Ok(exchange) =
    wire.encode("anthropic", endpoint, "fixture-jwt", "session", request)
  let assert Error(types.Refused(types.CredentialRejected, Some(401), _)) =
    zed_stream.exchange("anthropic", exchange, request, fn(_) { types.Continue })
  Nil
}

@external(erlang, "albedo_zed", "route")
fn route(
  home: String,
  endpoint: String,
  token: String,
  model: String,
) -> Result(String, String)

pub fn inference(
  home: String,
  endpoint: String,
  token: String,
  emit: fn(types.Event) -> types.Control,
) -> Result(types.Turn, types.Error) {
  let request =
    openai_api.request("browser-fixture-model", [types.User("hello")])
  let request = types.Request(..request, max_output_tokens: Some(512))
  let assert Ok(provider) = route(home, endpoint, token, request.model)
  let assert Ok(exchange) =
    wire.encode(provider, endpoint, token, "clean-home-session", request)
  zed_stream.exchange(provider, exchange, request, emit)
}

pub fn quota_case() -> Nil {
  let credential =
    json.object([
      #("kind", json.string("oauth")),
      #("accountId", json.string("42")),
      #("access", json.string("quota-fixture-secret")),
    ])
  let assert Ok(report) = zed_quota.fetch(credential)
  assert report.error == None
  let assert [limit] = report.limits
  assert limit.id == "edit-predictions"
  let assert Ok(missing) = zed_quota.fetch(json.object([]))
  assert missing.error == Some("Zed account credential is unavailable")
  Nil
}
