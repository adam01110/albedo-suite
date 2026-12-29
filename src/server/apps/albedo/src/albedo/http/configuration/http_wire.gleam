//// JSON encoders for protocol 3 observations. These functions do not resolve
//// configuration, advance a session, or query storage.

import albedo/http/configuration/http_configuration
import albedo/observation/context_snapshot
import albedo/observation/events
import albedo/observation/session_activity
import albedo/records/history/conversation
import albedo/records/storage/operations
import albedo/records/storage/requests
import albedo/records/storage/sessions/family
import albedo/records/storage/sessions/session_configuration
import albedo/records/storage/stream_trace
import albedo/records/transfer/moves
import albedo/records/usage/usage
import albedo/session
import albedo/session/registry/session_collection
import albedo/workspace/folders
import albedo/workspace/locations
import albedo/workspace/vcs
import albedo_clock
import albedo_model as types
import albedo_sdk/location
import albedo_sdk/session_info
import albedo_wire/common
import albedo_wire/sessions as wire_sessions
import albedo_wire/workspaces
import gleam/dict
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result

/// The collection and the full resource share the same durable facts.
fn summary_record(
  info info: session_info.Info,
  configuration configuration: session_configuration.Configuration,
  automatic_name automatic_name: String,
  family family: family.Facts,
  created_at created_at: Option(Int),
  activity_at activity_at: Option(Int),
  preview preview: conversation.Preview,
  status status: session_activity.Status,
  activity activity: session_activity.Projection,
  progress progress: List(wire_sessions.ToolProgress),
  cursor cursor: Option(session.Cursor),
  acp acp: Option(wire_sessions.ACPState),
  moved moved: moves.MoveFields,
  search_match search_match: Option(String),
) -> wire_sessions.SessionSummary {
  wire_sessions.SessionSummary(
    id: info.id,
    configuration_etag: http_configuration.etag(configuration),
    name: session_configuration.display_name(configuration),
    automatic_name:,
    prompts: Some(option.map(
      configuration.prompts,
      http_configuration.prompt_metadata,
    )),
    assistant_name: Some(configuration.assistant_name),
    workspace: info.cwd,
    location: location.parse(info.cwd)
      |> result.unwrap(location.Local(info.cwd))
      |> locations.to_wire,
    root_id: family.root_id,
    parent_id: option.map(family.member, fn(member) { member.parent }),
    role: family.role,
    address: option.map(family.member, fn(member) { member.name }),
    depth: option.map(family.member, fn(member) { member.depth })
      |> option.unwrap(0),
    closed: option.map(family.member, fn(member) { member.closed })
      |> option.unwrap(family.closed),
    preferences: http_configuration.preferences(configuration.preferences),
    created_at: option.map(created_at, albedo_clock.format_rfc3339),
    activity_at: option.map(activity_at, albedo_clock.format_rfc3339),
    provider_profile: case info.provider {
      "" -> None
      profile -> Some(profile)
    },
    model: case info.model {
      "" -> None
      model -> Some(model)
    },
    effort: info.effort,
    tier: Some(info.tier),
    fast: info.fast,
    cyber_access: Some(
      option.then(info.cyber_access, fn(access) {
        wire_sessions.session_summary_cyber_access_from_string(access)
        |> option.from_result
      }),
    ),
    preview: wire_sessions.Preview(
      text: preview.text,
      transcript_count: preview.transcript_count,
      truncated: preview.truncated,
    ),
    status: events.status(status),
    activity: events.activity(activity),
    current_progress: progress,
    cursor: option.map(cursor, fn(cursor) {
      wire_sessions.Cursor(
        generation: cursor.generation,
        sequence: cursor.sequence,
      )
    }),
    acp:,
    moved: Some(moved.moved),
    move_pending: Some(moved.pending),
    search_match:,
    // Callers with the ledger at hand fill these in (albedo-suite).
    session_cost_usd: None,
    session_tool_calls: None,
    extra_properties: dict.new(),
  )
}

pub fn captured_summary(
  capture: session.Capture,
  acp: Option(wire_sessions.ACPState),
  moved: moves.MoveFields,
) -> wire_sessions.SessionSummary {
  summary_record(
    info: capture.info,
    configuration: capture.configuration,
    automatic_name: capture.automatic_name,
    family: capture.family,
    created_at: capture.created_at,
    activity_at: capture.activity_at,
    preview: capture.preview,
    status: capture.status,
    activity: capture.activity,
    progress: list.map(capture.current_progress, events.progress),
    cursor: Some(capture.cursor),
    acp:,
    moved:,
    search_match: None,
  )
}

/// Durable collection metadata remains on the page's read boundary. Only the
/// live fields come from the actor's joint lightweight summary observation.
pub fn summary(
  durable: session_collection.Item,
  live: Option(session.Summary),
  observed_at: Int,
  acp: Option(wire_sessions.ACPState),
) -> wire_sessions.SessionSummary {
  let activity = case live {
    Some(live) -> live.activity
    None ->
      session_activity.request(
        session_activity.new(observed_at),
        durable.current_request,
      )
  }
  let progress = case live {
    None -> []
    Some(live) -> list.map(live.current_progress, events.progress)
  }
  summary_record(
    info: durable.info,
    configuration: durable.configuration,
    automatic_name: durable.automatic_name,
    family: durable.family,
    created_at: durable.created_at,
    activity_at: durable.activity_at,
    preview: durable.preview,
    status: summary_status(durable, live),
    activity:,
    progress:,
    cursor: option.map(live, fn(live) { live.cursor }),
    acp:,
    moved: moves.moved_fields_from(durable.moved, durable.pending_move),
    search_match: durable.search_match,
  )
}

fn summary_status(
  durable: session_collection.Item,
  live: Option(session.Summary),
) -> session_activity.Status {
  case live {
    Some(live) -> live.status
    None ->
      session_activity.Status(
        session_activity.Idle,
        None,
        False,
        durable.blocking_reason,
        None,
      )
  }
}

pub fn input(outcome: operations.InputOutcome) -> json.Json {
  case events.input(outcome) {
    Ok(input) -> common.encode_input(input)
    Error(previous) -> previous
  }
}

pub fn request(
  row: requests.Row,
) -> Result(wire_sessions.ProviderRequestRecord, String) {
  // Rows written before background calls were generalized used "warm".
  use kind <- result.try(case row.kind {
    "warm" -> Ok(wire_sessions.ProviderRequestRecordKindBackground)
    kind ->
      wire_sessions.provider_request_record_kind_from_string(kind)
      |> result.replace_error("unknown provider request kind")
  })
  use outcome <- result.try(case row.outcome {
    "ok" | "completed" ->
      Ok(wire_sessions.ProviderRequestRecordOutcomeCompleted)
    "error" | "failed" -> Ok(wire_sessions.ProviderRequestRecordOutcomeFailed)
    _ -> Error("unknown provider request outcome")
  })
  Ok(wire_sessions.ProviderRequestRecord(
    sequence: row.id,
    provider: row.provider,
    model: row.model,
    run_id: row.run_id,
    started_at: albedo_clock.format_rfc3339(row.started_ms),
    ended_at: Some(albedo_clock.format_rfc3339(row.finished_ms)),
    prompt_tokens: token_observation(row.input_tokens),
    completion_tokens: token_observation(row.output_tokens),
    cached_tokens: token_observation(row.cached_input_tokens),
    failure: option.map(row.error, events.reason("provider_request_failed", _)),
    transcript_positions: case row.seq {
      Some(position) -> [position]
      None -> []
    },
    kind:,
    provider_profile: row.profile,
    account_id: row.account,
    effort: row.effort,
    outcome:,
    http_status: row.status,
    cache_creation_tokens: token_observation(row.cache_creation_tokens),
    cache_write_5m_tokens: token_observation(row.cache_write_5m_tokens),
    cache_write_1h_tokens: token_observation(row.cache_write_1h_tokens),
    reasoning_tokens: token_observation(row.reasoning_tokens),
    head_hash: row.head_hash,
    input_count: row.inputs,
    replaced_input_count: row.replaced,
    projection_hash: row.projection_hash,
    strategy: row.strategy,
    cache_marks: list.map(row.cache_marks, fn(mark) {
      let #(through, index) = case mark.through {
        types.ToolsSpan -> #(
          wire_sessions.ProviderRequestRecordCacheMarksItemThroughTools,
          None,
        )
        types.SharedSystemSpan -> #(
          wire_sessions.ProviderRequestRecordCacheMarksItemThroughShared,
          None,
        )
        types.SystemSpan -> #(
          wire_sessions.ProviderRequestRecordCacheMarksItemThroughSystem,
          None,
        )
        types.InputSpan(index) -> #(
          wire_sessions.ProviderRequestRecordCacheMarksItemThroughInput,
          Some(index),
        )
      }
      wire_sessions.ProviderRequestRecordCacheMarksItem(
        through:,
        index:,
        ttl_seconds: mark.ttl_seconds,
      )
    }),
    input_chain: row.input_chain,
    stream: option.map(row.streamed, streamed),
    first_byte_ms: row.first_byte_ms,
    total_tokens: token_observation(row.total_tokens),
    response_id: row.response_id,
    model_version: row.model_version,
    trace_id: row.trace_id,
  ))
}

fn streamed(
  streamed: stream_trace.Streamed,
) -> wire_sessions.ProviderRequestRecordStream {
  wire_sessions.ProviderRequestRecordStream(
    first_event_ms: streamed.first_event_ms,
    events: streamed.events,
    thinking_bytes: streamed.thinking_bytes,
    output_bytes: streamed.output_bytes,
  )
}

fn token_observation(observed: Option(Int)) -> wire_sessions.TokenObservation {
  wire_sessions.TokenObservation(
    estimated: None,
    observed:,
    source: option.map(observed, fn(_) { "provider" }),
  )
}

fn context_section(
  section: context_snapshot.Section,
) -> wire_sessions.ContextSection {
  let #(text, truncated) = section.preview_prefix(256)
  wire_sessions.ContextSection(
    id: section.id,
    label: section.label,
    kind: case section.kind {
      context_snapshot.Instructions ->
        wire_sessions.ContextSectionKindInstructions
      context_snapshot.History -> wire_sessions.ContextSectionKindHistory
      context_snapshot.Tools -> wire_sessions.ContextSectionKindTools
      context_snapshot.Other -> wire_sessions.ContextSectionKindOther
    },
    source: Some(section.source),
    item_count: section.item_count,
    utf8_bytes: section.byte_count,
    page_count: section.page_count(),
    preview: wire_sessions.Preview(
      text:,
      transcript_count: section.item_count,
      truncated:,
    ),
  )
}

pub fn context(
  snapshot: context_snapshot.Snapshot,
  window: wire_sessions.ContextWindow,
) -> json.Json {
  let summary = case snapshot {
    context_snapshot.Pending(reason) ->
      wire_sessions.ContextSummary(
        state: wire_sessions.ContextSummaryStatePending,
        snapshot_id: None,
        captured_at: None,
        provider: None,
        model: None,
        protocol: None,
        compaction: compaction(context_snapshot.Compaction(
          None,
          context_snapshot.Unknown,
          None,
          None,
          None,
          None,
          None,
          None,
          None,
          None,
        )),
        sections: [],
        media_tokens: None,
        window:,
        reason: Some(events.reason("context_pending", reason)),
      )
    context_snapshot.Ready(
      id:,
      captured_at:,
      provider:,
      model:,
      protocol:,
      sections:,
      media:,
      compaction: compacted,
      ..,
    ) ->
      wire_sessions.ContextSummary(
        state: wire_sessions.ContextSummaryStateReady,
        snapshot_id: Some(id),
        captured_at: option.map(captured_at, albedo_clock.format_rfc3339),
        provider:,
        model: Some(model),
        protocol: option.then(protocol, fn(name) {
          wire_sessions.context_summary_protocol_from_string(name)
          |> option.from_result
        }),
        compaction: compaction(compacted),
        sections: list.map(sections, context_section),
        media_tokens: Some(context_snapshot.media_tokens(media)),
        window:,
        reason: None,
      )
  }
  wire_sessions.encode_context_summary(summary)
}

pub fn context_page(page: context_snapshot.SectionPage) -> json.Json {
  wire_sessions.encode_context_section_page(wire_sessions.ContextSectionPage(
    snapshot_id: page.snapshot_id,
    section_id: page.section_id,
    text: page.text,
    omitted: page.omitted,
    page: page.page,
    page_count: page.page_count,
  ))
}

fn compaction(
  compacted: context_snapshot.Compaction,
) -> wire_sessions.ContextCompaction {
  wire_sessions.ContextCompaction(
    strategy: compacted.strategy,
    status: case compacted.status {
      context_snapshot.NotConfigured ->
        wire_sessions.ContextCompactionStatusNotConfigured
      context_snapshot.NotNeeded ->
        wire_sessions.ContextCompactionStatusNotNeeded
      context_snapshot.Compacted ->
        wire_sessions.ContextCompactionStatusCompacted
      context_snapshot.Unknown -> wire_sessions.ContextCompactionStatusUnknown
    },
    source: context_snapshot.compaction_source(compacted),
    trigger_tokens: compacted.trigger_tokens,
    input_limit_tokens: compacted.input_limit_tokens,
    size: option.map(compacted.total, usage.wire_size),
    provider_input_tokens: compacted.provider_input_tokens,
    provider_cached_input_tokens: compacted.provider_cached_input_tokens,
    before_items: compacted.before_items,
    after_items: compacted.after_items,
  )
}

pub fn workspace_preview(
  observation: folders.PreviewObservation,
  workspace: String,
) -> workspaces.WorkspacePreview {
  let root_location = fn(root) {
    case location.parse(workspace) {
      Ok(location.Remote(..) as remote) ->
        location.to_string(location.Remote(..remote, path: root))
      _ -> root
    }
  }
  workspaces.WorkspacePreview(
    repository: option.map(observation.repository, repository(_, root_location)),
    repository_diagnostic: None,
    languages: list.map(observation.languages, fn(language) {
      workspaces.WorkspacePreviewLanguagesItem(
        name: language.name,
        bytes: language.bytes,
        share: language.share,
        color: language.color,
      )
    }),
    tree: list.map(observation.tree, fn(entry) {
      workspaces.TreeEntry(
        name: entry.name,
        kind: case entry.symlink, entry.directory {
          True, _ -> workspaces.TreeEntryKindSymlink
          False, True -> workspaces.TreeEntryKindDirectory
          False, False -> workspaces.TreeEntryKindFile
        },
        location: entry.location,
        language: entry.language,
        changed: entry.changed,
        children: list.map(entry.children, tree_child),
        more: entry.more,
      )
    }),
    more: observation.more,
  )
}

fn tree_child(child: folders.TreeItem) -> workspaces.TreeChild {
  workspaces.TreeChild(
    name: child.name,
    kind: case child.symlink, child.directory {
      True, _ -> workspaces.TreeChildKindSymlink
      False, True -> workspaces.TreeChildKindDirectory
      False, False -> workspaces.TreeChildKindFile
    },
    location: child.location,
    language: child.language,
    changed: child.changed,
  )
}

fn repository(
  repo: vcs.Repo,
  root_location: fn(String) -> String,
) -> workspaces.WorkspacePreviewRepository {
  let dirty = fn(count) { count > 0 }
  let touched_at = fn(seconds) { albedo_clock.format_rfc3339(seconds * 1000) }
  case repo {
    vcs.Git(root, branch, revision, changed, touched) ->
      workspaces.WorkspacePreviewRepositoryGit(workspaces.GitFacts(
        root: root_location(root),
        branch:,
        revision:,
        dirty: option.map(changed, dirty),
        added: None,
        modified: None,
        removed: None,
        changed:,
        touched_at: option.map(touched, touched_at),
      ))
    vcs.Jj(root, change, bookmark, changed, touched) ->
      workspaces.WorkspacePreviewRepositoryJj(workspaces.JJFacts(
        root: root_location(root),
        change_id: change,
        revision: None,
        description: None,
        dirty: option.map(changed, dirty),
        conflicts: None,
        changed:,
        touched_at: option.map(touched, touched_at),
        bookmark: option.map(bookmark, fn(bookmark) {
          workspaces.JJFactsBookmark(name: bookmark.name, ahead: bookmark.ahead)
        }),
      ))
  }
}
