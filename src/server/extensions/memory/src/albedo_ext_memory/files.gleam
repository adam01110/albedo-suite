//// Project memory on the daemon's disk: one directory per workspace under
//// $ALBEDO_HOME/memories, `memory.md` plus `journal/<date>.md`. The kernel
//// reaches it through the memory host route wherever the kernel runs, so a
//// remote session's memory lives here too. Writes to one workspace are
//// serialized through a lock on its directory. Reads span a workspace's link group.
//// See README.md for snapshot transfer, receipts, and recovery.

import albedo_bytes/digest
import albedo_bytes/ids
import albedo_bytes/scalars
import albedo_bytes/term_codec
import albedo_clock
import albedo_file
import albedo_file/info as file_info
import albedo_sdk/settings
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

/// Hashed directories live under `memories/.v2`. A legacy slug holds only
/// ASCII letters, digits, and `-`, so no legacy directory is `.v2` or inside
/// it, and no workspace's legacy directory is another's hashed one. No slug
/// starts with `.`, so the legacy lock keys `holding_legacy` names under
/// `.v2` are never a hashed directory's.
fn hashed_root(workspace: String) -> String {
  join([settings.home(), "memories", ".v2", slug(workspace)])
}

/// The directory `workspace` writes to, for tests that look at its files.
@internal
pub fn directory(workspace: String) -> String {
  hashed_root(workspace)
}

fn legacy_root(workspace: String) -> String {
  join([settings.home(), "memories", legacy_slug(workspace)])
}

fn root(workspace: String) -> String {
  hashed_root(workspace)
}

/// Runs `run` on the directory reads of `workspace` use, under its workspace
/// lock: the hashed directory, or the legacy one while the hashed one is
/// missing. Workspaces whose legacy slugs collide share that legacy
/// directory, so `run` then also holds the legacy directory's lock, which
/// orders its import recovery against another workspace's adoption copy.
/// Locks are taken hashed first, then legacy, and never the other way.
///
/// A legacy directory whose `journal` or `.transfers` is a link is refused,
/// as adoption refuses it: through a link to another memory directory's
/// journal, recovery here would finish that directory's imports under this
/// directory's lock, racing its own adoption copy.
fn reading(
  workspace: String,
  run: fn(String) -> Result(a, String),
) -> Result(a, String) {
  let hashed = hashed_root(workspace)
  with_lock(hashed, fn() {
    case info(hashed) {
      Missing ->
        case legacy_directory(workspace) {
          Ok(Some(legacy)) ->
            holding_legacy(legacy, fn() {
              use _ <- result.try(legacy_subdirectory(legacy, "journal"))
              use _ <- result.try(legacy_subdirectory(legacy, ".transfers"))
              run(legacy)
            })
          Ok(None) -> run(hashed)
          Error(reason) -> Error(reason)
        }
      Found(..) | InfoFailed(_) -> run(hashed)
    }
  })
}

/// Runs `run` holding the lock of the legacy directory `legacy`, keyed by
/// what it is rather than how it is spelled: two slugs can name one legacy
/// directory, such as `Foo_Bar` and `foo-bar` on a case-insensitive file
/// system or a link to it, and both must wait for the same lock. The
/// directory is looked at again once the lock is held, and a directory
/// replaced while this waited is refused rather than used under another
/// directory's lock.
@internal
pub fn holding_legacy(
  legacy: String,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  holding_legacy_racing(legacy, fn() { Nil }, run)
}

/// `holding_legacy` with `before_lock` run between reading the directory's
/// identity and taking its lock, so a test can replace it in that window.
@internal
pub fn holding_legacy_racing(
  legacy: String,
  before_lock: fn() -> Nil,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  use identity <- result.try(directory_identity(legacy))
  before_lock()
  with_lock(
    join([settings.home(), "memories", ".v2", ".legacy-" <> identity]),
    fn() {
      case directory_identity(legacy) {
        Ok(current) if current == identity -> run()
        Ok(_) | Error(_) ->
          Error("legacy memory directory changed while waiting for its lock")
      }
    },
  )
}

fn directory_identity(directory: String) -> Result(String, String) {
  case file_info.read(directory) {
    Ok(found) ->
      Ok(
        int.to_string(found.major_device)
        <> "-"
        <> int.to_string(found.minor_device)
        <> "-"
        <> int.to_string(found.inode),
      )
    Error(error) -> Error(albedo_file.describe(file_info.reason(error)))
  }
}

/// The legacy directory `workspace` falls back to, if it has one. It may be
/// a link, but only to another legacy directory directly under `memories`:
/// a link into `.v2` would let fallback recovery race writes to a hashed
/// directory under a different lock, and a link elsewhere would adopt
/// files that are not this home's memory. Such a link is refused.
fn legacy_directory(workspace: String) -> Result(Option(String), String) {
  use <- bool.guard(!legacy_name(legacy_slug(workspace)), Ok(None))
  let dir = legacy_root(workspace)
  case file_info.read_link(dir) {
    Error(file_info.Missing) -> Ok(None)
    Error(file_info.Unreadable(reason)) -> Error(albedo_file.describe(reason))
    Ok(found) ->
      case found.kind {
        file_info.Directory -> Ok(Some(dir))
        file_info.Symlink -> legacy_alias(dir)
        _ -> Ok(None)
      }
  }
}

/// `link`, when the legacy directory it names is a directory, not a link,
/// directly under `memories`, whose name is a legacy slug: never `.v2` or a
/// directory memory did not name.
fn legacy_alias(link: String) -> Result(Option(String), String) {
  let refused = "legacy memory directory links outside the legacy directories"
  let memories = albedo_file.canonicalize(join([settings.home(), "memories"]))
  case memories, albedo_file.canonicalize(link) {
    Ok(memories), Ok(target) -> {
      let name = albedo_file.basename(target)
      let directory = case file_info.read_link(target) {
        Ok(found) -> found.kind == file_info.Directory
        Error(_) -> False
      }
      case
        albedo_file.dirname(target) == memories
        && legacy_name(name)
        && directory
      {
        // The link's own spelling is kept: the legacy lock is keyed by the
        // directory's identity, which every spelling shares.
        True -> Ok(Some(link))
        False -> Error(refused)
      }
    }
    _, _ -> Error(refused)
  }
}

/// Directory name under `memories/.v2/` for `workspace`: up to 180 ASCII
/// characters from its legacy slug followed by `-` and the first 16
/// lowercase hex characters of its SHA-256 digest.
///
/// The workspace is hashed exactly as the daemon keys it, which keeps a local
/// path verbatim (`location.parse`). Folding `..` or separators lexically
/// could merge distinct directories: `/ws/link/../project` is not
/// `/ws/project` when `link` is a symbolic link elsewhere. Two spellings of
/// one directory therefore keep separate memories, as sessions keep them
/// separate.
@internal
pub fn slug(workspace: String) -> String {
  let short_hash =
    digest.sha256(<<workspace:utf8>>)
    |> digest.hex
    |> scalars.take(16)
    |> string.lowercase
  let prefix = scalars.take(legacy_slug(workspace), 180)
  case prefix {
    "" -> "workspace-" <> short_hash
    _ -> prefix <> "-" <> short_hash
  }
}

/// Whether `name` can be a legacy directory's: a nonempty legacy slug of at
/// most 255 bytes, which no hidden name such as `.v2` is.
fn legacy_name(name: String) -> Bool {
  name != ""
  && string.code_unit_size(name) <= 255
  && bytes_all(<<name:utf8>>, fn(byte) {
    { byte >= 0x30 && byte <= 0x39 }
    || { byte >= 0x41 && byte <= 0x5a }
    || { byte >= 0x61 && byte <= 0x7a }
    || byte == 0x2d
  })
}

/// Every character other than an ASCII letter or digit becomes `-`.
fn legacy_slug(workspace: String) -> String {
  workspace
  |> string.to_utf_codepoints
  |> list.map(fn(codepoint) {
    case string.utf_codepoint_to_int(codepoint) {
      c if c >= 0x30 && c <= 0x39 -> string.from_utf_codepoints([codepoint])
      c if c >= 0x41 && c <= 0x5a -> string.from_utf_codepoints([codepoint])
      c if c >= 0x61 && c <= 0x7a -> string.from_utf_codepoints([codepoint])
      _ -> "-"
    }
  })
  |> string.concat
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

pub fn read(workspace: String) -> Result(String, String) {
  use dir <- reading(workspace)
  let path = join([dir, "memory.md"])
  use _ <- result.try(recover_import(path))
  text(path)
}

/// Replaces the curated memory atomically.
pub fn save(workspace: String, text: String) -> Result(String, String) {
  use <- bool.guard(
    when: string.code_unit_size(text) > max_file,
    return: Error("memory.md cannot exceed 1 MiB"),
  )
  let path = join([root(workspace), "memory.md"])
  locked(workspace, fn() {
    use _ <- result.try(recover_import(path))
    write_atomically(path, <<text:utf8>>)
  })
}

pub fn append(workspace: String, note: String) -> Result(String, String) {
  append_with_fallback(
    workspace,
    "memory.md",
    "memory.md cannot exceed 1 MiB",
    fn(path) {
      use before <- result.map(text(path))
      string.code_unit_size(before)
    },
    note,
  )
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
    join(["journal", day <> ".md"]),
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
  let path = join([root(workspace), relative])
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

/// Before the first write to a workspace whose hashed directory is missing,
/// copies its legacy directory's memory, journal, receipts, and transfer
/// manifests into a fresh directory and renames that into place, so the
/// hashed directory either holds every legacy file or does not exist. The
/// legacy directory stays untouched for an older daemon to read. The copy
/// holds the legacy directory's lock, so another workspace sharing it cannot
/// finish an import there between copying `memory.md` and its receipt.
///
/// Only the files `adopted_files` names are copied, each looked up by the
/// name readers use, read within its bound through `albedo_file.read_within`,
/// and each `.imports` receipt is decoded before it is copied; the copy
/// writes the bytes that were checked. Such a file that is a link, not a
/// regular file, too large, or a receipt that does not decode refuses the
/// adoption and so the write, leaving the legacy directory as it was; reads
/// keep falling back to it. Anything else in the legacy directory is left
/// behind.
///
/// The staging directory is created exclusively, after removing stages an
/// interrupted adoption of this workspace left behind; the workspace lock
/// is held, so none of them is in use. Each copied file and directory is
/// synced before the rename, and `.v2` after it, so a host crash cannot
/// leave a hashed directory that hides legacy files it lacks.
fn adopt_legacy(workspace: String) -> Result(Nil, String) {
  let hashed = hashed_root(workspace)
  case info(hashed) {
    Missing -> {
      use found <- result.try(legacy_directory(workspace))
      case found {
        None -> Ok(Nil)
        Some(legacy) -> adopt_from(hashed, legacy)
      }
    }
    _ -> Ok(Nil)
  }
}

fn adopt_from(hashed: String, legacy: String) -> Result(Nil, String) {
  let parent = albedo_file.dirname(hashed)
  let prefix = albedo_file.basename(hashed) <> ".adopting-"
  use _ <- result.try(ensure_path(parent))
  use _ <- result.try(discard_stages(parent, prefix))
  let staging = join([parent, prefix <> ids.random_hex(8)])
  use _ <- result.try(
    albedo_file.make_directory(staging)
    |> result.map_error(fn(error) { albedo_file.describe(error.reason) }),
  )
  let subdirectories = [
    join([staging, "journal"]),
    join([staging, ".transfers"]),
  ]
  let copied = {
    use <- holding_legacy(legacy)
    use files <- result.try(adopted_files(legacy))
    use _ <- result.try(
      list.try_each(subdirectories, fn(directory) {
        albedo_file.make_directory(directory)
        |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
      }),
    )
    use _ <- result.try(
      list.try_each(files, fn(file) {
        copy_entry(legacy, file.0, file.1, staging)
      }),
    )
    use _ <- result.try(list.try_each(subdirectories, sync_directory))
    use _ <- result.try(sync_directory(staging))
    use _ <- result.try(
      albedo_file.move(staging, hashed)
      |> result.map_error(fn(error) { albedo_file.describe(error.reason) }),
    )
    sync_directory(parent)
  }
  case copied {
    Ok(Nil) -> Ok(Nil)
    Error(reason) -> {
      let _deleted = albedo_file.delete_tree(staging)
      Error(reason)
    }
  }
}

/// Removes the stages earlier adoptions of one workspace left in `parent`.
fn discard_stages(parent: String, prefix: String) -> Result(Nil, String) {
  case list_dir(parent) {
    Error(ListError(_, reason)) -> Error(reason)
    Ok(names) ->
      names
      |> list.filter(string.starts_with(_, prefix))
      |> list.try_each(fn(name) {
        albedo_file.delete_tree(join([parent, name]))
        |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
      })
  }
}

/// A legacy file adoption copies.
type Entry {
  /// `memory.md` or a journal day, at most `max_file`.
  Payload
  /// An `.imports` receipt, at most `max_receipt` and decodable.
  ImportReceipt
  /// A `.transfers` manifest: one SHA-256 digest.
  Manifest
}

/// The files adoption copies from `legacy`, by the relative names memory
/// reads them under: each file `payloads` finds and its `.imports` receipt,
/// and each transfer manifest. Each is then looked up by that name, as a
/// reader looks it up, rather than matched against a directory listing, and
/// copied under that name. A file system that folds case hands a lookup of
/// `memory.md` a file listed as `MEMORY.MD`; a reader reads it, so adoption
/// copies it too, as `memory.md`.
///
/// Journal days and manifests are found by listing their directories. A day
/// counts when a listed name is `<date>.md` or `<date>.md.imports` exactly,
/// as reads find days, so a day listed only as `<date>.MD` is neither read
/// nor adopted. A manifest is looked up under its lowercase name, the name
/// imports look it up by.
fn adopted_files(legacy: String) -> Result(List(#(String, Entry)), String) {
  use journal <- result.try(legacy_listing(legacy, "journal"))
  use transfers <- result.try(legacy_listing(legacy, ".transfers"))
  let files =
    payloads(journal)
    |> list.flat_map(fn(file) {
      [#(file, Payload), #(file <> ".imports", ImportReceipt)]
    })
  let manifests =
    transfers
    |> list.filter_map(manifest_name)
    |> list.unique
    |> list.map(fn(name) { #(".transfers/" <> name, Manifest) })
  Ok(list.append(files, manifests))
}

/// The lowercase name a `.transfers` entry is looked up under, when it is a
/// SHA-256 digest in hex.
fn manifest_name(name: String) -> Result(String, Nil) {
  let lower = string.lowercase(name)
  case string.code_unit_size(lower) == 64 && is_lower_hex(lower) {
    True -> Ok(lower)
    False -> Error(Nil)
  }
}

fn is_lower_hex(text: String) -> Bool {
  <<text:utf8>>
  |> bytes_all(fn(byte) {
    { byte >= 0x30 && byte <= 0x39 } || { byte >= 0x61 && byte <= 0x66 }
  })
}

fn bytes_all(bytes: BitArray, check: fn(Int) -> Bool) -> Bool {
  case bytes {
    <<byte, rest:bytes>> -> check(byte) && bytes_all(rest, check)
    _ -> True
  }
}

/// Whether the subdirectory `relative` of the legacy directory `legacy` is
/// present. When it is, it must be a directory, not a link: through a link
/// to another memory directory, reads would recover and adoption would copy
/// that directory's files under this one's lock.
fn legacy_subdirectory(
  legacy: String,
  relative: String,
) -> Result(Bool, String) {
  case file_info.read_link(join([legacy, relative])) {
    Error(file_info.Missing) -> Ok(False)
    Ok(found) if found.kind == file_info.Directory -> Ok(True)
    Ok(_) -> Error("legacy memory " <> relative <> " is not a directory")
    Error(file_info.Unreadable(reason)) -> Error(albedo_file.describe(reason))
  }
}

/// The names in the subdirectory `relative` of `legacy`, none when it is
/// missing.
fn legacy_listing(
  legacy: String,
  relative: String,
) -> Result(List(String), String) {
  use present <- result.try(legacy_subdirectory(legacy, relative))
  use <- bool.guard(!present, Ok([]))
  case list_dir(join([legacy, relative])) {
    Ok(names) -> Ok(names)
    Error(ListError(True, _)) -> Ok([])
    Error(ListError(False, reason)) -> Error(reason)
  }
}

/// Copies the legacy file `relative`, looked up by that name, to the same
/// name under `staging`, synced. A missing file is skipped.
fn copy_entry(
  from: String,
  relative: String,
  entry: Entry,
  staging: String,
) -> Result(Nil, String) {
  let refused = fn(why) { "legacy memory " <> relative <> " " <> why }
  let limit = case entry {
    Payload -> max_file
    ImportReceipt -> max_receipt
    Manifest -> 32
  }
  case file_info.read_link(join([from, relative])) {
    Error(file_info.Missing) -> Ok(Nil)
    Error(file_info.Unreadable(reason)) -> Error(albedo_file.describe(reason))
    Ok(found) if found.kind == file_info.Regular -> {
      use bytes <- result.try(
        case albedo_file.read_within(from, relative, limit) {
          Ok(bytes) -> Ok(bytes)
          Error(albedo_file.TooLarge) if entry == ImportReceipt ->
            Error(receipt_too_large)
          Error(albedo_file.TooLarge) -> Error(refused("is too large"))
          Error(albedo_file.Unreadable(reason)) ->
            Error(albedo_file.describe(reason))
          Error(_) -> Error(refused("is not a regular file"))
        },
      )
      use _ <- result.try(case entry {
        ImportReceipt -> decode_receipt(bytes) |> result.replace(Nil)
        Payload | Manifest -> Ok(Nil)
      })
      albedo_file.replace(
        join([staging, relative]),
        bytes,
        sync: True,
        mode: None,
      )
      |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
    }
    Ok(_) -> Error(refused("is not a regular file"))
  }
}

fn sync_directory(directory: String) -> Result(Nil, String) {
  albedo_file.sync_directory(directory)
  |> result.map_error(fn(failed) { albedo_file.describe(failed.error.reason) })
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
  with_lock(root_dir, fn() {
    use _ <- result.try(adopt_legacy(workspace))
    use _ <- result.try(ensure_path(join([root_dir, "journal"])))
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
        use dir <- reading(workspace)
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
      let path = join([root, relative])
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
  reading(workspace, fn(dir) {
    case list_dir(join([dir, "journal"])) {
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
      let path = join([dir, relative])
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
  let path = join([root, ".transfers", key])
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
        import_file(join([root, relative]), key, heading, <<text:utf8>>),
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

/// The parts joined as one path, each later part under the one before.
fn join(parts: List(String)) -> String {
  case parts {
    [] -> ""
    [first, ..rest] -> list.fold(rest, first, albedo_file.join)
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

fn ensure_path(dir: String) -> Result(Nil, String) {
  albedo_file.ensure_directory(dir)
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
  case list_dir(join([dir, "journal"])) {
    Ok(names) -> names
    Error(_) -> []
  }
}

/// Serializes cooperating callers on one workspace root within the daemon.
/// The lock waits for its turn, so it is never refused; a caller's exit
/// releases it.
fn with_lock(
  root: String,
  run: fn() -> Result(a, String),
) -> Result(a, String) {
  albedo_file.with_lock(root, albedo_file.Forever, run)
  |> result.replace_error("memory workspace lock unavailable")
  |> result.flatten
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
