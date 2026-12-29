//// The agents sidebar glance: a parent's open children in creation order,
//// active while mid-turn and plain while idle; closed children, other
//// sessions' children and the parent itself stay out.

import albedo/records/storage/sessions/family as core_family
import albedo/workspace/worktree
import albedo_ext_agents
import albedo_ext_agents/sidebar
import albedo_sdk/extension
import albedo_sdk/page
import albedo_sdk/session_info
import albedo_sdk/store
import albedo_sqlite
import gleam/io
import gleam/list
import proptest
import sqlight

pub fn main() -> Nil {
  let ledger = proptest.daemon_ledger(":memory:")
  let assert Ok(_) = core_family.initialise(ledger)
  proptest.create_session(
    ledger,
    "lead",
    "provider",
    "model",
    session_info.Model,
  )
  proptest.create_session(
    ledger,
    "other",
    "provider",
    "model",
    session_info.Idle,
  )
  proptest.create_session(
    ledger,
    "scout",
    "provider",
    "model",
    session_info.Tool,
  )
  proptest.create_session(
    ledger,
    "coder",
    "provider",
    "model",
    session_info.Idle,
  )
  proptest.create_session(
    ledger,
    "done",
    "provider",
    "model",
    session_info.Idle,
  )
  proptest.create_session(
    ledger,
    "stray",
    "provider",
    "model",
    session_info.Model,
  )
  proptest.create_session(
    ledger,
    "stopped",
    "provider",
    "model",
    session_info.Interrupted,
  )
  child(ledger, "scout", "lead", 1, False)
  child(ledger, "coder", "lead", 2, False)
  child(ledger, "done", "lead", 3, True)
  child(ledger, "stopped", "lead", 4, False)
  child(ledger, "stray", "other", 5, False)

  let agents = albedo_ext_agents.extension()
  let assert [read] =
    list.filter_map(agents.plugins, fn(plugin) {
      case plugin {
        extension.GlancePlugin(read, _) -> Ok(read)
        _ -> Error(Nil)
      }
    })
  let glance = fn(session) {
    read(extension.Sidebar(
      session:,
      workspace: "/work",
      origins: worktree.origins(),
      storage: extension.session_storage_of(agents, ledger, session),
    ))
  }
  let assert Ok(page.Glance("agents", rows)) = glance("lead")
  assert rows
    == [
      page.Row("scout", "scout", "working", page.Active, ""),
      page.Row("coder", "coder", "idle", page.Plain, ""),
      page.Row("stopped", "stopped", "idle", page.Plain, ""),
    ]
  let assert Ok(page.Glance("agents", [])) = glance("scout")
  assert sidebar.resource_url("lead", "/work") == "/sessions/lead"
  assert store.close(ledger) == Ok(Nil)
  io.println(
    "Agents glance: open children in order, working and idle tones, closed and foreign children omitted passed",
  )
}

fn child(
  ledger: store.Store,
  id: String,
  parent: String,
  created_at: Int,
  closed: Bool,
) -> Nil {
  let closed_at = case closed {
    True -> sqlight.int(created_at)
    False -> sqlight.null()
  }
  let assert Ok(_) =
    store.writing(ledger, fn(db) {
      albedo_sqlite.run(
        "INSERT INTO session_family(session,parent,name,depth,created_at,closed_at) VALUES(?,?,?,1,?,?)",
        on: db,
        with: [
          sqlight.text(id),
          sqlight.text(parent),
          sqlight.text(id),
          sqlight.int(created_at),
          closed_at,
        ],
      )
    })
  Nil
}
