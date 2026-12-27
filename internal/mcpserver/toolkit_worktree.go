package mcpserver

import (
	"cmp"
	"context"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func (b *toolkitBuilder) registerWorktreeTools() {
	addThreadTool(b, "xo_worktree_status", (*toolkitBuilder).handleWorktreeStatus, alwaysEnabled, readOnlyAnnotations(),
		"Report this thread's worktree: attached or not, path, branch, project root, and the startFromOrigin default. Check before xo_worktree_handoff.")
	addTool(b, "xo_worktree_list", (*toolkitBuilder).handleWorktreeList, alwaysEnabled, readOnlyAnnotations(),
		"List local and remote branches with commit IDs and checkout paths. Matching remote branches are hidden unless requested. Omit threadId for this thread.")
	addThreadTool(b, "xo_worktree_handoff", (*toolkitBuilder).handleWorktreeHandoff, alwaysEnabled, openWorldAnnotations(false, true),
		"Move THIS thread into a new git worktree on a new branch. Call last in your turn. The move ends the live session. continuationPrompt resumes work there next turn. Not in plan mode. Setup scripts run only for a full-access caller.")
}

type emptyInput struct{}

func (b *toolkitBuilder) startFromOrigin(project domain.Project, override *bool) bool {
	if override != nil {
		return *override
	}
	var cfg config.Config
	if b.backend.Config != nil {
		cfg = b.backend.Config()
	}
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err == nil {
		return config.ResolveProjectSettings(cfg, project, repoCfg, repoHash, repoFound).DefaultStartFromOrigin.Value
	}
	if project.DefaultStartFromOrigin != nil {
		return *project.DefaultStartFromOrigin
	}
	return cfg.NewWorktreesStartFromOrigin
}

func (b *toolkitBuilder) handleWorktreeStatus(ctx context.Context, _ emptyInput) (any, error) {
	if err := requireThreadScope(b.scope, "xo_worktree_status"); err != nil {
		return nil, err
	}
	proj, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	project, ok, err := b.backend.Store.Projects().Get(ctx, proj.Thread.ProjectID, false)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if !ok {
		return nil, fail(ErrCodeOrchestrationError, "project not found")
	}
	defaultStart := b.startFromOrigin(project, nil)
	branch := proj.Thread.Branch
	if current, err := checkpoint.CurrentBranch(ctx, cmp.Or(proj.Thread.WorktreePath, project.WorkspaceRoot)); err == nil {
		branch = current
	}
	remoteDefault, err := checkpoint.ResolveOriginBaseBranch(ctx, project.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"originBase":             optionalString(remoteDefault),
		"attached":               proj.Thread.IsIsolatedWorktree(),
		"worktreePath":           optionalString(proj.Thread.WorktreePath),
		"branch":                 optionalString(branch),
		"projectWorkspaceRoot":   project.WorkspaceRoot,
		"defaultStartFromOrigin": defaultStart,
	}, nil
}

type worktreeListInput struct {
	ThreadID                  string `json:"threadId,omitempty"`
	Query                     string `json:"query,omitempty"`
	RefKind                   string `json:"refKind,omitempty"`
	IncludeMatchingRemoteRefs bool   `json:"includeMatchingRemoteRefs,omitempty"`
	Cursor                    int    `json:"cursor,omitempty"`
	Limit                     int    `json:"limit,omitempty"`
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
	branches, err := checkpoint.ListBranches(ctx, cwd)
	if err != nil {
		return nil, failf(ErrCodeOrchestrationError, "list branches: %v", err)
	}
	locals := make(map[string]bool)
	for _, branch := range branches {
		if !branch.Remote {
			locals[branch.Branch] = true
		}
	}
	refs := []checkpoint.BranchRef{}
	query := strings.ToLower(strings.TrimSpace(input.Query))
	for _, entry := range branches {
		if entry.Remote && input.RefKind == "local" || !entry.Remote && input.RefKind == "remote" {
			continue
		}
		if entry.Remote && !input.IncludeMatchingRemoteRefs && input.RefKind != "remote" {
			_, short, _ := strings.Cut(entry.Branch, "/")
			if locals[short] && !strings.Contains(query, "/") {
				continue
			}
		}
		if strings.Contains(strings.ToLower(entry.Branch), query) {
			refs = append(refs, entry)
		}
	}
	start, end, next := pageBounds(len(refs), input.Cursor, input.Limit)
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
	project, err := b.project(ctx, string(caller.Thread.ProjectID))
	if err != nil {
		return nil, err
	}
	startOrigin := b.startFromOrigin(project, input.StartFromOrigin)
	runSetup := setupDenied == nil && (input.RunSetupScript == nil || *input.RunSetupScript)
	res, err := b.backend.Engine.Workspaces.HandoffThreadToWorktree(ctx, orchestrator.WorktreeHandoffInput{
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
