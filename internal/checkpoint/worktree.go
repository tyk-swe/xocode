package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/proc"
)

type WorktreeOption func(*worktreeConfig)

type worktreeConfig struct {
	submodules         string
	sparsePatternsPath string
	layoutHook         string
	cache              *WorktreeCheckoutCache
}

func WithWorktreeSubmodules(mode string) WorktreeOption {
	return func(c *worktreeConfig) { c.submodules = strings.TrimSpace(mode) }
}

func WithWorktreeSparsePatternsPath(path string) WorktreeOption {
	return func(c *worktreeConfig) { c.sparsePatternsPath = strings.TrimSpace(path) }
}

func WithWorktreeLayoutHook(hook string) WorktreeOption {
	return func(c *worktreeConfig) { c.layoutHook = strings.TrimSpace(hook) }
}

func WithWorktreeCache(cache *WorktreeCheckoutCache) WorktreeOption {
	return func(c *worktreeConfig) { c.cache = cache }
}

type WorktreeDirtyStatus struct {
	HasUncommitted  bool     `json:"hasUncommitted"`
	HasUnpushed     bool     `json:"hasUnpushed"`
	Ahead           int      `json:"ahead,omitempty"`
	PausedOperation string   `json:"pausedOperation,omitempty"`
	DirtySubmodules []string `json:"dirtySubmodules,omitempty"`
	NestedRepos     []string `json:"nestedRepos,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}

func (s WorktreeDirtyStatus) Dirty() bool {
	return s.HasUncommitted ||
		s.HasUnpushed ||
		s.PausedOperation != "" ||
		len(s.DirtySubmodules) > 0 ||
		len(s.NestedRepos) > 0
}

type WorktreeInfo struct {
	Path          string `json:"path"`
	Head          string `json:"head"`
	Branch        string `json:"branch,omitempty"`
	BranchRef     string `json:"branch_ref,omitempty"`
	IsMain        bool   `json:"is_main"`
	Detached      bool   `json:"detached,omitempty"`
	Bare          bool   `json:"bare,omitempty"`
	Locked        bool   `json:"locked,omitempty"`
	LockNote      string `json:"lock_note,omitempty"`
	Prunable      bool   `json:"prunable,omitempty"`
	CreatedBranch bool   `json:"createdBranch,omitempty"`
}

func resolveWorktreeTarget(ctx context.Context, repoDir, worktreePath string) (string, string, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return "", "", errors.New("checkpoint worktree: worktreePath is required")
	}
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return "", "", err
	}
	targetPath := worktreePath
	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(canonicalRepo, targetPath)
	}
	targetPath, err = CanonicalizePath(targetPath)
	if err != nil {
		return "", "", fmt.Errorf("checkpoint worktree: canonicalize target path: %w", err)
	}
	return canonicalRepo, targetPath, nil
}

func CreateWorktree(ctx context.Context, repoDir, baseBranch, branchName, worktreePath string, opts ...WorktreeOption) (*WorktreeInfo, error) {
	var cfg worktreeConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.submodules != "" && cfg.submodules != "none" && cfg.submodules != "init" && cfg.submodules != "recursive" {
		return nil, fmt.Errorf("checkpoint worktree: invalid submodules mode %q", cfg.submodules)
	}
	if baseBranch != "" {
		if err := validateRefArg(baseBranch); err != nil {
			return nil, fmt.Errorf("checkpoint worktree: invalid baseBranch: %w", err)
		}
	}
	if branchName != "" {
		if err := validateRefArg(branchName); err != nil {
			return nil, fmt.Errorf("checkpoint worktree: invalid branchName: %w", err)
		}
	}

	canonicalRepo, targetPath, err := resolveWorktreeTarget(ctx, repoDir, worktreePath)
	if err != nil {
		return nil, err
	}
	var sparsePatterns []byte
	if cfg.sparsePatternsPath != "" {
		patternsFile := cfg.sparsePatternsPath
		if !filepath.IsAbs(patternsFile) {
			patternsFile = filepath.Join(canonicalRepo, patternsFile)
		}
		sparsePatterns, err = os.ReadFile(patternsFile)
		if err != nil {
			return nil, fmt.Errorf("checkpoint worktree: read sparse patterns %q: %w", cfg.sparsePatternsPath, err)
		}
	}
	if _, statErr := os.Stat(targetPath); statErr == nil {
		return nil, fmt.Errorf("%w: %s", ErrWorktreeExists, targetPath)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return nil, fmt.Errorf("checkpoint worktree: create parent directory: %w", err)
	}

	createsBranch := false
	if branchName != "" {
		exists, err := localBranchExists(ctx, canonicalRepo, branchName)
		if err != nil {
			return nil, err
		}
		if exists && baseBranch != "" {
			return nil, fmt.Errorf("%w: %s", ErrBranchExists, branchName)
		}
		createsBranch = !exists
	}

	baseRef := baseBranch
	if baseRef == "" {
		baseRef = "HEAD"
	}

	var warmOutcome warmCreateOutcome
	if cfg.cache != nil {
		if cfg.sparsePatternsPath != "" {
			cfg.cache.CancelPrepared(targetPath)
		} else {
			targetRef := baseRef
			if !createsBranch && branchName != "" {
				targetRef = branchName
			}
			var warmErr error
			warmOutcome, warmErr = cfg.cache.createWarmWorktree(ctx, canonicalRepo, targetPath, targetRef, branchName, createsBranch)
			if warmErr != nil {
				return nil, warmErr
			}
		}
	}

	if !warmOutcome.created {
		args := []string{"worktree", "add"}
		if cfg.sparsePatternsPath != "" {
			args = append(args, "--no-checkout")
		}
		switch {
		case createsBranch:
			args = append(args, "-b", branchName, "--", targetPath, baseRef)
		case branchName != "":
			args = append(args, "--", targetPath, branchName)
		default:
			args = append(args, "--detach", "--", targetPath, baseRef)
		}

		res, err := runGitArgs(ctx, canonicalRepo, "worktree.create", defaultCommandTimeout, args...)
		if err != nil {
			lower := strings.ToLower(string(res.stderr))
			if strings.Contains(lower, "already exists") {
				if strings.Contains(lower, "branch named") {
					return nil, fmt.Errorf("%w: %s", ErrBranchExists, branchName)
				}
				return nil, fmt.Errorf("%w: %s", ErrWorktreeExists, targetPath)
			}
			return nil, err
		}
	}

	if cfg.cache != nil && warmOutcome.shouldRefresh {
		cfg.cache.populate(warmOutcome)
	}

	createdPath, err := CanonicalizePath(targetPath)
	if err != nil {
		createdPath = targetPath
	}

	cleanupOnErr := func(postErr error) (*WorktreeInfo, error) {
		_ = DiscardWorktree(context.WithoutCancel(ctx), canonicalRepo, WorktreeInfo{
			Path:          createdPath,
			Branch:        branchName,
			CreatedBranch: createsBranch,
		})
		return nil, postErr
	}

	if cfg.sparsePatternsPath != "" {
		if err := applyWorktreeSparseCheckout(ctx, createdPath, sparsePatterns); err != nil {
			return cleanupOnErr(err)
		}
	}
	if cfg.submodules == "init" || cfg.submodules == "recursive" {
		if err := applyWorktreeSubmodules(ctx, createdPath, cfg.submodules == "recursive"); err != nil {
			return cleanupOnErr(err)
		}
	}
	if cfg.layoutHook != "" {
		if err := runWorktreeLayoutHook(ctx, cfg.layoutHook, canonicalRepo, createdPath, branchName, baseRef); err != nil {
			return cleanupOnErr(err)
		}
	}

	if list, err := ListWorktrees(ctx, canonicalRepo); err == nil {
		for i := range list {
			if list[i].Path == createdPath {
				info := list[i]
				info.CreatedBranch = createsBranch
				return &info, nil
			}
		}
	}

	headOID, _, _ := resolveHeadCommit(ctx, createdPath, defaultCommandTimeout)
	curBranch, _ := CurrentBranch(ctx, createdPath)
	info := &WorktreeInfo{
		Path:          createdPath,
		Head:          headOID,
		Branch:        curBranch,
		Detached:      curBranch == "",
		CreatedBranch: createsBranch,
	}
	if curBranch != "" {
		info.BranchRef = "refs/heads/" + curBranch
	}
	return info, nil
}

func applyWorktreeSparseCheckout(ctx context.Context, worktreePath string, patterns []byte) error {
	if _, err := runGitArgs(ctx, worktreePath, "worktree.sparse-init", defaultCommandTimeout, "sparse-checkout", "init", "--no-cone"); err != nil {
		return fmt.Errorf("checkpoint worktree: init sparse-checkout: %w", err)
	}
	if _, err := runGit(ctx, gitExecOptions{
		op:      "worktree.sparse-set",
		dir:     worktreePath,
		args:    []string{"sparse-checkout", "set", "--no-cone", "--stdin"},
		stdin:   patterns,
		timeout: defaultCommandTimeout,
	}); err != nil {
		return fmt.Errorf("checkpoint worktree: set sparse-checkout patterns: %w", err)
	}
	if _, err := runGitArgs(ctx, worktreePath, "worktree.sparse-checkout", defaultCommandTimeout, "checkout", "HEAD"); err != nil {
		return fmt.Errorf("checkpoint worktree: sparse checkout HEAD: %w", err)
	}
	return nil
}

func applyWorktreeSubmodules(ctx context.Context, worktreePath string, recursive bool) error {
	args := []string{"submodule", "update", "--init"}
	if recursive {
		args = append(args, "--recursive")
	}
	if _, err := runGitArgs(ctx, worktreePath, "worktree.submodules", defaultCommandTimeout, args...); err != nil {
		return fmt.Errorf("checkpoint worktree: submodule update: %w", err)
	}
	return nil
}

func runWorktreeLayoutHook(ctx context.Context, hook, repoRoot, worktreePath, branch, baseRef string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultCommandTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd", "/C", hook)
	} else {
		cmd = exec.CommandContext(runCtx, "sh", "-c", hook)
	}
	cmd.Dir = worktreePath
	cmd.Env = append(os.Environ(),
		"XOCODE_REPO_ROOT="+repoRoot,
		"XOCODE_WORKTREE_PATH="+worktreePath,
		"XOCODE_BRANCH="+branch,
		"XOCODE_BASE_REF="+baseRef,
	)
	proc.KillGroupOnCancel(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("checkpoint worktree: layout hook failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

const maxNestedRepoWalkEntries = 100000

type pausedOperationState struct {
	name  string
	isRef bool
}

var pausedOperationStates = []pausedOperationState{
	{name: "rebase-merge"},
	{name: "rebase-apply"},
	{name: "MERGE_HEAD", isRef: true},
	{name: "MERGE_AUTOSTASH", isRef: true},
	{name: "CHERRY_PICK_HEAD", isRef: true},
	{name: "REVERT_HEAD", isRef: true},
	{name: "sequencer"},
	{name: "BISECT_LOG"},
}

func IsWorktreeDirty(ctx context.Context, worktreePath string) (WorktreeDirtyStatus, error) {
	dirs, err := resolveRepoDirs(ctx, worktreePath, defaultCommandTimeout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WorktreeDirtyStatus{}, nil
		}
		return WorktreeDirtyStatus{}, err
	}
	porcelain, err := inspectPorcelainV2(ctx, dirs.repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorktreeDirtyStatus{}, err
	}
	hasUnpushed, ahead, err := inspectRepoUnpushed(ctx, dirs.repoRoot, porcelain)
	if err != nil {
		return WorktreeDirtyStatus{}, err
	}
	pausedOp, err := detectPausedOperation(ctx, dirs.repoRoot, dirs.gitDir, dirs.commonDir)
	if err != nil {
		return WorktreeDirtyStatus{}, err
	}
	submodulePaths := make(map[string]struct{})
	dirtySubmodules, err := inspectSubmodules(ctx, dirs.repoRoot, "", submodulePaths)
	if err != nil {
		return WorktreeDirtyStatus{}, err
	}
	nestedRepos, err := detectNestedGitRepos(ctx, dirs.repoRoot, submodulePaths)
	if err != nil {
		return WorktreeDirtyStatus{}, err
	}

	status := WorktreeDirtyStatus{
		HasUncommitted:  porcelain.dirty,
		HasUnpushed:     hasUnpushed,
		Ahead:           ahead,
		PausedOperation: pausedOp,
		DirtySubmodules: dirtySubmodules,
		NestedRepos:     nestedRepos,
	}
	status.Reason = formatWorktreeDirtyReason(status)
	return status, nil
}

func HasIgnoredFiles(ctx context.Context, worktreePath string) (bool, error) {
	result, err := runGitArgs(ctx, worktreePath, "worktree.ignored", defaultCommandTimeout,
		"--no-optional-locks", "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	return len(result.stdout) != 0, err
}

func inspectRepoUnpushed(ctx context.Context, repoRoot string, porcelain porcelainStatus) (bool, int, error) {
	if porcelain.upstream != "" && porcelain.ahead > 0 {
		return true, porcelain.ahead, nil
	}
	if porcelain.headOID == "" {
		return false, 0, nil
	}
	remotesRes, err := runGitArgs(ctx, repoRoot, "worktree.remotes", defaultCommandTimeout, "--no-optional-locks", "remote")
	if err != nil {
		return false, 0, err
	}
	if len(strings.Fields(string(remotesRes.stdout))) > 0 {
		revRes, err := runGitArgs(ctx, repoRoot, "worktree.unpushed", defaultCommandTimeout, "--no-optional-locks", "rev-list", "--count", "HEAD", "--not", "--remotes")
		if err != nil {
			return false, 0, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(revRes.stdout)))
		if err != nil {
			return false, 0, fmt.Errorf("checkpoint worktree: parse unpushed count: %w", err)
		}
		return n > 0, n, nil
	}
	base, err := detectBaseBranch(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return false, 0, err
	}
	if base == "" || base == porcelain.branch {
		return false, 0, nil
	}
	revRes, err := runGitArgs(ctx, repoRoot, "worktree.ahead-base", defaultCommandTimeout, "--no-optional-locks", "rev-list", "--count", base+"..HEAD")
	if err != nil {
		return false, 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(revRes.stdout)))
	if err != nil {
		return false, 0, fmt.Errorf("checkpoint worktree: parse ahead count: %w", err)
	}
	return n > 0, n, nil
}

func detectPausedOperation(ctx context.Context, repoRoot, gitDir, commonDir string) (string, error) {
	for _, state := range pausedOperationStates {
		_, err := os.Lstat(filepath.Join(gitDir, state.name))
		if err == nil {
			return state.name, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("checkpoint worktree: inspect paused state %s: %w", state.name, err)
		}
	}
	reftable, err := isReftableRepo(gitDir, commonDir)
	if err != nil {
		return "", err
	}
	if !reftable {
		return "", nil
	}
	for _, state := range pausedOperationStates {
		if !state.isRef {
			continue
		}
		exists, err := pausedOperationRefExists(ctx, repoRoot, state.name)
		if err != nil {
			return "", err
		}
		if exists {
			return state.name, nil
		}
	}
	return "", nil
}

func isReftableRepo(gitDir, commonDir string) (bool, error) {
	for _, dir := range []string{gitDir, commonDir} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, "reftable"))
		if err == nil && info.IsDir() {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("checkpoint worktree: inspect reftable dir: %w", err)
		}
	}
	return false, nil
}

func pausedOperationRefExists(ctx context.Context, repoRoot, ref string) (bool, error) {
	res, err := runGitArgs(ctx, repoRoot, "worktree.paused-ref", defaultCommandTimeout, "--no-optional-locks", "rev-parse", "--verify", "--quiet", ref)
	if err == nil {
		return strings.TrimSpace(string(res.stdout)) != "", nil
	}
	if !isContextError(err) && res.exitCode == 1 {
		return false, nil
	}
	return false, err
}

func inspectSubmodules(ctx context.Context, repoRoot, relPrefix string, registered map[string]struct{}) ([]string, error) {
	gitlinks, err := listGitlinkPaths(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var dirty []string
	for _, rel := range gitlinks {
		fullRel := rel
		if relPrefix != "" {
			fullRel = relPrefix + "/" + rel
		}
		registered[fullRel] = struct{}{}

		subDir := filepath.Join(repoRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(subDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("checkpoint worktree: stat submodule %s: %w", fullRel, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(subDir, ".git")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("checkpoint worktree: stat submodule git dir %s: %w", fullRel, err)
		}

		subDirs, err := resolveRepoDirs(ctx, subDir, defaultCommandTimeout)
		if err != nil {
			return nil, fmt.Errorf("checkpoint worktree: resolve submodule %s: %w", fullRel, err)
		}
		subPorcelain, err := inspectPorcelainV2(ctx, subDirs.repoRoot, defaultCommandTimeout)
		if err != nil {
			return nil, fmt.Errorf("checkpoint worktree: status submodule %s: %w", fullRel, err)
		}
		subUnpushed, subAhead, err := inspectRepoUnpushed(ctx, subDirs.repoRoot, subPorcelain)
		if err != nil {
			return nil, fmt.Errorf("checkpoint worktree: unpushed submodule %s: %w", fullRel, err)
		}
		subPaused, err := detectPausedOperation(ctx, subDirs.repoRoot, subDirs.gitDir, subDirs.commonDir)
		if err != nil {
			return nil, fmt.Errorf("checkpoint worktree: paused state submodule %s: %w", fullRel, err)
		}

		var reasons []string
		if subPorcelain.dirty {
			reasons = append(reasons, "uncommitted changes")
		}
		if subUnpushed {
			reasons = append(reasons, fmt.Sprintf("%d unpushed commit(s)", subAhead))
		}
		if subPaused != "" {
			reasons = append(reasons, "paused "+subPaused)
		}
		if len(reasons) > 0 {
			dirty = append(dirty, fmt.Sprintf("%s (%s)", fullRel, strings.Join(reasons, ", ")))
		}

		nestedDirty, err := inspectSubmodules(ctx, subDirs.repoRoot, fullRel, registered)
		if err != nil {
			return nil, err
		}
		dirty = append(dirty, nestedDirty...)
	}
	return dirty, nil
}

func listGitlinkPaths(ctx context.Context, repoRoot string) ([]string, error) {
	gitmodules := filepath.Join(repoRoot, ".gitmodules")
	if _, err := os.Stat(gitmodules); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("checkpoint worktree: stat .gitmodules: %w", err)
	}

	cfgRes, err := runGitArgs(ctx, repoRoot, "worktree.submodules-config", defaultCommandTimeout,
		"--no-optional-locks", "config", "--file", gitmodules, "--get-regexp", "--null", `^submodule\..*\.path$`)
	if err != nil {
		if !isContextError(err) && cfgRes != nil && cfgRes.exitCode == 1 {
			return nil, nil
		}
		return nil, err
	}

	candidateSeen := make(map[string]struct{})
	var candidates []string
	for entry := range bytes.SplitSeq(cfgRes.stdout, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		_, val, ok := bytes.Cut(entry, []byte{'\n'})
		if !ok {
			continue
		}
		clean := cleanRelativePath(string(val))
		if clean == "" || clean == "." {
			continue
		}
		if _, dup := candidateSeen[clean]; dup {
			continue
		}
		candidateSeen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	args := make([]string, 0, 5+len(candidates))
	args = append(args, "--no-optional-locks", "ls-files", "--stage", "-z", "--")
	args = append(args, candidates...)
	res, err := runGitArgs(ctx, repoRoot, "worktree.submodules-list", defaultCommandTimeout, args...)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var paths []string
	for entry := range bytes.SplitSeq(res.stdout, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, rel, ok := strings.Cut(string(entry), "\t")
		if !ok || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		clean := cleanRelativePath(rel)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		paths = append(paths, clean)
	}
	slices.Sort(paths)
	return paths, nil
}

func listIgnoredDirPaths(ctx context.Context, repoRoot string) (map[string]struct{}, error) {
	res, err := runGitArgs(ctx, repoRoot, "worktree.ignored-dirs", defaultCommandTimeout,
		"--no-optional-locks", "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil, err
	}
	ignoredDirs := make(map[string]struct{})
	for entry := range bytes.SplitSeq(res.stdout, []byte{0}) {
		if len(entry) == 0 || entry[len(entry)-1] != '/' {
			continue
		}
		rel := strings.TrimRight(string(entry), "/")
		if rel != "" {
			ignoredDirs[rel] = struct{}{}
		}
	}
	return ignoredDirs, nil
}

func detectNestedGitRepos(ctx context.Context, repoRoot string, submodulePaths map[string]struct{}) ([]string, error) {
	ignoredDirs, err := listIgnoredDirPaths(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var nested []string
	visited := 0
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return fmt.Errorf("checkpoint worktree: scan nested repos at %s: %w", path, walkErr)
		}
		visited++
		if visited > maxNestedRepoWalkEntries {
			return fmt.Errorf("checkpoint worktree: nested repo scan exceeded %d entries", maxNestedRepoWalkEntries)
		}
		if path == repoRoot {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return fmt.Errorf("checkpoint worktree: relative path for nested repo %s: %w", path, err)
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == ".git" {
			return filepath.SkipDir
		}
		if _, ignored := ignoredDirs[slashRel]; ignored {
			return filepath.SkipDir
		}
		if _, isSubmodule := submodulePaths[slashRel]; isSubmodule {
			return filepath.SkipDir
		}
		info, err := os.Lstat(filepath.Join(path, ".git"))
		if err == nil {
			if info.Mode()&fs.ModeSymlink == 0 {
				nested = append(nested, slashRel)
				return filepath.SkipDir
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("checkpoint worktree: stat nested repo git entry at %s: %w", path, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(nested)
	return nested, nil
}

func formatWorktreeDirtyReason(status WorktreeDirtyStatus) string {
	var parts []string
	if status.HasUncommitted {
		parts = append(parts, "uncommitted changes")
	}
	if status.HasUnpushed {
		parts = append(parts, fmt.Sprintf("%d unpushed commit(s)", status.Ahead))
	}
	if status.PausedOperation != "" {
		parts = append(parts, fmt.Sprintf("paused git operation (%s)", status.PausedOperation))
	}
	if len(status.DirtySubmodules) > 0 {
		parts = append(parts, fmt.Sprintf("dirty submodule(s): %s", strings.Join(status.DirtySubmodules, ", ")))
	}
	if len(status.NestedRepos) > 0 {
		parts = append(parts, fmt.Sprintf("nested git repository: %s", strings.Join(status.NestedRepos, ", ")))
	}
	return strings.Join(parts, "; ")
}

func SwitchBranch(ctx context.Context, dir, branch string) error {
	trimmed := strings.TrimSpace(branch)
	if err := validateRefArg(trimmed); err != nil {
		return fmt.Errorf("checkpoint worktree: invalid branch: %w", err)
	}
	canonical, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout)
	if err != nil {
		return err
	}
	_, err = runGitArgs(ctx, canonical, "worktree.switch-branch", defaultCommandTimeout, "checkout", trimmed)
	return err
}

func ListWorktrees(ctx context.Context, repoDir string) ([]WorktreeInfo, error) {
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}
	res, err := runGitArgs(ctx, canonicalRepo, "worktree.list", defaultCommandTimeout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return parseWorktreeListPorcelainZ(res.stdout), nil
}

func RemoveWorktree(ctx context.Context, repoDir, worktreePath string, force bool) error {
	canonicalRepo, targetPath, err := resolveWorktreeTarget(ctx, repoDir, worktreePath)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", targetPath)

	res, err := runGitArgs(ctx, canonicalRepo, "worktree.remove", defaultCommandTimeout, args...)
	if err == nil {
		return nil
	}
	lower := strings.ToLower(string(res.stderr))
	if strings.Contains(lower, "is not a working tree") || strings.Contains(lower, "no such file or directory") {
		if _, statErr := os.Stat(targetPath); errors.Is(statErr, os.ErrNotExist) {
			_ = PruneWorktrees(ctx, canonicalRepo)
			return nil
		}
	}
	return err
}

func DiscardWorktree(ctx context.Context, repoDir string, info WorktreeInfo) error {
	if err := RemoveWorktree(ctx, repoDir, info.Path, true); err != nil {
		return err
	}
	if !info.CreatedBranch {
		return nil
	}
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return err
	}
	_, err = runGitArgs(ctx, canonicalRepo, "worktree.delete-branch", defaultCommandTimeout, "branch", "-D", "--", info.Branch)
	return err
}

func PruneWorktrees(ctx context.Context, repoDir string) error {
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return err
	}
	_, err = runGitArgs(ctx, canonicalRepo, "worktree.prune", defaultCommandTimeout, "worktree", "prune")
	return err
}

func localBranchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	res, err := runGitArgs(ctx, repoDir, "worktree.check-branch", defaultCommandTimeout, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}
	if !isContextError(err) && res.exitCode == 1 {
		return false, nil
	}
	return false, err
}

func parseWorktreeListPorcelainZ(data []byte) []WorktreeInfo {
	if len(data) == 0 {
		return nil
	}
	var result []WorktreeInfo
	var cur *WorktreeInfo
	flush := func() {
		if cur == nil || cur.Path == "" {
			return
		}
		if canon, err := CanonicalizePath(cur.Path); err == nil {
			cur.Path = canon
		}
		cur.IsMain = len(result) == 0
		result = append(result, *cur)
		cur = nil
	}

	for _, tok := range bytes.Split(data, []byte{0}) {
		line := string(tok)
		if line == "" {
			flush()
			continue
		}
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			flush()
			cur = &WorktreeInfo{Path: path}
			continue
		}
		if cur == nil {
			continue
		}
		if head, ok := strings.CutPrefix(line, "HEAD "); ok {
			cur.Head = head
		} else if ref, ok := strings.CutPrefix(line, "branch "); ok {
			cur.BranchRef = ref
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		} else if note, ok := strings.CutPrefix(line, "locked "); ok {
			cur.Locked, cur.LockNote = true, note
		} else if line == "detached" {
			cur.Detached = true
		} else if line == "bare" {
			cur.Bare = true
		} else if line == "locked" {
			cur.Locked = true
		} else if line == "prunable" || strings.HasPrefix(line, "prunable ") {
			cur.Prunable = true
		}
	}
	flush()
	return result
}

func FetchWorktreeBase(ctx context.Context, repo, base string) (string, error) {
	configured, err := runGitArgs(ctx, repo, "worktree.remotes", 0, "remote")
	if err != nil {
		return "", err
	}
	remotes := strings.Fields(string(configured.stdout))
	remote, branch := "origin", strings.TrimPrefix(strings.TrimSpace(base), "refs/remotes/")
	if prefix, rest, ok := strings.Cut(branch, "/"); ok && slices.Contains(remotes, prefix) {
		remote, branch = prefix, rest
	}
	if !slices.Contains(remotes, remote) {
		return "", fmt.Errorf("worktree base needs a configured remote %q", remote)
	}
	if branch == "" || branch == "HEAD" {
		head, err := runGitArgs(ctx, repo, "worktree.remote-head", 0, "ls-remote", "--symref", "--", remote, "HEAD")
		if err != nil {
			return "", err
		}
		name, _, _ := strings.Cut(string(head.stdout), "\t")
		ref, ok := strings.CutPrefix(name, "ref: refs/heads/")
		if !ok {
			return "", fmt.Errorf("could not determine the default branch of %s", remote)
		}
		branch = ref
	}
	source := "refs/heads/" + branch
	if _, err := runGitArgs(ctx, repo, "worktree.base", 0, "check-ref-format", source); err != nil {
		return "", fmt.Errorf("invalid remote branch %q", branch)
	}
	tracking := "refs/remotes/" + remote + "/" + branch
	if _, err := runGitArgs(ctx, repo, "worktree.fetch", 0, "fetch", "--no-write-fetch-head", "--no-tags", "--no-recurse-submodules", "--refmap=", "--", remote, "+"+source+":"+tracking); err != nil {
		return "", err
	}
	commit, found, err := resolveCommitRef(ctx, repo, tracking, defaultCommandTimeout)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("no commit for %s/%s", remote, branch)
	}
	return commit, nil
}

type BranchRef struct {
	Branch string `json:"branch"`
	Path   string `json:"path,omitempty"`
	Head   string `json:"head"`
	Remote bool   `json:"remote"`
}

func ListBranches(ctx context.Context, repo string) ([]BranchRef, error) {
	res, err := runGitArgs(ctx, repo, "worktree.branches", 0, "--no-optional-locks", "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)%00%(worktreepath)%00", "refs/heads/", "refs/remotes/")
	if err != nil {
		return nil, err
	}
	var refs []BranchRef
	for data := res.stdout; len(data) > 0; {
		fields := bytes.SplitN(data, []byte{0}, 5)
		if len(fields) < 5 {
			return nil, fmt.Errorf("incomplete branch information from git")
		}
		data = bytes.TrimPrefix(fields[4], []byte("\n"))
		if len(fields[2]) != 0 {
			continue
		}
		ref := string(fields[0])
		name, remote := strings.CutPrefix(ref, "refs/remotes/")
		refs = append(refs, BranchRef{Branch: strings.TrimPrefix(name, "refs/heads/"), Path: string(fields[3]), Head: string(fields[1]), Remote: remote})
	}
	return refs, nil
}

func ResolveScheduledBaseBranch(ctx context.Context, repo string) (baseRef string, hasRemote bool, isGit bool, err error) {
	ok, err := IsGitRepo(ctx, repo)
	if err != nil {
		return "", false, false, err
	}
	if !ok {
		return "", false, false, nil
	}
	conventional := []string{"main", "master"}
	if configured, err := runGitArgs(ctx, repo, "worktree.remotes", 0, "remote"); err == nil {
		remotes := strings.Fields(string(configured.stdout))
		var primary string
		switch {
		case slices.Contains(remotes, "origin"):
			primary = "origin"
		case len(remotes) > 0:
			primary = remotes[0]
		}
		if primary != "" {
			candidates := make([]string, 0, len(conventional)+1)
			if sym, err := runGitArgs(ctx, repo, "worktree.remote-symref", 0, "symbolic-ref", "--quiet", "refs/remotes/"+primary+"/HEAD"); err == nil {
				if name, ok := strings.CutPrefix(strings.TrimSpace(string(sym.stdout)), "refs/remotes/"+primary+"/"); ok && name != "" {
					candidates = append(candidates, name)
				}
			}
			for _, branch := range conventional {
				if !slices.Contains(candidates, branch) {
					candidates = append(candidates, branch)
				}
			}
			for _, branch := range candidates {
				if _, found, err := resolveCommitRef(ctx, repo, "refs/remotes/"+primary+"/"+branch, defaultCommandTimeout); err == nil && found {
					return primary + "/" + branch, true, true, nil
				}
			}
		}
	}
	for _, branch := range conventional {
		ref := "refs/heads/" + branch
		if _, found, err := resolveCommitRef(ctx, repo, ref, defaultCommandTimeout); err == nil && found {
			return ref, false, true, nil
		}
	}
	if sym, err := runGitArgs(ctx, repo, "worktree.current-branch", 0, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		if ref := strings.TrimSpace(string(sym.stdout)); ref != "" {
			if _, found, err := resolveCommitRef(ctx, repo, ref, defaultCommandTimeout); err == nil && found {
				return ref, false, true, nil
			}
		}
	}
	if _, found, err := resolveCommitRef(ctx, repo, "HEAD", defaultCommandTimeout); err == nil && found {
		return "HEAD", false, true, nil
	}
	return "", false, true, fmt.Errorf("cannot isolate scheduled task in a worktree: repository %s has no commits yet", repo)
}
