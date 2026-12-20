//// The streaming HTTP pump every provider wire shares: open the exchange, read
//// its headers, feed body frames to a reducer, and settle a turn only once the
//// response is complete.
////
//// A wire supplies only what makes it different: how a chunk becomes frames,
//// what payload a frame carries, when a body is its stream, and whether its
//// reducer may settle a turn before the body ends.

import albedo_clock
import albedo_http
import albedo_model as types
import albedo_model_stream.{type Reducer}
import gleam/bit_array
import gleam/bool
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}
import gleam/result
import gleam/string_tree.{type StringTree}

const max_error_bytes = 65_536

/// One exchange as the pump needs it: where the request goes and the budgets
/// it runs under. A wire converts its own exchange to this.
pub type Exchange {
  Exchange(
    url: String,
    headers: List(#(String, String)),
    body: StringTree,
    timeout_ms: Int,
    first_event_timeout_ms: Option(Int),
    max_event_bytes: Int,
    /// How this provider's failure response reads: its status and body, once.
    refusal: fn(Int, String) -> types.Error,
  )
}

/// How an exchange reaches its server: the connection options, which carry
/// the route and the trusted roots, and a cap every budget is held to. The
/// caller builds it in the process that sends, since a route is the calling
/// process's own.
pub type Transport {
  Transport(options: albedo_http.Options, budget_cap: Option(Int))
}

/// What a response whose body is not this wire's stream means.
pub type Body {
  /// Feed the body to the reducer as frames.
  Pump
  /// Read the body as the provider's failure, as its status says.
  FailureBody
  /// Refuse with this message instead of reading the body.
  Refuse(String)
}

/// Whether a reducer may settle the turn before the body ends. A wire that
/// validates a whole document at EOF refuses an early turn instead.
pub type Settle {
  BeforeEnd
  OnlyAtEnd(String)
}

/// One wire's framing and its rules for a response.
pub type Wire(parser, frame) {
  Wire(
    /// The frame parser, given the exchange's event byte limit.
    start: fn(Int) -> parser,
    feed: fn(parser, BitArray) -> Result(#(parser, List(frame)), types.Error),
    /// Frames completed by a flush when the body ends.
    finish: fn(parser) -> Result(List(frame), types.Error),
    /// The reducer payload one frame carries.
    payload: fn(frame) -> Result(String, types.Error),
    body: fn(List(#(String, String))) -> Body,
    settle: Settle,
    /// Discard the socket after any error instead of pooling it.
    discard_on_error: Bool,
  )
}

pub fn exchange(
  exchange: Exchange,
  transport: Transport,
  wire: Wire(parser, frame),
  reducer: Reducer,
  on_event: fn(types.Event) -> types.Control,
) -> Result(types.Turn, types.Error) {
  exchange_with_status(
    exchange,
    transport,
    wire,
    reducer,
    on_event,
    fn(status, _) { status },
  )
}

/// `exchange`, with the response status as `response_status` reads it from
/// the status and headers, before any other handling sees it.
pub fn exchange_with_status(
  exchange: Exchange,
  transport: Transport,
  wire: Wire(parser, frame),
  reducer: Reducer,
  on_event: fn(types.Event) -> types.Control,
  response_status: fn(Int, List(#(String, String))) -> Int,
) -> Result(types.Turn, types.Error) {
  use turn <- result.try(respond(
    exchange,
    transport,
    wire,
    reducer,
    on_event,
    None,
    response_status,
  ))
  option.to_result(turn, types.UnexpectedEnd)
}

/// A selected 400 or 404 may be recovered by the caller. Return `None` after
/// closing that exchange without publishing its events.
pub fn exchange_with_recovery(
  exchange: Exchange,
  transport: Transport,
  wire: Wire(parser, frame),
  reducer: Reducer,
  on_event: fn(types.Event) -> types.Control,
  recover: Option(fn(Int, String) -> Bool),
) -> Result(Option(types.Turn), types.Error) {
  respond(exchange, transport, wire, reducer, on_event, recover, fn(status, _) {
    status
  })
}

fn respond(
  exchange: Exchange,
  transport: Transport,
  wire: Wire(parser, frame),
  reducer: Reducer,
  on_event: fn(types.Event) -> types.Control,
  recover: Option(fn(Int, String) -> Bool),
  response_status: fn(Int, List(#(String, String))) -> Int,
) -> Result(Option(types.Turn), types.Error) {
  let exchange = capped(exchange, transport.budget_cap)
  let sent = albedo_clock.monotonic_ms()
  let wait =
    Wait(
      exchange.timeout_ms,
      option.map(exchange.first_event_timeout_ms, fn(budget) {
        #(sent + budget, budget)
      }),
    )
  use connection <- result.try(
    albedo_http.open(
      transport.options,
      exchange.url,
      exchange.headers,
      exchange.body,
      exchange.timeout_ms,
    )
    |> result.map_error(transport_error(
      _,
      types.Connecting,
      exchange.timeout_ms,
    )),
  )
  use <- with_connection(connection, wire.discard_on_error)
  use first <- result.try(receive(connection, wait, types.AwaitingHeaders))
  case first {
    albedo_http.Headers(status, headers, final) ->
      handle_headers(
        connection,
        wait,
        sent,
        exchange,
        wire,
        reducer,
        on_event,
        response_status(status, headers),
        headers,
        final,
        recover,
      )
    _ -> Error(types.InvalidEvent("HTTP data arrived before headers"))
  }
}

fn handle_headers(
  connection: albedo_http.Connection,
  wait: Wait,
  sent: Int,
  exchange: Exchange,
  wire: Wire(parser, frame),
  reducer: Reducer,
  on_event: fn(types.Event) -> types.Control,
  status: Int,
  headers: List(#(String, String)),
  final: Bool,
  recover: Option(fn(Int, String) -> Bool),
) -> Result(Option(types.Turn), types.Error) {
  use <- bool.lazy_guard(
    when: option.is_some(recover) && { status == 400 || status == 404 },
    return: fn() {
      let body = read_error(connection, wait, final, [], 0)
      let recovered = case body, recover {
        Ok(body), Some(recover) -> recover(status, body)
        _, _ -> False
      }
      use <- bool.guard(recovered, Ok(None))
      use _ <- result.try(notify(
        [types.Responded(status), types.RefusalHeaders(status, headers)],
        on_event,
      ))
      use body <- result.try(body)
      Error(exchange.refusal(status, body))
    },
  )
  use _ <- result.try(notify([types.Responded(status)], on_event))
  let failed = fn() {
    http_error(connection, wait, exchange.refusal, status, final, [], 0)
  }
  use <- bool.lazy_guard(when: status < 200 || status >= 300, return: fn() {
    use _ <- result.try(notify(
      [types.RefusalHeaders(status, headers)],
      on_event,
    ))
    failed()
  })
  case wire.body(headers), final {
    FailureBody, _ -> failed()
    Refuse(message), _ -> Error(types.InvalidEvent(message))
    Pump, True -> Error(types.UnexpectedEnd)
    Pump, False ->
      pump(
        connection,
        wait,
        types.AwaitingFirstEvent,
        wire.start(exchange.max_event_bytes),
        wire,
        reducer,
        Thinking(0, sent, None),
        on_event,
        sent,
        False,
      )
      |> result.map(Some)
  }
}

fn pump(
  connection: albedo_http.Connection,
  wait: Wait,
  phase: types.TimeoutPhase,
  parser: parser,
  wire: Wire(parser, frame),
  reducer: Reducer,
  thinking: Thinking,
  on_event: fn(types.Event) -> types.Control,
  read: Int,
  fast: Bool,
) -> Result(types.Turn, types.Error) {
  use message <- result.try(receive_body(connection, wait, phase, fast))
  case message {
    albedo_http.Data(bytes, final) -> {
      let now = albedo_clock.monotonic_ms()
      use #(parser, frames) <- result.try(wire.feed(parser, bytes))
      let phase = case frames {
        [] -> phase
        _ -> types.Streaming
      }
      use #(reducer, thinking, done) <- result.try(deliver(
        wire,
        reducer,
        thinking,
        now,
        frames,
        on_event,
      ))
      case done, final {
        Some(turn), _ -> Ok(timed(turn, thinking, now))
        None, True ->
          finish_stream(wire, parser, reducer, thinking, now, on_event)
        // A stream is fast while its events come under a millisecond apart,
        // or several to a read.
        None, False ->
          pump(
            connection,
            wait,
            phase,
            parser,
            wire,
            reducer,
            thinking,
            on_event,
            now,
            phase == types.Streaming
              && { now - read <= 1 || list.length(frames) > 1 },
          )
      }
    }
    _ -> Error(types.InvalidEvent("unexpected HTTP headers inside stream"))
  }
}

fn finish_stream(
  wire: Wire(parser, frame),
  parser: parser,
  reducer: Reducer,
  thinking: Thinking,
  now: Int,
  on_event: fn(types.Event) -> types.Control,
) -> Result(types.Turn, types.Error) {
  use frames <- result.try(wire.finish(parser))
  use #(reducer, thinking, done) <- result.try(deliver(
    wire,
    reducer,
    thinking,
    now,
    frames,
    on_event,
  ))
  case done {
    Some(turn) -> Ok(turn)
    None -> reducer.finish()
  }
  |> result.map(timed(_, thinking, now))
}

fn deliver(
  wire: Wire(parser, frame),
  reducer: Reducer,
  thinking: Thinking,
  now: Int,
  frames: List(frame),
  on_event: fn(types.Event) -> types.Control,
) -> Result(#(Reducer, Thinking, Option(types.Turn)), types.Error) {
  case frames {
    [] -> Ok(#(reducer, thinking, None))
    [frame, ..rest] -> {
      use payload <- result.try(wire.payload(frame))
      use #(reducer, updates, turn) <- result.try(reducer.feed(payload))
      use _ <- result.try(settle(wire.settle, turn))
      use _ <- result.try(notify(updates, on_event))
      let thinking =
        list.fold(updates, thinking, fn(t, event) { think(t, event, now) })
      case turn {
        Some(_) -> Ok(#(reducer, thinking, turn))
        None -> deliver(wire, reducer, thinking, now, rest, on_event)
      }
    }
  }
}

fn settle(
  policy: Settle,
  turn: Option(types.Turn),
) -> Result(Nil, types.Error) {
  case policy, turn {
    BeforeEnd, _ -> Ok(Nil)
    OnlyAtEnd(message), Some(_) -> Error(types.InvalidEvent(message))
    OnlyAtEnd(_), None -> Ok(Nil)
  }
}

fn with_connection(
  connection: albedo_http.Connection,
  discard_on_error: Bool,
  run: fn() -> value,
) -> value {
  case discard_on_error {
    True -> albedo_http.with_connection_discard_errors(connection, run)
    False -> albedo_http.with_connection(connection, run)
  }
}

/// `exchange` with every budget held to `cap` ms, when there is a cap.
fn capped(exchange: Exchange, cap: Option(Int)) -> Exchange {
  case cap {
    None -> exchange
    Some(cap) ->
      Exchange(
        ..exchange,
        timeout_ms: int.min(exchange.timeout_ms, cap),
        first_event_timeout_ms: option.map(
          exchange.first_event_timeout_ms,
          int.min(_, cap),
        ),
      )
  }
}

/// Time spent thinking so far, when the last other event came (the request
/// itself, at first), and when the spell under way began.
type Thinking {
  Thinking(total: Int, last: Int, since: Option(Int))
}

/// A spell runs from the event before its first thinking delta to the next
/// other event: summarized thinking streams only once it is written, so the
/// thought began before its first delta did.
fn think(thinking: Thinking, event: types.Event, now: Int) -> Thinking {
  case event, thinking.since {
    types.ThinkingDelta(_), None ->
      Thinking(..thinking, since: Some(thinking.last))
    types.ThinkingDelta(_), Some(_) -> thinking
    _, Some(_) -> Thinking(elapsed(thinking, now), now, None)
    _, None -> Thinking(..thinking, last: now)
  }
}

/// A turn that ends while it is still thinking thought until its end.
fn timed(turn: types.Turn, thinking: Thinking, now: Int) -> types.Turn {
  case elapsed(thinking, now) {
    0 -> turn
    total -> types.Turn(..turn, thought_ms: Some(total))
  }
}

/// Thinking time so far, closing the spell under way if there is one.
fn elapsed(thinking: Thinking, now: Int) -> Int {
  case thinking.since {
    Some(since) -> thinking.total + now - since
    None -> thinking.total
  }
}

/// The budgets one exchange waits under; `first_event` is the deadline its
/// headers and first event must meet, and the budget that deadline came from.
type Wait {
  Wait(idle_ms: Int, first_event: Option(#(Int, Int)))
}

/// How long a fast stream's next read waits so it takes several events at
/// once. macOS stretches a short timer, so 1 ms comes to about 3 (7 at most).
const gather_ms = 1

/// `receive` for a stream's body. A `fast` stream gathers its next read; a
/// quiet stream's first bytes are read the moment they come.
fn receive_body(
  connection: albedo_http.Connection,
  wait: Wait,
  phase: types.TimeoutPhase,
  fast: Bool,
) -> Result(albedo_http.Message, types.Error) {
  case fast {
    True ->
      albedo_http.receive_gathered(
        connection,
        wait.idle_ms,
        albedo_clock.monotonic_ms() + gather_ms,
      )
      |> result.map_error(transport_error(_, phase, wait.idle_ms))
    False -> receive(connection, wait, phase)
  }
}

/// The next message, within what is left of the first-event deadline while
/// one runs, or within the idle budget for each subsequent read.
fn receive(
  connection: albedo_http.Connection,
  wait: Wait,
  phase: types.TimeoutPhase,
) -> Result(albedo_http.Message, types.Error) {
  case wait.first_event, phase {
    Some(#(deadline, total)), types.AwaitingHeaders
    | Some(#(deadline, total)), types.AwaitingFirstEvent
    ->
      albedo_http.receive_until(connection, deadline)
      |> result.map_error(transport_error(_, phase, total))
    _, _ ->
      albedo_http.receive_within(connection, wait.idle_ms)
      |> result.map_error(transport_error(_, phase, wait.idle_ms))
  }
}

fn transport_error(
  error: albedo_http.Error,
  phase: types.TimeoutPhase,
  waited_ms: Int,
) -> types.Error {
  case error {
    albedo_http.InvalidUrl -> types.InvalidRequest("invalid HTTP endpoint")
    albedo_http.InvalidHeaders -> types.InvalidRequest("invalid HTTP headers")
    albedo_http.RequestRefused(message) -> types.InvalidRequest(message)
    albedo_http.TransportError(message) -> types.ConnectionError(message)
    albedo_http.TimedOut -> types.Timeout(phase, waited_ms)
  }
}

fn http_error(
  connection: albedo_http.Connection,
  wait: Wait,
  refusal: fn(Int, String) -> types.Error,
  status: Int,
  final: Bool,
  chunks: List(BitArray),
  size: Int,
) -> Result(a, types.Error) {
  use body <- result.try(read_error(connection, wait, final, chunks, size))
  Error(refusal(status, body))
}

fn read_error(
  connection: albedo_http.Connection,
  wait: Wait,
  final: Bool,
  chunks: List(BitArray),
  size: Int,
) -> Result(String, types.Error) {
  use <- bool.lazy_guard(when: final || size >= max_error_bytes, return: fn() {
    chunks
    |> list.reverse
    |> bit_array.concat
    |> bit_array.to_string
    |> result.unwrap("<non-UTF-8 response body>")
    |> Ok
  })
  use message <- result.try(receive(connection, wait, types.AwaitingFirstEvent))
  case message {
    albedo_http.Data(bytes, final) -> {
      let remaining = max_error_bytes - size
      let bytes = case bit_array.byte_size(bytes) > remaining {
        True -> bit_array.slice(bytes, 0, remaining) |> result.unwrap(<<>>)
        False -> bytes
      }
      read_error(
        connection,
        wait,
        final,
        [bytes, ..chunks],
        size + bit_array.byte_size(bytes),
      )
    }
    _ -> Ok("unexpected response framing")
  }
}

/// One request whose response is a whole body rather than a stream. `run` gets
/// it before the connection is pooled (or discarded, if any step failed).
pub fn with_body(
  exchange: Exchange,
  transport: Transport,
  limit: Int,
  discard_on_error: Bool,
  on_event: fn(types.Event) -> types.Control,
  run: fn(String) -> Result(a, types.Error),
) -> Result(a, types.Error) {
  let exchange = capped(exchange, transport.budget_cap)
  let sent = albedo_clock.monotonic_ms()
  let wait =
    Wait(
      exchange.timeout_ms,
      option.map(exchange.first_event_timeout_ms, fn(budget) {
        #(sent + budget, budget)
      }),
    )
  use connection <- result.try(
    albedo_http.open(
      transport.options,
      exchange.url,
      exchange.headers,
      exchange.body,
      exchange.timeout_ms,
    )
    |> result.map_error(transport_error(
      _,
      types.Connecting,
      exchange.timeout_ms,
    )),
  )
  use <- with_connection(connection, discard_on_error)
  use first <- result.try(receive(connection, wait, types.AwaitingHeaders))
  case first {
    albedo_http.Headers(status, _, final) -> {
      use _ <- result.try(notify([types.Responded(status)], on_event))
      case status >= 200 && status < 300 {
        False ->
          http_error(connection, wait, exchange.refusal, status, final, [], 0)
        True -> {
          use bytes <- result.try(collect(
            connection,
            wait,
            types.AwaitingFirstEvent,
            final,
            [],
            0,
            limit,
          ))
          use body <- result.try(
            bit_array.to_string(bytes)
            |> result.replace_error(types.InvalidEvent(
              "response body is not UTF-8",
            )),
          )
          run(body)
        }
      }
    }
    _ -> Error(types.InvalidEvent("HTTP data arrived before headers"))
  }
}

fn collect(
  connection: albedo_http.Connection,
  wait: Wait,
  phase: types.TimeoutPhase,
  final: Bool,
  chunks: List(BitArray),
  size: Int,
  limit: Int,
) -> Result(BitArray, types.Error) {
  use <- bool.lazy_guard(when: final, return: fn() {
    Ok(chunks |> list.reverse |> bit_array.concat)
  })
  use message <- result.try(receive(connection, wait, phase))
  case message {
    albedo_http.Data(bytes, final) -> {
      let size = size + bit_array.byte_size(bytes)
      use <- bool.guard(when: size > limit, return: Error(types.EventTooLarge))
      collect(
        connection,
        wait,
        case bytes {
          <<>> -> phase
          _ -> types.Streaming
        },
        final,
        [bytes, ..chunks],
        size,
        limit,
      )
    }
    _ -> Error(types.InvalidEvent("unexpected HTTP headers inside body"))
  }
}

/// Deliver events to the caller's callback; Stop cancels the exchange.
pub fn notify(
  events: List(types.Event),
  on_event: fn(types.Event) -> types.Control,
) -> Result(Nil, types.Error) {
  list.try_each(events, fn(event) {
    case on_event(event) {
      types.Continue -> Ok(Nil)
      types.Stop -> Error(types.Cancelled)
    }
  })
}
