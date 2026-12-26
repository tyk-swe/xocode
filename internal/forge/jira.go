package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const jiraIssueFields = "summary,status,labels,assignee,updated"

type jiraStatus struct {
	Name           string `json:"name"`
	StatusCategory struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

type jiraUser struct {
	AccountID    string `json:"accountId"`
	DisplayName  string `json:"displayName"`
	EmailAddress string `json:"emailAddress"`
}

type jiraTransition struct {
	ID   string     `json:"id"`
	Name string     `json:"name"`
	To   jiraStatus `json:"to"`
}

type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary     string          `json:"summary"`
		Status      jiraStatus      `json:"status"`
		Labels      []string        `json:"labels"`
		Assignee    *jiraUser       `json:"assignee"`
		Updated     string          `json:"updated"`
		Description json.RawMessage `json:"description"`
	} `json:"fields"`
	Transitions []jiraTransition `json:"transitions"`
}

type jiraRef struct {
	Key       string `json:"key,omitempty"`
	ID        string `json:"id,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

type jiraNewIssue struct {
	Project     jiraRef  `json:"project"`
	IssueType   jiraRef  `json:"issuetype"`
	Summary     string   `json:"summary"`
	Description *adfNode `json:"description,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Assignee    *jiraRef `json:"assignee,omitempty"`
}

type jiraClient struct {
	api      restAPI
	site     string
	host     string
	project  string
	projects []string
}

func newJiraClient(httpClient *http.Client, site *url.URL, projects []string, email, token string) *jiraClient {
	normalized := slices.Clone(projects)
	primary := ""
	if len(normalized) > 0 {
		primary = normalized[0]
	}
	return &jiraClient{site: site.String(), host: site.Host, project: primary, projects: normalized, api: restAPI{
		http: httpClient, base: site.String(), kind: KindJira,
		authorize: func(r *http.Request) { r.SetBasicAuth(email, token) },
	}}
}

func (c *jiraClient) Verify(ctx context.Context) error {
	var me jiraUser
	if _, err := c.api.do(ctx, http.MethodGet, "/rest/api/3/myself", nil, &me); err != nil {
		return err
	}
	if me.AccountID == "" {
		return fmt.Errorf("%s did not answer as Jira Cloud, check the site", c.site)
	}
	for _, proj := range c.projects {
		var project jiraRef
		if _, err := c.api.do(ctx, http.MethodGet, "/rest/api/3/project/"+url.PathEscape(proj), nil, &project); err != nil {
			return err
		}
		if !strings.EqualFold(project.Key, proj) {
			return fmt.Errorf("could not find Jira project %s on %s", proj, c.site)
		}
	}
	return nil
}

func (c *jiraClient) key(keyOrURL string) (string, error) {
	ref := strings.TrimSpace(keyOrURL)
	if host, _, key, err := ParseTrackerIssueURL(ref); err == nil && strings.EqualFold(host, c.host) {
		return key, nil
	}
	if !trackerKeyPattern.MatchString(ref) {
		return "", fmt.Errorf("%q is not a Jira issue key like %s-123 or an issue URL on %s", ref, c.project, c.host)
	}
	return strings.ToUpper(ref), nil
}

func jiraStates(issue jiraIssue) []string {
	names := []string{issue.Fields.Status.Name}
	for _, t := range issue.Transitions {
		if !slices.Contains(names, t.To.Name) {
			names = append(names, t.To.Name)
		}
	}
	return names
}

func (c *jiraClient) item(issue jiraIssue) IssueItem {
	var assignees []string
	if a := issue.Fields.Assignee; a != nil {
		assignees = []string{a.DisplayName}
	}
	var states []string
	if issue.Transitions != nil {
		states = jiraStates(issue)
	}
	project, _, _ := strings.Cut(issue.Key, "-")
	return IssueItem{
		Host: c.host, Scope: project, Key: issue.Key, URL: c.site + "/browse/" + issue.Key,
		Title: issue.Fields.Summary, Body: adfToMarkdown(issue.Fields.Description), State: issue.Fields.Status.Name,
		States: states, Labels: issue.Fields.Labels, Assignees: assignees, UpdatedAt: issue.Fields.Updated,
	}
}

func jqlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

var jiraTextSpecials = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "+", `\+`, "-", `\-`, "&", `\&`, "|", `\|`, "!", `\!`, "(", `\(`, ")", `\)`,
	"{", `\{`, "}", `\}`, "[", `\[`, "]", `\]`, "^", `\^`, "~", `\~`, "*", `\*`, "?", `\?`, ":", `\:`, "/", `\/`)

func jiraStateClause(state string) ([]string, error) {
	switch state {
	case "", "open":
		return []string{"statusCategory != Done"}, nil
	case "closed":
		return []string{"statusCategory = Done"}, nil
	case "all":
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported Jira issue state %q (expected open, closed, or all)", state)
	}
}

func jiraTextClause(query string, includeKey bool) ([]string, bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, false
	}
	textClause := "text ~ " + jqlQuote(jiraTextSpecials.Replace(q))
	if includeKey && trackerKeyPattern.MatchString(q) {
		return []string{"(key = " + jqlQuote(strings.ToUpper(q)) + " OR " + textClause + ")"}, true
	}
	return []string{textClause}, false
}

func (c *jiraClient) ListIssues(ctx context.Context, _ string, state, query string, limit int) ([]IssueItem, error) {
	byState, err := jiraStateClause(state)
	if err != nil {
		return nil, err
	}
	projectClause := "project = " + jqlQuote(c.project)
	if len(c.projects) > 1 {
		quoted := make([]string, len(c.projects))
		for i, p := range c.projects {
			quoted[i] = jqlQuote(p)
		}
		projectClause = "project IN (" + strings.Join(quoted, ", ") + ")"
	}
	run := func(includeKey bool) ([]jiraIssue, bool, error) {
		textClauses, usedKey := jiraTextClause(query, includeKey)
		jql := strings.Join(slices.Concat([]string{projectClause}, byState, textClauses), " AND ") + " ORDER BY updated DESC"
		var found struct {
			Issues []jiraIssue `json:"issues"`
		}
		search := map[string]any{"jql": jql, "maxResults": limit, "fields": strings.Split(jiraIssueFields, ",")}
		if _, err := c.api.do(ctx, http.MethodPost, "/rest/api/3/search/jql", search, &found); err != nil {
			return nil, usedKey, err
		}
		return found.Issues, usedKey, nil
	}
	issues, usedKey, err := run(true)
	if err != nil && usedKey {
		var httpErr *HTTPStatusError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
			issues, _, err = run(false)
		}
	}
	if err != nil {
		return nil, err
	}
	items := make([]IssueItem, len(issues))
	for i, issue := range issues {
		items[i] = c.item(issue)
	}
	return items, nil
}

func (c *jiraClient) readIssue(ctx context.Context, keyOrURL string) (jiraIssue, error) {
	key, err := c.key(keyOrURL)
	if err != nil {
		return jiraIssue{}, err
	}
	params := url.Values{"fields": {jiraIssueFields + ",description"}, "expand": {"transitions"}}
	var issue jiraIssue
	_, err = c.api.do(ctx, http.MethodGet, "/rest/api/3/issue/"+url.PathEscape(key)+"?"+params.Encode(), nil, &issue)
	return issue, err
}

func (c *jiraClient) ReadIssue(ctx context.Context, _ string, keyOrURL string) (IssueItem, error) {
	issue, err := c.readIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return c.item(issue), nil
}

type jiraIssueType struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Subtask bool   `json:"subtask"`
}

func (c *jiraClient) issueTypeID(ctx context.Context) (string, error) {
	var meta struct {
		IssueTypes []jiraIssueType `json:"issueTypes"`
	}
	if _, err := c.api.do(ctx, http.MethodGet, "/rest/api/3/issue/createmeta/"+url.PathEscape(c.project)+"/issuetypes?maxResults=200", nil, &meta); err != nil {
		return "", err
	}
	types := slices.DeleteFunc(meta.IssueTypes, func(t jiraIssueType) bool { return t.Subtask })
	if len(types) == 0 {
		return "", fmt.Errorf("this account cannot create any issue type in Jira project %s", c.project)
	}
	if i := slices.IndexFunc(types, func(t jiraIssueType) bool { return t.Name == "Task" }); i >= 0 {
		return types[i].ID, nil
	}
	return types[0].ID, nil
}

func (c *jiraClient) assignable(ctx context.Context, projectKey, by, who string) ([]jiraUser, error) {
	params := url.Values{"project": {projectKey}, by: {who}, "maxResults": {"1000"}}
	var users []jiraUser
	if _, err := c.api.do(ctx, http.MethodGet, "/rest/api/3/user/assignable/search?"+params.Encode(), nil, &users); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(users, func(u jiraUser) bool {
		return u.AccountID != who && !strings.EqualFold(u.EmailAddress, who) && !strings.EqualFold(u.DisplayName, who)
	}), nil
}

func (c *jiraClient) assignee(ctx context.Context, assignees []string) (*jiraRef, error) {
	return c.assigneeForProject(ctx, c.project, assignees)
}

func (c *jiraClient) assigneeForProject(ctx context.Context, projectKey string, assignees []string) (*jiraRef, error) {
	if len(assignees) == 0 {
		return nil, nil
	}
	who := strings.TrimSpace(assignees[0])
	byName, err := c.assignable(ctx, projectKey, "query", who)
	if err != nil || len(byName) > 0 || strings.ContainsAny(who, " @") {
		return c.oneAssignee(projectKey, byName, who, err)
	}
	byID, err := c.assignable(ctx, projectKey, "accountId", who)
	return c.oneAssignee(projectKey, byID, who, err)
}

func (c *jiraClient) oneAssignee(projectKey string, matches []jiraUser, who string, err error) (*jiraRef, error) {
	if err != nil {
		return nil, err
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("%d people who can take issues in Jira project %s go by %q, pass their account ID", len(matches), projectKey, who)
	}
	return &jiraRef{AccountID: matches[0].AccountID}, nil
}

func markdownDescription(body string) *adfNode {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	doc := markdownToADF(body)
	return &doc
}

func (c *jiraClient) CreateIssue(ctx context.Context, _ string, title, body string, labels, assignees []string) (IssueItem, error) {
	if len(assignees) > 1 {
		return IssueItem{}, fmt.Errorf("a Jira issue can have only one assignee: %w", ErrUnsupported)
	}
	typeID, err := c.issueTypeID(ctx)
	if err != nil {
		return IssueItem{}, err
	}
	assignee, err := c.assignee(ctx, assignees)
	if err != nil {
		return IssueItem{}, err
	}
	fields := jiraNewIssue{
		Project: jiraRef{Key: c.project}, IssueType: jiraRef{ID: typeID}, Summary: title,
		Description: markdownDescription(body), Labels: labels, Assignee: assignee,
	}
	var created struct {
		Key string `json:"key"`
	}
	if _, err := c.api.do(ctx, http.MethodPost, "/rest/api/3/issue", map[string]any{"fields": fields}, &created); err != nil {
		return IssueItem{}, err
	}
	return c.written(ctx, created.Key), nil
}

func (c *jiraClient) written(ctx context.Context, key string) IssueItem {
	issue, err := c.readIssue(ctx, key)
	if err != nil {
		project, _, _ := strings.Cut(key, "-")
		return IssueItem{Host: c.host, Scope: project, Key: key, URL: c.site + "/browse/" + key}
	}
	return c.item(issue)
}

func (c *jiraClient) UpdateIssue(ctx context.Context, _ string, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	if in.Assignees != nil && len(*in.Assignees) > 1 {
		return IssueItem{}, fmt.Errorf("a Jira issue can have only one assignee: %w", ErrUnsupported)
	}
	issue, err := c.projectIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	projectKey, _, _ := strings.Cut(issue.Key, "-")
	fields := map[string]any{}
	if in.Title != nil {
		fields["summary"] = *in.Title
	}
	if in.Body != nil {
		fields["description"] = markdownDescription(*in.Body)
	}
	if in.Labels != nil {
		labels := *in.Labels
		if labels == nil {
			labels = []string{}
		}
		fields["labels"] = labels
	}
	if in.Assignees != nil {
		if len(*in.Assignees) == 0 {
			fields["assignee"] = nil
		} else {
			assignee, err := c.assigneeForProject(ctx, projectKey, *in.Assignees)
			if err != nil {
				return IssueItem{}, err
			}
			fields["assignee"] = assignee
		}
	}
	if _, err := c.api.do(ctx, http.MethodPut, "/rest/api/3/issue/"+url.PathEscape(issue.Key), map[string]any{"fields": fields}, nil); err != nil {
		return IssueItem{}, err
	}
	return c.written(ctx, issue.Key), nil
}

func (c *jiraClient) CommentIssue(ctx context.Context, _ string, keyOrURL, body string, internal bool) (IssueItem, error) {
	if internal {
		return IssueItem{}, fmt.Errorf("cannot add internal notes to Jira issues: %w", ErrUnsupported)
	}
	issue, err := c.projectIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var comment struct {
		ID string `json:"id"`
	}
	if _, err := c.api.do(ctx, http.MethodPost, "/rest/api/3/issue/"+url.PathEscape(issue.Key)+"/comment", map[string]any{"body": markdownToADF(body)}, &comment); err != nil {
		return IssueItem{}, err
	}
	if comment.ID == "" {
		return IssueItem{}, fmt.Errorf("%s did not confirm the comment on %s", c.site, issue.Key)
	}
	return c.written(ctx, issue.Key), nil
}

func jiraFirst(transitions []jiraTransition, matches ...func(jiraTransition) bool) (jiraTransition, bool) {
	for _, match := range matches {
		if i := slices.IndexFunc(transitions, match); i >= 0 {
			return transitions[i], true
		}
	}
	return jiraTransition{}, false
}

func jiraToCategory(key string) func(jiraTransition) bool {
	return func(t jiraTransition) bool { return t.To.StatusCategory.Key == key }
}

func jiraPickTransition(issue jiraIssue, want string) (jiraTransition, bool) {
	name := strings.TrimSpace(want)
	byName := []func(jiraTransition) bool{
		func(t jiraTransition) bool { return strings.EqualFold(t.To.Name, name) },
		func(t jiraTransition) bool { return strings.EqualFold(t.Name, name) },
	}
	wantOpen, alias := issueStateAliases[strings.ToLower(name)]
	if !alias {
		return jiraFirst(issue.Transitions, byName...)
	}
	categories := map[bool][]string{true: {"new", "indeterminate"}, false: {"done"}}[wantOpen]
	reaching := slices.DeleteFunc(slices.Clone(issue.Transitions), func(t jiraTransition) bool { return !slices.Contains(categories, t.To.StatusCategory.Key) })
	return jiraFirst(reaching, slices.Concat(byName, []func(jiraTransition) bool{jiraToCategory(categories[0]), func(jiraTransition) bool { return true }})...)
}

func jiraAlreadyIn(issue jiraIssue, want string) bool {
	name := strings.TrimSpace(want)
	if wantOpen, alias := issueStateAliases[strings.ToLower(name)]; alias {
		return wantOpen == (issue.Fields.Status.StatusCategory.Key != "done")
	}
	return strings.EqualFold(issue.Fields.Status.Name, name)
}

func (c *jiraClient) projectIssue(ctx context.Context, keyOrURL string) (jiraIssue, error) {
	issue, err := c.readIssue(ctx, keyOrURL)
	if err != nil {
		return jiraIssue{}, err
	}
	if !slices.ContainsFunc(c.projects, func(p string) bool { return strings.HasPrefix(issue.Key, p+"-") }) {
		return jiraIssue{}, fmt.Errorf("%s is now in another Jira project, and this project only changes issues in %s", issue.Key, strings.Join(c.projects, ", "))
	}
	return issue, nil
}

func (c *jiraClient) SetIssueState(ctx context.Context, _ string, keyOrURL, state string) (IssueItem, error) {
	issue, err := c.projectIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	if jiraAlreadyIn(issue, state) {
		return c.item(issue), nil
	}
	move, ok := jiraPickTransition(issue, state)
	if !ok {
		return IssueItem{}, fmt.Errorf("%s cannot move from %s to %q, use open, closed, or one of: %s", issue.Key, issue.Fields.Status.Name, state, strings.Join(jiraStates(issue)[1:], ", "))
	}
	if _, err := c.api.do(ctx, http.MethodPost, "/rest/api/3/issue/"+url.PathEscape(issue.Key)+"/transitions", map[string]any{"transition": map[string]string{"id": move.ID}}, &struct{}{}); err != nil {
		return IssueItem{}, err
	}
	return c.written(ctx, issue.Key), nil
}
