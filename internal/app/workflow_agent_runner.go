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

type OrchestratorAgentRunner struct {
	engine *orchestrator.Engine
	cfg    config.Config
}

var _ workflow.AgentRunner = (*OrchestratorAgentRunner)(nil)

func NewOrchestratorAgentRunner(engine *orchestrator.Engine, cfg config.Config) *OrchestratorAgentRunner {
	return &OrchestratorAgentRunner{engine: engine, cfg: cfg}
}

func (r *OrchestratorAgentRunner) ensureStepProject(ctx context.Context, req workflow.AgentStepRequest) (domain.ProjectID, *domain.Project, error) {
	if req.ProjectID != "" {
		if p, ok, err := r.engine.GetProject(ctx, req.ProjectID); err == nil && ok {
			return req.ProjectID, &p, nil
		}
	}
	if strings.TrimSpace(req.WorkDir) == "" {
		if req.ProjectID == "" {
			return "", nil, fmt.Errorf("workflow agent step %q: missing projectId and workDir", req.StepID)
		}
		return req.ProjectID, nil, nil
	}
	canon, err := canonicalizeWorkspacePath(ctx, req.WorkDir)
	if err != nil {
		canon = req.WorkDir
	}
	if existing, ok, err := r.engine.Store().Projects().FindActiveByWorkspaceRoot(ctx, canon); err == nil && ok {
		return existing.ID, &existing, nil
	}
	p, err := r.engine.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         filepath.Base(canon),
		WorkspaceRoot: canon,
	})
	if err != nil {
		return "", nil, fmt.Errorf("workflow agent step %q: ensure project: %w", req.StepID, err)
	}
	return p.ID, &p, nil
}

func (r *OrchestratorAgentRunner) RunAgentStep(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
	if r == nil || r.engine == nil {
		return workflow.AgentStepResult{}, workflow.ErrNoAgentRunner
	}

	projectID, project, err := r.ensureStepProject(ctx, req)
	if err != nil {
		return workflow.AgentStepResult{}, err
	}

	modelSel, err := resolveModelSelection(r.cfg, r.engine.Registry(), project, req.Provider, req.Model)
	if err != nil {
		return workflow.AgentStepResult{}, fmt.Errorf("workflow agent step %q: %w", req.StepID, err)
	}

	proj, err := r.engine.CreateThread(ctx, orchestrator.CreateThreadInput{
		CommandID:       domain.NewCommandID(),
		ThreadID:        req.ThreadID,
		ProjectID:       projectID,
		Title:           fmt.Sprintf("[%s] %s", req.WorkflowName, cmp.Or(strings.TrimSpace(req.StepName), req.StepID)),
		ModelSelection:  modelSel,
		RuntimeMode:     cmp.Or(req.RuntimeMode, r.cfg.Defaults.RuntimeMode, domain.DefaultRuntimeMode),
		InteractionMode: cmp.Or(req.InteractionMode, r.cfg.Defaults.InteractionMode, domain.DefaultInteractionMode),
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
	initial := slices.MinFunc(proj.Runs, func(a, b domain.Run) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	outcome := stepOutcomeRun(proj, initial)
	if outcome.Status != domain.RunStatusCompleted {
		return workflow.AgentStepResult{}, false, nil
	}
	return agentStepResult(&proj, outcome), true, nil
}

func stepOutcomeRun(proj domain.ThreadProjection, attempt domain.Run) domain.Run {
	followUps := domain.ThreadProjection{Runs: slices.DeleteFunc(slices.Clone(proj.Runs), func(run domain.Run) bool {
		return run.Ordinal <= attempt.Ordinal || !(run.IsContinuation() || reportsDelegatedTask(proj, run))
	})}
	if latest, started := followUps.LatestStartedRun(); started {
		return latest
	}
	return attempt
}

func reportsDelegatedTask(proj domain.ThreadProjection, run domain.Run) bool {
	index := slices.IndexFunc(proj.Messages, func(msg domain.ConversationMessage) bool { return msg.ID == run.UserMessageID })
	if index < 0 || proj.Messages[index].SenderThreadID == nil {
		return false
	}
	sender := *proj.Messages[index].SenderThreadID
	return slices.ContainsFunc(proj.Subagents, func(sub domain.Subagent) bool {
		return sub.ChildThreadID != nil && *sub.ChildThreadID == sender
	})
}

func (r *OrchestratorAgentRunner) awaitThread(ctx context.Context, threadID domain.ThreadID) error {
	waitErr := r.engine.WaitThreadSettled(ctx, threadID)
	if waitErr == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = r.engine.StopThread(stopCtx, domain.ThreadStopCommand{
		BaseCommand:        newBaseCommand("", threadID, domain.CmdThreadStop),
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
	run := stepOutcomeRun(proj, proj.Runs[index])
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

func extractRunAssistantOutput(proj *domain.ThreadProjection, runID domain.RunID, run domain.Run) string {
	var parts []string
	for _, msg := range proj.Messages {
		if msg.Role != domain.MessageRoleAssistant {
			continue
		}
		if msg.RunID == nil || *msg.RunID != runID {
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
		if item.RunID == nil || *item.RunID != runID {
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
