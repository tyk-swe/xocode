package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func (b *toolkitBuilder) registerWorkflowTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_workflow",
		Description: "Durable workflow runs on this server. Actions: start, list, read, questions, hooks, store, store_set, store_delete, signal, withdraw, resume, cancel.",
		Annotations: writeAnnotations(true),
	}, true, b.handleWorkflow)
}

type workflowInput struct {
	Action         string         `json:"action"`
	Workflow       string         `json:"workflow,omitempty"`
	Input          map[string]any `json:"input,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	RunID          string         `json:"runId,omitempty"`
	Status         string         `json:"status,omitempty"`
	Tag            string         `json:"tag,omitempty"`
	Subject        string         `json:"subject,omitempty"`
	Kind           string         `json:"kind,omitempty"`
	Wait           string         `json:"wait,omitempty"`
	Key            string         `json:"key,omitempty"`
	Channel        string         `json:"channel,omitempty"`
	Value          any            `json:"value,omitempty"`
	SignalID       string         `json:"signalId,omitempty"`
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
		run, ok, err := wfStore.GetRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if !ok {
			return nil, failf(ErrCodeRunNotFound, "workflow run %q not found", input.RunID)
		}
		steps, err := wfStore.ListSteps(ctx, run.ID)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run, "steps": steps}, nil
	case "questions":
		asks, err := wfStore.ListPendingAsks(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"questions": asks}, nil
	case "hooks":
		return map[string]any{"hooks": []any{}}, nil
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
		if b.backend.Workflows == nil {
			return nil, fail(ErrCodeCapabilityDenied, "workflow runner is unavailable")
		}
		runID := domain.WorkflowRunID(input.RunID)
		var payload struct {
			Choice string `json:"choice"`
			Reason string `json:"reason"`
		}
		if input.Value != nil {
			if raw, err := json.Marshal(input.Value); err == nil {
				_ = json.Unmarshal(raw, &payload)
			}
		}
		asks, err := wfStore.ListPendingAsks(ctx, runID)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		for _, ask := range asks {
			if input.Wait == "" || ask.StepName == input.Wait || string(ask.ID) == input.Wait {
				if _, err := b.backend.Workflows.AnswerAsk(ctx, runID, ask.ID, workflow.AskAnswer{
					Choice: payload.Choice,
					Reason: payload.Reason,
				}); err != nil {
					return nil, fail(ErrCodeInvalidRequest, err.Error())
				}
				if input.SignalID != "" {
					_, _ = wfStore.RecordSignal(ctx, input.SignalID, runID, input.Wait, payload)
				}
				return map[string]any{"delivery": "delivered"}, nil
			}
		}
		return nil, fail(ErrCodeInvalidRequest, "no open workflow question matches this signal")
	case "withdraw":
		asks, err := wfStore.ListPendingAsks(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		for _, ask := range asks {
			if input.Wait == "" || ask.StepName == input.Wait || string(ask.ID) == input.Wait {
				ask.Status = domain.WorkflowAskCancelled
				ask.Reason = input.Reason
				if err := wfStore.UpsertAsk(ctx, ask); err != nil {
					return nil, mapOrchestratorError(err)
				}
				return map[string]any{"withdrawal": "withdrawn"}, nil
			}
		}
		return map[string]any{"withdrawal": "not_open"}, nil
	case "start":
		if b.backend.Workflows == nil {
			return nil, fail(ErrCodeCapabilityDenied, "workflow runner is unavailable")
		}
		if input.IdempotencyKey != "" {
			if existing, ok, err := wfStore.GetRunByIdempotencyKey(ctx, b.scope.ProjectID, input.Workflow, input.IdempotencyKey); err == nil && ok {
				return map[string]any{"run": existing}, nil
			}
		}
		proj, ok, err := b.backend.Engine.Store().Projects().Get(ctx, b.scope.ProjectID, false)
		if err != nil || !ok {
			return nil, fail(ErrCodeOrchestrationError, "project not found for workflow start")
		}
		homeDir := ""
		if b.backend.Config != nil {
			homeDir = b.backend.Config().HomeDir
		}
		var def workflow.Definition
		if strings.HasSuffix(input.Workflow, ".yaml") || strings.HasSuffix(input.Workflow, ".yml") {
			def, err = workflow.LoadFile(input.Workflow)
		} else {
			var defs []workflow.Definition
			defs, err = workflow.Discover(homeDir, proj.WorkspaceRoot)
			if err == nil {
				found := false
				for _, d := range defs {
					if d.Name == input.Workflow {
						def = d
						found = true
						break
					}
				}
				if !found {
					return nil, failf(ErrCodeInvalidRequest, "workflow %q not found", input.Workflow)
				}
			}
		}
		if err != nil {
			return nil, fail(ErrCodeInvalidRequest, err.Error())
		}
		if err := b.assertCallerWorkflowPermissions(ctx, def); err != nil {
			return nil, err
		}
		run, err := b.backend.Workflows.Start(ctx, def, proj.ID, proj.WorkspaceRoot, input.Input, input.IdempotencyKey)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if input.IdempotencyKey != "" {
			run.IdempotencyKey = input.IdempotencyKey
			_ = wfStore.UpsertRun(ctx, run)
		}
		return map[string]any{"run": run}, nil
	case "resume":
		if b.backend.Workflows == nil {
			return nil, fail(ErrCodeCapabilityDenied, "workflow runner is unavailable")
		}
		if b.scope.ThreadID != "" {
			existingRun, ok, err := wfStore.GetRun(ctx, domain.WorkflowRunID(input.RunID))
			if err != nil {
				return nil, mapOrchestratorError(err)
			}
			if !ok {
				return nil, failf(ErrCodeInvalidRequest, "workflow run %q not found", input.RunID)
			}
			if existingRun.DefinitionRaw == "" {
				caller, err := b.projection(ctx, b.scope.ThreadID)
				if err != nil {
					return nil, err
				}
				if err := assertModeCeiling(caller.Thread, domain.RuntimeModeFullAccess, domain.InteractionModeDefault); err != nil {
					return nil, err
				}
			} else {
				def, err := workflow.Parse([]byte(existingRun.DefinitionRaw), existingRun.SourcePath)
				if err != nil {
					caller, cerr := b.projection(ctx, b.scope.ThreadID)
					if cerr != nil {
						return nil, cerr
					}
					if err := assertModeCeiling(caller.Thread, domain.RuntimeModeFullAccess, domain.InteractionModeDefault); err != nil {
						return nil, err
					}
				} else if err := b.assertCallerWorkflowPermissions(ctx, def); err != nil {
					return nil, err
				}
			}
		}
		run, err := b.backend.Workflows.Resume(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	case "cancel":
		if b.backend.Workflows == nil {
			return nil, fail(ErrCodeCapabilityDenied, "workflow runner is unavailable")
		}
		run, err := b.backend.Workflows.Cancel(ctx, domain.WorkflowRunID(input.RunID), input.Reason)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"run": run}, nil
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown workflow action %q", input.Action)
	}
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
			if err := assertModeCeiling(caller.Thread, domain.RuntimeModeFullAccess, domain.InteractionModeDefault); err != nil {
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
