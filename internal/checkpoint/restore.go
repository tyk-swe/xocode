package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// RestoreOption configures RestoreRef.
type RestoreOption func(*restoreConfig)

type restoreConfig struct {
	excludePaths []string
}

// WithRestoreExcludePaths leaves the given relative paths untouched during restore.
func WithRestoreExcludePaths(paths ...string) RestoreOption {
	return func(c *restoreConfig) {
		c.excludePaths = append(c.excludePaths, paths...)
	}
}

// RestoreRef cleanly restores tracked and untracked (non-ignored) files in repoDir
// to match the snapshot commit referenced by targetRef, without modifying .git,
// hidden checkpoint refs, HEAD, or ignored files.
func (s *Store) RestoreRef(ctx context.Context, repoDir, targetRef string, opts ...RestoreOption) error {
	if err := validateRefArg(targetRef); err != nil {
		return err
	}

	var cfg restoreConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	timeout := s.commandTimeout()
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, timeout)
	if err != nil {
		return err
	}

	topRes, err := runGit(ctx, gitExecOptions{
		op:      "restore.repo-root",
		dir:     workspaceDir,
		args:    []string{"rev-parse", "--show-toplevel"},
		timeout: timeout,
	})
	if err != nil {
		return err
	}
	repoRoot, err := CanonicalizePath(strings.TrimSpace(string(topRes.stdout)))
	if err != nil {
		return err
	}

	unlock := s.lockRepo(repoRoot)
	defer unlock()

	// Validate target commit BEFORE mutating any workspace files.
	commitOID, ok, err := resolveCommitRef(ctx, workspaceDir, targetRef, timeout)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, targetRef)
	}

	tmpDir, err := os.MkdirTemp("", "xocode-checkpoint-index-*")
	if err != nil {
		return fmt.Errorf("checkpoint restore: create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	indexPath := filepath.Join(tmpDir, "index")
	if err := copyRestoreIndex(ctx, workspaceDir, indexPath, timeout); err != nil {
		return err
	}

	scope := append([]string{"."}, normalizeExcludePathspecs(cfg.excludePaths)...)
	env := map[string]string{"GIT_INDEX_FILE": indexPath, "LC_ALL": "C"}

	run := func(op string, args []string) (*gitExecResult, error) {
		return runGit(ctx, gitExecOptions{
			op:      op,
			dir:     workspaceDir,
			args:    slices.Concat(scratchIndexConfigFlags, args, scope),
			env:     env,
			timeout: timeout,
		})
	}

	files, err := run("restore.ls-files", []string{"ls-files", "--cached", "--with-tree=" + commitOID, "-z", "--"})
	if err != nil {
		return err
	}
	if len(files.stdout) > 0 {
		if _, err := run("restore.checkout", []string{"restore", "--source", commitOID, "--worktree", "--staged", "--ignore-skip-worktree-bits", "--"}); err != nil {
			return err
		}
	}

	for range 4 {
		if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
			return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
		}
		result, err := run("restore.clean", []string{"clean", "-fd", "--"})
		if err != nil {
			return err
		}
		if !hasRemovingLine(string(result.stdout)) {
			return nil
		}
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
	}
	return nil
}

func copyRestoreIndex(ctx context.Context, workspaceDir, dest string, timeout time.Duration) error {
	result, err := runGit(ctx, gitExecOptions{
		op:      "restore.index-path",
		dir:     workspaceDir,
		args:    []string{"rev-parse", "--absolute-git-dir"},
		timeout: timeout,
	})
	if err != nil {
		return err
	}
	source := filepath.Join(strings.TrimSuffix(string(result.stdout), "\n"), "index")

	data, err := os.ReadFile(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checkpoint restore: read Git index: %w", err)
	}
	if err := os.WriteFile(dest, data, 0o600); err != nil {
		return fmt.Errorf("checkpoint restore: copy Git index: %w", err)
	}
	return nil
}

func hasRemovingLine(stdout string) bool {
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(line, "Removing ") {
			return true
		}
	}
	return false
}

// RestoreRef restores repoDir to targetRef using DefaultStore.
func RestoreRef(ctx context.Context, repoDir, targetRef string, opts ...RestoreOption) error {
	return DefaultStore.RestoreRef(ctx, repoDir, targetRef, opts...)
}
