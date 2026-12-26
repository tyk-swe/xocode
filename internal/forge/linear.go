package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	linearHost = "linear.app"
	linearAPI  = "https://api.linear.app"

	linearIssueFields  = `id identifier title url updatedAt state { name type } assignee { displayName } labels { nodes { name } }`
	linearIssueSummary = linearIssueFields + ` team { key }`
	linearIssueDetail  = linearIssueFields + ` description team { key states { nodes { id name type position } } }`
)

var (
	linearClosedTypes = []string{"completed", "canceled", "duplicate"}
	linearTypeOrder   = []string{"triage", "backlog", "unstarted", "started", "completed", "canceled", "duplicate"}
)

type linearState struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Position float64 `json:"position"`
}

type linearIssue struct {
	ID          string      `json:"id"`
	Identifier  string      `json:"identifier"`
	Title       string      `json:"title"`
	URL         string      `json:"url"`
	Description string      `json:"description"`
	UpdatedAt   string      `json:"updatedAt"`
	State       linearState `json:"state"`
	Team        struct {
		Key    string `json:"key"`
		States struct {
			Nodes []linearState `json:"nodes"`
		} `json:"states"`
	} `json:"team"`
	Assignee *struct {
		DisplayName string `json:"displayName"`
	} `json:"assignee"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
}

type linearNamed struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
}

type linearPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type linearNamedConnection struct {
	Nodes    []linearNamed  `json:"nodes"`
	PageInfo linearPageInfo `json:"pageInfo"`
}

type linearTeam struct {
	ID      string                `json:"id"`
	Labels  linearNamedConnection `json:"labels"`
	Members linearNamedConnection `json:"members"`
}

type linearClient struct {
	api    restAPI
	team   string
	scopes []string
}

func newLinearClient(httpClient *http.Client, endpoint string, scopes []string, apiKey string) *linearClient {
	normalized := slices.Clone(scopes)
	primary := ""
	if len(normalized) > 0 {
		primary = normalized[0]
	}
	return &linearClient{team: primary, scopes: normalized, api: restAPI{
		http: httpClient, base: endpoint, kind: KindLinear,
		authorize: func(r *http.Request) { r.Header.Set("Authorization", apiKey) },
	}}
}

func (c *linearClient) query(ctx context.Context, query string, variables map[string]any, out any) error {
	var reply struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.api.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": variables}, &reply); err != nil {
		return err
	}
	if len(reply.Errors) > 0 {
		return fmt.Errorf("request rejected by the Linear API: %s", reply.Errors[0].Message)
	}
	return json.Unmarshal(reply.Data, out)
}

func (c *linearClient) teamDetail(ctx context.Context) (linearTeam, []linearNamed, error) {
	return c.teamDetailFor(ctx, c.team)
}

func (c *linearClient) teamDetailFor(ctx context.Context, teamKey string) (linearTeam, []linearNamed, error) {
	var data struct {
		Teams struct {
			Nodes []linearTeam `json:"nodes"`
		} `json:"teams"`
		IssueLabels linearNamedConnection `json:"issueLabels"`
	}
	gql := `query XoTeam($key: String!) {
	teams(first: 1, filter: { key: { eq: $key } }) { nodes { id labels(first: 250) { pageInfo { hasNextPage endCursor } nodes { id name } } members(first: 250) { pageInfo { hasNextPage endCursor } nodes { id name displayName email } } } }
	issueLabels(first: 250, filter: { team: { null: true } }) { pageInfo { hasNextPage endCursor } nodes { id name } }
}`
	if err := c.query(ctx, gql, map[string]any{"key": teamKey}, &data); err != nil {
		return linearTeam{}, nil, err
	}
	if len(data.Teams.Nodes) == 0 {
		return linearTeam{}, nil, fmt.Errorf("no Linear team has the key %s, or this API key cannot see it", teamKey)
	}
	team := data.Teams.Nodes[0]
	labels, err := c.drainLinearConnection(ctx, team.Labels, func(after string) (linearNamedConnection, error) {
		var next struct {
			Team *struct {
				Labels linearNamedConnection `json:"labels"`
			} `json:"team"`
		}
		err := c.query(ctx, `query XoTeamLabels($id: String!, $after: String!) { team(id: $id) { labels(first: 250, after: $after) { pageInfo { hasNextPage endCursor } nodes { id name } } } }`,
			map[string]any{"id": team.ID, "after": after}, &next)
		if err != nil || next.Team == nil {
			return linearNamedConnection{}, err
		}
		return next.Team.Labels, nil
	})
	if err != nil {
		return linearTeam{}, nil, err
	}
	team.Labels.Nodes = labels

	members, err := c.drainLinearConnection(ctx, team.Members, func(after string) (linearNamedConnection, error) {
		var next struct {
			Team *struct {
				Members linearNamedConnection `json:"members"`
			} `json:"team"`
		}
		err := c.query(ctx, `query XoTeamMembers($id: String!, $after: String!) { team(id: $id) { members(first: 250, after: $after) { pageInfo { hasNextPage endCursor } nodes { id name displayName email } } } }`,
			map[string]any{"id": team.ID, "after": after}, &next)
		if err != nil || next.Team == nil {
			return linearNamedConnection{}, err
		}
		return next.Team.Members, nil
	})
	if err != nil {
		return linearTeam{}, nil, err
	}
	team.Members.Nodes = members

	workspaceLabels, err := c.drainLinearConnection(ctx, data.IssueLabels, func(after string) (linearNamedConnection, error) {
		var next struct {
			IssueLabels linearNamedConnection `json:"issueLabels"`
		}
		err := c.query(ctx, `query XoWorkspaceLabels($after: String!) { issueLabels(first: 250, after: $after, filter: { team: { null: true } }) { pageInfo { hasNextPage endCursor } nodes { id name } } }`,
			map[string]any{"after": after}, &next)
		return next.IssueLabels, err
	})
	if err != nil {
		return linearTeam{}, nil, err
	}
	return team, workspaceLabels, nil
}

func (c *linearClient) drainLinearConnection(ctx context.Context, first linearNamedConnection, fetch func(after string) (linearNamedConnection, error)) ([]linearNamed, error) {
	all := slices.Clone(first.Nodes)
	page := first.PageInfo
	for cursor := ""; page.HasNextPage; {
		if page.EndCursor == "" || page.EndCursor == cursor {
			return nil, errors.New("incomplete Linear pagination, missing next cursor")
		}
		cursor = page.EndCursor
		next, err := fetch(cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, next.Nodes...)
		page = next.PageInfo
	}
	return all, nil
}

func (c *linearClient) Verify(ctx context.Context) error {
	for _, scope := range c.scopes {
		if _, _, err := c.teamDetailFor(ctx, scope); err != nil {
			return err
		}
	}
	return nil
}

func linearStateNames(states []linearState) []string {
	ordered := slices.SortedStableFunc(slices.Values(states), func(a, b linearState) int {
		return cmp.Or(cmp.Compare(slices.Index(linearTypeOrder, a.Type), slices.Index(linearTypeOrder, b.Type)), cmp.Compare(a.Position, b.Position))
	})
	names := make([]string, len(ordered))
	for i, s := range ordered {
		names[i] = s.Name
	}
	return names
}

func linearItem(issue linearIssue) IssueItem {
	labels := make([]string, len(issue.Labels.Nodes))
	for i, l := range issue.Labels.Nodes {
		labels[i] = l.Name
	}
	var assignees []string
	if issue.Assignee != nil {
		assignees = []string{issue.Assignee.DisplayName}
	}
	return IssueItem{
		Host: linearHost, Scope: issue.Team.Key, Key: issue.Identifier, URL: issue.URL,
		Title: issue.Title, Body: issue.Description, State: issue.State.Name, States: linearStateNames(issue.Team.States.Nodes),
		Labels: labels, Assignees: assignees, UpdatedAt: issue.UpdatedAt,
	}
}

func linearStateFilter(state string) (map[string]any, error) {
	switch state {
	case "", "open":
		return map[string]any{"state": map[string]any{"type": map[string]any{"nin": linearClosedTypes}}}, nil
	case "closed":
		return map[string]any{"state": map[string]any{"type": map[string]any{"in": linearClosedTypes}}}, nil
	case "all":
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported Linear issue state %q (expected open, closed, or all)", state)
	}
}

func linearSearchNumber(teams []string, query string) (int, bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return 0, false
	}
	if trimmed, ok := strings.CutPrefix(q, "#"); ok {
		n, err := strconv.Atoi(trimmed)
		return n, err == nil && n > 0
	}
	if n, err := strconv.Atoi(q); err == nil && n > 0 {
		return n, true
	}
	if trackerKeyPattern.MatchString(q) {
		prefix, digits, ok := strings.Cut(q, "-")
		if ok && slices.ContainsFunc(teams, func(t string) bool { return strings.EqualFold(prefix, t) }) {
			n, err := strconv.Atoi(digits)
			return n, err == nil && n > 0
		}
	}
	return 0, false
}

func linearTextFilter(teams []string, query string) map[string]any {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	branches := []map[string]any{
		{"title": map[string]any{"containsIgnoreCase": q}},
		{"description": map[string]any{"containsIgnoreCase": q}},
	}
	if n, ok := linearSearchNumber(teams, q); ok {
		branches = append([]map[string]any{{"number": map[string]any{"eq": n}}}, branches...)
	}
	return map[string]any{"or": branches}
}

func (c *linearClient) ListIssues(ctx context.Context, _ string, state, query string, limit int) ([]IssueItem, error) {
	byState, err := linearStateFilter(state)
	if err != nil {
		return nil, err
	}
	teamFilter := map[string]any{"team": map[string]any{"key": map[string]any{"eq": c.team}}}
	if len(c.scopes) > 1 {
		teamFilter = map[string]any{"team": map[string]any{"key": map[string]any{"in": c.scopes}}}
	}
	clauses := slices.DeleteFunc([]map[string]any{
		teamFilter, byState, linearTextFilter(c.scopes, query),
	}, func(clause map[string]any) bool { return clause == nil })
	var data struct {
		Issues struct {
			Nodes []linearIssue `json:"nodes"`
		} `json:"issues"`
	}
	gql := `query XoIssues($filter: IssueFilter!, $first: Int!) { issues(filter: $filter, first: $first, orderBy: updatedAt) { nodes { ` + linearIssueSummary + ` } } }`
	if err := c.query(ctx, gql, map[string]any{"filter": map[string]any{"and": clauses}, "first": limit}, &data); err != nil {
		return nil, err
	}
	items := make([]IssueItem, len(data.Issues.Nodes))
	for i, issue := range data.Issues.Nodes {
		items[i] = linearItem(issue)
	}
	return items, nil
}

func linearWorkspace(issueURL string) string {
	u, err := url.Parse(issueURL)
	if err != nil {
		return ""
	}
	workspace, _, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	return strings.ToLower(workspace)
}

func linearKey(keyOrURL string) (key, workspace string, err error) {
	ref := strings.TrimSpace(keyOrURL)
	if host, _, key, err := ParseTrackerIssueURL(ref); err == nil && host == linearHost {
		return key, linearWorkspace(ref), nil
	}
	if !trackerKeyPattern.MatchString(ref) {
		return "", "", fmt.Errorf("%q is not a Linear issue key like ENG-123 or a linear.app issue URL", ref)
	}
	return strings.ToUpper(ref), "", nil
}

func (c *linearClient) readIssue(ctx context.Context, keyOrURL string) (linearIssue, error) {
	issue, workspace, err := c.lookUp(ctx, keyOrURL)
	if err != nil {
		return linearIssue{}, err
	}
	if found := linearWorkspace(issue.URL); workspace != "" && found != workspace {
		return linearIssue{}, fmt.Errorf("%s is in the Linear workspace %s, and this API key belongs to %s", keyOrURL, workspace, found)
	}
	return issue, nil
}

func (c *linearClient) lookUp(ctx context.Context, keyOrURL string) (linearIssue, string, error) {
	key, workspace, err := linearKey(keyOrURL)
	if err != nil {
		return linearIssue{}, "", err
	}
	var data struct {
		Issue *linearIssue `json:"issue"`
	}
	if err := c.query(ctx, `query XoIssue($id: String!) { issue(id: $id) { `+linearIssueDetail+` } }`, map[string]any{"id": key}, &data); err != nil {
		return linearIssue{}, "", err
	}
	if data.Issue == nil {
		return linearIssue{}, "", fmt.Errorf("no Linear issue %s is visible to this API key", key)
	}
	return *data.Issue, workspace, nil
}

func (c *linearClient) ReadIssue(ctx context.Context, _ string, keyOrURL string) (IssueItem, error) {
	issue, err := c.readIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return linearItem(issue), nil
}

func linearLabelIDs(known []linearNamed, names []string) ([]string, error) {
	ids := make([]string, len(names))
	for i, name := range names {
		at := slices.IndexFunc(known, func(l linearNamed) bool { return strings.EqualFold(l.Name, strings.TrimSpace(name)) })
		if at < 0 {
			return nil, fmt.Errorf("no label named %q exists for this Linear team", name)
		}
		ids[i] = known[at].ID
	}
	return ids, nil
}

func linearAssigneeID(members []linearNamed, assignees []string) (string, error) {
	if len(assignees) == 0 {
		return "", nil
	}
	who := strings.TrimSpace(assignees[0])
	matches := slices.DeleteFunc(slices.Clone(members), func(m linearNamed) bool {
		return m.ID != who && !strings.EqualFold(m.Email, who) && !strings.EqualFold(m.DisplayName, who) && !strings.EqualFold(m.Name, who)
	})
	if len(matches) != 1 {
		return "", fmt.Errorf("%d members of the Linear team go by %q, pass their email", len(matches), who)
	}
	return matches[0].ID, nil
}

type linearIssueInput struct {
	TeamID      string   `json:"teamId"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	LabelIDs    []string `json:"labelIds,omitempty"`
	AssigneeID  string   `json:"assigneeId,omitempty"`
}

func (c *linearClient) CreateIssue(ctx context.Context, _ string, title, body string, labels, assignees []string) (IssueItem, error) {
	if len(assignees) > 1 {
		return IssueItem{}, fmt.Errorf("a Linear issue can have only one assignee: %w", ErrUnsupported)
	}
	team, workspaceLabels, err := c.teamDetail(ctx)
	if err != nil {
		return IssueItem{}, err
	}
	labelIDs, err := linearLabelIDs(slices.Concat(team.Labels.Nodes, workspaceLabels), labels)
	if err != nil {
		return IssueItem{}, err
	}
	assignee, err := linearAssigneeID(team.Members.Nodes, assignees)
	if err != nil {
		return IssueItem{}, err
	}
	var data struct {
		IssueCreate struct {
			Issue *linearIssue `json:"issue"`
		} `json:"issueCreate"`
	}
	gql := `mutation XoIssueCreate($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { ` + linearIssueDetail + ` } } }`
	input := linearIssueInput{TeamID: team.ID, Title: title, Description: body, LabelIDs: labelIDs, AssigneeID: assignee}
	if err := c.query(ctx, gql, map[string]any{"input": input}, &data); err != nil {
		return IssueItem{}, err
	}
	if data.IssueCreate.Issue == nil {
		return IssueItem{}, errors.New("could not create the Linear issue")
	}
	return linearItem(*data.IssueCreate.Issue), nil
}

func (c *linearClient) UpdateIssue(ctx context.Context, _ string, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	if in.Assignees != nil && len(*in.Assignees) > 1 {
		return IssueItem{}, fmt.Errorf("a Linear issue can have only one assignee: %w", ErrUnsupported)
	}
	issue, err := c.teamIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	input := map[string]any{}
	if in.Title != nil {
		input["title"] = *in.Title
	}
	if in.Body != nil {
		input["description"] = *in.Body
	}
	if in.Labels != nil || in.Assignees != nil {
		team, workspaceLabels, err := c.teamDetailFor(ctx, issue.Team.Key)
		if err != nil {
			return IssueItem{}, err
		}
		if in.Labels != nil {
			labelIDs, err := linearLabelIDs(slices.Concat(team.Labels.Nodes, workspaceLabels), *in.Labels)
			if err != nil {
				return IssueItem{}, err
			}
			input["labelIds"] = labelIDs
		}
		if in.Assignees != nil {
			if len(*in.Assignees) == 0 {
				input["assigneeId"] = nil
			} else {
				assigneeID, err := linearAssigneeID(team.Members.Nodes, *in.Assignees)
				if err != nil {
					return IssueItem{}, err
				}
				input["assigneeId"] = assigneeID
			}
		}
	}
	var data struct {
		IssueUpdate struct {
			Issue *linearIssue `json:"issue"`
		} `json:"issueUpdate"`
	}
	gql := `mutation XoIssueUpdate($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { ` + linearIssueDetail + ` } } }`
	if err := c.query(ctx, gql, map[string]any{"id": issue.ID, "input": input}, &data); err != nil {
		return IssueItem{}, err
	}
	if data.IssueUpdate.Issue == nil {
		return IssueItem{}, fmt.Errorf("could not update Linear issue %s", issue.Identifier)
	}
	return linearItem(*data.IssueUpdate.Issue), nil
}

func (c *linearClient) CommentIssue(ctx context.Context, _ string, keyOrURL, body string, internal bool) (IssueItem, error) {
	if internal {
		return IssueItem{}, fmt.Errorf("cannot add internal comments to Linear issues: %w", ErrUnsupported)
	}
	issue, err := c.teamIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var data struct {
		CommentCreate struct {
			Success bool `json:"success"`
		} `json:"commentCreate"`
	}
	gql := `mutation XoCommentCreate($input: CommentCreateInput!) { commentCreate(input: $input) { success } }`
	if err := c.query(ctx, gql, map[string]any{"input": map[string]string{"issueId": issue.ID, "body": body}}, &data); err != nil {
		return IssueItem{}, err
	}
	if !data.CommentCreate.Success {
		return IssueItem{}, fmt.Errorf("could not add a comment to Linear issue %s", issue.Identifier)
	}
	return linearItem(issue), nil
}

func linearPickState(states []linearState, current linearState, want string) (linearState, bool) {
	name := strings.TrimSpace(want)
	named := func(s linearState) bool { return strings.EqualFold(s.Name, name) }
	wantOpen, alias := issueStateAliases[strings.ToLower(name)]
	if !alias {
		if i := slices.IndexFunc(states, named); i >= 0 {
			return states[i], true
		}
		return linearState{}, false
	}
	if wantOpen != slices.Contains(linearClosedTypes, current.Type) {
		return current, true
	}
	types := map[bool][]string{true: {"unstarted", "backlog"}, false: {"completed"}}[wantOpen]
	candidates := slices.DeleteFunc(slices.Clone(states), func(s linearState) bool { return !slices.Contains(types, s.Type) })
	if i := slices.IndexFunc(candidates, named); i >= 0 {
		return candidates[i], true
	}
	for _, t := range types {
		ofType := slices.DeleteFunc(slices.Clone(states), func(s linearState) bool { return s.Type != t })
		if len(ofType) > 0 {
			return slices.MinFunc(ofType, func(a, b linearState) int { return cmp.Compare(a.Position, b.Position) }), true
		}
	}
	return linearState{}, false
}

func (c *linearClient) teamIssue(ctx context.Context, keyOrURL string) (linearIssue, error) {
	issue, err := c.readIssue(ctx, keyOrURL)
	if err != nil {
		return linearIssue{}, err
	}
	if !slices.Contains(c.scopes, issue.Team.Key) {
		return linearIssue{}, fmt.Errorf("%s belongs to Linear team %s, and this project only changes issues in %s", issue.Identifier, issue.Team.Key, strings.Join(c.scopes, ", "))
	}
	return issue, nil
}

func (c *linearClient) SetIssueState(ctx context.Context, _ string, keyOrURL, state string) (IssueItem, error) {
	issue, err := c.teamIssue(ctx, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	target, ok := linearPickState(issue.Team.States.Nodes, issue.State, state)
	if !ok {
		return IssueItem{}, fmt.Errorf("%s has no %q state, use open, closed, or one of: %s", issue.Identifier, state, strings.Join(linearStateNames(issue.Team.States.Nodes), ", "))
	}
	if target.Name == issue.State.Name {
		return linearItem(issue), nil
	}
	var data struct {
		IssueUpdate struct {
			Issue *linearIssue `json:"issue"`
		} `json:"issueUpdate"`
	}
	gql := `mutation XoIssueUpdate($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { ` + linearIssueDetail + ` } } }`
	if err := c.query(ctx, gql, map[string]any{"id": issue.ID, "input": map[string]string{"stateId": target.ID}}, &data); err != nil {
		return IssueItem{}, err
	}
	if data.IssueUpdate.Issue == nil {
		return IssueItem{}, fmt.Errorf("could not move Linear issue %s to %s", issue.Identifier, target.Name)
	}
	return linearItem(*data.IssueUpdate.Issue), nil
}
