package mcpserver

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func (b *toolkitBuilder) registerIssueTools() {
	hasForge := b.backend.Forge != nil && b.scope.ForgeAvailable

	addTypedTool(b, &mcp.Tool{
		Name:        "list_issues",
		Description: "List issues in a project's tracker, newest updated first.",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handleListIssues)

	addTypedTool(b, &mcp.Tool{
		Name:        "read_issue",
		Description: "Read an issue: body, state, labels, assignees, and linked pull requests. Pass its url or key.",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handleReadIssue)

	addTypedTool(b, &mcp.Tool{
		Name:        "create_issue",
		Description: "File an issue in a project's tracker.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handleCreateIssue)

	addTypedTool(b, &mcp.Tool{
		Name:        "comment_on_issue",
		Description: "Post a comment on an issue.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handleCommentOnIssue)

	addTypedTool(b, &mcp.Tool{
		Name:        "set_issue_state",
		Description: "Move an issue to one of its states (e.g. open or closed).",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handleSetIssueState)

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

func (b *toolkitBuilder) issueCwd(ctx context.Context, projectID string) (string, error) {
	if pid := strings.TrimSpace(projectID); pid != "" {
		proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, domain.ProjectID(pid), false)
		if err != nil {
			return "", mapOrchestratorError(err)
		}
		if !ok {
			return "", fail(ErrCodeInvalidRequest, "project not found: "+pid)
		}
		return proj.WorkspaceRoot, nil
	}
	cwd, err := b.threadCwd(ctx, b.scope.ThreadID)
	return cwd, err
}

func (b *toolkitBuilder) handleListIssues(ctx context.Context, input listIssuesInput) (any, error) {
	cwd, err := b.issueCwd(ctx, input.ProjectID)
	if err != nil {
		return nil, err
	}
	items, err := b.backend.Forge.ListIssues(ctx, cwd, input.State, input.Query, clampPositiveInt(input.Limit, 30, 100))
	if err != nil {
		return nil, fail(ErrCodeOrchestrationError, err.Error())
	}
	return map[string]any{"issues": items}, nil
}

type issueTargetInput struct {
	URL       string `json:"url,omitempty"`
	Key       string `json:"key,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	ThreadID  string `json:"threadId,omitempty"`
}

func (b *toolkitBuilder) handleReadIssue(ctx context.Context, input issueTargetInput) (forge.IssueItem, error) {
	ref := cmp.Or(input.URL, input.Key)
	if ref == "" {
		return forge.IssueItem{}, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	cwd, err := b.issueCwd(ctx, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	item, err := b.backend.Forge.ReadIssue(ctx, cwd, ref)
	if err != nil {
		return forge.IssueItem{}, fail(ErrCodeOrchestrationError, err.Error())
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
	cwd, err := b.issueCwd(ctx, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	item, err := b.backend.Forge.CreateIssue(ctx, cwd, input.Title, input.Body, input.Labels, input.Assignees)
	if err != nil {
		return forge.IssueItem{}, fail(ErrCodeOrchestrationError, err.Error())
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
	if strings.EqualFold(strings.TrimSpace(input.Audience), string(domain.IssueAudienceInternal)) {
		return forge.IssueItem{}, fail(ErrCodeCapabilityDenied, "GitHub issues do not support internal-only comments")
	}
	cwd, err := b.issueCwd(ctx, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	item, err := b.backend.Forge.CommentIssue(ctx, cwd, ref, input.Body)
	if err != nil {
		return forge.IssueItem{}, fail(ErrCodeOrchestrationError, err.Error())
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
	cwd, err := b.issueCwd(ctx, input.ProjectID)
	if err != nil {
		return forge.IssueItem{}, err
	}
	item, err := b.backend.Forge.SetIssueState(ctx, cwd, ref, input.State)
	if err != nil {
		return forge.IssueItem{}, fail(ErrCodeOrchestrationError, err.Error())
	}
	return item, nil
}

func (b *toolkitBuilder) handleLinkIssue(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	host, scope, key := "github.com", "", input.Key
	if input.URL != "" {
		if h, s, k, err := forge.ParseIssueURL(input.URL); err == nil {
			host, scope, key = h, s, k
		}
	}
	if key == "" {
		return nil, fail(ErrCodeInvalidRequest, "url or key is required")
	}
	if err := b.backend.Engine.Store().ThreadLinks().UpsertIssue(ctx, tid, domain.ThreadLinkedIssue{
		Host: host, Scope: scope, Key: key, URL: input.URL, Source: "agent", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"host": host, "scope": scope, "key": key, "url": input.URL, "alreadyLinked": false}, nil
}

func (b *toolkitBuilder) handleUnlinkIssue(ctx context.Context, input issueTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	host, scope, key := "github.com", "", input.Key
	if input.URL != "" {
		if h, s, k, err := forge.ParseIssueURL(input.URL); err == nil {
			host, scope, key = h, s, k
		}
	}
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
