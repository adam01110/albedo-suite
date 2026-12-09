import albedo/generated/sql/usage/session_cost_sql
import albedo_models_dev/catalog_cache
import albedo_sdk/settings
import albedo_sdk/store
import gleam/dict
import gleam/float
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import sqlight

/// Each session's estimate is cached in `suite_session_costs` as of its
/// request `through`, priced with the catalog revision `catalog`; `usd` is
/// NULL when a request could not be priced. `requests` counts the rows up to
/// `through`, so a cache row whose session lost rows is recomputed instead of
/// trusted.
/// Bumped whenever pricing rules change, so cached estimates are recomputed.
const pricing = "1"

type Estimate {
  Estimate(session: String, usd: Option(Float), requests: Int, through: Int)
}

/// Estimated USD for every metered request, including summaries and warmups.
/// An unpriced or unmetered successful request makes the total unknown, not
/// free; a failure without reported usage was not metered and costs nothing.
pub fn total(ledger: store.Store, session: String) -> Option(Float) {
  totals(ledger, [session])(session)
}

/// `total` for a page of sessions with one ledger read and one price lookup.
/// A session without requests costs zero; a failed read prices none of them.
/// A session named twice is priced once.
pub fn totals(
  ledger: store.Store,
  sessions: List(String),
) -> fn(String) -> Option(Float) {
  let priced = case sessions {
    [] -> Ok(dict.new())
    _ ->
      estimates(ledger, fn(db, catalog) {
        session_cost_sql.cached_sessions(
          db:,
          sessions: json.to_string(json.array(sessions, json.string)),
          catalog:,
        )
      })
      |> result.map(fn(found) {
        list.map(found, fn(estimate) { #(estimate.session, estimate.usd) })
        |> dict.from_list
      })
  }
  case priced {
    Ok(priced) -> fn(session) {
      dict.get(priced, session) |> result.unwrap(Some(0.0))
    }
    Error(_) -> fn(_) { None }
  }
}

/// Estimated USD across every stored session, archived and child sessions
/// included, with whether any session had an unpriced request and so was left
/// out. A failed read or an unreadable catalog prices nothing.
pub fn overall(ledger: store.Store) -> Option(#(Float, Bool)) {
  let all = fn(db, catalog) { session_cost_sql.cached_all(db:, catalog:) }
  case estimates(ledger, all) {
    Ok(found) ->
      Some(
        list.fold(found, #(0.0, False), fn(total, estimate) {
          case estimate.usd {
            Some(cost) -> #(total.0 +. cost, total.1)
            None -> #(total.0, True)
          }
        }),
      )
    Error(_) -> None
  }
}

/// Prices the sessions `target` selects from their cached estimates plus the
/// requests recorded since, then saves the advanced estimates without waiting
/// for the writer. Only requests newer than a valid cache row are priced.
fn estimates(
  ledger: store.Store,
  target: Target,
) -> Result(List(Estimate), Nil) {
  let catalog = catalog()
  let revision = pricing <> ":" <> revision(catalog)
  let load = fn() {
    store.snapshot(ledger, fn(db) { read(db, catalog, revision, target) })
  }
  use #(found, changed) <- result.map(case load() {
    Ok(found) -> Ok(found)
    Error(_) -> {
      // The cache table is created on first use; a fresh ledger lacks it.
      use _ <- result.try(
        store.query(ledger, session_cost_sql.initialise_schema(db: _))
        |> result.replace_error(Nil),
      )
      load() |> result.replace_error(Nil)
    }
  })
  case changed {
    [] -> Nil
    _ ->
      store.query_then(ledger, fn(db) { save(db, revision, changed) }, fn(_) {
        Nil
      })
  }
  found
}

/// The cache rows of the sessions a page or the whole ledger names.
type Target =
  fn(sqlight.Connection, String) ->
    Result(List(session_cost_sql.CachedRow), String)

fn read(
  db: sqlight.Connection,
  catalog: String,
  revision: String,
  target: Target,
) -> Result(#(List(Estimate), List(Estimate)), String) {
  use cached <- result.try(target(db, revision))
  // Requests after each valid cache row, or every request of the rest.
  let after =
    json.to_string(
      json.array(cached, fn(row) {
        json.preprocessed_array([
          json.string(row.session),
          json.int(case row.valid != 0 {
            True -> row.through
            False -> 0
          }),
        ])
      }),
    )
  use stats <- result.try(session_cost_sql.pending_counts(db:, after:))
  let stats =
    list.map(stats, fn(row) { #(row.session, #(row.count, row.through)) })
  use priced <- result.try(case stats {
    [] -> Ok(dict.new())
    _ -> {
      use rows <- result.try(session_cost_sql.pending_rows(db:, after:))
      Ok(dict.from_list(price_grouped(catalog_cache.prices(catalog), rows)))
    }
  })
  let stats = dict.from_list(stats)
  Ok(
    list.fold(list.reverse(cached), #([], []), fn(acc, row) {
      let base = case row.valid != 0 {
        True -> Estimate(row.session, row.usd, row.requests, row.through)
        False -> Estimate(row.session, Some(0.0), 0, 0)
      }
      case dict.get(stats, row.session) {
        Ok(#(count, through)) -> {
          let added = dict.get(priced, row.session) |> result.unwrap(Some(0.0))
          let next =
            Estimate(
              row.session,
              option.then(base.usd, fn(a) { option.map(added, float.add(a, _)) }),
              base.requests + count,
              int.max(base.through, through),
            )
          #([next, ..acc.0], [next, ..acc.1])
        }
        Error(_) -> #([base, ..acc.0], acc.1)
      }
    }),
  )
}

fn save(
  db: sqlight.Connection,
  revision: String,
  changed: List(Estimate),
) -> Result(Nil, String) {
  use <- store.transaction(db)
  use _ <- result.try(session_cost_sql.initialise_schema(db:))
  list.try_each(changed, fn(estimate) {
    session_cost_sql.save(
      db:,
      session: estimate.session,
      catalog: revision,
      usd: estimate.usd,
      requests: estimate.requests,
      through: estimate.through,
    )
  })
}

fn catalog() -> String {
  settings.home() <> "/models.json"
}

@external(erlang, "albedo_session_cost", "revision")
fn revision(catalog: String) -> String

/// Prices each session's rows with the catalog's `{provider, model}` prices.
@external(erlang, "albedo_session_cost", "price_grouped")
fn price_grouped(
  prices: catalog_cache.Prices,
  rows: List(session_cost_sql.PendingRowsRow),
) -> List(#(String, Option(Float)))
