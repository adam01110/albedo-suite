# Source attribution

The files under `src/server/` and `src/client/` replace files from Albedo at
revision `c838787d02713819d3af56529bf73e61a2b9e385`,
<https://tangled.org/okami.mom/albedo>. Albedo is copyright 2026 okami.mom,
ptr.pet, aly.codes and the other contributors in its git history, licensed under
the GNU Affero General Public License v3.0 only with the Classpath exception.
The root `LICENSE` reproduces that revision's license and exception verbatim;
`LICENSES/albedo-AUTHORS.md` preserves its authors notice. The suite extends the
same Classpath exception to its modifications.

Suite-authored code, packaging, modules, helpers, tests and documentation are
copyright 2026 Adam0 and licensed under the same AGPL-3.0-only with Classpath
exception, except where third-party notices specify otherwise. The license update
is dated 2026-11-02 and the suite modifications described below date from
2026-11-11 onward; the suite's version history dates each change. Earlier
versions retain their original licenses.

The previous upstream pin was `154c6911d6a491aeeecacf26a06b6ae8c4bc70e1`,
licensed under MPL 2.0. Original MPL-covered portions retained from that source
remain subject to their MPL notices and source-availability requirements; the
new upstream license does not erase those obligations or relicense third-party
code. The MPL text is retained in `LICENSES/albedo-MPL-2.0.txt`. The earlier
WTFPL v2 text is retained in `LICENSES/albedo-WTFPL.txt`. Separately licensed
components, including the MPL-covered madoromi colours identified by upstream,
retain their own terms.

Modifications add opt-in lazy MCP lifecycle/bindings, explicit staged formatting
and local LSP batch checks, isolated local LSP compatibility tools,
mandatory RTK command filtering and
FFF search,
a native Zed provider using existing protocol adapters and bounded NDJSON framing,
Zed browser callback/account confirmation and account-scoped inference JWT renewal,
narrow native OAuth confirmation and native HTTP transport integration,
OpenCode Go SDK-metadata routing and endpoint-scoped discovery caches on the
native OAuth, account rotation and portable wire implementation,
encrypted-reasoning history compatibility in the native Responses bridge,
recoverable kernel startup failures with workspace validation,
atomic concurrent SSH bundle publication with read-only staging cleanup,
quota poller deadline recovery and newest-report projection,
reversible provider-profile availability and model-discovery filtering,
cache-stable startup reference reductions with on-demand API documentation,
Vim-style CLI composer editing with a footer mode indicator, recoverable queued
inputs on interruption,
explicit Base16 terminal palettes, formatted CLI context inspection with a raw toggle,
a passive bounded TUI activity sidebar derived from existing stream events,
provider-independent session token cost estimates beside the cached-token footer,
in the session list and as an all-session total on the session screen,
zoxide suggestions and successful local move tracking in the folder picker,
per-account availability toggles, session cost estimates in a fetched currency,
a `/usage` profile tab, a memory heading index, terminal image previews of
attachments and tool images, desktop turn notifications, configurable terminal
icons, an agents sidebar, monitor snapshots of running agents and quotas,
and optional default CLI diff visibility. README.md lists each change with its
documentation. `upstream/server.sha256` and `upstream/client.sha256` record
the upstream files the replacements under `src/server/` and `src/client/`
derive from.
`test/model_catalogs_e2e_test.py` builds on upstream's
`e2e/scenarios/providers/model_catalogs_test.py` for provider model lists and endpoint-scoped
cache fixtures; upstream's case still runs unchanged. Guarded text adapters
for native `harness.py`, `kernel_detach_test.py` and
`mcp_editor_subscriptions_test.py` accept typed Responses
content parts without removing their assertions, and a guarded adapter for
`kernel_support.py` starts the packaged shipment's entry point instead of a
source build's. Skill discovery uses upstream's native catalog filtering
without a suite fixture change.

Upstream's complete third-party notices are preserved in
`LICENSES/albedo-THIRD_PARTY_NOTICES.md`. Dependencies and packaged runtime
components remain under their original licenses. Builds use upstream's own
locked flake and package definitions rather than vendoring all its code or
dependencies into this repository.
