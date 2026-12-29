import albedo/generated/sql/records/usage/session_cost_sql
import albedo_model/cost
import albedo_sdk/settings
import albedo_sdk/store
import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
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
const pricing = "2"

type Estimate {
  Estimate(session: String, usd: Option(Float), requests: Int, through: Int)
}

/// USD for every metered request, including summaries and warmups. A request
/// whose provider reported its cost (upstream's `cost` column) counts that
/// figure; any other is estimated at catalog rates. An unpriced or unmetered
/// successful request makes the total unknown, not free; a failure without
/// reported usage was not metered and costs nothing.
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
      Ok(price(catalog, rows))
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

/// The catalog upstream's models extension keeps; the session cost reads it
/// where `albedo_models_dev` saves it.
fn catalog() -> String {
  settings.home() <> "/models.json"
}

/// Each session's added cost: reported figures as they are, the rest priced at
/// catalog rates. An estimate that is unknown leaves the session unknown.
fn price(
  catalog: String,
  rows: List(session_cost_sql.PendingRowsRow),
) -> Dict(String, Option(Float)) {
  let #(billed, estimated) =
    list.map(rows, fn(row) { #(row, reported(row)) })
    |> list.partition(fn(entry) { option.is_some(entry.1) })
  let estimates =
    price_grouped(
      prices(catalog),
      list.map(estimated, fn(entry) { terms(entry.0) }),
    )
    |> dict.from_list
  list.fold(billed, estimates, fn(totals, entry) {
    let usd = option.unwrap(entry.1, 0.0) *. int.to_float({ entry.0 }.count)
    dict.upsert(totals, { entry.0 }.session, fn(found) {
      case found {
        Some(total) -> option.map(total, float.add(_, usd))
        None -> Some(usd)
      }
    })
  })
}

/// The figure the provider reported for one such request, as upstream's
/// `spent` shows it: charged, then counted, then list price.
fn reported(row: session_cost_sql.PendingRowsRow) -> Option(Float) {
  option.then(row.cost, cost.from_json)
  |> option.then(cost.amount)
  |> option.map(fn(amount) { amount.1 })
}

/// A row in the order `albedo_session_cost:price_grouped` reads, built by
/// field name so a changed query cannot shift a column silently.
fn terms(row: session_cost_sql.PendingRowsRow) -> List(Dynamic) {
  let tokens = fn(count) {
    option.map(count, dynamic.int) |> option.unwrap(dynamic.nil())
  }
  [
    dynamic.string(row.session),
    dynamic.string(row.profile),
    dynamic.string(row.provider),
    dynamic.string(row.model),
    tokens(row.input_tokens),
    tokens(row.cached_input_tokens),
    tokens(row.cache_creation_tokens),
    tokens(row.cache_write_5m_tokens),
    tokens(row.cache_write_1h_tokens),
    tokens(row.output_tokens),
    dynamic.string(row.outcome),
    dynamic.int(row.count),
  ]
}

@external(erlang, "albedo_session_cost", "revision")
fn revision(catalog: String) -> String

/// Each catalog model's `cost` object by provider and model id, empty when the
/// daemon was built without `albedo_models_dev` or the catalog is unreadable.
@external(erlang, "albedo_session_cost", "prices")
fn prices(catalog: String) -> Dict(#(String, String), Dynamic)

/// Prices each session's rows with the catalog's `{provider, model}` prices.
@external(erlang, "albedo_session_cost", "price_grouped")
fn price_grouped(
  prices: Dict(#(String, String), Dynamic),
  rows: List(List(Dynamic)),
) -> List(#(String, Option(Float)))
