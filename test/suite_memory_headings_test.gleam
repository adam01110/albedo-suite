//// Every workspace with notes stays named in the startup topic index, even
//// when an earlier section spends the whole shared topic budget: an agent has
//// to know which workspaces its search covers.

import albedo_ext_memory/files
import gleam/int
import gleam/io
import gleam/list
import gleam/string
import proptest

pub fn main() -> Nil {
  let home = proptest.scratch_home("albedo-suite-memory-headings")
  proptest.putenv("ALBEDO_HOME", home)
  let own = "/workspace/own"
  let linked_a = "host:/workspace/linked-a"
  let linked_b = "host:/workspace/linked-b"
  // Twelve topics at the 120-character limit leave 124 characters of the
  // budget, which the first linked workspace spends before its topics end.
  let saturated =
    proptest.range(1, 12)
    |> list.map(fn(index) {
      "Saturated topic "
      <> int.to_string(index)
      <> " "
      <> string.repeat("x", 110)
    })
    |> string.join("\n\n")
  let filled =
    proptest.range(1, 12)
    |> list.map(fn(index) { "Linked topic " <> int.to_string(index) })
    |> string.join("\n\n")
  let assert Ok(_) = files.save(own, saturated)
  let assert Ok(_) = files.save(linked_a, filled)
  let assert Ok(_) = files.save(linked_b, "Second linked constraint")
  let assert Ok(index) = files.load([own, linked_a, linked_b])
  assert string.contains(index, "[more topics omitted")
  assert string.contains(index, "\n## " <> own)
  assert string.contains(index, "\n## " <> linked_a)
  assert string.contains(index, "\n## " <> linked_b)
  proptest.remove_tree(home)
  io.println(
    "Memory headings: "
    <> int.to_string(string.code_unit_size(index))
    <> " index bytes naming own and "
    <> int.to_string(list.length([linked_a, linked_b]))
    <> " linked workspaces under a spent topic budget",
  )
}
