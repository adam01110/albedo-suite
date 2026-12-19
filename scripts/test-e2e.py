#!/usr/bin/env python3
"""Run isolated pinned upstream E2E scenarios and the suite's own cases, or
upstream's Python harness tests, against an explicitly supplied build."""

import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
from argparse import Namespace
from collections.abc import Iterable
from pathlib import Path
from typing import Any

# Upstream scenarios a packaged run cannot pass, left out unless named with
# --case: each needs upstream's checkout or development shell, a component the
# suite does not ship, or contradicts an intentional suite change.
UNSUPPORTED = {
    "acp_tck_test.py": "needs the development shell's acp-tck",
    "api_docs_test.py": "the suite moves reference text to api_docs.read",
    "downgrade_test.py": "builds a reference daemon from a git checkout",
    "lifecycle_test.py": "rebuilds the daemon from source with gleam",
    "move_versions_test.py": "builds a reference daemon from a git checkout",
    "photon_test.py": "the suite does not ship the iMessage bridge",
}

# Upstream scenario tests a packaged run cannot pass, inside files that
# otherwise run.
SCENARIO_UNSUPPORTED = {
    "extensions/mcp/e2e/mcp_editor_subscriptions_test.py::"
    "test_an_older_build_keeps_an_editors_subscriptions_for_this_one": (
        "builds a reference daemon from a git checkout"
    ),
}

# Upstream harness tests that contradict an intentional suite change, or that
# a packaged run on this interpreter or host cannot pass.
SEARCHES = "searches need the daemon's FFF worker; the suite has no rg fallback"
HARNESS_UNSUPPORTED = {
    **{
        f"test/harness/plugins/files_plugin_test.py::{name}": SEARCHES
        for name in (
            "test_a_clipped_search_returns_truncated_rows",
            "test_an_empty_find_says_what_was_searched_and_skipped",
            "test_fallback_search_globs_relative_and_absolute_targets",
            "test_find_searches_workspace_and_returns_context",
            "test_globbed_matches_ripgrep_relative_and_slashless_patterns",
            "test_paths_globs_with_color_enabled_in_ripgrep_config",
            "test_paths_searches_a_list_of_directories_with_a_list_of_globs",
            "test_reads_and_searches_refuse_the_secret_store",
        )
    },
    "test/harness/plugins/fx_plugins_test.py::"
    "test_find_and_paths_accept_path_and_pathlike_in_kernel": SEARCHES,
    "test/harness/kernel/plugin_rpc_contract_test.py::"
    "test_find_reports_status_two_even_with_clipped_output": SEARCHES,
    "test/harness/remote/remote_kernel_test.py::"
    "test_typed_composites_carry_a_reference_and_their_value": SEARCHES,
    "test/harness/jobs/run_environment_test.py::"
    "test_cargo_runs_through_mbx_without_what_keeps_builds_apart": (
        "the suite runs cargo build through RTK, which condenses its output"
    ),
    "test/harness/kernel/kernel_link_test.py::"
    "test_a_frame_nested_past_the_reader_is_refused_as_invalid": (
        "Python 3.15's JSON reader no longer recurses on deep nesting"
    ),
    "test/harness/daemon/restart_web_test.py::"
    "test_only_active_units_of_this_package_restart": (
        "reads /usr/bin/albedo-web, which NixOS envfs resolves to the installed one"
    ),
    "test/harness/daemon/storage_maintenance_test.py::"
    "test_death_or_eof_during_delete_and_vacuum_releases_ownership": (
        "starts albedo@@main, which a packaged shipment does not have"
    ),
}


def synchronize_typed_response_fixtures(
    directory: Path, specifications: dict[str, dict[str, Any]]
) -> None:
    """Apply reviewed replacements to pinned upstream files: typed Responses
    content and the packaged shipment's entry point."""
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


def owner_writable(tree: Path) -> None:
    for entry in tree.rglob("*"):
        if not entry.is_symlink():
            owner_permissions = 0o200 | (0o100 if entry.is_dir() else 0)
            entry.chmod(entry.stat().st_mode | owner_permissions)
    tree.chmod(0o700)


def prepare_source(upstream: Path, destination: Path, suite: Path) -> None:
    shutil.copytree(upstream, destination)
    owner_writable(destination)

    cases_directory = destination / "e2e"
    synchronize_typed_response_fixtures(
        destination,
        json.loads((suite / "test/fixtures/typed-response-fixtures.json").read_text()),
    )
    # Upstream's editable-daemon fixtures start a source build's albedo@@main;
    # the packaged shipment starts albedo:main() instead.
    synchronize_typed_response_fixtures(
        destination,
        json.loads((suite / "test/fixtures/shipment-fixtures.json").read_text()),
    )
    manifest = json.loads((suite / "test/manifest.json").read_text())
    for name in (*manifest["e2e"], *manifest["support"]):
        shutil.copyfile(suite / "test" / name, cases_directory / name)
    shutil.copyfile(
        suite / "scripts/albedo-monitor.py", cases_directory / "albedo_monitor.py"
    )
    shutil.copytree(
        suite / "test/fixtures", cases_directory / "fixtures", dirs_exist_ok=True
    )
    # A store-path suite copies read-only, like the upstream tree above.
    owner_writable(destination)


def link_cli(source: Path, package: Path) -> None:
    """Scenarios that run the CLI from the checkout find the package's."""
    cli = source / "cli/bin/albedo"
    cli.parent.mkdir(parents=True, exist_ok=True)
    cli.symlink_to(package / "bin/albedo")


def scenarios(source: Path) -> dict[str, str]:
    """Every scenario file by basename: upstream's core and extension
    scenarios, and the suite cases copied beside the core ones."""
    found = [
        *source.glob("e2e/**/*_test.py"),
        *source.glob("extensions/*/e2e/**/*_test.py"),
    ]
    return {path.name: path.relative_to(source).as_posix() for path in sorted(found)}


def run_cases(
    source: Path | str,
    environment: dict[str, str],
    paths: list[str],
    jobs: int,
    *,
    retry: bool = False,
    deselect: Iterable[str] = (),
) -> int:
    """One pytest-xdist invocation over `paths`; a retry reruns only the last
    run's failures, one at a time."""
    command = [sys.executable, "-B", "-m", "pytest", "-n", str(jobs)]
    command += [f"--deselect={test}" for test in deselect]
    command += (
        ["--lf", "--last-failed-no-failures", "none"]
        if retry
        else ["--dist", "worksteal"]
    )
    return subprocess.run(  # noqa: S603  # argv built here from fixed parts
        [*command, *paths], cwd=source, env=environment, check=False
    ).returncode


def run_retried(
    source: Path,
    environment: dict[str, str],
    paths: list[str],
    args: Namespace,
    *,
    deselect: Iterable[str] = (),
) -> int:
    status = run_cases(source, environment, paths, args.jobs, deselect=deselect)
    if status in (0, 5) or args.no_retry:
        return status
    # Load-sensitive tests are retried alone; a pass is reported as flaky.
    print("retrying the failed tests serially", file=sys.stderr)
    retried = run_cases(source, environment, paths, 1, retry=True, deselect=deselect)
    if retried == 0:
        print("FLAKY (passed on serial retry)", file=sys.stderr)
    return retried


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument(
        "--suite", type=Path, default=Path(__file__).resolve().parents[1]
    )
    parser.add_argument("--package", type=Path, required=True)
    parser.add_argument(
        "--harness",
        action="store_true",
        help="run upstream's test/harness instead of the E2E scenarios",
    )
    parser.add_argument("--case", action="append", help="scenario file basename")
    parser.add_argument("--skip-case", action="append", default=[])
    parser.add_argument("-j", "--jobs", type=int, default=2, help="daemons at once")
    parser.add_argument(
        "--no-retry",
        action="store_true",
        help="do not rerun failed tests serially",
    )
    args = parser.parse_args()
    environment = dict(
        os.environ,
        PYTHONDONTWRITEBYTECODE="1",
        OPENCODE_API_KEY="",
        # Upstream shell-command cases use POSIX syntax; the login shell may not.
        SHELL=shutil.which("bash") or "/bin/sh",
        ALBEDO_TEST_CLI=str(args.package / "bin/albedo"),
    )
    # Upstream's pairing case drives the package's own iroh helper.
    environment.setdefault(
        "ALBEDO_IROH_BIN", str(args.package / "libexec/albedo/albedo-iroh")
    )

    with tempfile.TemporaryDirectory(prefix="albedo-suite-e2e-") as directory:
        # Cases that run jj see only this config, not the caller's. jj 0.48
        # bases `jj workspace add` on revsets.workspace-add, the immutable
        # heads by default; upstream's cases expect the earlier `@-`.
        jj_config = Path(directory) / "jj-config.toml"
        jj_config.write_text('revsets.workspace-add = "@-"\n')
        environment["JJ_CONFIG"] = str(jj_config)
        # Kernel-upgrade fixtures expect a writable shipment beside the
        # launcher; harness tests also reseal and rewrite package ebins.
        shipment = Path(directory) / "daemon"
        shipment.mkdir()
        for entry in (args.package / "lib/albedo").iterdir():
            target = shipment / entry.name
            if entry.name == "albedo" or (args.harness and entry.is_dir()):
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
        prepare_source(args.source, source, args.suite)
        link_cli(source, args.package)
        if args.harness:
            return run_retried(
                source,
                environment,
                ["test/harness"],
                args,
                deselect=HARNESS_UNSUPPORTED,
            )
        known = scenarios(source)
        unknown = sorted({*(args.case or ()), *args.skip_case} - known.keys())
        if unknown:
            parser.error(f"unknown E2E cases: {', '.join(unknown)}")
        default = [name for name in known if name not in UNSUPPORTED]
        paths = [
            known[name] for name in (args.case or default) if name not in args.skip_case
        ]
        if not paths:
            parser.error("no E2E cases selected")
        return run_retried(
            source, environment, paths, args, deselect=SCENARIO_UNSUPPORTED
        )


if __name__ == "__main__":
    sys.exit(main())
