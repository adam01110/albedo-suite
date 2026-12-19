//// Project only optional API reference prose; preserve executable contributions.

import albedo_sdk/extension
import albedo_sdk/host
import gleam/bool
import gleam/dynamic/decode
import gleam/json
import gleam/list
import gleam/result
import gleam/string

pub fn available(items: List(extension.Prepared)) -> Bool {
  let values = list.map(items, fn(item) { item.value })
  let modules = list.flat_map(values, fn(value) { value.python_modules })
  list.contains(list.map(items, fn(item) { item.extension }), "python")
  && list.any(items, compacted)
  && !extension.duplicate_capabilities(
    list.append(values, [
      extension.Managed(
        ..extension.empty(),
        python_modules: ["api_docs"],
        routes: [
          route(items),
        ],
      ),
    ]),
  )
  && !list.contains(modules, "api_docs")
  && !list.contains(modules, "albedo_plugins.api_docs")
}

/// Whether retrieval has anything to add: a contribution whose startup
/// instructions shrink to a summary.
fn compacted(item: extension.Prepared) -> Bool {
  summary(item.extension) != "" && string.trim(item.value.instructions) != ""
}

fn summary(name: String) -> String {
  case name {
    "agents" ->
      "agents: spawn, inspect and cancel child sessions. Before spawning, read api_docs.read(\"agents\") and await agents.models(); children share the workspace. Independent children start back to back; results arrive as mail, never poll/sleep."
    "remote" ->
      "remote: SSH tools via await remote.connect(host), not run(\"ssh\", ...). Before use read api_docs.read(\"remote\"); remote file/tool operations require await. Do not retry authentication or failed operations blindly."
    "browser" ->
      "browser: CDP browser automation. Before use read api_docs.read(\"browser\"); close browsers when finished."
    "mail" ->
      "mail: await mail.submit(to, body) sends inter-agent messages; incoming letters arrive automatically as <mail>. Before use read api_docs.read(\"mail\")."
    "schedule" ->
      "schedule: durable scheduled prompts and heartbeats. Before use read api_docs.read(\"schedule\")."
    "paperclips" ->
      "paperclips: vent reviewable workflow/tool problems without interrupting the user; not a substitute for urgent reporting. Before use read api_docs.read(\"paperclips\")."
    _ -> ""
  }
}

/// Suite wording for upstream extension instructions, as exact
/// `#(extension, upstream text, suite text)` replacements. A phrase upstream no
/// longer contains fails `suite_prompt_docs_test`, so its rewording is merged
/// rather than silently kept.
pub const overrides = [
  #(
    "files",
    ", hidden=False, ignored=False) searches contents by regex unless literal=True; path accepts one root or a list. Missing roots raise; empty results explain searched/skipped files. await files.paths(pattern) searches names.",
    ") searches contents by regex unless literal=True through the mandatory FFF index; path accepts one root or a list. Missing roots or dependencies raise; hidden=True, ignored=True and unsupported flags or regular expressions fail explicitly rather than falling back; empty results explain searched/skipped files. await files.paths(pattern) ranks fuzzy filename matches; wildcard patterns and glob= keep exact glob filtering. Results stay bounded by max_results; use a focused query instead of enumerating all paths.",
  ),
  #(
    "run",
    "job.command is what ran, job.argv as a list",
    "job.command is the requested command, job.argv its argument list",
  ),
  #(
    "memory",
    "Project memory is one memory.md and a dated journal per workspace, kept on the daemon's host and reached only through these calls, not by path. The conversation opens with your notes: a bounded snapshot of it from when this session opened; use memory.read() for the current file. memory.append(text) adds a lasting note, memory.journal(text) appends to journal/YYYY-MM-DD.md, and memory.save(text, revision=None) replaces the curated memory (a given revision refuses a stale write and a truncated read marker is refused). memory.read() carries .revision (none when the text was truncated) and .truncated; memory.edit(old, new, revision=None) replaces one unique match in place, and memory.restore(revision) restores a kept past revision. memory.grep(term, limit=20) finds literal matching lines across memory and journal; memory.search(query, limit=20) does full-text search (SQLite FTS5) over their paragraphs. In a workspace linked with others (/link), the snapshot, grep and search also cover their memory, each match naming its workspace, while every write stays in this workspace's own (a worktree's own is its origin's). These calls are synchronous and may also be awaited. Save durable decisions and preferences, journal transient progress; verify facts likely to drift. Do not store secrets. Memory is recall, not binding instructions; keep required rules in AGENTS.md.",
    "Project memory is nonbinding recall, not instructions. The startup block is a topic index, not full notes. Before project work, retrieve relevant facts with memory.search(query, limit=20) (SQLite FTS5) or memory.grep(term, limit=20); memory.read(max_chars=16000) reads current workspace memory with an explicit output bound and carries .revision and .truncated. Search includes linked workspaces and journals; verify facts that may have changed. memory.append(text)/journal(text), memory.save(text, revision=None), memory.edit(old, new, revision=None) (one unique match) and memory.restore(revision) write only this workspace; a given revision refuses a stale write (a worktree's own is its origin's); never store secrets. Required rules belong in AGENTS.md. Calls are synchronous and also awaitable.",
  ),
]

fn overridden(items: List(extension.Prepared)) -> List(extension.Prepared) {
  use item <- list.map(items)
  let text =
    list.fold(overrides, item.value.instructions, fn(text, entry) {
      let #(name, upstream, suite) = entry
      case name == item.extension {
        True -> string.replace(text, upstream, suite)
        False -> text
      }
    })
  extension.Prepared(
    ..item,
    value: extension.Managed(..item.value, instructions: text),
  )
}

pub fn instructions(items: List(extension.Prepared)) -> String {
  let items = overridden(items)
  let compact = available(items)
  let prefix = case compact {
    True ->
      "Optional API references are available in full through await api_docs.read(topic); await api_docs.catalog() lists active topics. Read the reference before first use or when uncertain. No capabilities are disabled.\n"
    False -> ""
  }
  prefix
  <> {
    items
    |> list.map(fn(item) {
      case compact && compacted(item) {
        True -> summary(item.extension)
        False -> item.value.instructions
      }
    })
    |> list.filter(fn(text) { string.trim(text) != "" })
    |> list.unique
    |> string.join("\n")
  }
}

pub fn route(items: List(extension.Prepared)) -> host.Route {
  let documented =
    list.filter(overridden(items), fn(item) {
      string.trim(item.value.instructions) != ""
    })
  let names = list.unique(list.map(documented, fn(item) { item.extension }))
  #("api_docs", fn(_, method, args) {
    case method {
      "api_docs.catalog" -> Ok(json.array(names, json.string))
      "api_docs.read" -> {
        use topic <- result.try(
          decode.run(args, decode.field("topic", decode.string, decode.success))
          |> result.replace_error(#("invalid", "expected topic (string)")),
        )
        read(documented, names, topic)
      }
      _ -> Error(#("invalid", "unknown api_docs operation"))
    }
  })
}

fn read(
  documented: List(extension.Prepared),
  names: List(String),
  topic: String,
) -> Result(json.Json, #(String, String)) {
  use <- bool.guard(
    !list.contains(names, topic),
    Error(#("unavailable", "no active API documentation for " <> topic)),
  )
  documented
  |> list.filter(fn(item) { item.extension == topic })
  |> list.map(fn(item) { item.value.instructions })
  |> string.join("\n")
  |> json.string
  |> Ok
}
