package rpc

import (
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
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usage"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type AnswerWorkflowAskInput struct {
	ID     domain.WorkflowRunID
	Ask    domain.WorkflowAskID
	Answer workflow.AskAnswer
}

const AnswerWorkflowAsk Method[AnswerWorkflowAskInput, domain.WorkflowAsk] = "AnswerWorkflowAsk"

type CancelWorkflowInput struct {
	ID     domain.WorkflowRunID
	Reason string
}

const CancelWorkflow Method[CancelWorkflowInput, domain.WorkflowRun] = "CancelWorkflow"
const ClearIssueTracker Method[domain.Project, domain.Project] = "ClearIssueTracker"
const Config Method[Empty, config.Config] = "Config"
const CreateThread Method[app.CreateThreadInput, domain.ThreadProjection] = "CreateThread"

type DeleteThreadInput struct {
	ID           domain.ThreadID
	Force        bool
	OnlyIfUnused bool
}

const DeleteThread Method[DeleteThreadInput, domain.CommandReceipt] = "DeleteThread"

type DiffCheckpointInput struct {
	ID         domain.ThreadID
	Checkpoint domain.CheckpointID
	Full       bool
	Stat       bool
}

const DiffCheckpoint Method[DiffCheckpointInput, *checkpoint.DiffResult] = "DiffCheckpoint"

type DiffThreadInput struct {
	ID   domain.ThreadID
	Stat bool
}

const DiffThread Method[DiffThreadInput, *checkpoint.DiffResult] = "DiffThread"
const DiscoverAllProviderModels Method[Empty, []app.DiscoveredProviderModels] = "DiscoverAllProviderModels"
const DiscoverProviderModelsFor Method[domain.ProviderInstanceID, Pair[provider.ProbeResult, string]] = "DiscoverProviderModelsFor"
const Doctor Method[bool, app.DoctorReport] = "Doctor"
const PrepareTriage Method[app.TriageBundleInput, app.TriageBundle] = "PrepareTriage"
const InspectHealth Method[Empty, app.DoctorReport] = "InspectHealth"
const SignalProcess Method[service.SignalProcessInput, service.SignalProcessResult] = "SignalProcess"
const EnsureProject Method[string, Pair[domain.Project, bool]] = "EnsureProject"

type FindWorkflowWaitInput struct {
	ID      domain.ProjectID
	Address workflow.SignalAddress
}

const FindWorkflowWait Method[FindWorkflowWaitInput, workflow.OpenWait] = "FindWorkflowWait"
const ForkThread Method[app.ForkInput, orchestrator.ForkThreadResult] = "ForkThread"
const GetThread Method[domain.ThreadID, Pair[domain.ThreadProjection, bool]] = "GetThread"
const InstallACPRegistryAgent Method[string, provider.ProbeResult] = "InstallACPRegistryAgent"
const PrepareProviderLogin Method[domain.ProviderInstanceID, provider.LoginPlan] = "PrepareProviderLogin"
const AuthenticateProvider Method[app.AuthenticateProviderInput, app.AuthenticateProviderResult] = "AuthenticateProvider"
const SetProviderSecretEnv Method[app.SetProviderSecretEnvInput, provider.ProbeResult] = "SetProviderSecretEnv"
const LogoutProvider Method[domain.ProviderInstanceID, provider.LogoutResult] = "LogoutProvider"
const ListACPRegistryAgents Method[Empty, []tui.ACPRegistryAgent] = "ListACPRegistryAgents"
const ListNativeSessions Method[app.ListNativeSessionsInput, []provider.NativeSessionInfo] = "ListNativeSessions"
const ImportNativeSession Method[app.ImportNativeSessionInput, domain.ThreadProjection] = "ImportNativeSession"
const ImportPortableSession Method[app.ImportPortableSessionInput, domain.ThreadProjection] = "ImportPortableSession"
const ListFavoriteModels Method[Empty, []domain.ModelRef] = "ListFavoriteModels"
const ListProjects Method[Empty, []domain.Project] = "ListProjects"
const ListThreads Method[app.ThreadFilter, []domain.ThreadShell] = "ListThreads"

type ListWorkflowRunsInput struct {
	ProjectID domain.ProjectID
	Status    domain.WorkflowRunStatus
}

const ListWorkflowRuns Method[ListWorkflowRunsInput, []domain.WorkflowRun] = "ListWorkflowRuns"
const LoadSnapshot Method[Empty, domain.ShellSnapshot] = "LoadSnapshot"

type MergeBackThreadInput struct {
	ID    domain.ThreadID
	RunID *domain.RunID
}

const MergeBackThread Method[MergeBackThreadInput, orchestrator.MergeBackResult] = "MergeBackThread"

type MoveThreadInput struct {
	ThreadID  domain.ThreadID
	Direction domain.ThreadMoveDirection
}

const MoveThread Method[MoveThreadInput, Empty] = "MoveThread"
const OpenWorkflowAsks Method[domain.WorkflowRunID, []domain.WorkflowAsk] = "OpenWorkflowAsks"
const ProbeProvider Method[domain.ProviderInstanceID, provider.ProbeResult] = "ProbeProvider"
const ProviderCatalog Method[Empty, []provider.ProbeResult] = "ProviderCatalog"
const ProbeProviders Method[Empty, []provider.ProbeResult] = "ProbeProviders"

type ProviderActiveTurnsInput struct {
	InstanceID domain.ProviderInstanceID `json:"instanceId,omitempty"`
	Driver     domain.ProviderDriverKind `json:"driver,omitempty"`
}

const ProviderHasActiveTurns Method[ProviderActiveTurnsInput, bool] = "ProviderHasActiveTurns"
const RegenerateThreadTitle Method[domain.ThreadID, domain.ThreadProjection] = "RegenerateThreadTitle"

type RegisterProjectInput struct {
	Path    string
	Title   string
	Options *app.ProjectConfigPatch `json:"options,omitempty"`
}

const RegisterProject Method[RegisterProjectInput, Pair[domain.Project, bool]] = "RegisterProject"

type ConfigureProjectInput struct {
	ProjectID domain.ProjectID
	Patch     app.ProjectConfigPatch
}

const ConfigureProject Method[ConfigureProjectInput, domain.Project] = "ConfigureProject"
const RemoveProject Method[domain.Project, Empty] = "RemoveProject"
const ResolveProject Method[string, domain.Project] = "ResolveProject"
const ResumeWorkflow Method[domain.WorkflowRunID, domain.WorkflowRun] = "ResumeWorkflow"

type RollbackCheckpointInput struct {
	ID                  domain.ThreadID
	Scope               domain.CheckpointScopeID
	Checkpoint          domain.CheckpointID
	Restore             bool
	RestoreConversation *bool
	Force               bool
}

func (in RollbackCheckpointInput) ShouldRestoreConversation() bool {
	return in.RestoreConversation == nil || *in.RestoreConversation
}

const RollbackCheckpoint Method[RollbackCheckpointInput, domain.CommandReceipt] = "RollbackCheckpoint"

type RedoCheckpointInput struct {
	ID    domain.ThreadID
	Force bool
}

const RedoCheckpoint Method[RedoCheckpointInput, domain.CommandReceipt] = "RedoCheckpoint"
const SendPrompt Method[app.MessageInput, orchestrator.SendMessageResult] = "SendPrompt"

type SetFavoriteModelInput struct {
	Ref      domain.ModelRef
	Favorite bool
}

const SetFavoriteModel Method[SetFavoriteModelInput, []domain.ModelRef] = "SetFavoriteModel"

const ListPermissionRules Method[domain.ProjectID, []domain.ResolvedPermissionRule] = "ListPermissionRules"

type MutatePermissionRuleInput struct {
	ProjectID domain.ProjectID
	Tier      domain.PermissionRuleTier
	Rule      domain.PermissionRule
}

const AddPermissionRule Method[MutatePermissionRuleInput, []domain.ResolvedPermissionRule] = "AddPermissionRule"
const RemovePermissionRule Method[MutatePermissionRuleInput, []domain.ResolvedPermissionRule] = "RemovePermissionRule"

type SetIssueTrackerInput struct {
	Project domain.Project
	Tracker domain.IssueTracker
	Token   string
}

const SetIssueTracker Method[SetIssueTrackerInput, domain.Project] = "SetIssueTracker"

type RemoveIssueTrackerInput struct {
	Project domain.Project
	Target  app.RemoveIssueTrackerInput
}

const RemoveIssueTracker Method[RemoveIssueTrackerInput, domain.Project] = "RemoveIssueTracker"

type SignalWorkflowInput struct {
	Wait  workflow.OpenWait
	Value json.RawMessage
}

const SignalWorkflow Method[SignalWorkflowInput, domain.WorkflowRun] = "SignalWorkflow"

type SendWorkflowSignalInput struct {
	ProjectID domain.ProjectID
	Address   workflow.SignalAddress
	Value     json.RawMessage
}

const SendWorkflowSignal Method[SendWorkflowSignalInput, workflow.SignalResult] = "SendWorkflowSignal"

type StartWorkflowInput struct {
	Labels    workflow.Labels
	ProjectID domain.ProjectID
	Name      string
	Inputs    map[string]any
	DedupeKey string
}

const StartWorkflow Method[StartWorkflowInput, domain.WorkflowRun] = "StartWorkflow"
const Submit Method[Command, domain.CommandReceipt] = "Submit"

type SwitchProviderInput struct {
	ID       domain.ThreadID
	Explicit domain.ModelSelection
}

const SwitchProvider Method[SwitchProviderInput, Pair[orchestrator.SwitchProviderResult, domain.ModelSelection]] = "SwitchProvider"
const WaitEffects Method[domain.CommandID, Empty] = "WaitEffects"

type WaitForSentMessageInput struct {
	ThreadID  domain.ThreadID
	MessageID domain.MessageID
}

const WaitForSentMessage Method[WaitForSentMessageInput, Pair[domain.Run, domain.ThreadProjection]] = "WaitForSentMessage"
const WaitThread Method[domain.ThreadID, Empty] = "WaitThread"

type WithdrawWorkflowAskInput struct {
	Wait   workflow.OpenWait
	Reason string
}

const WithdrawWorkflowAsk Method[WithdrawWorkflowAskInput, domain.WorkflowRun] = "WithdrawWorkflowAsk"
const WorkflowRun Method[domain.WorkflowRunID, Pair[workflow.RunDetail, bool]] = "WorkflowRun"
const UIAddProject Method[string, domain.Project] = "UIAddProject"
const UIGetThread Method[domain.ThreadID, domain.ThreadProjection] = "UIGetThread"
const UICreateThread Method[tui.CreateThreadInput, domain.ThreadProjection] = "UICreateThread"
const UIForkThread Method[tui.ForkThreadInput, domain.ThreadProjection] = "UIForkThread"
const UIMergeBackThread Method[domain.ThreadID, domain.ThreadProjection] = "UIMergeBackThread"

type UISwitchProviderInput struct {
	ThreadID  domain.ThreadID
	Selection domain.ModelSelection
}

const UISwitchProvider Method[UISwitchProviderInput, Empty] = "UISwitchProvider"
const UISendMessage Method[tui.SendMessageInput, Empty] = "UISendMessage"
const UIRespondRuntimeRequest Method[tui.RespondRuntimeRequestInput, Empty] = "UIRespondRuntimeRequest"
const UIEditQueuedRun Method[tui.EditQueuedRunInput, domain.ThreadProjection] = "UIEditQueuedRun"
const UIWriteTempSecret Method[string, string] = "UIWriteTempSecret"
const UIDeleteTempSecret Method[string, Empty] = "UIDeleteTempSecret"
const UIDispatch Method[Command, domain.ThreadProjection] = "UIDispatch"

type UIDiffCheckpointInput struct {
	ThreadID         domain.ThreadID
	CheckpointID     domain.CheckpointID
	IgnoreWhitespace bool
}

type UIDiffThreadInput struct {
	ThreadID         domain.ThreadID
	IgnoreWhitespace bool
}

const UIDiffCheckpoint Method[UIDiffCheckpointInput, *checkpoint.DiffResult] = "UIDiffCheckpoint"
const UIDiffThread Method[UIDiffThreadInput, *checkpoint.DiffResult] = "UIDiffThread"
const UIRollbackCheckpoint Method[tui.RollbackCheckpointInput, Empty] = "UIRollbackCheckpoint"
const UIRedoCheckpoint Method[tui.RedoCheckpointInput, Empty] = "UIRedoCheckpoint"
const UIListProviders Method[Empty, []provider.ProbeResult] = "UIListProviders"
const UIDiscoverProviderModels Method[Empty, map[domain.ProviderInstanceID]provider.ProbeResult] = "UIDiscoverProviderModels"
const UIListWorkflows Method[domain.ProjectID, []tui.WorkflowOverview] = "UIListWorkflows"
const UIListWorkflowDefs Method[domain.ProjectID, []tui.WorkflowDefinition] = "UIListWorkflowDefs"

type UIStartWorkflowInput struct {
	ProjectID domain.ProjectID
	Name      string
	Inputs    map[string]any
}

const UIStartWorkflow Method[UIStartWorkflowInput, tui.WorkflowOverview] = "UIStartWorkflow"

type UICancelWorkflowInput struct {
	RunID  domain.WorkflowRunID
	Reason string
}

const UICancelWorkflow Method[UICancelWorkflowInput, Empty] = "UICancelWorkflow"
const UIAnswerWorkflowAsk Method[tui.AnswerWorkflowAskInput, Empty] = "UIAnswerWorkflowAsk"
const UIResumeWorkflow Method[domain.WorkflowRunID, Empty] = "UIResumeWorkflow"

type ConfigEditSnapshot struct {
	Data string
	Hash string
}

type SaveConfigInput struct {
	Data         string
	ExpectedHash string
	CreateOnly   bool `json:",omitempty"`
}

type SaveConfigResult struct {
	RestartRequired bool `json:"restartRequired,omitempty"`
}

const ConfigForEdit Method[Empty, ConfigEditSnapshot] = "ConfigForEdit"
const SaveConfig Method[SaveConfigInput, SaveConfigResult] = "SaveConfig"

const ChangeInbox Method[domain.ThreadInboxInput, domain.CommandReceipt] = "ChangeInbox"

const Search Method[orchestrator.SearchInput, orchestrator.SearchPage] = "Search"

const Suggest Method[prompt.Suggestions, []prompt.Choice] = "Suggest"

const SlashCommands Method[domain.WorkspaceTarget, prompt.SlashCommandCatalog] = "SlashCommands"

const PullRequest Method[forge.PRRequest, forge.PRResult] = "PullRequest"

const RunStackedGitAction Method[forge.StackedGitRequest, forge.StackedGitResult] = "RunStackedGitAction"

const CheckoutPullRequest Method[forge.PRCheckoutRequest, forge.PRCheckoutResult] = "CheckoutPullRequest"

const GenerateCopy Method[app.CopyRequest, app.CopyResult] = "GenerateCopy"

const Issue Method[forge.IssueRequest, forge.IssueResult] = "Issue"

const Schedule Method[scheduler.Request, scheduler.Result] = "Schedule"

const WorkflowStore Method[workflow.StoreRequest, []workflow.Entry] = "WorkflowStore"

const WorkflowHooks Method[workflow.HookRequest, []workflow.Hook] = "WorkflowHooks"

const ShowProject Method[domain.ProjectID, app.ProjectShowResult] = "ShowProject"
const RelocateProject Method[orchestrator.RelocateProjectInput, app.ProjectShowResult] = "RelocateProject"
const UpdateProjectSettings Method[app.ProjectSettingsUpdate, app.ProjectShowResult] = "UpdateProjectSettings"

type TrustProjectRepoScriptsInput struct {
	ProjectID domain.ProjectID
	Revoke    bool
}

const TrustProjectRepoScripts Method[TrustProjectRepoScriptsInput, app.ProjectTrustResult] = "TrustProjectRepoScripts"

type AddProjectScriptInput struct {
	ProjectID domain.ProjectID
	Script    domain.ProjectScript
	Replace   bool
}

const AddProjectScript Method[AddProjectScriptInput, app.ProjectScriptAddResult] = "AddProjectScript"

type RemoveProjectScriptInput struct {
	ProjectID domain.ProjectID
	Name      string
}

const RemoveProjectScript Method[RemoveProjectScriptInput, app.ProjectScriptRemoveResult] = "RemoveProjectScript"

const UsageLimits Method[domain.ProviderInstanceID, []domain.RateLimitSnapshot] = "UsageLimits"

const UsageReport Method[usage.Query, usage.Report] = "UsageReport"

const ExternalMCPURL Method[Empty, string] = "ExternalMCPURL"

type CreateExternalMCPTokenInput struct {
	Label string
	Scope domain.ExternalMCPScope
	TTL   time.Duration
}

const CreateExternalMCPToken Method[CreateExternalMCPTokenInput, domain.ExternalMCPTokenCreateResult] = "CreateExternalMCPToken"
const ListExternalMCPTokens Method[bool, []domain.ExternalMCPToken] = "ListExternalMCPTokens"
const RevokeExternalMCPToken Method[domain.ExternalMCPTokenID, bool] = "RevokeExternalMCPToken"

const ListMCPServers Method[domain.MCPServerTarget, domain.MCPServerListResult] = "ListMCPServers"
const GetMCPServer Method[domain.MCPServerGetInput, domain.MCPServerView] = "GetMCPServer"
const UpsertMCPServer Method[domain.MCPServerUpsertInput, domain.MCPServerView] = "UpsertMCPServer"
const ToggleMCPServer Method[domain.MCPServerToggleInput, domain.MCPServerView] = "ToggleMCPServer"
const RemoveMCPServer Method[domain.MCPServerRemoveInput, bool] = "RemoveMCPServer"
const TestMCPServer Method[domain.MCPServerTestInput, domain.MCPHealthStatus] = "TestMCPServer"
const StartMCPOAuth Method[domain.MCPOAuthStartInput, domain.MCPOAuthStartResult] = "StartMCPOAuth"
const CompleteMCPOAuth Method[domain.MCPOAuthCompleteInput, domain.MCPOAuthStatus] = "CompleteMCPOAuth"
const CancelMCPOAuth Method[domain.MCPOAuthCancelInput, bool] = "CancelMCPOAuth"
const LogoutMCPOAuth Method[domain.MCPOAuthLogoutInput, domain.MCPOAuthStatus] = "LogoutMCPOAuth"
const GetMCPOAuthStatus Method[domain.MCPOAuthStatusInput, domain.MCPOAuthStatus] = "GetMCPOAuthStatus"

type ProjectToolApprovalFilterInput struct {
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
}

type RevokeProjectToolApprovalInput struct {
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
	ToolName           string
}

type RevokeSessionToolApprovalInput struct {
	SessionID domain.ProviderSessionID
	ToolName  string
}

const ListProjectToolApprovals Method[ProjectToolApprovalFilterInput, []domain.ProjectToolApproval] = "ListProjectToolApprovals"
const ListSessionToolApprovals Method[ProjectToolApprovalFilterInput, []domain.SessionToolApproval] = "ListSessionToolApprovals"
const RevokeProjectToolApproval Method[RevokeProjectToolApprovalInput, bool] = "RevokeProjectToolApproval"
const RevokeSessionToolApproval Method[RevokeSessionToolApprovalInput, bool] = "RevokeSessionToolApproval"
const ResetProjectToolApprovals Method[ProjectToolApprovalFilterInput, int64] = "ResetProjectToolApprovals"
const PeerInfo Method[Empty, app.PeerInfo] = "PeerInfo"

const CreatePairingToken Method[app.CreatePairingTokenInput, app.CreatedPairingToken] = "CreatePairingToken"

const ListPairingTokens Method[Empty, []config.PairingToken] = "ListPairingTokens"

const RevokePairingToken Method[string, bool] = "RevokePairingToken"
const RevokeCurrentPairingToken Method[Empty, bool] = "RevokeCurrentPairingToken"
const ListPeerLinks Method[bool, []domain.PeerLink] = "ListPeerLinks"
const AddPeerLink Method[domain.PeerLinkAddInput, domain.PeerLink] = "AddPeerLink"
const ProbePeerLink Method[string, domain.PeerLink] = "ProbePeerLink"
const RemovePeerLink Method[string, domain.PeerLinkRemoveResult] = "RemovePeerLink"
const PeerMCPCall Method[domain.PeerMCPCallInput, domain.PeerMCPCallResult] = "PeerMCPCall"

const ListTerminals Method[domain.ThreadID, []domain.TerminalSession] = "ListTerminals"
const OpenTerminal Method[domain.TerminalOpenInput, domain.TerminalSnapshot] = "OpenTerminal"
const WriteTerminal Method[domain.TerminalWriteInput, Empty] = "WriteTerminal"
const ResizeTerminal Method[domain.TerminalResizeInput, Empty] = "ResizeTerminal"
const CloseTerminal Method[domain.TerminalCloseInput, Empty] = "CloseTerminal"

const ExportThreadHandoff Method[domain.ThreadID, app.ThreadHandoffBundle] = "ExportThreadHandoff"

const ImportThreadHandoff Method[app.ImportThreadHandoffInput, domain.ThreadProjection] = "ImportThreadHandoff"

const TraceSummary Method[app.TraceSummaryInput, app.TraceSummary] = "TraceSummary"

type ExportTracesInput struct {
	Query    app.TraceSummaryInput
	Endpoint string `json:",omitempty"`
}

const ExportTraces Method[ExportTracesInput, app.TraceExportResult] = "ExportTraces"
