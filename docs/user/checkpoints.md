# Checkpoints and worktrees

xocode captures workspace snapshots as hidden Git refs so you can inspect diffs and roll back turns without touching your Git index, stash, or branches.

## Hidden-ref Git checkpoints

Checkpoints are stored under `refs/xocode/checkpoints/<thread-id>/<ordinal>` using an isolated temporary `GIT_INDEX_FILE`. Snapshots and rollbacks leave xocode's settings file, saved secrets, attachments, runtime files, agents directory, and state database alone, even when they sit inside the workspace or the workspace is the xocode home itself.

Inspect checkpoints and diffs from the CLI:

```bash
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
xocode checkpoint diff <thread-id> --checkpoint <id|ordinal>
xocode checkpoint diff <thread-id> --full --stat
```

In the TUI, press `Ctrl+X` `D` (or run `/diff`) to open the full-screen diff viewer across one turn, all turns, uncommitted changes, branch changes against the base, and recent commits.

## Isolated Git worktrees

Choose a Git repository as the project. If a folder contains several repositories, open each repository as its own project.

Start a thread with `--worktree` (optionally with `--branch <name>` and `--base <ref>`) or `/worktree [branch] [base]` in the TUI to give it its own Git worktree.

A thread started with a prompt in a new worktree creates the worktree and then runs the project's `setup` scripts before its first turn. The transcript shows each step with its output, and the status line shows which one is running. If either step fails, the run fails with the reason, and until another turn starts in the thread, `thread retry <thread-id>` or `/retry` runs the failed step again and then the first turn. A retry reruns every setup script, including ones that passed before, so setup scripts should be safe to run more than once.

Messages sent before the worktree exists wait for it. A thread started without a prompt creates its worktree right away and runs the setup scripts before its first turn.

## Coordinated rollbacks

Roll back a thread to an earlier checkpoint from the CLI with `xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal>`, or from the TUI with `Ctrl+X` `U` or `/undo`. Use `--no-files` to rewind only the conversation in a local checkout. Restoring files normally requires an isolated worktree.

- **Provider check first**: xocode verifies that the active provider can roll back its conversation before touching workspace files. ACP agents cannot roll back conversations, so rollback is refused for them (checkpoints and diffs are still captured).
- **Workspace isolation**: Restoring files covers the whole Git worktree, so it is refused while another thread uses any directory in it, including a sibling project. Threads in their own Git worktree or in a nested repository do not count, and neither do threads whose folders are outside that worktree.
- **Cross-provider rollback**: A rollback to a point that the current provider conversation does not cover, such as one before a provider switch, starts a new conversation from the remaining history. Conversations on other providers that still hold the undone turns are not resumed.
- **Interrupted rollback recovery**: A rollback that xocode stops while it restores files finishes on the next start. A rollback that cannot finish keeps every checkpoint and starts a new provider conversation from the full history, since the provider may already have rewound the old one.
- **Delegated tasks and native subagents**: Rollback waits until delegated tasks and native subagents have finished.

In the TUI, a successful revert restores the first removed prompt and its attached files to the composer and moves the old draft into the stash. If a saved attachment is missing, the revert stops before changing the conversation or workspace.
