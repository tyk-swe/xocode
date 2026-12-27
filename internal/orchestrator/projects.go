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
