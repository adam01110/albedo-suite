//// Shared support for the suite's Gleam tests. `check` runs a property under
//// upstream's seed and budget convention (`albedo_property`): the gate's
//// fixed seed unless `ALBEDO_PROPERTY_SEED` is set, and `ALBEDO_PROPERTY_CASES`
//// in place of each property's gate budget. It prints each property's name
//// and budget plus behavioural coverage counters.

import albedo/records/history/conversation
import albedo/records/storage/transcript/transcript_text
import albedo/runtime/services/core_store
import albedo_env
import albedo_file
import albedo_model
import albedo_property
import albedo_sdk/session_info
import albedo_sdk/store
import albedo_sqlite
import gleam/dynamic.{type Dynamic}
import gleam/int
import gleam/io
import gleam/list
import gleam/option.{None}
import gleam/string
import qcheck
import sqlight

@external(erlang, "proptest_ffi", "getenv")
fn getenv(name: String) -> Result(String, Nil)

@external(erlang, "proptest_ffi", "bump")
pub fn bump(key: String) -> Nil

@external(erlang, "proptest_ffi", "counts")
fn counts() -> List(#(String, Int))

@external(erlang, "proptest_ffi", "reset")
fn reset() -> Nil

@external(erlang, "proptest_ffi", "putenv")
pub fn putenv(name: String, value: String) -> Nil

/// Writes a file with the given modification time in POSIX seconds.
@external(erlang, "proptest_ffi", "write_file")
pub fn write_file(path: String, bytes: BitArray, mtime: Int) -> Nil

@external(erlang, "proptest_ffi", "remove_tree")
pub fn remove_tree(path: String) -> Nil

/// The absolute path of a program on PATH.
@external(erlang, "proptest_ffi", "executable")
pub fn executable(name: String) -> Result(String, Nil)

@external(erlang, "proptest_ffi", "unique")
pub fn unique() -> Int

/// `from`, `from + 1`, ..., `to`; empty when `from > to`.
pub fn range(from: Int, to: Int) -> List(Int) {
  case from > to {
    True -> []
    False -> [from, ..range(from + 1, to)]
  }
}

/// A fresh directory for one run. The OS process id and a VM-unique number
/// keep concurrent runs apart; a crashed run's leftovers at the same name
/// are removed first.
pub fn scratch_home(label: String) -> String {
  let home =
    "/tmp/"
    <> label
    <> "-"
    <> albedo_env.os_pid()
    <> "-"
    <> int.to_string(unique())
  remove_tree(home)
  let assert Ok(Nil) = albedo_file.ensure_directory(home)
  home
}

/// A ledger at `path` with the daemon's own schema, as upstream's conversation
/// store and transcript index create it, so tests read the tables the daemon has.
pub fn daemon_ledger(path: String) -> store.Store {
  let assert Ok(ledger) =
    store.start(path, fn(_) { Ok(Nil) }, core_store.tables())
  let assert Ok(Nil) = conversation.initialise(ledger)
  let assert Ok(Nil) = transcript_text.install(ledger)
  ledger
}

/// Creates session `id` on `provider` and `model` at `stage`. Creation starts
/// every session idle; the stage is what a turn later writes.
pub fn create_session(
  ledger: store.Store,
  id: String,
  provider: String,
  model: String,
  stage: session_info.Stage,
) -> Nil {
  let assert Ok(_) =
    conversation.create(
      ledger,
      session_info.Info(
        id:,
        title: id,
        cwd: "/work",
        provider:,
        model:,
        protocol: albedo_model.Responses,
        stage:,
        last_assistant_at: None,
        effort: None,
        fast: False,
        cyber_access: None,
        prompts: None,
        assistant_name: None,
        tier: None,
      ),
    )
  let assert Ok(_) =
    store.writing(ledger, fn(db) {
      albedo_sqlite.run("UPDATE sessions SET stage=? WHERE id=?", on: db, with: [
        sqlight.text(session_info.stage_name(stage)),
        sqlight.text(id),
      ])
    })
  Nil
}

/// The Erlang atom `undefined`, which sqlight returns for SQL NULL.
@external(erlang, "proptest_ffi", "undefined")
pub fn undefined() -> Dynamic

/// Runs `property` over `generator` for `gate_cases` cases in the gate.
pub fn check(
  name: String,
  gate_cases: Int,
  generator: qcheck.Generator(a),
  property: fn(a) -> Nil,
) -> Nil {
  let budget = case
    albedo_property.budget(
      getenv("ALBEDO_PROPERTY_SEED") |> option.from_result,
      getenv("ALBEDO_PROPERTY_CASES") |> option.from_result,
      gate_cases,
    )
  {
    Ok(albedo_property.Budget(cases:, ..)) -> int.to_string(cases) <> " cases"
    // albedo_property.run reports the invalid variables.
    Error(Nil) -> "invalid budget"
  }
  reset()
  io.println(name <> ": " <> budget)
  albedo_property.run(gate_cases, generator, property)
  let coverage =
    counts()
    |> list.map(fn(entry) { entry.0 <> "=" <> int.to_string(entry.1) })
    |> string.join(" ")
  io.println(
    "  ok"
    <> case coverage {
      "" -> ""
      _ -> "  coverage: " <> coverage
    },
  )
}
