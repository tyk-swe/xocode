package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/store"
)

func (b *toolkitBuilder) registerProjectTools() {
	addTool(b, "xo_project_list", (*toolkitBuilder).handleProjectList, alwaysEnabled, readOnlyAnnotations(),
		"List registered projects.")
	addTool(b, "xo_project_read", (*toolkitBuilder).handleProjectRead, alwaysEnabled, readOnlyAnnotations(),
		"Read the workspace, defaults and scripts. Use xo_mcp_servers_read for project server overrides.")
	addTool(b, "xo_project_create", (*toolkitBuilder).handleProjectCreate, alwaysEnabled, writeAnnotations(true),
		"Register a project folder. createWorkspaceRootIfMissing creates it; no workspaceRoot initializes a new git repo. Setting workspaceRoot or scripts needs a full-access caller outside plan mode.")
	addTool(b, "xo_project_update", (*toolkitBuilder).handleProjectUpdate, alwaysEnabled, writeAnnotations(true),
		"Update one project's settings. Pass defaultModelSelection=null to clear. Omitted fields are unchanged. Top-level caller outside plan mode only. Changing scripts needs a full-access caller outside plan mode.")
	addHostTool(b, "xo_project_delete", (*toolkitBuilder).handleProjectDelete, notSubagent, writeAnnotations(true),
		"Remove a project registration and leave the folder on disk. Nonempty projects require force. Finish pending work and remove schedules first. Top-level threads only.")
	addHostTool(b, "xo_project_clone", (*toolkitBuilder).handleProjectClone, alwaysEnabled, openWorldAnnotations(false, true),
		"Clone a git repository into a new or empty destinationPath.")
	addTool(b, "xo_thread_launch", (*toolkitBuilder).handleThreadLaunch, notSubagent, openWorldAnnotations(false, true),
		"Create a top-level thread in its workspace before starting. Supports workspaceStrategy (root, worktree, existing_worktree), scratch, message, and outputSchema. existing_worktree needs a full-access caller outside plan mode. A new worktree runs the project setup scripts before the first turn only for such a caller. Reuse clientRequestId to retry, or pass it to xo_thread_list to check a lost reply.")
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
	projects = slices.DeleteFunc(projects, func(p domain.Project) bool { return p.Scratch })
	start, end, next := pageBounds(len(projects), input.Cursor, input.Limit)
	page := make([]domain.Project, end-start)
	for i, p := range projects[start:end] {
		page[i] = agentProject(p)
	}
	return map[string]any{"projects": page, "nextCursor": next}, nil
}

func sanitizeIssueTracker(t domain.IssueTracker) domain.IssueTracker {
	return domain.IssueTracker{
		Kind:             t.Kind,
		Scope:            t.Scope,
		AdditionalScopes: slices.Clone(t.AdditionalScopes),
		Site:             t.Site,
		Email:            t.Email,
	}
}

func agentProject(p domain.Project) domain.Project {
	view := p
	view.MCPServerOverrides = nil
	if p.IssueTracker != nil {
		sanitized := sanitizeIssueTracker(*p.IssueTracker)
		view.IssueTracker = &sanitized
	}
	if len(p.IssueTrackers) > 0 {
		view.IssueTrackers = make([]domain.IssueTracker, len(p.IssueTrackers))
		for i, t := range p.IssueTrackers {
			view.IssueTrackers[i] = sanitizeIssueTracker(t)
		}
	}
	return view
}

type projectIDInput struct {
	ProjectID string `json:"projectId"`
}

type projectDeleteInput struct {
	ProjectID string `json:"projectId"`
	Force     bool   `json:"force,omitempty"`
}

func (b *toolkitBuilder) handleProjectRead(ctx context.Context, input projectIDInput) (domain.Project, error) {
	p, err := b.project(ctx, input.ProjectID)
	if err != nil {
		return domain.Project{}, err
	}
	return agentProject(p), nil
}

type projectCreateInput struct {
	DefaultModelSelection        *domain.ModelSelection `json:"defaultModelSelection,omitempty"`
	DefaultUseWorktree           bool                   `json:"defaultUseWorktree,omitempty"`
	DefaultStartFromOrigin       *bool                  `json:"defaultStartFromOrigin,omitempty"`
	Scripts                      []domain.ProjectScript `json:"scripts,omitempty"`
	Title                        string                 `json:"title"`
	WorkspaceRoot                string                 `json:"workspaceRoot,omitempty"`
	CreateWorkspaceRootIfMissing bool                   `json:"createWorkspaceRootIfMissing,omitempty"`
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
		if err := cmd.Run(); err != nil {
			_ = os.RemoveAll(base)
			return "", failf(ErrCodeOrchestrationError, "git init failed: %v", err)
		}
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
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "", fail(ErrCodeInvalidRequest, "workspaceRoot must be an existing folder. Set createWorkspaceRootIfMissing to create it")
	}
	return root, nil
}

func (b *toolkitBuilder) validateProjectSettings(ctx context.Context, model *domain.ModelSelection, scripts []domain.ProjectScript) error {
	if scripts != nil {
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, "changing project scripts"); err != nil {
			return err
		}
		for _, script := range scripts {
			if strings.TrimSpace(script.Name) == "" || strings.TrimSpace(script.Command) == "" {
				return fail(ErrCodeInvalidRequest, "each project script needs a name and command")
			}
		}
	}
	if model == nil {
		return nil
	}
	var callerThread domain.AppThread
	if b.scope.ThreadID != "" {
		caller, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return err
		}
		callerThread = caller.Thread
	} else {
		callerThread = b.scope.externalCallerThread()
	}
	if _, ok := b.backend.Registry.Get(model.InstanceID); !ok {
		return failf(ErrCodeProviderUnavailable, "provider %q is not registered", model.InstanceID)
	}
	return b.checkModelOptions(ctx, callerThread, *model, model.Options)
}

func (b *toolkitBuilder) handleProjectCreate(ctx context.Context, input projectCreateInput) (domain.Project, error) {
	if err := b.validateProjectSettings(ctx, input.DefaultModelSelection, input.Scripts); err != nil {
		return domain.Project{}, err
	}
	root, err := b.projectWorkspaceRoot(ctx, input)
	if err != nil {
		return domain.Project{}, err
	}
	p, err := b.backend.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:                  cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot:          root,
		DefaultModelSelection:  input.DefaultModelSelection,
		DefaultUseWorktree:     input.DefaultUseWorktree,
		DefaultStartFromOrigin: input.DefaultStartFromOrigin,
		Scripts:                input.Scripts,
	})
	if err != nil {
		return domain.Project{}, mapOrchestratorError(err)
	}
	return agentProject(p), nil
}

type projectUpdateInput struct {
	Archived               *bool                  `json:"archived,omitempty"`
	DefaultModelSelection  *domain.ModelSelection `json:"defaultModelSelection,omitempty"`
	clearModel             bool
	ProjectID              string                  `json:"projectId"`
	Title                  *string                 `json:"title,omitempty"`
	DefaultUseWorktree     *bool                   `json:"defaultUseWorktree,omitempty"`
	DefaultStartFromOrigin *bool                   `json:"defaultStartFromOrigin,omitempty"`
	Scripts                *[]domain.ProjectScript `json:"scripts,omitempty"`
}

func (in *projectUpdateInput) UnmarshalJSON(raw []byte) error {
	type fields projectUpdateInput
	if err := domain.UnmarshalWithNumbers(raw, (*fields)(in)); err != nil {
		return err
	}
	if in.DefaultModelSelection != nil {
		return nil
	}
	var presence struct {
		Model json.RawMessage `json:"defaultModelSelection"`
	}
	if err := json.Unmarshal(raw, &presence); err != nil {
		return err
	}
	in.clearModel = presence.Model != nil
	return nil
}

func (b *toolkitBuilder) handleProjectUpdate(ctx context.Context, input projectUpdateInput) (domain.Project, error) {
	if err := forbidSubagent(b.scope, "xo_project_update"); err != nil {
		return domain.Project{}, err
	}
	if _, err := requireFullOrDefaultCaller(ctx, b.backend, b.scope, "xo_project_update"); err != nil {
		return domain.Project{}, err
	}
	initial, err := b.project(ctx, input.ProjectID)
	if err != nil {
		return domain.Project{}, err
	}
	var changed []domain.ProjectScript
	scriptsChanged := input.Scripts != nil && !slices.Equal(*input.Scripts, initial.Scripts)
	if scriptsChanged {
		changed = *input.Scripts
	}
	if err := b.validateProjectSettings(ctx, input.DefaultModelSelection, changed); err != nil {
		return domain.Project{}, err
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) == "" {
		return domain.Project{}, fail(ErrCodeInvalidRequest, "title cannot be blank")
	}
	updated, err := b.backend.Engine.Projects.MutateProject(ctx, initial.ID, func(p *domain.Project) error {
		if input.Archived != nil && *input.Archived != (p.ArchivedAt != nil) {
			p.ArchivedAt = nil
			if *input.Archived {
				now := time.Now().UTC()
				p.ArchivedAt = &now
			}
		}
		if input.DefaultModelSelection != nil || input.clearModel {
			p.DefaultModelSelection = input.DefaultModelSelection
		}
		if input.Title != nil {
			p.Title = strings.TrimSpace(*input.Title)
		}
		if input.DefaultUseWorktree != nil {
			v := *input.DefaultUseWorktree
			p.DefaultUseWorktree = v
			p.DefaultUseWorktreeOverride = &v
		}
		if input.DefaultStartFromOrigin != nil {
			p.DefaultStartFromOrigin = input.DefaultStartFromOrigin
		}
		if scriptsChanged {
			p.Scripts = slices.Clone(*input.Scripts)
		}
		return nil
	})
	if err != nil {
		return domain.Project{}, mapOrchestratorError(err)
	}
	return agentProject(updated), nil
}

func (b *toolkitBuilder) handleProjectDelete(ctx context.Context, input projectDeleteInput) (map[string]any, error) {
	if err := forbidSubagent(b.scope, "xo_project_delete"); err != nil {
		return nil, err
	}
	if err := requireHostAccessCaller(ctx, b.backend, b.scope, "xo_project_delete"); err != nil {
		return nil, err
	}
	p, err := b.project(ctx, input.ProjectID)
	if err != nil {
		return nil, err
	}
	shells, err := b.backend.Store.Projections().ListShells(ctx, store.ThreadListFilter{ProjectID: p.ID, IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	for _, sh := range shells {
		if sh.ActiveRunID != nil || sh.QueuedRunCount > 0 || sh.RunningTaskCount > 0 || sh.RunningNativeCount > 0 || sh.ActiveBackgroundWaitCount > 0 || sh.PendingRuntimeRequest != nil {
			return nil, failf(ErrCodeInvalidRequest, "thread %s still has pending work", sh.ID)
		}
	}
	tasks, err := b.backend.Store.ScheduledTasks().List(ctx, p.ID)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if len(tasks) > 0 {
		return nil, fail(ErrCodeInvalidRequest, "remove the project's scheduled tasks first")
	}
	runs, err := b.backend.Store.Workflows().ListRuns(ctx, store.WorkflowRunFilter{ProjectID: p.ID})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	for _, run := range runs {
		if !domain.IsWorkflowRunTerminal(run.Status) {
			return nil, failf(ErrCodeInvalidRequest, "workflow %s is still active", run.ID)
		}
	}
	if !input.Force && (len(shells) > 0 || len(runs) > 0) {
		return nil, fail(ErrCodeInvalidRequest, "project contains threads or workflows. Set force to remove the registration")
	}
	if err := b.backend.Engine.Projects.RemoveProject(ctx, domain.ProjectID(input.ProjectID)); err != nil {
		return nil, mapOrchestratorError(err)
	}
	if b.backend.Secrets != nil {
		seen := map[domain.SecretRef]bool{}
		for _, tracker := range p.EffectiveIssueTrackers() {
			if tracker.TokenRef == "" || seen[tracker.TokenRef] {
				continue
			}
			seen[tracker.TokenRef] = true
			if err := b.backend.Secrets.Delete(tracker.TokenRef); err != nil {
				return nil, fail(ErrCodeOrchestrationError, err.Error())
			}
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
	messageUploads
	OutputSchema    map[string]any `json:"outputSchema,omitempty"`
	ClientRequestID string         `json:"clientRequestId,omitempty"`
}

func (b *toolkitBuilder) handleThreadLaunch(ctx context.Context, input threadLaunchInput) (any, error) {
	requestID := strings.TrimSpace(input.ClientRequestID)
	if !input.Scratch || requestID == "" {
		return b.launchThread(ctx, input)
	}
	out, err, _ := b.scope.scratch.Do(string(b.scope.ThreadID)+"\x00"+requestID, func() (any, error) {
		return b.launchThread(ctx, input)
	})
	return out, err
}

func (b *toolkitBuilder) launchThread(ctx context.Context, input threadLaunchInput) (any, error) {
	var callerThread domain.AppThread
	if b.scope.ThreadID != "" {
		caller, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return nil, err
		}
		callerThread = caller.Thread
	} else {
		callerThread = b.scope.externalCallerThread()
		if b.backend.Config != nil {
			callerThread.ModelSelection = b.backend.Config().DefaultModelSelection()
			callerThread.ProviderInstanceID = callerThread.ModelSelection.InstanceID
		} else if adapters := b.backend.Registry.List(); len(adapters) > 0 {
			callerThread.ProviderInstanceID = adapters[0].InstanceID()
			callerThread.ModelSelection = domain.ModelSelection{InstanceID: adapters[0].InstanceID()}
		}
	}
	cmdID := domain.NewCommandID()
	if reqID := strings.TrimSpace(input.ClientRequestID); reqID != "" {
		cmdID = b.launchCommandID(reqID)
		launched, found, err := b.launchedThreadID(ctx, reqID)
		if err != nil {
			return nil, err
		}
		if found {
			proj, err := b.projection(ctx, launched)
			if err != nil {
				return nil, err
			}
			return launchResult(proj, input), nil
		}
	}
	rm := cmp.Or(domain.RuntimeMode(input.RuntimeMode), callerThread.RuntimeMode)
	im := cmp.Or(domain.InteractionMode(input.InteractionMode), callerThread.InteractionMode)
	model := callerThread.ModelSelection
	if input.ModelSelection != nil {
		model = orchestrator.InheritModelSelection(*input.ModelSelection, callerThread.ModelSelection)
		if err := b.checkModelOptions(ctx, callerThread, model, input.ModelSelection.Options); err != nil {
			return nil, err
		}
	}
	caps, err := b.checkNewThread(callerThread, model, rm, im)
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
		if err := assertHostAccess(callerThread, "xo_thread_launch into an existing_worktree"); err != nil {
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
	pid := cmp.Or(domain.ProjectID(input.ProjectID), callerThread.ProjectID)
	if !input.Scratch && pid == "" {
		return nil, fail(ErrCodeInvalidRequest, "projectId is required outside a thread unless scratch is true")
	}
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
			createIn.RunSetupScripts = hasHostAccess(callerThread)
		case "existing_worktree":
			info, err := os.Stat(ws.WorktreePath)
			if err != nil || !info.IsDir() {
				return nil, fail(ErrCodeInvalidRequest, "worktreePath must be an existing directory")
			}
			createIn.WorktreePath = ws.WorktreePath
			createIn.Branch = input.WorkspaceStrategy.Branch
		}
	}
	proj, err := withUploads(ctx, b, cmdID, input.messageUploads, func(files []domain.ChatAttachment) (domain.ThreadProjection, error) {
		if input.Scratch {
			project, err := b.backend.Engine.Projects.Scratch(ctx, b.backend.homeDir(), input.Title)
			if err != nil {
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

func (b *toolkitBuilder) launchCommandID(requestID string) domain.CommandID {
	caller := string(b.scope.ThreadID)
	if caller == "" {
		caller = string(b.scope.ExternalTokenID)
	}
	return domain.CommandID(fmt.Sprintf("cmd_launch_%s_%s", caller, requestID))
}

func (b *toolkitBuilder) launchedThreadID(ctx context.Context, requestID string) (domain.ThreadID, bool, error) {
	receipt, found, err := b.backend.Store.Receipts().GetByCommandID(ctx, b.launchCommandID(requestID))
	if err != nil {
		return "", false, mapOrchestratorError(err)
	}
	if !found || receipt.Status != domain.ReceiptAccepted {
		return "", false, nil
	}
	return domain.ThreadID(receipt.AggregateID), true, nil
}

func launchResult(proj domain.ThreadProjection, input threadLaunchInput) map[string]any {
	var runID *domain.RunID
	var status *domain.RunStatus
	if (strings.TrimSpace(input.Message) != "" || len(input.AttachmentIDs)+len(input.Attachments) > 0) && len(proj.Runs) > 0 {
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
