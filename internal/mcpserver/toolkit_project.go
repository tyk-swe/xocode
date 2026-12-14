package mcpserver

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/proc"
)

func (b *toolkitBuilder) registerProjectTools() {
	addTool(b, "xo_project_list", b.handleProjectList, true, readOnlyAnnotations(),
		"List registered projects.")
	addTool(b, "xo_project_read", b.handleProjectRead, true, readOnlyAnnotations(),
		"Read one project: workspace and saved scripts.")
	addTool(b, "xo_project_create", b.handleProjectCreate, true, writeAnnotations(true),
		"Register a project folder. createWorkspaceRootIfMissing creates it; no workspaceRoot initializes a new git repo. workspaceRoot needs a full-access caller outside plan mode.")
	addTool(b, "xo_project_update", b.handleProjectUpdate, true, writeAnnotations(true),
		"Update one project's settings. Omitted fields are unchanged. Changing scripts needs a full-access caller outside plan mode.")
	addTool(b, "xo_project_delete", b.handleProjectDelete, true, writeAnnotations(true),
		"Delete one project registration. Folder on disk stays.")
	addHostTool(b, "xo_project_clone", b.handleProjectClone, true, openWorldAnnotations(false, true),
		"Clone a git repository into a new or empty destinationPath.")
	addTool(b, "xo_thread_launch", b.handleThreadLaunch, !b.scope.IsSubagent, openWorldAnnotations(false, true),
		"Create a top-level thread in its workspace before starting. Supports workspaceStrategy (root, worktree, existing_worktree), scratch, message, and outputSchema. existing_worktree needs a full-access caller outside plan mode. A new worktree runs the project setup scripts before the first turn only for such a caller.")
}

type projectListInput struct {
	Cursor int `json:"cursor,omitempty"`
	Limit  int `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handleProjectList(ctx context.Context, input projectListInput) (any, error) {
	projects, err := b.backend.Store.Projects().List(ctx, false)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	start, end, next := pageBounds(len(projects), input.Cursor, input.Limit)
	page := make([]domain.Project, end-start)
	for i, p := range projects[start:end] {
		page[i] = withoutTrackerToken(p)
	}
	return map[string]any{"projects": page, "nextCursor": next}, nil
}

func withoutTrackerToken(p domain.Project) domain.Project {
	if p.IssueTracker == nil {
		return p
	}
	view := p
	view.IssueTracker = &domain.IssueTracker{Kind: p.IssueTracker.Kind, Scope: p.IssueTracker.Scope, Site: p.IssueTracker.Site, Email: p.IssueTracker.Email}
	return view
}

type projectIDInput struct {
	ProjectID string `json:"projectId"`
	Force     bool   `json:"force,omitempty"`
}

func (b *toolkitBuilder) handleProjectRead(ctx context.Context, input projectIDInput) (domain.Project, error) {
	p, err := b.project(ctx, input.ProjectID)
	if err != nil {
		return domain.Project{}, err
	}
	return withoutTrackerToken(p), nil
}

type projectCreateInput struct {
	Title                        string `json:"title"`
	WorkspaceRoot                string `json:"workspaceRoot,omitempty"`
	CreateWorkspaceRootIfMissing bool   `json:"createWorkspaceRootIfMissing,omitempty"`
}

func (b *toolkitBuilder) projectWorkspaceRoot(ctx context.Context, input projectCreateInput) (string, error) {
	root := strings.TrimSpace(input.WorkspaceRoot)
	if root == "" {
		base, err := os.MkdirTemp("", "xocode-project-*")
		if err != nil {
			return "", fail(ErrCodeOrchestrationError, err.Error())
		}
		cmd := exec.CommandContext(ctx, "git", "init")
		cmd.Dir = base
		proc.KillGroupOnCancel(cmd)
		_ = cmd.Run()
		return base, nil
	}
	if err := requireHostAccessCaller(ctx, b.backend, b.scope, "xo_project_create with a workspaceRoot"); err != nil {
		return "", err
	}
	if input.CreateWorkspaceRootIfMissing {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", fail(ErrCodeOrchestrationError, err.Error())
		}
	}
	return root, nil
}

func (b *toolkitBuilder) handleProjectCreate(ctx context.Context, input projectCreateInput) (domain.Project, error) {
	root, err := b.projectWorkspaceRoot(ctx, input)
	if err != nil {
		return domain.Project{}, err
	}
	p, err := b.backend.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot: root,
	})
	if err != nil {
		return domain.Project{}, mapOrchestratorError(err)
	}
	return withoutTrackerToken(p), nil
}

type projectUpdateInput struct {
	ProjectID              string                  `json:"projectId"`
	Title                  *string                 `json:"title,omitempty"`
	DefaultUseWorktree     *bool                   `json:"defaultUseWorktree,omitempty"`
	DefaultStartFromOrigin *bool                   `json:"defaultStartFromOrigin,omitempty"`
	Scripts                *[]domain.ProjectScript `json:"scripts,omitempty"`
}

func (b *toolkitBuilder) handleProjectUpdate(ctx context.Context, input projectUpdateInput) (domain.Project, error) {
	p, err := b.project(ctx, input.ProjectID)
	if err != nil {
		return domain.Project{}, err
	}
	if input.Scripts != nil && !slices.Equal(*input.Scripts, p.Scripts) {
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, "xo_project_update with new scripts"); err != nil {
			return domain.Project{}, err
		}
	}
	if input.Title != nil {
		p.Title = strings.TrimSpace(*input.Title)
	}
	if input.DefaultUseWorktree != nil {
		p.DefaultUseWorktree = *input.DefaultUseWorktree
	}
	if input.DefaultStartFromOrigin != nil {
		p.DefaultStartFromOrigin = input.DefaultStartFromOrigin
	}
	if input.Scripts != nil {
		p.Scripts = *input.Scripts
	}
	if err := b.backend.Engine.Projects.UpdateProject(ctx, p); err != nil {
		return domain.Project{}, mapOrchestratorError(err)
	}
	return withoutTrackerToken(p), nil
}

func (b *toolkitBuilder) handleProjectDelete(ctx context.Context, input projectIDInput) (map[string]any, error) {
	p, _, err := b.backend.Store.Projects().Get(ctx, domain.ProjectID(input.ProjectID), false)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if err := b.backend.Engine.Projects.RemoveProject(ctx, domain.ProjectID(input.ProjectID)); err != nil {
		return nil, mapOrchestratorError(err)
	}
	if p.IssueTracker != nil && b.backend.Secrets != nil {
		if err := b.backend.Secrets.Delete(p.IssueTracker.TokenRef); err != nil {
			return nil, fail(ErrCodeOrchestrationError, err.Error())
		}
	}
	return map[string]any{"projectId": input.ProjectID, "deleted": true}, nil
}

type projectCloneInput struct {
	URL             string `json:"url"`
	DestinationPath string `json:"destinationPath"`
}

func (b *toolkitBuilder) handleProjectClone(ctx context.Context, input projectCloneInput) (map[string]any, error) {
	if strings.TrimSpace(input.URL) == "" || strings.TrimSpace(input.DestinationPath) == "" {
		return nil, fail(ErrCodeInvalidRequest, "url and destinationPath are required")
	}
	cmd := exec.CommandContext(ctx, "git", "clone", "--", input.URL, input.DestinationPath)
	proc.KillGroupOnCancel(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, failf(ErrCodeOrchestrationError, "git clone failed: %s", strings.TrimSpace(string(out)))
	}
	return map[string]any{"destinationPath": input.DestinationPath, "cloned": true}, nil
}

type threadLaunchInput struct {
	ProjectID         string                    `json:"projectId,omitempty"`
	Scratch           bool                      `json:"scratch,omitempty"`
	Title             string                    `json:"title,omitempty"`
	GenerateTitle     bool                      `json:"generateTitle,omitempty"`
	ModelSelection    *domain.ModelSelection    `json:"modelSelection,omitempty"`
	RuntimeMode       string                    `json:"runtimeMode,omitempty"`
	InteractionMode   string                    `json:"interactionMode,omitempty"`
	WorkspaceStrategy *domain.WorkspaceStrategy `json:"workspaceStrategy,omitempty" jsonschema:"Root by default. Choose worktree with baseRef and startFromOrigin to fetch a remote branch. For existing_worktree provide worktreePath."`
	Message           string                    `json:"message,omitempty"`
	AttachmentIDs     []string                  `json:"attachmentIds,omitempty" jsonschema:"Pending uploads from xo_attachment_prepare_upload to include in the first turn."`
	OutputSchema      map[string]any            `json:"outputSchema,omitempty"`
	ClientRequestID   string                    `json:"clientRequestId,omitempty"`
}

func (b *toolkitBuilder) handleThreadLaunch(ctx context.Context, input threadLaunchInput) (any, error) {
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	cmdID := domain.NewCommandID()
	if reqID := strings.TrimSpace(input.ClientRequestID); reqID != "" {
		cmdID = domain.CommandID(fmt.Sprintf("cmd_launch_%s_%s", b.scope.ThreadID, reqID))
		receipt, found, err := b.backend.Store.Receipts().GetByCommandID(ctx, cmdID)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if found && receipt.Status == domain.ReceiptAccepted {
			proj, err := b.projection(ctx, domain.ThreadID(receipt.AggregateID))
			if err != nil {
				return nil, err
			}
			return launchResult(proj, input), nil
		}
	}
	rm := cmp.Or(domain.RuntimeMode(input.RuntimeMode), caller.Thread.RuntimeMode)
	im := cmp.Or(domain.InteractionMode(input.InteractionMode), caller.Thread.InteractionMode)
	model := caller.Thread.ModelSelection
	if input.ModelSelection != nil {
		model = orchestrator.InheritModelSelection(*input.ModelSelection, caller.Thread.ModelSelection)
		if err := b.checkModelOptions(ctx, caller.Thread, model, input.ModelSelection.Options); err != nil {
			return nil, err
		}
	}
	caps, err := b.checkNewThread(caller.Thread, model, rm, im)
	if err != nil {
		return nil, err
	}
	if input.Scratch && (input.ProjectID != "" || input.WorkspaceStrategy != nil) {
		return nil, fail(ErrCodeInvalidRequest, "scratch picks its own project and folder")
	}
	if input.WorkspaceStrategy != nil && input.WorkspaceStrategy.Type == "existing_worktree" {
		if strings.TrimSpace(input.WorkspaceStrategy.WorktreePath) == "" {
			return nil, fail(ErrCodeInvalidRequest, "existing_worktree requires worktreePath")
		}
		if err := assertHostAccess(caller.Thread, "xo_thread_launch into an existing_worktree"); err != nil {
			return nil, err
		}
	}
	if input.OutputSchema != nil && strings.TrimSpace(input.Message) == "" {
		return nil, fail(ErrCodeInvalidRequest, "outputSchema requires a message")
	}
	if input.Scratch {
		if err := orchestrator.ValidateOutputRequest(input.Message, input.OutputSchema, caps); err != nil {
			return nil, mapOrchestratorError(err)
		}
	}
	pid := cmp.Or(domain.ProjectID(input.ProjectID), caller.Thread.ProjectID)
	createIn := orchestrator.CreateThreadInput{
		CommandID:       cmdID,
		ProjectID:       pid,
		Title:           cmp.Or(strings.TrimSpace(input.Title), "New thread"),
		GenerateTitle:   input.GenerateTitle || strings.TrimSpace(input.Title) == "",
		ModelSelection:  model,
		RuntimeMode:     rm,
		InteractionMode: im,
		CreatedBy:       domain.ActorAgent,
		CreationSource:  domain.CreationSourceProvider,
	}
	if input.WorkspaceStrategy != nil {
		ws := input.WorkspaceStrategy
		if ws.Type != "existing_worktree" && ws.WorktreePath != "" || ws.Type != "worktree" && (ws.BaseRef != "" || ws.StartFromOrigin != nil) {
			return nil, fail(ErrCodeInvalidRequest, "worktreePath requires existing_worktree, baseRef and startFromOrigin require worktree")
		}
		if ws.Type == "root" && ws.Branch != "" {
			return nil, fail(ErrCodeInvalidRequest, "root uses the current branch. Choose a worktree to set a branch")
		}
		switch ws.Type {
		case "worktree":
			project, err := b.project(ctx, string(pid))
			if err != nil {
				return nil, err
			}
			createIn.StartFromOrigin = b.startFromOrigin(project, ws.StartFromOrigin)
			createIn.CreateWorktree = true
			createIn.Branch = input.WorkspaceStrategy.Branch
			createIn.BaseBranch = input.WorkspaceStrategy.BaseRef
			createIn.RunSetupScripts = hasHostAccess(caller.Thread)
		case "existing_worktree":
			info, err := os.Stat(ws.WorktreePath)
			if err != nil || !info.IsDir() {
				return nil, fail(ErrCodeInvalidRequest, "worktreePath must be an existing directory")
			}
			createIn.WorktreePath = ws.WorktreePath
			createIn.Branch = input.WorkspaceStrategy.Branch
		}
	}
	proj, err := withUploads(ctx, b, cmdID, input.AttachmentIDs, func(files []domain.ChatAttachment) (domain.ThreadProjection, error) {
		if input.Scratch {
			dir, err := os.MkdirTemp("", "xocode-scratch-*")
			if err != nil {
				return domain.ThreadProjection{}, err
			}
			project, err := b.backend.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
				Title:         cmp.Or(strings.TrimSpace(input.Title), "Scratch"),
				WorkspaceRoot: dir,
			})
			if err != nil {
				_ = os.Remove(dir)
				return domain.ThreadProjection{}, err
			}
			createIn.ProjectID = project.ID
		}
		if strings.TrimSpace(input.Message) != "" || len(files) > 0 {
			createIn.InitialMessage = &domain.InitialMessageInput{
				MessageID: domain.NewMessageID(), Text: input.Message, OutputSchema: input.OutputSchema, Attachments: files,
			}
		}
		return b.backend.Engine.Threads.CreateThread(ctx, createIn)
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return launchResult(proj, input), nil
}

func launchResult(proj domain.ThreadProjection, input threadLaunchInput) map[string]any {
	var runID *domain.RunID
	var status *domain.RunStatus
	if (strings.TrimSpace(input.Message) != "" || len(input.AttachmentIDs) > 0) && len(proj.Runs) > 0 {
		runID = &proj.Runs[0].ID
		status = &proj.Runs[0].Status
	}
	return map[string]any{
		"threadId":       proj.Thread.ID,
		"link":           formatThreadLink(proj.Thread.ID),
		"projectId":      proj.Thread.ProjectID,
		"modelSelection": proj.Thread.ModelSelection,
		"runId":          runID,
		"status":         status,
	}
}

func (b *toolkitBuilder) project(ctx context.Context, id string) (domain.Project, error) {
	p, ok, err := b.backend.Store.Projects().Get(ctx, domain.ProjectID(id), false)
	if err != nil {
		return domain.Project{}, mapOrchestratorError(err)
	}
	if !ok {
		return domain.Project{}, failf(ErrCodeInvalidRequest, "project %q not found", id)
	}
	return p, nil
}
