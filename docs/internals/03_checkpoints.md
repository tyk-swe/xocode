# Checkpoints and workspaces

Workspace snapshots, diffs, worktrees, and coordinated rollbacks live in [`internal/checkpoint`](../../internal/checkpoint).

## Hidden-ref staging invariant

Snapshots are stored at `refs/xocode/checkpoints/<thread-id>/<ordinal>`. Every capture stages files through an isolated temporary `GIT_INDEX_FILE` so xocode never mutates the user's Git index, stash, or active branches.

Snapshots and rollbacks always exclude xocode's own private state, listed by `PrivatePaths` in [`internal/config/config.go`](../../internal/config/config.go), even when those files sit inside the workspace or when the workspace is the xocode home directory itself. A new file under the home that holds secrets or user drafts belongs in that list.

## Workspace leases

Restoring files affects the entire Git worktree, not just one subdirectory. Rollback therefore checks workspace leases across threads before modifying files and refuses if another thread is using any directory inside the same Git worktree (including a sibling project). Threads in their own Git worktree, in a nested repository, or outside that worktree do not block each other.

## Coordinated rollback contract

1. Verify that the active provider supports conversation rollback before touching any workspace file.
2. When rolling back across a provider switch or to a point not covered by the current provider conversation, start a fresh conversation from the remaining history rather than resuming stale sessions on another provider that still hold undone turns.
3. If xocode stops mid-restore, crash recovery finishes the restore on the next startup. If a rollback cannot finish, preserve every checkpoint and start a fresh provider conversation from the full history, because the provider may already have rewound its old conversation.

## Worktree setup and settle scripts

Worktree creation and project `setup` scripts execute before a thread's first turn; messages sent before the worktree exists wait behind preparation. `settle` scripts only run inside a thread's own isolated worktree, never inside a shared project checkout, and an interrupted settle script runs again on the next startup.
