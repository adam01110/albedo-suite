//// The price index kept beside the parsed models.dev catalog (albedo-suite):
//// it prices sessions; see docs/session-cost.md.

import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode.{type Decoder}
import gleam/result

/// Each model's models.dev `cost` object, JSON-decoded, by provider id and
/// model id. A model without one is absent: its price is unknown.
pub type Prices =
  Dict(#(String, String), Dynamic)

/// Reads a saved price index.
pub fn decoder() -> Decoder(Prices) {
  decode.dict(
    {
      use provider <- decode.field(0, decode.string)
      use model <- decode.field(1, decode.string)
      decode.success(#(provider, model))
    },
    decode.dynamic,
  )
}

/// Every model's `cost` object, keyed as the catalog names provider and
/// model. Models without an object `cost` are left out.
pub fn index(decoded: Dynamic) -> Prices {
  let object = decode.dict(decode.string, decode.dynamic)
  let providers = decode.run(decoded, object) |> result.unwrap(dict.new())
  dict.fold(providers, dict.new(), fn(prices, provider, raw) {
    let models =
      decode.run(raw, decode.at(["models"], object))
      |> result.unwrap(dict.new())
    dict.fold(models, prices, fn(prices, model, raw) {
      case decode.run(raw, decode.at(["cost"], decode.dynamic)) {
        Ok(cost) ->
          case decode.run(cost, object) {
            Ok(_) -> dict.insert(prices, #(provider, model), cost)
            Error(_) -> prices
          }
        Error(_) -> prices
      }
    })
  })
}
