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

func (a *App) verifyTracker(ctx context.Context, tracker domain.IssueTracker) error {
	client, err := a.openTracker(ctx, tracker)
	if err != nil {
		return err
	}
	return client.Verify(ctx)
}

func (a *App) SetIssueTracker(ctx context.Context, project domain.Project, tracker domain.IssueTracker, token string) (domain.Project, error) {
	ref, err := a.secrets.Put(ctx, token)
	if err != nil {
		return domain.Project{}, err
	}
	linked := domain.IssueTracker{Kind: tracker.Kind, Scope: tracker.Scope, Site: tracker.Site, Email: tracker.Email, TokenRef: ref}
	if err := a.verifyTracker(ctx, linked); err != nil {
		return domain.Project{}, errors.Join(err, a.secrets.Delete(ref))
	}
	next := project
	next.IssueTracker = &linked
	if err := a.engine.UpdateProject(ctx, next); err != nil {
		return domain.Project{}, errors.Join(err, a.secrets.Delete(ref))
	}
	return next, a.forgetTrackerToken(project)
}

func (a *App) ClearIssueTracker(ctx context.Context, project domain.Project) (domain.Project, error) {
	next := project
	next.IssueTracker = nil
	if err := a.engine.UpdateProject(ctx, next); err != nil {
		return domain.Project{}, err
	}
	return next, a.forgetTrackerToken(project)
}

func (a *App) forgetTrackerToken(project domain.Project) error {
	if project.IssueTracker == nil {
		return nil
	}
	return a.secrets.Delete(project.IssueTracker.TokenRef)
}
