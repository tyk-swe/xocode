package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

type WorktreeDirtyStatus struct {
	HasUncommitted bool   `json:"hasUncommitted"`
	HasUnpushed    bool   `json:"hasUnpushed"`
	Ahead          int    `json:"ahead,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

func (s WorktreeDirtyStatus) Dirty() bool {
	return s.HasUncommitted || s.HasUnpushed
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
	status := WorktreeDirtyStatus{
		HasUncommitted: porcelain.dirty,
	}
	if porcelain.upstream != "" && porcelain.ahead > 0 {
		status.HasUnpushed = true
		status.Ahead = porcelain.ahead
	} else if porcelain.headOID != "" {
		remotesRes, remErr := runGitArgs(ctx, dirs.repoRoot, "worktree.remotes", defaultCommandTimeout, "remote")
		hasRemotes := remErr == nil && len(strings.Fields(string(remotesRes.stdout))) > 0
		if hasRemotes {
			if revRes, revErr := runGitArgs(ctx, dirs.repoRoot, "worktree.unpushed", defaultCommandTimeout, "rev-list", "--count", "HEAD", "--not", "--remotes"); revErr == nil {
				if n, convErr := strconv.Atoi(strings.TrimSpace(string(revRes.stdout))); convErr == nil && n > 0 {
					status.HasUnpushed = true
					status.Ahead = n
				}
			}
		} else {
			if base, baseErr := detectBaseBranch(ctx, dirs.repoRoot, defaultCommandTimeout); baseErr == nil && base != "" && base != porcelain.branch {
				if revRes, revErr := runGitArgs(ctx, dirs.repoRoot, "worktree.ahead-base", defaultCommandTimeout, "rev-list", "--count", base+"..HEAD"); revErr == nil {
					if n, convErr := strconv.Atoi(strings.TrimSpace(string(revRes.stdout))); convErr == nil && n > 0 {
						status.HasUnpushed = true
						status.Ahead = n
					}
				}
			}
		}
	}
	switch {
	case status.HasUncommitted && status.HasUnpushed:
		status.Reason = fmt.Sprintf("uncommitted changes and %d unpushed commit(s)", status.Ahead)
	case status.HasUncommitted:
		status.Reason = "uncommitted changes"
	case status.HasUnpushed:
		status.Reason = fmt.Sprintf("%d unpushed commit(s)", status.Ahead)
	}
	return status, nil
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
