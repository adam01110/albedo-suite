//// Native stream observations. The session owner assigns sequence numbers and
//// serializes each envelope once; workers never construct public JSON events.

import albedo/runtime/state as runtime_state
import albedo_bytes/scalars
import albedo_model/size

import albedo/commands/shell_commands
import albedo/composition/selection
import albedo/history/projection as history_projection
import albedo/kernel as python
import albedo/observation/tool_progress as progress
import albedo/refusal
import albedo/session/session_activity
import albedo/session/side_question
import albedo/storage/mail
import albedo/storage/operations
import albedo/usage/usage
import albedo_clock
import albedo_model as types
import albedo_model/cost
import albedo_sdk/compaction
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/kernel as sdk_kernel
import albedo_sdk/page
import albedo_sdk/transcript
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

/// What a client shows about the kernel: its state and the jobs it runs.
pub type KernelFacts {
  KernelFacts(
    instance_id: Option(String),
    build: Option(String),
    state: runtime_state.KernelState,
    stage: Option(String),
    stale: Option(python.Stale),
    live_job_count: Option(Int),
    running_jobs: Option(List(sdk_kernel.Job)),
  )
}

pub type Event {
  Status(session_activity.Status)
  Input(operations.InputOutcome, Option(operations.Display))
  Text(run_id: String, message_id: String, text: String)
  Thinking(
    run_id: String,
    message_id: String,
    text: String,
    elapsed_ms: Option(Int),
  )
  /// `replaces` names the live segments whose streamed text this durable
  /// entry represents, as an exact ordered prefix.
  Message(entry: history_projection.Entry, replaces: List(String))
  SideQuestion(side_question.Exchange)
  ShellCommand(shell_commands.Command)
  ToolProgress(Option(progress.Snapshot))
  Tool(
    call: types.ToolCall,
    output: String,
    trace: Option(json.Json),
    progress_id: String,
    position: Int,
    failed: Bool,
  )
  ToolWithImages(
    call: types.ToolCall,
    output: String,
    trace: Option(json.Json),
    progress_id: String,
    position: Int,
    images: List(types.Image),
    failed: Bool,
    /// The session's committed tool results, this one included, or None when
    /// the ledger could not be read (albedo-suite).
    tool_calls: Option(Int),
  )
  Note(entry_id: String, origin: String, text: String, mail: Option(json.Json))
  Retry(run_id: String, attempt: Int, reason: String, delay_ms: Int)
  /// The usage of the session: the measurement of the last call, and the total
  /// cost of every call that it made. Each value can be absent alone: a reload
  /// clears the measurement, and a provider that names no price leaves the
  /// total empty.
  Usage(usage: Option(usage.Metadata), spent: Option(types.Cost))
  /// `Usage` with the suite's catalog-rate session estimate.
  CostedUsage(Option(usage.Metadata), Option(types.Cost), Option(Float))
  Committed(
    high_water: Int,
    replaces_live_ids: List(String),
    replaces_all_live: Bool,
  )
  TurnCompleted(
    run_id: String,
    state: operations.TurnState,
    input_ids: List(String),
  )
  Compacted(
    observation: Option(compaction.Observation),
    evicted: Int,
    summary: String,
  )
  Failure(run_id: Option(String), code: FailureCode, message: String)
  Invalidate(kind: InvalidateKind, url: String)
  /// The kernel's job facts changed; published only when they did.
  Kernel(KernelFacts)
  /// The loaded extensions' sidebar values changed; published only when they did.
  Glances(List(selection.Glance))
  /// A worker liveness handshake, never a public observation.
  Checkpoint
  ProviderStarted
}

/// Why the session reports a failure outside a request.
pub type FailureCode {
  SessionError
  TurnPersistenceFailed
  TurnFailed
  SalvageFailed
  HistoryPublicationFailed
  ToolPublicationFailed
}

fn failure_code_name(code: FailureCode) -> String {
  case code {
    SessionError -> "session_error"
    TurnPersistenceFailed -> "turn_persistence_failed"
    TurnFailed -> "turn_failed"
    SalvageFailed -> "salvage_failed"
    HistoryPublicationFailed -> "history_publication_failed"
    ToolPublicationFailed -> "tool_publication_failed"
  }
}

/// Which resource a client should read again.
pub type InvalidateKind {
  StaleSession
  StaleContext
  StaleSettings
  StaleCatalog
  StaleExtension
}

fn invalidate_kind_name(kind: InvalidateKind) -> String {
  case kind {
    StaleSession -> "session"
    StaleContext -> "context"
    StaleSettings -> "settings"
    StaleCatalog -> "catalog"
    StaleExtension -> "extension"
  }
}

pub fn error(message: String) -> Event {
  Failure(None, SessionError, message)
}

pub fn note(origin: String, text: String) -> Event {
  Note(mail.new_id(), origin, text, None)
}

pub fn stream_event(
  run_id: String,
  message_id: String,
  incoming: types.Event,
) -> Option(Event) {
  case incoming {
    types.TextDelta(_, _, "") | types.ThinkingDelta("") -> None
    types.TextDelta(output_index, content_index, value) ->
      Some(Text(
        run_id,
        message_id
          <> ":"
          <> int.to_string(output_index)
          <> ":"
          <> int.to_string(content_index),
        value,
      ))
    types.ThinkingDelta(value) ->
      Some(Thinking(run_id, message_id <> ":thinking", value, None))
    types.ArgumentsDelta(_, _, _)
    | types.CallStarted(..)
    | types.Started(_)
    | types.Responded(_)
    | types.RefusalHeaders(..)
    | types.Metered(..)
    | types.Served(..)
    | types.Billed(_) -> None
  }
}

pub fn tool_progress_event(snapshot: progress.Snapshot) -> Event {
  ToolProgress(Some(snapshot))
}

pub fn clear_tool_progress() -> Event {
  ToolProgress(None)
}

pub fn encode(session: String, sequence: Int, event: Event) -> json.Json {
  let #(kind, data) = case event {
    Status(value) -> #("status", status(value))
    Input(value, _) -> #("input", json.object([#("input", input(value))]))
    Text(run_id, message_id, text) -> #(
      "text",
      delta(run_id, message_id, text, None),
    )
    Thinking(run_id, message_id, text, elapsed) -> #(
      "thinking",
      delta(run_id, message_id, text, elapsed),
    )
    SideQuestion(exchange) -> #(
      "side_question",
      json.object([#("side_question", side_question.encode(exchange))]),
    )
    ShellCommand(command) -> #(
      "shell_command",
      json.object([#("shell_command", shell_commands.encode(command))]),
    )
    Message(entry, replaces) -> #(
      "message",
      json.object([
        #("entry", history_projection.encode(session, entry, 65_536)),
        #("replaces_live_ids", json.array(replaces, json.string)),
      ]),
    )
    ToolProgress(value) -> #(
      "tool_progress",
      json.object([#("progress", json.nullable(value, progress))]),
    )
    Tool(call, output, trace, progress_id, position, failed) -> #(
      "tool",
      tool(
        session,
        call,
        output,
        trace,
        progress_id,
        position,
        [],
        failed,
        None,
      ),
    )
    ToolWithImages(
      call,
      output,
      trace,
      progress_id,
      position,
      images,
      failed,
      tool_calls,
    ) -> #(
      "tool",
      tool(
        session,
        call,
        output,
        trace,
        progress_id,
        position,
        images,
        failed,
        tool_calls,
      ),
    )
    Note(id, origin, text, letter) -> #(
      "note",
      json.object([
        #("entry_id", json.string(id)),
        #("origin", json.string(sdk_http_api.scalar_prefix(origin, 256))),
        #("text", json.string(sdk_http_api.scalar_prefix(text, 262_144))),
        #("mail", json.nullable(letter, fn(value) { value })),
      ]),
    )
    Retry(run_id, attempt, reason, delay_ms) -> #(
      "retry",
      json.object([
        #("run_id", json.string(run_id)),
        #("attempt", json.int(attempt)),
        #("reason", sdk_http_api.reason("provider_retry", reason)),
        #("delay_ms", json.int(delay_ms)),
      ]),
    )
    Usage(metadata, spent) -> #("usage", usage(metadata, spent))
    CostedUsage(metadata, spent, cost) -> #(
      "usage",
      costed_usage(metadata, spent, cost),
    )
    Committed(high_water, replaces_live_ids, replaces_all_live) -> #(
      "committed",
      json.object([
        #("high_water", json.int(high_water)),
        #("replaces_live_ids", json.array(replaces_live_ids, json.string)),
        #("replaces_all_live", json.bool(replaces_all_live)),
      ]),
    )
    TurnCompleted(run_id, state, ids) -> #(
      "turn_completed",
      json.object([
        #("run_id", json.string(run_id)),
        #("state", json.string(operations.turn_state_name(state))),
        #("input_ids", json.array(list.take(ids, 200), json.string)),
        #("input_count", json.int(list.length(ids))),
        #("truncated", json.bool(list.length(ids) > 200)),
      ]),
    )
    Compacted(observation, evicted, summary) -> #(
      "compacted",
      json.object([
        #(
          "strategy",
          json.nullable(
            option.map(observation, fn(value) { value.strategy }),
            json.string,
          ),
        ),
        #("before_tokens", json.null()),
        #("after_tokens", json.null()),
        #("evicted_entries", json.int(evicted)),
        #("summary", json.string(sdk_http_api.scalar_prefix(summary, 32_768))),
      ]),
    )
    Failure(run_id, code, message) -> #(
      "error",
      json.object([
        #("run_id", json.nullable(run_id, json.string)),
        #("code", json.string(failure_code_name(code))),
        #("message", json.string(sdk_http_api.scalar_prefix(message, 4096))),
      ]),
    )
    Invalidate(kind, url) -> #(
      "invalidate",
      json.object([
        #("kind", json.string(invalidate_kind_name(kind))),
        #("url", json.string(url)),
      ]),
    )
    Kernel(facts) -> #("kernel", json.object([#("kernel", kernel(facts))]))
    Glances(values) -> #(
      "glances",
      json.object([#("glances", glances(values))]),
    )
    Checkpoint | ProviderStarted -> #("checkpoint", json.null())
  }
  json.object([
    #("type", json.string(kind)),
    #("sequence", json.int(sequence)),
    #("data", data),
  ])
}

fn delta(
  run_id: String,
  message_id: String,
  text: String,
  elapsed: Option(Int),
) -> json.Json {
  let fields = [
    #("run_id", json.string(run_id)),
    #("message_id", json.string(message_id)),
    #("text", json.string(text)),
  ]
  json.object(case elapsed {
    None -> fields
    Some(value) -> [#("elapsed_ms", json.int(value)), ..fields]
  })
}

fn tool(
  session: String,
  call: types.ToolCall,
  output: String,
  trace: Option(json.Json),
  progress_id: String,
  position: Int,
  images: List(types.Image),
  failed: Bool,
  tool_calls: Option(Int),
) -> json.Json {
  // A large completed argument document is fetched from its durable entry;
  // live publication never parses it merely to discard the value.
  let arguments = case string.code_unit_size(call.arguments) <= 65_536 {
    True -> transcript.argument_json(call.arguments)
    False -> json.null()
  }
  let result = json.string(output)
  let result_bytes = sdk_http_api.encoded_size(result)
  let size =
    sdk_http_api.encoded_size(arguments)
    + result_bytes
    + { option.map(trace, sdk_http_api.encoded_size) |> option.unwrap(0) }
  // ACP snapshots have their own bounded allowance; a one-line edit should
  // not force clients to fetch the same result again from history.
  let snapshot_bytes = option.map(trace, snapshot_size) |> option.unwrap(0)
  let complete =
    string.code_unit_size(call.arguments) <= 65_536
    && size <= 65_536 + int.min(snapshot_bytes, 262_144)
  json.object([
    #("entry_id", json.string(int.to_string(position))),
    #("session_tool_calls", json.nullable(tool_calls, json.int)),
    #(
      "images",
      json.array(
        list.index_map(images, fn(image, index) {
          let #(mime, width, height, bytes) = types.image_meta(image)
          let field = "image-" <> int.to_string(index)
          json.object([
            #("mime_type", json.string(mime)),
            #("width", json.int(width)),
            #("height", json.int(height)),
            #("original_bytes", json.int(bytes)),
            #(
              "reference",
              json.object([
                #(
                  "url",
                  json.string(
                    "/sessions/"
                    <> session
                    <> "/history/"
                    <> int.to_string(position)
                    <> "/"
                    <> field,
                  ),
                ),
                #("field", json.string(field)),
                #("bytes", json.int(bytes)),
              ]),
            ),
          ])
        }),
        fn(value) { value },
      ),
    ),
    #("tool_call_id", json.string(call.id)),
    #("progress_call_id", json.string(progress_id)),
    #("name", json.string(call.name)),
    #("title", json.nullable(progress.call_title(call), json.string)),
    #("arguments", case complete {
      True -> arguments
      False -> json.null()
    }),
    #("result", case complete {
      True -> result
      False -> json.null()
    }),
    #("trace", case complete {
      True -> json.nullable(trace, fn(value) { value })
      False -> json.null()
    }),
    #("content_complete", json.bool(complete)),
    #(
      "status",
      json.string(case failed {
        True -> "failed"
        False -> "completed"
      }),
    ),
    #("reference", case complete {
      True -> json.null()
      False ->
        json.object([
          #(
            "url",
            json.string(
              "/sessions/" <> session <> "/history/" <> int.to_string(position),
            ),
          ),
          #("field", json.string("result")),
          #("bytes", json.int(result_bytes)),
        ])
    }),
  ])
}

fn snapshot_size(trace: json.Json) -> Int {
  let text_size =
    decode.map(decode.optional(decode.string), fn(text) {
      json.nullable(text, json.string) |> sdk_http_api.encoded_size
    })
  let change = {
    use old <- decode.optional_field("old_text", 0, text_size)
    use new <- decode.optional_field("new_text", 0, text_size)
    decode.success(old + new)
  }
  json.parse(
    json.to_string(trace),
    decode.field("changes", decode.list(change), decode.success),
  )
  |> result.map(fn(sizes) {
    list.fold(sizes, 0, fn(total, size) { total + size })
  })
  |> result.unwrap(0)
}

pub fn kernel(facts: KernelFacts) -> json.Json {
  let reasons = case facts.stale {
    None -> []
    Some(python.Bundle) -> [
      sdk_http_api.reason("bundle", "kernel bundle differs from the daemon"),
    ]
    Some(python.Modules) -> [
      sdk_http_api.reason(
        "modules",
        "kernel modules differ from the session selection",
      ),
    ]
    Some(python.Protocol) -> [
      sdk_http_api.reason("protocol", "kernel protocol differs from the daemon"),
    ]
  }
  json.object([
    #("instance_id", json.nullable(facts.instance_id, json.string)),
    #("build", json.nullable(facts.build, json.string)),
    #("state", json.string(runtime_state.kernel_state_name(facts.state))),
    #("stage", json.nullable(facts.stage, json.string)),
    #("stale", json.bool(facts.stale != None)),
    #("staleness_reasons", json.preprocessed_array(reasons)),
    #("live_job_count", json.nullable(facts.live_job_count, json.int)),
    #(
      "running_jobs",
      json.nullable(facts.running_jobs, fn(jobs) {
        json.array(jobs, sdk_kernel.job_json)
      }),
    ),
  ])
}

pub fn glances(values: List(selection.Glance)) -> json.Json {
  json.array(values, glance)
}

fn glance(value: selection.Glance) -> json.Json {
  json.object([
    #("extension", json.string(value.extension)),
    #("title", json.string(value.value.title)),
    #("rows", json.array(value.value.rows, glance_row)),
    #("url", json.string(value.url)),
  ])
}

fn glance_row(row: page.Row) -> json.Json {
  json.object([
    #("id", json.string(row.id)),
    #("text", json.string(sdk_http_api.scalar_prefix(row.text, 256))),
    #("badge", json.string(row.badge)),
    #("detail", json.string(sdk_http_api.scalar_prefix(row.detail, 256))),
    #("resource", json.null()),
    #(
      "tone",
      json.string(case row.tone {
        page.Plain -> "plain"
        page.Active -> "active"
        page.Warning -> "warning"
        page.Muted -> "muted"
      }),
    ),
  ])
}

pub fn status(value: session_activity.Status) -> json.Json {
  json.object([
    #("phase", json.string(session_activity.phase_name(value.phase))),
    #("run_id", json.nullable(value.run_id, json.string)),
    #("interrupt_requested", json.bool(value.interrupt_requested)),
    #(
      "blocking_reason",
      json.nullable(value.blocking_reason, sdk_http_api.reason(
        "inputs_blocked",
        _,
      )),
    ),
    #(
      "compaction",
      json.nullable(value.compaction, fn(progress) {
        json.object([
          #("strategy", json.string(progress.strategy)),
          #("stage", json.string(compaction.progress_stage(progress.stage))),
          #("completed", json.int(progress.completed)),
          #("total", json.nullable(progress.total, json.int)),
          #("active", json.int(progress.active)),
          #("started_at", timestamp(progress.started_at)),
        ])
      }),
    ),
  ])
}

pub fn activity(value: session_activity.Projection) -> json.Json {
  let encoded = activity_value(value)
  case sdk_http_api.encoded_size(encoded) <= 16_384 {
    True -> encoded
    False ->
      case value.lines {
        [] -> encoded
        [first, ..rest] ->
          activity(
            session_activity.Projection(..value, lines: case first.text {
              "" -> rest
              text -> {
                let count = scalars.length(text)
                [
                  session_activity.Line(
                    first.kind,
                    scalars.drop(text, int.max(1, count / 2)),
                  ),
                  ..rest
                ]
              }
            }),
          )
      }
  }
}

fn activity_value(value: session_activity.Projection) -> json.Json {
  json.object([
    #(
      "lines",
      json.array(value.lines, fn(line) {
        json.object([
          #("kind", json.string(session_activity.line_kind_name(line.kind))),
          #("text", json.string(line.text)),
        ])
      }),
    ),
    #("output_scalars", json.int(value.output_scalars)),
    #("output_utf8_bytes", json.int(value.output_utf8_bytes)),
    #("observed_at", timestamp(value.observed_at)),
    #(
      "current_request",
      json.nullable(value.current_request, fn(request) {
        json.object([
          #("input_id", json.string(request.id)),
          #("text", json.string(request.text)),
        ])
      }),
    ),
    #("latest_progress", json.nullable(value.latest_progress, json.string)),
    #(
      "latest_input",
      json.nullable(value.latest_input, fn(input) {
        json.object([
          #("input_id", json.string(input.id)),
          #(
            "source",
            json.string(session_activity.input_source_name(input.source)),
          ),
          #("bytes", json.int(input.bytes)),
        ])
      }),
    ),
    #(
      "latest_answer",
      json.nullable(value.latest_answer, fn(answer) {
        json.object([
          #("message_id", json.string(answer.id)),
          #("bytes", json.int(answer.bytes)),
        ])
      }),
    ),
  ])
}

pub fn progress(value: progress.Snapshot) -> json.Json {
  let fields = [
    #("call_id", json.string(value.call_id)),
    #("tool_call_id", json.nullable(value.tool_call_id, json.string)),
    #("name", json.string(value.name)),
    #("phase", json.string(progress.phase_name(value.phase))),
    #("intent", json.string("unknown")),
    #("title", json.nullable(value.title, json.string)),
  ]
  json.object(case value.code {
    None -> fields
    Some(#(offset, text)) -> [
      #(
        "preview",
        json.object([
          #("offset_scalars", json.int(offset)),
          #("text", json.string(text)),
        ]),
      ),
      ..fields
    ]
  })
}

pub fn input(value: operations.InputOutcome) -> json.Json {
  let receipt = value.receipt
  let admitted = receipt.status == operations.Accepted
  let problem =
    json.nullable(receipt.rejection, fn(rejection) {
      sdk_http_api.problem(
        refusal.failure(refusal.RetainedRejection(
          rejection.status,
          rejection.code,
          rejection.detail,
        )),
      )
    })
  json.object([
    #("id", json.string(receipt.operation.id)),
    #("session_id", json.string(receipt.operation.target)),
    #("kind", json.string(operations.kind_name(receipt.operation.kind))),
    #("admission", json.string(operations.status_name(receipt.status))),
    #("http_status", json.int(receipt.http_status)),
    #("problem", problem),
    #("accepted_at", case admitted {
      True -> timestamp(receipt.created_at)
      False -> json.null()
    }),
    #("acceptance_order", case admitted {
      True -> json.int(value.acceptance_order)
      False -> json.null()
    }),
    #(
      "delivery",
      json.nullable(receipt.delivery, fn(delivery) {
        json.string(operations.delivery_name(delivery))
      }),
    ),
    #(
      "blocking_reason",
      json.nullable(receipt.blocking_reason, sdk_http_api.reason(
        "input_blocked",
        _,
      )),
    ),
    #("transcript_position", json.nullable(receipt.committed_seq, json.int)),
    #(
      "turn",
      json.nullable(value.turn, fn(turn) {
        json.object([
          #("id", json.string(turn.id)),
          #("state", json.string(operations.turn_state_name(turn.state))),
          #("started_at", timestamp(turn.started_at)),
          #("ended_at", json.nullable(turn.ended_at, timestamp)),
          #("outcome", json.null()),
        ])
      }),
    ),
    #("client_id", json.nullable(receipt.operation.client_id, json.string)),
  ])
}

/// The amount that a client shows for the spend of a session, and the statement
/// that the amount belongs to. The daemon derives both, so the usage of the
/// session and the request log give the same answer, and no client selects one.
fn cost(spent: Option(types.Cost)) -> json.Json {
  case option.then(spent, cost.amount) {
    Some(#(basis, usd)) ->
      json.object([
        #("usd", json.float(usd)),
        #("basis", json.string(cost.basis_name(basis))),
      ])
    None -> json.null()
  }
}

pub fn usage(
  metadata: Option(usage.Metadata),
  spent: Option(types.Cost),
) -> json.Json {
  json.object(usage_fields(metadata, spent))
}

pub fn costed_usage(
  metadata: Option(usage.Metadata),
  spent: Option(types.Cost),
  estimate: Option(Float),
) -> json.Json {
  json.object([
    #("session_cost_usd", json.nullable(estimate, json.float)),
    ..usage_fields(metadata, spent)
  ])
}

fn usage_fields(
  metadata: Option(usage.Metadata),
  spent: Option(types.Cost),
) -> List(#(String, json.Json)) {
  let tokens = option.then(metadata, fn(value) { value.tokens })
  let counter = fn(read) { json.nullable(option.map(tokens, read), json.int) }
  let #(missed, drifted) =
    usage.loss_tokens(option.then(metadata, fn(value) { value.cache_loss }))
  [
    #(
      "model",
      json.nullable(
        option.map(metadata, fn(value) { value.model }),
        json.string,
      ),
    ),
    #(
      "observed_at",
      json.nullable(
        option.map(metadata, fn(value) { value.recorded_at }),
        timestamp,
      ),
    ),
    #("prompt_tokens", counter(fn(value) { value.prompt_tokens })),
    #(
      "cached_prompt_tokens",
      json.nullable(
        option.then(tokens, fn(value) { value.cached_prompt_tokens }),
        json.int,
      ),
    ),
    #(
      "cache_write_tokens",
      json.nullable(
        option.then(tokens, fn(value) { value.cache_creation_tokens }),
        json.int,
      ),
    ),
    #("completion_tokens", counter(fn(value) { value.completion_tokens })),
    #(
      "total_tokens",
      counter(fn(value) { value.prompt_tokens + value.completion_tokens }),
    ),
    #(
      "elapsed_ms",
      json.nullable(
        option.then(metadata, fn(value) { value.elapsed_ms }),
        json.int,
      ),
    ),
    #(
      "tokens_per_second",
      json.nullable(option.then(metadata, usage.tokens_per_second), json.float),
    ),
    #(
      "size",
      json.nullable(
        option.then(metadata, fn(value) { value.size }),
        size.total_json,
      ),
    ),
    #("cache_miss_tokens", json.nullable(missed, json.int)),
    #("cache_drift_tokens", json.nullable(drifted, json.int)),
    #("spent", cost(spent)),
    #("context_window_tokens", json.null()),
    #("cache_ttl_seconds", json.null()),
    #("cache_fade", case option.then(metadata, fn(value) { value.cache }) {
      None -> json.array([], fn(value) { value })
      Some(fade) ->
        json.array(list.take(fade.steps, 200), fn(step) {
          json.object([
            #("at", timestamp(fade.anchor_ms + step.after_ms)),
            #("cached_tokens", json.nullable(step.cached, json.int)),
          ])
        })
    }),
  ]
}

fn timestamp(value: Int) -> json.Json {
  json.string(albedo_clock.format_rfc3339(value))
}

/// Advance bounded live activity from native values, without parsing an
/// envelope or reconstructing argument fragments.
pub fn observe(
  projection: session_activity.Projection,
  event: Event,
  now: Int,
) -> session_activity.Projection {
  let projection = session_activity.Projection(..projection, observed_at: now)
  case event {
    Status(value) ->
      case value.phase {
        session_activity.Preparing ->
          session_activity.Projection(..projection, streamed_answer: False)
        _ -> projection
      }
    Text(_, _, text) ->
      session_activity.output(projection, session_activity.AssistantLine, text)
    Thinking(_, _, text, _) ->
      session_activity.output(projection, session_activity.ThinkingLine, text)
    Input(outcome, Some(display)) ->
      case outcome.receipt.delivery {
        Some(operations.Committed) ->
          session_activity.input(
            projection,
            outcome.receipt.operation.id,
            case display.source {
              operations.DisplayChat | operations.DisplayContinue ->
                session_activity.Chat
              operations.DisplayMail -> session_activity.Agent
              _ -> session_activity.System
            },
            display.text,
          )
        _ -> projection
      }
    Message(entry, _) -> {
      let text =
        list.filter_map(entry.parts, fn(part) {
          case part {
            history_projection.Text(_, value) -> Ok(value)
            _ -> Error(Nil)
          }
        })
        |> string.concat
      case entry.kind {
        "assistant" if text != "" ->
          session_activity.answer(projection, entry.id, text)
        "assistant" -> projection
        "user" ->
          case entry.input_id {
            None ->
              session_activity.append(
                projection,
                session_activity.InputLine,
                text,
              )
            Some(_) -> projection
          }
        "thinking" -> projection
        "note" | "compaction" | "image_fit" ->
          session_activity.append(projection, session_activity.NoteLine, text)
        _ -> projection
      }
    }
    Tool(_, output, _, _, _, _) | ToolWithImages(_, output, _, _, _, _, _, _) -> {
      let text =
        json.parse(
          output,
          decode.field("output", decode.string, decode.success),
        )
        |> result.unwrap(output)
      session_activity.append(projection, session_activity.ToolLine, text)
    }
    Note(_, "agent", text, None) ->
      session_activity.Projection(
        ..projection,
        latest_progress: Some(sdk_http_api.scalar_prefix(text, 512)),
      )
    Note(_, _, text, _) ->
      session_activity.append(projection, session_activity.NoteLine, text)
    Failure(_, _, text) ->
      session_activity.append(projection, session_activity.ErrorLine, text)
    _ -> projection
  }
}
