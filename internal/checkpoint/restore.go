package checkpoint

import (
	"bytes"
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

const (
	maxTargetedRestorePaths = 512
	restoreBatchSize        = 128
)

type RestoreOption func(*restoreConfig)

type restoreConfig struct {
	excludePaths []string
	currentRef   string
}

func WithRestoreExcludePaths(paths ...string) RestoreOption {
	return func(c *restoreConfig) {
		c.excludePaths = append(c.excludePaths, paths...)
	}
}

// WithRestoreCurrentRef supplies a ref that already captures the current working tree.
// Callers must ensure no workspace edits occur between capturing ref and calling RestoreRef.
func WithRestoreCurrentRef(ref string) RestoreOption {
	return func(c *restoreConfig) {
		c.currentRef = ref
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
	commonDir string
	commitOID string
	excludes  []string
}

type targetedRestorePlan struct {
	toDelete  []string
	toRestore []string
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
			subTargets = append(subTargets, subRestoreTarget{
				dir:       subDirs.repoRoot,
				commonDir: subDirs.commonDir,
				commitOID: subOID,
				excludes:  childExcludes,
			})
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
	if cfg.currentRef != "" {
		if err := validateRefArg(cfg.currentRef); err != nil {
			return err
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

	subTargets, err := s.collectSubRestoreTargets(ctx, repoRoot, commitOID, targetRef, cfg.excludePaths, timeout)
	if err != nil {
		return err
	}

	if err := s.restoreRepo(ctx, repoRoot, dirs.commonDir, workspaceDir, commitOID, cfg, timeout); err != nil {
		return err
	}
	for _, sub := range subTargets {
		subCfg := restoreConfig{
			excludePaths: sub.excludes,
			currentRef:   cfg.currentRef,
		}
		if err := s.restoreRepo(ctx, sub.dir, sub.commonDir, sub.dir, sub.commitOID, subCfg, timeout); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restoreRepo(ctx context.Context, repoRoot, commonDir, workspaceDir, commitOID string, cfg restoreConfig, timeout time.Duration) error {
	allExcludes := normalizeRelativeExcludes(slices.Concat(cfg.excludePaths, s.privateExcludes(repoRoot)))
	plan, ok, err := s.planTargetedRestore(ctx, repoRoot, commonDir, commitOID, cfg, allExcludes, timeout)
	if err != nil {
		return err
	}
	if ok {
		return s.applyTargetedRestore(ctx, repoRoot, workspaceDir, commitOID, plan, allExcludes, timeout)
	}
	return s.restoreRepoFull(ctx, repoRoot, workspaceDir, commitOID, cfg, timeout)
}

func (s *Store) planTargetedRestore(
	ctx context.Context,
	repoRoot, commonDir, commitOID string,
	cfg restoreConfig,
	allExcludes []string,
	timeout time.Duration,
) (*targetedRestorePlan, bool, error) {
	if isSparseCheckout(ctx, repoRoot, timeout) {
		return nil, false, nil
	}

	diffRaw, ok, err := s.diffForTargetedRestore(ctx, repoRoot, commonDir, commitOID, cfg, allExcludes, timeout)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}

	plan, ok := parseDiffTreeForTargetedRestore(diffRaw, allExcludes, maxTargetedRestorePaths)
	if !ok {
		return nil, false, nil
	}

	for _, relPath := range plan.toDelete {
		fullPath, safe := safeRepoChildPath(repoRoot, relPath)
		if !safe {
			return nil, false, nil
		}
		info, statErr := os.Lstat(fullPath)
		if statErr == nil && info.IsDir() {
			return nil, false, nil
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return nil, false, nil
		}
	}
	for _, relPath := range plan.toRestore {
		fullPath, safe := safeRepoChildPath(repoRoot, relPath)
		if !safe {
			return nil, false, nil
		}
		if info, statErr := os.Lstat(fullPath); statErr == nil && info.IsDir() {
			return nil, false, nil
		}
	}

	return plan, true, nil
}

func (s *Store) diffForTargetedRestore(
	ctx context.Context,
	repoRoot, commonDir, commitOID string,
	cfg restoreConfig,
	allExcludes []string,
	timeout time.Duration,
) ([]byte, bool, error) {
	if cfg.currentRef != "" && len(cfg.excludePaths) == 0 {
		currentCommitOID, ok, err := resolveCommitRef(ctx, repoRoot, cfg.currentRef, timeout)
		if err != nil && isContextError(err) {
			return nil, false, err
		}
		if err == nil && ok {
			diffRes, diffErr := runGit(ctx, gitExecOptions{
				op:      "restore.plan.diff-tree",
				dir:     repoRoot,
				args:    []string{"--no-optional-locks", "diff-tree", "--raw", "-r", "-z", "--no-renames", currentCommitOID, commitOID},
				timeout: timeout,
			})
			if diffErr == nil {
				return diffRes.stdout, true, nil
			}
			if isContextError(diffErr) {
				return nil, false, diffErr
			}
		}
	}

	headOID, headExists, err := resolveHeadCommit(ctx, repoRoot, timeout)
	if err != nil {
		return nil, false, err
	}

	altObjects := ""
	if commonDir != "" {
		altObjects = filepath.Join(commonDir, "objects")
	}
	indexEnv, cleanup, err := stageWorkspaceToTempIndex(
		ctx, repoRoot, "restore.plan", "xocode-restore-plan-*",
		headOID, headExists, allExcludes, []string{"--no-optional-locks"}, nil, altObjects, timeout,
	)
	if err != nil {
		return nil, false, nil
	}
	defer cleanup()

	treeRes, err := runGit(ctx, gitExecOptions{
		op:      "restore.plan.write-tree",
		dir:     repoRoot,
		args:    slices.Concat([]string{"--no-optional-locks"}, scratchIndexConfigFlags, []string{"write-tree"}),
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return nil, false, nil
	}
	currentTreeOID := strings.TrimSpace(string(treeRes.stdout))
	if currentTreeOID == "" {
		return nil, false, nil
	}

	diffRes, err := runGit(ctx, gitExecOptions{
		op:      "restore.plan.diff-tree",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "diff-tree", "--raw", "-r", "-z", "--no-renames", currentTreeOID, commitOID},
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return nil, false, nil
	}
	return diffRes.stdout, true, nil
}

func parseDiffTreeForTargetedRestore(raw []byte, excludePaths []string, limit int) (*targetedRestorePlan, bool) {
	plan := &targetedRestorePlan{}
	if len(raw) == 0 {
		return plan, true
	}
	excludes := normalizeRelativeExcludes(excludePaths)
	fields := bytes.Split(raw, []byte{0})
	for i := 0; i < len(fields); {
		meta := string(fields[i])
		if meta == "" {
			i++
			continue
		}
		if !strings.HasPrefix(meta, ":") || i+1 >= len(fields) {
			return nil, false
		}
		parts := strings.Fields(meta[1:])
		if len(parts) < 5 {
			return nil, false
		}
		srcMode, dstMode, status := parts[0], parts[1], parts[4]
		relPath := string(fields[i+1])
		i += 2

		if !isSafeRepoRelativePath(relPath) {
			return nil, false
		}
		if isExcludedRelativePath(relPath, excludes) {
			continue
		}
		if srcMode == "160000" || dstMode == "160000" {
			return nil, false
		}
		if relPath == ".gitignore" || strings.HasSuffix(relPath, "/.gitignore") {
			return nil, false
		}
		switch status {
		case "D":
			plan.toDelete = append(plan.toDelete, relPath)
		case "A", "M":
			plan.toRestore = append(plan.toRestore, relPath)
		default:
			return nil, false
		}
		if len(plan.toDelete)+len(plan.toRestore) > limit {
			return nil, false
		}
	}
	if hasPathPrefixConflict(plan.toDelete, plan.toRestore) {
		return nil, false
	}
	return plan, true
}

func (s *Store) applyTargetedRestore(
	ctx context.Context,
	repoRoot, workspaceDir, commitOID string,
	plan *targetedRestorePlan,
	allExcludes []string,
	timeout time.Duration,
) error {
	for _, relPath := range plan.toDelete {
		if isExcludedRelativePath(relPath, allExcludes) {
			continue
		}
		fullPath, safe := safeRepoChildPath(repoRoot, relPath)
		if !safe {
			return fmt.Errorf("checkpoint restore: unsafe delete target %q", relPath)
		}
		if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("checkpoint restore: delete %q: %w", relPath, err)
		}
		pruneEmptyParentDirs(repoRoot, filepath.Dir(fullPath), allExcludes)
	}

	if len(plan.toRestore) > 0 {
		tmpDir, err := os.MkdirTemp("", "xocode-targeted-restore-*")
		if err != nil {
			return fmt.Errorf("checkpoint restore: create temp index dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		env := map[string]string{
			"GIT_INDEX_FILE": filepath.Join(tmpDir, "index"),
			"LC_ALL":         "C",
		}
		for start := 0; start < len(plan.toRestore); start += restoreBatchSize {
			batch := plan.toRestore[start:min(start+restoreBatchSize, len(plan.toRestore))]
			pathspecs := make([]string, 0, len(batch))
			for _, relPath := range batch {
				if isExcludedRelativePath(relPath, allExcludes) {
					continue
				}
				pathspecs = append(pathspecs, ":(top,literal)"+relPath)
			}
			if len(pathspecs) == 0 {
				continue
			}
			args := slices.Concat(
				scratchIndexConfigFlags,
				[]string{"restore", "--source", commitOID, "--worktree", "--staged", "--ignore-skip-worktree-bits", "--"},
				pathspecs,
			)
			if _, err := runGit(ctx, gitExecOptions{
				op:      "restore.targeted-checkout",
				dir:     repoRoot,
				args:    args,
				env:     env,
				timeout: timeout,
			}); err != nil {
				return err
			}
		}
	}

	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("checkpoint restore: recreate workspace dir: %w", err)
	}
	return nil
}

func (s *Store) restoreRepoFull(ctx context.Context, repoRoot, workspaceDir, commitOID string, cfg restoreConfig, timeout time.Duration) error {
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

func normalizeRelativeExcludes(raws []string) []string {
	if len(raws) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		clean := cleanRelativePath(raw)
		if clean == "" || clean == "." {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func isSafeRepoRelativePath(relPath string) bool {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "\x00") {
		return false
	}
	cleaned := filepath.ToSlash(filepath.Clean(relPath))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return false
	}
	if cleaned == ".git" || strings.HasPrefix(cleaned, ".git/") {
		return false
	}
	return true
}

func isExcludedRelativePath(relPath string, normalizedExcludes []string) bool {
	clean := cleanRelativePath(relPath)
	for _, ex := range normalizedExcludes {
		if clean == ex || strings.HasPrefix(clean, ex+"/") {
			return true
		}
	}
	return false
}

func safeRepoChildPath(repoRoot, relPath string) (string, bool) {
	if !isSafeRepoRelativePath(relPath) {
		return "", false
	}
	fullPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
	if fullPath == repoRoot || !PathContains(repoRoot, fullPath) {
		return "", false
	}
	canonParent, err := CanonicalizePath(filepath.Dir(fullPath))
	if err != nil || !PathContains(repoRoot, canonParent) {
		return "", false
	}
	return fullPath, true
}

func hasPathPrefixConflict(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		for _, y := range b {
			if x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/") {
				return true
			}
		}
	}
	return false
}

func pruneEmptyParentDirs(repoRoot, dir string, normalizedExcludes []string) {
	for dir != repoRoot && PathContains(repoRoot, dir) {
		rel, err := filepath.Rel(repoRoot, dir)
		if err != nil || rel == "." || isExcludedRelativePath(rel, normalizedExcludes) {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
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
