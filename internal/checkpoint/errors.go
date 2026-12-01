package checkpoint

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrNotGitRepo         = errors.New("checkpoint: not a git repository")
	ErrCheckpointNotFound = errors.New("checkpoint: checkpoint ref not found")
	ErrInvalidRef         = errors.New("checkpoint: invalid git ref")
	ErrInvalidThreadID    = errors.New("checkpoint: invalid thread id")
	ErrInvalidOrdinal     = errors.New("checkpoint: invalid ordinal")
	ErrTimeout            = errors.New("checkpoint: git command timed out")
	ErrBranchExists       = errors.New("checkpoint: branch already exists")
	ErrWorktreeExists     = errors.New("checkpoint: worktree path already exists")
	ErrSharedWorkspace    = errors.New("checkpoint: workspace is shared with another thread")
)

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
