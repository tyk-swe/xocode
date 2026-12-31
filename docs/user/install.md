# Install and setup

xocode needs `git` on your `PATH`. It ships as one self-contained binary for Linux, macOS, and Windows on `amd64` and `arm64`.

## Download a release

Each [GitHub release](https://github.com/tyk-swe/xocode/releases) has an archive per platform, named `xocode_<os>_<arch>.tar.gz` (`.zip` on Windows), and a `checksums.txt` with their SHA-256 sums.

```bash
os=$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSLO "https://github.com/tyk-swe/xocode/releases/latest/download/xocode_${os}_${arch}.tar.gz"
curl -fsSLO "https://github.com/tyk-swe/xocode/releases/latest/download/checksums.txt"
sha256sum --ignore-missing -c checksums.txt &&
  tar -xzf "xocode_${os}_${arch}.tar.gz" xocode &&
  sudo mv xocode /usr/local/bin/
```

On macOS, replace `sha256sum` with `shasum -a 256`. On Windows, extract `xocode.exe` from the `.zip` and put it in a folder on your `PATH`.

## Install with Go or from source

With **Go 1.26+**:

```bash
# Install a tagged release into $GOPATH/bin
go install github.com/tyk-swe/xocode/cmd/xocode@latest

# Or build a local binary from a source checkout
go build -o xocode ./cmd/xocode
```

`xocode version` reports the release version for downloaded archives and `go install` of a tag. A build from an untagged Git commit reports a pseudo-version made from the commit, and a build without Git metadata reports `dev`.

## Set up and sign in to a provider

xocode drives the coding-agent CLIs already installed on your machine. Claude Code and Codex are configured by default, and local coding agents on your `PATH` (such as OpenCode, Cursor, Gemini CLI, GitHub Copilot, Grok Build, Kiro, Muse Code, fx, Antigravity, and Pi) are discovered automatically. When you start a thread without `--provider` or an explicit `defaults.provider` setting, xocode automatically falls back to the first available enabled provider.

You can also install agents from the [ACP registry](https://agentclientprotocol.com/get-started/registry) with `xocode provider install <agent-id>` or add a custom command with `xocode provider add-acp`. Provider changes reload live in the running server without needing a manual restart. Most agents require signing in with their own CLI before starting a session. See [Providers and ACP](./providers.md) for per-agent setup and authentication notes.

## Verify installation

Check the installed version, verify Git, SQLite integrity, and provider availability, and inspect available models:

```bash
xocode version
xocode doctor
xocode config show
xocode provider list
xocode provider status
xocode provider models
```

`xocode doctor` exits non-zero and prints setup commands when no enabled providers are available.

## First run

Launch the interactive TUI inside a Git repository or pass a path:

```bash
xocode .
```

Or register a project and start a thread headlessly from the CLI (pass `--provider` only if you want to override automatic selection):

```bash
xocode project add /path/to/repo
xocode thread start "Add unit tests for parser" --project /path/to/repo --worktree
xocode thread list
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
```

## Shell completion

Generate and load shell completion scripts for Bash, Zsh, Fish, or PowerShell. Completions support subcommands, flags, thread IDs, projects, providers, models, configuration keys, and linked environments.

```bash
# Bash (add to ~/.bashrc)
source <(xocode completion bash)

# Zsh (ensure compinit is enabled in ~/.zshrc)
xocode completion zsh > "${fpath[1]}/_xocode"

# Fish
xocode completion fish > ~/.config/fish/completions/xocode.fish

# PowerShell (add to $PROFILE)
xocode completion powershell | Out-String | Invoke-Expression
```

## Upgrading

Download the new release archive or rerun `go install`, then close older xocode processes and use matching client and server versions. The first start of a newer server upgrades the local SQLite database and retires the old terminal relay. If you run into problems, see [Local server and diagnostics](./server.md).
