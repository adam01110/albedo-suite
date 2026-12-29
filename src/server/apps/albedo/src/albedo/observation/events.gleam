//// Native stream observations. The session owner assigns sequence numbers and
//// serializes each envelope once; workers never construct public JSON events.

import albedo/runtime/state as runtime_state
import albedo_bytes/scalars

import albedo/assembly/composition/selection
import albedo/kernel as python
import albedo/kernel/commands/tool_progress as progress
import albedo/observation/session_activity
import albedo/platform/refusal
import albedo/records/commands/shell_commands
import albedo/records/history/projection as history_projection
import albedo/records/side_question
import albedo/records/storage/operations
import albedo/records/usage/usage
import albedo_clock
import albedo_model as types
import albedo_sdk/compaction
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/kernel as sdk_kernel
import albedo_sdk/page
import albedo_wire/common
import albedo_wire/sessions as wire
import albedo_wire/unreferenced as stream
import albedo_wire_router as router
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
    progress_id: String,
    position: Int,
    failed: Bool,
  )
  /// `Tool` with the session's running tool call count (albedo-suite).
  CountedTool(
    call: types.ToolCall,
    output: String,
    progress_id: String,
    position: Int,
    failed: Bool,
    session_tool_calls: Option(Int),
  )
  Note(origin: String, text: String)
  Retry(run_id: String, attempt: Int, reason: String, delay_ms: Int)
  /// The usage of the session: the measurement of the last call, and the total
  /// cost of every call that it made. Each value can be absent alone: a reload
  /// clears the measurement, and a provider that names no price leaves the
  /// total empty.
  Usage(usage: Option(usage.Metadata), spent: Option(types.Cost))
  /// `Usage` with the catalog-rate session estimate (albedo-suite).
  CostedUsage(
    usage: Option(usage.Metadata),
    spent: Option(types.Cost),
    session_cost_usd: Option(Float),
  )
  Committed(
    high_water: Int,
    replaces_live_ids: List(String),
    replaces_all_live: Bool,
  )
  TurnCompleted(
    run_id: String,
    state: operations.TurnState,
    input_ids: List(String),
    outcome: Option(#(String, String)),
  )
  Compacted(
    observation: Option(compaction.Observation),
    evicted: Int,
    summary: String,
  )
  Failure(run_id: Option(String), code: FailureCode, message: String)
  Invalidate(data: stream.SessionInvalidateEventData)
  /// The kernel's job facts changed; published only when they did.
  Kernel(KernelFacts)
  /// The loaded extensions' sidebar values changed; published only when they did.
  Glances(List(selection.Glance))
  /// A worker liveness handshake, never a public observation.
  Checkpoint
  ProviderStarted
  /// A turn request showed its first output; never a public observation.
  Responding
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

/// Pair each invalidation kind with the resource the client should fetch.
pub fn stale_session(id: String) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindSession,
    router.path(router.GetSession(id)),
  )
}

pub fn stale_context(id: String) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindContext,
    router.path(router.GetContext(id)),
  )
}

pub fn stale_configuration(id: String) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindSettings,
    router.path(router.GetSessionConfiguration(id)),
  )
}

pub fn stale_catalog(id: String) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindCatalog,
    router.path(router.GetCatalog(id)),
  )
}

pub fn stale_extension(url: String) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindExtension,
    url,
  )
}

pub fn stale_compaction(
  session: String,
  id: String,
) -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindCompaction,
    router.path(router.GetCompaction(session, id)),
  )
}

pub fn stale_ui_settings() -> stream.SessionInvalidateEventData {
  stream.SessionInvalidateEventData(
    stream.SessionInvalidateEventDataKindSettings,
    router.path(router.GetUiSettings),
  )
}

pub fn error(message: String) -> Event {
  Failure(None, SessionError, message)
}

pub fn note(origin: String, text: String) -> Event {
  Note(origin, text)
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

pub fn encode(sequence: Int, event: Event) -> json.Json {
  case event {
    Status(value) ->
      stream.encode_session_status_event(stream.SessionStatusEvent(
        sequence:,
        data: status(value),
      ))
    Input(value, _) -> input_event(sequence, value)
    Text(run_id, message_id, text) ->
      stream.encode_session_text_event(stream.SessionTextEvent(
        sequence:,
        data: stream.SessionTextEventData(run_id:, message_id:, text:),
      ))
    Thinking(run_id, message_id, text, elapsed) ->
      stream.encode_session_thinking_event(stream.SessionThinkingEvent(
        sequence:,
        data: stream.SessionThinkingEventData(
          run_id:,
          message_id:,
          text:,
          elapsed_ms: elapsed,
        ),
      ))
    SideQuestion(exchange) ->
      stream.encode_session_side_question_event(stream.SessionSideQuestionEvent(
        sequence:,
        data: wire.SideQuestionEnvelope(side_question.to_wire(exchange)),
      ))
    ShellCommand(command) ->
      stream.encode_session_shell_command_event(stream.SessionShellCommandEvent(
        sequence:,
        data: wire.ShellCommandResponse(shell_commands.to_wire(command)),
      ))
    Message(entry, replaces) -> message_event(sequence, entry, replaces)
    ToolProgress(value) ->
      stream.encode_session_tool_progress_event(stream.SessionToolProgressEvent(
        sequence:,
        data: stream.SessionToolProgressEventData(progress: option.map(
          value,
          progress,
        )),
      ))
    Tool(call, _, progress_id, position, failed) ->
      tool_event(sequence, call.id, progress_id, position, failed, None)
    CountedTool(call, _, progress_id, position, failed, tool_calls) ->
      tool_event(sequence, call.id, progress_id, position, failed, tool_calls)
    Note(origin, text) ->
      stream.encode_session_note_event(stream.SessionNoteEvent(
        sequence:,
        data: stream.SessionNoteEventData(
          origin: sdk_http_api.scalar_prefix(origin, 256),
          text: sdk_http_api.scalar_prefix(text, 262_144),
        ),
      ))
    Retry(run_id, attempt, detail, delay_ms) ->
      stream.encode_session_retry_event(stream.SessionRetryEvent(
        sequence:,
        data: stream.SessionRetryEventData(
          run_id:,
          attempt:,
          reason: reason("provider_retry", detail),
          delay_ms:,
        ),
      ))
    Usage(metadata, spent) ->
      encode(sequence, CostedUsage(metadata, spent, None))
    CostedUsage(metadata, spent, estimate) ->
      stream.encode_session_usage_event(stream.SessionUsageEvent(
        sequence:,
        data: usage.to_wire(metadata, spent, estimate:),
      ))
    Committed(high_water, replaces_live_ids, replaces_all_live) ->
      stream.encode_session_committed_event(stream.SessionCommittedEvent(
        sequence:,
        data: stream.SessionCommittedEventData(
          high_water:,
          replaces_live_ids:,
          replaces_all_live:,
        ),
      ))
    TurnCompleted(run_id, state, ids, outcome) ->
      completed_event(sequence, run_id, state, ids, outcome)
    Compacted(observation, evicted, summary) ->
      stream.encode_session_compacted_event(stream.SessionCompactedEvent(
        sequence:,
        data: compaction_observation(observation, evicted, summary),
      ))
    Failure(run_id, code, message) ->
      stream.encode_session_error_event(stream.SessionErrorEvent(
        sequence:,
        data: stream.SessionErrorEventData(
          run_id:,
          code: failure_code_name(code),
          message: sdk_http_api.scalar_prefix(message, 4096),
        ),
      ))
    Invalidate(data) ->
      stream.encode_session_invalidate_event(stream.SessionInvalidateEvent(
        sequence:,
        data:,
      ))
    Kernel(facts) ->
      stream.encode_session_kernel_event(stream.SessionKernelEvent(
        sequence:,
        data: stream.SessionKernelEventData(kernel: kernel(facts)),
      ))
    Glances(values) ->
      stream.encode_session_glances_event(stream.SessionGlancesEvent(
        sequence:,
        data: stream.SessionGlancesEventData(glances: glances(values)),
      ))
    // These handshakes are consumed before publication in session_state.emit.
    Checkpoint | ProviderStarted | Responding -> json.null()
  }
}

fn input_event(sequence: Int, value: operations.InputOutcome) -> json.Json {
  case input(value) {
    Ok(record) ->
      stream.encode_session_input_event(stream.SessionInputEvent(
        sequence:,
        data: stream.SessionInputEventData(input: record),
      ))
    Error(previous) ->
      json.object([
        #("type", json.string("input")),
        #("sequence", json.int(sequence)),
        #("data", json.object([#("input", previous)])),
      ])
  }
}

fn message_event(
  sequence: Int,
  entry: history_projection.Entry,
  replaces: List(String),
) -> json.Json {
  case stream.session_message_event_data_kind_from_string(entry.kind) {
    Error(Nil) -> encode(sequence, error("unknown history entry kind"))
    Ok(kind) ->
      stream.encode_session_message_event(stream.SessionMessageEvent(
        sequence:,
        data: stream.SessionMessageEventData(
          entry_id: entry.id,
          position: entry.position,
          kind:,
          replaces_live_ids: replaces,
        ),
      ))
  }
}

fn tool_event(
  sequence: Int,
  id: String,
  progress_id: String,
  position: Int,
  failed: Bool,
  tool_calls: Option(Int),
) -> json.Json {
  stream.encode_session_tool_event(stream.SessionToolEvent(
    sequence:,
    data: stream.SessionToolEventData(
      entry_id: int.to_string(position),
      position:,
      tool_call_id: id,
      progress_call_id: progress_id,
      session_tool_calls: Some(tool_calls),
      status: case failed {
        True -> stream.SessionToolEventDataStatusFailed
        False -> stream.SessionToolEventDataStatusCompleted
      },
    ),
  ))
}

fn completed_event(
  sequence: Int,
  run_id: String,
  state: operations.TurnState,
  ids: List(String),
  outcome: Option(#(String, String)),
) -> json.Json {
  case
    stream.session_turn_completed_event_data_state_from_string(
      operations.turn_state_name(state),
    )
  {
    Error(Nil) -> encode(sequence, error("turn has not finished"))
    Ok(state) -> {
      let count = list.length(ids)
      stream.encode_session_turn_completed_event(
        stream.SessionTurnCompletedEvent(
          sequence:,
          data: stream.SessionTurnCompletedEventData(
            run_id:,
            state:,
            input_ids: list.take(ids, 200),
            input_count: count,
            truncated: count > 200,
            outcome: Some(
              option.map(outcome, fn(failure) { reason(failure.0, failure.1) }),
            ),
          ),
        ),
      )
    }
  }
}

pub fn kernel(facts: KernelFacts) -> wire.Kernel {
  let reasons = case facts.stale {
    None -> []
    Some(python.Bundle) -> [
      common.SafeReason("bundle", "kernel bundle differs from the daemon"),
    ]
    Some(python.Modules) -> [
      common.SafeReason(
        "modules",
        "kernel modules differ from the session selection",
      ),
    ]
    Some(python.Protocol) -> [
      common.SafeReason("protocol", "kernel protocol differs from the daemon"),
    ]
  }
  wire.Kernel(
    instance_id: facts.instance_id,
    build: facts.build,
    state: case facts.state {
      runtime_state.NoKernel -> wire.KernelStateNone
      runtime_state.KernelBooting -> wire.KernelStateBooting
      runtime_state.KernelAttached -> wire.KernelStateAttached
      runtime_state.KernelReattaching -> wire.KernelStateReattaching
      runtime_state.KernelBusy -> wire.KernelStateBusy
      runtime_state.KernelLost -> wire.KernelStateLost
    },
    stage: option.then(facts.stage, fn(stage) {
      wire.kernel_stage_from_string(stage) |> option.from_result
    }),
    stale: facts.stale != None,
    staleness_reasons: reasons,
    live_job_count: facts.live_job_count,
    running_jobs: option.map(facts.running_jobs, list.map(
      _,
      sdk_kernel.wire_job,
    )),
  )
}

pub fn glances(values: List(selection.Glance)) -> List(common.Glance) {
  list.map(values, fn(value) {
    common.Glance(
      extension: value.extension,
      title: value.value.title,
      rows: list.map(value.value.rows, glance_row),
      url: value.url,
      data: None,
    )
  })
}

fn glance_row(row: page.Row) -> common.PageRow {
  common.PageRow(
    id: row.id,
    text: sdk_http_api.scalar_prefix(row.text, 256),
    badge: Some(row.badge),
    detail: Some(sdk_http_api.scalar_prefix(row.detail, 256)),
    resource: json.null(),
    tone: case row.tone {
      page.Plain -> common.PageRowTonePlain
      page.Active -> common.PageRowToneActive
      page.Warning -> common.PageRowToneWarning
      page.Muted -> common.PageRowToneMuted
    },
  )
}

pub fn status(value: session_activity.Status) -> wire.SessionStatus {
  wire.SessionStatus(
    phase: case value.phase {
      session_activity.Idle -> wire.SessionStatusPhaseIdle
      session_activity.Preparing -> wire.SessionStatusPhasePreparing
      session_activity.Interrupting -> wire.SessionStatusPhaseInterrupting
      session_activity.Compacting -> wire.SessionStatusPhaseCompacting
      session_activity.Generating -> wire.SessionStatusPhaseGenerating
      session_activity.Running -> wire.SessionStatusPhaseRunning
    },
    run_id: value.run_id,
    interrupt_requested: value.interrupt_requested,
    blocking_reason: option.map(value.blocking_reason, reason(
      "inputs_blocked",
      _,
    )),
    compaction: Some(option.map(value.compaction, compaction_progress)),
  )
}

pub fn reason(code: String, detail: String) -> common.SafeReason {
  common.SafeReason(code:, detail: sdk_http_api.scalar_prefix(detail, 4096))
}

/// The same observation is published live and recorded in the receipt.
pub fn compaction_observation(
  observation: Option(compaction.Observation),
  evicted: Int,
  summary: String,
) -> wire.CompactionObservation {
  wire.CompactionObservation(
    strategy: option.map(observation, fn(value) { value.strategy }),
    evicted_entries: evicted,
    summary: sdk_http_api.scalar_prefix(summary, 32_768),
  )
}

fn compaction_progress(value: compaction.Progress) -> wire.CompactionProgress {
  let #(stage, hook, asking) = case value.stage {
    compaction.Preparing -> #(wire.CompactionProgressStagePreparing, None, None)
    compaction.PreCompactHook(hook:, asking:) -> #(
      wire.CompactionProgressStagePreCompactHook,
      Some(hook),
      Some(asking),
    )
    compaction.PostCompactHook(hook:) -> #(
      wire.CompactionProgressStagePostCompactHook,
      Some(hook),
      None,
    )
    compaction.Summarizing -> #(
      wire.CompactionProgressStageSummarizing,
      None,
      None,
    )
    compaction.Merging -> #(wire.CompactionProgressStageMerging, None, None)
    compaction.RewritingNotes -> #(
      wire.CompactionProgressStageNotes,
      None,
      None,
    )
  }
  wire.CompactionProgress(
    strategy: value.strategy,
    stage:,
    hook:,
    asking:,
    completed: value.completed,
    total: value.total,
    active: Some(value.active),
    started_at: albedo_clock.format_rfc3339(value.started_at),
  )
}

pub fn activity(value: session_activity.Projection) -> wire.Activity {
  let record = activity_value(value)
  case sdk_http_api.encoded_size(wire.encode_activity(record)) <= 16_384 {
    True -> record
    False ->
      case value.lines {
        [] -> record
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

fn activity_value(value: session_activity.Projection) -> wire.Activity {
  wire.Activity(
    lines: list.map(value.lines, fn(line) {
      wire.ActivityLinesItem(text: line.text, kind: case line.kind {
        session_activity.AssistantLine -> wire.ActivityLinesItemKindAssistant
        session_activity.ThinkingLine -> wire.ActivityLinesItemKindThinking
        session_activity.InputLine -> wire.ActivityLinesItemKindInput
        session_activity.NoteLine -> wire.ActivityLinesItemKindNote
        session_activity.ToolLine -> wire.ActivityLinesItemKindTool
        session_activity.ErrorLine -> wire.ActivityLinesItemKindError
      })
    }),
    output_scalars: value.output_scalars,
    output_utf8_bytes: value.output_utf8_bytes,
    observed_at: albedo_clock.format_rfc3339(value.observed_at),
    current_request: Some(
      option.map(value.current_request, fn(request) {
        wire.AgentRequest(input_id: request.id, text: request.text)
      }),
    ),
    latest_progress: Some(value.latest_progress),
    latest_input: option.map(value.latest_input, fn(input) {
      wire.ActivityLatestInput(
        input_id: input.id,
        bytes: input.bytes,
        source: case input.source {
          session_activity.Chat -> wire.ActivityLatestInputSourceChat
          session_activity.Agent -> wire.ActivityLatestInputSourceAgent
          session_activity.System -> wire.ActivityLatestInputSourceSystem
        },
      )
    }),
    latest_answer: option.map(value.latest_answer, fn(answer) {
      wire.ActivityLatestAnswer(message_id: answer.id, bytes: answer.bytes)
    }),
  )
}

pub fn progress(value: progress.Snapshot) -> wire.ToolProgress {
  wire.ToolProgress(
    call_id: value.call_id,
    tool_call_id: value.tool_call_id,
    name: value.name,
    phase: case value.phase {
      progress.Generating -> wire.ToolProgressPhaseGenerating
      progress.Running -> wire.ToolProgressPhaseRunning
    },
    title: Some(value.title),
    preview: option.map(value.code, fn(code) {
      wire.ProgressPreview(offset_scalars: code.0, text: code.1)
    }),
  )
}

/// Current receipts use the closed InputKind from OpenAPI. Return the
/// original JSON shape separately for kinds retained by older ledgers.
pub fn input(
  value: operations.InputOutcome,
) -> Result(common.Input, json.Json) {
  let receipt = value.receipt
  let #(admission, accepted_at, acceptance_order) = case receipt.status {
    operations.Accepted -> #(
      common.InputAdmissionAccepted,
      Some(albedo_clock.format_rfc3339(receipt.created_at)),
      Some(value.acceptance_order),
    )
    operations.Rejected -> #(common.InputAdmissionRejected, None, None)
  }
  let problem =
    option.map(receipt.rejection, fn(rejection) {
      let failure =
        refusal.failure(refusal.RetainedRejection(
          rejection.status,
          rejection.code,
          rejection.detail,
        ))
      common.AdmissionProblem(
        title: failure.code,
        status: failure.status,
        detail: failure.detail,
        code: failure.code,
        fields: None,
      )
    })
  let delivery =
    option.map(receipt.delivery, fn(state) {
      case state {
        operations.Awaiting -> common.InputDeliveryPending
        operations.Committed -> common.InputDeliveryCommitted
        operations.Cancelled -> common.InputDeliveryCancelled
      }
    })
  let blocking_reason =
    option.map(receipt.blocking_reason, reason("input_blocked", _))
  let turn =
    option.map(value.turn, fn(turn) {
      common.Turn(
        id: turn.id,
        state: case turn.state {
          operations.Running -> common.TurnStateRunning
          operations.Completed -> common.TurnStateCompleted
          operations.Interrupted -> common.TurnStateInterrupted
          operations.Failed -> common.TurnStateFailed
          operations.Abandoned -> common.TurnStateAbandoned
        },
        started_at: albedo_clock.format_rfc3339(turn.started_at),
        ended_at: option.map(turn.ended_at, albedo_clock.format_rfc3339),
        outcome: option.map(turn.outcome, fn(pair) { reason(pair.0, pair.1) }),
      )
    })
  let name = operations.kind_name(receipt.operation.kind)
  case common.input_kind_from_string(name) {
    Ok(kind) ->
      Ok(common.Input(
        id: receipt.operation.id,
        session_id: receipt.operation.target,
        kind:,
        admission:,
        http_status: receipt.http_status,
        problem:,
        accepted_at:,
        acceptance_order:,
        delivery:,
        blocking_reason:,
        transcript_position: receipt.committed_seq,
        turn:,
        client_id: receipt.operation.client_id,
      ))
    Error(Nil) ->
      Error(
        json.object([
          #("id", json.string(receipt.operation.id)),
          #("session_id", json.string(receipt.operation.target)),
          #("kind", json.string(name)),
          #("admission", common.encode_input_admission(admission)),
          #("http_status", json.int(receipt.http_status)),
          #("problem", json.nullable(problem, common.encode_admission_problem)),
          #("accepted_at", json.nullable(accepted_at, json.string)),
          #("acceptance_order", json.nullable(acceptance_order, json.int)),
          #("delivery", json.nullable(delivery, common.encode_input_delivery)),
          #(
            "blocking_reason",
            json.nullable(blocking_reason, common.encode_safe_reason),
          ),
          #(
            "transcript_position",
            json.nullable(receipt.committed_seq, json.int),
          ),
          #("turn", json.nullable(turn, common.encode_turn)),
          #(
            "client_id",
            json.nullable(receipt.operation.client_id, json.string),
          ),
        ]),
      )
  }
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
    Status(value) -> observe_status(projection, value)
    Text(_, _, text) ->
      session_activity.output(projection, session_activity.AssistantLine, text)
    Thinking(_, _, text, _) ->
      session_activity.output(projection, session_activity.ThinkingLine, text)
    Input(outcome, Some(display)) -> observe_input(projection, outcome, display)
    Message(entry, _) -> observe_message(projection, entry)
    Tool(output:, ..) | CountedTool(output:, ..) -> {
      let text =
        json.parse(
          output,
          decode.field("output", decode.string, decode.success),
        )
        |> result.unwrap(output)
      session_activity.append(projection, session_activity.ToolLine, text)
    }
    Note("agent", text) ->
      session_activity.Projection(
        ..projection,
        latest_progress: Some(sdk_http_api.scalar_prefix(text, 512)),
      )
    Note(_, text) ->
      session_activity.append(projection, session_activity.NoteLine, text)
    Failure(_, _, text) ->
      session_activity.append(projection, session_activity.ErrorLine, text)
    _ -> projection
  }
}

fn observe_status(
  projection: session_activity.Projection,
  value: session_activity.Status,
) -> session_activity.Projection {
  case value.phase {
    session_activity.Preparing ->
      session_activity.Projection(..projection, streamed_answer: False)
    _ -> projection
  }
}

fn observe_input(
  projection: session_activity.Projection,
  outcome: operations.InputOutcome,
  display: operations.Display,
) -> session_activity.Projection {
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
}

fn observe_message(
  projection: session_activity.Projection,
  entry: history_projection.Entry,
) -> session_activity.Projection {
  let text =
    list.filter_map(entry.parts, fn(part) {
      case part {
        history_projection.Text(_, value) -> Ok(value)
        _ -> Error(Nil)
      }
    })
    |> string.concat
  case entry.kind, entry.input_id {
    "assistant", _ if text != "" ->
      session_activity.answer(projection, entry.id, text)
    "user", None ->
      session_activity.append(projection, session_activity.InputLine, text)
    "note", _ | "compaction", _ | "image_fit", _ ->
      session_activity.append(projection, session_activity.NoteLine, text)
    _, _ -> projection
  }
}
