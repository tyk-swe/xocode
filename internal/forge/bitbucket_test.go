package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const bitbucketShortHead = "4b825dc642cb"

type bitbucketRedirect string

type fakeBitbucket struct {
	*httptest.Server
	requestLog
}

func (f *fakeBitbucket) record(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	entry := strings.TrimSpace(r.Method + " " + r.URL.EscapedPath() + "?" + r.URL.RawQuery + " " + strings.TrimSpace(string(body)))
	return f.append(entry)
}

func (f *fakeBitbucket) apiClient() *http.Client {
	transport := f.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.Listener.Addr().String())
	}
	return &http.Client{Transport: transport}
}

func newFakeBitbucket(t *testing.T) *fakeBitbucket {
	t.Helper()
	f := &fakeBitbucket{}
	var routes map[string]any
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := f.record(r)
		if r.Host != "api.bitbucket.org" || r.Header.Get("Authorization") != "Bearer bb-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reply, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected Bitbucket request %s", entry)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch body := reply.(type) {
		case string:
			_, _ = io.WriteString(w, body)
		case bitbucketRedirect:
			http.Redirect(w, r, string(body), http.StatusFound)
		case pages:
			requested, _ := strconv.Atoi(r.URL.Query().Get("page"))
			page := max(requested, 1)
			out := map[string]any{"values": body[page-1], "pagelen": 50}
			if page < len(body) {
				query := r.URL.Query()
				query.Set("page", strconv.Itoa(page+1))
				out["next"] = "https://" + r.Host + r.URL.Path + "?" + query.Encode()
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			_ = json.NewEncoder(w).Encode(body)
		}
	}))
	t.Cleanup(f.Close)
	repo := "/2.0/repositories/team/web"
	branch := func(name, repository string) map[string]any {
		return map[string]any{"branch": map[string]any{"name": name}, "commit": map[string]any{"hash": bitbucketShortHead}, "repository": map[string]any{"full_name": repository}}
	}
	pr := func(id int, state, from string) map[string]any {
		destination := branch("main", "team/web")
		destination["branch"] = map[string]any{"name": "main", "default_merge_strategy": "squash"}
		return map[string]any{
			"id": id, "title": "Add a filter", "state": state, "draft": true,
			"summary": map[string]any{"raw": "Filters the list"}, "author": map[string]any{"nickname": "ana", "display_name": "Ana"},
			"source": branch("add-filter", from), "destination": destination, "comment_count": 4,
			"reviewers": []map[string]any{{"uuid": "{bo}"}},
			"participants": []map[string]any{
				{"role": "REVIEWER", "approved": true, "state": "approved"},
				{"role": "REVIEWER", "approved": false, "state": "changes_requested"},
				{"role": "PARTICIPANT", "approved": false, "state": nil},
			},
			"links": map[string]any{"html": map[string]any{"href": "https://bitbucket.org/team/web/pull-requests/" + strconv.Itoa(id)}},
		}
	}
	routes = map[string]any{
		"GET " + repo + "/pullrequests":   pages{{pr(9, "OPEN", "ana/web"), pr(7, "OPEN", "team/web")}},
		"POST " + repo + "/pullrequests":  map[string]any{"id": 8, "links": map[string]any{"html": map[string]any{"href": "https://bitbucket.org/team/web/pull-requests/8"}}},
		"GET " + repo + "/pullrequests/7": pr(7, "OPEN", "team/web"),
		"PUT " + repo + "/pullrequests/7": map[string]any{"id": 7, "draft": false},
		"GET " + repo + "/pullrequests/7/statuses": pages{
			{
				{"key": "unit", "name": "unit", "state": "FAILED"},
				{"key": "lint", "name": "lint", "state": "FAILED", "url": "https://ci.example/lint/3"},
			},
			{
				{"key": "unit", "name": "unit", "state": "SUCCESSFUL"},
				{"key": "deploy", "name": "deploy", "state": "INPROGRESS"},
				{"key": "e2e", "name": "e2e", "state": "STOPPED"},
			},
		},
		"GET " + repo + "/pullrequests/7/mergeability/checks": map[string]any{"values": []map[string]any{
			{"type": "pullrequest_state_check", "status": "PASSED", "required": true, "blocking": false},
			{"type": "git_mergeability_check", "status": "FAILED", "required": true, "blocking": true, "reason": "conflicts"},
		}},
		"GET " + repo + "/pullrequests/7/comments": pages{
			{
				{"id": 1, "content": map[string]any{"raw": "Rename this"}, "user": map[string]any{"nickname": "bo"}, "inline": map[string]any{"path": "filter.go", "to": 12}, "resolution": nil},
				{"id": 3, "content": map[string]any{"raw": "Looks close"}, "user": map[string]any{"nickname": "bo"}},
				{"id": 4, "content": map[string]any{"raw": ""}, "deleted": true},
			},
			{
				{"id": 2, "content": map[string]any{"raw": "Renamed"}, "user": map[string]any{"nickname": "ana"}, "parent": map[string]any{"id": 1}, "inline": map[string]any{"path": "filter.go", "to": 12}},
				{"id": 5, "content": map[string]any{"raw": "Keep the old name?"}, "inline": map[string]any{"path": "list.go", "from": 4}, "resolution": map[string]any{"type": "comment_resolution"}},
				{"id": 6, "content": map[string]any{"raw": "Thanks"}, "parent": map[string]any{"id": 3}},
			},
		},
		"GET " + repo + "/pullrequests/7/diff":                           bitbucketRedirect("https://api.bitbucket.org" + repo + "/diff/" + bitbucketShortHead + "..0123456789ab"),
		"GET " + repo + "/diff/" + bitbucketShortHead + "..0123456789ab": "diff --git a/filter.go b/filter.go\n",
		"GET /2.0/workspaces/team/members": pages{{
			{"user": map[string]any{"nickname": "cy", "uuid": "{cy}", "account_id": "557058:cy"}},
			{"user": map[string]any{"nickname": "dee", "uuid": "{dee-1}", "account_id": "557058:dee1"}},
			{"user": map[string]any{"nickname": "dee", "uuid": "{dee-2}", "account_id": "557058:dee2"}},
		}},
		"POST " + repo + "/pullrequests/7/comments":           map[string]any{"id": 10},
		"POST " + repo + "/pullrequests/7/comments/1/resolve": map[string]any{"type": "comment_resolution"},
		"POST " + repo + "/pullrequests/7/request-changes":    map[string]any{"state": "changes_requested"},
		"POST " + repo + "/pullrequests/7/decline":            pr(7, "DECLINED", "team/web"),
		"POST " + repo + "/pullrequests/7/merge":              pr(7, "MERGED", "team/web"),
	}
	return f
}

func bitbucketCheckout(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	origin, repo := filepath.Join(dir, "origin.git"), filepath.Join(dir, "web")
	for _, args := range [][]string{
		{"init", "-q", "--bare", "-b", "main", origin},
		{"init", "-q", "-b", "add-filter", repo},
		{"-C", repo, "commit", "-q", "--allow-empty", "-m", "Add a filter"},
		{"-C", repo, "remote", "add", "origin", origin},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=xocode-test", "GIT_AUTHOR_EMAIL=test@xocode.local", "GIT_COMMITTER_NAME=xocode-test", "GIT_COMMITTER_EMAIL=test@xocode.local")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo, origin
}

func newTestBitbucketClient(f *fakeBitbucket) Client {
	return newBitbucketClient(f.apiClient(), Remote{Kind: KindBitbucket, Host: "bitbucket.org", Repository: "team/web", WebURL: "https://bitbucket.org"}, Credential{Username: "ana", Secret: "bb-token"})
}

func TestBitbucketPullRequestReadsFollowItsAPI(t *testing.T) {
	t.Parallel()
	bitbucket := newFakeBitbucket(t)
	repo, _ := bitbucketCheckout(t)
	client := newTestBitbucketClient(bitbucket)
	ctx := context.Background()

	pr, err := client.ReadPR(ctx, repo, PullRequestIdentity{}, []string{"threads", "comments", "body", "diff"})
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if pr.Number != 7 || pr.URL != "https://bitbucket.org/team/web/pull-requests/7" || pr.State != domain.PullRequestStateOpen || !pr.IsDraft ||
		pr.HeadSHA != bitbucketShortHead || pr.Mergeability != "conflicting" || pr.ReviewDecision != "CHANGES_REQUESTED" || pr.ReviewCount != 2 ||
		pr.Body != "Filters the list" || pr.DiffPatch != "diff --git a/filter.go b/filter.go\n" {
		t.Fatalf("pull request read as %+v", pr)
	}
	if pr.ChecksPassed != 1 || pr.ChecksPending != 1 || !slices.Equal(pr.ChecksFailed, []string{"lint", "e2e"}) {
		t.Fatalf("checks read as passed=%d pending=%d failed=%v", pr.ChecksPassed, pr.ChecksPending, pr.ChecksFailed)
	}
	if pr.UnresolvedThreads != 1 || len(pr.ReviewThreads) != 2 {
		t.Fatalf("threads read as %+v", pr.ReviewThreads)
	}
	first, second := pr.ReviewThreads[0], pr.ReviewThreads[1]
	if first.ID != "1" || first.Path != "filter.go" || *first.Line != 12 || first.IsResolved || len(first.Comments) != 2 || first.Comments[1].Body != "Renamed" ||
		second.Path != "list.go" || *second.Line != 4 || !second.IsResolved {
		t.Fatalf("threads read as %+v", pr.ReviewThreads)
	}
	bodies := make([]string, 0, len(pr.Comments))
	for _, c := range pr.Comments {
		bodies = append(bodies, c.Body)
	}
	if !slices.Equal(bodies, []string{"Looks close", "Thanks"}) {
		t.Fatalf("comments read as %+v", pr.Comments)
	}

	if _, err := client.ListPRs(ctx, repo, "closed", `say "hi"`, 0); err != nil {
		t.Fatalf("ListPRs: %v", err)
	}
	calls := strings.Join(bitbucket.recorded(), "\n")
	if !strings.Contains(calls, "q="+url.QueryEscape(`(title ~ "say \"hi\"" OR description ~ "say \"hi\"")`)) ||
		!strings.Contains(calls, "state=DECLINED&state=SUPERSEDED") {
		t.Errorf("closed pull requests matching a quoted phrase were not asked for, got:\n%s", calls)
	}
}

func TestBitbucketPullRequestWritesFollowItsAPI(t *testing.T) {
	t.Parallel()
	bitbucket := newFakeBitbucket(t)
	repo, origin := bitbucketCheckout(t)
	client := newTestBitbucketClient(bitbucket)
	ctx := context.Background()
	fullHead := bitbucketShortHead + "0b7a1f1b1d2f8e1f3a7c6d5e4f3a2b1c"
	target := PullRequestIdentity{Host: "bitbucket.org", Repository: "team/web", Number: 7}

	if _, _, err := client.CreatePR(ctx, CreatePRInput{Cwd: repo, Title: "Add a filter", Labels: []string{"ui"}}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a labeled pull request returned %v, want ErrUnsupported", err)
	}
	unsupportedCalls := []func() error{
		func() error { _, err := client.CILogs(ctx, repo, target, "", 50); return err },
		func() error { _, err := client.CIRerun(ctx, repo, target, ""); return err },
		func() error { _, err := client.ListIssues(ctx, repo, "open", "", 10); return err },
		func() error {
			_, _, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: target, Auto: true})
			return err
		},
		func() error {
			_, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: target, State: "open"})
			return err
		},
		func() error {
			_, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: target, Title: new("x"), AddLabels: []string{"ui"}})
			return err
		},
	}
	for i, call := range unsupportedCalls {
		if err := call(); !errors.Is(err, ErrUnsupported) {
			t.Errorf("unsupported operation %d returned %v, want ErrUnsupported", i, err)
		}
	}
	if calls := bitbucket.recorded(); len(calls) != 0 {
		t.Fatalf("operations Bitbucket cannot do still reached it:\n%s", strings.Join(calls, "\n"))
	}
	if refs, err := exec.Command("git", "-C", origin, "for-each-ref", "refs/heads").Output(); err != nil || len(refs) != 0 {
		t.Fatalf("a pull request Bitbucket cannot open still pushed %q (%v)", refs, err)
	}

	created, _, err := client.CreatePR(ctx, CreatePRInput{Cwd: repo, Title: "Add a filter", Body: "Filters the list", Draft: true})
	if err != nil || created.Number != 8 || created.URL != "https://bitbucket.org/team/web/pull-requests/8" {
		t.Fatalf("CreatePR = %+v, %v", created, err)
	}
	if err := exec.Command("git", "-C", origin, "rev-parse", "--verify", "refs/heads/add-filter").Run(); err != nil {
		t.Fatalf("CreatePR did not push the head branch first: %v", err)
	}
	if _, err := client.ReviewPR(ctx, ReviewPRInput{Cwd: repo, Target: target, Verdict: "approve", ExpectedHeadSHA: "0123456789ab"}); err == nil {
		t.Fatal("a review of a head that moved was submitted")
	}
	if _, _, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: target, ExpectedHeadSHA: "0123456789ab"}); err == nil {
		t.Fatal("a merge of a head that moved went through")
	}
	if _, err := client.ReviewPR(ctx, ReviewPRInput{
		Cwd: repo, Target: target, Verdict: "request_changes", ExpectedHeadSHA: fullHead, Body: "Needs tests",
		Comments: []ReviewLineComment{{Path: "filter.go", StartLine: 4, Line: 9, Body: "Split this"}, {Path: "list.go", Line: 3, Side: "LEFT", Body: "Why drop this?"}},
	}); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	if replied, resolved, err := client.RespondPR(ctx, repo, target, "1", "Renamed", new(true)); err != nil || !replied || resolved == nil || !*resolved {
		t.Fatalf("RespondPR = %v, %v, %v", replied, resolved, err)
	}
	if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: target, RequestReviewers: []string{"dee"}}); err == nil {
		t.Fatal("a nickname two workspace members share picked one of them as reviewer")
	}
	if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: target, Title: new("Add a list filter"), Ready: new(true), RequestReviewers: []string{"@cy"}, State: "closed"}); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: target, Ready: new(false)}); err == nil {
		t.Fatal("moving a pull request back to draft reported success while Bitbucket kept it ready")
	}
	for _, method := range []string{"rebase", ""} {
		_, state, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: target, ExpectedHeadSHA: fullHead, Method: method})
		if err != nil || *state != domain.PullRequestStateMerged {
			t.Fatalf("MergePR(%q) = %v, %v", method, state, err)
		}
	}

	calls := strings.Join(bitbucket.recorded(), "\n")
	pull := "/2.0/repositories/team/web/pullrequests"
	for _, want := range []string{
		`POST ` + pull + `? {"description":"Filters the list","draft":true,"source":{"branch":{"name":"add-filter"}},"title":"Add a filter"}`,
		`POST ` + pull + `/7/comments? {"content":{"raw":"Split this"},"inline":{"path":"filter.go","start_to":4,"to":9}}`,
		`POST ` + pull + `/7/comments? {"content":{"raw":"Why drop this?"},"inline":{"from":3,"path":"list.go"}}`,
		`POST ` + pull + `/7/comments? {"content":{"raw":"Needs tests"}}` + "\n" + `POST ` + pull + `/7/request-changes?`,
		`POST ` + pull + `/7/comments? {"content":{"raw":"Renamed"},"parent":{"id":1}}`,
		`POST ` + pull + `/7/comments/1/resolve?`,
		`PUT ` + pull + `/7? {"draft":false,"reviewers":[{"uuid":"{bo}"},{"uuid":"{cy}"}],"title":"Add a list filter"}`,
		`POST ` + pull + `/7/decline?`,
		`POST ` + pull + `/7/merge? {"merge_strategy":"rebase_fast_forward"}`,
		`POST ` + pull + `/7/merge? {"merge_strategy":"squash"}`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("Bitbucket never received %s, got:\n%s", want, calls)
		}
	}
	if strings.Count(calls, "/merge?") != 2 || strings.Contains(calls, "/approve") {
		t.Errorf("a merge or review went through after its head moved:\n%s", calls)
	}
}

func TestBitbucketRateLimitHonorsRetryAfterCooldown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("600", now); got != 600*time.Second {
		t.Fatalf("parseRetryAfter(600) = %v, want 10m", got)
	}
	httpDate := now.Add(5 * time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(httpDate, now); got != 5*time.Minute {
		t.Fatalf("parseRetryAfter(HTTP-date) = %v, want 5m", got)
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	t.Cleanup(srv.Close)

	limiter := newRateLimiter()
	clockNow := now
	limiter.now = func() time.Time { return clockNow }
	client := newBitbucketClientWithLimiter(srv.Client(), Remote{Kind: KindBitbucket, Host: bitbucketHost, Repository: "team/web", WebURL: "https://bitbucket.org"}, Credential{Secret: "tok"}, limiter)
	client.api.base = srv.URL

	_, err := client.ReadPRs(context.Background(), "", PullRequestBatch{Numbers: []int{7}})
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 10*time.Minute {
		t.Fatalf("first ReadPRs err = %v, want *RateLimitError with 10m RetryAfter", err)
	}
	firstHits := hits.Load()
	if firstHits != 1 {
		t.Fatalf("expected one request to establish the cooldown, got %d", firstHits)
	}

	_, err2 := client.ReadPRs(context.Background(), "", PullRequestBatch{Numbers: []int{7, 8}})
	if !errors.As(err2, &rl) || hits.Load() != firstHits {
		t.Fatalf("subsequent GET during cooldown should fail locally without hitting server: err=%v hits=%d", err2, hits.Load())
	}

	clockNow = clockNow.Add(11 * time.Minute)
	_, _ = client.ReadPRs(context.Background(), "", PullRequestBatch{Numbers: []int{7}})
	if hits.Load() != firstHits+1 {
		t.Fatalf("expected GET after cooldown expiry to reach server, got %d hits (want %d)", hits.Load(), firstHits+1)
	}
}

func TestBitbucketReadPRConcurrentAndMergeabilityFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			delay = 40 * time.Millisecond
			repo  = "/repositories/team/web"
		)
		var (
			inFlight        atomic.Int32
			maxInFlight     atomic.Int32
			failMergeChecks atomic.Bool
		)
		httpClient := &http.Client{Transport: forgeTestTransport(func(w http.ResponseWriter, r *http.Request) {
			defer trackMaxInFlight(&inFlight, &maxInFlight)()
			time.Sleep(delay)
			switch r.URL.EscapedPath() {
			case repo + "/pullrequests/7":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": 7, "title": "Parallel BB", "state": "OPEN", "draft": false,
					"author":      map[string]any{"nickname": "ana"},
					"source":      map[string]any{"branch": map[string]any{"name": "feat"}, "commit": map[string]any{"hash": bitbucketShortHead}},
					"destination": map[string]any{"branch": map[string]any{"name": "main"}},
					"links":       map[string]any{"html": map[string]any{"href": "https://bitbucket.org/team/web/pull-requests/7"}},
				})
			case repo + "/pullrequests/7/statuses":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{{"key": "unit", "name": "unit", "state": "SUCCESSFUL"}},
				})
			case repo + "/pullrequests/7/mergeability/checks":
				if failMergeChecks.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{{"type": "git_mergeability_check", "status": "PASSED", "blocking": false}},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})}

		client := newBitbucketClient(httpClient, Remote{Kind: KindBitbucket, Host: bitbucketHost, Repository: "team/web", WebURL: "https://bitbucket.org"}, Credential{Secret: "tok"})
		client.api.base = "https://forge.example"

		start := time.Now()
		pr, err := client.ReadPR(t.Context(), "", PullRequestIdentity{Number: 7}, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadPR: %v", err)
		}
		if maxInFlight.Load() < 2 || elapsed >= 3*delay {
			t.Fatalf("Bitbucket ReadPR did not run statuses and mergeability concurrently: maxInFlight=%d elapsed=%v", maxInFlight.Load(), elapsed)
		}
		if pr.Mergeability != "mergeable" || pr.ChecksPassed != 1 {
			t.Fatalf("unexpected Bitbucket PR result: %+v", pr)
		}

		failMergeChecks.Store(true)
		prFallback, err := client.ReadPR(t.Context(), "", PullRequestIdentity{Number: 7}, nil)
		if err != nil {
			t.Fatalf("ReadPR with failing mergeability should not fail: %v", err)
		}
		if prFallback.Mergeability != "unknown" || prFallback.ChecksPassed != 1 {
			t.Fatalf("expected unknown mergeability fallback with intact checks, got %+v", prFallback)
		}
	})
}
