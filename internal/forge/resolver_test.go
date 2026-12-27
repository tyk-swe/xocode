package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type stubTracker struct {
	mu        sync.Mutex
	name      string
	items     []IssueItem
	calls     []string
	listErr   error
	listDelay time.Duration
}

func (s *stubTracker) recordCall(call string) {
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.mu.Unlock()
}

func (s *stubTracker) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *stubTracker) ListIssues(ctx context.Context, _, state, query string, _ int) ([]IssueItem, error) {
	if s.listDelay > 0 {
		timer := time.NewTimer(s.listDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	s.recordCall("ListIssues:" + state + ":" + query)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return slices.Clone(s.items), nil
}

func (s *stubTracker) ReadIssue(_ context.Context, _, keyOrURL string) (IssueItem, error) {
	s.recordCall("ReadIssue:" + keyOrURL)
	return IssueItem{Key: keyOrURL, Scope: s.name, Title: s.name + " " + keyOrURL}, nil
}

func (s *stubTracker) CreateIssue(_ context.Context, _, title, body string, labels, assignees []string) (IssueItem, error) {
	s.recordCall("CreateIssue:" + title)
	return IssueItem{Key: s.name + "-1", Scope: s.name, Title: title, Body: body, Labels: labels, Assignees: assignees}, nil
}

func (s *stubTracker) UpdateIssue(_ context.Context, _, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	s.recordCall("UpdateIssue:" + keyOrURL)
	item := IssueItem{Key: keyOrURL, Scope: s.name}
	if in.Title != nil {
		item.Title = *in.Title
	}
	if in.Body != nil {
		item.Body = *in.Body
	}
	if in.Labels != nil {
		item.Labels = slices.Clone(*in.Labels)
	}
	if in.Assignees != nil {
		item.Assignees = slices.Clone(*in.Assignees)
	}
	return item, nil
}

func (s *stubTracker) CommentIssue(_ context.Context, _, keyOrURL, _ string, _ bool) (IssueItem, error) {
	s.recordCall("CommentIssue:" + keyOrURL)
	return IssueItem{Key: keyOrURL, Scope: s.name}, nil
}

func (s *stubTracker) SetIssueState(_ context.Context, _, keyOrURL, state string) (IssueItem, error) {
	s.recordCall("SetIssueState:" + keyOrURL + ":" + state)
	return IssueItem{Key: keyOrURL, Scope: s.name, State: state}, nil
}

func TestValidateIssueTrackerRejectsInvalidScopes(t *testing.T) {
	t.Parallel()
	linear, err := LinearTracker("eng")
	if err != nil {
		t.Fatalf("LinearTracker: %v", err)
	}
	withExtra, err := WithAdditionalScopes(linear, []string{"infra", "ENG", "ops_2"})
	if err != nil {
		t.Fatalf("WithAdditionalScopes valid: %v", err)
	}
	if !slices.Equal(withExtra.Scopes(), []string{"ENG", "INFRA", "OPS_2"}) {
		t.Fatalf("validated scopes = %v", withExtra.Scopes())
	}
	for _, bad := range []string{"", "123", "bad-key", "eng infra"} {
		if _, err := WithAdditionalScopes(linear, []string{bad}); err == nil {
			t.Errorf("WithAdditionalScopes accepted invalid scope %q", bad)
		}
	}
}

func TestProjectIssueResolverAdditiveAndMultiScopeRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	gitHost := &stubTracker{
		name: "git",
		items: []IssueItem{
			{Host: "github.com", Scope: "org/repo", Key: "42", Title: "GH issue", UpdatedAt: "2026-05-02T10:00:00Z"},
		},
	}
	linearStub := &stubTracker{
		name: "linear",
		items: []IssueItem{
			{Host: "linear.app", Scope: "ENG", Key: "ENG-1", Title: "Eng issue", UpdatedAt: "2026-05-03T10:00:00Z"},
			{Host: "linear.app", Scope: "INFRA", Key: "INFRA-2", Title: "Infra issue", UpdatedAt: "2026-05-01T10:00:00Z"},
		},
	}
	jiraStub := &stubTracker{
		name: "jira",
		items: []IssueItem{
			{Host: "team.atlassian.net", Scope: "WEB", Key: "WEB-7", Title: "Jira issue", UpdatedAt: "2026-05-02T12:00:00Z"},
		},
	}

	var openedMu sync.Mutex
	var opened []domain.IssueTracker
	open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		openedMu.Lock()
		opened = append(opened, cfg)
		openedMu.Unlock()
		if cfg.Kind == domain.IssueTrackerLinear {
			return linearStub, nil
		}
		return jiraStub, nil
	}

	project := domain.Project{
		ID: "prj_1",
		IssueTrackers: []domain.IssueTracker{
			{Kind: domain.IssueTrackerLinear, Scope: "ENG", AdditionalScopes: []string{"INFRA"}},
			{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
		},
	}
	resolver := NewProjectIssueResolver(project, gitHost, open)

	all, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
	if err != nil {
		t.Fatalf("additive ListIssues: %v", err)
	}
	gotKeys := make([]string, len(all))
	for i, it := range all {
		gotKeys[i] = it.Key
	}
	wantOrder := []string{"ENG-1", "WEB-7", "42", "INFRA-2"}
	if !slices.Equal(gotKeys, wantOrder) {
		t.Fatalf("merged ListIssues order = %v, want %v", gotKeys, wantOrder)
	}

	gitOnly, err := resolver.ListIssues(ctx, "", "open", "", 10, "git", "")
	if err != nil || len(gitOnly) != 1 || gitOnly[0].Key != "42" {
		t.Fatalf("git-only ListIssues = %+v, %v", gitOnly, err)
	}

	opened = nil
	if _, err := resolver.ListIssues(ctx, "", "open", "", 10, "linear", "INFRA"); err != nil {
		t.Fatalf("scoped ListIssues: %v", err)
	}
	if len(opened) != 1 || opened[0].Scope != "INFRA" || len(opened[0].AdditionalScopes) != 0 {
		t.Fatalf("scoped ListIssues opened %+v, want single INFRA scope", opened)
	}

	opened = nil
	for _, tc := range []struct {
		key       string
		wantKind  domain.IssueTrackerKind
		wantScope string
		isGit     bool
	}{
		{key: "ENG-10", wantKind: domain.IssueTrackerLinear, wantScope: "ENG"},
		{key: "INFRA-22", wantKind: domain.IssueTrackerLinear, wantScope: "INFRA"},
		{key: "WEB-7", wantKind: domain.IssueTrackerJira, wantScope: "WEB"},
		{key: "#42", isGit: true},
		{key: "https://github.com/org/repo/issues/42", isGit: true},
	} {
		tr, err := resolver.ResolveForIssue(ctx, tc.key, "", "")
		if err != nil {
			t.Fatalf("ResolveForIssue(%q): %v", tc.key, err)
		}
		if tc.isGit {
			if tr != gitHost {
				t.Fatalf("ResolveForIssue(%q) did not route to gitHost", tc.key)
			}
			continue
		}
		last := opened[len(opened)-1]
		if last.Kind != tc.wantKind || last.Scope != tc.wantScope {
			t.Fatalf("ResolveForIssue(%q) opened %+v, want kind=%s scope=%s", tc.key, last, tc.wantKind, tc.wantScope)
		}
	}

	opened = nil
	tr, err := resolver.ResolveForCreate(ctx, "linear", "INFRA")
	if err != nil || tr != linearStub || len(opened) != 1 || opened[0].Scope != "INFRA" {
		t.Fatalf("ResolveForCreate(linear, INFRA) opened %+v, err=%v", opened, err)
	}
	tr, err = resolver.ResolveForCreate(ctx, "github", "")
	if err != nil || tr != gitHost {
		t.Fatalf("ResolveForCreate(github) = %v, %v", tr, err)
	}
	if _, err := resolver.ResolveForIssue(ctx, "UNKNOWN-1", "", ""); !errors.Is(err, ErrUnmatchedIssueScope) || !strings.Contains(err.Error(), "UNKNOWN") {
		t.Fatalf("expected ErrUnmatchedIssueScope for UNKNOWN, got %v", err)
	}

	ambiguousProject := domain.Project{
		IssueTrackers: []domain.IssueTracker{
			{Kind: domain.IssueTrackerLinear, Scope: "SHARED", TokenRef: "sec_lin"},
			{Kind: domain.IssueTrackerJira, Scope: "SHARED", Site: "https://team.atlassian.net", Email: "dev@team.test", TokenRef: "sec_jira"},
		},
	}
	ambiguousResolver := NewProjectIssueResolver(ambiguousProject, gitHost, func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		return linearStub, nil
	})
	if _, err := ambiguousResolver.ResolveForIssue(ctx, "SHARED-9", "", ""); !errors.Is(err, ErrAmbiguousIssueTracker) {
		t.Fatalf("expected ErrAmbiguousIssueTracker for SHARED-9, got %v", err)
	}
}

func TestProjectIssueResolverListIssuesConcurrentFanOut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const sourceDelay = 50 * time.Millisecond
	gitHost := &stubTracker{
		name:      "git",
		listDelay: sourceDelay,
		items: []IssueItem{
			{Host: "github.com", Scope: "org/repo", Key: "42", Title: "GH issue", UpdatedAt: "2026-05-02T10:00:00Z"},
		},
	}
	linearStub := &stubTracker{
		name:      "linear",
		listDelay: sourceDelay,
		items: []IssueItem{
			{Host: "linear.app", Scope: "ENG", Key: "ENG-1", Title: "Eng issue", UpdatedAt: "2026-05-03T10:00:00Z"},
			{Host: "linear.app", Scope: "INFRA", Key: "INFRA-2", Title: "Infra issue", UpdatedAt: "2026-05-01T10:00:00Z"},
		},
	}
	jiraStub := &stubTracker{
		name:      "jira",
		listDelay: sourceDelay,
		items: []IssueItem{
			{Host: "team.atlassian.net", Scope: "WEB", Key: "WEB-7", Title: "Jira issue", UpdatedAt: "2026-05-02T12:00:00Z"},
		},
	}

	var openArrived atomic.Int32
	bothOpened := make(chan struct{})
	open := func(ctx context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		if openArrived.Add(1) == 2 {
			close(bothOpened)
		}
		timer := time.NewTimer(200 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-bothOpened:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errors.New("bindings were not opened concurrently")
		}
		if cfg.Kind == domain.IssueTrackerLinear {
			return linearStub, nil
		}
		return jiraStub, nil
	}

	project := domain.Project{
		ID: "prj_concurrent",
		IssueTrackers: []domain.IssueTracker{
			{Kind: domain.IssueTrackerLinear, Scope: "ENG", AdditionalScopes: []string{"INFRA"}},
			{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
		},
	}
	resolver := NewProjectIssueResolver(project, gitHost, open)

	start := time.Now()
	all, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("ListIssues took %v for three %v sources, expected concurrent execution well under 150ms", elapsed, sourceDelay)
	}
	gotKeys := make([]string, len(all))
	for i, it := range all {
		gotKeys[i] = it.Key
	}
	wantOrder := []string{"ENG-1", "WEB-7", "42", "INFRA-2"}
	if !slices.Equal(gotKeys, wantOrder) {
		t.Fatalf("merged ListIssues order = %v, want %v", gotKeys, wantOrder)
	}
}

func TestProjectIssueResolverListIssuesAllBindingsFailOpenSkipsGitHost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	errFirst := errors.New("first binding open failed")
	errSecond := errors.New("second binding open failed")

	gitHost := &stubTracker{
		name: "git",
		items: []IssueItem{
			{Host: "github.com", Scope: "org/repo", Key: "99", Title: "Should not be queried", UpdatedAt: "2026-05-03T10:00:00Z"},
		},
	}

	open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		if cfg.Kind == domain.IssueTrackerLinear {
			time.Sleep(25 * time.Millisecond)
			return nil, errFirst
		}
		return nil, errSecond
	}

	project := domain.Project{
		ID: "prj_fail_open",
		IssueTrackers: []domain.IssueTracker{
			{Kind: domain.IssueTrackerLinear, Scope: "ENG"},
			{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
		},
	}
	resolver := NewProjectIssueResolver(project, gitHost, open)

	items, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
	if !errors.Is(err, errFirst) {
		t.Fatalf("ListIssues err = %v, want %v", err, errFirst)
	}
	if items != nil {
		t.Fatalf("ListIssues items = %+v, want nil", items)
	}
	if calls := gitHost.callCount(); calls != 0 {
		t.Fatalf("gitHost.ListIssues called %d times, want 0 when all bindings fail to open", calls)
	}
}

func TestProjectIssueResolverListIssuesDeterministicErrorsAndTieBreaking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("stable tie-breaking preserves binding order then git host", func(t *testing.T) {
		t.Parallel()
		const sharedTS = "2026-05-03T10:00:00Z"

		linearStub := &stubTracker{
			name:      "linear",
			listDelay: 30 * time.Millisecond,
			items: []IssueItem{
				{Host: "linear.app", Scope: "ENG", Key: "ENG-1", UpdatedAt: sharedTS},
			},
		}
		jiraStub := &stubTracker{
			name:      "jira",
			listDelay: 15 * time.Millisecond,
			items: []IssueItem{
				{Host: "team.atlassian.net", Scope: "WEB", Key: "WEB-1", UpdatedAt: sharedTS},
			},
		}
		gitHost := &stubTracker{
			name: "git",
			items: []IssueItem{
				{Host: "github.com", Scope: "org/repo", Key: "GH-1", UpdatedAt: sharedTS},
			},
		}

		open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
			if cfg.Kind == domain.IssueTrackerLinear {
				return linearStub, nil
			}
			return jiraStub, nil
		}

		project := domain.Project{
			ID: "prj_ties",
			IssueTrackers: []domain.IssueTracker{
				{Kind: domain.IssueTrackerLinear, Scope: "ENG"},
				{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
			},
		}
		resolver := NewProjectIssueResolver(project, gitHost, open)

		got, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
		if err != nil {
			t.Fatalf("ListIssues: %v", err)
		}
		gotKeys := make([]string, len(got))
		for i, it := range got {
			gotKeys[i] = it.Key
		}
		wantKeys := []string{"ENG-1", "WEB-1", "GH-1"}
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("tie-break order = %v, want %v", gotKeys, wantKeys)
		}
	})

	t.Run("first binding error wins when all bindings fail even if later binding fails faster", func(t *testing.T) {
		t.Parallel()
		errFirst := errors.New("linear list failed")
		errSecond := errors.New("jira list failed")

		linearStub := &stubTracker{
			name:      "linear",
			listDelay: 25 * time.Millisecond,
			listErr:   errFirst,
		}
		jiraStub := &stubTracker{
			name:    "jira",
			listErr: errSecond,
		}
		gitHost := &stubTracker{
			name: "git",
			items: []IssueItem{
				{Host: "github.com", Scope: "org/repo", Key: "GH-1", UpdatedAt: "2026-05-03T10:00:00Z"},
			},
		}

		open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
			if cfg.Kind == domain.IssueTrackerLinear {
				return linearStub, nil
			}
			return jiraStub, nil
		}

		project := domain.Project{
			ID: "prj_list_err",
			IssueTrackers: []domain.IssueTracker{
				{Kind: domain.IssueTrackerLinear, Scope: "ENG"},
				{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
			},
		}
		resolver := NewProjectIssueResolver(project, gitHost, open)

		items, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
		if !errors.Is(err, errFirst) {
			t.Fatalf("ListIssues err = %v, want %v", err, errFirst)
		}
		if items != nil {
			t.Fatalf("ListIssues items = %+v, want nil", items)
		}
	})

	t.Run("partial outage returns healthy binding and git host items", func(t *testing.T) {
		t.Parallel()
		linearStub := &stubTracker{
			name:      "linear",
			listDelay: 25 * time.Millisecond,
			listErr:   errors.New("linear unavailable"),
		}
		jiraStub := &stubTracker{
			name: "jira",
			items: []IssueItem{
				{Host: "team.atlassian.net", Scope: "WEB", Key: "WEB-2", UpdatedAt: "2026-05-03T10:00:00Z"},
			},
		}
		gitHost := &stubTracker{
			name: "git",
			items: []IssueItem{
				{Host: "github.com", Scope: "org/repo", Key: "GH-2", UpdatedAt: "2026-05-02T10:00:00Z"},
			},
		}

		open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
			if cfg.Kind == domain.IssueTrackerLinear {
				return linearStub, nil
			}
			return jiraStub, nil
		}

		project := domain.Project{
			ID: "prj_partial",
			IssueTrackers: []domain.IssueTracker{
				{Kind: domain.IssueTrackerLinear, Scope: "ENG"},
				{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
			},
		}
		resolver := NewProjectIssueResolver(project, gitHost, open)

		got, err := resolver.ListIssues(ctx, "", "open", "", 10, "", "")
		if err != nil {
			t.Fatalf("ListIssues partial outage: %v", err)
		}
		gotKeys := make([]string, len(got))
		for i, it := range got {
			gotKeys[i] = it.Key
		}
		wantKeys := []string{"WEB-2", "GH-2"}
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("partial outage items = %v, want %v", gotKeys, wantKeys)
		}
	})
}

func BenchmarkProjectIssueResolverListIssues(b *testing.B) {
	ctx := b.Context()
	const latency = 10 * time.Millisecond

	gitHost := &stubTracker{
		name:      "git",
		listDelay: latency,
		items: []IssueItem{
			{Host: "github.com", Scope: "org/repo", Key: "42", Title: "GH issue", UpdatedAt: "2026-05-02T10:00:00Z"},
		},
	}
	linearStub := &stubTracker{
		name:      "linear",
		listDelay: latency,
		items: []IssueItem{
			{Host: "linear.app", Scope: "ENG", Key: "ENG-1", Title: "Eng issue", UpdatedAt: "2026-05-03T10:00:00Z"},
		},
	}
	jiraStub := &stubTracker{
		name:      "jira",
		listDelay: latency,
		items: []IssueItem{
			{Host: "team.atlassian.net", Scope: "WEB", Key: "WEB-7", Title: "Jira issue", UpdatedAt: "2026-05-02T12:00:00Z"},
		},
	}

	open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		if cfg.Kind == domain.IssueTrackerLinear {
			return linearStub, nil
		}
		return jiraStub, nil
	}

	project := domain.Project{
		ID: "prj_bench",
		IssueTrackers: []domain.IssueTracker{
			{Kind: domain.IssueTrackerLinear, Scope: "ENG"},
			{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"},
		},
	}
	resolver := NewProjectIssueResolver(project, gitHost, open)

	b.ResetTimer()
	for b.Loop() {
		items, err := resolver.ListIssues(ctx, "", "open", "", 20, "", "")
		if err != nil {
			b.Fatalf("ListIssues: %v", err)
		}
		if len(items) != 3 {
			b.Fatalf("len(items) = %d, want 3", len(items))
		}
	}
}
