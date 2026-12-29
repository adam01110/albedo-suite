import albedo/platform/accounts/quota
import albedo/platform/accounts/quota_schedule
import albedo_clock as clock
import albedo_sdk/key_environment
import albedo_sdk/store
import albedo_wire/common
import gleam/erlang/process
import gleam/io
import gleam/option.{Some}
import suite_quota_fixtures as fixtures

fn startup_and_crash() -> Nil {
  let db = fixtures.database()
  let polls = process.new_subject()
  let assert Ok(started) =
    quota.start_with(
      "fixture",
      db,
      fixtures.healthy_fetch(polls),
      fixtures.fixture(),
      key_environment.empty(),
      fn() { quota_schedule.Settings(600, 120, True) },
      1000,
    )
  // Discovery must shorten the ten-minute timer to poll immediately.
  let assert Ok(Nil) = process.receive(polls, 1500)
  fixtures.stop(started.pid)
  assert store.close(db) == Ok(Nil)

  let db = fixtures.database()
  let calls = process.new_subject()
  let assert Ok(started) =
    quota.start_with(
      "fixture",
      db,
      fn(_, _, _) {
        process.send(calls, Nil)
        panic as "fixture crash"
      },
      fixtures.fixture(),
      key_environment.empty(),
      fn() { quota_schedule.Settings(1, 1, True) },
      1000,
    )
  let assert Ok(Nil) = process.receive(calls, 1500)
  fixtures.await_error(db, "crashed", clock.monotonic_ms() + 1500)
  let assert Ok([crashed]) = quota.latest(db)
  assert crashed.error
    == Some(common.SafeReason("quota_failed", "quota feed worker crashed"))
  // Failed polls must free their slot and retry after the existing backoff.
  let assert Ok(Nil) = process.receive(calls, 3000)
  fixtures.stop(started.pid)
  let _ = store.close(db)
  Nil
}

pub fn main() -> Nil {
  startup_and_crash()
  io.println("Quota startup discovery and crash recovery cases passed")
}
