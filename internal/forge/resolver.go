package forge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/tyk-swe/xocode/internal/domain"
)

const maxIssueQueryConcurrency = 6

var (
	ErrNoIssueTracker        = errors.New("this project has no issue tracker and no Git host xocode can reach")
	ErrAmbiguousIssueTracker = errors.New("multiple configured issue trackers own scope")
	ErrUnmatchedIssueScope   = errors.New("no configured issue tracker owns scope")
)

type TrackerOpener func(ctx context.Context, tracker domain.IssueTracker) (IssueTracker, error)

type ProjectIssueResolver struct {
	bindings []domain.IssueTracker
	gitHost  IssueTracker
	open     TrackerOpener
}

func NewProjectIssueResolver(project domain.Project, gitHost IssueTracker, open TrackerOpener) *ProjectIssueResolver {
	return &ProjectIssueResolver{
		bindings: project.EffectiveIssueTrackers(),
		gitHost:  gitHost,
		open:     open,
	}
}

func isGitHostSelector(selector string) bool {
	switch strings.ToLower(strings.TrimSpace(selector)) {
	case "git", "forge", "github", "gitlab", "forgejo", "gitea", "azure", "bitbucket":
		return true
	default:
		return false
	}
}

func bindingHost(binding domain.IssueTracker) string {
	if binding.Kind == domain.IssueTrackerLinear {
		return linearHost
	}
	if u, err := url.Parse(binding.Site); err == nil {
		return strings.ToLower(u.Host)
	}
	return strings.ToLower(strings.TrimSpace(binding.Site))
}

func bindingMatchesTracker(binding domain.IssueTracker, selector string) bool {
	want := strings.ToLower(strings.TrimSpace(selector))
	if want == "" {
		return true
	}
	if strings.EqualFold(string(binding.Kind), want) {
		return true
	}
	host := bindingHost(binding)
	return host != "" && strings.EqualFold(host, want)
}

func (r *ProjectIssueResolver) matchingBindings(trackerSel, scopeSel string) []domain.IssueTracker {
	scope := strings.ToUpper(strings.TrimSpace(scopeSel))
	var matched []domain.IssueTracker
	for _, b := range r.bindings {
		if !bindingMatchesTracker(b, trackerSel) {
			continue
		}
		if scope != "" && !b.MatchesScope(scope) {
			continue
		}
		if scope != "" {
			matched = append(matched, b.WithScope(scope))
		} else {
			matched = append(matched, b)
		}
	}
	return matched
}

func (r *ProjectIssueResolver) openBinding(ctx context.Context, binding domain.IssueTracker) (IssueTracker, error) {
	if r.open == nil {
		return nil, ErrNoIssueTracker
	}
	return r.open(ctx, binding)
}

func (r *ProjectIssueResolver) resolveExplicit(ctx context.Context, trackerSel, scopeSel string) (IssueTracker, error) {
	tSel := strings.TrimSpace(trackerSel)
	sSel := strings.TrimSpace(scopeSel)
	if isGitHostSelector(tSel) {
		if r.gitHost == nil {
			return nil, ErrNoIssueTracker
		}
		return r.gitHost, nil
	}
	matched := r.matchingBindings(tSel, sSel)
	switch len(matched) {
	case 0:
		if tSel == "" && sSel != "" && strings.Contains(sSel, "/") && r.gitHost != nil {
			return r.gitHost, nil
		}
		return nil, fmt.Errorf("no configured issue tracker matches tracker %q scope %q", tSel, sSel)
	case 1:
		return r.openBinding(ctx, matched[0])
	default:
		return nil, fmt.Errorf("multiple configured issue trackers match tracker %q scope %q, specify tracker or scope", tSel, sSel)
	}
}

func (r *ProjectIssueResolver) ListIssues(ctx context.Context, cwd, state, query string, limit int, trackerSel, scopeSel string) ([]IssueItem, error) {
	tSel := strings.TrimSpace(trackerSel)
	sSel := strings.TrimSpace(scopeSel)
	if tSel != "" || sSel != "" {
		if isGitHostSelector(tSel) {
			if r.gitHost == nil {
				return nil, ErrNoIssueTracker
			}
			return r.gitHost.ListIssues(ctx, cwd, state, query, limit)
		}
		matched := r.matchingBindings(tSel, sSel)
		if len(matched) == 0 {
			if tSel == "" && strings.Contains(sSel, "/") && r.gitHost != nil {
				return r.gitHost.ListIssues(ctx, cwd, state, query, limit)
			}
			return nil, fmt.Errorf("no configured issue tracker matches tracker %q scope %q", tSel, sSel)
		}
		return r.listFromBindings(ctx, cwd, state, query, limit, matched, false)
	}

	if len(r.bindings) == 0 {
		if r.gitHost == nil {
			return nil, ErrNoIssueTracker
		}
		return r.gitHost.ListIssues(ctx, cwd, state, query, limit)
	}
	return r.listFromBindings(ctx, cwd, state, query, limit, r.bindings, r.gitHost != nil)
}

func (r *ProjectIssueResolver) listFromBindings(ctx context.Context, cwd, state, query string, limit int, bindings []domain.IssueTracker, includeGitHost bool) ([]IssueItem, error) {
	type openSlot struct {
		client IssueTracker
		err    error
	}
	type listSlot struct {
		items []IssueItem
		err   error
	}

	openSlots := make([]openSlot, len(bindings))
	if len(bindings) > 0 {
		var openGroup errgroup.Group
		openGroup.SetLimit(maxIssueQueryConcurrency)
		for i, b := range bindings {
			openGroup.Go(func() error {
				client, err := r.openBinding(ctx, b)
				openSlots[i] = openSlot{client: client, err: err}
				return nil
			})
		}
		_ = openGroup.Wait()

		opened := 0
		var firstOpenErr error
		for _, slot := range openSlots {
			if slot.err != nil {
				if firstOpenErr == nil {
					firstOpenErr = slot.err
				}
				continue
			}
			opened++
		}
		if opened == 0 && firstOpenErr != nil {
			return nil, firstOpenErr
		}
	}

	listSlots := make([]listSlot, len(bindings))
	var gitSlot listSlot
	queryGitHost := includeGitHost && r.gitHost != nil

	var listGroup errgroup.Group
	listGroup.SetLimit(maxIssueQueryConcurrency)
	for i, slot := range openSlots {
		if slot.err != nil || slot.client == nil {
			continue
		}
		client := slot.client
		listGroup.Go(func() error {
			items, err := client.ListIssues(ctx, cwd, state, query, limit)
			listSlots[i] = listSlot{items: items, err: err}
			return nil
		})
	}
	if queryGitHost {
		listGroup.Go(func() error {
			items, err := r.gitHost.ListIssues(ctx, cwd, state, query, limit)
			gitSlot = listSlot{items: items, err: err}
			return nil
		})
	}
	_ = listGroup.Wait()

	var merged []IssueItem
	var firstErr error
	succeeded := 0

	for i := range bindings {
		if openSlots[i].err != nil {
			if firstErr == nil {
				firstErr = openSlots[i].err
			}
			continue
		}
		if listSlots[i].err != nil {
			if firstErr == nil {
				firstErr = listSlots[i].err
			}
			continue
		}
		succeeded++
		merged = append(merged, listSlots[i].items...)
	}

	if len(bindings) > 0 && succeeded == 0 && firstErr != nil {
		return nil, firstErr
	}

	if queryGitHost {
		if gitSlot.err == nil {
			succeeded++
			merged = append(merged, gitSlot.items...)
		} else if succeeded == 0 && firstErr == nil {
			firstErr = gitSlot.err
		}
	}

	if succeeded == 0 && firstErr != nil {
		return nil, firstErr
	}
	if len(bindings) > 1 || (len(bindings) > 0 && includeGitHost) {
		slices.SortStableFunc(merged, func(a, b IssueItem) int {
			return cmp.Compare(b.UpdatedAt, a.UpdatedAt)
		})
	}
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, nil
}

func (r *ProjectIssueResolver) ResolveForCreate(ctx context.Context, trackerSel, scopeSel string) (IssueTracker, error) {
	if strings.TrimSpace(trackerSel) != "" || strings.TrimSpace(scopeSel) != "" {
		return r.resolveExplicit(ctx, trackerSel, scopeSel)
	}
	if len(r.bindings) == 1 {
		return r.openBinding(ctx, r.bindings[0])
	}
	if len(r.bindings) > 1 {
		return nil, fmt.Errorf("multiple issue trackers are configured, specify tracker and scope")
	}
	if r.gitHost == nil {
		return nil, ErrNoIssueTracker
	}
	return r.gitHost, nil
}

func (r *ProjectIssueResolver) ResolveForIssue(ctx context.Context, keyOrURL, trackerSel, scopeSel string) (IssueTracker, error) {
	if strings.TrimSpace(trackerSel) != "" || strings.TrimSpace(scopeSel) != "" {
		return r.resolveExplicit(ctx, trackerSel, scopeSel)
	}
	ref := strings.TrimSpace(keyOrURL)
	if host, urlScope, _, err := ParseTrackerIssueURL(ref); err == nil {
		return r.resolveByHostAndScope(ctx, host, urlScope)
	}
	if _, _, _, err := ParseIssueURL(ref); err == nil {
		if r.gitHost == nil {
			return nil, ErrNoIssueTracker
		}
		return r.gitHost, nil
	}
	if trackerKeyPattern.MatchString(ref) {
		keyScope, _, _ := strings.Cut(strings.ToUpper(ref), "-")
		matched := r.matchingBindings("", keyScope)
		switch len(matched) {
		case 1:
			return r.openBinding(ctx, matched[0])
		case 0:
			if len(r.bindings) == 1 {
				return r.openBinding(ctx, r.bindings[0])
			}
			if len(r.bindings) > 1 {
				return nil, fmt.Errorf("%w %s, specify tracker or full URL", ErrUnmatchedIssueScope, keyScope)
			}
		default:
			return nil, fmt.Errorf("%w %s, specify tracker or full URL", ErrAmbiguousIssueTracker, keyScope)
		}
	}
	if r.gitHost != nil {
		return r.gitHost, nil
	}
	if len(r.bindings) == 1 {
		return r.openBinding(ctx, r.bindings[0])
	}
	return nil, ErrNoIssueTracker
}

func (r *ProjectIssueResolver) resolveByHostAndScope(ctx context.Context, host, scope string) (IssueTracker, error) {
	var hostMatches []domain.IssueTracker
	for _, b := range r.bindings {
		if strings.EqualFold(bindingHost(b), host) {
			hostMatches = append(hostMatches, b)
		}
	}
	if len(hostMatches) == 0 {
		return nil, fmt.Errorf("no configured issue tracker matches host %s", host)
	}
	for _, b := range hostMatches {
		if b.MatchesScope(scope) {
			return r.openBinding(ctx, b.WithScope(scope))
		}
	}
	return r.openBinding(ctx, hostMatches[0])
}
