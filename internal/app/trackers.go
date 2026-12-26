package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func (a *App) openTracker(ctx context.Context, tracker domain.IssueTracker) (forge.Tracker, error) {
	token, found, err := a.secrets.Get(ctx, tracker.TokenRef)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("the %s token for this project is gone, run `xocode project tracker %s` again", tracker.Kind, tracker.Kind)
	}
	return forge.NewTracker(a.http, tracker, token)
}

func (a *App) SetIssueTracker(ctx context.Context, project domain.Project, tracker domain.IssueTracker, token string) (domain.Project, error) {
	value, err := a.secrets.Reveal(ctx, token)
	if err != nil {
		return domain.Project{}, err
	}
	client, err := forge.NewTracker(a.http, tracker, value)
	if err != nil {
		return domain.Project{}, err
	}
	if err := client.Verify(ctx); err != nil {
		return domain.Project{}, err
	}
	ref, err := a.secrets.Put(ctx, token)
	if err != nil {
		return domain.Project{}, err
	}
	linked := domain.IssueTracker{Kind: tracker.Kind, Scope: tracker.Scope, Site: tracker.Site, Email: tracker.Email, TokenRef: ref}
	var previous domain.Project
	next, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		previous = *p
		p.IssueTracker = &linked
		return nil
	})
	if err != nil {
		return domain.Project{}, errors.Join(err, a.secrets.Delete(ref))
	}
	return next, a.forgetTrackerToken(previous)
}

func (a *App) ClearIssueTracker(ctx context.Context, project domain.Project) (domain.Project, error) {
	var previous domain.Project
	next, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		previous = *p
		p.IssueTracker = nil
		return nil
	})
	if err != nil {
		return domain.Project{}, err
	}
	return next, a.forgetTrackerToken(previous)
}

func (a *App) RemoveProject(ctx context.Context, project domain.Project) error {
	if err := a.engine.Projects.RemoveProject(ctx, project.ID); err != nil {
		return err
	}
	a.syncVCSWorkspaces(ctx)
	return a.forgetTrackerToken(project)
}

func (a *App) forgetTrackerToken(project domain.Project) error {
	if project.IssueTracker == nil {
		return nil
	}
	return a.secrets.Delete(project.IssueTracker.TokenRef)
}
