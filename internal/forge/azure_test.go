package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type fakeAzure struct {
	*httptest.Server
	requestLog
}

func (f *fakeAzure) record(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	query := r.URL.Query()
	query.Del("api-version")
	target := r.URL.EscapedPath()
	if decoded, _ := url.QueryUnescape(query.Encode()); decoded != "" {
		target += "?" + decoded
	}
	entry := strings.TrimSpace(strings.Join([]string{r.Method, target, r.Header.Get("Content-Type"), strings.TrimSpace(string(body))}, " "))
	return f.append(entry)
}

func (f *fakeAzure) client(repository string) *azureClient {
	host := strings.TrimPrefix(f.URL, "http://")
	return newAzureClient(f.Client(), Remote{Kind: KindAzureDevOps, Host: host, Repository: repository, WebURL: f.URL}, Credential{Username: "ignored", Secret: "azure-pat"})
}

// Preview versions per https://learn.microsoft.com/en-us/rest/api/azure/devops (7.1 reference, read 2026-12-09):
// policy evaluations and connection data take 7.1-preview.1, work item comments 7.1-preview.4.
func fakeAzureVersion(path string) string {
	switch {
	case strings.Contains(path, "/_apis/policy/evaluations"), strings.HasSuffix(path, "/_apis/connectionData"):
		return "7.1-preview.1"
	case strings.Contains(path, "/_apis/wit/workItems/") && strings.HasSuffix(path, "/comments"):
		return "7.1-preview.4"
	default:
		return "7.1"
	}
}

func newFakeAzure(t *testing.T, routes map[string]any) *fakeAzure {
	t.Helper()
	f := &fakeAzure{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := f.record(r)
		if user, pass, ok := r.BasicAuth(); !ok || user != "" || pass != "azure-pat" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got, want := r.URL.Query().Get("api-version"), fakeAzureVersion(r.URL.Path); got != want {
			t.Errorf("%s sent api-version %q, want %q", entry, got, want)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected Azure DevOps request %s", entry)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if dynamic, isFunc := reply.(func(*http.Request) any); isFunc {
			reply = dynamic(r)
		}
		switch v := reply.(type) {
		case pages:
			skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
			top, _ := strconv.Atoi(r.URL.Query().Get("$top"))
			page := []map[string]any{}
			if top > 0 && skip/top < len(v) {
				page = v[skip/top]
			}
			reply = map[string]any{"count": len(page), "value": page}
		case []map[string]any:
			reply = map[string]any{"count": len(v), "value": v}
		case []string:
			reply = map[string]any{"count": len(v), "value": v}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(f.Close)
	return f
}

func azureRepoOnBranch(t *testing.T, branch string) (string, string) {
	t.Helper()
	bare := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	repo := repoWithOrigin(t, bare)
	for _, args := range [][]string{
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "start"},
		{"checkout", "-q", "-b", branch},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo, bare
}

func azurePullRequest(id int, status string, fork bool) map[string]any {
	pr := map[string]any{
		"pullRequestId": id, "title": "Add filter", "description": "Filters rows", "status": status, "isDraft": true,
		"createdBy":     map[string]any{"displayName": "Ana", "uniqueName": "ana@example.com"},
		"sourceRefName": "refs/heads/add-filter", "targetRefName": "refs/heads/main", "mergeStatus": "conflicts",
		"creationDate": "2026-12-01T10:00:00Z", "lastMergeSourceCommit": map[string]any{"commitId": fakeHeadSHA},
		"reviewers": []map[string]any{
			{"id": "bo-id", "uniqueName": "bo@example.com", "vote": -5},
			{"id": "team-id", "displayName": "[project]\\Team", "isContainer": true, "vote": 10},
		},
		"repository": map[string]any{"project": map[string]any{"id": "project-guid"}},
	}
	if fork {
		pr["forkSource"] = map[string]any{"name": "refs/heads/add-filter"}
	}
	return pr
}

func azurePolicy(evaluationID, typeID, status string, settings, context map[string]any, blocking bool) map[string]any {
	return map[string]any{
		"evaluationId": evaluationID, "status": status, "context": context,
		"configuration": map[string]any{
			"isBlocking": blocking, "isEnabled": true, "isDeleted": false, "settings": settings,
			"type": map[string]any{"id": typeID},
		},
	}
}

func azurePullRequestRoutes() map[string]any {
	repo := "/org/My%20Project/_apis/git/repositories/web"
	forks := make([]map[string]any, 0, azurePageSize)
	approvals := make([]map[string]any, 0, azurePageSize)
	for i := range azurePageSize {
		forks = append(forks, azurePullRequest(100+i, "active", true))
		approvals = append(approvals, azurePolicy("approval-"+strconv.Itoa(i), "fa4e907d-c16b-4a4c-9dfa-4906e5d171dd", "queued", map[string]any{}, nil, true))
	}
	return map[string]any{
		"GET " + repo:                     map[string]any{"defaultBranch": "refs/heads/main"},
		"GET " + repo + "/pullrequests":   pages{forks, {azurePullRequest(7, "active", false), azurePullRequest(300, "active", true)}},
		"POST " + repo + "/pullrequests":  azurePullRequest(8, "active", false),
		"GET " + repo + "/pullrequests/7": azurePullRequest(7, "active", false),
		"PATCH " + repo + "/pullrequests/7": func(r *http.Request) any {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"status":"completed"`) {
				return azurePullRequest(7, "completed", false)
			}
			return azurePullRequest(7, "active", false)
		},
		"GET " + repo + "/pullRequests/7/statuses": []map[string]any{
			{"id": 2, "state": "succeeded", "targetUrl": "https://ci.example/lint/2", "context": map[string]any{"genre": "ci", "name": "lint"}},
			{"id": 1, "state": "failed", "description": "2 errors", "targetUrl": "https://ci.example/lint/1", "context": map[string]any{"genre": "ci", "name": "lint"}},
			{"id": 3, "iterationId": 2, "state": "succeeded", "targetUrl": "https://ci.example/coverage/3", "context": map[string]any{"genre": "ci", "name": "coverage"}},
			{"id": 5, "iterationId": 1, "state": "failed", "targetUrl": "https://ci.example/smoke/5", "context": map[string]any{"genre": "ci", "name": "smoke"}},
			{"id": 4, "state": "failed", "description": "1 finding", "targetUrl": "https://ci.example/security/4", "context": map[string]any{"genre": "ci", "name": "security"}},
		},
		"GET " + repo + "/pullRequests/7/iterations": []map[string]any{{"id": 1}, {"id": 2}},
		"GET /org/My%20Project/_apis/policy/evaluations": pages{approvals, {
			azurePolicy("ev-unit", azureBuildPolicy, "rejected", map[string]any{"displayName": "unit"}, map[string]any{"buildId": 42}, true),
			azurePolicy("ev-e2e", azureBuildPolicy, "approved", map[string]any{}, map[string]any{"buildId": 41, "buildDefinitionName": "e2e"}, true),
			azurePolicy("ev-nightly", azureBuildPolicy, "queued", map[string]any{"displayName": "nightly"}, map[string]any{"buildId": 40, "isExpired": true}, false),
			azurePolicy("ev-lint", azureStatusPolicy, "queued", map[string]any{"statusGenre": "ci", "statusName": "lint"}, nil, true),
			azurePolicy("ev-deploy", azureStatusPolicy, "queued", map[string]any{"statusGenre": "ci", "statusName": "deploy"}, nil, true),
		}},
		"GET " + repo + "/pullRequests/7/threads": []map[string]any{
			{"id": 3, "status": "active", "threadContext": map[string]any{
				"filePath": "/src/filter.go", "rightFileStart": map[string]any{"line": 10, "offset": 1}, "rightFileEnd": map[string]any{"line": 12, "offset": 1},
			}, "comments": []map[string]any{
				{"id": 1, "content": "Handle nil", "commentType": "text", "author": map[string]any{"uniqueName": "bo@example.com"}},
				{"id": 2, "content": "never mind", "commentType": "text", "isDeleted": true},
			}},
			{"id": 4, "status": "fixed", "threadContext": map[string]any{"filePath": "/README.md", "rightFileStart": map[string]any{"line": 1, "offset": 1}},
				"comments": []map[string]any{{"id": 1, "content": "Typo", "commentType": "text"}}},
			{"id": 5, "comments": []map[string]any{{"id": 1, "content": "Looks close", "commentType": "text"}}},
			{"id": 7, "status": "active", "comments": []map[string]any{{"id": 1, "content": "Can you add a test?", "commentType": "text"}}},
			{"id": 6, "status": "active", "comments": []map[string]any{{"id": 1, "content": "Bo voted -5", "commentType": "system"}}},
		},
		"GET " + repo + "/pullRequests/7/threads/3":           map[string]any{"id": 3, "comments": []map[string]any{{"id": 1, "content": "Handle nil"}}},
		"POST " + repo + "/pullRequests/7/threads/3/comments": map[string]any{"id": 2},
		"PATCH " + repo + "/pullRequests/7/threads/3":         map[string]any{"id": 3},
		"POST " + repo + "/pullRequests/7/threads":            map[string]any{"id": 9},
		"GET /org/_apis/connectionData":                       map[string]any{"authenticatedUser": map[string]any{"id": "me-id"}},
		"PUT " + repo + "/pullRequests/7/reviewers/me-id":     map[string]any{"id": "me-id"},
		"PUT " + repo + "/pullRequests/7/reviewers/cy-id":     map[string]any{"id": "cy-id"},
		"GET /org/_apis/identities": func(r *http.Request) any {
			ids := map[string]string{"cy@example.com": "cy-id", "bo@example.com": "bo-id"}
			return []map[string]any{{"id": ids[r.URL.Query().Get("filterValue")]}}
		},
		"POST " + repo + "/pullRequests/7/labels":       map[string]any{"name": "ready"},
		"DELETE " + repo + "/pullRequests/7/labels/wip": "",
		"POST " + repo + "/pullRequests/8/labels":       map[string]any{"name": "feature"},
		"GET /org/My%20Project/_apis/build/builds/42/timeline": map[string]any{"records": []map[string]any{
			{"type": "Job", "result": "failed", "log": map[string]any{"id": 1}},
			{"type": "Task", "result": "succeeded", "log": map[string]any{"id": 2}},
			{"type": "Task", "result": "failed", "log": map[string]any{"id": 3}},
		}},
		"GET /org/My%20Project/_apis/build/builds/42/logs/3":       []string{"go test ./...", "--- FAIL: TestFilter", "FAIL"},
		"PATCH /org/My%20Project/_apis/policy/evaluations/ev-unit": map[string]any{"evaluationId": "ev-unit", "status": "queued"},
	}
}

func TestAzureDevOpsPullRequestsWorkThroughItsAPI(t *testing.T) {
	t.Parallel()
	azure := newFakeAzure(t, azurePullRequestRoutes())
	repo, bare := azureRepoOnBranch(t, "add-filter")
	client := azure.client("org/My Project/web")
	ctx := context.Background()
	prURL := azure.URL + "/org/My%20Project/_git/web/pullrequest/7"

	pr, err := client.ReadPR(ctx, repo, PullRequestIdentity{}, []string{"body", "threads", "comments"})
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if pr.Number != 7 || pr.URL != prURL || pr.State != domain.PullRequestStateOpen || !pr.IsDraft || pr.HeadSHA != fakeHeadSHA ||
		pr.HeadBranch != "add-filter" || pr.Mergeability != "conflicting" || pr.ReviewDecision != "CHANGES_REQUESTED" || pr.ReviewCount != 1 || pr.Body != "Filters rows" {
		t.Fatalf("pull request read as %+v", pr)
	}
	if pr.ChecksPassed != 3 || pr.ChecksPending != 2 || !slices.Equal(pr.ChecksFailed, []string{"ci/security", "unit"}) {
		t.Fatalf("checks read as passed=%d pending=%d failed=%v: %+v", pr.ChecksPassed, pr.ChecksPending, pr.ChecksFailed, pr.CheckRuns)
	}
	lint := pr.CheckRuns[slices.IndexFunc(pr.CheckRuns, func(c PullRequestCheck) bool { return c.Name == "ci/lint" })]
	if lint.Status != "pending" || lint.URL != "https://ci.example/lint/2" {
		t.Fatalf("a status policy still waiting on this iteration read as %+v, from an earlier posted status", lint)
	}
	threads := pr.ReviewThreads
	if pr.UnresolvedThreads != 2 || len(threads) != 3 || threads[0].ID != "3" || threads[0].Path != "src/filter.go" || *threads[0].Line != 12 ||
		len(threads[0].Comments) != 1 || threads[0].IsResolved || !threads[1].IsResolved || threads[2].IsResolved {
		t.Fatalf("threads read as %+v", threads)
	}
	if len(pr.Comments) != 2 || pr.Comments[0].Body != "Looks close" || pr.Comments[1].Body != "Can you add a test?" || pr.CommentCount != 4 {
		t.Fatalf("conversation read as %+v, count %d", pr.Comments, pr.CommentCount)
	}

	before := len(azure.recorded())
	if _, err := client.ReadPR(ctx, repo, PullRequestIdentity{Number: 7}, []string{"diff"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a diff read returned %v, want ErrUnsupported", err)
	}
	if _, err := client.ListPRs(ctx, repo, "open", "filter", 10); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a text search returned %v, want ErrUnsupported", err)
	}
	if _, err := client.ReviewPR(ctx, ReviewPRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Verdict: "approve", ExpectedHeadSHA: "0000000000000000000000000000000000000000"}); err == nil {
		t.Fatal("an approval of a head that moved was sent")
	}
	if extra := azure.recorded()[before:]; len(extra) != 1 || !strings.HasPrefix(extra[0], "GET ") {
		t.Fatalf("unsupported or refused operations reached Azure DevOps: %v", extra)
	}

	if _, err := client.ListPRs(ctx, repo, "closed", "", 5); err != nil {
		t.Fatalf("ListPRs: %v", err)
	}
	logs, err := client.CILogs(ctx, repo, PullRequestIdentity{Number: 7}, "", 1)
	if err != nil || len(logs) != 2 || logs[0].Name != "ci/security" || logs[0].Log != nil || *logs[0].URL != "https://ci.example/security/4" ||
		logs[1].Name != "unit" || *logs[1].Log != "FAIL" || !logs[1].Truncated {
		t.Fatalf("CILogs = %+v, %v", logs, err)
	}
	reruns, err := client.CIRerun(ctx, repo, PullRequestIdentity{Number: 7}, "")
	if err != nil || len(reruns) != 2 || reruns[0].Rerun || reruns[0].Detail == nil || !reruns[1].Rerun {
		t.Fatalf("CIRerun = %+v, %v", reruns, err)
	}
	review := ReviewPRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Verdict: "request_changes", ExpectedHeadSHA: fakeHeadSHA, Body: "Needs tests", Comments: []ReviewLineComment{
		{Path: "src/filter.go", StartLine: 10, Line: 12, Body: "Split this"},
		{Path: "README.md", Line: 3, Side: "left", Body: "Was fine"},
	}}
	if _, err := client.ReviewPR(ctx, review); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	replied, resolved, err := client.RespondPR(ctx, repo, PullRequestIdentity{Number: 7}, "3", "Done", new(true))
	if err != nil || !replied || resolved == nil || !*resolved {
		t.Fatalf("RespondPR = %v, %v, %v", replied, resolved, err)
	}
	if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Title: new("Add row filter"), Ready: new(true),
		AddLabels: []string{"ready"}, RemoveLabels: []string{"wip"}, RequestReviewers: []string{"cy@example.com", "bo@example.com"}}); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	_, state, err := client.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, ExpectedHeadSHA: fakeHeadSHA, Method: "squash"})
	if err != nil || *state != domain.PullRequestStateMerged {
		t.Fatalf("MergePR = %v, %v", state, err)
	}
	_, state, err = client.MergePR(ctx, MergePRInput{Cwd: repo, Target: PullRequestIdentity{Number: 7}, Auto: true})
	if err != nil || *state != domain.PullRequestStateOpen {
		t.Fatalf("MergePR with auto-complete = %v, %v", state, err)
	}
	created, ok, err := client.CreatePR(ctx, CreatePRInput{Cwd: repo, Title: "Add filter", Body: "Filters rows", Draft: true, Labels: []string{"feature"}})
	if err != nil || !ok || created.URL != azure.URL+"/org/My%20Project/_git/web/pullrequest/8" {
		t.Fatalf("CreatePR = %+v, %v, %v", created, ok, err)
	}
	if out, err := exec.Command("git", "-C", bare, "rev-parse", "--verify", "refs/heads/add-filter").CombinedOutput(); err != nil {
		t.Fatalf("the head branch was not pushed before the pull request was created: %v\n%s", err, out)
	}

	repoPath := "/org/My%20Project/_apis/git/repositories/web"
	calls := strings.Join(azure.recorded(), "\n")
	for _, want := range []string{
		`GET /org/My%20Project/_apis/policy/evaluations?$skip=100&$top=100&artifactId=vstfs:///CodeReview/CodeReviewId/project-guid/7`,
		`GET ` + repoPath + `/pullrequests?$top=5&searchCriteria.status=abandoned`,
		`PATCH /org/My%20Project/_apis/policy/evaluations/ev-unit`,
		`POST ` + repoPath + `/pullRequests/7/threads application/json {"comments":[{"commentType":"text","content":"Split this","parentCommentId":0}],"status":"active","threadContext":{"filePath":"/src/filter.go","rightFileStart":{"line":10,"offset":1},"rightFileEnd":{"line":12,"offset":1}}}`,
		`"threadContext":{"filePath":"/README.md","leftFileStart":{"line":3,"offset":1},"leftFileEnd":{"line":3,"offset":1}}`,
		`POST ` + repoPath + `/pullRequests/7/threads application/json {"comments":[{"commentType":"text","content":"Needs tests","parentCommentId":0}]}`,
		`PUT ` + repoPath + `/pullRequests/7/reviewers/me-id application/json {"id":"me-id","vote":-5}`,
		`POST ` + repoPath + `/pullRequests/7/threads/3/comments application/json {"commentType":"text","content":"Done","parentCommentId":1}`,
		`PATCH ` + repoPath + `/pullRequests/7/threads/3 application/json {"status":"fixed"}`,
		`PATCH ` + repoPath + `/pullrequests/7 application/json {"isDraft":false,"title":"Add row filter"}`,
		`DELETE ` + repoPath + `/pullRequests/7/labels/wip`,
		`PUT ` + repoPath + `/pullRequests/7/reviewers/cy-id application/json {"id":"cy-id","vote":0}`,
		`PATCH ` + repoPath + `/pullrequests/7 application/json {"completionOptions":{"mergeStrategy":"squash"},"lastMergeSourceCommit":{"commitId":"` + fakeHeadSHA + `"},"status":"completed"}`,
		`PATCH ` + repoPath + `/pullrequests/7 application/json {"autoCompleteSetBy":{"id":"me-id"}}`,
		`POST ` + repoPath + `/pullrequests application/json {"description":"Filters rows","isDraft":true,"sourceRefName":"refs/heads/add-filter","targetRefName":"refs/heads/main","title":"Add filter"}`,
		`POST ` + repoPath + `/pullRequests/8/labels application/json {"name":"feature"}`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("Azure DevOps never received %s, got:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "reviewers/bo-id") {
		t.Errorf("requesting a reviewer who already voted reset their vote:\n%s", calls)
	}
}

func azureWorkItemJSON(id int, kind, state string, assignee any) map[string]any {
	return map[string]any{"id": id, "fields": map[string]any{
		"System.Title": "Filter crashes", "System.State": state, "System.WorkItemType": kind, "System.Description": "Steps",
		"System.Tags": "bug; ui", "System.ChangedDate": "2026-12-02T09:00:00Z", "System.AssignedTo": assignee,
	}}
}

func TestAzureDevOpsWorkItemsActAsIssues(t *testing.T) {
	t.Parallel()
	project := "/org/My%20Project/_apis/wit"
	ana := map[string]any{"displayName": "Ana", "uniqueName": "ana@example.com"}
	issueStates := []map[string]any{{"name": "To Do", "category": "Proposed"}, {"name": "Done", "category": "Completed"}, {"name": "Won't fix", "category": "Removed"}}
	azure := newFakeAzure(t, map[string]any{
		"GET " + project + "/workitemtypes": []map[string]any{
			{"name": "Task", "states": []map[string]any{{"name": "To Do", "category": "Proposed"}, {"name": "Won't fix", "category": "InProgress"}, {"name": "Done", "category": "Completed"}}},
			{"name": "Epic", "states": []map[string]any{{"name": "New", "category": "Proposed"}}},
			{"name": "Issue", "states": issueStates},
		},
		"POST " + project + "/wiql":                      map[string]any{"workItems": []map[string]any{{"id": 12}, {"id": 9}}},
		"GET " + project + "/workitems":                  []map[string]any{azureWorkItemJSON(9, "Task", "To Do", "Bo <bo@example.com>"), azureWorkItemJSON(12, "Issue", "Doing", ana)},
		"GET " + project + "/workitems/12":               azureWorkItemJSON(12, "Issue", "To Do", ana),
		"GET " + project + "/workitemtypes/Issue/states": issueStates,
		"PATCH " + project + "/workitems/12":             azureWorkItemJSON(12, "Issue", "Done", ana),
		"POST " + project + "/workItems/12/comments":     map[string]any{"commentId": 4},
		"POST " + project + "/workitems/$Issue":          azureWorkItemJSON(13, "Issue", "To Do", ana),
	})
	ctx := context.Background()
	fromCheckout := azure.client("org/My Project/web")
	fromURL := azure.client("org/My Project")
	issueURL := azure.URL + "/org/My%20Project/_workitems/edit/12"

	issues, err := fromCheckout.ListIssues(ctx, "", "open", "crash's", 10)
	if err != nil || len(issues) != 2 || issues[0].Key != "12" || issues[0].State != "Doing" || !slices.Equal(issues[0].Labels, []string{"bug", "ui"}) ||
		!slices.Equal(issues[0].Assignees, []string{"ana@example.com"}) || !slices.Equal(issues[1].Assignees, []string{"Bo <bo@example.com>"}) {
		t.Fatalf("ListIssues = %+v, %v", issues, err)
	}
	issue, err := fromURL.ReadIssue(ctx, "", issueURL)
	if err != nil || issue.URL != issueURL || issue.Scope != "org/My Project" || issue.Body != "Steps" || !slices.Equal(issue.States, []string{"To Do", "Done", "Won't fix"}) {
		t.Fatalf("ReadIssue = %+v, %v", issue, err)
	}
	closed, err := fromURL.SetIssueState(ctx, "", issueURL, "closed")
	if err != nil || closed.State != "Done" {
		t.Fatalf("SetIssueState = %+v, %v", closed, err)
	}
	if _, err := fromURL.SetIssueState(ctx, "", issueURL, "Blocked"); err == nil || !strings.Contains(err.Error(), "To Do, Done, Won't fix") {
		t.Fatalf("a state the work item type lacks returned %v", err)
	}
	if state, ok := azurePickState([]azureState{{Name: "Active", Category: "InProgress"}, {Name: "Closed", Category: "Completed"}}, "open"); !ok || state != "Active" {
		t.Fatalf("reopening an Agile issue, which has no Proposed state, picked %q", state)
	}
	if _, err := fromURL.CommentIssue(ctx, "", issueURL, "Reproduced", false); err != nil {
		t.Fatalf("CommentIssue: %v", err)
	}
	created, err := fromCheckout.CreateIssue(ctx, "", "Crash on empty input", "Steps", []string{"bug", "ui"}, []string{"ana@example.com"})
	if err != nil || created.Key != "13" || created.URL != azure.URL+"/org/My%20Project/_workitems/edit/13" {
		t.Fatalf("CreateIssue = %+v, %v", created, err)
	}

	before := len(azure.recorded())
	if _, err := fromURL.CommentIssue(ctx, "", issueURL, "Internal", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an internal comment returned %v, want ErrUnsupported", err)
	}
	if _, err := fromCheckout.CreateIssue(ctx, "", "Two owners", "", nil, []string{"ana", "bo"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a work item with two assignees returned %v, want ErrUnsupported", err)
	}
	if extra := azure.recorded()[before:]; len(extra) != 0 {
		t.Fatalf("unsupported operations reached Azure DevOps: %v", extra)
	}

	calls := strings.Join(azure.recorded(), "\n")
	for _, want := range []string{
		`POST ` + project + `/wiql?$top=10 application/json {"query":"SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project AND (([System.WorkItemType] = 'Task' AND [System.State] NOT IN ('Done')) OR [System.WorkItemType] = 'Epic' OR ([System.WorkItemType] = 'Issue' AND [System.State] NOT IN ('Done', 'Won''t fix'))) AND [System.Title] CONTAINS 'crash''s' ORDER BY [System.ChangedDate] DESC"}`,
		`PATCH ` + project + `/workitems/12 application/json-patch+json [{"op":"add","path":"/fields/System.State","value":"Done"}]`,
		`POST ` + project + `/workItems/12/comments?format=markdown application/json {"text":"Reproduced"}`,
		`POST ` + project + `/workitems/$Issue application/json-patch+json [{"op":"add","path":"/fields/System.Title","value":"Crash on empty input"},{"op":"add","path":"/fields/System.Description","value":"Steps"},{"op":"add","path":"/fields/System.Tags","value":"bug; ui"},{"op":"add","path":"/fields/System.AssignedTo","value":"ana@example.com"}]`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("Azure DevOps never received %s, got:\n%s", want, calls)
		}
	}
	if strings.Count(calls, "PATCH ") != 1 {
		t.Errorf("a refused state change was still sent:\n%s", calls)
	}
}

func TestAzureSetIssueStateOpenPreservesInProgressAndShortRemoteUsesProjectScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const project = "/org/web/_apis/wit"
	ana := map[string]any{"displayName": "Ana", "uniqueName": "ana@example.com"}
	agileStates := []map[string]any{
		{"name": "New", "category": "Proposed"},
		{"name": "Active", "category": "InProgress"},
		{"name": "Closed", "category": "Completed"},
	}
	azure := newFakeAzure(t, map[string]any{
		"GET " + project + "/workitemtypes":              []map[string]any{{"name": "Issue", "states": agileStates}},
		"POST " + project + "/wiql":                      map[string]any{"workItems": []map[string]any{}},
		"GET " + project + "/workitems/55":               azureWorkItemJSON(55, "Issue", "Active", ana),
		"GET " + project + "/workitemtypes/Issue/states": agileStates,
	})
	remote, err := ParseRemote("https://dev.azure.com/org/_git/web")
	if err != nil || remote.Repository != "org/web/web" {
		t.Fatalf("ParseRemote shortened Azure URL = %+v, %v", remote, err)
	}
	client := azure.client(remote.Repository)
	if _, err := client.ListIssues(ctx, "", "open", "", 10); err != nil {
		t.Fatalf("ListIssues with expanded shortened Azure remote: %v", err)
	}
	item, err := client.SetIssueState(ctx, "", "55", "open")
	if err != nil || item.State != "Active" {
		t.Fatalf("SetIssueState open on Active work item = %+v, %v; want Active no-op", item, err)
	}
	if calls := strings.Join(azure.recorded(), "\n"); strings.Contains(calls, "PATCH ") {
		t.Fatalf("SetIssueState open regressed an InProgress work item with a PATCH:\n%s", calls)
	}
}

func TestAzureReadPRConcurrentSubRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			delay = 40 * time.Millisecond
			repo  = "/org/My%20Project/_apis/git/repositories/web"
		)
		var inFlight, maxInFlight atomic.Int32
		httpClient := &http.Client{Transport: forgeTestTransport(func(w http.ResponseWriter, r *http.Request) {
			defer trackMaxInFlight(&inFlight, &maxInFlight)()
			time.Sleep(delay)
			switch r.URL.EscapedPath() {
			case repo + "/pullrequests/7":
				_ = json.NewEncoder(w).Encode(azurePullRequest(7, "active", false))
			case repo + "/pullRequests/7/statuses":
				_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "value": []map[string]any{
					{"id": 1, "iterationId": 2, "state": "succeeded", "context": map[string]any{"genre": "ci", "name": "unit"}},
				}})
			case repo + "/pullRequests/7/iterations":
				_ = json.NewEncoder(w).Encode(map[string]any{"count": 2, "value": []map[string]any{{"id": 1}, {"id": 2}}})
			case "/org/My%20Project/_apis/policy/evaluations":
				_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "value": []map[string]any{
					azurePolicy("ev-1", azureBuildPolicy, "approved", map[string]any{"displayName": "build"}, map[string]any{"buildId": 41}, true),
				}})
			case repo + "/pullRequests/7/threads":
				_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "value": []map[string]any{
					{"id": 3, "status": "active", "comments": []map[string]any{{"id": 1, "content": "Needs test", "commentType": "text"}}},
				}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})}

		host := "forge.example"
		client := newAzureClient(httpClient, Remote{Kind: KindAzureDevOps, Host: host, Repository: "org/My Project/web", WebURL: "https://forge.example"}, Credential{Secret: "azure-pat"})

		start := time.Now()
		pr, err := client.ReadPR(t.Context(), "", PullRequestIdentity{Number: 7}, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadPR: %v", err)
		}
		if maxInFlight.Load() < 3 || elapsed >= 4*delay {
			t.Fatalf("Azure ReadPR did not run sub-requests concurrently: maxInFlight=%d elapsed=%v", maxInFlight.Load(), elapsed)
		}
		if pr.ChecksPassed != 2 || pr.CommentCount != 1 || pr.UnresolvedThreads != 1 {
			t.Fatalf("unexpected Azure PR result: %+v", pr)
		}
	})
}
