package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func (b *toolkitBuilder) registerWorkflowTools() {
	addTool(b, "xo_workflow", (*toolkitBuilder).handleWorkflow, alwaysEnabled, writeAnnotations(true),
		"Project workflows. List newest runs by workflow, status, tag and subject. Pass before=nextBefore for older runs. Filter questions by kind. Only the user handles questions. Signal external waits with runId and wait, or workflow and channel. Reuse signalId for retries. Hooks need full access outside plan mode. The key-value store is shared across projects. Writing or deleting entries (store_set, store_delete) requires a top-level full-access caller outside plan mode.")
}

type workflowInput struct {
	Before         domain.WorkflowRunID `json:"before,omitempty" jsonschema:"List runs older than this run ID."`
	Limit          int                  `json:"limit,omitempty"`
	SignalID       string               `json:"signalId,omitempty" jsonschema:"Unique within this project. Reuse only for retries of the same signal."`
	Action         string               `json:"action"`
	Workflow       string               `json:"workflow,omitempty"`
	Input          map[string]any       `json:"input,omitempty"`
	IdempotencyKey string               `json:"idempotencyKey,omitempty"`
	RunID          string               `json:"runId,omitempty"`
	Wait           string               `json:"wait,omitempty"`
	Status         string               `json:"status,omitempty"`
	Tag            string               `json:"tag,omitempty"`
	Subject        string               `json:"subject,omitempty"`
	Kind           string               `json:"kind,omitempty"`
	Key            string               `json:"key,omitempty"`
	Channel        string               `json:"channel,omitempty"`
	Value          any                  `json:"value,omitempty"`
	Reason         string               `json:"reason,omitempty"`
	hasValue       bool
}

func (input *workflowInput) UnmarshalJSON(raw []byte) error {
	type fields workflowInput
	if err := domain.UnmarshalWithNumbers(raw, (*fields)(input)); err != nil {
		return err
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err == nil {
		_, input.hasValue = present["value"]
	}
	return nil
}

func (b *toolkitBuilder) handleWorkflow(ctx context.Context, input workflowInput) (any, error) {
	wfStore := b.backend.Store.Workflows()
	switch input.Action {
	case "list":
		return b.listWorkflowRuns(ctx, input)
	case "read":
		run, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		steps, err := wfStore.ListSteps(ctx, run.ID)
		return map[string]any{"run": run, "steps": steps}, err
	case "questions":
		asks, err := b.projectQuestions(ctx, domain.WorkflowRunID(input.RunID))
		if input.Kind != "" {
			asks = slices.DeleteFunc(asks, func(ask domain.WorkflowAsk) bool { return cmp.Or(ask.Kind, "ask") != input.Kind })
		}
		return map[string]any{"questions": asks}, err
	case "hooks":
		return b.listHooks(ctx)
	case "store":
		entries, err := wfStore.ListKV(ctx, input.Key)
		return map[string]any{"entries": entries}, err
	case "store_set":
		if err := forbidSubagent(b.scope, "xo_workflow store_set"); err != nil {
			return nil, err
		}
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, "xo_workflow store_set"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input.Key) == "" {
			return nil, fail(ErrCodeInvalidRequest, "key is required")
		}
		if !input.hasValue {
			return nil, fail(ErrCodeInvalidRequest, "value is required for store_set")
		}
		if err := wfStore.SetKV(ctx, input.Key, input.Value); err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"entries": []store.WorkflowKVEntry{{Key: input.Key, Value: input.Value}}}, nil
	case "store_delete":
		if err := forbidSubagent(b.scope, "xo_workflow store_delete"); err != nil {
			return nil, err
		}
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, "xo_workflow store_delete"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input.Key) == "" {
			return nil, fail(ErrCodeInvalidRequest, "key is required")
		}
		deleted, err := wfStore.DeleteKV(ctx, input.Key)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"deleted": deleted}, nil
	case "signal", "start", "resume", "cancel":
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown workflow action %q", input.Action)
	}
	runner, err := b.workflowRunner("xo_workflow " + input.Action)
	if err != nil {
		return nil, err
	}
	defaults := b.workflowDefaults()
	switch input.Action {
	case "signal":
		projectID, err := b.workflowProjectID(ctx)
		if err != nil {
			return nil, err
		}
		signalID := strings.TrimSpace(input.SignalID)
		if signalID != "" {
			if run, found, err := wfStore.SignaledRun(ctx, projectID, signalID); err != nil {
				return nil, err
			} else if found {
				if err := b.assertCallerMayResume(ctx, run, defaults); err != nil {
					return nil, err
				}
				resumed, err := runner.ResumeWith(ctx, run.ID, workflow.ResumeOptions{AgentDefaults: defaults, SignalID: signalID})
				return map[string]any{"run": resumed, "duplicate": true}, err
			}
		}
		address := workflow.SignalAddress{RunID: domain.WorkflowRunID(input.RunID), Wait: input.Wait, Workflow: input.Workflow, Channel: input.Channel}
		wait, err := runner.FindOpenWait(ctx, projectID, address)
		if err != nil {
			if errors.Is(err, workflow.ErrNothingWaiting) && address.Workflow != "" && address.Channel != "" {
				caller, callerErr := b.resolveCallerThread(ctx)
				if callerErr != nil {
					return nil, callerErr
				}
				if permErr := b.assertCallerMaySignalChannel(ctx, caller, projectID, address.Workflow, defaults); permErr != nil {
					return nil, permErr
				}
				res, sendErr := runner.SendSignal(ctx, projectID, address, input.Value, workflow.ResumeOptions{
					AgentDefaults: defaults,
					SignalID:      signalID,
					Authorize: func(run domain.WorkflowRun) error {
						return assertMayResumeForCaller(caller, run, defaults)
					},
				})
				if sendErr != nil {
					return nil, sendErr
				}
				if res.Buffered {
					return map[string]any{"buffered": true, "duplicate": res.Duplicate, "workflow": address.Workflow, "channel": address.Channel}, nil
				}
				return map[string]any{"run": res.Run, "duplicate": res.Duplicate}, nil
			}
			return nil, err
		}
		if wait.Step.Kind == domain.WorkflowStepAsk {
			return nil, fail(ErrCodeCapabilityDenied, "agents cannot answer workflow questions")
		}
		wait.ResumeOptions = workflow.ResumeOptions{AgentDefaults: defaults, SignalID: signalID}
		if err := b.assertCallerMayResume(ctx, wait.Run, defaults); err != nil {
			return nil, err
		}
		run, err := runner.Signal(ctx, wait, input.Value)
		return map[string]any{"run": run}, err
	case "start":
		proj, ok, err := b.backend.Store.Projects().Get(ctx, b.scope.ProjectID, false)
		if err != nil || !ok {
			return nil, fail(ErrCodeOrchestrationError, "project not found for workflow start")
		}
		def, found, err := workflow.FindByNameOrAllowedPath(b.backend.homeDir(), proj.WorkspaceRoot, input.Workflow)
		if err != nil {
			return nil, fail(ErrCodeInvalidRequest, err.Error())
		}
		if !found {
			return nil, failf(ErrCodeInvalidRequest, "workflow %q not found", input.Workflow)
		}
		def = def.WithAgentDefaults(defaults)
		if err := b.assertCallerWorkflowPermissions(ctx, def); err != nil {
			return nil, err
		}
		def = workflow.Labels{Tag: strings.TrimSpace(input.Tag), Subject: strings.TrimSpace(input.Subject)}.Apply(def)
		run, err := runner.Start(ctx, def, proj.ID, proj.WorkspaceRoot, input.Input, input.IdempotencyKey)
		return map[string]any{"run": run}, err
	default:
		existing, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return nil, err
		}
		if input.Action == "cancel" {
			run, err := runner.Cancel(ctx, existing.ID, input.Reason)
			return map[string]any{"run": run}, err
		}
		if err := b.assertCallerMayResume(ctx, existing, defaults); err != nil {
			return nil, err
		}
		run, err := runner.ResumeWith(ctx, existing.ID, workflow.ResumeOptions{AgentDefaults: defaults})
		return map[string]any{"run": run}, err
	}
}

func (b *toolkitBuilder) listWorkflowRuns(ctx context.Context, input workflowInput) (any, error) {
	runs, err := b.backend.Store.Workflows().ListRuns(ctx, store.WorkflowRunFilter{ProjectID: b.scope.ProjectID, Status: domain.WorkflowRunStatus(input.Status)})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	filtered := slices.DeleteFunc(runs, func(run domain.WorkflowRun) bool {
		return !(workflow.Labels{Tag: input.Tag, Subject: input.Subject}).Matches(run) || input.Workflow != "" && input.Workflow != run.WorkflowName
	})
	if input.Before != "" {
		at := slices.IndexFunc(filtered, func(run domain.WorkflowRun) bool { return run.ID == input.Before })
		if at < 0 {
			return nil, fail(ErrCodeRunNotFound, "before must be a run from the same project and filters")
		}
		filtered = filtered[at+1:]
	}
	end := min(len(filtered), clampPositiveInt(input.Limit, 50, 100))
	page := make([]domain.WorkflowRun, end)
	for i, run := range filtered[:end] {
		run.DefinitionRaw = ""
		run.Inputs = nil
		run.Result = nil
		page[i] = run
	}
	var next *domain.WorkflowRunID
	if end < len(filtered) {
		next = &page[end-1].ID
	}
	return map[string]any{"runs": page, "more": next != nil, "nextBefore": next}, nil
}

func (b *toolkitBuilder) listHooks(ctx context.Context) (any, error) {
	const op = "xo_workflow hooks"
	if _, err := b.workflowRunner(op); err != nil {
		return nil, err
	}
	if err := requireHostAccessCaller(ctx, b.backend, b.scope, op); err != nil {
		return nil, err
	}
	proj, ok, err := b.backend.Store.Projects().Get(ctx, b.scope.ProjectID, false)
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
	wfStore := b.backend.Store.Workflows()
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
	run, ok, err := b.backend.Store.Workflows().GetRun(ctx, runID)
	if err != nil {
		return domain.WorkflowRun{}, mapOrchestratorError(err)
	}
	if !ok || run.ProjectID != b.scope.ProjectID {
		return domain.WorkflowRun{}, failf(ErrCodeRunNotFound, "workflow run %q not found in this project", runID)
	}
	return run, nil
}

func (b *toolkitBuilder) workflowDefaults() domain.StartedModes {
	if b.backend.Config == nil {
		return domain.StartedModes{RuntimeMode: domain.DefaultRuntimeMode, InteractionMode: domain.DefaultInteractionMode}
	}
	defaults := b.backend.Config().Defaults
	return domain.StartedModes{RuntimeMode: cmp.Or(defaults.RuntimeMode, domain.DefaultRuntimeMode), InteractionMode: cmp.Or(defaults.InteractionMode, domain.DefaultInteractionMode)}
}

func (b *toolkitBuilder) workflowProjectID(ctx context.Context) (domain.ProjectID, error) {
	if b.scope.ProjectID != "" {
		return b.scope.ProjectID, nil
	}
	if b.scope.ThreadID != "" {
		proj, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return "", err
		}
		return proj.Thread.ProjectID, nil
	}
	return "", nil
}

func (b *toolkitBuilder) assertCallerMayResume(ctx context.Context, run domain.WorkflowRun, defaults domain.StartedModes) error {
	caller, err := b.resolveCallerThread(ctx)
	if err != nil {
		return err
	}
	return assertMayResumeForCaller(caller, run, defaults)
}

func assertMayResumeForCaller(caller domain.AppThread, run domain.WorkflowRun, defaults domain.StartedModes) error {
	def, parseErr := workflow.SavedDefinition(run)
	if parseErr == nil {
		return assertWorkflowPermissionsForCaller(caller, def.WithAgentDefaults(defaults))
	}
	return assertHostAccess(caller, "resuming a workflow run whose steps cannot be read")
}

func (b *toolkitBuilder) assertCallerWorkflowPermissions(ctx context.Context, def workflow.Definition) error {
	caller, err := b.resolveCallerThread(ctx)
	if err != nil {
		return err
	}
	return assertWorkflowPermissionsForCaller(caller, def)
}

func assertWorkflowPermissionsForCaller(caller domain.AppThread, def workflow.Definition) error {
	for _, step := range def.Steps {
		switch {
		case step.Type == workflow.StepTypeShell || step.EffectiveCmd() != "":
			if err := assertHostAccess(caller, "a workflow shell step"); err != nil {
				return err
			}
		case step.Type == workflow.StepTypeAgent:
			if err := assertModeCeiling(caller, step.RuntimeMode, step.InteractionMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *toolkitBuilder) assertCallerMaySignalChannel(ctx context.Context, caller domain.AppThread, projectID domain.ProjectID, workflowName string, defaults domain.StartedModes) error {
	if hasHostAccess(caller) {
		return nil
	}
	if projectID == "" {
		return assertHostAccess(caller, "signaling a workflow channel without a project")
	}
	runs, err := b.backend.Store.Workflows().ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID})
	if err != nil {
		return mapOrchestratorError(err)
	}
	checkedRun := false
	for _, run := range runs {
		if run.WorkflowName != workflowName || domain.IsWorkflowRunTerminal(run.Status) {
			continue
		}
		if err := assertMayResumeForCaller(caller, run, defaults); err != nil {
			return err
		}
		checkedRun = true
	}
	proj, ok, err := b.backend.Store.Projects().Get(ctx, projectID, false)
	if err != nil {
		return mapOrchestratorError(err)
	}
	if ok {
		def, found, findErr := workflow.FindByNameOrAllowedPath(b.backend.homeDir(), proj.WorkspaceRoot, workflowName)
		if findErr == nil && found {
			return assertWorkflowPermissionsForCaller(caller, def.WithAgentDefaults(defaults))
		}
	}
	if !checkedRun {
		return assertHostAccess(caller, "signaling a workflow whose steps cannot be read")
	}
	return nil
}
