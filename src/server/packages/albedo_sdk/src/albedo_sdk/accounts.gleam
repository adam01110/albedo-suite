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

/// `limited_at` is when the limit was recorded, 0 when unknown.
pub type Entry(account) {
  Entry(
    value: account,
    identity: String,
    selected: Bool,
    limited_until: Int,
    limited_at: Int,
  )
}

/// How long a recorded limit is trusted before the account is tried again
/// ahead of its reset. A provider can lift a limit early, and the only way to
/// learn that is a request: a limited account whose mark is at least this old
/// is due, and comes before the other limited accounts.
pub const probe_interval = 600_000

/// Order available accounts with selected entries first, then other available
/// entries, then limited entries: due ones first, each group by earliest
/// expiry. Within the available group, prefer `sticky` identity or rotate
/// deterministically by `session`. `now`, `limited_until` and `limited_at`
/// must use the same clock and unit. No I/O occurs.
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
    probe_order(
      limited,
      fn(entry) { entry.limited_until },
      fn(entry) { entry.limited_at },
      now,
    )
  list.append(selected, list.append(rest, limited))
  |> list.map(fn(entry) { entry.value })
}

/// Limited entries in the order rotation tries them: due ones first, then
/// the rest, each soonest reset first.
fn probe_order(
  limited: List(entry),
  until: fn(entry) -> Int,
  at: fn(entry) -> Int,
  now: Int,
) -> List(entry) {
  list.sort(limited, fn(first, second) {
    case due(at(first), now), due(at(second), now) {
      True, False -> order.Lt
      False, True -> order.Gt
      _, _ -> int.compare(until(first), until(second))
    }
  })
}

fn due(limited_at: Int, now: Int) -> Bool {
  now - limited_at >= probe_interval
}

/// Whether rotation may send to a raw account for `meter` at `now`: it is
/// not limited, or its limit is due for another try.
pub fn ready(value: Dynamic, meter: Option(String), now: Int) -> Bool {
  until_of(value, meter) <= now || due(limited_at(value), now)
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
      Entry(value, id, flag(fields, "selected"), until, limited_at(fields))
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
    list.map(values, fn(value) {
      let fields = raw(value)
      #(value, until_of(fields, meter), limited_at(fields))
    })
  let #(limited, open) = list.partition(timed, fn(entry) { entry.1 > now })
  let open = list.map(open, fn(entry) { entry.0 })
  let #(hit, others) = case sticky {
    None -> #([], open)
    Some(pinned) ->
      list.partition(open, fn(value) { identity(value) == pinned })
  }
  let others = order_unpinned(rotation, others, scope, identity)
  let limited =
    probe_order(limited, fn(entry) { entry.1 }, fn(entry) { entry.2 }, now)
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

/// When a raw account's latest limit was recorded, in Unix milliseconds, or
/// 0 when no mark says.
fn limited_at(value: Dynamic) -> Int {
  integer(value, "limitedAt") |> result.unwrap(0)
}

/// A limit as a snapshot saw it: when it ends and when it was recorded, 0
/// when the mark did not say. A provider can name the same reset twice, so
/// only both together tell one mark from a newer one.
pub type Mark {
  Mark(until: Int, at: Int)
}

/// The limit a raw account carries for `meter`.
pub fn mark_of(value: Dynamic, meter: Option(String)) -> Mark {
  Mark(until_of(value, meter), limited_at(value))
}

/// The account's fields without any limit mark, as if never limited.
pub fn without_limits(fields: Dict(String, Dynamic)) -> Dict(String, Dynamic) {
  dict.drop(fields, ["limitedUntil", "limitedMeters", "limitedAt"])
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
/// other per-meter marks that have not ended. The mark also records when it
/// was made, as `limitedAt`.
pub fn mark_exact(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  until: Int,
  meter: Option(String),
) -> Result(List(Dynamic), String) {
  edit_exact(
    path,
    key,
    hit,
    fn(value, now) { update_mark(value, until, meter, now) },
    "could not record the account limit",
  )
}

/// Lift the limit for `meter` on the creds.json accounts under `key` that
/// `hit` matches, after a request on one succeeded, while that limit is
/// still `mark`. A mark recorded since stays, even for the same reset.
/// Lifting a meter also drops the account-wide `limitedUntil`.
pub fn lift_exact(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  mark: Mark,
  meter: Option(String),
) -> Result(Nil, String) {
  edit_exact(
    path,
    key,
    hit,
    fn(value, _) {
      use <- bool.guard(when: mark_of(value, meter) != mark, return: Ok(value))
      decode.run(value, decode.dict(decode.string, decode.dynamic))
      |> result.map(fn(fields) {
        settings_store.to_dynamic(lift_mark(fields, meter))
      })
      |> result.replace_error("credential limit state is invalid")
    },
    "could not lift the account limit",
  )
  |> result.replace(Nil)
}

fn lift_mark(
  fields: Dict(String, Dynamic),
  meter: Option(String),
) -> Dict(String, Dynamic) {
  let rest = case meter, meters(settings_store.to_dynamic(fields)) {
    Some(meter), Ok(marks) -> dict.delete(marks, meter)
    _, _ -> dict.new()
  }
  case dict.is_empty(rest) {
    True -> without_limits(fields)
    False ->
      fields
      |> dict.delete("limitedUntil")
      |> dict.insert("limitedMeters", settings_store.to_dynamic(rest))
  }
}

/// Apply `change` to the creds.json accounts under `key` that `hit` matches,
/// under the settings lock, and return every account there, updated.
fn edit_exact(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  change: fn(Dynamic, Int) -> Result(Dynamic, String),
  failure: String,
) -> Result(List(Dynamic), String) {
  settings_store.lock(
    albedo_file.dirname(path),
    fn() { edit_exact_locked(path, key, hit, change, failure) },
    fn(failure) {
      Error(settings_store.reason(failure, busy: "credential store is busy"))
    },
  )
}

fn edit_exact_locked(
  path: String,
  key: String,
  hit: fn(Dynamic) -> Bool,
  change: fn(Dynamic, Int) -> Result(Dynamic, String),
  failure: String,
) -> Result(List(Dynamic), String) {
  use data <- result.try(
    credential_store.accounts(path)
    |> result.replace_error("stored credentials are unreadable"),
  )
  let #(values, single) = stored_values(dict.get(data, key))
  let now = albedo_clock.system_ms()
  use hits <- result.try(
    list.try_map(values, fn(value) { change_value(value, hit, change, now) }),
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
  use <- bool.guard(when: !saved, return: Error(failure))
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

fn change_value(
  value: Dynamic,
  hit: fn(Dynamic) -> Bool,
  change: fn(Dynamic, Int) -> Result(Dynamic, String),
  now: Int,
) -> Result(#(Dynamic, Bool), String) {
  use <- bool.guard(
    when: !is_object(value) || !hit(value),
    return: Ok(#(value, False)),
  )
  change(value, now)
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
  let fields = dict.insert(fields, "limitedAt", settings_store.to_dynamic(now))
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
  registry.register(limits(), #(scope, id), #(until, now))
  let ended = #(
    #(atom.create("_"), #(atom.create("$1"), atom.create("_"))),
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
  |> result.map(fn(limit) { limit.0 })
  |> result.unwrap(0)
}

/// When `note` recorded this account's limit, or 0.
pub fn noted_at(scope: String, id: String) -> Int {
  registry.lookup(limits(), #(scope, id))
  |> result.map(fn(limit) { limit.1 })
  |> result.unwrap(0)
}

/// Drop the limit `note` recorded for this account while it is still `mark`,
/// after a request on the account succeeded.
pub fn lift_note(scope: String, id: String, mark: Mark) -> Nil {
  let noted = #(#(#(scope, id), #(mark.until, mark.at)), [], [True])
  use <- bool.guard(when: !table_exists(limits_table()), return: Nil)
  let _deleted = select_delete(limits_table(), [noted])
  Nil
}

/// Drop the limit `note` recorded for this account, whatever it is.
pub fn forget_note(scope: String, id: String) -> Nil {
  use <- bool.guard(when: !table_exists(limits_table()), return: Nil)
  let noted = #(#(#(scope, id), atom.create("_")), [], [True])
  let _deleted = select_delete(limits_table(), [noted])
  Nil
}

/// The table `albedo_account_limits`, from scope and account id to when the
/// limit ends and when it was recorded.
fn limits() -> Registry(#(String, String), #(Int, Int)) {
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
fn select_delete(table: Atom, spec: List(spec)) -> Int
