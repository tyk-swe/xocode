package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const fakeHeadSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

type pages [][]map[string]any

type requestLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *requestLog) append(entry string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, entry)
	return entry
}

func (l *requestLog) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

type fakeGitLab struct {
	*httptest.Server
	requestLog
}

func (f *fakeGitLab) record(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	entry := r.Method + " " + r.URL.EscapedPath() + " " + strings.TrimSpace(string(body))
	return f.append(entry)
}

func newFakeGitLab(t *testing.T) *fakeGitLab {
	t.Helper()
	f := &fakeGitLab{}
	var routes map[string]any
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/version" {
			w.Header().Set("X-Gitlab-Meta", `{"version":"1"}`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		entry := f.record(r)
		if r.Header.Get("Authorization") != "Bearer glpat-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reply, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected GitLab request %s", entry)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if text, isText := reply.(string); isText {
			_, _ = io.WriteString(w, text)
			return
		}
		if paged, isPaged := reply.(pages); isPaged {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < len(paged) {
				w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
			}
			reply = paged[page-1]
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(f.Close)
	project := "/api/v4/projects/team%2Fapps%2Fweb"
	mr := func(state string) map[string]any {
		return map[string]any{
			"iid": 7, "web_url": f.URL + "/team/apps/web/-/merge_requests/7", "title": "Draft: Add search", "description": "Adds search",
			"state": state, "draft": true, "author": map[string]any{"username": "ana"}, "source_branch": "search", "target_branch": "main",
			"sha": fakeHeadSHA, "detailed_merge_status": "conflict", "has_conflicts": true, "user_notes_count": 3,
			"head_pipeline": map[string]any{"id": 90, "project_id": 13},
		}
	}
	routes = map[string]any{
		"GET " + project + "/merge_requests/7": mr("opened"),
		"GET " + project + "/merge_requests": []map[string]any{
			{"iid": 8, "project_id": 1, "source_project_id": 2},
			{"iid": 7, "project_id": 1, "source_project_id": 1},
		},
		"GET /api/v4/projects/13/pipelines/90/jobs": pages{
			{
				{"id": 31, "name": "unit", "status": "success"},
				{"id": 33, "name": "flaky", "status": "failed", "allow_failure": true, "pipeline": map[string]any{"project_id": 13}},
				{"id": 34, "name": "deploy", "status": "running"},
				{"id": 36, "name": "release", "status": "manual"},
			},
			{
				{"id": 32, "name": "lint", "status": "failed", "web_url": f.URL + "/fork/web/-/jobs/32", "pipeline": map[string]any{"project_id": 13}},
			},
		},
		"GET /api/v4/projects/13/pipelines/90/bridges": pages{{
			{"id": 37, "name": "downstream", "status": "failed", "pipeline": map[string]any{"project_id": 13},
				"downstream_pipeline": map[string]any{"web_url": f.URL + "/team/deploy/-/pipelines/91"}},
		}},
		"GET " + project + "/merge_requests/7/approvals": map[string]any{"approved": false, "approved_by": []any{}},
		"GET " + project + "/merge_requests/7/reviewers": []map[string]any{{"state": "requested_changes"}},
		"GET " + project + "/merge_requests/7/discussions": []map[string]any{
			{"id": "d1", "notes": []map[string]any{{"id": 1, "body": "Rename this", "resolvable": true, "resolved": false, "author": map[string]any{"username": "bo"},
				"position": map[string]any{"new_path": "search.go", "new_line": 12}}}},
			{"id": "d2", "notes": []map[string]any{{"id": 2, "body": "Looks close", "author": map[string]any{"username": "bo"}}}},
			{"id": "d3", "notes": []map[string]any{{"id": 3, "body": "added 1 commit", "system": true}}},
		},
		"PUT " + project + "/merge_requests/7/merge":  mr("merged"),
		"PUT " + project + "/merge_requests/7":        mr("opened"),
		"GET /api/v4/projects/13/jobs/32/trace":       "step 1\nstep 2\nlint failed: unused variable\n",
		"POST /api/v4/projects/13/jobs/32/retry":      map[string]any{"id": 35},
		"GET " + project:                              map[string]any{"permissions": map[string]any{"group_access": map[string]any{"access_level": 10}}},
		"POST /api/graphql":                           map[string]any{"data": map[string]any{"mergeRequestRequestChanges": map[string]any{"errors": []string{}}}},
		"POST " + project + "/merge_requests/7/notes": map[string]any{"id": 9},
	}
	return f
}

func repoWithOrigin(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", origin}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func gitLabToken(context.Context, string, Remote) (Credential, error) {
	return Credential{Username: "oauth2", Secret: "glpat-test"}, nil
}

func TestSelfHostedGitLabMergeRequestsWorkThroughItsAPI(t *testing.T) {
	t.Parallel()
	gitlab := newFakeGitLab(t)
	repo := repoWithOrigin(t, gitlab.URL+"/team/apps/web.git")
	router := NewRouter(&GitHubClient{Binary: "gh-is-not-used"}, gitlab.Client(), gitLabToken)
	ctx := context.Background()

	if !router.Available(ctx, repo) {
		t.Fatal("a self-hosted GitLab remote was not offered PR tools")
	}
	pr, err := router.ReadPR(ctx, repo, PullRequestIdentity{}, []string{"threads", "comments"})
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if pr.URL != gitlab.URL+"/team/apps/web/-/merge_requests/7" || pr.Repository != "team/apps/web" || pr.State != domain.PullRequestStateOpen ||
		!pr.IsDraft || pr.HeadSHA != fakeHeadSHA || pr.Mergeability != "conflicting" || pr.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("merge request read as %+v", pr)
	}
	if pr.ChecksPassed != 2 || pr.ChecksPending != 2 || !slices.Equal(pr.ChecksFailed, []string{"lint", "downstream"}) {
		t.Fatalf("checks read as passed=%d pending=%d failed=%v", pr.ChecksPassed, pr.ChecksPending, pr.ChecksFailed)
	}
	if pr.UnresolvedThreads != 1 || len(pr.ReviewThreads) != 1 || pr.ReviewThreads[0].Path != "search.go" || *pr.ReviewThreads[0].Line != 12 ||
		len(pr.Comments) != 1 || pr.Comments[0].Body != "Looks close" {
		t.Fatalf("discussions read as threads %+v comments %+v", pr.ReviewThreads, pr.Comments)
	}

	prs, err := router.ReadPRs(ctx, repo, PullRequestBatch{Numbers: []int{7}, HeadBranches: []string{"search"}})
	if err != nil || len(prs) != 1 || prs[0].Number != 7 || prs[0].State != domain.PullRequestStateOpen || !slices.Equal(prs[0].ChecksFailed, []string{"lint", "downstream"}) {
		t.Fatalf("ReadPRs of #7 and the branch it and a fork's !8 come from = %+v, %v", prs, err)
	}
	linked := PullRequestIdentity{Host: pr.Host, Repository: pr.Repository, URL: pr.URL}
	configuredRouter := NewRouter(&GitHubClient{Binary: "gh-is-not-used"}, gitlab.Client(), gitLabToken, WithTrustedOrigins(gitlab.URL))
	if prs, err := configuredRouter.ReadPRs(ctx, "", PullRequestBatch{PullRequestIdentity: linked, Numbers: []int{7}}); err != nil || len(prs) != 1 {
		t.Fatalf("ReadPRs of a linked merge request on a configured plain http host, away from any checkout = %+v, %v", prs, err)
	}

	logs, err := router.CILogs(ctx, repo, PullRequestIdentity{URL: pr.URL}, "", 1)
	if err != nil || len(logs) != 2 || logs[0].Name != "lint" || *logs[0].Log != "lint failed: unused variable" || !logs[0].Truncated ||
		logs[1].Name != "downstream" || logs[1].Log != nil || !strings.Contains(*logs[1].Detail, "/team/deploy/-/pipelines/91") {
		t.Fatalf("CILogs = %+v, %v", logs, err)
	}
	reruns, err := router.CIRerun(ctx, repo, PullRequestIdentity{URL: pr.URL}, "lint")
	if err != nil || len(reruns) != 1 || reruns[0].Name != "lint" || !reruns[0].Rerun {
		t.Fatalf("CIRerun = %+v, %v", reruns, err)
	}
	if _, err := router.ReviewPR(ctx, ReviewPRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, Verdict: "request_changes", Body: "Needs tests"}); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	if _, err := router.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, Title: new("Add fuzzy search")}); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if _, err := router.CommentIssue(ctx, repo, "5", "Reproduced", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an internal note from a login GitLab would post publicly returned %v, want ErrUnsupported", err)
	}
	_, state, err := router.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, ExpectedHeadSHA: fakeHeadSHA, Method: "squash"})
	if err != nil || *state != domain.PullRequestStateMerged {
		t.Fatalf("MergePR = %v, %v", state, err)
	}
	if _, _, err := router.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, ExpectedHeadSHA: fakeHeadSHA}); err != nil {
		t.Fatalf("MergePR with the merge request's own squash setting: %v", err)
	}
	if _, _, err := router.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, Method: "rebase"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a rebase merge on GitLab returned %v, want ErrUnsupported", err)
	}
	multiLine := []ReviewLineComment{{Path: "search.go", Line: 3, Body: "ok"}, {Path: "search.go", StartLine: 4, Line: 9, Body: "Split this"}}
	if _, err := router.ReviewPR(ctx, ReviewPRInput{Cwd: repo, Target: PullRequestIdentity{URL: pr.URL}, Verdict: "comment", Comments: multiLine}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a multi-line review comment returned %v, want ErrUnsupported", err)
	}

	calls := strings.Join(gitlab.recorded(), "\n")
	for _, want := range []string{
		`POST /api/v4/projects/13/jobs/32/retry`,
		`PUT /api/v4/projects/team%2Fapps%2Fweb/merge_requests/7 {"title":"Draft: Add fuzzy search"}`,
		`POST /api/v4/projects/team%2Fapps%2Fweb/merge_requests/7/notes {"body":"Needs tests"}`,
		`"variables":{"iid":"7","path":"team/apps/web"}`,
		`PUT /api/v4/projects/team%2Fapps%2Fweb/merge_requests/7/merge {"sha":"` + fakeHeadSHA + `","squash":true}`,
		`PUT /api/v4/projects/team%2Fapps%2Fweb/merge_requests/7/merge {"sha":"` + fakeHeadSHA + `"}`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("GitLab never received %s, got:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "jobs/33/retry") {
		t.Errorf("an allowed-to-fail job was rerun:\n%s", calls)
	}
	if strings.Contains(calls, "/discussions {") {
		t.Errorf("part of a review GitLab cannot post was sent:\n%s", calls)
	}
	if strings.Contains(calls, "issues/5/notes") {
		t.Errorf("an internal note was sent where GitLab would make it public:\n%s", calls)
	}
}

func TestGitLabReadIssueReportsSupportsInternalNotesCapability(t *testing.T) {
	t.Parallel()
	var accessLevel atomic.Int32
	accessLevel.Store(10)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.EscapedPath() {
		case "/api/v4/version":
			w.Header().Set("X-Gitlab-Meta", `{"version":"1"}`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/v4/projects/team%2Fapps%2Fweb/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":         5,
				"web_url":     srv.URL + "/team/apps/web/-/issues/5",
				"title":       "Check internal note capability",
				"description": "Body",
				"state":       "opened",
				"labels":      []string{"bug"},
				"assignees":   []map[string]any{},
				"updated_at":  "2026-01-02T03:04:05Z",
			})
		case "/api/v4/projects/team%2Fapps%2Fweb":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"permissions": map[string]any{
					"project_access": map[string]any{"access_level": accessLevel.Load()},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	repo := repoWithOrigin(t, srv.URL+"/team/apps/web.git")
	router := NewRouter(&GitHubClient{Binary: "gh-is-not-used"}, srv.Client(), gitLabToken)
	ctx := context.Background()

	guestIssue, err := router.ReadIssue(ctx, repo, "5")
	if err != nil {
		t.Fatalf("ReadIssue (guest): %v", err)
	}
	if guestIssue.SupportsInternalNotes {
		t.Fatalf("expected SupportsInternalNotes=false for access_level 10, got true")
	}
	raw, err := json.Marshal(guestIssue)
	if err != nil {
		t.Fatalf("marshal IssueItem: %v", err)
	}
	if strings.Contains(string(raw), "supportsInternalNotes") {
		t.Fatalf("expected supportsInternalNotes omitted when false, got %s", raw)
	}

	accessLevel.Store(15)
	plannerIssue, err := router.ReadIssue(ctx, repo, "5")
	if err != nil {
		t.Fatalf("ReadIssue (planner): %v", err)
	}
	if !plannerIssue.SupportsInternalNotes {
		t.Fatalf("expected SupportsInternalNotes=true for access_level 15, got false")
	}
}

type stubGitHub struct {
	Client
	read    []PullRequestIdentity
	batches []PullRequestBatch
}

func (s *stubGitHub) ReadPRs(_ context.Context, _ string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	s.batches = append(s.batches, batch)
	return nil, nil
}

func (s *stubGitHub) Available(context.Context, string) bool { return true }

func (s *stubGitHub) ReadPR(_ context.Context, _ string, target PullRequestIdentity, _ []string) (PullRequestReadResult, error) {
	s.read = append(s.read, target)
	return PullRequestReadResult{PullRequestIdentity: target}, nil
}

func TestRemotesThatAreNotGitLabStayOnTheirOwnHost(t *testing.T) {
	t.Parallel()
	unknown := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unknown.Close)
	github := &stubGitHub{}
	router := NewRouter(github, unknown.Client(), func(context.Context, string, Remote) (Credential, error) {
		return Credential{}, ErrNoCredential
	})
	ctx := context.Background()

	for _, origin := range []string{"git@github.com:tyk-swe/xocode.git", unknown.URL + "/corp/app.git"} {
		if _, err := router.ReadPR(ctx, repoWithOrigin(t, origin), PullRequestIdentity{Number: 3}, nil); err != nil {
			t.Fatalf("ReadPR on %s: %v", origin, err)
		}
	}
	if len(github.read) != 2 {
		t.Fatalf("GitHub and GitHub Enterprise remotes did not reach gh: %+v", github.read)
	}
	if _, err := router.ReadPR(ctx, repoWithOrigin(t, unknown.URL+"/corp/app.git"), PullRequestIdentity{Repository: "team/other", Number: 7}, nil); err != nil {
		t.Fatalf("ReadPR of another repository: %v", err)
	}
	if got := github.read[2].URL; got != "https://"+strings.TrimPrefix(unknown.URL, "http://")+"/team/other/pull/7" {
		t.Fatalf("a pull request named by repository reached gh as %q, which acts on the checkout's own repository", got)
	}
	if _, err := router.ReadPRs(ctx, repoWithOrigin(t, unknown.URL+"/corp/app.git"), PullRequestBatch{HeadBranches: []string{"feature"}}); err != nil {
		t.Fatalf("ReadPRs by branch: %v", err)
	}
	if got := github.batches; len(got) != 1 || got[0].Host != strings.TrimPrefix(unknown.URL, "http://") || got[0].Repository != "corp/app" {
		t.Fatalf("a branch lookup did not ask the checkout's own host and repository: %+v", got)
	}
	_, err := router.ReadPR(ctx, repoWithOrigin(t, "git@github.com:team/app.git"), PullRequestIdentity{Host: "gitlab.com", Repository: "team/app", Number: 3}, nil)
	if err == nil || !strings.Contains(err.Error(), "no GitLab credentials for gitlab.com") {
		t.Fatalf("a merge request on a host the caller named was not sent to that host: %v", err)
	}

	_, err = router.ReadPR(ctx, repoWithOrigin(t, "git@gitlab.com:team/app.git"), PullRequestIdentity{Number: 3}, nil)
	if err == nil || !strings.Contains(err.Error(), "no GitLab credentials for gitlab.com") {
		t.Fatalf("a GitLab remote without a stored login returned %v", err)
	}
	workItem := unknown.URL + "/DefaultCollection/project/_workitems/edit/12"
	azureRepo := repoWithOrigin(t, unknown.URL+"/DefaultCollection/project/_git/app")
	if _, err := router.ReadIssue(ctx, azureRepo, workItem); err == nil || !strings.Contains(err.Error(), "no Azure DevOps credentials") {
		t.Fatalf("a work item on a self-hosted Azure DevOps Server was not sent to Azure DevOps: %v", err)
	}
	dataCenter := "https://bitbucket.corp.example/projects/TEAM/repos/app/pull-requests/3"
	if _, err := router.ReadPR(ctx, "", PullRequestIdentity{URL: dataCenter}, nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a Bitbucket Data Center pull request returned %v, want ErrUnsupported before its login is sent to Bitbucket Cloud", err)
	}
}

func TestGitLabOpenFromBranchPaginatesAndInlineReviewPreservesRenameAndContextLines(t *testing.T) {
	t.Parallel()
	const projectPath = "/api/v4/projects/team%2Fweb"
	var discussions []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == projectPath+"/merge_requests":
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"iid": 42, "project_id": 10, "source_project_id": 10, "source_branch": "feature"},
				})
				return
			}
			w.Header().Set("X-Next-Page", "2")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"iid": 99, "project_id": 10, "source_project_id": 77, "source_branch": "feature"},
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == projectPath+"/merge_requests/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid": 42, "project_id": 10, "source_project_id": 10, "sha": fakeHeadSHA, "web_url": "https://gitlab.example/team/web/-/merge_requests/42",
				"diff_refs": map[string]any{"base_sha": "base1", "start_sha": "start1", "head_sha": fakeHeadSHA},
			})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == projectPath+"/merge_requests/42/discussions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["body"] == "reject" {
				http.Error(w, "invalid line", http.StatusBadRequest)
				return
			}
			discussions = append(discussions, body)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "d1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client := newGitLabClient(srv.Client(), Remote{Kind: KindGitLab, Host: "gitlab.example", Repository: "team/web", WebURL: srv.URL}, Credential{Secret: "tok"})
	own, err := client.openFromBranch(context.Background(), "feature")
	if err != nil || !slices.Equal(own, []int{42}) {
		t.Fatalf("openFromBranch across pages = %v, %v; want [42]", own, err)
	}

	if _, err := client.ReviewPR(context.Background(), ReviewPRInput{
		Target:          PullRequestIdentity{Number: 42},
		Verdict:         "comment",
		ExpectedHeadSHA: fakeHeadSHA,
		Comments: []ReviewLineComment{{
			Path:    "new.go",
			OldPath: "old.go",
			Line:    14,
			OldLine: 10,
			Side:    "RIGHT",
			Body:    "Renamed context line",
		}},
	}); err != nil {
		t.Fatalf("ReviewPR rename+context: %v", err)
	}
	if len(discussions) != 1 {
		t.Fatalf("expected 1 discussion posted, got %d", len(discussions))
	}
	pos, _ := discussions[0]["position"].(map[string]any)
	if pos["old_path"] != "old.go" || pos["new_path"] != "new.go" || pos["old_line"] != float64(10) || pos["new_line"] != float64(14) {
		t.Fatalf("unexpected GitLab diff position: %+v", pos)
	}

	_, partialErr := client.ReviewPR(t.Context(), ReviewPRInput{Target: PullRequestIdentity{Number: 42}, Verdict: "comment", ExpectedHeadSHA: fakeHeadSHA, Comments: []ReviewLineComment{
		{Path: "new.go", Line: 5, Body: "first"},
		{Path: "new.go", Line: 6, Body: "reject"},
		{Path: "new.go", Line: 7, Body: "last"},
	}})
	var partial *PartialReviewError
	if !errors.As(partialErr, &partial) || partial.PublishedComments != 1 || len(discussions) != 2 {
		t.Fatalf("expected only the first new comment to be published, got %v, %v", partialErr, discussions)
	}

	var rlHits int
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/version" {
			w.Header().Set("X-Gitlab-Meta", `{"correlation_id":"1"}`)
			_, _ = w.Write([]byte(`{"version":"17.0"}`))
			return
		}
		rlHits++
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	}))
	t.Cleanup(rlSrv.Close)
	router := NewRouter(nil, rlSrv.Client(), func(context.Context, string, Remote) (Credential, error) {
		return Credential{Secret: "tok"}, nil
	})
	rlRepo := repoWithOrigin(t, rlSrv.URL+"/team/web.git")
	prURL := rlSrv.URL + "/team/web/-/merge_requests/42"
	_, err = router.ReadPR(context.Background(), rlRepo, PullRequestIdentity{URL: prURL}, nil)
	var rl *RateLimitError
	if !errors.As(err, &rl) || rlHits != 1 {
		t.Fatalf("first GitLab ReadPR err=%v hits=%d, want *RateLimitError with 1 hit", err, rlHits)
	}
	_, err2 := router.ReadPR(context.Background(), rlRepo, PullRequestIdentity{URL: prURL}, nil)
	if !errors.As(err2, &rl) || rlHits != 1 {
		t.Fatalf("second GitLab ReadPR during router cooldown should not hit server: err=%v hits=%d", err2, rlHits)
	}
}

func TestGitLabReadPRConcurrentSubRequestsPreserveCheckOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			delay   = 40 * time.Millisecond
			project = "/api/v4/projects/team%2Fweb"
		)
		var inFlight, maxInFlight atomic.Int32
		httpClient := &http.Client{Transport: forgeTestTransport(func(w http.ResponseWriter, r *http.Request) {
			defer trackMaxInFlight(&inFlight, &maxInFlight)()
			time.Sleep(delay)
			switch r.URL.EscapedPath() {
			case project + "/merge_requests/7":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"iid": 7, "web_url": "http://gitlab.local/team/web/-/merge_requests/7",
					"title": "Parallel MR", "state": "opened", "source_branch": "feat", "target_branch": "main",
					"sha": fakeHeadSHA, "detailed_merge_status": "mergeable",
					"head_pipeline": map[string]any{"id": 90, "project_id": 13},
				})
			case "/api/v4/projects/13/pipelines/90/jobs":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 1, "name": "unit", "status": "success"},
					{"id": 2, "name": "lint", "status": "failed"},
				})
			case "/api/v4/projects/13/pipelines/90/bridges":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 3, "name": "downstream", "status": "failed"},
				})
			case project + "/merge_requests/7/approvals":
				_ = json.NewEncoder(w).Encode(map[string]any{"approved": true, "approved_by": []map[string]any{{"user": map[string]any{"username": "bo"}}}})
			case project + "/merge_requests/7/reviewers":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})}

		remote := Remote{Kind: KindGitLab, Host: "forge.example", Repository: "team/web", WebURL: "https://forge.example"}
		client := newGitLabClient(httpClient, remote, Credential{Secret: "glpat-test"})

		start := time.Now()
		pr, err := client.ReadPR(t.Context(), "", PullRequestIdentity{Number: 7}, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadPR: %v", err)
		}
		if maxInFlight.Load() < 3 || elapsed >= 4*delay {
			t.Fatalf("GitLab ReadPR did not run sub-requests concurrently: maxInFlight=%d elapsed=%v", maxInFlight.Load(), elapsed)
		}
		names := make([]string, 0, len(pr.CheckRuns))
		for _, c := range pr.CheckRuns {
			names = append(names, c.Name)
		}
		if !slices.Equal(names, []string{"unit", "lint", "downstream"}) {
			t.Fatalf("check order = %v, want [unit lint downstream]", names)
		}
		if pr.ReviewDecision != "APPROVED" || pr.ReviewCount != 1 {
			t.Fatalf("unexpected review summary: decision=%q count=%d", pr.ReviewDecision, pr.ReviewCount)
		}
	})
}

func TestGitLabUpdateIssue(t *testing.T) {
	t.Parallel()
	var gotPayload map[string]any
	httpClient := &http.Client{Transport: forgeTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 9, "username": "alice"}})
		case r.Method == http.MethodPut && r.URL.EscapedPath() == "/api/v4/projects/team%2Fweb/issues/14":
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid": 14, "title": "Edited", "description": "Body", "state": "opened",
				"web_url": "https://gitlab.example/team/web/-/issues/14", "labels": []string{"bug", "p1"},
				"assignees": []map[string]any{{"username": "alice"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	remote := Remote{Kind: KindGitLab, Host: "gitlab.example", Repository: "team/web", WebURL: "https://gitlab.example"}
	client := newGitLabClient(httpClient, remote, Credential{Secret: "glpat-test"})
	title, body := "Edited", "Body"
	labels, assignees := []string{"bug", "p1"}, []string{"alice"}
	updated, err := client.UpdateIssue(t.Context(), "", "14", UpdateIssueInput{
		Title: &title, Body: &body, Labels: &labels, Assignees: &assignees,
	})
	if err != nil || updated.Key != "14" || updated.Title != "Edited" {
		t.Fatalf("GitLab UpdateIssue = %+v, %v", updated, err)
	}
	raw, _ := json.Marshal(gotPayload)
	for _, want := range []string{`"title":"Edited"`, `"description":"Body"`, `"labels":"bug,p1"`, `"assignee_ids":[9]`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("GitLab PUT payload = %s, missing %s", raw, want)
		}
	}
}
