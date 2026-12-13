//// Model → tools → model. The session owns cancellation and durable commits.

import albedo_env/log
import albedo_protect
import albedo_sdk/session_info

import albedo/history/conversation
import albedo/history/tool_count
import albedo/kernel as python
import albedo/kernel/journal
import albedo/kernel/result_view as python_view
import albedo/model_loop/compaction_hooks
import albedo/model_loop/history_prefix
import albedo/model_loop/measured
import albedo/model_loop/model_request.{type Prompt}
import albedo/model_loop/repetition
import albedo/observation/events as view
import albedo/observation/stream_trace
import albedo/observation/tool_progress
import albedo/runtime
import albedo/runtime/clip_cost
import albedo/runtime/state as runtime_state
import albedo/session/turn
import albedo/storage/requests
import albedo/usage/cache_fade
import albedo/usage/usage
import albedo_clock
import albedo_model as types
import albedo_model/size
import albedo_sdk/cache_ttl
import albedo_sdk/compaction
import albedo_sdk/extension
import albedo_sdk/hook
import albedo_sdk/message_content
import albedo_sdk/projection
import albedo_sdk/python_repair
import albedo_sdk/storage
import albedo_sdk/store
import albedo_sdk/transcript
import gleam/bool
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/erlang/process
import gleam/int
import gleam/json
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string

/// A switch applied between requests, with history projected for its new provider.
pub type Selection {
  Selection(
    model: String,
    effort: Option(types.Effort),
    profile: String,
    upstream: extension.Upstream,
    inputs: List(transcript.Entry),
  )
}

pub type Refresh {
  Unchanged
  Switched(Selection)
  /// newest first, the same order as the turn's inputs.
  Reloaded(inputs: List(transcript.Entry))
}

pub type Loop {
  Loop(
    model: String,
    effort: Option(types.Effort),
    host: runtime.Runtime,
    /// The session's composition: instructions, tools, and hooks.
    prepared: runtime.Prepared,
    /// The session's kernel for one tool call, and the notice its arrival
    /// left for the model; the turn holds no kernel between calls.
    acquire: fn() -> Result(runtime.Session, String),
    pin: Pin,
    upstream: extension.Upstream,
    publish: fn(view.Event) -> Bool,
    generation: String,
    progress_delta: fn(Int, Int, Int, String, String) -> Bool,
    progress_running: fn(Int, Int, Int, String, String) -> Bool,
    progress_reset: fn(Int) -> Nil,
    progress_finish: fn(String) -> Nil,
    /// Commits inputs at a stage; a model response passes how long the
    /// model thought before it, and what its commit also saves. Answers the
    /// shared daemon time and the seq of its first assistant row, or the
    /// identified tool result.
    commit: fn(
      List(types.Input),
      conversation.Stage,
      Option(Int),
      Option(conversation.ToolIdentity),
      conversation.Follow,
    ) -> Result(#(Int, Option(Int)), String),
    record_context: fn(
      String,
      types.Protocol,
      size.Route,
      types.Request,
      Option(compaction.Observation),
      Bool,
    ) -> Nil,
    drain_steering: fn() -> Result(#(Int, List(types.Input)), String),
    /// Reports the pin's compaction baseline (`Some`) or that compaction
    /// replaced the history the pinned prompt was cached with (`None`).
    report_pin: fn(Option(Int)) -> Nil,
    /// Reports each successful turn call as it went out, for the session's
    /// extensions to hear.
    report_call: fn(extension.SentCall) -> Nil,
    /// The session whose provider requests are recorded.
    session: String,
    /// The saved profile those calls went through.
    profile: String,
    run_id: String,
    /// A measured baseline and how much history its count already covers.
    reported: Option(measured.ReportedUsage),
    /// Updates compaction progress until the prepared request clears it.
    report_compacting: fn(compaction.ProgressUpdate) -> Nil,
    /// Whether this run already told the session its window is too small
    /// for compaction to make room.
    warned_small: Bool,
    /// How often a `Stopping` hook already kept this turn going.
    held: Int,
    /// Commits what a provider attempt that failed for this reason streamed,
    /// with a note to continue from it, and answers what it wrote: nothing
    /// when the attempt showed nothing.
    salvage: fn(String) -> Result(#(Int, List(types.Input)), String),
    /// Attempts this step already spent on streams that broke after showing
    /// output; its next call counts its retries on from them.
    spent: Int,
    /// Accepted timeouts already spent by this step, including salvaged attempts.
    accepted_timeouts: Int,
    refresh: fn() -> Result(Refresh, String),
    /// Whether this step may finish without assistant text: an editor prompt,
    /// or a step the model ended quietly (`end_turn()`). Asked only when
    /// a step comes back empty.
    allow_empty_reply: fn() -> Bool,
    /// Whether `end_turn()` ended this step during its tool calls, so the loop
    /// checks steering and `Stopping` hooks before finishing or continuing.
    quieted: fn() -> Bool,
    /// Clears the quiet state when steering or a `Stopping` hook continues
    /// the turn onto the next step.
    unquiet: fn() -> Nil,
    /// Whether this turn's steps keep calling the same bindings with nearly
    /// the same code.
    repeats: repetition.Watch,
    /// Whether this run answers an isolated external input.
    external_answer: Bool,
    /// Whether the provider said a request of this turn did not fit; the turn
    /// compacts once for it without replaying the refused request, and a
    /// second refusal ends it.
    overflowed: Bool,
    restart: Option(turn.Latch),
    /// Original human text admitted for this turn.
    human_prompt: Option(String),
    /// Tool outputs this turn already rendered for a request; each step's
    /// request reuses them and renders only what the step added.
    rendered: python_view.Rendered,
    /// What stands in for the rows before the turn's cut, while its history
    /// holds placeholders for them.
    window: Option(history_prefix.Window),
  )
}

/// Dependencies shared by turn, summarizer, and background provider calls.
pub type CallContext {
  CallContext(
    ledger: store.Store,
    upstream: extension.Upstream,
    session: String,
    profile: String,
    run_id: String,
    report_call: Option(fn(extension.SentCall) -> Nil),
  )
}

fn call_context(state: Loop) -> CallContext {
  CallContext(
    runtime.ledger(state.host),
    state.upstream,
    state.session,
    state.profile,
    state.run_id,
    Some(state.report_call),
  )
}

/// A live session keeps the system prompt it was cached with after its
/// capabilities change; the change reaches the model as a transcript update
/// instead. `head` is how many original inputs compaction had replaced when
/// the pin was first used, so a new compaction, which invalidates the cache
/// anyway, can drop the pin.
pub type Pin {
  Unpinned
  Pinned(prompt: conversation.PinnedPrompt, head: Option(Int))
}

/// Why a run ended without finishing. `message` is what people read.
pub type Failure {
  /// The provider refused or failed the model call.
  ProviderFailed(error: types.Error, message: String)
  /// The model stopped for a reason other than finishing its answer.
  ModelStopped(finish: types.Finish, message: String)
  /// Anything else: storage, hooks, a tool, a cancelled turn.
  RunFailed(message: String)
}

pub fn failure_message(failure: Failure) -> String {
  case failure {
    ProviderFailed(_, message)
    | ModelStopped(_, message)
    | RunFailed(message) -> message
  }
}

/// A step whose failure is ours, not the provider's or the model's.
fn plain(outcome: Result(a, String)) -> Result(a, Failure) {
  result.map_error(outcome, RunFailed)
}

/// Why a turn ended without finishing, with what it said first. A turn
/// names no output limit of its own, so a `LengthLimit` says which one
/// `ceiling` gave `request` and where it came from.
pub fn stopped_message(
  finish: types.Finish,
  output: List(types.ReplayItem),
  ceiling: extension.OutputCeiling,
  request: types.Request,
  endpoint: String,
) -> String {
  model_request.stopped_message(finish, output, ceiling, request, endpoint)
}

pub fn run(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
) -> Result(Option(String), Failure) {
  use _ <- result.try(plain(checkpoint(state)))
  use refreshed <- result.try(plain(state.refresh()))
  let #(state, inputs) = case refreshed {
    Unchanged -> #(state, inputs)
    Reloaded(entries) -> #(Loop(..state, reported: None, window: None), entries)
    Switched(selected) -> #(
      Loop(
        ..state,
        window: None,
        model: selected.model,
        effort: selected.effort,
        profile: selected.profile,
        upstream: selected.upstream,
        reported: None,
        warned_small: False,
      ),
      selected.inputs,
    )
  }
  use prompted <- result.try(plain(prompted(state, inputs, step)))
  case prompted {
    None -> Ok(None)
    Some(inputs) -> {
      let state = case step {
        0 -> Loop(..state, reported: restored_usage(state, inputs))
        _ -> state
      }
      converse(state, id, inputs, step)
    }
  }
}

/// Reuse a completed request only while its head, history prefix and saved
/// compaction projection still match. This also works after a daemon restart.
fn restored_usage(
  state: Loop,
  inputs: List(transcript.Entry),
) -> Option(measured.ReportedUsage) {
  let restored = {
    use last <- result.try(
      requests.last_turn(runtime.ledger(state.host), state.session)
      |> result.replace_error(Nil),
    )
    use #(previous, _) <- result.try(option.to_result(last, Nil))
    use usage <- result.try(option.to_result(requests.row_usage(previous), Nil))
    use <- bool.guard(
      previous.model != state.model
        || previous.profile != state.profile
        || previous.effort != option.map(state.effort, types.effort_name)
        || previous.provider
        != types.protocol_name(state.upstream.protocol)
        <> ":"
        <> state.upstream.endpoint,
      Error(Nil),
    )
    use #(request, prefix) <- result.try(
      rebuilt(state, inputs) |> result.replace_error(Nil),
    )
    let before = requests.row_prefix(previous)
    use <- bool.guard(
      prefix.head_hash != before.head_hash
        || prefix.replaced != before.replaced
        || prefix.projection_hash != before.projection_hash
        || prefix.strategy != before.strategy
        || prefix.inputs < before.inputs,
      Error(Nil),
    )
    let chain =
      requests.input_chain_from_head(
        prefix.head_hash,
        list.take(request.input, before.inputs),
      )
    use <- bool.guard(previous.input_chain != Some(chain), Error(Nil))
    let appended = list.drop(request.input, before.inputs)
    let after_response =
      list.drop_while(appended, fn(input) {
        case input {
          types.Replay(_) -> True
          _ -> False
        }
      })
    // The completed response is already priced by its output usage. Without
    // its replay here, this is no longer a continuation of that request.
    use <- bool.guard(appended == after_response, Error(Nil))
    // What arrived after the response is not in the provider's numbers. The
    // strategy's projection of the history is what a later request is
    // measured against, so the carried inputs are counted in it.
    let original = list.map(list.reverse(inputs), fn(entry) { entry.input })
    use projected <- result.try(
      runtime.project_view_scoped(
        state.host,
        state.prepared,
        state.model,
        model_request.request_source(state.upstream, state.model),
        Some(state.upstream),
        model_request.prompt_text(request_prompt(state)),
        original,
        None,
        None,
      )
      |> result.replace_error(Nil),
    )
    measured.of_reply(
      Some(usage),
      list.take(
        projected.inputs,
        list.length(projected.inputs) - list.length(after_response),
      ),
      list.length(inputs) - list.length(after_response),
    )
    |> option.to_result(Nil)
  }
  option.from_result(restored)
}

/// The request `rebuild` makes of the turn's newest-first `inputs`, with the
/// window settled for it first, as a turn's request is.
fn rebuilt(
  state: Loop,
  inputs: List(transcript.Entry),
) -> Result(#(types.Request, requests.Prefix), String) {
  let rebuild = fn(inputs) {
    rebuild(
      state.host,
      state.prepared,
      state.model,
      state.effort,
      state.pin,
      state.upstream,
      list.reverse(inputs),
    )
  }
  use #(state, inputs) <- result.try(case state.window {
    None -> Ok(#(state, inputs))
    Some(_) -> {
      use projected <- result.try(runtime.project_view_scoped(
        state.host,
        state.prepared,
        state.model,
        model_request.request_source(state.upstream, state.model),
        Some(state.upstream),
        model_request.prompt_text(request_prompt(state)),
        list.map(list.reverse(inputs), fn(entry) { entry.input }),
        None,
        None,
      ))
      exact(state, inputs, projected.inputs)
    }
  })
  use built <- result.try(rebuild(inputs))
  use <- bool.guard(when: !reaches_cut(state, built.1), return: Ok(built))
  use #(_, inputs) <- result.try(read_whole(state, inputs))
  rebuild(inputs)
}

fn converse(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
) -> Result(Option(String), Failure) {
  use prepared <- result.try(
    plain(prepare(state, list.reverse(inputs), hook.Automatic)),
  )
  use #(state, inputs) <- result.try(
    plain(exact(state, inputs, prepared.inputs)),
  )
  respond(state, id, inputs, step, prepared)
}

/// Sends the request `prepared` makes of `inputs`, and goes on from its answer.
fn respond(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
  prepared: compaction.Prepared,
) -> Result(Option(String), Failure) {
  let original_entries = list.reverse(inputs)
  let original = list.map(original_entries, fn(entry) { entry.input })
  let history = prepared.inputs
  let pinned = Loop(..state, pin: settled(state.pin, original, history))
  let #(prefix_original, rendered) =
    model_request.request_entries(
      original_entries,
      state.upstream.images,
      state.rendered,
    )
  let #(history_entries, inputs_for_request) =
    model_request.projected_history(
      original_entries,
      original,
      history,
      prefix_original,
      state.upstream.images,
      rendered,
    )
  let request =
    model_request.rendered_request(
      state.model,
      state.effort,
      state.prepared,
      state.upstream.images,
      request_prompt(pinned),
      inputs_for_request,
    )
  let prefix =
    model_request.request_prefix(request, prefix_original, prepared.observation)
  use <- bool.lazy_guard(when: reaches_cut(state, prefix), return: fn() {
    use #(state, inputs) <- result.try(plain(read_whole(state, inputs)))
    respond(state, id, inputs, step, prepared)
  })
  let #(state, history) = settle_pin(state, original, history)
  case state.pin {
    Unpinned ->
      state.report_pin(Some(
        list.length(original) - compaction.common_suffix(original, history),
      ))
    Pinned(..) -> Nil
  }
  let state = warn_small(Loop(..state, rendered:), prepared.observation)
  state.record_context(
    state.profile,
    state.upstream.protocol,
    route(state),
    request,
    prepared.observation,
    prepared.compacted,
  )
  // The stream callbacks run in the stream's own process and are copied there
  // with everything they capture: they take these fields, not the loop state.
  let answer = turn_answer(state, step, prefix_original, prepared.observation)
  let first = answer(request)
  use <- overflowed(state, id, inputs, step, first)
  use called <- result.try(first)
  use answered <- go_on(state, id, inputs, step, called)
  // A turn that ends with neither a reply nor a call left the user nothing.
  // Sending the same request again buys another full reasoning pass that
  // likely ends the same way, so the one retry says what went wrong.
  use called <- result.try(retry_empty_turn(state, request, answered, answer))
  use Called(attempt, row, turn, sent) <- go_on(state, id, inputs, step, called)
  let completed_usage = completion_usage(state, sent, row, turn, request)
  let replay = list.map(turn.output, types.Replay)
  // The request row learns the seq of the row it produced, and the session
  // its usage, in the response's own commit.
  use #(replay_ts, _) <- result.try(
    plain(state.commit(
      replay,
      case turn.tool_calls {
        [] -> session_info.Idle
        _ -> session_info.Tool
      },
      turn.thought_ms,
      None,
      conversation.Follow(
        row,
        Some(completed_usage),
        case turn.finish, turn.tool_calls {
          types.Complete, [] -> Some("final")
          types.Complete, _ | types.ToolCalls, _ -> Some("commentary")
          _, _ -> None
        },
        sent_rows(state, history_entries),
        [],
      ),
    )),
  )
  let replay_entries = model_request.stamped_entries(replay, Some(replay_ts))
  let speechless_turn =
    model_request.speechless(turn) && !state.allow_empty_reply()
  let state =
    Loop(
      ..state,
      spent: 0,
      accepted_timeouts: 0,
      reported: measured.of_reply(
        turn.usage,
        list.append(history, replay),
        list.length(inputs) + list.length(replay),
      ),
    )
  case turn.tool_calls {
    [] ->
      case turn.finish {
        types.Complete if speechless_turn ->
          Error(RunFailed(model_request.speechless_message(state.model)))
        types.Complete -> {
          use #(steer_ts, steering) <- result.try(plain(state.drain_steering()))
          let steering = model_request.stamped_entries(steering, Some(steer_ts))
          stop_or_continue(
            state,
            id,
            inputs,
            step,
            turn.output,
            [replay_entries, steering],
            steering,
          )
        }
        finish ->
          Error(ModelStopped(
            finish,
            stopped_message(
              finish,
              turn.output,
              state.upstream.output,
              request,
              state.upstream.endpoint,
            ),
          ))
      }
    _ -> {
      run_tool_calls(
        state,
        id,
        inputs,
        step,
        turn,
        history,
        replay,
        replay_ts,
        attempt,
      )
    }
  }
}

fn turn_answer(
  state: Loop,
  step: Int,
  prefix_original: List(types.Input),
  observation: Option(compaction.Observation),
) -> fn(types.Request) -> Result(Attempt(Called), Failure) {
  let #(run_id, publish, progress_delta) = #(
    state.run_id,
    state.publish,
    state.progress_delta,
  )
  fn(request: types.Request) {
    let prefix =
      model_request.request_prefix(request, prefix_original, observation)
    call(
      call_context(state),
      requests.Turn,
      request,
      prefix,
      requests.input_chain_from_head(prefix.head_hash, request.input),
      publish,
      fn(event) {
        case
          view.stream_event(run_id, run_id <> ":" <> int.to_string(step), event)
        {
          Some(serialized) ->
            case publish(serialized) {
              True -> types.Continue
              False -> types.Stop
            }
          None -> types.Continue
        }
      },
      fn(attempt, event) {
        case event {
          types.ArgumentsDelta(output_index, name, fragment) ->
            case progress_delta(step, attempt, output_index, name, fragment) {
              True -> types.Continue
              False -> types.Stop
            }
          _ -> types.Continue
        }
      },
      state.progress_reset,
      state.salvage,
      state.spent + 1,
      accepted_timeouts: state.accepted_timeouts,
      restart: state.restart,
    )
    |> result.map_error(fn(error) {
      ProviderFailed(
        error,
        model_request.describe(state.upstream, state.model, error),
      )
    })
  }
}

fn completion_usage(
  state: Loop,
  sent: extension.SentCall,
  row: Option(Int),
  turn: types.Turn,
  request: types.Request,
) -> usage.Metadata {
  let cache = fading(state, sent)
  let cache_loss = case row {
    Some(id) ->
      requests.cache_loss(
        runtime.ledger(state.host),
        state.session,
        id,
        option.then(cache, cache_fade.whole_for_ms),
      )
    None -> None
  }
  // The successful attempt's span, as its request row records it. A clock
  // that steps back reads as zero.
  let completed_usage =
    usage.from_completion(
      state.model,
      turn.usage,
      usage.now(),
      cache,
      Some(int.max(0, sent.finished_ms - sent.started_ms)),
      cache_loss,
    )
  // Each report teaches the route's estimate how the provider counts.
  case turn.usage {
    Some(reported_usage) ->
      size.observe(route(state), reported_usage.input_tokens, request)
    None -> Nil
  }
  completed_usage
}

fn run_tool_calls(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
  turn: types.Turn,
  history: List(types.Input),
  replay: List(types.Input),
  replay_ts: Int,
  attempt: Int,
) -> Result(Option(String), Failure) {
  let limits = state.upstream.images
  let held = runtime.clips_held(state.host, limits, history)
  use #(ran, _) <- result.try(
    plain(
      list.try_fold(turn.tool_calls, #([], held), fn(acc, call) {
        run_tool_step(
          state,
          id,
          step,
          attempt,
          limits,
          turn.call_indices,
          acc,
          call,
        )
      }),
    )
    |> result.map(fn(folded) { #(list.reverse(folded.0), folded.1) }),
  )
  let results = list.map(ran, fn(item) { item.0 })
  let #(repeats, repeated) =
    repetition.step(state.repeats, list.filter_map(ran, fn(item) { item.2 }))
  let added =
    list.append(
      list.flat_map(ran, fn(item) { item.1 }),
      model_request.repeating(repeated),
    )
  let state = Loop(..state, repeats:)
  use added <- result.try(plain(commit_hooked(state, added, session_info.Tool)))
  use #(steer_ts, steering) <- result.try(plain(state.drain_steering()))
  let steering = model_request.stamped_entries(steering, Some(steer_ts))
  use _ <- result.try(
    plain(state.commit(
      [],
      session_info.Model,
      None,
      None,
      conversation.no_follow,
    )),
  )
  let call_replay =
    list.map(replay, fn(input) {
      case input {
        types.Replay(item) -> types.Replay(replay_repair(item))
        other -> other
      }
    })
    |> model_request.stamped_entries(Some(replay_ts))
  case state.quieted() {
    False ->
      run(
        state,
        id,
        model_request.unshift(inputs, [call_replay, results, added, steering]),
        step + 1,
      )
    True ->
      stop_or_continue(
        state,
        id,
        inputs,
        step,
        turn.output,
        [call_replay, results, added, steering],
        steering,
      )
  }
}

fn retry_empty_turn(
  state: Loop,
  request: types.Request,
  answered: Called,
  answer: fn(types.Request) -> Result(Attempt(Called), Failure),
) -> Result(Attempt(Called), Failure) {
  use <- bool.guard(
    !model_request.speechless(answered.turn) || state.allow_empty_reply(),
    Ok(Answered(answered)),
  )
  let nudge = types.User(model_request.speechless_nudge)
  use <- bool.guard(
    !state.publish(view.Retry(
      state.run_id,
      2,
      model_request.speechless_retry,
      0,
    )),
    Error(RunFailed("cancelled")),
  )
  answer(types.Request(..request, input: list.append(request.input, [nudge])))
}

fn run_tool_step(
  state: Loop,
  id: String,
  step: Int,
  attempt: Int,
  limits: types.ImageLimits,
  call_indices: List(#(String, Int)),
  acc: #(
    List(#(transcript.Entry, List(Told), Result(repetition.Cell, Nil))),
    Int,
  ),
  call: types.ToolCall,
) -> Result(
  #(List(#(transcript.Entry, List(Told), Result(repetition.Cell, Nil))), Int),
  String,
) {
  let #(ran, held) = acc
  use binding <- result.try(
    list.find(call_indices, fn(binding) { binding.0 == call.id })
    |> result.replace_error(
      "provider completed a tool call without its output index",
    ),
  )
  let room = limits.clip_budget - held
  use item <- result.map(run_tool(
    state,
    id,
    step,
    attempt,
    binding.1,
    call,
    room,
  ))
  #(
    [item, ..ran],
    held + runtime.clips_held(state.host, limits, [item.0.input]),
  )
}

/// Runs `Stopping` hooks and continues when hooks or steering added input;
/// otherwise finishes the turn cleanly.
fn stop_or_continue(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
  output: List(types.ReplayItem),
  batches: List(List(transcript.Entry)),
  steering: List(transcript.Entry),
) -> Result(Option(String), Failure) {
  case steering {
    [_, ..] -> {
      state.unquiet()
      run(state, id, model_request.unshift(inputs, batches), step + 1)
    }
    [] -> {
      use held <- result.try(plain(stopping(state, output)))
      case held {
        [] ->
          Ok(model_request.external_answer(
            state.external_answer,
            state.quieted(),
            output,
          ))
        _ -> {
          state.unquiet()
          let state = Loop(..state, held: state.held + 1)
          run(
            state,
            id,
            model_request.unshift(inputs, list.append(batches, [held])),
            step + 1,
          )
        }
      }
    }
  }
}

/// Force the session's selected strategy without sending an ordinary assistant turn.
/// The durable transcript remains unchanged; the next request uses the saved projection.
pub fn compact(
  state: Loop,
  inputs: List(transcript.Entry),
) -> Result(Nil, String) {
  force_compact(state, inputs, hook.Manual)
}

fn force_compact(
  state: Loop,
  inputs: List(transcript.Entry),
  trigger: hook.CompactionTrigger,
) -> Result(Nil, String) {
  use _ <- result.try(checkpoint(state))
  // A forced compaction may size the whole history.
  use #(state, inputs) <- result.try(read_whole(state, inputs))
  // `inputs` accumulates newest-first; strategies read chronological history.
  let original_entries = list.reverse(inputs)
  let original = list.map(original_entries, fn(entry) { entry.input })
  use prepared <- result.try(prepare(state, original_entries, trigger))
  let history = prepared.inputs
  // The projection keeps a verbatim tail, so everything before the shared
  // suffix is what the strategy's replacement stands in for.
  let suffix = compaction.common_suffix(original, history)
  let evicted = list.length(inputs) - suffix
  // A source-backed fold can change the projection while its verbatim tail
  // still covers every original input. Report that committed change as well.
  let changed = prepared.compacted || evicted > 0
  let _published = case changed {
    True -> {
      // The summary replaced the history the pinned prompt was cached with.
      case state.pin {
        Pinned(..) -> state.report_pin(None)
        Unpinned -> Nil
      }
      state.publish(view.Compacted(
        prepared.observation,
        evicted,
        model_request.display_text(list.take(
          history,
          list.length(history) - suffix,
        )),
      ))
    }
    False ->
      state.publish(view.note(
        "daemon",
        "history already fits; nothing new to compact",
      ))
  }
  state.report_pin(Some(evicted))
  let prompt = case changed {
    True -> model_request.kernel_prompt(state.prepared)
    False -> request_prompt(state)
  }
  // A forced compaction keeps the default options; an ordinary turn sets effort.
  let compacted =
    request(
      state,
      prompt,
      model_request.match_entries(original_entries, history),
    )
  state.record_context(
    state.profile,
    state.upstream.protocol,
    route(state),
    types.Request(
      ..compacted,
      options: types.Options(
        ..types.defaults,
        shared_instructions: compacted.options.shared_instructions,
      ),
    ),
    prepared.observation,
    prepared.compacted,
  )
  Ok(Nil)
}

/// The summary of `inputs`, newest first like the other entry points, which a
/// rewind removes. `extra` is the user's own wish for what it should keep.
pub fn summarize_branch(
  state: Loop,
  inputs: List(transcript.Entry),
  extra: Option(String),
) -> Result(String, String) {
  let chronological = list.reverse(inputs)
  summarize(
    state,
    chronological,
    compaction.SummaryRequest(
      state.model,
      None,
      list.map(chronological, fn(entry) { entry.input }),
      4096,
      case extra {
        Some(wish) ->
          compaction.branch_summary_instructions
          <> " The user also asks: "
          <> wish
        None -> compaction.branch_summary_instructions
      },
      None,
      compaction.BranchSummary,
    ),
  )
  |> result.map(fn(summary) { summary.text })
  |> result.map_error(fn(error) { error.reason })
}

/// One background call: `request` sent exactly as given — never rebuilt
/// through `prepare`, which could compact or call the summarizer — and
/// recorded under `prefix`. It commits nothing and publishes nothing; it
/// answers the call's usage and its reply's text.
pub type SideReply {
  SideReply(text: String, finish: types.Finish)
}

pub fn side(
  state: CallContext,
  request: types.Request,
  prefix: requests.Prefix,
) -> Result(SideReply, String) {
  auxiliary_turn(state, request, prefix, requests.Side)
  |> result.map(fn(called) {
    SideReply(model_request.visible_text(called.turn), called.turn.finish)
  })
}

pub fn auxiliary(
  state: CallContext,
  request: types.Request,
  prefix: requests.Prefix,
  kind: requests.Kind,
) -> Result(compaction.Answer, String) {
  auxiliary_turn(state, request, prefix, kind)
  |> result.map(fn(called) {
    compaction.Answer(
      called.turn.usage,
      compaction.reply_text(
        model_request.visible_text(called.turn),
        called.turn.finish,
        called.row,
      )
        |> result.map_error(fn(error) { error.reason }),
    )
  })
}

fn auxiliary_turn(
  state: CallContext,
  request: types.Request,
  prefix: requests.Prefix,
  kind: requests.Kind,
) -> Result(Called, String) {
  call(
    state,
    kind,
    request,
    prefix,
    // An extension may supply prefix metadata for a different request.
    requests.input_chain(
      option.unwrap(request.instructions, ""),
      request.tools,
      request.input,
    ),
    // Auxiliary calls do not publish stream events.
    fn(_event) { True },
    fn(_event) { types.Continue },
    fn(_attempt, _event) { types.Continue },
    fn(_attempt) { Nil },
    keep_nothing,
    case kind {
      requests.Title | requests.Side -> attempts
      _ -> 1
    },
    accepted_timeouts: 0,
    restart: None,
  )
  |> result.try(whole)
  |> result.map_error(model_request.describe(state.upstream, request.model, _))
}

/// Start a tool only after its running projection is acknowledged. Remove
/// that projection before committing and publishing the tool result. Hooks
/// may refuse the call or rewrite its arguments; what they add for the model
/// comes back beside the result, and so does the cell a python call ran.
fn run_tool(
  state: Loop,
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
      generation: state.generation,
      run_id: run_id,
      step: step,
      attempt: attempt,
      output_index: output_index,
    )
  case state.progress_running(step, attempt, output_index, call.id, call.name) {
    False -> Error("cancelled before tool execution")
    True -> {
      let invoked = invoke(state, call, clip_room)
      // Drop the running projection before committing the result. A reset
      // racing with that commit must not snapshot the just-finished call.
      state.progress_finish(progress_id)
      use Invoked(call, output, failed, added, halt) <- result.try(invoked)
      use #(timestamp, position) <- result.try(state.commit(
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
      let saved = saved_trace(state, output)
      publish_tool_output(state, call, output, progress_id, position, failed)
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
fn saved_trace(state: Loop, output: types.Input) -> Option(Dynamic) {
  case output {
    types.ToolOutput(_, body, _) ->
      json.parse(body, decode.field("cell_id", decode.string, decode.success))
      |> option.from_result
      |> option.then(journal.saved_trace(
        storage.host(runtime.ledger(state.host)),
        _,
      ))
    _ -> None
  }
}

/// What the model is told in a note: the input it reads and the kind of row
/// that records it.
type Told =
  #(types.Input, transcript.Kind)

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
  state: Loop,
  call: types.ToolCall,
  clip_room: Int,
) -> Result(Invoked, String) {
  // Before the hooks, so they judge the cell that runs.
  let call = runtime.as_cell(state.prepared, call)
  let asked = hook.Call(call.id, call.name, call.arguments, None)
  let started = requests.now()
  use hook.Answer(calling, _, calling_context) <- result.try(hooked(
    state,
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
      case state.acquire() {
        // The model hears why and may go on; a cancelled turn stops at its
        // next checkpoint.
        Error(why) -> Ok(#(model_request.refused(call, why), True))
        Ok(kernel) ->
          runtime.invoke(
            state.host,
            kernel,
            call,
            state.upstream.images,
            clip_room,
          )
      }
  })
  let body = case output {
    types.ToolOutput(_, body, _) -> body
    _ -> ""
  }
  let hook.Answer(called, by, called_context) =
    runtime.hook(
      state.prepared,
      hook.Called(
        hook.Call(..asked, arguments: call.arguments),
        body,
        started,
        requests.now(),
      ),
    )
  note(state, called)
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
fn hooked(state: Loop, event: hook.Event) -> Result(hook.Answer, String) {
  let answer = runtime.hook(state.prepared, event)
  note(state, answer.verdict)
  case answer.verdict.halt {
    Some(reason) -> Error("stopped by a hook: " <> reason)
    None -> Ok(answer)
  }
}

fn note(state: Loop, verdict: hook.Verdict) -> Nil {
  list.each(verdict.notes, fn(text) { state.publish(view.note("hook", text)) })
}

fn commit_hooked(
  state: Loop,
  told: List(Told),
  stage: conversation.Stage,
) -> Result(List(transcript.Entry), String) {
  case told {
    [] -> Ok([])
    _ -> {
      let inputs = list.map(told, fn(item) { item.0 })
      let kinds = list.index_map(told, fn(item, offset) { #(offset, item.1) })
      state.commit(
        inputs,
        stage,
        None,
        None,
        conversation.Follow(..conversation.no_follow, kinds:),
      )
      |> result.map(fn(committed) {
        model_request.stamped_entries(inputs, Some(committed.0))
      })
    }
  }
}

fn given_told(given: hook.Given) -> Told {
  transcript.note_row(given.by, given.text)
}

/// Asks the hooks about a turn's newest user message before its first model
/// call. Their context goes ahead of that call; a block (`None`) ends the
/// turn after telling the user why. The message was committed before any
/// hook saw it, so it stays in the transcript.
fn prompted(
  state: Loop,
  inputs: List(transcript.Entry),
  step: Int,
) -> Result(Option(List(transcript.Entry)), String) {
  case step, inputs {
    0, [transcript.Entry(input: types.User(text), ..), ..]
    | 0, [transcript.Entry(input: types.UserImage(text, _), ..), ..]
    -> {
      use hook.Answer(verdict, _, given) <- result.try(hooked(
        state,
        hook.Prompted(text, state.human_prompt),
      ))
      case verdict.block {
        Some(reason) -> {
          state.publish(view.note(
            "hook",
            "prompt blocked by a hook: " <> reason,
          ))
          Ok(None)
        }
        None -> {
          let added = list.map(given, given_told)
          use added <- result.try(commit_hooked(
            state,
            added,
            session_info.Model,
          ))
          Ok(Some(model_request.unshift(inputs, [added])))
        }
      }
    }
    _, _ -> Ok(Some(inputs))
  }
}

/// Asks the hooks when the model ends its turn without a tool call. A block
/// or context becomes the next input and the turn goes on, at most
/// `max_held` times.
fn stopping(
  state: Loop,
  output: List(types.ReplayItem),
) -> Result(List(transcript.Entry), String) {
  use <- bool.guard(when: state.held >= max_held, return: Ok([]))
  let reply =
    output
    |> list.map(message_content.output_text)
    |> list.filter(fn(text) { text != "" })
    |> string.join("\n\n")
  let awaiting = case
    runtime.observe_loaded(state.host, state.session, waiting: 5000)
  {
    Ok(runtime_state.LoadedObservation(kernel: Some(observed), ..)) ->
      python.awaits_wake(observed)
    _ -> False
  }
  use hook.Answer(verdict, by, given) <- result.try(hooked(
    state,
    hook.Stopping(reply, state.held, state.quieted(), awaiting),
  ))
  let block = option.map(verdict.block, hook.Given(by, _))
  let held = list.map(list.append(option.values([block]), given), given_told)
  commit_hooked(state, held, session_info.Model)
}

fn publish_tool_output(
  state: Loop,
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
          state.publish(view.CountedTool(
            call,
            body,
            progress_id,
            position,
            failed,
            tool_count.running_total(runtime.ledger(state.host), state.session),
          ))
        None ->
          state.publish(view.Failure(
            Some(state.run_id),
            view.ToolPublicationFailed,
            "committed tool result identity could not be observed",
          ))
      }
    }
    _ -> True
  }
  Nil
}

const max_held = 8

/// The repair the host applies to each replay item before a model sees it:
/// the items it projects from a transcript and the calls a turn sends back.
/// Every session runs the python tool, so it is the python tool's
/// (`sdk/python_repair`).
pub fn replay_repair(item: types.ReplayItem) -> types.ReplayItem {
  python_repair.replay_item(item)
}

/// A checkpoint event a client may refuse; a refusal ends the turn cancelled.
fn checkpoint(state: Loop) -> Result(Nil, String) {
  compaction.require(state.publish(view.Checkpoint), "cancelled")
}

/// Tells the session once per run that its strategy sends requests over the
/// trigger because a fold cannot make room, so the cause is seen rather than
/// guessed from a growing context.
fn warn_small(
  state: Loop,
  observation: Option(compaction.Observation),
) -> Loop {
  case observation, state.warned_small {
    Some(compaction.Observation(status: "window_too_small", source:, ..)), False
    -> {
      let _published = state.publish(view.note("compaction", source))
      Loop(..state, warned_small: True)
    }
    _, _ -> state
  }
}

/// The request this turn or a forced compaction prepares: its scoped strategy
/// view of `original`, the chronological history.
fn prepare(
  state: Loop,
  original_entries: List(transcript.Entry),
  trigger: hook.CompactionTrigger,
) -> Result(compaction.Prepared, String) {
  let original = list.map(original_entries, fn(entry) { entry.input })
  runtime.prepare_view_scoped(
    state.host,
    state.prepared,
    state.model,
    model_request.request_source(state.upstream, state.model),
    Some(state.upstream),
    model_request.prompt_text(request_prompt(state)),
    summarize(state, original_entries, _),
    original,
    trigger != hook.Automatic,
    state.report_compacting,
    fn(rows) {
      rows
      |> list.reverse
      |> list.map(fn(row: transcript.SourcedEntry) {
        transcript.Entry(..row.entry, source: Some(row.source))
      })
      |> projection.entries_for_model(
        state.profile,
        state.upstream.protocol,
        replay_repair,
      )
      // The projection answers newest first, as the session keeps history.
      |> result.map(fn(entries) {
        model_request.sizing_history(list.reverse(entries))
      })
    },
    fn() { cached(state) },
    Some(sizing(state, original_entries)),
    compaction_hooks.lifecycle(
      compaction_hooks.Session(
        state.prepared,
        state.publish,
        state.report_compacting,
      ),
      trigger,
      list.length(original),
      fn(folding, question) {
        ask_before_fold(state, original_entries, folding, question)
      },
    ),
  )
}

/// A PreCompact hook's question, asked at the end of the request the fold
/// starts from, as a replayed summary is.
fn ask_before_fold(
  state: Loop,
  original_entries: List(transcript.Entry),
  folding: compaction.Folding,
  question: String,
) -> Result(String, String) {
  use <- bool.guard(
    !folding.summarizes,
    Error("this fold writes no summary to steer"),
  )
  use <- bool.guard(
    state.overflowed,
    Error("the provider refused the request as too long"),
  )
  use shown <- result.try(folding.request())
  summarize(
    state,
    original_entries,
    compaction.SummaryRequest(
      state.model,
      None,
      [],
      hook_answer_tokens,
      question,
      Some(shown.inputs),
      compaction.HookQuestion,
    ),
  )
  |> result.map(fn(summary) { summary.text })
  |> result.map_error(fn(error) { error.reason })
}

const hook_answer_tokens = 4096

/// The route this turn's sizes are learned and estimated for.
fn route(state: Loop) -> size.Route {
  clip_cost.route(state.upstream.endpoint, state.model, state.upstream.images)
}

/// How big this turn's requests and rows are: the provider's count of a
/// request when its route has a count endpoint, else the usage it reported
/// for the last request plus an estimate of what arrived since; each row
/// from the reported usage of the calls that wrote and first sent it.
fn sizing(
  state: Loop,
  original_entries: List(transcript.Entry),
) -> compaction.Sizing {
  let route = route(state)
  let prompt = request_prompt(state)
  // A count that fails, or a provider extension's encoder that raises, only
  // leaves the request to the reported and estimated sizes.
  let counted = fn(inputs) {
    use count <- option.then(state.upstream.count)
    use matched <- option.then(
      matched_entries(state, original_entries, inputs) |> option.from_result,
    )
    let request = request(state, prompt, matched)
    case albedo_protect.attempt(fn() { count(request) }) {
      Ok(Ok(tokens)) -> Some(tokens)
      Ok(Error(_)) -> None
      Error(crash) -> {
        log.warning("token count raised: " <> crash)
        None
      }
    }
  }
  compaction.Sizing(
    request: fn(inputs) {
      measured.request_size(
        counted(inputs),
        state.reported,
        inputs,
        size.estimate(route, _),
        fn() {
          let empty = request(state, prompt, [])
          size.estimate_request(
            route,
            option.unwrap(empty.instructions, ""),
            empty.tools,
            inputs,
          )
        },
      )
    },
    rows: fn(rows) {
      row_sizes(runtime.ledger(state.host), state.session, route, rows)
    },
    history: fn() { model_request.sizing_history(original_entries) },
    image: fn(width, height) { size.estimate_image(route, width, height) },
  )
}

/// Each of `inputs` as reported usage priced the row it came from, else
/// estimated.
pub fn row_sizes(
  ledger: store.Store,
  session: String,
  route: size.Route,
  rows: List(compaction.Row),
) -> List(size.Size) {
  model_request.row_sizes(ledger, session, route, rows)
}

/// The event a stream let through that carried its first output announces
/// the answer.
fn first_output(
  control: types.Control,
  silent: Bool,
  trace: stream_trace.Trace,
  kind: requests.Kind,
  publish: fn(view.Event) -> Bool,
) -> types.Control {
  use <- bool.guard(
    when: control != types.Continue || !silent || !stream_trace.answered(trace),
    return: control,
  )
  responding(kind, publish)
}

/// A provider that answers whole streams no output to announce.
fn whole_output(
  outcome: Result(types.Turn, types.Error),
  trace: stream_trace.Trace,
  kind: requests.Kind,
  publish: fn(view.Event) -> Bool,
) -> Nil {
  use <- bool.guard(
    when: stream_trace.answered(trace) || !model_request.has_output(outcome),
    return: Nil,
  )
  let _control = responding(kind, publish)
  Nil
}

/// Tells the session a turn's model began to answer; compaction and auxiliary
/// calls answer no one.
fn responding(
  kind: requests.Kind,
  publish: fn(view.Event) -> Bool,
) -> types.Control {
  use <- bool.guard(when: kind != requests.Turn, return: types.Continue)
  case publish(view.Responding) {
    True -> types.Continue
    False -> types.Stop
  }
}

/// Streams one provider call, recording one provider request per attempt: what
/// it cost, how it ended, and the prefix identity it went out with. The row
/// id of the attempt that succeeded is answered so its transcript seq can be
/// attached once committed, with the call as it went out. A row that cannot
/// be written is logged and skipped, never a failed turn. Attempts count from
/// `first`; a retryable failure after the stream showed output keeps that
/// output through `salvage` and resumes instead of retrying.
fn call(
  state: CallContext,
  kind: requests.Kind,
  request: types.Request,
  prefix: requests.Prefix,
  input_chain: String,
  publish: fn(view.Event) -> Bool,
  on_event: fn(types.Event) -> types.Control,
  progress_event: fn(Int, types.Event) -> types.Control,
  reset_progress: fn(Int) -> Nil,
  salvage: fn(String) -> Result(#(Int, List(types.Input)), String),
  first: Int,
  accepted_timeouts accepted_timeouts: Int,
  restart restart: Option(turn.Latch),
) -> Result(Attempt(Called), types.Error) {
  retry_stream(
    fn(attempt) {
      let started_event = case kind {
        requests.Summarizer -> view.Checkpoint
        _ -> view.ProviderStarted
      }
      let gate = option.map(restart, turn.begin_request)
      use _ <- result.try(case publish(started_event) {
        True -> Ok(Nil)
        False -> Error(types.Cancelled)
      })
      // a restart at ProviderStarted never reached the provider.
      use <- bool.guard(
        option.map(restart, turn.restart_pending) |> option.unwrap(False),
        Error(types.Cancelled),
      )
      // Resolved once per attempt: calibration, this call's own included,
      // can move the limit before the call is reported or restored, so the
      // request streamed is the one reported and recorded.
      let request = extension.as_sent(state.upstream, request)
      let started = requests.now()
      let trace = stream_trace.new(started)
      let streamed =
        state.upstream.stream(request, fn(event) {
          let silent = !stream_trace.answered(trace)
          stream_trace.observe(trace, event, requests.now())
          model_request.forward_stream_event(
            gate,
            event,
            on_event,
            progress_event,
            attempt,
          )
          |> first_output(silent, trace, kind, publish)
        })
      let outcome = model_request.claim_stream_result(gate, streamed)
      whole_output(outcome, trace, kind, publish)
      let finished = requests.now()
      let reported = stream_trace.reported(trace)
      // A failed call costs what its stream last metered.
      let usage = case streamed {
        Ok(turn) -> turn.usage
        Error(_) -> reported.usage
      }
      let marks = state.upstream.cache_marks(request)
      // The account label is read after the attempt: rotation records which
      // account served while the request streams.
      let row =
        requests.record(
          state.ledger,
          requests.Call(
            state.session,
            kind,
            state.profile,
            types.protocol_name(state.upstream.protocol)
              <> ":"
              <> state.upstream.endpoint,
            state.upstream.account(),
            request.model,
            option.map(request.options.effort, types.effort_name),
            started,
            finished,
            case
              option.map(restart, turn.restart_pending) |> option.unwrap(False)
            {
              True ->
                requests.Failed(None, "restarted to include a new message")
              False -> requests.outcome(outcome)
            },
            usage,
            prefix,
            marks,
            state.run_id,
            input_chain,
            stream_trace.streamed(trace),
            reported,
            request.max_output_tokens,
            request.options.output_room,
          ),
        )
      let row = case row {
        Ok(id) -> Some(id)
        Error(error) -> {
          log.warning(
            "provider request record failed for session "
            <> state.session
            <> ": "
            <> error,
          )
          None
        }
      }
      let sent =
        extension.SentCall(
          request,
          prefix,
          usage,
          marks,
          state.profile,
          state.upstream.endpoint,
          state.upstream.protocol,
          started,
          finished,
        )
      // Extensions hear a turn's call as sent, never a rebuilt one.
      report_sent_turn(kind, outcome, state, sent)
      case outcome {
        Ok(turn) -> Ok(Called(attempt, row, turn, sent))
        Error(error) -> Error(error)
      }
    },
    publish,
    state.run_id,
    reset_progress,
    salvage,
    backoff,
    first,
    accepted_timeouts,
  )
  |> restart_or(restart)
}

fn report_sent_turn(
  kind: requests.Kind,
  outcome: Result(types.Turn, types.Error),
  state: CallContext,
  sent: extension.SentCall,
) -> Nil {
  case kind, outcome {
    requests.Turn, Ok(_) ->
      case state.report_call {
        Some(report) -> report(sent)
        None -> Nil
      }
    _, _ -> Nil
  }
}

fn restart_or(
  outcome: Result(Attempt(a), types.Error),
  restart: Option(turn.Latch),
) -> Result(Attempt(a), types.Error) {
  use <- bool.guard(
    when: option.map(restart, turn.take_request_restart) |> option.unwrap(False),
    return: Ok(Restarted),
  )
  outcome
}

/// One provider call that ended: the attempt that made it, the request row
/// that it left, the turn that it settled, and the call as it went out.
type Called {
  Called(
    attempt: Int,
    row: Option(Int),
    turn: types.Turn,
    sent: extension.SentCall,
  )
}

/// How a provider call ended for its turn.
pub type Attempt(a) {
  Answered(a)
  Restarted
  /// The stream broke after it showed output; `kept` is what was committed
  /// of it, and the turn goes on from there at attempt `next`.
  Resumed(
    timestamp: Int,
    kept: List(types.Input),
    next: Int,
    accepted_timeouts: Int,
  )
}

/// For calls that keep nothing a broken stream showed, so never resume.
fn keep_nothing(_reason: String) -> Result(#(Int, List(types.Input)), String) {
  Ok(#(0, []))
}

/// The answer of a call that cannot resume.
fn whole(called: Attempt(a)) -> Result(a, types.Error) {
  case called {
    Answered(value) -> Ok(value)
    Resumed(..) -> Error(types.UnexpectedEnd)
    Restarted -> Error(types.Cancelled)
  }
}

/// A request the provider refused as too long, for the model's window or its
/// own size limit, is compacted with the session's strategy and sent once
/// more; a second refusal, or no strategy to compact with, ends the turn with
/// the first.
fn overflowed(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
  called: Result(a, Failure),
  otherwise: fn() -> Result(Option(String), Failure),
) -> Result(Option(String), Failure) {
  case called, state.overflowed {
    Error(ProviderFailed(types.Refused(types.ContextTooLong, ..), _) as failure),
      False
    -> {
      let _published =
        state.publish(view.note(
          "daemon",
          "the provider said the request is too long for the model; compacting and sending it again",
        ))
      let state = Loop(..state, overflowed: True)
      case force_compact(state, inputs, hook.Overflow) {
        Ok(Nil) -> converse(Loop(..state, reported: None), id, inputs, step)
        Error(_) -> Error(failure)
      }
    }
    _, _ -> otherwise()
  }
}

/// The turn's history as `items`, what the strategy prepared from it, may
/// be compared with it: with the rows before the cut they could match read
/// in, or read whole.
fn exact(
  state: Loop,
  inputs: List(transcript.Entry),
  items: List(types.Input),
) -> Result(#(Loop, List(transcript.Entry)), String) {
  case state.window {
    Some(window) ->
      case history_prefix.exact(window, inputs, items) {
        Ok(Some(inputs)) -> Ok(#(state, inputs))
        Ok(None) -> read_whole(state, inputs)
        Error(error) -> Error(error)
      }
    None -> Ok(#(state, inputs))
  }
}

/// The turn's history with the rows before its cut read in.
fn read_whole(
  state: Loop,
  inputs: List(transcript.Entry),
) -> Result(#(Loop, List(transcript.Entry)), String) {
  case state.window {
    Some(window) ->
      history_prefix.whole(window, inputs)
      |> result.map(fn(inputs) { #(Loop(..state, window: None), inputs) })
    None -> Ok(#(state, inputs))
  }
}

/// Whether the request's shared suffix with the history reaches past the
/// newest input before the cut, into placeholders that stand for inputs it
/// might have matched too.
fn reaches_cut(state: Loop, prefix: requests.Prefix) -> Bool {
  case state.window, prefix.replaced {
    Some(window), Some(replaced) -> replaced < history_prefix.count(window)
    _, _ -> False
  }
}

/// `match_entries` of chronological `original_entries` against `kept`, read
/// whole first when `kept` could match an input before the cut.
fn matched_entries(
  state: Loop,
  original_entries: List(transcript.Entry),
  kept: List(types.Input),
) -> Result(List(transcript.Entry), String) {
  use #(_, inputs) <- result.map(exact(
    state,
    list.reverse(original_entries),
    kept,
  ))
  model_request.match_entries(list.reverse(inputs), kept)
}

/// The seqs of this session's transcript rows a request carried.
fn sent_rows(state: Loop, entries: List(transcript.Entry)) -> List(Int) {
  list.filter_map(entries, fn(entry) {
    case entry.source {
      Some(transcript.SourceRef(session, seq)) if session == state.session ->
        Ok(seq)
      _ -> Error(Nil)
    }
  })
}

/// Goes on with an answered call; a resumed one starts the step again from
/// history that ends with what its broken stream showed.
fn go_on(
  state: Loop,
  id: String,
  inputs: List(transcript.Entry),
  step: Int,
  called: Attempt(a),
  answered: fn(a) -> Result(Option(String), Failure),
) -> Result(Option(String), Failure) {
  case called {
    Answered(value) -> answered(value)
    Restarted -> {
      use #(timestamp, steering) <- result.try(plain(state.drain_steering()))
      let steering = model_request.stamped_entries(steering, Some(timestamp))
      use _ <- result.try(plain(checkpoint(state)))
      converse(state, id, model_request.unshift(inputs, [steering]), step)
    }
    Resumed(timestamp, kept, next, accepted_timeouts) -> {
      use kept <- result.try(
        kept
        |> list.reverse
        |> model_request.stamped_entries(Some(timestamp))
        |> projection.entries_for_model(
          state.profile,
          state.upstream.protocol,
          replay_repair,
        )
        |> plain,
      )
      run(
        Loop(..state, spent: next - 1, accepted_timeouts:),
        id,
        model_request.unshift(inputs, [list.reverse(kept)]),
        step + 1,
      )
    }
  }
}

/// How the cached count of a turn's call fades, by the cache table's entry
/// for where it went and the request ledger's measure of its head.
fn fading(state: Loop, sent: extension.SentCall) -> Option(cache_fade.Fade) {
  cache_fade.fade(
    cache_ttl.for_call(state.profile, sent.endpoint, sent.request.model),
    sent.marks,
    sent.usage,
    fn() {
      requests.head_tokens(
        runtime.ledger(state.host),
        state.profile,
        sent.request.model,
        sent.prefix.head_hash,
      )
    },
    sent.started_ms,
    sent.finished_ms,
  )
}

/// Attempts per provider call. Waits double from 250ms, so the last retry
/// comes about 32s after the first failure: long enough to outlast a network
/// handoff or a host whose ephemeral ports sit in TIME_WAIT.
const attempts = 8

/// Retries for a call that timed out after the provider accepted it. The
/// provider was generating, and billing, the whole time, and the identical
/// request most likely thinks just as long again, so it gets one more go.
const accepted_timeout_retries = 1

/// Reissue transient transport and gateway failures. A failed attempt that
/// showed nothing is sent again as it was; one that showed output keeps it
/// through `salvage`, and the call resumes from it instead. `sleep` waits
/// out each backoff; the loop passes `backoff`.
pub fn retry_stream(
  run: fn(Int) -> Result(a, types.Error),
  publish: fn(view.Event) -> Bool,
  run_id: String,
  reset_progress: fn(Int) -> Nil,
  salvage: fn(String) -> Result(#(Int, List(types.Input)), String),
  sleep: fn(Int) -> Nil,
  attempt: Int,
  accepted_timeouts: Int,
) -> Result(Attempt(a), types.Error) {
  case run(attempt) {
    Ok(value) -> Ok(Answered(value))
    Error(error) -> {
      let accepted = model_request.accepted_timeout(error)
      let accepted_timeouts = case accepted {
        True -> accepted_timeouts + 1
        False -> accepted_timeouts
      }
      use <- bool.guard(
        when: attempt >= attempts
          || !model_request.retryable(error)
          || accepted_timeouts > accepted_timeout_retries,
        return: Error(error),
      )
      let reason = case accepted {
        True -> "provider went silent after accepting the request"
        False -> "transient provider request failure"
      }
      let delay = int.bitwise_shift_left(250, attempt - 1)
      // Before the retry notice, which discards the attempt's live output.
      let #(salvage_ts, kept) = case salvage(reason) {
        Ok(kept) -> kept
        Error(error) -> {
          log.warning(
            "keeping a broken stream's output failed for run "
            <> run_id
            <> ": "
            <> error,
          )
          #(0, [])
        }
      }
      use <- bool.guard(
        when: !publish(view.Retry(run_id, attempt + 1, reason, delay)),
        return: Error(types.Cancelled),
      )
      reset_progress(attempt)
      sleep(delay)
      case kept {
        [] ->
          retry_stream(
            run,
            publish,
            run_id,
            reset_progress,
            salvage,
            sleep,
            attempt + 1,
            accepted_timeouts,
          )
        kept -> Ok(Resumed(salvage_ts, kept, attempt + 1, accepted_timeouts))
      }
    }
  }
}

/// Wait out a retry's backoff, or less once the run is stopped. A stop raises
/// the worker's latch and wakes it (`turn.cancel` and `turn.cancel_call`), so
/// the wait ends at once and the next attempt finds the run cancelled, rather
/// than holding an interrupted turn for up to 16 s.
pub fn backoff(delay_ms: Int) -> Nil {
  let _woken =
    process.new_selector()
    |> turn.select_stop(Nil)
    |> process.selector_receive(albedo_clock.delay_ms(delay_ms))
  Nil
}

fn request_prompt(state: Loop) -> Prompt {
  prompt_for(state.pin, state.prepared)
}

/// The prompt a request carries: the pinned one while a pin holds, else the
/// kernel's current one.
fn prompt_for(pin: Pin, kernel: runtime.Prepared) -> Prompt {
  case pin {
    Pinned(prompt, _) ->
      model_request.prompt_of(prompt.instructions, prompt.context)
    Unpinned -> model_request.kernel_prompt(kernel)
  }
}

/// The request this loop state implies for one prepared history: its model,
/// tools, and effort setting.
fn request(
  state: Loop,
  prompt: Prompt,
  history: List(transcript.Entry),
) -> types.Request {
  model_request.request_for(
    state.model,
    state.effort,
    state.prepared,
    state.upstream.images,
    prompt,
    state.rendered,
    history,
  )
}

/// Keeps the pin while compaction has replaced no further inputs. More
/// replaced inputs mean compaction rewrote history, so the cached prompt is
/// already lost: the pin is dropped and the current system prompt is used.
fn settle_pin(
  state: Loop,
  original: List(types.Input),
  history: List(types.Input),
) -> #(Loop, List(types.Input)) {
  let pin = settled(state.pin, original, history)
  case state.pin, pin {
    Pinned(_, None), Pinned(_, head) -> state.report_pin(head)
    Pinned(_, Some(_)), Unpinned -> state.report_pin(None)
    _, _ -> Nil
  }
  #(Loop(..state, pin:), history)
}

/// The pin a request for `history`, projected from `original`, is sent
/// under. Strategies may rebuild recap text every request, but the count of
/// original inputs they stand in for only grows when compaction runs, so a
/// pin's first request records that count and a later, larger one drops it.
fn settled(
  pin: Pin,
  original: List(types.Input),
  history: List(types.Input),
) -> Pin {
  case pin {
    Unpinned -> Unpinned
    Pinned(prompt, baseline) -> {
      let head =
        list.length(original) - compaction.common_suffix(original, history)
      case baseline {
        None -> Pinned(prompt, Some(head))
        Some(previous) if previous == head -> pin
        Some(_) -> Unpinned
      }
    }
  }
}

/// The request a turn call sends for `original`, the chronological history,
/// and its prefix identity, built as `run` builds it but projected under the
/// strategy's saved state without ever compacting: building it writes
/// nothing and calls no model. Whether it is the request an earlier call
/// sent is for the caller to judge, by comparing their prefix identities.
pub fn rebuild(
  host: runtime.Runtime,
  kernel: runtime.Prepared,
  model: String,
  effort: Option(types.Effort),
  pin: Pin,
  upstream: extension.Upstream,
  original: List(transcript.Entry),
) -> Result(#(types.Request, requests.Prefix), String) {
  rebuild_observed(
    host,
    kernel,
    model,
    effort,
    pin,
    upstream,
    original,
    None,
    None,
  )
  |> result.map(fn(rebuilt) { #(rebuilt.0, rebuilt.1) })
}

/// `rebuild` with what the strategy observed preparing the request, which an
/// inspector shows beside it. `reported` is the input the provider reported
/// for the request being rebuilt, when the caller knows it: the observation
/// then sizes it by that number instead of an estimate.
pub fn rebuild_observed(
  host: runtime.Runtime,
  kernel: runtime.Prepared,
  model: String,
  effort: Option(types.Effort),
  pin: Pin,
  upstream: extension.Upstream,
  original_entries: List(transcript.Entry),
  reported: Option(Int),
  history_upper: Option(Int),
) -> Result(
  #(types.Request, requests.Prefix, Option(compaction.Observation)),
  String,
) {
  let original = list.map(original_entries, fn(entry) { entry.input })
  let project = fn(sizing) {
    runtime.project_view_scoped(
      host,
      kernel,
      model,
      model_request.request_source(upstream, model),
      Some(upstream),
      model_request.prompt_text(prompt_for(pin, kernel)),
      original,
      sizing,
      history_upper,
    )
  }
  use prepared <- result.try(project(None))
  // The reported input measured the projection that call sent, and nothing
  // else a strategy sizes while projecting (the prompt alone, a candidate
  // fold): those stay estimated, so projecting again sizes them apart.
  use prepared <- result.map(case reported {
    None -> Ok(prepared)
    Some(tokens) -> {
      let estimated =
        compaction.estimated_sizing(
          clip_cost.route(upstream.endpoint, model, upstream.images),
          model_request.prompt_text(prompt_for(pin, kernel)),
          runtime.tools(kernel),
        )
      project(Some(
        compaction.Sizing(..estimated, request: fn(inputs) {
          case inputs == prepared.inputs {
            True -> size.total([size.Measured(tokens, size.ReportedUsage)])
            False -> estimated.request(inputs)
          }
        }),
      ))
    }
  })
  let history = prepared.inputs
  let prompt = prompt_for(settled(pin, original, history), kernel)
  let #(prefix_original, rendered) =
    model_request.request_entries(
      original_entries,
      upstream.images,
      python_view.fresh(),
    )
  let #(_, view) =
    model_request.projected_history(
      original_entries,
      original,
      history,
      prefix_original,
      upstream.images,
      rendered,
    )
  let request =
    model_request.rendered_request(
      model,
      effort,
      kernel,
      upstream.images,
      prompt,
      view,
    )
  #(
    request,
    model_request.request_prefix(request, prefix_original, prepared.observation),
    prepared.observation,
  )
}

fn summarize(
  state: Loop,
  original_entries: List(transcript.Entry),
  request: compaction.SummaryRequest,
) -> Result(compaction.Summary, compaction.SummaryError) {
  let compaction.SummaryRequest(
    model,
    previous,
    evicted,
    max_output_tokens,
    _,
    replay,
    _,
  ) = request
  let compaction.SummaryPrompt(instructions, task) =
    compaction.summary_prompt(request, state.prepared.compaction_policy)
  use <- bool.guard(
    task != None && replay != None,
    Error(compaction.Failed(
      "a custom compaction system prompt requires a standalone request with source history",
    )),
  )
  let kept = option.unwrap(replay, evicted)
  use matched <- result.try(
    matched_entries(state, original_entries, kept)
    |> result.map_error(compaction.Failed),
  )
  let summary_request = case replay {
    Some(_) ->
      model_request.replayed_summary(
        model,
        state.effort,
        state.prepared,
        state.upstream.images,
        request_prompt(state),
        state.rendered,
        matched,
        case request.purpose {
          compaction.HookQuestion -> "hook"
          _ -> "compaction"
        },
        instructions,
      )
    None ->
      model_request.separate_summary(
        model,
        state.prepared,
        state.upstream.images,
        state.rendered,
        previous,
        matched,
        instructions,
        task,
      )
  }
  let summary_request =
    types.Request(..summary_request, max_output_tokens: Some(max_output_tokens))
  state.report_compacting(compaction.CallStarted)
  let prefix =
    requests.direct_prefix(
      option.unwrap(summary_request.instructions, ""),
      summary_request.tools,
      summary_request.input,
    )
  let outcome =
    call(
      call_context(state),
      requests.Summarizer,
      summary_request,
      prefix,
      requests.input_chain_from_head(prefix.head_hash, summary_request.input),
      state.publish,
      fn(_) { types.Continue },
      fn(_, _) { types.Continue },
      fn(_) { Nil },
      keep_nothing,
      1,
      accepted_timeouts: 0,
      restart: None,
    )
    |> result.try(whole)
    |> result.map_error(fn(error) {
      compaction.Failed(
        "summarizer provider request failed: "
        <> model_request.describe(state.upstream, model, error),
      )
    })
  state.report_compacting(compaction.CallFinished)
  use called <- result.try(outcome)
  compaction.reply_text(
    model_request.visible_text(called.turn),
    called.turn.finish,
    called.row,
  )
}

/// Whether the provider still holds the session's last turn request in its
/// cache, so a request that extends it reads that prefix: the same model and
/// head as a request sent now, sent or kept warm inside the lifetime its
/// cache marks or the cache table give, with a tenth spare. Once that cache
/// is gone, extending the request would pay full price for all of it, tail
/// included. A provider whose cache has no clock never counts as cached, and
/// neither does one that just refused the request as too long: replaying it
/// would be refused the same.
fn cached(state: Loop) -> Bool {
  use <- bool.guard(state.overflowed, False)
  let now = request(state, request_prompt(state), [])
  let head =
    requests.direct_prefix(option.unwrap(now.instructions, ""), now.tools, [])
    |> fn(prefix) { prefix.head_hash }
  case requests.last_turn(runtime.ledger(state.host), state.session) {
    Ok(Some(#(turn, pings))) -> {
      let entry =
        cache_ttl.for_call(state.profile, state.upstream.endpoint, now.model)
      let latest = list.last(pings) |> result.unwrap(turn)
      let since = case cache_ttl.from_start(entry) {
        True -> latest.started_ms
        False -> latest.finished_ms
      }
      let marks = list.map(turn.cache_marks, fn(mark) { mark.ttl_seconds })
      case cache_ttl.lifetime(marks, entry) {
        None -> False
        Some(_) if turn.model != now.model -> False
        Some(_) if turn.head_hash != head -> False
        Some(seconds) -> requests.now() < since + seconds * 900
      }
    }
    _ -> False
  }
}
