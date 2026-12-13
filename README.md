<!-- rumdl-disable MD033 MD041 -->

<div align="center">

# albedo-suite

Extensions and Nix integration for [Albedo](https://tangled.org/okami.mom/albedo).

[![Repo Size](https://img.shields.io/github/repo-size/adam01110/albedo-suite?style=flat-square&labelColor=504945&label=repo%20size&color=3c3836)](https://github.com/adam01110/albedo-suite)
<br />
[![Nix](https://img.shields.io/badge/Nix-flakes-8ec07c?style=flat-square&labelColor=504945&logo=nixos&logoColor=ebdbb2)](https://nixos.wiki/wiki/Flakes)

[What it changes](#what-it-changes) - [Usage](#usage) - [Development](#development)

</div>

This repo holds the Albedo code used by my Nix configuration. Personal settings,
providers, skills and SOPS declarations stay in Infra.

> [!WARNING]
> This repository is almost entirely AI-generated, and I rarely review it. It
> exists as glue for my own Albedo setup, not as a standalone project. I do not
> provide support for it or accept responsibility for its use.

## What it changes

| Component | Behavior |
| --- | --- |
| [Lazy MCP](docs/lazy-mcp.md) | Connect to a server when explicitly requested, rather than at session startup, close each one after its own idle timeout, and list loaded servers in the sidebar under skills. |
| [Explicit file checks](docs/formatter.md) | Format tracked files, then collect diagnostics and lint findings in one `files.check()` call. |
| [Local LSP](docs/lsp.md) | Start a language server on an explicit diagnostics or navigation call. |
| [Linters](docs/linter.md) | Run configured CLI linters read-only in `files.check()` and report parsed findings. |
| [Monitor snapshots](docs/monitor.md) | Export running-agent status and cached connected-account quotas without starting the daemon. |
| [RTK and FFF](docs/tool-parity.md) | Filter supported commands through RTK and replace file search with FFF. |
| [Zed provider](docs/zed.md) | Native hosted-model streaming with tool choice, thinking, effort and usage. |
| [Provider availability](docs/provider-availability.md) | Disable or re-enable one account with Ctrl+T on the `/accounts` list, or a whole saved setup under advanced. |
| [Usage profile](docs/usage-profile.md) | Add a `/usage` profile tab with lifetime stats, streaks and a year-long token calendar. |
| [Session cost](docs/session-cost.md) | Estimate USD per session in the footer and session list, with a total over every stored session, optionally shown in another currency at ECB rates. |
| [Quota display](docs/development.md#quota-display) | Show `/quota` readings as the share remaining rather than the share used. |
| CLI resume | `albedo resume` without an ID reopens the root session with the newest reply in the current directory, skipping archived sessions, and fails when none has run there. |
| [Vim editing](docs/vim.md) | Modal composer motions and edits, with the current mode in the footer. |
| [Agents sidebar](docs/agents-sidebar.md) | List open child agents, working or idle, directly under background jobs. |
| [TUI activity](docs/activity-sidebar.md) | Show passive current and recent tool activity below background jobs. |
| [Turn notifications](docs/turn-notifications.md) | Raise a desktop notification through the terminal when a turn ends while it is unfocused. |
| [Zoxide folders](docs/development.md#zoxide-folder-suggestions) | Suggest zoxide directories in `/cd` when zoxide is installed. |
| [Terminal icons](docs/configuration.md#terminal-icons) | Replace the TUI's row, status, host and agent icons from `~/.config/albedo/icons.json`. |
| [Inline redraw](docs/development.md#terminal-ux) | Keep the inline TUI from stacking stale header rows when the terminal narrows. |
| [Image previews](docs/tool-images.md) | Display attachments and tool-returned images in supported terminals. |
| [Prompt context](docs/prompt-context.md) | Keep startup references compact and retrieve full API docs explicitly. |
| CLI diffs | Show diffs by default when enabled. The existing toggle still works. |
| Home Manager | Install Albedo and merge settings while preserving runtime authentication. |

MCP, formatting and LSP are disabled until configured. The suite supplies no personal
provider profiles or server list.

Formatting and LSP are temporary compatibility layers, not a long-term fork
API. Keep them isolated and remove them when upstream covers the needed behavior.
[Retiring these layers](docs/development.md#temporary-compatibility-layers) lists
what to remove.

## Usage

Add the flake input using the Tangled remote and the repository's DID:

```nix
inputs.albedo-suite.url =
  "git+https://tangled.org/did:plc:4yew6fq5qsishjxq7mizijnz";
```

The suite resolves Nixpkgs from its Tack pins and does not expose a
`nixpkgs` flake input for downstream `follows`. A parent Tack project can
override suite pins through `tackOverrides`.

Import the module into Home Manager:

```nix
{inputs, ...}: {
  imports = [inputs.albedo-suite.homeManagerModules.default];

  programs.albedo = {
    enable = true;
    showDiffs = true;
  };
}
```

The module extends upstream's Home Manager module: client options stay under
`programs.albedo`, and the daemon's home and settings live under
`services.albedo`. The Albedo home (`services.albedo.home`) defaults to
`$XDG_DATA_HOME/albedo` (`~/.local/share/albedo` unless Home Manager's
`xdg.dataHome` is changed). The module does not move existing data. Stop the
daemon before activation; the suite's guard refuses to merge settings while it
is running. `services.albedo.enable` is optional: without it the CLI keeps
starting the daemon on demand.

[Configuration](docs/configuration.md) covers providers, MCP credentials,
formatter commands and other options. Activation merges settings into the
existing documents. Removing an entry from Nix does not delete its runtime copy.

## Development

```console
nix build .#albedo-defaults
nix flake check
nix fmt
```

`albedo-defaults` shows diffs by default. `albedo-patched` keeps upstream's diff
default. Home Manager selects the package through `showDiffs`, which defaults
to false. Both packages include the server changes.

Edit the files under `src/` directly. There are no patch files. Upstream's own
flake, locked as the `albedo` input, builds the pinned source with the suite's
replacements copied in; checksum checks reject changed upstream files first.

[Development details](docs/development.md) cover checks, daemon tests and the
upstream updater. Read the [maintenance guide](docs/agent-maintenance.md) before
changing suite behavior or updating upstream.

## License

This repository is licensed under the [GNU Affero General Public License v3.0
only with the Classpath exception](LICENSE), matching upstream Albedo. The
exception permits linking independent modules under their own licenses.
[The source notices](THIRD_PARTY_NOTICES.md) and `LICENSES/` retain upstream
attribution, historical MPL obligations and separately licensed components.
[Source instructions](docs/package-sources.md) cover distribution and remote
network source obligations.
