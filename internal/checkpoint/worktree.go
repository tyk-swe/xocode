package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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

func CreateWorktree(ctx context.Context, repoDir, baseBranch, branchName, worktreePath string) (*WorktreeInfo, error) {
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
	var args []string
	switch {
	case createsBranch:
		args = []string{"worktree", "add", "-b", branchName, "--", targetPath, baseRef}
	case branchName != "":
		args = []string{"worktree", "add", "--", targetPath, branchName}
	default:
		args = []string{"worktree", "add", "--detach", "--", targetPath, baseRef}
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
