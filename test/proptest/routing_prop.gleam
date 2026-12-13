//// Property tests for OpenCode Go routing: which endpoints an `opencode-go`
//// profile owns after base-URL normalisation. The expected answers come from
//// small independent models of the documented rules (an empty endpoint is the
//// default one, and trailing slashes are not part of a base URL), not from the
//// module under test.

import albedo_env
import albedo_ext_opencode_go/routing
import gleam/bit_array
import gleam/int
import gleam/json
import gleam/list
import gleam/string
import proptest
import qcheck

const default_base_url = "https://opencode.ai/inference/go/v1"

const zen_base_url = "https://opencode.ai/zen/go/v1"

fn pick(values: List(a)) -> qcheck.Generator(a) {
  let assert [first, ..rest] = values
  qcheck.from_generators(qcheck.return(first), list.map(rest, qcheck.return))
}

/// A base URL from its parts, so the interesting shapes (missing scheme,
/// missing host, odd ports, empty and multi-segment paths, trailing slashes)
/// all occur.
fn url_gen() -> qcheck.Generator(String) {
  let parts =
    qcheck.tuple4(
      qcheck.from_weighted_generators(#(8, pick(["https://"])), [
        #(1, pick(["http://"])),
        #(1, pick(["HTTPS://"])),
        #(1, qcheck.return("")),
      ]),
      qcheck.from_weighted_generators(#(8, pick(["opencode.ai"])), [
        #(1, pick(["example.com", "localhost", "127.0.0.1"])),
        #(1, qcheck.return("")),
      ]),
      qcheck.from_weighted_generators(#(8, qcheck.return("")), [
        #(1, pick([":443", ":8080", ":0"])),
      ]),
      qcheck.generic_list(
        qcheck.from_weighted_generators(#(4, pick(["inference", "go", "v1"])), [
          #(1, pick(["zen", "v2", "v1/", "a b", ".."])),
          #(1, qcheck.return("")),
        ]),
        qcheck.bounded_int(0, 4),
      ),
    )
  let built =
    qcheck.tuple2(parts, qcheck.bounded_int(0, 3))
    |> qcheck.map(fn(input) {
      let #(#(scheme, host, port, segments), slashes) = input
      let path = case segments {
        [] -> ""
        _ -> "/" <> string.join(segments, "/")
      }
      scheme <> host <> port <> path <> string.repeat("/", slashes)
    })
  qcheck.from_generators(qcheck.return(""), [built])
}

/// Trailing slashes are not part of a base URL.
fn strip(url: String) -> String {
  case string.ends_with(url, "/") && url != "/" {
    True -> strip(string.drop_end(url, 1))
    False ->
      case url {
        "/" -> ""
        _ -> url
      }
  }
}

/// The documented resolution: an empty endpoint names the default one,
/// unless the environment configures another, and every other endpoint is
/// taken without its trailing slashes.
fn resolved(url: String) -> String {
  case url {
    "" ->
      case strip(albedo_env.get("OPENCODE_GO_BASE_URL")) {
        "" -> default_base_url
        configured -> configured
      }
    _ -> strip(url)
  }
}

/// A saved profile: its name and the endpoint it names.
fn profile_gen() -> qcheck.Generator(#(String, String, String)) {
  qcheck.map3(
    pick(["work", "personal"]),
    qcheck.from_weighted_generators(#(12, pick(["opencode-go"])), [
      #(2, pick(["openai"])),
    ]),
    url_gen(),
    fn(name, provider, endpoint) { #(name, provider, endpoint) },
  )
}

fn profiles_gen() -> qcheck.Generator(List(#(String, String, String))) {
  qcheck.generic_list(profile_gen(), qcheck.bounded_int(0, 2))
  |> qcheck.map(fn(profiles) {
    // Profile names key a JSON object, so they must not repeat.
    list.index_map(profiles, fn(profile, index) {
      let #(_, provider, endpoint) = profile
      #("p" <> int.to_string(index), provider, endpoint)
    })
  })
}

fn profiles_json(profiles: List(#(String, String, String))) -> String {
  profiles
  |> list.map(fn(profile) {
    let #(name, provider, endpoint) = profile
    #(
      name,
      json.object([
        #("extension", json.string(provider)),
        #("baseUrl", json.string(endpoint)),
      ]),
    )
  })
  |> json.object
  |> fn(providers) { json.object([#("providers", providers)]) }
  |> json.to_string
}

/// Whether the documented endpoints or an `opencode-go` profile own `url`.
fn expected_owned(
  url: String,
  profiles: List(#(String, String, String)),
) -> Bool {
  let url = resolved(url)
  url == default_base_url
  || url == zen_base_url
  || list.any(profiles, fn(profile) {
    let #(_, provider, endpoint) = profile
    provider == "opencode-go" && resolved(endpoint) == url
  })
}

fn check(
  name: String,
  generator: qcheck.Generator(a),
  property: fn(a) -> Nil,
) -> Nil {
  proptest.check(name, 20, generator, property)
}

pub fn main() -> Nil {
  let holes =
    "/tmp/proptest-opencode-go-routing-" <> int.to_string(proptest.unique())
  let _ = proptest.remove_tree(holes)
  let _ = albedo_env.unset("OPENCODE_GO_BASE_URL")

  check(
    "a normalised endpoint decides ownership",
    qcheck.tuple2(url_gen(), profiles_gen()),
    fn(input) {
      let #(url, profiles) = input
      // Profiles live in config.json, which the routing reads for the
      // endpoints a saved `opencode-go` profile names.
      let home = holes <> "/home-" <> int.to_string(proptest.unique())
      proptest.write_file(
        home <> "/config.json",
        bit_array.from_string(profiles_json(profiles)),
        1000,
      )
      let found = routing.owns_endpoint(home, url)
      let expected = expected_owned(url, profiles)
      proptest.bump(case profiles {
        [] -> "no_profiles"
        _ -> "profiles"
      })
      proptest.bump(case expected {
        True -> "owned"
        False -> "foreign"
      })
      case found == expected {
        True -> Nil
        False ->
          panic as {
            "endpoint "
            <> string.inspect(url)
            <> " resolved differently: "
            <> string.inspect(#(profiles, found, expected, resolved(url)))
          }
      }
    },
  )

  let home = holes <> "/home"
  check(
    "trailing slashes never change which endpoints a profile owns",
    qcheck.tuple2(url_gen(), qcheck.bounded_int(1, 3)),
    fn(input) {
      let #(url, more) = input
      // The empty endpoint is the default one; repeated slashes alone are not
      // a base URL at all, so only a non-empty endpoint is padded here.
      case url {
        "" -> Nil
        _ -> {
          let padded = url <> string.repeat("/", more)
          let found = routing.owns_endpoint(home, padded)
          let expected = routing.owns_endpoint(home, url)
          proptest.bump("slash_variant")
          case found == expected {
            True -> Nil
            False ->
              panic as {
                "one trailing slash changed ownership: "
                <> string.inspect(#(url, padded, found, expected))
              }
          }
        }
      }
    },
  )

  check(
    "the documented endpoints and their slash variants are owned",
    qcheck.bounded_int(0, 4),
    fn(slashes) {
      let suffix = string.repeat("/", slashes)
      assert routing.owns_endpoint(home, default_base_url <> suffix)
      assert routing.owns_endpoint(home, zen_base_url <> suffix)
      proptest.bump("documented_endpoint")
      // The empty endpoint names the default one when nothing is configured.
      assert albedo_env.get("OPENCODE_GO_BASE_URL") == ""
      assert routing.owns_endpoint(home, "")
      // A neighbouring path is not an owned endpoint.
      assert !routing.owns_endpoint(home, "https://opencode.ai/inference/go/v2")
      assert !routing.owns_endpoint(home, "https://opencode.ai/inference/go")
      Nil
    },
  )

  check(
    "a configured base URL replaces the default endpoint",
    url_gen(),
    fn(configured) {
      albedo_env.set("OPENCODE_GO_BASE_URL", configured)
      let found = routing.owns_endpoint(home, "")
      let expected = expected_owned("", [])
      proptest.bump(case expected {
        True -> "configured_owned"
        False -> "configured_foreign"
      })
      let _ = albedo_env.unset("OPENCODE_GO_BASE_URL")
      case found == expected {
        True -> Nil
        False ->
          panic as {
            "a configured base URL was not resolved: "
            <> string.inspect(#(configured, strip(configured), found))
          }
      }
    },
  )

  proptest.remove_tree(holes)
}
