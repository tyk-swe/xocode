package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

const jiraDescription = `{"type":"doc","version":1,"content":[
	{"type":"paragraph","content":[{"type":"text","text":"Crashes on "},{"type":"text","text":"empty","marks":[{"type":"strong"}]},
		{"type":"text","text":" input, see "},{"type":"text","text":"the log","marks":[{"type":"link","attrs":{"href":"https://ci.example/1"}}]},
		{"type":"hardBreak"},{"type":"mention","attrs":{"id":"5b10","text":"@Ana Lima"}}]},
	{"type":"orderedList","attrs":{"order":3},"content":[
		{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"open"}]}]},
		{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"filter","marks":[{"type":"code"},{"type":"link","attrs":{"href":"https://ci.example/2"}}]}]}]}]},
	{"type":"codeBlock","attrs":{"language":"go"},"content":[{"type":"text","text":"panic(1)"}]},
	{"type":"mediaSingle","content":[{"type":"media","attrs":{"id":"m1","type":"file"}}]}]}`

func jiraIssueJSON(key, status, category string) map[string]any {
	return map[string]any{
		"id": "10007", "key": key,
		"fields": map[string]any{
			"summary": "Filter crashes", "labels": []string{"bug"}, "updated": "2026-12-01T10:00:00.000+0000",
			"status":      map[string]any{"name": status, "statusCategory": map[string]any{"key": category}},
			"assignee":    map[string]any{"accountId": "5b10", "displayName": "Ana Lima"},
			"description": json.RawMessage(jiraDescription),
		},
		"transitions": []map[string]any{
			{"id": "21", "name": "Stop progress", "to": map[string]any{"name": "To Do", "statusCategory": map[string]any{"key": "new"}}},
			{"id": "31", "name": "Resolve", "to": map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}}},
		},
	}
}

func newFakeJira(t *testing.T) *trackerFake {
	t.Helper()
	f := &trackerFake{}
	resolved := jiraIssueJSON("WEB-6", "Done", "done")
	resolved["transitions"] = []map[string]any{{"id": "41", "name": "Reopen", "to": map[string]any{"name": "In Progress", "statusCategory": map[string]any{"key": "indeterminate"}}}}
	inProgress := jiraIssueJSON("WEB-5", "In Progress", "indeterminate")
	inProgress["transitions"] = []map[string]any{
		{"id": "51", "name": "Open", "to": map[string]any{"name": "Open", "statusCategory": map[string]any{"key": "new"}}},
		{"id": "52", "name": "Review", "to": map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}}},
		{"id": "53", "name": "Request review", "to": map[string]any{"name": "Review", "statusCategory": map[string]any{"key": "indeterminate"}}},
		{"id": "54", "name": "Close", "to": map[string]any{"name": "Pending review", "statusCategory": map[string]any{"key": "indeterminate"}}},
	}
	routes := map[string]any{
		"GET /rest/api/3/issue/WEB-5":                     inProgress,
		"GET /rest/api/3/issue/OPS-2":                     jiraIssueJSON("OPS-2", "To Do", "new"),
		"GET /rest/api/3/issue/WEB-4":                     jiraIssueJSON("OPS-12", "To Do", "new"),
		"POST /rest/api/3/issue/WEB-5/transitions":        nil,
		"GET /rest/api/3/myself":                          map[string]any{"accountId": "5b12"},
		"GET /rest/api/3/project/WEB":                     map[string]any{"key": "WEB"},
		"POST /rest/api/3/search/jql":                     map[string]any{"issues": []any{jiraIssueJSON("WEB-7", "In Progress", "indeterminate")}},
		"GET /rest/api/3/issue/WEB-7":                     jiraIssueJSON("WEB-7", "In Progress", "indeterminate"),
		"GET /rest/api/3/issue/WEB-8":                     jiraIssueJSON("WEB-8", "To Do", "new"),
		"GET /rest/api/3/issue/WEB-6":                     resolved,
		"POST /rest/api/3/issue/WEB-6/transitions":        nil,
		"GET /rest/api/3/issue/createmeta/WEB/issuetypes": map[string]any{"issueTypes": []map[string]any{{"id": "10003", "name": "Sub-task", "subtask": true}, {"id": "10002", "name": "Bug"}, {"id": "10001", "name": "Task"}}},
		"GET /rest/api/3/user/assignable/search":          []map[string]any{{"accountId": "5b10", "displayName": "Ana Lima", "emailAddress": "ana@example.com"}, {"accountId": "5b11", "displayName": "Anabel Ruiz"}},
		"POST /rest/api/3/issue":                          map[string]any{"id": "10008", "key": "WEB-8"},
		"POST /rest/api/3/issue/WEB-7/comment":            map[string]any{"id": "100"},
		"POST /rest/api/3/issue/WEB-7/transitions":        nil,
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.record(strings.TrimSpace(r.Method + " " + r.URL.EscapedPath() + "?" + r.URL.RawQuery + " " + string(body)))
		if user, pass, ok := r.BasicAuth(); r.Host != "team.atlassian.net" || !ok || user != "me@example.com" || pass != "jira-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/rest/api/3/user/assignable/search" && r.URL.Query().Has("accountId") {
			_, _ = io.WriteString(w, `[{"accountId":"5b13","displayName":"Bo Park"}]`)
			return
		}
		if r.URL.Path == "/rest/api/3/issue" && strings.Contains(string(body), "Flaky") {
			_, _ = io.WriteString(w, `{"id":"10009","key":"WEB-9"}`)
			return
		}
		reply, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errorMessages":["No project could be found with key 'OPS'."],"errors":{}}`)
			return
		}
		if reply == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(f.Close)
	return f
}

func newJiraForTest(t *testing.T, f *trackerFake, site, project string) Tracker {
	t.Helper()
	tracker, err := JiraTracker(site, project, "me@example.com")
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewTracker(f.client(), tracker, "jira-token")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func sameJSON(got, want string) bool {
	var a, b any
	return json.Unmarshal([]byte(got), &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

func jiraCall(calls []string, prefix string) (string, bool) {
	i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix+" ") })
	if i < 0 {
		return "", false
	}
	return strings.TrimPrefix(calls[i], prefix+" "), true
}

func TestJiraTrackerListsReadsFilesCommentsAndMovesProjectIssues(t *testing.T) {
	t.Parallel()
	jira := newFakeJira(t)
	client := newJiraForTest(t, jira, "team", "web")
	ctx := context.Background()

	if err := client.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := newJiraForTest(t, jira, "https://team.atlassian.net/jira/your-work", "OPS").Verify(ctx); err == nil || !strings.Contains(err.Error(), "No project could be found with key 'OPS'.") {
		t.Fatalf("Verify for a project the account cannot see returned %v", err)
	}

	stale, err := NewTracker(jira.client(), domain.IssueTracker{Kind: domain.IssueTrackerJira, Scope: "WEB", Site: "https://team.atlassian.net", Email: "me@example.com"}, "stale")
	if err != nil {
		t.Fatal(err)
	}
	if err := stale.Verify(ctx); err == nil || !strings.Contains(err.Error(), "/rest/api/3/myself") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Verify with a rejected token returned %v", err)
	}

	html := &trackerFake{Server: httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>Log in</html>")
	}))}
	t.Cleanup(html.Close)
	if err := newJiraForTest(t, html, "team", "web").Verify(ctx); err == nil {
		t.Fatal("Verify accepted a login page")
	}
	if _, err := newJiraForTest(t, html, "team", "web").CommentIssue(ctx, "", "WEB-7", "Seen", false); err == nil {
		t.Fatal("a comment answered by a login page was reported as posted")
	}

	listed, err := client.ListIssues(ctx, "", "closed", `crash "empty" (timeout`, 10)
	if err != nil || len(listed) != 1 || listed[0].Key != "WEB-7" || listed[0].Host != "team.atlassian.net" || listed[0].Scope != "WEB" ||
		listed[0].URL != "https://team.atlassian.net/browse/WEB-7" || !slices.Equal(listed[0].Assignees, []string{"Ana Lima"}) {
		t.Fatalf("ListIssues = %+v, %v", listed, err)
	}

	read, err := client.ReadIssue(ctx, "", "https://team.atlassian.net/browse/WEB-7")
	wantBody := "Crashes on **empty** input, see [the log](https://ci.example/1)\n@Ana Lima\n\n3. open\n4. [`filter`](https://ci.example/2)\n\n```go\npanic(1)\n```\n\n" + adfAttachment
	if err != nil || read.Body != wantBody || read.State != "In Progress" || !slices.Equal(read.States, []string{"In Progress", "To Do", "Done"}) {
		t.Fatalf("ReadIssue by URL = %+v, %v\nwant body %q", read, err, wantBody)
	}

	before := len(jira.recorded())
	for _, ref := range []string{"https://other.atlassian.net/browse/WEB-7", "https://linear.app/team/issue/WEB-7/x", "7"} {
		if _, err := client.ReadIssue(ctx, "", ref); err == nil {
			t.Errorf("ReadIssue(%q) succeeded", ref)
		}
	}
	if _, err := client.CreateIssue(ctx, "", "Two owners", "", nil, []string{"ana", "bo"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an issue with two assignees returned %v, want ErrUnsupported", err)
	}
	if _, err := client.CommentIssue(ctx, "", "WEB-7", "Internal", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an internal comment returned %v, want ErrUnsupported", err)
	}
	if extra := jira.recorded()[before:]; len(extra) != 0 {
		t.Fatalf("refused requests reached Jira: %v", extra)
	}

	created, err := client.CreateIssue(ctx, "", "Crash on empty input", "Steps:\n\n- open **list**\n- clear `filter`\n\nSee [log](https://ci.example/2) for List<String>", []string{"bug"}, []string{"ana@example.com"})
	if err != nil || created.Key != "WEB-8" || created.URL != "https://team.atlassian.net/browse/WEB-8" {
		t.Fatalf("CreateIssue = %+v, %v", created, err)
	}
	if _, err := client.CommentIssue(ctx, "", "web-7", "Reproduced", false); err != nil {
		t.Fatalf("CommentIssue: %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "WEB-7", "Blocked"); err == nil || !strings.Contains(err.Error(), "To Do, Done") {
		t.Fatalf("an unreachable state returned %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "WEB-7", "closed"); err != nil {
		t.Fatalf("SetIssueState closed: %v", err)
	}
	for key, state := range map[string]string{"WEB-7": "open", "WEB-8": "reopen", "WEB-6": "closed"} {
		if item, err := client.SetIssueState(ctx, "", key, state); err != nil || item.Key != key {
			t.Fatalf("SetIssueState %s %s = %+v, %v", key, state, item, err)
		}
	}
	if reopened, err := client.SetIssueState(ctx, "", "WEB-6", "open"); err != nil || reopened.Key != "WEB-6" {
		t.Fatalf("reopening a resolved issue = %+v, %v", reopened, err)
	}
	if _, err := client.SetIssueState(ctx, "", "WEB-5", "open"); err != nil {
		t.Fatalf("SetIssueState open on an issue in progress: %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "WEB-5", "Review"); err != nil {
		t.Fatalf("SetIssueState Review: %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "WEB-5", "close"); err != nil {
		t.Fatalf("SetIssueState close: %v", err)
	}
	for _, refused := range []func() error{
		func() error { _, err := client.CommentIssue(ctx, "", "OPS-2", "Mine now", false); return err },
		func() error { _, err := client.SetIssueState(ctx, "", "OPS-2", "closed"); return err },
		func() error { _, err := client.CommentIssue(ctx, "", "WEB-4", "Moved away", false); return err },
		func() error { _, err := client.SetIssueState(ctx, "", "WEB-4", "closed"); return err },
	} {
		if err := refused(); err == nil || !strings.Contains(err.Error(), "WEB") {
			t.Fatalf("a change to an issue outside the project returned %v", err)
		}
	}
	if _, err := client.CreateIssue(ctx, "", "Hand over", "", nil, []string{"5b13"}); err != nil {
		t.Fatalf("CreateIssue for an account ID: %v", err)
	}
	flaky, err := client.CreateIssue(ctx, "", "Flaky test", "", nil, nil)
	if err != nil || flaky.Key != "WEB-9" || flaky.URL != "https://team.atlassian.net/browse/WEB-9" {
		t.Fatalf("an issue Jira created but could not read back = %+v, %v", flaky, err)
	}

	calls := jira.recorded()
	for prefix, want := range map[string]string{
		"POST /rest/api/3/search/jql?": `{"jql":"project = \"WEB\" AND statusCategory = Done AND text ~ \"crash \\\\\\\"empty\\\\\\\" \\\\(timeout\" ORDER BY updated DESC","maxResults":10,"fields":["summary","status","labels","assignee","updated"]}`,
		"POST /rest/api/3/issue?": `{"fields":{"project":{"key":"WEB"},"issuetype":{"id":"10001"},"summary":"Crash on empty input","labels":["bug"],"assignee":{"accountId":"5b10"},
			"description":{"type":"doc","version":1,"content":[
				{"type":"paragraph","content":[{"type":"text","text":"Steps:"}]},
				{"type":"bulletList","content":[
					{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"open "},{"type":"text","text":"list","marks":[{"type":"strong"}]}]}]},
					{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"clear "},{"type":"text","text":"filter","marks":[{"type":"code"}]}]}]}]},
				{"type":"paragraph","content":[{"type":"text","text":"See "},{"type":"text","text":"log","marks":[{"type":"link","attrs":{"href":"https://ci.example/2"}}]},
					{"type":"text","text":" for List"},{"type":"text","text":"<String>"}]}]}}}`,
		"POST /rest/api/3/issue/WEB-7/comment?":     `{"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Reproduced"}]}]}}`,
		"POST /rest/api/3/issue/WEB-7/transitions?": `{"transition":{"id":"31"}}`,
		"POST /rest/api/3/issue/WEB-6/transitions?": `{"transition":{"id":"41"}}`,
		"POST /rest/api/3/issue/WEB-5/transitions?": `{"transition":{"id":"53"}}`,
	} {
		if got, ok := jiraCall(calls, strings.TrimSuffix(prefix, " ")); !ok || !sameJSON(got, want) {
			t.Errorf("Jira received %s %s, want %s", prefix, got, want)
		}
	}
	if !slices.Contains(calls, "GET /rest/api/3/user/assignable/search?maxResults=1000&project=WEB&query=ana%40example.com") {
		t.Errorf("the assignee was not looked up among the project's assignable people:\n%s", strings.Join(calls, "\n"))
	}
	if !slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, `"assignee":{"accountId":"5b13"}`) }) {
		t.Errorf("an assignee given by account ID was not looked up by it:\n%s", strings.Join(calls, "\n"))
	}
	if !slices.Contains(calls, `POST /rest/api/3/issue/WEB-5/transitions? {"transition":{"id":"52"}}`) {
		t.Errorf("close did not take the transition into a done status:\n%s", strings.Join(calls, "\n"))
	}
	if strings.Count(strings.Join(calls, "\n"), "/transitions") != 4 || strings.Count(strings.Join(calls, "\n"), "/comment") != 1 {
		t.Errorf("a refused state change was still sent:\n%s", strings.Join(calls, "\n"))
	}
}

func TestJiraTrackerOnlyTalksToAJiraCloudSiteOverHTTPS(t *testing.T) {
	t.Parallel()
	for _, site := range []string{"http://team.atlassian.net", "https://me:pw@team.atlassian.net", "https://intranet", "not a site", ""} {
		if _, err := JiraTracker(site, "WEB", "me@example.com"); err == nil {
			t.Errorf("JiraTracker accepted the site %q", site)
		}
	}
	for site, want := range map[string]string{
		"team":                                   "https://team.atlassian.net",
		"Team.Atlassian.net":                     "https://team.atlassian.net",
		"https://team.atlassian.net/jira/boards": "https://team.atlassian.net",
		"https://jira.example.com":               "https://jira.example.com",
	} {
		if tracker, err := JiraTracker(site, "WEB", "me@example.com"); err != nil || tracker.Site != want {
			t.Errorf("JiraTracker(%q) = %+v, %v, want site %s", site, tracker, err, want)
		}
	}
}

func TestJiraBodiesStayValidADFAndReadBackIntact(t *testing.T) {
	t.Parallel()
	written, err := json.Marshal(markdownToADF("- # Reproduction\n- > quoted\n\n  ***\n\n> ---\n> # Note\n\n![](https://ci.example/shot.png) and ![screenshot](https://ci.example/2.png)"))
	want := `{"type":"doc","version":1,"content":[
		{"type":"bulletList","content":[
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Reproduction"}]}]},
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"quoted"}]}]}]},
		{"type":"blockquote","content":[{"type":"paragraph","content":[{"type":"text","text":"Note"}]}]},
		{"type":"paragraph","content":[
			{"type":"text","text":"https://ci.example/shot.png","marks":[{"type":"link","attrs":{"href":"https://ci.example/shot.png"}}]},
			{"type":"text","text":" and "},
			{"type":"text","text":"screenshot","marks":[{"type":"link","attrs":{"href":"https://ci.example/2.png"}}]}]}]}`
	if err != nil || !sameJSON(string(written), want) {
		t.Fatalf("markdownToADF wrote %s, %v", written, err)
	}

	stored := `{"type":"doc","version":1,"content":[
		{"type":"paragraph","content":[{"type":"text","text":"run "},{"type":"text","text":"a ` + "`b`" + ` c","marks":[{"type":"code"}]},{"type":"text","text":" then "},{"type":"text","text":"` + "`x" + `","marks":[{"type":"code"}]}]},
		{"type":"codeBlock","content":[{"type":"text","text":"` + "```\\nnested\\n```" + `"}]}]}`
	markdown := adfToMarkdown(json.RawMessage(stored))
	if back, err := json.Marshal(markdownToADF(markdown)); err != nil || !sameJSON(string(back), stored) {
		t.Fatalf("code with backticks read back as %q, which writes %s", markdown, back)
	}
	due := adfToMarkdown(json.RawMessage(`{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Due "},{"type":"date","attrs":{"timestamp":"1767225600000"}}]}]}`))
	if due != "Due 2026-01-01" {
		t.Fatalf("a date read back as %q", due)
	}
	checklist := adfToMarkdown(json.RawMessage(`{"type":"doc","version":1,"content":[
		{"type":"taskList","attrs":{"localId":"l"},"content":[
			{"type":"taskItem","attrs":{"localId":"a","state":"DONE"},"content":[{"type":"text","text":"Write tests"}]},
			{"type":"taskItem","attrs":{"localId":"b","state":"TODO"},"content":[{"type":"text","text":"Ship"}]}]},
		{"type":"blockCard","attrs":{"url":"https://ci.example/run/1"}}]}`))
	if checklist != "- [x] Write tests\n- [ ] Ship\n\nhttps://ci.example/run/1" {
		t.Fatalf("a checklist and a card read back as %q", checklist)
	}
	expanded := adfToMarkdown(json.RawMessage(`{"type":"doc","version":1,"content":[{"type":"expand","attrs":{"title":"Expected"},"content":[{"type":"paragraph","content":[{"type":"text","text":"No crash"}]}]}]}`))
	if expanded != "**Expected**\n\nNo crash" {
		t.Fatalf("an expand section read back as %q", expanded)
	}

	for markdown, want := range map[string]string{
		`Use \*literal\* &amp; AT&amp;T`: `{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Use *literal* & AT&T"}]}]}`,
		"> ---":                          `{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"> ---"}]}]}`,
		"<!--\nexpected result -->":      `{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"<!--\nexpected result -->"}]}]}`,
		"[a](https://x.example/?x=1&amp;y=2) <me@example.com>": `{"type":"doc","version":1,"content":[{"type":"paragraph","content":[
			{"type":"text","text":"a","marks":[{"type":"link","attrs":{"href":"https://x.example/?x=1&y=2"}}]},{"type":"text","text":" "},
			{"type":"text","text":"me@example.com","marks":[{"type":"link","attrs":{"href":"mailto:me@example.com"}}]}]}]}`,
	} {
		if got, err := json.Marshal(markdownToADF(markdown)); err != nil || !sameJSON(string(got), want) {
			t.Errorf("markdownToADF(%q) wrote %s, want %s", markdown, got, want)
		}
	}
}

func TestJiraListIssuesMatchesExactKeyAndFallsBackWhenKeyRejected(t *testing.T) {
	t.Parallel()
	var jqls []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			JQL string `json:"jql"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		jqls = append(jqls, body.JQL)
		if strings.Contains(body.JQL, `key = "NOPE-99"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errorMessages":["An issue with key 'NOPE-99' does not exist for field 'key'."]}`))
			return
		}
		if strings.Contains(body.JQL, `key = "RATE-429"`) {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errorMessages":["Rate limit exceeded"]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issues": []map[string]any{jiraIssueJSON("WEB-7", "In Progress", "indeterminate")},
		})
	}))
	t.Cleanup(srv.Close)

	client := newJiraForTest(t, &trackerFake{Server: srv}, "team", "WEB")
	items, err := client.ListIssues(context.Background(), "", "open", "web-7", 10)
	if err != nil || len(items) != 1 || items[0].Key != "WEB-7" {
		t.Fatalf("ListIssues exact key = %+v, %v", items, err)
	}
	if len(jqls) != 1 || !strings.Contains(jqls[0], `(key = "WEB-7" OR text ~ "web\\-7")`) {
		t.Fatalf("expected exact key OR clause in JQL, got %v", jqls)
	}

	items2, err := client.ListIssues(context.Background(), "", "open", "NOPE-99", 10)
	if err != nil || len(items2) != 1 {
		t.Fatalf("ListIssues fallback after key rejection = %+v, %v", items2, err)
	}
	if len(jqls) != 3 || !strings.Contains(jqls[1], `key = "NOPE-99"`) || strings.Contains(jqls[2], `key = `) {
		t.Fatalf("expected fallback retry without key clause, got %v", jqls)
	}

	_, rlErr := client.ListIssues(context.Background(), "", "open", "RATE-429", 10)
	var rl *RateLimitError
	if !errors.As(rlErr, &rl) {
		t.Fatalf("expected *RateLimitError on 429, got %v", rlErr)
	}
	if len(jqls) != 4 {
		t.Fatalf("HTTP 429 must not trigger a fallback retry, got %d requests (%v)", len(jqls), jqls)
	}
}

func TestJiraMultiScopeAndUpdateIssue(t *testing.T) {
	t.Parallel()
	var verifiedProjects []string
	var lastJQL string
	var putBody map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "me-1"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/rest/api/3/project/"):
			key := strings.TrimPrefix(r.URL.Path, "/rest/api/3/project/")
			verifiedProjects = append(verifiedProjects, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"key": key})
		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/search/jql":
			var req struct {
				JQL string `json:"jql"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			lastJQL = req.JQL
			_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/OPS-4":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key": "OPS-4",
				"fields": map[string]any{
					"summary": "Updated Jira",
					"status":  map[string]any{"name": "To Do", "statusCategory": map[string]any{"key": "new"}},
					"labels":  []string{"ops"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/user/assignable/search":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"accountId": "acc-42", "displayName": "Ana", "emailAddress": "ana@example.com"},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/rest/api/3/issue/OPS-4":
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	site, _ := jiraSite("team")
	siteClient := newJiraClient(srv.Client(), site, []string{"WEB", "OPS"}, "me@example.com", "tok")
	siteClient.api.base = srv.URL

	if err := siteClient.Verify(context.Background()); err != nil {
		t.Fatalf("Verify multi-scope Jira: %v", err)
	}
	if !slices.Equal(verifiedProjects, []string{"WEB", "OPS"}) {
		t.Fatalf("Verify checked projects %v, want [WEB OPS]", verifiedProjects)
	}
	if _, err := siteClient.ListIssues(context.Background(), "", "open", "", 10); err != nil {
		t.Fatalf("ListIssues multi-scope Jira: %v", err)
	}
	if !strings.Contains(lastJQL, `project IN ("WEB", "OPS")`) {
		t.Fatalf("multi-scope Jira JQL = %q", lastJQL)
	}

	title := "Updated Jira"
	body := "Details here"
	labels := []string{"ops"}
	assignees := []string{"ana@example.com"}
	updated, err := siteClient.UpdateIssue(context.Background(), "", "OPS-4", UpdateIssueInput{
		Title: &title, Body: &body, Labels: &labels, Assignees: &assignees,
	})
	if err != nil || updated.Key != "OPS-4" || updated.Title != "Updated Jira" {
		t.Fatalf("Jira UpdateIssue = %+v, %v", updated, err)
	}
	rawPut, _ := json.Marshal(putBody)
	for _, want := range []string{`"summary":"Updated Jira"`, `"labels":["ops"]`, `"assignee":{"accountId":"acc-42"}`, `"Details here"`} {
		if !strings.Contains(string(rawPut), want) {
			t.Fatalf("Jira PUT body = %s, missing %s", rawPut, want)
		}
	}

	two := []string{"ana", "bo"}
	if _, err := siteClient.UpdateIssue(context.Background(), "", "OPS-4", UpdateIssueInput{Assignees: &two}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Jira UpdateIssue with 2 assignees = %v, want ErrUnsupported", err)
	}
}
