//// Shared pieces of the usage profile tests: the day arithmetic their models
//// use and a ledger with the daemon's own usage tables.

import albedo_sdk/store
import albedo_sqlite
import gleam/int
import gleam/list
import gleam/option.{type Option}
import proptest
import sqlight

/// `a / b` rounded toward negative infinity, as days before the epoch count.
pub fn floor_div(a: Int, b: Int) -> Int {
  let assert Ok(quotient) = int.floor_divide(a, b)
  quotient
}

/// The length of the run of active days ending at `last`.
pub fn run_ending(active: List(Int), last: Int) -> Int {
  case list.contains(active, last) {
    True -> 1 + run_ending(active, last - 1)
    False -> 0
  }
}

/// An in-memory ledger with the daemon's schema.
pub fn ledger() -> store.Store {
  proptest.daemon_ledger(":memory:")
}

/// Records input turn `id` of session `s`.
pub fn insert_turn(
  ledger: store.Store,
  id: String,
  state: String,
  started: Int,
  ended: Option(Int),
) -> Nil {
  let assert Ok(_) =
    store.writing(ledger, fn(db) {
      albedo_sqlite.run(
        "INSERT INTO input_turns(id,session,state,started_at,ended_at) VALUES(?,'s',?,?,?)",
        on: db,
        with: [
          sqlight.text(id),
          sqlight.text(state),
          sqlight.int(started),
          sqlight.nullable(sqlight.int, ended),
        ],
      )
    })
  Nil
}
