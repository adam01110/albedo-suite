//// The prepared request a client reads at rest (albedo-suite). Upstream's
//// `session_progress.context_read` rebuilds a released session's last request;
//// the suite adds a preview of the first request for a session that has sent
//// nothing, and asks for a composition first when the session has none, as
//// after a daemon restart.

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
import gleam/bool
import gleam/erlang/process
import gleam/option.{None, Some}

/// The prepared request a client reads at rest. A session with a composition
/// rebuilds its last request as upstream does, or previews its first; one
/// without asks the runtime for a composition, answered through `composed`,
/// and readers see a pending snapshot until it lands.
pub fn read(
  state: State(message),
  composed: fn(Result(runtime.Prepared, python.Error)) -> message,
) -> #(State(message), context_snapshot.Snapshot) {
  case
    context_snapshot.identity(state.context),
    turn.running(state.activity),
    state.kernel
  {
    None, None, None ->
      case session_state.composition(state) {
        Some(composition) -> rebuild_or_preview(state, composition)
        None -> #(compose(state, composed), composing())
      }
    _, _, _ -> #(state, state.context)
  }
}

fn composing() -> context_snapshot.Snapshot {
  context_snapshot.pending(
    "preparing the session's composition; reading again shortly",
  )
}

fn compose(
  state: State(message),
  composed: fn(Result(runtime.Prepared, python.Error)) -> message,
) -> State(message) {
  use <- bool.guard(state.suite.composing_context, state)
  let self = state.self
  runtime.prepare_session_async(
    state.host,
    state.info.id,
    state.info.cwd,
    fn(result) { process.send(self, composed(result)) },
  )
  session_state.State(
    ..state,
    suite: session_state.Suite(..state.suite, composing_context: True),
  )
}

/// Upstream's rebuild of the last request, or else the first request's
/// preview, kept like a rebuilt request until a turn records the real one.
fn rebuild_or_preview(
  state: State(message),
  composition: runtime.Prepared,
) -> #(State(message), context_snapshot.Snapshot) {
  let #(state, snapshot) = session_progress.context_read(state)
  case context_snapshot.identity(snapshot) {
    Some(_) -> #(state, snapshot)
    None -> {
      let #(state, preview) = preview_context(state, composition)
      case context_snapshot.identity(preview) {
        Some(_) -> #(session_state.State(..state, context: preview), preview)
        None -> #(state, preview)
      }
    }
  }
}

/// What a session that has sent nothing would send first: its instructions
/// and tools around an empty conversation (albedo-suite). A session whose last
/// turn used another model stays pending: an empty conversation would
/// misstate it.
fn preview_context(
  state: State(message),
  composition: runtime.Prepared,
) -> #(State(message), context_snapshot.Snapshot) {
  let unsent = fn(state, reason) {
    #(
      state,
      context_snapshot.pending("cannot preview the first request: " <> reason),
    )
  }
  case requests.last_turn(runtime.ledger(state.host), state.info.id) {
    Ok(None) ->
      case session_provider.configured_client(state) {
        Error(reason) -> unsent(state, reason)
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
            Error(reason) -> unsent(state, reason)
            Ok(#(request, _, observation)) -> #(
              state,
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
              ),
            )
          }
      }
    _ -> #(
      state,
      context_snapshot.pending(
        "no provider request to rebuild: the last turn used another model or provider",
      ),
    )
  }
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
