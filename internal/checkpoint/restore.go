package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type RestoreOption func(*restoreConfig)

type restoreConfig struct {
	excludePaths []string
}

func WithRestoreExcludePaths(paths ...string) RestoreOption {
	return func(c *restoreConfig) {
		c.excludePaths = append(c.excludePaths, paths...)
	}
}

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
	dirs, err := resolveRepoDirs(ctx, repoDir, timeout)
	if err != nil {
		return err
	}
	workspaceDir, repoRoot := dirs.workspaceDir, dirs.repoRoot

	unlock := s.lockRepo(repoRoot)
	defer unlock()

	commitOID, ok, err := resolveCommitRef(ctx, repoRoot, targetRef, timeout)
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
	if err := copyRestoreIndex(ctx, repoRoot, indexPath, timeout); err != nil {
		return err
	}

	scope := append([]string{"."}, normalizeExcludePathspecs(cfg.excludePaths)...)
	env := map[string]string{"GIT_INDEX_FILE": indexPath, "LC_ALL": "C"}
	run := func(op string, args ...string) (*gitExecResult, error) {
		return runGit(ctx, gitExecOptions{
			op:      op,
			dir:     repoRoot,
			args:    slices.Concat(scratchIndexConfigFlags, args, scope),
			env:     env,
			timeout: timeout,
		})
	}

	files, err := run("restore.ls-files", "ls-files", "--cached", "--with-tree="+commitOID, "-z", "--")
	if err != nil {
		return err
	}
	if len(files.stdout) > 0 {
		if _, err := run("restore.checkout", "restore", "--source", commitOID, "--worktree", "--staged", "--ignore-skip-worktree-bits", "--"); err != nil {
			return err
		}
	}

	for range 4 {
		if err := os.MkdirAll(repoRoot, 0o755); err != nil {
			return fmt.Errorf("checkpoint restore: recreate repo root: %w", err)
		}
		result, err := run("restore.clean", "clean", "-fd", "--")
		if err != nil {
			return err
		}
		if !hasRemovingLine(string(result.stdout)) {
			break
		}
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
	}
	return nil
}

func copyRestoreIndex(ctx context.Context, workspaceDir, dest string, timeout time.Duration) error {
	result, err := runGitArgs(ctx, workspaceDir, "restore.index-path", timeout, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	source := filepath.Join(strings.TrimRight(string(result.stdout), "\r\n"), "index")
	f, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checkpoint restore: read Git index: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("checkpoint restore: stat Git index: %w", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("checkpoint restore: read Git index: %w", err)
	}
	if err := os.WriteFile(dest, data, 0o600); err != nil {
		return fmt.Errorf("checkpoint restore: copy Git index: %w", err)
	}
	if err := os.Chtimes(dest, info.ModTime(), info.ModTime()); err != nil {
		return fmt.Errorf("checkpoint restore: preserve Git index mtime: %w", err)
	}
	return nil
}

func hasRemovingLine(stdout string) bool {
	for line := range strings.Lines(stdout) {
		if strings.HasPrefix(line, "Removing ") {
			return true
		}
	}
	return false
}

func RestoreRef(ctx context.Context, repoDir, targetRef string, opts ...RestoreOption) error {
	return DefaultStore.RestoreRef(ctx, repoDir, targetRef, opts...)
}
