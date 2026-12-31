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
| `terminals/` | Saved output of persistent workspace terminals. |
| `history.jsonl` | TUI prompt history. |
| `drafts.json`, `draft-attachments/` | Unsent TUI drafts and their attached files, restored when you reopen the TUI. |
| `service.env` | Environment variables loaded when the server starts. |

Snapshots and rollbacks leave `config.toml`, `service.env`, `secrets/`, `attachments/`, `agents/`, `run/`, the saved drafts, and `state.db` alone, even when they sit inside the workspace or the workspace is the xocode home itself.

## Example `config.toml`

Built-in Claude Code and Codex providers automatically discover live model catalogs and option descriptors from installed CLIs (`xocode provider models`) while falling back to curated defaults and merging any custom `models` configured below. You can add custom strict ACP-compliant agents either via `xocode provider add-acp` or by editing `config.toml`.

```toml
# db_path = "/custom/path/state.db"  (optional, defaults to state.db in the home)
# custom_instructions = "Keep answers concise and always run tests before finishing."
# new_worktrees_start_from_origin = false
# disabled_skills = ["example-skill"]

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

[worktree_cleanup]
enabled = false
inactive_after_days = 7
clean_settled = true
clean_merged_pr = true
protect_dirty = true

[compaction]
auto_compact_tokens = 100000
background_compact_ratio = 0.65
idle_mode = "before_cache_expiry" # before_cache_expiry, on_return, or never
idle_lead_seconds = 120
handoff_token_cap = 4000

[notifications]
enabled = true
method = "auto" # auto, osc9, osc777, bel, or off
only_when_unfocused = true
tmux_passthrough = true
on_complete = true
on_failure = true
on_prompt = true

[server]
host = "127.0.0.1"
port = 0
# tls_cert_file = "/path/to/cert.pem"
# tls_key_file = "/path/to/key.pem"
# allowed_origins = ["https://example.com"]

[diagnostics]
# prune_interval_hours = 6  (pruning runs only when this is set)
outbox_retention_hours = 24
tool_payload_retention_days = 7
# otlp_endpoint = "http://127.0.0.1:4318/v1/traces"
keep_awake = true

[text_generation]
provider = "openai" # openai, anthropic, openrouter, ollama, or openai-compatible
# base_url = "https://api.openai.com/v1"
api_key_env = "OPENAI_API_KEY"
# api_key_ref = "secret:openai-key"
model = "gpt-5-mini"

[text_generation.models]
default = "gpt-5-mini"
# thread_title = "gpt-5-nano"
# pr_guide = "gpt-5-mini"
# commit = "gpt-5-nano"
# branch = "gpt-5-nano"
# pr_copy = "gpt-5-mini"

[mcp]
bind_address = "127.0.0.1"
port = 0
allow_local_webhooks = false

[tui]
leader_key = "ctrl+x"
send_shortcut = "enter"
tool_call_visibility = "show_all" # show_all, hide_successful, hide_all, or zen

[github.accounts]
# hosts = { "github.com" = "personal" }
# owners = { "my-org" = "work" }
# repos = { "my-org/repo" = "work" }

[vcs]
# fetch_interval_seconds = 60  (0 disables background remote fetch)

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

# Client MCP servers can also be managed with `xocode mcp add|remove|enable|disable`.
# [mcp_servers.docs]
# enabled = true

# Lifecycle hooks run shell commands on PreToolUse, PostToolUse, PermissionRequest, or Stop.
# [[hooks]]
# name = "lint-after-edit"
# event = "PostToolUse"
# matcher = "*edit*"
# command = "gofmt -l ."
# timeout_seconds = 30
# blocking = false

# Global permission rules can also be managed with `/permissions` in the TUI.
# [[permission_rules]]
```

Background Git fetch runs once per repository and backs off when idle. Set `fetch_interval_seconds = 0` under `[vcs]` to disable it. To fast-forward the clean default branch when it falls behind its upstream, run `xocode project set <id-or-path> --auto-pull`. This is a local opt-in for each project. Run `xocode project set <id-or-path> --clear-auto-pull` to turn it off.

A provider `command` must be a command name found on `PATH` or an absolute path, and relative paths are never resolved against the project directory. `xocode provider add-acp` and `xocode config set providers.<id>.command` turn a relative command into an absolute path from the directory you run them in.

See [Interactive TUI](./tui.md#customizing-keybindings) for `[tui]` keybindings, [Checkpoints and worktrees](./checkpoints.md) for `[worktree_cleanup]`, [Local server and diagnostics](./server.md) for `[server]` and `[diagnostics]`, [Pull requests, checks and issues](./source-control.md) for `[github]`, and [Permission modes](./permission-modes.md) for `[[permission_rules]]`.

## Compaction, provider updates, text generation, and external MCP

- `[compaction]`: Controls automatic context compaction and handoff sizing. `auto_compact_tokens` sets the token threshold (100000 to 1000000, default `100000`). `background_compact_ratio` sets the fraction of `auto_compact_tokens` at which active sessions start background compaction (greater than `0` up to `1`, default `0.65`). `idle_mode` chooses when idle compaction runs (`before_cache_expiry`, `on_return`, or `never`), `idle_lead_seconds` sets how many seconds before cache expiry to compact (default `120`), and `handoff_token_cap` bounds portable provider handoff summaries (1024 to 64000, default `4000`).
- `[provider_updates]`: Configures optional background auto-updates for idle vendor CLIs (`claude`, `codex`, `pi`). Set `auto_update = true` to opt in (default `false`), `check_interval_hours` to control polling cadence (default `6`), and `soak_window_hours` to set the minimum release age before auto-upgrading (default `24`). Releases rated `broken` or `unsupported` are always skipped, and individual providers can override their upgrade command via `upgrade_command = [...]` under `[providers.<id>]`.
- `[text_generation]`: Configures an auxiliary model provider (`openai`, `anthropic`, `openrouter`, `ollama`, or `openai-compatible`) for generating thread titles, PR review guides, commit messages, branch names, and PR copy. Set `api_key_env` or `api_key_ref` for authentication, `base_url` for custom endpoints, and override per-feature models under `[text_generation.models]` (`default`, `thread_title`, `pr_guide`, `commit`, `branch`, `pr_copy`).
- `[mcp]`: Configures the optional external MCP HTTP listener (`bind_address`, `port`, and `allow_local_webhooks`). Manage bearer tokens and inspect the endpoint URL with `xocode mcp url` and `xocode mcp token`. Client MCP servers live under `[mcp_servers]` and can be managed with `xocode mcp add`.

## Inspecting and updating settings

```bash
xocode config show
xocode config get <key>
xocode config init [--force]
xocode config set <key> <value>
```

`xocode config show` uses the running server's settings, including configured fallback defaults and per-provider model visibility rules (`hidden_models` and `model_order`). `xocode config get <key>` prints the effective value of any supported configuration key (add `--json` for structured output). When the server is stopped, both commands preview the settings and providers for your current shell. Provider configuration edits made through `xocode provider` or `xocode config set` reload the running server's provider registry live without restarting the server. If you change shell environment variables (such as `PATH` or API keys) that the background server inherits, let active work finish and run `xocode server restart` from the desired shell.

Supported `config get` and `config set` keys (also listed by `xocode config set --help`):

- `defaults.provider`, `defaults.model`, `defaults.fallback_provider`, `defaults.fallback_model`, `defaults.effort`, `defaults.fast_mode`, `defaults.follow_up_behavior`, `defaults.runtime_mode`, `defaults.interaction_mode`, `defaults.use_worktree`, `defaults.auto_checkpoint`, `defaults.usage_limit_retry`, `defaults.theme` (`auto`, `dark`, or `light`)
- `tui.leader_key`, `tui.send_shortcut`, `tui.tool_call_visibility`
- `settlement.after_days`, `settlement.settle_on_pull_request_terminal`, `settlement.keep_threads_with_pull_requests`
- `compaction.auto_compact_tokens`, `compaction.background_compact_ratio`, `compaction.idle_mode`, `compaction.idle_lead_seconds`, `compaction.handoff_token_cap`
- `notifications.enabled`, `notifications.method`, `notifications.only_when_unfocused`, `notifications.tmux_passthrough`, `notifications.on_complete`, `notifications.on_failure`, `notifications.on_prompt`
- `server.host`, `server.port`, `server.tls_cert_file`, `server.tls_key_file`, `server.tailscale_serve`, `server.tailscale_serve_port`
- `diagnostics.otlp_endpoint`, `diagnostics.keep_awake`, `diagnostics.prune_interval_hours`, `diagnostics.outbox_retention_hours`, `diagnostics.tool_payload_retention_days`
- `text_generation.provider`, `text_generation.base_url`, `text_generation.api_key_env`, `text_generation.api_key_ref`, `text_generation.model`, `text_generation.models.<feature>`
- `mcp.bind_address`, `mcp.port`, `mcp.allow_local_webhooks`
- `vcs.fetch_interval_seconds` (`0` disables background remote fetch, and a running server applies changes without a restart)
- `db_path`, `custom_instructions`
- `providers.<id>.default_model`, `providers.<id>.hidden_models`, `providers.<id>.model_order`, `providers.<id>.command`, `providers.<id>.display_name`, `providers.<id>.enabled`, `providers.<id>.workdir`, `providers.<id>.auth_method`

`xocode config get` also reads `new_worktrees_start_from_origin` and `providers.<id>.models`, which `config set` cannot change.

When the default provider has hit its usage limit, new threads, scheduled tasks, and usage-limit retries that did not name a model switch to `defaults.fallback_provider` (with `defaults.fallback_model`, or that provider's default) and show a notice. `providers.<id>.hidden_models` takes comma-separated model IDs to hide from pickers, and a hidden default is replaced by the next visible model. `providers.<id>.model_order` sets the order models are listed in.

## Project instructions

xocode layers global and repository instructions automatically across Claude Code, Codex, and ACP sessions in deterministic order:

1. Global `custom_instructions` from `~/.xocode/config.toml`.
2. Repository `instructions` from `xocode.toml` at the repository root, accepting either inline text or repository-relative file globs (for example `instructions = ["docs/rules/*.md", "STYLE.md"]`). Paths and symlinks that escape the repository root are rejected.
3. Hierarchical `AGENTS.md` and `AGENTS.override.md` files from the repository root down to the active working directory. When a directory has no `AGENTS.md`, xocode falls back to `CLAUDE.md` in that directory.

Before injecting instructions into a provider session, xocode skips files that the provider already loads natively (`CLAUDE.md` for Claude Code, and `AGENTS.md` / `AGENTS.override.md` for Codex), while ACP sessions receive the complete bundle. Combined injected instructions are capped at 32 KiB with an explicit truncation notice when exceeded.

Scaffold a starter `AGENTS.md` in a repository without overwriting an existing file using `/init` in the TUI or `xocode project init [--force]` in the CLI. Inspect every active instruction source, its tier, byte size, and truncation status with `/instructions` (aliases `/rules`, `/memory`) in the TUI or `xocode config show` in the CLI.

## Lifecycle hooks

Declarative `[[hooks]]` entries run shell commands on agent lifecycle events (`PreToolUse`, `PostToolUse`, `PermissionRequest`, and `Stop`). You can configure global hooks in `~/.xocode/config.toml` and repository hooks in `xocode.toml` at the repository root. Each file takes up to 50 hooks.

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


