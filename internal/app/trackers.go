package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

func trackerBindingMatches(a, b domain.IssueTracker) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == domain.IssueTrackerJira {
		return strings.EqualFold(strings.TrimSpace(a.Site), strings.TrimSpace(b.Site))
	}
	return true
}

func (a *App) SetIssueTracker(ctx context.Context, project domain.Project, tracker domain.IssueTracker, token string) (domain.Project, error) {
	validated, err := forge.ValidateIssueTracker(tracker)
	if err != nil {
		return domain.Project{}, err
	}
	value, err := a.secrets.Reveal(ctx, token)
	if err != nil {
		return domain.Project{}, err
	}
	client, err := forge.NewTracker(a.http, validated, value)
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
	linked := validated
	linked.TokenRef = ref
	var replacedToken domain.SecretRef
	next, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		trackers := p.EffectiveIssueTrackers()
		replaced := false
		for i, existing := range trackers {
			if trackerBindingMatches(existing, linked) {
				replacedToken = existing.TokenRef
				trackers[i] = linked
				replaced = true
				break
			}
		}
		if !replaced {
			trackers = append(trackers, linked)
		}
		p.IssueTrackers = trackers
		primary := trackers[0]
		p.IssueTracker = &primary
		return nil
	})
	if err != nil {
		return domain.Project{}, errors.Join(err, a.secrets.Delete(ref))
	}
	if replacedToken != "" && replacedToken != ref {
		return next, a.secrets.Delete(replacedToken)
	}
	return next, nil
}

func (a *App) ClearIssueTracker(ctx context.Context, project domain.Project) (domain.Project, error) {
	var previous domain.Project
	next, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		previous = *p
		p.IssueTracker = nil
		p.IssueTrackers = nil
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
	seen := map[domain.SecretRef]bool{}
	var errs error
	for _, tracker := range project.EffectiveIssueTrackers() {
		if tracker.TokenRef == "" || seen[tracker.TokenRef] {
			continue
		}
		seen[tracker.TokenRef] = true
		errs = errors.Join(errs, a.secrets.Delete(tracker.TokenRef))
	}
	return errs
}
