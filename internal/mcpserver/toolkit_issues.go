package mcpserver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func (b *toolkitBuilder) registerIssueTools() {
	addTool(b, "list_issues", (*toolkitBuilder).handleListIssues, hasIssues, openWorldAnnotations(true, false),
		"List the most recently updated issues. Continue with nextCursor. If truncated without a cursor, narrow the query.")
	addTool(b, "read_issue", (*toolkitBuilder).handleReadIssue, hasIssues, openWorldAnnotations(true, false),
		"Read an issue: body, state, labels, assignees, and linked pull requests. Pass its url or key.")
	addHostTool(b, "create_issue", (*toolkitBuilder).handleCreateIssue, hasIssues, openWorldAnnotations(false, false),
		"File an issue in a project's tracker.")
	addHostTool(b, "update_issue", (*toolkitBuilder).handleUpdateIssue, hasIssues, openWorldAnnotations(false, false),
		"Update an issue's title, body, labels, or assignees.")
	addHostTool(b, "comment_on_issue", (*toolkitBuilder).handleCommentOnIssue, hasIssues, openWorldAnnotations(false, false),
		"Post a comment on an issue.")
	addHostTool(b, "set_issue_state", (*toolkitBuilder).handleSetIssueState, hasIssues, openWorldAnnotations(false, false),
		"Move an issue to one of its states (e.g. open or closed).")
	addTool(b, "link_issue", (*toolkitBuilder).handleLinkIssue, alwaysEnabled, writeAnnotations(false),
		"Link an issue to a thread so xocode shows it beside the thread.")
	addTool(b, "unlink_issue", (*toolkitBuilder).handleUnlinkIssue, alwaysEnabled, writeAnnotations(true),
		"Remove an issue link from a thread. The issue itself is not changed.")
	addTool(b, "list_thread_issues", (*toolkitBuilder).handleListThreadIssues, alwaysEnabled, readOnlyAnnotations(),
		"List the issues linked to a thread.")
}

type listIssuesInput struct {
	Cursor    int    `json:"cursor,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	Tracker   string `json:"tracker,omitempty"`
	Scope     string `json:"scope,omitempty"`
	State     string `json:"state,omitempty"`
	Query     string `json:"query,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) issueProject(ctx context.Context, tid domain.ThreadID, projectID string) (domain.Project, string, error) {
	if pid := strings.TrimSpace(projectID); pid != "" {
		proj, ok, err := b.backend.Store.Projects().Get(ctx, domain.ProjectID(pid), false)
		if err != nil {
			return domain.Project{}, "", mapOrchestratorError(err)
		}
		if !ok {
			return domain.Project{}, "", fail(ErrCodeInvalidRequest, "project not found: "+pid)
		}
		return proj, proj.WorkspaceRoot, nil
	}
	view, err := b.projection(ctx, tid)
	if err != nil {
		return domain.Project{}, "", err
	}
	proj, ok, err := b.backend.Store.Projects().Get(ctx, view.Thread.ProjectID, false)
	if err != nil {
		return domain.Project{}, "", mapOrchestratorError(err)
	}
	if !ok {
		return domain.Project{}, "", failf(ErrCodeOrchestrationError, "project %s not found", view.Thread.ProjectID)
	}
	return proj, cmp.Or(view.Thread.WorktreePath, proj.WorkspaceRoot), nil
}

func mapIssueResolverError(err error) error {
	if errors.Is(err, forge.ErrNoIssueTracker) {
		return fail(ErrCodeCapabilityDenied, err.Error())
	}
	return forgeFailure(err)
}

func (b *toolkitBuilder) issuesResolver(ctx context.Context, tid domain.ThreadID, projectID string) (*forge.ProjectIssueResolver, string, error) {
	proj, cwd, err := b.issueProject(ctx, tid, projectID)
	if err != nil {
		return nil, "", err
	}
	if !proj.HasIssueTrackers() && b.backend.Forge == nil {
		return nil, "", fail(ErrCodeCapabilityDenied, forge.ErrNoIssueTracker.Error())
	}
	var gitHost forge.IssueTracker
	if b.backend.Forge != nil {
		gitHost = b.backend.Forge
	}
	return forge.NewProjectIssueResolver(proj, gitHost, b.backend.Trackers), cwd, nil
}

func (b *toolkitBuilder) handleListIssues(ctx context.Context, input listIssuesInput) (any, error) {
	resolver, cwd, err := b.issuesResolver(ctx, b.scope.ThreadID, input.ProjectID)
	if err != nil {
		return nil, err
	}
	items, next, more, err := hostPage(input.Cursor, input.Limit, func(n int) ([]forge.IssueItem, error) {
		return resolver.ListIssues(ctx, cwd, input.State, input.Query, n, input.Tracker, input.Scope)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"issues": items, "nextCursor": next, "truncated": more}, nil
}

type issueTargetInput struct {
	URL       string `json:"url,omitempty"`
	Key       string `json:"key,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	ThreadID  string `json:"threadId,omitempty"`
	Tracker   string `json:"tracker,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

func (b *toolkitBuilder) targetIssueResolver(ctx context.Context, input issueTargetInput) (*forge.ProjectIssueResolver, string, error) {
	if strings.TrimSpace(input.ProjectID) != "" || input.ThreadID == "" {
		return b.issuesResolver(ctx, b.scope.ThreadID, input.ProjectID)
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, "", err
	}
	return b.issuesResolver(ctx, tid, "")
}

func (b *toolkitBuilder) targetIssues(ctx context.Context, input issueTargetInput, ref string) (forge.IssueTracker, string, error) {
	resolver, cwd, err := b.targetIssueResolver(ctx, input)
	if err != nil {
		return nil, "", err
	}
	tracker, err := resolver.ResolveForIssue(ctx, ref, input.Tracker, input.Scope)
	if err != nil {
		return nil, "", mapIssueResolverError(err)
	}
	return tracker, cwd, nil
}

func (b *toolkitBuilder) handleReadIssue(ctx context.Context, input issueTargetInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	issues, cwd, err := b.targetIssues(ctx, input, ref)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.ReadIssue(ctx, cwd, ref))
}

type createIssueInput struct {
	ProjectID string   `json:"projectId,omitempty"`
	Tracker   string   `json:"tracker,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
}

func (b *toolkitBuilder) handleCreateIssue(ctx context.Context, input createIssueInput) (forge.IssueItem, error) {
	resolver, cwd, err := b.issuesResolver(ctx, b.scope.ThreadID, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	issues, err := resolver.ResolveForCreate(ctx, input.Tracker, input.Scope)
	if err != nil {
		return forge.IssueItem{}, mapIssueResolverError(err)
	}
	return forgeResult(issues.CreateIssue(ctx, cwd, input.Title, input.Body, input.Labels, input.Assignees))
}

type updateIssueInput struct {
	issueTargetInput
	Title     *string   `json:"title,omitempty"`
	Body      *string   `json:"body,omitempty"`
	Labels    *[]string `json:"labels,omitempty"`
	Assignees *[]string `json:"assignees,omitempty"`
}

func (b *toolkitBuilder) handleUpdateIssue(ctx context.Context, input updateIssueInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	update := forge.UpdateIssueInput{
		Title:     input.Title,
		Body:      input.Body,
		Labels:    input.Labels,
		Assignees: input.Assignees,
	}
	if update.Empty() {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "specify at least one field to update: title, body, labels, or assignees")
	}
	issues, cwd, err := b.targetIssues(ctx, input.issueTargetInput, ref)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.UpdateIssue(ctx, cwd, ref, update))
}

type commentIssueInput struct {
	issueTargetInput
	Body     string `json:"body"`
	Audience string `json:"audience,omitempty"`
}

func (b *toolkitBuilder) handleCommentOnIssue(ctx context.Context, input commentIssueInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	internal := strings.EqualFold(strings.TrimSpace(input.Audience), string(domain.IssueAudienceInternal))
	issues, cwd, err := b.targetIssues(ctx, input.issueTargetInput, ref)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.CommentIssue(ctx, cwd, ref, input.Body, internal))
}

type setIssueStateInput struct {
	issueTargetInput
	State string `json:"state"`
}

func (b *toolkitBuilder) handleSetIssueState(ctx context.Context, input setIssueStateInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	issues, cwd, err := b.targetIssues(ctx, input.issueTargetInput, ref)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.SetIssueState(ctx, cwd, ref, input.State))
}

func issueFromURL(input issueTargetInput) domain.ThreadLinkedIssue {
	return forge.IssueLink(input.URL, input.Key)
}

func (b *toolkitBuilder) linkedIssue(ctx context.Context, tid domain.ThreadID, input issueTargetInput) (domain.ThreadLinkedIssue, error) {
	issue := issueFromURL(input)
	if issue.Key == "" {
		return domain.ThreadLinkedIssue{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	if issue.Host != "" {
		return issue, nil
	}
	resolver, cwd, err := b.issuesResolver(ctx, tid, input.ProjectID)
	if err != nil {
		return domain.ThreadLinkedIssue{}, err
	}
	issues, err := resolver.ResolveForIssue(ctx, issue.Key, input.Tracker, input.Scope)
	if err != nil {
		return domain.ThreadLinkedIssue{}, mapIssueResolverError(err)
	}
	item, err := issues.ReadIssue(ctx, cwd, issue.Key)
	if err != nil {
		return domain.ThreadLinkedIssue{}, forgeFailure(err)
	}
	return domain.ThreadLinkedIssue{Host: item.Host, Scope: item.Scope, Key: item.Key, URL: item.URL}, nil
}

func (b *toolkitBuilder) storedIssue(ctx context.Context, tid domain.ThreadID, input issueTargetInput) (domain.ThreadLinkedIssue, error) {
	issue := issueFromURL(input)
	if issue.Key == "" {
		return domain.ThreadLinkedIssue{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	issues, err := b.backend.Store.ThreadLinks().ListIssues(ctx, tid)
	if err != nil {
		return domain.ThreadLinkedIssue{}, err
	}
	matches := slices.DeleteFunc(issues, func(linked domain.ThreadLinkedIssue) bool {
		return !strings.EqualFold(strings.TrimPrefix(linked.Key, "#"), strings.TrimPrefix(issue.Key, "#")) ||
			cmp.Or(issue.Scope, linked.Scope) != linked.Scope || cmp.Or(issue.Host, linked.Host) != linked.Host
	})
	switch len(matches) {
	case 0:
		return issue, nil
	case 1:
		return matches[0], nil
	default:
		return domain.ThreadLinkedIssue{}, fail(ErrCodeInvalidRequest, "several linked issues have that key, pass the full url")
	}
}

func (b *toolkitBuilder) handleLinkIssue(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	issue, err := b.linkedIssue(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	issue.Source = "agent"
	linked, err := forge.LinkIssue(ctx, b.backend.Store, tid, issue)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"host": issue.Host, "scope": issue.Scope, "key": issue.Key, "url": issue.URL, "alreadyLinked": linked}, nil
}

func (b *toolkitBuilder) handleUnlinkIssue(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	issue, err := b.storedIssue(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	host, scope, key := issue.Host, issue.Scope, issue.Key
	deleted, err := b.backend.Store.ThreadLinks().DeleteIssue(ctx, tid, host, scope, key)
	return map[string]any{"host": host, "scope": scope, "key": key, "wasLinked": deleted}, err
}

func (b *toolkitBuilder) handleListThreadIssues(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	issues, err := b.backend.Store.ThreadLinks().ListIssues(ctx, tid)
	return map[string]any{"issues": issues}, err
}
