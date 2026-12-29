//// Provider accounts as the /auth API describes and edits them. The settings
//// store owns persistence. No secret value leaves this module: projections
//// carry public identities, labels, endpoints and limit times.
////
//// Projections are native JSON objects encoded by the native JSON codec, so
//// the wire bytes match the stored terms field for field.

import albedo_bytes/digest
import albedo_bytes/scalars
import albedo_clock
import albedo_json
import albedo_protect
import albedo_sdk/account_patch
import albedo_sdk/accounts as account_pools
import albedo_sdk/credential_store.{type Object}
import albedo_sdk/http_api
import albedo_sdk/key_accounts
import albedo_sdk/key_environment.{type KeyEnvironment}
import albedo_sdk/oauth.{type Account, type Login}
import albedo_sdk/profiles
import albedo_sdk/rotation
import albedo_sdk/settings_store
import gleam/bit_array
import gleam/bool
import gleam/crypto
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string
import gleam/uri

/// An HTTP status, error code, and message.
pub type Failure =
  #(Int, String, String)

// The last millisecond representable by a four-digit RFC 3339 year.
pub const last_rfc3339_ms = 253_402_300_799_999

const storage_unavailable = #(
  503,
  "auth_unavailable",
  "Provider account storage is unavailable.",
)

const sign_in_unavailable = #(
  503,
  "auth_unavailable",
  "Provider sign-in storage is unavailable.",
)

const invalid_creds = #(
  400,
  "invalid_credentials",
  "Provider account storage is invalid.",
)

const invalid_settings = #(
  400,
  "invalid_settings",
  "Provider configuration is invalid.",
)

/// Project saved credentials through this login's account descriptor callback.
/// An unreadable or missing store returns an empty list. The callback must
/// return public metadata and must not expose secrets.
pub fn accounts(home: String, login: Login) -> List(Account) {
  case credential_store.accounts(credential_store.path(home)) {
    Ok(data) ->
      credential_store.values(data, login.store)
      |> list.map(fn(value) { login.account(dyn(value)) })
    Error(_) -> []
  }
}

/// Merge a signed-in account into `creds` without writing. The caller commits
/// it with the login. A credential with the same provider identity replaces
/// the saved one and keeps its public ID. Returns the public ID and the next
/// creds.json document.
pub fn signed_in(
  creds: Dynamic,
  store: String,
  credential: Dynamic,
  account: fn(Dynamic) -> Account,
  raw_id: String,
  provider: String,
) -> Result(#(String, Dynamic), Failure) {
  use creds <- result.try(
    credential_store.object(creds) |> result.replace_error(invalid_creds),
  )
  use saved <- result.try(section(creds, "accounts"))
  let values = credential_store.values(saved, store)
  use others <- result.try(
    list.try_map(values, fn(value) {
      use info <- result.map(describe(account, dyn(value)))
      #(value, info)
    }),
  )
  let matches = fn(pair: #(Object, Account)) { pair.1.id == raw_id }
  let previous = list.find(others, matches) |> result.map(fn(pair) { pair.0 })
  let public_id = case previous {
    Ok(previous) -> existing_id(previous)
    Error(_) -> token()
  }
  use described <- result.try(describe(account, credential))
  use credential <- result.try(
    credential_store.object(credential) |> result.replace_error(invalid_creds),
  )
  // A renamed account keeps its name; a new sign-in is named by its email,
  // told apart from the other accounts of the provider on that email.
  let label = case
    previous |> result.try(dict.get(_, "label")),
    described.email
  {
    Ok(label), _ -> Some(label)
    Error(_), Some(email) ->
      Some(dyn(scalars.take(distinct_label(email, described, others), 256)))
    Error(_), None -> None
  }
  let credential = case label {
    Some(label) -> dict.insert(credential, "label", label)
    None -> credential
  }
  let credential =
    credential
    |> account_patch.keep_switch(previous)
    |> dict.insert("_albedo_account_id", dyn(public_id))
    |> dict.insert(
      "_albedo_account_meta",
      object([
        #("provider", dyn(provider)),
        #("label", dyn(scalars.take(described.label, 256))),
        #("detail", dyn(scalars.take(described.detail, 4096))),
      ]),
    )
  let next = case previous {
    Error(_) -> list.append(values, [credential])
    Ok(_) ->
      list.map(others, fn(pair) {
        case matches(pair) {
          True -> credential
          False -> pair.0
        }
      })
  }
  Ok(#(
    public_id,
    dyn(dict.insert(
      creds,
      "accounts",
      dyn(credential_store.put_values(saved, store, next)),
    )),
  ))
}

/// A new sign-in's label: its email, unless another account of the provider
/// already has that email (several accounts can share one), then the email
/// with the workspace name, else the plan, else `#N`, whichever no other
/// account is labelled with yet. Existing accounts are never renamed.
fn distinct_label(
  email: String,
  described: Account,
  others: List(#(Object, Account)),
) -> String {
  let shared =
    list.filter(others, fn(other) { { other.1 }.email == Some(email) })
  let taken =
    list.map(others, fn(other) {
      case credential_store.text(other.0, "label") {
        Ok(label) -> label
        Error(_) -> { other.1 }.label
      }
    })
  case shared {
    [] -> email
    _ -> {
      let suffixes =
        list.flatten([
          option.to_result(described.workspace, Nil)
            |> result.map(list.wrap)
            |> result.unwrap([]),
          option.to_result(described.plan, Nil)
            |> result.map(list.wrap)
            |> result.unwrap([]),
          ["#" <> int.to_string(list.length(shared) + 1)],
        ])
      suffixes
      |> list.map(fn(suffix) { email <> " · " <> suffix })
      |> list.find(fn(label) { !list.contains(taken, label) })
      |> result.unwrap(
        email <> " · #" <> int.to_string(list.length(others) + 1),
      )
    }
  }
}

/// The saved account's public ID. A hand edit can leave one that is not a
/// string; signing in again replaces it with a fresh ID instead of failing.
fn existing_id(value: Object) -> String {
  credential_store.text(value, "_albedo_account_id")
  |> result.lazy_unwrap(token)
}

fn selected_accounts(
  home: String,
  logins: List(Login),
  keys: KeyEnvironment,
  id: String,
) -> Result(List(Object), Failure) {
  use projected <- result.try(account_projection(home, logins, keys))
  case list.filter(projected, has_id(_, id)) {
    [] -> Error(#(404, "account_unknown", "Unknown provider account."))
    selected -> Ok(selected)
  }
}

fn update_account(
  stored: Object,
  id: String,
  change: fn(Object) -> Object,
) -> Object {
  list.fold(dict.keys(stored), stored, fn(saved, store) {
    let updated =
      list.map(credential_store.values(saved, store), fn(value) {
        case credential_store.field(value, "_albedo_account_id") == dyn(id) {
          True -> change(value)
          False -> value
        }
      })
    credential_store.put_values(saved, store, updated)
  })
}

/// Change a saved account's label by public ID under the settings lock.
/// Environment accounts cannot be renamed. Return the public account as JSON
/// or `#(HTTP status, code, message)` on failure.
pub fn rename_account(
  home: String,
  logins: List(Login),
  id: String,
  label: String,
  keys: KeyEnvironment,
) -> Result(String, Failure) {
  patch_account(home, logins, id, Some(label), None, keys)
}

/// Change a saved account's label, its `enabled` switch, or both, by public
/// ID under the settings lock (albedo-suite). A disabled account stays saved
/// and signed in; rotation and pins skip it. Environment accounts cannot be
/// changed and tool sign-ins cannot be disabled. Return the public account as
/// JSON or `#(HTTP status, code, message)` on failure.
pub fn patch_account(
  home: String,
  logins: List(Login),
  id: String,
  label: Option(String),
  enabled: Option(Bool),
  keys: KeyEnvironment,
) -> Result(String, Failure) {
  use <- locked(home)
  use selected <- result.try(selected_accounts(home, logins, keys, id))
  use <- ensure(
    list.all(selected, fn(account) {
      credential_store.field(account, "source") == dyn("saved")
    }),
    #(409, "account_external", "Environment accounts cannot be changed."),
  )
  let service =
    list.any(selected, fn(account) {
      credential_store.field(account, "kind") == dyn("service")
    })
  use change <- result.try(account_patch.change(label, enabled, service))
  use creds <- result.try(load(home, "creds.json"))
  use stored <- result.try(section(creds, "accounts"))
  let updated = update_account(stored, id, change)
  use Nil <- result.try(case updated == stored {
    True -> Ok(Nil)
    False -> commit_creds(home, creds, updated)
  })
  use projected_after <- result.try(account_projection(home, logins, keys))
  case list.filter(projected_after, has_id(_, id)) {
    [public, ..] -> Ok(albedo_json.encode(dyn(public)))
    [] -> Error(storage_unavailable)
  }
}

/// Drop every recorded limit of the account with public ID `id`, so rotation
/// offers it at once. A saved account loses its marks in creds.json and an
/// environment account the limit this daemon holds for it. Return the public
/// account as JSON or `#(HTTP status, code, message)` on failure.
pub fn clear_limit(
  home: String,
  logins: List(Login),
  id: String,
  keys: KeyEnvironment,
) -> Result(String, Failure) {
  use <- locked(home)
  use selected <- result.try(selected_accounts(home, logins, keys, id))
  use creds <- result.try(load(home, "creds.json"))
  use stored <- result.try(section(creds, "accounts"))
  let updated = update_account(stored, id, account_pools.without_limits)
  use Nil <- result.try(case updated == stored {
    True -> Ok(Nil)
    False -> commit_creds(home, creds, updated)
  })
  list.each(selected, fn(account) {
    case
      decode.run(credential_store.field(account, "provider"), decode.string)
    {
      Ok(provider) -> account_pools.forget_note(provider, id)
      Error(_) -> Nil
    }
  })
  use projected_after <- result.try(account_projection(home, logins, keys))
  case list.filter(projected_after, has_id(_, id)) {
    [public, ..] -> Ok(albedo_json.encode(dyn(public)))
    [] -> Error(storage_unavailable)
  }
}

/// Create an identified key account for a supported key provider. `id` must
/// be a UUIDv7, and the key and endpoint must pass profile validation.
/// Return `#(created, public_account_json)` or `#(HTTP status, code, message)`.
/// An existing identity must match the original submitted intent.
pub fn put_key(
  home: String,
  provider: String,
  id: String,
  endpoint: String,
  key: String,
  label: String,
) -> Result(#(Bool, String), Failure) {
  use <- locked(home)
  use <- ensure(list.contains(key_accounts.providers(), provider), #(
    400,
    "provider_unknown",
    "Key accounts require a key provider.",
  ))
  use <- ensure(
    result.is_ok(http_api.uuid_v7_timestamp(bit_array.from_string(id))),
    #(400, "identity_invalid", "Account identity must be a UUIDv7."),
  )
  let key_size = string.code_unit_size(key)
  use <- ensure(key_size > 0 && key_size <= 16_384, #(
    400,
    "invalid_request",
    "api_key is required.",
  ))
  use <- ensure(endpoint != "", #(
    400,
    "invalid_request",
    "endpoint is required.",
  ))
  use <- ensure(
    string.code_unit_size(endpoint) <= 4096
      && profiles.valid_key_endpoint(endpoint),
    #(
      400,
      "invalid_request",
      "Invalid endpoint: use an http or https URL with a host, and no credentials, query or fragment.",
    ),
  )
  use <- ensure(profiles.valid_api_key(key), #(
    400,
    "invalid_request",
    "Invalid API key: it must not contain spaces or control characters.",
  ))
  let label = case label {
    "" -> rotation.key_label(key)
    _ -> label
  }
  let label_size = string.code_unit_size(label)
  use <- ensure(label_size > 0 && label_size <= 256, #(
    400,
    "invalid_request",
    "label must contain 1 to 256 bytes.",
  ))
  use creds <- result.try(load(home, "creds.json"))
  use saved <- result.try(section(creds, "accounts"))
  let value =
    dict.from_list([
      #("type", dyn("key")),
      #("apiKey", dyn(key)),
      #("endpoint", dyn(endpoint)),
      #("label", dyn(label)),
      #("_albedo_account_id", dyn(id)),
    ])
  let identified =
    dict.keys(saved)
    |> list.flat_map(fn(store) {
      credential_store.values(saved, store)
      |> list.filter(fn(value) {
        credential_store.field(value, "_albedo_account_id") == dyn(id)
      })
      |> list.map(fn(value) { #(store, value) })
    })
  let conflict = #(409, "conflict", "Account identity has different content.")
  use created <- result.try(case identified {
    [] -> {
      insert_new_key(home, creds, saved, provider, key, endpoint, value)
    }
    [#(store, previous)] if store == provider ->
      case dict.take(previous, dict.keys(value)) == value {
        True -> Ok(False)
        False -> Error(conflict)
      }
    _ -> Error(conflict)
  })
  use config <- result.try(load(home, "config.json"))
  let saved_profiles =
    dict.get(config, "providers") |> result.unwrap(dyn(empty()))
  use entries <- result.try(profile_entries(saved_profiles))
  use accounts <- result.try(read_accounts(home))
  case
    key_projection(provider, accounts, entries, dict.new())
    |> list.filter(has_id(_, id))
  {
    [public, ..] -> Ok(#(created, albedo_json.encode(dyn(public))))
    [] -> Error(storage_unavailable)
  }
}

fn insert_new_key(
  home: String,
  creds: Object,
  saved: Object,
  provider: String,
  key: String,
  endpoint: String,
  value: Object,
) -> Result(Bool, Failure) {
  let existing =
    credential_store.values(saved, provider)
    |> list.filter(fn(value) {
      credential_store.field(value, "type") == dyn("key")
      && credential_store.field(value, "apiKey") == dyn(key)
      && credential_store.field(value, "endpoint") == dyn(endpoint)
    })
  case existing {
    [previous, ..] ->
      case credential_store.text(previous, "_albedo_account_id") {
        Ok(previous_id) ->
          Error(#(
            409,
            "key_exists",
            "Key already exists as account " <> previous_id <> ".",
          ))
        Error(Nil) -> Error(#(409, "key_exists", "Key already exists."))
      }
    [] -> {
      credential_store.values(saved, provider)
      |> list.append([value])
      |> credential_store.put_values(saved, provider, _)
      |> commit_creds(home, creds, _)
      |> result.replace(True)
    }
  }
}

/// Read the public authentication resource as serialized JSON under the
/// settings lock. Login declarations supply provider descriptors, and `keys`
/// names the environment key accounts. Errors are `#(HTTP status, code, message)`.
pub fn auth_snapshot(
  home: String,
  logins: List(Login),
  keys: KeyEnvironment,
) -> Result(String, Failure) {
  use <- locked(home)
  let providers =
    list.map(logins, fn(login) {
      object([
        #("id", dyn(login.provider)),
        #("label", dyn(login.label)),
        #("detail", dyn(login.detail)),
        #("kind", dyn(kind(login))),
        #("flows", dyn(oauth.flows(login))),
        #("fields", dyn([])),
        #("terms", terms(login)),
      ])
    })
  use accounts <- result.map(account_projection(home, logins, keys))
  albedo_json.encode(
    object([
      #("providers", dyn(providers)),
      #("accounts", dyn(accounts)),
    ]),
  )
}

fn kind(login: Login) -> String {
  case login.kind {
    oauth.Model | oauth.ModelWithCatalog(_) -> "model"
    oauth.Service -> "service"
  }
}

fn terms(login: Login) -> Dynamic {
  case login.terms {
    None -> credential_store.null()
    Some(oauth.Terms(about, headline, paragraphs)) ->
      object([
        #("id", dyn("terms:" <> login.provider)),
        #("about", dyn(about)),
        #("headline", dyn(headline)),
        #("paragraphs", dyn(paragraphs)),
      ])
  }
}

/// Every account `GET /auth` describes, with its Google project and
/// per-meter limit marks. Secret values are never part of it.
pub fn account_overview(
  home: String,
  logins: List(Login),
  keys: KeyEnvironment,
) -> Result(json.Json, String) {
  let result = {
    use <- locked(home)
    use projected <- result.try(account_projection(home, logins, keys))
    use stored <- result.try(read_accounts(home))
    let credentials =
      dict.keys(stored)
      |> list.flat_map(credential_store.values(stored, _))
      |> list.filter_map(fn(credential) {
        dict.get(credential, "_albedo_account_id")
        |> result.map(fn(id) { #(id, credential) })
      })
      |> dict.from_list
    Ok(
      list.map(projected, fn(account) {
        let credential =
          dict.get(credentials, credential_store.field(account, "id"))
          |> result.unwrap(dict.new())
        dyn(overview(account, credential))
      })
      |> dyn
      |> albedo_json.to_json,
    )
  }
  result.map_error(result, fn(failure) { failure.2 })
}

fn overview(account: Object, credential: Object) -> Object {
  let meters =
    dict.get(credential, "limitedMeters")
    |> result.try(credential_store.object)
    |> result.unwrap(dict.new())
  let project = case credential_store.text(credential, "projectId") {
    Ok(project) if project != "" -> dyn(project)
    _ -> credential_store.null()
  }
  let limited =
    dict.to_list(meters)
    |> list.filter_map(fn(entry) {
      case decode.run(entry.1, decode.int) {
        Ok(until) if until > 0 && until <= last_rfc3339_ms ->
          Ok(#(entry.0, dyn(albedo_clock.format_rfc3339(until))))
        _ -> Error(Nil)
      }
    })
  account
  |> dict.insert("project", project)
  |> dict.insert("limited_meters", object(limited))
}

/// The saved accounts and then the environment key accounts. The caller holds
/// the settings lock. Missing account metadata may be persisted.
pub fn account_projection(
  home: String,
  logins: List(Login),
  keys: KeyEnvironment,
) -> Result(List(Object), Failure) {
  use #(saved, entries) <- result.try(saved_projection(home, logins))
  use environment <- result.map(env_key_projection(home, entries, keys))
  list.append(saved, environment)
}

/// The saved accounts alone, for a caller that never names an environment
/// account, such as a sign-in listing the accounts it created. The caller
/// holds the settings lock.
pub fn saved_accounts(
  home: String,
  logins: List(Login),
) -> Result(List(Dynamic), Failure) {
  use #(saved, _) <- result.map(saved_projection(home, logins))
  list.map(saved, dyn)
}

/// The ids of the OAuth accounts saved in `home`'s creds.json, read without
/// config.json, so a malformed profiles section cannot fail the lookup. The
/// caller holds the settings lock.
pub fn saved_account_ids(home: String) -> Result(List(String), Failure) {
  use saved <- result.map(read_accounts(home))
  dict.keys(saved)
  |> list.flat_map(fn(store) {
    credential_store.values(saved, store)
    |> list.filter_map(fn(credential) {
      use id <- result.try(dict.get(credential, "_albedo_account_id"))
      decode.run(id, decode.string) |> result.replace_error(Nil)
    })
  })
}

fn load(home: String, file: String) -> Result(Object, Failure) {
  settings_store.load(home, file) |> result.replace_error(storage_unavailable)
}

fn section(document: Object, key: String) -> Result(Object, Failure) {
  settings_store.section(document, key)
  |> result.replace_error(storage_unavailable)
}

fn read_accounts(home: String) -> Result(Object, Failure) {
  use creds <- result.try(load(home, "creds.json"))
  section(creds, "accounts")
}

fn saved_projection(
  home: String,
  logins: List(Login),
) -> Result(#(List(Object), List(#(String, Object))), Failure) {
  use creds <- result.try(load(home, "creds.json"))
  use saved <- result.try(section(creds, "accounts"))
  use config <- result.try(load(home, "config.json"))
  let saved_profiles =
    dict.get(config, "providers") |> result.unwrap(dyn(empty()))
  use entries <- result.try(profile_entries(saved_profiles))
  use updated <- result.try(
    list.try_fold(logins, saved, fn(accounts, login) {
      use values <- result.map(
        list.try_map(credential_store.values(accounts, login.store), fn(value) {
          use <- bool.guard(
            credential_store.field(value, "type") == dyn("key"),
            Ok(value),
          )
          use info <- result.map(describe(login.account, dyn(value)))
          value
          |> dict.insert(
            "_albedo_account_id",
            dict.get(value, "_albedo_account_id")
              |> result.lazy_unwrap(fn() { dyn(token()) }),
          )
          |> dict.insert(
            "_albedo_account_meta",
            object([
              #("provider", dyn(login.provider)),
              #("label", dyn(scalars.take(info.label, 256))),
              #("detail", dyn(scalars.take(info.detail, 4096))),
              #("kind", dyn(kind(login))),
            ]),
          )
        }),
      )
      credential_store.put_values(accounts, login.store, values)
    }),
  )
  use Nil <- result.try(case updated == saved {
    True -> Ok(Nil)
    False -> commit_creds(home, creds, updated)
  })
  // Providers project the credentials as published, including their saved IDs.
  use described <- result.try(
    list.try_fold(dict.keys(updated), dict.new(), fn(acc, store) {
      case list.find(logins, fn(login) { login.store == store }) {
        Error(_) -> Ok(acc)
        Ok(login) ->
          list.try_fold(
            credential_store.values(updated, store),
            acc,
            fn(acc, value) {
              use <- bool.guard(
                credential_store.field(value, "type") == dyn("key")
                  && !list.contains(key_accounts.providers(), store),
                Ok(acc),
              )
              use info <- result.map(describe(login.account, dyn(value)))
              dict.insert(acc, #(store, value), info)
            },
          )
      }
    }),
  )
  let oauth_accounts =
    dict.keys(updated)
    |> list.sort(string.compare)
    |> list.flat_map(fn(store) {
      credential_store.values(updated, store)
      |> list.filter_map(fn(credential) {
        project_oauth_account(
          credential,
          dict.get(described, #(store, credential)),
          entries,
        )
      })
    })
  let key_accounts =
    list.flat_map(key_accounts.providers(), fn(store) {
      key_projection(store, updated, entries, described)
    })
  Ok(#(list.append(oauth_accounts, key_accounts), entries))
}

fn env_key_projection(
  home: String,
  entries: List(#(String, Object)),
  keys: KeyEnvironment,
) -> Result(List(Object), Failure) {
  let providers = key_accounts.providers()
  entries
  |> list.filter_map(fn(entry) {
    let profile = entry.1
    let extension = case dict.get(profile, "extension") {
      Error(_) -> Ok(profiles.default_extension())
      Ok(extension) -> decode.run(extension, decode.string)
    }
    case extension {
      Ok(extension) ->
        case list.contains(providers, extension) {
          True -> Ok(#(extension, text_or(profile, "baseUrl", "")))
          False -> Error(Nil)
        }
      Error(_) -> Error(Nil)
    }
  })
  |> usort
  |> list.try_map(fn(pair) {
    let #(provider, endpoint) = pair
    use values <- result.map(
      albedo_protect.attempt(fn() {
        key_accounts.environment_values(home, provider, endpoint, keys)
      })
      |> result.replace_error(storage_unavailable),
    )
    list.filter_map(values, fn(value) {
      let source = dict.get(value, "source") |> result.unwrap(dyn("saved"))
      key_descriptor(provider, source, credential_store.null(), value, entries)
    })
  })
  |> result.map(fn(groups) { usort(list.flatten(groups)) })
}

/// The string field, `default` when absent or not a string.
fn text_or(value: Object, name: String, default: String) -> String {
  credential_store.text(value, name) |> result.unwrap(default)
}

/// A reported email or plan within the contract's length, else JSON null.
fn reported(value: option.Option(String), limit: Int) -> Dynamic {
  case value {
    Some(text) if text != "" -> dyn(scalars.take(text, limit))
    _ -> credential_store.null()
  }
}

fn expires_at(reported: option.Option(String)) -> Dynamic {
  case option.map(reported, albedo_clock.parse_rfc3339) {
    Some(Ok(at)) if at > 0 && at <= last_rfc3339_ms ->
      dyn(albedo_clock.format_rfc3339(at))
    _ -> credential_store.null()
  }
}

fn limited_until(credential: Object) -> Dynamic {
  case
    decode.run(credential_store.field(credential, "limitedUntil"), decode.int)
  {
    Ok(until) if until > 0 && until <= last_rfc3339_ms ->
      dyn(albedo_clock.format_rfc3339(until))
    _ -> credential_store.null()
  }
}

/// The saved profiles by name, or `invalid_settings` when the providers
/// section or any profile is not an object.
fn profile_entries(
  saved_profiles: Dynamic,
) -> Result(List(#(String, Object)), Failure) {
  use entries <- result.try(
    credential_store.object(saved_profiles)
    |> result.replace_error(invalid_settings),
  )
  dict.to_list(entries)
  |> list.try_map(fn(entry) {
    use profile <- result.map(
      credential_store.object(entry.1)
      |> result.replace_error(invalid_settings),
    )
    #(entry.0, profile)
  })
}

fn rotation_ids(profile: Object) -> List(Dynamic) {
  decode.run(
    credential_store.field(profile, "accountIds"),
    decode.list(decode.dynamic),
  )
  |> result.unwrap([])
}

fn selected_profiles(
  entries: List(#(String, Object)),
  id: Dynamic,
) -> List(String) {
  entries
  |> list.filter(fn(entry) {
    credential_store.field(entry.1, "accountId") == id
  })
  |> list.map(fn(entry) { entry.0 })
  |> list.sort(string.compare)
}

fn rotated_profiles(
  entries: List(#(String, Object)),
  id: Dynamic,
) -> List(String) {
  entries
  |> list.filter(fn(entry) { list.contains(rotation_ids(entry.1), id) })
  |> list.map(fn(entry) { entry.0 })
  |> list.sort(string.compare)
}

fn key_projection(
  store: String,
  saved: Object,
  entries: List(#(String, Object)),
  described: Dict(#(String, Object), Account),
) -> List(Object) {
  credential_store.values(saved, store)
  |> list.filter(fn(credential) {
    credential_store.field(credential, "type") == dyn("key")
  })
  |> list.filter_map(fn(credential) {
    let expiry = case dict.get(described, #(store, credential)) {
      Ok(info) -> expires_at(info.expires_at)
      Error(_) -> credential_store.null()
    }
    key_descriptor(store, dyn("saved"), expiry, credential, entries)
  })
}

/// a key with source `cli` is listed as a `model` account, the rest as `key`.
fn key_descriptor(
  store: String,
  source: Dynamic,
  expires: Dynamic,
  credential: Object,
  entries: List(#(String, Object)),
) -> Result(Object, Nil) {
  use id <- result.try(dict.get(credential, "_albedo_account_id"))
  use label <- result.try(case dict.get(credential, "label") {
    Ok(label) -> Ok(label)
    Error(_) ->
      credential_store.field(credential, "apiKey")
      |> decode.run(key_bytes())
      |> result.map(fn(key) { dyn(rotation.key_bytes_label(key)) })
      |> result.replace_error(Nil)
  })
  let endpoint = credential_store.field(credential, "endpoint")
  let null = credential_store.null()
  Ok(
    dict.from_list([
      #("id", id),
      #("provider", dyn(store)),
      #("label", label),
      #("detail", case endpoint == null {
        True -> dyn("")
        False -> host(endpoint)
      }),
      #("kind", case credential_store.text(credential, "source") {
        Ok("cli") -> dyn("model")
        _ -> dyn("key")
      }),
      #("source", source),
      #("endpoint", endpoint),
      #("limited_until", limited_until(credential)),
      #("expires_at", expires),
      #("email", credential_store.null()),
      #("plan", credential_store.null()),
      #("needs_sign_in", dyn(False)),
      #("enabled", dyn(account_patch.enabled(credential))),
      #("selected_by_profiles", dyn(selected_profiles(entries, id))),
      #("rotated_by_profiles", dyn(rotated_profiles(entries, id))),
    ]),
  )
}

/// A saved key's bytes, read as Erlang reads iodata: a string, or a list of
/// byte values and nested lists. The key label hashes these bytes, so a key a
/// hand edit stored as `[115, 107]` keeps the label of `"sk"`.
fn key_bytes() -> decode.Decoder(BitArray) {
  use <- decode.recursive
  let byte = {
    use value <- decode.then(decode.int)
    case value >= 0 && value <= 255 {
      True -> decode.success(<<value>>)
      False -> decode.failure(<<>>, "Byte")
    }
  }
  decode.one_of(decode.bit_array, [
    decode.list(decode.one_of(byte, [key_bytes()]))
    |> decode.map(bit_array.concat),
  ])
}

/// The endpoint's host, or the endpoint itself when it has none.
fn host(endpoint: Dynamic) -> Dynamic {
  case
    decode.run(endpoint, decode.string)
    |> result.replace_error(Nil)
    |> result.try(uri.parse)
  {
    Ok(uri.Uri(host: Some(host), ..)) -> dyn(host)
    _ -> endpoint
  }
}

/// Remove a saved account by public ID under the settings lock, and take it
/// out of every profile (see `without_account`). The last account of a
/// service with a model sign-in takes the service's profiles with it, the way
/// the first sign-in made one (`joined`): each that names no other account
/// and holds no key of its own is removed, and a default naming one is
/// cleared. A provider without a sign-in keeps its profiles, which hold an
/// endpoint the user wrote. Only an unknown or environment account is
/// refused, as `#(HTTP status, code, message)`.
pub fn remove_account(
  home: String,
  logins: List(Login),
  id: String,
  keys: KeyEnvironment,
) -> Result(Nil, Failure) {
  use <- locked(home)
  use selected <- result.try(selected_accounts(home, logins, keys, id))
  use <- ensure(
    list.all(selected, fn(account) {
      { dict.get(account, "source") |> result.unwrap(dyn("saved")) }
      == dyn("saved")
    }),
    #(409, "account_external", "Environment accounts cannot be changed."),
  )
  use config <- result.try(load(home, "config.json"))
  let saved_profiles =
    dict.get(config, "providers") |> result.unwrap(dyn(empty()))
  use entries <- result.try(profile_entries(saved_profiles))
  use creds <- result.try(load(home, "creds.json"))
  use stored <- result.try(section(creds, "accounts"))
  // Rotation forgets when the account was last given to a session, by the
  // identities selection knows it by: its public ID (keys) and its login's.
  use Nil <- result.try(forget_rotated_account(stored, id, logins))
  let updated =
    list.fold(dict.keys(stored), stored, fn(saved, store) {
      credential_store.values(saved, store)
      |> list.filter(fn(value) {
        credential_store.field(value, "_albedo_account_id") != dyn(id)
      })
      |> credential_store.put_values(saved, store, _)
    })
  // The services this leaves without an account: the account was in the
  // store, nothing is saved there now, and the environment names no key.
  use projected <- result.try(env_key_projection(home, entries, keys))
  let environment = list.map(projected, credential_store.field(_, "provider"))
  let left =
    providers_without_accounts(logins, stored, updated, id, environment)
  use saved_keys <- result.try(section(creds, "providers"))
  let next_profiles =
    list.filter_map(entries, fn(entry) {
      let #(name, profile) = entry
      let profile = without_account(profile, dyn(id))
      case
        list.contains(
          left,
          text_or(profile, "extension", profiles.default_extension()),
        )
        && selects_nothing(profile)
        && !dict.has_key(saved_keys, name)
      {
        True -> Error(Nil)
        False -> Ok(#(name, dyn(profile)))
      }
    })
  // A default naming a removed setup is cleared, as a client's removal does.
  let config = clear_removed_default(config, entries, next_profiles)
  settings_store.commit(
    home,
    dict.from_list([
      #("creds.json", dyn(dict.insert(creds, "accounts", dyn(updated)))),
      #(
        "config.json",
        dyn(
          config
          |> dict.insert("accountsVersion", dyn(2))
          |> dict.insert("providers", object(next_profiles)),
        ),
      ),
    ]),
  )
  |> result.replace_error(storage_unavailable)
}

fn forget_rotated_account(
  stored: Object,
  id: String,
  logins: List(Login),
) -> Result(Nil, Failure) {
  list.try_each(dict.keys(stored), fn(store) {
    credential_store.values(stored, store)
    |> list.filter(fn(value) {
      credential_store.field(value, "_albedo_account_id") == dyn(id)
    })
    |> list.try_each(fn(value) {
      account_pools.forget_account(id)
      case list.find(logins, fn(login) { login.store == store }) {
        Ok(login) -> {
          use info <- result.map(describe(login.account, dyn(value)))
          account_pools.forget_account(info.id)
        }
        Error(_) -> Ok(Nil)
      }
    })
  })
}

fn providers_without_accounts(
  logins: List(Login),
  stored: Object,
  updated: Object,
  id: String,
  environment: List(Dynamic),
) -> List(String) {
  list.filter(logins, fn(login) {
    login.kind != oauth.Service
    && list.any(credential_store.values(stored, login.store), fn(value) {
      credential_store.field(value, "_albedo_account_id") == dyn(id)
    })
    && credential_store.values(updated, login.store) == []
    && !list.contains(environment, dyn(login.provider))
  })
  |> list.map(fn(login) { login.provider })
}

fn clear_removed_default(
  config: Object,
  entries: List(#(String, Object)),
  next_profiles: List(#(String, Dynamic)),
) -> Object {
  let removed = fn(name) {
    list.any(entries, fn(entry) { entry.0 == name })
    && !list.any(next_profiles, fn(entry) { entry.0 == name })
  }
  case decode.run(credential_store.field(config, "active"), decode.string) {
    Ok(active) ->
      case removed(active) {
        True -> dict.insert(config, "active", dyn(""))
        False -> config
      }
    Error(_) -> config
  }
}

/// Whether a profile names no account and holds no key of its own, so it runs
/// on whatever account its service has.
fn selects_nothing(profile: Object) -> Bool {
  credential_store.field(profile, "accountId") == credential_store.null()
  && rotation_ids(profile) == []
  && !has_inline_key(profile)
}

/// The next `config.json` once a new model sign-in `id` for `extension`,
/// saved under `store` in `creds`, joins its service:
///
/// - each profile of the extension with `accountIds` gains it at the end;
/// - each with neither a pin nor a list, nor a saved key, rotates through
///   every saved sign-in of the store, in file order, the new one last;
/// - a missing pin can follow the only saved account on sign-in, including
///   a repeat sign-in, which otherwise leaves existing profiles alone;
/// - when no profile uses the extension, `first` (a model and protocol)
///   creates one named after it (`name`, `name-2`, ...) that rotates through
///   the new account, and it becomes the default when none is set.
///
/// Pure: the caller commits the result with the credential.
pub fn joined(
  config: Dynamic,
  known: Bool,
  creds: Dynamic,
  store: String,
  extension: String,
  id: String,
  first: option.Option(#(String, String)),
) -> Result(Dynamic, Failure) {
  use config <- result.try(
    credential_store.object(config) |> result.replace_error(invalid_settings),
  )
  use creds <- result.try(
    credential_store.object(creds) |> result.replace_error(invalid_creds),
  )
  // A legacy flat config is one profile without a name to join.
  use <- bool.guard(
    !dict.has_key(config, "providers") && dict.has_key(config, "model"),
    Ok(dyn(config)),
  )
  let saved = dict.get(config, "providers") |> result.unwrap(dyn(empty()))
  use entries <- result.try(profile_entries(saved))
  use keys <- result.try(section(creds, "providers"))
  use accounts <- result.try(section(creds, "accounts"))
  let accounts = credential_store.values(accounts, store)
  let signed_in_ids =
    accounts
    |> list.filter(fn(value) {
      credential_store.field(value, "type") != dyn("key")
    })
    |> list.filter_map(fn(value) {
      credential_store.text(value, "_albedo_account_id")
    })
  let own =
    list.filter(entries, fn(entry) {
      text_or(entry.1, "extension", profiles.default_extension()) == extension
    })
  let null = credential_store.null()
  let sole = case accounts, signed_in_ids {
    [_], [only] -> only == id
    _, _ -> False
  }
  let next = case own, first {
    [], Some(#(model, protocol)) -> {
      let name = free_name(extension, entries, 1)
      let profile =
        dict.from_list([
          #("extension", dyn(extension)),
          #("baseUrl", dyn("")),
          #("model", dyn(model)),
          #("protocol", dyn(protocol)),
          #("accountIds", dyn([id])),
          #("rotation", dyn("failover")),
        ])
      let config =
        dict.insert(
          config,
          "providers",
          object([
            #(name, dyn(profile)),
            ..list.map(entries, fn(entry) { #(entry.0, dyn(entry.1)) })
          ]),
        )
      case text_or(config, "active", "") {
        "" -> dict.insert(config, "active", dyn(name))
        _ -> config
      }
    }
    [], None -> config
    _, _ -> {
      let updated =
        list.map(entries, fn(entry) {
          let #(name, profile) = entry
          use <- bool.guard(!list.contains(own, entry), #(name, dyn(profile)))
          let keyed = dict.has_key(keys, name) || has_inline_key(profile)
          let pinned = credential_store.field(profile, "accountId") != null
          let next = case pinned, sole, keyed, known {
            True, True, False, _ -> repair_pin(profile, id)
            False, _, _, False ->
              join_rotation(profile, keyed, id, signed_in_ids)
            _, _, _, _ -> profile
          }
          #(name, dyn(next))
        })
      dict.insert(config, "providers", object(updated))
    }
  }
  Ok(dyn(next))
}

fn project_oauth_account(
  credential: Object,
  description: Result(Account, Nil),
  entries: List(#(String, Object)),
) -> Result(Object, Nil) {
  use <- bool.guard(
    when: credential_store.field(credential, "type") == dyn("key"),
    return: Error(Nil),
  )
  use id <- result.try(dict.get(credential, "_albedo_account_id"))
  use meta_raw <- result.try(dict.get(credential, "_albedo_account_meta"))
  use meta <- result.try(credential_store.object(meta_raw))
  use meta_label <- result.map(dict.get(meta, "label"))
  let label = dict.get(credential, "label") |> result.unwrap(meta_label)
  let #(email, plan, refused, expires) = case description {
    Ok(described) -> {
      #(
        described.email,
        described.plan,
        described.needs_sign_in,
        described.expires_at,
      )
    }
    Error(_) -> #(None, None, False, None)
  }
  meta
  |> dict.insert("id", id)
  |> dict.insert("label", label)
  |> dict.insert("source", dyn("saved"))
  |> dict.insert("endpoint", credential_store.null())
  |> dict.insert("limited_until", limited_until(credential))
  |> dict.insert("expires_at", expires_at(expires))
  |> dict.insert("email", reported(email, 320))
  |> dict.insert("plan", reported(plan, 64))
  |> dict.insert(
    "needs_sign_in",
    dyn(refused || credential_store.needs_sign_in(credential)),
  )
  |> dict.insert("enabled", dyn(account_patch.enabled(credential)))
  |> dict.insert("selected_by_profiles", dyn(selected_profiles(entries, id)))
  |> dict.insert("rotated_by_profiles", dyn(rotated_profiles(entries, id)))
}

// A restored config may name an account lost with creds.json. Environment
// keys live outside the store, so their absence says nothing about them.
fn repair_pin(profile: Object, id: String) -> Object {
  case credential_store.text(profile, "accountId") {
    Ok("env:" <> _) | Ok("") | Error(_) -> profile
    Ok(_) -> dict.insert(profile, "accountId", dyn(id))
  }
}

fn join_rotation(
  profile: Object,
  keyed: Bool,
  id: String,
  signed_in_ids: List(String),
) -> Object {
  case rotation_ids(profile) {
    [] if keyed || signed_in_ids == [] -> profile
    [] -> dict.insert(profile, "accountIds", dyn(signed_in_ids))
    ids ->
      case list.contains(ids, dyn(id)) {
        True -> profile
        False ->
          dict.insert(profile, "accountIds", dyn(list.append(ids, [dyn(id)])))
      }
  }
}

fn has_inline_key(profile: Object) -> Bool {
  text_or(profile, "apiKey", "") != ""
}

/// `base`, else `base-2`, `base-3`, ... the first no profile takes.
fn free_name(base: String, entries: List(#(String, Object)), n: Int) -> String {
  let name = case n {
    1 -> base
    _ -> base <> "-" <> int.to_string(n)
  }
  case list.any(entries, fn(entry) { entry.0 == name }) {
    True -> free_name(base, entries, n + 1)
    False -> name
  }
}

/// A profile once account `id` is signed out: a pin to it goes back to
/// automatic selection, and it leaves the rotation list, which becomes null
/// when it empties.
fn without_account(profile: Object, id: Dynamic) -> Object {
  let profile = case credential_store.field(profile, "accountId") == id {
    True -> dict.delete(profile, "accountId")
    False -> profile
  }
  case
    decode.run(
      credential_store.field(profile, "accountIds"),
      decode.list(decode.dynamic),
    )
  {
    Ok(ids) ->
      case list.filter(ids, fn(value) { value != id }) {
        [] -> dict.delete(profile, "accountIds")
        kept -> dict.insert(profile, "accountIds", dyn(kept))
      }
    Error(_) -> profile
  }
}

// ---- helpers ----------------------------------------------------------------

/// A login supplies the descriptor for its own credential format.
pub fn describe(
  account: fn(Dynamic) -> Account,
  value: Dynamic,
) -> Result(Account, Failure) {
  albedo_protect.attempt(fn() { account(value) })
  |> result.replace_error(storage_unavailable)
}

/// Run under the settings lock, reporting a busy or unrecoverable store.
fn locked(home: String, run: fn() -> Result(a, Failure)) -> Result(a, Failure) {
  settings_store.lock(home, run, fn(_) { Error(sign_in_unavailable) })
}

fn ensure(
  condition: Bool,
  failure: Failure,
  next: fn() -> Result(a, Failure),
) -> Result(a, Failure) {
  use <- bool.guard(when: !condition, return: Error(failure))
  next()
}

fn commit_creds(
  home: String,
  creds: Object,
  accounts: Object,
) -> Result(Nil, Failure) {
  settings_store.commit(
    home,
    dict.from_list([
      #("creds.json", dyn(dict.insert(creds, "accounts", dyn(accounts)))),
    ]),
  )
  |> result.replace_error(storage_unavailable)
}

fn has_id(account: Object, id: String) -> Bool {
  credential_store.field(account, "id") == dyn(id)
}

fn object(fields: List(#(String, Dynamic))) -> Dynamic {
  dyn(dict.from_list(fields))
}

fn empty() -> Dict(String, Dynamic) {
  dict.new()
}

fn token() -> String {
  digest.hex(crypto.strong_random_bytes(16))
}

fn dyn(value: a) -> Dynamic {
  credential_store.to_dynamic(value)
}

@external(erlang, "lists", "usort")
fn usort(values: List(a)) -> List(a)
