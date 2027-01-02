package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type SharedCheckoutConflict struct {
	CheckoutRoot string
	ThreadID     domain.ThreadID
	ThreadTitle  string
	Status       domain.ShellThreadStatus
}

type SharedCheckoutBusyError struct {
	CheckoutRoot string
	Conflicts    []SharedCheckoutConflict
}

func (e *SharedCheckoutBusyError) Error() string {
	if len(e.Conflicts) == 0 {
		return fmt.Sprintf("%s: checkout %s is busy", ErrSharedCheckoutBusy.Error(), e.CheckoutRoot)
	}
	holders := make([]string, 0, len(e.Conflicts))
	for _, c := range e.Conflicts {
		label := string(c.ThreadID)
		if title := strings.TrimSpace(c.ThreadTitle); title != "" {
			label = fmt.Sprintf("%q (%s)", title, c.ThreadID)
		}
		holders = append(holders, label)
	}
	return fmt.Sprintf("%s: checkout %s is held by active thread(s) %s", ErrSharedCheckoutBusy.Error(), e.CheckoutRoot, strings.Join(holders, ", "))
}

func (e *SharedCheckoutBusyError) Unwrap() []error {
	return []error{ErrSharedCheckoutBusy, ErrActiveRunInProgress}
}

func (e *Workspaces) AssertCheckoutIdle(ctx context.Context, cwd string, excludeThreadID domain.ThreadID) error {
	if e == nil || e.store == nil {
		return nil
	}
	return assertCheckoutIdle(ctx, e.store, cwd, excludeThreadID)
}

func (e *Workspaces) SwitchBranch(ctx context.Context, cwd, branch string, excludeThreadID domain.ThreadID) error {
	if err := e.AssertCheckoutIdle(ctx, cwd, excludeThreadID); err != nil {
		return err
	}
	return checkpoint.SwitchBranch(ctx, cwd, branch)
}

func assertCheckoutIdle(ctx context.Context, st *store.Store, cwd string, excludeThreadID domain.ThreadID) error {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" || st == nil {
		return nil
	}
	targetRoot, err := resolveCheckoutRoot(ctx, trimmed)
	if err != nil {
		return err
	}
	shells, err := st.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return err
	}

	projectRoots := make(map[domain.ProjectID]string)
	checkoutRoots := make(map[string]string)
	resolveCachedRoot := func(dir string) string {
		key := strings.TrimSpace(dir)
		if key == "" {
			return ""
		}
		if root, ok := checkoutRoots[key]; ok {
			return root
		}
		root, resolveErr := resolveCheckoutRoot(ctx, key)
		if resolveErr != nil {
			root = canonicalDirPath(key)
		}
		checkoutRoots[key] = root
		return root
	}

	var conflicts []SharedCheckoutConflict
	for _, shell := range shells {
		if shell.DeletedAt != nil || (excludeThreadID != "" && shell.ID == excludeThreadID) {
			continue
		}
		if !shellHasActiveRun(shell) {
			continue
		}
		paths, err := shellCheckoutPaths(ctx, st, shell, projectRoots)
		if err != nil {
			return err
		}
		for _, p := range paths {
			root := resolveCachedRoot(p)
			if root == "" {
				continue
			}
			if root == targetRoot || leasePathsOverlap(root, targetRoot) {
				conflicts = append(conflicts, SharedCheckoutConflict{
					CheckoutRoot: targetRoot,
					ThreadID:     shell.ID,
					ThreadTitle:  shell.Title,
					Status:       shell.Status,
				})
				break
			}
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	slices.SortFunc(conflicts, func(a, b SharedCheckoutConflict) int {
		return cmp.Compare(a.ThreadID, b.ThreadID)
	})
	return &SharedCheckoutBusyError{
		CheckoutRoot: targetRoot,
		Conflicts:    conflicts,
	}
}

func shellHasActiveRun(shell domain.ThreadShell) bool {
	if shell.ActiveRunID != nil || shell.RunningTaskCount > 0 || shell.RunningNativeCount > 0 {
		return true
	}
	switch shell.Status {
	case domain.ShellStatusPreparing,
		domain.ShellStatusStarting,
		domain.ShellStatusRunning,
		domain.ShellStatusWaiting:
		return true
	default:
		return false
	}
}

func shellCheckoutPaths(
	ctx context.Context,
	st *store.Store,
	shell domain.ThreadShell,
	projectRoots map[domain.ProjectID]string,
) ([]string, error) {
	var paths []string
	if wt := strings.TrimSpace(shell.WorktreePath); wt != "" {
		paths = append(paths, wt)
	}
	for _, rw := range shell.RepoWorktrees {
		if wt := strings.TrimSpace(rw.WorktreePath); wt != "" {
			paths = append(paths, wt)
		}
	}
	if len(paths) > 0 {
		return paths, nil
	}
	if shell.ProjectID == "" {
		return nil, nil
	}
	root, cached := projectRoots[shell.ProjectID]
	if !cached {
		project, ok, err := st.Projects().Get(ctx, shell.ProjectID, true)
		if err != nil {
			return nil, err
		}
		if ok {
			root = strings.TrimSpace(project.WorkspaceRoot)
		}
		projectRoots[shell.ProjectID] = root
	}
	if root == "" {
		return nil, nil
	}
	return []string{root}, nil
}

func resolveCheckoutRoot(ctx context.Context, dir string) (string, error) {
	root, err := checkpoint.RepoRoot(ctx, dir)
	if err == nil && root != "" {
		return root, nil
	}
	if err != nil && !errors.Is(err, checkpoint.ErrNotGitRepo) && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return canonicalDirPath(dir), nil
}
