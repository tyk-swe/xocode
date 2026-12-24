package checkpoint

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

const (
	SharedWorkspaceRestoreMessage = "File restore requires an isolated workspace. This directory is shared with another active thread or side chat. Rewind only the conversation or use an isolated worktree."
	NoWorktreeRestoreMessage      = "Restoring files requires an isolated worktree. Rewind only the conversation or use an isolated worktree."
)

type IsolationViolationKind string

const (
	ViolationNone             IsolationViolationKind = ""
	ViolationNoWorktree       IsolationViolationKind = "no_worktree"
	ViolationWorktreeMismatch IsolationViolationKind = "worktree_mismatch"
	ViolationSharedWorkspace  IsolationViolationKind = "shared_workspace"
)

type ThreadWorkspace struct {
	ThreadID              string
	WorkspaceDir          string
	WorktreePath          string
	IsLinkedWorktree      *bool
	RepoRoot              string
	Deleted               bool
	Active                bool
	Completed             bool
	IsSideChat            bool
	HasWorkspaceMutations bool
	IsSubagent            bool
	ParentThreadID        string
}

type RestoreIsolationRequest struct {
	Target          ThreadWorkspace
	OtherThreads    []ThreadWorkspace
	RequireWorktree bool
}

type RestoreIsolationResult struct {
	Isolated             bool
	Violation            IsolationViolationKind
	UsesMainWorktree     bool
	ConflictingThreadIDs []string
	Message              string
}

func (r RestoreIsolationResult) Err() error {
	if r.Isolated {
		return nil
	}
	if r.Message != "" {
		return fmt.Errorf("%w: %s", ErrSharedWorkspace, r.Message)
	}
	return ErrSharedWorkspace
}

func CheckRestoreIsolation(req RestoreIsolationRequest) (RestoreIsolationResult, error) {
	targetDirRaw := cmp.Or(req.Target.WorkspaceDir, req.Target.WorktreePath)
	if strings.TrimSpace(targetDirRaw) == "" {
		return RestoreIsolationResult{}, fmt.Errorf("checkpoint safety: target workspace directory is required")
	}

	targetDir, err := CanonicalizePath(targetDirRaw)
	if err != nil {
		return RestoreIsolationResult{}, fmt.Errorf("checkpoint safety: canonicalize target dir: %w", err)
	}

	usesMainWorktree := strings.TrimSpace(req.Target.WorktreePath) == ""
	var targetWorktree string
	if !usesMainWorktree {
		targetWorktree, err = CanonicalizePath(req.Target.WorktreePath)
		if err != nil {
			return RestoreIsolationResult{}, fmt.Errorf("checkpoint safety: canonicalize target worktree: %w", err)
		}
		if targetDir != targetWorktree {
			return RestoreIsolationResult{
				Violation: ViolationWorktreeMismatch,
				Message:   fmt.Sprintf("Target checkpoint directory %q does not match thread worktree %q. %s", targetDir, targetWorktree, SharedWorkspaceRestoreMessage),
			}, nil
		}
	}
	if req.Target.IsLinkedWorktree != nil && !*req.Target.IsLinkedWorktree {
		usesMainWorktree = true
	}

	byID := make(map[string]ThreadWorkspace, len(req.OtherThreads)+1)
	byID[req.Target.ThreadID] = req.Target
	for _, other := range req.OtherThreads {
		byID[other.ThreadID] = other
	}

	conflictSet := make(map[string]struct{})
	for _, other := range req.OtherThreads {
		if (req.Target.ThreadID != "" && other.ThreadID == req.Target.ThreadID) || other.Deleted {
			continue
		}
		otherPaths := canonicalizePaths([]string{other.WorktreePath, other.WorkspaceDir})
		if len(otherPaths) == 0 {
			continue
		}
		if other.IsSideChat && !other.Active && !other.HasWorkspaceMutations && sameWorkspace(targetDir, targetWorktree, other) {
			continue
		}
		if other.Completed && !other.Active && isDescendantSubagent(req.Target.ThreadID, other, byID) && sameWorkspace(targetDir, targetWorktree, other) {
			continue
		}
		if anyPathOverlaps([]string{targetDir}, otherPaths) || sameRepoRoot(req.Target.RepoRoot, other.RepoRoot) {
			conflictSet[other.ThreadID] = struct{}{}
		}
	}

	if len(conflictSet) > 0 {
		conflicts := slices.Sorted(maps.Keys(conflictSet))
		return RestoreIsolationResult{
			Violation:            ViolationSharedWorkspace,
			UsesMainWorktree:     usesMainWorktree,
			ConflictingThreadIDs: conflicts,
			Message:              fmt.Sprintf("%s (conflicting threads: %s)", SharedWorkspaceRestoreMessage, strings.Join(conflicts, ", ")),
		}, nil
	}

	if req.RequireWorktree && usesMainWorktree {
		return RestoreIsolationResult{
			Violation:        ViolationNoWorktree,
			UsesMainWorktree: true,
			Message:          NoWorktreeRestoreMessage,
		}, nil
	}

	return RestoreIsolationResult{
		Isolated:         true,
		Violation:        ViolationNone,
		UsesMainWorktree: usesMainWorktree,
	}, nil
}

func isDescendantSubagent(targetID string, candidate ThreadWorkspace, byID map[string]ThreadWorkspace) bool {
	seen := make(map[string]struct{})
	cur := candidate
	for cur.ThreadID != "" {
		if _, ok := seen[cur.ThreadID]; ok {
			return false
		}
		seen[cur.ThreadID] = struct{}{}
		if !cur.IsSubagent || cur.ParentThreadID == "" {
			return false
		}
		if cur.ParentThreadID == targetID {
			return true
		}
		parent, ok := byID[cur.ParentThreadID]
		if !ok {
			return false
		}
		cur = parent
	}
	return false
}

func canonicalizePaths(raws []string) []string {
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, r := range raws {
		if strings.TrimSpace(r) == "" {
			continue
		}
		canon, err := CanonicalizePath(r)
		if err != nil {
			continue
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	return out
}

func sameWorkspace(canonicalTargetDir, canonicalTargetWorktree string, other ThreadWorkspace) bool {
	if canonicalTargetWorktree != "" {
		return sameWorktreePath(canonicalTargetWorktree, other.WorktreePath)
	}
	if strings.TrimSpace(other.WorktreePath) != "" || strings.TrimSpace(other.WorkspaceDir) == "" {
		return false
	}
	otherCanon, err := CanonicalizePath(other.WorkspaceDir)
	return err == nil && canonicalTargetDir == otherCanon
}

func sameRepoRoot(targetRaw, otherRaw string) bool {
	target, targetErr := CanonicalizePath(targetRaw)
	other, otherErr := CanonicalizePath(otherRaw)
	return targetErr == nil && otherErr == nil && target == other
}

func sameWorktreePath(canonicalTargetWorktree, otherWorktreeRaw string) bool {
	if canonicalTargetWorktree == "" || strings.TrimSpace(otherWorktreeRaw) == "" {
		return false
	}
	otherCanon, err := CanonicalizePath(otherWorktreeRaw)
	return err == nil && canonicalTargetWorktree == otherCanon
}

func anyPathOverlaps(aDirs, bDirs []string) bool {
	for _, a := range aDirs {
		for _, b := range bDirs {
			if PathContains(a, b) || PathContains(b, a) {
				return true
			}
		}
	}
	return false
}

func PathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || rel == "" || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
