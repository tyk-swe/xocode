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

func resolveRestoreConfig(opts []RestoreOption) restoreConfig {
	var cfg restoreConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

type subRestoreTarget struct {
	dir       string
	commitOID string
	excludes  []string
}

func (s *Store) collectSubRestoreTargets(
	ctx context.Context,
	repoRoot, commitOID, targetRef string,
	excludePaths []string,
	timeout time.Duration,
) ([]subRestoreTarget, error) {
	var subTargets []subRestoreTarget
	seenRoots := map[string]struct{}{repoRoot: {}}
	var walk func(dir, oid string, parentExcludes []string) error
	walk = func(dir, oid string, parentExcludes []string) error {
		recorded, err := checkpointRecordedSubmodules(ctx, dir, oid, timeout)
		if err != nil {
			return err
		}
		for _, relPath := range recorded {
			childExcludes, skip := childExcludePaths(relPath, parentExcludes)
			if skip {
				continue
			}
			subDir := filepath.Join(dir, filepath.FromSlash(relPath))
			if _, err := os.Stat(filepath.Join(subDir, ".git")); errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: submodule %q is not initialized", ErrCheckpointNotFound, relPath)
			} else if err != nil {
				return fmt.Errorf("checkpoint restore submodule %q: %w", relPath, err)
			}
			subDirs, err := resolveRepoDirs(ctx, subDir, timeout)
			if err != nil {
				return fmt.Errorf("checkpoint restore submodule %q: %w", relPath, err)
			}
			expectedRoot, err := CanonicalizePath(subDir)
			if err != nil {
				return fmt.Errorf("checkpoint restore submodule %q: %w", relPath, err)
			}
			if subDirs.repoRoot != expectedRoot {
				return fmt.Errorf("%w: submodule %q resolved to %q instead of its own repository", ErrCheckpointNotFound, relPath, subDirs.repoRoot)
			}
			if _, seen := seenRoots[subDirs.repoRoot]; seen {
				return fmt.Errorf("%w: submodule %q cycles to ancestor repository %q", ErrCheckpointNotFound, relPath, subDirs.repoRoot)
			}
			seenRoots[subDirs.repoRoot] = struct{}{}
			subOID, found, err := resolveCommitRef(ctx, subDirs.repoRoot, targetRef, timeout)
			if err != nil {
				return fmt.Errorf("checkpoint restore submodule %q: %w", relPath, err)
			}
			if !found {
				return fmt.Errorf("%w: submodule %q missing %s", ErrCheckpointNotFound, relPath, targetRef)
			}
			subTargets = append(subTargets, subRestoreTarget{dir: subDirs.repoRoot, commitOID: subOID, excludes: childExcludes})
			if err := walk(subDirs.repoRoot, subOID, childExcludes); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(repoRoot, commitOID, slices.Concat(excludePaths, s.privateExcludes(repoRoot))); err != nil {
		return nil, err
	}
	return subTargets, nil
}

func (s *Store) RestoreRef(ctx context.Context, repoDir, targetRef string, opts ...RestoreOption) error {
	if err := validateRefArg(targetRef); err != nil {
		return err
	}

	cfg := resolveRestoreConfig(opts)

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

	subTargets, err := s.collectSubRestoreTargets(ctx, repoRoot, commitOID, targetRef, cfg.excludePaths, timeout)
	if err != nil {
		return err
	}

	if err := s.restoreRepo(ctx, repoRoot, workspaceDir, commitOID, cfg, timeout); err != nil {
		return err
	}
	for _, sub := range subTargets {
		subCfg := restoreConfig{excludePaths: sub.excludes}
		if err := s.restoreRepo(ctx, sub.dir, sub.dir, sub.commitOID, subCfg, timeout); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restoreRepo(ctx context.Context, repoRoot, workspaceDir, commitOID string, cfg restoreConfig, timeout time.Duration) error {
	tmpDir, err := os.MkdirTemp("", "xocode-checkpoint-index-*")
	if err != nil {
		return fmt.Errorf("checkpoint restore: create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	indexPath := filepath.Join(tmpDir, "index")
	if err := copyRestoreIndex(ctx, repoRoot, indexPath, timeout); err != nil {
		return err
	}
	scope := append([]string{"."}, normalizeExcludePathspecs(slices.Concat(cfg.excludePaths, s.privateExcludes(repoRoot)))...)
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
		restoreArgs := []string{"restore", "--source", commitOID, "--worktree", "--staged"}
		if !isSparseCheckout(ctx, repoRoot, timeout) {
			restoreArgs = append(restoreArgs, "--ignore-skip-worktree-bits")
		}
		restoreArgs = append(restoreArgs, "--")
		if _, err := run("restore.checkout", restoreArgs...); err != nil {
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

func checkpointRecordedSubmodules(ctx context.Context, repoRoot, commitOID string, timeout time.Duration) ([]string, error) {
	res, err := runGitArgs(ctx, repoRoot, "restore.submodules", timeout, "-c", "log.showSignature=false", "log", "--no-walk", "--format=%B", commitOID)
	if err != nil {
		return nil, err
	}
	var subs []string
	for line := range strings.Lines(string(res.stdout)) {
		line = strings.TrimRight(line, "\r\n")
		if rel, ok := strings.CutPrefix(line, "submodule="); ok && rel != "" {
			subs = append(subs, rel)
		}
	}
	return subs, nil
}

func isSparseCheckout(ctx context.Context, repoRoot string, timeout time.Duration) bool {
	res, err := runGitArgs(ctx, repoRoot, "restore.sparse-check", timeout, "config", "--bool", "core.sparsecheckout")
	return err == nil && strings.TrimSpace(string(res.stdout)) == "true"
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
