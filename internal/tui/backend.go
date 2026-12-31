package tui

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/usage"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type EventType string

const (
	EventThreadUpdated    EventType = "thread.updated"
	EventThreadDeleted    EventType = "thread.deleted"
	EventShellUpdated     EventType = "shell.updated"
	EventWorkflowUpdated  EventType = "workflow.updated"
	EventVCSUpdated       EventType = "vcs.updated"
	EventTerminalUpdated  EventType = "terminal.updated"
	EventNotice           EventType = "notice"
	EventResync           EventType = "resync"
	EventConnectionStatus EventType = "connection.status"
)

type ConnectionState string

const (
	ConnectionConnected    ConnectionState = "connected"
	ConnectionReconnecting ConnectionState = "reconnecting"
	ConnectionDisconnected ConnectionState = "disconnected"
	ConnectionIncompatible ConnectionState = "incompatible"
)

var ErrIncompatibleProtocol = errors.New("incompatible xocode server protocol")

type WorkflowOverview struct {
	Run   domain.WorkflowRun
	Steps []domain.WorkflowStep
	Asks  []domain.WorkflowAsk
}

type WorkflowInputSpec struct {
	Name        string
	Description string
	Required    bool
	Default     string
}

type WorkflowDefinition struct {
	Name        string
	Version     int
	Description string
	SourcePath  string
	StepCount   int
	Inputs      []WorkflowInputSpec
}

type Event struct {
	Metadata        *domain.AppThread `json:",omitempty"`
	Type            EventType
	ConnectionState ConnectionState `json:",omitempty"`
	DurableSequence int64
	ThreadID        domain.ThreadID
	Projection      *domain.ThreadProjection       `json:",omitempty"`
	Shell           *domain.ThreadShell            `json:",omitempty"`
	Workflow        *WorkflowOverview              `json:",omitempty"`
	Workdir         string                         `json:",omitempty"`
	GitStatus       *checkpoint.WorkspaceGitStatus `json:",omitempty"`
	Terminal        *domain.TerminalEvent          `json:",omitempty"`
	VCSSyncError    string                         `json:",omitempty"`
	DomainEvents    []domain.DomainEvent           `json:",omitempty"`
	Message         string                         `json:",omitempty"`
	Err             error                          `json:",omitempty"`
}

type CreateThreadInput struct {
	Scratch         bool
	ProjectID       domain.ProjectID
	Title           string
	GenerateTitle   bool
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	UseWorktree     bool
	WorktreeSet     bool
	Branch          string
	BaseRef         string
	AdditionalDirs  []string
	InitialMessage  string
	AttachmentPaths []string
}

type SendMessageInput struct {
	FreshContext    bool
	ThreadID        domain.ThreadID
	Text            string
	AttachmentPaths []string
	DispatchMode    domain.DispatchModeType
}

type RespondRuntimeRequestInput struct {
	ThreadID              domain.ThreadID
	RequestID             domain.RuntimeRequestID
	Decision              *domain.ApprovalDecision
	Feedback              string
	Answers               domain.UserInputAnswers
	AnswerAttachmentPaths map[string][]string
}

type ForkThreadInput struct {
	SourceThreadID domain.ThreadID
	SourcePoint    domain.ThreadForkSourcePoint
	Title          string
	SideChat       bool
	Group          *domain.ThreadGroup
	ModelSelection *domain.ModelSelection
}

type ImportPortableSessionInput struct {
	Project      string
	SourceFormat export.SourceFormat
	Payload      []byte
	Force        bool
}

type RollbackCheckpointInput struct {
	ThreadID            domain.ThreadID
	ScopeID             domain.CheckpointScopeID
	CheckpointID        domain.CheckpointID
	RestoreFiles        bool
	RestoreConversation *bool
	Force               bool
}

func (in RollbackCheckpointInput) ShouldRestoreConversation() bool {
	return in.RestoreConversation == nil || *in.RestoreConversation
}

type RedoCheckpointInput struct {
	ThreadID domain.ThreadID
	Force    bool
}

type AnswerWorkflowAskInput struct {
	RunID  domain.WorkflowRunID
	AskID  domain.WorkflowAskID
	Choice string
	Reason string
}

type EditQueuedRunInput struct {
	AttachmentEdit  *domain.QueueAttachmentEdit
	ThreadID        domain.ThreadID
	RunID           domain.RunID
	Text            string
	ModelSelection  *domain.ModelSelection
	AttachmentPaths []string
}

type WorkspaceGit interface {
	InspectWorkspaceGit(ctx context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error)
	UncommittedDiff(ctx context.Context, workdir string, ignoreWhitespace bool) (checkpoint.DiffResult, error)
	BranchDiff(ctx context.Context, workdir, baseRef string, ignoreWhitespace bool) (checkpoint.DiffResult, error)
	RecentCommits(ctx context.Context, workdir string, limit int) ([]checkpoint.GitCommitSummary, error)
	CommitDiff(ctx context.Context, workdir, sha string, ignoreWhitespace bool) (checkpoint.DiffResult, error)
	ReadDiffFileContents(ctx context.Context, workdir, ref, path string) (checkpoint.DiffFileContents, error)
}

type checkpointGit struct{}

func (checkpointGit) InspectWorkspaceGit(ctx context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error) {
	return checkpoint.InspectWorkspaceGit(ctx, workdir)
}

func (checkpointGit) UncommittedDiff(ctx context.Context, workdir string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	return checkpoint.UncommittedDiff(ctx, workdir, checkpoint.WithIgnoreWhitespace(ignoreWhitespace))
}

func (checkpointGit) BranchDiff(ctx context.Context, workdir, baseRef string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	return checkpoint.BranchDiff(ctx, workdir, baseRef, checkpoint.WithIgnoreWhitespace(ignoreWhitespace))
}

func (checkpointGit) RecentCommits(ctx context.Context, workdir string, limit int) ([]checkpoint.GitCommitSummary, error) {
	return checkpoint.RecentCommits(ctx, workdir, limit)
}

func (checkpointGit) CommitDiff(ctx context.Context, workdir, sha string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	return checkpoint.CommitDiff(ctx, workdir, sha, checkpoint.WithIgnoreWhitespace(ignoreWhitespace))
}

func (checkpointGit) ReadDiffFileContents(ctx context.Context, workdir, ref, path string) (checkpoint.DiffFileContents, error) {
	return checkpoint.ReadDiffFileContents(ctx, workdir, ref, path)
}

type WorkspaceOperations interface {
	WithdrawWorkflowAsk(ctx context.Context, wait workflow.OpenWait, reason string) (domain.WorkflowRun, error)
	SignalWorkflow(ctx context.Context, wait workflow.OpenWait, value json.RawMessage) (domain.WorkflowRun, error)
	FindWorkflowWait(ctx context.Context, id domain.ProjectID, address workflow.SignalAddress) (workflow.OpenWait, error)
	WorkflowHooks(ctx context.Context, in workflow.HookRequest) ([]workflow.Hook, error)
	WorkflowStore(ctx context.Context, in workflow.StoreRequest) ([]workflow.Entry, error)
	Schedule(ctx context.Context, in scheduler.Request) (scheduler.Result, error)
	Issue(ctx context.Context, in forge.IssueRequest) (forge.IssueResult, error)
	PullRequest(ctx context.Context, in forge.PRRequest) (forge.PRResult, error)
	RunStackedGitAction(ctx context.Context, in forge.StackedGitRequest) (forge.StackedGitResult, error)
	CheckoutPullRequest(ctx context.Context, in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error)
	Suggest(ctx context.Context, in prompt.Suggestions) ([]prompt.Choice, error)
	SlashCommands(ctx context.Context, target domain.WorkspaceTarget) (prompt.SlashCommandCatalog, error)
	Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error)
	ChangeInbox(ctx context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error)
	UsageLimits(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error)
	UsageReport(ctx context.Context, query usage.Query) (usage.Report, error)
	ListMCPServers(ctx context.Context, target domain.MCPServerTarget) (domain.MCPServerListResult, error)
	GetMCPServer(ctx context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error)
	ToggleMCPServer(ctx context.Context, in domain.MCPServerToggleInput) (domain.MCPServerView, error)
	TestMCPServer(ctx context.Context, in domain.MCPServerTestInput) (domain.MCPHealthStatus, error)
	StartMCPOAuth(ctx context.Context, in domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error)
	CompleteMCPOAuth(ctx context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error)
	CancelMCPOAuth(ctx context.Context, in domain.MCPOAuthCancelInput) (bool, error)
	LogoutMCPOAuth(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error)
	GetMCPOAuthStatus(ctx context.Context, in domain.MCPOAuthStatusInput) (domain.MCPOAuthStatus, error)
}

type ACPRegistryAgent struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Version          string           `json:"version"`
	InstalledVersion string           `json:"installedVersion,omitempty"`
	UpdateAvailable  bool             `json:"updateAvailable,omitempty"`
	Description      string           `json:"description,omitempty"`
	InstallsAs       acpregistry.Kind `json:"installsAs,omitempty"`
	Configured       bool             `json:"configured"`
}

type OrphanCheckpointRef struct {
	ProjectID domain.ProjectID `json:"projectId"`
	RepoRoot  string           `json:"repoRoot"`
	ThreadID  string           `json:"threadId"`
	Ref       string           `json:"ref"`
}

type DoctorGitStatus struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	Error     string `json:"error,omitempty"`
}

type DoctorProviderSummary struct {
	InstanceID         domain.ProviderInstanceID    `json:"instanceId"`
	Driver             domain.ProviderDriverKind    `json:"driver"`
	DisplayName        string                       `json:"displayName"`
	Enabled            bool                         `json:"enabled"`
	Installed          bool                         `json:"installed"`
	Available          bool                         `json:"available"`
	Version            string                       `json:"version,omitempty"`
	Compatibility      provider.CompatibilityStatus `json:"compatibility,omitempty"`
	PolicyDetail       string                       `json:"policyDetail,omitempty"`
	Remediation        string                       `json:"remediation,omitempty"`
	PackageManagerHint string                       `json:"packageManagerHint,omitempty"`
	ExecutablePath     string                       `json:"executablePath,omitempty"`
	Error              string                       `json:"error,omitempty"`
}

type DoctorFixSummary struct {
	Applied                 bool  `json:"applied"`
	Vacuumed                bool  `json:"vacuumed"`
	PagesReclaimed          int64 `json:"pagesReclaimed,omitempty"`
	DeferredByWAL           bool  `json:"deferredByWal,omitempty"`
	OfflineCompactionNeeded bool  `json:"offlineCompactionNeeded,omitempty"`
	PrunedOutboxRows        int64 `json:"prunedOutboxRows"`
	PrunedCheckpointRefs    int   `json:"prunedCheckpointRefs"`
	PrunedWorktreeRepos     int   `json:"prunedWorktreeRepos"`
	PrunedAttachments       int   `json:"prunedAttachments,omitempty"`
	CleanedOrphanWorktrees  int   `json:"cleanedOrphanWorktrees,omitempty"`
	SkippedOrphanWorktrees  int   `json:"skippedOrphanWorktrees,omitempty"`
}

type TriageBundle struct {
	Dir          string `json:"dir"`
	PlaybookPath string `json:"playbookPath"`
	ContextPath  string `json:"contextPath"`
	SummaryPath  string `json:"summaryPath"`
	PromptPath   string `json:"promptPath"`
	Prompt       string `json:"prompt"`
	Offline      bool   `json:"offline,omitempty"`
}

type OfflineTriageBuilder func(ctx context.Context, homeDir string, startupErr error) (TriageBundle, error)

type DoctorResourceWarning struct {
	Resource string `json:"resource"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

type DoctorHostHealth struct {
	SampledAt            time.Time               `json:"sampledAt"`
	CPUCores             int                     `json:"cpuCores"`
	CPULoad1m            float64                 `json:"cpuLoad1m,omitempty"`
	MemoryTotalBytes     uint64                  `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes uint64                  `json:"memoryAvailableBytes,omitempty"`
	MemoryUsedPercent    float64                 `json:"memoryUsedPercent,omitempty"`
	DiskTotalBytes       uint64                  `json:"diskTotalBytes,omitempty"`
	DiskAvailableBytes   uint64                  `json:"diskAvailableBytes,omitempty"`
	DiskUsedPercent      float64                 `json:"diskUsedPercent,omitempty"`
	Warnings             []DoctorResourceWarning `json:"warnings,omitempty"`
}

type DoctorPruneSummary struct {
	RanAt            time.Time `json:"ranAt"`
	PrunedOutboxRows int64     `json:"prunedOutboxRows"`
	PrunedThreads    int       `json:"prunedThreads"`
	PrunedToolItems  int       `json:"prunedToolItems"`
	PrunedEvents     int       `json:"prunedEvents"`
	BytesSaved       int64     `json:"bytesSaved"`
	AutoVacuum       string    `json:"autoVacuum,omitempty"`
	FreelistBytes    int64     `json:"freelistBytes,omitempty"`
	WALSizeBytes     int64     `json:"walSizeBytes,omitempty"`
	PagesReclaimed   int64     `json:"pagesReclaimed,omitempty"`
	DeferredByWAL    bool      `json:"deferredByWal,omitempty"`
}

type DoctorTailscaleServeStatus struct {
	Enabled       bool      `json:"enabled"`
	Status        string    `json:"status,omitempty"`
	PublicURL     string    `json:"publicUrl,omitempty"`
	ServePort     int       `json:"servePort,omitempty"`
	RouteHolder   string    `json:"routeHolder,omitempty"`
	LastCheckAt   time.Time `json:"lastCheckAt,omitzero"`
	LastHealthyAt time.Time `json:"lastHealthyAt,omitzero"`
	LastError     string    `json:"lastError,omitempty"`
	LastErrorCode string    `json:"lastErrorCode,omitempty"`
}

type DoctorOrphanWorktree struct {
	Path    string `json:"path"`
	Cleaned bool   `json:"cleaned"`
	Reason  string `json:"reason,omitempty"`
}

type DoctorWorktreeCleanupSummary struct {
	RanAt          time.Time              `json:"ranAt,omitempty"`
	Evaluated      int                    `json:"evaluated"`
	Enqueued       int                    `json:"enqueued"`
	PrunedRepos    int                    `json:"prunedRepos"`
	OrphansFound   int                    `json:"orphansFound,omitempty"`
	OrphansCleaned int                    `json:"orphansCleaned,omitempty"`
	Orphans        []DoctorOrphanWorktree `json:"orphans,omitempty"`
}

type DoctorVCSRepoHealth struct {
	RepoRoot           string    `json:"repoRoot"`
	Workdirs           []string  `json:"workdirs,omitempty"`
	LastFetchAttemptAt time.Time `json:"lastFetchAttemptAt,omitzero"`
	LastFetchSuccessAt time.Time `json:"lastFetchSuccessAt,omitzero"`
	FailureStreak      int       `json:"failureStreak"`
	LastFetchError     string    `json:"lastFetchError,omitempty"`
	LastAutoPullAt     time.Time `json:"lastAutoPullAt,omitzero"`
	LastAutoPullError  string    `json:"lastAutoPullError,omitempty"`
	LastAutoPullSkip   string    `json:"lastAutoPullSkip,omitempty"`
}

type DoctorVCSStatus struct {
	FetchIntervalSeconds int                   `json:"fetchIntervalSeconds"`
	Enabled              bool                  `json:"enabled"`
	WatchedWorkspaces    int                   `json:"watchedWorkspaces"`
	TrackedRepos         int                   `json:"trackedRepos"`
	FailingRepos         int                   `json:"failingRepos"`
	Repos                []DoctorVCSRepoHealth `json:"repos"`
}

type DoctorReport struct {
	HomeDir                 string                        `json:"homeDir"`
	ConfigPath              string                        `json:"configPath"`
	DBPath                  string                        `json:"dbPath"`
	DBSizeBytes             int64                         `json:"dbSizeBytes"`
	AutoVacuum              string                        `json:"autoVacuum,omitempty"`
	FreelistBytes           int64                         `json:"freelistBytes,omitempty"`
	WALSizeBytes            int64                         `json:"walSizeBytes,omitempty"`
	OfflineCompactionNeeded bool                          `json:"offlineCompactionNeeded,omitempty"`
	IntegrityCheck          string                        `json:"integrityCheck"`
	Healthy                 bool                          `json:"healthy"`
	HealthIssues            []string                      `json:"healthIssues,omitempty"`
	Git                     DoctorGitStatus               `json:"git"`
	TailscaleServe          *DoctorTailscaleServeStatus   `json:"tailscaleServe,omitempty"`
	VCS                     DoctorVCSStatus               `json:"vcs"`
	Providers               []DoctorProviderSummary       `json:"providers"`
	ProjectCount            int                           `json:"projectCount"`
	ThreadCount             int                           `json:"threadCount"`
	ArchivedThreadCount     int                           `json:"archivedThreadCount"`
	DeletedThreadCount      int                           `json:"deletedThreadCount"`
	EventCount              int64                         `json:"eventCount"`
	ReceiptCount            int64                         `json:"receiptCount"`
	OutboxCounts            map[string]int64              `json:"outboxCounts"`
	WorkflowRunCount        int64                         `json:"workflowRunCount"`
	PendingWorkflowAsks     int64                         `json:"pendingWorkflowAsks"`
	OrphanCheckpointRefs    []OrphanCheckpointRef         `json:"orphanCheckpointRefs"`
	OrphanAttachments       []string                      `json:"orphanAttachments,omitempty"`
	Host                    DoctorHostHealth              `json:"host"`
	Processes               service.ProcessDiagnostics    `json:"processes"`
	LastPrune               *DoctorPruneSummary           `json:"lastPrune,omitempty"`
	LastWorktreeCleanup     *DoctorWorktreeCleanupSummary `json:"lastWorktreeCleanup,omitempty"`
	Fix                     DoctorFixSummary              `json:"fix"`
}

type WorkspaceHealthStatus string

const (
	WorkspaceHealthUnknown   WorkspaceHealthStatus = ""
	WorkspaceHealthReachable WorkspaceHealthStatus = "reachable"
	WorkspaceHealthMissing   WorkspaceHealthStatus = "missing"
)

type ProjectShowResult struct {
	Project              domain.Project
	Settings             config.ResolvedProjectSettings
	WorkspaceHealth      WorkspaceHealthStatus
	MissingWorkspacePath string
	WorkspaceHealthError string
}

type Backend interface {
	WorkspaceOperations
	LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error)
	AddProject(ctx context.Context, path string) (domain.Project, error)
	ShowProject(ctx context.Context, projectID domain.ProjectID) (ProjectShowResult, error)
	RelocateProject(ctx context.Context, input orchestrator.RelocateProjectInput) (ProjectShowResult, error)
	GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)
	CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error)
	MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error
	ForkThread(ctx context.Context, input ForkThreadInput) (domain.ThreadProjection, error)
	ImportPortableSession(ctx context.Context, input ImportPortableSessionInput) (domain.ThreadProjection, error)
	MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error)
	SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error
	SendMessage(ctx context.Context, input SendMessageInput) error
	RespondRuntimeRequest(ctx context.Context, input RespondRuntimeRequestInput) error
	EditQueuedRun(ctx context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error)
	WriteTempSecret(ctx context.Context, value string) (string, error)
	DeleteTempSecret(ctx context.Context, path string) error
	Dispatch(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error)
	RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)

	DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID, ignoreWhitespace bool) (*checkpoint.DiffResult, error)
	DiffThread(ctx context.Context, threadID domain.ThreadID, ignoreWhitespace bool) (*checkpoint.DiffResult, error)
	RollbackCheckpoint(ctx context.Context, input RollbackCheckpointInput) error
	RedoCheckpoint(ctx context.Context, input RedoCheckpointInput) error

	ListProviders(ctx context.Context) ([]provider.ProbeResult, error)
	ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error)
	DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult
	DefaultConfig() config.Config
	SetTheme(ctx context.Context, theme string) error
	SetToolCallVisibility(ctx context.Context, visibility string) error
	SetHiddenTags(ctx context.Context, tags []string) error
	ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error)
	SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error)
	ListPermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, error)
	AddPermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error)
	RemovePermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error)
	Doctor(ctx context.Context, fix bool) (DoctorReport, error)
	SignalProcess(ctx context.Context, in service.SignalProcessInput) (service.SignalProcessResult, error)
	PrepareTriage(ctx context.Context) (TriageBundle, error)
	ListACPRegistryAgents(ctx context.Context) ([]ACPRegistryAgent, error)
	InstallACPRegistryAgent(ctx context.Context, agentID string) (provider.ProbeResult, error)
	PrepareProviderLogin(ctx context.Context, id domain.ProviderInstanceID) (provider.LoginPlan, error)
	AuthenticateProvider(ctx context.Context, id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error)
	SetProviderSecretEnv(ctx context.Context, id domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error)
	LogoutProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.LogoutResult, error)

	ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]WorkflowOverview, error)
	ListWorkflowDefs(ctx context.Context, projectID domain.ProjectID) ([]WorkflowDefinition, error)
	StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any) (WorkflowOverview, error)
	CancelWorkflow(ctx context.Context, runID domain.WorkflowRunID, reason string) error
	AnswerWorkflowAsk(ctx context.Context, input AnswerWorkflowAskInput) error
	ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error

	ListProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.ProjectToolApproval, error)
	ListSessionToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.SessionToolApproval, error)
	RevokeProjectToolApproval(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID, toolName string) (bool, error)
	RevokeSessionToolApproval(ctx context.Context, sessionID domain.ProviderSessionID, toolName string) (bool, error)
	ResetProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) (int64, error)

	ListPeerLinks(ctx context.Context, probe bool) ([]domain.PeerLink, error)

	ListTerminals(ctx context.Context, threadID domain.ThreadID) ([]domain.TerminalSession, error)
	OpenTerminal(ctx context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error)
	WriteTerminal(ctx context.Context, in domain.TerminalWriteInput) error
	ResizeTerminal(ctx context.Context, in domain.TerminalResizeInput) error
	CloseTerminal(ctx context.Context, in domain.TerminalCloseInput) error

	// The returned unsubscribe function must be safe to call multiple times.
	Subscribe(ctx context.Context) (<-chan Event, func(), error)
}

type DraftOverrides struct {
	Scratch         bool
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Worktree        *bool
	Branch          string
	BaseRef         string
	AdditionalDirs  []string
}

func cloneDraftOverrides(in *DraftOverrides) *DraftOverrides {
	if in == nil {
		return nil
	}
	out := *in
	if in.Worktree != nil {
		v := *in.Worktree
		out.Worktree = &v
	}
	if len(in.Options) > 0 {
		out.Options = maps.Clone(in.Options)
	}
	if len(in.AdditionalDirs) > 0 {
		out.AdditionalDirs = slices.Clone(in.AdditionalDirs)
	}
	return &out
}

type Option func(*modelConfig)

type modelConfig struct {
	ctx              context.Context
	initialProject   domain.ProjectID
	initialThread    domain.ThreadID
	initialDraft     *DraftOverrides
	openThreadPicker bool
	version          string
	workspaceGit     WorkspaceGit
	clipboardReader  ClipboardImageReader
	getenv           func(string) string
	clipboardWriter  func(context.Context, string) error
	browserOpener    func(string) error
	offlineTriage    OfflineTriageBuilder
	historyPath      string
	draftsPath       string
}

func WithClipboardImageReader(reader ClipboardImageReader) Option {
	return func(c *modelConfig) {
		if reader != nil {
			c.clipboardReader = reader
		}
	}
}

func WithClipboardWriter(fn func(context.Context, string) error) Option {
	return func(c *modelConfig) {
		if fn != nil {
			c.clipboardWriter = fn
		}
	}
}

func WithBrowserOpener(fn func(string) error) Option {
	return func(c *modelConfig) {
		if fn != nil {
			c.browserOpener = fn
		}
	}
}

func WithVersion(version string) Option {
	return func(c *modelConfig) {
		c.version = version
	}
}

func WithContext(ctx context.Context) Option {
	return func(c *modelConfig) {
		if ctx != nil {
			c.ctx = ctx
		}
	}
}

func WithInitialProject(projectID domain.ProjectID) Option {
	return func(c *modelConfig) {
		c.initialProject = projectID
	}
}

func WithInitialThread(threadID domain.ThreadID) Option {
	return func(c *modelConfig) {
		c.initialThread = threadID
	}
}

func WithInitialDraft(overrides DraftOverrides) Option {
	return func(c *modelConfig) {
		c.initialDraft = cloneDraftOverrides(&overrides)
	}
}

func WithOpenThreadPicker(open bool) Option {
	return func(c *modelConfig) {
		c.openThreadPicker = open
	}
}

func WithWorkspaceGit(git WorkspaceGit) Option {
	return func(c *modelConfig) {
		if git != nil {
			c.workspaceGit = git
		}
	}
}

func WithEnv(getenv func(string) string) Option {
	return func(c *modelConfig) {
		if getenv != nil {
			c.getenv = getenv
		}
	}
}

func WithHistoryPath(path string) Option {
	return func(c *modelConfig) {
		c.historyPath = path
	}
}

func WithDraftsPath(path string) Option {
	return func(c *modelConfig) {
		c.draftsPath = path
	}
}

func WithOfflineTriageBuilder(fn OfflineTriageBuilder) Option {
	return func(c *modelConfig) {
		if fn != nil {
			c.offlineTriage = fn
		}
	}
}
