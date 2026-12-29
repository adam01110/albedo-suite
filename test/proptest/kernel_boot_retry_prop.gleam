//// The kernel boot retries a start that only lost a race with changed
//// composition inputs (session_kernel_boot.stale_composition). The runtime
//// reports that race only as text, so this pins the catalog's wording: if
//// upstream rewords it, the retry would silently stop. The same phrase in
//// `runtime/preparation` is a private literal no test can reach.

import albedo/kernel as python
import albedo/runtime/catalog as session_catalog
import albedo/session/turns/session_kernel_boot
import gleam/string
import proptest
import qcheck

pub fn main() -> Nil {
  proptest.check(
    "a superseded composition retries, whatever wraps its text",
    50,
    qcheck.tuple3(qcheck.string(), qcheck.string(), qcheck.bounded_int(0, 1)),
    fn(input) {
      let #(before, after, which) = input
      let stage = case which {
        0 -> session_catalog.Discovery
        _ -> session_catalog.Observation
      }
      let text =
        before
        <> session_catalog.failure_text(session_catalog.Superseded(stage))
        <> after
      assert session_kernel_boot.stale_composition(python.Unavailable(text))
      assert session_kernel_boot.stale_composition(python.Invalid(text))
    },
  )
  proptest.check(
    "other startup failures pause the inputs",
    50,
    qcheck.string(),
    fn(text) {
      let stale = string.contains(text, "composition inputs changed during")
      assert session_kernel_boot.stale_composition(python.Unavailable(text))
        == stale
      assert !session_kernel_boot.stale_composition(python.Lost)
      assert !session_kernel_boot.stale_composition(python.Busy)
    },
  )
}
