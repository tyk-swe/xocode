# xocode

**xocode** is a single-binary Go CLI and Bubble Tea TUI implementation of **T3 Code's Orchestrator V2**, bringing durable multi-thread coding-agent orchestration, hidden-ref Git checkpoints, Git worktrees, approvals, steering, forking, subagents, and durable YAML workflows directly to your terminal with one local server shared by all your terminals.

![xocode TUI showing a finished Codex turn in an isolated worktree, with the context sidebar listing modified files](./docs/images/tui-thread.png)

## What you get

- **Shared local server**: Pure command decisions, atomic SQLite WAL commits, per-thread FIFO effect lanes, and honest crash recovery. Closing a terminal leaves accepted work running.
- **Every agent in one place**: Built-in Claude Code and Codex adapters with live model discovery, automatic `PATH` discovery for local coding agents, ACP registry installs, and custom ACP commands with portable cross-driver handoffs.
- **Terminal workspace**: An OpenCode-inspired Bubble Tea TUI with transcript folding, syntax-highlighted diffs, context sidebar, slash commands, prompt history, stash, attachments, and a full-screen diff viewer.
- **Checkpoints and worktrees**: Hidden-ref Git checkpoints (`refs/xocode/checkpoints/<thread-id>/<ordinal>`) staged through an isolated `GIT_INDEX_FILE`, per-thread worktrees with `setup` and `settle` scripts, and workspace-isolated coordinated rollbacks.
- **Pull requests, checks, and issues**: Native support for GitHub, GitLab, Bitbucket Cloud, Azure DevOps, and Forgejo, plus optional Linear or Jira Cloud issue trackers.
- **Subagents and durable workflows**: Loopback MCP delegation tools, native provider subagents, background continuations, scheduled tasks, and resumable YAML workflows with human `ask` gates and HTTP hooks.
- **Secrets and 1Password**: Masked `request_secret` cards that keep values out of thread transcripts, plus `op://` references via 1Password Connect or the 1Password CLI.

## Install

xocode needs `git` on your `PATH`. Download a prebuilt binary for Linux, macOS, or Windows from [GitHub Releases](https://github.com/tyk-swe/xocode/releases/latest), or install it with Go 1.26+:

```bash
# Linux or macOS: download the latest release and put xocode on your PATH
os=$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSL "https://github.com/tyk-swe/xocode/releases/latest/download/xocode_${os}_${arch}.tar.gz" | tar -xz xocode
sudo mv xocode /usr/local/bin/

# Or install from source into $GOPATH/bin
go install github.com/tyk-swe/xocode/cmd/xocode@latest
```

Verify installation and check available providers and models:

```bash
xocode version
xocode doctor
xocode config show
xocode provider list
xocode provider status
xocode provider models
```

Sign in to at least one installed agent CLI (such as Claude Code or Codex), or install an ACP agent with `xocode provider install <agent-id>`. See [Install and setup](./docs/user/install.md) and [Providers and ACP](./docs/user/providers.md).

## Quickstart

```bash
# 1. Launch the interactive TUI for the current Git repository (or pass a path)
xocode .

# 2. Or drive xocode headlessly from the CLI
xocode project add /path/to/repo
xocode thread start "Add unit tests for parser" --project /path/to/repo --provider claude --worktree
xocode thread list
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
```

| Review every turn's diff | Approve tool calls inline |
| --- | --- |
| ![Full-screen diff viewer with a file list and syntax-highlighted changes](./docs/images/tui-diff.png) | ![Permission request for a shell command with allow and decline choices](./docs/images/tui-approval.png) |

## Documentation

- [Install and setup](./docs/user/install.md)
- [Working with threads](./docs/user/threads.md)
- [Interactive TUI and keybindings](./docs/user/tui.md)
- [Permission modes](./docs/user/permission-modes.md)
- [Checkpoints and worktrees](./docs/user/checkpoints.md)
- [Providers and ACP](./docs/user/providers.md)
- [Pull requests, checks and issues](./docs/user/source-control.md)
- [CLI reference](./docs/user/cli.md)

[All docs](./docs/README.md) has the complete user guide, internals, and development runbooks.

## Contributing

Read [CONTRIBUTING.md](./CONTRIBUTING.md) before opening a pull request. Build and test with the [development runbook](./docs/operations/00_development.md), and see [Architecture](./docs/internals/01_architecture.md) for package boundaries and invariants.

## License & Attribution

`xocode` is licensed under [AGPL-3.0-only](LICENSE), including Section 13 source disclosure obligations for modified network deployments. The project owner reserves the right to change the license for future releases and to offer commercial or alternative licenses. See the [licensing policy](LICENSING.md) and [NOTICE](NOTICE) for full scope, trademark terms, and commercial licensing inquiries (`support@mail.tyk.sh`).

All contributions are governed by the [Contributor License Agreement](CLA.md), which grants the project owner sublicensing and relicensing rights while you retain copyright in your work. Contributors should read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request. Report vulnerabilities privately under the [security policy](SECURITY.md). Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).

`xocode` is a Go CLI/TUI port and adaptation of the Orchestrator V2 architecture, domain contracts, event/outbox/projection model, capability-driven provider adapter interfaces, hidden-ref checkpointing design, and durable workflow semantics from **T3 Code** (`Copyright (c) 2026 T3 Tools Inc.`, MIT License). See [NOTICE](NOTICE) for full attribution and the original MIT license notice.

The terminal interface design, color palette, and wordmark follow **OpenCode** (`Copyright (c) 2025 opencode`, MIT License). See [NOTICE](NOTICE) for the original MIT license notice.
