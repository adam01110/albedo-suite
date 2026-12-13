import albedo/composition/prompt_docs
import albedo/kernel/base as python
import albedo_ext_agents/extension as agents
import albedo_ext_browser/extension as browser
import albedo_ext_files/extension as files
import albedo_ext_mail/extension as mail
import albedo_ext_memory/extension as memory
import albedo_ext_paperclips/extension as paperclips
import albedo_ext_remote/extension as remote
import albedo_ext_run/extension as run
import albedo_ext_schedule/extension as schedule
import albedo_sdk/extension
import albedo_sdk/host
import gleam/dynamic/decode
import gleam/int
import gleam/io
import gleam/json
import gleam/list
import gleam/string

fn item(name: String, text: String) -> extension.Prepared {
  extension.Prepared(
    name,
    extension.Managed(..extension.empty(), instructions: text),
  )
}

pub fn main() -> Nil {
  overrides_match_upstream()
  let actual =
    [
      python.contribution(),
      agents.extension(),
      remote.extension(),
      browser.extension(),
      mail.extension(),
      schedule.extension(),
      paperclips.extension(),
    ]
    |> list.flat_map(fn(ext) {
      list.map(extension.declared(ext), fn(value) {
        extension.Prepared(ext.name, value)
      })
    })
  let before =
    actual
    |> list.map(fn(item) { item.value.instructions })
    |> string.join("\n")
    |> string.code_unit_size
  let after = actual |> prompt_docs.instructions |> string.code_unit_size
  assert after < before
  io.println(
    "Optional reference bytes: "
    <> int.to_string(before)
    <> " -> "
    <> int.to_string(after),
  )

  let original = string.repeat("FULL_AGENTS_REFERENCE ", 100)
  let items = [
    item("python", "core rules"),
    item("agents", original),
    item("custom", "custom instructions"),
  ]
  assert prompt_docs.available(items)
  let compact = prompt_docs.instructions(items)
  assert string.contains(compact, "core rules")
  assert string.contains(compact, "custom instructions")
  assert string.contains(compact, "api_docs.read")
  assert !string.contains(compact, original)
  assert compact
    == prompt_docs.instructions(
      list.append(items, [
        item("custom-shared", "custom instructions"),
      ]),
    )

  // The route reads no host context.
  let context = unused_context(Nil)
  let #(_, call) = prompt_docs.route(items)
  let assert Ok(args) =
    json.parse("\"invalid native arguments\"", decode.dynamic)
  // Host arguments are native decoded maps, not JSON text.
  let assert Ok(native) =
    json.parse(
      json.to_string(json.object([#("topic", json.string("agents"))])),
      decode.dynamic,
    )
  let assert Ok(full) = call(context, "api_docs.read", native)
  assert json.to_string(full) == json.to_string(json.string(original))
  let assert Ok(topics) = call(context, "api_docs.catalog", args)
  assert json.to_string(topics) == "[\"python\",\"agents\",\"custom\"]"
  let assert Error(#("invalid", _)) = call(context, "api_docs.read", args)
  let assert Ok(missing) =
    json.parse("{\"topic\":\"disabled\"}", decode.dynamic)
  let assert Error(#("unavailable", _)) =
    call(context, "api_docs.read", missing)
  let assert Error(#("invalid", _)) = call(context, "api_docs.unknown", args)

  // Nothing compacted leaves nothing to retrieve, so no binding is added.
  assert !prompt_docs.available([
    item("python", "core rules"),
    item("custom", "custom instructions"),
  ])
  let without_python = [item("agents", original)]
  assert !prompt_docs.available(without_python)
  assert prompt_docs.instructions(without_python) == original
  list.each(["api_docs", "albedo_plugins.api_docs"], fn(module) {
    let collision =
      extension.Prepared(
        "custom",
        extension.Managed(..extension.empty(), python_modules: [module]),
      )
    let conflicted = list.append(items, [collision])
    assert !prompt_docs.available(conflicted)
    assert string.contains(prompt_docs.instructions(conflicted), original)
  })
  let collision =
    extension.Prepared(
      "custom",
      extension.Managed(..extension.empty(), routes: [prompt_docs.route(items)]),
    )
  assert !prompt_docs.available(list.append(items, [collision]))
  io.println(
    "Prompt docs: projection, exact retrieval, stable prefix, disabled and collision cases passed",
  )
}

@external(erlang, "gleam_stdlib", "identity")
fn unused_context(value: Nil) -> host.Context

/// Each suite override names text upstream's extension still declares, and
/// the composed instructions carry the suite's wording instead.
fn overrides_match_upstream() -> Nil {
  let declared =
    [files.extension(), memory.extension(), run.extension()]
    |> list.flat_map(fn(ext) {
      list.map(extension.declared(ext), fn(value) {
        extension.Prepared(ext.name, value)
      })
    })
  list.each(prompt_docs.overrides, fn(entry) {
    let #(name, upstream, suite) = entry
    let assert Ok(found) =
      list.find(declared, fn(item) {
        item.extension == name
        && string.contains(item.value.instructions, upstream)
      })
      as {
        "upstream rewrote the " <> name <> " instructions; merge the override"
      }
    assert string.contains(prompt_docs.instructions([found]), suite)
  })
}
