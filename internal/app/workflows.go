package app

import (
	"context"
	"encoding/json"
	"fmt"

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
	if a.IsReader() {
		return domain.WorkflowRun{}, ErrHomeInUse
	}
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
	return a.workflows.Start(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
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
	if a.IsReader() {
		return domain.WorkflowAsk{}, ErrHomeInUse
	}
	return a.workflows.AnswerAsk(ctx, id, ask, answer)
}

func (a *App) ResumeWorkflow(ctx context.Context, id domain.WorkflowRunID) (domain.WorkflowRun, error) {
	if a.IsReader() {
		return domain.WorkflowRun{}, ErrHomeInUse
	}
	return a.workflows.Resume(ctx, id)
}

func (a *App) FindWorkflowWait(ctx context.Context, id domain.ProjectID, address workflow.SignalAddress) (workflow.OpenWait, error) {
	return a.workflows.FindOpenWait(ctx, id, address)
}

func (a *App) SignalWorkflow(ctx context.Context, wait workflow.OpenWait, value json.RawMessage) (domain.WorkflowRun, error) {
	if a.IsReader() {
		return domain.WorkflowRun{}, ErrHomeInUse
	}
	decoded, err := domain.DecodeJSONWithNumbers[any](value)
	if err != nil {
		return domain.WorkflowRun{}, fmt.Errorf("parse --value as JSON: %w", err)
	}
	return a.workflows.Signal(ctx, wait, decoded)
}

func (a *App) WithdrawWorkflowAsk(ctx context.Context, wait workflow.OpenWait, reason string) (domain.WorkflowRun, error) {
	if a.IsReader() {
		return domain.WorkflowRun{}, ErrHomeInUse
	}
	return a.workflows.Withdraw(ctx, wait, reason)
}

func (a *App) SubscribeWorkflows(buffer int) (<-chan workflow.Event, func()) {
	return a.workflows.Subscribe(buffer)
}

func (a *App) WorkflowDetails(ctx context.Context, projectID domain.ProjectID) ([]workflow.RunDetail, error) {
	runs, err := a.ListWorkflowRuns(ctx, projectID, "")
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return []workflow.RunDetail{}, nil
	}
	pendingAsks, err := a.workflows.ListOpenAsks(ctx, "")
	if err != nil {
		return nil, err
	}
	asksByRun := make(map[domain.WorkflowRunID][]domain.WorkflowAsk, len(pendingAsks))
	for _, ask := range pendingAsks {
		asksByRun[ask.WorkflowRunID] = append(asksByRun[ask.WorkflowRunID], ask)
	}
	wfStore := a.store.Workflows()
	overviews := make([]workflow.RunDetail, 0, len(runs))
	for _, run := range runs {
		steps, err := wfStore.ListSteps(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		overviews = append(overviews, workflow.RunDetail{
			Run:   run,
			Steps: steps,
			Asks:  asksByRun[run.ID],
		})
	}
	return overviews, nil
}
