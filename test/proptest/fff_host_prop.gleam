//// `albedo_fff:host/1` reads core's `ssh.Host` and `ssh.Commands` records
//// by field position, since the files package cannot import core. Built here
//// by label, a field upstream adds fails to compile and a reordered one fails
//// the check, instead of surfacing as "FFF worker unavailable".

import albedo/workspace/ssh
import albedo_sdk/hosts
import gleam/io
import gleam/option.{type Option, Some}

pub fn main() -> Nil {
  let commands =
    ssh.Commands(
      argv: ["ssh", "-o", "BatchMode=yes", "host"],
      bridge: "bridge",
      signal: "signal",
      remove: "remove",
      gather: "gather",
      relay: "relay",
      auth_sock: Some("/agent.sock"),
    )
  let host =
    ssh.Host(
      target: "host",
      os: "linux",
      arch: "x86_64",
      home: "/home/user",
      cpus: 4,
      commands:,
    )
  let assert Ok(#(
    "host",
    ["ssh", "-o", "BatchMode=yes", "host"],
    Some("/agent.sock"),
  )) = fff_host(Ok(host))
  let assert Error(hosts.Warming) = fff_host(Error(hosts.Warming))
  io.println("fff host record shape: ok")
}

@external(erlang, "albedo_fff", "host")
fn fff_host(
  answer: Result(ssh.Host, hosts.Failure),
) -> Result(#(String, List(String), Option(String)), hosts.Failure)
