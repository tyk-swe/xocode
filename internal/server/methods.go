package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func routes(mux *http.ServeMux, a *app.App, lifetime context.Context) {
	backend := a.TUIBackend()
	handle(mux, rpc.WorkflowHooks, a.WorkflowHooks)
	handle(mux, rpc.WorkflowStore, a.WorkflowStore)
	handle(mux, rpc.Schedule, func(ctx context.Context, in scheduler.Request) (scheduler.Result, error) {
		if in.Action == "run" {
			return a.Schedule(lifetime, in)
		}
		return a.Schedule(ctx, in)
	})
	handle(mux, rpc.Issue, a.Issue)
	handle(mux, rpc.PullRequest, a.PullRequest)
	handle(mux, rpc.RunStackedGitAction, a.RunStackedGitAction)
	handle(mux, rpc.CheckoutPullRequest, a.CheckoutPullRequest)
	handle(mux, rpc.GenerateCopy, a.GenerateCopy)
	handle(mux, rpc.Suggest, a.Suggest)
	handle(mux, rpc.SlashCommands, a.SlashCommands)
	handle(mux, rpc.Search, a.Search)
	handle(mux, rpc.ChangeInbox, a.ChangeInbox)
	handle(mux, rpc.UsageLimits, a.UsageLimits)
	handle(mux, rpc.UsageReport, a.UsageReport)
	handle(mux, rpc.ConfigForEdit, func(ctx context.Context, _ rpc.Empty) (rpc.ConfigEditSnapshot, error) {
		cfg, hash, err := a.StoredConfigForEdit()
		if err != nil {
			return rpc.ConfigEditSnapshot{}, err
		}
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(cfg.ForTOMLEncode()); err != nil {
			return rpc.ConfigEditSnapshot{}, err
		}
		return rpc.ConfigEditSnapshot{Data: buf.String(), Hash: hash}, nil
	})
	handle(mux, rpc.SaveConfig, func(ctx context.Context, in rpc.SaveConfigInput) (rpc.SaveConfigResult, error) {
		var cfg config.Config
		md, err := toml.Decode(in.Data, &cfg)
		if err != nil {
			return rpc.SaveConfigResult{}, err
		}
		cfg.Explicit = config.ExplicitFromMetaData(md)
		if cfg.Providers == nil {
			cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		_, restartRequired, err := a.SaveConfigChecked(cfg, in.ExpectedHash, in.CreateOnly)
		return rpc.SaveConfigResult{RestartRequired: restartRequired}, err
	})
	handle(mux, rpc.AnswerWorkflowAsk, func(ctx context.Context, in rpc.AnswerWorkflowAskInput) (domain.WorkflowAsk, error) {
		return a.AnswerWorkflowAsk(ctx, in.ID, in.Ask, in.Answer)
	})
	handle(mux, rpc.CancelWorkflow, func(ctx context.Context, in rpc.CancelWorkflowInput) (domain.WorkflowRun, error) {
		return a.CancelWorkflow(ctx, in.ID, in.Reason)
	})
	handle(mux, rpc.ClearIssueTracker, func(ctx context.Context, in domain.Project) (domain.Project, error) {
		p, err := a.ClearIssueTracker(ctx, in)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.Config, func(ctx context.Context, in rpc.Empty) (config.Config, error) {
		return redactRPCConfig(a.Config()), nil
	})
	handle(mux, rpc.CreateThread, func(ctx context.Context, in app.CreateThreadInput) (domain.ThreadProjection, error) {
		return a.CreateThread(ctx, in)
	})
	handle(mux, rpc.DeleteThread, func(ctx context.Context, in rpc.DeleteThreadInput) (domain.CommandReceipt, error) {
		return a.DeleteThread(ctx, in.ID, in.Force, app.WithOnlyIfUnused(in.OnlyIfUnused))
	})
	handle(mux, rpc.DiffCheckpoint, func(ctx context.Context, in rpc.DiffCheckpointInput) (*checkpoint.DiffResult, error) {
		return a.DiffCheckpoint(ctx, in.ID, in.Checkpoint, in.Full, diffOptions(in.Stat)...)
	})
	handle(mux, rpc.DiffThread, func(ctx context.Context, in rpc.DiffThreadInput) (*checkpoint.DiffResult, error) {
		return a.DiffThread(ctx, in.ID, diffOptions(in.Stat)...)
	})
	handle(mux, rpc.DiscoverAllProviderModels, func(ctx context.Context, in rpc.Empty) ([]app.DiscoveredProviderModels, error) {
		return a.DiscoverAllProviderModels(ctx), nil
	})
	handle(mux, rpc.DiscoverProviderModelsFor, func(ctx context.Context, in domain.ProviderInstanceID) (rpc.Pair[provider.ProbeResult, string], error) {
		first, second, err := a.DiscoverProviderModelsFor(ctx, in)
		return rpc.Pair[provider.ProbeResult, string]{First: first, Second: second}, err
	})
	handle(mux, rpc.InspectHealth, func(ctx context.Context, _ rpc.Empty) (app.DoctorReport, error) { return a.Doctor(ctx, false) })
	handle(mux, rpc.Doctor, func(ctx context.Context, in bool) (app.DoctorReport, error) { return a.Doctor(ctx, in) })
	handle(mux, rpc.SignalProcess, a.SignalProcess)
	handle(mux, rpc.PrepareTriage, func(ctx context.Context, in app.TriageBundleInput) (app.TriageBundle, error) {
		return a.PrepareTriage(ctx, in)
	})
	handle(mux, rpc.EnsureProject, func(ctx context.Context, in string) (rpc.Pair[domain.Project, bool], error) {
		first, second, err := a.EnsureProject(ctx, in)
		return rpc.Pair[domain.Project, bool]{First: redactRPCProject(first), Second: second}, err
	})
	handle(mux, rpc.FindWorkflowWait, func(ctx context.Context, in rpc.FindWorkflowWaitInput) (workflow.OpenWait, error) {
		return a.FindWorkflowWait(ctx, in.ID, in.Address)
	})
	handle(mux, rpc.ForkThread, func(ctx context.Context, in app.ForkInput) (orchestrator.ForkThreadResult, error) {
		return a.ForkThread(ctx, in)
	})
	handle(mux, rpc.GetThread, func(ctx context.Context, in domain.ThreadID) (rpc.Pair[domain.ThreadProjection, bool], error) {
		first, second, err := a.GetThread(ctx, in)
		return rpc.Pair[domain.ThreadProjection, bool]{First: first, Second: second}, err
	})
	handle(mux, rpc.InstallACPRegistryAgent, func(ctx context.Context, in string) (provider.ProbeResult, error) {
		return a.InstallACPRegistryAgent(ctx, in)
	})
	handle(mux, rpc.PrepareProviderLogin, func(ctx context.Context, in domain.ProviderInstanceID) (provider.LoginPlan, error) {
		return a.PrepareProviderLogin(ctx, in)
	})
	handle(mux, rpc.AuthenticateProvider, func(ctx context.Context, in app.AuthenticateProviderInput) (app.AuthenticateProviderResult, error) {
		return a.AuthenticateProvider(ctx, in)
	})
	handle(mux, rpc.SetProviderSecretEnv, func(ctx context.Context, in app.SetProviderSecretEnvInput) (provider.ProbeResult, error) {
		return a.SetProviderSecretEnv(ctx, in)
	})
	handle(mux, rpc.LogoutProvider, func(ctx context.Context, in domain.ProviderInstanceID) (provider.LogoutResult, error) {
		return a.LogoutProvider(ctx, in)
	})
	handle(mux, rpc.ListACPRegistryAgents, func(ctx context.Context, _ rpc.Empty) ([]tui.ACPRegistryAgent, error) {
		return a.ListACPRegistryAgents(ctx)
	})
	handle(mux, rpc.ListNativeSessions, func(ctx context.Context, in app.ListNativeSessionsInput) ([]provider.NativeSessionInfo, error) {
		return a.ListNativeSessions(ctx, in)
	})
	handle(mux, rpc.ImportNativeSession, func(ctx context.Context, in app.ImportNativeSessionInput) (domain.ThreadProjection, error) {
		return a.ImportNativeSession(ctx, in)
	})
	handle(mux, rpc.ImportPortableSession, func(ctx context.Context, in app.ImportPortableSessionInput) (domain.ThreadProjection, error) {
		return a.ImportPortableSession(ctx, in)
	})
	handle(mux, rpc.ListFavoriteModels, func(ctx context.Context, in rpc.Empty) ([]domain.ModelRef, error) { return a.ListFavoriteModels(ctx) })
	handle(mux, rpc.ListProjects, func(ctx context.Context, in rpc.Empty) ([]domain.Project, error) {
		projects, err := a.ListProjects(ctx)
		return redactRPCProjects(projects), err
	})
	handle(mux, rpc.ListThreads, func(ctx context.Context, in app.ThreadFilter) ([]domain.ThreadShell, error) {
		return a.ListThreads(ctx, in)
	})
	handle(mux, rpc.ListWorkflowRuns, func(ctx context.Context, in rpc.ListWorkflowRunsInput) ([]domain.WorkflowRun, error) {
		return a.ListWorkflowRuns(ctx, in.ProjectID, in.Status)
	})
	handle(mux, rpc.LoadSnapshot, func(ctx context.Context, in rpc.Empty) (domain.ShellSnapshot, error) {
		snap, err := a.LoadSnapshot(ctx)
		snap.Projects = redactRPCProjects(snap.Projects)
		return snap, err
	})
	handle(mux, rpc.MergeBackThread, func(ctx context.Context, in rpc.MergeBackThreadInput) (orchestrator.MergeBackResult, error) {
		return a.MergeBackThread(ctx, in.ID, in.RunID)
	})
	handle(mux, rpc.MoveThread, func(ctx context.Context, in rpc.MoveThreadInput) (rpc.Empty, error) {
		return rpc.Empty{}, a.MoveThread(ctx, in.ThreadID, in.Direction)
	})
	handle(mux, rpc.OpenWorkflowAsks, func(ctx context.Context, in domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
		return a.OpenWorkflowAsks(ctx, in)
	})
	handle(mux, rpc.ProbeProvider, func(ctx context.Context, in domain.ProviderInstanceID) (provider.ProbeResult, error) {
		return a.ProbeProvider(ctx, in)
	})
	handle(mux, rpc.ProviderCatalog, func(context.Context, rpc.Empty) ([]provider.ProbeResult, error) {
		return a.ProviderCatalog(), nil
	})
	handle(mux, rpc.ProbeProviders, func(ctx context.Context, in rpc.Empty) ([]provider.ProbeResult, error) {
		return a.ProbeProviders(ctx), nil
	})
	handle(mux, rpc.ProviderHasActiveTurns, func(ctx context.Context, in rpc.ProviderActiveTurnsInput) (bool, error) {
		return a.HasActiveProviderTurns(ctx, in.InstanceID, in.Driver), nil
	})
	handle(mux, rpc.RegenerateThreadTitle, func(ctx context.Context, in domain.ThreadID) (domain.ThreadProjection, error) {
		return a.RegenerateThreadTitle(ctx, in)
	})
	handle(mux, rpc.RegisterProject, func(ctx context.Context, in rpc.RegisterProjectInput) (rpc.Pair[domain.Project, bool], error) {
		if in.Options != nil {
			patch := *in.Options
			if patch.Title == nil && in.Title != "" {
				t := in.Title
				patch.Title = &t
			}
			first, second, err := a.RegisterProjectWithOptions(ctx, in.Path, patch)
			return rpc.Pair[domain.Project, bool]{First: redactRPCProject(first), Second: second}, err
		}
		first, second, err := a.RegisterProject(ctx, in.Path, in.Title)
		return rpc.Pair[domain.Project, bool]{First: redactRPCProject(first), Second: second}, err
	})
	handle(mux, rpc.ConfigureProject, func(ctx context.Context, in rpc.ConfigureProjectInput) (domain.Project, error) {
		p, err := a.ConfigureProject(ctx, in.ProjectID, in.Patch)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.RemoveProject, func(ctx context.Context, in domain.Project) (rpc.Empty, error) {
		return rpc.Empty{}, a.RemoveProject(ctx, in)
	})
	handle(mux, rpc.ResolveProject, func(ctx context.Context, in string) (domain.Project, error) {
		p, err := a.ResolveProject(ctx, in)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.ShowProject, func(ctx context.Context, in domain.ProjectID) (app.ProjectShowResult, error) {
		res, err := a.ShowProject(ctx, in)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.RelocateProject, func(ctx context.Context, in orchestrator.RelocateProjectInput) (app.ProjectShowResult, error) {
		res, err := a.RelocateProject(ctx, in)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.UpdateProjectSettings, func(ctx context.Context, in app.ProjectSettingsUpdate) (app.ProjectShowResult, error) {
		res, err := a.UpdateProjectSettings(ctx, in)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.TrustProjectRepoScripts, func(ctx context.Context, in rpc.TrustProjectRepoScriptsInput) (app.ProjectTrustResult, error) {
		res, err := a.TrustProjectRepoScripts(ctx, in.ProjectID, in.Revoke)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.AddProjectScript, func(ctx context.Context, in rpc.AddProjectScriptInput) (app.ProjectScriptAddResult, error) {
		res, err := a.AddProjectScript(ctx, in.ProjectID, in.Script, in.Replace)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.RemoveProjectScript, func(ctx context.Context, in rpc.RemoveProjectScriptInput) (app.ProjectScriptRemoveResult, error) {
		res, err := a.RemoveProjectScript(ctx, in.ProjectID, in.Name)
		res.Project = redactRPCProject(res.Project)
		return res, err
	})
	handle(mux, rpc.ResumeWorkflow, func(ctx context.Context, in domain.WorkflowRunID) (domain.WorkflowRun, error) {
		return a.ResumeWorkflow(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in)
	})
	handle(mux, rpc.RollbackCheckpoint, func(ctx context.Context, in rpc.RollbackCheckpointInput) (domain.CommandReceipt, error) {
		return a.RollbackCheckpoint(ctx, in.ID, in.Scope, in.Checkpoint, in.Restore, in.ShouldRestoreConversation(), in.Force)
	})
	handle(mux, rpc.RedoCheckpoint, func(ctx context.Context, in rpc.RedoCheckpointInput) (domain.CommandReceipt, error) {
		return a.RedoCheckpoint(ctx, in.ID, in.Force)
	})
	handle(mux, rpc.SendPrompt, func(ctx context.Context, in app.MessageInput) (orchestrator.SendMessageResult, error) {
		return a.SendPrompt(ctx, in)
	})
	handle(mux, rpc.SetFavoriteModel, func(ctx context.Context, in rpc.SetFavoriteModelInput) ([]domain.ModelRef, error) {
		return a.SetFavoriteModel(ctx, in.Ref, in.Favorite)
	})
	handle(mux, rpc.ListPermissionRules, func(ctx context.Context, in domain.ProjectID) ([]domain.ResolvedPermissionRule, error) {
		return a.ListPermissionRules(ctx, in)
	})
	handle(mux, rpc.AddPermissionRule, func(ctx context.Context, in rpc.MutatePermissionRuleInput) ([]domain.ResolvedPermissionRule, error) {
		return a.AddPermissionRule(ctx, in.ProjectID, in.Tier, in.Rule)
	})
	handle(mux, rpc.RemovePermissionRule, func(ctx context.Context, in rpc.MutatePermissionRuleInput) ([]domain.ResolvedPermissionRule, error) {
		return a.RemovePermissionRule(ctx, in.ProjectID, in.Tier, in.Rule)
	})
	handle(mux, rpc.SetIssueTracker, func(ctx context.Context, in rpc.SetIssueTrackerInput) (domain.Project, error) {
		p, err := a.SetIssueTracker(ctx, in.Project, in.Tracker, in.Token)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.RemoveIssueTracker, func(ctx context.Context, in rpc.RemoveIssueTrackerInput) (domain.Project, error) {
		p, err := a.RemoveIssueTracker(ctx, in.Project, in.Target)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.SignalWorkflow, func(ctx context.Context, in rpc.SignalWorkflowInput) (domain.WorkflowRun, error) {
		return a.SignalWorkflow(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in.Wait, in.Value)
	})
	handle(mux, rpc.SendWorkflowSignal, func(ctx context.Context, in rpc.SendWorkflowSignalInput) (workflow.SignalResult, error) {
		return a.SendWorkflowSignal(lifetime, in.ProjectID, in.Address, in.Value)
	})
	handle(mux, rpc.StartWorkflow, func(ctx context.Context, in rpc.StartWorkflowInput) (domain.WorkflowRun, error) {
		return a.StartLabeledWorkflow(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in.ProjectID, in.Name, in.Inputs, in.DedupeKey, in.Labels)
	})
	handle(mux, rpc.Submit, func(ctx context.Context, in rpc.Command) (domain.CommandReceipt, error) {
		return a.Submit(ctx, in.Command)
	})
	handle(mux, rpc.SwitchProvider, func(ctx context.Context, in rpc.SwitchProviderInput) (rpc.Pair[orchestrator.SwitchProviderResult, domain.ModelSelection], error) {
		first, second, err := a.SwitchProvider(ctx, in.ID, in.Explicit)
		return rpc.Pair[orchestrator.SwitchProviderResult, domain.ModelSelection]{First: first, Second: second}, err
	})
	handle(mux, rpc.WaitEffects, func(ctx context.Context, in domain.CommandID) (rpc.Empty, error) {
		return rpc.Empty{}, a.WaitEffects(ctx, in)
	})
	handle(mux, rpc.WaitForSentMessage, func(ctx context.Context, in rpc.WaitForSentMessageInput) (rpc.Pair[domain.Run, domain.ThreadProjection], error) {
		first, second, err := a.WaitForSentMessage(ctx, in.ThreadID, in.MessageID)
		return rpc.Pair[domain.Run, domain.ThreadProjection]{First: first, Second: second}, err
	})
	handle(mux, rpc.WaitThread, func(ctx context.Context, in domain.ThreadID) (rpc.Empty, error) {
		return rpc.Empty{}, a.WaitThread(ctx, in)
	})
	handle(mux, rpc.WithdrawWorkflowAsk, func(ctx context.Context, in rpc.WithdrawWorkflowAskInput) (domain.WorkflowRun, error) {
		return a.WithdrawWorkflowAsk(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in.Wait, in.Reason)
	})
	handle(mux, rpc.WorkflowRun, func(ctx context.Context, in domain.WorkflowRunID) (rpc.Pair[workflow.RunDetail, bool], error) {
		first, second, err := a.WorkflowRun(ctx, in)
		return rpc.Pair[workflow.RunDetail, bool]{First: first, Second: second}, err
	})
	handle(mux, rpc.UIAddProject, func(ctx context.Context, in string) (domain.Project, error) {
		p, err := backend.AddProject(ctx, in)
		return redactRPCProject(p), err
	})
	handle(mux, rpc.UIGetThread, func(ctx context.Context, in domain.ThreadID) (domain.ThreadProjection, error) {
		return backend.GetThread(ctx, in)
	})
	handle(mux, rpc.UICreateThread, func(ctx context.Context, in tui.CreateThreadInput) (domain.ThreadProjection, error) {
		return backend.CreateThread(ctx, in)
	})
	handle(mux, rpc.UIForkThread, func(ctx context.Context, in tui.ForkThreadInput) (domain.ThreadProjection, error) {
		return backend.ForkThread(ctx, in)
	})
	handle(mux, rpc.UIMergeBackThread, func(ctx context.Context, in domain.ThreadID) (domain.ThreadProjection, error) {
		return backend.MergeBackThread(ctx, in)
	})
	handle(mux, rpc.UISwitchProvider, func(ctx context.Context, in rpc.UISwitchProviderInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.SwitchProvider(ctx, in.ThreadID, in.Selection)
	})
	handle(mux, rpc.UISendMessage, func(ctx context.Context, in tui.SendMessageInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.SendMessage(ctx, in)
	})
	handle(mux, rpc.UIRespondRuntimeRequest, func(ctx context.Context, in tui.RespondRuntimeRequestInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.RespondRuntimeRequest(ctx, in)
	})
	handle(mux, rpc.UIEditQueuedRun, func(ctx context.Context, in tui.EditQueuedRunInput) (domain.ThreadProjection, error) {
		return backend.EditQueuedRun(ctx, in)
	})
	handle(mux, rpc.UIWriteTempSecret, func(ctx context.Context, in string) (string, error) {
		return backend.WriteTempSecret(ctx, in)
	})
	handle(mux, rpc.UIDeleteTempSecret, func(ctx context.Context, in string) (rpc.Empty, error) {
		return rpc.Empty{}, backend.DeleteTempSecret(ctx, in)
	})
	handle(mux, rpc.UIDispatch, func(ctx context.Context, in rpc.Command) (domain.ThreadProjection, error) {
		return backend.Dispatch(ctx, in.Command)
	})
	handle(mux, rpc.UIDiffCheckpoint, func(ctx context.Context, in rpc.UIDiffCheckpointInput) (*checkpoint.DiffResult, error) {
		return backend.DiffCheckpoint(ctx, in.ThreadID, in.CheckpointID, in.IgnoreWhitespace)
	})
	handle(mux, rpc.UIDiffThread, func(ctx context.Context, in rpc.UIDiffThreadInput) (*checkpoint.DiffResult, error) {
		return backend.DiffThread(ctx, in.ThreadID, in.IgnoreWhitespace)
	})
	handle(mux, rpc.UIRollbackCheckpoint, func(ctx context.Context, in tui.RollbackCheckpointInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.RollbackCheckpoint(ctx, in)
	})
	handle(mux, rpc.UIRedoCheckpoint, func(ctx context.Context, in tui.RedoCheckpointInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.RedoCheckpoint(ctx, in)
	})
	handle(mux, rpc.UIListProviders, func(ctx context.Context, in rpc.Empty) ([]provider.ProbeResult, error) {
		return backend.ListProviders(ctx)
	})
	handle(mux, rpc.UIDiscoverProviderModels, func(ctx context.Context, in rpc.Empty) (map[domain.ProviderInstanceID]provider.ProbeResult, error) {
		return backend.DiscoverProviderModels(ctx), nil
	})
	handle(mux, rpc.UIListWorkflows, func(ctx context.Context, in domain.ProjectID) ([]tui.WorkflowOverview, error) {
		return backend.ListWorkflows(ctx, in)
	})
	handle(mux, rpc.UIListWorkflowDefs, func(ctx context.Context, in domain.ProjectID) ([]tui.WorkflowDefinition, error) {
		return backend.ListWorkflowDefs(ctx, in)
	})
	handle(mux, rpc.UIStartWorkflow, func(ctx context.Context, in rpc.UIStartWorkflowInput) (tui.WorkflowOverview, error) {
		return backend.StartWorkflow(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in.ProjectID, in.Name, in.Inputs)
	})
	handle(mux, rpc.UICancelWorkflow, func(ctx context.Context, in rpc.UICancelWorkflowInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.CancelWorkflow(ctx, in.RunID, in.Reason)
	})
	handle(mux, rpc.UIAnswerWorkflowAsk, func(ctx context.Context, in tui.AnswerWorkflowAskInput) (rpc.Empty, error) {
		return rpc.Empty{}, backend.AnswerWorkflowAsk(ctx, in)
	})
	handle(mux, rpc.UIResumeWorkflow, func(ctx context.Context, in domain.WorkflowRunID) (rpc.Empty, error) {
		return rpc.Empty{}, backend.ResumeWorkflow(app.WithPairingScope(lifetime, authScopeFromContext(ctx)), in)
	})
	handle(mux, rpc.ExternalMCPURL, func(ctx context.Context, _ rpc.Empty) (string, error) {
		return a.ExternalMCPURL(), nil
	})
	handle(mux, rpc.CreateExternalMCPToken, func(ctx context.Context, in rpc.CreateExternalMCPTokenInput) (domain.ExternalMCPTokenCreateResult, error) {
		return a.CreateExternalMCPToken(ctx, in.Label, in.Scope, in.TTL)
	})
	handle(mux, rpc.ListExternalMCPTokens, func(ctx context.Context, includeRevoked bool) ([]domain.ExternalMCPToken, error) {
		return a.ListExternalMCPTokens(ctx, includeRevoked)
	})
	handle(mux, rpc.RevokeExternalMCPToken, func(ctx context.Context, id domain.ExternalMCPTokenID) (bool, error) {
		return a.RevokeExternalMCPToken(ctx, id)
	})
	handle(mux, rpc.ListMCPServers, func(ctx context.Context, in domain.MCPServerTarget) (domain.MCPServerListResult, error) {
		res, err := a.ListMCPServers(ctx, in)
		if err != nil {
			return domain.MCPServerListResult{}, err
		}
		return redactRPCMCPServerListResult(ctx, res), nil
	})
	handle(mux, rpc.GetMCPServer, func(ctx context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error) {
		view, err := a.GetMCPServer(ctx, in)
		if err != nil {
			return domain.MCPServerView{}, err
		}
		return redactRPCMCPServerView(ctx, view), nil
	})
	handle(mux, rpc.UpsertMCPServer, a.UpsertMCPServer)
	handle(mux, rpc.ToggleMCPServer, a.ToggleMCPServer)
	handle(mux, rpc.RemoveMCPServer, a.RemoveMCPServer)
	handle(mux, rpc.TestMCPServer, a.TestMCPServer)
	handle(mux, rpc.StartMCPOAuth, a.StartMCPOAuth)
	handle(mux, rpc.CompleteMCPOAuth, a.CompleteMCPOAuth)
	handle(mux, rpc.CancelMCPOAuth, a.CancelMCPOAuth)
	handle(mux, rpc.LogoutMCPOAuth, a.LogoutMCPOAuth)
	handle(mux, rpc.GetMCPOAuthStatus, a.GetMCPOAuthStatus)
	handle(mux, rpc.ListProjectToolApprovals, func(ctx context.Context, in rpc.ProjectToolApprovalFilterInput) ([]domain.ProjectToolApproval, error) {
		return a.ListProjectToolApprovals(ctx, in.ProjectID, in.ProviderInstanceID)
	})
	handle(mux, rpc.ListSessionToolApprovals, func(ctx context.Context, in rpc.ProjectToolApprovalFilterInput) ([]domain.SessionToolApproval, error) {
		return a.ListSessionToolApprovals(ctx, in.ProjectID, in.ProviderInstanceID)
	})
	handle(mux, rpc.RevokeProjectToolApproval, func(ctx context.Context, in rpc.RevokeProjectToolApprovalInput) (bool, error) {
		return a.RevokeProjectToolApproval(ctx, in.ProjectID, in.ProviderInstanceID, in.ToolName)
	})
	handle(mux, rpc.RevokeSessionToolApproval, func(ctx context.Context, in rpc.RevokeSessionToolApprovalInput) (bool, error) {
		return a.RevokeSessionToolApproval(ctx, in.SessionID, in.ToolName)
	})
	handle(mux, rpc.ResetProjectToolApprovals, func(ctx context.Context, in rpc.ProjectToolApprovalFilterInput) (int64, error) {
		return a.ResetProjectToolApprovals(ctx, in.ProjectID, in.ProviderInstanceID)
	})
	handle(mux, rpc.PeerInfo, func(ctx context.Context, _ rpc.Empty) (app.PeerInfo, error) {
		info := a.PeerInfo()
		info.GrantedScope = authScopeFromContext(ctx)
		info.TokenID = authTokenIDFromContext(ctx)
		return info, nil
	})
	handle(mux, rpc.CreatePairingToken, a.CreatePairingToken)
	handle(mux, rpc.ListPairingTokens, func(ctx context.Context, _ rpc.Empty) ([]config.PairingToken, error) {
		return a.ListPairingTokens(ctx), nil
	})
	handle(mux, rpc.RevokePairingToken, a.RevokePairingToken)
	handle(mux, rpc.RevokeCurrentPairingToken, func(ctx context.Context, _ rpc.Empty) (bool, error) {
		tokenID := authTokenIDFromContext(ctx)
		if tokenID == "" {
			return false, fmt.Errorf("current request is not authenticated with a pairing token")
		}
		return a.RevokePairingToken(ctx, tokenID)
	})
	handle(mux, rpc.ListPeerLinks, a.ListPeerLinks)
	handle(mux, rpc.AddPeerLink, a.AddPeerLink)
	handle(mux, rpc.ProbePeerLink, a.ProbePeerLink)
	handle(mux, rpc.RemovePeerLink, a.RemovePeerLink)
	handle(mux, rpc.PeerMCPCall, func(ctx context.Context, in domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error) {
		return a.HandlePeerMCPCall(ctx, authScopeFromContext(ctx), in)
	})
	handle(mux, rpc.ListTerminals, a.ListTerminals)
	handle(mux, rpc.OpenTerminal, a.OpenTerminal)
	handle(mux, rpc.WriteTerminal, func(ctx context.Context, in domain.TerminalWriteInput) (rpc.Empty, error) {
		return rpc.Empty{}, a.WriteTerminal(ctx, in)
	})
	handle(mux, rpc.ResizeTerminal, func(ctx context.Context, in domain.TerminalResizeInput) (rpc.Empty, error) {
		return rpc.Empty{}, a.ResizeTerminal(ctx, in)
	})
	handle(mux, rpc.CloseTerminal, func(ctx context.Context, in domain.TerminalCloseInput) (rpc.Empty, error) {
		return rpc.Empty{}, a.CloseTerminal(ctx, in)
	})
	handle(mux, rpc.ExportThreadHandoff, a.ExportThreadHandoff)
	handle(mux, rpc.ImportThreadHandoff, a.ImportThreadHandoff)
	handle(mux, rpc.TraceSummary, a.TraceSummary)
	handle(mux, rpc.ExportTraces, func(ctx context.Context, in rpc.ExportTracesInput) (app.TraceExportResult, error) {
		return a.ExportTracesOTLP(ctx, in.Query, in.Endpoint)
	})
}

func redactRPCConfig(cfg config.Config) config.Config {
	if len(cfg.MCPServers) == 0 {
		return cfg
	}
	redacted := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
	for name, srv := range cfg.MCPServers {
		redacted[name] = domain.MCPServerConfig{
			Enabled:   srv.Enabled,
			Transport: domain.RedactMCPTransportLiterals(srv.Transport),
		}
	}
	cfg.MCPServers = redacted
	return cfg
}

func redactRPCProject(p domain.Project) domain.Project {
	if len(p.MCPServerOverrides) == 0 {
		return p
	}
	redacted := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides))
	for name, ov := range p.MCPServerOverrides {
		cp := domain.MCPServerProjectOverride{Enabled: ov.Enabled}
		if ov.Transport != nil {
			tr := domain.RedactMCPTransportLiterals(*ov.Transport)
			cp.Transport = &tr
		}
		redacted[name] = cp
	}
	p.MCPServerOverrides = redacted
	return p
}

func redactRPCProjects(projects []domain.Project) []domain.Project {
	if len(projects) == 0 {
		return projects
	}
	out := make([]domain.Project, len(projects))
	for i, p := range projects {
		out[i] = redactRPCProject(p)
	}
	return out
}

func redactRPCMCPServerView(ctx context.Context, view domain.MCPServerView) domain.MCPServerView {
	if authScopeFromContext(ctx) != config.PairingScopeFullAccess {
		view.Transport = domain.RedactMCPTransportLiterals(view.Transport)
		return view
	}
	view.Transport = domain.RedactMCPServerTransport(view.Transport)
	if view.Transport.OAuth != nil && view.Transport.OAuth.ClientSecret != nil {
		secret := domain.RedactMCPVariableLiteral(*view.Transport.OAuth.ClientSecret)
		view.Transport.OAuth.ClientSecret = &secret
	}
	return view
}

func redactRPCMCPServerListResult(ctx context.Context, res domain.MCPServerListResult) domain.MCPServerListResult {
	if len(res.Servers) == 0 {
		return res
	}
	servers := make([]domain.MCPServerView, len(res.Servers))
	for i, srv := range res.Servers {
		servers[i] = redactRPCMCPServerView(ctx, srv)
	}
	res.Servers = servers
	return res
}
