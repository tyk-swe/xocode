package orchestrator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type Projects struct {
	*commandExecutor
}

type AddProjectInput struct {
	Scratch                bool
	ID                     domain.ProjectID
	Title                  string
	WorkspaceRoot          string
	DefaultModelSelection  *domain.ModelSelection
	DefaultUseWorktree     bool
	DefaultStartFromOrigin *bool
	DefaultAutoPull        *bool
	Scripts                []domain.ProjectScript
}

func (e *Projects) AddProject(ctx context.Context, input AddProjectInput) (domain.Project, error) {
	root := strings.TrimSpace(input.WorkspaceRoot)
	if root == "" {
		return domain.Project{}, fmt.Errorf("orchestrator: workspaceRoot is required")
	}
	if absRoot, err := filepath.Abs(root); err == nil {
		root = absRoot
	}
	if canon, cerr := checkpoint.CanonicalizePath(root); cerr == nil {
		root = canon
	}

	now := e.now()
	proj := domain.Project{
		Scratch:                input.Scratch,
		ID:                     cmp.Or(input.ID, domain.NewProjectID()),
		Title:                  cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot:          root,
		DefaultModelSelection:  input.DefaultModelSelection,
		DefaultUseWorktree:     input.DefaultUseWorktree,
		DefaultStartFromOrigin: input.DefaultStartFromOrigin,
		DefaultAutoPull:        input.DefaultAutoPull,
		Scripts:                input.Scripts,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	var existing domain.Project
	err := e.store.WithTx(ctx, func(tx *store.Tx) error {
		current, found, err := tx.Projects().FindActiveByWorkspaceRoot(ctx, root)
		if err != nil {
			return err
		}
		if found {
			existing = current
			return nil
		}
		return tx.Projects().Upsert(ctx, proj)
	})
	if err != nil || existing.ID != "" {
		return existing, err
	}
	e.sink.projectsChanged()
	return proj, nil
}

func (e *Projects) RemoveProject(ctx context.Context, projectID domain.ProjectID) error {
	_, found, err := e.store.Projects().Get(ctx, projectID, false)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
	}
	if err := e.store.WithTx(ctx, func(tx *store.Tx) error {
		return tx.Projects().SoftDelete(ctx, projectID, e.now())
	}); err != nil {
		return err
	}
	e.sink.projectsChanged()
	return nil
}

func (e *Projects) GetProject(ctx context.Context, projectID domain.ProjectID) (domain.Project, bool, error) {
	return e.store.Projects().Get(ctx, projectID, false)
}

func (e *Projects) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return e.store.Projects().List(ctx, false)
}

func (e *Projects) UpdateProject(ctx context.Context, project domain.Project) error {
	if project.ID == "" {
		return errors.New("project id is required")
	}
	_, err := e.MutateProject(ctx, project.ID, func(current *domain.Project) error {
		project.CreatedAt = current.CreatedAt
		project.DeletedAt = nil
		*current = project
		return nil
	})
	return err
}

func (e *Projects) MutateProject(
	ctx context.Context,
	projectID domain.ProjectID,
	mutate func(*domain.Project) error,
) (domain.Project, error) {
	if projectID == "" {
		return domain.Project{}, errors.New("project id is required")
	}
	var updated domain.Project
	changed := false
	err := e.store.WithTx(ctx, func(tx *store.Tx) error {
		current, found, err := tx.Projects().Get(ctx, projectID, false)
		if err != nil {
			return err
		}
		if !found {
			return ErrProjectNotFound
		}
		beforeJSON, err := json.Marshal(current)
		if err != nil {
			return err
		}
		var next domain.Project
		if err := json.Unmarshal(beforeJSON, &next); err != nil {
			return err
		}
		if err := mutate(&next); err != nil {
			return err
		}
		next.ID = current.ID
		next.CreatedAt = current.CreatedAt
		next.DeletedAt = nil
		next.UpdatedAt = current.UpdatedAt
		afterJSON, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if bytes.Equal(beforeJSON, afterJSON) {
			updated = current
			return nil
		}
		next.UpdatedAt = e.now()
		if !next.UpdatedAt.After(current.UpdatedAt) {
			next.UpdatedAt = current.UpdatedAt.Add(time.Nanosecond)
		}
		ok, err := tx.Projects().UpdateActive(ctx, next)
		if err != nil {
			return err
		}
		if !ok {
			return ErrProjectNotFound
		}
		updated = next
		changed = true
		return nil
	})
	if err != nil {
		return domain.Project{}, err
	}
	if changed {
		e.sink.projectsChanged()
	}
	return updated, nil
}

func (e *Projects) FindActiveByWorkspaceRoot(ctx context.Context, root string) (domain.Project, bool, error) {
	return e.store.Projects().FindActiveByWorkspaceRoot(ctx, root)
}

type RelocateProjectInput struct {
	ProjectID                    domain.ProjectID `json:"projectId"`
	NewWorkspaceRoot             string           `json:"newWorkspaceRoot"`
	ExpectedMissingWorkspaceRoot string           `json:"expectedMissingWorkspaceRoot,omitempty"`
}

func (e *Projects) RelocateProject(ctx context.Context, input RelocateProjectInput) (domain.Project, error) {
	if input.ProjectID == "" {
		return domain.Project{}, errors.New("project id is required")
	}
	rawNewRoot := strings.TrimSpace(input.NewWorkspaceRoot)
	if rawNewRoot == "" {
		return domain.Project{}, errors.New("new workspace root is required")
	}
	if err := CheckWorkspaceReachable(rawNewRoot); err != nil {
		return domain.Project{}, err
	}
	canonNewRoot, err := checkpoint.CanonicalizePath(rawNewRoot)
	if err != nil {
		return domain.Project{}, err
	}
	if err := CheckWorkspaceReachable(canonNewRoot); err != nil {
		return domain.Project{}, err
	}

	expectedMissing := strings.TrimSpace(input.ExpectedMissingWorkspaceRoot)
	canonExpected := ""
	if expectedMissing != "" {
		if canon, cerr := checkpoint.CanonicalizePath(expectedMissing); cerr == nil {
			canonExpected = canon
		} else {
			canonExpected = filepath.Clean(expectedMissing)
		}
	}

	shells, err := e.store.Projections().ListShells(ctx, store.ThreadListFilter{
		ProjectID:        input.ProjectID,
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return domain.Project{}, err
	}
	var ids []domain.ThreadID
	for _, shell := range shells {
		if shell.WorktreePath != "" || len(shell.RepoWorktrees) != 0 {
			ids = append(ids, shell.ID)
		}
	}
	unlock := e.lockThreads(ids...)
	defer unlock()
	e.sink.commitMu.Lock()
	defer e.sink.commitMu.Unlock()

	var stored []domain.StoredEvent
	projections := make(map[domain.ThreadID]domain.ThreadProjection)
	var updated domain.Project
	changed := false
	err = e.store.WithTx(ctx, func(tx *store.Tx) error {
		current, found, err := tx.Projects().Get(ctx, input.ProjectID, false)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrProjectNotFound, input.ProjectID)
		}

		oldRoot := current.WorkspaceRoot
		canonOldRoot := oldRoot
		if canon, cerr := checkpoint.CanonicalizePath(oldRoot); cerr == nil {
			canonOldRoot = canon
		}

		if expectedMissing != "" {
			if oldRoot != expectedMissing && canonOldRoot != canonExpected {
				return fmt.Errorf("%w: current workspace root %q does not match expected %q", ErrProjectRelocateConflict, oldRoot, expectedMissing)
			}
			if reachErr := CheckWorkspaceReachable(oldRoot); reachErr == nil {
				return fmt.Errorf("%w: expected missing workspace root %q is currently reachable", ErrProjectRelocateConflict, oldRoot)
			} else if !errors.Is(reachErr, ErrWorkspaceMissing) {
				return reachErr
			}
		}

		if oldRoot == canonNewRoot || canonOldRoot == canonNewRoot {
			updated = current
			return nil
		}

		if owner, found, err := tx.Projects().FindActiveByWorkspaceRoot(ctx, canonNewRoot); err != nil {
			return err
		} else if found && owner.ID != current.ID {
			return fmt.Errorf("%w: workspace root %q is already owned by project %s (%s)", ErrProjectRelocateConflict, canonNewRoot, owner.Title, owner.ID)
		}

		next := current
		next.WorkspaceRoot = canonNewRoot
		next.TrackedFolders = renormalizeTrackedFolders(oldRoot, canonOldRoot, canonNewRoot, current.TrackedFolders)
		next.Repositories = renormalizeProjectRepositories(oldRoot, canonOldRoot, canonNewRoot, current.Repositories)
		next.TrustedRepoScripts = nil
		next.TrustedWorkflowTriggers = nil
		next.UpdatedAt = e.now()
		if !next.UpdatedAt.After(current.UpdatedAt) {
			next.UpdatedAt = current.UpdatedAt.Add(time.Nanosecond)
		}

		ok, err := tx.Projects().UpdateActive(ctx, next)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrProjectNotFound, input.ProjectID)
		}

		for _, id := range ids {
			proj, ok, err := tx.Projections().Get(ctx, id)
			if err != nil {
				return err
			}
			if !ok || proj.Thread.ProjectID != current.ID || proj.Thread.DeletedAt != nil {
				continue
			}
			payload, moved := relocatedWorktrees(proj.Thread, oldRoot, canonOldRoot, canonNewRoot)
			if !moved {
				continue
			}
			change := threadChange{cmdID: domain.NewCommandID(), proj: &proj, now: next.UpdatedAt}
			if err := change.emit(domain.EventThreadMetadataUpdated, payload, nil, nil); err != nil {
				return err
			}
			events, err := tx.Events().Append(ctx, nil, change.events)
			if err != nil {
				return err
			}
			if err := tx.Projections().UpsertWithSearchSync(ctx, proj, events[0].Sequence, store.SearchSyncPlan{
				Mode:            store.SearchSyncSkip,
				SkipAttachments: true,
			}); err != nil {
				return err
			}
			stored = append(stored, events...)
			projections[id] = proj
		}

		updated = next
		changed = true
		return nil
	})
	if err != nil {
		return domain.Project{}, err
	}
	if changed {
		e.evictCachedProjections(ids...)
		e.sink.projectsChanged()
		if len(stored) > 0 {
			e.sink.publish(stored, projections)
		}
	}
	return updated, nil
}

func relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, target string) (string, bool) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return target, false
	}
	for _, base := range []string{oldRoot, canonOldRoot} {
		if strings.TrimSpace(base) == "" {
			continue
		}
		if !checkpoint.PathContains(base, trimmed) {
			continue
		}
		rel, err := filepath.Rel(base, trimmed)
		if err != nil {
			continue
		}
		var mapped string
		if rel == "." || rel == "" {
			mapped = newRoot
		} else {
			mapped = filepath.Join(newRoot, rel)
		}
		if canon, cerr := checkpoint.CanonicalizePath(mapped); cerr == nil {
			return canon, true
		}
		return filepath.Clean(mapped), true
	}
	return target, false
}

func renormalizeTrackedFolders(oldRoot, canonOldRoot, newRoot string, folders []string) []string {
	if len(folders) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(folders))
	out := make([]string, 0, len(folders))
	for _, folder := range folders {
		mapped, _ := relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, folder)
		if _, dup := seen[mapped]; dup {
			continue
		}
		seen[mapped] = struct{}{}
		out = append(out, mapped)
	}
	return out
}

func renormalizeProjectRepositories(oldRoot, canonOldRoot, newRoot string, repos []domain.ProjectRepository) []domain.ProjectRepository {
	if len(repos) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(repos))
	out := make([]domain.ProjectRepository, 0, len(repos))
	oldBase := filepath.Base(oldRoot)
	newBase := filepath.Base(newRoot)
	for _, repo := range repos {
		mapped, moved := relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, repo.Path)
		if _, dup := seen[mapped]; dup {
			continue
		}
		seen[mapped] = struct{}{}
		next := repo
		next.Path = mapped
		if moved && mapped == newRoot && (repo.Name == oldBase || repo.Name == filepath.Base(canonOldRoot)) {
			next.Name = newBase
		}
		out = append(out, next)
	}
	return out
}

func relocatedWorktrees(thread domain.AppThread, oldRoot, canonOldRoot, newRoot string) (ThreadMetadataUpdatedPayload, bool) {
	path, moved := relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, thread.WorktreePath)
	repos := slices.Clone(thread.RepoWorktrees)
	for i, repo := range repos {
		repoPath, repoMoved := relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, repo.RepoPath)
		worktreePath, worktreeMoved := relocatePathUnderRoot(oldRoot, canonOldRoot, newRoot, repo.WorktreePath)
		repos[i].RepoPath = repoPath
		repos[i].WorktreePath = worktreePath
		moved = moved || repoMoved || worktreeMoved
	}
	return ThreadMetadataUpdatedPayload{
		WorktreePath:  &path,
		WorktreeOwned: thread.WorktreeOwned,
		RepoWorktrees: &repos,
	}, moved
}

func (e *Projects) Scratch(ctx context.Context, home, title string) (domain.Project, error) {
	root := filepath.Join(cmp.Or(home, filepath.Dir(e.store.Path())), "scratch")
	if err := os.MkdirAll(root, 0700); err != nil {
		return domain.Project{}, err
	}
	dir, err := os.MkdirTemp(root, "thread-")
	if err != nil {
		return domain.Project{}, err
	}
	project, err := e.AddProject(ctx, AddProjectInput{Scratch: true, Title: cmp.Or(strings.TrimSpace(title), "Scratch"), WorkspaceRoot: dir})
	if err != nil {
		_ = os.Remove(dir)
	}
	return project, err
}
