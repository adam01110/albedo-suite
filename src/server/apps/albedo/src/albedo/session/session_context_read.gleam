//// The prepared request a client reads at rest (albedo-suite): a released
//// session's last request rebuilt beside the actor, or a preview of the first
//// one. The session actor owns the two messages that report back, through
//// `Hooks`.

import albedo/context/provider_request
import albedo/history/conversation
import albedo/kernel as python
import albedo/observation/context_snapshot
import albedo/observation/events as view
import albedo/runtime
import albedo/runtime/clip_cost
import albedo/session/session_progress
import albedo/session/session_provider
import albedo/session/session_state.{type State}
import albedo/session/turn
import albedo/storage/requests
import albedo/usage/usage
import gleam/erlang/process
import gleam/option.{None, Some}

/// The session messages a context read answers with.
pub type Hooks(message) {
  Hooks(
    composed: fn(Result(runtime.Prepared, python.Error)) -> message,
    rebuilt: fn(context_snapshot.Snapshot) -> message,
  )
}

/// The prepared request a client reads at rest. A released session holds none
/// (its actor keeps no request sections), so the last turn call is rebuilt from
/// the transcript, as the cache warmer does after a restart, and kept until the
/// next release or history eviction so a polling client does not rebuild it.
/// The rebuild projects the whole history and can outlast a reader's wait, so
/// it runs beside the actor and readers see a pending snapshot until it lands
/// (albedo-suite). A session without a composition, as after a daemon
/// restart, asks for one first.
pub fn read(
  state: State(message),
  hooks: Hooks(message),
) -> #(State(message), context_snapshot.Snapshot) {
  case
    context_snapshot.identity(state.context),
    turn.running(state.activity),
    state.kernel
  {
    None, None, None ->
      case state.suite.composing_context, session_state.composition(state) {
        True, _ -> #(state, rebuilding_context())
        False, Some(composition) -> #(
          rebuild_context(state, composition, hooks),
          rebuilding_context(),
        )
        False, None -> {
          let self = state.self
          runtime.prepare_session_async(
            state.host,
            state.info.id,
            state.info.cwd,
            fn(result) { process.send(self, hooks.composed(result)) },
          )
          #(
            session_state.State(
              ..state,
              suite: session_state.Suite(..state.suite, composing_context: True),
            ),
            rebuilding_context(),
          )
        }
      }
    _, _, _ -> #(state, state.context)
  }
}

fn rebuilding_context() -> context_snapshot.Snapshot {
  context_snapshot.pending("rebuilding the last request; reading again shortly")
}

/// Rebuilds the last request, or previews the first, in a process of its own
/// that answers with `ContextRebuilt`. The worker's copy of the state is its
/// own: the history it loads and any credentials it refreshes go with it.
fn rebuild_context(
  state: State(message),
  composition: runtime.Prepared,
  hooks: Hooks(message),
) -> State(message) {
  let self = state.self
  process.spawn_unlinked(fn() {
    process.send(self, hooks.rebuilt(rebuilt_context(state, composition)))
  })
  session_state.State(
    ..state,
    suite: session_state.Suite(..state.suite, composing_context: True),
  )
}

fn rebuilt_context(
  state: State(message),
  composition: runtime.Prepared,
) -> context_snapshot.Snapshot {
  // Upstream's in-actor rebuild, run here on the worker's copy of the state.
  let #(state, snapshot) = session_progress.context_read(state)
  case context_snapshot.identity(snapshot) {
    Some(_) -> snapshot
    None -> preview_context(state, composition)
  }
}

/// What a session that has sent nothing would send first: its instructions
/// and tools around an empty conversation (albedo-suite). Kept like a rebuilt
/// request until the first turn records the real one. A session whose last
/// turn used another model stays pending: an empty conversation would
/// misstate it.
fn preview_context(
  state: State(message),
  composition: runtime.Prepared,
) -> context_snapshot.Snapshot {
  let unsent = fn(reason) {
    context_snapshot.pending("cannot preview the first request: " <> reason)
  }
  case requests.last_turn(runtime.ledger(state.host), state.info.id) {
    Ok(None) ->
      case session_provider.configured_client(state) {
        Error(reason) -> unsent(reason)
        Ok(#(state, upstream)) ->
          case
            provider_request.rebuild_observed(
              state.host,
              composition,
              state.info.model,
              upstream.resolved_effort,
              state.pin,
              upstream,
              [],
              None,
              None,
            )
          {
            Error(reason) -> unsent(reason)
            Ok(#(request, _, observation)) ->
              context_snapshot.from_request(
                Some(usage.now()),
                state.info.provider,
                conversation.protocol(upstream.protocol),
                upstream.protocol,
                clip_cost.route(
                  upstream.endpoint,
                  request.model,
                  upstream.images,
                ),
                request,
                observation,
              )
          }
      }
    _ ->
      context_snapshot.pending(
        "no provider request to rebuild: the last turn used another model or provider",
      )
  }
}

/// Keeps a rebuilt snapshot unless a turn, a kernel or another snapshot came
/// meanwhile, and has readers read again.
pub fn rebuilt(
  state: State(message),
  snapshot: context_snapshot.Snapshot,
) -> State(message) {
  let state =
    session_state.State(
      ..state,
      suite: session_state.Suite(..state.suite, composing_context: False),
    )
  case
    context_snapshot.identity(state.context),
    turn.running(state.activity),
    state.kernel
  {
    None, None, None -> session_state.State(..state, context: snapshot)
    _, _, _ -> state
  }
  |> session_state.invalidate(
    view.StaleContext,
    "/sessions/" <> state.info.id <> "/context",
  )
}

/// Keeps the composition a context read asked for, unless a kernel or turn
/// brought one meanwhile, and has readers read again.
pub fn composed(
  state: State(message),
  result: Result(runtime.Prepared, python.Error),
) -> State(message) {
  let state =
    session_state.State(
      ..state,
      suite: session_state.Suite(..state.suite, composing_context: False),
    )
  case result, session_state.composition(state) {
    Ok(prepared), None if prepared.cwd == state.info.cwd ->
      session_state.State(..state, prepared: Some(prepared))
    _, _ -> state
  }
  |> session_state.invalidate(
    view.StaleContext,
    "/sessions/" <> state.info.id <> "/context",
  )
}
