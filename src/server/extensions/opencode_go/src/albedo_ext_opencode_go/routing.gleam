//// Suite routing for OpenCode Go: the endpoints an `opencode-go` profile
//// owns.

import albedo_env
import albedo_sdk/credentials
import gleam/bool
import gleam/list
import gleam/string

const store = "opencode-go"

const default_base_url = "https://opencode.ai/inference/go/v1"

/// The documented OpenCode Go endpoints, or one an `opencode-go` profile
/// names.
pub fn owns_endpoint(home: String, endpoint: String) -> Bool {
  let endpoint = resolve_base_url(endpoint)
  endpoint == default_base_url
  || endpoint == "https://opencode.ai/zen/go/v1"
  || list.any(credentials.profiles(home).entries, fn(profile) {
    profile.provider == store && resolve_base_url(profile.endpoint) == endpoint
  })
}

fn resolve_base_url(url: String) -> String {
  case url, trim_slashes(albedo_env.get("OPENCODE_GO_BASE_URL")) {
    "", "" -> default_base_url
    "", configured -> configured
    url, _ -> trim_slashes(url)
  }
}

fn trim_slashes(url: String) -> String {
  use <- bool.guard(when: !string.ends_with(url, "/"), return: url)
  trim_slashes(string.remove_suffix(url, "/"))
}
