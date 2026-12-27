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

## Isolated Git worktrees and multi-repo workspaces

Register either a single Git repository or a parent folder containing multiple repositories with `xocode project add <path>`. Use `--track <path>` (repeatable) to include sibling or external repositories in the same project, and `--ignore-repo <pattern>` to exclude nested repositories you do not want managed.

Configure per-project worktree creation and cleanup policies with `xocode project add` or `xocode project set <id-or-path>`:

- `--worktree-base <dir>` sets a custom base directory for thread worktrees.
- `--worktree-branch-template <template>` generates semantic branch names using `{title}`, `{thread}`, `{repo}`, and `{short}` placeholders.
- `--worktree-submodules <none|init|recursive>` controls submodule initialization in new worktrees.
- `--worktree-sparse-patterns <path>` applies `git sparse-checkout` patterns from the given file.
- `--worktree-layout-hook <command>` runs a shell command inside each newly created worktree.
- `--worktree-cleanup-enabled`, `--worktree-cleanup-inactive-days`, `--worktree-cleanup-settled`, `--worktree-cleanup-merged-pr`, and `--worktree-cleanup-protect-dirty` control automatic worktree cleanup (also configurable globally under `[worktree_cleanup]` in `config.toml`).

Start a thread with `--worktree` (optionally with `--branch <name>` and `--base <ref>`) or `/worktree [branch] [base]` in the TUI to give it its own Git worktree (or coordinated per-repository worktrees in a multi-repo project). Checkpoints, diffs, and rollbacks span every repository in the project and verify rollback preconditions across all repositories before modifying any files.

Automatic worktree cleanup is off by default. When enabled, it runs periodically and removes isolated worktrees for inactive, settled, or merged-PR threads while skipping active threads, shared worktrees, and worktrees with uncommitted files or unpushed commits when dirty-file protection is enabled. Cleanup also checks for orphaned thread worktrees in the configured worktree directory. It preserves worktrees with paused Git operations, dirty submodules, or nested repositories when dirty-file protection is enabled. Orphan cleanup always keeps those worktrees and skips ignored files and worktrees from unrelated projects. Stale Git worktree metadata is pruned automatically after cleanup sweeps and remains compatible with `xocode doctor --fix`.

A thread started with a prompt in a new worktree creates the worktree and then runs the project's `setup` scripts before its first turn. The transcript shows each step with its output, and the status line shows which one is running. If either step fails, the run fails with the reason, and until another turn starts in the thread, `thread retry <thread-id>` or `/retry` runs the failed step again and then the first turn. A retry reruns every setup script, including ones that passed before, so setup scripts should be safe to run more than once.

Messages sent before the worktree exists wait for it. A thread started without a prompt creates its worktree right away and runs the setup scripts before its first turn.

## Coordinated rollbacks

Roll back a thread to an earlier checkpoint from the CLI with `xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal>`, or from the TUI with `Ctrl+X` `U` or `/undo`. Use `--no-files` to rewind only the conversation, or `--files-only` to restore workspace files while keeping the conversation, runs, and provider session intact (`--files-only` and `--no-files` cannot be combined). In the TUI, choose `Revert conversation only`, `Restore files only`, or `Revert files and conversation`. Restoring files in a local checkout prompts for confirmation in the TUI or requires `--force` in the CLI, since it can overwrite uncommitted changes.

Before restoring files, xocode captures the current working tree into a hidden redo snapshot under `refs/xocode/checkpoints/<thread-id>/redo`. Run `xocode checkpoint redo <thread-id>` in the CLI, or `/redo` (`Ctrl+X` `R`) in the TUI, to reverse the most recent rollback. Starting a new turn clears the redo snapshot and prunes rolled-back checkpoint refs.

- **Provider check first**: When rewinding the conversation, xocode verifies that the active provider supports conversation rollback before touching workspace files. Providers without conversation rollback (such as Claude Code and ACP agents) still support `--files-only` / `Restore files only` to restore workspace files from checkpoints and `/redo` to undo that restore.
- **Workspace isolation**: Restoring files and redoing file restores cover the whole Git worktree, so by default they are refused while another thread uses any directory in it, including a sibling project. Threads in their own Git worktree or in a nested repository do not count, and neither do threads whose folders are outside that worktree.
- **Cross-provider rollback**: A rollback to a point that the current provider conversation does not cover, such as one before a provider switch, starts a new conversation from the remaining history. Conversations on other providers that still hold the undone turns are not resumed.
- **Interrupted rollback recovery**: A rollback that xocode stops while it restores files finishes on the next start. A rollback that cannot finish keeps every checkpoint and starts a new provider conversation from the full history, since the provider may already have rewound the old one.
- **Delegated tasks and native subagents**: Rollback waits until delegated tasks and native subagents have finished.

In the TUI, a successful conversation revert restores the first removed prompt and its attached files to the composer and moves the old draft into the stash. A file-only restore leaves your composer draft alone. The confirmation lists any missing attachments. The revert skips those files.
