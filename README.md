# xocode

**xocode** is a single-binary Go CLI and Bubble Tea TUI implementation of **T3 Code's Orchestrator V2**, bringing durable multi-thread coding-agent orchestration, hidden-ref Git checkpoints, Git worktrees, approvals, steering, forking, subagents, and durable YAML workflows directly to your terminal without Electron, Node, or a background daemon.

## Features & Architecture Highlights

- **Single-Process Embedded Orchestrator V2 Engine**
  - **Zero I/O in Command Decisions**: Per-thread locks, idempotent command receipts, and pure state transitions produce `(events, projections, outboxEffects)`.
  - **Atomic SQLite WAL Commits**: Domain events, materialized projections, command receipts, and outbox effects commit in a single SQLite transaction (`modernc.org/sqlite`, zero CGO).
  - **Per-Thread Ordered Effect Lanes**: Background `EffectWorker` processes provider turns, runtime request responses, checkpoint captures, and rollbacks strictly in FIFO order per thread.
  - **Honest Crash & Exit Recovery**: On startup, process-bound outbox effects tied to dead provider child processes are retired rather than blindly re-sending prompts, while replay-safe effects (such as checkpoint capture and cleanup) are requeued and interrupted runs and requests are cleanly settled.
- **Capability-Driven Providers & Live Model Discovery**
  - **Claude Code** (`claude` CLI bidirectional NDJSON `stream-json` stdio)
  - **Codex** (`codex app-server` JSON-RPC 2.0 stdio)
  - **Generic Strict ACP** (any ACP-compliant CLI agent configured in `~/.xocode/config.toml`)
  - Live model discovery queries installed provider CLIs (`xocode provider models` and background discovery in the TUI) with curated fallback catalogs, reasoning effort descriptors, fast mode / service tier options, and custom configured models.
  - Honest degradation never fakes missing permission modes, rejects coordinated rollback before touching files if a provider cannot roll back its conversation, and falls back to bounded portable context handoffs across drivers.
- **Terminal workspace**
  - A centered Home prompt starts a thread in the selected project. The searchable inbox groups threads by status or project. It shows pending requests and supports pinning, settling, and renaming threads.
  - Keyboard-first **Unified Model, Provider, Effort, Speed, and Permissions Picker** (`Ctrl+O` / `Alt+M`) with a vertical provider list, live search, mouse support, dynamic capability-driven effort and speed options, and honest 4-mode permissions (`Supervised`, `Auto-accept edits`, `Auto`, `Full access`).
  - Clean timeline with foldable work groups, inline turn diff summaries, proposed plan cards, `1`-`9` quick answers for agent questions, prompt history recall, prompt stashing, and queued-run controls (promote to steer, edit, or cancel).
  - Multi-source Diff view (`Ctrl+D`) covering turn checkpoints, uncommitted changes, branch diffs against base, and recent commits alongside a lightweight Thread Details and Git status inspector.
- **Hidden-Ref Git Checkpoints & Worktrees**
  - Captures workspace snapshots into `refs/xocode/checkpoints/<thread-id>/<ordinal>` using an isolated temporary `GIT_INDEX_FILE` without mutating your Git index, stash, or branches.
  - Supports isolated per-thread Git worktrees (`--worktree`), per-turn and full-thread unified diffs, and safe workspace-isolated coordinated rollbacks.
- **Subagents & Durable Workflows**
  - First-class child subagent lineage (`relationship: subagent`) nested under parent threads.
  - Resumable YAML workflows (`.xocode/workflows/*.yaml` and `~/.xocode/workflows/*.yaml`) combining `shell`, `agent`, and human `ask` approval gates persisted step-by-step in SQLite.

## Installation & Build

Requires **Go 1.26+** and `git` on your `PATH`.

```bash
# Install directly from GitHub into $GOPATH/bin
go install github.com/tyk-swe/xocode/cmd/xocode@latest

# Or build a local binary from a source checkout
go build -o xocode ./cmd/xocode
```

Verify installation and inspect configured providers, available CLIs, and discovered models:

```bash
xocode version
xocode config show
xocode provider list
xocode provider status
xocode provider models
```

## Quickstart

```bash
# 1. Launch the interactive TUI for the current Git repository (or pass a path)
xocode .

# 2. Or drive xocode headlessly from the CLI
xocode project add /path/to/repo
xocode thread start "Add unit tests for parser" --project /path/to/repo --provider claude --worktree --wait
xocode thread list
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
```

## CLI Command Reference

Global flags available on every command:
- `--home <dir>`: Override the xocode home directory (default `$XOCODE_HOME` or `~/.xocode`).
- `--json`: Emit machine-readable JSON output.

### Interactive TUI

```text
xocode [path]
```

Opens Home and selects `[path]` or the current Git repository or registered project. Send a prompt to create a thread, or press `Ctrl+B` to open a saved conversation. At 108 columns and wider, thread context docks beside the transcript. On smaller terminals, choose **Open Thread Context** from the command palette.

### Projects

```text
xocode project add <path> [--title <name>]
xocode project list
xocode project remove <id-or-path>
```

### Threads

```text
xocode thread start [prompt] [--project <id|path>] [--provider <id>] [--model <id>]
                             [--effort <low|medium|high|xhigh|max|ultra|ultrathink>] [--fast]
                             [--mode <runtime-mode>] [--interaction <default|plan>]
                             [--worktree] [--branch <name>] [--base <ref>]
                             [--title <title>] [--wait]
xocode thread send <thread-id> <message> [--model <id>]
                                         [--effort <low|medium|high|xhigh|max|ultra|ultrathink>]
                                         [--fast] [--steer] [--queue] [--wait]
xocode thread list [--project <id|path>] [--all]
xocode thread show <thread-id>
xocode thread fork <thread-id> [--run <run-id>] [--checkpoint <cp-id>]
                               [--provider <id>] [--model <id>] [--title <title>]
xocode thread switch-provider <thread-id> --provider <id> [--model <id>]
xocode thread stop <thread-id> [--reason <text>]
xocode thread approve <thread-id> <request-id> [--decision <accept|acceptForSession|acceptAlways|decline|cancel>]
                                               [--option <index|label>] [--feedback <text>]
xocode thread answer <thread-id> <request-id> [--answers-json <json> | --answer k=v ...]
xocode thread delete <thread-id> [--force]
```

### Checkpoints

```text
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id> [--checkpoint <id|ordinal>] [--full] [--stat]
xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal> [--force] [--no-files]
```

### Durable Workflows

```text
xocode workflow defs [--project <id|path>]
xocode workflow run <name-or-yaml-path> [--project <id|path>] [--input k=v ...] [--key <dedupe-key>]
xocode workflow list [--project <id|path>] [--status <status>]
xocode workflow show <run-id>
xocode workflow asks [--run <run-id>]
xocode workflow answer <run-id> <ask-id> [--choice <val>] [--reason <text>] [--text <text>] [--resume]
xocode workflow resume <run-id>
xocode workflow cancel <run-id> [--reason <text>]
```

### Providers, Configuration & Diagnostics

```text
xocode provider list
xocode provider status
xocode provider models [provider-id] [--live]
xocode provider add-acp <id> --command <cmd> [--arg <arg> ...] [--display-name <name>]
                                             [--default-model <model>] [--model <id> ...]
                                             [--env K=V ...]
xocode config show
xocode doctor [--fix]
xocode version
```

## Interactive TUI Reference

### Keybindings

| Keybinding | Action |
| --- | --- |
| `Ctrl+K` / `Ctrl+P` | Open fuzzy command palette |
| `Ctrl+O` / `Alt+M` | Open Unified Model, Provider, Effort, Speed, and Permissions picker (`Ctrl+Shift+M` also supported) |
| `Alt+E` | Open picker focused on Reasoning Effort |
| `Alt+A` | Open picker focused on Permissions |
| `Ctrl+N` | Start a new thread |
| `Ctrl+B` | Open the inbox. Press `/` to filter, `Enter` to open, or `Esc` to return |
| `Ctrl+D` | Toggle multi-source Diff panel (Turn / Uncommitted / Branch / Commits) |
| `1` through `4` with context focused | Open Changes, Context, Subagents, or Workflows |
| `Ctrl+E` | Expand or collapse folded work groups and tool-call outputs |
| `Ctrl+A` | Focus pending approval or structured question card (`1`-`9` quick answers) |
| `Ctrl+S` | Stash or restore composer draft |
| `Alt+Up` | Pull latest queued message into the composer for editing |
| `Tab` / `Shift+Tab` | Move focus or complete a composer suggestion. Shift+Tab toggles Plan in the composer |
| `Enter` / `Alt+Enter` | Send a prompt / use the alternate queue or steer action while running |
| `Ctrl+J` | Insert a newline |
| `Ctrl+C` / `Ctrl+Q` | Interrupt active run / Quit |
| `?` | Toggle help overlay |

### Composer Slash Commands

| Slash Command | Description |
| --- | --- |
| `/new [title]` | Open new thread flow (or create with title) |
| `/mode [runtime\|interaction]` | Open permissions picker or switch runtime permission mode (`approval-required`, `auto-accept-edits`, `auto`, `full-access`) or interaction mode (`default`, `plan`) |
| `/model [model-id]` | Open the Unified Model Picker or switch model directly on the active thread |
| `/provider [instance] [model]` | Open provider picker or switch provider mid-thread (native or portable context handoff) |
| `/rename <title>` | Rename the active thread |
| `/pin` / `/settle` | Pin or settle the active thread in the inbox |
| `/fork [title]` | Fork active thread from latest stable point |
| `/rollback [checkpoint-id\|ordinal]` | Open coordinated conversation + workspace rollback dialog |
| `/diff [checkpoint-id\|ordinal]` | Open diff viewer for turn changes, uncommitted edits, branch diff, or commits |
| `/worktree [branch]` | Create a new thread with Git worktree isolation enabled |
| `/stop [reason]` | Interrupt active run or stop thread |
| `/steer <instruction>` | Steer an actively running turn mid-flight |
| `/queue <message>` | Explicitly queue a follow-up turn after the active run |
| `/workflow [resume\|list]` | Open Workflows or resume a workflow |
| `/help` | Show shortcuts and slash commands |
| `/quit` | Exit xocode |

## Configuration & Custom ACP Agents

Configuration is stored in `~/.xocode/config.toml` (overrideable via `XOCODE_HOME` or `--home`), and you can inspect effective defaults and configured providers anytime with `xocode config show`. Built-in Claude Code and Codex providers automatically discover live model catalogs and option descriptors from installed CLIs (`xocode provider models`) while falling back to curated defaults and merging any custom `models` configured below. You can add custom strict ACP-compliant agents either via `xocode provider add-acp` or by editing `config.toml`:

```toml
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

[providers.my-acp-agent.env]
MY_AGENT_LOG = "warn"
```

## Example Durable Workflow YAML

Place workflow definitions in `<project>/.xocode/workflows/*.yaml` (project overrides) or `~/.xocode/workflows/*.yaml` (global):

```yaml
name: release-check
version: 1
description: Run tests, ask an agent to summarize changes, and gate release on human approval.
title: "Release check ({{.Inputs.target}})"

inputs:
  target:
    type: string
    default: "main"

steps:
  - id: test
    name: Run test suite
    type: shell
    cmd: "go test ./..."
    timeout: "5m"

  - id: review
    name: Agent release notes
    type: agent
    provider: claude
    prompt: |
      Tests passed with output:
      {{.Steps.test.Output}}

      Draft concise release notes for target {{.Inputs.target}}.

  - id: gate
    name: Human release approval
    type: ask
    title: "Approve release?"
    prompt: "Review agent summary:\n{{.Steps.review.Output}}"
    choices:
      - value: approve
        label: Approve and tag
      - value: cancel
        label: Abort release
        require_reason: true
    on_choice:
      approve: continue
      cancel: cancel

  - id: announce
    name: Record approval
    type: shell
    when: '{{eq .Steps.gate.Choice "approve"}}'
    cmd: 'echo "Release approved for {{.Inputs.target}}"'
```

Run and resume across interruptions:

```bash
xocode workflow run release-check --input target=v0.1.0
xocode workflow asks
xocode workflow answer <run-id> <ask-id> --choice approve --resume
```

## Architecture Overview

```text
cmd/xocode/main.go          Thin binary entrypoint with SIGINT/SIGTERM handling
internal/app/               Embedded runtime wiring, OrchestratorAgentRunner, TUIBackend, Doctor
internal/cli/               Cobra command tree and human/JSON formatters
internal/tui/               Bubble Tea Home, conversation, inbox, and context views
internal/orchestrator/      Pure V2 command policy, EventSink, per-thread EffectWorker, Crash Recovery
internal/store/             Pure-Go SQLite WAL storage (events, projections, receipts, outbox, workflows)
internal/checkpoint/        Hidden-ref Git checkpoints (refs/xocode/checkpoints/...), diffs, rollback, worktrees
internal/handoff/           Fork & provider-switch strategy resolver and bounded portable context handoff
internal/workflow/          YAML workflow loader, template interpolation, durable step runner & ask gates
internal/provider/          ProviderAdapter interface, Registry, passive probes (claude, codex, acp, mock)
internal/config/            ~/.xocode/config.toml loader & atomic writer
internal/domain/            Core Orchestrator V2 IDs, entities, commands, events, projections, capabilities
```

## License & Attribution

`xocode` is licensed under [AGPL-3.0-only](LICENSE), including Section 13 source disclosure obligations for modified network deployments. The project owner reserves the right to change the license for future releases and to offer commercial or alternative licenses. See the [licensing policy](LICENSING.md) and [NOTICE](NOTICE) for full scope, trademark terms, and commercial licensing inquiries (`support@mail.tyk.sh`).

All contributions are governed by the [Contributor License Agreement](CLA.md), which grants the project owner sublicensing and relicensing rights while you retain copyright in your work. Contributors should read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request. Report vulnerabilities privately under the [security policy](SECURITY.md). Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).

`xocode` is a Go CLI/TUI port and adaptation of the Orchestrator V2 architecture, domain contracts, event/outbox/projection model, capability-driven provider adapter interfaces, hidden-ref checkpointing design, and durable workflow semantics from **T3 Code** (`Copyright (c) 2026 T3 Tools Inc.`, MIT License). See [NOTICE](NOTICE) for full attribution and the original MIT license notice.
