# Development

## Source files

`src/server/` and `src/client/` use the same paths as upstream, relative to the
repository root. They contain the files the suite replaces and the files it
adds. Edit them as ordinary Gleam, Erlang, Python and Go source.

Upstream is a Gleam workspace: the daemon is `apps/albedo`, extensions are
packages under `extensions/`, shared libraries under `packages/`, and kernel
Python under `python/`. A suite file goes
in the package whose dependencies it already uses. Suite-only extensions (zed,
formatter, linter, lsp) are workspace packages under `extensions/<name>/`, as
upstream's are: upstream's Nix discovers them, and the overlaid
`apps/albedo/gleam.toml` and `manifest.toml` add them to the daemon. Core
reaches them only through the registry's import of their top module,
`albedo_ext_<name>`, and plugin contracts, as upstream's Gleam lint requires;
`checks.gleam-lint` runs that lint over the overlaid source with the suite's
tests beside upstream's. A changed package dependency needs its manifest
regenerated with `gleam deps download` in an overlay tree.

`nix/modules/packages.nix` builds with upstream's own flake, locked as the
`albedo` input. It checks the input against the revision and hash in
`upstream/pin.json` and the original files against `upstream/*.sha256`, copies
both overlays onto a copy of the source (`albedo-suite-source`), and evaluates
upstream's `flake.nix` from that tree. Upstream's packaging, per-library Gleam
builds, vendor hashes and native helpers (render, usage, iroh) are therefore
used as upstream ships them; the suite only adds its wrappers and tests. The
evaluation imports from a derivation, so evaluating the packages builds the
source tree first. Upstream's inputs stay on upstream's lock rather than
following the suite's nixpkgs, so its fixed-output hashes hold.

## Updating upstream

Follow the [maintenance guide](agent-maintenance.md#updating-to-newer-albedo)
for source merges, pin/checksum rules and verification. The
[automated updater](#automated-sparse-upstream-updates) prepares a candidate;
it does not replace compatibility review.

## Packaged licenses and source

Packages retain licenses, attribution and exact source snapshots under
`share/doc/albedo-suite/`. See [corresponding source](package-sources.md) for
rebuild, distribution and network source-offer requirements.
`checks.package-licenses` verifies installed notices and source correspondence,
not an operator's network source offer.

## Checks

Run `nix develop` before using Python tooling. The shell exposes the pinned
upstream Python modules and E2E harness under `.direnv/albedo-upstream`, which
`ty.toml` uses to resolve dependencies absent from the source overlays.

```console
nix build .#albedo-defaults .#albedo-patched
nix flake check
nix fmt
```

The checks exercise Home Manager options, source checksums, package contents,
Python formatter, LSP and MCP bindings, RTK routing and FFF search, and the
shell helpers. `checks.source-baseline` builds the overlaid tree and fails when
a file under `src/` replaces an upstream path without a line in
`upstream/*.sha256`, or a line names no replacement.

`test/manifest.json` says which check runs each Python file in `test/`: `e2e`
cases run in `checks.e2e` (one runner, six private daemons at a time),
`python` files in `checks.python`, `properties` in `checks.python-properties`,
and `dedicated` files in their own checks; `support` files are imported by
others. Evaluation fails when a `test/*.py` file is missing from it.
`scripts/test-e2e.py` copies the `e2e` and `support` files beside upstream's
scenarios, and `scripts/validate-upstream.sh` skips the `e2e` cases the flake
already ran. The checks use upstream's toolchains: its kernel test Python
(3.15, pytest, xdist, hypothesis) and its Erlang.

`checks.server-tests` runs every `test/suite_*_test.gleam` main, including the
lazy MCP manager lifecycle, catalog prices and memory index, and compiles
upstream's daemon tests against the overlay. It compiles them once as their own
package against upstream's per-library builds and Hex derivation, and runs each
test main as its own VM at once; the other Gleam and Erlang files in `test/`
are helpers. The packages do not wait for it. The `python` check runs the
overlaid `python/` tree of the source, and `package-layout` diffs that tree
against the installed one. The client's own check runs whole Go packages
(`internal/{app,cli,currency,daemon,platform,terminal,terminalclient,tui,webui}/...`) besides
upstream's `cmd` tests, reusing the build's `-trimpath` objects;
`clientTestSkips` in `nix/modules/packages.nix` names any upstream test the
suite's changes break, with the reason. The client does not wait for the built
server.

Upstream's own flake checks also run over the overlaid tree: every workspace
package's Gleam build, format check and tests, the minimal daemon, Go lint,
deadcode and the gomod2nix lock, the Python type, layer, dead-code, complexity
and uv lock checks, and upstream's treefmt and Home Manager checks, as
`upstream-treefmt` and `upstream-home-manager`. `python-types` type-checks a
copy without the harness tests `HARNESS_UNSUPPORTED` deselects
(`nix/drop-deselected-tests.py`), since those use files.py internals the suite
removes. The suite's own treefmt run
excludes `src/`; `upstream-treefmt` holds those files to upstream's formatting.
`go-lint` runs errchkjson only over the lines the suite adds to the pristine
client (`--new-from-patch`), since the suite's newer golangci-lint flags
upstream's unchanged tests.

The property suites run in the same places at small case counts, so every
check exercises them: `checks.server-tests` runs each
`test/proptest/*_prop.gleam` main after the suite tests, at each property's
gate budget; qcheck and its dependencies are dev dependencies the daemon's
manifest locks. The client's check runs every `TestProp*` test, and the
`python-properties` check runs the hypothesis files apart from the
deadline-sensitive `python` tests. The Gleam properties and the hypothesis files
that load upstream's `test/hypothesis_profiles.py` follow upstream's seed and
budget convention: the gate uses a fixed seed, and `ALBEDO_PROPERTY_SEED`
(`random` or an integer) and `ALBEDO_PROPERTY_CASES` change it, with the seed
printed on failure. `test/proptest/README.md` shows how to run them longer.

## Terminal UX

[Composer editing](vim.md) defines input-only NORMAL/INSERT modes. Lists,
forms, agents and transcript navigation use the upstream keyboard controls.

## Quota sparkline

`/quota` shows the share used, as upstream does. The suite's
`cli/internal/tui/screens/inspect/quota/view.go` only clamps sparkline readings to 0-100%, so
a provider reporting more than its limit cannot crash the history graph.

## Daemon tests

```console
python3 scripts/test-e2e.py --source /path/to/package/source --package /path/to/built/package
```

Use the selected package's `source` (pinned upstream plus the overlay, so
scenarios read the suite's contract and kernel Python) and actual built output,
not an installed package from another pin. The runner copies the source into a
writable temporary directory and uses the supplied binaries. The `e2e` list in
`test/manifest.json` names the suite's cases; every upstream scenario in `e2e/`
and `extensions/*/e2e/` runs beside them, except the `UNSUPPORTED` ones, which
need upstream's checkout or development shell (gleam, git, acp-tck), the
unshipped iMessage bridge, or contradict the suite's reduced prompt reference.
Use `--case <basename>` for focused work; omit it for the full upstream-update
run.

`--harness` runs upstream's Python harness tests (`test/harness`) on the same
source and package instead, as upstream's `test.sh harness` does, with a
writable copy of the package's compiled applications as the daemon snapshot.
`HARNESS_UNSUPPORTED` deselects the tests that contradict a suite change (file
searches need the daemon's FFF worker and the suite has no rg fallback; RTK
condenses `cargo build` output) or that a packaged run cannot pass (Python 3.15's
non-recursive JSON reader, NixOS envfs, `albedo@@main`), each with its reason;
`SCENARIO_UNSUPPORTED` does the same for single scenario tests, such as one
that builds a reference daemon from a git checkout.

Tests use fake providers, temporary homes and local servers. They do not
activate your configuration, read your credentials or contact live providers.
The runner adapts the text extraction of upstream's `harness.py`,
`kernel_detach_test.py` and `mcp_editor_subscriptions_test.py` to the suite's
typed Responses content parts,
preserving their assertions, and makes `kernel_support.py` start the packaged
shipment's `albedo:main()` rather than a source build's `albedo@@main`. These
upstream fixtures are checksum-guarded (`test/fixtures/*-fixtures.json`) and
require review when changed. Skill discovery uses upstream's native catalog
filter.

Additional supervised RTK/FFF tests run in the flake Python check.
`test/fff_test.py` exercises search through the production Erlang registry;
`test/fff_stdio_test.py` checks protocol bounds, root eviction, idle exit and
watchdog deadlines. See [RTK and FFF](tool-parity.md) for worker behavior.

## Agent context

[Prompt context](prompt-context.md) documents static reference reductions and
append-only documentation retrieval. Cache regression tests assert unchanged
instructions, schemas and prior request input after ordinary tool operations;
never replace this with dynamic prompt rewriting or silent evidence eviction.

## Kernel startup recovery

Fresh local kernels validate the working directory before launching Python.
A missing directory, unavailable mount, or file in place of the directory
produces an error naming the path and suggesting restoration or `/cd`.
Albedo never creates an empty substitute or silently moves the session.
The check is in the queued-turn owner, before kernel creation, so a failed
preflight cannot leave an unverified kernel record that blocks `/cd`.

Kernel startup failures retain queued inputs and pause automatic retries.
After fixing startup, send another message to retry; replaying the same input
ID does not retry. Applying a workspace move resumes the retained queue.
A daemon restart makes one new attempt. Other transient preparation failures
keep the upstream 15-second retry. The pause is the `awaiting_person` flag in
the session state's single `suite: Suite` field, beside `composing_context`
(a context read under composition); `current_status` treats it as blocking.

The `e2e` flake check runs the real-daemon regression cases in
`test/kernel_workspace_e2e_test.py`, including the former retry deadline and
recovery after restoring or moving a workspace.

## Zoxide folder suggestions

With `zoxide` on the CLI's `PATH`, `/cd` includes matching directories from its
existing database after recent session folders, without duplicates. Bare words
use `zoxide query --list` with zoxide's ranking and multi-word matching; explicit
paths and SSH locations retain normal browsing. `/cd words` also resolves a
zoxide shortcut when no relative directory with that name exists. Queries are
debounced in the picker and bounded
by a one-second timeout. Successful local `/cd` moves run `zoxide add`; failed
moves and remote locations do not update the database. Missing zoxide or an empty
database leaves the existing picker usable. The integration runs only when the
CLI and daemon share a machine; it does not query remote zoxide databases.

## Typed Responses input items

`src/server/packages/albedo_openai/src/albedo_openai/request.gleam` replaces
the upstream Responses
encoder, which writes messages it builds itself as `{"role": ..., "content":
...}` input items; a strict endpoint parses the input as a `type`-tagged union
and rejects the request before any model sees it (Zed's cloud answers
`missing field 'type'`). The replacement adds the `message` discriminator and
encodes message text as typed content parts (`input_text`, `output_text`,
`input_image`), which is what Zed's own client sends and what the Responses
schema documents. Locally built Chat Completions messages, and every other
encoder, are unchanged. Replayed items are already typed and pass through
verbatim.

The replacement also stops claiming OpenAI strict mode for a tool whose schema
cannot satisfy it: strict requires every object level to set
`additionalProperties: false` and to list every property as required, and the
built-in tools take optional parameters. "Every object level" means every schema
reachable through `properties`, `patternProperties`, `additionalProperties`,
`unevaluatedProperties`, `propertyNames`, `items`, `prefixItems`,
`additionalItems`, `contains`, `unevaluatedItems`, `anyOf`, `oneOf`, `allOf`,
`not`, `if`/`then`/`else`, `dependentSchemas`, `dependencies`, `$defs` and
`definitions`; a schema that nests an object
behind one of those keywords and omits the rule is sent non-strict. The claim is
emitted only when the schema meets those rules, so a provider that enforces them
no longer refuses the whole request (`Invalid schema for function 'python': ...
'required' is required to be supplied and to be an array including every key in
properties`). The rules live in the suite-only `albedo_openai/strict_schema.gleam`;
`test/suite_zed_test.gleam` pins both the rules and the traversal.

OpenCode Go's Responses route shares this encoder and gets the same typed items.
The server package runs `test/suite_zed_test.gleam`, which asserts the Responses
family's `provider_request` field by field and fails when an input item or a message
content part loses its discriminator. Remove this source replacement, its
baseline checksum when upstream emits typed items.

## Temporary Codex error decoding

`src/server/packages/albedo_openai/src/albedo_openai/responses.gleam` retains
upstream support for
nested `error.message` and top-level `message`, and temporarily adds string
`error` and code-only error events. Messages take precedence over codes. Unknown
or non-string shapes retain typed malformed-error diagnostics without dumping raw
payloads. This exposes provider failures; it does not retry or suppress them.
The original failing payload was not captured, so its exact shape is unverified.

The server package runs `test/suite_codex_error_test.gleam` during its check phase.
Remove this source replacement, its baseline checksum, and
its package check when upstream handles these envelopes without dumping raw
payloads.

## Remote bundle staging

Concurrent SSH kernel starts publish their complete bundle with an atomic
directory rename. A connection that loses publication removes only its own
staging tree, including read-only directories shipped by Nix; it never moves a
second tree inside the winning bundle. A conflicting nonempty bundle is refused.
`test/remote_staging_test.py` covers writable/read-only duplicate staging,
concurrent first publication and incomplete-target rejection.

## Job readiness

The suite preserves upstream `Job.text()` and `Job.wait_for()`. The readiness
reader yields when an incomplete UTF-8 character prevents byte progress, so
later output can complete the character and the timeout remains reachable.
Regression tests exercise both paths through real supervised jobs.

## Temporary compatibility layers

Formatter, linter and LSP support are local stopgaps for the pinned upstream version.
Do not add unrelated editor features or make other extensions depend on them.
Remove each layer when upstream covers its useful behavior and the native path
passes the relevant lifecycle tests. `files.check()` runs an explicit ordered
formatting/diagnostics batch. It is not a final-reply veto or a native Stop hook.
Disabling either feature must leave ordinary files, Python, MCP and streaming
behavior intact.

LSP servers shut down after 60 seconds without an LSP operation, including
batch diagnostics. Active requests are never interrupted by idle cleanup.
Healthy servers restart lazily on the next operation with fresh document state;
failed servers still require explicit `lsp.close()` before retrying. Idle cleanup
does not discard pending edit checks or run as a session background job.

LSP owns `albedo_lsp.py`, `albedo_plugins/lsp.py`,
`extensions/lsp/` and `nix/home-manager/lsp.nix`.
Retirement also removes its `Checker` registration with `albedo_check.py`,
which runs `files.check()`, its import/registration in `extensions.gleam`, its
settings/enable wiring in `runtime.nix`, its Home Manager import, and its tests
and fixture. Replace Infra's `albedo/lsp.nix` declaration with native settings
before removing its suite options.

Formatter owns `albedo_formatter.py`, `albedo_plugins/formatter.py`,
`extensions/formatter/` and
`nix/home-manager/formatter.nix`. Retirement also removes its `Checker`
registration with `albedo_check.py`, which is its stage in `files.check()`, and
formatter registration/settings. Final-acceptance hook support has been retired; native
streaming and Stop behavior are unchanged. Compare replacements before deletion;
other suite changes may share a file. Keep lazy MCP and diff-display changes.

Linter owns `albedo_linter.py`, `albedo_plugins/linter.py`,
`extensions/linter/` and
`nix/home-manager/linter.nix`. Retirement also removes its `Checker`
registration with `albedo_check.py`, which is its `linting` stage in
`files.check()`, its
registration in `extensions.gleam`, its settings/enable wiring in `runtime.nix`,
its Home Manager import, `test/linter_python_test.py` and its fixture. Replace
Infra's `albedo/linter.nix` declaration with native settings first.

Remove retired cases from the flake checks and E2E runner, update documentation
and checksum baselines, and rerun disabled-feature, ordinary streaming and MCP
regressions against the native implementation. No runtime data migration is
required by either layer; their settings are additive public configuration.

## Provider and web integration

For OpenCode Go, upstream routes each model by the api the gateway lists; the
suite-only `albedo_ext_opencode_go/routing.gleam` and the catalog replacement
let endpoints an `opencode-go` profile names own their catalog, and the wire
replacement drops Claude effort for other Messages models. Package checks
exercise all four wire routes.
The native Responses bridge replaces the old local adapter; its narrow
reasoning-detail extension preserves encrypted items in both existing histories
and new turns, without changing native sparse tool-call indices.
`test/suite_bridge_test.gleam` checks both replay paths and index correlation.
Chat Completions tool-result images keep call and attachment order through
upstream's encoder; `test/proptest/openai_request_prop.gleam` guards it.
See [provider configuration](configuration.md#opencode-go).

`upstream/pin.json` records the current Albedo revision, which must match the
`albedo` pin's revision and NAR hash in `.tack/pins.lock.json`. Its frozen revision
in `.tack/pins.toml` keeps ordinary pin updates from advancing Albedo. Lazy MCP
uses upstream's native client, and Zed uses native transport method selection.

The suite packages ship the CLI and daemon without building or bundling the
web UI or the Photon iMessage bridge: the suite composes upstream's client and
daemon itself, and the daemon's `photon` input is an empty directory. Upstream's
iroh helper ships, as `ALBEDO_IROH_BIN`. There is no `albedo-web` output or
packaged `ALBEDO_WEB_DIST` default, and `albedo-photon` is not on PATH.
Upstream's web-serving and `photon` commands remain, but their runtimes are not
supplied. `checks.package-layout` verifies that neither package's runtime
closure includes an `albedo-web` or `albedo-photon` derivation. No upstream web
source is replaced.

The client builds upstream's component commands (`albedo`, `albedo-acp`,
`albedo-server`, `albedo-tui`, `albedo-web`) into `libexec/albedo`; `albedo`
execs its siblings from there. The package-layout check compares every
launcher with the E2E package.

## Automated sparse upstream updates

`python3 scripts/update-upstream.py` resolves upstream's `main` once, in an
isolated temporary checkout, by updating the `albedo` tack pin. To select a specific
commit, use `python3 scripts/update-upstream.py --rev <40-character-Albedo-commit>`.
The updater reads the locked `albedo` pin, realizes both pristine sources, verifies
their NAR hashes, and records both identities in its JSON report. Only the `albedo`
entry in `.tack/pins.lock.json` and its frozen revision in `.tack/pins.toml` may
change; any other pin change fails closed.
Requires Nix with flakes enabled, tack 2.x, Git and Python 3.11 or newer, and a
clean working copy. Jujutsu checkouts use `jj diff --summary` for the cleanliness
check; Git checkouts use `git status`. Neither path creates commits or pushes.

For each baseline replacement, `git merge-file` uses old pristine upstream as
base, suite as ours, and candidate pristine upstream as theirs. An unchanged
upstream file is a trivial merge retaining ours. Suite-only additions remain
unchanged. Conflicts, missing baselines, upstream deletions/possible renames,
file/directory collisions, symlinks, executable mode changes and changed binary
files require manual review. Renames are deliberately reported as deletions or
type changes, not applied by similarity; the report's `renameHints` only
suggests candidate destinations by shared identifiers. No conflict markers are written.
By default all plans must resolve before any source, checksum or pin is written;
write errors roll back. No files outside the existing overlay are copied into
`src`.

With `--apply-conflicts`, an update whose only unresolved items are text
conflicts is applied in full: clean merges, the lock, pin and both manifests
are written, and each conflicted replacement receives `git merge-file --diff3`
markers labelled `suite`, `old-upstream` and `new-upstream`. Resolve the markers
in place; `scripts/validate-upstream.sh` refuses to build while any remain in
`src` or `test`. Replacements whose upstream file was deleted, renamed or
collides with a suite-only addition are set aside: removed from `src` and
copied to `<report>-review/set-aside/` with a `.patch` describing the suite
delta to port. Missing baselines, symlinks, mode and binary changes still
write nothing.

The manifests are generated from pristine candidate bytes; suite-only additions
have no line. The whole-source NAR hash pins the pristine candidate tree
without a second file inventory. Generated `__pycache__` directories and
`.pyc` files are excluded from overlay discovery and manifests. The package's
source hash assertion, checksum guards and both package variants remain intact.
An equal Albedo revision/hash is a no-op. The updater does not retire
compatibility features or adapt `packages.nix` to upstream packaging changes;
package and daemon regressions must detect incompatibility. Changes to
upstream's Nix layout, the E2E fixture guard or the build API may therefore
require manual changes rather than an automatically successful update.

The default report is `/tmp/albedo-upstream-update.json`; choose another location
with `--report /absolute/path/report.json` outside the checkout. Exit status is
0 for updated/no-change, 2 for unresolved merges or written conflicts, and 1 for
operational errors. The report lists old/candidate Albedo identities and
their realized `oldSource`/`candidateSource` store paths, automatically merged
paths, unresolved reasons, `conflicts`, `setAside`, `renameHints`, `noDelta` and
`upstreamChanges` counts.
`noDelta` names replacements whose merged bytes equal the candidate upstream
file: retire them (delete the replacement and its baseline line) unless a test
documents why they stay. The sibling `<report>-review/` directory holds each
conflict's diff3 merge and `upstream-changes.txt`, one `A`, `R` or `M` line per
upstream path changed between the pins, for changelog and retirement review.

After a successful local update, run `bash scripts/validate-upstream.sh`. This
rejects leftover conflict markers, then runs formatting verification, both
builds, all flake checks (the updater fixtures among them), upstream's harness
tests, and the isolated E2E case set using the candidate package's `source`
and built output. The suite's own cases, which `checks.e2e` already ran
against the same package (`e2e` in `test/manifest.json`), are skipped. Extra arguments go to `scripts/test-e2e.py`, for example
`--case python_test.py` to repeat one case. It sets Erlang's explicit CA bundle as
required by the existing checks, and runs the cases on upstream's Python 3.15 kernel test environment (pytest,
xdist, hypothesis) with `uv` on `PATH`: loopback SSH cases install the remote
kernel with `uv`. No live providers or personal credentials are used.

`scripts/test-e2e.py` passes all selected cases to one pytest-xdist run, as
upstream's `e2e/run.sh` does, with one private daemon per scenario; `-j`/`--jobs`
sets how many run at once (default 2). Failed tests are rerun once, serially,
with pytest's `--lf`; a pass there is printed as `FLAKY` and the run succeeds.
`--no-retry` keeps the first result.

Two helpers shorten the merge loop. `scripts/regen-api.sh` reruns upstream's
`cli/tools/apigen` with upstream's toolchain (the `overlay-tree` dev shell) on
the pinned source with the suite's `src/server/docs/openapi.yaml`, and copies
every generated file the overlay carries or the suite contract changes back
into the overlay (reference pages under `docs/` and the web client excepted),
so merge only the contract and regenerate the rest. apigen's own Go modules
are fetched on first use. `scripts/overlay-tree.sh server|client [dir]`
copies the pinned source and the overlay to `/tmp/albedo-overlay-<component>`
and builds it once with `gleam build` in `apps/albedo` or `go build ./...` in
`cli`, leaving the tree even when the build fails. Its `shell` runs commands in
the `overlay-tree` dev shell, which has upstream's toolchains; the first build
fetches Hex packages and Go modules. After edits,
`scripts/overlay-tree.sh sync <component> [dir]` recopies the overlay, and
`<dir>/shell gleam build` or `<dir>/shell go build ./...` compiles incrementally.
Overlay files that still hold conflict markers are compiled as pristine
upstream, so several people can fix their own files before every conflict is
resolved. `python3 scripts/update-upstream.py --sync-manifests` then rewrites both
checksum manifests for the current overlay from the
pinned pristine source, after porting into a newly replaced upstream file or
retiring one.

Suite-wide license files, dependency notices and the `source/suite` link live in
a symlink wrapper around each component (`passthru.unwrapped` is the build).
Dependency notices come from each component's dependency sources (Hex packages
and `vendor/`, Go modules, Cargo crates), not from its build tree, so editing
docs, tests, scripts or Nix outside a component's own inputs rebuilds only the
wrappers, not render, server or client.

### Publication boundary

The updater is a local preparation tool, not an unattended update service.
GitHub is a mirror: no scheduled Actions updater, publishing token, bot branch
or pull request publisher is installed. Review candidate changes and run the
validation script before publishing through the canonical repository. A clean
text merge does not establish API compatibility or retire suite features.
