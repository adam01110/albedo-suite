//// The suite's live event encoders (observation/events.gleam): the
//// `CountedTool` variant must encode exactly as the plain `Tool` event when
//// it carries no count, and `CostedUsage` must be `Usage` plus one estimate,
//// so a client that understands neither still reads the same event.

import albedo/observation/events as view
import albedo/records/usage/usage
import albedo_model as types
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/string
import proptest
import qcheck

pub type Entry {
  Entry(
    sequence: Int,
    call: types.ToolCall,
    body: String,
    progress: String,
    position: Int,
    failed: Bool,
  )
}

fn pick(values: List(a)) -> qcheck.Generator(a) {
  let assert [first, ..rest] = values
  qcheck.from_generators(qcheck.return(first), list.map(rest, qcheck.return))
}

fn call() -> qcheck.Generator(types.ToolCall) {
  qcheck.tuple2(
    pick(["c1", "call-2", "tool/3"]),
    pick(["bash", "read", "imagegen.run"]),
  )
  |> qcheck.map(fn(pair) {
    let #(id, name) = pair
    types.ToolCall(id, name, "{\"path\":\"a.txt\"}")
  })
}

fn position() -> qcheck.Generator(Int) {
  qcheck.from_weighted_generators(#(8, qcheck.bounded_int(1, 500)), [
    #(2, pick([0, 1, 9_007_199_254_740_991])),
  ])
}

fn entry() -> qcheck.Generator(Entry) {
  use sequence, #(call, body), #(progress, position), failed <- qcheck.map4(
    qcheck.bounded_int(0, 100_000),
    qcheck.tuple2(call(), pick(["", "ok", "{\"lines\":3}", "done"])),
    qcheck.tuple2(pick(["p-1", "progress/2"]), position()),
    qcheck.bool(),
  )
  Entry(sequence, call, body, progress, position, failed)
}

fn tool_count() -> qcheck.Generator(Option(Int)) {
  qcheck.option_from(
    qcheck.from_weighted_generators(#(8, qcheck.bounded_int(0, 50)), [
      #(2, pick([0, 1, 10_000])),
    ]),
  )
}

fn publish(entry: Entry, counted: Option(Int)) -> String {
  view.CountedTool(
    entry.call,
    entry.body,
    entry.progress,
    entry.position,
    entry.failed,
    counted,
  )
  |> view.encode(entry.sequence, _)
  |> json.to_string
}

// Properties.

fn same_as_tool(entry: Entry) -> Nil {
  let plain =
    view.Tool(
      entry.call,
      entry.body,
      entry.progress,
      entry.position,
      entry.failed,
    )
    |> view.encode(entry.sequence, _)
    |> json.to_string
  proptest.bump("plain_pair")
  assert plain == publish(entry, None)
}

fn tool_calls_field(input: #(Entry, Option(Int))) -> Nil {
  let #(entry, count) = input
  let counted = publish(entry, count)
  let absent = publish(entry, None)
  let field = case count {
    Some(n) -> "\"session_tool_calls\":" <> int.to_string(n) <> ","
    None -> "\"session_tool_calls\":null,"
  }
  proptest.bump(case count {
    Some(_) -> "tool_calls_echo"
    None -> "tool_calls_null"
  })
  assert string.contains(counted, field)
  // The counter is the only difference between the two publications.
  assert counted
    == string.replace(absent, "\"session_tool_calls\":null,", field)
  // The live event names the transcript entry the history route serves.
  assert string.contains(
    absent,
    "\"entry_id\":\"" <> int.to_string(entry.position) <> "\",",
  )
}

fn metadata() -> qcheck.Generator(Option(usage.Metadata)) {
  qcheck.option_from({
    use prompt, completion, cached, recorded <- qcheck.map4(
      qcheck.bounded_int(0, 100_000),
      qcheck.bounded_int(0, 10_000),
      qcheck.option_from(qcheck.bounded_int(0, 50_000)),
      qcheck.bounded_int(0, 1_000_000),
    )
    usage.Metadata(
      "model-x",
      recorded,
      Some(usage.Tokens(prompt, completion, cached, None, None, None, None)),
      None,
      None,
      None,
      None,
    )
  })
}

fn cost() -> qcheck.Generator(Option(types.Cost)) {
  qcheck.option_from(
    qcheck.bounded_float(0.0, 10.0)
    |> qcheck.map(fn(value) { types.Cost(Some(value), None, None) }),
  )
}

fn estimate() -> qcheck.Generator(Option(Float)) {
  qcheck.option_from(
    qcheck.from_weighted_generators(#(6, qcheck.bounded_float(0.0, 100.0)), [
      #(2, pick([0.0, 0.000001, 1.5, 12_345.678])),
    ]),
  )
}

fn cost_is_only_addition(
  input: #(Option(usage.Metadata), Option(types.Cost), Option(Float)),
) -> Nil {
  let #(metadata, spent, estimate) = input
  let encode = fn(event) { json.to_string(view.encode(7, event)) }
  let plain = encode(view.Usage(metadata, spent))
  let costed = encode(view.CostedUsage(metadata, spent, estimate))
  // The estimate is one field of the usage event, and a missing estimate is
  // still the field, null rather than absent.
  let missing = "\"session_cost_usd\":null"
  let field = case estimate {
    None -> missing
    Some(value) -> "\"session_cost_usd\":" <> json.to_string(json.float(value))
  }
  proptest.bump(case estimate {
    None -> "no_estimate"
    Some(_) -> "estimate"
  })
  assert string.contains(plain, missing)
  assert costed == string.replace(plain, missing, field)
}

pub fn main() -> Nil {
  proptest.check(
    "tool event with no images equals the plain tool event",
    20,
    entry(),
    same_as_tool,
  )
  proptest.check(
    "tool event echoes the ledger counter and entry id",
    20,
    qcheck.tuple2(entry(), tool_count()),
    tool_calls_field,
  )
  proptest.check(
    "costed usage adds one estimate to the usage event",
    20,
    qcheck.map3(metadata(), cost(), estimate(), fn(metadata, cost, estimate) {
      #(metadata, cost, estimate)
    }),
    cost_is_only_addition,
  )
}
