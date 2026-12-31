package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func DiscoverWorkflows(homeDir, projectDir string) ([]workflow.Definition, error) {
	return workflow.Discover(homeDir, projectDir)
}

func (a *App) WorkflowDefinitions(ctx context.Context, projectID domain.ProjectID) ([]workflow.Definition, error) {
	var dir string
	if projectID != "" {
		project, _, err := a.engine.Projects.GetProject(ctx, projectID)
		if err != nil {
			return nil, err
		}
		dir = project.WorkspaceRoot
	}
	return DiscoverWorkflows(a.Config().HomeDir, dir)
}

func (a *App) StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any, dedupeKey string) (domain.WorkflowRun, error) {
	return a.StartLabeledWorkflow(ctx, projectID, name, inputs, dedupeKey, workflow.Labels{})
}

func (a *App) StartLabeledWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any, dedupeKey string, labels workflow.Labels) (domain.WorkflowRun, error) {
	project, ok, err := a.engine.Projects.GetProject(ctx, projectID)
	if err != nil {
		return domain.WorkflowRun{}, err
	}
	if !ok {
		return domain.WorkflowRun{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, projectID)
	}
	home := a.Config().HomeDir
	def, found, err := workflow.FindByNameOrPath(home, project.WorkspaceRoot, name)
	if err != nil {
		return domain.WorkflowRun{}, err
	}
	if !found {
		return domain.WorkflowRun{}, fmt.Errorf("workflow definition %q not found (searched %s/workflows and %s/.xocode/workflows)", name, home, project.WorkspaceRoot)
	}
	defaultRuntimeMode := a.Config().Defaults.RuntimeMode
	for _, step := range def.Steps {
		if step.Type != workflow.StepTypeAgent {
			continue
		}
		effectiveRuntimeMode := cmp.Or(step.RuntimeMode, defaultRuntimeMode, domain.DefaultRuntimeMode)
		if err := checkPairingScopeRuntimeMode(ctx, effectiveRuntimeMode); err != nil {
			return domain.WorkflowRun{}, err
		}
	}
	return a.workflows.Start(ctx, labels.Apply(def), project.ID, project.WorkspaceRoot, inputs, dedupeKey)
}

func (a *App) ListWorkflowRuns(ctx context.Context, projectID domain.ProjectID, status domain.WorkflowRunStatus) ([]domain.WorkflowRun, error) {
	return a.workflows.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID, Status: status})
}

func (a *App) WorkflowRun(ctx context.Context, id domain.WorkflowRunID) (workflow.RunDetail, bool, error) {
	return a.workflows.GetRun(ctx, id)
}

func (a *App) OpenWorkflowAsks(ctx context.Context, id domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	return a.workflows.ListOpenAsks(ctx, id)
}

func (a *App) AnswerWorkflowAsk(ctx context.Context, id domain.WorkflowRunID, ask domain.WorkflowAskID, answer workflow.AskAnswer) (domain.WorkflowAsk, error) {
	return a.workflows.AnswerAsk(ctx, id, ask, answer)
}

func (a *App) ResumeWorkflow(ctx context.Context, id domain.WorkflowRunID) (domain.WorkflowRun, error) {
	return a.workflows.Resume(ctx, id)
}

func (a *App) FindWorkflowWait(ctx context.Context, id domain.ProjectID, address workflow.SignalAddress) (workflow.OpenWait, error) {
	return a.workflows.FindOpenWait(ctx, id, address)
}

func (a *App) SignalWorkflow(ctx context.Context, wait workflow.OpenWait, value json.RawMessage) (domain.WorkflowRun, error) {
	decoded, err := domain.DecodeJSONWithNumbers[any](value)
	if err != nil {
		return domain.WorkflowRun{}, fmt.Errorf("parse --value as JSON: %w", err)
	}
	return a.workflows.Signal(ctx, wait, decoded)
}

func (a *App) SendWorkflowSignal(ctx context.Context, projectID domain.ProjectID, address workflow.SignalAddress, value json.RawMessage) (workflow.SignalResult, error) {
	decoded, err := domain.DecodeJSONWithNumbers[any](value)
	if err != nil {
		return workflow.SignalResult{}, fmt.Errorf("parse --value as JSON: %w", err)
	}
	return a.workflows.SendSignal(ctx, projectID, address, decoded, workflow.ResumeOptions{})
}

func (a *App) WithdrawWorkflowAsk(ctx context.Context, wait workflow.OpenWait, reason string) (domain.WorkflowRun, error) {
	return a.workflows.Withdraw(ctx, wait, reason)
}

func (a *App) SubscribeWorkflows(buffer int) (<-chan workflow.Event, func()) {
	return a.workflows.Subscribe(buffer)
}

func (a *App) WorkflowDetails(ctx context.Context, projectID domain.ProjectID) ([]workflow.RunDetail, error) {
	var (
		runs        []domain.WorkflowRun
		pendingAsks []domain.WorkflowAsk
		steps       []domain.WorkflowStep
	)
	err := a.store.ReadTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		var err error
		runs, err = ws.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID})
		if err != nil {
			return err
		}
		if len(runs) == 0 {
			return nil
		}
		if projectID != "" {
			pendingAsks, err = ws.ListProjectPendingAsks(ctx, projectID)
		} else {
			pendingAsks, err = ws.ListPendingAsks(ctx, "")
		}
		if err != nil {
			return err
		}
		runIDs := make([]domain.WorkflowRunID, len(runs))
		for i, run := range runs {
			runIDs[i] = run.ID
		}
		steps, err = ws.ListStepsByRuns(ctx, runIDs)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return []workflow.RunDetail{}, nil
	}
	asksByRun := make(map[domain.WorkflowRunID][]domain.WorkflowAsk, len(pendingAsks))
	for _, ask := range pendingAsks {
		asksByRun[ask.WorkflowRunID] = append(asksByRun[ask.WorkflowRunID], ask)
	}
	stepsByRun := make(map[domain.WorkflowRunID][]domain.WorkflowStep, len(runs))
	for _, step := range steps {
		stepsByRun[step.WorkflowRunID] = append(stepsByRun[step.WorkflowRunID], step)
	}
	overviews := make([]workflow.RunDetail, len(runs))
	for i, run := range runs {
		overviews[i] = workflow.RunDetail{
			Run:   run,
			Steps: stepsByRun[run.ID],
			Asks:  asksByRun[run.ID],
		}
	}
	return overviews, nil
}

func (a *App) WorkflowHooks(ctx context.Context, in workflow.HookRequest) ([]workflow.Hook, error) {
	if in.ProjectID == "" {
		return nil, fmt.Errorf("choose a project")
	}
	defs, err := a.WorkflowDefinitions(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	hooks := []workflow.Hook{}
	for _, def := range defs {
		for _, name := range def.Hooks {
			if in.Workflow != "" && in.Workflow != def.Name || in.Name != "" && name != in.Name {
				continue
			}
			hook := workflow.Hook{Workflow: def.Name, Name: name}
			if in.Reveal {
				url, ok := a.tools.PublishHook(in.ProjectID, def.Name, name)
				if !ok {
					return nil, fmt.Errorf("workflow hooks are unavailable")
				}
				hook.URL = url
			}
			hooks = append(hooks, hook)
		}
	}
	if in.Reveal && len(hooks) == 0 {
		return nil, fmt.Errorf("workflow hook not found")
	}
	return hooks, nil
}

func (a *App) WorkflowStore(ctx context.Context, in workflow.StoreRequest) ([]workflow.Entry, error) {
	db := a.store.Workflows()
	if in.Action != "list" && strings.TrimSpace(in.Key) == "" {
		return nil, fmt.Errorf("key is required")
	}
	switch in.Action {
	case "set":
		if !json.Valid(in.Value) {
			return nil, fmt.Errorf("supply a JSON value")
		}
		if err := db.SetKV(ctx, in.Key, in.Value); err != nil {
			return nil, err
		}
		return []workflow.Entry{{Key: in.Key, Value: in.Value}}, nil
	case "delete":
		deleted, err := db.DeleteKV(ctx, in.Key)
		if err != nil {
			return nil, err
		}
		if !deleted {
			return nil, fmt.Errorf("key %q not found", in.Key)
		}
		return []workflow.Entry{}, nil
	case "list", "get":
		values, err := db.ListKV(ctx, in.Key)
		if err != nil {
			return nil, err
		}
		result := []workflow.Entry{}
		for _, v := range values {
			if in.Action == "get" && v.Key != in.Key {
				continue
			}
			data, err := json.Marshal(v.Value)
			if err != nil {
				return nil, err
			}
			result = append(result, workflow.Entry{Key: v.Key, Value: data})
		}
		if in.Action == "get" && len(result) == 0 {
			return nil, fmt.Errorf("key %q not found", in.Key)
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unknown workflow store action %q", in.Action)
	}
}
