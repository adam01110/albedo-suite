import albedo/records/storage/requests
import albedo/records/usage/cache_fade
import albedo_clock
import albedo_model as types
import albedo_model/cost
import albedo_model/size
import albedo_wire/sessions as wire
import gleam/int
import gleam/list
import gleam/option.{type Option, None, Some}

/// The latest provider completion metadata for a session.
///
/// `tokens: None` means that the completed response omitted usage. It is kept
/// as a real completion so clients can clear measurements from an older turn.
/// `cache` says how its cached count fades once the session goes quiet.
/// `elapsed_ms` is the span of the call that produced the record, None when no
/// call did; a re-emitted record keeps its call's span. `cache_loss` is how many
/// tokens the call read uncached that the previous call had left cached, and
/// whether the provider dropped them or albedo's own prefix changed, when that
/// is more than the provider's own rounding explains. `size` is set when the
/// tokens are a strategy's size for a request no call has measured, such as
/// after a compaction, rather than a call's own report.
pub type Metadata {
  Metadata(
    model: String,
    recorded_at: Int,
    tokens: Option(Tokens),
    cache: Option(cache_fade.Fade),
    elapsed_ms: Option(Int),
    cache_loss: Option(requests.Loss),
    size: Option(size.Total),
  )
}

pub type Tokens {
  Tokens(
    prompt_tokens: Int,
    completion_tokens: Int,
    cached_prompt_tokens: Option(Int),
    cache_creation_tokens: Option(Int),
    cache_write_5m_tokens: Option(Int),
    cache_write_1h_tokens: Option(Int),
    reasoning_tokens: Option(Int),
  )
}

pub fn from_completion(
  model: String,
  provider_usage: Option(types.Usage),
  recorded_at: Int,
  cache: Option(cache_fade.Fade),
  elapsed_ms: Option(Int),
  cache_loss: Option(requests.Loss),
) -> Metadata {
  let tokens = case provider_usage {
    Some(types.Usage(
      prompt,
      completion,
      cached,
      creation,
      write_5m,
      write_1h,
      reasoning,
    )) ->
      Some(Tokens(
        prompt,
        completion,
        cached,
        creation,
        write_5m,
        write_1h,
        reasoning,
      ))
    None -> None
  }
  Metadata(model, recorded_at, tokens, cache, elapsed_ms, cache_loss, None)
}

/// A cache loss's tokens by cause: what the provider dropped, and what
/// albedo's own changed prefix sent again.
pub fn loss_tokens(loss: Option(requests.Loss)) -> #(Option(Int), Option(Int)) {
  case loss {
    Some(requests.Missed(tokens)) -> #(Some(tokens), None)
    Some(requests.Drifted(tokens)) -> #(None, Some(tokens))
    None -> #(None, None)
  }
}

/// The loss `loss_tokens` split.
pub fn loss_from(
  missed: Option(Int),
  drifted: Option(Int),
) -> Option(requests.Loss) {
  case missed, drifted {
    Some(tokens), _ -> Some(requests.Missed(tokens))
    None, Some(tokens) -> Some(requests.Drifted(tokens))
    None, None -> None
  }
}

/// Output tokens per second over the call's span, or None when the call has no
/// usage or took no measurable time.
pub fn tokens_per_second(metadata: Metadata) -> Option(Float) {
  case metadata.tokens, metadata.elapsed_ms {
    Some(Tokens(completion_tokens: tokens, ..)), Some(elapsed) if elapsed > 0 ->
      Some(int.to_float(tokens) *. 1000.0 /. int.to_float(elapsed))
    _, _ -> None
  }
}

/// The same measurement and cumulative spend travel in session reads and
/// live events. An explicit null clears a previously reported measurement.
/// `estimate` is the suite's catalog-rate session cost (albedo-suite).
pub fn to_wire(
  metadata: Option(Metadata),
  spent: Option(types.Cost),
  estimate estimate: Option(Float),
) -> wire.Usage {
  let tokens = option.then(metadata, fn(value) { value.tokens })
  let #(missed, drifted) =
    loss_tokens(option.then(metadata, fn(value) { value.cache_loss }))
  wire.Usage(
    model: option.map(metadata, fn(value) { value.model }),
    observed_at: option.map(metadata, fn(value) {
      albedo_clock.format_rfc3339(value.recorded_at)
    }),
    prompt_tokens: option.map(tokens, fn(value) { value.prompt_tokens }),
    cached_prompt_tokens: option.then(tokens, fn(value) {
      value.cached_prompt_tokens
    }),
    cache_write_tokens: option.then(tokens, fn(value) {
      value.cache_creation_tokens
    }),
    completion_tokens: option.map(tokens, fn(value) { value.completion_tokens }),
    total_tokens: option.map(tokens, fn(value) {
      value.prompt_tokens + value.completion_tokens
    }),
    elapsed_ms: option.then(metadata, fn(value) {
      option.map(value.elapsed_ms, int.to_float)
    }),
    tokens_per_second: option.then(metadata, tokens_per_second),
    size: Some(
      option.then(metadata, fn(value) { option.map(value.size, wire_size) }),
    ),
    cache_miss_tokens: Some(missed),
    cache_drift_tokens: Some(drifted),
    spent: Some(option.then(spent, wire_cost)),
    session_cost_usd: Some(estimate),
    cache_fade: case option.then(metadata, fn(value) { value.cache }) {
      None -> []
      Some(fade) ->
        list.map(list.take(fade.steps, 200), fn(step) {
          wire.UsageCacheFadeItem(
            at: albedo_clock.format_rfc3339(fade.anchor_ms + step.after_ms),
            cached_tokens: step.cached,
          )
        })
    },
  )
}

fn wire_cost(spent: types.Cost) -> Option(wire.Cost) {
  use #(basis, usd) <- option.map(cost.amount(spent))
  wire.Cost(usd:, basis: case basis {
    cost.Charged -> wire.CostBasisCharged
    cost.Counted -> wire.CostBasisCounted
    cost.Listed -> wire.CostBasisListed
  })
}

/// Keep a zero from the provider's count endpoint distinct from no observation.
pub fn wire_size(total: size.Total) -> wire.Size {
  wire.Size(
    tokens: int.max(0, size.total_tokens(total)),
    measured: case total.measured > 0 || total.counted {
      True ->
        Some(
          wire.SizeMeasured(
            tokens: int.max(0, total.measured),
            source: case total.counted {
              True -> wire.SizeMeasuredSourceCountEndpoint
              False -> wire.SizeMeasuredSourceReportedUsage
            },
          ),
        )
      False -> None
    },
    estimated: case total.estimated > 0 {
      True ->
        Some(wire.SizeEstimated(
          tokens: total.estimated,
          correction: option.map(total.correction, wire_correction),
        ))
      False -> None
    },
  )
}

fn wire_correction(correction: size.Correction) -> wire.SizeCorrection {
  case correction {
    size.Provisional(per_mille, reports) ->
      wire.SizeCorrection(
        state: wire.SizeCorrectionStateProvisional,
        per_mille:,
        reports: Some(reports),
      )
    size.Calibrated(per_mille) ->
      wire.SizeCorrection(
        state: wire.SizeCorrectionStateCalibrated,
        per_mille:,
        reports: None,
      )
  }
}
