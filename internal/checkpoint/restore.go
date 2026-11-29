package checkpoint

import (
	"context"
	"fmt"
	"os"
	"strings"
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

	headOID, headExists, err := resolveHeadCommit(ctx, workspaceDir, timeout)
	if err != nil {
		return err
	}

	scope := append([]string{"."}, normalizeExcludePathspecs(cfg.excludePaths)...)

	// Determine whether the current index or target snapshot tree contains any files in scope.
	// git restore rejects a pathspec when neither the index nor the source tree has matching entries.
	lsArgs := append([]string{"ls-files", "--cached", "--with-tree=" + commitOID, "-z", "--"}, scope...)
	lsRes, err := runGit(ctx, gitExecOptions{
		op:      "restore.ls-files",
		dir:     workspaceDir,
		args:    lsArgs,
		timeout: timeout,
	})
	if err != nil {
		return err
	}

	// Also check if the current index has entries that need to be removed when target tree is empty.
	indexRes, err := runGit(ctx, gitExecOptions{
		op:      "restore.ls-index",
		dir:     workspaceDir,
		args:    append([]string{"ls-files", "--cached", "-z", "--"}, scope...),
		timeout: timeout,
	})
	if err != nil {
		return err
	}

	resetIndex := func() error {
		if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
			return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
		}
		if headExists {
			args := append([]string{"reset", "--quiet", headOID, "--"}, scope...)
			_, err := runGit(ctx, gitExecOptions{
				op:      "restore.reset-index",
				dir:     workspaceDir,
				args:    args,
				timeout: timeout,
			})
			return err
		}
		// Unborn repository (no HEAD commit): unstage everything without deleting restored files.
		args := append([]string{"rm", "-r", "--cached", "--quiet", "--ignore-unmatch", "--"}, scope...)
		_, err := runGit(ctx, gitExecOptions{
			op:      "restore.clear-unborn-index",
			dir:     workspaceDir,
			args:    args,
			timeout: timeout,
		})
		return err
	}

	// Step 1: Restore both worktree and index from the checkpoint commit.
	// Staging restored files temporarily prevents `git clean -fd` from deleting files
	// that were untracked at checkpoint time.
	if len(lsRes.stdout) > 0 || len(indexRes.stdout) > 0 {
		restoreArgs := []string{"restore", "--source", commitOID, "--worktree", "--staged", "--ignore-skip-worktree-bits", "--"}
		restoreArgs = append(restoreArgs, scope...)
		if _, err := runGit(ctx, gitExecOptions{
			op:      "restore.checkout",
			dir:     workspaceDir,
			args:    restoreArgs,
			timeout: timeout,
		}); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("checkpoint restore: ensure workspace dir: %w", err)
	}

	// Step 2: Remove untracked files/directories created after the checkpoint.
	// Multi-pass loop handles the case where restoring or deleting a .gitignore exposes
	// previously ignored files that were not present at checkpoint time.
	cleanArgs := append([]string{"clean", "-fd", "--"}, scope...)
	cleanEnv := map[string]string{"LC_ALL": "C"}
	for pass := 0; pass < 4; pass++ {
		if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
			_ = resetIndex()
			return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
		}
		cleanRes, cleanErr := runGit(ctx, gitExecOptions{
			op:      "restore.clean",
			dir:     workspaceDir,
			args:    cleanArgs,
			env:     cleanEnv,
			timeout: timeout,
		})
		if cleanErr != nil {
			_ = resetIndex()
			return cleanErr
		}
		if !hasRemovingLine(string(cleanRes.stdout)) {
			break
		}
	}

	// Step 3: Reset index back to HEAD (or empty index on unborn repos) so files that
	// were untracked at checkpoint time return to untracked status with their content intact.
	return resetIndex()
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
