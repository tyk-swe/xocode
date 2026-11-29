package checkpoint

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrNotGitRepo is returned when an operation targets a directory outside a Git working tree.
	ErrNotGitRepo = errors.New("checkpoint: not a git repository")

	// ErrCheckpointNotFound is returned when a requested checkpoint ref or commit does not exist.
	ErrCheckpointNotFound = errors.New("checkpoint: checkpoint ref not found")

	// ErrInvalidRef is returned when a Git ref or branch name is empty, option-like, or invalid.
	ErrInvalidRef = errors.New("checkpoint: invalid git ref")

	// ErrInvalidThreadID is returned when a thread ID cannot safely form a Git ref segment.
	ErrInvalidThreadID = errors.New("checkpoint: invalid thread id")

	// ErrInvalidOrdinal is returned when a checkpoint ordinal is negative.
	ErrInvalidOrdinal = errors.New("checkpoint: invalid ordinal")

	// ErrTimeout is returned when a Git command exceeds its bounded execution deadline.
	ErrTimeout = errors.New("checkpoint: git command timed out")

	// ErrBranchExists is returned when creating a worktree branch that already exists.
	ErrBranchExists = errors.New("checkpoint: branch already exists")

	// ErrWorktreeExists is returned when creating a worktree at a path that already exists.
	ErrWorktreeExists = errors.New("checkpoint: worktree path already exists")

	// ErrSharedWorkspace is returned when a file restore is blocked because another thread shares the workspace.
	ErrSharedWorkspace = errors.New("checkpoint: workspace is shared with another thread")
)

// GitError describes a failed git subprocess invocation.
type GitError struct {
	Op       string
	Dir      string
	Args     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *GitError) Error() string {
	detail := strings.TrimSpace(e.Stderr)
	if detail == "" && e.Err != nil {
		detail = e.Err.Error()
	}
	if detail == "" {
		detail = fmt.Sprintf("exit status %d", e.ExitCode)
	}
	return fmt.Sprintf("checkpoint %s: git %s failed (%s)", e.Op, strings.Join(e.Args, " "), detail)
}

func (e *GitError) Unwrap() error {
	return e.Err
}
