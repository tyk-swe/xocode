package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

type totalPages struct {
	total int
	pages []any
}

type fakeForgejo struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
}

func (f *fakeForgejo) record(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	entry := r.Method + " " + r.URL.EscapedPath() + " " + strings.TrimSpace(string(body))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, entry)
	return entry
}

func (f *fakeForgejo) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func newFakeForgejo(t *testing.T) *fakeForgejo {
	t.Helper()
	f := &fakeForgejo{}
	var routes map[string]any
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := f.record(r)
		user, password, basic := r.BasicAuth()
		if r.Header.Get("Authorization") != "token fj-token" && !(basic && user == "ana" && password == "fj-password") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reply, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected Forgejo request %s", entry)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if byQuery, isFunc := reply.(func(url.Values) any); isFunc {
			reply = byQuery(r.URL.Query())
		}
		if paged, isPaged := reply.(totalPages); isPaged {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			w.Header().Set("X-Total-Count", strconv.Itoa(paged.total))
			reply = []any{}
			if page >= 1 && page <= len(paged.pages) {
				reply = paged.pages[page-1]
			}
		}
		if text, isText := reply.(string); isText {
			_, _ = io.WriteString(w, text)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(f.Close)
	repo := "/api/v1/repos/team/web"
	branch := func(ref string, owner string) map[string]any {
		return map[string]any{"ref": ref, "label": ref, "sha": fakeHeadSHA, "repo": map[string]any{"full_name": owner + "/web"}}
	}
	pr := func(number int, title string, draft bool) map[string]any {
		return map[string]any{
			"number": number, "html_url": f.URL + "/team/web/pulls/" + strconv.Itoa(number), "title": title, "body": "Adds search",
			"state": "open", "draft": draft, "merged": false, "mergeable": false, "user": map[string]any{"login": "ana"},
			"head": branch("search", "team"), "base": branch("main", "team"), "labels": []map[string]any{{"id": 4, "name": "bug"}},
		}
	}
	routes = map[string]any{
		"GET " + repo + "/pulls": func(q url.Values) any {
			if q.Get("state") == "closed" {
				return totalPages{total: 3, pages: []any{[]any{
					map[string]any{"number": 5, "state": "closed", "merged": true,
						"head": map[string]any{"ref": "refs/pull/5/head", "label": "old-search", "repo": map[string]any{"full_name": "team/web"}}},
					map[string]any{"number": 4, "state": "closed", "merged": false, "head": branch("abandoned", "team")},
					nil,
				}}}
			}
			return totalPages{total: 3, pages: []any{
				[]map[string]any{{"number": 6, "state": "open", "head": branch("search", "fork")}, {"number": 9, "state": "open", "head": branch("docs", "team")}},
				[]map[string]any{pr(7, "WIP: Add search", true)},
			}}
		},
		"GET " + repo + "/pulls/7": pr(7, "WIP: Add search", true),
		"GET " + repo + "/commits/" + fakeHeadSHA + "/status": totalPages{total: 4, pages: []any{
			map[string]any{"statuses": []map[string]any{
				{"context": "unit", "status": "success"},
				{"context": "lint", "status": "failure", "target_url": "https://ci.example/lint/1"},
				{"context": "deploy", "status": "pending"},
			}},
			map[string]any{"statuses": []map[string]any{{"context": "e2e", "status": "warning", "target_url": "/team/web/actions/runs/3/jobs/0"}}},
		}},
		"GET " + repo + "/pulls/7/reviews": totalPages{total: 4, pages: []any{[]map[string]any{
			{"id": 11, "state": "REQUEST_CHANGES", "body": "Needs tests", "comments_count": 3, "user": map[string]any{"login": "bo"}, "submitted_at": "2026-01-02T10:00:00Z"},
			{"id": 12, "state": "REQUEST_CHANGES", "dismissed": true, "user": map[string]any{"login": "dee"}},
			{"id": 13, "state": "APPROVED", "user": map[string]any{"login": "bo"}},
			{"id": 14, "state": "PENDING", "comments_count": 1, "user": map[string]any{"login": "ana"}},
		}}},
		"GET " + repo + "/pulls/7/reviews/11/comments": []map[string]any{
			{"id": 21, "path": "search.go", "position": 12, "body": "Rename this", "user": map[string]any{"login": "bo"}},
			{"id": 22, "path": "search.go", "position": 12, "body": "Renamed", "user": map[string]any{"login": "ana"}},
			{"id": 23, "path": "search.go", "original_position": 3, "body": "Why remove this?", "resolver": map[string]any{"login": "ana"}},
		},
		"GET " + repo + "/pulls/7/reviews/11/comments/21": map[string]any{"id": 21, "path": "search.go", "position": 12, "original_position": 0},
		"POST " + repo + "/pulls/7/reviews/11/comments":   map[string]any{"id": 24},
		"GET " + repo + "/issues/7/comments": totalPages{total: 2, pages: []any{
			[]map[string]any{{"id": 31, "body": "Looks close", "user": map[string]any{"login": "bo"}, "created_at": "2026-01-01T09:00:00Z"}},
			[]map[string]any{{"id": 32, "body": "Rebased", "user": map[string]any{"login": "ana"}, "created_at": "2026-01-03T09:00:00Z"}},
		}},
		"GET " + repo + "/pulls/7.diff":         "diff --git a/search.go b/search.go\n",
		"PATCH " + repo + "/pulls/7":            pr(7, "Add search", false),
		"POST " + repo + "/pulls/7/merge":       "",
		"GET " + repo:                           map[string]any{"default_branch": "trunk", "default_merge_style": "rebase"},
		"POST " + repo + "/pulls":               pr(8, "WIP: Add search", true),
		"POST " + repo + "/issues/8/labels":     []map[string]any{{"name": "search"}},
		"DELETE " + repo + "/issues/7/labels/4": "",
		"GET " + repo + "/issues": func(q url.Values) any {
			rows := []map[string]any{{"number": 2, "title": "Search is slow", "state": "open", "labels": []map[string]any{{"name": "bug"}}}}
			if q.Get("type") != "issues" {
				rows = append(rows, map[string]any{"number": 7, "title": "WIP: Add search", "state": "open", "pull_request": map[string]any{"draft": true}})
			}
			return totalPages{total: len(rows), pages: []any{rows}}
		},
	}
	return f
}

func TestForgejoPullRequestsAndIssuesWorkThroughItsAPI(t *testing.T) {
	t.Parallel()
	forgejo := newFakeForgejo(t)
	remote := Remote{Kind: KindForgejo, Host: strings.TrimPrefix(forgejo.URL, "http://"), Repository: "team/web", WebURL: forgejo.URL}
	var client Client = newForgejoClient(forgejo.Client(), remote, Credential{Secret: "fj-token"})
	ctx := context.Background()
	origin := t.TempDir()
	repo := repoWithOrigin(t, origin)
	for _, args := range [][]string{{"init", "-q", "--bare", origin}, {"-C", repo, "commit", "-q", "--allow-empty", "-m", "init"}, {"-C", repo, "checkout", "-q", "-b", "search"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=xocode-test", "GIT_AUTHOR_EMAIL=test@xocode.local", "GIT_COMMITTER_NAME=xocode-test", "GIT_COMMITTER_EMAIL=test@xocode.local")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	pr, err := client.ReadPR(ctx, repo, PullRequestIdentity{}, []string{"comments", "threads", "diff"})
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if pr.Number != 7 || pr.URL != forgejo.URL+"/team/web/pulls/7" || pr.State != domain.PullRequestStateOpen || !pr.IsDraft ||
		pr.Mergeability != "unknown" || pr.ReviewDecision != "APPROVED" || pr.ReviewCount != 3 || pr.CommentCount != 5 || pr.DiffPatch == "" {
		t.Fatalf("pull request read as %+v", pr)
	}
	if pr.ChecksPassed != 2 || pr.ChecksPending != 1 || !slices.Equal(pr.ChecksFailed, []string{"lint"}) {
		t.Fatalf("checks read as passed=%d pending=%d failed=%v", pr.ChecksPassed, pr.ChecksPending, pr.ChecksFailed)
	}
	if e2e := pr.CheckRuns[3]; e2e.Conclusion != "neutral" || e2e.URL != forgejo.URL+"/team/web/actions/runs/3/jobs/0" {
		t.Fatalf("a warning status with a relative link read as %+v", e2e)
	}
	if pr.UnresolvedThreads != 1 || len(pr.ReviewThreads) != 2 || pr.ReviewThreads[0].ID != "11/21" || len(pr.ReviewThreads[0].Comments) != 2 ||
		*pr.ReviewThreads[0].Line != 12 || !pr.ReviewThreads[1].IsResolved || *pr.ReviewThreads[1].Line != 3 {
		t.Fatalf("review threads read as %+v", pr.ReviewThreads)
	}
	if len(pr.Comments) != 3 || pr.Comments[0].Body != "Looks close" || pr.Comments[1].ReviewState != "CHANGES_REQUESTED" || pr.Comments[2].Body != "Rebased" {
		t.Fatalf("conversation read as %+v", pr.Comments)
	}

	batch, err := client.ReadPRs(ctx, repo, PullRequestBatch{HeadBranches: []string{"search"}})
	if err != nil || len(batch) != 1 || batch[0].Number != 7 {
		t.Fatalf("ReadPRs of the branch this repository and a fork both use = %+v, %v", batch, err)
	}

	merged, err := client.ListPRs(ctx, repo, "merged", "", 10)
	if err != nil || len(merged) != 1 || merged[0].Number != 5 || merged[0].HeadBranch != "old-search" {
		t.Fatalf("merged pull requests listed as %+v, %v", merged, err)
	}
	closed, err := client.ListPRs(ctx, repo, "closed", "", 10)
	if err != nil || len(closed) != 1 || closed[0].Number != 4 {
		t.Fatalf("closed pull requests listed as %+v, %v", closed, err)
	}

	id, created, err := client.CreatePR(ctx, CreatePRInput{Cwd: repo, Title: "Add search", Body: "Adds search", Draft: true, Labels: []string{"search", "speed"}})
	if err == nil || !strings.Contains(err.Error(), "no label named speed") || !created || id.Number != 8 {
		t.Fatalf("CreatePR with a label the repository lacks = %+v, %v, %v", id, created, err)
	}
	if out, err := exec.Command("git", "-C", origin, "rev-parse", "--verify", "refs/heads/search").CombinedOutput(); err != nil {
		t.Fatalf("CreatePR did not push the branch: %s", out)
	}
	if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Ready: new(true), RemoveLabels: []string{"bug", "search"}}); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if replied, _, err := client.RespondPR(ctx, repo, PullRequestIdentity{Number: 7}, pr.ReviewThreads[0].ID, "Done", nil); err != nil || !replied {
		t.Fatalf("RespondPR to a thread = %v, %v", replied, err)
	}
	stale := strings.Repeat("0", len(fakeHeadSHA))
	if _, _, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, ExpectedHeadSHA: stale, Method: "squash", Auto: true}); err == nil {
		t.Fatal("a merge was scheduled for a head the caller had not seen")
	}
	_, state, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, ExpectedHeadSHA: fakeHeadSHA, Method: "squash", Auto: true})
	if err != nil || *state != domain.PullRequestStateOpen {
		t.Fatalf("scheduling a merge = %v, %v", state, err)
	}
	if _, _, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}}); err != nil {
		t.Fatalf("MergePR with the repository's merge style: %v", err)
	}
	issues, err := client.ListIssues(ctx, repo, "open", "", 10)
	if err != nil || len(issues) != 1 || issues[0].Key != "2" || !slices.Equal(issues[0].Labels, []string{"bug"}) {
		t.Fatalf("ListIssues = %+v, %v", issues, err)
	}
	password := newForgejoClient(forgejo.Client(), remote, Credential{Username: "ana", Secret: "fj-password"})
	if _, err := password.ListIssues(ctx, repo, "open", "", 10); err != nil {
		t.Fatalf("a username and password from git's credential helper were refused: %v", err)
	}

	before := len(forgejo.recorded())
	for name, err := range map[string]error{
		"CILogs":  func() error { _, err := client.CILogs(ctx, repo, PullRequestIdentity{Number: 7}, "", 50); return err }(),
		"CIRerun": func() error { _, err := client.CIRerun(ctx, repo, PullRequestIdentity{Number: 7}, ""); return err }(),
		"resolving thread": func() error {
			_, _, err := client.RespondPR(ctx, repo, PullRequestIdentity{Number: 7}, "11/21", "Done", new(true))
			return err
		}(),
		"multi-line review": func() error {
			_, err := client.ReviewPR(ctx, ReviewPRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Comments: []ReviewLineComment{{Path: "search.go", StartLine: 4, Line: 9, Body: "Split this"}}})
			return err
		}(),
		"internal comment": func() error { _, err := client.CommentIssue(ctx, repo, "2", "Reproduced", true); return err }(),
		"searching PRs":    func() error { _, err := client.ListPRs(ctx, repo, "open", "search", 10); return err }(),
	} {
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s returned %v, want ErrUnsupported", name, err)
		}
	}
	if after := forgejo.recorded(); len(after) != before {
		t.Errorf("an unsupported operation reached Forgejo:\n%s", strings.Join(after[before:], "\n"))
	}

	calls := strings.Join(forgejo.recorded(), "\n")
	for _, want := range []string{
		`POST /api/v1/repos/team/web/pulls {"base":"trunk","body":"Adds search","head":"search","title":"WIP: Add search"}`,
		`POST /api/v1/repos/team/web/issues/8/labels {"labels":["search","speed"]}`,
		`PATCH /api/v1/repos/team/web/pulls/7 {"title":"Add search"}`,
		`DELETE /api/v1/repos/team/web/issues/7/labels/4 `,
		`POST /api/v1/repos/team/web/pulls/7/reviews/11/comments {"body":"Done","new_position":12,"old_position":0,"path":"search.go"}`,
		`POST /api/v1/repos/team/web/pulls/7/merge {"Do":"squash","head_commit_id":"` + fakeHeadSHA + `","merge_when_checks_succeed":true}`,
		`POST /api/v1/repos/team/web/pulls/7/merge {"Do":"rebase"}`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("Forgejo never received %s, got:\n%s", want, calls)
		}
	}
}
