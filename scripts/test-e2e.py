#!/usr/bin/env python3
"""Run isolated pinned upstream E2E tests against an explicitly supplied build."""

import argparse
import hashlib
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

SUITE_CASES = (
    "account_availability_e2e_test.py",
    "context_inspection_e2e_test.py",
    "formatter_e2e_test.py",
    "kernel_workspace_e2e_test.py",
    "kernel_blocked_status_e2e_test.py",
    "lazy_mcp_test.py",
    "lsp_e2e_test.py",
    "model_catalogs_test.py",
    "monitor_e2e_test.py",
    "provider_availability_e2e_test.py",
    "prompt_context_e2e_test.py",
    "session_cost_e2e_test.py",
    "usage_profile_e2e_test.py",
    "opencode_go_e2e_test.py",
    "tool_backends_e2e_test.py",
    "tool_images_e2e_test.py",
    "zed_e2e_test.py",
)
UPSTREAM_CASES = (
    "artifacts_test.py",
    "changes_test.py",
    "crash_durability_test.py",
    "migrations_test.py",
    "events_test.py",
    "direnv_test.py",
    "profile_rename_test.py",
    "session_name_test.py",
    "web_test.py",
    "history_content_test.py",
    "session_status_test.py",
    "kernel_detach_test.py",
    "cache_miss_test.py",
    "context_test.py",
    "skills_test.py",
    "hooks_test.py",
    "idle_reap_test.py",
    "job_wake_test.py",
    "kernel_upgrade_test.py",
    "repetition_test.py",
    "rewind_test.py",
    "traces_test.py",
    "provider_timeout_test.py",
    "speechless_test.py",
    "mcp_test.py",
    "mcp_wire_test.py",
    "mcp_http_test.py",
    "mcp_oauth_test.py",
    "operations_lifecycle_test.py",
    "image_limits_test.py",
    "stream_replay_test.py",
    "provider_protocols_test.py",
    "side_questions_test.py",
    "usage_test.py",
)


def synchronize_kernel_upgrade_fixture(
    path,
    *,
    expected_sha256="f23b7e0dd948b0f46fd9aedb395297dc94e07ae38069004571a7dc042bf0fa2c",
):
    """Listener readiness precedes asynchronous kernel reattachment after restart."""
    original = "    def test_kernel_upgrade_forces_the_swap_past_a_live_job(self) -> None:\n        self.cell(\"import os\\nsurvivor = 41\\nj = run('sleep', '60')\\nos.getpid()\")\n        self.edit_bundle()\n        self.app.restart()\n"
    barrier = '\n        def reattached():\n            with self.app.api(f"/sessions/{self.session}?tail=0") as response:\n                view = json.load(response)\n            return (\n                view["status"]["phase"] == "idle"\n                and view["pending_inputs"] == []\n                and view["kernel"]["state"] == "attached"\n            )\n\n        harness.wait_until(reattached, 10, "kernel did not finish reattaching after restart")\n        kernel = self.kernel()\n        self.assertTrue(kernel["stale"], kernel)\n        self.assertEqual(kernel["live_job_count"], 1, kernel)\n'
    source_bytes = path.read_bytes()
    source = source_bytes.decode()
    if (
        hashlib.sha256(source_bytes).hexdigest() != expected_sha256
        or source.count(original) != 1
    ):
        raise RuntimeError(
            "kernel-upgrade fixture changed; review its restart readiness barrier"
        )
    path.write_text(source.replace(original, original + barrier))


def synchronize_typed_response_fixtures(directory, specifications):
    """Apply reviewed replacements to pinned upstream cases: typed Responses
    content, and the suite's 371-day usage window."""
    writes = {}
    for name, spec in specifications.items():
        path = directory / name
        original = path.read_bytes()
        if hashlib.sha256(original).hexdigest() != spec["sha256"]:
            raise RuntimeError(f"patched upstream fixture changed: {name}")
        source = original.decode()
        for old, new in spec["replacements"]:
            if old not in source:
                raise RuntimeError(f"patched upstream fixture pattern changed: {name}")
            source = source.replace(old, new)
        writes[path] = source
    for path, source in writes.items():
        path.write_text(source)


def owner_writable(tree):
    for entry in tree.rglob("*"):
        if not entry.is_symlink():
            owner_permissions = 0o200 | (0o100 if entry.is_dir() else 0)
            entry.chmod(entry.stat().st_mode | owner_permissions)
    tree.chmod(0o700)


def prepare_source(upstream, destination, suite):
    shutil.copytree(upstream, destination)
    owner_writable(destination)

    cases_directory = destination / "e2e"
    synchronize_kernel_upgrade_fixture(cases_directory / "kernel_upgrade_test.py")
    synchronize_typed_response_fixtures(
        cases_directory,
        json.loads((suite / "test/fixtures/typed-response-fixtures.json").read_text()),
    )
    synchronize_typed_response_fixtures(
        cases_directory,
        json.loads((suite / "test/fixtures/usage-window-fixtures.json").read_text()),
    )
    # Upstream's editable-daemon fixtures start a source build's albedo@@main;
    # the packaged shipment starts albedo:main() instead.
    synchronize_typed_response_fixtures(
        cases_directory,
        json.loads((suite / "test/fixtures/shipment-fixtures.json").read_text()),
    )
    for name in SUITE_CASES:
        shutil.copyfile(suite / "test" / name, cases_directory / name)
    shutil.copyfile(
        suite / "scripts/albedo-monitor.py", cases_directory / "albedo_monitor.py"
    )
    shutil.copytree(
        suite / "test/fixtures", cases_directory / "fixtures", dirs_exist_ok=True
    )
    # A store-path suite copies read-only, like the upstream tree above.
    owner_writable(destination)


def retry_targets(log):
    """Map upstream run.py FAILED test ids to its file:Class.method targets."""
    targets = []
    for line in log.splitlines():
        if not line.startswith("FAILED "):
            continue
        match = re.fullmatch(r"FAILED (\w+)\.(\w+\.\w+) \([\d.]+s\)", line.strip())
        if not match:
            # Class or module fixtures cannot be targeted; rerun nothing.
            return []
        targets.append(f"{match[1]}.py:{match[2]}")
    return targets


def run_cases(source, environment, targets, jobs, exclusive_jobs):
    """Run targets in one upstream invocation and return its exit code and stderr."""
    command = [sys.executable, "-B", "e2e/run.py", *targets]
    if jobs:
        command += ["-j", str(jobs)]
    if exclusive_jobs:
        command += ["-x", str(exclusive_jobs)]
    process = subprocess.Popen(
        command, cwd=source, env=environment, stderr=subprocess.PIPE, text=True
    )
    assert process.stderr is not None
    log = []
    for line in process.stderr:
        sys.stderr.write(line)
        log.append(line)
    return process.wait(), "".join(log)


def exclusive_lanes(cpus, memory, upstream, lane_memory):
    """Return the private daemons spare cores and the memory budget allow.

    Upstream's E2E half of the budget keeps half a lane for each of its shared
    lanes (one per two exclusive daemons); each exclusive daemon gets half a
    lane of what remains. Two cores stay free for the shared lanes and builds.
    """
    shared = upstream // 2
    e2e_budget = memory * 3 // 4 // 2 - shared * (lane_memory // 2)
    memory_bound = e2e_budget // (lane_memory // 2)
    return max(upstream, min(cpus - 2, memory_bound))


def widened_exclusive_lanes(path):
    """Return upstream's lane plan widened where this host has spare capacity."""
    specification = importlib.util.spec_from_file_location("e2e_resources", path)
    assert specification is not None and specification.loader is not None
    resources = importlib.util.module_from_spec(specification)
    specification.loader.exec_module(resources)
    cpus = resources.cpu_count(include_quota=False)
    memory = resources.available_memory()
    try:
        upstream = resources.plan(cpus, memory, resources.cpu_count())["exclusive"]
    except ValueError:
        # Upstream refuses hosts below its memory floor; keep its own failure.
        return None
    return exclusive_lanes(cpus, memory, upstream, resources.E2E_LANE_MEMORY)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument(
        "--suite", type=Path, default=Path(__file__).resolve().parents[1]
    )
    parser.add_argument("--package", type=Path, required=True)
    parser.add_argument(
        "--case", choices=(*SUITE_CASES, *UPSTREAM_CASES), action="append"
    )
    parser.add_argument(
        "--skip-case", choices=(*SUITE_CASES, *UPSTREAM_CASES), action="append"
    )
    parser.add_argument("-j", "--jobs", type=int, help="shared-lane tests at once")
    parser.add_argument(
        "-x", "--exclusive-jobs", type=int, help="private daemons at once"
    )
    parser.add_argument(
        "--no-retry",
        action="store_true",
        help="do not rerun failed tests serially",
    )
    args = parser.parse_args()
    suite = args.suite
    environment = dict(
        os.environ,
        PYTHONDONTWRITEBYTECODE="1",
        OPENCODE_API_KEY="",
        # Upstream shell-command cases use POSIX syntax; the caller's login shell may not.
        SHELL=shutil.which("bash") or "/bin/sh",
        ALBEDO_TEST_CLI=str(args.package / "bin/albedo"),
    )
    # Upstream's pairing case drives the package's own iroh helper.
    environment.setdefault(
        "ALBEDO_IROH_BIN", str(args.package / "libexec/albedo/albedo-iroh")
    )
    skipped = set(args.skip_case or ())
    targets = [
        case
        for case in args.case or (*SUITE_CASES, *UPSTREAM_CASES)
        if case not in skipped
    ]
    if not targets:
        parser.error("no E2E cases selected")

    with tempfile.TemporaryDirectory(prefix="albedo-suite-e2e-") as directory:
        # Kernel-upgrade fixtures expect a writable shipment beside the launcher.
        shipment = Path(directory) / "daemon"
        shipment.mkdir()
        for entry in (args.package / "lib/albedo").iterdir():
            target = shipment / entry.name
            if entry.name == "albedo":
                shutil.copytree(
                    entry,
                    target,
                    ignore=shutil.ignore_patterns("__pycache__"),
                )
                for path in (target, *target.rglob("*")):
                    if not path.is_symlink():
                        path.chmod(path.stat().st_mode | 0o200)
            else:
                target.symlink_to(entry)
        launcher = shipment / "albedo-daemon"
        launcher.symlink_to(args.package / "bin/albedo-daemon")
        environment["ALBEDO_TEST_DAEMON"] = str(launcher)

        source = Path(directory) / "source"
        prepare_source(args.source, source, suite)
        exclusive_jobs = args.exclusive_jobs
        if exclusive_jobs is None and "ALBEDO_TEST_EXCLUSIVE_JOBS" not in os.environ:
            exclusive_jobs = widened_exclusive_lanes(source / "test" / "resources.py")
            if exclusive_jobs:
                print(f"exclusive lanes: {exclusive_jobs}", file=sys.stderr)
        # One invocation shares daemon boots and upstream's duration scheduling.
        status, log = run_cases(source, environment, targets, args.jobs, exclusive_jobs)
        failed = retry_targets(log)
        if status == 0 or args.no_retry or not failed:
            return status
        # Load-sensitive tests are retried alone; a pass is reported as flaky.
        print(f"retrying {len(failed)} failed tests serially", file=sys.stderr)
        status, _ = run_cases(source, environment, failed, 1, 1)
        if status == 0:
            print("FLAKY (passed on serial retry): " + " ".join(failed), file=sys.stderr)
        return status


if __name__ == "__main__":
    sys.exit(main())
