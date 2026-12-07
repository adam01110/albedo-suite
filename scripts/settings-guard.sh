#!/usr/bin/env bash
# Refuse Home Manager's settings merge while an Albedo daemon holds its home.
home="$1"
# A missing home has no daemon; activation creates it afterwards.
[[ -d "$home" ]] || exit 0

coproc sqlite3 -batch -bail "$home/daemon.lock"
lock_pid=$!
exec {lock_input}>&"${COPROC[1]}"
exec {lock_output}<&"${COPROC[0]}"
trap 'kill "$lock_pid" 2>/dev/null || true; wait "$lock_pid" 2>/dev/null || true' EXIT

printf 'BEGIN EXCLUSIVE;\nSELECT 1;\n' >&"$lock_input"
if ! read -r acquired <&"$lock_output" || [[ "$acquired" != 1 ]]; then
  echo "Stop the Albedo daemon before applying settings" >&2
  exit 1
fi
