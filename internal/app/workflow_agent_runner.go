package app

import (
	"context"
	"fmt"
	"path/filepath"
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

	threadID := domain.NewThreadID()
	proj, err := r.engine.CreateThread(ctx, orchestrator.CreateThreadInput{
		CommandID:       domain.NewCommandID(),
		ThreadID:        threadID,
		ProjectID:       projectID,
		Title:           title,
		ModelSelection:  modelSel,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		CreateWorktree:  req.UseWorktree,
		Lineage: &domain.ThreadLineage{
			RootThreadID: threadID,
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
	runID := proj.Runs[len(proj.Runs)-1].ID

	finalRun, waitErr := r.engine.WaitForRun(ctx, proj.Thread.ID, runID)
	if waitErr != nil {
		// Propagate cancellation/timeout to the underlying thread cleanly.
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = r.engine.StopThread(stopCtx, domain.ThreadStopCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdThreadStop,
			},
			Reason:             waitErr.Error(),
			StopDelegatedTasks: true,
		})
		cancel()
		return workflow.AgentStepResult{ThreadID: proj.Thread.ID}, waitErr
	}

	finalProj, ok, err := r.engine.GetThreadProjection(context.Background(), proj.Thread.ID)
	if err != nil || !ok {
		finalProj = proj
	}

	output := extractRunAssistantOutput(&finalProj, runID, finalRun)
	res := workflow.AgentStepResult{
		ThreadID: proj.Thread.ID,
		Output:   output,
		Result: map[string]any{
			"threadId": string(proj.Thread.ID),
			"runId":    string(runID),
			"status":   string(finalRun.Status),
		},
	}

	if finalRun.Status != domain.RunStatusCompleted {
		detail := extractRunErrorDetail(&finalProj, runID, finalRun)
		if detail != "" {
			return res, fmt.Errorf("agent step %q ended with status %s: %s", req.StepID, finalRun.Status, detail)
		}
		return res, fmt.Errorf("agent step %q ended with status %s", req.StepID, finalRun.Status)
	}

	return res, nil
}

func (r *OrchestratorAgentRunner) resolveModelSelection(
	project *domain.Project,
	providerOverride domain.ProviderInstanceID,
	modelOverride string,
) (domain.ModelSelection, error) {
	instID := providerOverride
	model := strings.TrimSpace(modelOverride)
	reg := r.engine.Registry()

	if instID == "" && project != nil && project.DefaultModelSelection != nil && project.DefaultModelSelection.InstanceID != "" {
		instID = project.DefaultModelSelection.InstanceID
		if model == "" {
			model = project.DefaultModelSelection.Model
		}
	}
	if instID == "" {
		instID = r.cfg.Defaults.Provider
	}
	if instID != "" {
		if _, ok := reg.Get(instID); !ok {
			if providerOverride != "" {
				return domain.ModelSelection{}, fmt.Errorf("provider %q is not registered", providerOverride)
			}
			if adapters := reg.List(); len(adapters) > 0 {
				instID = adapters[0].InstanceID()
			}
		}
	} else {
		if adapters := reg.List(); len(adapters) > 0 {
			instID = adapters[0].InstanceID()
		}
	}
	if instID == "" {
		return domain.ModelSelection{}, fmt.Errorf("no provider adapters are registered")
	}

	if model == "" {
		if pcfg, ok := r.cfg.Providers[instID]; ok && pcfg.DefaultModel != "" {
			model = pcfg.DefaultModel
		} else if instID == r.cfg.Defaults.Provider && r.cfg.Defaults.Model != "" {
			model = r.cfg.Defaults.Model
		}
	}

	return domain.ModelSelection{
		InstanceID: instID,
		Model:      model,
	}, nil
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

func extractRunErrorDetail(proj *domain.ThreadProjection, runID domain.RunID, run domain.Run) string {
	for i := len(proj.TurnItems) - 1; i >= 0; i-- {
		it := proj.TurnItems[i]
		if it.RunID != nil && *it.RunID != runID {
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
