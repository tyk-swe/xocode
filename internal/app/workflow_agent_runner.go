package app

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/workflow"
)

// OrchestratorAgentRunner implements workflow.AgentRunner by executing each workflow agent step
// as a hidden workflow-step thread (Lineage.WorkflowStep = true) through orchestrator.Engine.
type OrchestratorAgentRunner struct {
	engine *orchestrator.Engine
	cfg    config.Config
}

var _ workflow.AgentRunner = (*OrchestratorAgentRunner)(nil)

// NewOrchestratorAgentRunner creates an AgentRunner backed by orchestrator.Engine.
func NewOrchestratorAgentRunner(engine *orchestrator.Engine, cfg config.Config) *OrchestratorAgentRunner {
	return &OrchestratorAgentRunner{
		engine: engine,
		cfg:    cfg,
	}
}

// RunAgentStep creates a hidden workflow-step thread, dispatches the step prompt, waits for run
// completion (including decoupled post-turn checkpoint capture), and extracts the assistant output.
func (r *OrchestratorAgentRunner) RunAgentStep(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
	if r == nil || r.engine == nil {
		return workflow.AgentStepResult{}, workflow.ErrNoAgentRunner
	}

	projectID := req.ProjectID
	var project *domain.Project
	if projectID != "" {
		if p, ok, err := r.engine.GetProject(ctx, projectID); err == nil && ok {
			project = &p
		}
	}
	if project == nil && strings.TrimSpace(req.WorkDir) != "" {
		canon, err := canonicalizeWorkspacePath(ctx, req.WorkDir)
		if err != nil {
			canon = req.WorkDir
		}
		if existing, ok, err := r.engine.Store().Projects().FindActiveByWorkspaceRoot(ctx, canon); err == nil && ok {
			project = &existing
			projectID = existing.ID
		} else {
			p, err := r.engine.AddProject(ctx, orchestrator.AddProjectInput{
				Title:         filepath.Base(canon),
				WorkspaceRoot: canon,
			})
			if err != nil {
				return workflow.AgentStepResult{}, fmt.Errorf("workflow agent step %q: ensure project: %w", req.StepID, err)
			}
			project = &p
			projectID = p.ID
		}
	}
	if projectID == "" {
		return workflow.AgentStepResult{}, fmt.Errorf("workflow agent step %q: missing projectId and workDir", req.StepID)
	}

	modelSel, err := r.resolveModelSelection(project, req.Provider, req.Model)
	if err != nil {
		return workflow.AgentStepResult{}, fmt.Errorf("workflow agent step %q: %w", req.StepID, err)
	}

	runtimeMode := req.RuntimeMode
	if runtimeMode == "" {
		if project != nil && project.DefaultRuntimeMode != "" {
			runtimeMode = project.DefaultRuntimeMode
		} else if r.cfg.Defaults.RuntimeMode != "" {
			runtimeMode = r.cfg.Defaults.RuntimeMode
		} else {
			runtimeMode = domain.DefaultRuntimeMode
		}
	}

	interactionMode := req.InteractionMode
	if interactionMode == "" {
		if r.cfg.Defaults.InteractionMode != "" {
			interactionMode = r.cfg.Defaults.InteractionMode
		} else {
			interactionMode = domain.DefaultInteractionMode
		}
	}

	stepLabel := strings.TrimSpace(req.StepName)
	if stepLabel == "" {
		stepLabel = req.StepID
	}
	title := fmt.Sprintf("[%s] %s", req.WorkflowName, stepLabel)

	proj, err := r.engine.CreateThread(ctx, orchestrator.CreateThreadInput{
		CommandID:       domain.NewCommandID(),
		ThreadID:        req.ThreadID,
		ProjectID:       projectID,
		Title:           title,
		ModelSelection:  modelSel,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		CreateWorktree:  req.UseWorktree,
		Lineage: &domain.ThreadLineage{
			RootThreadID: req.ThreadID,
			WorkflowStep: true,
		},
		WorkflowOrigin: &domain.ThreadWorkflowOrigin{
			RunID:    req.RunID,
			Workflow: req.WorkflowName,
			Step:     req.StepID,
		},
		CreatedBy:      domain.ActorSystem,
		CreationSource: domain.CreationSourceWorkflow,
		InitialMessage: &domain.InitialMessageInput{
			MessageID: domain.NewMessageID(),
			Text:      req.Prompt,
		},
	})
	if err != nil {
		return workflow.AgentStepResult{}, fmt.Errorf("workflow agent step %q: create thread: %w", req.StepID, err)
	}

	if len(proj.Runs) == 0 {
		return workflow.AgentStepResult{ThreadID: proj.Thread.ID}, fmt.Errorf("workflow agent step %q: initial run was not created", req.StepID)
	}
	return r.finishStep(ctx, req.StepID, proj.Thread.ID, proj.Runs[len(proj.Runs)-1].ID)
}

func (r *OrchestratorAgentRunner) AdoptAgentStep(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, bool, error) {
	if r == nil || r.engine == nil {
		return workflow.AgentStepResult{}, false, workflow.ErrNoAgentRunner
	}
	proj, ok, err := r.engine.GetThreadProjection(ctx, req.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || len(proj.Runs) == 0 {
		return workflow.AgentStepResult{}, false, err
	}
	if err := r.awaitThread(ctx, req.ThreadID); err != nil {
		return workflow.AgentStepResult{}, false, err
	}
	proj, ok, err = r.engine.GetThreadProjection(ctx, req.ThreadID)
	if err != nil || !ok || len(proj.Runs) == 0 {
		return workflow.AgentStepResult{}, false, err
	}
	last := proj.Runs[len(proj.Runs)-1]
	if last.Status != domain.RunStatusCompleted {
		return workflow.AgentStepResult{}, false, nil
	}
	return agentStepResult(&proj, last), true, nil
}

func (r *OrchestratorAgentRunner) awaitThread(ctx context.Context, threadID domain.ThreadID) error {
	waitErr := r.engine.WaitThreadSettled(ctx, threadID)
	if waitErr == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = r.engine.StopThread(stopCtx, domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadStop,
		},
		Reason:             waitErr.Error(),
		StopDelegatedTasks: true,
	})
	return waitErr
}

func (r *OrchestratorAgentRunner) finishStep(
	ctx context.Context,
	stepID string,
	threadID domain.ThreadID,
	runID domain.RunID,
) (workflow.AgentStepResult, error) {
	created := workflow.AgentStepResult{ThreadID: threadID}
	if err := r.awaitThread(ctx, threadID); err != nil {
		return created, err
	}
	proj, ok, err := r.engine.GetThreadProjection(context.WithoutCancel(ctx), threadID)
	if err != nil || !ok {
		return created, fmt.Errorf("workflow agent step %q: read result: %w", stepID, cmp.Or(err, orchestrator.ErrThreadNotFound))
	}
	index := slices.IndexFunc(proj.Runs, func(run domain.Run) bool { return run.ID == runID })
	if index < 0 {
		return created, fmt.Errorf("workflow agent step %q: initial run disappeared", stepID)
	}
	run := proj.Runs[index]
	if latest, started := proj.LatestStartedRun(); started && latest.Ordinal > run.Ordinal {
		run = latest
	}
	res := agentStepResult(&proj, run)
	if run.Status == domain.RunStatusCompleted {
		return res, nil
	}
	if detail := RunFailureDetail(proj, run); detail != "" {
		return res, fmt.Errorf("agent step %q ended with status %s: %s", stepID, run.Status, detail)
	}
	return res, fmt.Errorf("agent step %q ended with status %s", stepID, run.Status)
}

func agentStepResult(proj *domain.ThreadProjection, run domain.Run) workflow.AgentStepResult {
	return workflow.AgentStepResult{
		ThreadID: proj.Thread.ID,
		Output:   extractRunAssistantOutput(proj, run.ID, run),
		Result: map[string]any{
			"threadId": string(proj.Thread.ID),
			"runId":    string(run.ID),
			"status":   string(run.Status),
		},
	}
}

func (r *OrchestratorAgentRunner) resolveModelSelection(
	project *domain.Project,
	providerOverride domain.ProviderInstanceID,
	modelOverride string,
) (domain.ModelSelection, error) {
	return resolveModelSelection(r.cfg, r.engine.Registry(), project, providerOverride, modelOverride)
}

func extractRunAssistantOutput(proj *domain.ThreadProjection, runID domain.RunID, run domain.Run) string {
	var parts []string
	for _, msg := range proj.Messages {
		if msg.Role != domain.MessageRoleAssistant {
			continue
		}
		if msg.RunID != nil && *msg.RunID != runID {
			continue
		}
		if t := strings.TrimSpace(msg.Text); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n")
	}
	for _, item := range proj.TurnItems {
		if item.Type != domain.TurnItemAssistantMessage {
			continue
		}
		if item.RunID != nil && *item.RunID != runID {
			continue
		}
		if t := strings.TrimSpace(item.Text); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n")
	}
	if run.Output != nil && run.Output.Value != nil {
		return fmt.Sprint(run.Output.Value)
	}
	return ""
}

func RunFailureDetail(proj domain.ThreadProjection, run domain.Run) string {
	for i := len(proj.TurnItems) - 1; i >= 0; i-- {
		it := proj.TurnItems[i]
		if it.RunID != nil && *it.RunID != run.ID {
			continue
		}
		if it.Type == domain.TurnItemError {
			if it.Failure != nil && strings.TrimSpace(it.Failure.Message) != "" {
				return it.Failure.Message
			}
			if strings.TrimSpace(it.Text) != "" {
				return it.Text
			}
		}
	}
	return strings.TrimSpace(run.RecoveryNote)
}
