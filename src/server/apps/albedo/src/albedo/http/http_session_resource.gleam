//// A complete session resource, captured once by the session owner.

import albedo/commands/shell_commands
import albedo/composition/capability_catalog
import albedo/composition/selection
import albedo/history/conversation
import albedo/history/tool_count
import albedo/http/http_acp
import albedo/http/http_active_output
import albedo/http/http_configuration
import albedo/http/http_transcript
import albedo/http/http_wire
import albedo/observation/events
import albedo/refusal
import albedo/runtime
import albedo/session
import albedo/session/side_question
import albedo/session/turn
import albedo/storage/operations
import albedo/transfer/moves
import albedo/usage/session_cost
import albedo_sdk/history
import albedo_sdk/http_api as sdk_http_api
import albedo_sdk/storage
import gleam/json
import gleam/list
import gleam/option.{None, Some}
import gleam/result

/// ACP attachment state is read only for sessions with a durable ACP marker.
/// Sign-ins are read for the captured session's workspace.
fn acp_field(
  host: runtime.Runtime,
  info: conversation.Info,
) -> List(#(String, json.Json)) {
  case history.acp_marker(storage.host(runtime.ledger(host)), info.id) {
    Ok(Some(_)) ->
      http_acp.resource_field(runtime.installed(host), info.id, info.cwd)
    _ -> []
  }
}

pub fn creation(
  record: conversation.CreationRecord,
) -> Result(json.Json, sdk_http_api.Failure) {
  case record.submitted, record.resolved {
    Some(submitted), Some(resolved) -> {
      use submitted <- result.try(
        sdk_http_api.json_value(submitted)
        |> result.replace_error(
          refusal.failure(refusal.CreationUnavailable(
            "stored creation intent is unavailable",
          )),
        ),
      )
      use resolved <- result.try(
        sdk_http_api.json_value(resolved)
        |> result.replace_error(
          refusal.failure(refusal.CreationUnavailable(
            "stored creation resolution is unavailable",
          )),
        ),
      )
      Ok(json.object([#("submitted", submitted), #("resolved", resolved)]))
    }
    None, None -> Ok(json.null())
    _, _ ->
      Error(
        refusal.failure(refusal.CreationUnavailable(
          "stored creation provenance is incomplete",
        )),
      )
  }
}

fn pending_input(input: operations.Pending) -> json.Json {
  let submission = turn.decode(input.payload)
  let preview = sdk_http_api.scalar_prefix(submission.display, 256)
  json.object([
    #("id", json.string(input.id)),
    #("kind", json.string(operations.kind_name(input.kind))),
    #(
      "preview",
      json.object([
        #("text", json.string(preview)),
        #("transcript_count", json.int(0)),
        #("truncated", json.bool(preview != submission.display)),
      ]),
    ),
    #("accepted_at", http_wire.timestamp(input.accepted_at)),
    #("acceptance_order", json.int(input.acceptance_order)),
    #("delivery", json.string(operations.delivery_name(operations.Awaiting))),
    #(
      "blocking_reason",
      json.nullable(input.blocking_reason, sdk_http_api.reason(
        "input_blocked",
        _,
      )),
    ),
  ])
}

/// The live facts alone: what a watching client's footer draws, without
/// configuration or history.
pub fn status(
  read: session.StatusRead,
  glances: List(selection.Glance),
) -> json.Json {
  json.object([
    #("id", json.string(read.id)),
    #("cursor", http_wire.cursor(read.cursor)),
    #("status", events.status(read.status)),
    #("kernel", http_wire.kernel(read.kernel)),
    #("usage", events.costed_usage(read.usage, read.spent, read.cost_usd)),
    #("glances", events.glances(glances)),
  ])
}

pub fn encode(
  secret: String,
  host: runtime.Runtime,
  capture: session.Capture,
  tail: Int,
) -> Result(json.Json, sdk_http_api.Failure) {
  let ledger = runtime.ledger(host)
  use provenance <- result.try(
    conversation.creation(ledger, capture.info.id)
    |> result.map_error(refusal.unavailable),
  )
  use creation <- result.try(case provenance {
    None -> Ok(json.null())
    Some(record) -> creation(record)
  })
  let boundary =
    http_transcript.Cursor(
      capture.history_high_water,
      capture.continuation_high_water,
      "before",
      capture.history_high_water + 1,
      0,
      0,
      False,
      tail,
      0,
    )
  use history <- result.try(case tail {
    0 ->
      Ok(
        json.object([
          #("items", json.array([], fn(value) { value })),
          #("high_water", json.int(capture.history_high_water)),
          #(
            "older",
            case
              capture.history_high_water > 0
              || capture.continuation_high_water > 0
            {
              True ->
                http_transcript.token(
                  secret,
                  capture.info.id,
                  "entries",
                  100,
                  http_transcript.Cursor(..boundary, rows: 100),
                )
              False -> json.null()
            },
          ),
          #("newer", json.null()),
          #("turn_outcomes", json.object([])),
        ]),
      )
    _ ->
      http_transcript.project(
        secret,
        ledger,
        capture.info.id,
        "entries",
        tail,
        boundary,
      )
  })
  let cost = session_cost.total(ledger, capture.info.id)
  let summary =
    list.append(
      http_wire.summary_fields(capture),
      list.append(acp_field(host, capture.info), [
        #("session_cost_usd", json.nullable(cost, json.float)),
        #(
          "session_tool_calls",
          json.nullable(tool_count.total(ledger, capture.info.id), json.int),
        ),
        ..moves.moved_field(ledger, capture.info.id)
      ]),
    )
  Ok(
    json.object(
      list.append(summary, [
        #(
          "active_output",
          json.array(capture.active_output, fn(output) {
            http_active_output.snapshot(
              secret,
              capture.info.id,
              capture.cursor.generation,
              output,
            )
          }),
        ),
        #("creation", creation),
        #(
          "family_revision",
          json.string(http_configuration.family_revision(capture.configuration)),
        ),
        #(
          "context_window",
          json.nullable(capture.configuration.context_window, json.int),
        ),
        #(
          "effective_selection",
          json.object(
            list.map(
              [
                #("extensions", "extension"),
                #("skills", "skill"),
                #("instructions", "instruction"),
                #("mcp", "mcp"),
              ],
              fn(kind) {
                #(
                  kind.0,
                  json.object(
                    capture.composition.discovery.candidates
                    |> list.filter(fn(candidate) {
                      capability_catalog.kind_name(candidate.kind) == kind.1
                    })
                    |> list.map(fn(candidate) {
                      #(candidate.id, json.bool(candidate.effective_enabled))
                    }),
                  ),
                )
              },
            ),
          ),
        ),
        #("kernel", http_wire.kernel(capture.kernel)),
        #(
          "side_question",
          json.nullable(capture.side_question, side_question.encode),
        ),
        #(
          "shell_commands",
          json.array(capture.shell_commands, shell_commands.encode),
        ),
        #("pending_inputs", json.array(capture.pending_inputs, pending_input)),
        #("input_order", json.int(capture.input_order)),
        #("usage", events.costed_usage(capture.usage, capture.spent, cost)),
        #("history", history),
        #("glances", events.glances(capture.composition.glances)),
      ]),
    ),
  )
}
