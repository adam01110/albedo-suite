import albedo_ext_opencode_go/wire
import gleam/io
import gleam/option
import gleeunit/should

/// A model the gateway's list names takes that api's route; one it does not
/// name, or names with an api albedo does not read, keeps the family routing.
/// Cached models.dev SDK metadata no longer chooses the route.
fn gateway_route_test() -> Nil {
  wire.route_for("glm-5", option.Some("messages"))
  |> should.equal(wire.MessagesRoute)
  wire.route_for("glm-5", option.Some("responses"))
  |> should.equal(wire.ResponsesRoute)
  wire.route_for("glm-5", option.None) |> should.equal(wire.ChatRoute)
  wire.route_for("gpt-5.7", option.Some("unknown"))
  |> should.equal(wire.ResponsesRoute)
  wire.route_for("claude-5-unlisted", option.None)
  |> should.equal(wire.MessagesRoute)
  wire.route_for("gemini-5-unlisted", option.None)
  |> should.equal(wire.GeminiRoute)
}

pub fn main() -> Nil {
  gateway_route_test()
  io.println("OpenCode Go gateway routes passed")
}
