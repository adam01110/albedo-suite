# shellcheck shell=bash
# Runs each argument as a command, all at once, then prints their logs in
# argument order; fails when any command failed.
run_parallel() {
  local commands=("$@") pids=() logs=() failed=0 status i
  for i in "${!commands[@]}"; do
    logs+=("$(mktemp)")
    eval "${commands[$i]}" >"${logs[$i]}" 2>&1 &
    pids+=("$!")
  done
  for i in "${!commands[@]}"; do
    status=0
    wait "${pids[$i]}" || status=$?
    echo "${commands[$i]} exited with $status"
    cat "${logs[$i]}"
    ((status == 0)) || failed=1
  done
  return "$failed"
}
