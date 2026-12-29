//// The rules of an account patch (albedo-suite): its label, its `enabled`
//// switch, or both. `auth_accounts.patch_account` applies them to the store.

import albedo_sdk/accounts
import albedo_sdk/credential_store.{type Object}
import gleam/bool
import gleam/dict
import gleam/dynamic
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

/// The change a patch makes to a stored credential, or
/// `#(HTTP status, code, message)` for one that is refused. `service` is
/// whether the account is a tool sign-in, which cannot be disabled.
pub fn change(
  label: Option(String),
  enabled: Option(Bool),
  service: Bool,
) -> Result(fn(Object) -> Object, #(Int, String, String)) {
  use <- bool.guard(
    label == None && enabled == None,
    Error(#(400, "invalid_request", "label or enabled is required.")),
  )
  use <- bool.guard(
    !labelled(label),
    Error(#(400, "invalid_request", "label is required.")),
  )
  use <- bool.guard(
    enabled == Some(False) && service,
    Error(#(409, "account_service", "Tool sign-ins cannot be disabled.")),
  )
  Ok(fn(credential) { credential |> relabel(label) |> switch(enabled) })
}

/// Signing in again keeps an account the user disabled switched off.
pub fn keep_switch(
  credential: Object,
  previous: Result(Object, error),
) -> Object {
  case result.map(previous, enabled) {
    Ok(False) -> switch(credential, Some(False))
    _ -> credential
  }
}

/// Whether the user left `credential` switched on.
pub fn enabled(credential: Object) -> Bool {
  !accounts.disabled(credential_store.to_dynamic(credential))
}

fn labelled(label: Option(String)) -> Bool {
  case label {
    Some(label) -> {
      let size = string.code_unit_size(label)
      size > 0 && size <= 256
    }
    None -> True
  }
}

fn relabel(credential: Object, label: Option(String)) -> Object {
  case label {
    Some(label) -> dict.insert(credential, "label", dynamic.string(label))
    None -> credential
  }
}

fn switch(credential: Object, enabled: Option(Bool)) -> Object {
  case enabled {
    Some(False) -> dict.insert(credential, "enabled", dynamic.bool(False))
    Some(True) -> dict.delete(credential, "enabled")
    None -> credential
  }
}
