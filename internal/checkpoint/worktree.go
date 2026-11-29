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

// WorktreeInfo describes a Git worktree reported by `git worktree list`.
type WorktreeInfo struct {
	Path      string `json:"path"`
	Head      string `json:"head"`
	Branch    string `json:"branch,omitempty"`     // Short branch name (e.g. "main"); empty when detached.
	BranchRef string `json:"branch_ref,omitempty"` // Full ref name (e.g. "refs/heads/main").
	IsMain    bool   `json:"is_main"`
	Detached  bool   `json:"detached,omitempty"`
	Bare      bool   `json:"bare,omitempty"`
	Locked    bool   `json:"locked,omitempty"`
	LockNote  string `json:"lock_note,omitempty"`
	Prunable  bool   `json:"prunable,omitempty"`

	CreatedBranch bool `json:"createdBranch,omitempty"`
}

// CreateWorktree creates a linked Git worktree at worktreePath for the repository containing repoDir.
//
// Branch behavior:
//   - branchName != "" and baseBranch != "": creates new branch branchName at baseBranch.
//   - branchName != "" and baseBranch == "": checks out branchName if it already exists, otherwise creates it at HEAD.
//   - branchName == "" and baseBranch != "": creates a detached worktree at baseBranch.
//   - branchName == "" and baseBranch == "": creates a detached worktree at HEAD.
func CreateWorktree(ctx context.Context, repoDir, baseBranch, branchName, worktreePath string) (*WorktreeInfo, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return nil, errors.New("checkpoint worktree: worktreePath is required")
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

	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}

	targetPath := worktreePath
	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(canonicalRepo, targetPath)
	}
	targetPath, err = CanonicalizePath(targetPath)
	if err != nil {
		return nil, fmt.Errorf("checkpoint worktree: canonicalize target path: %w", err)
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

	var args []string
	switch {
	case branchName != "" && baseBranch != "":
		args = []string{"worktree", "add", "-b", branchName, "--", targetPath, baseBranch}

	case createsBranch:
		args = []string{"worktree", "add", "-b", branchName, "--", targetPath, "HEAD"}

	case branchName != "":
		args = []string{"worktree", "add", "--", targetPath, branchName}

	case branchName == "" && baseBranch != "":
		args = []string{"worktree", "add", "--detach", "--", targetPath, baseBranch}

	default:
		args = []string{"worktree", "add", "--detach", "--", targetPath, "HEAD"}
	}

	res, err := runGit(ctx, gitExecOptions{
		op:      "worktree.create",
		dir:     canonicalRepo,
		args:    args,
		timeout: defaultCommandTimeout,
	})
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

	// Read back authoritative worktree state from git.
	list, err := ListWorktrees(ctx, canonicalRepo)
	if err == nil {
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
		IsMain:        false,
		CreatedBranch: createsBranch,
	}
	if curBranch != "" {
		info.BranchRef = "refs/heads/" + curBranch
	}
	return info, nil
}

// ListWorktrees lists all worktrees registered for the Git repository containing repoDir.
func ListWorktrees(ctx context.Context, repoDir string) ([]WorktreeInfo, error) {
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}

	res, err := runGit(ctx, gitExecOptions{
		op:      "worktree.list",
		dir:     canonicalRepo,
		args:    []string{"worktree", "list", "--porcelain", "-z"},
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return nil, err
	}

	return parseWorktreeListPorcelainZ(res.stdout), nil
}

// RemoveWorktree removes the linked worktree at worktreePath.
// Removing an already-deleted worktree prunes stale metadata and returns nil (idempotent).
func RemoveWorktree(ctx context.Context, repoDir, worktreePath string, force bool) error {
	if strings.TrimSpace(worktreePath) == "" {
		return errors.New("checkpoint worktree: worktreePath is required")
	}
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return err
	}

	targetPath := worktreePath
	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(canonicalRepo, targetPath)
	}
	targetPath, err = CanonicalizePath(targetPath)
	if err != nil {
		return fmt.Errorf("checkpoint worktree: canonicalize target path: %w", err)
	}

	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", targetPath)

	res, err := runGit(ctx, gitExecOptions{
		op:      "worktree.remove",
		dir:     canonicalRepo,
		args:    args,
		timeout: defaultCommandTimeout,
	})
	if err == nil {
		return nil
	}

	// Idempotent removal: if Git reports the worktree is not registered and the directory is gone,
	// prune any stale registrations and treat removal as complete.
	if isMissingWorktreeStderr(string(res.stderr)) {
		if _, statErr := os.Stat(targetPath); errors.Is(statErr, os.ErrNotExist) {
			_ = PruneWorktrees(ctx, canonicalRepo)
			return nil
		}
	}

	return err
}

// DiscardWorktree undoes CreateWorktree, including the branch it created.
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
	_, err = runGit(ctx, gitExecOptions{
		op:      "worktree.delete-branch",
		dir:     canonicalRepo,
		args:    []string{"branch", "-D", "--", info.Branch},
		timeout: defaultCommandTimeout,
	})
	return err
}

// PruneWorktrees prunes stale worktree administrative files in repoDir.
func PruneWorktrees(ctx context.Context, repoDir string) error {
	canonicalRepo, err := resolveWorkingDir(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return err
	}
	_, err = runGit(ctx, gitExecOptions{
		op:      "worktree.prune",
		dir:     canonicalRepo,
		args:    []string{"worktree", "prune"},
		timeout: defaultCommandTimeout,
	})
	return err
}

func localBranchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "worktree.check-branch",
		dir:     repoDir,
		args:    []string{"show-ref", "--verify", "--quiet", "refs/heads/" + branch},
		timeout: defaultCommandTimeout,
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return false, err
	}
	if res.exitCode == 1 {
		return false, nil
	}
	return false, err
}

func isMissingWorktreeStderr(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "is not a working tree") ||
		strings.Contains(lower, "no such file or directory")
}

// parseWorktreeListPorcelainZ parses `git worktree list --porcelain -z` output.
// Each attribute is NUL-terminated; stanzas are separated by an empty NUL-terminated record.
func parseWorktreeListPorcelainZ(data []byte) []WorktreeInfo {
	if len(data) == 0 {
		return nil
	}
	tokens := bytes.Split(data, []byte{0})
	var result []WorktreeInfo
	var cur *WorktreeInfo

	flush := func() {
		if cur == nil || cur.Path == "" {
			return
		}
		if canon, err := CanonicalizePath(cur.Path); err == nil {
			cur.Path = canon
		}
		if len(result) == 0 {
			cur.IsMain = true
		}
		result = append(result, *cur)
		cur = nil
	}

	for _, tok := range tokens {
		line := string(tok)
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			flush()
			cur = &WorktreeInfo{
				Path: strings.TrimPrefix(line, "worktree "),
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimPrefix(line, "branch ")
			cur.BranchRef = ref
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "detached":
			cur.Detached = true
		case line == "bare":
			cur.Bare = true
		case line == "locked":
			cur.Locked = true
		case strings.HasPrefix(line, "locked "):
			cur.Locked = true
			cur.LockNote = strings.TrimPrefix(line, "locked ")
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
		}
	}
	flush()
	return result
}
