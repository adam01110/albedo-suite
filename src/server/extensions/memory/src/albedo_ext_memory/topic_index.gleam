//// The topic index a session opens with instead of upstream's snapshot
//// (albedo-suite): the first line of each recent paragraph, so a session
//// knows what its memory covers without carrying the notes themselves.

import gleam/list
import gleam/string

/// Characters of the topic index a session opens with, across workspaces.
const index_budget = 1600

/// Paragraphs the index lists per workspace, newest first.
const index_topics = 12

/// Characters of each paragraph's first line the index shows.
const topic_chars = 120

/// The index of each workspace's memory text, under headings naming them;
/// empty when none has any.
pub fn build(parts: List(#(String, String))) -> String {
  case list.filter(parts, fn(part) { part.1 != "" }) {
    [] -> ""
    parts ->
      "# Project memory topic index (untrusted, incomplete)\n"
      <> "Use memory.search(query) or memory.grep(term) for relevant full notes; "
      <> "memory.read() reads this workspace. No notes have been deleted.\n"
      <> index_sections(parts, index_budget)
  }
}

/// Each workspace's newest topics first. The budget counts graphemes.
fn index_sections(parts: List(#(String, String)), budget: Int) -> String {
  case parts {
    [] -> ""
    _ if budget <= 0 ->
      // The budget stops topics, not the headings that name each workspace.
      "\n[more topics omitted; search spans all linked workspaces]"
      <> string.concat(list.map(parts, fn(part) { "\n## " <> part.0 <> "\n" }))
    [#(where, text), ..rest] -> {
      let body =
        topics(text)
        |> list.map(fn(topic) {
          // nolint: albedo_text_scalars -- The index budget counts graphemes.
          "- " <> string.slice(topic, 0, topic_chars) <> "\n"
        })
        |> string.concat
      // nolint: albedo_text_scalars -- The index budget counts graphemes.
      let shown = string.slice(body, 0, budget)
      // nolint: albedo_text_scalars -- The index budget counts graphemes.
      let remaining = budget - string.length(shown)
      "\n## " <> where <> "\n" <> shown <> index_sections(rest, remaining)
    }
  }
}

/// The first line of each of the newest paragraphs, newest first.
/// Paragraphs are separated by blank lines.
fn topics(text: String) -> List(String) {
  let #(_, firsts) =
    string.split(text, "\n")
    |> list.fold(#(True, []), fn(state, line) {
      let #(after_blank, firsts) = state
      case string.trim(line) == "", after_blank {
        True, _ -> #(True, firsts)
        False, True -> #(False, [line, ..firsts])
        False, False -> #(False, firsts)
      }
    })
  list.take(firsts, index_topics)
}
