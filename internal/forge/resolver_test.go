package forge

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

type stubTracker struct {
	name    string
	items   []IssueItem
	calls   []string
	listErr error
}

func (s *stubTracker) ListIssues(_ context.Context, _, state, query string, _ int) ([]IssueItem, error) {
	s.calls = append(s.calls, "ListIssues:"+state+":"+query)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return slices.Clone(s.items), nil
}

func (s *stubTracker) ReadIssue(_ context.Context, _, keyOrURL string) (IssueItem, error) {
	s.calls = append(s.calls, "ReadIssue:"+keyOrURL)
	return IssueItem{Key: keyOrURL, Scope: s.name, Title: s.name + " " + keyOrURL}, nil
}

func (s *stubTracker) CreateIssue(_ context.Context, _, title, body string, labels, assignees []string) (IssueItem, error) {
	s.calls = append(s.calls, "CreateIssue:"+title)
	return IssueItem{Key: s.name + "-1", Scope: s.name, Title: title, Body: body, Labels: labels, Assignees: assignees}, nil
}

func (s *stubTracker) UpdateIssue(_ context.Context, _, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	s.calls = append(s.calls, "UpdateIssue:"+keyOrURL)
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
	s.calls = append(s.calls, "CommentIssue:"+keyOrURL)
	return IssueItem{Key: keyOrURL, Scope: s.name}, nil
}

func (s *stubTracker) SetIssueState(_ context.Context, _, keyOrURL, state string) (IssueItem, error) {
	s.calls = append(s.calls, "SetIssueState:"+keyOrURL+":"+state)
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

	var opened []domain.IssueTracker
	open := func(_ context.Context, cfg domain.IssueTracker) (IssueTracker, error) {
		opened = append(opened, cfg)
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
	if _, err := resolver.ResolveForIssue(ctx, "UNKNOWN-1", "", ""); err == nil || !strings.Contains(err.Error(), "UNKNOWN") {
		t.Fatalf("expected unknown scope error, got %v", err)
	}
}
