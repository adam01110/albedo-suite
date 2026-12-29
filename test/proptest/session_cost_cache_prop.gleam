//// The session cost cache (session_cost.gleam) against full recomputation:
//// histories of request inserts, lost rows, catalog changes and reads,
//// where every read must equal pricing the session's current rows with the
//// current catalog.

import albedo/records/usage/session_cost
import albedo_sdk/store
import albedo_sqlite
import gleam/float
import gleam/list
import gleam/option.{type Option, None, Some}
import proptest
import qcheck
import session_cost_prop.{type Cost, type Row}
import sqlight

pub type Op {
  Insert(row: Row)
  /// Deletes the session's `nth` remaining row, as a session that lost rows.
  Lose(session: String, nth: Int)
  Reprice(catalog: List(#(#(String, String), Cost)))
  Total(session: String)
  Totals(sessions: List(String))
  Overall
  /// Waits for queued writes, including the cache's own save.
  Flush
}

pub type Case {
  Case(catalog: List(#(#(String, String), Cost)), ops: List(Op))
}

fn pick(values: List(a)) -> qcheck.Generator(a) {
  let assert [first, ..rest] = values
  qcheck.from_generators(qcheck.return(first), list.map(rest, qcheck.return))
}

fn session() -> qcheck.Generator(String) {
  pick(["a", "b", "c", "d"])
}

fn op() -> qcheck.Generator(Op) {
  qcheck.from_weighted_generators(
    #(8, session_cost_prop.row() |> qcheck.map(Insert)),
    [
      #(2, qcheck.map2(session(), qcheck.bounded_int(0, 2), Lose)),
      #(1, session_cost_prop.catalog() |> qcheck.map(Reprice)),
      #(5, session() |> qcheck.map(Total)),
      #(
        2,
        qcheck.generic_list(session(), qcheck.bounded_int(0, 3))
          |> qcheck.map(Totals),
      ),
      #(2, qcheck.return(Overall)),
      #(3, qcheck.return(Flush)),
    ],
  )
}

fn case_generator() -> qcheck.Generator(Case) {
  qcheck.map2(
    session_cost_prop.catalog(),
    qcheck.generic_list(op(), qcheck.bounded_int(0, 30)),
    Case,
  )
}

fn insert(ledger: store.Store, row: Row) -> Nil {
  let count = fn(value) { sqlight.nullable(sqlight.int, value) }
  list.repeat(Nil, row.count)
  |> list.each(fn(_) {
    let assert Ok(_) =
      store.writing(ledger, fn(db) {
        albedo_sqlite.run(
          "INSERT INTO provider_requests(session,kind,profile,provider,model,started_ms,finished_ms,outcome,input_tokens,cached_input_tokens,cache_creation_tokens,cache_write_5m_tokens,cache_write_1h_tokens,output_tokens,head_hash,inputs) VALUES(?,'turn',?,?,?,0,0,?,?,?,?,?,?,?,'',0)",
          on: db,
          with: [
            sqlight.text(row.session),
            sqlight.text(row.profile),
            sqlight.text("chat_completions:https://p.example/v1"),
            sqlight.text(row.model),
            sqlight.text(case row.ok {
              True -> "ok"
              False -> "error"
            }),
            count(row.input),
            count(row.cached),
            count(row.created),
            count(row.w5),
            count(row.w1),
            count(row.output),
          ],
        )
      })
    Nil
  })
}

type Model {
  Model(catalog: List(#(#(String, String), Cost)), rows: List(Row))
}

fn session_rows(model: Model, session: String) -> List(Row) {
  list.filter(model.rows, fn(row) { row.session == session })
}

fn expected_total(model: Model, session: String) -> Option(Float) {
  session_cost_prop.model_total(model.catalog, session_rows(model, session))
}

fn show(value: Option(Float)) -> String {
  case value {
    None -> "unknown"
    Some(x) -> float.to_string(x)
  }
}

fn expect(what: String, found: Option(Float), expected: Option(Float)) -> Nil {
  case session_cost_prop.close(found, expected) {
    True -> Nil
    False ->
      panic as {
        what <> ": cache " <> show(found) <> ", recomputed " <> show(expected)
      }
  }
}

pub fn main() -> Nil {
  proptest.check(
    "cached session costs equal full recomputation",
    2,
    case_generator(),
    fn(c) { cost_case(c) },
  )
}

type Catalog =
  List(#(#(String, String), Cost))

// Each rewrite gets a later modification time, a distinct revision.
fn write_catalog(path: String, catalog: Catalog, version: Int) -> Nil {
  proptest.write_file(
    path,
    <<session_cost_prop.catalog_json(catalog):utf8>>,
    1_700_000_000 + version,
  )
}

fn cost_case(c: Case) -> Nil {
  let home = proptest.scratch_home("albedo-proptest-cost")
  proptest.putenv("ALBEDO_HOME", home)
  let catalog_path = home <> "/models.json"
  write_catalog(catalog_path, c.catalog, 0)
  let ledger = proptest.daemon_ledger(home <> "/ledger.db")
  let _ =
    list.fold(c.ops, #(Model(c.catalog, []), 1), fn(state, op) {
      apply_op(ledger, catalog_path, state, op)
    })
  assert store.close(ledger) == Ok(Nil)
  proptest.remove_tree(home)
}

fn apply_op(
  ledger: store.Store,
  catalog_path: String,
  state: #(Model, Int),
  op: Op,
) -> #(Model, Int) {
  let #(model, version) = state
  case op {
    Insert(row) -> {
      // The ledger stores one row per request.
      insert(ledger, row)
      #(
        Model(
          ..model,
          rows: list.append(
            model.rows,
            list.repeat(session_cost_prop.Row(..row, count: 1), row.count),
          ),
        ),
        version,
      )
    }
    Lose(session, nth) -> lose(ledger, state, session, nth)
    Reprice(catalog) -> {
      write_catalog(catalog_path, catalog, version)
      #(Model(..model, catalog: catalog), version + 1)
    }
    Total(session) -> {
      let expected = expected_total(model, session)
      proptest.bump(case expected {
        None -> "read_unknown"
        Some(_) -> "read_priced"
      })
      expect("total " <> session, session_cost.total(ledger, session), expected)
      state
    }
    Totals(sessions) -> {
      let found = session_cost.totals(ledger, sessions)
      list.each(sessions, fn(session) {
        expect(
          "totals " <> session,
          found(session),
          expected_total(model, session),
        )
      })
      state
    }
    Overall -> overall(ledger, state)
    Flush -> {
      store.query(ledger, fn(_) { Nil })
      state
    }
  }
}

fn lose(
  ledger: store.Store,
  state: #(Model, Int),
  session: String,
  nth: Int,
) -> #(Model, Int) {
  let #(model, version) = state
  let own = session_rows(model, session)
  case nth < list.length(own) {
    False -> state
    True -> {
      proptest.bump("lose")
      let assert Ok(_) =
        store.writing(ledger, fn(db) {
          albedo_sqlite.run(
            "DELETE FROM provider_requests WHERE id=(SELECT id FROM provider_requests WHERE session=? ORDER BY id LIMIT 1 OFFSET ?)",
            on: db,
            with: [sqlight.text(session), sqlight.int(nth)],
          )
        })
      let #(_, kept) =
        list.fold(model.rows, #(0, []), fn(acc, row) {
          let #(seen, kept) = acc
          case row.session == session {
            True if seen == nth -> #(seen + 1, kept)
            True -> #(seen + 1, [row, ..kept])
            False -> #(seen, [row, ..kept])
          }
        })
      #(Model(..model, rows: list.reverse(kept)), version)
    }
  }
}

fn overall(ledger: store.Store, state: #(Model, Int)) -> #(Model, Int) {
  let #(model, _) = state
  let sessions = list.map(model.rows, fn(row) { row.session }) |> list.unique
  let expected =
    list.fold(sessions, #(0.0, False), fn(acc, session) {
      case expected_total(model, session) {
        Some(cost) -> #(acc.0 +. cost, acc.1)
        None -> #(acc.0, True)
      }
    })
  let assert Some(found) = session_cost.overall(ledger)
  expect("overall", Some(found.0), Some(expected.0))
  assert found.1 == expected.1
  state
}
