//// Runs one tool call for a session: its hooks, the kernel, the committed
//// result, and the live projection clients watch.

import albedo/history/conversation
import albedo/history/tool_count
import albedo/kernel/journal
import albedo/model_loop/model_request
import albedo/model_loop/repetition
import albedo/observation/events as view
import albedo/observation/tool_progress
import albedo/runtime
import albedo/storage/requests
import albedo_model as types
import albedo_sdk/hook
import albedo_sdk/session_info
import albedo_sdk/storage
import albedo_sdk/transcript
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result

/// What running a tool call takes from whoever drives the turn.
pub type ToolStep {
  ToolStep(
    host: runtime.Runtime,
    /// The session's composition: its tools and hooks.
    prepared: runtime.Prepared,
    /// The session's kernel for one call.
    acquire: fn() -> Result(runtime.Session, String),
    /// The image limits a tool result is fitted to.
    images: types.ImageLimits,
    generation: String,
    run_id: String,
    progress_running: fn(Int, Int, Int, String, String) -> Bool,
    progress_finish: fn(String) -> Nil,
    commit: fn(
      List(types.Input),
      conversation.Stage,
      Option(Int),
      Option(conversation.ToolIdentity),
      conversation.Follow,
    ) -> Result(#(Int, Option(Int)), String),
    publish: fn(view.Event) -> Bool,
  )
}

/// What the model is told in a note: the input it reads and the kind of row
/// that records it.
pub type Told =
  #(types.Input, transcript.Kind)

/// Start a tool only after its running projection is acknowledged. Remove
/// that projection before committing and publishing the tool result. Hooks
/// may refuse the call or rewrite its arguments; what they add for the model
/// comes back beside the result, and so does the cell a python call ran.
pub fn run(
  from: ToolStep,
  run_id: String,
  step: Int,
  attempt: Int,
  output_index: Int,
  call: types.ToolCall,
  clip_room: Int,
) -> Result(
  #(transcript.Entry, List(Told), Result(repetition.Cell, Nil)),
  String,
) {
  let progress_id =
    tool_progress.progress_id(
      generation: from.generation,
      run_id: run_id,
      step: step,
      attempt: attempt,
      output_index: output_index,
    )
  case from.progress_running(step, attempt, output_index, call.id, call.name) {
    False -> Error("cancelled before tool execution")
    True -> {
      let invoked = invoke(from, call, clip_room)
      // Drop the running projection before committing the result. A reset
      // racing with that commit must not snapshot the just-finished call.
      from.progress_finish(progress_id)
      use Invoked(call, output, failed, added, halt) <- result.try(invoked)
      use #(timestamp, position) <- result.try(from.commit(
        [output],
        session_info.Tool,
        None,
        Some(conversation.ToolIdentity(
          progress_id,
          tool_progress.call_title(call),
          failed,
        )),
        conversation.no_follow,
      ))
      let saved = saved_trace(from, output)
      publish_tool_output(from, call, output, progress_id, position, failed)
      case halt {
        Some(reason) -> Error("stopped by a hook: " <> reason)
        None ->
          Ok(#(
            transcript.Entry(
              output,
              Some(timestamp),
              None,
              None,
              None,
              None,
              True,
            ),
            added,
            model_request.ran_cell(call, saved),
          ))
      }
    }
  }
}

/// The trace the kernel saved for the cell a tool result names.
fn saved_trace(from: ToolStep, output: types.Input) -> Option(Dynamic) {
  case output {
    types.ToolOutput(_, body, _) ->
      json.parse(body, decode.field("cell_id", decode.string, decode.success))
      |> option.from_result
      |> option.then(journal.saved_trace(
        storage.host(runtime.ledger(from.host)),
        _,
      ))
    _ -> None
  }
}

/// A tool call as its hooks left it: the call that ran (or was refused), its
/// output, what the hooks added for the model, and a hook's request to end
/// the turn once the result is committed.
type Invoked {
  Invoked(
    call: types.ToolCall,
    output: types.Input,
    failed: Bool,
    added: List(Told),
    halt: Option(String),
  )
}

fn invoke(
  from: ToolStep,
  call: types.ToolCall,
  clip_room: Int,
) -> Result(Invoked, String) {
  // Before the hooks, so they judge the cell that runs.
  let call = runtime.as_cell(from.prepared, call)
  let asked = hook.Call(call.id, call.name, call.arguments, None)
  let started = requests.now()
  use hook.Answer(calling, _, calling_context) <- result.try(hooked(
    from.prepared,
    from.publish,
    hook.Calling(asked),
  ))
  let call =
    types.ToolCall(
      ..call,
      arguments: option.unwrap(calling.arguments, call.arguments),
    )
  use #(output, failed) <- result.try(case calling.block {
    Some(reason) ->
      Ok(#(model_request.refused(call, "blocked by a hook: " <> reason), True))
    None ->
      case from.acquire() {
        // The model hears why and may go on; a cancelled turn stops at its
        // next checkpoint.
        Error(why) -> Ok(#(model_request.refused(call, why), True))
        Ok(kernel) ->
          runtime.invoke(from.host, kernel, call, from.images, clip_room)
      }
  })
  let body = case output {
    types.ToolOutput(_, body, _) -> body
    _ -> ""
  }
  let hook.Answer(called, by, called_context) =
    runtime.hook(
      from.prepared,
      hook.Called(
        hook.Call(..asked, arguments: call.arguments),
        body,
        started,
        requests.now(),
      ),
    )
  note(from.publish, called)
  // A block after the call cannot undo it: its reason is context.
  let added =
    list.flatten([
      calling_context,
      option.values([option.map(called.block, hook.Given(by, _))]),
      called_context,
    ])
  Ok(Invoked(call, output, failed, list.map(added, given_told), called.halt))
}

/// Asks the session's hooks, shows the user their notes, and ends the turn
/// if one of them asked to.
pub fn hooked(
  prepared: runtime.Prepared,
  publish: fn(view.Event) -> Bool,
  event: hook.Event,
) -> Result(hook.Answer, String) {
  let answer = runtime.hook(prepared, event)
  note(publish, answer.verdict)
  case answer.verdict.halt {
    Some(reason) -> Error("stopped by a hook: " <> reason)
    None -> Ok(answer)
  }
}

fn note(publish: fn(view.Event) -> Bool, verdict: hook.Verdict) -> Nil {
  list.each(verdict.notes, fn(text) { publish(view.note("hook", text)) })
}

pub fn given_told(given: hook.Given) -> Told {
  transcript.note_row(given.by, given.text)
}

fn publish_tool_output(
  from: ToolStep,
  call: types.ToolCall,
  output: types.Input,
  progress_id: String,
  position: Option(Int),
  failed: Bool,
) -> Nil {
  let _published = case output {
    types.ToolOutput(_, body, _) -> {
      case position {
        Some(position) ->
          from.publish(view.CountedTool(
            call,
            body,
            progress_id,
            position,
            failed,
            tool_count.running_total(
              runtime.ledger(from.host),
              from.prepared.id,
            ),
          ))
        None ->
          from.publish(view.Failure(
            Some(from.run_id),
            view.ToolPublicationFailed,
            "committed tool result identity could not be observed",
          ))
      }
    }
    _ -> True
  }
  Nil
}
