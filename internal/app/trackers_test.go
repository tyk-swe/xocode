package app_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type trackerRoundTripper func(*http.Request) (*http.Response, error)

func (f trackerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeMultiTrackerTransport(r *http.Request) (*http.Response, error) {
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}
	switch {
	case r.URL.Host == "api.linear.app":
		return reply(http.StatusOK, `{"data":{"teams":{"nodes":[{"id":"team-1","labels":{"nodes":[]},"members":{"nodes":[]}}]},"issueLabels":{"nodes":[]}}}`)
	case strings.HasSuffix(r.URL.Host, ".atlassian.net"):
		if r.URL.Path == "/rest/api/3/myself" {
			return reply(http.StatusOK, `{"accountId":"acc-1","displayName":"Dev"}`)
		}
		if key, ok := strings.CutPrefix(r.URL.Path, "/rest/api/3/project/"); ok {
			return reply(http.StatusOK, fmt.Sprintf(`{"id":"10001","key":%q,"name":"Project"}`, key))
		}
		return reply(http.StatusOK, `{}`)
	default:
		return reply(http.StatusNotFound, `{"error":"unexpected host"}`)
	}
}

func secretsContaining(t *testing.T, homeDir, needle string) []string {
	t.Helper()
	var matches []string
	err := filepath.WalkDir(filepath.Join(homeDir, config.SecretsDirName), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), needle) {
			matches = append(matches, filepath.Base(path))
		}
		return err
	})
	check.NoError(t, err)
	return matches
}

func TestRemoveIssueTrackerRemovesOnlyTargetedBindingOrScopeAndOrphanedTokens(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	application, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithHTTPClient(&http.Client{Transport: trackerRoundTripper(fakeMultiTrackerTransport)}))
	check.NoError(t, err, "open app")
	defer func() { _ = application.Close(ctx) }()

	proj, _, err := application.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	linear, err := forge.LinearTracker("ENG")
	check.NoError(t, err)
	linear, err = forge.WithAdditionalScopes(linear, []string{"INFRA"})
	check.NoError(t, err)

	jiraA, err := forge.JiraTracker("site-a.atlassian.net", "WEB", "dev@site-a.test")
	check.NoError(t, err)
	jiraA, err = forge.WithAdditionalScopes(jiraA, []string{"OPS"})
	check.NoError(t, err)

	jiraB, err := forge.JiraTracker("site-b.atlassian.net", "CORE", "dev@site-b.test")
	check.NoError(t, err)

	proj, err = application.SetIssueTracker(ctx, proj, linear, "tok-linear-1")
	check.NoError(t, err, "set linear")
	proj, err = application.SetIssueTracker(ctx, proj, jiraA, "tok-jira-a")
	check.NoError(t, err, "set jira A")
	proj, err = application.SetIssueTracker(ctx, proj, jiraB, "tok-jira-b")
	check.NoError(t, err, "set jira B")

	if _, err := application.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{Kind: domain.IssueTrackerJira}); err == nil {
		t.Fatal("expected error when removing jira without --site while two jira sites exist")
	}

	proj, err = application.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{Kind: domain.IssueTrackerJira, Site: "site-a.atlassian.net"})
	check.NoError(t, err, "remove jira site A")
	if got := len(proj.EffectiveIssueTrackers()); got != 2 {
		t.Fatalf("expected 2 remaining trackers, got %d: %+v", got, proj.EffectiveIssueTrackers())
	}
	if held := secretsContaining(t, homeDir, "tok-jira-a"); len(held) != 0 {
		t.Fatalf("removed Jira site A token still stored: %v", held)
	}
	if held := secretsContaining(t, homeDir, "tok-linear-1"); len(held) != 1 {
		t.Fatalf("Linear token should be preserved, got %v", held)
	}
	if held := secretsContaining(t, homeDir, "tok-jira-b"); len(held) != 1 {
		t.Fatalf("Jira site B token should be preserved, got %v", held)
	}

	proj, err = application.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{Kind: domain.IssueTrackerLinear, Scope: "ENG"})
	check.NoError(t, err, "remove primary scope ENG from linear")
	trackers := proj.EffectiveIssueTrackers()
	if len(trackers) != 2 || !slices.Equal(trackers[0].Scopes(), []string{"INFRA"}) {
		t.Fatalf("expected linear binding promoted to INFRA, got %+v", trackers)
	}
	if proj.IssueTracker == nil || proj.IssueTracker.Scope != "INFRA" {
		t.Fatalf("expected p.IssueTracker synchronized to INFRA, got %+v", proj.IssueTracker)
	}
	if held := secretsContaining(t, homeDir, "tok-linear-1"); len(held) != 1 {
		t.Fatalf("Linear token should remain when scopes still exist, got %v", held)
	}

	proj, err = application.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{Kind: domain.IssueTrackerLinear, Scope: "INFRA"})
	check.NoError(t, err, "remove last scope INFRA from linear")
	trackers = proj.EffectiveIssueTrackers()
	if len(trackers) != 1 || trackers[0].Kind != domain.IssueTrackerJira || trackers[0].Site != "https://site-b.atlassian.net" {
		t.Fatalf("expected only Jira site B remaining, got %+v", trackers)
	}
	if proj.IssueTracker == nil || proj.IssueTracker.Site != "https://site-b.atlassian.net" {
		t.Fatalf("expected p.IssueTracker synchronized to Jira site B, got %+v", proj.IssueTracker)
	}
	if held := secretsContaining(t, homeDir, "tok-linear-1"); len(held) != 0 {
		t.Fatalf("Linear token should be deleted after last scope removed, got %v", held)
	}

	proj, err = application.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{Kind: domain.IssueTrackerJira})
	check.NoError(t, err, "remove last remaining jira binding")
	if proj.HasIssueTrackers() || proj.IssueTracker != nil || len(proj.IssueTrackers) != 0 {
		t.Fatalf("expected all trackers cleared, got %+v", proj)
	}
	if held := secretsContaining(t, homeDir, "tok-jira-b"); len(held) != 0 {
		t.Fatalf("Jira site B token should be deleted, got %v", held)
	}
}
