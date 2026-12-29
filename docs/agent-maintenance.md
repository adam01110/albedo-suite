# Agent maintenance guide

## Intent and boundaries

albedo-suite is a small source overlay and Nix integration for
[Albedo](https://tangled.org/okami.mom/albedo), not an independent rewrite of
Albedo. Keep it usable with newer upstream versions without freezing old upstream
behavior in copied files. Prefer upstream implementations when they satisfy the
suite's behavior; keep local changes narrow, removable and tested.

This repository owns reusable runtime changes, packaging and Home Manager options.
Personal providers, skills, instructions, MCP server declarations and SOPS settings
belong in Infra at `/home/adam0/Infra/modules/programs/tui/albedo/`. Do not copy
personal settings or secrets here. Do not edit generated runtime files, the Nix
store, or a sibling Albedo checkout to implement suite changes.

Read [development](development.md), the relevant feature documentation and tests
before editing. Existing source and checks determine current implementation;
this guide describes the constraints to preserve, not a frozen file inventory.

## Behavior to preserve

- MCP connections are lazy unless explicitly configured otherwise. Preserve
  explicit discovery, tool calls, operation lifecycle and cleanup.
- Formatting and diagnostics run explicitly through `files.check()`, never after
  every edit or as a final-reply veto. LSP starts on demand. Both remain optional
  and isolated compatibility layers;
  disabling them must preserve ordinary file, Python, MCP and streaming behavior.
- Preserve OpenCode Go discovery, login and protocol routing. Provider state must
  reflect the selected protocol before history projection; routes come from the
  api the gateway lists, as upstream reads it.
- Preserve CLI resume behavior and the two package variants: `albedo-defaults`
  enables diffs by default; `albedo-patched` retains upstream's diff default.
  Both include the server changes and the existing diff toggle.
- Home Manager merges configuration without overwriting runtime authentication.
  Respect its running-daemon guard and existing data; do not introduce implicit
  deletion or migration. MCP, formatting and LSP remain opt-in.

Use [the feature docs](../README.md#what-it-changes) and regression tests to check
these contracts. When upstream changes the public API, adapt the integration and
update documentation/tests together rather than retaining an obsolete API by
accident. Flag intentional behavior changes for the user.

An upstream test that asserts behavior the suite changes on purpose is adapted,
not dropped. Replace its file in the overlay like any other upstream file, with
a baseline from `--sync-manifests`; change only the contradicted assertions,
keep the rest, and mark each change with an `albedo-suite:` comment giving the
reason (for example
`src/server/extensions/memory/test/albedo_ext_memory/files_test.gleam`). An
upstream harness test that the suite cannot run at all is deselected in
`HARNESS_UNSUPPORTED` with its reason, and upstream E2E fixtures use the
checksum-guarded adapters in `test/fixtures/*-fixtures.json`.

## Source and pin model

`src/server/` and `src/client/` are sparse replacements and additions using
upstream-relative paths. They are not complete, independently buildable checkouts.
`nix/modules/packages.nix` takes upstream from the locked `albedo` tack pin,
verifies its revision, source hash and original-file checksums, copies suite
sources onto it, and builds with upstream's own flake evaluated from that tree.
Preserve upstream's packaging, dependencies and build hooks; adapt the suite's
overrides when upstream changes them.

`upstream/pin.json` records the upstream revision and whole-source NAR hash.
`upstream/server.sha256` and `upstream/client.sha256` describe original upstream
files, never the edited suite copies, and every replacement of an upstream path
needs a line; the source build fails otherwise. New suite-only files have no
baseline checksum; if upstream later adds the same path, review the collision
as a merge, not an unconditional overwrite.

## Updating to newer Albedo

Here, rebasing on upstream means merging new upstream code into this sparse
overlay and updating its locked package base. It does not mean rebasing suite
history onto an unrelated upstream repository.

1. Inspect working-copy status and preserve unrelated changes. Use Jujutsu when
   `.jj` exists; do not mutate that repository with Git. Keep the update separate
   from unrelated features. Do not push or activate a configuration without an
   explicit request.
2. Record the current pin and retain a readable copy of that exact upstream
   source before changing inputs. Select a specific new upstream revision and
   review its changelog, source changes, dependencies and Nix packaging.
   Avoid resolving "latest" independently at different steps.
3. Update only the `albedo` pin in `.tack` to the selected revision, and inspect
   the resolved revision and hash. Albedo's own lock still supplies inputs outside
   `[all_follow]`; do not weaken the pin assertion or upgrade unrelated pins.
4. For **every** replaced file, perform a three-way comparison: old pristine
   upstream, current suite source, and new pristine upstream. Carry forward the
   suite's intentional delta while retaining upstream fixes and refactors.
   Review renames, deleted APIs, all additions and path collisions too. Passing
   checksums alone does not prove this merge is correct.
5. Review each local feature for native upstream support. Remove superseded code
   only after the native implementation meets its contract and passes relevant
   lifecycle and disabled-feature tests. Consult
   [retirement details](development.md#temporary-compatibility-layers) and
   [the temporary Codex decoder](development.md#temporary-codex-error-decoding).
   Shared replacement files can contain other suite features; do not delete
   those changes with the retired layer.
6. After merging, update the frozen Albedo revision in `.tack/pins.toml`,
   `.tack/pins.lock.json`, `upstream/pin.json` and both checksum manifests from the
   selected pristine source. Remove obsolete entries and add baselines for newly
   replaced upstream files. Never regenerate hashes
   from suite files, bless drift merely to unblock a build, or disable the guards.
7. Reconcile upstream Nix packaging changes with `nix/modules/packages.nix`;
   keep applicable upstream checks as well as suite checks. Update tests, feature docs and source
   attribution in `THIRD_PARTY_NOTICES.md` when affected. Remove retired settings,
   registration and tests together; coordinate any Infra configuration changes
   rather than silently changing personal configuration.
8. Run the verification below. Report the old/new Albedo revisions, retained and
   retired suite behavior, commands and results, and any untested platform or
   blocked check. A package build is not an activation.

Steps 3, 4 and 6 are mechanised: in a fresh described change, run
`python3 scripts/update-upstream.py --apply-conflicts`, merge
`src/server/docs/openapi.yaml` first, since builds generate the wire code from
it, resolve the remaining diff3 markers, check the report's `renamed` pairs and
port set-aside files (compile them in a `scripts/overlay-tree.sh`
tree rather than full package builds). Restarting a conflicted file from pristine
upstream keeps its delta small but can drop a guard silently, so compare the
suite's delta before and after for every such file, and run the property tests
before changing any expectation. Then review the report's `noDelta`
retirement candidates and the `upstream-changes.txt` list beside it, run
`python3 scripts/update-upstream.py --sync-manifests`, then
`bash scripts/validate-upstream.sh`. Merges split cleanly by area (providers,
daemon, quota, harness extensions, client) for parallel owners. The judgement
in steps 2, 4, 5 and 7 still applies to every conflict and changed API; see
[automated updates](development.md#automated-sparse-upstream-updates).

## Verification and handoff

For source or upstream updates, run from the suite root:

```console
nix develop
nix fmt
nix build .#albedo-defaults .#albedo-patched
nix flake check
python3 scripts/test-e2e.py --source /path/to/source --package /path/to/package
python3 scripts/test-e2e.py --harness --source /path/to/source --package /path/to/package
```

The paths in the last two commands are placeholders: use the selected package's
`source` (pinned upstream plus the overlay, so scenarios read the suite's
contract and kernel Python) and its actual built output, never a mutable sibling checkout or an
installed package from a different pin. The development shell materializes
`.direnv/albedo-upstream` for Python tooling; it is not an editable source tree.
Recheck `HARNESS_UNSUPPORTED` in `scripts/test-e2e.py` after each update: a
deselected test that upstream fixed or renamed must leave the list. Overlay
Python must stay clean under upstream's `ruff`, `ty`, `test/lint_types.py` and
`vulture`; model-facing or test-read symbols go into the overlaid
`test/checks/vulture_whitelist.py` under `_suite_symbols`. The flake re-exports
upstream's checks over the overlaid tree, these among them, along with Go lint,
each workspace package's tests and `upstream-treefmt`, which holds `src/**` to
upstream's formatting; the suite's own treefmt excludes it. Inspect formatter
changes. Keep applicable upstream checks re-exported in
`nix/modules/packages.nix` when upstream adds or renames one.

Flake checks cover baseline integrity, packaging, Home Manager and focused
regressions; the E2E runner additionally exercises isolated daemon behavior with
fake providers, temporary homes and local servers. Run its full default case set
for upstream updates, not just one affected feature. Where Erlang needs explicit
CA roots, use the `ERL_AFLAGS` public-key `cacerts_path` setup in
`nix/modules/checks.nix`; `SSL_CERT_FILE` alone is insufficient.

For documentation-only changes, validate relative links and command/path claims
against the current tree and run formatting; runtime builds are not required.
Do not claim checks that were not run. Leave a concise handoff with changed paths,
actual check results and unresolved limitations. Do not switch the system, restart
the user's daemon, migrate data or contact live providers as a verification step.
