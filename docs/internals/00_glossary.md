# Glossary

Shared vocabulary across xocode. Architecture and lifecycle constraints belong in [Architecture](./01_architecture.md).

## Workspace and conversation

| Term | Meaning |
| --- | --- |
| Home directory | The data directory (`~/.xocode` by default, or `XOCODE_HOME` / `--home`) holding `config.toml`, `state.db`, secrets, attachments, runtime tokens, agents, scratch directories, and global workflows. |
| Server | The local background process owning the SQLite database, provider sessions, checkpoints, workflows, schedules, and PR watches for one home directory. |
| Client | A CLI invocation or Bubble Tea TUI session connected to the server over authenticated loopback HTTP. |
| Project | A workspace record rooted at a local directory or Git repository. Scratch projects are hidden and point into `scratch/`. |
| Worktree | A separate Git checkout a thread can use instead of the project's main checkout. |
| Thread | The durable conversation and work history for a project. Survives terminal exits and provider process restarts. |
| Run | One user-to-agent execution cycle (a turn) within a thread. |

## Orchestration

| Term | Meaning |
| --- | --- |
| Command | A request to change domain state. Accepting it means intent committed, not that side effects finished. |
| Event | A persisted fact produced by a command. |
| Command policy | The pure decision logic (`Decide*` methods) that computes events, projections, and outbox effects without doing I/O. |
| Projection | A materialized view of current thread state, committed in the same transaction as the events that change it. |
| Command receipt | A durable record of a command's result, used to make retries idempotent. |
| Outbox effect | Side-effect intent committed with the events, such as starting a provider turn or capturing a checkpoint. |
| Effect worker | The worker that executes outbox effects strictly in FIFO order per thread after commit and feeds outcomes back as commands. |

## Providers and checkpoints

| Term | Meaning |
| --- | --- |
| Provider | The agent runtime xocode controls, such as Claude Code, Codex, or an ACP agent. |
| Driver | The integration protocol implementation for a provider kind, such as `claude`, `codex`, `pi`, or `acp` and its agent-specific profiles. The full list lives in [`internal/domain/ids.go`](../../internal/domain/ids.go). |
| Provider instance | One configured provider entry with its own settings and lifecycle. Multiple instances can share a driver. |
| Adapter | The boundary translating a provider's native protocol into xocode operations and events. |
| Session | The provider runtime attached to a thread. A session can be stopped, replaced, or resumed without deleting the thread. |
| Runtime mode | The thread's permission policy (`approval-required`, `auto-accept-edits`, `auto`, `full-access`). See [permission modes](../user/permission-modes.md). |
| Interaction mode | How the agent approaches the task (`default` Build or `plan` Plan). Separate from permission policy. |
| Checkpoint | A saved workspace snapshot used for diffs and restore, stored as a hidden Git ref under `refs/xocode/checkpoints/...`. |
