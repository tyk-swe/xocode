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

type azureAssignee string

func (a *azureAssignee) UnmarshalJSON(raw []byte) error {
	var identity azureIdentity
	if json.Unmarshal(raw, &identity) == nil {
		*a = azureAssignee(identity.login())
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	*a = azureAssignee(text)
	return nil
}

type azureWorkItem struct {
	ID     int `json:"id"`
	Fields struct {
		Title        string        `json:"System.Title"`
		State        string        `json:"System.State"`
		WorkItemType string        `json:"System.WorkItemType"`
		Description  string        `json:"System.Description"`
		ReproSteps   string        `json:"Microsoft.VSTS.TCM.ReproSteps"`
		Tags         string        `json:"System.Tags"`
		ChangedDate  string        `json:"System.ChangedDate"`
		AssignedTo   azureAssignee `json:"System.AssignedTo"`
	} `json:"fields"`
}

type azureState struct {
	Name     string `json:"name"`
	Category string `json:"category"`
}

type azureWorkItemType struct {
	Name       string       `json:"name"`
	IsDisabled bool         `json:"isDisabled"`
	States     []azureState `json:"states"`
}

type azurePatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

type azureWorkItemRef struct {
	project []string
	id      int
}

func azureWorkItemFrom(project []string, key string) (azureWorkItemRef, error) {
	id, err := strconv.Atoi(key)
	if err != nil || id <= 0 {
		return azureWorkItemRef{}, fmt.Errorf("invalid Azure DevOps work item %q", key)
	}
	return azureWorkItemRef{project: project, id: id}, nil
}

func (c *azureClient) workItemRef(keyOrURL string) (azureWorkItemRef, error) {
	if _, scope, key, err := ParseIssueURL(keyOrURL); err == nil {
		return azureWorkItemFrom(azureSegments(scope), key)
	}
	return azureWorkItemFrom(c.projectSegments(), strings.TrimPrefix(strings.TrimSpace(keyOrURL), "#"))
}

func (r azureWorkItemRef) path() string {
	return fmt.Sprintf("%s/_apis/wit/workitems/%d", azureJoin(r.project), r.id)
}

func azureTags(tags string) []string {
	parts := strings.Split(tags, ";")
	names := make([]string, 0, len(parts))
	for _, part := range parts {
		if name := strings.TrimSpace(part); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func (c *azureClient) issueItem(project []string, item azureWorkItem, states []azureState) IssueItem {
	names := make([]string, len(states))
	for i, s := range states {
		names[i] = s.Name
	}
	assignees := slices.DeleteFunc([]string{string(item.Fields.AssignedTo)}, func(a string) bool { return a == "" })
	return IssueItem{
		Host: c.repo.Host, Scope: strings.Join(project, "/"), Key: strconv.Itoa(item.ID),
		URL:   fmt.Sprintf("%s%s/_workitems/edit/%d", c.repo.WebURL, azureJoin(project), item.ID),
		Title: item.Fields.Title, Body: cmp.Or(item.Fields.Description, item.Fields.ReproSteps), State: item.Fields.State,
		States: names, Labels: azureTags(item.Fields.Tags), Assignees: assignees, UpdatedAt: item.Fields.ChangedDate,
	}
}

func (c *azureClient) workItemTypes(ctx context.Context, project []string) ([]azureWorkItemType, error) {
	return azureList[azureWorkItemType](ctx, c.api, azureVersioned(azureJoin(project)+"/_apis/wit/workitemtypes"))
}

func (c *azureClient) readWorkItem(ctx context.Context, ref azureWorkItemRef) (azureWorkItem, []azureState, error) {
	var item azureWorkItem
	if _, err := c.api.do(ctx, http.MethodGet, azureVersioned(ref.path()), nil, &item); err != nil {
		return azureWorkItem{}, nil, err
	}
	states, err := azureList[azureState](ctx, c.api, azureVersioned(azureJoin(ref.project)+"/_apis/wit/workitemtypes/"+url.PathEscape(item.Fields.WorkItemType)+"/states"))
	return item, states, err
}

func wiqlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func azureClosedStates(t azureWorkItemType) []string {
	var closed []string
	for _, s := range t.States {
		if slices.Contains([]string{"Resolved", "Completed", "Removed"}, s.Category) {
			closed = append(closed, wiqlQuote(s.Name))
		}
	}
	return closed
}

func azureStateTerm(t azureWorkItemType, closed bool) (string, bool) {
	ofType := "[System.WorkItemType] = " + wiqlQuote(t.Name)
	states := azureClosedStates(t)
	switch {
	case len(states) == 0:
		return ofType, !closed
	case closed:
		return "(" + ofType + " AND [System.State] IN (" + strings.Join(states, ", ") + "))", true
	default:
		return "(" + ofType + " AND [System.State] NOT IN (" + strings.Join(states, ", ") + "))", true
	}
}

func (c *azureClient) stateClause(ctx context.Context, project []string, state string) (string, bool, error) {
	switch state {
	case "all":
		return "", true, nil
	case "", "open", "closed":
	default:
		return "", false, fmt.Errorf("unsupported Azure DevOps issue state %q (expected open, closed, or all)", state)
	}
	types, err := c.workItemTypes(ctx, project)
	if err != nil {
		return "", false, err
	}
	var terms []string
	for _, t := range types {
		if term, ok := azureStateTerm(t, state == "closed"); ok {
			terms = append(terms, term)
		}
	}
	if len(terms) == 0 {
		return "", false, nil
	}
	return " AND (" + strings.Join(terms, " OR ") + ")", true, nil
}

func wiqlTitleFilter(query string) string {
	q := strings.TrimSpace(query)
	if q == "" {
		return ""
	}
	return " AND [System.Title] CONTAINS " + wiqlQuote(q)
}

func (c *azureClient) ListIssues(ctx context.Context, _ string, state, query string, limit int) ([]IssueItem, error) {
	project := c.projectSegments()
	clause, matchable, err := c.stateClause(ctx, project, state)
	if err != nil || !matchable {
		return []IssueItem{}, err
	}
	var found struct {
		WorkItems []struct {
			ID int `json:"id"`
		} `json:"workItems"`
	}
	wiql := "SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project" + clause + wiqlTitleFilter(query) + " ORDER BY [System.ChangedDate] DESC"
	if _, err := c.api.do(ctx, http.MethodPost, azureURL(azureJoin(project)+"/_apis/wit/wiql", azureAPIVersion, url.Values{"$top": {strconv.Itoa(limit)}}), map[string]string{"query": wiql}, &found); err != nil {
		return nil, err
	}
	if len(found.WorkItems) == 0 {
		return []IssueItem{}, nil
	}
	ids := make([]string, len(found.WorkItems))
	for i, w := range found.WorkItems {
		ids[i] = strconv.Itoa(w.ID)
	}
	items, err := azureList[azureWorkItem](ctx, c.api, azureURL(azureJoin(project)+"/_apis/wit/workitems", azureAPIVersion, url.Values{
		"ids":    {strings.Join(ids, ",")},
		"fields": {"System.Title,System.State,System.WorkItemType,System.Tags,System.ChangedDate,System.AssignedTo"},
	}))
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(items, func(a, b azureWorkItem) int {
		return cmp.Compare(slices.Index(ids, strconv.Itoa(a.ID)), slices.Index(ids, strconv.Itoa(b.ID)))
	})
	out := make([]IssueItem, 0, len(items))
	for _, item := range items {
		out = append(out, c.issueItem(project, item, nil))
	}
	return out, nil
}

func (c *azureClient) ReadIssue(ctx context.Context, _ string, keyOrURL string) (IssueItem, error) {
	ref, err := c.workItemRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	item, states, err := c.readWorkItem(ctx, ref)
	if err != nil {
		return IssueItem{}, err
	}
	return c.issueItem(ref.project, item, states), nil
}

func azureIssueType(types []azureWorkItemType) (azureWorkItemType, bool) {
	enabled := slices.DeleteFunc(slices.Clone(types), func(t azureWorkItemType) bool { return t.IsDisabled })
	for _, preferred := range []string{"Issue", "Bug", "Task", "User Story", "Product Backlog Item"} {
		if i := slices.IndexFunc(enabled, func(t azureWorkItemType) bool { return t.Name == preferred }); i >= 0 {
			return enabled[i], true
		}
	}
	if len(enabled) == 0 {
		return azureWorkItemType{}, false
	}
	return enabled[0], true
}

func (c *azureClient) CreateIssue(ctx context.Context, _ string, title, body string, labels, assignees []string) (IssueItem, error) {
	if len(assignees) > 1 {
		return IssueItem{}, unsupported(KindAzureDevOps, "more than one assignee, a work item has a single Assigned To")
	}
	project := c.projectSegments()
	types, err := c.workItemTypes(ctx, project)
	if err != nil {
		return IssueItem{}, err
	}
	kind, ok := azureIssueType(types)
	if !ok {
		return IssueItem{}, errors.New("the project offers no work item type to file")
	}
	ops := []azurePatchOp{{Op: "add", Path: "/fields/System.Title", Value: title}}
	if body != "" {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.Description", Value: body})
	}
	if len(labels) > 0 {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.Tags", Value: strings.Join(labels, "; ")})
	}
	if len(assignees) == 1 {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.AssignedTo", Value: strings.TrimPrefix(assignees[0], "@")})
	}
	var item azureWorkItem
	if _, err := c.api.send(ctx, http.MethodPost, azureVersioned(azureJoin(project)+"/_apis/wit/workitems/"+url.PathEscape("$"+kind.Name)), azureJSONPatch, ops, &item); err != nil {
		return IssueItem{}, err
	}
	return c.issueItem(project, item, kind.States), nil
}

func (c *azureClient) UpdateIssue(ctx context.Context, cwd, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	if in.Assignees != nil && len(*in.Assignees) > 1 {
		return IssueItem{}, unsupported(KindAzureDevOps, "more than one assignee, a work item has a single Assigned To")
	}
	ref, err := c.workItemRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var ops []azurePatchOp
	if in.Title != nil {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.Title", Value: *in.Title})
	}
	if in.Body != nil {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.Description", Value: *in.Body})
	}
	if in.Labels != nil {
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.Tags", Value: strings.Join(*in.Labels, "; ")})
	}
	if in.Assignees != nil {
		assignee := ""
		if len(*in.Assignees) == 1 {
			assignee = strings.TrimPrefix((*in.Assignees)[0], "@")
		}
		ops = append(ops, azurePatchOp{Op: "add", Path: "/fields/System.AssignedTo", Value: assignee})
	}
	if _, err := c.api.send(ctx, http.MethodPatch, azureVersioned(ref.path()), azureJSONPatch, ops, nil); err != nil {
		return IssueItem{}, err
	}
	return c.ReadIssue(ctx, cwd, keyOrURL)
}

func (c *azureClient) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	if internal {
		return IssueItem{}, unsupported(KindAzureDevOps, "internal comments, everyone who can see a work item sees all of its comments")
	}
	ref, err := c.workItemRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	path := azureURL(fmt.Sprintf("%s/_apis/wit/workItems/%d/comments", azureJoin(ref.project), ref.id), azureCommentsVersion, url.Values{"format": {"markdown"}})
	if _, err := c.api.do(ctx, http.MethodPost, path, map[string]string{"text": body}, nil); err != nil {
		return IssueItem{}, err
	}
	return c.ReadIssue(ctx, cwd, keyOrURL)
}

func azurePickState(states []azureState, want string) (string, bool) {
	name := strings.TrimSpace(want)
	if i := slices.IndexFunc(states, func(s azureState) bool { return strings.EqualFold(s.Name, name) }); i >= 0 {
		return states[i].Name, true
	}
	opened := []string{"Proposed", "InProgress"}
	categories := map[string][]string{"open": opened, "reopen": opened, "closed": {"Completed"}, "close": {"Completed"}}[strings.ToLower(name)]
	for _, category := range categories {
		if i := slices.IndexFunc(states, func(s azureState) bool { return s.Category == category }); i >= 0 {
			return states[i].Name, true
		}
	}
	return "", false
}

func azureStateCategory(states []azureState, current string) string {
	if i := slices.IndexFunc(states, func(s azureState) bool { return strings.EqualFold(s.Name, current) }); i >= 0 {
		return states[i].Category
	}
	return ""
}

func azureStateSatisfies(states []azureState, current, want string) bool {
	trimmed := strings.TrimSpace(want)
	if strings.EqualFold(current, trimmed) {
		return true
	}
	category := azureStateCategory(states, current)
	switch strings.ToLower(trimmed) {
	case "open", "reopen":
		return category == "Proposed" || category == "InProgress"
	case "closed", "close":
		return category == "Completed" || category == "Resolved" || category == "Removed"
	default:
		return false
	}
}

func (c *azureClient) SetIssueState(ctx context.Context, _ string, keyOrURL, state string) (IssueItem, error) {
	ref, err := c.workItemRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	item, states, err := c.readWorkItem(ctx, ref)
	if err != nil {
		return IssueItem{}, err
	}
	if azureStateSatisfies(states, item.Fields.State, state) {
		return c.issueItem(ref.project, item, states), nil
	}
	target, ok := azurePickState(states, state)
	if !ok {
		return IssueItem{}, fmt.Errorf("work item %d (%s) has no %q state, use open, closed, or one of: %s", ref.id, item.Fields.WorkItemType, state, strings.Join(c.issueItem(ref.project, item, states).States, ", "))
	}
	var updated azureWorkItem
	if _, err := c.api.send(ctx, http.MethodPatch, azureVersioned(ref.path()), azureJSONPatch, []azurePatchOp{{Op: "add", Path: "/fields/System.State", Value: target}}, &updated); err != nil {
		return IssueItem{}, err
	}
	return c.issueItem(ref.project, updated, states), nil
}
