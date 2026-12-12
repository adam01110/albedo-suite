//// Account pools: their order, session affinity, and recorded rate limits.
//// `order` is pure. `arrange` captures time and session affinity around it.

import albedo_clock
import albedo_file
import albedo_process
import albedo_process/local
import albedo_process/registry.{type Registry}
import albedo_sdk/credential_store
import albedo_sdk/settings_store
import gleam/bool
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/atom.{type Atom}
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/order
import gleam/result
import gleam/string

pub type Entry(account) {
  Entry(value: account, identity: String, selected: Bool, limited_until: Int)
}

/// Order available accounts with selected entries first, then other available
/// entries, then limited entries by earliest expiry. Within the available group,
/// prefer `sticky` identity or rotate deterministically by `session`.
/// `now` and `limited_until` must use the same clock and unit. No I/O occurs.
pub fn order(
  entries: List(Entry(account)),
  session: String,
  sticky: Option(String),
  now: Int,
) -> List(account) {
  let #(limited, open) =
    list.partition(entries, fn(entry) { entry.limited_until > now })
  let #(selected, rest) =
    list.partition(spread(open, session, sticky), fn(entry) { entry.selected })
  let limited =
    list.sort(limited, fn(first, second) {
      int.compare(first.limited_until, second.limited_until)
    })
  list.append(selected, list.append(rest, limited))
  |> list.map(fn(entry) { entry.value })
}

fn spread(
  entries: List(Entry(account)),
  session: String,
  sticky: Option(String),
) -> List(Entry(account)) {
  case entries, sticky {
    [], _ -> []
    _, Some(identity) -> {
      let #(hit, others) =
        list.partition(entries, fn(entry) { entry.identity == identity })
      list.append(hit, others)
    }
    _, None -> {
      let start =
        fingerprint(<<session:utf8>>, 0x811C9DC5) % list.length(entries)
      let #(head, tail) = list.split(entries, start)
      list.append(tail, head)
    }
  }
}

fn fingerprint(bytes: BitArray, hash: Int) -> Int {
  case bytes {
    <<byte, rest:bytes>> ->
      fingerprint(
        rest,
        int.bitwise_and(
          int.bitwise_exclusive_or(hash, byte) * 16_777_619,
          0xFFFFFFFF,
        ),
      )
    _ -> hash
  }
}

// ---- account pools ----------------------------------------------------------
//
// Account pools shared by providers that hold several accounts or keys: the
// order a session tries them in, which one it sticks to, and the limits that
// push it onto a sibling. Accounts are JSON objects. `selected`,
// `limitedUntil`, and `limitedMeters` are the only keys read here. A scope
// names the pool, such as `"codex"`.

/// Order raw accounts for a session. A user-selected account comes first,
/// then the session's sticky or hashed choice. Accounts still inside a
/// reported limit for `meter` go last, soonest reset first. `raw` exposes each
/// account's JSON object. `identity` is called only for an account that can
/// match the session's sticky choice. Accounts that need sign-in or that the
/// user disabled are left out.
pub fn arrange(
  scope: String,
  values: List(account),
  session: String,
  identity: fn(account) -> String,
  raw: fn(account) -> Dynamic,
  meter: Option(String),
) -> List(account) {
  arrange_by(
    credential_store.Automatic,
    scope,
    values,
    session,
    identity,
    raw,
    meter,
  )
}

/// `arrange` for a profile's rotation. `Automatic` keeps the selected and
/// hashed order above. A list rotation keeps the list's order: the session's
/// sticky account first while it is ready, then, for `Failover` and `First`,
/// the other ready accounts in list order, and for `Spread` the ready
/// accounts assigned to a session longest ago first, so each new session
/// starts on the next account. Limited accounts follow, soonest reset first.
pub fn arrange_by(
  rotation: credential_store.Rotation,
  scope: String,
  values: List(account),
  session: String,
  identity: fn(account) -> String,
  raw: fn(account) -> Dynamic,
  meter: Option(String),
) -> List(account) {
  let values =
    list.filter(values, fn(value) {
      let fields = raw(value)
      !signed_out(fields) && !disabled(fields)
    })
  use <- bool.guard(when: list.is_empty(values), return: [])
  let now = albedo_clock.system_ms()
  let sticky = sticky(scope, session)
  case rotation {
    credential_store.Automatic ->
      automatic_order(values, session, sticky, identity, raw, meter, now)
    _ -> listed(rotation, scope, values, sticky, identity, raw, meter, now)
  }
}

fn automatic_order(
  values: List(account),
  session: String,
  sticky: Option(String),
  identity: fn(account) -> String,
  raw: fn(account) -> Dynamic,
  meter: Option(String),
  now: Int,
) -> List(account) {
  let entries =
    list.map(values, fn(value) {
      let fields = raw(value)
      let until = until_of(fields, meter)
      let id = case sticky {
        Some(_) if until <= now -> identity(value)
        _ -> ""
      }
      Entry(value, id, flag(fields, "selected"), until)
    })
  order(entries, session, sticky, now)
}

fn listed(
  rotation: credential_store.Rotation,
  scope: String,
  values: List(account),
  sticky: Option(String),
  identity: fn(account) -> String,
  raw: fn(account) -> Dynamic,
  meter: Option(String),
  now: Int,
) -> List(account) {
  let timed =
    list.map(values, fn(value) { #(value, until_of(raw(value), meter)) })
  let #(limited, open) = list.partition(timed, fn(entry) { entry.1 > now })
  let open = list.map(open, fn(entry) { entry.0 })
  let #(hit, others) = case sticky {
    None -> #([], open)
    Some(pinned) ->
      list.partition(open, fn(value) { identity(value) == pinned })
  }
  let others = order_unpinned(rotation, others, scope, identity)
  let limited =
    list.sort(limited, fn(first, second) { int.compare(first.1, second.1) })
    |> list.map(fn(entry) { entry.0 })
  list.flatten([hit, others, limited])
}

fn order_unpinned(
  rotation: credential_store.Rotation,
  others: List(account),
  scope: String,
  identity: fn(account) -> String,
) -> List(account) {
  case rotation {
    credential_store.Spread ->
      others
      |> list.index_map(fn(value, index) {
        #(value, assigned(scope, identity(value)), index)
      })
      |> list.sort(fn(first, second) {
        case int.compare(first.1, second.1) {
          order.Eq -> int.compare(first.2, second.2)
          other -> other
        }
      })
      |> list.map(fn(entry) { entry.0 })
    _ -> others
  }
}

/// Whether a raw account is a sign-in that can no longer be used until it is
/// signed in again.
fn signed_out(value: Dynamic) -> Bool {
  case decode.run(value, decode.dict(decode.string, decode.dynamic)) {
    Ok(fields) -> credential_store.needs_sign_in(fields)
    Error(_) -> False
  }
}

/// Whether the user switched a raw account off with `enabled: false`. It
/// stays saved and signed in, but no rotation or pin uses it.
pub fn disabled(value: Dynamic) -> Bool {
  decode.run(value, decode.at(["enabled"], decode.bool)) == Ok(False)
}

/// Stick the session to the account it was just given. The choice is kept
/// for the daemon's lifetime, scoped by provider store and session, so every
/// turn of the session reaches the same account and its prompt cache. A
/// change of account also records when the account was last assigned, which
/// `Spread` reads to start the next session on another account.
pub fn remember(scope: String, session: String, identity: String) -> Nil {
  use <- bool.guard(when: sticky(scope, session) == Some(identity), return: Nil)
  registry.register(affinity(), #(scope, session), identity)
  registry.register(
    assignments(),
    #(scope, identity),
    albedo_process.unique_monotonic_positive_integer(),
  )
}

/// Drop every account a session was given, when the session is deleted or
/// closed for good. Without it the affinity table keeps one entry per
/// session and store for the daemon's lifetime.
pub fn forget_session(session: String) -> Nil {
  use <- bool.guard(when: !table_exists(affinity_table()), return: Nil)
  let _deleted =
    match_delete(affinity_table(), #(
      #(atom.create("_"), session),
      atom.create("_"),
    ))
  Nil
}

/// Drop the assignment stamps of an account that was signed out, by its
/// provider identity in any store.
pub fn forget_account(identity: String) -> Nil {
  use <- bool.guard(when: !table_exists(assigned_table()), return: Nil)
  let _deleted =
    match_delete(assigned_table(), #(
      #(atom.create("_"), identity),
      atom.create("_"),
    ))
  Nil
}

fn table_exists(table: Atom) -> Bool {
  ets_whereis(table) != atom.to_dynamic(atom.create("undefined"))
}

@external(erlang, "ets", "whereis")
fn ets_whereis(table: Atom) -> Dynamic

@external(erlang, "ets", "match_delete")
fn match_delete(table: Atom, pattern: #(#(Atom, String), Atom)) -> Bool

fn sticky(scope: String, session: String) -> Option(String) {
  case registry.lookup(affinity(), #(scope, session)) {
    Ok(identity) if identity != "" -> Some(identity)
    _ -> None
  }
}

/// When an account was last given to a session, as an ordering stamp; 0
/// when never.
fn assigned(scope: String, identity: String) -> Int {
  registry.lookup(assignments(), #(scope, identity))
  |> result.unwrap(0)
}

/// The table `albedo_account_affinity`, from store and session to the
/// account the session was given.
fn affinity() -> Registry(#(String, String), String) {
  registry.new(affinity_table())
}

/// The table `albedo_account_assigned`, from store and account to when the
/// account was last given to a session.
fn assignments() -> Registry(#(String, String), Int) {
  registry.new(assigned_table())
}

fn affinity_table() -> Atom {
  atom.create("albedo_account_affinity")
}

fn assigned_table() -> Atom {
  atom.create("albedo_account_assigned")
}

/// Whether a raw account is inside any recorded limit at `now`.
pub fn limited(value: Dynamic, now: Int) -> Bool {
  until_of(value, None) > now
}

/// When a raw account's limit for `meter` ends, in Unix milliseconds, or 0.
/// `limitedUntil` is a mark no meter was named for, so it limits every meter:
/// a meter's limit is the later of it and the meter's own mark. Without a
/// meter, the latest of all of them.
pub fn until_of(value: Dynamic, meter: Option(String)) -> Int {
  let legacy = integer(value, "limitedUntil") |> result.unwrap(0)
  case meters(value), meter {
    Ok(meters), Some(meter) ->
      dict.get(meters, meter)
      |> result.try(fn(until) {
        decode.run(until, decode.int) |> result.replace_error(Nil)
      })
      |> result.unwrap(0)
      |> int.max(legacy)
    Error(_), Some(_) -> legacy
    Ok(meters), None ->
      dict.values(meters)
      |> list.filter_map(fn(until) { decode.run(until, decode.int) })
      |> list.fold(legacy, int.max)
    Error(_), None -> legacy
  }
}

fn meters(value: Dynamic) -> Result(Dict(String, Dynamic), Nil) {
  decode.run(
    value,
    decode.at(["limitedMeters"], decode.dict(decode.string, decode.dynamic)),
  )
  |> result.replace_error(Nil)
}

fn integer(value: Dynamic, field: String) -> Result(Int, Nil) {
  decode.run(value, decode.at([field], decode.int))
  |> result.replace_error(Nil)
}

fn flag(value: Dynamic, field: String) -> Bool {
  decode.run(value, decode.at([field], decode.bool)) == Ok(True)
}

/// Record `until` on the creds.json accounts under `key` that `hit` matches,
/// under the settings lock, and return every account there, updated. A
/// single stored object stays single. A `meter` mark keeps only the account's
/// other per-meter marks that have not ended.
pub fn mark_exact(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  until: Int,
  meter: Option(String),
) -> Result(List(Dynamic), String) {
  settings_store.lock(
    albedo_file.dirname(path),
    fn() { mark_exact_locked(path, key, hit, until, meter) },
    fn(failure) {
      Error(settings_store.reason(failure, busy: "credential store is busy"))
    },
  )
}

fn mark_exact_locked(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  until: Int,
  meter: Option(String),
) -> Result(List(Dynamic), String) {
  use data <- result.try(
    credential_store.accounts(path)
    |> result.replace_error("stored credentials are unreadable"),
  )
  let #(values, single) = stored_values(dict.get(data, key))
  let now = albedo_clock.system_ms()
  use hits <- result.try(
    list.try_map(values, fn(value) { mark_value(value, hit, until, meter, now) }),
  )
  let updated = list.map(hits, fn(entry) { entry.0 })
  use <- bool.guard(
    when: !list.any(hits, fn(entry) { entry.1 }),
    return: Error("Account is unavailable or changed"),
  )
  let kept = case single, updated {
    True, [one, ..] -> one
    _, _ -> settings_store.to_dynamic(updated)
  }
  let saved =
    updated == values
    || credential_store.put_accounts(path, dict.insert(data, key, kept))
    == Ok(Nil)
  use <- bool.guard(
    when: !saved,
    return: Error("could not record the account limit"),
  )
  Ok(list.filter(updated, is_object))
}

fn stored_values(stored: Result(Dynamic, Nil)) -> #(List(Dynamic), Bool) {
  case stored {
    Error(_) -> #([], False)
    Ok(entry) ->
      case decode.run(entry, decode.list(decode.dynamic)) {
        Ok(values) -> #(values, False)
        Error(_) -> #([entry], True)
      }
  }
}

fn mark_value(
  value: Dynamic,
  hit: fn(Dynamic) -> Bool,
  until: Int,
  meter: Option(String),
  now: Int,
) -> Result(#(Dynamic, Bool), String) {
  use <- bool.guard(
    when: !is_object(value) || !hit(value),
    return: Ok(#(value, False)),
  )
  update_mark(value, until, meter, now)
  |> result.map(fn(updated) { #(updated, True) })
}

fn is_object(value: Dynamic) -> Bool {
  case decode.run(value, decode.dict(decode.dynamic, decode.dynamic)) {
    Ok(_) -> True
    Error(_) -> False
  }
}

fn update_mark(
  value: Dynamic,
  until: Int,
  meter: Option(String),
  now: Int,
) -> Result(Dynamic, String) {
  let invalid = "credential limit state is invalid"
  use fields <- result.try(
    decode.run(value, decode.dict(decode.string, decode.dynamic))
    |> result.replace_error(invalid),
  )
  case meter {
    None ->
      Ok(
        dict.insert(fields, "limitedUntil", settings_store.to_dynamic(until))
        |> settings_store.to_dynamic,
      )
    Some(meter) -> {
      use marks <- result.try(case dict.get(fields, "limitedMeters") {
        Error(_) -> Ok(dict.new())
        Ok(marks) ->
          decode.run(marks, decode.dict(decode.string, decode.dynamic))
          |> result.replace_error(invalid)
      })
      let live =
        dict.filter(marks, fn(_, mark) {
          case decode.run(mark, decode.int) {
            Ok(mark) -> mark > now
            Error(_) -> False
          }
        })
        |> dict.insert(meter, settings_store.to_dynamic(until))
      Ok(
        dict.insert(fields, "limitedMeters", settings_store.to_dynamic(live))
        |> settings_store.to_dynamic,
      )
    }
  }
}

/// Limits for accounts that do not live in creds.json's accounts, such as
/// profile API keys or the environment. They last as long as the daemon,
/// which outlives any limit short enough to wait on. Recording one drops the
/// limits that have ended.
pub fn note(scope: String, id: String, until: Int) -> Nil {
  let now = albedo_clock.system_ms()
  registry.register(limits(), #(scope, id), until)
  let ended = #(
    #(atom.create("_"), atom.create("$1")),
    [
      #(atom.create("=<"), atom.create("$1"), now),
    ],
    [True],
  )
  let _deleted = select_delete(limits_table(), [ended])
  Nil
}

/// The limit `note` recorded for this account, or 0.
pub fn noted(scope: String, id: String) -> Int {
  registry.lookup(limits(), #(scope, id))
  |> result.unwrap(0)
}

/// The table `albedo_account_limits`, from scope and account id to when the
/// limit ends.
fn limits() -> Registry(#(String, String), Int) {
  registry.new(limits_table())
}

fn limits_table() -> Atom {
  atom.create("albedo_account_limits")
}

/// Record the account a rotating request last sent to, in the calling
/// process, so the failure it ends with is explained against that account
/// rather than the one it started on.
pub fn served(slot: slot, account: account) -> Nil {
  local.put(served_key(slot), account)
}

/// The account `served` last recorded for `slot`, else `first`.
pub fn last_served(slot: slot, first: account) -> account {
  option.unwrap(local.get(served_key(slot)), first)
}

fn served_key(slot: slot) -> local.Key(slot, account) {
  local.key("albedo_sdk/accounts/served", slot)
}

/// A limit's end as /login shows it: `HH:MM` today, else with the date.
pub fn local_time(ms: Int) -> String {
  let parts = albedo_clock.local_parts(ms)
  let today = albedo_clock.local_parts(albedo_clock.system_ms()).date
  let #(year, month, day) = parts.date
  let #(hour, minute, _) = parts.time
  let time = pad(hour, 2) <> ":" <> pad(minute, 2)
  case parts.date == today {
    True -> time
    False ->
      pad(year, 4) <> "-" <> pad(month, 2) <> "-" <> pad(day, 2) <> " " <> time
  }
}

fn pad(number: Int, width: Int) -> String {
  int.to_string(number) |> string.pad_start(width, "0")
}

@external(erlang, "ets", "select_delete")
fn select_delete(
  table: Atom,
  spec: List(#(#(Atom, Atom), List(#(Atom, Atom, Int)), List(Bool))),
) -> Int
