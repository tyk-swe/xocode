package mcpserver

import (
	"cmp"
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func (b *toolkitBuilder) registerWorkflowTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_workflow",
		Description: "Durable workflow runs in this project. Actions: start, list, read, questions, hooks, store, store_set, store_delete, signal, withdraw, resume, cancel. hooks lists the URLs that start a run of a workflow declaring `hooks` when POSTed to, with the request's headers, query and body as inputs, and needs a full-access caller outside plan mode. Agents may signal wait steps, but only the user answers or withdraws questions.",
		Annotations: writeAnnotations(true),
	}, true, b.handleWorkflow)
}

type workflowInput struct {
	Action         string         `json:"action"`
	Workflow       string         `json:"workflow,omitempty"`
	Input          map[string]any `json:"input,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	RunID          string         `json:"runId,omitempty"`
	Wait           string         `json:"wait,omitempty"`
	Status         string         `json:"status,omitempty"`
	Tag            string         `json:"tag,omitempty"`
	Subject        string         `json:"subject,omitempty"`
	Kind           string         `json:"kind,omitempty"`
	Key            string         `json:"key,omitempty"`
	Channel        string         `json:"channel,omitempty"`
	Value          any            `json:"value,omitempty"`
	Reason         string         `json:"reason,omitempty"`
}

func (b *toolkitBuilder) handleWorkflow(ctx context.Context, input workflowInput) (any, error) {
	wfStore := b.backend.Engine.Store().Workflows()
	switch input.Action {
	case "list":
		runs, err := wfStore.ListRuns(ctx, store.WorkflowRunFilter{
			ProjectID: b.scope.ProjectID,
			Status:    domain.WorkflowRunStatus(input.Status),
		})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"runs": runs}, nil
	case "read":
		run, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		steps, err := wfStore.ListSteps(ctx, run.ID)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run, "steps": steps}, nil
	case "questions":
		asks, err := b.projectQuestions(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		return map[string]any{"questions": asks}, nil
	case "hooks":
		return b.listHooks(ctx)
	case "store":
		entries, err := wfStore.ListKV(ctx, input.Key)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"entries": entries}, nil
	case "store_set":
		if strings.TrimSpace(input.Key) == "" {
			return nil, fail(ErrCodeInvalidRequest, "key is required")
		}
		if err := wfStore.SetKV(ctx, input.Key, input.Value); err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"entries": []store.WorkflowKVEntry{{Key: input.Key, Value: input.Value}}}, nil
	case "store_delete":
		if strings.TrimSpace(input.Key) == "" {
			return nil, fail(ErrCodeInvalidRequest, "key is required")
		}
		if _, err := wfStore.DeleteKV(ctx, input.Key); err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{}, nil
	case "signal":
		runner, err := b.workflowRunner("xo_workflow signal")
		if err != nil {
			return nil, err
		}
		wait, err := runner.FindOpenWait(ctx, b.scope.ProjectID, workflow.SignalAddress{
			RunID:    domain.WorkflowRunID(input.RunID),
			Wait:     input.Wait,
			Workflow: input.Workflow,
			Channel:  input.Channel,
		})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if b.scope.ThreadID != "" && wait.Step.Kind == domain.WorkflowStepAsk {
			return nil, fail(ErrCodeCapabilityDenied, "agents cannot answer workflow questions")
		}
		if err := b.assertCallerMayResume(ctx, wait.Run); err != nil {
			return nil, err
		}
		run, err := runner.Signal(ctx, wait, input.Value)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	case "withdraw":
		if b.scope.ThreadID != "" {
			return nil, fail(ErrCodeCapabilityDenied, "agents cannot withdraw workflow questions")
		}
		runner, err := b.workflowRunner("xo_workflow withdraw")
		if err != nil {
			return nil, err
		}
		wait, err := runner.FindOpenWait(ctx, b.scope.ProjectID, workflow.SignalAddress{RunID: domain.WorkflowRunID(input.RunID), Wait: input.Wait})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		run, err := runner.Withdraw(ctx, wait, input.Reason)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	case "start":
		runner, err := b.workflowRunner("xo_workflow start")
		if err != nil {
			return nil, err
		}
		proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, b.scope.ProjectID, false)
		if err != nil || !ok {
			return nil, fail(ErrCodeOrchestrationError, "project not found for workflow start")
		}
		def, found, err := workflow.FindByNameOrPath(b.backend.homeDir(), proj.WorkspaceRoot, input.Workflow)
		if err != nil {
			return nil, fail(ErrCodeInvalidRequest, err.Error())
		}
		if !found {
			return nil, failf(ErrCodeInvalidRequest, "workflow %q not found", input.Workflow)
		}
		if err := b.assertCallerWorkflowPermissions(ctx, def); err != nil {
			return nil, err
		}
		run, err := runner.Start(ctx, def, proj.ID, proj.WorkspaceRoot, input.Input, input.IdempotencyKey)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	case "resume":
		runner, err := b.workflowRunner("xo_workflow resume")
		if err != nil {
			return nil, err
		}
		existingRun, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		if err := b.assertCallerMayResume(ctx, existingRun); err != nil {
			return nil, err
		}
		run, err := runner.Resume(ctx, existingRun.ID)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	case "cancel":
		runner, err := b.workflowRunner("xo_workflow cancel")
		if err != nil {
			return nil, err
		}
		existingRun, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		run, err := runner.Cancel(ctx, existingRun.ID, input.Reason)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown workflow action %q", input.Action)
	}
}

func (b *toolkitBuilder) listHooks(ctx context.Context) (any, error) {
	const op = "xo_workflow hooks"
	if _, err := b.workflowRunner(op); err != nil {
		return nil, err
	}
	if err := requireHostAccessCaller(ctx, b.backend, b.scope, op); err != nil {
		return nil, err
	}
	proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, b.scope.ProjectID, false)
	if err != nil || !ok {
		return nil, fail(ErrCodeOrchestrationError, "project not found for workflow hooks")
	}
	defs, err := workflow.Discover(b.backend.homeDir(), proj.WorkspaceRoot)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	hooks := []workflowHook{}
	for _, def := range defs {
		for _, name := range def.Hooks {
			hook, ok := b.hooks.publish(hookAddress{project: proj.ID, workflow: def.Name, name: name})
			if !ok {
				return nil, fail(ErrCodeCapabilityDenied, "workflow hooks are unavailable")
			}
			hooks = append(hooks, hook)
		}
	}
	return map[string]any{"hooks": hooks}, nil
}

func (b *toolkitBuilder) workflowRunner(op string) (*workflow.Runner, error) {
	if err := forbidSubagent(b.scope, op); err != nil {
		return nil, err
	}
	if b.backend.Workflows == nil {
		return nil, fail(ErrCodeCapabilityDenied, "workflow runner is unavailable")
	}
	return b.backend.Workflows, nil
}

func (b *toolkitBuilder) projectQuestions(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	wfStore := b.backend.Engine.Store().Workflows()
	if runID == "" {
		asks, err := wfStore.ListProjectPendingAsks(ctx, b.scope.ProjectID)
		return asks, mapOrchestratorError(err)
	}
	run, err := b.projectRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	asks, err := wfStore.ListPendingAsks(ctx, run.ID)
	return asks, mapOrchestratorError(err)
}

func (b *toolkitBuilder) projectRun(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, error) {
	run, ok, err := b.backend.Engine.Store().Workflows().GetRun(ctx, runID)
	if err != nil {
		return domain.WorkflowRun{}, mapOrchestratorError(err)
	}
	if !ok || run.ProjectID != b.scope.ProjectID {
		return domain.WorkflowRun{}, failf(ErrCodeRunNotFound, "workflow run %q not found in this project", runID)
	}
	return run, nil
}

func (b *toolkitBuilder) assertCallerMayResume(ctx context.Context, run domain.WorkflowRun) error {
	if b.scope.ThreadID == "" {
		return nil
	}
	def, parseErr := workflow.Parse([]byte(run.DefinitionRaw), run.SourcePath)
	if run.DefinitionRaw != "" && parseErr == nil {
		return b.assertCallerWorkflowPermissions(ctx, def)
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return err
	}
	return assertHostAccess(caller.Thread, "resuming a workflow run whose steps cannot be read")
}

func (b *toolkitBuilder) assertCallerWorkflowPermissions(ctx context.Context, def workflow.Definition) error {
	if b.scope.ThreadID == "" {
		return nil
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return err
	}
	var defaultRM domain.RuntimeMode
	var defaultIM domain.InteractionMode
	if b.backend.Config != nil {
		cfg := b.backend.Config()
		defaultRM = cfg.Defaults.RuntimeMode
		defaultIM = cfg.Defaults.InteractionMode
	}
	for _, step := range def.Steps {
		switch {
		case step.Type == workflow.StepTypeShell || step.EffectiveCmd() != "":
			if err := assertHostAccess(caller.Thread, "a workflow shell step"); err != nil {
				return err
			}
		case step.Type == workflow.StepTypeAgent:
			rm := cmp.Or(step.RuntimeMode, defaultRM, domain.DefaultRuntimeMode)
			im := cmp.Or(step.InteractionMode, defaultIM, domain.InteractionModeDefault)
			if err := assertModeCeiling(caller.Thread, rm, im); err != nil {
				return err
			}
		}
	}
	return nil
}
