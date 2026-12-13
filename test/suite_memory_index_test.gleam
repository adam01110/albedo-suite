//// The memory startup block is a bounded topic index of own and linked
//// notes, while reads and search keep every full note.

import albedo_ext_memory/files
import gleam/int
import gleam/io
import gleam/list
import gleam/string
import proptest

pub fn main() -> Nil {
  let home = proptest.scratch_home("albedo-suite-memory")
  proptest.putenv("ALBEDO_HOME", home)
  let own = "/workspace/own"
  let linked = "host:/workspace/linked"
  let topics =
    proptest.range(0, 19)
    |> list.map(fn(i) {
      "Topic " <> int.to_string(i) <> "\nBody " <> int.to_string(i)
    })
    |> string.join("\n\n")
  let original =
    "Old hidden constraint\n" <> string.repeat("秘密 ", 3000) <> "\n\n" <> topics
  assert files.load([]) == Ok("")
  assert files.load([own]) == Ok("")
  let assert Ok(_) = files.save(own, original)
  let assert Ok(_) = files.save(linked, "Linked constraint\nLINKED_FULL_BODY")
  let assert Ok(index) = files.load([own, linked])
  assert string.length(index) < 2200
  assert !string.contains(index, "Old hidden constraint")
  assert !string.contains(index, "LINKED_FULL_BODY")
  assert string.contains(index, "Topic 19")
  assert !string.contains(index, "Topic 7\n")
  assert string.contains(index, "\n## " <> linked)
  assert string.contains(index, "- Linked constraint")
  assert files.linked([linked])
    |> string.contains("- Linked constraint")
  assert files.read(own) == Ok(original)
  proptest.remove_tree(home)
  io.println(
    "Memory index: "
    <> int.to_string(string.code_unit_size(index))
    <> " index bytes for "
    <> int.to_string(string.code_unit_size(original))
    <> " note bytes; full reads passed",
  )
}
