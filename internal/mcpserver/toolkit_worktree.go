package mcpserver

import (
	"context"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/proc"
)

func (b *toolkitBuilder) registerWorktreeTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_worktree_status",
		Description: "Report this thread's worktree: attached or not, path, branch, project root, and the startFromOrigin default. Check before xo_worktree_handoff.",
		Annotations: readOnlyAnnotations(),
	}, b.scope.ThreadID != "", b.handleWorktreeStatus)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_worktree_list",
		Description: "List branch refs and checkout paths for a thread's workspace. Omit threadId for this thread. Detached worktrees with no branch are left out.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleWorktreeList)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_worktree_handoff",
		Description: "Move THIS thread into a new git worktree on a new branch. Call last in your turn. The move ends the live session. continuationPrompt resumes work there next turn. Not in plan mode. Setup scripts run only for a full-access caller.",
		Annotations: openWorldAnnotations(false, true),
	}, b.scope.ThreadID != "", b.handleWorktreeHandoff)
}

type emptyInput struct{}

func (b *toolkitBuilder) handleWorktreeStatus(ctx context.Context, _ emptyInput) (any, error) {
	if err := requireThreadScope(b.scope, "xo_worktree_status"); err != nil {
		return nil, err
	}
	proj, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	project, ok, err := b.backend.Engine.Store().Projects().Get(ctx, proj.Thread.ProjectID, false)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if !ok {
		return nil, fail(ErrCodeOrchestrationError, "project not found")
	}
	defaultStart := false
	if b.backend.Config != nil {
		defaultStart = b.backend.Config().NewWorktreesStartFromOrigin
	}
	if project.DefaultStartFromOrigin != nil {
		defaultStart = *project.DefaultStartFromOrigin
	}
	var wtPath, branch *string
	if proj.Thread.WorktreePath != "" {
		p := proj.Thread.WorktreePath
		wtPath = &p
	}
	if proj.Thread.Branch != "" {
		br := proj.Thread.Branch
		branch = &br
	}
	return map[string]any{
		"attached":               proj.Thread.IsIsolatedWorktree(),
		"worktreePath":           wtPath,
		"branch":                 branch,
		"projectWorkspaceRoot":   project.WorkspaceRoot,
		"defaultStartFromOrigin": defaultStart,
	}, nil
}

type worktreeListInput struct {
	ThreadID string `json:"threadId,omitempty"`
	Query    string `json:"query,omitempty"`
	Cursor   int    `json:"cursor,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handleWorktreeList(ctx context.Context, input worktreeListInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "worktree", "list", "--porcelain")
	cmd.Dir = cwd
	proc.KillGroupOnCancel(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, failf(ErrCodeOrchestrationError, "git worktree list failed: %v", err)
	}
	type wtRef struct {
		Branch string `json:"branch"`
		Path   string `json:"path"`
	}
	var refs []wtRef
	var curPath, curBranch string
	flush := func() {
		if curPath != "" && curBranch != "" {
			if input.Query == "" || strings.Contains(strings.ToLower(curBranch), strings.ToLower(input.Query)) {
				refs = append(refs, wtRef{Branch: curBranch, Path: curPath})
			}
		}
		curPath, curBranch = "", ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "worktree "):
			curPath = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			curBranch = strings.TrimPrefix(line, "branch refs/heads/")
		}
	}
	flush()
	limit := clampPositiveInt(input.Limit, 50, 100)
	start := min(max(input.Cursor, 0), len(refs))
	end := min(start+limit, len(refs))
	var next *int
	if end < len(refs) {
		next = &end
	}
	return map[string]any{"refs": refs[start:end], "nextCursor": next}, nil
}

type worktreeHandoffInput struct {
	Branch             string `json:"branch"`
	BaseRef            string `json:"baseRef,omitempty"`
	StartFromOrigin    *bool  `json:"startFromOrigin,omitempty"`
	RunSetupScript     *bool  `json:"runSetupScript,omitempty"`
	ContinuationPrompt string `json:"continuationPrompt,omitempty"`
}

func (b *toolkitBuilder) handleWorktreeHandoff(ctx context.Context, input worktreeHandoffInput) (any, error) {
	caller, err := requireFullOrDefaultCaller(ctx, b.backend, b.scope, "xo_worktree_handoff")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(input.Branch) == "" {
		return nil, fail(ErrCodeInvalidRequest, "branch is required")
	}
	setupDenied := assertHostAccess(caller.Thread, "xo_worktree_handoff with runSetupScript")
	if setupDenied != nil && input.RunSetupScript != nil && *input.RunSetupScript {
		return nil, setupDenied
	}
	startOrigin := false
	if input.StartFromOrigin != nil {
		startOrigin = *input.StartFromOrigin
	} else if b.backend.Config != nil {
		startOrigin = b.backend.Config().NewWorktreesStartFromOrigin
	}
	runSetup := setupDenied == nil && (input.RunSetupScript == nil || *input.RunSetupScript)
	res, err := b.backend.Engine.HandoffThreadToWorktree(ctx, orchestrator.WorktreeHandoffInput{
		ThreadID:           b.scope.ThreadID,
		Branch:             input.Branch,
		BaseRef:            input.BaseRef,
		StartFromOrigin:    startOrigin,
		RunSetupScript:     runSetup,
		ContinuationPrompt: input.ContinuationPrompt,
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
		"worktreePath":      res.WorktreePath,
		"branch":            res.Branch,
		"baseRef":           res.BaseRef,
		"startedFromOrigin": res.StartedFromOrigin,
		"setupScript":       map[string]any{"status": res.SetupScriptStatus, "detail": res.SetupScriptDetail},
		"continuation":      map[string]any{"status": res.Continuation, "delivery": res.Delivery},
		"note":              "Thread moved to worktree. End your turn now.",
	}, nil
}
