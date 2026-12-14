package mcpserver

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/store"
)

func (b *toolkitBuilder) registerIssueTools() {
	hasIssues := b.backend.Forge != nil && b.scope.ForgeAvailable || b.scope.IssueTracker

	addTool(b, "list_issues", b.handleListIssues, hasIssues, openWorldAnnotations(true, false),
		"List the most recently updated issues. Continue with nextCursor. If truncated without a cursor, narrow the query.")
	addTool(b, "read_issue", b.handleReadIssue, hasIssues, openWorldAnnotations(true, false),
		"Read an issue: body, state, labels, assignees, and linked pull requests. Pass its url or key.")
	addHostTool(b, "create_issue", b.handleCreateIssue, hasIssues, openWorldAnnotations(false, false),
		"File an issue in a project's tracker.")
	addHostTool(b, "comment_on_issue", b.handleCommentOnIssue, hasIssues, openWorldAnnotations(false, false),
		"Post a comment on an issue.")
	addHostTool(b, "set_issue_state", b.handleSetIssueState, hasIssues, openWorldAnnotations(false, false),
		"Move an issue to one of its states (e.g. open or closed).")
	addTool(b, "link_issue", b.handleLinkIssue, true, writeAnnotations(false),
		"Link an issue to a thread so xocode shows it beside the thread.")
	addTool(b, "unlink_issue", b.handleUnlinkIssue, true, writeAnnotations(true),
		"Remove an issue link from a thread. The issue itself is not changed.")
	addTool(b, "list_thread_issues", b.handleListThreadIssues, true, readOnlyAnnotations(),
		"List the issues linked to a thread.")
}

type listIssuesInput struct {
	Cursor    int    `json:"cursor,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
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

func (b *toolkitBuilder) issues(ctx context.Context, tid domain.ThreadID, projectID string) (forge.IssueTracker, string, error) {
	proj, cwd, err := b.issueProject(ctx, tid, projectID)
	if err != nil {
		return nil, "", err
	}
	if proj.IssueTracker == nil && b.backend.Forge == nil {
		return nil, "", fail(ErrCodeCapabilityDenied, "this project has no issue tracker and no Git host xocode can reach")
	}
	if proj.IssueTracker == nil {
		return b.backend.Forge, cwd, nil
	}
	tracker, err := b.backend.Trackers(ctx, *proj.IssueTracker)
	if err != nil {
		return nil, "", forgeFailure(err)
	}
	return tracker, cwd, nil
}

func (b *toolkitBuilder) handleListIssues(ctx context.Context, input listIssuesInput) (any, error) {
	issues, cwd, err := b.issues(ctx, b.scope.ThreadID, input.ProjectID)
	if err != nil {
		return nil, err
	}
	items, next, more, err := hostPage(input.Cursor, input.Limit, func(n int) ([]forge.IssueItem, error) {
		return issues.ListIssues(ctx, cwd, input.State, input.Query, n)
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
}

func (b *toolkitBuilder) targetIssues(ctx context.Context, input issueTargetInput) (forge.IssueTracker, string, error) {
	if strings.TrimSpace(input.ProjectID) != "" || input.ThreadID == "" {
		return b.issues(ctx, b.scope.ThreadID, input.ProjectID)
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, "", err
	}
	return b.issues(ctx, tid, "")
}

func (b *toolkitBuilder) handleReadIssue(ctx context.Context, input issueTargetInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	issues, cwd, err := b.targetIssues(ctx, input)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.ReadIssue(ctx, cwd, ref))
}

type createIssueInput struct {
	ProjectID string   `json:"projectId,omitempty"`
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
}

func (b *toolkitBuilder) handleCreateIssue(ctx context.Context, input createIssueInput) (forge.IssueItem, error) {
	issues, cwd, err := b.issues(ctx, b.scope.ThreadID, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.CreateIssue(ctx, cwd, input.Title, input.Body, input.Labels, input.Assignees))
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
	issues, cwd, err := b.targetIssues(ctx, input.issueTargetInput)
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
	issues, cwd, err := b.targetIssues(ctx, input.issueTargetInput)
	if err != nil {
		return forge.IssueItem{}, err
	}
	return forgeResult(issues.SetIssueState(ctx, cwd, ref, input.State))
}

func issueFromURL(input issueTargetInput) domain.ThreadLinkedIssue {
	for _, parse := range []func(string) (string, string, string, error){forge.ParseTrackerIssueURL, forge.ParseIssueURL} {
		if host, scope, key, err := parse(input.URL); err == nil {
			return domain.ThreadLinkedIssue{Host: host, Scope: scope, Key: key, URL: input.URL}
		}
	}
	return domain.ThreadLinkedIssue{Key: input.Key, URL: input.URL}
}

func (b *toolkitBuilder) linkedIssue(ctx context.Context, tid domain.ThreadID, input issueTargetInput) (domain.ThreadLinkedIssue, error) {
	issue := issueFromURL(input)
	if issue.Key == "" {
		return domain.ThreadLinkedIssue{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	if issue.Host != "" {
		return issue, nil
	}
	issues, cwd, err := b.issues(ctx, tid, input.ProjectID)
	if err != nil {
		return domain.ThreadLinkedIssue{}, err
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
	issue, err := b.linkedIssue(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	var linked bool
	err = b.backend.Store.WithTx(ctx, func(tx *store.Tx) error {
		links := tx.ThreadLinks()
		current, err := links.ListIssues(ctx, tid)
		if err != nil {
			return err
		}
		linked = slices.ContainsFunc(current, func(link domain.ThreadLinkedIssue) bool {
			return link.Host == issue.Host && link.Scope == issue.Scope && link.Key == issue.Key
		})
		if linked {
			return nil
		}
		issue.Source = "agent"
		return links.UpsertIssue(ctx, tid, issue)
	})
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
