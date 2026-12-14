package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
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
	ID                     domain.ProjectID
	Title                  string
	WorkspaceRoot          string
	DefaultModelSelection  *domain.ModelSelection
	DefaultUseWorktree     bool
	DefaultStartFromOrigin *bool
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
		ID:                     cmp.Or(input.ID, domain.NewProjectID()),
		Title:                  cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot:          root,
		DefaultModelSelection:  input.DefaultModelSelection,
		DefaultUseWorktree:     input.DefaultUseWorktree,
		DefaultStartFromOrigin: input.DefaultStartFromOrigin,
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
	if err := e.store.Projects().SoftDelete(ctx, projectID, e.now()); err != nil {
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
	current, found, err := e.GetProject(ctx, project.ID)
	if err != nil {
		return err
	}
	if !found {
		return ErrProjectNotFound
	}
	project.UpdatedAt = current.UpdatedAt
	if reflect.DeepEqual(current, project) {
		return nil
	}
	project.UpdatedAt = e.now()
	if !project.UpdatedAt.After(current.UpdatedAt) {
		project.UpdatedAt = current.UpdatedAt.Add(time.Nanosecond)
	}
	if err := e.store.Projects().Upsert(ctx, project); err != nil {
		return err
	}
	e.sink.projectsChanged()
	return nil
}

func (e *Projects) FindActiveByWorkspaceRoot(ctx context.Context, root string) (domain.Project, bool, error) {
	return e.store.Projects().FindActiveByWorkspaceRoot(ctx, root)
}
