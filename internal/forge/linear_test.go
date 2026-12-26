package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

type trackerFake struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
}

func (f *trackerFake) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *trackerFake) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *trackerFake) client() *http.Client {
	transport := f.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.Listener.Addr().String())
	}
	return &http.Client{Transport: transport}
}

var graphQLOperation = regexp.MustCompile(`^(?:query|mutation) (\w+)`)

func linearIssueJSON(id, identifier, title, state, stateType string) map[string]any {
	return map[string]any{
		"id": id, "identifier": identifier, "title": title, "url": "https://linear.app/team/issue/" + identifier + "/slug",
		"updatedAt": "2026-12-01T10:00:00.000Z", "state": map[string]any{"name": state, "type": stateType},
		"team": map[string]any{"key": "ENG", "states": map[string]any{"nodes": []map[string]any{
			{"id": "s-done", "name": "Done", "type": "completed", "position": 5},
			{"id": "s-progress", "name": "In Progress", "type": "started", "position": 3},
			{"id": "s-canceled", "name": "Canceled", "type": "canceled", "position": 6},
			{"id": "s-todo", "name": "Todo", "type": "unstarted", "position": 2},
			{"id": "s-backlog", "name": "Backlog", "type": "backlog", "position": 1},
		}}},
		"assignee":    map[string]any{"displayName": "bo"},
		"labels":      map[string]any{"nodes": []map[string]any{{"name": "Bug"}}},
		"description": "Steps",
	}
}

func newFakeLinear(t *testing.T) *trackerFake {
	t.Helper()
	f := &trackerFake{}
	team := map[string]any{"teams": map[string]any{"nodes": []map[string]any{{
		"id":      "team-eng",
		"labels":  map[string]any{"nodes": []map[string]any{{"id": "l-bug", "name": "Bug"}, {"id": "l-feature", "name": "Feature"}}},
		"members": map[string]any{"nodes": []map[string]any{{"id": "u-ana", "name": "Ana Lima", "displayName": "ana", "email": "ana@example.com"}, {"id": "u-bo", "name": "Bo Park", "displayName": "bo", "email": "bo@example.com"}}},
	}}}, "issueLabels": map[string]any{"nodes": []map[string]any{{"id": "l-security", "name": "Security"}}}}
	replies := map[string]any{
		"XoTeam":          team,
		"XoIssues":        map[string]any{"issues": map[string]any{"nodes": []any{linearIssueJSON("i-2", "ENG-2", "Filter crashes", "In Progress", "started")}}},
		"XoIssue":         map[string]any{"issue": linearIssueJSON("i-2", "ENG-2", "Filter crashes", "In Progress", "started")},
		"XoIssueCreate":   map[string]any{"issueCreate": map[string]any{"success": true, "issue": linearIssueJSON("i-9", "ENG-9", "Crash on empty input", "Todo", "unstarted")}},
		"XoCommentCreate": map[string]any{"commentCreate": map[string]any{"success": true}},
		"XoIssueUpdate":   map[string]any{"issueUpdate": map[string]any{"success": true, "issue": linearIssueJSON("i-2", "ENG-2", "Filter crashes", "Done", "completed")}},
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		operation := graphQLOperation.FindStringSubmatch(strings.TrimSpace(req.Query))
		variables, _ := json.Marshal(req.Variables)
		if len(operation) < 2 {
			t.Errorf("a Linear request without a named operation: %s", req.Query)
			return
		}
		f.record(operation[1] + " " + string(variables))
		if r.Host != "api.linear.app" || r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "lin_api_key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Authentication required, not authenticated"}]}`))
			return
		}
		if operation[1] == "XoTeam" && req.Variables["key"] != "ENG" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"teams": map[string]any{"nodes": []any{}}, "issueLabels": map[string]any{"nodes": []any{}}}})
			return
		}
		if operation[1] == "XoIssue" && req.Variables["id"] == "OPS-3" {
			ops := linearIssueJSON("i-3", "OPS-3", "Pager noise", "Todo", "unstarted")
			ops["team"] = map[string]any{"key": "OPS", "states": map[string]any{"nodes": []any{}}}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"issue": ops}})
			return
		}
		if operation[1] == "XoIssue" && req.Variables["id"] == "ENG-5" {
			named := linearIssueJSON("i-5", "ENG-5", "Search", "In Progress", "started")
			named["team"] = map[string]any{"key": "ENG", "states": map[string]any{"nodes": []map[string]any{
				{"id": "s-open", "name": "Open", "type": "unstarted", "position": 0},
				{"id": "s-progress", "name": "In Progress", "type": "started", "position": 3},
				{"id": "s-closed", "name": "Closed", "type": "started", "position": 4},
				{"id": "s-done", "name": "Done", "type": "completed", "position": 5},
			}}}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"issue": named}})
			return
		}
		if operation[1] == "XoIssue" && req.Variables["id"] == "ENG-404" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Entity not found: Issue"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": replies[operation[1]]})
	}))
	t.Cleanup(f.Close)
	return f
}

func newLinearForTest(t *testing.T, f *trackerFake, team, key string) Tracker {
	t.Helper()
	tracker, err := LinearTracker(team)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewTracker(f.client(), tracker, key)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestLinearTrackerListsReadsFilesCommentsAndMovesTeamIssues(t *testing.T) {
	t.Parallel()
	linear := newFakeLinear(t)
	client := newLinearForTest(t, linear, "eng", "lin_api_key")
	ctx := context.Background()

	if err := client.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := newLinearForTest(t, linear, "OPS", "lin_api_key").Verify(ctx); err == nil || !strings.Contains(err.Error(), "OPS") {
		t.Fatalf("Verify for a team the key cannot see returned %v", err)
	}
	if err := newLinearForTest(t, linear, "ENG", "wrong").Verify(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Verify with a rejected key returned %v", err)
	}

	listed, err := client.ListIssues(ctx, "", "open", " crash ", 5)
	if err != nil || len(listed) != 1 || listed[0].Key != "ENG-2" || listed[0].Host != "linear.app" || listed[0].Scope != "ENG" ||
		listed[0].State != "In Progress" || !slices.Equal(listed[0].Labels, []string{"Bug"}) || !slices.Equal(listed[0].Assignees, []string{"bo"}) {
		t.Fatalf("ListIssues = %+v, %v", listed, err)
	}
	if _, err := client.ListIssues(ctx, "", "stale", "", 5); err == nil {
		t.Fatal("an unknown state filter was accepted")
	}

	read, err := client.ReadIssue(ctx, "", "https://linear.app/team/issue/ENG-2/filter-crashes")
	if err != nil || read.Body != "Steps" || !slices.Equal(read.States, []string{"Backlog", "Todo", "In Progress", "Done", "Canceled"}) {
		t.Fatalf("ReadIssue by URL = %+v, %v", read, err)
	}
	if _, err := client.ReadIssue(ctx, "", "eng-404"); err == nil || !strings.Contains(err.Error(), "Entity not found") {
		t.Fatalf("reading a missing issue returned %v", err)
	}
	if _, err := client.ReadIssue(ctx, "", "https://linear.app/other/issue/ENG-2/filter-crashes"); err == nil || !strings.Contains(err.Error(), "other") {
		t.Fatalf("an issue URL from another Linear workspace returned %v", err)
	}

	before := len(linear.recorded())
	if _, err := client.CreateIssue(ctx, "", "Two owners", "", nil, []string{"ana", "bo"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an issue with two assignees returned %v, want ErrUnsupported", err)
	}
	if _, err := client.CommentIssue(ctx, "", "ENG-2", "Internal", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an internal comment returned %v, want ErrUnsupported", err)
	}
	if extra := linear.recorded()[before:]; len(extra) != 0 {
		t.Fatalf("unsupported operations reached Linear: %v", extra)
	}
	if _, err := client.CreateIssue(ctx, "", "Crash", "", []string{"Regression"}, nil); err == nil || !strings.Contains(err.Error(), "Regression") {
		t.Fatalf("an unknown label returned %v", err)
	}
	created, err := client.CreateIssue(ctx, "", "Crash on empty input", "Steps", []string{"bug", "security"}, []string{"ana@example.com"})
	if err != nil || created.Key != "ENG-9" || created.URL != "https://linear.app/team/issue/ENG-9/slug" {
		t.Fatalf("CreateIssue = %+v, %v", created, err)
	}
	if _, err := client.CommentIssue(ctx, "", "ENG-2", "Reproduced", false); err != nil {
		t.Fatalf("CommentIssue: %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "ENG-2", "Shipping"); err == nil || !strings.Contains(err.Error(), "Backlog, Todo, In Progress, Done, Canceled") {
		t.Fatalf("an unknown state returned %v", err)
	}
	for _, key := range []string{"ENG-2", "ENG-5"} {
		if still, err := client.SetIssueState(ctx, "", key, "open"); err != nil || still.State != "In Progress" {
			t.Fatalf("SetIssueState open on the started issue %s = %+v, %v", key, still, err)
		}
	}
	if _, err := client.SetIssueState(ctx, "", "ENG-5", "closed"); err != nil {
		t.Fatalf("SetIssueState closed with a started state named Closed: %v", err)
	}
	if read, err := client.ReadIssue(ctx, "", "OPS-3"); err != nil || read.Scope != "OPS" {
		t.Fatalf("reading another team's issue = %+v, %v", read, err)
	}
	if _, err := client.CommentIssue(ctx, "", "OPS-3", "Mine now", false); err == nil || !strings.Contains(err.Error(), "OPS") {
		t.Fatalf("commenting on another team's issue returned %v", err)
	}
	if _, err := client.SetIssueState(ctx, "", "OPS-3", "closed"); err == nil || !strings.Contains(err.Error(), "OPS") {
		t.Fatalf("closing another team's issue returned %v", err)
	}
	moved, err := client.SetIssueState(ctx, "", "ENG-2", "closed")
	if err != nil || moved.State != "Done" {
		t.Fatalf("SetIssueState closed = %+v, %v", moved, err)
	}

	calls := strings.Join(linear.recorded(), "\n")
	for _, want := range []string{
		`XoIssues {"filter":{"and":[{"team":{"key":{"eq":"ENG"}}},{"state":{"type":{"nin":["completed","canceled","duplicate"]}}},{"or":[{"title":{"containsIgnoreCase":"crash"}},{"description":{"containsIgnoreCase":"crash"}}]}]},"first":5}`,
		`XoIssue {"id":"ENG-2"}`,
		`XoIssueCreate {"input":{"assigneeId":"u-ana","description":"Steps","labelIds":["l-bug","l-security"],"teamId":"team-eng","title":"Crash on empty input"}}`,
		`XoCommentCreate {"input":{"body":"Reproduced","issueId":"i-2"}}`,
		`XoIssueUpdate {"id":"i-2","input":{"stateId":"s-done"}}`,
		`XoIssueUpdate {"id":"i-5","input":{"stateId":"s-done"}}`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("Linear never received %s, got:\n%s", want, calls)
		}
	}
	if strings.Count(calls, "XoIssueCreate") != 1 || strings.Count(calls, "XoIssueUpdate") != 2 || strings.Count(calls, "XoCommentCreate") != 1 {
		t.Errorf("a refused create or state change was still sent:\n%s", calls)
	}
}

func TestLinearTrackerRefusesIssuesOutsideLinear(t *testing.T) {
	t.Parallel()
	linear := newFakeLinear(t)
	client := newLinearForTest(t, linear, "ENG", "lin_api_key")
	for _, ref := range []string{"https://github.com/team/web/issues/2", "#2", "https://team.atlassian.net/browse/ENG-2"} {
		if _, err := client.ReadIssue(context.Background(), "", ref); err == nil {
			t.Errorf("ReadIssue(%q) succeeded", ref)
		}
	}
	if calls := linear.recorded(); len(calls) != 0 {
		t.Fatalf("references to other trackers reached Linear: %v", calls)
	}
	if _, err := NewTracker(http.DefaultClient, domain.IssueTracker{Kind: "trello", Scope: "ENG"}, "key"); err == nil {
		t.Fatal("an unknown tracker kind was accepted")
	}
}

func TestLinearPaginatesTeamDetailsAndSearchesExactIssueNumber(t *testing.T) {
	t.Parallel()
	var listFilters []map[string]any
	var createdInput map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.Contains(body.Query, "query XoTeam("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"teams": map[string]any{"nodes": []map[string]any{{
					"id": "team-eng",
					"labels": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "lbl-1"},
						"nodes":    []map[string]any{{"id": "l-1", "name": "Bug"}},
					},
					"members": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "mem-1"},
						"nodes":    []map[string]any{{"id": "u-1", "name": "Ana", "displayName": "ana", "email": "ana@example.com"}},
					},
				}}},
				"issueLabels": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "ws-1"},
					"nodes":    []map[string]any{{"id": "w-1", "name": "Security"}},
				},
			}})
		case strings.Contains(body.Query, "query XoTeamLabels("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"team": map[string]any{"labels": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					"nodes":    []map[string]any{{"id": "l-251", "name": "Page2Team"}},
				}},
			}})
		case strings.Contains(body.Query, "query XoTeamMembers("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"team": map[string]any{"members": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					"nodes":    []map[string]any{{"id": "u-251", "name": "Zoe", "displayName": "zoe", "email": "zoe@example.com"}},
				}},
			}})
		case strings.Contains(body.Query, "query XoWorkspaceLabels("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issueLabels": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					"nodes":    []map[string]any{{"id": "w-251", "name": "Page2Workspace"}},
				},
			}})
		case strings.Contains(body.Query, "mutation XoIssueCreate("):
			createdInput, _ = body.Variables["input"].(map[string]any)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issueCreate": map[string]any{"success": true, "issue": map[string]any{
					"id": "i-99", "identifier": "ENG-99", "title": "Paged", "url": "https://linear.app/team/issue/ENG-99/paged",
					"state": map[string]any{"name": "Todo", "type": "unstarted"},
					"team":  map[string]any{"key": "ENG", "states": map[string]any{"nodes": []map[string]any{}}},
				}},
			}})
		case strings.Contains(body.Query, "query XoIssues("):
			filter, _ := body.Variables["filter"].(map[string]any)
			listFilters = append(listFilters, filter)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"issues": map[string]any{"nodes": []map[string]any{}}}})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	client := newLinearClient(srv.Client(), srv.URL, []string{"ENG"}, "lin_key")
	created, err := client.CreateIssue(context.Background(), "", "Paged", "", []string{"Page2Team", "Page2Workspace"}, []string{"zoe@example.com"})
	if err != nil || created.Key != "ENG-99" {
		t.Fatalf("CreateIssue with paginated member and labels = %+v, %v", created, err)
	}
	if createdInput["assigneeId"] != "u-251" {
		t.Fatalf("paginated assignee not resolved: %+v", createdInput)
	}
	rawLabels, _ := json.Marshal(createdInput["labelIds"])
	if string(rawLabels) != `["l-251","w-251"]` {
		t.Fatalf("paginated labels not resolved: %s", rawLabels)
	}

	for _, q := range []string{"ENG-123", "#123"} {
		if _, err := client.ListIssues(context.Background(), "", "open", q, 10); err != nil {
			t.Fatalf("ListIssues(%q): %v", q, err)
		}
	}
	if len(listFilters) != 2 {
		t.Fatalf("expected 2 ListIssues queries, got %d", len(listFilters))
	}
	for i, f := range listFilters {
		raw, _ := json.Marshal(f)
		if !strings.Contains(string(raw), `{"number":{"eq":123}}`) {
			t.Fatalf("filter %d missing exact number clause: %s", i, raw)
		}
	}
}

func TestLinearMultiScopeAndUpdateIssue(t *testing.T) {
	t.Parallel()
	var verifiedTeams []string
	var listFilter map[string]any
	var updateVars map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.Contains(body.Query, "query XoTeam("):
			key, _ := body.Variables["key"].(string)
			verifiedTeams = append(verifiedTeams, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"teams": map[string]any{"nodes": []map[string]any{{
					"id": "team-" + strings.ToLower(key),
					"labels": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false},
						"nodes":    []map[string]any{{"id": "lbl-1", "name": "Bug"}, {"id": "lbl-2", "name": "Urgent"}},
					},
					"members": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false},
						"nodes":    []map[string]any{{"id": "usr-1", "name": "Ana", "displayName": "ana", "email": "ana@example.com"}},
					},
				}}},
				"issueLabels": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []map[string]any{}},
			}})
		case strings.Contains(body.Query, "query XoIssues("):
			listFilter, _ = body.Variables["filter"].(map[string]any)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"issues": map[string]any{"nodes": []map[string]any{}}}})
		case strings.Contains(body.Query, "query XoIssue("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issue": map[string]any{
					"id": "iss-infra-2", "identifier": "INFRA-2", "title": "Old title", "description": "Old body",
					"url":   "https://linear.app/team/issue/INFRA-2/old-title",
					"state": map[string]any{"name": "Todo", "type": "unstarted"},
					"team":  map[string]any{"key": "INFRA", "states": map[string]any{"nodes": []map[string]any{}}},
				},
			}})
		case strings.Contains(body.Query, "mutation XoIssueUpdate("):
			updateVars = body.Variables
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issueUpdate": map[string]any{"success": true, "issue": map[string]any{
					"id": "iss-infra-2", "identifier": "INFRA-2", "title": "New title", "description": "New body",
					"url":      "https://linear.app/team/issue/INFRA-2/new-title",
					"state":    map[string]any{"name": "Todo", "type": "unstarted"},
					"assignee": map[string]any{"displayName": "ana"},
					"labels":   map[string]any{"nodes": []map[string]any{{"name": "Bug"}, {"name": "Urgent"}}},
					"team":     map[string]any{"key": "INFRA", "states": map[string]any{"nodes": []map[string]any{}}},
				}},
			}})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	client := newLinearClient(srv.Client(), srv.URL, []string{"ENG", "INFRA"}, "lin_key")
	if err := client.Verify(context.Background()); err != nil {
		t.Fatalf("Verify multi-scope: %v", err)
	}
	if !slices.Equal(verifiedTeams, []string{"ENG", "INFRA"}) {
		t.Fatalf("Verify checked teams %v, want [ENG INFRA]", verifiedTeams)
	}
	if _, err := client.ListIssues(context.Background(), "", "open", "", 10); err != nil {
		t.Fatalf("ListIssues multi-scope: %v", err)
	}
	rawFilter, _ := json.Marshal(listFilter)
	if !strings.Contains(string(rawFilter), `{"in":["ENG","INFRA"]}`) {
		t.Fatalf("multi-scope ListIssues filter = %s", rawFilter)
	}

	title := "New title"
	body := "New body"
	labels := []string{"Bug", "Urgent"}
	assignees := []string{"ana@example.com"}
	updated, err := client.UpdateIssue(context.Background(), "", "INFRA-2", UpdateIssueInput{
		Title: &title, Body: &body, Labels: &labels, Assignees: &assignees,
	})
	if err != nil || updated.Key != "INFRA-2" || updated.Title != "New title" {
		t.Fatalf("UpdateIssue = %+v, %v", updated, err)
	}
	rawUpdate, _ := json.Marshal(updateVars)
	for _, want := range []string{`"id":"iss-infra-2"`, `"title":"New title"`, `"description":"New body"`, `"labelIds":["lbl-1","lbl-2"]`, `"assigneeId":"usr-1"`} {
		if !strings.Contains(string(rawUpdate), want) {
			t.Fatalf("UpdateIssue variables = %s, missing %s", rawUpdate, want)
		}
	}

	two := []string{"ana", "bo"}
	if _, err := client.UpdateIssue(context.Background(), "", "INFRA-2", UpdateIssueInput{Assignees: &two}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("UpdateIssue with 2 assignees = %v, want ErrUnsupported", err)
	}
}
