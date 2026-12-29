//// Agents for the model: spawn children, look up any session and read its
//// messages, stop and close your own children, and post progress. Talking is
//// `mail.submit`, from the mail extension this one requires. Every permission
//// is checked here against the calling session, which the daemon supplies;
//// python never names itself.

import albedo_bytes/scalars
import albedo_ext_agents/resources
import albedo_ext_agents/service
import albedo_ext_agents/sessions
import albedo_ext_agents/sidebar
import albedo_sdk/capability
import albedo_sdk/extension
import albedo_sdk/family
import albedo_sdk/helper
import albedo_sdk/history as conversation
import albedo_sdk/hook
import albedo_sdk/host
import albedo_sdk/input
import albedo_sdk/kernel
import albedo_sdk/mail
import albedo_sdk/prompt_files as prompt_file_loader
import albedo_sdk/prompts as prompt_values
import albedo_sdk/rpc
import albedo_sdk/service as http_service
import albedo_sdk/session_control as agents
import albedo_sdk/session_identity as identity
import albedo_sdk/session_prompts
import albedo_sdk/sessions as session_facts
import albedo_sdk/storage
import albedo_sdk/worktree.{type Worktrees}
import albedo_wire/transfers as wire
import albedo_wire_router as router
import gleam/bool
import gleam/dict
import gleam/dynamic
import gleam/dynamic/decode
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

const instructions =
  "Agents are sessions you spawn to work in parallel; every call is async. Delegate when a part needs its own context or runs long enough to overlap with other work. A child starts without your context and rereads what you already know, so a quick lookup or edit is cheaper to do yourself. A lead session can keep a few long-lived peers for distinct areas, reusing useful context and starting fresh when context is unrelated; the right set depends on the project. agents.self is your handle (id, name, depth, parent). Call await agents.models() once before choosing an explicit model; every entry is provider/model, your own provider's included, and selecting one routes the child through that provider. Call await agents.models(cyber_access=\"daybreak_blue\") for only models that the currently resolved Codex account of each profile advertises as Blue; unknown account/catalog state raises an error, and the provider can still refuse at request time. Blue children require agents.self.spawn(..., model=\"provider/model\", cyber_access=\"daybreak_blue\"); children without that opt-in are standard. Within the same model tier and family, prefer the one with the newest version number or release date: later versions are generally better, while usually being no more expensive. This doesn't change what tier you pick for a task. If the user asks for a specific model, use that one. Optional effort selects a supported reasoning tier. Pass it when the task or loaded instructions specify a tier; otherwise omit it and let the harness choose rather than guessing from task difficulty. Optional tier picks a service tier such as ultrafast or flex, for the few models that offer one: await agents.models(tiers=True) returns {model: [tier, ...]} for those. A tier can cost more, so pass one only when the user or your task names it; a child never takes yours. Use `prompts.PromptSet(system=..., compaction=prompts.CompactionPolicy(mode=\"augment\", instructions=\"...\"), sources=...)` for reusable values. `prompts.PromptSource(name=..., path=...)` records descriptive provenance, not permissions. `await prompts.load_files(paths)` reads explicitly named UTF-8 files, and `prompts.compose(a, b)` joins prompt text while clearing catalog id/revision in derived provenance. Optional `await personas.list()` and `await personas.load(id)` discover and resolve named catalog entries; the latter returns a PromptSet. Pass a value with prompts= and set assistant_name= separately. Prompts never choose a model or effort. Then child = await agents.self.spawn(task, name=\"scout\", model=<one of models()>, prompts=None, assistant_name=None, effort=None, tier=None, deliverable=None, evidence_bar=None, falsifier=None, verifier=None, cyber_access=None, worktree=False): it returns as soon as the child exists, and its answer arrives later as <mail> and wakes your next turn, so spawn independent children back to back and end your turn (verifier is an optional shell command that must exit 0 before the child can mail its parent or finish; await child.set_verifier(command) replaces it and set_verifier(None) clears it, so drop one that can no longer pass). Talk with await mail.submit(child, text). await agents.self.children() and siblings() return live snapshots (running, closed). During provider backoff running stays True: retry_error gives the reason, retry_attempt the next attempt and retry_at_ms its scheduled start in Unix milliseconds. Otherwise all three are None. running=False means no active turn; a new child may still be waiting for its kernel and have no transcript yet. It does not prove spawn failed; wait for its mail rather than cancelling it on that snapshot. await child.switch(model, tier=None) returns {model: provider/model, pending: bool}; it switches your own child or peer at its next request without stopping its turn, replacing any pending switch, and mails you if late history projection fails. A new model drops the old tier; pass the current model with tier= to change the tier alone, or tier=\"default\" to clear it. await child.cancel() stops its turn, and child.cancel(tree=True) the turns of everything beneath it; await agents.cancel_all(tree=True) stops every child you have, and their descendants, in one call, so use it when the user says to stop the swarm; await child.close() when you are done with it keeps its messages and files and frees its kernel. await agents.get(to) returns a live handle for \"parent\", a family name, or any session id. On any handle, await h.messages(seq=0, offset=0, limit=4000) reads a page of that session's messages from row seq on (content, next_offset) and await h.search_messages(pattern) finds rows by seq: any session may read any other, so you can see what a child or another session did without waiting for mail. await agents.sessions(query=\"\", cwd=None, limit=20, offset=0, open_only=True, top_level_only=False) lists open sessions, most recently active first, as snapshots that also carry cwd, model, last_active, and matches; with a query it keeps sessions whose title or name contains it or whose messages do, and matches holds up to 3 of each one's newest matching rows as {seq, preview} to read with messages(seq=...). cwd keeps one directory. open_only keeps sessions that are not closed, including idle ones; set open_only=False for history. top_level_only keeps sessions with no parent. Both apply before limit and offset. When something is slow, a job looks stuck, or you want to see what you, a child, or another session still have running on this machine, check with await resources.query(query=\"\", process=None, cwd=None, session=None) (e.g. await resources.query() for every session's live processes, await resources.query(\"cargo\"), or await resources.query(session=\"self\")): it returns a record with .processes, .sessions, .cpu_percent, and .memory_bytes, listing each matching live process (each session's kernel, its run jobs, and what they started) with the session id and job_id it belongs to (query matches the process name, command, or session name; process matches the process name or command; cwd filters by directory; session takes \"self\", \"parent\", a session name or id, or an agent handle). await agents.start(task, name, model=None, cwd=None, role=None, effort=None, tier=None, prompts=None, assistant_name=None, worktree=False) starts a root peer you own, and await agents.set_role(text, id=None) labels one; failures raise AgentsError. When a reply to the user names a session you started, link it as [name](session:<id>), one to a list item when there are several: the link opens it and shows whether it is working, and its item is crossed off once it is closed or archived. Only the user deletes agents: if one should go, ask them. Children nest at most 3 deep and 12 open per parent; mail any session by id instead of nesting to reach it. Children share your workspace, so give two children the same files only if one only reads, or pass worktree=True (or a Worktree from worktrees.create() / worktrees.get()) to spawn(...) or start(...) to run the agent's kernel in its own isolated worktree. Every handle's .worktree holds that Worktree, or None. child.close() does not delete a worktree automatically: remove it explicitly with await worktrees.remove(child.worktree.id) once its work is merged."

pub fn extension() -> extension.Extension {
  extension.Extension(
    "agents",
    "Spawn child agents, watch your family, and close children you are done with.",
    ["mail"],
    [
      extension.ServicePlugin(http_service.routes(65_536, service.routes())),
      extension.ToolPlugin(
        extension.ToolContribution(
          ..extension.empty_tool_contribution,
          instructions:,
          python_modules: ["agents", "prompts"],
          routes: [
            #("prompts", fn(context: host.Context, method, args) {
              load_prompt_files(context, method, args)
            }),
            #("agents", fn(context: host.Context, method, args) {
              handle(
                context.storage,
                context.inbox,
                context.worktrees,
                context.session,
                context.progress,
                context.ask_moved,
                context.correspondents,
                context.control,
                context.kernel_resources,
                method,
                args,
              )
            }),
          ],
        ),
      ),
      // The hook is cheap for roots with no requests and keeps prompt context stable.
      extension.ManagedPlugin(prepare),
      // The client lists it under background jobs (albedo-suite).
      extension.GlancePlugin(sidebar.sidebar, sidebar.resource_url),
    ],
    // The family tables are core's: the daemon creates them.
    extension.no_initialise,
    tables: [],
    uses:,
  )
}

/// `host.Context.ask_moved`: the session, the path, and the JSON body.
type AskMoved =
  fn(String, String, String) -> Result(Option(dynamic.Dynamic), String)

fn prepare(
  preparation: extension.Preparation,
) -> Result(extension.Managed, String) {
  let extension.Preparation(
    storage: db,
    letters:,
    session:,
    workspace:,
    worktrees:,
    ..,
  ) = preparation
  let context = case family.get(db, session) {
    Ok(Some(member)) -> doctrine(db, worktrees, member, workspace)
    _ ->
      case family.started_by(db, session) {
        Ok(Some(starter)) ->
          peer_doctrine(db, worktrees, session, starter, workspace)
        _ -> ""
      }
  }
  Ok(
    extension.Managed(
      ..extension.empty(),
      context: context,
      // The hook reads its handle and session from the context it is asked
      // with: a captured handle would be copied with every composition.
      hook: Some(fn(context, event) { answered(letters, context, event) }),
      inner_hook_calls: Some(["mail.submit"]),
    ),
  )
}

fn worktree_note(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  workspace: String,
) -> String {
  case worktrees.for_session(db, session, workspace) {
    Some(wt) ->
      " You are running in isolated "
      <> wt.kind
      <> " worktree \""
      <> wt.name
      <> "\" at "
      <> wt.workspace
      <> " (main repository: "
      <> wt.repo
      <> ")."
    None -> ""
  }
}

fn session_cwd(db: storage.Storage, session: String) -> Result(String, String) {
  use found <- result.try(session_facts.describe(db, [session]))
  case found {
    [row, ..] if row.workspace != "" -> Ok(row.workspace)
    _ -> Error("session workspace is unavailable")
  }
}

fn doctrine(
  db: storage.Storage,
  worktrees: Worktrees,
  member: identity.Member,
  workspace: String,
) -> String {
  "You are child agent \""
  <> member.name
  <> "\" of \""
  <> family.name_of(db, member.parent)
  <> "\", depth "
  <> int.to_string(member.depth)
  <> ". "
  <> child_tool_instructions
  <> worktree_note(db, worktrees, member.session, workspace)
}

pub const child_tool_instructions =
  "Your task arrived as <mail kind=\"task\">. When it is done, send your result with await mail.submit(\"parent\", result) — a short summary, with paths to anything large. To ask your parent a question or request clarification, use await mail.request(\"parent\", question). If a verifier command is set and you are blocked, report it with await mail.submit(\"parent\", blocker, blocker=True). A submission tells your parent the task is finished: do not send progress or an incomplete result that way. If you cannot finish, report it with blocker=True. If your turn ends before you send a reply, you will get one reminder, and if the next turn also ends without a reply, your last message is forwarded to your parent marked unreviewed. For longer work, you can post await agents.progress(\"...\") occasionally; it updates the agents view without interrupting anyone. Mail from other agents is from peers rather than the user."

fn peer_doctrine(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  starter: String,
  workspace: String,
) -> String {
  "You are peer agent \""
  <> family.name_of(db, session)
  <> "\", started by \""
  <> family.name_of(db, starter)
  <> "\" (session "
  <> starter
  <> "). Its tasks arrive as <mail kind=\"request\">. When one is done, answer with await mail.submit(\""
  <> starter
  <> "\", result) — a short summary, with paths to anything large. If your turn ends before you answer, you will get one reminder, and if the next turn also ends without an answer, your last message is forwarded to it marked unreviewed. Mail from other agents is from peers rather than the user."
  <> worktree_note(db, worktrees, session, workspace)
}

/// Keeps a child's turn going when it owes a reply or its parent's verifier
/// gate fails, and refuses `mail.submit` to the parent until the gate passes.
fn answered(
  letters: mail.Letters,
  context: hook.Context,
  event: hook.Event,
) -> hook.Verdict {
  let hook.Context(session:, storage: db, ..) = context
  case event {
    hook.Calling(call) if call.name == "mail.submit" ->
      check_submit_verifier(db, session, call)
    hook.Stopping(held:, quieted:, awaiting:, ..) ->
      check_stopping(letters, db, session, held, quieted, awaiting)
    _ -> hook.proceed
  }
}

fn check_submit_verifier(
  db: storage.Storage,
  session: String,
  call: hook.Call,
) -> hook.Verdict {
  let decoder = {
    use to <- decode.field("to", decode.string)
    use blocker <- decode.optional_field("blocker", False, decode.bool)
    decode.success(#(to, blocker))
  }
  case
    decode.run(
      json.parse(call.arguments, decode.dynamic)
        |> result.unwrap(dynamic.nil()),
      decoder,
    )
  {
    Ok(#(to, False)) ->
      case family.resolve(db, session, to), family.get(db, session) {
        Ok(address), Ok(Some(member)) if address.session == member.parent ->
          verify_submit_verdict(db, session)
        _, _ -> hook.proceed
      }
    _ -> hook.proceed
  }
}

fn verify_submit_verdict(db: storage.Storage, session: String) -> hook.Verdict {
  case verify_child(db, session) {
    Ok(Nil) -> hook.proceed
    Error(detail) ->
      hook.Verdict(
        ..hook.proceed,
        block: Some(
          detail
          <> "\n\nYou cannot submit task completion while the verifier is failing. Fix the failure, ask a question with await mail.request(\"parent\", <question>), or report a blocker with await mail.submit(\"parent\", <blocker>, blocker=True).",
        ),
      )
  }
}

fn check_stopping(
  letters: mail.Letters,
  db: storage.Storage,
  session: String,
  held: Int,
  quieted: Bool,
  awaiting: Bool,
) -> hook.Verdict {
  case letters.owed_requesters(db, session) {
    Ok([_, ..] as requesters) -> {
      let member = family.get(db, session)
      let parent = case member {
        Ok(Some(member)) -> Some(member.parent)
        _ -> None
      }
      case requesters, member {
        [only], Ok(Some(member)) if member.parent == only ->
          check_parent_stop(db, session, held, awaiting)
        _, _ if awaiting || quieted || held > 0 -> hook.proceed
        _, _ -> check_peer_stop(letters, db, session, parent, requesters)
      }
    }
    _ -> hook.proceed
  }
}

fn check_parent_stop(
  db: storage.Storage,
  session: String,
  held: Int,
  awaiting: Bool,
) -> hook.Verdict {
  use <- bool.guard(when: awaiting, return: hook.proceed)
  case verify_child(db, session) {
    Error(detail) ->
      hook.Verdict(
        ..hook.proceed,
        block: Some(
          detail
          <> "\n\nFix the failure so the verifier exits 0, then send your result with await mail.submit(\"parent\", result).\nIf you need help from your parent, ask with await mail.request(\"parent\", <question>), or report a blocker with await mail.submit(\"parent\", <blocker>, blocker=True).",
        ),
      )
    Ok(Nil) if held < reminders ->
      hook.Verdict(..hook.proceed, block: Some(child_reminder))
    Ok(Nil) -> hook.proceed
  }
}

fn check_peer_stop(
  letters: mail.Letters,
  db: storage.Storage,
  session: String,
  parent: Option(String),
  requesters: List(String),
) -> hook.Verdict {
  let uncrossed =
    list.filter(requesters, fn(requester) {
      Some(requester) == parent
      || letters.crossed(db, session, requester) != Ok(True)
    })
  case uncrossed {
    [] -> hook.proceed
    _ ->
      hook.Verdict(
        ..hook.proceed,
        block: Some(
          "You owe a reply to "
          <> string.join(uncrossed, ", ")
          <> ". Send it with await mail.submit(\"<id>\", result) before you finish.",
        ),
      )
  }
}

/// How many times a child that still owes its parent a reply is kept going
/// before its last words are forwarded as unreviewed. Peers get the same one.
const reminders = 1

/// What a child that stopped without answering is told.
const child_reminder =
  "You have not sent your parent a result. Submit it with await mail.submit(\"parent\", result), report a blocker with blocker=True, or keep working."

fn verify_child(db: storage.Storage, session: String) -> Result(Nil, String) {
  case family.verifier(db, session) {
    Ok(Some(#(cwd, command))) -> run_verifier(cwd, command)
    _ -> Ok(Nil)
  }
}

/// Runs a verifier command in `cwd`, in its own process group, through
/// priv/python/runtime/process/albedo_verifier.py: it passes on exit 0, and otherwise fails
/// with the helper's bounded detail. The helper stops the command after its
/// own 300 s; the wait here only covers a helper that outlives that.
fn run_verifier(cwd: String, command: String) -> Result(Nil, String) {
  let request =
    json.object([#("cwd", json.string(cwd)), #("command", json.string(command))])
    |> json.to_string
  case
    helper.run(
      "runtime/process/albedo_verifier.py",
      "verifier",
      request,
      305_000,
    )
  {
    helper.Exited(0, _) -> Ok(Nil)
    helper.Exited(_, output) -> Error(string.trim(output))
    helper.Overflowed(_) -> Error("verifier helper wrote more than it may")
    helper.StartFailed(reason) -> Error(reason)
    helper.TimedOut -> Error("verifier timed out")
  }
}

fn load_prompt_files(
  _context: host.Context,
  method: String,
  args: dynamic.Dynamic,
) -> Result(json.Json, #(String, String)) {
  case method {
    "prompts.load_files" -> {
      use paths <- result.try(
        rpc.args(
          args,
          ["paths"],
          decode.field("paths", decode.list(decode.string), decode.success),
          #("invalid", "paths must be a list of strings"),
        ),
      )
      prompt_file_loader.load(paths)
      |> result.map(prompt_values.encode)
      |> result.map_error(fn(reason) { #("invalid", reason) })
    }
    _ -> Error(#("not_found", "unknown prompts operation"))
  }
}

fn handle(
  db: storage.Storage,
  inbox: input.Inbox,
  worktrees: Worktrees,
  session: String,
  progress: fn(String) -> Nil,
  ask_moved: AskMoved,
  correspondents: family.Correspondents,
  control: agents.Control,
  kernels: kernel.Resources,
  method: String,
  args: dynamic.Dynamic,
) -> Result(json.Json, #(String, String)) {
  dispatch(
    db,
    inbox,
    worktrees,
    session,
    progress,
    ask_moved,
    correspondents,
    control,
    kernels,
    method,
    args,
  )
  |> result.map_error(fn(message) { #("invalid", message) })
}

fn cyber_arg(args: dynamic.Dynamic) -> Result(Option(String), String) {
  use intent <- result.try(decode_projected(
    args,
    decode.optional_field(
      "cyber_access",
      None,
      decode.optional(decode.string),
      decode.success,
    ),
    "cyber_access must be daybreak_blue or null",
  ))
  case intent {
    None | Some("daybreak_blue") -> Ok(intent)
    Some(_) -> Error("cyber_access must be daybreak_blue or null")
  }
}

type WorktreeRequest {
  NoWorktree
  AutoWorktree
  ExistingWorktree(String)
}

fn prompts_arg(
  args: dynamic.Dynamic,
) -> Result(Option(prompt_values.PromptSet), String) {
  decode_projected(
    args,
    decode.optional_field(
      "prompts",
      None,
      decode.optional(prompt_values.decoder()),
      decode.success,
    ),
    "prompts must be a prompt value or null",
  )
}

fn assistant_name_arg(args: dynamic.Dynamic) -> Result(Option(String), String) {
  use name <- result.try(decode_projected(
    args,
    decode.optional_field(
      "assistant_name",
      None,
      decode.optional(decode.string),
      decode.success,
    ),
    "assistant_name must be a string or null",
  ))
  case name {
    None -> Ok(None)
    Some(value) ->
      case string.trim(value), string.code_unit_size(value) <= 128 {
        "", _ -> Error("assistant_name must not be empty")
        _, False -> Error("assistant_name is at most 128 UTF-8 bytes")
        trimmed, True -> Ok(Some(trimmed))
      }
  }
}

fn worktree_arg(args: dynamic.Dynamic) -> Result(WorktreeRequest, String) {
  let decoder =
    decode.one_of(
      decode.bool
        |> decode.map(fn(on) {
          case on {
            True -> AutoWorktree
            False -> NoWorktree
          }
        }),
      [
        decode.string
        |> decode.then(fn(id) {
          case id {
            "" -> decode.failure(NoWorktree, "Worktree")
            _ -> decode.success(ExistingWorktree(id))
          }
        }),
      ],
    )
  decode_projected(
    args,
    decode.optional_field(
      "worktree",
      NoWorktree,
      decode.optional(decoder) |> decode.map(option.unwrap(_, NoWorktree)),
      decode.success,
    ),
    "worktree must be a Worktree or bool",
  )
}

fn string_arg(args: dynamic.Dynamic, name: String) -> Result(String, String) {
  decode_projected(
    args,
    decode.optional_field(name, "", decode.string, decode.success),
    name <> " must be a string",
  )
}

fn with_worktree(
  db: storage.Storage,
  worktrees: Worktrees,
  args: dynamic.Dynamic,
  name: String,
  caller: String,
  start: fn(String) -> Result(#(a, String), String),
) -> Result(a, String) {
  use request <- result.try(worktree_arg(args))
  use cwd <- result.try(string_arg(args, "cwd"))
  use base <- result.try(case request, cwd {
    NoWorktree, _ -> Ok(cwd)
    _, "" -> session_cwd(db, caller)
    _, cwd -> Ok(cwd)
  })
  use wt <- result.try(case request {
    NoWorktree -> Ok(None)
    AutoWorktree ->
      worktrees.create_for_agent(db, base, name, caller)
      |> result.map(Some)
    ExistingWorktree(id) ->
      worktrees.get(db, base, id)
      |> result.try(fn(wt) {
        case worktrees.running_occupant(db, wt) {
          Some(occupant) ->
            Error(
              "worktree "
              <> wt.id
              <> " already has a running session ("
              <> occupant
              <> ")",
            )
          None -> Ok(Some(wt))
        }
      })
  })
  case start(option.map(wt, fn(w) { w.workspace }) |> option.unwrap(cwd)) {
    Ok(#(value, session)) -> {
      use _ <- result.try(case wt {
        Some(w) -> worktrees.attach_session(db, w.id, session)
        None -> Ok(Nil)
      })
      Ok(value)
    }
    Error(error) -> {
      cleanup_auto_worktree(db, worktrees, base, request, wt)
      Error(error)
    }
  }
}

fn cleanup_auto_worktree(
  db: storage.Storage,
  worktrees: Worktrees,
  base: String,
  request: WorktreeRequest,
  wt: Option(worktree.Worktree),
) -> Nil {
  case request, wt {
    AutoWorktree, Some(worktree) -> {
      use <- bool.guard(
        session_facts.occupied(db, worktree.workspace) != Ok(False),
        Nil,
      )
      let _removed = worktrees.remove(db, base, worktree.id, True)
      Nil
    }
    _, _ -> Nil
  }
}

fn siblings_json(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  session: String,
) -> Result(json.Json, String) {
  case family.get(db, session) {
    Ok(Some(me)) -> {
      use members <- result.try(family.children(db, me.parent))
      members
      |> list.filter(fn(member) { member.session != session })
      |> members_json(db, worktrees, control, _)
    }
    _ -> Ok(json.array([], json.string))
  }
}

fn resolve_resource_owners(
  db: storage.Storage,
  kernels: kernel.Resources,
  session: String,
  to: String,
) -> Result(List(resources.Owner), String) {
  case to {
    "" -> resources.all(db, kernels)
    "self" -> resources.one(db, kernels, session) |> result.map(list.wrap)
    _ -> {
      let id =
        family.resolve(db, session, to)
        |> result.map(fn(address) { address.session })
        |> result.unwrap(to)
      use owner <- result.try(resources.one(db, kernels, id))
      Ok([owner])
    }
  }
}

/// The optional `effort` a tool call asked for, lowercased.
fn requested_effort(args: dynamic.Dynamic) -> Result(Option(String), String) {
  service.optional_text(args, "effort")
  |> result.map(option.map(_, string.lowercase))
}

fn dispatch(
  db: storage.Storage,
  inbox: input.Inbox,
  worktrees: Worktrees,
  session: String,
  progress: fn(String) -> Nil,
  ask_moved: AskMoved,
  correspondents: family.Correspondents,
  control: agents.Control,
  kernels: kernel.Resources,
  method: String,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  case method {
    "agents.self" -> rpc_self(db, worktrees, session, args)
    "agents.models" -> rpc_models(session, control, args)
    "agents.start" -> rpc_start(db, worktrees, session, control, args)
    "agents.spawn" -> rpc_spawn(db, worktrees, session, control, args)
    "agents.get" ->
      rpc_get(db, worktrees, session, correspondents, control, args)
    "agents.children" -> {
      use _ <- result.try(validate_args(args, []))
      use members <- result.try(family.children(db, session))
      members_json(db, worktrees, control, members)
    }
    "agents.siblings" -> {
      use _ <- result.try(validate_args(args, []))
      siblings_json(db, worktrees, control, session)
    }
    "agents.switch" -> {
      use _ <- result.try(validate_args(args, ["id", "model", "tier"]))
      use child <- result.try(own_target(db, session, correspondents, args))
      use <- moved_here(ask_moved, child, "switch", args)
      service.act(db, control, session, child, "switch", args)
    }
    "agents.close" -> {
      use _ <- result.try(validate_args(args, ["id"]))
      use child <- result.try(own_target(db, session, correspondents, args))
      use <- moved_here(ask_moved, child, "close", args)
      service.act(db, control, session, child, "close", args)
    }
    "agents.cancel" -> {
      use _ <- result.try(validate_args(args, ["id", "tree"]))
      use child <- result.try(own_target(db, session, correspondents, args))
      use <- moved_here(ask_moved, child, "cancel", args)
      service.act(db, control, session, child, "cancel", args)
    }
    "agents.cancel_all" -> rpc_cancel_all(db, session, control, args)
    "agents.messages" -> {
      use _ <- result.try(
        validate_args(args, ["id", "seq", "through", "offset", "limit"]),
      )
      use target <- result.try(addressed(db, session, correspondents, args))
      use <- moved_here(ask_moved, target, "messages", args)
      service.act(db, control, session, target, "messages", args)
    }
    "agents.search_messages" -> {
      use _ <- result.try(
        validate_args(args, [
          "id",
          "pattern",
          "limit",
          "offset",
          "after_seq",
          "before_seq",
        ]),
      )
      use target <- result.try(addressed(db, session, correspondents, args))
      use <- moved_here(ask_moved, target, "search_messages", args)
      service.act(db, control, session, target, "search_messages", args)
    }
    "agents.sessions" -> rpc_sessions(db, worktrees, session, control, args)
    "agents.resources" -> rpc_resources(db, session, kernels, args)
    "agents.delete" ->
      Error(
        "only the user deletes agents, because deleting loses the child's work. Ask them; they can delete it from the session browser. close() keeps everything and frees its kernel.",
      )
    "agents.set_role" -> rpc_set_role(db, session, args)
    "agents.set_verifier" ->
      rpc_set_verifier(db, inbox, session, correspondents, args)
    "agents.progress" -> rpc_progress(progress, args)
    _ -> Error("unknown agents call " <> method)
  }
}

fn rpc_self(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, []))
  use me <- result.try(family.get(db, session))
  let provider =
    conversation.get(db, session)
    |> result.map(fn(info) { info.provider })
    |> result.unwrap("")
  Ok(
    json.object(
      list.append(handle_fields(db, worktrees, session, me), [
        #("provider", json.string(provider)),
      ]),
    ),
  )
}

fn rpc_models(
  session: String,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use with_tiers <- result.try(rpc.args(
    args,
    ["cyber_access", "tiers"],
    decode.optional_field("tiers", False, decode.bool, decode.success),
    "tiers must be a boolean",
  ))
  use cyber_access <- result.try(cyber_arg(args))
  use models <- result.try(agents.models(control, session, cyber_access))
  use <- bool.guard(
    when: !with_tiers,
    return: Ok(json.array(models, json.string)),
  )
  use offered <- result.map(agents.model_tiers(control, session, models))
  json.object(
    list.map(offered, fn(entry) { #(entry.0, json.array(entry.1, json.string)) }),
  )
}

fn rpc_start(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(
    validate_args(args, [
      "task",
      "name",
      "model",
      "prompts",
      "assistant_name",
      "effort",
      "tier",
      "role",
      "cwd",
      "worktree",
    ]),
  )
  use task <- result.try(service.text(args, "task"))
  use name <- result.try(service.text(args, "name"))
  use model <- result.try(service.text(args, "model"))
  use effort <- result.try(requested_effort(args))
  use tier <- result.try(service.optional_text(args, "tier"))
  use prompt_value <- result.try(prompts_arg(args))
  use assistant_name <- result.try(assistant_name_arg(args))
  use _ <- result.try(case string.trim(model) == "" && prompt_value == None {
    True -> Error("provide a model or prompts")
    False -> Ok(Nil)
  })
  use role <- result.try(string_arg(args, "role"))
  use started <- result.try(
    with_worktree(db, worktrees, args, name, session, fn(dir) {
      agents.start(
        control,
        agents.Peer(
          session,
          task,
          name,
          model,
          dir,
          role,
          effort,
          tier,
          prompt_value,
          assistant_name,
        ),
      )
      |> result.map(fn(info) { #(info, info.id) })
    }),
  )
  Ok(handle_json(db, worktrees, started.id, None))
}

fn rpc_spawn(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(
    validate_args(args, [
      "task",
      "name",
      "model",
      "prompts",
      "assistant_name",
      "effort",
      "tier",
      "verifier",
      "cyber_access",
      "worktree",
      "cwd",
    ]),
  )
  use task <- result.try(service.text(args, "task"))
  use name <- result.try(service.text(args, "name"))
  use model <- result.try(service.text(args, "model"))
  use effort <- result.try(requested_effort(args))
  use tier <- result.try(service.optional_text(args, "tier"))
  use prompt_value <- result.try(prompts_arg(args))
  use assistant_name <- result.try(assistant_name_arg(args))
  use verifier <- result.try(string_arg(args, "verifier"))
  let verifier = string.trim(verifier)
  use _ <- result.try(
    case
      string.trim(task),
      string.trim(model),
      scalars.length(verifier) <= 4096
    {
      "", _, _ -> Error("task is empty; say what the child should do")
      _, "", _ if prompt_value == None -> Error("provide a model or prompts")
      _, _, False -> Error("verifier is at most 4096 characters")
      _, _, True -> Ok(Nil)
    },
  )
  use cyber_access <- result.try(cyber_arg(args))
  use _ <- result.try(
    family.valid_name(name) |> result.map_error(family.name_text),
  )
  use member <- result.try(
    with_worktree(db, worktrees, args, name, session, fn(dir) {
      agents.spawn(
        control,
        agents.Child(
          session,
          name,
          task,
          model,
          effort,
          tier,
          dir,
          verifier,
          cyber_access,
          prompt_value,
          assistant_name,
        ),
      )
      |> result.map(fn(member) { #(member, member.session) })
    }),
  )
  Ok(handle_json(db, worktrees, member.session, Some(member)))
}

fn rpc_get(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  correspondents: family.Correspondents,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, ["to"]))
  use to <- result.try(service.text(args, "to"))
  use destination <- result.try(family.locate(db, session, to, correspondents))
  case destination {
    identity.Here(address) -> {
      use member <- result.try(family.get(db, address.session))
      Ok(status_json(db, worktrees, control, address.session, member))
    }
    // Its handle names it; every call on it is refused (`elsewhere`).
    identity.There(address, _, _) ->
      Ok(
        json.object([
          #("id", json.string(address.session)),
          #("name", json.string(address.name)),
          #("depth", json.int(0)),
          #("parent", json.null()),
          #("running", json.bool(False)),
          #("closed", json.bool(False)),
        ]),
      )
  }
}

fn rpc_cancel_all(
  db: storage.Storage,
  session: String,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, ["tree"]))
  use tree <- result.try(service.tree_flag(args))
  use children <- result.try(family.children(db, session))
  service.stop_all(
    db,
    control,
    list.map(children, fn(member) { member.session }),
    tree,
  )
}

fn rpc_sessions(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  control: agents.Control,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use #(query, cwd, limit, offset, open_only, top_level_only) <- result.try(
    rpc.args(
      args,
      ["query", "cwd", "limit", "offset", "open_only", "top_level_only"],
      {
        use query <- decode.field("query", decode.string)
        use cwd <- decode.field("cwd", decode.string)
        use limit <- decode.field("limit", decode.int)
        use offset <- decode.field("offset", decode.int)
        use open_only <- decode.optional_field("open_only", True, decode.bool)
        use top_level_only <- decode.optional_field(
          "top_level_only",
          False,
          decode.bool,
        )
        decode.success(#(query, cwd, limit, offset, open_only, top_level_only))
      },
      "query and cwd must be strings; limit and offset integers; open_only and top_level_only booleans",
    ),
  )
  use found <- result.try(sessions.find(
    db,
    session,
    query,
    cwd,
    open_only,
    top_level_only,
    int.max(offset, 0),
    int.clamp(limit, 1, 100),
  ))
  let ids = list.map(found, fn(item) { item.info.id })
  use #(snapshots, trees) <- result.try(batch_snapshots(db, worktrees, ids))
  use counts <- result.try(mail.open_counts(db, ids))
  json.array(found, found_json(
    db,
    worktrees,
    control,
    snapshots,
    trees,
    counts,
    _,
  ))
  |> Ok
}

fn rpc_resources(
  db: storage.Storage,
  session: String,
  kernels: kernel.Resources,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, ["to"]))
  use to <- result.try(string_arg(args, "to"))
  use owners <- result.try(resolve_resource_owners(
    db,
    kernels,
    session,
    string.trim(to),
  ))
  Ok(json.array(owners, resources.to_json))
}

fn rpc_set_role(
  db: storage.Storage,
  session: String,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, ["role", "id"]))
  use role <- result.try(service.text(args, "role"))
  use id <- result.try(service.optional_text(args, "id"))
  let target = option.unwrap(id, session)
  use _ <- result.try(
    case target == session || family.owns(db, session, target) {
      True -> Ok(Nil)
      False ->
        Error("you can only set your own, a child, or a peer you started")
    },
  )
  family.set_role(db, target, role)
  |> result.map(fn(_) { json.bool(True) })
}

fn rpc_set_verifier(
  db: storage.Storage,
  inbox: input.Inbox,
  session: String,
  correspondents: family.Correspondents,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use child <- result.try(service.text(args, "id"))
  use command <- result.try(rpc.args(
    args,
    ["id", "command"],
    decode.optional_field(
      "command",
      None,
      decode.optional(decode.string),
      decode.success,
    ),
    "command must be a string or null",
  ))
  use _ <- result.try(case family.remote(db, session, child, correspondents) {
    Ok(Some(stub)) -> Error(elsewhere(stub.name, stub.host))
    _ -> Ok(Nil)
  })
  use _ <- result.try(case family.get(db, child) {
    Ok(Some(member)) if member.parent == session -> Ok(Nil)
    _ -> Error("only a child's parent can change its verifier")
  })
  use change <- result.try(case option.map(command, string.trim) {
    Some("") -> Error("verifier must be a non-empty str or None")
    Some(command) ->
      Ok(#(
        command,
        "Your parent set your verifier to `"
          <> command
          <> "`; it replaces any earlier one.",
      ))
    None ->
      Ok(#(
        "",
        "Your parent cleared your verifier; mail.submit to your parent and ending your turn are no longer checked.",
      ))
  })
  use _ <- result.try(family.set_verifier(db, child, change.0))
  use _ <- result.try(
    inbox.post(db, input.note(child, "agents", change.1, change.1))
    |> result.map_error(input.refused_text),
  )
  Ok(json.bool(True))
}

fn rpc_progress(
  progress: fn(String) -> Nil,
  args: dynamic.Dynamic,
) -> Result(json.Json, String) {
  use _ <- result.try(validate_args(args, ["text"]))
  use note <- result.try(service.text(args, "text"))
  case string.trim(note), scalars.length(note) > 512 {
    "", _ -> Error("progress text is empty")
    _, True -> Error("progress is at most 512 characters; mail anything longer")
    _, False -> {
      progress(note)
      Ok(json.bool(True))
    }
  }
}

fn own_target(
  db: storage.Storage,
  session: String,
  correspondents: family.Correspondents,
  args: dynamic.Dynamic,
) -> Result(String, String) {
  use id <- result.try(service.text(args, "id"))
  case
    family.owns(db, session, id),
    family.remote(db, session, id, correspondents)
  {
    _, Ok(Some(stub)) -> Error(elsewhere(stub.name, stub.host))
    True, _ -> Ok(id)
    False, _ ->
      Error("you can only switch, cancel or close your own children or peers")
  }
}

/// The session `args.id` names, as mail would resolve it. Reading is open to
/// every session: families only narrow who may stop whom.
fn addressed(
  db: storage.Storage,
  session: String,
  correspondents: family.Correspondents,
  args: dynamic.Dynamic,
) -> Result(String, String) {
  use id <- result.try(service.text(args, "id"))
  use destination <- result.try(family.locate(db, session, id, correspondents))
  case destination {
    identity.Here(address) -> Ok(address.session)
    identity.There(address, _, host) -> Error(elsewhere(address.name, host))
  }
}

/// What a call on a relative that lives on another daemon answers: this one
/// can't reach that daemon (it reaches this one, not the other way round).
fn elsewhere(name: String, host: String) -> String {
  name
  <> " lives on "
  <> host
  <> ", which this daemon can't reach; ask from there"
}

/// Runs `op` on the daemon `target` moved to, with the caller's own
/// arguments, once the caller was authorized here as before; `here` when
/// the session still lives on this daemon.
fn moved_here(
  ask_moved: AskMoved,
  target: String,
  op: String,
  args: dynamic.Dynamic,
  here: fn() -> Result(json.Json, String),
) -> Result(json.Json, String) {
  use body <- result.try(
    decode.run(args, wire.run_moved_agent_call_request_decoder())
    |> result.replace_error("invalid agents arguments"),
  )
  case
    ask_moved(
      target,
      router.path(router.RunMovedAgentCall(target, op)),
      json.to_string(wire.encode_run_moved_agent_call_request(body)),
    )
  {
    Ok(None) -> here()
    Ok(Some(answer)) -> Ok(wire.encode_run_moved_agent_call_response200(answer))
    Error(reason) -> Error(reason)
  }
}

fn parent_json(db: storage.Storage, id: String, depth: Int) -> json.Json {
  json.object([
    #("id", json.string(id)),
    #("name", json.string(family.name_of(db, id))),
    #("depth", json.int(depth - 1)),
  ])
}

fn handle_json(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  member: Option(identity.Member),
) -> json.Json {
  json.object(handle_fields(db, worktrees, session, member))
}

fn handle_fields(
  db: storage.Storage,
  worktrees: Worktrees,
  session: String,
  member: Option(identity.Member),
) -> List(#(String, json.Json)) {
  let #(name, depth, parent) = case member {
    Some(member) -> #(member.name, member.depth, Some(member.parent))
    None -> #(family.name_of(db, session), 0, None)
  }
  let cwd = session_cwd(db, session) |> result.unwrap("")
  let prompts =
    session_prompts.read_metadata_for(db, session) |> result.unwrap(None)
  let assistant_name =
    session_prompts.read_assistant_name_for(db, session) |> result.unwrap(None)
  [
    #("id", json.string(session)),
    #("prompts", json.nullable(prompts, prompt_values.encode_metadata)),
    #("assistant_name", json.nullable(assistant_name, json.string)),
    #("name", json.string(name)),
    #("depth", json.int(depth)),
    #("parent", json.nullable(parent, parent_json(db, _, depth))),
    #(
      "cwd",
      json.nullable(
        case cwd {
          "" -> None
          _ -> Some(cwd)
        },
        json.string,
      ),
    ),
    #(
      "worktree",
      json.nullable(worktrees.for_session(db, session, cwd), worktree.to_json),
    ),
  ]
}

/// A handle with its live state; a root is never closed.
fn status_json(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  session: String,
  member: Option(identity.Member),
) -> json.Json {
  json.object(status_fields(db, worktrees, control, session, member))
}

fn activity_fields(
  control: agents.Control,
  session: String,
  closed: Bool,
) -> List(#(String, json.Json)) {
  let #(running, retry) = agents.activity(control, session)
  [
    #("running", json.bool(running)),
    #("closed", json.bool(closed)),
    #(
      "retry_error",
      json.nullable(option.map(retry, fn(status) { status.error }), json.string),
    ),
    #(
      "retry_at_ms",
      json.nullable(
        option.map(retry, fn(status) { status.retry_at_ms }),
        json.int,
      ),
    ),
    #(
      "retry_attempt",
      json.nullable(option.map(retry, fn(status) { status.attempt }), json.int),
    ),
  ]
}

fn status_fields(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  session: String,
  member: Option(identity.Member),
) -> List(#(String, json.Json)) {
  let closed = family.closed(db, session) |> result.unwrap(False)
  list.append(
    handle_fields(db, worktrees, session, member),
    activity_fields(control, session, closed),
  )
}

fn batch_snapshots(
  db: storage.Storage,
  worktrees: Worktrees,
  ids: List(String),
) -> Result(
  #(
    dict.Dict(String, session_facts.AgentSnapshot),
    dict.Dict(String, worktree.Worktree),
  ),
  String,
) {
  use snapshots <- result.try(session_facts.agent_snapshots(db, ids))
  let pairs =
    list.map(ids, fn(id) {
      let cwd = case dict.get(snapshots, id) {
        Ok(snapshot) -> snapshot.cwd
        Error(Nil) -> ""
      }
      #(id, cwd)
    })
  let trees = worktrees.for_sessions(db, pairs)
  Ok(#(snapshots, trees))
}

fn snapshot_handle_fields(
  trees: dict.Dict(String, worktree.Worktree),
  snapshot: session_facts.AgentSnapshot,
) -> List(#(String, json.Json)) {
  let depth = option.unwrap(snapshot.depth, 0)
  [
    #("id", json.string(snapshot.id)),
    #("prompts", json.nullable(snapshot.prompts, prompt_values.encode_metadata)),
    #("assistant_name", json.nullable(snapshot.assistant_name, json.string)),
    #("name", json.string(snapshot.name)),
    #("depth", json.int(depth)),
    #(
      "parent",
      json.nullable(snapshot.parent, fn(parent_id) {
        json.object([
          #("id", json.string(parent_id)),
          #("name", json.string(option.unwrap(snapshot.parent_name, ""))),
          #("depth", json.int(depth - 1)),
        ])
      }),
    ),
    #(
      "cwd",
      json.nullable(
        case snapshot.cwd {
          "" -> None
          _ -> Some(snapshot.cwd)
        },
        json.string,
      ),
    ),
    #(
      "worktree",
      json.nullable(
        dict.get(trees, snapshot.id) |> option.from_result,
        worktree.to_json,
      ),
    ),
  ]
}

fn snapshot_status_fields(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  snapshots: dict.Dict(String, session_facts.AgentSnapshot),
  trees: dict.Dict(String, worktree.Worktree),
  session: String,
  member: Option(identity.Member),
) -> List(#(String, json.Json)) {
  case dict.get(snapshots, session) {
    Ok(snapshot) ->
      list.append(
        snapshot_handle_fields(trees, snapshot),
        activity_fields(control, session, snapshot.closed),
      )
    Error(Nil) -> status_fields(db, worktrees, control, session, member)
  }
}

fn members_json(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  members: List(identity.Member),
) -> Result(json.Json, String) {
  let ids = list.map(members, fn(member) { member.session })
  use #(snapshots, trees) <- result.try(batch_snapshots(db, worktrees, ids))
  Ok(
    json.array(members, fn(member) {
      json.object(snapshot_status_fields(
        db,
        worktrees,
        control,
        snapshots,
        trees,
        member.session,
        Some(member),
      ))
    }),
  )
}

/// A snapshot as `agents.sessions()` lists it: also where it works, on which
/// model, when it last answered (unix seconds), and why a query matched it.
fn found_json(
  db: storage.Storage,
  worktrees: Worktrees,
  control: agents.Control,
  snapshots: dict.Dict(String, session_facts.AgentSnapshot),
  trees: dict.Dict(String, worktree.Worktree),
  counts: dict.Dict(String, #(Int, Int)),
  found: sessions.Found,
) -> json.Json {
  let info = found.info
  let snapshot = dict.get(snapshots, info.id) |> option.from_result
  let status = case snapshot {
    Some(_) ->
      snapshot_status_fields(
        db,
        worktrees,
        control,
        snapshots,
        trees,
        info.id,
        None,
      )
    None ->
      status_fields(
        db,
        worktrees,
        control,
        info.id,
        family.get(db, info.id) |> result.unwrap(None),
      )
  }
  let #(role, started_by, pinned, context_tokens) = case snapshot {
    Some(value) -> #(
      option.unwrap(value.role, ""),
      value.started_by,
      value.pinned,
      value.prompt_tokens,
    )
    None -> #(
      family.role(db, info.id) |> result.unwrap(""),
      family.started_by(db, info.id) |> result.unwrap(None),
      False,
      None,
    )
  }
  let #(owed, awaiting) = dict.get(counts, info.id) |> result.unwrap(#(0, 0))
  json.object(
    list.append(status, [
      #("role", json.string(role)),
      #("started_by", json.nullable(started_by, json.string)),
      #("model", json.string(info.model)),
      #("last_active", json.nullable(info.last_assistant_at, json.int)),
      #(
        "matches",
        json.array(found.hits, fn(hit) {
          json.object([
            #("seq", json.int(hit.seq)),
            #("preview", json.string(hit.preview)),
          ])
        }),
      ),
      #("pinned", json.bool(pinned)),
      #("owed", json.int(owed)),
      #("awaiting", json.int(awaiting)),
      #("context_tokens", json.nullable(context_tokens, json.int)),
    ]),
  )
}

/// The host capabilities this extension uses: it spawns and controls sessions,
/// posts and reads their mail, gives children worktrees through the host's
/// worktree service, and reaches sessions
/// that moved to another daemon. It lists every session and a session's
/// children, reads and searches other sessions' messages, and reads where
/// every session's kernel and jobs run.
const uses = [
  capability.Correspondence,
  capability.History,
  capability.Inbox,
  capability.KernelResources,
  capability.Mail,
  capability.Remote,
  capability.SessionControl,
  capability.Sessions,
  capability.Worktrees,
]

fn validate_args(
  args: dynamic.Dynamic,
  keys: List(String),
) -> Result(Nil, String) {
  rpc.fields(args, keys, "invalid agents arguments")
}

fn decode_projected(
  args: dynamic.Dynamic,
  decoder: decode.Decoder(a),
  invalid: String,
) -> Result(a, String) {
  decode.run(args, decoder) |> result.replace_error(invalid)
}
