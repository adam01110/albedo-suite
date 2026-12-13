//// Session cost estimates read through the ledger cache: a page that names a
//// session twice prices it once, and the cache it leaves behind still
//// answers the single-session total.

import albedo/http/http_wire
import albedo/observation/events
import albedo/usage/session_cost
import albedo_file
import albedo_sdk/store
import albedo_sqlite
import gleam/io
import gleam/json
import gleam/option.{None, Some}
import gleam/string
import proptest

const catalog =
  "{\"p\":{\"api\":\"https://p.example/v1\",\"npm\":\"@ai-sdk/openai-compatible\",\"models\":{\"m\":{\"id\":\"m\",\"cost\":{\"input\":1,\"output\":2}}}}}"

pub fn main() -> Nil {
  let home = proptest.scratch_home("albedo-suite-session-cost")
  proptest.putenv("ALBEDO_HOME", home)
  let assert Ok(Nil) =
    albedo_file.write(home <> "/models.json", <<catalog:utf8>>)
  let ledger = proptest.daemon_ledger(home <> "/ledger.db")
  // One million input tokens at 1 USD per million.
  let assert Ok(_) =
    store.writing(ledger, fn(db) {
      albedo_sqlite.run(
        "INSERT INTO provider_requests(session,kind,profile,provider,model,started_ms,finished_ms,outcome,input_tokens,output_tokens,head_hash,inputs) VALUES('a','turn','p','chat_completions:https://p.example/v1','m',0,0,'ok',1000000,0,'',0)",
        on: db,
        with: [],
      )
    })
  let page = session_cost.totals(ledger, ["a", "a", "b"])
  assert page("a") == Some(1.0)
  assert page("b") == Some(0.0)
  // Wait for the cache the page saved, then read it back.
  store.query(ledger, fn(_) { Nil })
  assert session_cost.total(ledger, "a") == Some(1.0)
  assert session_cost.totals(ledger, ["a", "a"])("a") == Some(1.0)
  // A provider-reported cost replaces the estimate for its request, even for
  // a model the catalog cannot price; the others are still estimated.
  let assert Ok(_) =
    store.writing(ledger, fn(db) {
      albedo_sqlite.run(
        "INSERT INTO provider_requests(session,kind,profile,provider,model,started_ms,finished_ms,outcome,input_tokens,output_tokens,head_hash,inputs,cost) VALUES('c','turn','p','chat_completions:https://p.example/v1','m',0,0,'ok',1000000,0,'',0,'{\"charged_usd\":0.25}'),('c','turn','q','chat_completions:https://q.example/v1','unlisted',0,0,'ok',10,10,'',0,'{\"listed_usd\":0.5}'),('c','turn','p','chat_completions:https://p.example/v1','m',0,0,'ok',0,1000000,'',0,NULL)",
        on: db,
        with: [],
      )
    })
  assert session_cost.total(ledger, "c") == Some(2.75)
  assert store.close(ledger) == Ok(Nil)
  proptest.remove_tree(home)
  // The costed usage is upstream's wire usage with the estimate in front.
  let assert "{" <> fields = json.to_string(http_wire.usage(None, None))
  assert json.to_string(events.costed_usage(None, None, Some(1.5)))
    == "{\"session_cost_usd\":1.5," <> fields
  assert string.length(fields) > 1
  io.println("Session cost: repeated sessions in a page are priced once passed")
}
