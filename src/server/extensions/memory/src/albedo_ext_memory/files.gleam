//// Project memory on the daemon's disk: one directory per workspace under
//// $ALBEDO_HOME/memories, `memory.md` plus `journal/<date>.md`. The kernel
//// reaches it through the memory host route wherever the kernel runs, so a
//// remote session's memory lives here too. Writes to one workspace are
//// serialized through a lock on its directory. Reads span a workspace's link group.
//// See README.md for snapshot transfer, receipts, and recovery.

import albedo_bytes/digest
import albedo_bytes/scalars
import albedo_bytes/term_codec
import albedo_clock
import albedo_ext_memory/legacy
import albedo_file
import albedo_file/info as file_info
import gleam/bit_array
import gleam/bool
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/atom
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/order
import gleam/result
import gleam/set
import gleam/string

const max_file = 1_048_576

/// Revision names are the first 16 hex characters of the content's SHA-256.
const revision_length = 16

/// Directory under a workspace's memory root holding past memory.md revisions.
const revisions_dir = "revisions"

/// Marker the kernel adds to a capped memory.read(); never written back.
const truncated_marker = "[truncated; raise max_chars to read more]"

/// Bytes one `.imports` receipt may hold: a pending receipt carries the file
/// before and after its import, each at most `max_file`, and the rest is room
/// for its sources, 80 bytes each.
const max_receipt = 3_145_728

const receipt_too_large = "memory import receipt exceeds 3 MiB"

/// Characters of the topic index a session opens with, across workspaces.
const index_budget = 1600

/// Paragraphs the index lists per workspace, newest first.
const index_topics = 12

/// Characters of each paragraph's first line the index shows.
const topic_chars = 120

/// Bytes one documents answer carries.
const documents_budget = 16_777_216

/// A source workspace label and its relative UTF-8 memory and journal files.
pub type Snapshot {
  Snapshot(workspace: String, files: List(#(String, String)))
}

/// A memory write's path, its new revision, and the revision it replaced.
pub type Written {
  Written(path: String, revision: String, previous: String)
}

type Info {
  Missing
  Found(regular: Bool, size: Int)
  InfoFailed(reason: String)
}

type ReadError {
  ReadError(missing: Bool, reason: String)
}

type ListError {
  ListError(missing: Bool, reason: String)
}

/// A file's `.imports` receipt: the committed sources, or an import whose
/// payload replacement may not have happened yet. Each source pairs a hashed
/// origin, transfer, and workspace identity with the imported bytes' digest.
@internal
pub type Receipt {
  Done(sources: List(#(BitArray, BitArray)))
  Pending(
    sources: List(#(BitArray, BitArray)),
    before: BitArray,
    after: BitArray,
  )
}

/// The directory `workspace` writes to, for tests that look at its files.
@internal
pub fn directory(workspace: String) -> String {
  legacy.hashed_root(workspace)
}

fn root(workspace: String) -> String {
  legacy.hashed_root(workspace)
}

/// Runs `run` holding the lock of the legacy directory `legacy`, keyed by
/// what it is rather than how it is spelled.
@internal
pub fn holding_legacy(
  legacy_dir: String,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  legacy.holding_legacy(legacy_dir, run)
}

/// `holding_legacy` with `before_lock` run between reading the directory's
/// identity and taking its lock, so a test can replace it in that window.
@internal
pub fn holding_legacy_racing(
  legacy_dir: String,
  before_lock: fn() -> Nil,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  legacy.holding_legacy_racing(legacy_dir, before_lock, run)
}

/// Directory name under `memories/.v2/` for `workspace`: up to 180 ASCII
/// characters from its legacy slug followed by `-` and the first 16
/// lowercase hex characters of its SHA-256 digest.
@internal
pub fn slug(workspace: String) -> String {
  legacy.slug(workspace)
}

/// The topic index a session opens with: the first line of each recent
/// paragraph of its own memory, then of each linked workspace's, under
/// headings naming them, within one character budget. Full notes stay
/// reachable through read, grep and search.
pub fn load(group: List(String)) -> Result(String, String) {
  case group {
    [] -> Ok("")
    [own, ..linked] -> {
      use mine <- result.try(read(own))
      Ok(index([#(own, mine), ..linked_parts(linked)]))
    }
  }
}

/// The index sections of workspaces that just joined a session's group:
/// the text its next index holds for them, for the note that tells it.
pub fn linked(workspaces: List(String)) -> String {
  index(linked_parts(workspaces))
}

fn linked_parts(workspaces: List(String)) -> List(#(String, String)) {
  list.filter_map(workspaces, fn(workspace) {
    case read(workspace) {
      Ok("") | Error(_) -> Error(Nil)
      Ok(text) -> Ok(#(workspace, text))
    }
  })
}

fn index(parts: List(#(String, String))) -> String {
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

/// One file as UTF-8 text, empty when it does not exist.
fn text(path: String) -> Result(String, String) {
  case info(path) {
    Missing -> Ok("")
    Found(True, size) if size <= max_file ->
      case read_file(path) {
        Ok(bytes) ->
          bit_array.to_string(bytes)
          |> result.replace_error(albedo_file.basename(path) <> " is not UTF-8")
        Error(ReadError(_, reason)) -> Error(reason)
      }
    Found(..) ->
      Error(
        albedo_file.basename(path)
        <> " must be a regular UTF-8 file of at most 1 MiB",
      )
    InfoFailed(reason) -> Error(reason)
  }
}

/// The content revision name of memory `text`.
pub fn revision_of(text: String) -> String {
  digest.sha256(<<text:utf8>>) |> digest.hex |> scalars.take(revision_length)
}

pub fn read(workspace: String) -> Result(String, String) {
  read_versioned(workspace) |> result.map(fn(pair) { pair.0 })
}

/// This workspace's memory and the revision of its full content.
pub fn read_versioned(workspace: String) -> Result(#(String, String), String) {
  use dir <- legacy.reading(workspace)
  let path = legacy.join([dir, "memory.md"])
  use _ <- result.try(recover_import(path))
  use current <- result.try(text(path))
  Ok(#(current, revision_of(current)))
}

/// Replaces the curated memory atomically.
pub fn save(workspace: String, text: String) -> Result(String, String) {
  save_checked(workspace, text, None)
  |> result.map(fn(written) { written.path })
}

/// Replaces memory when `expected` matches the current revision, keeping both
/// revisions. A truncated read marker is refused so read-back text can never
/// overwrite the file.
pub fn save_checked(
  workspace: String,
  content: String,
  expected: Option(String),
) -> Result(Written, String) {
  use <- bool.guard(
    when: string.code_unit_size(content) > max_file,
    return: Error("memory.md cannot exceed 1 MiB"),
  )
  use <- bool.guard(
    when: string.contains(content, truncated_marker),
    return: Error(
      "refusing to save a truncated memory.read() result; use memory.edit or read with a larger max_chars",
    ),
  )
  let path = legacy.join([root(workspace), "memory.md"])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    use current <- result.try(text(path))
    use _ <- result.try(check_revision(current, expected))
    let before = revision_of(current)
    use _ <- result.try(remember_revision(workspace, current))
    use _ <- result.try(atomic_write(path, <<content:utf8>>))
    use _ <- result.try(remember_revision(workspace, content))
    Ok(Written(path, revision_of(content), before))
  })
}

/// Replaces one unique occurrence of `old` in memory, keeping both revisions.
pub fn edit(
  workspace: String,
  old: String,
  new: String,
  expected: Option(String),
) -> Result(Written, String) {
  use <- bool.guard(
    when: old == "",
    return: Error("old text must not be empty"),
  )
  use <- bool.guard(
    when: string.contains(new, truncated_marker),
    return: Error(
      "refusing to write a truncated memory.read() marker into memory",
    ),
  )
  let path = legacy.join([root(workspace), "memory.md"])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    use current <- result.try(text(path))
    use _ <- result.try(check_revision(current, expected))
    let matches = list.length(string.split(current, old)) - 1
    case matches {
      0 -> Error("old text not found in memory")
      1 -> {
        let updated = string.replace(current, old, new)
        use <- bool.guard(
          when: string.code_unit_size(updated) > max_file,
          return: Error("memory.md cannot exceed 1 MiB"),
        )
        let before = revision_of(current)
        use _ <- result.try(remember_revision(workspace, current))
        use _ <- result.try(atomic_write(path, <<updated:utf8>>))
        use _ <- result.try(remember_revision(workspace, updated))
        Ok(Written(path, revision_of(updated), before))
      }
      count ->
        Error(
          "old text matches "
          <> int.to_string(count)
          <> " times; make it unique",
        )
    }
  })
}

/// Restores a past memory revision atomically, keeping the replaced revision.
pub fn restore(workspace: String, revision: String) -> Result(Written, String) {
  use <- bool.guard(
    when: !revision_shaped(revision),
    return: Error("invalid memory revision: " <> revision),
  )
  let path = legacy.join([root(workspace), "memory.md"])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    use restored <- result.try(history_text(workspace, revision))
    use current <- result.try(text(path))
    let before = revision_of(current)
    use _ <- result.try(remember_revision(workspace, current))
    use _ <- result.try(atomic_write(path, <<restored:utf8>>))
    Ok(Written(path, revision_of(restored), before))
  })
}

pub fn append(workspace: String, note: String) -> Result(String, String) {
  append_versioned(workspace, note)
  |> result.map(fn(written) { written.path })
}

pub fn append_versioned(
  workspace: String,
  note: String,
) -> Result(Written, String) {
  let path = legacy.join([root(workspace), "memory.md"])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    use before_text <- result.try(text(path))
    let added = entry(string.code_unit_size(before_text), note)
    use <- bool.guard(
      when: string.code_unit_size(before_text) + string.code_unit_size(added)
        > max_file,
      return: Error("memory.md cannot exceed 1 MiB"),
    )
    let before = revision_of(before_text)
    use _ <- result.try(remember_revision(workspace, before_text))
    use _ <- result.try(write(path, added))
    let after = before_text <> added
    use _ <- result.try(remember_revision(workspace, after))
    Ok(Written(path, revision_of(after), before))
  })
}

fn check_revision(
  current: String,
  expected: Option(String),
) -> Result(Nil, String) {
  case expected {
    None -> Ok(Nil)
    Some(revision) ->
      case revision_of(current) == revision {
        True -> Ok(Nil)
        False ->
          Error(
            "memory changed since revision "
            <> revision
            <> "; read it again before writing",
          )
      }
  }
}

fn remember_revision(workspace: String, text: String) -> Result(Nil, String) {
  let dir = legacy.join([root(workspace), revisions_dir])
  use _ <- result.try(legacy.ensure_path(dir))
  let path = legacy.join([dir, revision_of(text) <> ".md"])
  case info(path) {
    Found(True, _) -> Ok(Nil)
    Missing -> atomic_write(path, <<text:utf8>>)
    Found(False, _) -> Error("memory revision path is not a regular file")
    InfoFailed(reason) -> Error(reason)
  }
}

fn history_text(workspace: String, revision: String) -> Result(String, String) {
  let path = legacy.join([root(workspace), revisions_dir, revision <> ".md"])
  case info(path) {
    Found(True, size) if size <= max_file -> text(path)
    Found(True, _) -> Error("memory revision is too large")
    Found(False, _) -> Error("memory revision is not a regular file")
    Missing -> Error("no memory revision " <> revision)
    InfoFailed(reason) -> Error(reason)
  }
}

fn revision_shaped(revision: String) -> Bool {
  scalars.length(revision) == revision_length
  && list.all(string.to_graphemes(revision), fn(char) {
    string.contains("0123456789abcdef", char)
  })
}

pub fn journal(
  workspace: String,
  date: String,
  note: String,
) -> Result(String, String) {
  use <- bool.guard(
    when: !journal_date(date),
    return: Error("journal date must be YYYY-MM-DD"),
  )
  // The final newline PCRE's `$` lets through is not part of the day.
  let day = string.remove_suffix(date, "\n")
  append_with_fallback(
    workspace,
    legacy.join(["journal", day <> ".md"]),
    "journal file cannot exceed 1 MiB",
    fn(path) {
      case info(path) {
        Found(_, size) -> Ok(size)
        _ -> Ok(0)
      }
    },
    note,
  )
}

fn append_with_fallback(
  workspace: String,
  relative: String,
  too_large: String,
  current_size: fn(String) -> Result(Int, String),
  note: String,
) -> Result(String, String) {
  let path = legacy.join([root(workspace), relative])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    use size <- result.try(current_size(path))
    let added = entry(size, note)
    case size + string.code_unit_size(added) > max_file {
      True -> Error(too_large)
      False -> write(path, added)
    }
  })
}

/// `^[0-9]{4}-[0-9]{2}-[0-9]{2}$` as PCRE reads it, where `$` also matches
/// before a final newline.
fn journal_date(date: String) -> Bool {
  date_shaped(date)
  || {
    string.ends_with(date, "\n")
    && date_shaped(string.remove_suffix(date, "\n"))
  }
}

/// Four digits, a dash, two digits, a dash, and two digits.
fn date_shaped(text: String) -> Bool {
  case <<text:utf8>> {
    <<y1, y2, y3, y4, 0x2d, m1, m2, 0x2d, d1, d2>> ->
      list.all([y1, y2, y3, y4, m1, m2, d1, d2], fn(byte) {
        byte >= 0x30 && byte <= 0x39
      })
    _ -> False
  }
}

/// A note on its own line, a blank line from the one before it.
fn entry(size: Int, note: String) -> String {
  let gap = case size > 0 {
    True -> "\n"
    False -> ""
  }
  gap <> trim_newlines(note) <> "\n"
}

/// Drops trailing newlines, including the newline of a final `\r\n`.
fn trim_newlines(text: String) -> String {
  use <- bool.guard(when: !string.ends_with(text, "\n"), return: text)
  trim_newlines(string.remove_suffix(text, "\n"))
}

fn write(path: String, entry: String) -> Result(String, String) {
  append_file(path, <<entry:utf8>>) |> result.replace(path)
}

fn write_atomically(path: String, bytes: BitArray) -> Result(String, String) {
  atomic_write(path, bytes) |> result.replace(path)
}

fn locked(
  workspace: String,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  let root_dir = root(workspace)
  let limits = legacy.AdoptLimits(max_file:, max_receipt:, receipt_too_large:)
  legacy.with_lock(root_dir, fn() {
    use _ <- result.try(legacy.adopt(
      workspace,
      payloads,
      fn(bytes) { decode_receipt(bytes) |> result.replace(Nil) },
      limits,
    ))
    use _ <- result.try(legacy.ensure_path(legacy.join([root_dir, "journal"])))
    run()
  })
}

/// Every memory and journal file of the given workspaces, for grep and
/// search: `#(workspace, relative, text)` and whether the byte budget cut the
/// list short. A file that is not UTF-8 or is over 1 MiB is left out, but an
/// import that cannot be recovered fails the whole answer, so a search never
/// reports no matches for a file it could not finish.
pub fn documents(
  workspaces: List(String),
) -> Result(#(List(#(String, String, String)), Bool), String) {
  documents_from(workspaces, documents_budget, [])
}

/// What one workspace added to a documents answer.
type Collected {
  /// Every file fit; the budget left and everything found so far.
  Fits(budget: Int, found: List(#(String, String, String)))
  /// The budget ran out; what was found before it did.
  Cut(found: List(#(String, String, String)))
}

fn documents_from(
  workspaces: List(String),
  budget: Int,
  found: List(#(String, String, String)),
) -> Result(#(List(#(String, String, String)), Bool), String) {
  case workspaces {
    [] -> Ok(#(list.reverse(found), False))
    [workspace, ..rest] -> {
      use collected <- result.try({
        use dir <- legacy.reading(workspace)
        collect(workspace, dir, payloads(journal_listing(dir)), budget, found)
      })
      case collected {
        Cut(found) -> Ok(#(list.reverse(found), True))
        Fits(left, found) -> documents_from(rest, left, found)
      }
    }
  }
}

fn collect(
  workspace: String,
  root: String,
  files: List(String),
  budget: Int,
  found: List(#(String, String, String)),
) -> Result(Collected, String) {
  case files {
    [] -> Ok(Fits(budget, found))
    [relative, ..rest] -> {
      let path = legacy.join([root, relative])
      use _ <- result.try(recover_import(path))
      case text(path) {
        Ok("") | Error(_) -> collect(workspace, root, rest, budget, found)
        Ok(text) ->
          case string.code_unit_size(text) > budget {
            True -> Ok(Cut(found))
            False ->
              collect(
                workspace,
                root,
                rest,
                budget - string.code_unit_size(text),
                [#(workspace, relative, text), ..found],
              )
          }
      }
    }
  }
}

/// This workspace's memory only, without following links. Export and import
/// never hold two workspace locks together.
pub fn export_snapshot(workspace: String) -> Result(Snapshot, String) {
  use files <- result.map(source_files(workspace))
  Snapshot(workspace, files)
}

fn source_files(workspace: String) -> Result(List(#(String, String)), String) {
  legacy.reading(workspace, fn(dir) {
    case list_dir(legacy.join([dir, "journal"])) {
      Error(ListError(True, _)) ->
        snapshot_files(dir, payloads([]), documents_budget, [])
      Ok(names) -> snapshot_files(dir, payloads(names), documents_budget, [])
      Error(ListError(False, reason)) -> Error(reason)
    }
  })
}

/// The memory and journal files of a directory whose `journal` lists
/// `journal_names`, as reads, exports, and adoption all find them:
/// `memory.md`, looked up by that name, and each journal day a listed
/// `<date>.md` or `<date>.md.imports` names. Each file's receipt is its
/// name followed by `.imports`, looked up the same way.
fn payloads(journal_names: List(String)) -> List(String) {
  ["memory.md", ..journal_paths(journal_names)]
}

fn journal_paths(names: List(String)) -> List(String) {
  names
  |> list.filter_map(fn(name) {
    case journal_file(name) {
      Ok(day) -> Ok("journal/" <> day)
      Error(Nil) -> Error(Nil)
    }
  })
  |> list.sort(string.compare)
  |> list.unique
}

/// The journal day file a directory entry names: `<date>.md` itself, or the
/// file a `<date>.md.imports` receipt belongs to.
fn journal_file(name: String) -> Result(String, Nil) {
  case string.split_once(name, ".md") {
    Ok(#(date, "")) | Ok(#(date, ".imports")) ->
      case date_shaped(date) {
        True -> Ok(date <> ".md")
        False -> Error(Nil)
      }
    _ -> Error(Nil)
  }
}

fn snapshot_files(
  dir: String,
  files: List(String),
  budget: Int,
  found: List(#(String, String)),
) -> Result(List(#(String, String)), String) {
  case files {
    [] -> Ok(list.reverse(found))
    [relative, ..rest] -> {
      let path = legacy.join([dir, relative])
      use _ <- result.try(recover_import(path))
      use text <- result.try(text(path))
      case text, string.code_unit_size(text) <= budget {
        "", _ if relative == "memory.md" ->
          snapshot_files(dir, rest, budget, found)
        _, True ->
          snapshot_files(dir, rest, budget - string.code_unit_size(text), [
            #(relative, text),
            ..found
          ])
        _, False -> Error("source memory and journal exceed 16 MiB")
      }
    }
  }
}

/// Imports once per origin, transfer, source workspace and target file.
/// `seconds` is the system time that dates the imported sections.
pub fn import_snapshot(
  target: String,
  origin: String,
  transfer: String,
  snapshot: Snapshot,
  seconds: Int,
) -> Result(Nil, String) {
  let Snapshot(source, files) = snapshot
  use _ <- result.try(validate_snapshot(files, documents_budget, set.new()))
  let key = term_digest(#(origin, transfer, source))
  let heading =
    "\n\n## imported from " <> source <> " on " <> utc_date(seconds) <> "\n\n"
  locked(target, fn() {
    use _ <- result.try(transfer_manifest(
      root(target),
      origin,
      transfer,
      source,
      files,
    ))
    import_files(root(target), key, heading, files)
  })
}

/// Binds the origin and transfer to this snapshot's source label and sorted
/// files, so reusing them with a changed snapshot fails before merging.
fn transfer_manifest(
  root: String,
  origin: String,
  transfer: String,
  source: String,
  files: List(#(String, String)),
) -> Result(String, String) {
  let key = term_digest(#(origin, transfer)) |> digest.hex
  let path = legacy.join([root, ".transfers", key])
  let sorted =
    list.sort(files, fn(left, right) {
      case string.compare(left.0, right.0) {
        order.Eq -> string.compare(left.1, right.1)
        other -> other
      }
    })
  let manifest = term_digest(#(source, sorted))
  case read_file(path) {
    Ok(bytes) if bytes == manifest -> Ok(path)
    Ok(_) -> Error("memory snapshot changed for an existing transfer")
    Error(ReadError(True, _)) -> {
      use _ <- result.try(ensure_dir(path))
      write_atomically(path, manifest)
    }
    Error(ReadError(False, reason)) -> Error(reason)
  }
}

fn validate_snapshot(
  files: List(#(String, String)),
  budget: Int,
  seen: set.Set(String),
) -> Result(Nil, String) {
  case files {
    [] -> Ok(Nil)
    [#(relative, text), ..rest] -> {
      let size = string.code_unit_size(text)
      let valid_path =
        relative == "memory.md"
        || case relative {
          "journal/" <> name ->
            string.ends_with(name, ".md")
            && date_shaped(string.remove_suffix(name, ".md"))
          _ -> False
        }
      let valid_text = bit_array.is_utf8(<<text:utf8>>)
      case
        valid_path
        && valid_text
        && size <= max_file
        && size <= budget
        && !set.contains(seen, relative)
      {
        True ->
          validate_snapshot(rest, budget - size, set.insert(seen, relative))
        False ->
          Error(
            "invalid memory snapshot path, text, duplicate, or size (1 MiB/file, 16 MiB total)",
          )
      }
    }
  }
}

/// `YYYY-MM-DD` of a system time in seconds, in UTC.
fn utc_date(seconds: Int) -> String {
  let #(#(year, month, day), _) = albedo_clock.utc_parts(seconds)
  pad(year, 4) <> "-" <> pad(month, 2) <> "-" <> pad(day, 2)
}

fn pad(value: Int, width: Int) -> String {
  string.pad_start(int.to_string(value), width, "0")
}

fn import_files(
  root: String,
  key: BitArray,
  heading: String,
  files: List(#(String, String)),
) -> Result(Nil, String) {
  case files {
    [] -> Ok(Nil)
    [#("memory.md", ""), ..rest] -> import_files(root, key, heading, rest)
    [#(relative, text), ..rest] -> {
      use _ <- result.try(
        import_file(legacy.join([root, relative]), key, heading, <<text:utf8>>),
      )
      import_files(root, key, heading, rest)
    }
  }
}

fn import_file(
  path: String,
  key: BitArray,
  heading: String,
  bytes: BitArray,
) -> Result(List(#(BitArray, BitArray)), String) {
  use sources <- result.try(recover_import(path))
  let digest = digest.sha256(bytes)
  case list.key_find(sources, key) {
    Ok(recorded) if recorded == digest -> Ok(sources)
    Ok(_) -> Error("memory transfer file changed for an existing receipt")
    Error(Nil) -> merge_import(path, sources, #(key, digest), heading, bytes)
  }
}

fn merge_import(
  path: String,
  sources: List(#(BitArray, BitArray)),
  source: #(BitArray, BitArray),
  heading: String,
  bytes: BitArray,
) -> Result(List(#(BitArray, BitArray)), String) {
  use before <- result.try(text(path))
  let before = <<before:utf8>>
  let after = case before {
    <<>> -> bytes
    _ -> bit_array.concat([before, <<heading:utf8>>, bytes])
  }
  case bit_array.byte_size(after) <= max_file {
    True -> {
      // A write-ahead receipt makes a payload rename and its provenance
      // recoverable as one operation. Never guess after an external edit or
      // a corrupt receipt.
      use _ <- result.try(receipt(
        path,
        Pending([source, ..sources], before, after),
      ))
      recover_import(path)
    }
    False -> Error("imported memory file cannot exceed 1 MiB")
  }
}

/// The committed sources of a file's receipt, finishing a pending import
/// first.
fn recover_import(path: String) -> Result(List(#(BitArray, BitArray)), String) {
  use receipt <- result.try(read_import(path))
  case receipt {
    Done(sources) -> Ok(sources)
    Pending(sources, before, after) ->
      finish_import(path, sources, before, after)
  }
}

fn read_import(path: String) -> Result(Receipt, String) {
  let receipt = path <> ".imports"
  case info(receipt) {
    Missing -> Ok(Done([]))
    InfoFailed(reason) -> Error(reason)
    Found(False, _) -> Error("memory import receipt is not a regular file")
    Found(True, size) ->
      receipt_bytes(receipt, size) |> result.try(decode_receipt)
  }
}

/// The bytes of the receipt file at `receipt`, whose size read `size`,
/// refused past `max_receipt`. The read stops one byte past the bound, so a
/// receipt that grew after its size was read is refused without being read
/// whole.
@internal
pub fn receipt_bytes(receipt: String, size: Int) -> Result(BitArray, String) {
  let too_large = receipt_too_large
  use <- bool.guard(size > max_receipt, Error(too_large))
  case albedo_file.read_prefix(receipt, max_receipt + 1) {
    Error(_) -> Error("memory import receipt is unreadable")
    Ok(bytes) ->
      case bit_array.byte_size(bytes) > max_receipt {
        True -> Error(too_large)
        False -> Ok(bytes)
      }
  }
}

fn finish_import(
  path: String,
  sources: List(#(BitArray, BitArray)),
  before: BitArray,
  after: BitArray,
) -> Result(List(#(BitArray, BitArray)), String) {
  use current <- result.try(text(path))
  let current = <<current:utf8>>
  case current == after, current == before {
    True, _ ->
      case info(path) {
        Missing -> apply_import(path, sources, after)
        Found(..) -> commit_import(path, sources)
        InfoFailed(reason) -> Error(reason)
      }
    False, True -> apply_import(path, sources, after)
    False, False ->
      Error(
        "memory changed outside the daemon during an import; receipt retained",
      )
  }
}

fn apply_import(
  path: String,
  sources: List(#(BitArray, BitArray)),
  after: BitArray,
) -> Result(List(#(BitArray, BitArray)), String) {
  use _ <- result.try(atomic_write(path, after))
  commit_import(path, sources)
}

fn commit_import(
  path: String,
  sources: List(#(BitArray, BitArray)),
) -> Result(List(#(BitArray, BitArray)), String) {
  receipt(path, Done(sources)) |> result.replace(sources)
}

fn receipt(path: String, state: Receipt) -> Result(Nil, String) {
  let bytes = encode_receipt(state)
  case bit_array.byte_size(bytes) > max_receipt {
    True -> Error("memory import receipt would exceed 3 MiB")
    False -> atomic_write(path <> ".imports", bytes)
  }
}

fn info(path: String) -> Info {
  case file_info.read(path) {
    Ok(found) -> Found(found.kind == file_info.Regular, found.size)
    Error(file_info.Missing) -> Missing
    Error(file_info.Unreadable(reason)) ->
      InfoFailed(albedo_file.describe(reason))
  }
}

fn read_file(path: String) -> Result(BitArray, ReadError) {
  albedo_file.read_detailed(path)
  |> result.map_error(fn(error) {
    case error {
      file_info.Missing ->
        ReadError(True, albedo_file.describe(file_info.reason(error)))
      file_info.Unreadable(reason) ->
        ReadError(False, albedo_file.describe(reason))
    }
  })
}

fn append_file(path: String, bytes: BitArray) -> Result(Nil, String) {
  albedo_file.append(path, bytes)
  |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
}

/// Replaces a file through a synced, exclusively created temporary file in
/// the same directory.
fn atomic_write(path: String, bytes: BitArray) -> Result(Nil, String) {
  albedo_file.replace(path, bytes, sync: True, mode: None)
  |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
}

fn ensure_dir(path: String) -> Result(Nil, String) {
  albedo_file.make_parent(path)
  |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
}

fn list_dir(dir: String) -> Result(List(String), ListError) {
  file_info.list(dir)
  |> result.map_error(fn(error) {
    case error {
      file_info.Missing ->
        ListError(True, albedo_file.describe(file_info.reason(error)))
      file_info.Unreadable(reason) ->
        ListError(False, albedo_file.describe(reason))
    }
  })
}

/// The names `journal` lists, none when it cannot be listed.
fn journal_listing(dir: String) -> List(String) {
  case list_dir(legacy.join([dir, "journal"])) {
    Ok(names) -> names
    Error(_) -> []
  }
}

/// The SHA-256 of a value's external term format, which import keys and
/// transfer digests have always used.
@internal
pub fn term_digest(term: a) -> BitArray {
  digest.sha256(term_codec.encode(term))
}

/// An import receipt in the external term format earlier daemons wrote:
/// `{1, {done, Sources}}` or `{1, {pending, Sources, Before, After}}`.
@internal
pub fn encode_receipt(state: Receipt) -> BitArray {
  term_codec.encode(#(1, state))
}

/// Receipts are written uncompressed, so a compressed term, which could
/// expand far past the bytes read, is refused before decoding, as is a
/// pending payload over 1 MiB.
@internal
pub fn decode_receipt(bytes: BitArray) -> Result(Receipt, String) {
  let invalid = "invalid memory import receipt"
  let shape = {
    use term <- result.try(case bytes {
      // External term format version 131, tag 80: a zlib-compressed term.
      <<131, 80, _:bits>> -> Error(Nil)
      _ -> term_codec.decode_safe(bytes)
    })
    use versioned <- result.try(term_codec.tuple(term))
    use state <- result.try(case versioned {
      [version, state] ->
        case decode.run(version, decode.int) {
          Ok(1) -> term_codec.tuple(state)
          _ -> Error(Nil)
        }
      _ -> Error(Nil)
    })
    decode_receipt_state(state)
  }
  case shape {
    Error(Nil) -> Error(invalid)
    Ok(#(sources, receipt)) ->
      case list.try_map(sources, source) {
        Ok(sources) -> Ok(receipt(sources))
        Error(Nil) -> Error("invalid memory import sources")
      }
  }
}

fn decode_receipt_state(
  state: List(Dynamic),
) -> Result(#(List(Dynamic), fn(List(#(BitArray, BitArray))) -> Receipt), Nil) {
  case state {
    [tag, sources] ->
      case tag_name(tag), list_of(sources) {
        Ok("done"), Ok(sources) -> Ok(#(sources, fn(sources) { Done(sources) }))
        _, _ -> Error(Nil)
      }
    [tag, sources, before, after] ->
      decode_pending_receipt(tag, sources, before, after)
    _ -> Error(Nil)
  }
}

fn decode_pending_receipt(
  tag: Dynamic,
  sources: Dynamic,
  before: Dynamic,
  after: Dynamic,
) -> Result(#(List(Dynamic), fn(List(#(BitArray, BitArray))) -> Receipt), Nil) {
  case
    tag_name(tag),
    list_of(sources),
    term_codec.binary(before),
    term_codec.binary(after)
  {
    Ok("pending"), Ok(sources), Ok(before), Ok(after) -> {
      // A payload memory could not read back as text is refused, so
      // recovery never replaces a readable file with it.
      use <- bool.guard(
        when: bit_array.byte_size(before) > max_file
          || bit_array.byte_size(after) > max_file
          || !bit_array.is_utf8(before)
          || !bit_array.is_utf8(after),
        return: Error(Nil),
      )
      Ok(#(sources, fn(sources) { Pending(sources, before, after) }))
    }
    _, _, _, _ -> Error(Nil)
  }
}

fn tag_name(tag: Dynamic) -> Result(String, Nil) {
  decode.run(tag, atom.decoder())
  |> result.map(atom.to_string)
  |> result.replace_error(Nil)
}

fn list_of(value: Dynamic) -> Result(List(Dynamic), Nil) {
  decode.run(value, decode.list(decode.dynamic)) |> result.replace_error(Nil)
}

/// One `{Key, Digest}` pair of binaries.
fn source(value: Dynamic) -> Result(#(BitArray, BitArray), Nil) {
  case term_codec.tuple(value) {
    Ok([key, digest]) ->
      case term_codec.binary(key), term_codec.binary(digest) {
        Ok(key), Ok(digest) -> Ok(#(key, digest))
        _, _ -> Error(Nil)
      }
    _ -> Error(Nil)
  }
}
