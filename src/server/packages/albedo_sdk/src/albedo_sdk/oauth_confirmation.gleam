//// Confirmation of a signed-in identity before a `Device` sign-in keeps its
//// credential: which input a confirming sign-in accepts, the wait in the
//// flow process for the person to type `confirm`, and the record field that
//// marks a pending confirmation.

import albedo_clock
import albedo_sdk/oauth
import gleam/bool
import gleam/dynamic.{type Dynamic}
import gleam/erlang/process
import gleam/int
import gleam/option.{type Option, None, Some}

/// Whether input to a sign-in in `state` confirms its identity. A waiting
/// sign-in takes any text; a confirming one takes only `confirm`.
pub fn input_confirms(
  state: String,
  text: String,
) -> Result(Bool, #(Int, String, String)) {
  let confirmation = state == "confirming"
  use <- bool.guard(
    !{ state == "waiting" || confirmation },
    Error(#(409, "login_not_waiting", "login flow is not waiting for input")),
  )
  use <- bool.guard(
    confirmation && text != "confirm",
    Error(#(400, "confirmation_required", "Type confirm to save this account")),
  )
  Ok(confirmation)
}

/// A credential is kept only once a pending confirmation was confirmed.
pub fn ensure_confirmed(
  confirmation: Option(String),
  confirmed: Bool,
) -> Result(Nil, #(Int, String, String)) {
  use <- bool.guard(option.is_none(confirmation) || confirmed, Ok(Nil))
  Error(#(409, "confirmation_required", "Account confirmation is required"))
}

/// The owner's answer to a confirmation request: the time the sign-in has
/// left, or why it cannot confirm. While time is left, waits for `confirm`.
pub fn awaited(
  answer: Result(Result(Int, refusal), Nil),
) -> Result(Nil, String) {
  case answer {
    Ok(Ok(remaining)) -> {
      // Input accepted while the sign-in was still waiting reached this
      // process before the reply, so it is dropped: only input sent to
      // the confirming state confirms.
      drain_input()
      await_confirmation(albedo_clock.monotonic_ms() + remaining)
    }
    Ok(Error(_)) -> Error("Sign-in ended")
    Error(Nil) -> Error("Confirmation unavailable")
  }
}

fn drain_input() -> Nil {
  case
    process.new_selector()
    |> oauth.select_input(fn(_) { Nil })
    |> process.selector_receive(0)
  {
    Ok(Nil) -> drain_input()
    Error(Nil) -> Nil
  }
}

/// Wait until `deadline` (monotonic ms), when the sign-in expires. Other
/// input does not extend it.
fn await_confirmation(deadline: Int) -> Result(Nil, String) {
  case
    process.new_selector()
    |> oauth.select_input(fn(text) { text })
    |> process.selector_receive(int.max(
      deadline - albedo_clock.monotonic_ms(),
      0,
    ))
  {
    Ok("confirm") -> Ok(Nil)
    Ok(_) -> await_confirmation(deadline)
    Error(Nil) -> Error("Confirmation expired")
  }
}

/// The record field of a pending confirmation, none without one.
pub fn field(confirmation: Option(String)) -> List(#(String, Dynamic)) {
  case confirmation {
    Some(revision) -> [#("confirmation_revision", dynamic.string(revision))]
    None -> []
  }
}
