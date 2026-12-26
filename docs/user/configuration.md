# Configuration

Configuration is stored in `~/.xocode/config.toml` (overridable via `XOCODE_HOME` or `--home`).

## Home directory layout

| Path | Purpose |
| --- | --- |
| `config.toml` | Defaults, settlement policy, provider settings, MCP servers, and disabled skills. |
| `state.db` | Local SQLite WAL state database (configurable via `db_path`). |
| `attachments/` | Private copies of files and images attached to prompts. |
| `secrets/` | Saved secret values and 1Password references. |
| `agents/` | Native agents installed from the ACP registry. |
| `run/` | Active server token (`server.json`) and per-session MCP token files. |
| `scratch/` | Working directories for `--scratch` threads. |
| `workflows/` | Global YAML workflow definitions. |

Snapshots and rollbacks leave `config.toml`, `secrets/`, `attachments/`, `agents/`, `run/`, and `state.db` alone, even when they sit inside the workspace or the workspace is the xocode home itself.

## Example `config.toml`

Built-in Claude Code and Codex providers automatically discover live model catalogs and option descriptors from installed CLIs (`xocode provider models`) while falling back to curated defaults and merging any custom `models` configured below. You can add custom strict ACP-compliant agents either via `xocode provider add-acp` or by editing `config.toml`.

```toml
# db_path = "/custom/path/state.db"  (optional, defaults to state.db in the home)
# custom_instructions = "Keep answers concise and always run tests before finishing."

[defaults]
provider = "claude"
model = "claude-opus-5-5"
effort = "medium"
fast_mode = false
follow_up_behavior = "steer"
runtime_mode = "approval-required"
interaction_mode = "default"
use_worktree = false
auto_checkpoint = true
usage_limit_retry = true
theme = "auto"

[settlement]
after_days = 7
settle_on_pull_request_terminal = true
keep_threads_with_pull_requests = false

[notifications]
enabled = true
method = "auto" # auto, osc9, osc777, bel, or off
only_when_unfocused = true
tmux_passthrough = true
on_complete = true
on_failure = true
on_prompt = true

[providers.claude]
driver = "claude"
display_name = "Claude Code"
command = "claude"
default_model = "claude-opus-5-5"

[providers.codex]
driver = "codex"
display_name = "Codex"
command = "codex"
default_model = "gpt-6.2-sol"

[providers.my-acp-agent]
driver = "acp"
display_name = "My ACP Agent"
command = "my-acp-cli"
args = ["--stdio"]
default_model = "default"
models = ["custom-model-1"]
workdir = "/path/to/agent/dir"
enabled = true

[providers.my-acp-agent.env]
MY_AGENT_LOG = "warn"
```

A provider `command` must be a command name found on `PATH` or an absolute path, and relative paths are never resolved against the project directory. `xocode provider add-acp` and `xocode config set providers.<id>.command` turn a relative command into an absolute path from the directory you run them in.

## Inspecting and updating settings

```bash
xocode config show
xocode config init [--force]
xocode config set <key> <value>
```

`xocode config show` uses the running server's settings. When the server is stopped, it previews the settings and providers for your current shell. After changing provider configuration or environment variables, let active work finish and run `xocode server restart` from the desired shell.

Supported `config set` keys (also listed by `xocode config set --help`):

- `defaults.provider`, `defaults.model`, `defaults.effort`, `defaults.fast_mode`, `defaults.follow_up_behavior`, `defaults.runtime_mode`, `defaults.interaction_mode`, `defaults.use_worktree`, `defaults.auto_checkpoint`, `defaults.usage_limit_retry`, `defaults.theme` (`auto`, `dark`, or `light`)
- `settlement.after_days`, `settlement.settle_on_pull_request_terminal`, `settlement.keep_threads_with_pull_requests`
- `notifications.enabled`, `notifications.method`, `notifications.only_when_unfocused`, `notifications.tmux_passthrough`, `notifications.on_complete`, `notifications.on_failure`, `notifications.on_prompt`
- `db_path`, `custom_instructions`
- `providers.<id>.default_model`, `providers.<id>.command`, `providers.<id>.display_name`, `providers.<id>.enabled`, `providers.<id>.workdir`, `providers.<id>.auth_method`

## Project instructions

xocode layers global and repository instructions automatically across Claude Code, Codex, and ACP sessions in deterministic order:

1. Global `custom_instructions` from `~/.xocode/config.toml`.
2. Repository `instructions` from `xocode.toml` at the repository root, accepting either inline text or repository-relative file globs (for example `instructions = ["docs/rules/*.md", "STYLE.md"]`). Paths and symlinks that escape the repository root are rejected.
3. Hierarchical `AGENTS.md` and `AGENTS.override.md` files from the repository root down to the active working directory. When a directory has no `AGENTS.md`, xocode falls back to `CLAUDE.md` in that directory.

Before injecting instructions into a provider session, xocode skips files that the provider already loads natively (`CLAUDE.md` for Claude Code, and `AGENTS.md` / `AGENTS.override.md` for Codex), while ACP sessions receive the complete bundle. Combined injected instructions are capped at 32 KiB with an explicit truncation notice when exceeded.

Scaffold a starter `AGENTS.md` in a repository without overwriting an existing file using `/init` in the TUI or `xocode project init [--force]` in the CLI. Inspect every active instruction source, its tier, byte size, and truncation status with `/instructions` (aliases `/rules`, `/memory`) in the TUI or `xocode config show` in the CLI.

## Lifecycle hooks

Declarative `[[hooks]]` entries run shell commands on agent lifecycle events (`PreToolUse`, `PostToolUse`, `PermissionRequest`, and `Stop`). You can configure global hooks in `~/.xocode/config.toml` and repository hooks in `xocode.toml` at the repository root.

```toml
[[hooks]]
name = "audit-tools"
event = "PreToolUse"
matcher = "Bash*"
timeout_seconds = 30
blocking = true
command = "./scripts/audit-tool.sh"
```

Each hook defines `name`, `event`, and `command`, with optional `matcher` (glob pattern matched against the tool name), `timeout_seconds` (defaults to `30`, maximum `300`), and `blocking` (whether a non-zero exit or deny decision blocks the event).

Global hooks in `~/.xocode/config.toml` are always active and appear in `xocode config show` (both text and `--json` output). Repository hooks and `[[scripts]]` in `xocode.toml` are security-gated together by repository trust. Untrusted repository hooks are skipped until you inspect them with `xocode project show` and approve them with `xocode project trust <project>` (or revoke approval with `xocode project trust --revoke <project>`). Changing scripts or hooks in `xocode.toml` invalidates prior trust until you approve the updated file again.

## Canonical terms and aliases

To keep CLI flags, TUI commands, and configuration keys consistent while preserving backward compatibility, xocode uses the following canonical terms alongside their supported aliases:

- **Lifecycle hooks**: Declarative `[[hooks]]` in `config.toml` and `xocode.toml` that run on agent events (`PreToolUse`, `PostToolUse`, `PermissionRequest`, `Stop`). Inspect them with `xocode config show` and `xocode project show`.
- **Workflow webhooks**: Incoming HTTP webhook URLs for YAML workflows. Manage them with `xocode workflow webhooks` (alias `xocode workflow hooks`) or `Workflow webhooks` in the TUI `Workflow tools` menu.
- **Worktree layout hook**: The `--worktree-layout-hook` project flag, which runs a shell command once after creating a worktree rather than on agent lifecycle events.
- **Instructions**: Layered global and repository guidance (`custom_instructions`, `xocode.toml` `instructions`, and `AGENTS.md` / `CLAUDE.md`). Inspect them with `/instructions` in the TUI (aliases `/rules`, `/memory`) or `xocode config show` in the CLI.
- **Permissions (`runtime_mode`)**: Controls approval requirements for tool execution. Configure the default via `defaults.runtime_mode`, set it on CLI thread commands with `--permissions` (alias `--mode`), or change it in the TUI with `/permissions`.
- **Interaction mode (`interaction_mode`)**: Controls build vs plan workflow behavior. Configure the default via `defaults.interaction_mode`, set it on CLI thread commands with `--interaction`, or change it in the TUI with `/mode` or `/plan`.


