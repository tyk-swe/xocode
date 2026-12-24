# xocode User Guide

Welcome to xocode. This guide explains how xocode works, what you need before starting, what to expect, and where to find documentation for every feature.

## How xocode works

xocode is a single-binary Go CLI and Bubble Tea TUI implementation of **T3 Code's Orchestrator V2**. It brings durable multi-thread coding-agent orchestration, hidden-ref Git checkpoints, Git worktrees, approvals, steering, forking, subagents, and durable YAML workflows directly to your terminal, backed by one local server shared by all your terminals. The CLI, TUI, and server ship in the same binary.

### Core concepts

- **Local server and clients**: Opening the TUI or running a runtime CLI command automatically starts a background server for your xocode home. Multiple terminals share the same server over authenticated loopback HTTP, and closing a terminal leaves accepted work running.
- **Providers**: xocode drives the coding agents already installed on your machine, including Claude Code, Codex, locally discovered coding agents, agents installed from the ACP registry, and custom ACP commands. You can switch providers or models mid-thread and delegate tasks across agents.
- **Projects and scratch threads**: A project points to a local directory or Git repository. When you want a quick isolated space outside any project, start a scratch thread with `--scratch` or `/scratch` under `$XOCODE_HOME/scratch/`.
- **Threads and worktrees**: Each conversation is a durable thread backed by SQLite WAL state. Run a thread in the project's checkout or pass `--worktree` to isolate it on its own Git branch and working directory so multiple agents can work in parallel.
- **Permission modes**: Control per thread whether an agent asks before acting (`Supervised`), approves workspace file edits automatically (`Auto-accept edits`), uses automatic review (`Auto`), or runs without prompts (`Full access`), alongside separate Build and Plan interaction modes. Both the TUI and CLI accept these friendly names alongside canonical values.
- **Human-friendly CLI output**: CLI commands print concise human-readable summaries or tables by default and reserve structured JSON for `--json`.

## Prerequisites and expectations

- **Bring your own subscriptions or CLIs**: xocode needs at least one installed, authenticated coding-agent CLI (such as Claude Code or Codex, or an ACP agent).
- **Code stays local**: xocode runs a local server on loopback. Your code and prompts go directly from your machine to the provider CLI you choose.
- **Git unlocks full workspace features**: You can run basic threads in plain folders or scratch directories, while branching, isolated worktrees, hidden-ref checkpoints, diffs, and pull request tools require a Git repository.
- **Server lifetime**: Scheduled tasks, PR watches, active runs, and HTTP workflow hooks run inside the local server process, so the server must be running when they fire. Closing the last terminal leaves it running.

## Quickstart

1. **Install xocode** using `go install` or by building from source ([Install and setup](./install.md)).
2. **Set up at least one agent** by signing into Claude Code, Codex, or another supported CLI ([Providers and ACP](./providers.md)).
3. **Launch the TUI** with `xocode .` in a repository, or register a project and start a thread from the CLI ([Working with threads](./threads.md), [Interactive TUI](./tui.md)).
4. **Review diffs and roll back safely** with hidden-ref checkpoints and isolated worktrees ([Checkpoints and worktrees](./checkpoints.md)).

---

## Documentation index

### Getting started

- [Install and setup](./install.md): Prerequisites, `go install`, source builds, verification commands, and upgrade notes.
- [Interactive TUI](./tui.md): Terminal workspace layout, attachments, prompt context references, keybindings, dialog shortcuts, and composer slash commands.

### Everyday workflow

- [Working with threads](./threads.md): Defaults precedence, queueing, steering, forking, merge-back, moving threads, provider handoffs, idle compaction, usage-limit retries, search, snooze, archiving, and settlement.
- [Permission modes](./permission-modes.md): Runtime modes, Build and Plan interaction modes, provider differences, elevated agent tools, and permission ceilings.
- [Checkpoints and worktrees](./checkpoints.md): Hidden-ref Git checkpoints, isolated worktrees, setup scripts, diffs, and coordinated rollbacks.

### Automation and integrations

- [Pull requests, checks and issues](./source-control.md): GitHub, GitLab, Bitbucket Cloud, Azure DevOps, Forgejo, host authentication, capability limits, and Linear or Jira issue trackers.
- [Subagents and agent tools](./subagents.md): Loopback MCP tools, delegation, native provider subagents, background continuations, structured thread launches, file uploads, and history reads.
- [Workflows](./workflows.md): Durable YAML workflows, discovery paths, CLI commands, shared workflow store, crash recovery, and HTTP hooks.
- [Schedules](./schedules.md): Interval, one-shot, and weekday scheduled tasks, bound vs unbound threads, and permission ceilings.
- [Secrets and 1Password](./secrets.md): Masked `request_secret` cards, `op://` references, 1Password Connect, and the 1Password CLI.

### Providers and configuration

- [Providers and ACP](./providers.md): Built-in providers, live model discovery, local `PATH` discovery, ACP registry installs, custom ACP agents, and per-agent notes.
- [Configuration](./configuration.md): Home directory layout, `config.toml` defaults, `config set` keys, and command path resolution rules.

### Operations and reference

- [Local server and diagnostics](./server.md): Shared server lifecycle, environment inheritance, loopback authentication, crash recovery, and `xocode doctor`.
- [CLI reference](./cli.md): Global flags and complete command synopses for every `xocode` subcommand.
