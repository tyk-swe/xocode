package client

import (
	"context"
	"encoding/json"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usage"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func (c *Client) AnswerWorkflowAsk(ctx context.Context, id domain.WorkflowRunID, ask domain.WorkflowAskID, answer workflow.AskAnswer) (domain.WorkflowAsk, error) {
	return rpc.AnswerWorkflowAsk.Invoke(ctx, c, rpc.AnswerWorkflowAskInput{ID: id, Ask: ask, Answer: answer})
}

func (c *Client) CancelWorkflow(ctx context.Context, id domain.WorkflowRunID, reason string) (domain.WorkflowRun, error) {
	return rpc.CancelWorkflow.Invoke(ctx, c, rpc.CancelWorkflowInput{ID: id, Reason: reason})
}

func (c *Client) ClearIssueTracker(ctx context.Context, project domain.Project) (domain.Project, error) {
	return rpc.ClearIssueTracker.Invoke(ctx, c, project)
}

func (c *Client) Config(ctx context.Context) (config.Config, error) {
	return rpc.Config.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) CreateThread(ctx context.Context, in app.CreateThreadInput) (domain.ThreadProjection, error) {
	request := in
	request.AttachmentPaths = absolutePaths(in.AttachmentPaths)
	request.AdditionalDirs = absolutePaths(in.AdditionalDirs)
	request.References.Projects = projectQueries(in.References.Projects)
	return rpc.CreateThread.Invoke(ctx, c, request)
}

func (c *Client) DeleteThread(ctx context.Context, id domain.ThreadID, force bool) (domain.CommandReceipt, error) {
	return rpc.DeleteThread.Invoke(ctx, c, rpc.DeleteThreadInput{ID: id, Force: force})
}

func (c *Client) DiffCheckpoint(ctx context.Context, id domain.ThreadID, cp domain.CheckpointID, full bool, stat bool) (*checkpoint.DiffResult, error) {
	return rpc.DiffCheckpoint.Invoke(ctx, c, rpc.DiffCheckpointInput{ID: id, Checkpoint: cp, Full: full, Stat: stat})
}

func (c *Client) DiffThread(ctx context.Context, id domain.ThreadID, stat bool) (*checkpoint.DiffResult, error) {
	return rpc.DiffThread.Invoke(ctx, c, rpc.DiffThreadInput{ID: id, Stat: stat})
}

func (c *Client) DiscoverAllProviderModels(ctx context.Context) ([]app.DiscoveredProviderModels, error) {
	return rpc.DiscoverAllProviderModels.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) DiscoverProviderModelsFor(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, string, error) {
	r, err := rpc.DiscoverProviderModelsFor.Invoke(ctx, c, id)
	return r.First, r.Second, err
}

func (c *Client) Doctor(ctx context.Context, fix bool) (app.DoctorReport, error) {
	if c.remote && !fix {
		return rpc.InspectHealth.Invoke(ctx, c, rpc.Empty{})
	}
	return rpc.Doctor.Invoke(ctx, c, fix)
}

func (c *Client) SignalProcess(ctx context.Context, in service.SignalProcessInput) (service.SignalProcessResult, error) {
	return rpc.SignalProcess.Invoke(ctx, c, in)
}

func (c *Client) PrepareTriage(ctx context.Context, in app.TriageBundleInput) (app.TriageBundle, error) {
	return rpc.PrepareTriage.Invoke(ctx, c, in)
}

func (c *Client) EnsureProject(ctx context.Context, dir string) (domain.Project, bool, error) {
	r, err := rpc.EnsureProject.Invoke(ctx, c, absolute(dir))
	return r.First, r.Second, err
}

func (c *Client) FindWorkflowWait(ctx context.Context, id domain.ProjectID, address workflow.SignalAddress) (workflow.OpenWait, error) {
	return rpc.FindWorkflowWait.Invoke(ctx, c, rpc.FindWorkflowWaitInput{ID: id, Address: address})
}

func (c *Client) ForkThread(ctx context.Context, input app.ForkInput) (orchestrator.ForkThreadResult, error) {
	return rpc.ForkThread.Invoke(ctx, c, input)
}

func (c *Client) GetThread(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
	r, err := rpc.GetThread.Invoke(ctx, c, id)
	return r.First, r.Second, err
}

func (c *Client) InstallACPRegistryAgent(ctx context.Context, agentID string) (provider.ProbeResult, error) {
	return rpc.InstallACPRegistryAgent.Invoke(ctx, c, agentID)
}

func (c *Client) PrepareProviderLogin(ctx context.Context, id domain.ProviderInstanceID) (provider.LoginPlan, error) {
	return rpc.PrepareProviderLogin.Invoke(ctx, c, id)
}

func (c *Client) AuthenticateProvider(ctx context.Context, id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
	res, err := rpc.AuthenticateProvider.Invoke(ctx, c, app.AuthenticateProviderInput{
		InstanceID: id,
		MethodID:   methodID,
		SaveMethod: saveMethod,
	})
	return res.Auth, res.Probe, err
}

func (c *Client) SetProviderSecretEnv(ctx context.Context, id domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error) {
	return rpc.SetProviderSecretEnv.Invoke(ctx, c, app.SetProviderSecretEnvInput{
		InstanceID: id,
		EnvVar:     envVar,
		Value:      value,
		MethodID:   methodID,
		SaveMethod: saveMethod,
	})
}

func (c *Client) LogoutProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.LogoutResult, error) {
	return rpc.LogoutProvider.Invoke(ctx, c, id)
}

func (c *Client) ListACPRegistryAgents(ctx context.Context) ([]tui.ACPRegistryAgent, error) {
	return rpc.ListACPRegistryAgents.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) ListNativeSessions(ctx context.Context, in app.ListNativeSessionsInput) ([]provider.NativeSessionInfo, error) {
	req := in
	if req.Project != "" {
		req.Project = projectQuery(req.Project)
	}
	if req.Cwd != "" {
		req.Cwd = absolute(req.Cwd)
	}
	return rpc.ListNativeSessions.Invoke(ctx, c, req)
}

func (c *Client) ImportNativeSession(ctx context.Context, in app.ImportNativeSessionInput) (domain.ThreadProjection, error) {
	req := in
	if req.Project != "" {
		req.Project = projectQuery(req.Project)
	}
	if req.FallbackProject != "" {
		req.FallbackProject = projectQuery(req.FallbackProject)
	}
	if req.Cwd != "" {
		req.Cwd = absolute(req.Cwd)
	}
	return rpc.ImportNativeSession.Invoke(ctx, c, req)
}

func (c *Client) ImportPortableSession(ctx context.Context, in app.ImportPortableSessionInput) (domain.ThreadProjection, error) {
	req := in
	if req.Project != "" {
		req.Project = projectQuery(req.Project)
	}
	return rpc.ImportPortableSession.Invoke(ctx, c, req)
}

func (c *Client) ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error) {
	return rpc.ListFavoriteModels.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return rpc.ListProjects.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) ListThreads(ctx context.Context, filter app.ThreadFilter) ([]domain.ThreadShell, error) {
	return rpc.ListThreads.Invoke(ctx, c, filter)
}

func (c *Client) ListWorkflowRuns(ctx context.Context, projectID domain.ProjectID, status domain.WorkflowRunStatus) ([]domain.WorkflowRun, error) {
	return rpc.ListWorkflowRuns.Invoke(ctx, c, rpc.ListWorkflowRunsInput{ProjectID: projectID, Status: status})
}

func (c *Client) LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error) {
	return rpc.LoadSnapshot.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) MergeBackThread(ctx context.Context, id domain.ThreadID, runID *domain.RunID) (orchestrator.MergeBackResult, error) {
	return rpc.MergeBackThread.Invoke(ctx, c, rpc.MergeBackThreadInput{ID: id, RunID: runID})
}

func (c *Client) MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	_, err := rpc.MoveThread.Invoke(ctx, c, rpc.MoveThreadInput{ThreadID: threadID, Direction: direction})
	return err
}

func (c *Client) OpenWorkflowAsks(ctx context.Context, id domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	return rpc.OpenWorkflowAsks.Invoke(ctx, c, id)
}

func (c *Client) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	return rpc.ProbeProvider.Invoke(ctx, c, id)
}

func (c *Client) ProviderCatalog(ctx context.Context) ([]provider.ProbeResult, error) {
	return rpc.ProviderCatalog.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) ProbeProviders(ctx context.Context) ([]provider.ProbeResult, error) {
	return rpc.ProbeProviders.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) ProviderHasActiveTurns(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) (bool, error) {
	return rpc.ProviderHasActiveTurns.Invoke(ctx, c, rpc.ProviderActiveTurnsInput{
		InstanceID: id,
		Driver:     driver,
	})
}

func (c *Client) RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return rpc.RegenerateThreadTitle.Invoke(ctx, c, threadID)
}

func (c *Client) RegisterProject(ctx context.Context, path string, title string) (domain.Project, bool, error) {
	r, err := rpc.RegisterProject.Invoke(ctx, c, rpc.RegisterProjectInput{Path: absolute(path), Title: title})
	return r.First, r.Second, err
}

func (c *Client) RegisterProjectWithOptions(ctx context.Context, path string, patch app.ProjectConfigPatch) (domain.Project, bool, error) {
	normalized := patch
	normalized.TrackFolders = absolutePaths(patch.TrackFolders)
	normalized.UntrackFolders = absolutePaths(patch.UntrackFolders)
	title := ""
	if normalized.Title != nil {
		title = *normalized.Title
	}
	r, err := rpc.RegisterProject.Invoke(ctx, c, rpc.RegisterProjectInput{
		Path:    absolute(path),
		Title:   title,
		Options: &normalized,
	})
	return r.First, r.Second, err
}

func (c *Client) ConfigureProject(ctx context.Context, projectID domain.ProjectID, patch app.ProjectConfigPatch) (domain.Project, error) {
	normalized := patch
	normalized.TrackFolders = absolutePaths(patch.TrackFolders)
	normalized.UntrackFolders = absolutePaths(patch.UntrackFolders)
	return rpc.ConfigureProject.Invoke(ctx, c, rpc.ConfigureProjectInput{
		ProjectID: projectID,
		Patch:     normalized,
	})
}

func (c *Client) RemoveProject(ctx context.Context, project domain.Project) error {
	_, err := rpc.RemoveProject.Invoke(ctx, c, project)
	return err
}

func (c *Client) ResolveProject(ctx context.Context, idOrPath string) (domain.Project, error) {
	return rpc.ResolveProject.Invoke(ctx, c, projectQuery(idOrPath))
}

func (c *Client) ShowProject(ctx context.Context, projectID domain.ProjectID) (app.ProjectShowResult, error) {
	return rpc.ShowProject.Invoke(ctx, c, projectID)
}

func (c *Client) RelocateProject(ctx context.Context, in orchestrator.RelocateProjectInput) (app.ProjectShowResult, error) {
	req := in
	if !c.remote {
		req.NewWorkspaceRoot = absolute(in.NewWorkspaceRoot)
		if req.ExpectedMissingWorkspaceRoot != "" {
			req.ExpectedMissingWorkspaceRoot = absolute(in.ExpectedMissingWorkspaceRoot)
		}
	}
	return rpc.RelocateProject.Invoke(ctx, c, req)
}

func (c *Client) UpdateProjectSettings(ctx context.Context, in app.ProjectSettingsUpdate) (app.ProjectShowResult, error) {
	return rpc.UpdateProjectSettings.Invoke(ctx, c, in)
}

func (c *Client) TrustProjectRepoScripts(ctx context.Context, projectID domain.ProjectID, revoke bool) (app.ProjectTrustResult, error) {
	return rpc.TrustProjectRepoScripts.Invoke(ctx, c, rpc.TrustProjectRepoScriptsInput{ProjectID: projectID, Revoke: revoke})
}

func (c *Client) AddProjectScript(ctx context.Context, projectID domain.ProjectID, script domain.ProjectScript, replace bool) (app.ProjectScriptAddResult, error) {
	return rpc.AddProjectScript.Invoke(ctx, c, rpc.AddProjectScriptInput{ProjectID: projectID, Script: script, Replace: replace})
}

func (c *Client) RemoveProjectScript(ctx context.Context, projectID domain.ProjectID, name string) (app.ProjectScriptRemoveResult, error) {
	return rpc.RemoveProjectScript.Invoke(ctx, c, rpc.RemoveProjectScriptInput{ProjectID: projectID, Name: name})
}

func (c *Client) ResumeWorkflow(ctx context.Context, id domain.WorkflowRunID) (domain.WorkflowRun, error) {
	return rpc.ResumeWorkflow.Invoke(ctx, c, id)
}

func (c *Client) RollbackCheckpoint(ctx context.Context, id domain.ThreadID, scope domain.CheckpointScopeID, cp domain.CheckpointID, restoreFiles bool, restoreConversation bool, force bool) (domain.CommandReceipt, error) {
	return rpc.RollbackCheckpoint.Invoke(ctx, c, rpc.RollbackCheckpointInput{
		ID:                  id,
		Scope:               scope,
		Checkpoint:          cp,
		Restore:             restoreFiles,
		RestoreConversation: &restoreConversation,
		Force:               force,
	})
}

func (c *Client) RedoCheckpoint(ctx context.Context, id domain.ThreadID, force bool) (domain.CommandReceipt, error) {
	return rpc.RedoCheckpoint.Invoke(ctx, c, rpc.RedoCheckpointInput{ID: id, Force: force})
}

func (c *Client) SendPrompt(ctx context.Context, in app.MessageInput) (orchestrator.SendMessageResult, error) {
	request := in
	request.AttachmentPaths = absolutePaths(in.AttachmentPaths)
	request.References.Projects = projectQueries(in.References.Projects)
	return rpc.SendPrompt.Invoke(ctx, c, request)
}

func (c *Client) SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	return rpc.SetFavoriteModel.Invoke(ctx, c, rpc.SetFavoriteModelInput{Ref: ref, Favorite: favorite})
}

func (c *Client) ListPermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, error) {
	return rpc.ListPermissionRules.Invoke(ctx, c, projectID)
}

func (c *Client) AddPermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	return rpc.AddPermissionRule.Invoke(ctx, c, rpc.MutatePermissionRuleInput{ProjectID: projectID, Tier: tier, Rule: rule})
}

func (c *Client) RemovePermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	return rpc.RemovePermissionRule.Invoke(ctx, c, rpc.MutatePermissionRuleInput{ProjectID: projectID, Tier: tier, Rule: rule})
}

func (c *Client) SetIssueTracker(ctx context.Context, project domain.Project, tracker domain.IssueTracker, token string) (domain.Project, error) {
	return rpc.SetIssueTracker.Invoke(ctx, c, rpc.SetIssueTrackerInput{Project: project, Tracker: tracker, Token: token})
}

func (c *Client) RemoveIssueTracker(ctx context.Context, project domain.Project, target app.RemoveIssueTrackerInput) (domain.Project, error) {
	return rpc.RemoveIssueTracker.Invoke(ctx, c, rpc.RemoveIssueTrackerInput{Project: project, Target: target})
}

func (c *Client) SignalWorkflow(ctx context.Context, wait workflow.OpenWait, value json.RawMessage) (domain.WorkflowRun, error) {
	return rpc.SignalWorkflow.Invoke(ctx, c, rpc.SignalWorkflowInput{Wait: wait, Value: value})
}

func (c *Client) SendWorkflowSignal(ctx context.Context, projectID domain.ProjectID, address workflow.SignalAddress, value json.RawMessage) (workflow.SignalResult, error) {
	return rpc.SendWorkflowSignal.Invoke(ctx, c, rpc.SendWorkflowSignalInput{ProjectID: projectID, Address: address, Value: value})
}

func (c *Client) StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any, dedupeKey string) (domain.WorkflowRun, error) {
	return c.StartLabeledWorkflow(ctx, projectID, name, inputs, dedupeKey, workflow.Labels{})
}
func (c *Client) StartLabeledWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any, dedupeKey string, labels workflow.Labels) (domain.WorkflowRun, error) {
	return rpc.StartWorkflow.Invoke(ctx, c, rpc.StartWorkflowInput{Labels: labels, ProjectID: projectID, Name: workflowName(name), Inputs: inputs, DedupeKey: dedupeKey})
}

func (c *Client) Submit(ctx context.Context, command domain.Command) (domain.CommandReceipt, error) {
	return rpc.Submit.Invoke(ctx, c, rpc.Command{Command: command})
}

func (c *Client) SwitchProvider(ctx context.Context, id domain.ThreadID, explicit domain.ModelSelection) (orchestrator.SwitchProviderResult, domain.ModelSelection, error) {
	r, err := rpc.SwitchProvider.Invoke(ctx, c, rpc.SwitchProviderInput{ID: id, Explicit: explicit})
	return r.First, r.Second, err
}

func (c *Client) WaitEffects(ctx context.Context, id domain.CommandID) error {
	_, err := rpc.WaitEffects.Invoke(ctx, c, id)
	return err
}

func (c *Client) WaitForSentMessage(ctx context.Context, threadID domain.ThreadID, messageID domain.MessageID) (domain.Run, domain.ThreadProjection, error) {
	r, err := rpc.WaitForSentMessage.Invoke(ctx, c, rpc.WaitForSentMessageInput{ThreadID: threadID, MessageID: messageID})
	return r.First, r.Second, err
}

func (c *Client) WaitThread(ctx context.Context, id domain.ThreadID) error {
	_, err := rpc.WaitThread.Invoke(ctx, c, id)
	return err
}

func (c *Client) WithdrawWorkflowAsk(ctx context.Context, wait workflow.OpenWait, reason string) (domain.WorkflowRun, error) {
	return rpc.WithdrawWorkflowAsk.Invoke(ctx, c, rpc.WithdrawWorkflowAskInput{Wait: wait, Reason: reason})
}

func (c *Client) WorkflowRun(ctx context.Context, id domain.WorkflowRunID) (workflow.RunDetail, bool, error) {
	r, err := rpc.WorkflowRun.Invoke(ctx, c, id)
	return r.First, r.Second, err
}

func (c *UI) AddProject(ctx context.Context, path string) (domain.Project, error) {
	return rpc.UIAddProject.Invoke(ctx, c, absolute(path))
}

func (c *UI) ShowProject(ctx context.Context, projectID domain.ProjectID) (tui.ProjectShowResult, error) {
	res, err := c.Client.ShowProject(ctx, projectID)
	if err != nil {
		return tui.ProjectShowResult{}, err
	}
	return tui.ProjectShowResult{
		Project:              res.Project,
		Settings:             res.Settings,
		WorkspaceHealth:      tui.WorkspaceHealthStatus(res.WorkspaceHealth),
		MissingWorkspacePath: res.MissingWorkspacePath,
		WorkspaceHealthError: res.WorkspaceHealthError,
	}, nil
}

func (c *UI) RelocateProject(ctx context.Context, input orchestrator.RelocateProjectInput) (tui.ProjectShowResult, error) {
	res, err := c.Client.RelocateProject(ctx, input)
	if err != nil {
		return tui.ProjectShowResult{}, err
	}
	return tui.ProjectShowResult{
		Project:              res.Project,
		Settings:             res.Settings,
		WorkspaceHealth:      tui.WorkspaceHealthStatus(res.WorkspaceHealth),
		MissingWorkspacePath: res.MissingWorkspacePath,
		WorkspaceHealthError: res.WorkspaceHealthError,
	}, nil
}

func (c *UI) GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return rpc.UIGetThread.Invoke(ctx, c, threadID)
}

func (c *UI) CreateThread(ctx context.Context, input tui.CreateThreadInput) (domain.ThreadProjection, error) {
	request := input
	request.AttachmentPaths = absolutePaths(input.AttachmentPaths)
	request.AdditionalDirs = absolutePaths(input.AdditionalDirs)
	return rpc.UICreateThread.Invoke(ctx, c, request)
}

func (c *UI) ForkThread(ctx context.Context, input tui.ForkThreadInput) (domain.ThreadProjection, error) {
	return rpc.UIForkThread.Invoke(ctx, c, input)
}

func (c *UI) ImportPortableSession(ctx context.Context, input tui.ImportPortableSessionInput) (domain.ThreadProjection, error) {
	return c.Client.ImportPortableSession(ctx, app.ImportPortableSessionInput{
		Project:        input.Project,
		SourceFormat:   input.SourceFormat,
		Payload:        input.Payload,
		Force:          input.Force,
		CreationSource: domain.CreationSourceTUI,
	})
}

func (c *UI) MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error) {
	return rpc.UIMergeBackThread.Invoke(ctx, c, forkID)
}

func (c *UI) SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	_, err := rpc.UISwitchProvider.Invoke(ctx, c, rpc.UISwitchProviderInput{ThreadID: threadID, Selection: selection})
	return err
}

func (c *UI) SendMessage(ctx context.Context, input tui.SendMessageInput) error {
	request := input
	request.AttachmentPaths = absolutePaths(input.AttachmentPaths)
	_, err := rpc.UISendMessage.Invoke(ctx, c, request)
	return err
}

func (c *UI) RespondRuntimeRequest(ctx context.Context, input tui.RespondRuntimeRequestInput) error {
	request := input
	if len(input.AnswerAttachmentPaths) > 0 {
		resolved := make(map[string][]string, len(input.AnswerAttachmentPaths))
		for qID, paths := range input.AnswerAttachmentPaths {
			resolved[qID] = absolutePaths(paths)
		}
		request.AnswerAttachmentPaths = resolved
	}
	_, err := rpc.UIRespondRuntimeRequest.Invoke(ctx, c, request)
	return err
}

func (c *UI) EditQueuedRun(ctx context.Context, input tui.EditQueuedRunInput) (domain.ThreadProjection, error) {
	request := input
	request.AttachmentPaths = absolutePaths(input.AttachmentPaths)
	return rpc.UIEditQueuedRun.Invoke(ctx, c, request)
}

func (c *UI) WriteTempSecret(ctx context.Context, value string) (string, error) {
	return rpc.UIWriteTempSecret.Invoke(ctx, c, value)
}

func (c *UI) DeleteTempSecret(ctx context.Context, path string) error {
	_, err := rpc.UIDeleteTempSecret.Invoke(ctx, c, path)
	return err
}

func (c *UI) Dispatch(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	return rpc.UIDispatch.Invoke(ctx, c, rpc.Command{Command: cmd})
}

func (c *UI) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	return rpc.UIDiffCheckpoint.Invoke(ctx, c, rpc.UIDiffCheckpointInput{ThreadID: threadID, CheckpointID: checkpointID, IgnoreWhitespace: ignoreWhitespace})
}

func (c *UI) DiffThread(ctx context.Context, threadID domain.ThreadID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	return rpc.UIDiffThread.Invoke(ctx, c, rpc.UIDiffThreadInput{ThreadID: threadID, IgnoreWhitespace: ignoreWhitespace})
}

func (c *UI) RollbackCheckpoint(ctx context.Context, input tui.RollbackCheckpointInput) error {
	_, err := rpc.UIRollbackCheckpoint.Invoke(ctx, c, input)
	return err
}

func (c *UI) RedoCheckpoint(ctx context.Context, input tui.RedoCheckpointInput) error {
	_, err := rpc.UIRedoCheckpoint.Invoke(ctx, c, input)
	return err
}

func (c *UI) ListProviders(ctx context.Context) ([]provider.ProbeResult, error) {
	return rpc.UIListProviders.Invoke(ctx, c, rpc.Empty{})
}

func (c *UI) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	models, _ := rpc.UIDiscoverProviderModels.Invoke(ctx, c, rpc.Empty{})
	return models
}

func (c *UI) Doctor(ctx context.Context, fix bool) (tui.DoctorReport, error) {
	report, err := c.Client.Doctor(ctx, fix)
	if err != nil {
		return tui.DoctorReport{}, err
	}
	return app.DoctorReportForTUI(report), nil
}

func (c *UI) SignalProcess(ctx context.Context, in service.SignalProcessInput) (service.SignalProcessResult, error) {
	return c.Client.SignalProcess(ctx, in)
}

func (c *UI) PrepareTriage(ctx context.Context) (tui.TriageBundle, error) {
	bundle, err := c.Client.PrepareTriage(ctx, app.TriageBundleInput{})
	if err != nil {
		return tui.TriageBundle{}, err
	}
	return app.TriageBundleForTUI(bundle), nil
}

func (c *UI) ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowOverview, error) {
	return rpc.UIListWorkflows.Invoke(ctx, c, projectID)
}

func (c *UI) ListWorkflowDefs(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowDefinition, error) {
	return rpc.UIListWorkflowDefs.Invoke(ctx, c, projectID)
}

func (c *UI) StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any) (tui.WorkflowOverview, error) {
	return rpc.UIStartWorkflow.Invoke(ctx, c, rpc.UIStartWorkflowInput{ProjectID: projectID, Name: workflowName(name), Inputs: inputs})
}

func (c *UI) CancelWorkflow(ctx context.Context, runID domain.WorkflowRunID, reason string) error {
	_, err := rpc.UICancelWorkflow.Invoke(ctx, c, rpc.UICancelWorkflowInput{RunID: runID, Reason: reason})
	return err
}

func (c *UI) AnswerWorkflowAsk(ctx context.Context, input tui.AnswerWorkflowAskInput) error {
	_, err := rpc.UIAnswerWorkflowAsk.Invoke(ctx, c, input)
	return err
}

func (c *UI) ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error {
	_, err := rpc.UIResumeWorkflow.Invoke(ctx, c, runID)
	return err
}

func (c *Client) ChangeInbox(ctx context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error) {
	return rpc.ChangeInbox.Invoke(ctx, c, in)
}

func (c *Client) Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error) {
	return rpc.Search.Invoke(ctx, c, in)
}

func (c *Client) Suggest(ctx context.Context, in prompt.Suggestions) ([]prompt.Choice, error) {
	return rpc.Suggest.Invoke(ctx, c, in)
}

func (c *Client) SlashCommands(ctx context.Context, target domain.WorkspaceTarget) (prompt.SlashCommandCatalog, error) {
	return rpc.SlashCommands.Invoke(ctx, c, target)
}

func (c *Client) PullRequest(ctx context.Context, in forge.PRRequest) (forge.PRResult, error) {
	return rpc.PullRequest.Invoke(ctx, c, in)
}

func (c *Client) RunStackedGitAction(ctx context.Context, in forge.StackedGitRequest) (forge.StackedGitResult, error) {
	return rpc.RunStackedGitAction.Invoke(ctx, c, in)
}

func (c *Client) CheckoutPullRequest(ctx context.Context, in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
	return rpc.CheckoutPullRequest.Invoke(ctx, c, in)
}

func (c *Client) GenerateCopy(ctx context.Context, in app.CopyRequest) (app.CopyResult, error) {
	return rpc.GenerateCopy.Invoke(ctx, c, in)
}

func (c *Client) Issue(ctx context.Context, in forge.IssueRequest) (forge.IssueResult, error) {
	return rpc.Issue.Invoke(ctx, c, in)
}

func (c *Client) Schedule(ctx context.Context, in scheduler.Request) (scheduler.Result, error) {
	return rpc.Schedule.Invoke(ctx, c, in)
}

func (c *Client) WorkflowStore(ctx context.Context, in workflow.StoreRequest) ([]workflow.Entry, error) {
	return rpc.WorkflowStore.Invoke(ctx, c, in)
}

func (c *Client) WorkflowHooks(ctx context.Context, in workflow.HookRequest) ([]workflow.Hook, error) {
	return rpc.WorkflowHooks.Invoke(ctx, c, in)
}

func (c *Client) UsageLimits(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error) {
	return rpc.UsageLimits.Invoke(ctx, c, providerInstanceID)
}

func (c *Client) UsageReport(ctx context.Context, query usage.Query) (usage.Report, error) {
	return rpc.UsageReport.Invoke(ctx, c, query)
}

func (c *Client) ExternalMCPURL(ctx context.Context) (string, error) {
	return rpc.ExternalMCPURL.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) CreateExternalMCPToken(ctx context.Context, label string, scope domain.ExternalMCPScope, ttl time.Duration) (domain.ExternalMCPTokenCreateResult, error) {
	return rpc.CreateExternalMCPToken.Invoke(ctx, c, rpc.CreateExternalMCPTokenInput{
		Label: label,
		Scope: scope,
		TTL:   ttl,
	})
}

func (c *Client) ListExternalMCPTokens(ctx context.Context, includeRevoked bool) ([]domain.ExternalMCPToken, error) {
	return rpc.ListExternalMCPTokens.Invoke(ctx, c, includeRevoked)
}

func (c *Client) RevokeExternalMCPToken(ctx context.Context, id domain.ExternalMCPTokenID) (bool, error) {
	return rpc.RevokeExternalMCPToken.Invoke(ctx, c, id)
}

func (c *Client) ListMCPServers(ctx context.Context, target domain.MCPServerTarget) (domain.MCPServerListResult, error) {
	return rpc.ListMCPServers.Invoke(ctx, c, target)
}

func (c *Client) GetMCPServer(ctx context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error) {
	return rpc.GetMCPServer.Invoke(ctx, c, in)
}

func (c *Client) UpsertMCPServer(ctx context.Context, in domain.MCPServerUpsertInput) (domain.MCPServerView, error) {
	return rpc.UpsertMCPServer.Invoke(ctx, c, in)
}

func (c *Client) ToggleMCPServer(ctx context.Context, in domain.MCPServerToggleInput) (domain.MCPServerView, error) {
	return rpc.ToggleMCPServer.Invoke(ctx, c, in)
}

func (c *Client) RemoveMCPServer(ctx context.Context, in domain.MCPServerRemoveInput) (bool, error) {
	return rpc.RemoveMCPServer.Invoke(ctx, c, in)
}

func (c *Client) TestMCPServer(ctx context.Context, in domain.MCPServerTestInput) (domain.MCPHealthStatus, error) {
	return rpc.TestMCPServer.Invoke(ctx, c, in)
}

func (c *Client) StartMCPOAuth(ctx context.Context, in domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error) {
	return rpc.StartMCPOAuth.Invoke(ctx, c, in)
}

func (c *Client) CompleteMCPOAuth(ctx context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error) {
	return rpc.CompleteMCPOAuth.Invoke(ctx, c, in)
}

func (c *Client) CancelMCPOAuth(ctx context.Context, in domain.MCPOAuthCancelInput) (bool, error) {
	return rpc.CancelMCPOAuth.Invoke(ctx, c, in)
}

func (c *Client) LogoutMCPOAuth(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error) {
	return rpc.LogoutMCPOAuth.Invoke(ctx, c, in)
}

func (c *Client) GetMCPOAuthStatus(ctx context.Context, in domain.MCPOAuthStatusInput) (domain.MCPOAuthStatus, error) {
	return rpc.GetMCPOAuthStatus.Invoke(ctx, c, in)
}

func (c *Client) ListProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.ProjectToolApproval, error) {
	return rpc.ListProjectToolApprovals.Invoke(ctx, c, rpc.ProjectToolApprovalFilterInput{
		ProjectID:          projectID,
		ProviderInstanceID: providerID,
	})
}

func (c *Client) ListSessionToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.SessionToolApproval, error) {
	return rpc.ListSessionToolApprovals.Invoke(ctx, c, rpc.ProjectToolApprovalFilterInput{
		ProjectID:          projectID,
		ProviderInstanceID: providerID,
	})
}

func (c *Client) RevokeProjectToolApproval(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID, toolName string) (bool, error) {
	return rpc.RevokeProjectToolApproval.Invoke(ctx, c, rpc.RevokeProjectToolApprovalInput{
		ProjectID:          projectID,
		ProviderInstanceID: providerID,
		ToolName:           toolName,
	})
}

func (c *Client) RevokeSessionToolApproval(ctx context.Context, sessionID domain.ProviderSessionID, toolName string) (bool, error) {
	return rpc.RevokeSessionToolApproval.Invoke(ctx, c, rpc.RevokeSessionToolApprovalInput{
		SessionID: sessionID,
		ToolName:  toolName,
	})
}

func (c *Client) ResetProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) (int64, error) {
	return rpc.ResetProjectToolApprovals.Invoke(ctx, c, rpc.ProjectToolApprovalFilterInput{
		ProjectID:          projectID,
		ProviderInstanceID: providerID,
	})
}
func (c *Client) PeerInfo(ctx context.Context) (app.PeerInfo, error) {
	return rpc.PeerInfo.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) CreatePairingToken(ctx context.Context, in app.CreatePairingTokenInput) (app.CreatedPairingToken, error) {
	return rpc.CreatePairingToken.Invoke(ctx, c, in)
}

func (c *Client) ListPairingTokens(ctx context.Context) ([]config.PairingToken, error) {
	return rpc.ListPairingTokens.Invoke(ctx, c, rpc.Empty{})
}

func (c *Client) RevokePairingToken(ctx context.Context, id string) (bool, error) {
	return rpc.RevokePairingToken.Invoke(ctx, c, id)
}

func (c *Client) ListPeerLinks(ctx context.Context, probe bool) ([]domain.PeerLink, error) {
	return rpc.ListPeerLinks.Invoke(ctx, c, probe)
}

func (c *Client) ListTerminals(ctx context.Context, threadID domain.ThreadID) ([]domain.TerminalSession, error) {
	return rpc.ListTerminals.Invoke(ctx, c, threadID)
}

func (c *Client) OpenTerminal(ctx context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error) {
	return rpc.OpenTerminal.Invoke(ctx, c, in)
}

func (c *Client) WriteTerminal(ctx context.Context, in domain.TerminalWriteInput) error {
	_, err := rpc.WriteTerminal.Invoke(ctx, c, in)
	return err
}

func (c *Client) ResizeTerminal(ctx context.Context, in domain.TerminalResizeInput) error {
	_, err := rpc.ResizeTerminal.Invoke(ctx, c, in)
	return err
}

func (c *Client) CloseTerminal(ctx context.Context, in domain.TerminalCloseInput) error {
	_, err := rpc.CloseTerminal.Invoke(ctx, c, in)
	return err
}

func (c *Client) AddPeerLink(ctx context.Context, in domain.PeerLinkAddInput) (domain.PeerLink, error) {
	return rpc.AddPeerLink.Invoke(ctx, c, in)
}

func (c *Client) ProbePeerLink(ctx context.Context, identifier string) (domain.PeerLink, error) {
	return rpc.ProbePeerLink.Invoke(ctx, c, identifier)
}

func (c *Client) RemovePeerLink(ctx context.Context, identifier string) (domain.PeerLinkRemoveResult, error) {
	return rpc.RemovePeerLink.Invoke(ctx, c, identifier)
}

func (c *Client) ExportThreadHandoff(ctx context.Context, id domain.ThreadID) (app.ThreadHandoffBundle, error) {
	return rpc.ExportThreadHandoff.Invoke(ctx, c, id)
}

func (c *Client) ImportThreadHandoff(ctx context.Context, in app.ImportThreadHandoffInput) (domain.ThreadProjection, error) {
	return rpc.ImportThreadHandoff.Invoke(ctx, c, in)
}

func (c *Client) TraceSummary(ctx context.Context, in app.TraceSummaryInput) (app.TraceSummary, error) {
	return rpc.TraceSummary.Invoke(ctx, c, in)
}

func (c *Client) ExportTraces(ctx context.Context, in rpc.ExportTracesInput) (app.TraceExportResult, error) {
	return rpc.ExportTraces.Invoke(ctx, c, in)
}
