# Install and setup

xocode requires **Go 1.26+** and `git` on your `PATH`. Normal builds use pure-Go SQLite with zero CGO dependencies.

## Install from Go or source

```bash
# Install directly from GitHub into $GOPATH/bin
go install github.com/tyk-swe/xocode/cmd/xocode@latest

# Or build a local binary from a source checkout
go build -o xocode ./cmd/xocode
```

## Verify installation

Check the installed version, inspect effective configuration, and see which provider CLIs and models are available:

```bash
xocode version
xocode doctor
xocode config show
xocode provider list
xocode provider status
xocode provider models
```

## Sign in to a provider

xocode drives the coding-agent CLIs already installed on your machine. Claude Code and Codex are configured by default, and local coding agents on your `PATH` (such as OpenCode, Cursor, Gemini CLI, GitHub Copilot, Grok Build, Kiro, Muse Code, fx, Antigravity, and Pi) are discovered automatically at server startup.

You can also install agents from the [ACP registry](https://agentclientprotocol.com/get-started/registry) with `xocode provider install <agent-id>` or add a custom command with `xocode provider add-acp`. Most agents require signing in with their own CLI before starting a session. See [Providers and ACP](./providers.md) for per-agent setup and authentication notes.

## First run

Launch the interactive TUI inside a Git repository or pass a path:

```bash
xocode .
```

Or register a project and start a thread headlessly from the CLI:

```bash
xocode project add /path/to/repo
xocode thread start "Add unit tests for parser" --project /path/to/repo --provider claude --worktree
xocode thread list
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
```

## Upgrading

Close older xocode processes before upgrading and use matching client and server versions. The first start of a newer server upgrades the local SQLite database and retires the old terminal relay. If you run into problems, see [Local server and diagnostics](./server.md).
