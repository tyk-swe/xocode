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
)

type Projects struct {
	*commandExecutor
}

type AddProjectInput struct {
	ID                    domain.ProjectID
	Title                 string
	WorkspaceRoot         string
	DefaultModelSelection *domain.ModelSelection
	DefaultUseWorktree    bool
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

	if existing, found, err := e.store.Projects().FindActiveByWorkspaceRoot(ctx, root); err != nil || found {
		return existing, err
	}

	now := e.now()
	proj := domain.Project{
		ID:                    cmp.Or(input.ID, domain.NewProjectID()),
		Title:                 cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot:         root,
		DefaultModelSelection: input.DefaultModelSelection,
		DefaultUseWorktree:    input.DefaultUseWorktree,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := e.store.Projects().Upsert(ctx, proj); err != nil {
		return domain.Project{}, err
	}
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
	return e.store.Projects().SoftDelete(ctx, projectID, e.now())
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
	return e.store.Projects().Upsert(ctx, project)
}

func (e *Projects) FindActiveByWorkspaceRoot(ctx context.Context, root string) (domain.Project, bool, error) {
	return e.store.Projects().FindActiveByWorkspaceRoot(ctx, root)
}
