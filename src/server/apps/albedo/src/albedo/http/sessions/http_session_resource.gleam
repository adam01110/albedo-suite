//// A complete session resource, captured once by the session owner.

import albedo/assembly/composition/capability_catalog
import albedo/assembly/composition/selection
import albedo/http/configuration/http_configuration
import albedo/http/configuration/http_wire
import albedo/http/connections/http_acp
import albedo/http/sessions/http_active_output
import albedo/http/sessions/http_transcript
import albedo/observation/events
import albedo/platform/refusal
import albedo/records/commands/shell_commands
import albedo/records/history/conversation
import albedo/records/history/tool_count
import albedo/records/side_question
import albedo/records/storage/operations
import albedo/records/storage/submission
import albedo/records/transfer/moves
import albedo/records/usage/session_cost
import albedo/records/usage/usage
import albedo/runtime
import albedo/session
import albedo/session/history/session_namespace
import albedo_clock
import albedo_sdk/history
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/storage
import albedo_wire/common
import albedo_wire/sessions as wire_sessions
import gleam/dict
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result

/// ACP attachment state is read only for sessions with a durable ACP marker.
/// Sign-ins are read for the captured session's workspace.
fn acp_field(
  host: runtime.Runtime,
  info: conversation.Info,
) -> Option(wire_sessions.ACPState) {
  case history.acp_marker(storage.host(runtime.ledger(host)), info.id) {
    Ok(Some(_)) ->
      Some(http_acp.resource_state(runtime.installed(host), info.id, info.cwd))
    _ -> None
  }
}

pub fn creation(
  record: conversation.CreationRecord,
) -> Result(Option(common.Creation), sdk_http_api.Failure) {
  case record.submitted, record.resolved {
    Some(submitted), Some(resolved) -> {
      use submitted <- result.try(
        sdk_http_api.json_value(submitted, common.creation_submitted_decoder())
        |> result.replace_error(
          refusal.failure(refusal.CreationUnavailable(
            "stored creation intent is unavailable",
          )),
        ),
      )
      use resolved <- result.try(
        sdk_http_api.json_value(resolved, common.creation_resolved_decoder())
        |> result.replace_error(
          refusal.failure(refusal.CreationUnavailable(
            "stored creation resolution is unavailable",
          )),
        ),
      )
      Ok(Some(common.Creation(submitted:, resolved:)))
    }
    None, None -> Ok(None)
    _, _ ->
      Error(
        refusal.failure(refusal.CreationUnavailable(
          "stored creation provenance is incomplete",
        )),
      )
  }
}

fn pending_input(
  input: operations.Pending,
) -> Result(wire_sessions.PendingInput, sdk_http_api.Failure) {
  use kind <- result.try(
    wire_sessions.pending_input_kind_from_string(operations.kind_name(
      input.kind,
    ))
    |> result.replace_error(refusal.unavailable("unknown pending input kind")),
  )
  let submission = submission.decode(input.payload)
  let preview = sdk_http_api.scalar_prefix(submission.display, 256)
  Ok(wire_sessions.PendingInput(
    id: input.id,
    kind:,
    preview: wire_sessions.Preview(
      text: preview,
      transcript_count: 0,
      truncated: preview != submission.display,
    ),
    accepted_at: albedo_clock.format_rfc3339(input.accepted_at),
    acceptance_order: input.acceptance_order,
    blocking_reason: option.map(input.blocking_reason, events.reason(
      "input_blocked",
      _,
    )),
  ))
}

/// A lightweight status observation does not require reading the session's
/// configuration or history.
pub fn status(
  read: session.StatusRead,
  glances: List(selection.Glance),
) -> json.Json {
  wire_sessions.encode_session_status_read(wire_sessions.SessionStatusRead(
    id: read.id,
    cursor: wire_sessions.Cursor(
      generation: read.cursor.generation,
      sequence: read.cursor.sequence,
    ),
    status: events.status(read.status),
    kernel: events.kernel(session_namespace.kernel_facts(read.kernel)),
    usage: usage.to_wire(read.usage, read.spent, estimate: read.cost_usd),
    glances: events.glances(glances),
  ))
}

pub fn snapshot(
  secret: String,
  host: runtime.Runtime,
  capture: session.Capture,
  tail: Int,
) -> Result(wire_sessions.Session, sdk_http_api.Failure) {
  let ledger = runtime.ledger(host)
  use provenance <- result.try(
    conversation.creation(ledger, capture.info.id)
    |> result.map_error(refusal.unavailable),
  )
  use creation <- result.try(case provenance {
    None -> Ok(None)
    Some(record) -> creation(record)
  })
  use history <- result.try(http_transcript.tail(
    secret,
    ledger,
    capture.info.id,
    capture.history_high_water,
    capture.continuation_high_water,
    tail,
  ))
  use pending_inputs <- result.try(list.try_map(
    capture.pending_inputs,
    pending_input,
  ))
  use move_fields <- result.try(
    moves.moved_fields(ledger, capture.info.id)
    |> result.map_error(refusal.unavailable),
  )
  let summary =
    http_wire.captured_summary(
      capture,
      acp_field(host, capture.info),
      move_fields,
    )
  let cost = session_cost.total(ledger, capture.info.id)
  let selected = fn(kind) {
    capture.composition.discovery.candidates
    |> list.filter_map(fn(candidate) {
      case candidate.kind == kind {
        True -> Ok(#(candidate.id, candidate.effective_enabled))
        False -> Error(Nil)
      }
    })
    |> dict.from_list
  }
  Ok(wire_sessions.Session(
    search_match: summary.search_match,
    configuration_etag: summary.configuration_etag,
    prompts: summary.prompts,
    assistant_name: summary.assistant_name,
    id: summary.id,
    name: summary.name,
    automatic_name: summary.automatic_name,
    location: summary.location,
    workspace: summary.workspace,
    parent_id: summary.parent_id,
    root_id: summary.root_id,
    role: summary.role,
    address: summary.address,
    depth: summary.depth,
    closed: summary.closed,
    created_at: summary.created_at,
    activity_at: summary.activity_at,
    provider_profile: summary.provider_profile,
    model: summary.model,
    effort: summary.effort,
    tier: summary.tier,
    fast: summary.fast,
    cyber_access: option.map(
      summary.cyber_access,
      option.map(_, fn(access) {
        let wire_sessions.SessionSummaryCyberAccessDaybreakBlue = access
        wire_sessions.SessionCyberAccessDaybreakBlue
      }),
    ),
    status: summary.status,
    preview: summary.preview,
    preferences: summary.preferences,
    current_progress: summary.current_progress,
    activity: summary.activity,
    cursor: summary.cursor,
    acp: summary.acp,
    moved: summary.moved,
    move_pending: summary.move_pending,
    creation:,
    family_revision: http_configuration.family_revision(capture.configuration),
    context_window: capture.configuration.context_window,
    effective_selection: wire_sessions.EffectiveSelection(
      extensions: selected(capability_catalog.Extension),
      skills: selected(capability_catalog.Skill),
      instructions: selected(capability_catalog.Instruction),
      mcp: selected(capability_catalog.Mcp),
    ),
    kernel: events.kernel(session_namespace.kernel_facts(capture.kernel)),
    side_question: Some(option.map(capture.side_question, side_question.to_wire)),
    shell_commands: list.map(capture.shell_commands, shell_commands.to_wire),
    pending_inputs:,
    input_order: capture.input_order,
    usage: usage.to_wire(capture.usage, capture.spent, estimate: cost),
    active_output: list.map(capture.active_output, http_active_output.snapshot(
      secret,
      capture.info.id,
      capture.cursor.generation,
      _,
    )),
    history:,
    glances: events.glances(capture.composition.glances),
    pending_switch: Some(http_configuration.pending(
      capture.pending_switch,
      capture.info.id,
    )),
    session_cost_usd: Some(cost),
    session_tool_calls: Some(tool_count.total(ledger, capture.info.id)),
    extra_properties: summary.extra_properties,
  ))
}
