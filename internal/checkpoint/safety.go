package checkpoint

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// SharedWorkspaceRestoreMessage mirrors T3 Code's user-facing warning when a file restore
// cannot safely proceed because the workspace is shared with another thread.
const SharedWorkspaceRestoreMessage = "File restore requires an isolated workspace. This directory is shared with another active thread or side chat. Rewind the conversation without restoring files, or isolate threads with --worktree."

// IsolationViolationKind classifies why a checkpoint file restore is not isolated.
type IsolationViolationKind string

const (
	ViolationNone             IsolationViolationKind = ""
	ViolationNoWorktree       IsolationViolationKind = "no_worktree"
	ViolationWorktreeMismatch IsolationViolationKind = "worktree_mismatch"
	ViolationSharedWorkspace  IsolationViolationKind = "shared_workspace"
)

// ThreadWorkspace describes a thread's working directory and lifecycle state for isolation checks.
type ThreadWorkspace struct {
	ThreadID     string
	WorkspaceDir string   // Effective working directory / checkpoint scope cwd.
	WorktreePath string   // Dedicated worktree path if the thread runs in one; empty for main checkout.
	ExtraDirs    []string // Additional repository/session working directories touched by this thread.

	// Lifecycle and lineage metadata matching T3 Code's CheckpointRestoreSafety rules.
	Deleted               bool
	Active                bool   // True when the thread has an active/unfinished run or live session.
	Completed             bool   // True when the thread has cleanly completed.
	IsSideChat            bool   // True for lightweight side chats sharing a parent's worktree.
	HasWorkspaceMutations bool   // True if a side chat executed commands, file edits, or tools.
	IsSubagent            bool   // True when this thread is a child subagent.
	ParentThreadID        string // Immediate parent thread ID (used to trace subagent ancestry).
}

// RestoreIsolationRequest specifies the target thread and sibling threads to check before
// restoring checkpoint files on disk.
type RestoreIsolationRequest struct {
	Target          ThreadWorkspace
	OtherThreads    []ThreadWorkspace
	RequireWorktree bool // When true (strict T3 mode), restoring without a dedicated worktree is rejected.
}

// RestoreIsolationResult reports whether restoring files for the target thread is isolated.
type RestoreIsolationResult struct {
	Isolated             bool
	Violation            IsolationViolationKind
	UsesMainWorktree     bool
	ConflictingThreadIDs []string
	Message              string
}

// Err returns ErrSharedWorkspace wrapped with Message when Isolated is false, or nil when isolated.
func (r RestoreIsolationResult) Err() error {
	if r.Isolated {
		return nil
	}
	if r.Message != "" {
		return fmt.Errorf("%w: %s", ErrSharedWorkspace, r.Message)
	}
	return ErrSharedWorkspace
}

// CheckRestoreIsolation mirrors T3 Code's CheckpointRestoreSafety.isCheckpointRestoreIsolated.
// It canonicalizes all workspace paths (handling symlinks safely) and guards against restoring
// files when another non-exempt thread shares or overlaps the same working directory.
func CheckRestoreIsolation(req RestoreIsolationRequest) (RestoreIsolationResult, error) {
	targetDirRaw := req.Target.WorkspaceDir
	if targetDirRaw == "" {
		targetDirRaw = req.Target.WorktreePath
	}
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
				Isolated:  false,
				Violation: ViolationWorktreeMismatch,
				Message:   fmt.Sprintf("Target checkpoint directory %q does not match thread worktree %q. %s", targetDir, targetWorktree, SharedWorkspaceRestoreMessage),
			}, nil
		}
	}

	restoredDirs := make([]string, 0, 1+len(req.Target.ExtraDirs))
	restoredDirs = append(restoredDirs, targetDir)
	for _, extra := range req.Target.ExtraDirs {
		if strings.TrimSpace(extra) == "" {
			continue
		}
		if canon, cerr := CanonicalizePath(extra); cerr == nil {
			restoredDirs = append(restoredDirs, canon)
		}
	}

	// Index threads by ID to verify multi-level subagent ancestry.
	byID := make(map[string]ThreadWorkspace, len(req.OtherThreads)+1)
	byID[req.Target.ThreadID] = req.Target
	for _, other := range req.OtherThreads {
		byID[other.ThreadID] = other
	}

	isDescendantSubagent := func(candidate ThreadWorkspace) bool {
		seen := map[string]struct{}{}
		cur := candidate
		for cur.ThreadID != "" {
			if _, ok := seen[cur.ThreadID]; ok {
				return false
			}
			seen[cur.ThreadID] = struct{}{}
			if !cur.IsSubagent || cur.ParentThreadID == "" {
				return false
			}
			if cur.ParentThreadID == req.Target.ThreadID {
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

	conflictSet := make(map[string]struct{})
	for _, other := range req.OtherThreads {
		if (req.Target.ThreadID != "" && other.ThreadID == req.Target.ThreadID) || other.Deleted {
			continue
		}

		// Collect canonical paths associated with the other thread.
		otherPaths := collectCanonicalThreadPaths(other)
		if len(otherPaths) == 0 {
			continue
		}

		// Exemption 1 (matching T3 Code): An idle side chat sharing the same worktree
		// that never executed commands or file changes cannot have mutated files.
		if other.IsSideChat && !other.Active && !other.HasWorkspaceMutations && sameWorktreePath(targetWorktree, other.WorktreePath) {
			continue
		}

		// Exemption 2 (matching T3 Code): A completed, inactive descendant subagent
		// of the target thread whose work belongs to the target thread's worktree.
		if other.Completed && !other.Active && isDescendantSubagent(other) && sameWorktreePath(targetWorktree, other.WorktreePath) {
			continue
		}

		if anyPathOverlaps(restoredDirs, otherPaths) {
			conflictSet[other.ThreadID] = struct{}{}
		}
	}

	if len(conflictSet) > 0 {
		conflicts := make([]string, 0, len(conflictSet))
		for id := range conflictSet {
			conflicts = append(conflicts, id)
		}
		sort.Strings(conflicts)
		return RestoreIsolationResult{
			Isolated:             false,
			Violation:            ViolationSharedWorkspace,
			UsesMainWorktree:     usesMainWorktree,
			ConflictingThreadIDs: conflicts,
			Message:              fmt.Sprintf("%s (conflicting threads: %s)", SharedWorkspaceRestoreMessage, strings.Join(conflicts, ", ")),
		}, nil
	}

	if req.RequireWorktree && usesMainWorktree {
		return RestoreIsolationResult{
			Isolated:         false,
			Violation:        ViolationNoWorktree,
			UsesMainWorktree: true,
			Message:          SharedWorkspaceRestoreMessage,
		}, nil
	}

	return RestoreIsolationResult{
		Isolated:         true,
		Violation:        ViolationNone,
		UsesMainWorktree: usesMainWorktree,
	}, nil
}

func collectCanonicalThreadPaths(tw ThreadWorkspace) []string {
	raws := make([]string, 0, 2+len(tw.ExtraDirs))
	if strings.TrimSpace(tw.WorktreePath) != "" {
		raws = append(raws, tw.WorktreePath)
	}
	if strings.TrimSpace(tw.WorkspaceDir) != "" {
		raws = append(raws, tw.WorkspaceDir)
	}
	raws = append(raws, tw.ExtraDirs...)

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

func sameWorktreePath(canonicalTargetWorktree, otherWorktreeRaw string) bool {
	if canonicalTargetWorktree == "" || strings.TrimSpace(otherWorktreeRaw) == "" {
		return false
	}
	otherCanon, err := CanonicalizePath(otherWorktreeRaw)
	if err != nil {
		return false
	}
	return canonicalTargetWorktree == otherCanon
}

func anyPathOverlaps(aDirs, bDirs []string) bool {
	for _, a := range aDirs {
		for _, b := range bDirs {
			if pathContains(a, b) || pathContains(b, a) {
				return true
			}
		}
	}
	return false
}

// pathContains reports whether parent is the same directory as child or an ancestor of child.
func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." || rel == "" {
		return true
	}
	if filepath.IsAbs(rel) {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}
