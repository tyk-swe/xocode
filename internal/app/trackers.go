package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

type RemoveIssueTrackerInput struct {
	Kind  domain.IssueTrackerKind `json:"kind,omitempty"`
	Site  string                  `json:"site,omitempty"`
	Scope string                  `json:"scope,omitempty"`
}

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

func (a *App) RemoveIssueTracker(ctx context.Context, project domain.Project, target RemoveIssueTrackerInput) (domain.Project, error) {
	kind := domain.IssueTrackerKind(strings.ToLower(strings.TrimSpace(string(target.Kind))))
	rawSite := strings.TrimSpace(target.Site)
	scope := strings.ToUpper(strings.TrimSpace(target.Scope))

	if kind == "" && rawSite == "" && scope == "" {
		return domain.Project{}, fmt.Errorf("specify a tracker kind (linear or jira), Jira site, or scope to remove")
	}
	if rawSite != "" {
		if kind == "" {
			kind = domain.IssueTrackerJira
		} else if kind != domain.IssueTrackerJira {
			return domain.Project{}, fmt.Errorf("--site is only valid for jira trackers")
		}
	}
	if kind != "" && kind != domain.IssueTrackerLinear && kind != domain.IssueTrackerJira {
		return domain.Project{}, fmt.Errorf("unsupported issue tracker kind %q (expected linear or jira)", kind)
	}
	var normalizedSite string
	if rawSite != "" {
		var err error
		normalizedSite, err = forge.NormalizeJiraSite(rawSite)
		if err != nil {
			return domain.Project{}, err
		}
	}

	var previous domain.Project
	next, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		previous = *p
		trackers := p.EffectiveIssueTrackers()
		var matched []int
		for i, existing := range trackers {
			if kind != "" && existing.Kind != kind {
				continue
			}
			if normalizedSite != "" && !strings.EqualFold(strings.TrimSpace(existing.Site), normalizedSite) {
				continue
			}
			if scope != "" && !existing.MatchesScope(scope) {
				continue
			}
			matched = append(matched, i)
		}
		if len(matched) == 0 {
			return fmt.Errorf("no configured issue tracker matches the requested filter")
		}
		if len(matched) > 1 {
			return fmt.Errorf("multiple configured issue trackers match; specify --kind or --site to remove one")
		}

		idx := matched[0]
		if scope != "" {
			remaining := slices.DeleteFunc(trackers[idx].Scopes(), func(s string) bool { return s == scope })
			if len(remaining) == 0 {
				trackers = slices.Delete(trackers, idx, idx+1)
			} else {
				updated := trackers[idx]
				updated.Scope = remaining[0]
				if len(remaining) > 1 {
					updated.AdditionalScopes = remaining[1:]
				} else {
					updated.AdditionalScopes = nil
				}
				trackers[idx] = updated
			}
		} else {
			trackers = slices.Delete(trackers, idx, idx+1)
		}

		if len(trackers) == 0 {
			p.IssueTrackers = nil
			p.IssueTracker = nil
			return nil
		}
		p.IssueTrackers = trackers
		primary := trackers[0]
		p.IssueTracker = &primary
		return nil
	})
	if err != nil {
		return domain.Project{}, err
	}
	return next, a.forgetOrphanedTrackerTokens(previous, next)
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
	return a.forgetOrphanedTrackerTokens(project, domain.Project{})
}

func (a *App) forgetOrphanedTrackerTokens(previous, next domain.Project) error {
	retained := map[domain.SecretRef]bool{}
	for _, tracker := range next.EffectiveIssueTrackers() {
		if tracker.TokenRef != "" {
			retained[tracker.TokenRef] = true
		}
	}
	seen := map[domain.SecretRef]bool{}
	var errs error
	for _, tracker := range previous.EffectiveIssueTrackers() {
		if tracker.TokenRef == "" || retained[tracker.TokenRef] || seen[tracker.TokenRef] {
			continue
		}
		seen[tracker.TokenRef] = true
		errs = errors.Join(errs, a.secrets.Delete(tracker.TokenRef))
	}
	return errs
}
