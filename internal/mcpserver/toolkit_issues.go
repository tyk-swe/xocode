package mcpserver

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func (b *toolkitBuilder) registerIssueTools() {
	hasIssues := b.backend.Forge != nil && b.scope.ForgeAvailable || b.scope.IssueTracker

	addTypedTool(b, &mcp.Tool{
		Name:        "list_issues",
		Description: "List issues in a project's tracker, newest updated first.",
		Annotations: openWorldAnnotations(true, false),
	}, hasIssues, b.handleListIssues)

	addTypedTool(b, &mcp.Tool{
		Name:        "read_issue",
		Description: "Read an issue: body, state, labels, assignees, and linked pull requests. Pass its url or key.",
		Annotations: openWorldAnnotations(true, false),
	}, hasIssues, b.handleReadIssue)

	addHostTool(b, &mcp.Tool{
		Name:        "create_issue",
		Description: "File an issue in a project's tracker.",
		Annotations: openWorldAnnotations(false, false),
	}, hasIssues, b.handleCreateIssue)

	addHostTool(b, &mcp.Tool{
		Name:        "comment_on_issue",
		Description: "Post a comment on an issue.",
		Annotations: openWorldAnnotations(false, false),
	}, hasIssues, b.handleCommentOnIssue)

	addHostTool(b, &mcp.Tool{
		Name:        "set_issue_state",
		Description: "Move an issue to one of its states (e.g. open or closed).",
		Annotations: openWorldAnnotations(false, false),
	}, hasIssues, b.handleSetIssueState)

	addTypedTool(b, &mcp.Tool{
		Name:        "link_issue",
		Description: "Link an issue to a thread so xocode shows it beside the thread.",
		Annotations: writeAnnotations(false),
	}, true, b.handleLinkIssue)

	addTypedTool(b, &mcp.Tool{
		Name:        "unlink_issue",
		Description: "Remove an issue link from a thread. The issue itself is not changed.",
		Annotations: writeAnnotations(true),
	}, true, b.handleUnlinkIssue)

	addTypedTool(b, &mcp.Tool{
		Name:        "list_thread_issues",
		Description: "List the issues linked to a thread.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleListThreadIssues)
}

type listIssuesInput struct {
	ProjectID string `json:"projectId,omitempty"`
	State     string `json:"state,omitempty"`
	Query     string `json:"query,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) issueProject(ctx context.Context, tid domain.ThreadID, projectID string) (domain.Project, string, error) {
	if pid := strings.TrimSpace(projectID); pid != "" {
		proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, domain.ProjectID(pid), false)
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
	proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, view.Thread.ProjectID, false)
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
	items, err := issues.ListIssues(ctx, cwd, input.State, input.Query, clampPositiveInt(input.Limit, 30, 100))
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{"issues": items}, nil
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
	item, err := issues.ReadIssue(ctx, cwd, ref)
	if err != nil {
		return forge.IssueItem{}, forgeFailure(err)
	}
	return item, nil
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
	item, err := issues.CreateIssue(ctx, cwd, input.Title, input.Body, input.Labels, input.Assignees)
	if err != nil {
		return forge.IssueItem{}, forgeFailure(err)
	}
	return item, nil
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
	item, err := issues.CommentIssue(ctx, cwd, ref, input.Body, internal)
	if err != nil {
		return forge.IssueItem{}, forgeFailure(err)
	}
	return item, nil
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
	item, err := issues.SetIssueState(ctx, cwd, ref, input.State)
	if err != nil {
		return forge.IssueItem{}, forgeFailure(err)
	}
	return item, nil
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
	issues, _ := b.backend.Engine.Store().ThreadLinks().ListIssues(ctx, tid)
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
	if err := b.backend.Engine.Store().ThreadLinks().UpsertIssue(ctx, tid, domain.ThreadLinkedIssue{
		Host: issue.Host, Scope: issue.Scope, Key: issue.Key, URL: issue.URL, Source: "agent", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"host": issue.Host, "scope": issue.Scope, "key": issue.Key, "url": issue.URL, "alreadyLinked": false}, nil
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
	deleted, err := b.backend.Engine.Store().ThreadLinks().DeleteIssue(ctx, tid, host, scope, key)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"host": host, "scope": scope, "key": key, "wasLinked": deleted}, nil
}

func (b *toolkitBuilder) handleListThreadIssues(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	issues, err := b.backend.Engine.Store().ThreadLinks().ListIssues(ctx, tid)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"issues": issues}, nil
}
