package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/codex"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/usage"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type fakeBackend struct {
	rollbackErr      error
	published        int
	prPublishedBody  bool
	scheduleRequests []scheduler.Request
	prs              []forge.PRRequest
	prErr            error
	prFn             func(forge.PRRequest) (forge.PRResult, error)
	issueFn          func(forge.IssueRequest) (forge.IssueResult, error)
	issues           []forge.IssueRequest
	issueErr         error
	signalErr        error
	suggestions      []prompt.Choice
	slashCommands    prompt.SlashCommandCatalog
	WorkspaceOperations
	mu sync.Mutex

	projects             []domain.Project
	threads              map[domain.ThreadID]*domain.ThreadProjection
	providers            []provider.ProbeResult
	discoveredProviders  map[domain.ProviderInstanceID]provider.ProbeResult
	workflows            map[domain.ProjectID][]WorkflowOverview
	workflowDefs         map[domain.ProjectID][]WorkflowDefinition
	diffs                map[domain.CheckpointID]*checkpoint.DiffResult
	thrDiffs             map[domain.ThreadID]*checkpoint.DiffResult
	uncommittedDiff      checkpoint.DiffResult
	branchDiff           checkpoint.DiffResult
	recentCommits        []checkpoint.GitCommitSummary
	commitDiffs          map[string]checkpoint.DiffResult
	diffFileContents     map[string]checkpoint.DiffFileContents
	diffFileHits         []string
	diffFileWorkdirs     []string
	failDiffFileContent  error
	gitStatus            checkpoint.WorkspaceGitStatus
	usageLimits          []domain.RateLimitSnapshot
	usageReports         map[usage.Window]usage.Report
	usageErr             error
	mcpListResult        domain.MCPServerListResult
	mcpListErr           error
	mcpToggleFn          func(domain.MCPServerToggleInput) (domain.MCPServerView, error)
	mcpTestFn            func(domain.MCPServerTestInput) (domain.MCPHealthStatus, error)
	mcpOAuthStartFn      func(domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error)
	mcpOAuthCompleteFn   func(domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error)
	mcpOAuthCancelFn     func(domain.MCPOAuthCancelInput) (bool, error)
	mcpOAuthLogoutFn     func(domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error)
	mcpToggles           []domain.MCPServerToggleInput
	mcpTests             []domain.MCPServerTestInput
	mcpOAuthStarts       []domain.MCPOAuthStartInput
	mcpOAuthCompletes    []domain.MCPOAuthCompleteInput
	mcpOAuthCancels      []domain.MCPOAuthCancelInput
	mcpOAuthLogouts      []domain.MCPOAuthLogoutInput
	toolApprovals        []domain.ProjectToolApproval
	sessionToolApprovals []domain.SessionToolApproval
	peerLinks            []domain.PeerLink
	peerLinksErr         error
	terminals            map[domain.ThreadID][]domain.TerminalSnapshot
	terminalOpens        []domain.TerminalOpenInput
	terminalWrites       []domain.TerminalWriteInput
	terminalResizes      []domain.TerminalResizeInput
	terminalCloses       []domain.TerminalCloseInput
	terminalSeq          int
	stackedGitFn         func(forge.StackedGitRequest) (forge.StackedGitResult, error)
	prCheckoutFn         func(forge.PRCheckoutRequest) (forge.PRCheckoutResult, error)
	stackedGitCalls      []forge.StackedGitRequest
	prCheckoutCalls      []forge.PRCheckoutRequest

	sentMessages               []SendMessageInput
	interruptedRuns            []domain.RunID
	forceStoppedRuns           []domain.RunID
	stoppedThreads             []domain.ThreadID
	retriedThreads             []domain.ThreadID
	runtimeModeSets            []domain.RuntimeMode
	interactionSets            []domain.InteractionMode
	modelSelections            []domain.ModelSelection
	providerSwitches           []domain.ModelSelection
	providerSwitchCmds         []domain.ProviderSwitchCommand
	favorites                  []domain.ModelRef
	permissionRules            []domain.ResolvedPermissionRule
	favoriteChanges            []favoriteChange
	defaultTheme               string
	tuiConfig                  config.TUIConfig
	managedPolicy              config.ManagedPolicyState
	savedThemes                []string
	failSaveTheme              error
	savedToolCallVisibilities  []string
	savedHiddenTags            [][]string
	failSaveHiddenTags         error
	failSaveToolCallVisibility error
	forkInputs                 []ForkThreadInput
	importInputs               []ImportPortableSessionInput
	importErr                  error
	createdInputs              []CreateThreadInput
	requestResponses           []domain.RuntimeRequestRespondCommand
	requestResponseInputs      []RespondRuntimeRequestInput
	dismissedRequests          []domain.RuntimeRequestID
	rollbackInputs             []RollbackCheckpointInput
	redoInputs                 []RedoCheckpointInput
	redoErr                    error
	answeredAsks               []AnswerWorkflowAskInput
	resumedWorkflows           []domain.WorkflowRunID
	startedWorkflows           []string
	cancelledWorkflows         []domain.WorkflowRunID
	addedProjects              []string
	missingProjects            map[domain.ProjectID]bool
	showProjectErr             error
	projectSettings            config.ResolvedProjectSettings
	relocateProjectErr         error
	relocateProjectFn          func(orchestrator.RelocateProjectInput) (ProjectShowResult, error)
	listWorkflowsCalls         int
	archivedThreads            []domain.ThreadID
	deletedThreads             []domain.ThreadID
	deleteCommands             []domain.ThreadDeleteCommand
	renamedThreads             map[domain.ThreadID]string
	updatedTags                map[domain.ThreadID][]string
	retitledThreads            []domain.ThreadID
	pinnedCalls                []domain.ThreadID
	settledCalls               []domain.ThreadID
	readThreads                []domain.ThreadID
	cancelledQueuedRuns        []domain.RunID
	editedQueuedRuns           []EditQueuedRunInput
	promotedQueuedRuns         []domain.RunID
	queueActions               []string
	tempSecrets                map[string]string
	deletedTempSecrets         []string
	failWriteTempSecret        error
	diffCheckpointHits         []domain.CheckpointID
	diffCheckpointWS           []bool
	diffThreadHits             []domain.ThreadID
	diffThreadWS               []bool
	uncommittedDiffHits        int
	uncommittedDiffWS          []bool
	branchDiffHits             int
	branchDiffWS               []bool
	recentCommitsHits          int
	commitDiffHits             []string
	commitDiffWS               []bool
	gitStatusHits              int
	enforceSwitchMode          bool
	failInteractionMode        error
	failSend                   error
	failCreate                 error
	failEditQueued             error
	failSwitch                 error
	failSubscribe              error
	failGetThread              error
	failDiffCheckpoint         error
	failDiffThread             error
	subscribeCalls             int
	getThreadCalls             int
	doctorReport               DoctorReport
	doctorErr                  error
	doctorCalls                []bool
	signalProcessFn            func(in service.SignalProcessInput) (service.SignalProcessResult, error)
	signalProcessCalls         []service.SignalProcessInput
	triageBundle               TriageBundle
	triageErr                  error
	triageCalls                int
	registryAgents             []ACPRegistryAgent
	registryErr                error
	listRegistryCalls          int
	installAgentFn             func(agentID string) (provider.ProbeResult, error)
	installedAgents            []string
	prepareLoginFn             func(instanceID domain.ProviderInstanceID) (provider.LoginPlan, error)
	authenticateFn             func(instanceID domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error)
	setProviderSecretEnvFn     func(instanceID domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error)
	logoutFn                   func(instanceID domain.ProviderInstanceID) (provider.LogoutResult, error)
	listProvidersCalls         int
	discoverModelCalls         int
	mutationOrder              []string
	afterSnapshot              func()

	subs []chan Event
}

func onePatch(path, hunks string) string {
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n%[2]s", path, hunks)
}

func newFakeBackend() *fakeBackend {
	now := time.Now().UTC()
	proj1 := domain.Project{
		ID:            "prj_1",
		Title:         "xocode",
		WorkspaceRoot: "/repo/xocode",
		CreatedAt:     now.Add(-2 * time.Hour),
		UpdatedAt:     now,
	}

	cp1ID := domain.CheckpointID("chk_1")
	cp2ID := domain.CheckpointID("chk_2")
	scopeID := domain.CheckpointScopeID("scp_1")
	run1ID := domain.RunID("run_1")
	subID := domain.NodeID("nod_sub_1")
	exitZero := 0
	maxTok := 200000
	cost := 0.0425

	t1 := &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_1",
			ProjectID:          proj1.ID,
			Title:              "Implement TUI",
			ProviderInstanceID: "claude",
			ModelSelection: domain.ModelSelection{
				InstanceID: "claude",
				Model:      "claude-sonnet-4",
			},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Branch:          "feat/tui",
			WorktreePath:    "/repo/.worktrees/tui",
			Lineage:         domain.ThreadLineage{RootThreadID: "thr_1"},
			CreatedAt:       now.Add(-time.Hour),
			UpdatedAt:       now.Add(-time.Minute),
		},
		Runs: []domain.Run{
			{
				ID:                 run1ID,
				ThreadID:           "thr_1",
				Ordinal:            1,
				ProviderInstanceID: "claude",
				Status:             domain.RunStatusCompleted,
				RequestedAt:        now.Add(-30 * time.Minute),
			},
		},
		ProviderThreads: []domain.ProviderThread{
			{
				ID: "pthr_1",
				ContextUsage: &domain.TokenUsage{
					UsedTokens:   42500,
					MaxTokens:    &maxTok,
					TotalCostUSD: &cost,
					UpdatedAt:    now,
				},
			},
		},
		ProviderTurns: []domain.ProviderTurn{
			{
				ID:               "ptrn_1",
				ProviderThreadID: "pthr_1",
				NodeID:           "nod_1",
				Ordinal:          1,
				Status:           domain.ProviderTurnCompleted,
				TokenUsage: &domain.TokenUsage{
					UsedTokens:        42500,
					MaxTokens:         &maxTok,
					InputTokens:       35000,
					CachedInputTokens: 12000,
					OutputTokens:      7500,
					TotalCostUSD:      &cost,
					UpdatedAt:         now,
				},
			},
		},
		TurnItems: []domain.TurnItem{
			{
				ID:       "itm_1",
				Type:     domain.TurnItemUserMessage,
				ThreadID: "thr_1",
				RunID:    &run1ID,
				Ordinal:  1,
				Status:   domain.TurnItemStatusCompleted,
				Text:     "Build the Bubble Tea TUI layout.",
			},
			{
				ID:       "itm_2",
				Type:     domain.TurnItemCommandExecution,
				ThreadID: "thr_1",
				Ordinal:  2,
				Status:   domain.TurnItemStatusCompleted,
				ToolName: "bash",
				Command:  "go test ./internal/domain/...",
				Output:   "ok  github.com/tyk-swe/xocode/internal/domain 0.142s",
				ExitCode: &exitZero,
			},
			{
				ID:       "itm_3",
				Type:     domain.TurnItemProposedPlan,
				ThreadID: "thr_1",
				Ordinal:  3,
				Status:   domain.TurnItemStatusCompleted,
				Title:    "TUI Architecture",
				Steps: []domain.PlanStep{
					{ID: "s1", Text: "Define Backend interface", Status: "completed"},
					{ID: "s2", Text: "Build responsive 3-pane layout", Status: "running"},
				},
			},
			{
				ID:       "itm_4",
				Type:     domain.TurnItemAssistantMessage,
				ThreadID: "thr_1",
				Ordinal:  4,
				Status:   domain.TurnItemStatusCompleted,
				Text:     "I have set up the initial TUI structure.",
			},
		},
		Subagents: []domain.Subagent{
			{
				ID:                 subID,
				ThreadID:           "thr_1",
				ParentNodeID:       "nod_1",
				Origin:             domain.SubagentOriginAppOwned,
				Driver:             domain.DriverClaude,
				ProviderInstanceID: "claude",
				Title:              "Verifier Agent",
				Prompt:             "Verify styles and layout",
				Model:              "claude-sonnet-4",
				Status:             domain.SubagentStatusRunning,
				Progress:           "Checking narrow terminals",
				UpdatedAt:          now,
			},
		},
		Checkpoints: []domain.Checkpoint{
			{
				ID:                 cp1ID,
				ThreadID:           "thr_1",
				ScopeID:            scopeID,
				OrdinalWithinScope: 0,
				Ref:                "refs/xocode/checkpoints/thr_1/0",
				CommitSHA:          "aaaa1111bbbb2222",
				Status:             domain.CheckpointStatusReady,
				FilesTotal:         &domain.CheckpointFileTotals{Count: 1, Additions: 10, Deletions: 0},
				CapturedAt:         now.Add(-20 * time.Minute),
			},
			{
				ID:                 cp2ID,
				ThreadID:           "thr_1",
				ScopeID:            scopeID,
				OrdinalWithinScope: 1,
				Ref:                "refs/xocode/checkpoints/thr_1/1",
				CommitSHA:          "cccc3333dddd4444",
				Status:             domain.CheckpointStatusReady,
				FilesTotal:         &domain.CheckpointFileTotals{Count: 2, Additions: 45, Deletions: 12},
				CapturedAt:         now.Add(-5 * time.Minute),
			},
		},
		UpdatedAt: now.Add(-time.Minute),
	}

	t2 := &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_2",
			ProjectID:          proj1.ID,
			Title:              "Fix SQLite WAL lock",
			ProviderInstanceID: "codex",
			ModelSelection: domain.ModelSelection{
				InstanceID: "codex",
				Model:      "gpt-5-codex",
			},
			RuntimeMode:     domain.RuntimeModeAutoAcceptEdits,
			InteractionMode: domain.InteractionModeDefault,
			Lineage:         domain.ThreadLineage{RootThreadID: "thr_2"},
			CreatedAt:       now.Add(-3 * time.Hour),
			UpdatedAt:       now.Add(-10 * time.Minute),
		},
		TurnItems: []domain.TurnItem{
			{
				ID:       "itm_t2_1",
				Type:     domain.TurnItemAssistantMessage,
				ThreadID: "thr_2",
				Ordinal:  1,
				Status:   domain.TurnItemStatusCompleted,
				Text:     "SQLite busy_timeout increased to 5000ms.",
			},
		},
		UpdatedAt: now.Add(-10 * time.Minute),
	}

	subRel := domain.ThreadRelationshipSubagent
	parentID := domain.ThreadID("thr_1")
	tSub := &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_sub_hidden",
			ProjectID:          proj1.ID,
			Title:              "Hidden Subagent Thread",
			ProviderInstanceID: "claude",
			Lineage: domain.ThreadLineage{
				ParentThreadID:       &parentID,
				RelationshipToParent: &subRel,
				RootThreadID:         "thr_1",
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		UpdatedAt: now,
	}

	claudeCaps := domain.ProviderCapabilities{
		Threads: domain.ThreadCapabilities{
			CanForkThread:     true,
			CanRollbackThread: true,
		},
		Turns: domain.TurnCapabilities{
			SupportsInterrupt:      true,
			SupportsActiveSteering: true,
			SupportsQueuedMessages: true,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents: true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			ProviderCanRollbackConversation: true,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement: domain.RuntimePolicyNative,
			SupportedRuntimeModes: []domain.RuntimeMode{
				domain.RuntimeModeApprovalRequired,
				domain.RuntimeModeAutoAcceptEdits,
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
				domain.InteractionModePlan,
			},
		},
	}

	acpNoRollbackCaps := domain.ProviderCapabilities{
		Threads: domain.ThreadCapabilities{
			CanForkThread:     false,
			CanRollbackThread: false,
		},
		Turns: domain.TurnCapabilities{
			SupportsInterrupt:      true,
			SupportsActiveSteering: false,
			SupportsQueuedMessages: true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			ProviderCanRollbackConversation: false,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement:           domain.RuntimePolicyNative,
			SupportedRuntimeModes: []domain.RuntimeMode{domain.RuntimeModeApprovalRequired},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
			},
		},
	}

	providers := []provider.ProbeResult{
		{
			InstanceID:   "claude",
			Driver:       domain.DriverClaude,
			DisplayName:  "Claude Code",
			Installed:    true,
			Available:    true,
			DefaultModel: "claude-sonnet-4",
			Models: []provider.ModelInfo{
				{ID: "claude-sonnet-4", DisplayName: "Claude Sonnet 4"},
				{ID: "claude-opus-4", DisplayName: "Claude Opus 4"},
			},
			Capabilities: claudeCaps,
		},
		{
			InstanceID:   "codex",
			Driver:       domain.DriverCodex,
			DisplayName:  "Codex",
			Installed:    true,
			Available:    true,
			DefaultModel: "gpt-5-codex",
			Models: []provider.ModelInfo{
				{ID: "gpt-5-codex", DisplayName: "GPT-5 Codex"},
			},
			Capabilities: claudeCaps,
		},
		{
			InstanceID:   "acp-local",
			Driver:       domain.DriverACP,
			DisplayName:  "ACP Local",
			Installed:    true,
			Available:    true,
			DefaultModel: "acp-default",
			Models: []provider.ModelInfo{
				{ID: "acp-default", DisplayName: "ACP Default"},
			},
			Capabilities: acpNoRollbackCaps,
		},
	}

	wf := WorkflowOverview{
		Run: domain.WorkflowRun{
			ID:           "wfr_1",
			ProjectID:    proj1.ID,
			WorkflowName: "release-check",
			Title:        "Release Verification",
			Status:       domain.WorkflowRunWaiting,
			CurrentStep:  1,
			StartedAt:    now.Add(-5 * time.Minute),
			UpdatedAt:    now,
		},
		Steps: []domain.WorkflowStep{
			{ID: "wfs_1", WorkflowRunID: "wfr_1", Ordinal: 0, Name: "unit-tests", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted},
			{ID: "wfs_2", WorkflowRunID: "wfr_1", Ordinal: 1, Name: "approve-deploy", Kind: domain.WorkflowStepAsk, Status: domain.WorkflowStepWaiting},
		},
		Asks: []domain.WorkflowAsk{
			{
				ID:            "wfa_1",
				WorkflowRunID: "wfr_1",
				StepID:        "wfs_2",
				StepName:      "approve-deploy",
				Status:        domain.WorkflowAskPending,
				Question:      "Ship release v1.0.0?",
				Choices: []domain.WorkflowAskOption{
					{Value: "ship", Label: "Ship it"},
					{Value: "hold", Label: "Hold"},
				},
				AskedAt: now,
			},
		},
	}

	return &fakeBackend{
		projects: []domain.Project{proj1},
		threads: map[domain.ThreadID]*domain.ThreadProjection{
			"thr_1":          t1,
			"thr_2":          t2,
			"thr_sub_hidden": tSub,
		},
		providers: providers,
		workflows: map[domain.ProjectID][]WorkflowOverview{
			proj1.ID: {wf},
		},
		diffs: map[domain.CheckpointID]*checkpoint.DiffResult{
			cp1ID: {
				FromRef:         "refs/xocode/checkpoints/thr_1/0",
				ToRef:           "refs/xocode/checkpoints/thr_1/0",
				Files:           []checkpoint.FileDiffStat{{Path: "internal/tui/backend.go", Status: checkpoint.FileAdded, Insertions: 10}},
				TotalInsertions: 10,
				Patch:           "diff --git a/internal/tui/backend.go b/internal/tui/backend.go\nnew file mode 100644\n--- /dev/null\n+++ b/internal/tui/backend.go\n@@ -0,0 +1,2 @@\n+package tui\n+// backend\n",
			},
			cp2ID: {
				FromRef:         "refs/xocode/checkpoints/thr_1/0",
				ToRef:           "refs/xocode/checkpoints/thr_1/1",
				Files:           []checkpoint.FileDiffStat{{Path: "internal/tui/app.go", Status: checkpoint.FileModified, Insertions: 45, Deletions: 12}},
				TotalInsertions: 45,
				TotalDeletions:  12,
				Patch:           onePatch("internal/tui/app.go", "@@ -10 +10,2 @@\n-oldLine()\n+newLine()\n+extraLine()\n"),
			},
		},
		thrDiffs: map[domain.ThreadID]*checkpoint.DiffResult{
			"thr_1": {
				FromRef:         "refs/xocode/checkpoints/thr_1/0",
				ToRef:           "refs/xocode/checkpoints/thr_1/1",
				Files:           []checkpoint.FileDiffStat{{Path: "internal/tui/app.go", Status: checkpoint.FileModified, Insertions: 45, Deletions: 12}},
				TotalInsertions: 45,
				TotalDeletions:  12,
				Patch:           onePatch("internal/tui/app.go", "@@ -1 +1 @@\n-before\n+after\n"),
			},
		},
	}
}

func (f *fakeBackend) pushEvent(ev Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (f *fakeBackend) LoadSnapshot(context.Context) (domain.ShellSnapshot, error) {
	snapshot := f.readSnapshot()
	if f.afterSnapshot != nil {
		f.afterSnapshot()
	}
	return snapshot, nil
}

func (f *fakeBackend) readSnapshot() domain.ShellSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	var active, archived []domain.ThreadShell
	for _, p := range f.threads {
		sh := domain.BuildThreadShell(*p)
		if sh.DeletedAt != nil {
			continue
		}
		if sh.ArchivedAt != nil {
			archived = append(archived, sh)
		} else {
			active = append(active, sh)
		}
	}
	return domain.ShellSnapshot{
		SnapshotSequence: 1,
		Projects:         append([]domain.Project(nil), f.projects...),
		Threads:          active,
		ArchivedThreads:  archived,
	}
}

func (f *fakeBackend) AddProject(_ context.Context, path string) (domain.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clean := filepath.Clean(path)
	f.addedProjects = append(f.addedProjects, clean)
	for _, p := range f.projects {
		if filepath.Clean(p.WorkspaceRoot) == clean {
			return p, nil
		}
	}
	now := time.Now().UTC()
	proj := domain.Project{
		ID:            domain.ProjectID(fmt.Sprintf("prj_added_%d", len(f.projects)+1)),
		Title:         filepath.Base(clean),
		WorkspaceRoot: clean,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	f.projects = append(f.projects, proj)
	return proj, nil
}

func (f *fakeBackend) ShowProject(_ context.Context, projectID domain.ProjectID) (ProjectShowResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.showProjectErr != nil {
		return ProjectShowResult{}, f.showProjectErr
	}
	for _, p := range f.projects {
		if p.ID != projectID {
			continue
		}
		if f.missingProjects[projectID] {
			return ProjectShowResult{
				Project:              p,
				WorkspaceHealth:      WorkspaceHealthMissing,
				MissingWorkspacePath: p.WorkspaceRoot,
			}, nil
		}
		return ProjectShowResult{
			Project:         p,
			Settings:        f.projectSettings,
			WorkspaceHealth: WorkspaceHealthReachable,
		}, nil
	}
	return ProjectShowResult{}, orchestrator.ErrProjectNotFound
}

func (f *fakeBackend) RelocateProject(_ context.Context, input orchestrator.RelocateProjectInput) (ProjectShowResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.relocateProjectErr != nil {
		return ProjectShowResult{}, f.relocateProjectErr
	}
	if f.relocateProjectFn != nil {
		return f.relocateProjectFn(input)
	}
	newRoot := strings.TrimSpace(input.NewWorkspaceRoot)
	if err := orchestrator.CheckRelocateTarget(newRoot); err != nil {
		return ProjectShowResult{}, err
	}
	clean := filepath.Clean(newRoot)
	for i := range f.projects {
		if f.projects[i].ID != input.ProjectID {
			continue
		}
		f.projects[i].WorkspaceRoot = clean
		f.projects[i].TrustedRepoScripts = nil
		f.projects[i].TrustedWorkflowTriggers = nil
		delete(f.missingProjects, input.ProjectID)
		return ProjectShowResult{
			Project:         f.projects[i],
			WorkspaceHealth: WorkspaceHealthReachable,
		}, nil
	}
	return ProjectShowResult{}, orchestrator.ErrProjectNotFound
}

func (f *fakeBackend) GetThread(_ context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getThreadCalls++
	if f.failGetThread != nil {
		return domain.ThreadProjection{}, f.failGetThread
	}
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	return *p, nil
}

func (f *fakeBackend) CreateThread(_ context.Context, input CreateThreadInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreate != nil {
		return domain.ThreadProjection{}, f.failCreate
	}
	f.createdInputs = append(f.createdInputs, input)
	id := domain.ThreadID(fmt.Sprintf("thr_new_%d", len(f.createdInputs)))
	now := time.Now().UTC()
	branch := input.Branch
	wtPath := ""
	if input.UseWorktree {
		if branch == "" {
			branch = "xocode/" + string(id)
		}
		wtPath = "/repo/.worktrees/" + string(id)
	}
	proj := &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 id,
			ProjectID:          input.ProjectID,
			Title:              input.Title,
			ProviderInstanceID: input.ModelSelection.InstanceID,
			ModelSelection:     input.ModelSelection,
			RuntimeMode:        input.RuntimeMode,
			InteractionMode:    input.InteractionMode,
			Branch:             branch,
			WorktreePath:       wtPath,
			AdditionalDirs:     slices.Clone(input.AdditionalDirs),
			Lineage:            domain.ThreadLineage{RootThreadID: id},
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}
	if strings.TrimSpace(input.InitialMessage) != "" {
		proj.TurnItems = append(proj.TurnItems, domain.TurnItem{
			ID:       domain.TurnItemID("itm_init_" + string(id)),
			Type:     domain.TurnItemUserMessage,
			ThreadID: id,
			Ordinal:  1,
			Status:   domain.TurnItemStatusCompleted,
			Text:     input.InitialMessage,
		})
	}
	f.threads[id] = proj
	return *proj, nil
}

func (f *fakeBackend) Dispatch(_ context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch c := cmd.(type) {
	case domain.ProviderSwitchCommand:
		f.mutationOrder = append(f.mutationOrder, "switch:"+string(c.ModelSelection.InstanceID))
		f.providerSwitchCmds = append(f.providerSwitchCmds, c)
		if f.failSwitch != nil {
			return domain.ThreadProjection{}, f.failSwitch
		}
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		targetRuntime := p.Thread.RuntimeMode
		if c.RuntimeMode != nil {
			targetRuntime = *c.RuntimeMode
		}
		targetInteraction := p.Thread.InteractionMode
		if c.InteractionMode != nil {
			targetInteraction = *c.InteractionMode
		}
		if f.enforceSwitchMode {
			for _, prov := range f.providers {
				if prov.InstanceID == c.ModelSelection.InstanceID {
					if !prov.Capabilities.SupportsRuntimeMode(targetRuntime) {
						return domain.ThreadProjection{}, fmt.Errorf("provider %s does not support runtime mode %q", c.ModelSelection.InstanceID, domain.RuntimeModeInfoFor(targetRuntime).Label)
					}
					if !prov.Capabilities.SupportsInteractionMode(targetInteraction) {
						return domain.ThreadProjection{}, fmt.Errorf("provider %s does not support interaction mode %q", c.ModelSelection.InstanceID, domain.InteractionModeInfoFor(targetInteraction).Label)
					}
				}
			}
		}
		f.providerSwitches = append(f.providerSwitches, c.ModelSelection)
		p.Thread.ProviderInstanceID = c.ModelSelection.InstanceID
		p.Thread.ModelSelection = c.ModelSelection
		if c.RuntimeMode != nil {
			p.Thread.RuntimeMode = *c.RuntimeMode
		}
		if c.InteractionMode != nil {
			p.Thread.InteractionMode = *c.InteractionMode
		}
		return *p, nil
	case domain.ThreadArchiveCommand:
		f.archivedThreads = append(f.archivedThreads, c.ThreadID)
		if p, ok := f.threads[c.ThreadID]; ok {
			now := time.Now().UTC()
			p.Thread.ArchivedAt = &now
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.ThreadUnarchiveCommand:
		if p, ok := f.threads[c.ThreadID]; ok {
			p.Thread.ArchivedAt = nil
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.ThreadDeleteCommand:
		f.deleteCommands = append(f.deleteCommands, c)
		if c.OnlyIfUnused {
			if p, ok := f.threads[c.ThreadID]; ok && len(p.Runs) > 0 {
				return domain.ThreadProjection{}, orchestrator.ErrCommandRejected
			}
		}
		f.deletedThreads = append(f.deletedThreads, c.ThreadID)
		delete(f.threads, c.ThreadID)
		return domain.ThreadProjection{}, nil
	case domain.ThreadMetadataUpdateCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		if c.Title != nil {
			if f.renamedThreads == nil {
				f.renamedThreads = make(map[domain.ThreadID]string)
			}
			trimmed := strings.TrimSpace(*c.Title)
			f.renamedThreads[c.ThreadID] = trimmed
			p.Thread.Title = trimmed
		}
		return *p, nil
	case domain.ThreadTagsUpdateCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		normalized, err := domain.NormalizeThreadTags(c.Tags)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		if f.updatedTags == nil {
			f.updatedTags = make(map[domain.ThreadID][]string)
		}
		f.updatedTags[c.ThreadID] = slices.Clone(normalized)
		p.Thread.Tags = slices.Clone(normalized)
		return *p, nil
	case domain.ThreadPinSetCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.pinnedCalls = append(f.pinnedCalls, c.ThreadID)
		if c.Pinned {
			now := time.Now().UTC()
			p.Thread.PinnedAt = &now
		} else {
			p.Thread.PinnedAt = nil
		}
		return *p, nil
	case domain.ThreadSettleSetCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.settledCalls = append(f.settledCalls, c.ThreadID)
		if c.Settled {
			now := time.Now().UTC()
			p.Thread.SettledAt = &now
		} else {
			p.Thread.SettledAt = nil
		}
		return *p, nil
	case domain.ThreadAutoSettleSetCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		if c.Disabled {
			now := time.Now().UTC()
			p.Thread.AutoSettleDisabledAt = &now
		} else {
			p.Thread.AutoSettleDisabledAt = nil
		}
		return *p, nil
	case domain.ThreadGoalUpdateCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		dec, err := (orchestrator.CommandPolicy{}).DecideThreadGoalUpdate(*p, c, time.Now().UTC())
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		*p = dec.Projection
		return *p, nil
	case domain.ThreadAdditionalDirsSetCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		p.Thread.AdditionalDirs = slices.Clone(c.AdditionalDirs)
		p.Thread.UpdatedAt = time.Now().UTC()
		return *p, nil
	case domain.ThreadReadMarkCommand:
		if f.failGetThread != nil {
			return domain.ThreadProjection{}, f.failGetThread
		}
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.readThreads = append(f.readThreads, c.ThreadID)
		now := time.Now().UTC()
		p.Thread.LastReadAt = &now
		return *p, nil
	case domain.ThreadModelSelectionSetCommand:
		f.modelSelections = append(f.modelSelections, c.ModelSelection)
		if p, ok := f.threads[c.ThreadID]; ok {
			p.Thread.ModelSelection = c.ModelSelection
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.ThreadRuntimeModeSetCommand:
		f.mutationOrder = append(f.mutationOrder, "mode:"+string(c.RuntimeMode))
		if f.enforceSwitchMode {
			if p, ok := f.threads[c.ThreadID]; ok {
				for _, prov := range f.providers {
					if prov.InstanceID == p.Thread.ProviderInstanceID && !prov.Capabilities.SupportsRuntimeMode(c.RuntimeMode) {
						return domain.ThreadProjection{}, fmt.Errorf("provider %s does not support runtime mode %s", p.Thread.ProviderInstanceID, c.RuntimeMode)
					}
				}
			}
		}
		f.runtimeModeSets = append(f.runtimeModeSets, c.RuntimeMode)
		if p, ok := f.threads[c.ThreadID]; ok {
			p.Thread.RuntimeMode = c.RuntimeMode
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.ThreadInteractionModeSetCommand:
		f.mutationOrder = append(f.mutationOrder, "interaction:"+string(c.InteractionMode))
		if f.failInteractionMode != nil {
			return domain.ThreadProjection{}, f.failInteractionMode
		}
		f.interactionSets = append(f.interactionSets, c.InteractionMode)
		if p, ok := f.threads[c.ThreadID]; ok {
			p.Thread.InteractionMode = c.InteractionMode
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.QueueResumeCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.queueActions = append(f.queueActions, "resume")
		p.Runs = slices.Clone(p.Runs)
		for i := range p.Runs {
			p.Runs[i].QueueHeld = false
		}
		return *p, nil
	case domain.PreparedRunRetryCommand:
		f.retriedThreads = append(f.retriedThreads, c.ThreadID)
		return *f.threads[c.ThreadID], nil
	case domain.QueuedRunStartCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.queueActions = append(f.queueActions, "start "+string(c.RunID))
		return *p, nil
	case domain.QueuedRunReorderCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		action := fmt.Sprintf("move %s to the end", c.RunID)
		if c.BeforeRunID != nil {
			action = fmt.Sprintf("move %s before %s", c.RunID, *c.BeforeRunID)
		}
		f.queueActions = append(f.queueActions, action)
		return *p, nil
	case domain.QueuedRunCancelCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.cancelledQueuedRuns = append(f.cancelledQueuedRuns, c.RunID)
		for i := range p.Runs {
			if p.Runs[i].ID == c.RunID {
				p.Runs[i].Status = domain.RunStatusCancelled
			}
		}
		return *p, nil
	case domain.QueuedRunPromoteToSteerCommand:
		p, ok := f.threads[c.ThreadID]
		if !ok {
			return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", c.ThreadID)
		}
		f.promotedQueuedRuns = append(f.promotedQueuedRuns, c.QueuedRunID)
		for i := range p.Runs {
			if p.Runs[i].ID == c.QueuedRunID {
				p.Runs[i].Status = domain.RunStatusCancelled
			}
		}
		return *p, nil
	case domain.RunInterruptCommand:
		f.interruptedRuns = append(f.interruptedRuns, c.RunID)
		if p, ok := f.threads[c.ThreadID]; ok {
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.RunForceStopCommand:
		f.forceStoppedRuns = append(f.forceStoppedRuns, c.RunID)
		if p, ok := f.threads[c.ThreadID]; ok {
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.ThreadStopCommand:
		f.stoppedThreads = append(f.stoppedThreads, c.ThreadID)
		if p, ok := f.threads[c.ThreadID]; ok {
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	case domain.RuntimeRequestRespondCommand:
		if c.Decision != nil && *c.Decision == domain.ApprovalCancel && c.Feedback == "Dismissed by user" {
			f.dismissedRequests = append(f.dismissedRequests, c.RequestID)
			if p, ok := f.threads[c.ThreadID]; ok {
				for i := range p.RuntimeRequests {
					if p.RuntimeRequests[i].ID == c.RequestID {
						p.RuntimeRequests[i].Status = domain.RuntimeRequestCancelled
					}
				}
				return *p, nil
			}
			return domain.ThreadProjection{}, nil
		}
		f.requestResponses = append(f.requestResponses, c)
		if p, ok := f.threads[c.ThreadID]; ok {
			for i := range p.RuntimeRequests {
				if p.RuntimeRequests[i].ID == c.RequestID {
					p.RuntimeRequests[i].Status = domain.RuntimeRequestResolved
					p.RuntimeRequests[i].Decision = c.Decision
					p.RuntimeRequests[i].Feedback = c.Feedback
					p.RuntimeRequests[i].Answers = c.Answers
				}
			}
			return *p, nil
		}
		return domain.ThreadProjection{}, nil
	default:
		return domain.ThreadProjection{}, fmt.Errorf("unsupported command %T", cmd)
	}
}

func (f *fakeBackend) RegenerateThreadTitle(_ context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	f.retitledThreads = append(f.retitledThreads, threadID)
	p.Thread.Title = "Tidy layout"
	return *p, nil
}

func (f *fakeBackend) ImportPortableSession(_ context.Context, input ImportPortableSessionInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.importInputs = append(f.importInputs, input)
	if f.importErr != nil {
		return domain.ThreadProjection{}, f.importErr
	}
	projectID := domain.ProjectID("proj_1")
	if len(f.projects) > 0 {
		projectID = f.projects[0].ID
		for _, p := range f.projects {
			if string(p.ID) == input.Project || p.WorkspaceRoot == input.Project {
				projectID = p.ID
				break
			}
		}
	}
	id := domain.ThreadID(fmt.Sprintf("thr_import_%d", len(f.importInputs)))
	now := time.Now().UTC()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 id,
			ProjectID:          projectID,
			Title:              "Imported Session",
			ProviderInstanceID: domain.ProviderInstanceID("mock"),
			ModelSelection:     domain.ModelSelection{InstanceID: "mock"},
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.DefaultInteractionMode,
			Lineage:            domain.ThreadLineage{RootThreadID: id},
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}
	f.threads[id] = &proj
	return proj, nil
}

func (f *fakeBackend) ForkThread(_ context.Context, input ForkThreadInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forkInputs = append(f.forkInputs, input)
	src, ok := f.threads[input.SourceThreadID]
	if !ok {
		return domain.ThreadProjection{}, errors.New("source thread not found")
	}
	id := domain.ThreadID(fmt.Sprintf("thr_fork_%d", len(f.forkInputs)))
	title := input.Title
	if title == "" {
		if input.SideChat {
			title = src.Thread.Title + " (side chat)"
		} else {
			title = src.Thread.Title + " (fork)"
		}
	}
	now := time.Now().UTC()
	cp := *src
	cp.Runs = nil
	cp.Messages = nil
	cp.Thread.ID = id
	cp.Thread.Title = title
	cp.Thread.ForkedFrom = &domain.ThreadForkOrigin{Type: "latest_stable", ThreadID: input.SourceThreadID}
	rel := domain.ThreadRelationshipFork
	srcID := input.SourceThreadID
	cp.Thread.Lineage = domain.ThreadLineage{
		ParentThreadID:       &srcID,
		RelationshipToParent: &rel,
		RootThreadID:         src.Thread.Lineage.RootThreadID,
	}
	if input.SideChat {
		ctxID := srcID
		cp.Thread.Lineage.SideChat = true
		cp.Thread.Lineage.SideChatContextThreadID = &ctxID
		cp.Thread.Group = nil
	} else if input.Group != nil {
		g := *input.Group
		cp.Thread.Group = &g
	}
	cp.Thread.UpdatedAt = now
	cp.UpdatedAt = now
	f.threads[id] = &cp
	return cp, nil
}

func (f *fakeBackend) MergeBackThread(_ context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fork, ok := f.threads[forkID]
	if !ok || fork.Thread.ForkedFrom == nil {
		return domain.ThreadProjection{}, errors.New("thread is not a fork")
	}
	f.mutationOrder = append(f.mutationOrder, "merge-back:"+string(forkID))
	parent, ok := f.threads[fork.Thread.ForkedFrom.ThreadID]
	if !ok {
		return domain.ThreadProjection{}, errors.New("parent thread not found")
	}
	return *parent, nil
}

func (f *fakeBackend) SwitchProvider(_ context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutationOrder = append(f.mutationOrder, "switch:"+string(selection.InstanceID))
	if f.failSwitch != nil {
		return f.failSwitch
	}
	if f.enforceSwitchMode {
		if p, ok := f.threads[threadID]; ok {
			for _, prov := range f.providers {
				if prov.InstanceID == selection.InstanceID && !prov.Capabilities.SupportsRuntimeMode(p.Thread.RuntimeMode) {
					return fmt.Errorf("provider %s does not support current runtime mode %s", selection.InstanceID, p.Thread.RuntimeMode)
				}
			}
		}
	}
	f.providerSwitches = append(f.providerSwitches, selection)
	if p, ok := f.threads[threadID]; ok {
		p.Thread.ProviderInstanceID = selection.InstanceID
		p.Thread.ModelSelection = selection
	}
	return nil
}

func (f *fakeBackend) RespondRuntimeRequest(ctx context.Context, input RespondRuntimeRequestInput) error {
	f.mu.Lock()
	f.requestResponseInputs = append(f.requestResponseInputs, input)
	f.mu.Unlock()
	_, err := f.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(input.ThreadID, domain.CmdRuntimeRequestRespond),
		RequestID:   input.RequestID,
		Decision:    input.Decision,
		Feedback:    input.Feedback,
		Answers:     input.Answers,
	})
	return err
}

func (f *fakeBackend) SendMessage(_ context.Context, input SendMessageInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSend != nil {
		return f.failSend
	}
	f.mutationOrder = append(f.mutationOrder, "send")
	f.sentMessages = append(f.sentMessages, input)
	if p, ok := f.threads[input.ThreadID]; ok {
		intent := domain.InputIntentTurnStart
		if input.DispatchMode == domain.DispatchQueueAfterActive {
			intent = domain.InputIntentQueuedTurn
			messageID := domain.MessageID(fmt.Sprintf("msg_sent_%d", len(f.sentMessages)))
			p.Messages = append(p.Messages, domain.ConversationMessage{ID: messageID, Role: domain.MessageRoleUser, Text: input.Text})
			p.Runs = append(p.Runs, domain.Run{
				ID:            domain.RunID(fmt.Sprintf("run_q_%d", len(f.sentMessages))),
				ThreadID:      input.ThreadID,
				Ordinal:       len(p.Runs) + 1,
				UserMessageID: messageID,
				Status:        domain.RunStatusQueued,
			})
		} else if input.DispatchMode == domain.DispatchSteerActive {
			intent = domain.InputIntentSteer
		}
		p.TurnItems = append(p.TurnItems, domain.TurnItem{
			ID:          domain.TurnItemID(fmt.Sprintf("itm_u_%d", len(f.sentMessages))),
			Type:        domain.TurnItemUserMessage,
			ThreadID:    input.ThreadID,
			Ordinal:     len(p.TurnItems) + 1,
			Status:      domain.TurnItemStatusCompleted,
			Text:        input.Text,
			InputIntent: intent,
		})
	}
	return nil
}

func (f *fakeBackend) DiffCheckpoint(_ context.Context, _ domain.ThreadID, cpID domain.CheckpointID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffCheckpointHits = append(f.diffCheckpointHits, cpID)
	f.diffCheckpointWS = append(f.diffCheckpointWS, ignoreWhitespace)
	if f.failDiffCheckpoint != nil {
		return nil, f.failDiffCheckpoint
	}
	d, ok := f.diffs[cpID]
	if !ok {
		return &checkpoint.DiffResult{}, nil
	}
	return d, nil
}

func (f *fakeBackend) DiffThread(_ context.Context, threadID domain.ThreadID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffThreadHits = append(f.diffThreadHits, threadID)
	f.diffThreadWS = append(f.diffThreadWS, ignoreWhitespace)
	if f.failDiffThread != nil {
		return nil, f.failDiffThread
	}
	d, ok := f.thrDiffs[threadID]
	if !ok {
		return &checkpoint.DiffResult{}, nil
	}
	return d, nil
}

func (f *fakeBackend) RollbackCheckpoint(_ context.Context, input RollbackCheckpointInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollbackInputs = append(f.rollbackInputs, input)
	return f.rollbackErr
}

func (f *fakeBackend) RedoCheckpoint(_ context.Context, input RedoCheckpointInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redoInputs = append(f.redoInputs, input)
	return f.redoErr
}

type favoriteChange struct {
	ref      domain.ModelRef
	favorite bool
}

func (f *fakeBackend) ListFavoriteModels(context.Context) ([]domain.ModelRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.favorites), nil
}

func (f *fakeBackend) SetFavoriteModel(_ context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.favoriteChanges = append(f.favoriteChanges, favoriteChange{ref: ref, favorite: favorite})
	f.favorites = slices.DeleteFunc(f.favorites, func(r domain.ModelRef) bool { return r == ref })
	if favorite {
		f.favorites = append(f.favorites, ref)
	}
	return slices.Clone(f.favorites), nil
}

func (f *fakeBackend) ListPermissionRules(context.Context, domain.ProjectID) ([]domain.ResolvedPermissionRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.permissionRules), nil
}

func (f *fakeBackend) AddPermissionRule(_ context.Context, _ domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	norm := rule.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	f.permissionRules = append(f.permissionRules, domain.ResolvedPermissionRule{
		Rule:   norm,
		Tier:   tier,
		Active: true,
	})
	return slices.Clone(f.permissionRules), nil
}

func (f *fakeBackend) RemovePermissionRule(_ context.Context, _ domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tier == domain.PermissionRuleTierRepo {
		return nil, fmt.Errorf("repository permission rules must be edited in xocode.toml")
	}
	target := rule.Normalized()
	f.permissionRules = slices.DeleteFunc(f.permissionRules, func(r domain.ResolvedPermissionRule) bool {
		return r.Tier == tier && (r.Rule.Equal(target) || r.Rule.SameTargetAndAction(target))
	})
	return slices.Clone(f.permissionRules), nil
}

func (f *fakeBackend) ListProviders(context.Context) ([]provider.ProbeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listProvidersCalls++
	return append([]provider.ProbeResult(nil), f.providers...), nil
}

func (f *fakeBackend) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	probes, _ := f.ListProviders(ctx)
	for _, probe := range probes {
		if probe.InstanceID == id {
			return probe, nil
		}
	}
	return provider.ProbeResult{}, fmt.Errorf("provider %s not found", id)
}

func (f *fakeBackend) ChangeInbox(_ context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.Action != domain.CmdThreadSnoozeSet {
		return domain.CommandReceipt{}, fmt.Errorf("unexpected inbox action %s", in.Action)
	}
	var until *time.Time
	if in.Until != "" {
		parsed, err := time.Parse(time.RFC3339, in.Until)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		until = &parsed
	}
	f.threads[in.ThreadID].Thread.SnoozedUntil = until
	return domain.CommandReceipt{}, nil
}

func (f *fakeBackend) UsageLimits(_ context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usageErr != nil {
		return nil, f.usageErr
	}
	if providerInstanceID == "" {
		return slices.Clone(f.usageLimits), nil
	}
	var out []domain.RateLimitSnapshot
	for _, snap := range f.usageLimits {
		if snap.ProviderInstanceID == providerInstanceID {
			out = append(out, snap)
		}
	}
	return out, nil
}

func (f *fakeBackend) UsageReport(_ context.Context, query usage.Query) (usage.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usageErr != nil {
		return usage.Report{}, f.usageErr
	}
	if r, ok := f.usageReports[query.Window]; ok {
		return r, nil
	}
	return usage.Report{Window: query.Window}, nil
}

func (f *fakeBackend) ListMCPServers(_ context.Context, _ domain.MCPServerTarget) (domain.MCPServerListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mcpListErr != nil {
		return domain.MCPServerListResult{}, f.mcpListErr
	}
	return f.mcpListResult, nil
}

func (f *fakeBackend) GetMCPServer(_ context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, srv := range f.mcpListResult.Servers {
		if srv.Name == in.Name {
			return srv, nil
		}
	}
	return domain.MCPServerView{}, fmt.Errorf("MCP server %q not found", in.Name)
}

func (f *fakeBackend) ToggleMCPServer(_ context.Context, in domain.MCPServerToggleInput) (domain.MCPServerView, error) {
	f.mu.Lock()
	f.mcpToggles = append(f.mcpToggles, in)
	fn := f.mcpToggleFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.mcpListResult.Servers {
		if f.mcpListResult.Servers[i].Name == in.Name {
			f.mcpListResult.Servers[i].Enabled = in.Enabled
			return f.mcpListResult.Servers[i], nil
		}
	}
	return domain.MCPServerView{Name: in.Name, Enabled: in.Enabled}, nil
}

func (f *fakeBackend) TestMCPServer(_ context.Context, in domain.MCPServerTestInput) (domain.MCPHealthStatus, error) {
	f.mu.Lock()
	f.mcpTests = append(f.mcpTests, in)
	fn := f.mcpTestFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return domain.MCPHealthStatus{OK: true, CheckedAt: time.Now().UTC(), LatencyMs: 12, ToolCount: 2}, nil
}

func (f *fakeBackend) StartMCPOAuth(_ context.Context, in domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error) {
	f.mu.Lock()
	f.mcpOAuthStarts = append(f.mcpOAuthStarts, in)
	fn := f.mcpOAuthStartFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return domain.MCPOAuthStartResult{
		FlowID:           "flow-1",
		ServerName:       in.Name,
		AuthorizationURL: "https://auth.example.test/authorize?state=abc",
		CallbackURL:      "http://127.0.0.1:43210/callback",
		State:            "abc",
		Instructions:     "Open URL or paste code.",
		ExpiresAt:        time.Now().UTC().Add(10 * time.Minute),
	}, nil
}

func (f *fakeBackend) CompleteMCPOAuth(_ context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error) {
	f.mu.Lock()
	f.mcpOAuthCompletes = append(f.mcpOAuthCompletes, in)
	fn := f.mcpOAuthCompleteFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return domain.MCPOAuthStatus{Configured: true, Authenticated: true}, nil
}

func (f *fakeBackend) CancelMCPOAuth(_ context.Context, in domain.MCPOAuthCancelInput) (bool, error) {
	f.mu.Lock()
	f.mcpOAuthCancels = append(f.mcpOAuthCancels, in)
	fn := f.mcpOAuthCancelFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return true, nil
}

func (f *fakeBackend) LogoutMCPOAuth(_ context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error) {
	f.mu.Lock()
	f.mcpOAuthLogouts = append(f.mcpOAuthLogouts, in)
	fn := f.mcpOAuthLogoutFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return domain.MCPOAuthStatus{Configured: true, Authenticated: false}, nil
}

func (f *fakeBackend) GetMCPOAuthStatus(_ context.Context, in domain.MCPOAuthStatusInput) (domain.MCPOAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, srv := range f.mcpListResult.Servers {
		if srv.Name == in.Name {
			return srv.OAuth, nil
		}
	}
	return domain.MCPOAuthStatus{}, nil
}

func (f *fakeBackend) ListProjectToolApprovals(_ context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.ProjectToolApproval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.ProjectToolApproval
	for _, a := range f.toolApprovals {
		if projectID != "" && a.ProjectID != projectID {
			continue
		}
		if providerID != "" && a.ProviderInstanceID != providerID {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeBackend) ListSessionToolApprovals(_ context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.SessionToolApproval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.SessionToolApproval
	for _, a := range f.sessionToolApprovals {
		if projectID != "" && a.ProjectID != projectID {
			continue
		}
		if providerID != "" && a.ProviderInstanceID != providerID {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeBackend) RevokeProjectToolApproval(_ context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID, toolName string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, a := range f.toolApprovals {
		if a.ProjectID == projectID && a.ProviderInstanceID == providerID && a.ToolName == toolName {
			f.toolApprovals = slices.Delete(f.toolApprovals, i, i+1)
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeBackend) RevokeSessionToolApproval(_ context.Context, sessionID domain.ProviderSessionID, toolName string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, a := range f.sessionToolApprovals {
		if a.SessionID == sessionID && a.ToolName == toolName {
			f.sessionToolApprovals = slices.Delete(f.sessionToolApprovals, i, i+1)
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeBackend) ResetProjectToolApprovals(_ context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.toolApprovals[:0]
	var removed int64
	for _, a := range f.toolApprovals {
		matchProject := projectID == "" || a.ProjectID == projectID
		matchProvider := providerID == "" || a.ProviderInstanceID == providerID
		if matchProject && matchProvider {
			removed++
			continue
		}
		kept = append(kept, a)
	}
	f.toolApprovals = kept
	keptSession := f.sessionToolApprovals[:0]
	for _, a := range f.sessionToolApprovals {
		matchProject := projectID == "" || a.ProjectID == projectID
		matchProvider := providerID == "" || a.ProviderInstanceID == providerID
		if matchProject && matchProvider {
			continue
		}
		keptSession = append(keptSession, a)
	}
	f.sessionToolApprovals = keptSession
	return removed, nil
}

func (f *fakeBackend) ListPeerLinks(_ context.Context, _ bool) ([]domain.PeerLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peerLinksErr != nil {
		return nil, f.peerLinksErr
	}
	return slices.Clone(f.peerLinks), nil
}

func (f *fakeBackend) ListTerminals(_ context.Context, threadID domain.ThreadID) ([]domain.TerminalSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snaps := f.terminals[threadID]
	out := make([]domain.TerminalSession, len(snaps))
	for i, s := range snaps {
		out[i] = s.Session
	}
	return out, nil
}

func (f *fakeBackend) OpenTerminal(_ context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminalOpens = append(f.terminalOpens, in)
	if f.terminals == nil {
		f.terminals = make(map[domain.ThreadID][]domain.TerminalSnapshot)
	}
	snaps := f.terminals[in.ThreadID]
	if in.TerminalID != "" {
		for _, s := range snaps {
			if s.Session.ID == in.TerminalID {
				return s, nil
			}
		}
		return domain.TerminalSnapshot{}, fmt.Errorf("terminal %s not found", in.TerminalID)
	}
	if !in.CreateNew {
		for _, s := range snaps {
			if s.Session.Status == domain.TerminalStatusRunning {
				return s, nil
			}
		}
	}
	f.terminalSeq++
	id := domain.TerminalID(fmt.Sprintf("term_%d", f.terminalSeq))
	now := time.Now().UTC()
	snap := domain.TerminalSnapshot{
		Session: domain.TerminalSession{
			ID:        id,
			ThreadID:  in.ThreadID,
			Label:     fmt.Sprintf("Terminal #%d", f.terminalSeq),
			Workdir:   in.Workdir,
			Shell:     in.Shell,
			PID:       10000 + f.terminalSeq,
			Status:    domain.TerminalStatusRunning,
			Cols:      in.Cols,
			Rows:      in.Rows,
			CreatedAt: now,
			UpdatedAt: now,
		},
	}
	f.terminals[in.ThreadID] = append(snaps, snap)
	return snap, nil
}

func (f *fakeBackend) WriteTerminal(_ context.Context, in domain.TerminalWriteInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminalWrites = append(f.terminalWrites, in)
	return nil
}

func (f *fakeBackend) ResizeTerminal(_ context.Context, in domain.TerminalResizeInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminalResizes = append(f.terminalResizes, in)
	return nil
}

func (f *fakeBackend) CloseTerminal(_ context.Context, in domain.TerminalCloseInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminalCloses = append(f.terminalCloses, in)
	snaps := f.terminals[in.ThreadID]
	f.terminals[in.ThreadID] = slices.DeleteFunc(snaps, func(s domain.TerminalSnapshot) bool {
		return s.Session.ID == in.TerminalID
	})
	return nil
}
func (f *fakeBackend) DiscoverProviderModels(context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discoverModelCalls++
	if len(f.discoveredProviders) > 0 {
		out := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(f.discoveredProviders))
		for k, v := range f.discoveredProviders {
			out[k] = v
		}
		return out
	}
	out := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(f.providers))
	for _, p := range f.providers {
		out[p.InstanceID] = p
	}
	return out
}

func (f *fakeBackend) DefaultConfig() config.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := config.DefaultConfig("")
	if f.defaultTheme != "" {
		cfg.Defaults.Theme = f.defaultTheme
	}
	cfg.TUI = f.tuiConfig
	if f.managedPolicy.Active {
		cfg = f.managedPolicy.Apply(cfg)
	}
	return cfg
}

func (f *fakeBackend) SetTheme(_ context.Context, theme string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSaveTheme != nil {
		return f.failSaveTheme
	}
	f.savedThemes = append(f.savedThemes, theme)
	f.defaultTheme = theme
	return nil
}

func (f *fakeBackend) SetToolCallVisibility(_ context.Context, visibility string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSaveToolCallVisibility != nil {
		return f.failSaveToolCallVisibility
	}
	f.savedToolCallVisibilities = append(f.savedToolCallVisibilities, visibility)
	f.tuiConfig.ToolCallVisibility = visibility
	return nil
}

func (f *fakeBackend) SetHiddenTags(_ context.Context, tags []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSaveHiddenTags != nil {
		return f.failSaveHiddenTags
	}
	cloned := slices.Clone(tags)
	f.savedHiddenTags = append(f.savedHiddenTags, cloned)
	f.tuiConfig.HiddenTags = cloned
	return nil
}

func (f *fakeBackend) MoveThread(_ context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	shells := make([]domain.ThreadShell, 0, len(f.threads))
	for _, p := range f.threads {
		shells = append(shells, domain.BuildThreadShell(*p))
	}
	orders, err := domain.PlanThreadMove(shells, threadID, direction)
	for _, order := range orders {
		f.threads[order.ThreadID].Thread.ManualOrder = order.Order
	}
	return err
}

func (f *fakeBackend) EditQueuedRun(_ context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failEditQueued != nil {
		return domain.ThreadProjection{}, f.failEditQueued
	}
	p, ok := f.threads[input.ThreadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", input.ThreadID)
	}
	f.editedQueuedRuns = append(f.editedQueuedRuns, input)
	return *p, nil
}

func (f *fakeBackend) WriteTempSecret(_ context.Context, value string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWriteTempSecret != nil {
		return "", f.failWriteTempSecret
	}
	if f.tempSecrets == nil {
		f.tempSecrets = make(map[string]string)
	}
	path := fmt.Sprintf("/tmp/xocode-test-secrets/secret-%d", len(f.tempSecrets)+1)
	f.tempSecrets[path] = value
	return path, nil
}

func (f *fakeBackend) DeleteTempSecret(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedTempSecrets = append(f.deletedTempSecrets, path)
	delete(f.tempSecrets, path)
	return nil
}

func (f *fakeBackend) InspectWorkspaceGit(_ context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gitStatusHits++
	if f.gitStatus.RepoRoot != "" || f.gitStatus.Branch != "" {
		return f.gitStatus, nil
	}
	return checkpoint.WorkspaceGitStatus{RepoRoot: workdir, Branch: "main", BaseBranch: "main"}, nil
}

func (f *fakeBackend) UncommittedDiff(_ context.Context, _ string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uncommittedDiffHits++
	f.uncommittedDiffWS = append(f.uncommittedDiffWS, ignoreWhitespace)
	return f.uncommittedDiff, nil
}

func (f *fakeBackend) BranchDiff(_ context.Context, _, baseRef string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branchDiffHits++
	f.branchDiffWS = append(f.branchDiffWS, ignoreWhitespace)
	if f.branchDiff.Patch != "" || len(f.branchDiff.Files) > 0 {
		return f.branchDiff, nil
	}
	return checkpoint.DiffResult{FromRef: baseRef, ToRef: "HEAD"}, nil
}

func (f *fakeBackend) RecentCommits(_ context.Context, _ string, _ int) ([]checkpoint.GitCommitSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentCommitsHits++
	return append([]checkpoint.GitCommitSummary(nil), f.recentCommits...), nil
}

func (f *fakeBackend) CommitDiff(_ context.Context, _, sha string, ignoreWhitespace bool) (checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitDiffHits = append(f.commitDiffHits, sha)
	f.commitDiffWS = append(f.commitDiffWS, ignoreWhitespace)
	if d, ok := f.commitDiffs[sha]; ok {
		return d, nil
	}
	return checkpoint.DiffResult{ToRef: sha}, nil
}

func (f *fakeBackend) ReadDiffFileContents(_ context.Context, workdir, ref, path string) (checkpoint.DiffFileContents, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffFileHits = append(f.diffFileHits, ref+":"+path)
	f.diffFileWorkdirs = append(f.diffFileWorkdirs, workdir)
	if f.failDiffFileContent != nil {
		return checkpoint.DiffFileContents{}, f.failDiffFileContent
	}
	if c, ok := f.diffFileContents[workdir+":"+ref+":"+path]; ok {
		return c, nil
	}
	if c, ok := f.diffFileContents[ref+":"+path]; ok {
		return c, nil
	}
	if c, ok := f.diffFileContents[path]; ok {
		return c, nil
	}
	return checkpoint.DiffFileContents{Path: path}, nil
}

func (f *fakeBackend) ListWorkflows(_ context.Context, projectID domain.ProjectID) ([]WorkflowOverview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listWorkflowsCalls++
	return append([]WorkflowOverview(nil), f.workflows[projectID]...), nil
}

func (f *fakeBackend) ListWorkflowDefs(_ context.Context, projectID domain.ProjectID) ([]WorkflowDefinition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowDefinition(nil), f.workflowDefs[projectID]...), nil
}

func (f *fakeBackend) StartWorkflow(_ context.Context, projectID domain.ProjectID, name string, _ map[string]any) (WorkflowOverview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startedWorkflows = append(f.startedWorkflows, name)
	overview := WorkflowOverview{
		Run: domain.WorkflowRun{
			ID:           domain.WorkflowRunID(fmt.Sprintf("wfr_started_%d", len(f.startedWorkflows))),
			ProjectID:    projectID,
			WorkflowName: name,
			Title:        name,
			Status:       domain.WorkflowRunCompleted,
		},
	}
	if f.workflows == nil {
		f.workflows = make(map[domain.ProjectID][]WorkflowOverview)
	}
	f.workflows[projectID] = append([]WorkflowOverview{overview}, f.workflows[projectID]...)
	return overview, nil
}

func (f *fakeBackend) CancelWorkflow(_ context.Context, runID domain.WorkflowRunID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelledWorkflows = append(f.cancelledWorkflows, runID)
	for pid, list := range f.workflows {
		for i := range list {
			if list[i].Run.ID == runID {
				list[i].Run.Status = domain.WorkflowRunCancelled
				f.workflows[pid] = list
				return nil
			}
		}
	}
	return nil
}

func (f *fakeBackend) AnswerWorkflowAsk(_ context.Context, input AnswerWorkflowAskInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answeredAsks = append(f.answeredAsks, input)
	for pid, list := range f.workflows {
		for i := range list {
			if list[i].Run.ID == input.RunID {
				for j := range list[i].Asks {
					if list[i].Asks[j].ID == input.AskID {
						list[i].Asks[j].Status = domain.WorkflowAskAnswered
						list[i].Asks[j].Choice = input.Choice
					}
				}
			}
		}
		f.workflows[pid] = list
	}
	return nil
}

func (f *fakeBackend) ResumeWorkflow(_ context.Context, runID domain.WorkflowRunID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumedWorkflows = append(f.resumedWorkflows, runID)
	return nil
}

func (f *fakeBackend) Doctor(_ context.Context, fix bool) (DoctorReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doctorCalls = append(f.doctorCalls, fix)
	if f.doctorErr != nil {
		return DoctorReport{}, f.doctorErr
	}
	report := f.doctorReport
	if fix {
		report.Fix.Applied = true
		report.Fix.Vacuumed = true
	}
	return report, nil
}

func (f *fakeBackend) SignalProcess(_ context.Context, in service.SignalProcessInput) (service.SignalProcessResult, error) {
	f.mu.Lock()
	f.signalProcessCalls = append(f.signalProcessCalls, in)
	fn := f.signalProcessFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return service.SignalProcessResult{PID: in.PID, Signal: in.Signal, Signaled: true}, nil
}

func (f *fakeBackend) PrepareTriage(_ context.Context) (TriageBundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triageCalls++
	if f.triageErr != nil {
		return TriageBundle{}, f.triageErr
	}
	return f.triageBundle, nil
}

func (f *fakeBackend) ListACPRegistryAgents(_ context.Context) ([]ACPRegistryAgent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listRegistryCalls++
	if f.registryErr != nil {
		return nil, f.registryErr
	}
	return slices.Clone(f.registryAgents), nil
}

func (f *fakeBackend) InstallACPRegistryAgent(_ context.Context, agentID string) (provider.ProbeResult, error) {
	f.mu.Lock()
	fn := f.installAgentFn
	f.installedAgents = append(f.installedAgents, agentID)
	f.mu.Unlock()
	if fn != nil {
		return fn(agentID)
	}
	probe := provider.ProbeResult{
		InstanceID:  domain.ProviderInstanceID(agentID),
		Driver:      domain.DriverACP,
		DisplayName: agentID,
		Installed:   true,
		Available:   true,
	}
	f.mu.Lock()
	f.providers = append(f.providers, probe)
	f.mu.Unlock()
	return probe, nil
}

func (f *fakeBackend) PrepareProviderLogin(_ context.Context, instanceID domain.ProviderInstanceID) (provider.LoginPlan, error) {
	f.mu.Lock()
	fn := f.prepareLoginFn
	f.mu.Unlock()
	if fn != nil {
		return fn(instanceID)
	}
	return provider.LoginPlan{
		InstanceID: instanceID,
		Mode:       "cli",
		Command:    "true",
	}, nil
}

func (f *fakeBackend) AuthenticateProvider(_ context.Context, instanceID domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
	f.mu.Lock()
	fn := f.authenticateFn
	f.mu.Unlock()
	if fn != nil {
		return fn(instanceID, methodID, saveMethod)
	}
	probe := provider.ProbeResult{
		InstanceID: instanceID,
		Available:  true,
		Installed:  true,
	}
	return provider.AuthResult{
		MethodID: methodID,
	}, probe, nil
}

func (f *fakeBackend) SetProviderSecretEnv(_ context.Context, instanceID domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error) {
	f.mu.Lock()
	fn := f.setProviderSecretEnvFn
	f.mu.Unlock()
	if fn != nil {
		return fn(instanceID, envVar, value, methodID, saveMethod)
	}
	return provider.ProbeResult{
		InstanceID: instanceID,
		Available:  true,
		Installed:  true,
	}, nil
}

func (f *fakeBackend) LogoutProvider(_ context.Context, instanceID domain.ProviderInstanceID) (provider.LogoutResult, error) {
	f.mu.Lock()
	fn := f.logoutFn
	f.mu.Unlock()
	if fn != nil {
		return fn(instanceID)
	}
	return provider.LogoutResult{
		LoggedOut: true,
		Probe: provider.ProbeResult{
			InstanceID:   instanceID,
			Installed:    true,
			Available:    false,
			AuthRequired: true,
		},
	}, nil
}

func (f *fakeBackend) Subscribe(context.Context) (<-chan Event, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribeCalls++
	if f.failSubscribe != nil {
		return nil, nil, f.failSubscribe
	}
	ch := make(chan Event, 32)
	f.subs = append(f.subs, ch)
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			for i, c := range f.subs {
				if c == ch {
					f.subs = append(f.subs[:i], f.subs[i+1:]...)
					break
				}
			}
			close(ch)
		})
	}
	return ch, unsub, nil
}

var (
	tickCmdPC      = reflect.ValueOf(tea.Tick(0, nil)).Pointer()
	waitEventCmdPC = reflect.ValueOf(waitForEventCmd(make(chan Event))).Pointer()
)

func isSkippedTestCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return true
	}
	pc := reflect.ValueOf(cmd).Pointer()
	if pc == tickCmdPC || pc == waitEventCmdPC {
		return true
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return false
	}
	name := fn.Name()
	return strings.Contains(name, "waitForEventCmd") ||
		strings.Contains(name, "bubbletea/v2.Tick") ||
		strings.Contains(name, ".Tick.") ||
		strings.Contains(name, "/cursor.Blink") ||
		(strings.Contains(name, "/cursor.") && strings.Contains(name, "Blink"))
}

func runCmd(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if isSkippedTestCmd(cmd) {
		return m
	}
	return drainMsg(t, m, cmd())
}

func TestRunCommandStartsTrustedProjectScriptInNewTerminal(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.projectSettings = config.ResolvedProjectSettings{Scripts: []config.ResolvedProjectScript{
		{ProjectScript: domain.ProjectScript{Name: "test", Command: "go test ./..."}, Source: config.TierProject},
		{ProjectScript: domain.ProjectScript{Name: "deploy", Command: "make deploy"}, Source: config.TierRepo},
	}}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	run := func(name string) {
		next, cmd := m.executeSlashCommand(SlashCommand{Name: "run", Args: []string{name}, Raw: name})
		m = runCmd(t, next, cmd)
	}

	run("missing")
	if m.toastLevel != toastError || !strings.Contains(m.toastText, `Unknown script "missing"`) {
		t.Fatalf("unknown script toast = %q", m.toastText)
	}
	run("deploy")
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "not trusted") {
		t.Fatalf("untrusted script toast = %q", m.toastText)
	}
	run("test")

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.terminalOpens) != 1 || !fb.terminalOpens[0].CreateNew || fb.terminalOpens[0].Label != "test" {
		t.Fatalf("terminal opens = %+v", fb.terminalOpens)
	}
	if len(fb.terminalWrites) != 1 || fb.terminalWrites[0].Data != "go test ./...\n" || m.terminal == nil || fb.terminalWrites[0].TerminalID != m.terminal.session.ID {
		t.Fatalf("terminal writes = %+v", fb.terminalWrites)
	}
}

func drainMsg(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	if msg == nil {
		return m
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, subCmd := range batch {
			m = runCmd(t, m, subCmd)
		}
		return m
	}
	next, cmd := m.Update(msg)
	m = next.(Model)
	if cmd != nil {
		return runCmd(t, m, cmd)
	}
	return m
}

func sendKey(t *testing.T, m Model, key tea.KeyPressMsg) Model {
	t.Helper()
	next, cmd := m.Update(key)
	m = next.(Model)
	return runCmd(t, m, cmd)
}

func press(code rune, mods ...tea.KeyMod) tea.KeyPressMsg {
	msg := tea.KeyPressMsg{Code: code}
	for _, mod := range mods {
		msg.Mod |= mod
	}
	if code == tea.KeySpace {
		msg.Text = " "
	}
	return msg
}

func typed(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func screen(m Model) string {
	return ansi.Strip(m.render())
}

func clickOn(t *testing.T, m Model, label string) Model {
	t.Helper()
	for y, line := range strings.Split(screen(m), "\n") {
		if x := strings.Index(line, label); x >= 0 {
			next, cmd := m.Update(tea.MouseClickMsg{X: ansi.StringWidth(line[:x]), Y: y, Button: tea.MouseLeft})
			return runCmd(t, next.(Model), cmd)
		}
	}
	t.Fatalf("%q is not on screen:\n%s", label, screen(m))
	return m
}

func leader(t *testing.T, m Model, code rune) Model {
	t.Helper()
	m = sendKey(t, m, press('x', tea.ModCtrl))
	return sendKey(t, m, press(code))
}

func typeText(t *testing.T, m Model, s string) Model {
	t.Helper()
	for _, r := range s {
		m = sendKey(t, m, typed(r))
	}
	return m
}

func bootModel(t *testing.T, fb *fakeBackend, width, height int) Model {
	t.Helper()
	return bootWithOptions(t, fb, width, height, WithInitialThread("thr_1"))
}

func bootWithOptions(t *testing.T, fb *fakeBackend, width, height int, opts ...Option) Model {
	t.Helper()
	m := NewModel(fb, append([]Option{WithWorkspaceGit(fb)}, opts...)...)
	next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = next.(Model)
	m = runCmd(t, m, m.Init())
	return m
}

func TestHomeResolvesTheDefaultAfterProviderDiscovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		explicit bool
		manual   bool
	}{
		{name: "implicit default"},
		{name: "launch override", explicit: true},
		{name: "manual selection", manual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBackend()
			fb.providers = fb.providers[:2]
			fb.providers[0].Available = false
			want := fb.providers[1].InstanceID
			opts := []Option{WithWorkspaceGit(fb)}
			if tc.explicit {
				want = fb.providers[0].InstanceID
				opts = append(opts, WithInitialDraft(DraftOverrides{ProviderID: want}))
			}
			m := NewModel(fb, opts...)
			defer m.Close()
			m = drainMsg(t, m, snapshotLoadedMsg{snapshot: fb.readSnapshot()})
			if tc.manual {
				want = fb.providers[0].InstanceID
				m = typeText(t, m, "/models custom")
				m = sendKey(t, m, press(tea.KeyEnter))
			}
			m = typeText(t, m, "Check configuration")
			m = runCmd(t, m, m.loadProvidersCmd())
			sendKey(t, m, press(tea.KeyEnter))
			if len(fb.createdInputs) != 1 {
				t.Fatalf("expected one submitted draft, got %+v", fb.createdInputs)
			}
			if got := fb.createdInputs[0].ModelSelection; got.InstanceID != want || tc.manual && got.Model != "custom" {
				t.Fatalf("got %+v, expected provider %s and any explicit selection preserved", got, want)
			}
		})
	}
}

func TestStartupLoadThreadSelectionAndResponsiveResize(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	m = typeText(t, m, "draft in progress")
	m = runCmd(t, m, m.Init())
	if !m.IsDraftMode() || m.ActiveThreadID() != "" || len(fb.readThreads) > 0 {
		t.Fatalf("opening Home selected a saved thread")
	}
	if !strings.Contains(screen(m), "draft in progress") {
		t.Fatal("loading the threads removed text entered on Home")
	}
	m = leader(t, m, 'l')
	inbox := screen(m)
	if !strings.Contains(inbox, "Implement TUI") || !strings.Contains(inbox, "Fix SQLite WAL lock") || strings.Contains(inbox, "Hidden Subagent Thread") {
		t.Fatalf("threads dialog shows unexpected threads:\n%s", inbox)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if !strings.Contains(screen(m), "draft in progress") || strings.Contains(screen(m), "Fix SQLite WAL lock") {
		t.Fatal("closing the threads dialog did not restore the Home draft")
	}
	m = leader(t, m, 'l')
	m = typeText(t, m, "SQLite")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected thread switch to thr_2, got %q", m.ActiveThreadID())
	}
	if !strings.Contains(screen(m), "SQLite busy_timeout increased") {
		t.Errorf("expected thr_2 timeline message after selection")
	}

	sizes := [][2]int{{160, 45}, {100, 30}, {80, 24}, {44, 14}}
	for _, sz := range sizes {
		next, _ := m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		m = next.(Model)
		v := screen(m)
		if strings.TrimSpace(v) == "" {
			t.Fatalf("empty view at size %dx%d", sz[0], sz[1])
		}
		assertStrictFrameBounds(t, "conversation", v, sz[0], sz[1])
		if !strings.Contains(v, "SQLite busy_timeout") {
			t.Errorf("transcript missing at %dx%d:\n%s", sz[0], sz[1], v)
		}
		if (sz[0] > 120) != strings.Contains(v, "• xocode") {
			t.Errorf("sidebar visibility is wrong at %dx%d:\n%s", sz[0], sz[1], v)
		}
	}

	pending := m.loadThreadCmd(m.ActiveThreadID())
	m = leader(t, m, 'n')
	m = typeText(t, m, "another draft")
	m = runCmd(t, m, pending)
	if m.ActiveThreadID() != "" || !strings.Contains(screen(m), "another draft") {
		t.Fatal("a late thread load displaced the Home draft")
	}
}

func TestStartupOpenThreadPicker(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithOpenThreadPicker(true))
	defer m.Close()

	if len(m.dialogs) == 0 {
		t.Fatalf("expected thread picker dialog to open on startup")
	}
	v := screen(m)
	if !strings.Contains(v, "Implement TUI") || !strings.Contains(v, "Fix SQLite WAL lock") {
		t.Fatalf("expected thread picker dialog to list threads:\n%s", v)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected Escape to close thread picker dialog")
	}

	snap, err := fb.LoadSnapshot(context.Background())
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	m = drainMsg(t, m, snapshotLoadedMsg{snapshot: snap})
	if len(m.dialogs) != 0 {
		t.Fatalf("expected subsequent snapshot not to reopen thread picker")
	}

	withThread := bootWithOptions(t, newFakeBackend(), 120, 36, WithInitialThread("thr_1"), WithOpenThreadPicker(true))
	defer withThread.Close()
	if withThread.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected active thread thr_1, got %q", withThread.ActiveThreadID())
	}
	if len(withThread.dialogs) != 0 {
		t.Fatalf("expected thread picker not to open when an initial thread is set")
	}
}

func drainQueuedEvents(t *testing.T, m Model) Model {
	t.Helper()
	for {
		select {
		case ev, ok := <-m.sub.channel():
			m = drainMsg(t, m, backendEventMsg{event: ev, ok: ok})
			if !ok {
				return m
			}
		default:
			return m
		}
	}
}

func TestStartupKeepsUpdatesCommittedWhileLoadingState(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{{
		ID: "req_startup", ThreadID: "thr_2", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending, Prompt: "Continue?",
	}}
	var once sync.Once
	fb.afterSnapshot = func() {
		once.Do(func() {
			fb.mu.Lock()
			fb.threads["thr_2"].RuntimeRequests[0].Status = domain.RuntimeRequestResolved
			resolved := *fb.threads["thr_2"]
			fb.mu.Unlock()
			fb.pushEvent(Event{Type: EventThreadUpdated, ThreadID: "thr_2", Projection: &resolved})
		})
	}
	m := bootWithOptions(t, fb, 160, 45)
	defer m.Close()
	m = drainQueuedEvents(t, m)

	m = leader(t, m, 'l')
	if line := screenLine(m, "Fix SQLite WAL lock"); strings.Contains(line, "Approval") {
		t.Fatalf("the approval was answered during startup but the thread list still shows %q", strings.TrimSpace(line))
	}
}

func TestLiveStreamingEventUpdatesTimelineAndBadges(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	runID := domain.RunID("run_live_1")
	proj := *m.ActiveProjection()
	proj.Runs = append(proj.Runs, domain.Run{
		ID:       runID,
		ThreadID: proj.Thread.ID,
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})
	proj.TurnItems = append(proj.TurnItems, domain.TurnItem{
		ID:        "itm_stream_1",
		Type:      domain.TurnItemAssistantMessage,
		ThreadID:  proj.Thread.ID,
		Ordinal:   5,
		Status:    domain.TurnItemStatusRunning,
		Streaming: true,
		Text:      "Streaming delta: refactoring viewport render loop...",
	})

	fb.pushEvent(Event{
		Type:       EventThreadUpdated,
		ThreadID:   proj.Thread.ID,
		Projection: &proj,
	})

	ch := m.sub.channel()
	if ch == nil {
		t.Fatalf("expected active subscription channel")
	}
	evMsg := waitForEventCmd(ch)()
	next, _ := m.Update(evMsg)
	m = next.(Model)

	view := screen(m)
	if !strings.Contains(view, "Streaming delta: refactoring viewport render loop...") {
		t.Errorf("expected streaming text in timeline view")
	}
	if !strings.Contains(view, "esc interrupt") {
		t.Errorf("expected the live run to offer an interrupt:\n%s", view)
	}
}

func TestDelayedThreadReadKeepsNewerLiveUpdate(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{ID: "run_live", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning})
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	delayed := m.loadThreadCmd("thr_1")()
	fb.mu.Lock()
	live := fb.threads["thr_1"]
	live.Runs[len(live.Runs)-1].Status = domain.RunStatusCompleted
	live.TurnItems = append(live.TurnItems, domain.TurnItem{
		ID: "itm_live_final", Type: domain.TurnItemAssistantMessage, ThreadID: "thr_1", Ordinal: 99,
		Status: domain.TurnItemStatusCompleted, Text: "live final reply",
	})
	completed := *live
	fb.mu.Unlock()
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_1", Projection: &completed}})
	assertScreen(t, m, []string{"live final reply"}, []string{"esc interrupt"})

	m = drainMsg(t, m, delayed)
	assertScreen(t, m, []string{"live final reply"}, []string{"esc interrupt"})
}

func TestSendMessageSlashCommandsQueueingAndSteering(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	m = typeText(t, m, "Add unit tests for parser")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].DispatchMode != "" {
		t.Fatalf("expected automatic delivery on Enter, got %+v", fb.sentMessages)
	}

	activeRunID := domain.RunID("run_active_2")
	fb.mu.Lock()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID:       activeRunID,
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd(m.ActiveThreadID()))

	m = typeText(t, m, "Steer active turn by default")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 2 || fb.sentMessages[1].DispatchMode != "" {
		t.Fatalf("expected automatic delivery on Enter during a run, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "Follow up after this turn")
	m = leader(t, m, tea.KeyEnter)
	if len(fb.sentMessages) != 3 || fb.sentMessages[2].DispatchMode != domain.DispatchQueueAfterActive {
		t.Fatalf("expected queued message on Alt+Enter alternate send, got %+v", fb.sentMessages)
	}

	m = runCmd(t, m, m.loadThreadCmd(m.ActiveThreadID()))
	if !strings.Contains(screen(m), "1 queued · Follow up after this turn") {
		t.Errorf("expected the queued prompt above the composer:\n%s", screen(m))
	}

	m = typeText(t, m, "/steer focus on edge cases first")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 4 || fb.sentMessages[3].DispatchMode != domain.DispatchSteerActive || fb.sentMessages[3].Text != "focus on edge cases first" {
		t.Fatalf("expected steer dispatch, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "/stop enough for now")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.interruptedRuns) != 1 || fb.interruptedRuns[0] != activeRunID {
		t.Fatalf("expected interrupt on %s, got %+v", activeRunID, fb.interruptedRuns)
	}

	m = typeText(t, m, "/mode auto-edit")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.runtimeModeSets) != 1 || fb.runtimeModeSets[0] != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("expected RuntimeModeAutoAcceptEdits, got %+v", fb.runtimeModeSets)
	}

	m = typeText(t, m, "/mode plan")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.interactionSets) != 1 || fb.interactionSets[0] != domain.InteractionModePlan {
		t.Fatalf("expected InteractionModePlan, got %+v", fb.interactionSets)
	}

	fb.mu.Lock()
	for i := range fb.threads["thr_1"].Runs {
		fb.threads["thr_1"].Runs[i].Status = domain.RunStatusInterrupted
	}
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd(m.ActiveThreadID()))

	m = typeText(t, m, "/model claude-opus-4")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "claude-opus-4" {
		t.Fatalf("expected model switch to claude-opus-4, got %+v", fb.modelSelections)
	}

	m = typeText(t, m, "/provider codex gpt-5-codex")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches) != 1 || fb.providerSwitches[0].InstanceID != "codex" || fb.providerSwitches[0].Model != "gpt-5-codex" {
		t.Fatalf("expected provider switch to codex/gpt-5-codex, got %+v", fb.providerSwitches)
	}

	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.diffThreadHits) == 0 {
		t.Fatalf("expected /diff to invoke DiffThread")
	}
	if !strings.Contains(screen(m), "+ after") {
		t.Errorf("expected the thread diff in the diff viewer, got:\n%s", screen(m))
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	m = typeText(t, m, "/help")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(screen(m), helpIntro) {
		t.Fatalf("expected the help dialog, got:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if strings.Contains(screen(m), helpIntro) {
		t.Fatalf("expected help closed on Esc")
	}

	m = typeText(t, m, "/fork experiment branch")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.forkInputs) != 1 || fb.forkInputs[0].Title != "experiment branch" {
		t.Fatalf("expected fork call, got %+v", fb.forkInputs)
	}
	if m.ActiveThreadID() != "thr_fork_1" {
		t.Fatalf("expected active thread switched to thr_fork_1, got %q", m.ActiveThreadID())
	}
}

func showThread(t *testing.T, fb *fakeBackend, m Model, change func(*domain.ThreadProjection)) Model {
	t.Helper()
	fb.mu.Lock()
	change(fb.threads["thr_1"])
	fb.mu.Unlock()
	return runCmd(t, m, m.loadThreadCmd("thr_1"))
}

func fakeClock(m Model) (Model, func()) {
	now := time.Now()
	m.now = func() time.Time { return now }
	return m, func() { now = now.Add(time.Second) }
}

func TestPermissionPromptReplacesTheComposerUntilAnswered(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)
	m = typeText(t, m, "keep this draft")

	toolID := domain.TurnItemID("itm_tool")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = append(p.TurnItems, domain.TurnItem{ID: toolID, Type: domain.TurnItemCommandExecution, Ordinal: 99, Status: domain.TurnItemStatusRunning, Command: "rm -rf build/cache"})
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_approve", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &toolID, Prompt: "Allow this command?",
			Options: []domain.ApprovalOption{
				{Decision: domain.ApprovalAccept, Label: "Allow once"},
				{Decision: domain.ApprovalDecline, Label: "Deny"},
			},
			ResponseCapability: domain.RuntimeRequestResponseCapability{Type: "live", SupportsFeedback: true},
		}}
	})
	assertScreen(t, m, []string{"Permission required", "Allow this command?", "$ rm -rf build/cache", "Allow once", "Deny"}, []string{"keep this draft"})

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 0 {
		t.Fatalf("an enter typed as the prompt appeared must not approve, got %+v", fb.requestResponses)
	}
	tick()
	m = typeText(t, m, "1y")
	if len(fb.requestResponses) != 0 {
		t.Fatalf("typed characters must not answer an approval, got %+v", fb.requestResponses)
	}

	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "only inside tmp")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 1 {
		t.Fatalf("expected one response, got %+v", fb.requestResponses)
	}
	got := fb.requestResponses[0]
	if got.RequestID != "req_approve" || got.Decision == nil || *got.Decision != domain.ApprovalDecline || got.Feedback != "only inside tmp" {
		t.Fatalf("unexpected approval response: %+v", got)
	}
	assertScreen(t, m, []string{"keep this draft"}, []string{"Permission required"})
	if m.composer.Value() != "keep this draft" {
		t.Fatalf("answering a prompt must leave the draft alone, got %q", m.composer.Value())
	}
}

func TestPermissionPromptShowsEachFactOnceWithWorkspacePaths(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	path := m.activeWorkspaceDir() + "/internal/greet.go"

	toolID := domain.TurnItemID("itm_edit")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = append(p.TurnItems, domain.TurnItem{
			ID: toolID, Type: domain.TurnItemFileChange, Ordinal: 99, Status: domain.TurnItemStatusRunning, ToolName: "Edit",
			Edits: []domain.TextEdit{{Path: path, Old: "hello", New: "goodbye"}},
		})
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_edit", ThreadID: "thr_1", Kind: domain.RequestKindFileChange, Status: domain.RuntimeRequestPending,
			ToolItemID: &toolID, Prompt: "Edit: " + path, Reason: "Writes outside the sandbox",
		}}
	})
	view := screen(m)
	if got := strings.Count(view, "internal/greet.go"); got != 1 {
		t.Fatalf("expected the edited file to be named once, got %d:\n%s", got, view)
	}
	assertScreen(t, m, []string{"← Edit internal/greet.go", "goodbye", "Writes outside the sandbox"}, []string{m.activeWorkspaceDir() + "/internal", "Edit: internal"})

	commandID := domain.TurnItemID("itm_cmd")
	command := `/bin/bash -lc "cat greet.go"`
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{ID: commandID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: command}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_cmd", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &commandID, Prompt: codex.FormatCommandApprovalPrompt(command, m.activeWorkspaceDir(), &codex.NetworkApprovalContext{Protocol: "https", Host: "example.com"}, codex.PermissionProfile{}),
		}}
	})
	_, prompt, _ := strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, command); got != 1 {
		t.Fatalf("expected the command to be shown once in the prompt, got %d:\n%s", got, prompt)
	}
	assertScreen(t, m, []string{"network https example.com"}, []string{"cwd "})

	grantID := domain.TurnItemID("itm_grant")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{ID: grantID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: "docker network ls /outside/x write"}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_grant", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &grantID, Prompt: codex.FormatCommandApprovalPrompt("docker network ls /outside/x write", m.activeWorkspaceDir(), nil, codex.PermissionProfile{
				FileSystem: &codex.FileSystemPermissions{Write: []string{"/outside/x"}}, Network: &codex.NetworkPermissions{Enabled: true},
			}),
		}}
	})
	_, prompt, _ = strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, "network"); got != 2 {
		t.Fatalf("expected the network grant to be shown next to the command that mentions network, got %d:\n%s", got, prompt)
	}
	assertScreen(t, m, []string{"write /outside/x"}, []string{"cwd "})

	heredocID := domain.TurnItemID("itm_heredoc")
	heredoc := "cat <<EOF\nhello from line two\nEOF"
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{ID: heredocID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: heredoc}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_heredoc", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &heredocID, Prompt: codex.FormatCommandApprovalPrompt(heredoc, m.activeWorkspaceDir(), nil, codex.PermissionProfile{}),
		}}
	})
	_, prompt, _ = strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, "hello from line two"); got != 1 {
		t.Fatalf("expected every line of a multi-line command to be shown once, got %d:\n%s", got, prompt)
	}

	spoofID := domain.TurnItemID("itm_spoof")
	spoof := "cat <<EOF\nx\nalso grants write /etc\nEOF"
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{ID: spoofID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: spoof}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_spoof", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &spoofID, Prompt: codex.FormatCommandApprovalPrompt(spoof, m.activeWorkspaceDir(), nil, codex.PermissionProfile{
				FileSystem: &codex.FileSystemPermissions{Write: []string{"/etc"}}, Network: &codex.NetworkPermissions{Enabled: true},
			}),
		}}
	})
	_, prompt, _ = strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, "also grants write /etc"); got != 2 {
		t.Fatalf("expected the write grant to be listed apart from the command that quotes it, got %d:\n%s", got, prompt)
	}
	assertScreen(t, m, []string{"also grants network"}, []string{"cwd "})

	paddedID := domain.TurnItemID("itm_padded")
	padded := "cat <<EOF\n" + strings.Repeat("padding line\n", 22) + "EOF"
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{ID: paddedID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: padded}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_padded", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			ToolItemID: &paddedID, Prompt: codex.FormatCommandApprovalPrompt(padded, m.activeWorkspaceDir(), nil, codex.PermissionProfile{
				FileSystem: &codex.FileSystemPermissions{Write: []string{"/etc"}},
			}),
		}}
	})
	if _, prompt, _ = strings.Cut(screen(m), "Permission required"); !strings.Contains(prompt, "also grants write /etc") {
		t.Fatalf("expected the write grant on the first screen however long the command is:\n%s", prompt)
	}

	changesID := domain.TurnItemID("itm_changes")
	workspace := m.activeWorkspaceDir()
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{{
			ID: changesID, Type: domain.TurnItemFileChange, Status: domain.TurnItemStatusRunning,
			FileChanges: []domain.FileChangeDetail{{Operation: "update", Path: workspace + "/a.go"}, {Operation: "update", Path: workspace + "/b.go"}},
		}}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_changes", ThreadID: "thr_1", Kind: domain.RequestKindFileChange, Status: domain.RuntimeRequestPending,
			ToolItemID: &changesID, Prompt: "update " + workspace + "/a.go\nupdate " + workspace + "/b.go\nwrite /w",
		}}
	})
	_, prompt, _ = strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, "update b.go"); got != 1 || !strings.Contains(prompt, "write /w") {
		t.Fatalf("expected each changed file once next to the write grant, got %d:\n%s", got, prompt)
	}

	patchID := domain.TurnItemID("itm_patch")
	patch := []codex.FileUpdateChange{
		{Path: workspace + "/b.go", Kind: codex.PatchChangeKind{Type: "update"}, Diff: "@@ -1 +1 @@\n-before b\n+after b\n"},
		{Path: workspace + "/a.go", Kind: codex.PatchChangeKind{Type: "update"}, Diff: "@@ -1 +1 @@\n-before a\n+after a\n"},
	}
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.TurnItems = []domain.TurnItem{codexFileChangeItem(patchID, patch)}
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_patch", ThreadID: "thr_1", Kind: domain.RequestKindFileChange, Status: domain.RuntimeRequestPending,
			ToolItemID: &patchID, Prompt: codex.FormatFileChangeApprovalPrompt("/w", patch),
		}}
	})
	_, prompt, _ = strings.Cut(screen(m), "Permission required")
	if got := strings.Count(prompt, "b.go"); got != 1 || !strings.Contains(prompt, "after b") || !strings.Contains(prompt, "write /w") {
		t.Fatalf("expected each file Codex changes once next to its diff and the write grant, got %d:\n%s", got, prompt)
	}
}

func TestPermissionPromptShowsTheGrantsAndWhatTheyAreForOnTheFirstScreen(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	workspace := m.activeWorkspaceDir()
	padded := "cat <<EOF\n" + strings.Repeat("padding line\n", 22) + "EOF"
	manyFiles := make([]codex.FileUpdateChange, 20)
	for i := range manyFiles {
		manyFiles[i] = codex.FileUpdateChange{Path: fmt.Sprintf("%s/pkg/file%02d.go", workspace, i), Kind: codex.PatchChangeKind{Type: "update"}, Diff: "@@ -1 +1 @@\n-x\n+y\n"}
	}
	manyGrants := make([]string, 20)
	grantLines := make([]string, len(manyGrants))
	for i := range manyGrants {
		manyGrants[i] = fmt.Sprintf("/grants/dir%02d", i)
		grantLines[i] = "also grants write " + manyGrants[i]
	}
	itemID := domain.TurnItemID("itm_asked")
	for _, tc := range []struct {
		name    string
		item    *domain.TurnItem
		request domain.RuntimeRequest
		first   []string
		ordered []string
	}{{
		name: "subagent command",
		request: domain.RuntimeRequest{Kind: domain.RequestKindCommand, Prompt: `Subagent "worker": ` + codex.FormatCommandApprovalPrompt(padded, workspace, nil, codex.PermissionProfile{
			FileSystem: &codex.FileSystemPermissions{Write: []string{"/etc"}},
		})},
		first: []string{"also grants write /etc", "cat <<EOF"},
	}, {
		name: "long read grant",
		item: &domain.TurnItem{ID: itemID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: padded},
		request: domain.RuntimeRequest{Kind: domain.RequestKindCommand, ToolItemID: &itemID, Prompt: codex.FormatCommandApprovalPrompt(padded, workspace, nil, codex.PermissionProfile{
			FileSystem: &codex.FileSystemPermissions{Read: []string{"/" + strings.Repeat("very-long-directory/", 40)}, Write: []string{"/etc"}},
		})},
		first: []string{"also grants write /etc", "$ cat <<EOF"},
	}, {
		name:    "many changed files",
		item:    new(codexFileChangeItem(itemID, manyFiles)),
		request: domain.RuntimeRequest{Kind: domain.RequestKindFileChange, ToolItemID: &itemID, Prompt: codex.FormatFileChangeApprovalPrompt("/outside", manyFiles)},
		first:   []string{"write /outside", "pkg/file00.go"},
	}, {
		name: "many grants",
		item: &domain.TurnItem{ID: itemID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: "make deploy"},
		request: domain.RuntimeRequest{Kind: domain.RequestKindCommand, ToolItemID: &itemID, Prompt: codex.FormatCommandApprovalPrompt("make deploy", workspace, nil, codex.PermissionProfile{
			FileSystem: &codex.FileSystemPermissions{Write: manyGrants},
		})},
		first:   []string{grantLines[0], "↑↓ scroll"},
		ordered: slices.Concat(grantLines, []string{"$ make deploy"}),
	}} {
		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.TurnItems = nil
			if tc.item != nil {
				p.TurnItems = []domain.TurnItem{*tc.item}
			}
			request := tc.request
			request.ID, request.ThreadID, request.Status = domain.RuntimeRequestID("req_"+strings.ReplaceAll(tc.name, " ", "_")), "thr_1", domain.RuntimeRequestPending
			p.RuntimeRequests = []domain.RuntimeRequest{request}
		})
		_, prompt, _ := strings.Cut(screen(m), "Permission required")
		for _, want := range tc.first {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s: expected %q before any scrolling:\n%s", tc.name, want, prompt)
			}
		}
		if len(tc.ordered) == 0 {
			continue
		}
		var seen []string
		for range 40 {
			_, shown, _ := strings.Cut(screen(m), "Permission required")
			for line := range strings.SplitSeq(shown, "\n") {
				if !slices.Contains(seen, line) {
					seen = append(seen, line)
				}
			}
			m = sendKey(t, m, press(tea.KeyDown))
		}
		positions := make([]int, len(tc.ordered))
		for i, want := range tc.ordered {
			positions[i] = slices.IndexFunc(seen, func(line string) bool { return strings.Contains(line, want) })
		}
		if slices.Contains(positions, -1) || !slices.IsSorted(positions) {
			t.Errorf("%s: expected %q in that order while scrolling down:\n%s", tc.name, tc.ordered, strings.Join(seen, "\n"))
		}
	}
}

func codexFileChangeItem(id domain.TurnItemID, changes []codex.FileUpdateChange) domain.TurnItem {
	details := make([]domain.FileChangeDetail, len(changes))
	for i, change := range changes {
		details[i] = domain.FileChangeDetail{Operation: change.Kind.Type, Path: change.Path}
	}
	return domain.TurnItem{
		ID: id, Type: domain.TurnItemFileChange, Status: domain.TurnItemStatusRunning, ToolName: "fileChange",
		DiffStr: codex.FormatMultiFilePatch(changes), FileChanges: details,
	}
}

func TestApprovalWithLongReasonLetsTheUserScrollToTheCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		width, height int
		fullscreen    bool
	}{{44, 12, true}, {60, 14, true}, {120, 60, false}} {
		t.Run(fmt.Sprintf("%dx%d fullscreen=%v", tc.width, tc.height, tc.fullscreen), func(t *testing.T) {
			t.Parallel()
			fb := newFakeBackend()
			m := bootModel(t, fb, tc.width, tc.height)
			defer m.Close()
			commandID := domain.TurnItemID("itm_cmd")
			m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
				p.TurnItems = []domain.TurnItem{{ID: commandID, Type: domain.TurnItemCommandExecution, Status: domain.TurnItemStatusRunning, Command: "go test ./internal/parser"}}
				p.RuntimeRequests = []domain.RuntimeRequest{{
					ID: "req_cmd", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending, ToolItemID: &commandID,
					Prompt: "Allow this command?",
					Reason: strings.Repeat("The parser tests need network access to refresh golden fixtures.\n", 16) + "Zanzibar.",
				}}
			})
			if tc.fullscreen {
				m = sendKey(t, m, press('f', tea.ModCtrl))
			}
			view := screen(m)
			if _, dock, _ := strings.Cut(view, "Permission required"); !strings.Contains(dock, "$ go test ./internal/parser") {
				t.Fatalf("the approval dock must show the command before any scrolling:\n%s", view)
			}
			reasonSeen := false
			for range 40 {
				view := screen(m)
				reasonSeen = reasonSeen || strings.Contains(view, "Zanzibar.")
				if !strings.Contains(view, "Allow once") {
					t.Fatalf("the decision buttons must stay on screen while scrolling:\n%s", view)
				}
				m = sendKey(t, m, press(tea.KeyDown))
			}
			if !reasonSeen {
				t.Fatalf("the whole reason must be reachable by scrolling:\n%s", screen(m))
			}
		})
	}
}

func TestQuestionPromptCollectsEveryAnswer(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)
	ask := func(id domain.RuntimeRequestID, questions ...domain.UserInputQuestion) {
		t.Helper()
		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.RuntimeRequests = []domain.RuntimeRequest{{ID: id, ThreadID: "thr_1", Kind: domain.RequestKindUserInput, Status: domain.RuntimeRequestPending, Questions: questions}}
		})
	}

	ask("req_multi",
		domain.UserInputQuestion{ID: "storage", Question: "Which backend?", Required: true, Options: []domain.UserInputQuestionOption{{Label: "SQLite", Value: "sqlite"}, {Label: "Postgres", Value: "postgres"}}},
		domain.UserInputQuestion{ID: "extras", Question: "Which extras?", Required: true, MultiSelect: true, AllowCustomAnswer: true, Options: []domain.UserInputQuestionOption{{Label: "Metrics"}, {Label: "Tracing"}}},
	)
	m = sendKey(t, m, typed('2'))
	m = sendKey(t, m, press(tea.KeySpace))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Which backend?", "Field 1 of 2"}, []string{"Which extras?"})

	tick()
	m = sendKey(t, m, typed('2'))
	assertScreen(t, m, []string{"Which extras?", "Field 2 of 2"}, nil)
	m = sendKey(t, m, press(tea.KeySpace))
	m = sendKey(t, m, typed('3'))
	m = typeText(t, m, "logs")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyTab))
	assertScreen(t, m, []string{"Review your answers", "Metrics, logs"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 1 {
		t.Fatalf("expected the answers to be sent once, got %+v", fb.requestResponses)
	}
	want := domain.UserInputAnswers{"storage": "postgres", "extras": []string{"Metrics", "logs"}}
	if got := fb.requestResponses[0]; got.RequestID != "req_multi" || !reflect.DeepEqual(got.Answers, want) {
		t.Fatalf("unexpected answers: %+v", got)
	}

	ask("req_required", domain.UserInputQuestion{ID: "pick", Question: "Pick at least one", Required: true, MultiSelect: true, Options: []domain.UserInputQuestionOption{{Label: "One"}}})
	tick()
	m = sendKey(t, m, press(tea.KeyTab))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"An answer is required"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.requestResponses) != 1 || !slices.Equal(fb.dismissedRequests, []domain.RuntimeRequestID{"req_required"}) {
		t.Fatalf("expected esc to dismiss the unanswered question, got responses=%+v dismissed=%+v", fb.requestResponses, fb.dismissedRequests)
	}
}

func TestSecretPromptMasksWhatIsTypedAndSendsItAsTheAnswer(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)
	visible := false
	askSecret := func(id domain.RuntimeRequestID, spec domain.SecretRequestSpec) {
		t.Helper()
		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.RuntimeRequests = []domain.RuntimeRequest{{
				ID: id, ThreadID: "thr_1", Kind: domain.RequestKindSecret, Status: domain.RuntimeRequestPending,
				Prompt: spec.Label, Reason: spec.Reason, SecretRequest: &spec,
				ResponseCapability: domain.RuntimeRequestResponseCapability{Type: "live"},
			}}
		})
		tick()
	}

	askSecret("req_token", domain.SecretRequestSpec{Label: "Deploy token", Reason: "Needed to publish the release"})
	m = typeText(t, m, "tok-9f2c")
	assertScreen(t, m, []string{"Deploy token", "Needed to publish the release"}, []string{"tok-9f2c", "Allow once"})
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 1 {
		t.Fatalf("expected the secret to be sent once, got %+v", fb.requestResponses)
	}
	if got := fb.requestResponses[0]; got.RequestID != "req_token" || got.Decision != nil || !reflect.DeepEqual(got.Answers, domain.UserInputAnswers{"value": "tok-9f2c"}) {
		t.Fatalf("unexpected secret response: %+v", got)
	}

	askSecret("req_login", domain.SecretRequestSpec{Label: "Registry login", Reason: "Push the image", Fields: []domain.SecretRequestField{
		{Name: "user", Label: "Username", Secret: &visible},
		{Name: "password", Label: "Password"},
	}})
	m = typeText(t, m, "builder")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "hunter2-pass")
	assertScreen(t, m, []string{"Username", "Password", "builder"}, []string{"hunter2-pass"})
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 2 {
		t.Fatalf("expected both fields to be sent together, got %+v", fb.requestResponses)
	}
	if got := fb.requestResponses[1]; got.RequestID != "req_login" || !reflect.DeepEqual(got.Answers, domain.UserInputAnswers{"user": "builder", "password": "hunter2-pass"}) {
		t.Fatalf("unexpected multi-field response: %+v", got)
	}

	askSecret("req_skip", domain.SecretRequestSpec{Label: "Backup key", Reason: "Restore the archive"})
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Backup key"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.requestResponses) != 2 || !slices.Equal(fb.dismissedRequests, []domain.RuntimeRequestID{"req_skip"}) {
		t.Fatalf("expected an empty secret to stay open and esc to cancel it, got responses=%+v dismissed=%+v", fb.requestResponses, fb.dismissedRequests)
	}
}

func TestFailedSubmitPutsTheTextBack(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	fb.failSend = errors.New("provider offline")
	m = typeText(t, m, "fix the build")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"provider offline"}, nil)
	if m.composer.Value() != "fix the build" {
		t.Fatalf("expected the failed message back in the composer, got %q", m.composer.Value())
	}

	next, pending := m.Update(press(tea.KeyEnter))
	m = typeText(t, next.(Model), "newer")
	m = runCmd(t, m, pending)
	if m.composer.Value() != "newer" {
		t.Fatalf("a late failure must not overwrite newer text, got %q", m.composer.Value())
	}

	m = sendKey(t, m, press('c', tea.ModCtrl))
	fb.failCreate = errors.New("worktree refused")
	m = leader(t, m, 'n')
	m = typeText(t, m, "start fresh")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"worktree refused"}, nil)
	if !m.IsDraftMode() || m.composer.Value() != "start fresh" {
		t.Fatalf("expected the draft prompt back, got %q", m.composer.Value())
	}
}

func TestLargePasteIsSummarizedAndSentInFull(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	log := "/help is not a command here\nsecond line\nthird line"
	next, _ := m.Update(tea.PasteMsg{Content: log})
	m = next.(Model)
	assertScreen(t, m, []string{"[Pasted ~3 lines]"}, []string{"second line"})

	fb.failSend = errors.New("provider offline")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"provider offline", "[Pasted ~3 lines]"}, []string{helpIntro})

	fb.failSend = nil
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) == 0 || fb.sentMessages[len(fb.sentMessages)-1].Text != log {
		t.Fatalf("expected the pasted content to be sent as a message, got %+v", fb.sentMessages)
	}
}

func TestDiffViewerShowsEachSourceAndFollowsNewTurns(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.uncommittedDiff = checkpoint.DiffResult{Patch: onePatch("dirty.go", "@@ -1 +1 @@\n-clean\n+dirtyLine\n")}
	fb.branchDiff = checkpoint.DiffResult{Patch: onePatch("branch.go", "@@ -1 +1 @@\n-base\n+branchLine\n")}
	fb.recentCommits = []checkpoint.GitCommitSummary{{SHA: "deadbeef1234", ShortSHA: "deadbee", Subject: "feat: add diff panel"}}
	fb.commitDiffs = map[string]checkpoint.DiffResult{
		"deadbeef1234": {Patch: onePatch("commit.go", "@@ -1 +1 @@\n-parent\n+commitLine\n")},
	}
	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	expect := func(parts ...string) {
		t.Helper()
		view := screen(m)
		assertStrictFrameBounds(t, "diff", view, 140, 36)
		for _, part := range parts {
			if !strings.Contains(view, part) {
				t.Fatalf("expected %q in the diff viewer, got:\n%s", part, view)
			}
		}
	}
	choose := func(source string) {
		t.Helper()
		m = sendKey(t, m, typed('d'))
		m = typeText(t, m, source)
		m = sendKey(t, m, press(tea.KeyEnter))
	}

	m = leader(t, m, 'd')
	expect("All turns", "internal/tui/app.go", "- before", "+ after")
	if strings.Contains(screen(m), "Ask anything") {
		t.Fatalf("expected the diff viewer to replace the conversation, got:\n%s", screen(m))
	}
	choose("uncommitted")
	expect("Uncommitted changes", "+ dirtyLine")
	choose("branch changes")
	expect("+ branchLine")
	choose("diff panel")
	expect("Commit deadbeef", "+ commitLine")
	choose("turn 1")
	expect("Turn 1", "+ newLine()")

	choose("all turns")
	fb.mu.Lock()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{Patch: onePatch("later.go", "@@ -1 +1 @@\n-old\n+laterLine\n")}
	fb.threads["thr_1"].Checkpoints = append(fb.threads["thr_1"].Checkpoints, domain.Checkpoint{ID: "chk_3", ThreadID: "thr_1", OrdinalWithinScope: 2})
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	expect("+ laterLine")

	m = sendKey(t, m, typed('q'))
	if !strings.Contains(screen(m), "Ask anything") || strings.Contains(screen(m), "+ laterLine") {
		t.Fatalf("expected q to return to the conversation, got:\n%s", screen(m))
	}
}

func TestDiffViewerRollsBackOnlyWhenSafe(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()
	openTurn := func() {
		t.Helper()
		if m.composer.Value() != "" {
			m = sendKey(t, m, press('c', tea.ModCtrl))
		}
		m = typeText(t, m, "/diff chk_2")
		m = sendKey(t, m, press(tea.KeyEnter))
		m = sendKey(t, m, typed('r'))
	}

	m = leader(t, m, 'd')
	m = sendKey(t, m, typed('r'))
	assertScreen(t, m, nil, []string{"Revert Turn 1?"})
	m = sendKey(t, m, press(tea.KeyEscape))

	openTurn()
	assertScreen(t, m, []string{"Revert Turn 1?", "Revert conversation only", "Restore files only", "Revert files and conversation"}, []string{"shared checkout", "local checkout"})
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 1 || fb.rollbackInputs[0].CheckpointID != "chk_1" || fb.rollbackInputs[0].RestoreFiles || !fb.rollbackInputs[0].ShouldRestoreConversation() {
		t.Fatalf("expected the default rollback to keep files, got %+v", fb.rollbackInputs)
	}
	assertScreen(t, m, []string{"Build the Bubble Tea TUI layout."}, []string{"Revert Turn 1?"})
	if !strings.Contains(m.composer.Value(), "Build the Bubble Tea TUI layout.") {
		t.Errorf("expected original prompt restored to composer, got %q", m.composer.Value())
	}

	fb.mu.Lock()
	fb.threads["thr_1"].Thread.WorktreePath = ""
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	openTurn()
	assertScreen(t, m, []string{"shared checkout"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Shared workspace warning", "Force revert files"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 2 || !fb.rollbackInputs[1].RestoreFiles || !fb.rollbackInputs[1].ShouldRestoreConversation() || !fb.rollbackInputs[1].Force {
		t.Fatalf("confirming shared-workspace warning must perform forced file+conversation revert, got %+v", fb.rollbackInputs)
	}

	_ = fb.SwitchProvider(context.Background(), "thr_1", domain.ModelSelection{InstanceID: "acp-local", Model: "acp-default"})
	fb.mu.Lock()
	fb.threads["thr_1"].Thread.WorktreePath = "/repo/.worktrees/tui"
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	openTurn()
	assertScreen(t, m, []string{"Conversation rollback is unavailable", "Restore files only"}, []string{"Revert conversation only", "Revert files and conversation"})
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 3 || !fb.rollbackInputs[2].RestoreFiles || fb.rollbackInputs[2].ShouldRestoreConversation() {
		t.Fatalf("ACP file-only rollback must restore files without conversation rollback, got %+v", fb.rollbackInputs)
	}
}

func TestUndoRevertsOnlyTheLastTurn(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	second := domain.RunID("run_2")
	thread := fb.threads["thr_1"]
	thread.Runs = append(thread.Runs, domain.Run{ID: second, ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusCompleted})
	thread.TurnItems = append(thread.TurnItems, domain.TurnItem{ID: "itm_5", Type: domain.TurnItemUserMessage, ThreadID: "thr_1", RunID: &second, Ordinal: 5, Text: "Now add the sidebar"})
	thread.Checkpoints = append(thread.Checkpoints, domain.Checkpoint{ID: "chk_3", ThreadID: "thr_1", ScopeID: "scp_1", RunID: &second, OrdinalWithinScope: 2, Status: domain.CheckpointStatusReady})
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	m = typeText(t, m, "/undo")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Removes 1 turn from the conversation", "Prompt: Now add the sidebar"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(fb.rollbackInputs) != 1 || fb.rollbackInputs[0].CheckpointID != "chk_2" {
		t.Fatalf("expected a rollback to the checkpoint before the last turn, got %+v", fb.rollbackInputs)
	}
	if m.composer.Value() != "Now add the sidebar" {
		t.Fatalf("expected the reverted prompt in the composer, got %q", m.composer.Value())
	}

	fail := func(p *domain.ThreadProjection) {
		p.Thread.RollbackFailure = &domain.RollbackFailure{RequestID: "cmd_revert", Message: "provider refused"}
	}
	m = showThread(t, fb, m, fail)
	assertScreen(t, m, []string{"Revert failed: provider refused"}, nil)
	updated, _ := m.Update(toastDismissMsg{id: m.toastID})
	m = showThread(t, fb, updated.(Model), fail)
	assertScreen(t, m, nil, []string{"Revert failed"})
}

func resize(m Model, width, height int) Model {
	next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return next.(Model)
}

func sidebarScreen(m Model) string {
	lines := strings.Split(screen(m), "\n")
	for i, line := range lines {
		lines[i] = ansi.Cut(line, m.sidebarRect.x, m.sidebarRect.x+m.sidebarRect.w)
	}
	return strings.Join(lines, "\n")
}

func assertScreen(t *testing.T, m Model, present, absent []string) {
	t.Helper()
	view := screen(m)
	for _, want := range present {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q on screen:\n%s", want, view)
		}
	}
	for _, unwanted := range absent {
		if strings.Contains(view, unwanted) {
			t.Fatalf("expected %q to be hidden:\n%s", unwanted, view)
		}
	}
}

func TestSidebarSummarizesTheThread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.gitStatus = checkpoint.WorkspaceGitStatus{RepoRoot: "/repo/xocode", Branch: "feat/live"}
	fb.threads["thr_1"].Plans = []domain.PlanArtifact{{
		ID:   "plan_todo",
		Kind: domain.PlanKindTodoList,
		Steps: []domain.PlanStep{
			{ID: "t1", Text: "Draft the layout", Status: "completed"},
			{ID: "t2", Text: "Wire the sidebar", Status: "running"},
			{ID: "t3", Text: "Write the docs", Status: "pending"},
		},
	}}
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	sidebar := sidebarScreen(m)
	for _, want := range []string{
		"Implement TUI",
		"42,500 tokens", "21% used", "$0.04 spent",
		"[✓] Draft the layout", "[•] Wire the sidebar", "[ ] Write the docs",
		"internal/tui/app.go", "+45 -12",
		"Verifier Agent",
		"Release Verification", "needs answer",
		"/repo/.worktrees/tui:feat/live",
	} {
		if !strings.Contains(sidebar, want) {
			t.Fatalf("expected %q in the sidebar:\n%s", want, sidebar)
		}
	}

	m = resize(m, 160, 16)
	assertScreen(t, m, []string{"• xocode"}, []string{"Release Verification"})
	for range 10 {
		next, _ := m.Update(tea.MouseWheelMsg{X: m.width - 5, Y: 4, Button: tea.MouseWheelDown})
		m = next.(Model)
	}
	assertScreen(t, m, []string{"• xocode", "Release Verification"}, []string{"42,500 tokens"})
}

func TestSidebarReloadsModifiedFilesAfterANewCheckpoint(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()
	assertScreen(t, m, []string{"internal/tui/app.go"}, []string{"docs/new.md"})

	fb.mu.Lock()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{Files: []checkpoint.FileDiffStat{{Path: "docs/new.md", Insertions: 3}}}
	updated := *fb.threads["thr_1"]
	updated.Checkpoints = append(slices.Clone(updated.Checkpoints), domain.Checkpoint{
		ID: "chk_3", ThreadID: "thr_1", OrdinalWithinScope: 2, Status: domain.CheckpointStatusReady,
	})
	fb.threads["thr_1"] = &updated
	fb.mu.Unlock()
	next, cmd := m.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_1", Projection: &updated}})
	m = runCmd(t, next.(Model), cmd)

	assertScreen(t, m, []string{"docs/new.md", "+3 -0"}, []string{"internal/tui/app.go"})
}

func TestSidebarDocksOnWideTerminalsAndOverlaysNarrowOnes(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 121, 45)
	defer m.Close()
	const section = "Modified Files"

	assertScreen(t, m, []string{section}, nil)
	m = leader(t, m, 'b')
	assertScreen(t, m, nil, []string{section})
	m = leader(t, m, 'b')
	assertScreen(t, m, []string{section}, nil)

	m = resize(m, 120, 45)
	assertScreen(t, m, nil, []string{section})
	m = leader(t, m, 'b')
	assertScreen(t, m, []string{section}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, nil, []string{section})

	m = leader(t, m, 'b')
	next, _ := m.Update(tea.MouseClickMsg{X: 2, Y: 2, Button: tea.MouseLeft})
	m = next.(Model)
	assertScreen(t, m, nil, []string{section})

	m = leader(t, m, 'b')
	m = typeText(t, m, "hello")
	assertScreen(t, m, []string{section}, []string{"hello"})
	if got := m.composer.Value(); got != "" {
		t.Fatalf("unrecognized keys while sidebar is overlaid must not leak into composer, got %q", got)
	}
	m = sendKey(t, m, press('q'))
	assertScreen(t, m, nil, []string{section})
}

func TestSidebarHidesUnknownUsageAndEmptySections(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	thread := fb.threads["thr_1"]
	thread.Thread.ModelSelection.Model = "unlisted-model"
	thread.ProviderThreads = []domain.ProviderThread{{ID: "pthr_1", ContextUsage: &domain.TokenUsage{UsedTokens: 900}}}
	thread.Subagents, thread.Checkpoints = nil, nil
	thread.Plans = []domain.PlanArtifact{{
		ID:    "plan_todo",
		Kind:  domain.PlanKindTodoList,
		Steps: []domain.PlanStep{{ID: "t1", Text: "Draft the layout", Status: "completed"}},
	}}
	fb.workflows = nil
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	sidebar := sidebarScreen(m)
	if !strings.Contains(sidebar, "900 tokens") {
		t.Fatalf("expected the usage in the sidebar:\n%s", sidebar)
	}
	for _, unwanted := range []string{"% used", "spent", "Todo", "Modified Files", "Subagents", "Workflows"} {
		if strings.Contains(sidebar, unwanted) {
			t.Errorf("expected %q to be hidden:\n%s", unwanted, sidebar)
		}
	}
}

func TestSidebarAndSubagentsDialogHideRolledBackRuns(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	thread := fb.threads["thr_1"]
	gone := domain.RunID("run_gone")
	thread.Runs = append(thread.Runs, domain.Run{ID: gone, ThreadID: "thr_1", Ordinal: 99, Status: domain.RunStatusRolledBack})
	thread.Plans = []domain.PlanArtifact{
		{ID: "plan_kept", Kind: domain.PlanKindTodoList, Steps: []domain.PlanStep{{ID: "t1", Text: "Kept step", Status: "pending"}}},
		{ID: "plan_gone", RunID: &gone, Kind: domain.PlanKindTodoList, Steps: []domain.PlanStep{{ID: "t2", Text: "Discarded step", Status: "pending"}}},
	}
	thread.Subagents = append(thread.Subagents, domain.Subagent{ID: "nod_gone", ThreadID: "thr_1", RunID: &gone, Title: "Discarded Agent", Status: domain.SubagentStatusRunning})
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	sidebar := sidebarScreen(m)
	for _, want := range []string{"[ ] Kept step", "Verifier Agent"} {
		if !strings.Contains(sidebar, want) {
			t.Errorf("expected %q in the sidebar:\n%s", want, sidebar)
		}
	}
	for _, unwanted := range []string{"Discarded step", "Discarded Agent"} {
		if strings.Contains(sidebar, unwanted) {
			t.Errorf("expected %q from the rolled-back run to be hidden:\n%s", unwanted, sidebar)
		}
	}

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "subagents")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Verifier Agent"}, []string{"Discarded Agent"})
}

func TestSidebarDerivesUsageFromTheModelWindowAndEveryProvider(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	first, second := 0.25, 0.5
	thread := fb.threads["thr_1"]
	active := domain.ProviderThreadID("pthr_2")
	thread.Thread.ActiveProviderThreadID = &active
	thread.ProviderThreads = []domain.ProviderThread{
		{ID: "pthr_1", ContextUsage: &domain.TokenUsage{UsedTokens: 10, TotalCostUSD: &first}},
		{ID: "pthr_2", ContextUsage: &domain.TokenUsage{UsedTokens: 900, TotalCostUSD: &second}},
	}
	thread.Thread.ModelSelection.Model = "windowed-model"
	fb.providers[0].Models = []provider.ModelInfo{{ID: "windowed-model", ContextWindow: 1800}}
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	assertScreen(t, m, []string{"900 tokens", "50% used", "$0.75 spent"}, nil)
}

func TestWorkflowsDialogAnswersQuestionsAndResumesRuns(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 100, 36)
	defer m.Close()

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Release Verification", "needs answer"}, nil)
	m = sendKey(t, m, press('g', tea.ModAlt))
	if len(fb.resumedWorkflows) != 1 || fb.resumedWorkflows[0] != "wfr_1" {
		t.Fatalf("expected the selected run resumed, got %+v", fb.resumedWorkflows)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"unit-tests", "approve-deploy", "Ship release v1.0.0?", "Ship it", "Hold"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	want := AnswerWorkflowAskInput{RunID: "wfr_1", AskID: "wfa_1", Choice: "hold"}
	if len(fb.answeredAsks) != 1 || fb.answeredAsks[0] != want {
		t.Fatalf("expected %+v, got %+v", want, fb.answeredAsks)
	}

	m = typeText(t, m, "/workflows resume")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.resumedWorkflows) != 2 || fb.resumedWorkflows[1] != "wfr_1" {
		t.Fatalf("expected the newest resumable run resumed, got %+v", fb.resumedWorkflows)
	}
}

func TestWorkflowUpdatesFromOtherProjectsStayHidden(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	for _, run := range []domain.WorkflowRun{
		{ID: "wfr_other", ProjectID: "prj_other", Title: "Elsewhere", Status: domain.WorkflowRunRunning},
		{ID: "wfr_2", ProjectID: "prj_1", Title: "Nightly sweep", Status: domain.WorkflowRunRunning},
	} {
		next, cmd := m.Update(backendEventMsg{ok: true, event: Event{Type: EventWorkflowUpdated, Workflow: &WorkflowOverview{Run: run}}})
		m = runCmd(t, next.(Model), cmd)
	}

	assertScreen(t, m, []string{"Nightly sweep", "Release Verification"}, []string{"Elsewhere"})
	m = typeText(t, m, "/workflows resume")
	sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.resumedWorkflows, []domain.WorkflowRunID{"wfr_1"}) {
		t.Fatalf("expected resume to skip active runs, got %v", fb.resumedWorkflows)
	}
}

func TestWorkflowFormKeepsInputAndShowsTheMissingField(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.workflows = nil
	inputs := []WorkflowInputSpec{{Name: "version", Required: true}}
	for i := range 8 {
		inputs = append(inputs, WorkflowInputSpec{Name: fmt.Sprintf("option%d", i)})
	}
	inputs = append(inputs, WorkflowInputSpec{Name: "destination", Required: true})
	fb.workflowDefs = map[domain.ProjectID][]WorkflowDefinition{
		"prj_1": {{Name: "publish", StepCount: 1, Inputs: inputs}},
	}
	m := bootModel(t, fb, 100, 24)
	defer m.Close()

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "v1")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"destination *", "destination is required"}, nil)
	m = typeText(t, m, "staging")
	m = sendKey(t, m, press(tea.KeyTab))
	assertScreen(t, m, []string{"version *", "v1"}, nil)
	sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.startedWorkflows, []string{"publish"}) {
		t.Fatalf("expected one start after completing both inputs, got %v", fb.startedWorkflows)
	}
}

func TestWorkflowPickerOnlyStartsTheActiveProjectsDefinitions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = append(fb.projects, domain.Project{ID: "prj_2", Title: "second", WorkspaceRoot: "/repo/second"})
	fb.threads["thr_2"].Thread.ProjectID = "prj_2"
	fb.workflows = nil
	fb.workflowDefs = map[domain.ProjectID][]WorkflowDefinition{
		"prj_1": {{Name: "check", Description: "Read-only lint", StepCount: 1}},
		"prj_2": {{Name: "check", Description: "Regenerates workspace output", StepCount: 1}},
	}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Read-only lint"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	m, open := m.selectThread("thr_2")
	m = runCmd(t, m, open)

	m = typeText(t, m, "/workflows")
	next, reload := m.Update(press(tea.KeyEnter))
	m = next.(Model)
	assertScreen(t, m, nil, []string{"Read-only lint"})
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.startedWorkflows) != 0 {
		t.Fatalf("started %q in prj_2 from a row loaded for prj_1", fb.startedWorkflows)
	}

	m = runCmd(t, m, reload)
	assertScreen(t, m, []string{"Regenerates workspace output"}, nil)
}

func TestStatusAndSubagentDialogsShowThreadDetails(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.gitStatus = checkpoint.WorkspaceGitStatus{RepoRoot: "/repo/xocode", Branch: "feat/live", Upstream: "origin/feat/live", Ahead: 2}
	m := bootModel(t, fb, 100, 60)
	defer m.Close()

	m = leader(t, m, 's')
	assertScreen(t, m, []string{"origin/feat/live (↑2 ↓0)", "Provider capabilities", "Rollback", "/repo/.worktrees/tui"}, []string{"42,500 tokens (21%)"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "subagents")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Verifier Agent"}, []string{"Checking narrow terminals"})
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Verify styles and layout", "Checking narrow terminals"}, nil)
}

func TestDelegatedThreadsAreListedForPendingRequestsAndOpenFromTheirParent(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	child := domain.ThreadID("thr_sub_hidden")
	fb.threads["thr_1"].Subagents[0].ChildThreadID = &child
	fb.threads[child].RuntimeRequests = []domain.RuntimeRequest{{
		ID:     "req_child",
		Kind:   domain.RequestKindCommand,
		Status: domain.RuntimeRequestPending,
		Prompt: "Delete the build cache?",
	}}
	m := bootModel(t, fb, 100, 60)
	defer m.Close()

	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"Hidden Subagent Thread"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "subagents")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != child {
		t.Fatalf("expected the delegated thread to open, got %q:\n%s", m.ActiveThreadID(), screen(m))
	}
	assertScreen(t, m, []string{"Delete the build cache?"}, nil)
}

func TestCommandPaletteAndToolOutputToggle(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	for i, item := range fb.threads["thr_1"].TurnItems {
		if item.Type == domain.TurnItemCommandExecution {
			fb.threads["thr_1"].TurnItems[i].Output = "first output line\n" + strings.Repeat("more output\n", 12) + "last output line"
		}
	}
	m := bootModel(t, fb, 160, 60)
	defer m.Close()

	assertScreen(t, m, []string{"last output line"}, []string{"first output line"})
	m = leader(t, m, 'e')
	m = sendKey(t, m, press(tea.KeyHome))
	assertScreen(t, m, []string{"first output line", "last output line"}, nil)

	m = sendKey(t, m, press('p', tea.ModCtrl))
	if !strings.Contains(screen(m), "Suggested") {
		t.Fatalf("expected the commands dialog, got:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('o', tea.ModCtrl))
	m = typeText(t, m, "SQLite")
	if !strings.Contains(screen(m), "Fix SQLite WAL lock") {
		t.Errorf("expected the open dialog filter to match Fix SQLite WAL lock")
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if strings.Contains(screen(m), "Projects") {
		t.Fatalf("expected the open dialog closed after Enter:\n%s", screen(m))
	}
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected open dialog jump to thr_2, got %q", m.ActiveThreadID())
	}

}

func TestCommandsDialogOffersAvailableActionsAndHandlesTheMouse(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	search := func() {
		m = sendKey(t, m, press('p', tea.ModCtrl))
		m = typeText(t, m, "rename thread")
	}

	search()
	m = clickOn(t, m, "Rename thread")
	m = typeText(t, m, " v2")
	m = sendKey(t, m, press(tea.KeyEnter))
	if fb.renamedThreads["thr_1"] != "Implement TUI v2" {
		t.Fatalf("clicking a command must run it, got %+v:\n%s", fb.renamedThreads, screen(m))
	}

	for name, dismiss := range map[string]tea.Msg{
		"ctrl+c":                 press('c', tea.ModCtrl),
		"a click outside":        tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft},
		"a click on the esc tag": nil,
	} {
		search()
		if dismiss == nil {
			m = clickOn(t, m, "esc")
		} else {
			next, cmd := m.Update(dismiss)
			m = runCmd(t, next.(Model), cmd)
		}
		if strings.Contains(screen(m), "Rename thread") || m.ActiveThreadID() != "thr_1" {
			t.Fatalf("%s must only close the dialog, got:\n%s", name, screen(m))
		}
	}

	m = leader(t, m, 'n')
	search()
	if strings.Contains(screen(m), "Rename thread") {
		t.Fatalf("a draft has no thread to rename, got:\n%s", screen(m))
	}
}

func TestRetitleShowsTheTitleTheProviderGenerated(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/retitle")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.retitledThreads, []domain.ThreadID{"thr_1"}) || !strings.Contains(screen(m), "Tidy layout") {
		t.Fatalf("expected thr_1 retitled on screen, got %v:\n%s", fb.retitledThreads, screen(m))
	}
}

func TestPasteFillsFocusedTextFieldOnly(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	paste := func(content string) {
		next, cmd := m.Update(tea.PasteMsg{Content: content})
		m = runCmd(t, next.(Model), cmd)
	}

	m = sendKey(t, m, press('o', tea.ModCtrl))
	paste("SQLite")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected pasted dialog filter to select thr_2, got %q", m.ActiveThreadID())
	}

	paste("first line\nsecond line")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "first line\nsecond line" {
		t.Fatalf("expected the pasted draft to be sent unchanged, got %+v", fb.sentMessages)
	}
}

func TestAttachFromCommandsKeepsTheUnsentPrompt(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte("review notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	fb := newFakeBackend()
	m := bootModel(t, fb, 100, 30)
	defer m.Close()
	m = typeText(t, m, "Check these notes")
	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = sendKey(t, typeText(t, m, "/attach"), press(tea.KeyEnter))
	m = sendKey(t, typeText(t, m, path+"x"), press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyBackspace))
	m = sendKey(t, m, press(tea.KeyEnter))
	if draft := m.composer.Draft(); !strings.Contains(draft.Text(), "Check these notes") || !slices.Equal(draft.Files(), []string{path}) || len(fb.sentMessages) > 0 {
		t.Fatalf("expected an unsent draft with the original text and file, got %q and %v", draft.Text(), draft.Files())
	}
}

func TestPastedAttachmentsAreSubmittedWithPromptsAndNewThreads(t *testing.T) {
	t.Parallel()
	image := filepath.Join(t.TempDir(), "diagram.png")
	if err := os.WriteFile(image, []byte("pixels"), 0o644); err != nil {
		t.Fatal(err)
	}
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	paste := func(content string) {
		next, cmd := m.Update(tea.PasteMsg{Content: content})
		m = runCmd(t, next.(Model), cmd)
	}
	const chip = "[Attached diagram.png]"

	paste(image)
	assertScreen(t, m, []string{chip}, []string{filepath.Dir(image)})
	fb.failSend = errors.New("provider offline")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"provider offline", chip}, nil)
	fb.failSend = nil
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != chip || !slices.Equal(fb.sentMessages[0].AttachmentPaths, []string{image}) {
		t.Fatalf("expected the attachment to be sent with the prompt, got %+v", fb.sentMessages)
	}

	m = leader(t, m, 'n')
	paste(image)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 || !slices.Equal(fb.createdInputs[0].AttachmentPaths, []string{image}) {
		t.Fatalf("expected the new thread to receive the attachment, got %+v", fb.createdInputs)
	}
}

func TestPastingSecretsRedactsIntoTempFilesAndSupportsUndo(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	paste := func(content string) {
		next, cmd := m.Update(tea.PasteMsg{Content: content})
		m = runCmd(t, next.(Model), cmd)
	}

	const rawKey = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	paste("OPENAI_API_KEY=" + rawKey)

	if len(fb.tempSecrets) != 1 {
		t.Fatalf("expected 1 temp secret written, got %+v", fb.tempSecrets)
	}
	var tempPath string
	for p, v := range fb.tempSecrets {
		tempPath = p
		if v != rawKey {
			t.Fatalf("temp secret value = %q, want %q", v, rawKey)
		}
	}
	wantPill := "[Secret OPENAI_API_KEY: " + tempPath + "]"
	if got := m.composer.Draft().Text(); got != wantPill {
		t.Fatalf("composer text = %q, want %q", got, wantPill)
	}
	if strings.Contains(screen(m), rawKey) {
		t.Fatalf("raw secret must not appear on screen:\n%s", screen(m))
	}

	m = sendKey(t, m, press('u', tea.ModAlt))
	if !slices.Equal(fb.deletedTempSecrets, []string{tempPath}) {
		t.Fatalf("expected alt+u to delete temp file %q, deleted=%v", tempPath, fb.deletedTempSecrets)
	}
	if got := m.composer.Draft().Text(); got != "OPENAI_API_KEY="+rawKey {
		t.Fatalf("expected alt+u to restore raw paste, got %q", got)
	}

	m = m.withComposer(m.composer.Reset())
	paste("use " + rawKey + " here")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(fb.sentMessages))
	}
	if strings.Contains(fb.sentMessages[0].Text, rawKey) {
		t.Fatalf("outbound prompt leaked raw secret: %q", fb.sentMessages[0].Text)
	}
	if !strings.Contains(fb.sentMessages[0].Text, "[Secret: /tmp/xocode-test-secrets/secret-") {
		t.Fatalf("outbound prompt missing redacted pill: %q", fb.sentMessages[0].Text)
	}
	if len(fb.sentMessages[0].AttachmentPaths) != 0 {
		t.Fatalf("redacted secret must not be sent as attachment: %v", fb.sentMessages[0].AttachmentPaths)
	}
}

func TestPastingPublicEnvVarsPassesThroughWithoutTempFiles(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	publicSnippet := "VITE_API_URL=https://api.example.com\nNEXT_PUBLIC_KEY=pk_test_1234567890abcdef1234"
	next, cmd := m.Update(tea.PasteMsg{Content: publicSnippet})
	m = runCmd(t, next.(Model), cmd)

	if len(fb.tempSecrets) != 0 {
		t.Fatalf("public env vars must not create temp secret files, got %+v", fb.tempSecrets)
	}
	if got := m.composer.Draft().Text(); got != publicSnippet {
		t.Fatalf("public env vars should paste verbatim, got %q", got)
	}
}

func TestSynchronousPendingSecretPasteHandlesConcurrentEditsThreadsAndCleanup(t *testing.T) {
	t.Parallel()
	rawSecret := "OPENAI_API_KEY=" + "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"

	t.Run("typing and cursor moves preserve pill and typed text", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = next.(Model)
		if pasteCmd == nil {
			t.Fatal("expected async secret redaction command")
		}
		if got := m.composer.Draft().Text(); got != "[Redacting OPENAI_API_KEY…]" {
			t.Fatalf("expected synchronous pending pill, got %q", got)
		}
		if !strings.Contains(screen(m), "redacting secret…") {
			t.Fatalf("expected pending redaction notice on screen:\n%s", screen(m))
		}

		m = typeText(t, m, " please review")
		m = sendKey(t, m, press(tea.KeyLeft))
		m = runCmd(t, m, pasteCmd)

		want := "[Secret OPENAI_API_KEY: /tmp/xocode-test-secrets/secret-1] please review"
		if got := m.composer.Draft().Text(); got != want {
			t.Fatalf("composer text = %q, want %q", got, want)
		}
	})

	t.Run("thread switch resolves pill in saved thread draft without mutating active thread", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = next.(Model)
		if pasteCmd == nil {
			t.Fatal("expected async secret redaction command")
		}

		m, open := m.selectThread("thr_2")
		m = runCmd(t, m, open)
		m = runCmd(t, m, pasteCmd)

		if m.ActiveThreadID() != "thr_2" {
			t.Fatalf("expected active thread thr_2, got %q", m.ActiveThreadID())
		}
		if got := m.composer.Draft().Text(); got != "" {
			t.Fatalf("resolved paste for thr_1 mutated thr_2 composer: %q", got)
		}
		saved, ok := m.threadDrafts["thr_1"]
		if !ok {
			t.Fatal("expected saved thread draft for thr_1")
		}
		want := "[Secret OPENAI_API_KEY: /tmp/xocode-test-secrets/secret-1]"
		if got := saved.draft.Text(); got != want {
			t.Fatalf("saved thr_1 draft = %q, want %q", got, want)
		}
		if len(fb.deletedTempSecrets) != 0 {
			t.Fatalf("temp secret for saved thr_1 draft must not be deleted, got %v", fb.deletedTempSecrets)
		}
	})

	t.Run("deleting pending pill before write completes deletes orphaned temp file", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = next.(Model)
		m = sendKey(t, m, press(tea.KeyBackspace))
		if got := m.composer.Draft().Text(); got != "" {
			t.Fatalf("expected pending pill erased, got %q", got)
		}

		m = runCmd(t, m, pasteCmd)
		if len(fb.tempSecrets) != 0 {
			t.Fatalf("expected orphaned temp secret removed, remaining=%+v", fb.tempSecrets)
		}
		if len(fb.deletedTempSecrets) != 1 {
			t.Fatalf("expected 1 orphaned temp secret deleted, got %v", fb.deletedTempSecrets)
		}
	})

	t.Run("submitting with pending redaction is blocked with clear notice", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		m = typeText(t, m, "check ")
		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = next.(Model)
		m = sendKey(t, m, press(tea.KeyEnter))

		if len(fb.sentMessages) != 0 {
			t.Fatalf("must not send prompt while redaction is pending, sent=%+v", fb.sentMessages)
		}
		if !strings.Contains(m.toastText, "Waiting for secret redaction") {
			t.Fatalf("expected pending submit toast, got %q", m.toastText)
		}

		m = runCmd(t, m, pasteCmd)
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.sentMessages) != 1 || !strings.Contains(fb.sentMessages[0].Text, "[Secret OPENAI_API_KEY: /tmp/xocode-test-secrets/secret-1]") {
			t.Fatalf("expected resolved prompt to send after completion, got %+v", fb.sentMessages)
		}
	})

	t.Run("write failure shows error toast blocks submit and supports alt+u recovery", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.failWriteTempSecret = errors.New("disk full")
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = next.(Model)
		m = runCmd(t, m, pasteCmd)

		if !strings.Contains(m.toastText, "alt+u") || !strings.Contains(m.toastText, "disk full") {
			t.Fatalf("expected error toast with raw-paste recovery, got %q", m.toastText)
		}
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.sentMessages) != 0 {
			t.Fatalf("must not send failed redaction placeholder, sent=%+v", fb.sentMessages)
		}

		m = sendKey(t, m, press('u', tea.ModAlt))
		if got := m.composer.Draft().Text(); got != rawSecret {
			t.Fatalf("expected alt+u to restore raw secret after failure, got %q", got)
		}
	})

	t.Run("alt+u restores raw text in place even after typing elsewhere and shows toast when empty", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		// Pressing alt+u with no redacted pills shows an informational toast.
		m = sendKey(t, m, press('u', tea.ModAlt))
		if !strings.Contains(m.toastText, "No redacted secret") {
			t.Fatalf("expected toast when no redacted pills exist, got %q", m.toastText)
		}

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = runCmd(t, next.(Model), pasteCmd)
		m = typeText(t, m, " follow-up note")
		if !strings.Contains(screen(m), "alt+u paste raw") {
			t.Fatalf("expected composer notice to stay visible after typing:\n%s", screen(m))
		}

		m = sendKey(t, m, press('u', tea.ModAlt))
		if got := m.composer.Draft().Text(); got != rawSecret+" follow-up note" {
			t.Fatalf("expected raw secret restored in place with follow-up preserved, got %q", got)
		}
		if len(fb.deletedTempSecrets) != 1 {
			t.Fatalf("expected temp secret deleted on alt+u, got %v", fb.deletedTempSecrets)
		}
	})

	t.Run("deleting redacted pill or deleting thread cleans up temp files", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		next, pasteCmd := m.Update(tea.PasteMsg{Content: rawSecret})
		m = runCmd(t, next.(Model), pasteCmd)
		if len(fb.tempSecrets) != 1 {
			t.Fatalf("expected 1 temp secret, got %+v", fb.tempSecrets)
		}

		m = sendKey(t, m, press(tea.KeyBackspace))
		if len(fb.tempSecrets) != 0 || len(fb.deletedTempSecrets) != 1 {
			t.Fatalf("expected backspace on redacted pill to delete temp file, remaining=%+v deleted=%v", fb.tempSecrets, fb.deletedTempSecrets)
		}

		// Paste again, switch to thr_2 so thr_1 draft is stashed, then delete thr_1.
		next, pasteCmd = m.Update(tea.PasteMsg{Content: rawSecret})
		m = runCmd(t, next.(Model), pasteCmd)
		m, open := m.selectThread("thr_2")
		m = runCmd(t, m, open)
		m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadDeleted, ThreadID: "thr_1"}})
		if len(fb.tempSecrets) != 0 || len(fb.deletedTempSecrets) != 2 {
			t.Fatalf("expected deleting thread with stashed draft to clean up temp file, remaining=%+v deleted=%v", fb.tempSecrets, fb.deletedTempSecrets)
		}
	})

	t.Run("InputPasteRaw is discoverable in command palette search", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 36)
		defer m.Close()

		m = sendKey(t, m, press('p', tea.ModCtrl))
		m = typeText(t, m, "raw")
		if !strings.Contains(screen(m), "Paste last redacted secret as raw text") {
			t.Fatalf("expected InputPasteRaw in command palette search results:\n%s", screen(m))
		}
	})
}

const helpIntro = "Press ctrl+p to search every command"

func assertStrictFrameBounds(t *testing.T, label, view string, width, height int) {
	t.Helper()
	lines := strings.Split(view, "\n")
	if len(lines) > height {
		t.Fatalf("%s: rendered %d lines, exceeds terminal height %d", label, len(lines), height)
	}
	for i, line := range lines {
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("%s: line %d visual width %d exceeds terminal width %d (stripped=%q)", label, i, w, width, ansi.Strip(line))
		}
	}
}

func TestDraftThreadInstantSendAndWorktreeToggle(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads = make(map[domain.ThreadID]*domain.ThreadProjection)

	m := bootWithOptions(t, fb, 140, 36)
	defer m.Close()

	if !m.IsDraftMode() {
		t.Fatalf("expected launch with 0 threads to enter draft mode immediately")
	}
	view := screen(m)
	if !strings.Contains(view, "Ask anything") {
		t.Errorf("expected a focused Home prompt")
	}
	if strings.Contains(view, "new worktree") {
		t.Errorf("expected a draft in the local checkout by default")
	}

	m = typeText(t, m, "/worktree")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"New worktree", "Branch", "Base ref"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyTab, tea.ModShift))
	view = screen(m)
	if !strings.Contains(view, "· new worktree") || !strings.Contains(view, "Plan · ") {
		t.Errorf("expected the worktree and Plan mode shown on Home:\n%s", view)
	}

	m = typeText(t, m, "Audit SQLite migrations for locking issues")
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(fb.createdInputs) != 1 {
		t.Fatalf("expected 1 CreateThread call from draft send, got %d", len(fb.createdInputs))
	}
	in := fb.createdInputs[0]
	if in.InitialMessage != "Audit SQLite migrations for locking issues" {
		t.Fatalf("expected InitialMessage preserved, got %q", in.InitialMessage)
	}
	if !in.UseWorktree || in.InteractionMode != domain.InteractionModePlan || !in.GenerateTitle {
		t.Fatalf("expected draft worktree=true, interaction=plan, and a generated title, got %+v", in)
	}
	if m.IsDraftMode() || m.ActiveThreadID() != "thr_new_1" {
		t.Fatalf("expected transition out of draft mode to thr_new_1, got draft=%v id=%q", m.IsDraftMode(), m.ActiveThreadID())
	}

	m = leader(t, m, 'n')
	if !m.IsDraftMode() {
		t.Fatalf("expected ctrl+x n to open a new draft")
	}
}

func TestLateThreadOpenLeavesTheNewerEditorAlone(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = append(fb.projects, domain.Project{ID: "prj_2", Title: "second", WorkspaceRoot: "/repo/second"})
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, draftCmd := m.startDraft("prj_1")
	m = runCmd(t, m, draftCmd)
	m = typeText(t, m, "first project initial prompt")
	next, create := m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m, draftCmd = m.startDraft("prj_2")
	m = runCmd(t, m, draftCmd)
	m = typeText(t, m, "second project initial prompt")
	m = runCmd(t, m, create)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 0 || len(fb.createdInputs) != 2 || fb.createdInputs[1].ProjectID != "prj_2" {
		t.Fatalf("the second draft was not submitted to prj_2, sent=%+v created=%+v", fb.sentMessages, fb.createdInputs)
	}

	m, open := m.selectThread("thr_1")
	m = runCmd(t, m, open)
	m = typeText(t, m, "/fork")
	next, fork := m.Update(press(tea.KeyEnter))
	m, open = next.(Model).selectThread("thr_2")
	m = runCmd(t, m, open)
	m = runCmd(t, m, fork)
	if len(fb.forkInputs) != 1 || m.ActiveThreadID() != "thr_2" {
		t.Fatalf("a late fork moved the view from thr_2 to %q, forks=%+v", m.ActiveThreadID(), fb.forkInputs)
	}
}

func TestDiscoveredModelsCanBeChosenFromTheCatalog(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.discoveredProviders = map[domain.ProviderInstanceID]provider.ProbeResult{
		"codex": {
			InstanceID:   "codex",
			Driver:       domain.DriverCodex,
			DisplayName:  "Codex",
			Installed:    true,
			Available:    true,
			DefaultModel: "codex-live-model",
			Models:       []provider.ModelInfo{{ID: "codex-live-model", DisplayName: "Codex Live Model"}},
			Capabilities: fb.providers[1].Capabilities,
		},
	}
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = leader(t, m, 'm')
	m = typeText(t, m, "codex-live-model")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches) != 1 || fb.providerSwitches[0].InstanceID != "codex" || fb.providerSwitches[0].Model != "codex-live-model" {
		t.Fatalf("expected the discovered model applied through a provider switch, got switches=%+v sets=%+v", fb.providerSwitches, fb.modelSelections)
	}
}

func TestThreadsDialogReordersActiveThreads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_2"].UpdatedAt = time.Now().Add(-72 * time.Hour)
	newest := *fb.threads["thr_2"]
	newest.Thread.ID, newest.Thread.Title, newest.UpdatedAt = "thr_3", "Write release notes", time.Now()
	fb.threads["thr_3"] = &newest
	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	line := func(title string) int {
		return slices.IndexFunc(strings.Split(screen(m), "\n"), func(r string) bool { return strings.Contains(r, title+" xocode") })
	}
	assertOrder := func(want ...string) {
		t.Helper()
		lines := make([]int, len(want))
		for i, title := range want {
			lines[i] = line(title)
		}
		if lines[0] < 0 || !slices.IsSorted(lines) {
			t.Fatalf("expected threads in order %q:\n%s", want, screen(m))
		}
	}

	m = leader(t, m, 'l')
	assertOrder("Write release notes", "Implement TUI", "Fix SQLite WAL lock")
	m = sendKey(t, m, press(tea.KeyDown, tea.ModShift))
	assertOrder("Write release notes", "Fix SQLite WAL lock", "Implement TUI")
	m = sendKey(t, m, press(tea.KeyUp, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyUp, tea.ModShift))
	assertOrder("Implement TUI", "Write release notes", "Fix SQLite WAL lock")
	m = typeText(t, m, "i")
	m = sendKey(t, m, press(tea.KeyDown, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'l')
	assertOrder("Implement TUI", "Write release notes", "Fix SQLite WAL lock")

	reordered := *fb.threads["thr_3"]
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_3", Projection: &reordered}})
	if strings.Contains(strings.Split(screen(m), "\n")[line("Write release notes")], "●") {
		t.Fatalf("expected a reordered thread not to be marked unread:\n%s", screen(m))
	}

	finished := *fb.threads["thr_2"]
	finished.UpdatedAt = time.Now()
	fb.threads["thr_2"] = &finished
	m = drainMsg(t, m, m.loadSnapshotCmd()())
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_2", Projection: &finished}})
	if !strings.Contains(strings.Split(screen(m), "\n")[line("Fix SQLite WAL lock")], "●") {
		t.Fatalf("expected a thread whose new activity arrived in a snapshot first to be marked unread:\n%s", screen(m))
	}
}

func TestThreadsDialogManagesThreads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	clock := time.Now()
	fb.threads["thr_2"].Runs = []domain.Run{{ID: "run_w_1", ThreadID: "thr_2", Ordinal: 1, Status: domain.RunStatusRunning}}
	settledAt := clock.Add(-time.Hour)
	fb.threads["thr_3"] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_3",
			ProjectID:          "prj_1",
			Title:              "Finished Cleanup",
			ProviderInstanceID: "claude",
			Lineage:            domain.ThreadLineage{RootThreadID: "thr_3"},
			SettledAt:          &settledAt,
			CreatedAt:          settledAt,
			UpdatedAt:          settledAt,
		},
		UpdatedAt: settledAt,
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()
	m.now = func() time.Time { return clock }
	ctrl := func(code rune) { m = sendKey(t, m, press(code, tea.ModCtrl)) }
	rowAction := func(query string) {
		m = sendKey(t, m, press('m', tea.ModAlt))
		m = typeText(t, m, query)
		m = sendKey(t, m, press(tea.KeyEnter))
	}
	line := func(label string) int {
		return slices.IndexFunc(strings.Split(screen(m), "\n"), func(row string) bool { return strings.Contains(row, label) })
	}
	pinned := func() bool { return fb.threads["thr_1"].Thread.PinnedAt != nil }
	settled := func() bool { return fb.threads["thr_1"].Thread.SettledAt != nil }

	m = leader(t, m, 'l')
	if header, row := line("Settled"), line("Finished Cleanup"); header < 0 || row <= header || line("Working") < 0 {
		t.Fatalf("expected the settled thread under Settled and a working thread:\n%s", screen(m))
	}

	rowAction("Pin thread")
	if !pinned() || line("Pinned") < 0 {
		t.Fatalf("expected the current thread pinned:\n%s", screen(m))
	}
	ctrl('z')
	if pinned() {
		t.Fatal("expected undo to unpin")
	}

	rowAction("Settle thread")
	if !settled() {
		t.Fatal("expected the selected thread settled")
	}
	rowAction("Reactivate thread")
	if settled() {
		t.Fatalf("the selection must follow a thread that moves between groups:\n%s", screen(m))
	}

	rowAction("Pin thread")
	clock = clock.Add(time.Minute)
	ctrl('z')
	if !pinned() {
		t.Fatal("expected undo to expire")
	}

	rowAction("Rename thread")
	m = typeText(t, m, " renamed")
	m = sendKey(t, m, press(tea.KeyEnter))
	if fb.renamedThreads["thr_1"] != "Implement TUI renamed" || line("Implement TUI renamed") < 0 {
		t.Fatalf("expected a rename that returns to the list, got %+v:\n%s", fb.renamedThreads, screen(m))
	}

	rowAction("Delete thread")
	assertScreen(t, m, []string{"Delete thread?", "Delete permanently"}, nil)
	if len(fb.deletedThreads) != 0 {
		t.Fatalf("delete must ask for confirmation first, deleted %v", fb.deletedThreads)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Thread deleted"}, nil)
	if !slices.Equal(fb.deletedThreads, []domain.ThreadID{"thr_1"}) || !m.IsDraftMode() || line("Implement TUI renamed") >= 0 {
		t.Fatalf("expected the active thread deleted and a draft behind the list, got %v:\n%s", fb.deletedThreads, screen(m))
	}

	m = typeText(t, m, "Finished")
	rowAction("Archive thread")
	if !slices.Contains(fb.archivedThreads, domain.ThreadID("thr_3")) || line("Finished Cleanup") >= 0 {
		t.Fatalf("expected the archived thread hidden:\n%s", screen(m))
	}
	m = sendKey(t, m, press('a', tea.ModAlt))
	if header, row := line("Archived"), line("Finished Cleanup"); header < 0 || row <= header {
		t.Fatalf("expected archived threads listed on request:\n%s", screen(m))
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'l')
	m = sendKey(t, m, press('g', tea.ModAlt))
	if line("Today") >= 0 || line("xocode") < 0 {
		t.Fatalf("expected threads grouped by project:\n%s", screen(m))
	}
	m = typeText(t, m, "SQLite")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != "thr_2" || !slices.Contains(fb.readThreads, domain.ThreadID("thr_2")) {
		t.Fatalf("expected opening a thread to mark it read, got %q %v", m.ActiveThreadID(), fb.readThreads)
	}
}

func TestShortPopupShowsTheChoiceThatTabCompletes(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	for _, name := range []string{"one", "two", "three", "four", "five", "six", "seven", "eight"} {
		if err := os.WriteFile(filepath.Join(workspace, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, route := range []string{"home", "conversation"} {
		for _, prefix := range []string{"/", "@"} {
			t.Run(route+prefix, func(t *testing.T) {
				fb := newFakeBackend()
				fb.projects[0].WorkspaceRoot = workspace
				fb.threads["thr_1"].Thread.WorktreePath = workspace
				opts := []Option{WithInitialProject(fb.projects[0].ID)}
				if route == "conversation" {
					opts = append(opts, WithInitialThread("thr_1"))
				}
				m := bootWithOptions(t, fb, 44, 12, opts...)
				defer m.Close()
				m = typeText(t, m, prefix)
				m = sendKey(t, m, press(tea.KeyUp))
				menu := screen(m)
				m = sendKey(t, m, press(tea.KeyTab))
				choice := strings.TrimSpace(m.composer.Value())
				if choice == prefix || !strings.Contains(menu, strings.TrimPrefix(choice, "@")) {
					t.Fatalf("completed %q without showing the choice:\n%s", choice, menu)
				}
			})
		}
	}
}

func TestComposerPopupsHeightInvarianceRecallStashAndPlanToggle(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "pkg", "engine.go"), []byte("package pkg"), 0o644); err != nil {
		t.Fatal(err)
	}

	fb := newFakeBackend()
	fb.projects[0].WorkspaceRoot = wsDir
	fb.threads["thr_1"].Thread.WorktreePath = wsDir

	for _, sz := range [][2]int{{140, 36}, {80, 24}} {
		m := bootModel(t, fb, sz[0], sz[1])

		if !strings.Contains(screen(m), "Supervised") {
			t.Errorf("%dx%d: expected current permissions in composer", sz[0], sz[1])
		}

		m = typeText(t, m, "/mo")
		slashView := screen(m)
		assertStrictFrameBounds(t, fmt.Sprintf("slash-popup-%dx%d", sz[0], sz[1]), slashView, sz[0], sz[1])
		if !strings.Contains(slashView, "/models") || !strings.Contains(slashView, "Supervised") {
			t.Fatalf("%dx%d: expected the command list above the composer:\n%s", sz[0], sz[1], slashView)
		}
		m = sendKey(t, m, press(tea.KeyEscape))
		m = sendKey(t, m, press('c', tea.ModCtrl))

		m = typeText(t, m, "check @eng")
		atView := screen(m)
		assertStrictFrameBounds(t, fmt.Sprintf("at-popup-%dx%d", sz[0], sz[1]), atView, sz[0], sz[1])
		if !strings.Contains(atView, "pkg/engine.go") {
			t.Fatalf("%dx%d: expected @ mention popup to list pkg/engine.go", sz[0], sz[1])
		}
		m = sendKey(t, m, press(tea.KeyTab))
		if !strings.Contains(m.composer.Value(), "@pkg/engine.go ") {
			t.Fatalf("expected Tab completion to insert @pkg/engine.go, got %q", m.composer.Value())
		}

		m.Close()
	}

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = sendKey(t, m, press(tea.KeyTab, tea.ModShift))
	if len(fb.interactionSets) != 1 || fb.interactionSets[0] != domain.InteractionModePlan {
		t.Fatalf("expected Shift+Tab in composer to toggle Plan mode, got %+v", fb.interactionSets)
	}

	m = typeText(t, m, "work in progress draft")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "" {
		t.Fatalf("expected Ctrl+S to stash and clear draft")
	}
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "work in progress draft" {
		t.Fatalf("expected Ctrl+S on empty composer to restore stashed draft, got %q", m.composer.Value())
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))

	m = sendKey(t, m, press(tea.KeyUp))
	if m.composer.Value() != "Build the Bubble Tea TUI layout." {
		t.Fatalf("expected Up on empty composer to recall prior user prompt, got %q", m.composer.Value())
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))

	fb.mu.Lock()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs,
		domain.Run{ID: "run_active_q", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
		domain.Run{ID: "run_q_1", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q_1"},
		domain.Run{ID: "run_q_2", ThreadID: "thr_1", Ordinal: 4, Status: domain.RunStatusQueued, UserMessageID: "msg_q_2"},
	)
	fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
		domain.ConversationMessage{ID: "msg_q_1", Role: domain.MessageRoleUser, Text: "first queued"},
		domain.ConversationMessage{ID: "msg_q_2", Role: domain.MessageRoleUser, Text: "second queued"},
	)
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))

	m = sendKey(t, m, press('s', tea.ModAlt))
	if len(fb.promotedQueuedRuns) != 1 || fb.promotedQueuedRuns[0] != "run_q_1" {
		t.Fatalf("expected Alt+S to promote oldest queued run_q_1, got %+v", fb.promotedQueuedRuns)
	}

	m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt))
	if m.composer.Value() != "second queued" {
		t.Fatalf("expected Alt+Up to load latest queued run into composer, got %q", m.composer.Value())
	}
	m = typeText(t, m, " edited")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press('c', tea.ModCtrl))
	assertScreen(t, m, []string{"/recover"}, nil)
	m = sendKey(t, typeText(t, m, "/recover"), press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.editedQueuedRuns) != 1 || fb.editedQueuedRuns[0].RunID != "run_q_2" || fb.editedQueuedRuns[0].Text != "second queued edited" {
		t.Fatalf("expected EditQueuedRun submitted, got %+v", fb.editedQueuedRuns)
	}

	m = sendKey(t, m, press('x', tea.ModAlt))
	if len(fb.cancelledQueuedRuns) != 1 || fb.cancelledQueuedRuns[0] != "run_q_2" {
		t.Fatalf("expected Alt+X to cancel latest queued run, got %+v", fb.cancelledQueuedRuns)
	}
}

func TestClickingTheTranscriptExpandsOpensDiffsAndForks(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	run1, run2 := domain.RunID("run_1"), domain.RunID("run_2")
	thread := fb.threads["thr_1"]
	thread.Runs = []domain.Run{
		{ID: run1, ThreadID: "thr_1", Ordinal: 1, ProviderInstanceID: "claude", ModelSelection: domain.ModelSelection{InstanceID: "claude", Model: "claude-sonnet-4"}, Status: domain.RunStatusCompleted},
		{ID: run2, ThreadID: "thr_1", Ordinal: 2, ProviderInstanceID: "codex", ModelSelection: domain.ModelSelection{InstanceID: "codex", Model: "gpt-5-codex"}, Status: domain.RunStatusCompleted},
	}
	thread.TurnItems = []domain.TurnItem{
		{ID: "i1", RunID: &run1, Type: domain.TurnItemUserMessage, Status: domain.TurnItemStatusCompleted, Text: "Plan the refactor"},
		{ID: "i2", RunID: &run1, Type: domain.TurnItemFileRead, Status: domain.TurnItemStatusCompleted, FileName: "pkg/engine.go"},
		{ID: "i3", RunID: &run1, Type: domain.TurnItemFileRead, Status: domain.TurnItemStatusCompleted, FileName: "pkg/store.go"},
		{ID: "i4", RunID: &run2, Type: domain.TurnItemUserMessage, Status: domain.TurnItemStatusCompleted, Text: "Now update the store"},
		{ID: "i5", RunID: &run2, Type: domain.TurnItemAssistantMessage, Status: domain.TurnItemStatusCompleted, Text: "Store updated"},
	}
	thread.Checkpoints = []domain.Checkpoint{{
		ID: "chk_2", ThreadID: "thr_1", RunID: &run2, OrdinalWithinScope: 2, Status: domain.CheckpointStatusReady,
		FilesTotal: &domain.CheckpointFileTotals{Count: 1, Additions: 4, Deletions: 1},
	}}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	assertScreen(t, m, []string{"Explored: 2 reads", "Switched to Codex"}, []string{"pkg/engine.go"})

	m = clickOn(t, m, "Explored: 2 reads")
	assertScreen(t, m, []string{"Read pkg/engine.go", "Read pkg/store.go"}, nil)

	m = clickOn(t, m, "1 file +4 -1")
	if m.diff == nil {
		t.Fatalf("expected the turn diff to open:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = clickOn(t, m, "Plan the refactor")
	assertScreen(t, m, []string{"Revert to here", "Fork from here", "first message"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = clickOn(t, m, "Now update the store")
	m = clickOn(t, m, "Fork from here")
	want := domain.ThreadForkSourcePoint{Type: "run", RunID: run1}
	if len(fb.forkInputs) != 1 || fb.forkInputs[0].SourcePoint != want {
		t.Fatalf("expected a fork that stops before the clicked prompt, got %+v", fb.forkInputs)
	}
	if m.ActiveThreadID() == "thr_1" || m.composer.Value() != "Now update the store" {
		t.Fatalf("expected the fork to open with the prompt ready to edit, got thread %q and %q", m.ActiveThreadID(), m.composer.Value())
	}
}

func proposePlan(p *domain.ThreadProjection, number int) {
	runID := domain.RunID(fmt.Sprintf("run_plan_%d", number))
	p.Thread.InteractionMode = domain.InteractionModePlan
	p.Runs = append(p.Runs, domain.Run{ID: runID, ThreadID: p.Thread.ID, Ordinal: 100 + number, Status: domain.RunStatusCompleted})
	p.Plans = append(p.Plans, domain.PlanArtifact{
		ID: domain.PlanID(fmt.Sprintf("pln_%d", number)), ThreadID: p.Thread.ID, RunID: &runID,
		Kind: domain.PlanKindProposedPlan, Status: domain.PlanStatusActive, Markdown: fmt.Sprintf("Ship step %d", number),
	})
}

func TestPlanPromptImplementsRefinesAndStaysOutOfTheWay(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)
	plans := 0
	propose := func() {
		t.Helper()
		plans++
		m = showThread(t, fb, m, func(p *domain.ThreadProjection) { proposePlan(p, plans) })
		tick()
	}

	propose()
	assertScreen(t, m, []string{"Plan ready", "Implement in worktree", "Refine"}, nil)
	m = typeText(t, m, "use less state")
	assertScreen(t, m, []string{"use less state"}, []string{"Plan ready"})
	m = sendKey(t, m, press('c', tea.ModCtrl))
	assertScreen(t, m, nil, []string{"Plan ready"})

	propose()
	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != planRefinePrefix || len(fb.sentMessages) != 0 {
		t.Fatalf("expected Refine to only prefill the composer, got %q and %+v", m.composer.Value(), fb.sentMessages)
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))

	propose()
	fb.failInteractionMode = errors.New("mode switch failed")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 0 {
		t.Fatalf("the plan must not be sent while the thread stays in plan mode, got %+v", fb.sentMessages)
	}
	assertScreen(t, m, []string{"mode switch failed", "Plan ready"}, nil)

	tick()
	fb.failInteractionMode = nil
	fb.failSend = errors.New("provider offline")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"provider offline", "Plan ready"}, nil)

	tick()
	fb.failSend, fb.sentMessages, fb.mutationOrder = nil, nil, nil
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != planImplementPreamble+"Ship step 3" {
		t.Fatalf("expected the plan to be sent, got %+v", fb.sentMessages)
	}
	if !slices.Equal(fb.mutationOrder, []string{"interaction:default", "send"}) {
		t.Fatalf("expected plan mode to end before the prompt is sent, got %v", fb.mutationOrder)
	}
	assertScreen(t, m, nil, []string{"Plan ready"})
}

func TestDiffViewerFitsShortTerminals(t *testing.T) {
	t.Parallel()
	m := bootModel(t, newFakeBackend(), 44, 12)
	defer m.Close()
	m = leader(t, m, 'd')
	view := screen(m)
	assertStrictFrameBounds(t, "short-diff", view, 44, 12)
	if !strings.Contains(view, "+ after") || !strings.Contains(view, "esc back") {
		t.Fatalf("expected the diff and a way back on a short terminal, got:\n%s", view)
	}
	m = sendKey(t, m, typed('d'))
	assertStrictFrameBounds(t, "short-diff-sources", screen(m), 44, 12)
	if !strings.Contains(screen(m), "Uncommitted changes") {
		t.Fatalf("expected the source dialog on a short terminal, got:\n%s", screen(m))
	}
}

func TestStrictFrameWidthAndHeightInvariantsAndMouseHitTesting(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()

	for _, sz := range [][2]int{{140, 36}, {100, 30}, {80, 24}} {
		m := bootModel(t, fb, sz[0], sz[1])
		assertStrictFrameBounds(t, fmt.Sprintf("default-%dx%d", sz[0], sz[1]), screen(m), sz[0], sz[1])

		m.setToast(toastInfo, "Transient info notice")
		assertStrictFrameBounds(t, fmt.Sprintf("toast-%dx%d", sz[0], sz[1]), screen(m), sz[0], sz[1])
		next, _ := m.Update(toastDismissMsg{id: m.toastID})
		m = next.(Model)
		if m.toastText != "" {
			t.Fatalf("expected toast auto-dismissed on matching toastDismissMsg")
		}

		m = sendKey(t, m, typed('?'))
		if !strings.Contains(screen(m), "Help") || !strings.Contains(screen(m), "Press ctrl+p") {
			t.Fatalf("expected ? to open help from an empty composer, got:\n%s", screen(m))
		}
		assertStrictFrameBounds(t, fmt.Sprintf("help-%dx%d", sz[0], sz[1]), screen(m), sz[0], sz[1])
		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEscape))

		m = sendKey(t, m, press('p', tea.ModCtrl))
		assertStrictFrameBounds(t, fmt.Sprintf("palette-%dx%d", sz[0], sz[1]), screen(m), sz[0], sz[1])
		m = sendKey(t, m, press(tea.KeyEscape))

		m = leader(t, m, 'm')
		assertStrictFrameBounds(t, fmt.Sprintf("model-picker-%dx%d", sz[0], sz[1]), screen(m), sz[0], sz[1])
		m = sendKey(t, m, press(tea.KeyEscape))

		m.Close()
	}

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = clickOn(t, m, "Claude Sonnet 4")
	if !strings.Contains(screen(m), "favorite alt+s") {
		t.Fatalf("expected clicking the model name to open the models dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	for _, r := range []paneRect{m.timelineRect, m.sidebarRect} {
		next, _ := m.Update(tea.MouseWheelMsg{X: r.x + 2, Y: r.y + 3, Button: tea.MouseWheelDown})
		m = next.(Model)
	}

	m = leader(t, m, 'n')
	if !m.IsDraftMode() {
		t.Fatalf("expected Ctrl+N to enter Draft Thread mode")
	}
	assertStrictFrameBounds(t, "home", screen(m), 140, 36)
	home := screen(m)
	if !strings.Contains(home, "ctrl+p commands") || !strings.Contains(home, "Ask anything") || strings.Contains(home, "• xocode") {
		t.Fatalf("unexpected Home screen after leaving a thread:\n%s", home)
	}
	m = clickOn(t, m, m.location())
	if !strings.Contains(screen(m), "· new worktree") {
		t.Fatalf("clicking the Home location did not switch to a new worktree:\n%s", screen(m))
	}
}

func TestFollowUpQueuesWithoutNativeSteeringAndSwitchRequiresCompatiblePermissions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.enforceSwitchMode = true

	// Configure acp-local to advertise SupportsSteeringByInterruptRestart=true but SupportsActiveSteering=false,
	// and only approval-required runtime mode (matching real ACP adapter capabilities).
	for i := range fb.providers {
		if fb.providers[i].InstanceID == "acp-local" {
			fb.providers[i].Capabilities.Turns.SupportsActiveSteering = false
			fb.providers[i].Capabilities.Turns.SupportsSteeringByInterruptRestart = true
			fb.providers[i].Capabilities.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
		}
	}

	fb.threads["thr_1"].Thread.ProviderInstanceID = "claude"
	fb.threads["thr_1"].Thread.RuntimeMode = domain.RuntimeModeFullAccess

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = leader(t, m, 'm')
	m = typeText(t, m, "acp-default")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveProjection().Thread.ProviderInstanceID != "claude" || m.ActiveProjection().Thread.RuntimeMode != domain.RuntimeModeFullAccess || len(fb.mutationOrder) != 0 || !strings.Contains(screen(m), "Confirm switch provider") {
		t.Fatalf("incompatible selection must require confirmation before mutating, mutations %v, screen:\n%s", fb.mutationOrder, screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m, cmd := m.setPermissions(domain.RuntimeModeApprovalRequired)
	m = runCmd(t, m, cmd)
	m = leader(t, m, 'm')
	m = typeText(t, m, "acp-default")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveProjection().Thread.ProviderInstanceID != "acp-local" {
		t.Fatalf("compatible switch failed, notice %q", m.toastText)
	}
	activeRunID := domain.RunID("run_acp_active")
	fb.mu.Lock()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID:       activeRunID,
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})
	fb.mu.Unlock()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))

	m = typeText(t, m, "follow up while running")
	if view := screen(m); !strings.Contains(view, "↵ queue") || !strings.Contains(view, "interrupt and send") || strings.Contains(view, "steer") {
		t.Fatalf("composer must queue by default and offer to interrupt when the provider lacks active steering:\n%s", view)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].DispatchMode != "" {
		t.Fatalf("expected automatic delivery for ordinary follow-up, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "drop that and do this")
	leader(t, m, tea.KeyEnter)
	if len(fb.sentMessages) != 2 || fb.sentMessages[1].DispatchMode != domain.DispatchSteerActive {
		t.Fatalf("expected the other follow-up to steer by restarting, got %+v", fb.sentMessages)
	}

}

func TestSlashEffortFastReconciliationAndSequentialPlanImplement(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.ModelSelection = domain.ModelSelection{
		InstanceID: "codex",
		Model:      "gpt-6.2-sol",
		Options: map[string]any{
			"effort":      "low",
			"serviceTier": "default",
		},
	}
	fb.threads["thr_1"].Thread.InteractionMode = domain.InteractionModePlan

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m, cmd := m.executeSlashCommand(SlashCommand{Name: "effort", Args: []string{"high"}})
	m = runCmd(t, m, cmd)
	opts := m.ActiveProjection().Thread.ModelSelection.Options
	if opts["effort"] != "high" {
		t.Fatalf("expected /effort high to update canonical effort key, got %+v", opts)
	}
	if _, hasLegacy := opts["reasoningEffort"]; hasLegacy {
		t.Fatalf("expected /effort high to remove competing reasoningEffort key, got %+v", opts)
	}

	m, cmd = m.executeSlashCommand(SlashCommand{Name: "effort", Args: []string{"default"}})
	m = runCmd(t, m, cmd)
	opts = m.ActiveProjection().Thread.ModelSelection.Options
	if _, hasEff := opts["effort"]; hasEff {
		t.Fatalf("expected /effort default to clear canonical effort key, got %+v", opts)
	}

	m, cmd = m.executeSlashCommand(SlashCommand{Name: "fast", Args: []string{"on"}})
	m = runCmd(t, m, cmd)
	opts = m.ActiveProjection().Thread.ModelSelection.Options
	if opts["fastMode"] != true {
		t.Fatalf("expected /fast on to set fastMode=true, got %+v", opts)
	}
	if _, hasTier := opts["serviceTier"]; hasTier {
		t.Fatalf("expected /fast on to remove competing serviceTier, got %+v", opts)
	}

	fb.threads["thr_1"].Thread.ModelSelection.Options["serviceTier"] = "priority"
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	m, cmd = m.executeSlashCommand(SlashCommand{Name: "fast", Args: []string{"off"}})
	m = runCmd(t, m, cmd)
	opts = m.ActiveProjection().Thread.ModelSelection.Options
	if v, ok := opts["fastMode"].(bool); !ok || v {
		t.Fatalf("expected /fast off to preserve explicit fastMode=false, got %+v", opts)
	}
	if _, hasTier := opts["serviceTier"]; hasTier {
		t.Fatalf("expected /fast off to remove competing serviceTier, got %+v", opts)
	}

	m.enterDraftMode()
	m.draft.Options = map[string]any{"effort": "low", "serviceTier": "priority"}
	m, _ = m.executeSlashCommand(SlashCommand{Name: "effort", Args: []string{"xhigh"}})
	if m.draft.Options["effort"] != "xhigh" {
		t.Fatalf("expected draft /effort xhigh to update canonical effort, got %+v", m.draft.Options)
	}
	m, _ = m.executeSlashCommand(SlashCommand{Name: "effort", Args: []string{"default"}})
	if _, hasEff := m.draft.Options["effort"]; hasEff {
		t.Fatalf("expected draft /effort default to clear effort, got %+v", m.draft.Options)
	}
	m, _ = m.executeSlashCommand(SlashCommand{Name: "fast", Args: []string{"off"}})
	if v, ok := m.draft.Options["fastMode"].(bool); !ok || v {
		t.Fatalf("expected draft /fast off to preserve explicit fastMode=false, got %+v", m.draft.Options)
	}
	if _, hasTier := m.draft.Options["serviceTier"]; hasTier {
		t.Fatalf("expected draft /fast off to remove competing serviceTier, got %+v", m.draft.Options)
	}
}

func TestSlashNewAndWorktreeFillTheHomeDraft(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 140, 36, WithVersion("9.9.9"))
	defer m.Close()
	m = runCmd(t, m, m.loadSnapshotCmd())

	submit := func(text string) CreateThreadInput {
		t.Helper()
		before := len(fb.createdInputs)
		m = typeText(t, m, text)
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.createdInputs) != before+1 {
			t.Fatalf("expected %q to create a thread, got %d inputs:\n%s", text, len(fb.createdInputs), screen(m))
		}
		return fb.createdInputs[before]
	}
	command := func(text string) {
		t.Helper()
		m = typeText(t, m, text)
		m = sendKey(t, m, press(tea.KeyEnter))
	}

	command("/new Worktree Refactor")
	if !m.IsDraftMode() {
		t.Fatalf("expected /new to open a draft")
	}
	assertScreen(t, m, []string{"New thread Worktree Refactor", "xocode 9.9.9"}, []string{"new worktree"})

	command("/worktree")
	m = sendKey(t, m, press(tea.KeyTab))
	command("main")
	assertScreen(t, m, []string{"new worktree from main", "New thread Worktree Refactor"}, []string{"Base ref"})

	first := submit("split the store package")
	if first.Title != "Worktree Refactor" || !first.UseWorktree || first.Branch != "" || first.BaseRef != "main" ||
		first.InitialMessage != "split the store package" {
		t.Fatalf("unexpected input from a titled worktree draft: %+v", first)
	}

	command("/worktree feature-x develop")
	second := submit("add a migration")
	if second.Title != "add a migration" || !second.UseWorktree || second.Branch != "feature-x" || second.BaseRef != "develop" {
		t.Fatalf("unexpected input from /worktree with arguments: %+v", second)
	}

	command("/worktree feature-y main")
	m = clickOn(t, m, "new worktree")
	third := submit("stay in the checkout")
	if third.UseWorktree || third.Branch != "" || third.BaseRef != "" {
		t.Fatalf("expected a local draft to drop the worktree refs, got %+v", third)
	}
}

func TestCtrlNPreservesSelectedProjectInMultiProjectWorkspace(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	proj2 := domain.Project{
		ID:                 "prj_2",
		Title:              "second-repo",
		WorkspaceRoot:      "/repo/second",
		DefaultUseWorktree: true,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	fb.projects = append(fb.projects, proj2)
	fb.threads["thr_2"].Thread.ProjectID = "prj_2"

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	selected, cmd := m.selectThread("thr_2")
	m = runCmd(t, selected, cmd)
	if m.activeProjectID() != "prj_2" {
		t.Fatalf("expected active project prj_2, got %q", m.activeProjectID())
	}

	m = leader(t, m, 'n')
	if !m.IsDraftMode() || m.draft.ProjectID != "prj_2" || !m.draft.UseWorktree {
		t.Fatalf("expected draft mode to preserve prj_2 and its defaults, got draft=%+v", m.draft)
	}

	m = typeText(t, m, "work in second repo")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 || fb.createdInputs[0].ProjectID != "prj_2" {
		t.Fatalf("expected draft submission to target prj_2, got %+v", fb.createdInputs)
	}
}

func TestFailedSwitchToAFullAccessOnlyProviderKeepsTheThreadsPermissions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.enforceSwitchMode = true
	fb.failSwitch = errors.New("provider acp-local does not support interaction mode plan")
	for i := range fb.providers {
		if fb.providers[i].InstanceID == "acp-local" {
			fb.providers[i].Capabilities.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeFullAccess}
		}
	}
	fb.threads["thr_1"].Thread.ProviderInstanceID = "claude"
	fb.threads["thr_1"].Thread.RuntimeMode = domain.RuntimeModeApprovalRequired

	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	m = leader(t, m, 'm')
	m = typeText(t, m, "acp-default")
	m = sendKey(t, m, press(tea.KeyEnter))

	fb.mu.Lock()
	thread := fb.threads["thr_1"].Thread
	fb.mu.Unlock()
	if thread.ProviderInstanceID != "claude" || thread.RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("after a failed switch the thread is on %s in %s, want claude in approval-required (toast %q)", thread.ProviderInstanceID, thread.RuntimeMode, m.toastText)
	}
}

func TestModelSelectionUXShortcutsMouseSlashAndFreshDraft(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.enforceSwitchMode = true
	fb.providers[0].Capabilities.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}
	fb.providers[0].Models = []provider.ModelInfo{
		{
			ID:          "claude-opus-5-5",
			DisplayName: "Claude Opus 5.5",
			Aliases:     []string{"opus"},
			IsDefault:   true,
			Options: []provider.ModelOptionDescriptor{
				{
					ID:    "effort",
					Label: "Reasoning Effort",
					Kind:  provider.ModelOptionSelect,
					Role:  "reasoning",
					Choices: []provider.ModelOptionChoice{
						{ID: "medium", Label: "Medium", IsDefault: true},
						{ID: "high", Label: "High"},
					},
				},
				{
					ID:          "fastMode",
					Label:       "Fast Mode",
					Kind:        provider.ModelOptionBoolean,
					Role:        "speed",
					DefaultBool: false,
				},
			},
		},
		{
			ID:          "claude-sonnet-5-5",
			DisplayName: "Claude Sonnet 5.5",
			Aliases:     []string{"sonnet"},
		},
	}
	fb.providers[1].Capabilities.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeFullAccess,
	}
	fb.providers[1].DefaultModel = "gpt-6.2-sol"
	fb.providers[1].Models = []provider.ModelInfo{
		{
			ID:          "gpt-6.2-sol",
			DisplayName: "GPT-6.2 Sol",
			IsDefault:   true,
			Options: []provider.ModelOptionDescriptor{
				{
					ID:    "effort",
					Label: "Reasoning Effort",
					Kind:  provider.ModelOptionSelect,
					Role:  "reasoning",
					Choices: []provider.ModelOptionChoice{
						{ID: "low", Label: "Low", IsDefault: true},
						{ID: "high", Label: "High"},
					},
				},
				{
					ID:    "serviceTier",
					Label: "Service Tier",
					Kind:  provider.ModelOptionSelect,
					Role:  "speed",
					Choices: []provider.ModelOptionChoice{
						{ID: "default", Label: "Standard", IsDefault: true},
						{ID: "priority", Label: "Fast"},
					},
				},
			},
		},
	}
	fb.threads["thr_1"].Thread.ModelSelection = domain.ModelSelection{
		InstanceID: "claude",
		Model:      "claude-opus-5-5",
	}
	fb.threads["thr_1"].Thread.RuntimeMode = domain.RuntimeModeAuto

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = leader(t, m, 'm')
	if !strings.Contains(screen(m), "Claude Sonnet 5.5") {
		t.Fatalf("expected ctrl+x m to open the models dialog:\n%s", screen(m))
	}

	next, _ := m.Update(modelsDiscoveredMsg{
		discovered: map[domain.ProviderInstanceID]provider.ProbeResult{
			"claude": {
				InstanceID:   "claude",
				Driver:       domain.DriverClaude,
				DisplayName:  "Claude Code",
				Installed:    true,
				Available:    true,
				DefaultModel: "claude-opus-5-5",
				Capabilities: fb.providers[0].Capabilities,
				Models: append(append([]provider.ModelInfo(nil), fb.providers[0].Models...), provider.ModelInfo{
					ID:          "claude-fable-5-2",
					DisplayName: "Claude Fable 5.2",
				}),
			},
		},
	})
	m = next.(Model)
	if !strings.Contains(screen(m), "Claude Fable 5.2") {
		t.Fatalf("expected the discovered model in the already open dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = clickOn(t, m, "Auto")
	if !strings.Contains(screen(m), "Never ask") {
		t.Fatalf("expected clicking the permissions pill to open the permissions dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/provider")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(screen(m), "favorite alt+s") {
		t.Fatalf("expected one Enter on the /provider popup to open the models dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/mode")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(screen(m), "Propose a plan") {
		t.Fatalf("expected one Enter on the /mode popup to open the mode dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/model sonnet")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveProjection().Thread.ModelSelection.Model != "claude-sonnet-5-5" {
		t.Fatalf("expected /model sonnet resolved to claude-sonnet-5-5, got %q", m.ActiveProjection().Thread.ModelSelection.Model)
	}

	m = typeText(t, m, "/provider nonexistent")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "available:") {
		t.Fatalf("expected error toast listing available providers, got level=%v text=%q", m.toastLevel, m.toastText)
	}

	m, changeMode := m.setPermissions(domain.RuntimeModeApprovalRequired)
	m = runCmd(t, m, changeMode)
	m = leader(t, m, 'm')
	m = typeText(t, m, "gpt-6.2-sol")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveProjection().Thread.ProviderInstanceID != "codex" || m.ActiveProjection().Thread.RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("expected a switch to codex after selecting Supervised mode, got prov=%s mode=%s toast=%q",
			m.ActiveProjection().Thread.ProviderInstanceID, m.ActiveProjection().Thread.RuntimeMode, m.toastText)
	}

	m = leader(t, m, 'n')
	if !m.IsDraftMode() || m.draft.ProviderID != m.defaultConfig.Defaults.Provider || m.draft.Model == "gpt-6.2-sol" {
		t.Fatalf("new draft did not use defaults %+v", m.draft)
	}
	m = leader(t, m, 'm')
	m = typeText(t, m, "gpt-6.2-sol")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = clickOn(t, m, m.location())
	if !m.draft.UseWorktree {
		t.Fatalf("expected clicking the location on Home to select a new worktree")
	}

	for _, command := range []string{"/effort high", "/speed", "Fast"} {
		m = typeText(t, m, command)
		m = sendKey(t, m, press(tea.KeyEnter))
	}
	m = typeText(t, m, "carry the selection")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 {
		t.Fatalf("expected 1 created thread from the draft, got %d", len(fb.createdInputs))
	}
	created := fb.createdInputs[0]
	if created.ModelSelection.InstanceID != "codex" || created.ModelSelection.Model != "gpt-6.2-sol" {
		t.Fatalf("expected the draft to create with codex/gpt-6.2-sol, got %+v", created.ModelSelection)
	}
	if created.ModelSelection.Options["effort"] != "high" || created.ModelSelection.Options["serviceTier"] != "priority" {
		t.Fatalf("expected descriptor option keys effort=high and serviceTier=priority, got %+v", created.ModelSelection.Options)
	}
}

func TestModelsDialogAllowsAProviderSwitchOnceTheRunEnds(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID:       "run_live",
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})

	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected active thread thr_1, got %q", m.ActiveThreadID())
	}

	m = leader(t, m, 'm')
	m = typeText(t, m, "gpt-5-codex")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches) != 0 || len(m.dialogs) != 1 {
		t.Fatalf("expected provider switch blocked while run_live is active:\n%s", screen(m))
	}

	completed := *fb.threads["thr_1"]
	completed.Runs = append([]domain.Run(nil), completed.Runs...)
	completed.Runs[len(completed.Runs)-1].Status = domain.RunStatusCompleted
	next, cmd := m.Update(backendEventMsg{
		ok: true,
		event: Event{
			Type:       EventThreadUpdated,
			ThreadID:   "thr_1",
			Projection: &completed,
		},
	})
	m = runCmd(t, next.(Model), cmd)

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected provider switch unblocked after run completion while the dialog stayed open:\n%s", screen(m))
	}
	if len(fb.providerSwitches) != 1 || fb.providerSwitches[0].InstanceID != "codex" {
		t.Fatalf("expected provider switch to codex after run completed, got %+v", fb.providerSwitches)
	}
}

func TestQueuedRowOpensTheQueueAndEditingKeepsTheDraft(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs,
		domain.Run{ID: "run_active_q", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
		domain.Run{ID: "run_q_1", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q_1"},
		domain.Run{ID: "run_q_2", ThreadID: "thr_1", Ordinal: 4, Status: domain.RunStatusQueued, UserMessageID: "msg_q_2"},
	)
	fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
		domain.ConversationMessage{ID: "msg_q_1", Role: domain.MessageRoleUser, Text: "first queued"},
		domain.ConversationMessage{ID: "msg_q_2", Role: domain.MessageRoleUser, Text: "second queued"},
	)
	m := bootModel(t, fb, 100, 32)
	defer m.Close()
	assertScreen(t, m, []string{"2 queued · first queued", "42.5K ("}, nil)
	m = typeText(t, m, "unsent draft")
	assertScreen(t, m, []string{"↵ steer"}, nil)

	m = clickOn(t, m, "2 queued")
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('x', tea.ModAlt))
	if len(fb.cancelledQueuedRuns) != 0 {
		t.Fatalf("one press must not cancel, got %v", fb.cancelledQueuedRuns)
	}
	m = sendKey(t, m, press('x', tea.ModAlt))
	if !slices.Equal(fb.cancelledQueuedRuns, []domain.RunID{"run_q_2"}) {
		t.Fatalf("expected the selected prompt to be cancelled, got %v", fb.cancelledQueuedRuns)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != "first queued" {
		t.Fatalf("expected the queued prompt in the composer, got %q", m.composer.Value())
	}
	m = typeText(t, m, " edited")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.editedQueuedRuns) != 1 || fb.editedQueuedRuns[0].RunID != "run_q_1" || fb.editedQueuedRuns[0].Text != "first queued edited" ||
		len(fb.editedQueuedRuns[0].AttachmentPaths) != 0 {
		t.Fatalf("expected the edit to be saved, got %+v", fb.editedQueuedRuns)
	}
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "unsent draft" {
		t.Fatalf("expected the stashed draft back, got %q", m.composer.Value())
	}
}

func TestHeldQueueIsShownInQueueOrderAndCanBeResumedStartedAndReordered(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	for i, queued := range []struct {
		id       string
		text     string
		position int
	}{{"1", "first sent", 2}, {"2", "moved ahead", 1}, {"3", "last sent", 3}} {
		messageID := domain.MessageID("msg_q_" + queued.id)
		fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
			domain.ConversationMessage{ID: messageID, Role: domain.MessageRoleUser, Text: queued.text})
		fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
			ID: domain.RunID("run_q_" + queued.id), ThreadID: "thr_1", Ordinal: i + 2, Status: domain.RunStatusQueued,
			UserMessageID: messageID, QueuePosition: &queued.position, QueueHeld: true,
		})
	}
	head := 0
	session := domain.ProviderSessionID("pses_background")
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID: "run_wake", ThreadID: "thr_1", Ordinal: 5, Status: domain.RunStatusQueued,
		QueuePosition: &head, ContinuesSessionID: &session,
	})
	m := bootModel(t, fb, 100, 32)
	defer m.Close()
	assertScreen(t, m, []string{"3 queued (held, /resume) · moved ahead"}, nil)

	m = clickOn(t, m, "3 queued")
	assertScreen(t, m, []string{"held · edit", "start now", "resume", "move up", "move down"}, nil)
	m = sendKey(t, m, press(tea.KeyUp, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyDown, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyUp, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyDown, tea.ModShift))
	m = sendKey(t, m, press('r', tea.ModAlt))
	m = sendKey(t, m, press('g', tea.ModAlt))
	want := []string{
		"move run_q_2 before run_q_3",
		"move run_q_1 before run_q_2",
		"move run_q_1 to the end",
		"start run_q_1",
		"resume",
	}
	if !slices.Equal(fb.queueActions, want) {
		t.Fatalf("queue actions = %q, want %q", fb.queueActions, want)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"3 queued · moved ahead"}, []string{"held"})

	m = typeText(t, m, "/resume")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.queueActions) != len(want)+1 || fb.queueActions[len(want)] != "resume" {
		t.Fatalf("expected /resume to resume the queue, got %q", fb.queueActions)
	}
}

func TestWorktreeLaunchShowsItsPhaseAndRetriesFromTheComposer(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()
	update := func(run domain.Run) {
		t.Helper()
		proj := *m.ActiveProjection()
		proj.Runs = append(slices.DeleteFunc(slices.Clone(proj.Runs), func(r domain.Run) bool { return r.ID == run.ID }), run)
		fb.mu.Lock()
		fb.threads[proj.Thread.ID] = &proj
		fb.mu.Unlock()
		fb.pushEvent(Event{Type: EventThreadUpdated, ThreadID: proj.Thread.ID, Projection: &proj})
		m = drainQueuedEvents(t, m)
	}

	preparing := domain.Run{
		ID: "run_prepared", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusPreparing,
		WorkspacePreparation: &domain.RunPreparation{Phase: domain.PreparationPhaseWorktree, WorktreePath: "/repo/.worktrees/tui", RunSetup: true},
	}
	update(preparing)
	assertScreen(t, m, []string{"creating worktree", "esc interrupt"}, nil)
	preparing.WorkspacePreparation = &domain.RunPreparation{Phase: domain.PreparationPhaseSetup, WorktreePath: "/repo/.worktrees/tui", RunSetup: true}
	update(preparing)
	assertScreen(t, m, []string{"running setup scripts"}, []string{"creating worktree"})

	failed := preparing
	failed.Status = domain.RunStatusFailed
	update(failed)
	assertScreen(t, m, nil, []string{"running setup scripts"})
	m = typeText(t, m, "/retry")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.retriedThreads, []domain.ThreadID{"thr_1"}) {
		t.Fatalf("expected /retry to retry the failed preparation of thr_1, got %v", fb.retriedThreads)
	}
}

func TestComposerDetailsStayClickableOnNarrowWidth(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 44, 24)
	defer m.Close()

	m = leader(t, m, 'n')
	m.draft.Model = "claude-very-long-model-name-for-narrow-strip"
	m.draft.RuntimeMode = domain.RuntimeModeFullAccess
	m.draft.InteractionMode = domain.InteractionModePlan
	m.recalculateLayout()

	m = clickOn(t, m, "Full access")
	if !strings.Contains(screen(m), "Never ask") || m.draft.InteractionMode != domain.InteractionModePlan || m.draft.UseWorktree {
		t.Fatalf("clicking the permission mode must only open the permissions dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m = clickOn(t, m, "claude-very")
	if !strings.Contains(screen(m), "favorite alt+s") || m.draft.InteractionMode != domain.InteractionModePlan {
		t.Fatalf("clicking the model must only open the models dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m = clickOn(t, m, "Plan")
	if m.draft.InteractionMode != domain.InteractionModeDefault || len(m.dialogs) != 0 {
		t.Fatalf("clicking the mode must switch back to Build:\n%s", screen(m))
	}
}

func bootWithActiveRun(t *testing.T) (*fakeBackend, Model, *tea.Msg) {
	t.Helper()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID:       "run_active",
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})
	m := bootModel(t, fb, 140, 40)
	t.Cleanup(m.Close)
	expiry := new(tea.Msg)
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		*expiry = msg
		return nil
	}
	return fb, m, expiry
}

func expire(m Model, msg tea.Msg) Model {
	next, _ := m.Update(msg)
	return next.(Model)
}

func TestEscKeepsDraftAndInterruptsOnlyOnSecondPress(t *testing.T) {
	t.Parallel()
	fb, m, expiry := bootWithActiveRun(t)
	m = typeText(t, m, "half written")

	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.interruptedRuns) != 0 || !strings.Contains(screen(m), "esc again to interrupt") {
		t.Fatalf("one esc must only arm the interrupt, got runs=%v\n%s", fb.interruptedRuns, screen(m))
	}
	m = expire(m, *expiry)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.interruptedRuns) != 0 {
		t.Fatalf("an expired first press must not count, got %v", fb.interruptedRuns)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if !slices.Equal(fb.interruptedRuns, []domain.RunID{"run_active"}) {
		t.Fatalf("expected the second press to interrupt, got %v", fb.interruptedRuns)
	}
	if m.composer.Value() != "half written" {
		t.Fatalf("esc must keep the draft, got %q", m.composer.Value())
	}
}

func TestEscForceStopsARunWhoseProviderIgnoredTheStop(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	runID, now := domain.RunID("run_active"), time.Now().UTC()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{ID: runID, ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning})
	fb.threads["thr_1"].TurnItems = append(fb.threads["thr_1"].TurnItems, domain.TurnItem{
		ID:             "itm_stop",
		Type:           domain.TurnItemRunInterruptRequest,
		ThreadID:       "thr_1",
		RunID:          &runID,
		Status:         domain.TurnItemStatusPending,
		UnresponsiveAt: &now,
		UpdatedAt:      now,
	})
	m := bootModel(t, fb, 140, 40)
	t.Cleanup(m.Close)
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	if view := screen(m); !strings.Contains(view, "esc force stop") || !strings.Contains(view, "The provider did not confirm the stop") {
		t.Fatalf("expected the ignored stop to be shown with a force stop:\n%s", view)
	}

	m.handleResize(40, 12)
	assertScreen(t, m, []string{"esc force stop"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"esc again to force stop"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if !slices.Equal(fb.forceStoppedRuns, []domain.RunID{runID}) || len(fb.interruptedRuns) != 0 {
		t.Fatalf("expected the second esc to force stop, got force=%v interrupt=%v", fb.forceStoppedRuns, fb.interruptedRuns)
	}
}

func TestCtrlCClearsDraftThenInterruptsAndQuitsOnlyWhenIdle(t *testing.T) {
	t.Parallel()
	fb, m, _ := bootWithActiveRun(t)
	m = typeText(t, m, "half written")
	ctrlC := press('c', tea.ModCtrl)

	m = sendKey(t, m, ctrlC)
	if m.composer.Value() != "" || len(fb.interruptedRuns) != 0 {
		t.Fatalf("first ctrl+c must only clear the draft, got %q and %v", m.composer.Value(), fb.interruptedRuns)
	}
	m = sendKey(t, m, ctrlC)
	if !slices.Equal(fb.interruptedRuns, []domain.RunID{"run_active"}) {
		t.Fatalf("expected ctrl+c on an empty draft to interrupt, got %v", fb.interruptedRuns)
	}

	idle := bootModel(t, newFakeBackend(), 140, 40)
	defer idle.Close()
	idle = typeText(t, idle, "half written")
	idle = sendKey(t, idle, ctrlC)
	assertScreen(t, idle, []string{"Draft stashed", "ctrl+s"}, []string{"half written"})
	_, cmd := idle.Update(ctrlC)
	if cmd == nil {
		t.Fatal("expected ctrl+c on an idle empty draft to quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("expected a quit message")
	}
}

func TestLeaderChordExpiresAndIgnoresStaleTimers(t *testing.T) {
	t.Parallel()
	_, m, expiry := bootWithActiveRun(t)

	m = sendKey(t, m, press('x', tea.ModCtrl))
	if !strings.Contains(screen(m), "l threads") || !strings.Contains(screen(m), "m models") {
		t.Fatalf("expected the pending leader to list its keys:\n%s", screen(m))
	}
	m = expire(m, *expiry)
	m = typeText(t, m, "l")
	if m.composer.Value() != "l" || strings.Contains(screen(m), "actions alt+m") {
		t.Fatalf("a key after the leader timed out must be typed, got %q", m.composer.Value())
	}

	m = sendKey(t, m, press('x', tea.ModCtrl))
	stale := *expiry
	m = sendKey(t, m, press(tea.KeyEscape))
	m = sendKey(t, m, press('x', tea.ModCtrl))
	m = expire(m, stale)
	m = sendKey(t, m, typed('l'))
	if !strings.Contains(screen(m), "actions alt+m") || m.composer.Value() != "l" {
		t.Fatalf("an older timer must not cancel a newer leader, got draft=%q:\n%s", m.composer.Value(), screen(m))
	}
}

func TestMessageStartingWithAPathIsSentNotRunAsCommand(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/etc/hosts looks wrong")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "/etc/hosts looks wrong" {
		t.Fatalf("expected the path to be sent as a message, got %+v", fb.sentMessages)
	}
}

func TestEffortCycleWalksTheModelChoices(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers[0].Models = []provider.ModelInfo{{
		ID: "claude-sonnet-4",
		Options: []provider.ModelOptionDescriptor{{
			ID:   "reasoningEffort",
			Kind: provider.ModelOptionSelect,
			Role: "reasoning",
			Choices: []provider.ModelOptionChoice{
				{ID: "low"}, {ID: "medium", IsDefault: true}, {ID: "high"},
			},
		}},
	}}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	for range 3 {
		m = sendKey(t, m, press('t', tea.ModCtrl))
		m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	}
	var efforts []any
	for _, selection := range fb.modelSelections {
		efforts = append(efforts, selection.Options["reasoningEffort"])
	}
	if !slices.Equal(efforts, []any{"high", "low", "medium"}) {
		t.Fatalf("expected the effort to cycle from the default and wrap, got %v", efforts)
	}
}

func BenchmarkLiveTranscriptFrame(b *testing.B) {
	p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thread", Title: "Build"}}
	output := strings.Repeat("\x1b[32mok\x1b[0m   internal/example\n", 40)
	for i := range 300 {
		id := domain.RunID(fmt.Sprintf("run-%d", i))
		attempt := domain.RunAttemptID(fmt.Sprintf("attempt-%d", i))
		p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, ActiveAttemptID: &attempt, Status: domain.RunStatusCompleted})
		p.Attempts = append(p.Attempts, domain.RunAttempt{ID: attempt, RunID: id})
		p.TurnItems = append(p.TurnItems,
			domain.TurnItem{ID: domain.TurnItemID("prompt-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: "Check the build"},
			domain.TurnItem{ID: domain.TurnItemID("tool-" + id), RunID: &id, Type: domain.TurnItemCommandExecution, Command: "make check", Output: output},
			domain.TurnItem{ID: domain.TurnItemID("reply-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: "All **checks** passed."},
		)
	}
	m := NewModel(nil, WithInitialThread(p.Thread.ID))
	defer m.Close()
	withReply := func(text string) *domain.ThreadProjection {
		next := p
		next.TurnItems = append(slices.Clip(p.TurnItems), domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: text, Streaming: true})
		return &next
	}
	replies := []*domain.ThreadProjection{withReply("Building"), withReply("Checking")}
	m, _ = m.applyThreadProjection(p, 1)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		reply := replies[i%len(replies)]
		next, _ := m.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, Projection: reply}})
		m = next.(Model)
		if !strings.Contains(m.View().Content, reply.TurnItems[len(p.TurnItems)].Text) {
			b.Fatal("missing latest reply")
		}
		i++
	}
}

func makeLiveHistoryProjection(runCount, outputLines int) domain.ThreadProjection {
	p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thread", Title: "Build"}}
	output := strings.Repeat("\x1b[32mok\x1b[0m   internal/example\n", outputLines)
	for i := range runCount {
		id := domain.RunID(fmt.Sprintf("run-%d", i))
		attempt := domain.RunAttemptID(fmt.Sprintf("attempt-%d", i))
		p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, ActiveAttemptID: &attempt, Status: domain.RunStatusCompleted})
		p.Attempts = append(p.Attempts, domain.RunAttempt{ID: attempt, RunID: id})
		p.TurnItems = append(p.TurnItems,
			domain.TurnItem{ID: domain.TurnItemID("prompt-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: "Check the build"},
			domain.TurnItem{ID: domain.TurnItemID("tool-" + id), RunID: &id, Type: domain.TurnItemCommandExecution, Command: "make check", Output: output},
			domain.TurnItem{ID: domain.TurnItemID("reply-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: "All **checks** passed."},
		)
	}
	return p
}

func mustDomainEvent(tb testing.TB, threadID domain.ThreadID, evType domain.EventType, payload any) domain.DomainEvent {
	tb.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		tb.Fatalf("marshal %s: %v", evType, err)
	}
	return domain.DomainEvent{
		Type:       evType,
		ThreadID:   threadID,
		OccurredAt: time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		Payload:    raw,
	}
}

func BenchmarkLiveDomainEventTranscriptFrame(b *testing.B) {
	for _, runCount := range []int{20, 200, 300} {
		b.Run(fmt.Sprintf("%druns", runCount), func(b *testing.B) {
			p := makeLiveHistoryProjection(runCount, 40)
			p.TurnItems = append(p.TurnItems, domain.TurnItem{
				ID:        "latest",
				Type:      domain.TurnItemAssistantMessage,
				Text:      "Starting",
				Streaming: true,
			})
			m := NewModel(nil, WithInitialThread(p.Thread.ID))
			defer m.Close()
			m, _ = m.applyThreadProjection(p, 1)
			shell := domain.BuildThreadShell(p)

			evA := mustDomainEvent(b, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
				Item: domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: "Building", Streaming: true},
			})
			evB := mustDomainEvent(b, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
				Item: domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: "Checking", Streaming: true},
			})
			events := []domain.DomainEvent{evA, evB}
			expected := []string{"Building", "Checking"}

			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				idx := i % len(events)
				next, _ := m.Update(backendEventMsg{ok: true, event: Event{
					Type:         EventThreadUpdated,
					ThreadID:     p.Thread.ID,
					Shell:        &shell,
					DomainEvents: []domain.DomainEvent{events[idx]},
				}})
				m = next.(Model)
				if !strings.Contains(m.View().Content, expected[idx]) {
					b.Fatal("missing latest reply")
				}
				i++
			}
		})
	}
}

func TestLiveDomainEventTailSyncScalesConstantlyWithHistorySize(t *testing.T) {
	measureTailSync := func(runCount int) float64 {
		p := makeLiveHistoryProjection(runCount, 120)
		m := NewModel(nil, WithInitialThread(p.Thread.ID))
		defer m.Close()
		m, _ = m.applyThreadProjection(p, 1)
		if got := m.timeline.LastSyncHashedItems(); got <= runCount*3 {
			t.Fatalf("%d runs initial sync hashed %d items, want > %d", runCount, got, runCount*3)
		}

		shell := domain.BuildThreadShell(p)
		appendEv := mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: "Starting", Streaming: true},
		})
		next, _ := m.Update(backendEventMsg{ok: true, event: Event{
			Type:         EventThreadUpdated,
			ThreadID:     p.Thread.ID,
			Shell:        &shell,
			DomainEvents: []domain.DomainEvent{appendEv},
		}})
		m = next.(Model)
		if got := m.timeline.LastSyncHashedItems(); got != 1 {
			t.Fatalf("%d runs tail append hashed %d items, want 1", runCount, got)
		}

		evA := mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: "Building", Streaming: true},
		})
		evB := mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "latest", Type: domain.TurnItemAssistantMessage, Text: "Checking", Streaming: true},
		})
		events := []domain.DomainEvent{evA, evB}
		for i := range 4 {
			next, _ := m.Update(backendEventMsg{ok: true, event: Event{
				Type:         EventThreadUpdated,
				ThreadID:     p.Thread.ID,
				Shell:        &shell,
				DomainEvents: []domain.DomainEvent{events[i%2]},
			}})
			m = next.(Model)
			if got := m.timeline.LastSyncHashedItems(); got != 1 {
				t.Fatalf("%d runs warm-up tail mutate hashed %d items, want 1", runCount, got)
			}
		}

		i := 0
		allocs := testing.AllocsPerRun(20, func() {
			next, _ := m.Update(backendEventMsg{ok: true, event: Event{
				Type:         EventThreadUpdated,
				ThreadID:     p.Thread.ID,
				Shell:        &shell,
				DomainEvents: []domain.DomainEvent{events[i%2]},
			}})
			m = next.(Model)
			if got := m.timeline.LastSyncHashedItems(); got != 1 {
				t.Fatalf("%d runs tail mutate hashed %d items, want 1", runCount, got)
			}
			i++
		})

		nonTailEv := mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "prompt-run-0", Type: domain.TurnItemUserMessage, Text: "Check the build (edited)"},
		})
		next, _ = m.Update(backendEventMsg{ok: true, event: Event{
			Type:         EventThreadUpdated,
			ThreadID:     p.Thread.ID,
			Shell:        &shell,
			DomainEvents: []domain.DomainEvent{nonTailEv},
		}})
		m = next.(Model)
		if got := m.timeline.LastSyncHashedItems(); got <= runCount*3 {
			t.Fatalf("%d runs non-tail fallback hashed %d items, want > %d", runCount, got, runCount*3)
		}

		return allocs
	}

	small := measureTailSync(20)
	large := measureTailSync(200)
	if large > small+20 {
		t.Fatalf("expected O(1) allocations for live tail-delta sync regardless of history size: 20 runs = %.1f allocs, 200 runs = %.1f allocs", small, large)
	}
}

func TestDomainEventTailSyncMatchesRebuildAndFallsBack(t *testing.T) {
	t.Parallel()
	r1 := domain.RunID("run_1")
	att1 := domain.RunAttemptID("att_1")
	start := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	p := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_stream", Title: "Stream"},
		Runs: []domain.Run{
			{ID: r1, Ordinal: 1, Status: domain.RunStatusRunning, StartedAt: &start, ActiveAttemptID: &att1},
		},
		Attempts: []domain.RunAttempt{
			{ID: att1, RunID: r1},
		},
		TurnItems: []domain.TurnItem{
			{ID: "u1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Hello", Status: domain.TurnItemStatusCompleted},
			{ID: "q1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Queued follow-up", InputIntent: domain.InputIntentQueuedTurn, Status: domain.TurnItemStatusPending},
			{ID: "a1", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "Initial", Status: domain.TurnItemStatusRunning, Streaming: true},
		},
	}

	m := NewModel(nil, WithInitialThread(p.Thread.ID))
	defer m.Close()
	m.width, m.height = 100, 30
	m, _ = m.applyThreadProjection(p, 1)

	assertMatchesRebuild := func(label string, evs ...domain.DomainEvent) {
		t.Helper()
		next, _ := m.Update(backendEventMsg{ok: true, event: Event{
			Type:         EventThreadUpdated,
			ThreadID:     p.Thread.ID,
			DomainEvents: evs,
		}})
		m = next.(Model)
		rebuilt := m.rebuildTranscript()
		if got, want := m.timeline.View(0), rebuilt.timeline.View(0); got != want {
			t.Fatalf("%s: transcript mismatch\ngot:\n%s\nwant:\n%s", label, ansi.Strip(got), ansi.Strip(want))
		}
	}

	assertMatchesRebuild("tail mutate with interleaved message update",
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item:            domain.TurnItem{ID: "a1", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: " delta", Status: domain.TurnItemStatusRunning, Streaming: true},
			AppendTextDelta: true,
		}),
		mustDomainEvent(t, p.Thread.ID, domain.EventMessageUpdated, orchestrator.MessageUpdatedPayload{
			Message: domain.ConversationMessage{ID: "m1", RunID: &r1, Role: domain.MessageRoleAssistant, Text: "Initial delta", Streaming: true},
		}),
	)

	assertMatchesRebuild("tail append plus immediate delta in same batch",
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "c1", RunID: &r1, Type: domain.TurnItemCommandExecution, Command: "go test", Output: "line 1\n", Status: domain.TurnItemStatusRunning},
		}),
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item:              domain.TurnItem{ID: "c1", RunID: &r1, Type: domain.TurnItemCommandExecution, Output: "line 2\n", Status: domain.TurnItemStatusRunning},
			AppendOutputDelta: true,
		}),
	)

	assertMatchesRebuild("non-tail turn item update falls back to full sync",
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "u1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Hello edited", Status: domain.TurnItemStatusCompleted},
		}),
	)
	if !strings.Contains(ansi.Strip(m.timeline.View(0)), "Hello edited") {
		t.Fatalf("expected non-tail edit to appear in transcript:\n%s", ansi.Strip(m.timeline.View(0)))
	}

	assertMatchesRebuild("queued turn reorder falls back to full sync",
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "q1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Queued follow-up", InputIntent: domain.InputIntentQueuedTurn, Status: domain.TurnItemStatusCompleted},
		}),
	)

	end := start.Add(5 * time.Second)
	assertMatchesRebuild("run completion mixed with turn item update falls back to full sync",
		mustDomainEvent(t, p.Thread.ID, domain.EventRunUpdated, domain.Run{
			ID: r1, Ordinal: 1, Status: domain.RunStatusCompleted, StartedAt: &start, CompletedAt: &end, ActiveAttemptID: &att1,
		}),
		mustDomainEvent(t, p.Thread.ID, domain.EventTurnItemUpdated, orchestrator.TurnItemUpdatedPayload{
			Item: domain.TurnItem{ID: "q1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Queued follow-up", InputIntent: domain.InputIntentQueuedTurn, Status: domain.TurnItemStatusCompleted},
		}),
	)

	msgOnly := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_msg_only", Title: "Messages"},
		Messages: []domain.ConversationMessage{
			{ID: "msg_1", Role: domain.MessageRoleAssistant, Text: "Before", Streaming: true},
		},
	}
	m2 := NewModel(nil, WithInitialThread(msgOnly.Thread.ID))
	defer m2.Close()
	m2.width, m2.height = 100, 30
	m2, _ = m2.applyThreadProjection(msgOnly, 1)
	next, _ := m2.Update(backendEventMsg{ok: true, event: Event{
		Type:     EventThreadUpdated,
		ThreadID: msgOnly.Thread.ID,
		DomainEvents: []domain.DomainEvent{
			mustDomainEvent(t, msgOnly.Thread.ID, domain.EventMessageUpdated, orchestrator.MessageUpdatedPayload{
				Message:     domain.ConversationMessage{ID: "msg_1", Role: domain.MessageRoleAssistant, Text: " After", Streaming: true},
				AppendDelta: true,
			}),
		},
	}})
	m2 = next.(Model)
	if !strings.Contains(ansi.Strip(m2.timeline.View(0)), "Before After") {
		t.Fatalf("expected message-only thread update to fall back and render:\n%s", ansi.Strip(m2.timeline.View(0)))
	}
}

func TestTranscriptScrollKeysWorkFromTheComposer(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	for i := range 80 {
		fb.threads["thr_1"].TurnItems = append(fb.threads["thr_1"].TurnItems, domain.TurnItem{
			ID:       domain.TurnItemID(fmt.Sprintf("itm_long_%d", i)),
			Type:     domain.TurnItemAssistantMessage,
			ThreadID: "thr_1",
			Ordinal:  10 + i,
			Status:   domain.TurnItemStatusCompleted,
			Text:     fmt.Sprintf("reply number %03d", i),
		})
	}
	m := bootModel(t, fb, 100, 30)
	defer m.Close()
	const first, last = "Build the Bubble Tea TUI layout.", "reply number 079"
	if !strings.Contains(screen(m), last) {
		t.Fatalf("expected to start at the newest message:\n%s", screen(m))
	}

	m = sendKey(t, m, press(tea.KeyPgUp))
	if strings.Contains(screen(m), last) || strings.Contains(screen(m), first) {
		t.Fatalf("expected page up to move one page:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyHome))
	if !strings.Contains(screen(m), first) {
		t.Fatalf("expected home on an empty draft to reach the first message:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEnd))
	if !strings.Contains(screen(m), last) {
		t.Fatalf("expected end on an empty draft to reach the newest message:\n%s", screen(m))
	}

	m = typeText(t, m, "abc")
	m = sendKey(t, m, press(tea.KeyHome))
	m = typeText(t, m, "x")
	if m.composer.Value() != "xabc" || !strings.Contains(screen(m), last) {
		t.Fatalf("home must move the cursor when there is text, got %q", m.composer.Value())
	}
}

func TestOpenDialogStartsADraftInTheChosenProject(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = append(fb.projects, domain.Project{ID: "prj_2", Title: "sidecar", WorkspaceRoot: t.TempDir()})
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/open")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "sidecar")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !m.IsDraftMode() {
		t.Fatalf("expected a draft after choosing a project:\n%s", screen(m))
	}
	m = typeText(t, m, "start here")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 || fb.createdInputs[0].ProjectID != "prj_2" {
		t.Fatalf("expected the new thread in the chosen project, got %+v", fb.createdInputs)
	}
}

func TestToastsFloatAtTheTopRightAndExpire(t *testing.T) {
	t.Parallel()
	m := bootModel(t, newFakeBackend(), 100, 30)
	defer m.Close()
	var scheduled []tea.Msg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		scheduled = append(scheduled, msg)
		return nil
	}
	before := strings.Split(screen(m), "\n")

	next, _ := m.Update(actionResultMsg{err: errors.New("send failed: provider offline\x1b[2J, " + strings.Repeat("retry later ", 12))})
	m = next.(Model)
	lines := strings.Split(screen(m), "\n")
	assertStrictFrameBounds(t, "toast", screen(m), 100, 30)
	row := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "send failed") })
	if row < 0 || row > 3 {
		t.Fatalf("expected the error near the top:\n%s", screen(m))
	}
	column := ansi.StringWidth(lines[row][:strings.Index(lines[row], "send failed")])
	if column < 30 || !strings.HasSuffix(strings.TrimRight(lines[row], " "), "┃") {
		t.Fatalf("expected a bordered toast on the right, got column %d in %q", column, lines[row])
	}
	if lines[0] != before[0] {
		t.Fatalf("expected the toast to float without pushing the transcript down:\n%q\n%q", before[0], lines[0])
	}
	if strings.Count(screen(m), "retry") != 12 {
		t.Fatalf("expected a long error to wrap:\n%s", screen(m))
	}

	i := slices.IndexFunc(scheduled, func(msg tea.Msg) bool { _, ok := msg.(toastDismissMsg); return ok })
	if i < 0 {
		t.Fatalf("expected an error toast to expire, scheduled %v", scheduled)
	}
	next, _ = m.Update(scheduled[i])
	m = next.(Model)
	assertScreen(t, m, nil, []string{"send failed"})
}

type oneFrameModel struct{}

func (oneFrameModel) Init() tea.Cmd { return tea.Quit }

func (m oneFrameModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return m, nil }

func (oneFrameModel) View() tea.View {
	return tea.NewView(lipgloss.NewStyle().Foreground(lipgloss.Color("#123456")).Render("frame"))
}

func TestProgramHonorsAdvertisedTrueColor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  []string
		want bool
	}{
		{name: "tmux", env: []string{"TERM=tmux-256color", "TERM_PROGRAM=tmux", "COLORTERM=truecolor"}, want: true},
		{name: "no COLORTERM", env: []string{"TERM=tmux-256color", "TERM_PROGRAM=tmux"}},
		{name: "GNU screen", env: []string{"TERM=screen-256color", "COLORTERM=truecolor"}},
		{name: "NO_COLOR", env: []string{"TERM=tmux-256color", "COLORTERM=truecolor", "NO_COLOR=1"}},
	} {
		var out bytes.Buffer
		opts := append(programOptions(t.Context(), append(tc.env, "TTY_FORCE=1")),
			tea.WithInput(nil), tea.WithOutput(&out), tea.WithWindowSize(20, 3), tea.WithoutSignals())
		if _, err := tea.NewProgram(oneFrameModel{}, opts...).Run(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := strings.Contains(out.String(), "38;2;18;52;86"); got != tc.want {
			t.Errorf("%s: true color output = %v, want %v: %q", tc.name, got, tc.want, out.String())
		}
	}
}

func TestMergeBackCommandReturnsToTheParentThread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fork, err := fb.ForkThread(context.Background(), ForkThreadInput{SourceThreadID: "thr_1", Title: "Side quest"})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, open := m.selectThread(fork.Thread.ID)
	m = runCmd(t, m, open)

	m = typeText(t, m, "/merge-back")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Contains(fb.mutationOrder, "merge-back:"+string(fork.Thread.ID)) {
		t.Fatalf("expected the fork to be merged back, got %q", fb.mutationOrder)
	}
	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected the parent thread to open, got %q", m.ActiveThreadID())
	}

	m = typeText(t, m, "/merge-back")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Merge back failed: thread is not a fork"}, nil)
}

func TestScanTickAndStreamingAvoidRedundantWork(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID: "run_live", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning,
	})
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	itemBuilds := 0
	var openCmd tea.Cmd
	m, openCmd = m.openList("Custom", dialog.Medium, listSource{
		items: func(Model) []dialog.Item[intent] {
			itemBuilds++
			return []dialog.Item[intent]{{Key: "a", Title: "Alpha"}}
		},
	})
	m = runCmd(t, m, openCmd)
	buildsBeforeTicks := itemBuilds

	for range 5 {
		next, _ := m.Update(scanTickMsg{})
		m = next.(Model)
	}
	if itemBuilds != buildsBeforeTicks {
		t.Fatalf("scanTickMsg rebuilt dialog items %d times (before=%d, after=%d)", itemBuilds-buildsBeforeTicks, buildsBeforeTicks, itemBuilds)
	}

	next, _ := m.Update(tea.MouseMotionMsg{X: 10, Y: 10})
	m = next.(Model)
	if itemBuilds != buildsBeforeTicks {
		t.Fatalf("MouseMotionMsg rebuilt dialog items (before=%d, after=%d)", buildsBeforeTicks, itemBuilds)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	fb.mu.Lock()
	wfBefore := fb.listWorkflowsCalls
	fb.mu.Unlock()

	for range 3 {
		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.TurnItems[len(p.TurnItems)-1].Text += " more"
		})
	}
	fb.mu.Lock()
	wfAfter := fb.listWorkflowsCalls
	fb.mu.Unlock()
	if wfAfter != wfBefore {
		t.Fatalf("streaming updates for the same thread reloaded workflows %d times", wfAfter-wfBefore)
	}
}

func TestStaticTextDialogAvoidsRefreshInvalidation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
		ID: "run_live", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning,
	})
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	bodyCalls := 0
	m = m.openText("Static output", dialog.Large, func(_ Model, width int) []string {
		bodyCalls++
		lines := make([]string, 80)
		for i := range lines {
			lines[i] = fmt.Sprintf("output line %02d (w=%d)", i, width)
		}
		return lines
	})
	_ = m.View()
	if bodyCalls != 1 {
		t.Fatalf("initial View invoked static modal body %d times, want 1", bodyCalls)
	}

	for _, msg := range []tea.Msg{
		press(tea.KeyDown),
		press(tea.KeyPgDown),
		press(tea.KeyUp),
		tea.MouseWheelMsg{Button: tea.MouseWheelDown},
		scanTickMsg{},
		scanTickMsg{},
		scanTickMsg{},
		scanTickMsg{},
		scanTickMsg{},
	} {
		next, _ := m.Update(msg)
		m = next.(Model)
		_ = m.View()
	}
	if bodyCalls != 1 {
		t.Fatalf("scrolling and scanTickMsg recomputed static modal body %d times, want 1", bodyCalls)
	}

	m.bumpDomain(domainTheme)
	m = m.refreshDialogs()
	_ = m.View()
	if bodyCalls != 2 {
		t.Fatalf("theme change should refresh static modal body once, got %d total calls", bodyCalls)
	}
}

func TestWorkflowAskRequireReasonPromptsBeforeSubmitting(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.workflows["prj_1"][0].Asks[0].Choices = []domain.WorkflowAskOption{
		{Value: "approve", Label: "Approve and tag"},
		{Value: "cancel", Label: "Abort release", RequireReason: true},
	}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Abort release", "requires reason"}, nil)

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.answeredAsks) != 0 {
		t.Fatalf("choice requiring a reason must not submit immediately, got %+v", fb.answeredAsks)
	}
	assertScreen(t, m, []string{"Reason for Abort release"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.answeredAsks) != 0 {
		t.Fatalf("empty reason must not submit, got %+v", fb.answeredAsks)
	}
	assertScreen(t, m, []string{"Reason is required"}, nil)

	m = typeText(t, m, "staging check failed")
	sendKey(t, m, press(tea.KeyEnter))
	want := AnswerWorkflowAskInput{RunID: "wfr_1", AskID: "wfa_1", Choice: "cancel", Reason: "staging check failed"}
	if len(fb.answeredAsks) != 1 || fb.answeredAsks[0] != want {
		t.Fatalf("answered asks = %+v, want [%+v]", fb.answeredAsks, want)
	}
}

func TestRollbackRestoresPromptAndStashesDraftForBothModes(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	m = typeText(t, m, "unsaved draft note")
	m = leader(t, m, 'u')
	assertScreen(t, m, []string{"Revert Turn 1?", "Revert files and conversation"}, nil)

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 1 || !fb.rollbackInputs[0].RestoreFiles || !fb.rollbackInputs[0].ShouldRestoreConversation() {
		t.Fatalf("expected file-and-conversation rollback, got %+v", fb.rollbackInputs)
	}
	if m.composer.Value() != "Build the Bubble Tea TUI layout." {
		t.Fatalf("expected reverted prompt restored to composer, got %q", m.composer.Value())
	}

	m = sendKey(t, m, press('c', tea.ModCtrl))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != "Build the Bubble Tea TUI layout." {
		t.Fatalf("expected ctrl+c cleared prompt stashed and restorable first, got %q", m.composer.Value())
	}
	m = m.withComposer(m.composer.Reset())
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "unsaved draft note" {
		t.Fatalf("expected previous draft stashed and restorable, got %q", m.composer.Value())
	}
}

func TestSlashModeBuildAndEffortValidation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = sendKey(t, m, press(tea.KeyTab, tea.ModShift))
	if len(fb.interactionSets) != 1 || fb.interactionSets[0] != domain.InteractionModePlan {
		t.Fatalf("expected plan mode, got %v", fb.interactionSets)
	}

	m = typeText(t, m, "/mode build")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.interactionSets) != 2 || fb.interactionSets[1] != domain.InteractionModeDefault {
		t.Fatalf("expected /mode build to switch to default mode, got %v", fb.interactionSets)
	}

	m = typeText(t, m, "/effort bogus")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 0 {
		t.Fatalf("invalid /effort must not update selection, got %+v", fb.modelSelections)
	}
	assertScreen(t, m, []string{"invalid effort"}, nil)

	m = typeText(t, m, "/effort minimal")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Options["effort"] != "minimal" {
		t.Fatalf("expected minimal effort applied, got %+v", fb.modelSelections)
	}
}

func TestFreeTextQuestionShowsBackHintWhileEditing(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID:        "req_free",
			ThreadID:  "thr_1",
			Kind:      domain.RequestKindUserInput,
			Status:    domain.RuntimeRequestPending,
			Questions: []domain.UserInputQuestion{{ID: "note", Question: "Add release note"}},
		}}
	})

	assertScreen(t, m, []string{"Add release note", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.dismissedRequests) != 0 {
		t.Fatalf("first esc while editing should exit edit mode, not dismiss")
	}
	assertScreen(t, m, []string{"esc dismiss"}, nil)
	tick()
	sendKey(t, m, press(tea.KeyEscape))
	if !slices.Equal(fb.dismissedRequests, []domain.RuntimeRequestID{"req_free"}) {
		t.Fatalf("second esc should dismiss free-text question, got %+v", fb.dismissedRequests)
	}
}

func TestMutationErrorAndEditQueuedPromptPreserveToast(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.Messages = append(p.Messages, domain.ConversationMessage{
			ID:        "msg_q1",
			Role:      domain.MessageRoleUser,
			Text:      "queued follow-up",
			CreatedAt: time.Now().UTC(),
		})
		p.Runs = append(p.Runs, domain.Run{
			ID:            "run_q1",
			ThreadID:      "thr_1",
			Status:        domain.RunStatusQueued,
			UserMessageID: "msg_q1",
		})
	})

	editing, cmd := m.editQueuedRun("run_q1")
	if cmd == nil {
		t.Fatalf("expected toast dismiss command when editing queued prompt")
	}
	if !strings.Contains(editing.toastText, "Editing queued prompt") {
		t.Fatalf("expected editing queued prompt toast on returned model, got %q", editing.toastText)
	}
	if editing.composer.Value() != "queued follow-up" {
		t.Fatalf("expected queued prompt loaded into composer, got %q", editing.composer.Value())
	}

	nextAny, cmd := m.Update(threadMutatedMsg{
		err:  errors.New("rename failed"),
		lost: restore{draft: composer.Plain("recovered draft")},
	})
	if cmd == nil {
		t.Fatalf("expected toast dismiss command on thread mutation error")
	}
	got := nextAny.(Model)
	if got.toastText != "rename failed" {
		t.Fatalf("expected error toast preserved on returned model, got %q", got.toastText)
	}
	if got.composer.Value() != "recovered draft" {
		t.Fatalf("expected composer text recovered, got %q", got.composer.Value())
	}
}

func TestEditingAnotherQueuedPromptKeepsTheOpenEdit(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		for _, id := range []string{"q1", "q2"} {
			p.Messages = append(p.Messages, domain.ConversationMessage{
				ID:        domain.MessageID("msg_" + id),
				Role:      domain.MessageRoleUser,
				Text:      "queued " + id,
				CreatedAt: time.Now().UTC(),
			})
			p.Runs = append(p.Runs, domain.Run{
				ID:            domain.RunID("run_" + id),
				ThreadID:      "thr_1",
				Status:        domain.RunStatusQueued,
				UserMessageID: domain.MessageID("msg_" + id),
			})
		}
	})

	editing, _ := m.editQueuedRun("run_q1")
	editing = editing.withComposer(editing.composer.Reset())
	editing = typeText(t, editing, "half-typed edit")

	got, _ := editing.editQueuedRun("run_q2")
	if got.editingQueuedRunID != "run_q1" {
		t.Fatalf("editing another queued prompt must keep the open edit, now editing %q", got.editingQueuedRunID)
	}
	if got.composer.Value() != "half-typed edit" {
		t.Fatalf("open edit text must survive, got %q", got.composer.Value())
	}
}

func TestFirstRunNoProjectOnboardingAndAddProject(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = nil
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = runCmd(t, next.(Model), m.Init())

	assertScreen(t, m, []string{"No project registered"}, nil)
	m = typeText(t, m, "hello world")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 0 {
		t.Fatalf("submitting without a project must not call CreateThread, got %+v", fb.createdInputs)
	}
	if m.composer.Value() != "hello world" {
		t.Fatalf("draft must be preserved when no project is registered, got %q", m.composer.Value())
	}
	assertScreen(t, m, []string{"/project add"}, nil)

	m = sendKey(t, m, press('o', tea.ModCtrl))
	assertScreen(t, m, []string{"Add project directory"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	projectDir := t.TempDir()
	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/project add "+projectDir)
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.addedProjects, []string{filepath.Clean(projectDir)}) {
		t.Fatalf("expected project added via /project add, got %v", fb.addedProjects)
	}
	if m.activeProjectID() == "" {
		t.Fatal("expected activeProjectID set after adding project")
	}
}

func TestNilActiveProjGuardsPreventPanics(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, _ = m.selectThread("thr_2")
	if m.activeThreadID != "thr_2" || m.activeProj != nil {
		t.Fatalf("expected activeThreadID=thr_2 with nil activeProj, got id=%q proj=%v", m.activeThreadID, m.activeProj)
	}
	m, _ = m.setPermissions(domain.RuntimeModeAuto)

	m2 := bootModel(t, fb, 120, 36)
	defer m2.Close()
	m2, _ = m2.openMessage(transcript.OpenMessage{Turn: 1, Text: "Build the Bubble Tea TUI layout."})
	nextAny, _ := m2.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadDeleted, ThreadID: "thr_1"}})
	got := nextAny.(Model)
	if got.activeProj != nil {
		t.Fatal("expected activeProj cleared after EventThreadDeleted")
	}
}

func TestHomeRechecksMissingProviderBeforeCreatingAThread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers = fb.providers[:1]
	fb.providers[0].Installed, fb.providers[0].Available = false, false
	m := bootWithOptions(t, fb, 100, 30)
	defer m.Close()
	m = typeText(t, m, "Review the changes")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !m.IsDraftMode() || m.composer.Value() != "Review the changes" || len(fb.createdInputs) != 0 {
		t.Fatal("a missing provider should leave the first prompt in place without creating a failed thread")
	}
	fb.providers[0].Installed, fb.providers[0].AuthRequired = true, true
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"/login", "Review the changes"}, nil)
	fb.providers[0].AuthRequired, fb.providers[0].Available = false, true
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, nil, []string{"Create thread failed", "sign in with /login"})
	if len(fb.createdInputs) != 1 || fb.createdInputs[0].InitialMessage != "Review the changes" {
		t.Fatalf("expected a single submission after setup, got %+v", fb.createdInputs)
	}
}

func TestUnavailableProviderWarningAndDisabledModels(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	for i := range fb.providers {
		fb.providers[i].Available = false
		fb.providers[i].Error = "CLI not found in PATH"
	}
	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = runCmd(t, next.(Model), m.Init())

	assertScreen(t, m, []string{"unavailable", "/connect", "/doctor"}, nil)
	if strings.Count(screen(m), "/connect") != 1 {
		t.Fatalf("home should show setup guidance once:\n%s", screen(m))
	}

	m = leader(t, m, 'm')
	assertScreen(t, m, []string{"unavailable"}, nil)
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches) != 0 || len(fb.modelSelections) != 0 {
		t.Fatalf("unavailable provider models must not be selectable, got switches=%+v sets=%+v", fb.providerSwitches, fb.modelSelections)
	}
}

func TestLocalCheckoutRollbackAndCheckpointTimeline(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	delete(fb.threads, "thr_2")
	fb.threads["thr_1"].Thread.WorktreePath = ""
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = leader(t, m, 'u')
	assertScreen(t, m, []string{"Revert Turn 1?", "Revert conversation only", "Restore files only", "Revert files and conversation", "local checkout"}, []string{"shared checkout", "isolated worktree"})
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Local checkout warning", "main working tree", "Revert local files"}, []string{"Shared workspace warning", "--no-files", "--worktree"})
	if len(fb.rollbackInputs) != 0 {
		t.Fatalf("local checkout file revert must require confirmation, got %+v", fb.rollbackInputs)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 1 || !fb.rollbackInputs[0].RestoreFiles || !fb.rollbackInputs[0].Force {
		t.Fatalf("confirmed local checkout file revert must pass RestoreFiles=true Force=true, got %+v", fb.rollbackInputs)
	}

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/checkpoints")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Checkpoints", "#1", "+45 -12", "cccc3333dd", "#0 Baseline"}, nil)
	m = sendKey(t, m, press('k', tea.ModAlt))
	if len(fb.forkInputs) != 1 || fb.forkInputs[0].SourcePoint.Type != "checkpoint" {
		t.Fatalf("alt+k in checkpoints dialog must fork from checkpoint, got %+v", fb.forkInputs)
	}

	subRunID := domain.RunID("run_sub_active")
	fbSub := newFakeBackend()
	delete(fbSub.threads, "thr_2")
	fbSub.threads["thr_1"].Thread.WorktreePath = ""
	fbSub.threads["thr_sub_hidden"].Runs = []domain.Run{{
		ID: subRunID, ThreadID: "thr_sub_hidden", Status: domain.RunStatusRunning,
	}}
	mSub := bootModel(t, fbSub, 140, 40)
	defer mSub.Close()

	mSub = leader(t, mSub, 'u')
	assertScreen(t, mSub, []string{"Revert Turn 1?", "Revert files and conversation", "shared checkout"}, []string{"local checkout"})
	mSub = sendKey(t, mSub, press(tea.KeyDown))
	mSub = sendKey(t, mSub, press(tea.KeyDown))
	mSub = sendKey(t, mSub, press(tea.KeyEnter))
	assertScreen(t, mSub, []string{"Shared workspace warning", "Force revert files"}, nil)
	if len(fbSub.rollbackInputs) != 0 {
		t.Fatalf("active subagent conflict must require confirmation before rollback, got %+v", fbSub.rollbackInputs)
	}

	now := time.Now()
	fbArch := newFakeBackend()
	fbArch.threads["thr_1"].Thread.WorktreePath = ""
	fbArch.threads["thr_2"].Thread.ArchivedAt = &now
	mArch := bootModel(t, fbArch, 140, 40)
	defer mArch.Close()

	mArch = leader(t, mArch, 'u')
	assertScreen(t, mArch, []string{"Revert Turn 1?", "Revert files and conversation", "local checkout"}, []string{"shared checkout"})
	mArch = sendKey(t, mArch, press(tea.KeyDown))
	mArch = sendKey(t, mArch, press(tea.KeyDown))
	mArch = sendKey(t, mArch, press(tea.KeyEnter))
	assertScreen(t, mArch, []string{"Local checkout warning", "Revert local files"}, []string{"Shared workspace warning"})
}

func TestKeyboardHalfPageAndLineScrollRespectsComposerInput(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	var longReply strings.Builder
	for i := range 60 {
		fmt.Fprintf(&longReply, "Paragraph line %02d for scrolling.\n\n", i)
	}
	fb.threads["thr_1"].TurnItems = append(fb.threads["thr_1"].TurnItems, domain.TurnItem{
		ID: "itm_long", Type: domain.TurnItemAssistantMessage, ThreadID: "thr_1", Ordinal: 50,
		Status: domain.TurnItemStatusCompleted, Text: longReply.String(),
	})
	m := bootModel(t, fb, 120, 24)
	defer m.Close()

	before := screen(m)
	m = sendKey(t, m, press('u', tea.ModCtrl))
	afterHalfUp := screen(m)
	if afterHalfUp == before || !strings.Contains(afterHalfUp, "Jump to latest") {
		t.Fatalf("ctrl+u on empty composer must scroll transcript up")
	}
	m = sendKey(t, m, press('d', tea.ModCtrl))
	m = sendKey(t, m, press(tea.KeyUp, tea.ModCtrl))
	if !strings.Contains(screen(m), "Jump to latest") {
		t.Fatalf("ctrl+up must scroll transcript up by a line")
	}
	m = sendKey(t, m, press(tea.KeyDown, tea.ModCtrl))

	m = typeText(t, m, "draft text")
	m = sendKey(t, m, press('u', tea.ModCtrl))
	if m.composer.Value() != "" {
		t.Fatalf("ctrl+u with non-empty composer should kill line, got %q", m.composer.Value())
	}
}

func TestWorkflowFreeTextAskStartAndCancel(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.workflows["prj_1"] = []WorkflowOverview{
		{
			Run: domain.WorkflowRun{
				ID: "wfr_free", ProjectID: "prj_1", WorkflowName: "notes", Title: "Release notes", Status: domain.WorkflowRunPaused,
			},
			Steps: []domain.WorkflowStep{{Name: "ask-note", Kind: "ask", Status: domain.WorkflowStepWaiting}},
			Asks: []domain.WorkflowAsk{{
				ID: "wfa_free", WorkflowRunID: "wfr_free", StepName: "ask-note",
				Question: "Summarize this release:", Status: domain.WorkflowAskPending,
			}},
		},
		{
			Run: domain.WorkflowRun{
				ID: "wfr_failed", ProjectID: "prj_1", WorkflowName: "ci", Title: "Failed build", Status: domain.WorkflowRunFailed,
			},
		},
	}
	fb.workflowDefs = map[domain.ProjectID][]WorkflowDefinition{
		"prj_1": {{Name: "deploy", Description: "Run deployment", StepCount: 2}},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Release notes", "Start workflow", "deploy"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Summarize this release:", "Answer"}, []string{"Approve"})
	m = typeText(t, m, "Shipped TUI UX polish")
	m = sendKey(t, m, press(tea.KeyEnter))
	want := AnswerWorkflowAskInput{RunID: "wfr_free", AskID: "wfa_free", Choice: "Shipped TUI UX polish"}
	if len(fb.answeredAsks) != 1 || fb.answeredAsks[0] != want {
		t.Fatalf("free-text ask answer = %+v, want [%+v]", fb.answeredAsks, want)
	}

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press('x', tea.ModAlt))
	m = sendKey(t, m, press('x', tea.ModAlt))
	if !slices.Equal(fb.cancelledWorkflows, []domain.WorkflowRunID{"wfr_free"}) {
		t.Fatalf("expected alt+x confirmed to cancel workflow, got %v", fb.cancelledWorkflows)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('x', tea.ModAlt))
	m = sendKey(t, m, press('x', tea.ModAlt))
	if !slices.Equal(fb.cancelledWorkflows, []domain.WorkflowRunID{"wfr_free"}) {
		t.Fatalf("failed workflow run must not be cancellable, got %v", fb.cancelledWorkflows)
	}
	assertScreen(t, m, []string{"cannot be cancelled"}, nil)

	m = sendKey(t, m, press(tea.KeyDown))
	sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.startedWorkflows, []string{"deploy"}) {
		t.Fatalf("expected workflow definition started, got %v", fb.startedWorkflows)
	}
}

func TestDockEscGuardPermissionHotkeysAndScrollableQuestionReview(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	now := time.Now()
	m.now = func() time.Time { return now }
	tick := func() { now = now.Add(time.Second) }

	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_perm", ThreadID: "thr_1", Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
			Prompt: "Run build?",
			Options: []domain.ApprovalOption{
				{Decision: domain.ApprovalAccept, Label: "Allow once"},
				{Decision: domain.ApprovalDecline, Label: "Deny"},
			},
		}}
	})
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.dismissedRequests) != 0 {
		t.Fatalf("unarmed esc must not dismiss permission prompt, got %v", fb.dismissedRequests)
	}
	for _, r := range "step 1" {
		now = now.Add(150 * time.Millisecond)
		m = sendKey(t, m, typed(r))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 0 {
		t.Fatal("continuing to type through the arrival of an approval must not confirm it")
	}
	tick()
	m = sendKey(t, m, typed('2'))
	if len(fb.requestResponses) != 0 {
		t.Fatalf("pressing 2 must only highlight option 2 without submitting")
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 1 || fb.requestResponses[0].Decision == nil || *fb.requestResponses[0].Decision != domain.ApprovalDecline {
		t.Fatalf("expected Enter after 2 to submit Decline, got %+v", fb.requestResponses)
	}

	var questions []domain.UserInputQuestion
	for i := range 6 {
		questions = append(questions, domain.UserInputQuestion{
			ID: fmt.Sprintf("q%d", i+1), Header: fmt.Sprintf("Field %d", i+1),
			Question: fmt.Sprintf("Pick %d", i+1),
			Options:  []domain.UserInputQuestionOption{{Label: fmt.Sprintf("Opt %d", i+1), Value: fmt.Sprintf("v%d", i+1)}},
		})
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 14})
	m = showThread(t, fb, next.(Model), func(p *domain.ThreadProjection) {
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: "req_multi", ThreadID: "thr_1", Kind: domain.RequestKindUserInput,
			Status: domain.RuntimeRequestPending, Questions: questions,
		}}
	})
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(fb.dismissedRequests) != 0 {
		t.Fatalf("unarmed esc must not dismiss question prompt")
	}
	tick()
	for range 6 {
		m = sendKey(t, m, press(tea.KeyEnter))
	}
	assertScreen(t, m, []string{"Review your answers", "Field 1"}, nil)
	for range 5 {
		m = sendKey(t, m, press(tea.KeyDown))
	}
	assertScreen(t, m, []string{"Review your answers", "Field 6"}, nil)
}

func TestArchiveWarnsBeforeCancellingHeldWork(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	thread := fb.threads["thr_1"]
	thread.Runs = append(thread.Runs, domain.Run{ID: "held", ThreadID: thread.Thread.ID, Status: domain.RunStatusQueued, QueueHeld: true})
	m := bootModel(t, fb, 100, 30)
	defer m.Close()
	archive := func(m Model) Model {
		return sendKey(t, typeText(t, m, "/archive"), press(tea.KeyEnter))
	}
	m = archive(m)
	assertScreen(t, m, []string{thread.Thread.Title, "queued", "Cancel"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.archivedThreads) != 0 {
		t.Fatal("pressing Enter on the default action discarded the queue")
	}
	m = sendKey(t, archive(m), press(tea.KeyDown))
	sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.archivedThreads, []domain.ThreadID{thread.Thread.ID}) {
		t.Fatalf("expected a single confirmed archive, got %v", fb.archivedThreads)
	}
}

func TestThreadsReadlineSafetySlashArchiveDeleteAndCompactHeader(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 100, 30)
	defer m.Close()

	assertScreen(t, m, []string{"Implement TUI", "⎇ main (wt)"}, nil)

	m.git = newGitState(checkpoint.WorkspaceGitStatus{Branch: "feat/tui"}, nil)
	footer := m.sidebarFooter(40)[0]
	if !strings.Contains(ansi.Strip(footer), ":feat/tui") {
		t.Fatalf("expected full branch in sidebar footer, got %q", ansi.Strip(footer))
	}
	if mutedFeat := lipgloss.NewStyle().Foreground(m.palette.Muted).Render("feat/"); strings.Contains(footer, mutedFeat) {
		t.Fatalf("branch prefix feat/ must not be muted as a directory path: %q", footer)
	}

	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"⎇ feat/tui (wt)"}, nil)
	m = typeText(t, m, "Implement")
	m = sendKey(t, m, press('a', tea.ModCtrl))
	if len(fb.archivedThreads) != 0 {
		t.Fatalf("ctrl+a must not archive while searching in Threads dialog, got %v", fb.archivedThreads)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/archive")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Contains(fb.archivedThreads, domain.ThreadID("thr_1")) {
		t.Fatalf("expected /archive to archive active thread, got %v", fb.archivedThreads)
	}
	m = typeText(t, m, "/delete")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Delete thread?", "Delete permanently"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Contains(fb.deletedThreads, domain.ThreadID("thr_1")) {
		t.Fatalf("expected confirmed /delete to delete thread, got %v", fb.deletedThreads)
	}
}

func TestCtrlCStashesDraftAndDoubleCtrlCGuardsBusyBackgroundThreads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_2"].Runs = []domain.Run{{ID: "run_bg", ThreadID: "thr_2", Ordinal: 1, Status: domain.RunStatusRunning}}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	ctrlC := press('c', tea.ModCtrl)

	m = typeText(t, m, "important prompt")
	m = sendKey(t, m, ctrlC)
	if m.composer.Value() != "" {
		t.Fatalf("expected composer cleared, got %q", m.composer.Value())
	}
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "important prompt" {
		t.Fatalf("expected ctrl+c cleared draft restorable via ctrl+s, got %q", m.composer.Value())
	}
	m = sendKey(t, m, ctrlC)

	nextAny, cmd := m.Update(ctrlC)
	m = nextAny.(Model)
	if cmd == nil {
		t.Fatal("expected warning toast & chord timer on first ctrl+c with busy background thread")
	}
	if _, quit := cmd().(tea.QuitMsg); quit {
		t.Fatal("first ctrl+c must not quit when background threads are running")
	}
	assertScreen(t, m, []string{"Active threads running or waiting", "press ctrl+c again", "to quit"}, nil)

	_, cmd = m.Update(ctrlC)
	if cmd == nil {
		t.Fatal("second ctrl+c must quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("expected tea.QuitMsg on second ctrl+c")
	}
}

func TestRelativeAttachmentUsesTheSelectedThreadsWorkspaceBeforeItLoads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(filepath.Base(dir)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fb.threads["thr_1"].Thread.WorktreePath = first
	fb.threads["thr_2"].Thread.WorktreePath = second
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, load := m.selectThread("thr_2")
	m = typeText(t, m, "/attach notes.txt")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = runCmd(t, m, load)
	m = typeText(t, m, "look at notes")
	sendKey(t, m, press(tea.KeyEnter))

	if len(fb.sentMessages) != 1 || !slices.Equal(fb.sentMessages[0].AttachmentPaths, []string{filepath.Join(second, "notes.txt")}) {
		t.Fatalf("expected thr_2 to receive its own notes.txt, got %+v", fb.sentMessages)
	}
}

func TestSlashAttachPlanReopenAndEventResync(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, tick := fakeClock(m)

	sample := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(sample, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/attach "+sample)
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(m.composer.Draft().Files(), []string{sample}) {
		t.Fatalf("expected /attach to attach %s, got %v", sample, m.composer.Draft().Files())
	}
	if m.toastLevel != toastSuccess || m.toastText != "Attached file" {
		t.Fatalf("expected /attach success toast, got (%v, %q)", m.toastLevel, m.toastText)
	}
	m = m.withComposer(m.composer.Reset())

	m = showThread(t, fb, m, func(p *domain.ThreadProjection) { proposePlan(p, 1) })
	tick()
	assertScreen(t, m, []string{"Plan ready"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, nil, []string{"Plan ready"})
	m = typeText(t, m, "/plan")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Plan ready"}, nil)

	fb.mu.Lock()
	fb.threads["thr_1"].Thread.Title = "Resynced Title"
	fb.mu.Unlock()
	nextAny, cmd := m.Update(backendEventMsg{ok: true, event: Event{Type: EventResync}})
	m = runCmd(t, nextAny.(Model), cmd)
	if m.activeProj == nil || m.activeProj.Thread.Title != "Resynced Title" {
		t.Fatalf("expected EventResync to reload active thread, got %+v", m.activeProj)
	}
}

func TestNewDraftDoesNotPinADiscoveredModelAsAnOverride(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	id := domain.ProviderInstanceID("acp-local")
	fb.projects[0].DefaultModelSelection = &domain.ModelSelection{InstanceID: id}
	m := bootModel(t, fb, 140, 36)
	defer m.Close()
	m = drainMsg(t, m, modelsDiscoveredMsg{discovered: map[domain.ProviderInstanceID]provider.ProbeResult{id: {InstanceID: id, DefaultModel: "catalog-default"}}})
	m = leader(t, m, 'n')
	m = typeText(t, m, "use the provider default")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 {
		t.Fatalf("missing thread creation, %s", screen(m))
	}
	selection := fb.createdInputs[0].ModelSelection
	if selection.InstanceID != id || selection.Model != "" {
		t.Fatalf("automatic model became an explicit choice, got %+v", selection)
	}
}

func TestFailedSendDoesNotLeakDraftIntoAnotherThread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.failSend = errors.New("provider offline")
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "draft for thr_1")
	next, sendCmd := m.Update(press(tea.KeyEnter))
	m = next.(Model)

	m, loadCmd := m.selectThread("thr_2")
	m = runCmd(t, m, loadCmd)
	m = typeText(t, m, "active in thr_2")
	m = runCmd(t, m, sendCmd)

	if m.activeThreadID != "thr_2" {
		t.Fatalf("expected active thread thr_2, got %s", m.activeThreadID)
	}
	if m.composer.Value() != "active in thr_2" {
		t.Fatalf("failed thr_1 send leaked into thr_2 composer: %q", m.composer.Value())
	}

	m = m.withComposer(m.composer.Reset())
	m, backCmd := m.selectThread("thr_1")
	m = runCmd(t, m, backCmd)
	if m.composer.Value() != "draft for thr_1" {
		t.Fatalf("expected failed draft preserved for thr_1, got %q", m.composer.Value())
	}
}

func TestFailedQueuedEditRestoresEditStateOrBlocksDuplicateSend(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs,
		domain.Run{ID: "run_active", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
		domain.Run{ID: "run_q", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q"},
	)
	fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
		domain.ConversationMessage{ID: "msg_q", Role: domain.MessageRoleUser, Text: "queued prompt"},
	)
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt))
	if m.editingQueuedRunID != "run_q" || m.composer.Value() != "queued prompt" {
		t.Fatalf("expected queued run loaded for editing, got run=%q value=%q", m.editingQueuedRunID, m.composer.Value())
	}
	m = typeText(t, m, " v2")

	fb.failEditQueued = errors.New("lost connection to xocode server during rpc/EditQueuedRun")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.editingQueuedRunID != "run_q" || m.composer.Value() != "queued prompt v2" {
		t.Fatalf("expected transient edit failure to preserve editingQueuedRunID and draft, got run=%q value=%q", m.editingQueuedRunID, m.composer.Value())
	}

	fb.failEditQueued = nil
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.editedQueuedRuns) != 1 || len(fb.sentMessages) != 0 {
		t.Fatalf("expected retry to call EditQueuedRun instead of SendMessage, edited=%d sent=%d", len(fb.editedQueuedRuns), len(fb.sentMessages))
	}

	m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt))
	fb.failEditQueued = errors.New("run run_q has status running and is not queued")
	m = typeText(t, m, " with unsaved changes")
	edited := m.composer.Value()
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.editingQueuedRunID != "" || m.composer.Value() != "" {
		t.Fatalf("expected stale queued-edit failure to clear edit state and draft, got run=%q value=%q", m.editingQueuedRunID, m.composer.Value())
	}
	assertScreen(t, m, []string{"/recover"}, nil)
	m = sendKey(t, typeText(t, m, "/recover"), press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != edited || len(fb.sentMessages) > 0 {
		t.Fatalf("expected to recover the edit without resending, got %q and %v", m.composer.Value(), fb.sentMessages)
	}
}

func TestStaleDiffResponseDoesNotOverwriteNewerDiff(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	fb.diffs["chk_1"] = &checkpoint.DiffResult{
		Files: []checkpoint.FileDiffStat{{Path: "old.go", Insertions: 1}},
		Patch: onePatch("old.go", "@@ -0,0 +1 @@\n+old\n"),
	}
	m, oldCmd := m.showDiff(diffSource{kind: diffTurn, checkpoint: "chk_1"})
	oldMsg := oldCmd()

	fb.diffs["chk_1"] = &checkpoint.DiffResult{
		Files: []checkpoint.FileDiffStat{{Path: "new.go", Insertions: 1}},
		Patch: onePatch("new.go", "@@ -0,0 +1 @@\n+new\n"),
	}
	m, newCmd := m.showDiff(diffSource{kind: diffTurn, checkpoint: "chk_1"})
	m = runCmd(t, m, newCmd)
	next, _ := m.Update(oldMsg)
	m = next.(Model)

	assertScreen(t, m, []string{"new.go"}, []string{"old.go"})
}

func TestAmbiguousCheckpointPrefixShowsErrorInsteadOfPickingFirst(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Checkpoints = []domain.Checkpoint{
		{ID: "chk_a", ThreadID: "thr_1", ScopeID: "scp_1", OrdinalWithinScope: 1, CommitSHA: "abc1111111", Status: domain.CheckpointStatusReady},
		{ID: "chk_b", ThreadID: "thr_1", ScopeID: "scp_1", OrdinalWithinScope: 2, CommitSHA: "abc2222222", Status: domain.CheckpointStatusReady},
	}
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/diff abc")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.diff != nil || len(fb.diffCheckpointHits) != 0 {
		t.Fatalf("expected ambiguous /diff prefix not to open diff, diff=%v hits=%v", m.diff != nil, fb.diffCheckpointHits)
	}
	assertScreen(t, m, []string{"Ambiguous checkpoint prefix"}, nil)

	m = typeText(t, m, "/undo abc")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 0 || len(fb.rollbackInputs) != 0 {
		t.Fatalf("expected ambiguous /undo prefix not to open rollback dialog, dialogs=%d rollbacks=%v", len(m.dialogs), fb.rollbackInputs)
	}
	assertScreen(t, m, []string{"Ambiguous checkpoint prefix"}, nil)
}

func (f *fakeBackend) Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error) {
	return orchestrator.SearchPage{}, nil
}

func (f *fakeBackend) Suggest(ctx context.Context, in prompt.Suggestions) ([]prompt.Choice, error) {
	return f.suggestions, nil
}

func (f *fakeBackend) SlashCommands(ctx context.Context, target domain.WorkspaceTarget) (prompt.SlashCommandCatalog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.slashCommands, nil
}

func (f *fakeBackend) PullRequest(ctx context.Context, in forge.PRRequest) (forge.PRResult, error) {
	f.prs = append(f.prs, in)
	if f.prFn != nil {
		return f.prFn(in)
	}
	if in.Action == "diff" {
		pr := forge.PullRequestReadResult{PullRequestIdentity: forge.PullRequestIdentity{URL: in.PR}, HeadSHA: in.ExpectedHeadSHA, DiffPatch: onePatch("demo.txt", "@@ -1,2 +1,3 @@\n-old\n+new\n+extra\n context\n")}
		return forge.PRResult{PR: &pr}, nil
	}
	return forge.PRResult{PublishedComments: f.published, PublishedBody: f.prPublishedBody}, f.prErr
}

func (f *fakeBackend) RunStackedGitAction(_ context.Context, in forge.StackedGitRequest) (forge.StackedGitResult, error) {
	f.mu.Lock()
	f.stackedGitCalls = append(f.stackedGitCalls, in)
	fn := f.stackedGitFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return forge.StackedGitResult{Action: in.Action, Outcome: "completed"}, nil
}

func (f *fakeBackend) CheckoutPullRequest(_ context.Context, in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
	f.mu.Lock()
	f.prCheckoutCalls = append(f.prCheckoutCalls, in)
	fn := f.prCheckoutFn
	f.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return forge.PRCheckoutResult{PRURL: in.PR}, nil
}

func (f *fakeBackend) Issue(_ context.Context, in forge.IssueRequest) (forge.IssueResult, error) {
	f.issues = append(f.issues, in)
	if f.issueFn != nil {
		return f.issueFn(in)
	}
	return forge.IssueResult{}, f.issueErr
}

func (f *fakeBackend) FindWorkflowWait(_ context.Context, projectID domain.ProjectID, addr workflow.SignalAddress) (workflow.OpenWait, error) {
	return workflow.OpenWait{
		Run:  domain.WorkflowRun{ID: addr.RunID, ProjectID: projectID},
		Step: domain.WorkflowStep{Name: addr.Wait},
	}, nil
}

func (f *fakeBackend) SignalWorkflow(_ context.Context, wait workflow.OpenWait, _ json.RawMessage) (domain.WorkflowRun, error) {
	if f.signalErr != nil {
		return domain.WorkflowRun{}, f.signalErr
	}
	return domain.WorkflowRun{ID: wait.Run.ID, ProjectID: wait.Run.ProjectID, Status: domain.WorkflowRunRunning}, nil
}

func TestInterruptClosesDiffWithPrivateFeedbackInDraft(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m = typeText(t, m, "Original prompt")
	m = leader(t, m, 'd')
	m = typeText(t, m, "vc")
	m = typeText(t, m, "Keep this line")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press('c', tea.ModCtrl))
	text := m.composer.Draft().Text()
	if !strings.Contains(text, "Original prompt") || !strings.Contains(text, "Keep this line") || len(fb.sentMessages) != 0 {
		t.Fatalf("expected both the prompt and unsent feedback, got %q", text)
	}
}

func TestInlineReviewStaysPrivateUntilConfirmationAndSurvivesFailure(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m = typeText(t, m, "Private instructions")
	req := forge.PRRequest{Action: "diff", PR: "https://example.org/o/r/pull/2", Verdict: "comment", ExpectedHeadSHA: "reviewed", Target: m.target()}
	m, open := m.readPR(req)
	m = runCmd(t, m, open)
	m = typeText(t, m, "vc")
	m = typeText(t, m, "Please explain the removal")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.composer.Draft().Text() != "Private instructions" || len(fb.prs) != 1 {
		t.Fatal("review was submitted or added to private prompt")
	}
	m, open = m.readPR(req)
	m = runCmd(t, m, open)
	m = typeText(t, m, "P")
	assertScreen(t, m, []string{req.PR, req.ExpectedHeadSHA}, nil)
	if len(fb.prs) != 2 {
		t.Fatal("review published before confirmation")
	}
	fb.prErr = errors.New("review rejected")
	m = sendKey(t, sendKey(t, m, press(tea.KeyDown)), press(tea.KeyEnter))
	assertScreen(t, m, []string{"review rejected"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.prErr = nil
	m = typeText(t, m, "P")
	m = sendKey(t, sendKey(t, m, press(tea.KeyDown)), press(tea.KeyEnter))
	if len(fb.prs) != 4 {
		t.Fatalf("expected two attempts, got %+v", fb.prs)
	}
	sent := fb.prs[3]
	if sent.ExpectedHeadSHA != req.ExpectedHeadSHA || len(sent.Comments) != 1 || sent.Comments[0].Side != "LEFT" || sent.Comments[0].Body != "Please explain the removal" || !reflect.DeepEqual(fb.prs[2], sent) {
		t.Fatalf("lost review draft %+v", sent)
	}
	if m.composer.Draft().Text() != "Private instructions" {
		t.Fatal("publishing overwrote the agent draft")
	}
}

func TestSkillReferenceAndQuoteSurviveStashingAndFailedSend(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.suggestions = []prompt.Choice{{Label: "$local", Text: "Skill $local (/work/SKILL.md)"}}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m = typeText(t, m, "Read $local")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = m.withComposer(m.composer.Reference("Quote", prompt.Quote("first\nsecond")))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	fb.failSend = errors.New("offline")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"[$local]", "[Quote]"}, []string{"SKILL.md"})
	fb.failSend = nil
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "Read Skill $local (/work/SKILL.md) > first\n> second" {
		t.Fatalf("message lost context %+v", fb.sentMessages)
	}
}

func TestSearchDiscardsObsoleteResultsAndKeepsExplicitUnread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.ExplicitUnread = true
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m = drainMsg(t, m, m.loadSnapshotCmd()())
	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"● Implement TUI"}, nil)
	first, cmd := m.Update(typed('a'))
	newer, _ := first.(Model).Update(typed('z'))
	current := newer.(Model)
	if cmd == nil {
		t.Fatal("no search for typed query")
	}
	hit := func(revision uint64, title string) searchResult {
		return searchResult{revision: revision, page: orchestrator.SearchPage{Matches: []orchestrator.ThreadSearchMatch{{ThreadID: "thr_2", Title: title, Snippet: "az match"}}}}
	}
	current = drainMsg(t, current, hit(current.search.revision, "latest result"))
	current = drainMsg(t, current, hit(first.(Model).search.revision, "stale result"))
	assertScreen(t, current, []string{"latest result"}, []string{"stale result"})
	old := current.search.revision
	archived := domain.BuildThreadShell(*fb.threads["thr_2"])
	archived.ArchivedAt = new(time.Now())
	current = drainMsg(t, current, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: archived.ID, Shell: &archived}})
	current = drainMsg(t, current, hit(old, "archived match"))
	assertScreen(t, current, []string{"No results found"}, []string{"latest result", "archived match"})
}

func TestSnoozeFromSwitcherSkipsTheThreadUntilUndo(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 132, 42)
	defer m.Close()
	m = sendKey(t, m, press('o', tea.ModCtrl))
	m = typeText(t, m, "Fix SQLite WAL lock")
	m = sendKey(t, m, press('m', tea.ModAlt))
	m = sendKey(t, typeText(t, m, "snooze"), press(tea.KeyEnter))
	assertScreen(t, m, []string{"Snooze thread", "Until"}, nil)
	wake := m.now().Add(time.Hour).UTC().Truncate(time.Second)
	m = sendKey(t, typeText(t, m, wake.Format(time.RFC3339)), press(tea.KeyEnter))
	if got := fb.threads["thr_2"].Thread.SnoozedUntil; got == nil || !got.Equal(wake) || m.ActiveThreadID() != "thr_1" {
		t.Fatalf("snooze should target the selected thread without opening it, got %v on %s", got, m.ActiveThreadID())
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))
	m = sendKey(t, m, press('.', tea.ModAlt))
	if m.ActiveThreadID() != "thr_1" {
		t.Fatal("cycling should skip snoozed work")
	}
	m = sendKey(t, m, press('z', tea.ModCtrl))
	m = sendKey(t, m, press('.', tea.ModAlt))
	if m.ActiveThreadID() != "thr_2" || fb.threads["thr_2"].Thread.SnoozedUntil != nil {
		t.Fatal("undo should return the snoozed thread to navigation")
	}
}

func TestExpiredSnoozeDisappearsWithoutClearingExplicitUnread(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	until := time.Now().UTC().Add(time.Hour)
	fb.threads["thr_2"].Thread.SnoozedUntil = &until
	fb.threads["thr_2"].Thread.ExplicitUnread = true
	m := bootModel(t, fb, 132, 40)
	defer m.Close()
	m.now = func() time.Time { return until.Add(-time.Minute) }
	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"Snoozed", "snoozed until", "● Fix SQLite WAL lock"}, nil)
	m.now = func() time.Time { return until }
	m = drainMsg(t, m, m.loadSnapshotCmd()())
	assertScreen(t, m, []string{"● Fix SQLite WAL lock"}, []string{"snoozed until"})
}

func TestExplicitFollowUpsKeepAttachmentsAndReferencesOnRetry(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "log.txt")
	if err := os.WriteFile(path, []byte("output"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]domain.DispatchModeType{"steer": domain.DispatchSteerActive, "queue": domain.DispatchQueueAfterActive} {
		t.Run(name, func(t *testing.T) {
			fb := newFakeBackend()
			m := bootModel(t, fb, 120, 36)
			defer m.Close()
			m = typeText(t, m, "/"+name+" inspect ")
			draft, err := m.composer.Reference("Quote", prompt.Quote("diagnostic")).AttachFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fb.failSend = errors.New("offline")
			m = sendKey(t, m.withComposer(draft), press(tea.KeyEnter))
			assertScreen(t, m, []string{"/" + name, "[Quote]", "[Attached log.txt]"}, nil)
			fb.failSend = nil
			sendKey(t, m, press(tea.KeyEnter))
			if len(fb.sentMessages) != 1 {
				t.Fatalf("retry sent %d messages", len(fb.sentMessages))
			}
			msg := fb.sentMessages[0]
			if msg.DispatchMode != mode || !strings.HasPrefix(msg.Text, "inspect > diagnostic") || !slices.Equal(msg.AttachmentPaths, []string{path}) {
				t.Fatalf("incomplete %s retry %+v", name, msg)
			}
		})
	}
}

func TestReviewRetrySendsOnlyUnpublishedContextLines(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	req := forge.PRRequest{Action: "diff", PR: "https://example.org/o/r/pull/2", Verdict: "comment", ExpectedHeadSHA: "reviewed", Target: m.target()}
	m, open := m.readPR(req)
	m = runCmd(t, m, open)
	m = typeText(t, m, "vcRemove")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	m = typeText(t, m, "jjjvcContext")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	submit := func(m Model) Model {
		m = typeText(t, m, "P")
		return sendKey(t, sendKey(t, m, press(tea.KeyDown)), press(tea.KeyEnter))
	}
	fb.published, fb.prErr = 1, errors.New("second comment rejected")
	m = submit(m)
	assertScreen(t, m, []string{"second comment rejected"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	fb.prErr = nil
	submit(m)
	if len(fb.prs) != 3 || len(fb.prs[1].Comments) != 2 || len(fb.prs[2].Comments) != 1 {
		t.Fatalf("duplicate or lost comments %+v", fb.prs)
	}
	got := fb.prs[2].Comments[0]
	if got.Line != 3 || got.OldLine != 2 || got.Body != "Context" {
		t.Fatalf("lost unchanged line coordinates %+v", got)
	}
}

func (f *fakeBackend) Schedule(ctx context.Context, in scheduler.Request) (scheduler.Result, error) {
	f.scheduleRequests = append(f.scheduleRequests, in)
	if len(f.scheduleRequests) == 1 {
		return scheduler.Result{}, errors.New("invalid schedule")
	}
	return scheduler.Result{Task: &domain.ScheduledTask{Title: in.Title}}, nil
}

func TestFailedScheduleRestoresPromptAndOptions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m, cmd := m.scheduleForm(domain.ScheduledTask{Enabled: true})
	m = runCmd(t, m, cmd)
	m = typeText(t, m, "Recurring check")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "check branch")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "report back")
	submit := func(m Model) Model {
		m = sendKey(t, m, press('s', tea.ModCtrl))
		return sendKey(t, sendKey(t, m, press(tea.KeyDown)), press(tea.KeyEnter))
	}
	m = submit(m)
	assertScreen(t, m, []string{"invalid schedule"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recurring check"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"check branch", "report back"}, nil)
	submit(m)
	if len(fb.scheduleRequests) != 2 || !reflect.DeepEqual(fb.scheduleRequests[0], fb.scheduleRequests[1]) || fb.scheduleRequests[1].Prompt != "check branch\nreport back" {
		t.Fatalf("schedule draft lost on retry %+v", fb.scheduleRequests)
	}
}

func TestRejectedPromptCommandsKeepTheirArgumentsForCorrection(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 100, 30)
	defer m.Close()
	m = leader(t, m, 'n')
	for _, tc := range []struct {
		command string
		want    string
	}{
		{"/queue", "No active thread"},
		{"/steer", "No active thread"},
		{"/goal", "No active thread"},
		{"/side", "No active thread"},
		{"/add-dir", "does not exist"},
	} {
		draft := tc.command + " check the parser before changing the API"
		m = typeText(t, m, draft)
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{tc.want, draft}, nil)
		m = sendKey(t, m, press('c', tea.ModCtrl))
	}
}

func TestProviderCommandsAndFreshPrompt(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers[0].Capabilities.Context.CanCompactContext = true
	fb.suggestions = []prompt.Choice{{Label: "@src", Text: "File /work/src"}}
	p := fb.threads["thr_1"]
	pt := &p.ProviderThreads[0]
	p.Thread.ActiveProviderThreadID = &pt.ID
	pt.ProviderInstanceID = p.Thread.ProviderInstanceID
	pt.Metadata = map[string]any{"availableCommands": []map[string]string{{"name": "pr"}, {"name": "context"}}}
	m := bootModel(t, fb, 140, 35)
	defer m.Close()
	send := func(s string) { m = sendKey(t, typeText(t, m, s), press(tea.KeyEnter)) }
	send("/context details")
	send("/compact")
	send("/unknown private note")
	assertScreen(t, m, []string{"Unknown or unavailable command /unknown"}, nil)
	if len(fb.sentMessages) != 2 || fb.sentMessages[0].Text != "/context details" || fb.sentMessages[1].Text != "/compact" || m.composer.Value() != "/unknown private note" {
		t.Fatalf("sent %v, draft %q", fb.sentMessages, m.composer.Value())
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))
	send("/clear")
	m = sendKey(t, m, press(tea.KeyEscape))
	send("keep")
	send("/clear")
	send("new")
	send("continue")
	send("/pr")
	if len(fb.sentMessages) != 6 || fb.sentMessages[5].Text != "/pr" || fb.sentMessages[2].FreshContext || !fb.sentMessages[3].FreshContext || fb.sentMessages[4].FreshContext {
		t.Fatalf("fresh session applied to wrong messages: %+v", fb.sentMessages)
	}
	send("/context @src")
	if len(fb.sentMessages) != 6 || !strings.Contains(m.composer.Draft().Text(), "File /work/src") {
		t.Fatalf("Enter should complete the reference first, got %q", m.composer.Value())
	}
}

func TestEditQueuedCommandAndRemoveAttachment(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	p := fb.threads["thr_1"]
	p.Runs = append(p.Runs, domain.Run{ID: "queued", ThreadID: p.Thread.ID, Ordinal: 2, Status: domain.RunStatusQueued, UserMessageID: "msg"})
	p.Messages = append(p.Messages, domain.ConversationMessage{ID: "msg", Role: domain.MessageRoleUser, Text: "/compact", Attachments: []domain.ChatAttachment{{ID: "a", Name: "a.txt"}}})
	m := bootModel(t, fb, 120, 32)
	defer m.Close()
	edit := func() { m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt)) }
	edit()
	if m.composer.Value() != "/compact [Attached a.txt]" {
		t.Fatal(m.composer.Value())
	}
	m = sendKey(t, m, press(tea.KeyBackspace))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.editedQueuedRuns) != 1 || fb.editedQueuedRuns[0].Text != "/compact" || fb.editedQueuedRuns[0].AttachmentEdit == nil || len(fb.editedQueuedRuns[0].AttachmentEdit.Order) != 0 || !slices.Equal(fb.editedQueuedRuns[0].AttachmentEdit.OriginalIDs, []string{"a"}) {
		t.Fatalf("expected an explicit removal: %+v", fb.editedQueuedRuns)
	}
	edit()
	m = sendKey(t, m, press('u', tea.ModCtrl))
	m = typeText(t, m, "/quit")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.editedQueuedRuns) != 2 || fb.editedQueuedRuns[1].Text != "/quit" || len(fb.sentMessages) != 0 {
		t.Fatalf("command escaped edit: %+v", fb.editedQueuedRuns)
	}
}

func TestRollbackRestoresStoredAttachmentsOnlyOnSuccess(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	p := fb.threads["thr_1"]
	p.Runs[0].UserMessageID = "original"
	dir := t.TempDir()
	savedPath := filepath.Join(dir, "saved.txt")
	missingPath := filepath.Join(dir, "missing.txt")
	if err := os.WriteFile(savedPath, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.Messages = []domain.ConversationMessage{{
		ID:   "original",
		Role: domain.MessageRoleUser,
		Text: p.TurnItems[0].Text,
		Attachments: []domain.ChatAttachment{
			{Name: "missing.txt", Path: missingPath, ID: "m"},
			{Name: "saved.txt", Path: savedPath, ID: "a"},
		},
	}}
	m := bootModel(t, fb, 140, 35)
	defer m.Close()
	m = typeText(t, m, "my draft")

	fb.rollbackErr = errors.New("failed to restore")
	m = leader(t, m, 'u')
	assertScreen(t, m, []string{"Missing attachment will be omitted", "missing.txt"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 1 || m.composer.Value() != "my draft" {
		t.Fatal("failed rewind must not replace the draft")
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.rollbackErr = nil
	m = leader(t, m, 'u')
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.rollbackInputs) != 2 {
		t.Fatalf("expected rollback to proceed despite missing attachment, got %+v", fb.rollbackInputs)
	}
	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "missing.txt") {
		t.Fatalf("expected warning toast naming missing.txt, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if !strings.Contains(m.composer.Value(), p.TurnItems[0].Text) || strings.Contains(m.composer.Value(), "missing.txt") {
		t.Fatalf("expected prompt text preserved and missing attachment dropped, got %q", m.composer.Value())
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || !slices.Equal(fb.sentMessages[0].AttachmentPaths, []string{savedPath}) {
		t.Fatalf("resent prompt should include only readable attachment: %+v", fb.sentMessages)
	}
}

func TestSwitchingThreadsKeepsDraftsAndQuestionAnswersSeparate(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()
	m, tick := fakeClock(m)
	open := func(id domain.ThreadID) {
		t.Helper()
		next, cmd := m.selectThread(id)
		m = runCmd(t, next, cmd)
	}
	m = typeText(t, m, "first draft")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.RuntimeRequests = []domain.RuntimeRequest{{ID: "question", ThreadID: p.Thread.ID, Kind: domain.RequestKindUserInput, Status: domain.RuntimeRequestPending, ResponseCapability: domain.RuntimeRequestResponseCapability{Type: "message"}, Questions: []domain.UserInputQuestion{{ID: "q", Question: "Instructions?"}}}}
	})
	answer := strings.Repeat("a", 1000) + " keep this constraint"
	m = drainMsg(t, m, tea.PasteMsg{Content: answer})
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.RuntimeRequests = append(p.RuntimeRequests, domain.RuntimeRequest{ID: "approve", ThreadID: p.Thread.ID, Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending, Prompt: "Allow this command?"})
	})
	assertScreen(t, m, []string{"Allow this command?"}, nil)
	open("thr_2")
	m = typeText(t, m, "second draft")
	open("thr_1")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) { p.RuntimeRequests[1].Status = domain.RuntimeRequestResolved })
	tick()
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.requestResponses) != 1 || fb.requestResponses[0].Answers["q"] != answer {
		t.Fatalf("lost answer on switch: %+v", fb.requestResponses)
	}
	if m.composer.Value() != "first draft" {
		t.Fatalf("first draft = %q", m.composer.Value())
	}
	open("thr_2")
	if m.composer.Value() != "second draft" {
		t.Fatalf("second draft = %q", m.composer.Value())
	}
}

func TestReusedCanvasMatchesFreshCanvasAcrossTransitions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	assertMatchesFresh := func(step string, cur Model) {
		t.Helper()
		got := cur.View().Content
		fresh := cur
		fresh.canvas = nil
		want := fresh.View().Content
		if got != want {
			t.Fatalf("%s: reused canvas output differed from fresh canvas\n--- got ---\n%q\n--- want ---\n%q", step, got, want)
		}
	}

	assertMatchesFresh("initial-thread", m)

	m = leader(t, m, 'u')
	if len(m.dialogs) == 0 {
		t.Fatal("expected rollback dialog to open")
	}
	assertMatchesFresh("dialog-open", m)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 0 {
		t.Fatal("expected dialog to close")
	}
	assertMatchesFresh("dialog-closed", m)

	m.setToast(toastInfo, "Transient toast notice")
	assertMatchesFresh("toast-shown", m)
	next, _ := m.Update(toastDismissMsg{id: m.toastID})
	m = next.(Model)
	if m.toastText != "" {
		t.Fatalf("expected toast cleared, got %q", m.toastText)
	}
	assertMatchesFresh("toast-cleared", m)

	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.diff == nil {
		t.Fatal("expected diff view to open")
	}
	assertMatchesFresh("diff-open", m)
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff != nil {
		t.Fatal("expected diff view to close")
	}
	assertMatchesFresh("diff-closed", m)

	for _, sz := range [][2]int{{160, 48}, {80, 24}, {120, 36}} {
		resized, _ := m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		m = resized.(Model)
		assertMatchesFresh(fmt.Sprintf("resize-%dx%d", sz[0], sz[1]), m)
	}

	nilCanvas := Model{
		palette:  m.palette,
		composer: m.composer,
		width:    80,
		height:   24,
	}
	nilCanvas.recalculateLayout()
	if nilCanvas.View().Content == "" {
		t.Fatal("expected nil-canvas model to render")
	}

	degenerate := m
	degenerate.width, degenerate.height = 0, 0
	assertMatchesFresh("degenerate-zero", degenerate)

	degenerate.width, degenerate.height = -5, -3
	assertMatchesFresh("degenerate-negative", degenerate)
}

func TestHandleBackendEventIncrementalDeltasAndFallbacks(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	now := time.Now().UTC()
	msgID := domain.NewMessageID()
	itemID := domain.NewTurnItemID()
	msgEv, err := domain.NewDomainEvent(domain.EventMessageUpdated, "thr_1", orchestrator.MessageUpdatedPayload{
		Message: domain.ConversationMessage{
			ID:        msgID,
			ThreadID:  "thr_1",
			Role:      domain.MessageRoleAssistant,
			Text:      "hello",
			UpdatedAt: now,
		},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	itemEv, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, "thr_1", orchestrator.TurnItemUpdatedPayload{
		Item: domain.TurnItem{
			ID:        itemID,
			Type:      domain.TurnItemAssistantMessage,
			ThreadID:  "thr_1",
			Text:      "hello",
			Status:    domain.TurnItemStatusRunning,
			UpdatedAt: now,
		},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	baseSeq := m.lastEventSeq
	shell1 := domain.BuildThreadShell(*m.activeProj)
	shell1.UpdatedAt = now
	shell1.LatestVisibleMessage = &domain.LatestVisibleMessageSummary{ID: msgID, Role: domain.MessageRoleAssistant, Text: "hello", UpdatedAt: now}

	next, cmd := m.handleBackendEvent(Event{
		Type:            EventThreadUpdated,
		DurableSequence: baseSeq + 2,
		ThreadID:        "thr_1",
		Shell:           &shell1,
		DomainEvents:    []domain.DomainEvent{msgEv, itemEv},
	})
	m = next
	if hasThreadLoadedCmd(cmd) {
		t.Fatal("expected continuous delta batch to apply in-place without loadThreadCmd")
	}
	if m.activeProj == nil || m.activeProj.Messages[len(m.activeProj.Messages)-1].Text != "hello" {
		t.Fatalf("expected activeProj message updated incrementally, got %+v", m.activeProj.Messages)
	}

	deltaEv, err := domain.NewDomainEvent(domain.EventMessageUpdated, "thr_1", orchestrator.MessageUpdatedPayload{
		Message: domain.ConversationMessage{
			ID:        msgID,
			ThreadID:  "thr_1",
			Role:      domain.MessageRoleAssistant,
			Text:      " world",
			UpdatedAt: now.Add(time.Second),
		},
		AppendDelta: true,
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	next, cmd = m.handleBackendEvent(Event{
		Type:            EventThreadUpdated,
		DurableSequence: baseSeq + 3,
		ThreadID:        "thr_1",
		Shell:           &shell1,
		DomainEvents:    []domain.DomainEvent{deltaEv},
	})
	m = next
	if hasThreadLoadedCmd(cmd) {
		t.Fatal("expected contiguous append delta to apply without loadThreadCmd")
	}
	if got := m.activeProj.Messages[len(m.activeProj.Messages)-1].Text; got != "hello world" {
		t.Fatalf("want %q after append delta, got %q", "hello world", got)
	}

	bgShell := domain.BuildThreadShell(*fb.threads["thr_2"])
	bgShell.Title = "Updated background title"
	bgShell.UpdatedAt = now.Add(2 * time.Second)
	next, cmd = m.handleBackendEvent(Event{
		Type:            EventThreadUpdated,
		DurableSequence: baseSeq + 4,
		ThreadID:        "thr_2",
		Shell:           &bgShell,
		DomainEvents:    []domain.DomainEvent{deltaEv},
	})
	m = next
	if cmd != nil {
		t.Fatal("expected background shell update to return nil cmd")
	}
	foundBg, ok := m.findThread("thr_2")
	if !ok || foundBg.Title != "Updated background title" || !m.unread["thr_2"] {
		t.Fatalf("expected background shell updated and marked unread, got %+v unread=%v", foundBg, m.unread["thr_2"])
	}

	next, cmd = m.handleBackendEvent(Event{
		Type:            EventThreadUpdated,
		DurableSequence: baseSeq + 7,
		ThreadID:        "thr_1",
		Shell:           &shell1,
		DomainEvents:    []domain.DomainEvent{deltaEv},
	})
	m = next
	if !hasThreadLoadedCmd(cmd) {
		t.Fatal("expected sequence gap to trigger loadThreadCmd fallback")
	}

	fb.threads["thr_1"].Messages = []domain.ConversationMessage{{
		ID: msgID, ThreadID: "thr_1", Role: domain.MessageRoleAssistant, Text: "hello recovered world",
	}}
	afterGap, follow := m.handleBackendEvent(Event{
		Type: EventThreadUpdated, DurableSequence: baseSeq + 8, ThreadID: "thr_1", Shell: &shell1,
		DomainEvents: []domain.DomainEvent{deltaEv},
	})
	afterGap = runCmd(t, afterGap, cmd)
	afterGap = runCmd(t, afterGap, follow)
	messages := afterGap.ActiveProjection().Messages
	if got := messages[len(messages)-1].Text; got != "hello recovered world" {
		t.Fatalf("delta arriving during reload lost the missing text: %q", got)
	}

	badEv := domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventType("unknown.event"), ThreadID: "thr_1", Payload: []byte(`{}`), OccurredAt: now}
	_, cmd = afterGap.handleBackendEvent(Event{
		Type:            EventThreadUpdated,
		DurableSequence: baseSeq + 9,
		ThreadID:        "thr_1",
		Shell:           &shell1,
		DomainEvents:    []domain.DomainEvent{badEv},
	})
	if !hasThreadLoadedCmd(cmd) {
		t.Fatal("expected ApplyEvent error to trigger loadThreadCmd fallback")
	}
}

func hasThreadLoadedCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	msg := cmd()
	switch v := msg.(type) {
	case threadLoadedMsg:
		return true
	case tea.BatchMsg:
		for _, sub := range v {
			if hasThreadLoadedCmd(sub) {
				return true
			}
		}
	}
	return false
}

func TestLargeThreadStreamingAndMetadataUpdatesHoldScrollPosition(t *testing.T) {
	t.Parallel()
	p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thr_large", Title: "Long session"}}
	output := strings.Repeat("ok   internal/example\n", 10)
	for i := range 120 {
		id := domain.RunID(fmt.Sprintf("run-%d", i))
		att := domain.RunAttemptID(fmt.Sprintf("att-%d", i))
		p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, ActiveAttemptID: &att, Status: domain.RunStatusCompleted})
		p.Attempts = append(p.Attempts, domain.RunAttempt{ID: att, RunID: id})
		p.TurnItems = append(p.TurnItems,
			domain.TurnItem{ID: domain.TurnItemID("prompt-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: fmt.Sprintf("Prompt %03d", i)},
			domain.TurnItem{ID: domain.TurnItemID("cmd-" + id), RunID: &id, Type: domain.TurnItemCommandExecution, Command: "go test ./...", Output: output},
			domain.TurnItem{ID: domain.TurnItemID("reply-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: fmt.Sprintf("Reply %03d", i)},
		)
	}
	m := NewModel(nil, WithInitialThread(p.Thread.ID))
	defer m.Close()
	m.handleResize(100, 30)
	m, _ = m.applyThreadProjection(p, 1)

	withStreaming := func(text string) *domain.ThreadProjection {
		next := p
		next.TurnItems = append(slices.Clip(p.TurnItems), domain.TurnItem{
			ID:        "live",
			Type:      domain.TurnItemAssistantMessage,
			Text:      text,
			Streaming: true,
		})
		return &next
	}

	next, _ := m.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, Projection: withStreaming("Token alpha")}})
	m = next.(Model)
	assertScreen(t, m, []string{"Token alpha"}, []string{"Jump to latest"})

	m = sendKey(t, m, press(tea.KeyPgUp))
	scrolled := m.timeline.View(0)
	if !strings.Contains(scrolled, "Jump to latest") {
		t.Fatalf("expected Jump to latest after scrolling up:\n%s", scrolled)
	}

	meta := p.Thread
	meta.Title = "Long session renamed"
	next, _ = m.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, Metadata: &meta}})
	m = next.(Model)
	if got := m.timeline.View(0); got != scrolled {
		t.Fatalf("metadata-only update shifted scrolled transcript view")
	}

	next, _ = m.Update(backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, Projection: withStreaming("Token beta")}})
	m = next.(Model)
	if got := m.timeline.View(0); got != scrolled {
		t.Fatalf("streaming update shifted scrolled-up transcript view")
	}

	m.timeline = m.timeline.Bottom()
	assertScreen(t, m, []string{"Token beta"}, []string{"Jump to latest"})
}

func TestClipboardImagePasteShortcutsSlashCommandFallbackAndCleanup(t *testing.T) {
	t.Parallel()
	samplePNG := testPNGBytes(t)

	t.Run("ctrl+v attaches staged png and Close cleans up temp dir", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithClipboardImageReader(fakeClipboardReader{data: samplePNG}))

		m = sendKey(t, m, press('v', tea.ModCtrl))
		files := m.composer.Draft().Files()
		if len(files) != 1 {
			t.Fatalf("expected 1 attached clipboard image, got %v (toast=%q)", files, m.toastText)
		}
		stagedPath := files[0]
		if filepath.Ext(stagedPath) != ".png" {
			t.Fatalf("expected staged .png path, got %s", stagedPath)
		}
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("expected staged file to exist: %v", err)
		}
		if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, "Attached clipboard image") {
			t.Fatalf("expected success toast, got level=%v text=%q", m.toastLevel, m.toastText)
		}
		if !strings.Contains(m.composer.Value(), "[Attached clipboard-1.png]") {
			t.Fatalf("expected composer attachment chip, got %q", m.composer.Value())
		}

		m = typeText(t, m, "check this screenshot")
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.sentMessages) != 1 || !slices.Equal(fb.sentMessages[0].AttachmentPaths, []string{stagedPath}) {
			t.Fatalf("expected sent message to carry staged png path, got %+v", fb.sentMessages)
		}

		stagedDir := filepath.Dir(stagedPath)
		m.Close()
		if _, err := os.Stat(stagedDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected Model.Close to remove staged temp dir %s, stat err=%v", stagedDir, err)
		}
	})

	t.Run("ctrl+v falls back to composer paste when clipboard has no image or no tool", func(t *testing.T) {
		t.Parallel()
		for _, readerErr := range []error{ErrNoClipboardImage, ErrNoClipboardTool} {
			fb := newFakeBackend()
			m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithClipboardImageReader(fakeClipboardReader{err: readerErr}))
			defer m.Close()

			nextAny, cmd := m.Update(press('v', tea.ModCtrl))
			m = nextAny.(Model)
			if cmd == nil {
				t.Fatalf("expected async clipboard cmd on ctrl+v")
			}
			msg := cmd()
			if _, ok := msg.(clipboardImageMsg); !ok {
				if batch, isBatch := msg.(tea.BatchMsg); isBatch {
					var found tea.Msg
					for _, sub := range batch {
						if sub == nil {
							continue
						}
						if subMsg := sub(); subMsg != nil {
							if _, ok := subMsg.(clipboardImageMsg); ok {
								found = subMsg
								break
							}
						}
					}
					msg = found
				}
			}
			clipMsg, ok := msg.(clipboardImageMsg)
			if !ok {
				t.Fatalf("expected clipboardImageMsg, got %T", msg)
			}
			nextAny, fallbackCmd := m.Update(clipMsg)
			m = nextAny.(Model)
			if m.toastText != "" {
				t.Fatalf("expected no error toast on ctrl+v fallback for %v, got %q", readerErr, m.toastText)
			}
			if fallbackCmd == nil {
				t.Fatalf("expected fallback composer cmd for %v", readerErr)
			}
			if len(m.composer.Draft().Files()) != 0 {
				t.Fatalf("expected no attached files on fallback, got %v", m.composer.Draft().Files())
			}
		}
	})

	t.Run("alt+v and /paste-image attach image or show error toast when missing", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithClipboardImageReader(fakeClipboardReader{data: samplePNG}))
		defer m.Close()

		m = sendKey(t, m, press('v', tea.ModAlt))
		if len(m.composer.Draft().Files()) != 1 {
			t.Fatalf("expected alt+v to attach image, got %v", m.composer.Draft().Files())
		}

		m = m.withComposer(m.composer.Reset())
		m = typeText(t, m, "/paste-image")
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(m.composer.Draft().Files()) != 1 {
			t.Fatalf("expected /paste-image to attach image, got %v (toast=%q)", m.composer.Draft().Files(), m.toastText)
		}

		for _, tc := range []struct {
			name string
			err  error
			run  func(Model) Model
		}{
			{
				name: "alt+v missing tool",
				err:  fmt.Errorf("%w (install wl-paste or xclip)", ErrNoClipboardTool),
				run:  func(m Model) Model { return sendKey(t, m, press('v', tea.ModAlt)) },
			},
			{
				name: "/paste-image no image",
				err:  ErrNoClipboardImage,
				run: func(m Model) Model {
					m = typeText(t, m, "/paste-image")
					return sendKey(t, m, press(tea.KeyEnter))
				},
			},
		} {
			mErr := bootWithOptions(t, newFakeBackend(), 120, 36, WithInitialThread("thr_1"), WithClipboardImageReader(fakeClipboardReader{err: tc.err}))
			defer mErr.Close()
			mErr = tc.run(mErr)
			if mErr.toastLevel != toastError || !strings.Contains(mErr.toastText, tc.err.Error()) {
				t.Fatalf("%s: expected error toast containing %q, got level=%v text=%q", tc.name, tc.err.Error(), mErr.toastLevel, mErr.toastText)
			}
		}
	})

	t.Run("ctrl+v shows error toast for oversized clipboard image", func(t *testing.T) {
		t.Parallel()
		oversized := make([]byte, domain.MaxImageAttachmentBytes+1)
		copy(oversized, samplePNG)
		m := bootWithOptions(t, newFakeBackend(), 120, 36, WithInitialThread("thr_1"), WithClipboardImageReader(fakeClipboardReader{data: oversized}))
		defer m.Close()

		m = sendKey(t, m, press('v', tea.ModCtrl))
		if m.toastLevel != toastError || !strings.Contains(m.toastText, "10 MiB") {
			t.Fatalf("expected 10 MiB error toast, got level=%v text=%q", m.toastLevel, m.toastText)
		}
		if len(m.composer.Draft().Files()) != 0 {
			t.Fatalf("expected no attached files for oversized image, got %v", m.composer.Draft().Files())
		}
	})
}

func TestDiffViewerSearchSplitAndWhitespaceToggle(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		Patch: onePatch("first.go", "@@ -1,2 +1,2 @@\n-oldAlpha\n+newAlpha\n keep\n") +
			onePatch("second.go", "@@ -1,2 +1,2 @@\n-before\n+afterAlpha\n tail\n"),
	}
	fb.uncommittedDiff = checkpoint.DiffResult{
		Patch: onePatch("dirty.go", "@@ -1 +1 @@\n-  spaced\n+spaced\n"),
	}
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.diffThreadWS) == 0 || fb.diffThreadWS[len(fb.diffThreadWS)-1] {
		t.Fatalf("expected initial DiffThread ignoreWhitespace=false, got %v", fb.diffThreadWS)
	}

	m = sendKey(t, m, typed('w'))
	if !fb.diffThreadWS[len(fb.diffThreadWS)-1] {
		t.Fatalf("expected w to reload DiffThread with ignoreWhitespace=true, got %v", fb.diffThreadWS)
	}
	assertScreen(t, m, []string{"no ws"}, nil)

	m = sendKey(t, m, typed('w'))
	if fb.diffThreadWS[len(fb.diffThreadWS)-1] {
		t.Fatalf("expected second w to reload DiffThread with ignoreWhitespace=false, got %v", fb.diffThreadWS)
	}

	m = sendKey(t, m, typed('S'))
	assertScreen(t, m, []string{"split", "│"}, nil)
	m = sendKey(t, m, typed('S'))

	m = sendKey(t, m, typed('s'))
	m = sendKey(t, m, typed('/'))
	m = typeText(t, m, "alpha")
	assertScreen(t, m, []string{"1/3", "first.go"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.diff.searching {
		t.Fatal("expected enter in diff search to exit typing mode while keeping highlights")
	}
	assertScreen(t, m, []string{"1/3", "esc clear"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"2/3"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"3/3", "second.go"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter, tea.ModShift))
	assertScreen(t, m, []string{"2/3", "first.go"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff == nil {
		t.Fatal("expected first esc to clear search highlights without closing diff")
	}
	assertScreen(t, m, []string{"/ search", "esc back"}, []string{"2/3"})

	m = sendKey(t, m, press('f', tea.ModCtrl))
	m = typeText(t, m, "nomatchxyz")
	assertScreen(t, m, []string{"no matches"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	var cmd tea.Cmd
	m, cmd = m.showDiff(diffSource{kind: diffUncommitted})
	m = runCmd(t, m, cmd)
	if len(fb.uncommittedDiffWS) != 1 || fb.uncommittedDiffWS[0] {
		t.Fatalf("expected initial UncommittedDiff ignoreWhitespace=false, got %v", fb.uncommittedDiffWS)
	}
	m = sendKey(t, m, typed('w'))
	if len(fb.uncommittedDiffWS) != 2 || !fb.uncommittedDiffWS[1] {
		t.Fatalf("expected w to forward ignoreWhitespace=true to UncommittedDiff, got %v", fb.uncommittedDiffWS)
	}

	m.diff = &diffScreen{source: diffSource{kind: diffPR, pr: "https://example/pr/1", sha: "abc123"}, view: diffview.New(m.palette), loaded: true}
	m.recalculateLayout()
	m = sendKey(t, m, typed('w'))
	assertScreen(t, m, []string{"Whitespace toggle is unavailable for PR diffs"}, nil)
}

func TestDiffContextExpansionLazilyLoadsActiveFileAndCaches(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		FromCommit: "aaa111",
		ToCommit:   "bbb222",
		Patch: onePatch("first.go", "@@ -10,3 +10,3 @@\n line10\n-old11\n+new11\n line12\n") +
			onePatch("second.go", "@@ -10,3 +10,3 @@\n s10\n-sold\n+snew\n s12\n"),
	}
	fullLines := make([]string, 20)
	for i := range fullLines {
		fullLines[i] = fmt.Sprintf("first_ctx_%02d", i+1)
	}
	fullLines[10] = "new11"
	fb.diffFileContents = map[string]checkpoint.DiffFileContents{
		"bbb222:first.go": {Path: "first.go", Lines: fullLines},
	}

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.diffFileHits) != 0 {
		t.Fatalf("opening diff must not eagerly load file contents, got %v", fb.diffFileHits)
	}

	m = sendKey(t, m, typed('x'))
	if len(fb.diffFileHits) != 1 || fb.diffFileHits[0] != "bbb222:first.go" {
		t.Fatalf("expected lazy fetch for first.go only, got %v", fb.diffFileHits)
	}
	assertScreen(t, m, []string{"first_ctx_01", "first_ctx_20"}, nil)

	m = sendKey(t, m, typed('x'))
	if len(fb.diffFileHits) != 1 {
		t.Fatalf("expected cached file contents on repeat x, got %v", fb.diffFileHits)
	}
}

func TestDiffContextExpansionMultiRepoCheckpointAndUncommitted(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		FromRef: "refs/xocode/checkpoints/thr_1/0",
		ToRef:   "refs/xocode/checkpoints/thr_1/1",
		Patch:   onePatch("api/handler.go", "@@ -10,3 +10,3 @@\n line10\n-old11\n+new11\n line12\n"),
		Files: []checkpoint.FileDiffStat{
			{
				Path:       "api/handler.go",
				RepoDir:    "/workspace/worktrees/api",
				RepoPath:   "handler.go",
				ContentRef: "api_commit_oid",
				Status:     checkpoint.FileModified,
				Insertions: 1,
				Deletions:  1,
			},
		},
	}
	apiLines := make([]string, 25)
	for i := range apiLines {
		apiLines[i] = fmt.Sprintf("api_ctx_%02d", i+1)
	}
	apiLines[10] = "new11"
	fb.diffFileContents = map[string]checkpoint.DiffFileContents{
		"/workspace/worktrees/api:api_commit_oid:handler.go": {Path: "handler.go", Lines: apiLines},
	}

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))

	if footer := ansi.Strip(m.diffHints(200)); !strings.Contains(footer, "x expand") {
		t.Fatalf("expected x expand hint for multi-repo checkpoint diff with per-file metadata, got %q", footer)
	}

	m = sendKey(t, m, typed('x'))
	if len(fb.diffFileHits) != 1 || fb.diffFileHits[0] != "api_commit_oid:handler.go" || fb.diffFileWorkdirs[0] != "/workspace/worktrees/api" {
		t.Fatalf("expected per-file repoDir/ref/repoPath lookup, got workdirs=%v hits=%v", fb.diffFileWorkdirs, fb.diffFileHits)
	}
	assertScreen(t, m, []string{"api_ctx_01", "api_ctx_20"}, nil)

	m = sendKey(t, m, typed('X'))
	assertScreen(t, m, []string{"api_ctx_25"}, nil)

	m = sendKey(t, m, typed('?'))
	assertScreen(t, m, []string{"x/X", "Expand context or show all lines"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		Patch: onePatch("orphan.go", "@@ -1,2 +1,2 @@\n-old\n+new\n keep\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "orphan.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
		},
	}
	m, cmd := m.refreshDiff(true)
	m = drainCmds(t, m, cmd)
	if footer := ansi.Strip(m.diffHints(200)); strings.Contains(footer, "x expand") {
		t.Fatalf("expected x expand hint hidden when focused file lacks valid expansion metadata, got %q", footer)
	}
}

func TestDiffContextExpansionSurvivesConcurrentRefreshAndShowsLoading(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	v1Lines := make([]string, 30)
	v2Lines := make([]string, 30)
	for i := range v1Lines {
		v1Lines[i] = fmt.Sprintf("ctx_v1_%02d", i+1)
		v2Lines[i] = fmt.Sprintf("ctx_v2_%02d", i+1)
	}
	v1Lines[10] = "new11"
	v2Lines[10] = "new11"
	v2Lines[24] = "added25"

	fb.uncommittedDiff = checkpoint.DiffResult{
		ToRef: "WORKING",
		Patch: onePatch("api/app.go", "@@ -10,3 +10,3 @@\n ctx_v1_10\n-old11\n+new11\n ctx_v1_12\n"),
		Files: []checkpoint.FileDiffStat{
			{
				Path:       "api/app.go",
				RepoDir:    "/multi/api",
				RepoPath:   "app.go",
				ContentRef: "WORKING",
				Status:     checkpoint.FileModified,
				Insertions: 1,
				Deletions:  1,
			},
		},
	}
	fb.diffFileContents = map[string]checkpoint.DiffFileContents{
		"/multi/api:WORKING:app.go": {Path: "app.go", Lines: v1Lines},
	}

	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m, openCmd := m.showDiff(diffSource{kind: diffUncommitted})
	m = drainCmds(t, m, openCmd)

	reqBefore := m.diff.requestID
	nextModel, expandCmd := m.Update(typed('x'))
	m = nextModel.(Model)
	assertScreen(t, m, []string{"expanding…"}, nil)

	m, vcsCmd := m.handleBackendEvent(Event{
		Type:      EventVCSUpdated,
		Workdir:   m.activeWorkspaceDir(),
		GitStatus: &checkpoint.WorkspaceGitStatus{RepoRoot: m.activeWorkspaceDir(), Branch: "main", BaseBranch: "main"},
	})
	if m.diff.requestID == reqBefore {
		t.Fatal("expected EventVCSUpdated to rotate diff requestID while expansion is in flight")
	}
	m = drainCmds(t, m, vcsCmd)

	m = drainCmds(t, m, expandCmd)
	assertScreen(t, m, []string{"ctx_v1_01", "ctx_v1_20"}, []string{"expanding…"})

	fb.mu.Lock()
	fb.uncommittedDiff = checkpoint.DiffResult{
		ToRef: "WORKING",
		Patch: onePatch("api/app.go",
			"@@ -10,3 +10,3 @@\n ctx_v2_10\n-old11\n+new11\n ctx_v2_12\n"+
				"@@ -24,3 +24,3 @@\n ctx_v2_24\n-old25\n+added25\n ctx_v2_26\n"),
		Files: []checkpoint.FileDiffStat{
			{
				Path:       "api/app.go",
				RepoDir:    "/multi/api",
				RepoPath:   "app.go",
				ContentRef: "WORKING",
				Status:     checkpoint.FileModified,
				Insertions: 2,
				Deletions:  2,
			},
		},
	}
	fb.diffFileContents["/multi/api:WORKING:app.go"] = checkpoint.DiffFileContents{Path: "app.go", Lines: v2Lines}
	fb.mu.Unlock()

	m, refreshCmd := m.handleBackendEvent(Event{
		Type:      EventVCSUpdated,
		Workdir:   m.activeWorkspaceDir(),
		GitStatus: &checkpoint.WorkspaceGitStatus{RepoRoot: m.activeWorkspaceDir(), Branch: "main", BaseBranch: "main"},
	})
	m = drainCmds(t, m, refreshCmd)
	assertScreen(t, m, []string{"ctx_v2_01", "ctx_v2_20", "added25"}, []string{"ctx_v1_01", "expanding…"})

	fb.mu.Lock()
	fb.uncommittedDiff = checkpoint.DiffResult{
		ToRef: "WORKING",
		Patch: onePatch("api/fail.go", "@@ -10,3 +10,3 @@\n a\n-b\n+c\n d\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "api/fail.go", RepoDir: "/multi/api", RepoPath: "fail.go", ContentRef: "WORKING", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
		},
	}
	fb.failDiffFileContent = errors.New("disk read error")
	fb.mu.Unlock()

	m, refreshCmd = m.refreshDiff(true)
	m = drainCmds(t, m, refreshCmd)
	m = sendKey(t, m, typed('x'))
	assertScreen(t, m, []string{"Context expansion failed"}, []string{"expanding…"})
}

func TestDiffSearchCommitActionSplitAutoCollapseAndShortcutOverlay(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		Patch: onePatch("first.go", "@@ -1,4 +1,4 @@\n line1\n line2\n-oldTarget\n+newTarget\n line5\n") +
			onePatch("second.go", "@@ -10,3 +10,3 @@\n intro\n-before\n+secondTarget\n outro\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "first.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			{Path: "second.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
		},
	}

	m := bootModel(t, fb, 105, 24)
	defer m.Close()
	m.getenv = envMap(map[string]string{"VISUAL": "nvim"})
	var launched *exec.Cmd
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		launched = c
		return func() tea.Msg { return fn(nil) }
	}
	m = typeText(t, m, "/diff")
	m = sendKey(t, m, press(tea.KeyEnter))

	m = sendKey(t, m, typed('/'))
	m = typeText(t, m, "secondTarget")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.diff.searching || !m.diff.view.HasSearch() {
		t.Fatalf("expected committed search state: searching=%v hasSearch=%v", m.diff.searching, m.diff.view.HasSearch())
	}
	if path, line, ok := m.diff.view.Target(); !ok || path != "second.go" || line != 11 {
		t.Fatalf("Target() after search commit = (%q, %d, %v), want (second.go, 11, true)", path, line, ok)
	}
	m = sendKey(t, m, typed('v'))
	sel, err := m.diff.view.Selection()
	if err != nil || sel.File != "second.go" || sel.Start != 11 || sel.Code != "secondTarget" {
		t.Fatalf("v after search commit = %+v (err=%v), want second.go line 11", sel, err)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff == nil || m.diff.view.Selecting() || !m.diff.view.HasSearch() {
		t.Fatal("first esc must clear selection while keeping search highlights")
	}
	m = sendKey(t, m, typed('o'))
	if launched == nil || !slices.Equal(launched.Args, []string{"nvim", "+11", filepath.Join("/repo/.worktrees/tui", "second.go")}) {
		t.Fatalf("o after search commit launched %v, want nvim +11 second.go", launched)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff == nil || m.diff.view.HasSearch() {
		t.Fatal("second esc must clear search highlights without closing diff")
	}

	if m.diff.view.ListColumns() == 0 {
		t.Fatal("expected file list open at 105 columns")
	}
	m = sendKey(t, m, typed('S'))
	if !m.diff.view.EffectiveSplit() || m.diff.view.ListColumns() != 0 {
		t.Fatalf("expected S at 105 columns to auto-hide list and activate split: eff=%v listCols=%d", m.diff.view.EffectiveSplit(), m.diff.view.ListColumns())
	}
	assertScreen(t, m, []string{"split", "│", "S unified", "File list hidden to fit split view"}, nil)

	m = sendKey(t, m, typed('S'))
	if m.diff.view.EffectiveSplit() || m.diff.view.ListColumns() == 0 {
		t.Fatalf("expected second S at 105 columns to return to unified and restore file list: eff=%v listCols=%d", m.diff.view.EffectiveSplit(), m.diff.view.ListColumns())
	}
	assertScreen(t, m, []string{"S split"}, []string{"S unified"})

	narrow79 := bootModel(t, fb, 79, 24)
	defer narrow79.Close()
	narrow79 = typeText(t, narrow79, "/diff")
	narrow79 = sendKey(t, narrow79, press(tea.KeyEnter))
	narrow79 = sendKey(t, narrow79, typed('S'))
	if narrow79.diff.view.EffectiveSplit() || narrow79.diff.view.Split() {
		t.Fatal("expected S at 79 columns to keep unified mode")
	}
	assertScreen(t, narrow79, []string{"S split", "Split view requires at least 80 columns"}, []string{"S unified", "│"})

	narrow80 := bootModel(t, fb, 80, 24)
	defer narrow80.Close()
	narrow80 = typeText(t, narrow80, "/diff")
	narrow80 = sendKey(t, narrow80, press(tea.KeyEnter))
	footer := ansi.Strip(narrow80.diffHints(78))
	if strings.Contains(footer, "…") {
		t.Fatalf("expected whole-hint fitting at 80 cols without mid-word clipping, got %q", footer)
	}
	if !strings.Contains(footer, "? shortcuts") {
		t.Fatalf("expected ? shortcuts overflow cue at 80 cols, got %q", footer)
	}

	narrow80 = sendKey(t, narrow80, typed('?'))
	if len(narrow80.dialogs) != 1 {
		t.Fatalf("expected ? to open diff shortcuts dialog, got %d dialogs", len(narrow80.dialogs))
	}
	assertScreen(t, narrow80, []string{"Diff shortcuts", "Navigation", "Search", "View & Files", "n/p", "]/[", "S", "s"}, nil)
	narrow80 = sendKey(t, narrow80, press(tea.KeyEnd))
	assertScreen(t, narrow80, []string{"View & Files", "Selection & Review", "w", "r"}, nil)
}

func TestDiffHintsAndNarrowModalFilePicker(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		Patch: onePatch("first.go", "@@ -1,2 +1,2 @@\n-oldFirst\n+newFirst\n keep\n") +
			onePatch("second.go", "@@ -1,2 +1,2 @@\n-oldSecond\n+newSecond\n tail\n") +
			onePatch("third.go", "@@ -0,0 +1,2 @@\n+addedThird\n+moreThird\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "first.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			{Path: "second.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			{Path: "third.go", Status: checkpoint.FileAdded, Insertions: 2, Deletions: 0},
		},
	}

	narrow := bootModel(t, fb, 80, 24)
	defer narrow.Close()
	narrow = typeText(t, narrow, "/diff")
	narrow = sendKey(t, narrow, press(tea.KeyEnter))
	assertScreen(t, narrow, []string{"j/k move", "b files"}, []string{"j/k scroll"})

	narrow = sendKey(t, narrow, typed('v'))
	if !narrow.diff.view.Selecting() {
		t.Fatal("expected v to start selection mode")
	}
	assertScreen(t, narrow, []string{"SELECT", "esc cancel"}, nil)

	narrow = sendKey(t, narrow, press(tea.KeyEscape))
	if narrow.diff == nil || narrow.diff.view.Selecting() {
		t.Fatal("expected esc during selection to cancel selection without closing diff")
	}
	assertScreen(t, narrow, []string{"j/k move", "b files"}, []string{"SELECT"})

	narrow = sendKey(t, narrow, typed('b'))
	if len(narrow.dialogs) != 1 {
		t.Fatalf("expected b at 80 columns to open file picker dialog, got %d dialogs", len(narrow.dialogs))
	}
	assertScreen(t, narrow, []string{"Changed files", "first.go", "second.go", "third.go", "+2"}, nil)

	narrow = typeText(t, narrow, "third")
	narrow = sendKey(t, narrow, press(tea.KeyEnter))
	if len(narrow.dialogs) != 0 {
		t.Fatalf("expected selecting a file to close the dialog, got %d dialogs", len(narrow.dialogs))
	}
	if narrow.diff.view.SelectedFile() != 2 {
		t.Fatalf("expected diff view to jump to third.go (index 2), got %d", narrow.diff.view.SelectedFile())
	}
	assertScreen(t, narrow, []string{"third.go", "addedThird"}, nil)

	wide := bootModel(t, fb, 120, 24)
	defer wide.Close()
	wide = typeText(t, wide, "/diff")
	wide = sendKey(t, wide, press(tea.KeyEnter))
	assertScreen(t, wide, []string{"j/k move", "b file list"}, []string{"j/k scroll"})
	if wide.diff.view.ListColumns() == 0 {
		t.Fatal("expected inline file list visible at 120 columns")
	}

	wide = sendKey(t, wide, typed('b'))
	if len(wide.dialogs) != 0 {
		t.Fatalf("expected b at 120 columns to toggle inline sidebar, not open modal dialog")
	}
	if wide.diff.view.ListColumns() != 0 {
		t.Fatal("expected b at 120 columns to hide inline file list")
	}

	wide = sendKey(t, wide, typed('b'))
	if wide.diff.view.ListColumns() == 0 {
		t.Fatal("expected second b at 120 columns to show inline file list again")
	}
}

func TestThemeBackgroundColorDetectionAndPropagation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	if m.palette.IsLight() {
		t.Fatal("auto mode must fall back to dark palette before BackgroundColorMsg arrives")
	}
	autoOnly := NewModel(nil)
	if autoOnly.Init() == nil {
		t.Fatal("Init() must return tea.RequestBackgroundColor when theme is auto")
	}

	m = typeText(t, m, "draft text")
	darkTranscript := m.timeline.View(0)
	darkFrame := m.render()

	m = drainMsg(t, m, tea.BackgroundColorMsg{Color: color.White})
	if !m.palette.IsLight() {
		t.Fatal("light BackgroundColorMsg must switch auto mode to light palette")
	}
	if m.timeline.View(0) == darkTranscript {
		t.Fatal("light BackgroundColorMsg must re-render cached transcript entries")
	}
	if m.render() == darkFrame {
		t.Fatal("light BackgroundColorMsg must update rendered TUI frame")
	}
	if m.composer.Value() != "draft text" {
		t.Fatalf("theme switch lost composer draft: %q", m.composer.Value())
	}

	m = drainMsg(t, m, tea.BackgroundColorMsg{Color: color.Black})
	if m.palette.IsLight() {
		t.Fatal("dark BackgroundColorMsg must switch auto mode back to dark palette")
	}

	fbLight := newFakeBackend()
	fbLight.defaultTheme = config.ThemeLight
	mLight := bootModel(t, fbLight, 120, 36)
	defer mLight.Close()
	if !mLight.palette.IsLight() {
		t.Fatal("explicit light config must start with light palette")
	}
	mLight = drainMsg(t, mLight, tea.BackgroundColorMsg{Color: color.Black})
	if !mLight.palette.IsLight() {
		t.Fatal("explicit light config must not be overridden by dark BackgroundColorMsg")
	}
}

func TestThemeSlashCommandAndPickerDialog(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	runSlash := func(cmd string) {
		t.Helper()
		m = typeText(t, m, cmd)
		m = sendKey(t, m, press(tea.KeyEnter))
	}

	runSlash("/theme light")
	if !m.palette.IsLight() || m.themeMode != config.ThemeLight {
		t.Fatalf("after /theme light: mode=%q isLight=%v", m.themeMode, m.palette.IsLight())
	}
	if !strings.Contains(m.toastText, "light") {
		t.Fatalf("expected confirmation toast for /theme light, got %q", m.toastText)
	}

	runSlash("/theme dark")
	if m.palette.IsLight() || m.themeMode != config.ThemeDark {
		t.Fatalf("after /theme dark: mode=%q isLight=%v", m.themeMode, m.palette.IsLight())
	}
	if !strings.Contains(m.toastText, "dark") {
		t.Fatalf("expected confirmation toast for /theme dark, got %q", m.toastText)
	}

	runSlash("/theme invalid")
	if m.themeMode != config.ThemeDark || m.toastLevel != toastError {
		t.Fatalf("expected error toast for invalid theme, got mode=%q toast=%q level=%v", m.themeMode, m.toastText, m.toastLevel)
	}

	m = drainMsg(t, m, tea.BackgroundColorMsg{Color: color.White})
	runSlash("/theme auto")
	if m.themeMode != config.ThemeAuto || !m.palette.IsLight() {
		t.Fatalf("after /theme auto with light terminal: mode=%q isLight=%v", m.themeMode, m.palette.IsLight())
	}

	if !slices.Equal(fb.savedThemes, []string{config.ThemeLight, config.ThemeDark, config.ThemeAuto}) {
		t.Fatalf("saved themes = %v, want [light dark auto]", fb.savedThemes)
	}

	runSlash("/theme")
	view := screen(m)
	for _, want := range []string{"Theme", "▪ auto", "dark", "light"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in theme picker dialog:\n%s", want, view)
		}
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.themeMode != config.ThemeDark || m.palette.IsLight() {
		t.Fatalf("selecting dark from picker failed: mode=%q isLight=%v", m.themeMode, m.palette.IsLight())
	}
	if !reflect.DeepEqual(m.palette, ui.Dark()) {
		t.Fatal("expected ui.Dark() palette after selecting dark")
	}
}

func TestToolCallVisibilityCycleSlashAndPersistence(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	runID := domain.RunID("run_vis")
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        "thr_vis",
			ProjectID: "proj_1",
			Title:     "Visibility check",
		},
		Runs: []domain.Run{{ID: runID, Ordinal: 1, Status: domain.RunStatusCompleted}},
		TurnItems: []domain.TurnItem{
			{ID: "u1", Type: domain.TurnItemUserMessage, RunID: &runID, Text: "Inspect repo", Status: domain.TurnItemStatusCompleted},
			{ID: "th1", Type: domain.TurnItemReasoning, RunID: &runID, Text: "Checking files", Status: domain.TurnItemStatusCompleted},
			{ID: "c_done", Type: domain.TurnItemCommandExecution, RunID: &runID, Command: "go vet ./...", Status: domain.TurnItemStatusCompleted},
			{ID: "c_fail", Type: domain.TurnItemCommandExecution, RunID: &runID, Command: "go test ./...", Status: domain.TurnItemStatusFailed},
			{ID: "a1", Type: domain.TurnItemAssistantMessage, RunID: &runID, Text: "Summary ready.", Status: domain.TurnItemStatusCompleted},
		},
	}
	fb.threads[proj.Thread.ID] = &proj

	m := bootWithOptions(t, fb, 120, 36, WithInitialThread(proj.Thread.ID))
	defer m.Close()

	view := screen(m)
	for _, want := range []string{"Inspect repo", "Checking files", "$ go vet ./...", "$ go test ./...", "Summary ready."} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in default show_all view:\n%s", want, view)
		}
	}

	cycle := func() {
		t.Helper()
		m = sendKey(t, m, press('x', tea.ModCtrl))
		m = sendKey(t, m, press('z'))
	}
	runSlash := func(cmd string) {
		t.Helper()
		m = typeText(t, m, cmd)
		m = sendKey(t, m, press(tea.KeyEnter))
	}

	cycle()
	if m.toolCallVisibility != config.ToolCallVisibilityHideSuccessful {
		t.Fatalf("after 1st cycle: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityHideSuccessful)
	}
	if m.toastText != "Tool visibility: Failures only" {
		t.Fatalf("after 1st cycle: toast = %q, want %q", m.toastText, "Tool visibility: Failures only")
	}
	view = screen(m)
	if strings.Contains(view, "$ go vet ./...") || !strings.Contains(view, "$ go test ./...") || !strings.Contains(view, "Checking files") || !strings.Contains(view, "1 tool hidden") {
		t.Fatalf("unexpected hide_successful view:\n%s", view)
	}
	status := ansi.Strip(m.statusLine(120))
	if !strings.Contains(status, "Failures only") || !strings.Contains(status, "ctrl+x z") {
		t.Fatalf("expected persistent badge with shortcut in statusLine, got %q", status)
	}
	m = drainMsg(t, m, toastDismissMsg{id: m.toastID})
	if m.toastText != "" {
		t.Fatalf("expected toast to clear after expiry, got %q", m.toastText)
	}
	status = ansi.Strip(m.statusLine(120))
	if !strings.Contains(status, "Failures only") {
		t.Fatalf("expected visibility badge to persist after toast expiry, got %q", status)
	}
	for _, narrow := range []int{40, 60, 80} {
		line := m.statusLine(narrow)
		if strings.Contains(line, "\n") || lipgloss.Width(line) > narrow {
			t.Fatalf("statusLine(%d) wrapped or overflowed (width=%d): %q", narrow, lipgloss.Width(line), ansi.Strip(line))
		}
	}

	cycle()
	if m.toolCallVisibility != config.ToolCallVisibilityHideAll {
		t.Fatalf("after 2nd cycle: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityHideAll)
	}
	if m.toastText != "Tool visibility: Tools hidden" {
		t.Fatalf("after 2nd cycle: toast = %q, want %q", m.toastText, "Tool visibility: Tools hidden")
	}
	view = screen(m)
	if strings.Contains(view, "$ go vet ./...") || !strings.Contains(view, "$ go test ./...") || !strings.Contains(view, "Checking files") || !strings.Contains(view, "1 tool hidden") {
		t.Fatalf("unexpected hide_all view:\n%s", view)
	}
	if status := ansi.Strip(m.statusLine(120)); !strings.Contains(status, "Tools hidden") {
		t.Fatalf("expected Tools hidden badge in statusLine, got %q", status)
	}

	cycle()
	if m.toolCallVisibility != config.ToolCallVisibilityZen {
		t.Fatalf("after 3rd cycle: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityZen)
	}
	if m.toastText != "Tool visibility: Zen" {
		t.Fatalf("after 3rd cycle: toast = %q, want %q", m.toastText, "Tool visibility: Zen")
	}
	view = screen(m)
	if strings.Contains(view, "Checking files") || strings.Contains(view, "$ go vet ./...") || !strings.Contains(view, "$ go test ./...") || !strings.Contains(view, "Summary ready.") || !strings.Contains(view, "1 tool hidden") {
		t.Fatalf("unexpected zen view:\n%s", view)
	}
	if status := ansi.Strip(m.statusLine(120)); !strings.Contains(status, "Zen") {
		t.Fatalf("expected Zen badge in statusLine, got %q", status)
	}

	cycle()
	if m.toolCallVisibility != config.ToolCallVisibilityShowAll {
		t.Fatalf("after 4th cycle: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityShowAll)
	}
	if m.toastText != "Tool visibility: All tools" {
		t.Fatalf("after 4th cycle: toast = %q, want %q", m.toastText, "Tool visibility: All tools")
	}
	if status := ansi.Strip(m.statusLine(120)); strings.Contains(status, "Failures only") || strings.Contains(status, "Tools hidden") || strings.Contains(status, "Zen") {
		t.Fatalf("expected no visibility badge in show_all statusLine, got %q", status)
	}

	runSlash("/visibility hide_successful")
	if m.toolCallVisibility != config.ToolCallVisibilityHideSuccessful {
		t.Fatalf("after /visibility hide_successful: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityHideSuccessful)
	}
	runSlash("/zen")
	if m.toolCallVisibility != config.ToolCallVisibilityZen {
		t.Fatalf("after /zen: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityZen)
	}
	runSlash("/zen")
	if m.toolCallVisibility != config.ToolCallVisibilityHideSuccessful {
		t.Fatalf("after 2nd /zen: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityHideSuccessful)
	}

	runSlash("/visibility hide_all")
	if m.toolCallVisibility != config.ToolCallVisibilityHideAll {
		t.Fatalf("after /visibility hide_all: mode = %q, want %q", m.toolCallVisibility, config.ToolCallVisibilityHideAll)
	}

	runSlash("/visibility invalid")
	if m.toolCallVisibility != config.ToolCallVisibilityHideAll || m.toastLevel != toastError {
		t.Fatalf("expected error toast for invalid visibility, got mode=%q toast=%q level=%v", m.toolCallVisibility, m.toastText, m.toastLevel)
	}

	wantSaved := []string{
		config.ToolCallVisibilityHideSuccessful,
		config.ToolCallVisibilityHideAll,
		config.ToolCallVisibilityZen,
		config.ToolCallVisibilityShowAll,
		config.ToolCallVisibilityHideSuccessful,
		config.ToolCallVisibilityZen,
		config.ToolCallVisibilityHideSuccessful,
		config.ToolCallVisibilityHideAll,
	}
	if !slices.Equal(fb.savedToolCallVisibilities, wantSaved) {
		t.Fatalf("saved visibilities = %v, want %v", fb.savedToolCallVisibilities, wantSaved)
	}

	fbZen := newFakeBackend()
	fbZen.tuiConfig.ToolCallVisibility = config.ToolCallVisibilityZen
	mZen := bootModel(t, fbZen, 120, 36)
	defer mZen.Close()
	if mZen.toolCallVisibility != config.ToolCallVisibilityZen {
		t.Fatalf("initial visibility from config = %q, want %q", mZen.toolCallVisibility, config.ToolCallVisibilityZen)
	}
	if status := ansi.Strip(mZen.statusLine(120)); !strings.Contains(status, "Zen") {
		t.Fatalf("expected Zen badge immediately on startup from config, got %q", status)
	}
	mZen = typeText(t, mZen, "/zen")
	mZen = sendKey(t, mZen, press(tea.KeyEnter))
	if mZen.toolCallVisibility != config.ToolCallVisibilityShowAll {
		t.Fatalf("exiting /zen without prior mode = %q, want %q", mZen.toolCallVisibility, config.ToolCallVisibilityShowAll)
	}
}

func TestConnectionLifecycleRetryAndPersistentIndicators(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.failSubscribe = errors.New("Cannot reach the xocode server; it may have stopped")

	m := NewModel(fb, WithInitialThread("thr_1"), WithWorkspaceGit(fb))
	defer m.Close()
	m.handleResize(140, 36)

	var scheduled []tea.Msg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		scheduled = append(scheduled, msg)
		return nil
	}

	m = runCmd(t, m, m.Init())
	if m.connState != ConnectionReconnecting {
		t.Fatalf("expected ConnectionReconnecting after startup subscribe failure, got %q", m.connState)
	}
	if !m.animating() {
		t.Fatal("expected animating() to be true while reconnecting")
	}

	// Dismiss toast and verify persistent connection status remains in both status bar and sidebar.
	m = drainMsg(t, m, toastDismissMsg{id: m.toastID})
	if m.toastText != "" {
		t.Fatalf("expected toast dismissed, got %q", m.toastText)
	}
	assertScreen(t, m, []string{"Reconnecting…", "/reconnect", "reconnecting"}, nil)
	m.handleResize(40, 12)
	assertScreen(t, m, []string{"/reconnect"}, nil)
	m.handleResize(140, 36)

	var retryTick reconnectTickMsg
	for _, msg := range scheduled {
		if tick, ok := msg.(reconnectTickMsg); ok {
			retryTick = tick
		}
	}
	if retryTick.id == 0 {
		t.Fatal("expected reconnectTickMsg scheduled after startup subscribe failure")
	}

	// Recover on retry tick.
	fb.failSubscribe = nil
	m = drainMsg(t, m, retryTick)
	if m.connState != ConnectionConnected {
		t.Fatalf("expected ConnectionConnected after retry, got %q", m.connState)
	}
	if fb.subscribeCalls < 2 {
		t.Fatalf("expected at least 2 Subscribe calls, got %d", fb.subscribeCalls)
	}

	// Closed event channel (!msg.ok) should transition to reconnecting and schedule retry.
	scheduled = nil
	m = drainMsg(t, m, backendEventMsg{ok: false})
	if m.connState != ConnectionReconnecting {
		t.Fatalf("expected ConnectionReconnecting on closed channel, got %q", m.connState)
	}
	if !slices.ContainsFunc(scheduled, func(msg tea.Msg) bool { _, ok := msg.(reconnectTickMsg); return ok }) {
		t.Fatal("expected reconnectTickMsg scheduled when event channel closes")
	}

	// Manual /reconnect command recovers immediately.
	m = typeText(t, m, "/reconnect")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.connState != ConnectionConnected {
		t.Fatalf("expected ConnectionConnected after /reconnect, got %q", m.connState)
	}

	// Protocol mismatch stops retries and stays persistently visible after toast expires.
	scheduled = nil
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{
		Type:            EventConnectionStatus,
		ConnectionState: ConnectionIncompatible,
		Message:         "incompatible xocode server protocol 99 (client 1)",
	}})
	m = drainMsg(t, m, backendEventMsg{ok: false})
	if m.connState != ConnectionIncompatible {
		t.Fatalf("expected ConnectionIncompatible to remain terminal, got %q", m.connState)
	}
	if slices.ContainsFunc(scheduled, func(msg tea.Msg) bool { _, ok := msg.(reconnectTickMsg); return ok }) {
		t.Fatal("protocol mismatch must not schedule automatic reconnect retries")
	}
	m = drainMsg(t, m, toastDismissMsg{id: m.toastID})
	assertScreen(t, m, []string{"Incompatible server protocol", "incompatible"}, nil)
}

func TestThreadLoadFailureInlineErrorRetryAndAutoRecovery(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	fb.failGetThread = errors.New("Cannot reach the xocode server; it may have stopped")
	next, cmd := m.selectThread("thr_2")
	m = next
	if !m.threadLoading || !m.animating() {
		t.Fatalf("expected threadLoading and animating while thread load is in flight")
	}
	assertScreen(t, m, []string{"Loading thread…"}, nil)

	m = runCmd(t, m, cmd)
	if m.threadLoading {
		t.Fatal("expected threadLoading false after failure")
	}
	if m.threadLoadErr == "" {
		t.Fatal("expected threadLoadErr recorded on failure")
	}
	m = drainMsg(t, m, toastDismissMsg{id: m.toastID})
	assertScreen(t, m, []string{"Failed to load thread", "Cannot reach the xocode server", "r retry"}, []string{"Loading thread…"})

	// Pressing r with empty composer retries and clears the error on success.
	fb.failGetThread = nil
	m = sendKey(t, m, press('r'))
	if m.activeProj == nil || m.activeProj.Thread.ID != "thr_2" || m.threadLoadErr != "" {
		t.Fatalf("expected r retry to load thr_2 and clear error, proj=%+v err=%q", m.activeProj, m.threadLoadErr)
	}

	// Failing again and receiving ConnectionConnected auto-retries the active thread.
	fb.failGetThread = errors.New("Lost connection to the xocode server")
	next, cmd = m.selectThread("thr_1")
	m = runCmd(t, next, cmd)
	if m.threadLoadErr == "" {
		t.Fatal("expected threadLoadErr on thr_1 failure")
	}
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventConnectionStatus, ConnectionState: ConnectionReconnecting}})
	fb.failGetThread = nil
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventConnectionStatus, ConnectionState: ConnectionConnected}})
	if m.activeProj == nil || m.activeProj.Thread.ID != "thr_1" || m.threadLoadErr != "" {
		t.Fatalf("expected reconnect to auto-retry failed thread load, proj=%+v err=%q", m.activeProj, m.threadLoadErr)
	}
}

func TestDiffLoadFailureRetryKeybindingPreservesCheckpointRollback(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.failDiffCheckpoint = errors.New("Unable to reach the xocode server")
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	next, cmd := m.showDiff(diffSource{kind: diffTurn, checkpoint: "chk_2"})
	m = next
	if !m.animating() {
		t.Fatal("expected animating() true while diff is loading")
	}
	assertScreen(t, m, []string{"Loading diff…"}, nil)

	m = runCmd(t, m, cmd)
	assertScreen(t, m, []string{"Unable to reach the xocode server", "R retry", "r roll back"}, nil)

	// Pressing r on a checkpoint diff still opens rollback instead of retrying.
	m = sendKey(t, m, press('r'))
	if len(m.dialogs) == 0 {
		t.Fatal("expected r on checkpoint diff to open rollback dialog")
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	// Pressing R retries the failed diff load and renders the diff on success.
	m = sendKey(t, m, press('w'))
	fb.failDiffCheckpoint = nil
	m = sendKey(t, m, press('R'))
	if !fb.diffCheckpointWS[len(fb.diffCheckpointWS)-1] {
		t.Fatal("retry lost the whitespace filter")
	}
	if m.diff == nil || m.diff.failure != "" || !m.diff.loaded {
		t.Fatalf("expected R to retry and load diff cleanly, got %+v", m.diff)
	}
}

func TestLoadingDialogAnimatesSpinner(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 32)
	defer m.Close()

	m, _ = operation(m, "Working test", func(context.Context, Backend) (string, error) {
		return "ok", nil
	}, func(m Model, _ string) (Model, tea.Cmd) { return m, nil }, nil)

	if !m.animating() {
		t.Fatal("expected animating() true when loadingDialog is open")
	}
	frame0 := ansi.Strip(m.render())
	if !strings.Contains(frame0, "Working…") {
		t.Fatalf("expected Working… in loading dialog, got:\n%s", frame0)
	}
	m.scanFrame += 2
	frame1 := ansi.Strip(m.render())
	if frame0 == frame1 {
		t.Fatal("expected loadingDialog spinner frame to advance across scanFrame ticks")
	}
}

func TestStructuredPRIssueAndScheduleDialogsAvoidRawJSONAndJargon(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	line := 42
	pr := forge.PullRequestReadResult{
		PullRequestIdentity: forge.PullRequestIdentity{Number: 17, URL: "https://example.org/o/r/pull/17"},
		Title:               "Fix dialog layout",
		State:               domain.PullRequestStateOpen,
		HeadBranch:          "feat/dialogs",
		BaseBranch:          "main",
		HeadSHA:             "deadbeefcafebabe",
		Body:                "Improves modal readability.",
		ReviewThreads: []forge.PullRequestReviewThread{
			{ID: "PRRT_internal_thread_99", Path: "internal/tui/app.go", Line: &line, Comments: []forge.PullRequestReadComment{{Author: "alice", Body: "Looks clean"}}},
		},
	}
	m, _ = m.prActions(forge.PRRequest{Target: m.target()}, pr, nil)
	assertScreen(t, m, []string{"#17 Fix dialog layout", "open · feat/dialogs -> main"}, []string{"deadbeefcafebabe", "PRRT_internal_thread_99"})
	m = typeText(t, m, "app.go")
	assertScreen(t, m, []string{"internal/tui/app.go:42"}, []string{"PRRT_internal_thread_99"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m, _ = m.prActions(forge.PRRequest{Target: m.target()}, pr, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Status: open", "Branches: feat/dialogs -> main", "Improves modal readability."}, []string{`"headSha"`, `"pullRequest"`})
	m = sendKey(t, m, press(tea.KeyEscape))

	issue := forge.IssueItem{
		Key:    "ENG-42",
		Title:  "Upgrade modals",
		URL:    "https://linear.app/team/issue/ENG-42",
		State:  "Todo",
		States: []string{"Todo", "In Progress", "Done"},
		Body:   "Make dialogs clearer.",
	}
	m, _ = m.editIssue(forge.IssueRequest{Action: "transition", Issue: issue.URL}, issue.States)
	assertScreen(t, m, []string{"Transition issue", "Todo", "In Progress", "Done"}, nil)
	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Target state: In Progress", "Confirm transition issue"}, []string{"Search"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m = m.details(issue.Title, formatIssueDetails(issue))
	assertScreen(t, m, []string{"ENG-42 Upgrade modals", "Status: Todo", "Make dialogs clearer."}, []string{`"updatedAt"`, `"states"`})
	m = sendKey(t, m, press(tea.KeyEscape))

	task := domain.ScheduledTask{
		ID:           "sch_internal_1",
		Title:        "Nightly audit",
		Prompt:       "Check open PRs",
		GateScript:   "test -f .ready",
		Enabled:      true,
		FreshSession: true,
		Schedule:     domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: int64(time.Hour / time.Millisecond)},
	}
	m = m.details(task.Title, formatScheduleTask(task))
	assertScreen(t, m, []string{"Nightly audit", "Status: Enabled", "Schedule: Every 1h0m0s", "Gate script: test -f .ready", "Check open PRs"}, []string{`"scheduledTaskId"`, `"everyMs"`})
	m = sendKey(t, m, press(tea.KeyEscape))

	webhookTask := domain.ScheduledTask{
		ID:      "sch_wh_1",
		Title:   "CI webhook",
		Prompt:  "Inspect failure",
		Enabled: true,
		Schedule: domain.ScheduledTaskSchedule{
			Type: domain.ScheduleTypeWebhook,
			Webhook: &domain.WebhookScheduleConfig{
				HookID:          "whk_demo",
				AllowedMethods:  []string{"POST", "PUT"},
				HMAC:            &domain.WebhookHMACConfig{SecretRef: "sec_123", Algorithm: "sha256"},
				RateLimit:       &domain.WebhookRateLimit{MaxRequests: 10, WindowSec: 60},
				DedupeWindowSec: 30,
			},
		},
	}
	m = m.details(webhookTask.Title, formatScheduleTask(webhookTask))
	assertScreen(t, m, []string{"CI webhook", "Webhook (POST, PUT; HMAC)", "Hook ID: whk_demo", "Rate limit: 10 req / 60s", "Dedupe window: 30s"}, []string{"sec_123"})
	m = sendKey(t, m, press(tea.KeyEscape))

	delivText := formatWebhookDeliveries([]domain.WebhookDelivery{
		{ID: "whd_1", Method: "POST", Status: domain.WebhookDeliveryRejected, HTTPStatus: 401, Error: "invalid HMAC signature", ReceivedAt: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)},
	})
	if !strings.Contains(delivText, "POST") || !strings.Contains(delivText, "rejected (401)") || !strings.Contains(delivText, "invalid HMAC signature") {
		t.Fatalf("unexpected formatted webhook deliveries: %q", delivText)
	}

	m, _ = m.scheduleForm(task)
	assertScreen(t, m, []string{"Schedule", "1h0m0s", "Gate script", "test -f .ready", "yes", "no"}, []string{"RFC3339", "fixed_time JSON"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m, _ = m.openDeleteThread("thr_1")
	assertScreen(t, m, []string{"Delete thread?", "saved checkpoints and worktree"}, []string{"Search", "hidden checkpoint refs"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m, _ = m.openSnooze(m.activeThreadID)
	assertScreen(t, m, []string{"Snooze thread"}, []string{"RFC3339"})
	m = sendKey(t, m, press(tea.KeyEscape))

	m, _ = m.editEntry(workflow.Entry{Key: "cfg"})
	m = typeText(t, m, "{bad json")
	m = sendKey(t, m, press('s', tea.ModCtrl))
	assertScreen(t, m, []string{"Enter valid JSON"}, nil)
	if len(m.dialogs) == 0 {
		t.Fatal("expected invalid JSON to keep workflow store editor open")
	}
}

func TestLoadingDialogCancelsReadsBackgroundsMutationsAndAllowsCtrlC(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	readStarted := make(chan context.Context, 1)
	readRelease := make(chan struct{})
	m, readCmd := operation(m, "Loading items", func(ctx context.Context, _ Backend) (string, error) {
		readStarted <- ctx
		<-readRelease
		return "done", ctx.Err()
	}, func(m Model, s string) (Model, tea.Cmd) {
		return m.details("Loaded", s), nil
	}, nil)

	readResultCh := make(chan tea.Msg, 1)
	go func() { readResultCh <- readCmd() }()
	readCtx := <-readStarted

	m = sendKey(t, m, press(tea.KeyEscape))
	select {
	case <-readCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected esc on read loadingDialog to cancel request context")
	}
	close(readRelease)
	m = drainMsg(t, m, <-readResultCh)
	assertScreen(t, m, nil, []string{"Loaded", "Operation failed"})

	mutStarted := make(chan context.Context, 1)
	mutRelease := make(chan struct{})
	m, mutCmd := mutateOperation(m, "Saving PR", func(ctx context.Context, _ Backend) (string, error) {
		mutStarted <- ctx
		<-mutRelease
		return "ok", nil
	}, func(m Model, s string) (Model, tea.Cmd) {
		return m.details("Saved", s), nil
	}, func(m Model, _ string, err error) (Model, tea.Cmd) {
		return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m, nil })
	})

	mutResultCh := make(chan tea.Msg, 1)
	go func() { mutResultCh <- mutCmd() }()
	mutCtx := <-mutStarted

	m = sendKey(t, m, press(tea.KeyEscape))
	if mutCtx.Err() != nil {
		t.Fatalf("expected esc on mutation to keep server request running, got %v", mutCtx.Err())
	}
	if len(m.dialogs) != 0 {
		t.Fatalf("expected mutation dialog to close into background, got %d dialogs", len(m.dialogs))
	}
	assertScreen(t, m, []string{"Saving PR"}, nil)

	close(mutRelease)
	m = drainMsg(t, m, <-mutResultCh)
	if len(m.backgroundOps) != 0 {
		t.Fatalf("expected background op to clear after completion, got %d", len(m.backgroundOps))
	}
	assertScreen(t, m, []string{"Saving PR completed"}, nil)

	m, _ = mutateOperation(m, "Deleting schedule", func(ctx context.Context, _ Backend) (string, error) {
		return "", nil
	}, func(m Model, _ string) (Model, tea.Cmd) { return m, nil }, nil)
	m = sendKey(t, m, press('c', tea.ModCtrl))
	if len(m.dialogs) != 0 {
		t.Fatal("ctrl+c must never be blocked by a submitting loadingDialog")
	}
	_, quitCmd := m.Update(press('c', tea.ModCtrl))
	if quitCmd == nil {
		t.Fatal("expected second ctrl+c to quit")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatal("expected tea.QuitMsg after unblocked ctrl+c")
	}
}

func TestErrorFormattingAndRecentErrorLog(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		want   string
		forbid string
	}{
		{err: orchestrator.ErrActiveRunInProgress, want: "/stop", forbid: "orchestrator:"},
		{err: orchestrator.ErrThreadArchived, want: "/archive", forbid: "orchestrator:"},
		{err: errors.New("lost connection to xocode server during thread/send, check server status before retrying: EOF"), want: "Lost connection to the xocode server", forbid: "thread/send"},
		{err: errors.New("xocode server pr/action: 503 Service Unavailable"), want: "temporarily unavailable", forbid: "pr/action"},
	}
	for _, tc := range cases {
		got := formatError(tc.err)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("formatError(%v) = %q, want substring %q", tc.err, got, tc.want)
		}
		if tc.forbid != "" && strings.Contains(got, tc.forbid) {
			t.Fatalf("formatError(%v) = %q, must not contain %q", tc.err, got, tc.forbid)
		}
	}

	m := bootModel(t, newFakeBackend(), 100, 30)
	defer m.Close()
	var dismiss toastDismissMsg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		if d, ok := msg.(toastDismissMsg); ok {
			dismiss = d
		}
		return nil
	}

	longErr := strings.Repeat("detailed failure context ", 20) + "UNIQUE_END_MARKER"
	next, _ := m.Update(actionResultMsg{err: errors.New(longErr)})
	m = next.(Model)
	next, _ = m.Update(dismiss)
	m = next.(Model)
	assertScreen(t, m, nil, []string{"UNIQUE_END_MARKER"})

	m = typeText(t, m, "/errors")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recent errors", "UNIQUE_END_MARKER"}, nil)
}

func TestMidRunPermissionLooseningShowsComposerNoticeUntilSettled(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	runID := domain.RunID("run_active_loosen")
	attemptID := domain.RunAttemptID("att_active_loosen")
	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		p.Thread.RuntimeMode = domain.RuntimeModeFullAccess
		p.Runs = append(p.Runs, domain.Run{
			ID:              runID,
			ThreadID:        p.Thread.ID,
			Ordinal:         2,
			ActiveAttemptID: &attemptID,
			Status:          domain.RunStatusRunning,
		})
		p.Attempts = append(p.Attempts, domain.RunAttempt{
			ID:    attemptID,
			RunID: runID,
			StartedModes: &domain.StartedModes{
				RuntimeMode:     domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
			},
		})
		p.TurnItems = append(p.TurnItems, domain.TurnItem{
			ID:       "itm_loosen_notice",
			Type:     domain.TurnItemSystemNotice,
			ThreadID: p.Thread.ID,
			RunID:    &runID,
			Status:   domain.TurnItemStatusCompleted,
			Text:     "Looser permissions apply from the next turn. The running turn keeps stricter permissions",
		})
	})

	assertScreen(t, m, []string{"looser mode next turn", "Looser permissions apply from the next turn"}, nil)

	m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
		for i := range p.Runs {
			if p.Runs[i].ID == runID {
				p.Runs[i].Status = domain.RunStatusCompleted
			}
		}
	})
	assertScreen(t, m, nil, []string{"looser mode next turn"})
}

func TestUnifiedSwitcherTabsDynamicFooterAndRowActions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = append(fb.projects, domain.Project{ID: "prj_2", Title: "sidecar", WorkspaceRoot: t.TempDir()})
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	checkFooterOneLine := func(label string, want ...string) {
		t.Helper()
		view := screen(m)
		for line := range strings.SplitSeq(view, "\n") {
			if strings.Contains(line, "actions alt+m") {
				for _, token := range want {
					if !strings.Contains(line, token) {
						t.Fatalf("%s: expected %q on single footer line %q", label, token, line)
					}
				}
				return
			}
		}
		t.Fatalf("%s: footer line not found:\n%s", label, view)
	}

	m = sendKey(t, m, press('o', tea.ModCtrl))
	assertScreen(t, m, []string{"Threads", "Projects", "actions alt+m", "project:OFF", "archived:OFF", "group:OFF"}, []string{"matches alt+v"})
	checkFooterOneLine("default", "actions alt+m", "move ⇧↑", "⇧↓", "project:OFF alt+p", "archived:OFF alt+a", "group:OFF alt+g")

	m = sendKey(t, m, press('v', tea.ModAlt))
	assertScreen(t, m, nil, []string{"Enter a search query first"})

	m = sendKey(t, m, press('g', tea.ModAlt))
	assertScreen(t, m, []string{"group:ON"}, []string{"move ⇧↑", "⇧↓"})
	checkFooterOneLine("grouped", "actions alt+m", "project:OFF alt+p", "archived:OFF alt+a", "group:ON alt+g")
	m = sendKey(t, m, press('g', tea.ModAlt))

	m = typeText(t, m, "SQLite")
	assertScreen(t, m, []string{"matches alt+v"}, []string{"move ⇧↑", "⇧↓"})
	checkFooterOneLine("filtered", "actions alt+m", "matches alt+v", "project:OFF alt+p", "archived:OFF alt+a", "group:OFF alt+g")

	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"Threads", "Projects"}, nil)
	m = sendKey(t, m, press(tea.KeyTab))
	assertScreen(t, m, []string{"sidecar", "Add project directory"}, []string{"actions alt+m", "project:OFF"})
}

func TestPRMenuCategorizesInspectActionsAndReviewThreads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	pr := forge.PullRequestReadResult{
		PullRequestIdentity: forge.PullRequestIdentity{
			Number: 42,
			URL:    "https://github.com/example/repo/pull/42",
		},
		Title:   "Unify TUI pickers",
		HeadSHA: "abc1234",
		ReviewThreads: []forge.PullRequestReviewThread{
			{
				ID:   "rt_1",
				Path: "internal/tui/dialogs.go",
				Comments: []forge.PullRequestReadComment{
					{Body: "Check footer wrapping on narrow panes"},
				},
			},
		},
	}
	next, _ := m.prActions(forge.PRRequest{}, pr, nil)
	assertScreen(t, next, []string{
		"Inspect",
		"Read full PR metadata, comments and reviews",
		"Open pull request diff in the diff viewer",
		"Actions",
		"Post a top-level comment on the PR",
	}, nil)
	next = typeText(t, next, "dialogs.go")
	assertScreen(t, next, []string{"comment · internal/tui/dialogs.go", "Check footer wrapping on narrow panes"}, []string{"rt_1"})
}

func TestRuntimeCommandCatalogAlignsComposerPaletteAndHelp(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers[0].Capabilities.Context.CanCompactContext = true
	p := fb.threads["thr_1"]
	pt := &p.ProviderThreads[0]
	p.Thread.ActiveProviderThreadID = &pt.ID
	pt.ProviderInstanceID = p.Thread.ProviderInstanceID
	pt.Metadata = map[string]any{"availableCommands": []map[string]string{
		{"name": "pr", "description": "Inspect active pull request"},
		{"name": "context"},
	}}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/stee")
	if m.composer.Completing() {
		t.Fatalf("hidden command /steer must not appear in autocomplete")
	}
	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/prov")
	if m.composer.Completing() {
		t.Fatalf("hidden command /provider must not appear in autocomplete")
	}
	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/queu")
	if m.composer.Completing() {
		t.Fatalf("disabled /queued and hidden /queue must not appear when no runs are queued")
	}

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/clea")
	assertScreen(t, m, []string{"/clear", "Start a fresh session"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Next prompt starts a new session"}, nil)

	m = typeText(t, m, "/comp")
	assertScreen(t, m, []string{"/compact", "Compact conversation context"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "/compact" {
		t.Fatalf("expected /compact sent from autocomplete, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "/pr")
	assertScreen(t, m, []string{"/pr", "Inspect active pull request"}, nil)
	m = m.withComposer(m.composer.Reset())

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "Inspect active pull request")
	assertScreen(t, m, []string{"/pr", "Inspect active pull request"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/help")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnd))
	assertScreen(t, m, []string{"ctrl+s in editor", "/pr"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = leader(t, m, 'n')
	m = typeText(t, m, "/del")
	if m.composer.Completing() {
		t.Fatalf("thread-only /delete must not appear in draft mode autocomplete")
	}
}

func TestCancellingAnEditedQueueItemCannotResendIt(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	thread := fb.threads["thr_1"]
	thread.Runs = append(thread.Runs, domain.Run{ID: "queued", ThreadID: thread.Thread.ID, Status: domain.RunStatusQueued, UserMessageID: "followup"})
	thread.Messages = append(thread.Messages, domain.ConversationMessage{ID: "followup", Role: domain.MessageRoleUser, Text: "review the change"})
	m := bootModel(t, fb, 100, 28)
	defer m.Close()
	m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt))
	m = typeText(t, m, " tomorrow")
	m = sendKey(t, m, press('x', tea.ModAlt))
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.cancelledQueuedRuns, []domain.RunID{"queued"}) || len(fb.sentMessages) != 0 || len(fb.editedQueuedRuns) != 0 {
		t.Fatalf("cancelled %v, sent %v, edited %v", fb.cancelledQueuedRuns, fb.sentMessages, fb.editedQueuedRuns)
	}
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "review the change tomorrow" {
		t.Fatalf("lost unsaved edit %q", m.composer.Value())
	}
}

func TestQueuedPromptsOpensFromKeyboardWithoutMouse(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs,
		domain.Run{ID: "run_active_q", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
		domain.Run{ID: "run_q_1", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q_1"},
	)
	fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
		domain.ConversationMessage{ID: "msg_q_1", Role: domain.MessageRoleUser, Text: "follow up task"},
	)
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/queu")
	assertScreen(t, m, []string{"/queued", "Manage queued prompts"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Queued prompts", "follow up task", "steer now alt+s", "resume alt+g"}, nil)
	m = sendKey(t, m, press('x', tea.ModAlt))
	assertScreen(t, m, []string{"alt+x again", "follow up task"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "Manage queued")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Queued prompts", "follow up task"}, nil)
}

func TestHomeHidesHelpHintWhileTyping(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.Title = strings.Repeat("feature ", 8)
	fb.threads["thr_2"].Thread.Title = strings.Repeat("review ", 8)
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = leader(t, m, 'n')
	assertScreen(t, m, []string{"? help"}, nil)
	m = typeText(t, m, "drafting a prompt")
	assertScreen(t, m, []string{"ctrl+x l threads"}, []string{"? help"})
}

func TestActiveShellCacheAndInvalidation(t *testing.T) {
	run1 := domain.RunID("run_1")
	run2 := domain.RunID("run_2")
	proj1 := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:              "thr_1",
			Title:           "Plan thread",
			InteractionMode: domain.InteractionModePlan,
		},
		Runs: []domain.Run{
			{ID: run1, ThreadID: "thr_1", Ordinal: 1, Status: domain.RunStatusCompleted},
		},
		Plans: []domain.PlanArtifact{
			{
				ID:       "plan_1",
				ThreadID: "thr_1",
				RunID:    &run1,
				Kind:     domain.PlanKindProposedPlan,
				Status:   domain.PlanStatusDraft,
				Markdown: "## Plan\n1. Cache shell",
			},
		},
	}
	proj2 := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:    "thr_2",
			Title: "Second thread",
		},
	}

	m := NewModel(nil, WithInitialThread(proj1.Thread.ID))
	defer m.Close()
	m.upsertThread(domain.BuildThreadShell(proj2), false)
	m, _ = m.applyThreadProjection(proj1, 1)

	want1 := domain.BuildThreadShell(*m.activeProj)
	gotShell := m.activeShell()
	if gotShell == nil || !reflect.DeepEqual(*gotShell, want1) {
		t.Fatalf("activeShell() = %+v, want %+v", gotShell, want1)
	}
	found, ok := m.findThread(proj1.Thread.ID)
	if !ok || !reflect.DeepEqual(found, want1) {
		t.Fatalf("findThread(%q) = (%+v, %v), want (%+v, true)", proj1.Thread.ID, found, ok, want1)
	}
	planID, planMD, hasPlan := m.readyPlan()
	if !hasPlan || planID != "plan_1" || planMD != "## Plan\n1. Cache shell" {
		t.Fatalf("readyPlan() = (%q, %q, %v), want (plan_1, markdown, true)", planID, planMD, hasPlan)
	}

	allocs := testing.AllocsPerRun(20, func() {
		if sh := m.activeShell(); sh == nil || sh.ID != proj1.Thread.ID {
			t.Fatal("unexpected activeShell")
		}
		if sh, ok := m.findThread(proj1.Thread.ID); !ok || sh.ID != proj1.Thread.ID {
			t.Fatal("unexpected findThread")
		}
		if id, _, ok := m.readyPlan(); !ok || id != "plan_1" {
			t.Fatal("unexpected readyPlan")
		}
	})
	if allocs != 0 {
		t.Fatalf("steady-state cached shell reads allocated %.1f times per run, want 0", allocs)
	}

	updated := proj1
	updated.Runs = append(slices.Clone(proj1.Runs), domain.Run{
		ID:       run2,
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusRunning,
	})
	m, _ = m.applyThreadProjection(updated, 2)
	wantUpdated := domain.BuildThreadShell(*m.activeProj)
	if got := m.activeShell(); got == nil || !reflect.DeepEqual(*got, wantUpdated) {
		t.Fatalf("activeShell() after update = %+v, want %+v", got, wantUpdated)
	}
	if _, _, hasPlan := m.readyPlan(); hasPlan {
		t.Fatalf("readyPlan() = true while run_2 is active, want false")
	}

	m, _ = m.selectThread(proj2.Thread.ID)
	if m.activeProj != nil {
		t.Fatalf("expected activeProj to be cleared on selectThread")
	}
	if got := m.activeShell(); got == nil || got.ID != proj2.Thread.ID {
		t.Fatalf("activeShell() after selectThread = %+v, want thread %q", got, proj2.Thread.ID)
	}

	m, _ = m.applyThreadProjection(proj2, 3)
	m.enterDraftMode()
	if m.activeProj != nil {
		t.Fatalf("expected activeProj to be cleared on enterDraftMode")
	}
	if got := m.activeShell(); got != nil {
		t.Fatalf("activeShell() after enterDraftMode = %+v, want nil", got)
	}

	direct := proj1
	direct.Thread.Title = "Direct assignment"
	m.draftMode = false
	m.activeThreadID = direct.Thread.ID
	m.activeProj = &direct
	wantDirect := domain.BuildThreadShell(direct)
	if got := m.activeShell(); got == nil || !reflect.DeepEqual(*got, wantDirect) {
		t.Fatalf("activeShell() fallback = %+v, want %+v", got, wantDirect)
	}
	if got, ok := m.findThread(direct.Thread.ID); !ok || !reflect.DeepEqual(got, wantDirect) {
		t.Fatalf("findThread() fallback = (%+v, %v), want (%+v, true)", got, ok, wantDirect)
	}

	m, _ = m.applyThreadProjection(proj1, 4)
	replaced := proj1
	replaced.Thread.Title = "Replaced pointer"
	m.activeProj = &replaced
	wantReplaced := domain.BuildThreadShell(replaced)
	if got := m.activeShell(); got == nil || !reflect.DeepEqual(*got, wantReplaced) {
		t.Fatalf("activeShell() after direct pointer replacement = %+v, want %+v", got, wantReplaced)
	}
}

func TestCompactViewportBudgetsNeverDropPanesNegative(t *testing.T) {
	t.Parallel()
	heights := []int{10, 12, 16, 36}

	for _, h := range heights {
		fb := newFakeBackend()
		fb.projects = nil
		fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
		m := bootModel(t, fb, 80, h)
		m = m.withComposer(m.composer.SetValue("line 1\nline 2\nline 3\nline 4"))
		m.recalculateLayout()
		for name, r := range map[string]paneRect{
			"wordmark": m.wordmarkRect,
			"composer": m.composerRect,
			"popup":    m.popupRect,
			"status":   m.statusRect,
		} {
			if r.y < 0 {
				t.Errorf("home height=%d: %s has negative y=%d", h, name, r.y)
			}
		}
		if m.wordmarkRect.h > 0 && m.wordmarkRect.y+m.wordmarkRect.h > m.composerRect.y-1 {
			t.Errorf("home height=%d: wordmark [%d,%d) overlaps banner at y=%d", h, m.wordmarkRect.y, m.wordmarkRect.y+m.wordmarkRect.h, m.composerRect.y-1)
		}
		m.Close()
	}

	for _, h := range heights {
		fb := newFakeBackend()
		p := fb.threads["thr_1"]
		runID := domain.RunID("run_active")
		p.Runs = append(p.Runs,
			domain.Run{ID: runID, ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
			domain.Run{ID: "run_queued", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q"},
		)
		p.Messages = append(p.Messages, domain.ConversationMessage{ID: "msg_q", Role: domain.MessageRoleUser, Text: "queued follow-up"})
		p.RuntimeRequests = append(p.RuntimeRequests, domain.RuntimeRequest{
			ID:     "req_1",
			RunID:  &runID,
			Kind:   domain.RequestKindPermission,
			Status: domain.RuntimeRequestPending,
			Prompt: "Run go test ./...",
		})
		m := bootModel(t, fb, 80, h)
		for name, r := range map[string]paneRect{
			"header":   m.headerRect,
			"timeline": m.timelineRect,
			"queue":    m.queueRect,
			"popup":    m.popupRect,
			"composer": m.composerRect,
			"status":   m.statusRect,
		} {
			if r.y < 0 {
				t.Errorf("thread height=%d: %s has negative y=%d", h, name, r.y)
			}
		}
		if m.prompt == nil || m.prompt.Fullscreen() {
			t.Fatalf("thread height=%d: expected non-fullscreen dock prompt, got %T", h, m.prompt)
		}
		if m.queueRect.h != 1 || m.queueRect.y < 0 || m.queueRect.y+m.queueRect.h > m.composerRect.y {
			t.Errorf("thread height=%d: queueRect=%+v must sit above composerRect=%+v", h, m.queueRect, m.composerRect)
		}
		m.Close()
	}
}

func TestToastHeightBoundedAndDismissibleByEscAndClick(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	p := fb.threads["thr_1"]
	p.Runs = append(p.Runs, domain.Run{ID: "run_busy", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning})
	m := bootModel(t, fb, 80, 12)
	defer m.Close()

	longMsg := strings.Repeat("notification detail line with plenty of words ", 10)
	_ = m.setToast(toastError, longMsg)
	area, content := m.toastPanel()
	if area.h > m.height/2 {
		t.Fatalf("compact toast height=%d exceeds half of viewport height=%d", area.h, m.height)
	}
	if !strings.Contains(ansi.Strip(content), "esc") {
		t.Fatalf("expected esc dismiss cue in toast:\n%s", ansi.Strip(content))
	}

	m = leader(t, m, 'b')
	if !m.sidebarOverlaid() {
		t.Fatal("expected sidebar overlay open on 80-col terminal")
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.sidebarOverlaid() || m.toastText == "" {
		t.Fatalf("esc should close sidebar overlay before clearing toast: overlaid=%v toast=%q", m.sidebarOverlaid(), m.toastText)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	if m.toastText != "" || m.chord == chordInterrupt {
		t.Fatalf("esc should clear toast without arming interrupt: toast=%q chord=%v", m.toastText, m.chord)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	if m.chord != chordInterrupt {
		t.Fatalf("second esc should arm interrupt when no toast is active, got chord=%v", m.chord)
	}

	_ = m.setToast(toastInfo, "click to dismiss")
	area, _ = m.toastPanel()
	next, _ := m.Update(tea.MouseClickMsg{X: area.x + 1, Y: area.y + 1, Button: tea.MouseLeft})
	m = next.(Model)
	if m.toastText != "" {
		t.Fatalf("left click inside toast bounds should clear toast, got %q", m.toastText)
	}
}

func TestToastEscDoesNotStealCompletionPromptOrArmedInterrupt(t *testing.T) {
	t.Parallel()

	t.Run("completion popup", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 100, 24)
		defer m.Close()

		m = typeText(t, m, "/")
		if !m.composer.Completing() {
			t.Fatal("expected slash completion popup open")
		}
		_ = m.setToast(toastInfo, "visible toast")

		m = sendKey(t, m, press(tea.KeyEscape))
		if m.composer.Completing() {
			t.Fatal("first esc should dismiss completion popup")
		}
		if m.toastText == "" {
			t.Fatal("toast should remain visible when esc dismisses completion popup")
		}

		m = sendKey(t, m, press(tea.KeyEscape))
		if m.toastText != "" {
			t.Fatalf("second esc should dismiss toast, got %q", m.toastText)
		}
	})

	t.Run("dock prompt", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 100, 24)
		defer m.Close()
		m, tick := fakeClock(m)

		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.RuntimeRequests = []domain.RuntimeRequest{{
				ID:       "req_perm",
				ThreadID: "thr_1",
				Kind:     domain.RequestKindCommand,
				Status:   domain.RuntimeRequestPending,
				Prompt:   "Run build?",
				Options: []domain.ApprovalOption{
					{Decision: domain.ApprovalAccept, Label: "Allow once"},
					{Decision: domain.ApprovalDecline, Label: "Deny"},
				},
			}}
		})
		tick()
		if m.prompt == nil {
			t.Fatal("expected permission dock prompt active")
		}
		_ = m.setToast(toastWarn, "background notice")

		m = sendKey(t, m, press(tea.KeyEscape))
		if len(fb.dismissedRequests) != 1 || fb.dismissedRequests[0] != "req_perm" {
			t.Fatalf("first esc should dismiss dock prompt, got dismissed=%v", fb.dismissedRequests)
		}
		if m.toastText == "" {
			t.Fatal("toast should remain visible when esc handles dock prompt")
		}

		m = showThread(t, fb, m, func(p *domain.ThreadProjection) {
			p.RuntimeRequests = nil
		})
		m = sendKey(t, m, press(tea.KeyEscape))
		if m.toastText != "" {
			t.Fatalf("esc should dismiss toast once dock prompt is gone, got %q", m.toastText)
		}
	})

	t.Run("armed interrupt", func(t *testing.T) {
		t.Parallel()
		fb, m, _ := bootWithActiveRun(t)

		m = sendKey(t, m, press(tea.KeyEscape))
		if m.chord != chordInterrupt || len(fb.interruptedRuns) != 0 {
			t.Fatalf("first esc should arm interrupt, got chord=%v interrupted=%v", m.chord, fb.interruptedRuns)
		}
		_ = m.setToast(toastInfo, "toast while interrupt armed")

		m = sendKey(t, m, press(tea.KeyEscape))
		if !slices.Equal(fb.interruptedRuns, []domain.RunID{"run_active"}) {
			t.Fatalf("second esc should complete armed interrupt even with visible toast, got %v", fb.interruptedRuns)
		}
		if m.toastText == "" {
			t.Fatal("toast should not steal second esc from armed interrupt")
		}
	})
}

func TestSidebarOverlayKeyboardScrollAndDockedScroll(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	var files []checkpoint.FileDiffStat
	for i := range 25 {
		files = append(files, checkpoint.FileDiffStat{
			Path:       fmt.Sprintf("internal/pkg/very/long/path/file_%02d.go", i),
			Insertions: 1200 + i,
			Deletions:  340 + i,
		})
	}
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{Files: files}

	m := bootModel(t, fb, 100, 14)
	defer m.Close()
	m.modified.files = files
	m = leader(t, m, 'b')
	if !m.sidebarOverlaid() {
		t.Fatal("expected overlaid sidebar at width 100")
	}

	for _, key := range []tea.KeyPressMsg{press(tea.KeyDown), press('j'), press(tea.KeyPgDown)} {
		before := m.sidebarScroll
		m = sendKey(t, m, key)
		if !m.sidebarOverlaid() {
			t.Fatalf("key %q closed sidebar overlay instead of scrolling", key.String())
		}
		if m.sidebarScroll <= before {
			t.Fatalf("key %q did not advance sidebarScroll (before=%d after=%d)", key.String(), before, m.sidebarScroll)
		}
	}
	for _, key := range []tea.KeyPressMsg{press(tea.KeyUp), press('k')} {
		before := m.sidebarScroll
		m = sendKey(t, m, key)
		if !m.sidebarOverlaid() || m.sidebarScroll >= before {
			t.Fatalf("key %q should scroll sidebar up while keeping overlay open (before=%d after=%d overlaid=%v)", key.String(), before, m.sidebarScroll, m.sidebarOverlaid())
		}
	}
	m = sendKey(t, m, press(tea.KeyEnd))
	if !m.sidebarOverlaid() || m.sidebarScroll != m.sidebarMaxScroll() {
		t.Fatalf("end should jump to max scroll %d, got %d", m.sidebarMaxScroll(), m.sidebarScroll)
	}
	m = sendKey(t, m, press(tea.KeyHome))
	if !m.sidebarOverlaid() || m.sidebarScroll != 0 {
		t.Fatalf("home should jump to top, got %d", m.sidebarScroll)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	if m.sidebarOverlaid() {
		t.Fatal("esc should close sidebar overlay")
	}
	m = leader(t, m, 'b')
	next, _ := m.Update(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft})
	m = next.(Model)
	if m.sidebarOverlaid() {
		t.Fatal("clicking outside sidebar overlay should close it")
	}

	m.handleResize(140, 14)
	if !m.sidebarVisible() || m.sidebarOverlaid() {
		t.Fatalf("expected docked sidebar at width 140: visible=%v overlaid=%v", m.sidebarVisible(), m.sidebarOverlaid())
	}
	m = sendKey(t, m, press('j', tea.ModAlt))
	if m.sidebarScroll == 0 {
		t.Fatal("alt+j should scroll docked sidebar down")
	}
	scrolled := m.sidebarScroll
	m = sendKey(t, m, press('k', tea.ModAlt))
	if m.sidebarScroll >= scrolled {
		t.Fatalf("alt+k should scroll docked sidebar up (before=%d after=%d)", scrolled, m.sidebarScroll)
	}
}

func TestSidebarOverflowScrollbarAndWidthClamping(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	var files []checkpoint.FileDiffStat
	for i := range 20 {
		files = append(files, checkpoint.FileDiffStat{
			Path:       fmt.Sprintf("internal/extremely/nested/directory/structure/component_%02d.go", i),
			Insertions: 12345,
			Deletions:  67890,
		})
	}
	m := bootModel(t, fb, 20, 14)
	defer m.Close()
	m.version = "v9.99.999-long-prerelease-build"
	m.modified.files = files
	m = leader(t, m, 'b')
	if !m.sidebarVisible() {
		t.Fatal("expected sidebar visible")
	}

	view := m.sidebarView()
	plainView := ansi.Strip(view)
	if !strings.Contains(plainView, "┃") && !strings.Contains(plainView, "│") {
		t.Fatalf("expected overflow scrollbar cue in sidebarView:\n%s", plainView)
	}
	for i, line := range strings.Split(view, "\n") {
		if w := ansi.StringWidth(line); w > m.sidebarRect.w {
			t.Errorf("sidebarView line %d exceeds sidebarRect.w=%d (got %d): %q", i, m.sidebarRect.w, w, ansi.Strip(line))
		}
	}
	contentW := m.sidebarContentWidth()
	for i, line := range m.filesSection(contentW).lines {
		if w := ansi.StringWidth(line); w > contentW {
			t.Errorf("filesSection line %d exceeds width=%d (got %d): %q", i, contentW, w, ansi.Strip(line))
		}
	}
	for i, line := range m.sidebarFooter(contentW) {
		if w := ansi.StringWidth(line); w > contentW {
			t.Errorf("sidebarFooter line %d exceeds width=%d (got %d): %q", i, contentW, w, ansi.Strip(line))
		}
	}
}

func TestKeyboardSingleBlockTogglePreservesComposerTyping(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	runID := domain.RunID("run_1")
	fb.threads["thr_1"].Subagents = nil
	fb.threads["thr_1"].TurnItems = []domain.TurnItem{
		{ID: "th1", RunID: &runID, Type: domain.TurnItemReasoning, Text: "Plan summary\nreasoning secret", Status: domain.TurnItemStatusCompleted},
		{ID: "t1", RunID: &runID, Type: domain.TurnItemWebSearch, Pattern: "xocode", Output: "search result payload", Status: domain.TurnItemStatusCompleted},
	}
	m := bootModel(t, fb, 100, 24)
	defer m.Close()

	assertScreen(t, m, []string{"+ Thought: Plan summary", "+ ◈ Web search"}, []string{"reasoning secret", "search result payload"})

	m = sendKey(t, m, press('o', tea.ModAlt))
	assertScreen(t, m, []string{"- ◈ Web search", "search result payload", "+ Thought: Plan summary"}, []string{"reasoning secret"})

	m = sendKey(t, m, press('[', tea.ModAlt))
	m = leader(t, m, 'o')
	assertScreen(t, m, []string{"- ◈ Web search", "search result payload", "- Thought: Plan summary", "reasoning secret"}, nil)

	m = typeText(t, m, "still typing")
	if m.composer.Value() != "still typing" {
		t.Fatalf("expected printable input to stay in composer, got %q", m.composer.Value())
	}
}

func TestDirectThreadCyclingRecentAndNavigationHistory(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	t3 := *fb.threads["thr_2"]
	t3.Thread.ID = "thr_3"
	t3.Thread.Title = "Audit retry backoff"
	t3.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_3"}
	t3.Thread.UpdatedAt = fb.threads["thr_2"].UpdatedAt.Add(-time.Minute)
	t3.UpdatedAt = t3.Thread.UpdatedAt
	fb.threads["thr_3"] = &t3

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected initial thread thr_1, got %q", m.ActiveThreadID())
	}

	m = sendKey(t, m, press('.', tea.ModAlt))
	if len(m.dialogs) != 0 || m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected alt+. to switch directly to thr_2, got active=%q dialogs=%d", m.ActiveThreadID(), len(m.dialogs))
	}

	m = sendKey(t, m, press(tea.KeyTab, tea.ModCtrl))
	if len(m.dialogs) != 0 || m.ActiveThreadID() != "thr_3" {
		t.Fatalf("expected ctrl+tab to switch directly to thr_3, got active=%q dialogs=%d", m.ActiveThreadID(), len(m.dialogs))
	}

	m = sendKey(t, m, press(',', tea.ModAlt))
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected alt+, to switch back to thr_2, got %q", m.ActiveThreadID())
	}

	m = sendKey(t, m, press('r', tea.ModAlt))
	if m.ActiveThreadID() != "thr_3" {
		t.Fatalf("expected alt+r to toggle to most recently visited thread thr_3, got %q", m.ActiveThreadID())
	}
	m = sendKey(t, m, press('r', tea.ModAlt))
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected second alt+r to bounce back to thr_2, got %q", m.ActiveThreadID())
	}

	m = sendKey(t, m, press('-', tea.ModAlt))
	if m.ActiveThreadID() != "thr_3" {
		t.Fatalf("expected alt+- to navigate back to thr_3, got %q", m.ActiveThreadID())
	}
	m = sendKey(t, m, press('=', tea.ModAlt))
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected alt+= to navigate forward to thr_2, got %q", m.ActiveThreadID())
	}

	m = leader(t, m, 'n')
	if !m.IsDraftMode() {
		t.Fatal("expected draft mode after ctrl+x n")
	}
	m = sendKey(t, m, press('-', tea.ModAlt))
	if m.IsDraftMode() || m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected alt+- from draft mode to return to thr_2, got draft=%v active=%q", m.IsDraftMode(), m.ActiveThreadID())
	}

	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadDeleted, ThreadID: "thr_3"}})
	m = sendKey(t, m, press('-', tea.ModAlt))
	if m.ActiveThreadID() == "thr_3" {
		t.Fatal("expected deleted thread thr_3 to be pruned from navigation history")
	}
}

func TestWaitingThreadDirectJumpAndStatusHint(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{{
		ID:       "req_2",
		ThreadID: "thr_2",
		Kind:     domain.RequestKindCommand,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Approve command?",
	}}
	t3 := *fb.threads["thr_2"]
	t3.Thread.ID = "thr_3"
	t3.Thread.Title = "Clarify migration plan"
	t3.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_3"}
	t3.Thread.UpdatedAt = now.Add(-30 * time.Second)
	t3.UpdatedAt = t3.Thread.UpdatedAt
	t3.RuntimeRequests = []domain.RuntimeRequest{{
		ID:       "req_3",
		ThreadID: "thr_3",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Choose rollout target",
	}}
	fb.threads["thr_3"] = &t3

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	assertScreen(t, m, []string{"2 waiting alt+w"}, []string{"waiting ctrl+x l"})

	m = sendKey(t, m, press('w', tea.ModAlt))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected waiting-thread jump without opening dialog, got %d dialogs", len(m.dialogs))
	}
	firstWaiting := m.ActiveThreadID()
	if firstWaiting != "thr_2" && firstWaiting != "thr_3" {
		t.Fatalf("expected jump to a waiting thread, got %q", firstWaiting)
	}
	assertScreen(t, m, []string{"1 waiting alt+w"}, nil)

	m = leader(t, m, 'w')
	secondWaiting := m.ActiveThreadID()
	if secondWaiting == firstWaiting || (secondWaiting != "thr_2" && secondWaiting != "thr_3") {
		t.Fatalf("expected ctrl+x w to cycle to the other waiting thread, got %q (first %q)", secondWaiting, firstWaiting)
	}
}

func TestBackgroundDraftSubmitAndSendAndNext(t *testing.T) {
	t.Parallel()
	historyPath := filepath.Join(t.TempDir(), config.HistoryFileName)
	fb := newFakeBackend()
	fb.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{{
		ID:       "req_wait",
		ThreadID: "thr_2",
		Kind:     domain.RequestKindCommand,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Approve test run?",
	}}

	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithHistoryPath(historyPath))
	defer m.Close()

	m = leader(t, m, 'n')
	if !m.IsDraftMode() {
		t.Fatal("expected draft mode")
	}

	m = typeText(t, m, "First background task")
	m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
	if !m.IsDraftMode() {
		t.Fatalf("expected ctrl+enter in draft mode to stay in draft mode, active=%q", m.ActiveThreadID())
	}
	if !m.composer.Empty() {
		t.Fatalf("expected fresh empty composer after background submit, got %q", m.composer.Value())
	}
	assertScreen(t, m, []string{"Started in background:"}, nil)

	m = typeText(t, m, "Second background task")
	m = sendKey(t, m, press('n', tea.ModAlt))
	if !m.IsDraftMode() {
		t.Fatalf("expected alt+n in draft mode to stay in draft mode, active=%q", m.ActiveThreadID())
	}
	if len(fb.createdInputs) != 2 {
		t.Fatalf("expected 2 background threads created, got %d", len(fb.createdInputs))
	}
	if fb.createdInputs[0].InitialMessage != "First background task" || fb.createdInputs[1].InitialMessage != "Second background task" {
		t.Fatalf("unexpected background thread inputs: %+v", fb.createdInputs)
	}

	m = sendKey(t, m, press('-', tea.ModAlt))
	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected alt+- from draft mode to return to thr_1, got %q", m.ActiveThreadID())
	}

	m = typeText(t, m, "Follow up and move on")
	m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].ThreadID != "thr_1" || fb.sentMessages[0].Text != "Follow up and move on" {
		t.Fatalf("expected message sent to thr_1, got %+v", fb.sentMessages)
	}
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected send-and-next to switch to waiting thread thr_2, got %q", m.ActiveThreadID())
	}

	entries, err := newHistoryStore(historyPath, promptHistoryLimit).Load()
	if err != nil {
		t.Fatalf("load persisted history: %v", err)
	}
	gotTexts := make([]string, len(entries))
	for i, entry := range entries {
		gotTexts[i] = entry.Text
	}
	wantTexts := []string{"First background task", "Second background task", "Follow up and move on"}
	if !slices.Equal(gotTexts, wantTexts) {
		t.Fatalf("persisted background history = %v, want %v", gotTexts, wantTexts)
	}
	if entries[2].ThreadID != "thr_1" {
		t.Fatalf("expected send-and-next history entry thread ID thr_1, got %q", entries[2].ThreadID)
	}
}

func TestWorkingTriageBucketSeparatesBusyFromActionableThreads(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.threads["thr_2"].Runs = []domain.Run{{ID: "run_busy", ThreadID: "thr_2", Ordinal: 1, Status: domain.RunStatusRunning}}
	waiting := *fb.threads["thr_1"]
	waiting.Thread.ID = "thr_wait"
	waiting.Thread.Title = "Needs approval now"
	waiting.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_wait"}
	waiting.Thread.UpdatedAt = now.Add(-5 * time.Minute)
	waiting.UpdatedAt = waiting.Thread.UpdatedAt
	waiting.Runs = []domain.Run{{ID: "run_wait", ThreadID: "thr_wait", Ordinal: 1, Status: domain.RunStatusRunning}}
	waiting.RuntimeRequests = []domain.RuntimeRequest{{
		ID:       "req_1",
		ThreadID: "thr_wait",
		Kind:     domain.RequestKindCommand,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Approve command?",
	}}
	fb.threads["thr_wait"] = &waiting

	settledAt := now.Add(-time.Hour)
	settled := *fb.threads["thr_1"]
	settled.Thread.ID = "thr_settled"
	settled.Thread.Title = "Done cleanup"
	settled.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_settled"}
	settled.Thread.SettledAt = &settledAt
	settled.Thread.UpdatedAt = settledAt
	settled.UpdatedAt = settledAt
	settled.Runs = nil
	fb.threads["thr_settled"] = &settled

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	line := func(label string) int {
		return slices.IndexFunc(strings.Split(screen(m), "\n"), func(row string) bool { return strings.Contains(row, label) })
	}

	m = leader(t, m, 'l')
	activeHeader := line("Active")
	waitRow := line("Needs approval now")
	workingToggle := line("Working (1)")
	settledHeader := line("Settled")
	if activeHeader < 0 || waitRow <= activeHeader || workingToggle <= waitRow || settledHeader <= workingToggle {
		t.Fatalf("expected Active -> waiting thread -> Working (1) -> Settled:\n%s", screen(m))
	}
	if line("Fix SQLite WAL lock") >= 0 {
		t.Fatalf("expected running thread collapsed under Working (1) by default:\n%s", screen(m))
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) == 0 {
		t.Fatal("expected toggling Working bucket to keep the threads dialog open")
	}
	if busyRow := line("Fix SQLite WAL lock"); busyRow <= workingToggle || busyRow >= line("Settled") {
		t.Fatalf("expected running thread expanded under Working above Settled:\n%s", screen(m))
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	if line("Fix SQLite WAL lock") >= 0 {
		t.Fatalf("expected second Enter on Working (1) to collapse running thread again:\n%s", screen(m))
	}

	m = typeText(t, m, "SQLite")
	if line("Fix SQLite WAL lock") < 0 {
		t.Fatalf("expected search to still find collapsed working thread:\n%s", screen(m))
	}
}

func TestSendAndNextAdvancesIdleThreadsAndIncludesPinned(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	t3 := *fb.threads["thr_2"]
	t3.Thread.ID = "thr_3"
	t3.Thread.Title = "Audit retry backoff"
	t3.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_3"}
	t3.Thread.UpdatedAt = fb.threads["thr_2"].UpdatedAt.Add(-time.Minute)
	t3.UpdatedAt = t3.Thread.UpdatedAt
	fb.threads["thr_3"] = &t3

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	var visited []domain.ThreadID
	for _, prompt := range []string{"step 1", "step 2", "step 3"} {
		m = typeText(t, m, prompt)
		m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
		visited = append(visited, m.ActiveThreadID())
	}
	wantCycle := []domain.ThreadID{"thr_2", "thr_3", "thr_1"}
	if !slices.Equal(visited, wantCycle) {
		t.Fatalf("expected send-and-next to advance across idle threads %v, got %v", wantCycle, visited)
	}

	pinnedAt := time.Now().UTC()
	pinnedUnread := *fb.threads["thr_2"]
	pinnedUnread.Thread.ID = "thr_pin"
	pinnedUnread.Thread.Title = "Pinned review"
	pinnedUnread.Thread.Lineage = domain.ThreadLineage{RootThreadID: "thr_pin"}
	pinnedUnread.Thread.PinnedAt = &pinnedAt
	pinnedUnread.Thread.LastReadAt = nil
	pinnedUnread.Thread.ExplicitUnread = true
	pinnedUnread.Thread.UpdatedAt = pinnedAt.Add(-2 * time.Minute)
	pinnedUnread.UpdatedAt = pinnedUnread.Thread.UpdatedAt
	fb.threads["thr_pin"] = &pinnedUnread
	m.upsertThread(domain.BuildThreadShell(pinnedUnread), true)

	m = typeText(t, m, "jump to pinned unread")
	m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
	if m.ActiveThreadID() != "thr_pin" {
		t.Fatalf("expected send-and-next to prioritize pinned unread thread thr_pin, got %q", m.ActiveThreadID())
	}

	pinnedWorking := pinnedUnread
	pinnedWorking.Thread.ExplicitUnread = false
	pinnedWorking.Runs = []domain.Run{{ID: "run_pin_busy", ThreadID: "thr_pin", Ordinal: 1, Status: domain.RunStatusRunning}}
	fb.threads["thr_pin"] = &pinnedWorking
	m.upsertThread(domain.BuildThreadShell(pinnedWorking), false)
	m, _ = m.selectThread("thr_2")

	m = typeText(t, m, "skip pinned working")
	m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
	if m.ActiveThreadID() != "thr_3" {
		t.Fatalf("expected send-and-next to skip pinned working thread thr_pin and pick idle thr_3, got %q", m.ActiveThreadID())
	}
}

func TestUnreadOlderThreadGroupsUnderActiveWithoutReorderingDayHeaders(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	oldTime := now.AddDate(0, 0, -3)
	fb.threads["thr_1"].Thread.UpdatedAt = now
	fb.threads["thr_1"].UpdatedAt = now
	fb.threads["thr_2"].Thread.Title = "Three days old unread"
	fb.threads["thr_2"].Thread.UpdatedAt = oldTime
	fb.threads["thr_2"].UpdatedAt = oldTime
	fb.threads["thr_2"].Thread.ExplicitUnread = true
	fb.threads["thr_2"].Runs = nil

	m := bootModel(t, fb, 140, 40)
	defer m.Close()
	m.now = func() time.Time { return now }

	line := func(label string) int {
		return slices.IndexFunc(strings.Split(screen(m), "\n"), func(row string) bool { return strings.Contains(row, label) })
	}

	m = leader(t, m, 'l')
	activeHeader := line("Active")
	oldUnreadRow := line("Three days old unread")
	todayRow := line("▪ Implement TUI")
	if activeHeader < 0 || oldUnreadRow <= activeHeader || todayRow <= oldUnreadRow {
		t.Fatalf("expected Active -> older unread thread -> today's read thread:\n%s", screen(m))
	}
	if line("Today") >= 0 || line(oldTime.Local().Format("Mon Jan 2 2006")) >= 0 {
		t.Fatalf("expected unread triage list not to pull older day header above Today:\n%s", screen(m))
	}
}

func TestRapidBackgroundDraftSubmitsIsolateOriginsAndPromptDisablesBackground(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{{
		ID:       "req_bg_guard",
		ThreadID: "thr_2",
		Kind:     domain.RequestKindCommand,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Approve command?",
	}}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = leader(t, m, 'n')
	firstPlaceholder := m.placeholder()
	m = typeText(t, m, "First failing background draft")
	var cmd1 tea.Cmd
	nextModel, cmd1 := m.Update(press(tea.KeyEnter, tea.ModCtrl))
	m = nextModel.(Model)
	secondPlaceholder := m.placeholder()
	if secondPlaceholder == firstPlaceholder {
		t.Fatalf("expected background draft submit to rotate placeholder from %q", firstPlaceholder)
	}

	m = typeText(t, m, "Second background draft")
	nextModel, cmd2 := m.Update(press(tea.KeyEnter, tea.ModCtrl))
	m = nextModel.(Model)
	if m.placeholder() == secondPlaceholder {
		t.Fatalf("expected second background draft submit to rotate placeholder from %q", secondPlaceholder)
	}

	msg1 := cmd1().(threadCreatedMsg)
	msg2 := cmd2().(threadCreatedMsg)
	if msg1.origin == msg2.origin {
		t.Fatalf("expected rapid background draft submits to use distinct origins, both got %+v", msg1.origin)
	}

	msg1.err = errors.New("backend boom")
	m = drainMsg(t, m, msg1)
	if !m.composer.Empty() {
		t.Fatalf("expected stale first background failure not to clobber later draft composer, got %q", m.composer.Value())
	}

	msg2.err = errors.New("second boom")
	m = drainMsg(t, m, msg2)
	if m.composer.Value() != "Second background draft" {
		t.Fatalf("expected latest background failure to recover draft into composer, got %q", m.composer.Value())
	}

	m = sendKey(t, m, press('w', tea.ModAlt))
	if m.prompt == nil {
		t.Fatal("expected active permission dock prompt on waiting thread thr_2")
	}
	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "Send in background")
	assertScreen(t, m, nil, []string{"Send in background or advance to next thread"})
}

func TestConfigurableKeybindingsLeaderAndStartupWarning(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.tuiConfig = config.TUIConfig{
		LeaderKey: "ctrl+a",
		Keybindings: []config.KeybindingRule{
			{Key: "ctrl+p", Command: "commands.open", Unbind: true},
			{Key: "ctrl+k", Command: "commands.open"},
			{Command: "app.interrupt", Unbind: true},
			{Key: "alt+z", Command: "unknown.command"},
		},
	}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "unknown.command") {
		t.Fatalf("expected startup warning toast for invalid command, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	assertScreen(t, m, []string{"ctrl+k commands"}, []string{"ctrl+p commands"})

	m = sendKey(t, m, press('p', tea.ModCtrl))
	if len(m.dialogs) != 0 {
		t.Fatalf("unbound ctrl+p should not open command palette")
	}

	m = sendKey(t, m, press('k', tea.ModCtrl))
	assertScreen(t, m, []string{"Commands"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('x', tea.ModCtrl))
	if m.chord == chordLeader {
		t.Fatalf("old leader ctrl+x should not arm leader chord when leader_key is ctrl+a")
	}

	m = sendKey(t, m, press('a', tea.ModCtrl))
	if m.chord != chordLeader {
		t.Fatalf("custom leader ctrl+a should arm leader chord")
	}
	assertScreen(t, m, []string{"ctrl+a"}, nil)
	m = sendKey(t, m, press('n'))
	if !m.draftMode {
		t.Fatalf("expected ctrl+a n to start a new draft thread")
	}

	m = typeText(t, m, "draft to clear")
	m = sendKey(t, m, press('c', tea.ModCtrl))
	if !m.composer.Empty() {
		t.Fatalf("expected ctrl+c fallback to clear draft even when app.interrupt is unbound")
	}
}

func TestConfigurableSendShortcutCtrlEnter(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.tuiConfig = config.TUIConfig{
		SendShortcut: config.SendShortcutCtrlEnter,
	}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "line one")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 0 {
		t.Fatalf("plain enter must not send when send_shortcut is ctrl+enter, got %+v", fb.sentMessages)
	}
	m = typeText(t, m, "line two")
	if got := m.composer.Value(); got != "line one\nline two" {
		t.Fatalf("composer value = %q, want multiline draft", got)
	}

	m = sendKey(t, m, press(tea.KeyEnter, tea.ModCtrl))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "line one\nline two" {
		t.Fatalf("expected ctrl+enter to send multiline message, got %+v", fb.sentMessages)
	}

	m = sendKey(t, m, press(tea.KeyUp))
	if got := m.composer.Value(); got != "line one\nline two" {
		t.Fatalf("expected prompt history recall after ctrl+enter send, got %q", got)
	}
	m = m.withComposer(m.composer.Reset())

	helpText := strings.Join(m.helpBody(120), "\n")
	if !strings.Contains(helpText, "alt+n") || strings.Contains(helpText, "ctrl+enter, alt+n") {
		t.Fatalf("expected /help to advertise alt+n without ctrl+enter for background submit:\n%s", helpText)
	}

	m = typeText(t, m, "/help")
	m = sendKey(t, m, press('n', tea.ModAlt))
	if len(m.dialogs) == 0 || m.composer.Value() != "" {
		t.Fatalf("expected alt+n on slash command to execute /help instead of inserting newline, dialogs=%d composer=%q", len(m.dialogs), m.composer.Value())
	}
}

func TestDirectDiffOpenKeybindingFiresAndPreservesBuiltInDiffNavigation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.tuiConfig = config.TUIConfig{
		Keybindings: []config.KeybindingRule{
			{Key: "d", Command: "status.open", When: "diffOpen"},
		},
	}
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = sendKey(t, m, typed('d'))
	if len(m.dialogs) != 0 {
		t.Fatalf("when=diffOpen binding must not fire while diff is closed")
	}
	if m.composer.Value() != "d" {
		t.Fatalf("composer value = %q, want %q", m.composer.Value(), "d")
	}
	m = m.withComposer(m.composer.Reset())

	m = leader(t, m, 'd')
	if m.diff == nil {
		t.Fatalf("expected diff screen to open")
	}

	m = sendKey(t, m, typed('v'))
	if !m.diff.view.Selecting() {
		t.Fatalf("built-in diff selection key 'v' must still work")
	}
	m = sendKey(t, m, typed('j'))
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff == nil || m.diff.view.Selecting() {
		t.Fatalf("expected esc to clear diff selection while keeping diff open")
	}

	m = sendKey(t, m, typed('/'))
	if !m.diff.searching {
		t.Fatalf("built-in diff search key '/' must still work")
	}
	m = sendKey(t, m, typed('d'))
	if len(m.dialogs) != 0 || m.diff.searchInput.Value() != "d" {
		t.Fatalf("expected 'd' during diff search to type into search input, dialogs=%d value=%q", len(m.dialogs), m.diff.searchInput.Value())
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, typed('d'))
	assertScreen(t, m, []string{"Status"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press(tea.KeyEscape))
	if m.diff != nil {
		t.Fatalf("expected esc to close diff screen")
	}
}

func TestDynamicKeybindingHintsInHomeDraftHelpAndLeaderCollision(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.projects = nil
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
	fb.tuiConfig = config.TUIConfig{
		LeaderKey: "ctrl+p",
		Keybindings: []config.KeybindingRule{
			{Key: "ctrl+o", Command: "open.open", Unbind: true},
			{Key: "alt+o", Command: "open.open"},
			{Command: "shell.open", Unbind: true},
			{Key: "ctrl+y", Command: "shell.open"},
			{Command: "composer.editor", Unbind: true},
		},
	}
	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = runCmd(t, next.(Model), m.Init())

	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "commands.open") {
		t.Fatalf("expected leader collision warning toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	assertScreen(t, m, []string{"/project add or alt+o"}, []string{"ctrl+o", "ctrl+p commands"})

	m = typeText(t, m, "hello without project")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(m.toastText, "alt+o") || strings.Contains(m.toastText, "ctrl+o") {
		t.Fatalf("expected draft no-project toast to use rebound open.open key alt+o, got %q", m.toastText)
	}

	helpText := ansi.Strip(strings.Join(m.helpBody(100), "\n"))
	if !strings.Contains(helpText, "ctrl+y") || !strings.Contains(helpText, "Open workspace shell  /shell") {
		t.Fatalf("expected /help to show rebound shell.open key ctrl+y:\n%s", helpText)
	}
	if strings.Contains(helpText, "ctrl+p t") || strings.Contains(helpText, "ctrl+x t") || strings.Contains(helpText, "alt+e, /editor") || strings.Contains(helpText, "ctrl+p v") {
		t.Fatalf("expected /help not to show stale static shell/editor shortcuts:\n%s", helpText)
	}
	if !strings.Contains(helpText, "/editor") {
		t.Fatalf("expected /help to retain /editor when unbound:\n%s", helpText)
	}
}

func TestDynamicWaitingIndicatorHint(t *testing.T) {
	t.Parallel()
	newWaitingBackend := func(rules []config.KeybindingRule) *fakeBackend {
		fb := newFakeBackend()
		fb.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{{
			ID:       "req_wait",
			ThreadID: "thr_2",
			Kind:     domain.RequestKindCommand,
			Status:   domain.RuntimeRequestPending,
			Prompt:   "Approve command?",
		}}
		fb.tuiConfig = config.TUIConfig{Keybindings: rules}
		return fb
	}

	rebound := bootModel(t, newWaitingBackend([]config.KeybindingRule{
		{Key: "alt+q", Command: "thread.waiting"},
	}), 120, 36)
	defer rebound.Close()
	assertScreen(t, rebound, []string{"1 waiting alt+q"}, []string{"1 waiting alt+w"})

	unbound := bootModel(t, newWaitingBackend([]config.KeybindingRule{
		{Command: "thread.waiting", Unbind: true},
	}), 120, 36)
	defer unbound.Close()
	assertScreen(t, unbound, []string{"1 waiting ctrl+x l"}, []string{"1 waiting alt+w"})
}

func TestPullRequestStackActionsAndFormatting(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	pr := forge.PullRequestReadResult{
		PullRequestIdentity: forge.PullRequestIdentity{Number: 12, URL: "https://example.org/o/r/pull/12"},
		Title:               "Stacked PR",
		State:               domain.PullRequestStateOpen,
		HeadBranch:          "feat-2",
		BaseBranch:          "feat-1",
		HeadSHA:             "abc123",
	}
	m, _ = m.prActions(forge.PRRequest{Target: m.target()}, pr, nil)
	m = typeText(t, m, "stack")
	assertScreen(t, m, []string{"merge stack", "rebase stack"}, nil)

	m, _ = m.editPR(forge.PRRequest{Action: "rebase-stack", PR: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	assertScreen(t, m, []string{"rebase-stack", "detached worktree", "--force-with-lease"}, nil)

	formatted := formatPRResult(forge.PRRequest{Action: "merge-stack", PR: pr.URL}, forge.PRResult{
		URL:     pr.URL,
		Outcome: "partial",
		StackSteps: []forge.StackStep{
			{Number: 11, HeadBranch: "feat-1", BaseBranch: "main", Status: forge.StackStepCompleted, Detail: "merged"},
			{Number: 12, HeadBranch: "feat-2", BaseBranch: "main", Status: forge.StackStepFailed, Retargeted: "main", Detail: "checks failed"},
		},
	})
	for _, want := range []string{"Stack steps", "#11 (feat-1 -> main): completed - merged", "#12 (feat-2 -> main): failed [retargeted to main] - checks failed"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatPRResult missing %q:\n%s", want, formatted)
		}
	}
	if strings.Contains(formatted, "—") {
		t.Fatalf("formatPRResult should not contain em-dash:\n%s", formatted)
	}

	fb.prFn = func(in forge.PRRequest) (forge.PRResult, error) {
		return forge.PRResult{
			URL:     in.PR,
			Outcome: "partial",
			StackSteps: []forge.StackStep{
				{Number: 11, HeadBranch: "feat-1", BaseBranch: "main", Status: forge.StackStepCompleted, Detail: "merged"},
				{Number: 12, HeadBranch: "feat-2", BaseBranch: "main", Status: forge.StackStepFailed, Detail: "checks failed"},
			},
		}, errors.New("merge blocked")
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stack steps", "Error: merge blocked"}, nil)
	if m.toastLevel != toastError || m.toastText != "merge blocked" {
		t.Fatalf("expected partial stack failure to set error toast, got (%v, %q)", m.toastLevel, m.toastText)
	}
	if !slices.ContainsFunc(m.errorLog, func(e errorLogEntry) bool { return strings.Contains(e.message, "merge blocked") }) {
		t.Fatalf("expected partial stack failure to record error log entry, got %+v", m.errorLog)
	}
}

func TestQuestionDockAttachments(t *testing.T) {
	t.Parallel()

	samplePNG := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x60, 0x60, 0x60, 0x60,
		0x00, 0x00, 0x00, 0x05, 0x00, 0x01, 0xa5, 0xf6,
		0x45, 0x40, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45,
		0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}

	t.Run("paste file path, /attach, clipboard image, draft preservation, and attachment-only submit", func(t *testing.T) {
		t.Parallel()
		extDir := t.TempDir()
		pastedFile := filepath.Join(extDir, "trace.log")
		attachedFile := filepath.Join(extDir, "spec.md")
		emptyFile := filepath.Join(extDir, "empty.txt")
		if err := os.WriteFile(pastedFile, []byte("trace"), 0o600); err != nil {
			t.Fatalf("write pasted file: %v", err)
		}
		if err := os.WriteFile(attachedFile, []byte("# spec"), 0o600); err != nil {
			t.Fatalf("write attached file: %v", err)
		}
		if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
			t.Fatalf("write empty file: %v", err)
		}

		fb := newFakeBackend()
		reqID := domain.RuntimeRequestID("req_q_att")
		fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{{
			ID:       reqID,
			ThreadID: "thr_1",
			Kind:     domain.RequestKindUserInput,
			Status:   domain.RuntimeRequestPending,
			Questions: []domain.UserInputQuestion{
				{ID: "q1", Header: "Logs", Question: "Share logs?", AllowCustomAnswer: true, Required: true},
				{ID: "q2", Header: "Screenshot", Question: "Share screenshot?", AllowCustomAnswer: true, Required: true},
			},
		}}
		m := bootWithOptions(t, fb, 120, 36,
			WithInitialThread("thr_1"),
			WithClipboardImageReader(fakeClipboardReader{data: samplePNG}),
		)
		defer m.Close()
		m.promptShownAt = m.now().Add(-time.Second)

		m = typeText(t, m, "see logs")
		nextAny, _ := m.Update(tea.PasteMsg{Content: pastedFile})
		m = nextAny.(Model)
		assertScreen(t, m, []string{"Attached: trace.log"}, nil)

		nextAny, _ = m.Update(tea.PasteMsg{Content: emptyFile})
		m = nextAny.(Model)
		assertScreen(t, m, []string{"empty.txt is empty"}, nil)

		m = sendKey(t, m, press(tea.KeyTab))
		m = typeText(t, m, "/attach "+attachedFile)
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Attached: spec.md"}, nil)

		m = sendKey(t, m, press('v', tea.ModCtrl))
		assertScreen(t, m, []string{"Attached: spec.md, clipboard-1.png"}, nil)

		m = sendKey(t, m, press(tea.KeyBackspace))
		assertScreen(t, m, []string{"Attached: spec.md"}, []string{"clipboard-1.png"})

		m = sendKey(t, m, press('v', tea.ModAlt))
		assertScreen(t, m, []string{"Attached: spec.md, clipboard-2.png"}, nil)

		m = sendKey(t, m, press(tea.KeyTab))
		assertScreen(t, m, []string{
			"Review your answers",
			"see logs [Attached: trace.log]",
			"[Attached: spec.md, clipboard-2.png]",
		}, nil)

		m = m.leaveThread()
		m, _ = m.syncPrompt()
		m.promptShownAt = m.now().Add(-time.Second)
		assertScreen(t, m, []string{
			"Review your answers",
			"see logs [Attached: trace.log]",
			"[Attached: spec.md, clipboard-2.png]",
		}, nil)
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.requestResponseInputs) != 1 {
			t.Fatalf("expected 1 submitted question response, got %+v", fb.requestResponseInputs)
		}
		got := fb.requestResponseInputs[0]
		if got.Answers["q1"] != "see logs" {
			t.Fatalf("q1 answer = %v, want %q", got.Answers["q1"], "see logs")
		}
		if _, hasQ2Text := got.Answers["q2"]; hasQ2Text {
			t.Fatalf("expected q2 to be attachment-only without text answer, got %+v", got.Answers)
		}
		if !slices.Equal(got.AnswerAttachmentPaths["q1"], []string{pastedFile}) {
			t.Fatalf("q1 attachments = %v, want [%s]", got.AnswerAttachmentPaths["q1"], pastedFile)
		}
		if len(got.AnswerAttachmentPaths["q2"]) != 2 || got.AnswerAttachmentPaths["q2"][0] != attachedFile || filepath.Base(got.AnswerAttachmentPaths["q2"][1]) != "clipboard-2.png" {
			t.Fatalf("q2 attachments = %v, want [%s, .../clipboard-2.png]", got.AnswerAttachmentPaths["q2"], attachedFile)
		}
	})

	t.Run("ctrl+v falls back when clipboard has no image and 100-file cap preserves typed text", func(t *testing.T) {
		t.Parallel()
		extDir := t.TempDir()
		sampleFile := filepath.Join(extDir, "item.txt")
		if err := os.WriteFile(sampleFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write sample file: %v", err)
		}

		fb := newFakeBackend()
		fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{{
			ID:       "req_q_cap",
			ThreadID: "thr_1",
			Kind:     domain.RequestKindUserInput,
			Status:   domain.RuntimeRequestPending,
			Questions: []domain.UserInputQuestion{
				{ID: "q1", Header: "Files", Question: "Attach files?", AllowCustomAnswer: true, Required: true},
			},
		}}
		m := bootWithOptions(t, fb, 120, 36,
			WithInitialThread("thr_1"),
			WithClipboardImageReader(fakeClipboardReader{err: ErrNoClipboardImage}),
		)
		defer m.Close()
		m.promptShownAt = m.now().Add(-time.Second)

		m = sendKey(t, m, press('v', tea.ModCtrl))
		if m.toastText != "" {
			t.Fatalf("expected no error toast on ctrl+v fallback in question dock, got %q", m.toastText)
		}

		m = typeText(t, m, "keep my text")
		for range domain.MaxAttachmentsPerMessage {
			nextAny, _ := m.Update(tea.PasteMsg{Content: sampleFile})
			m = nextAny.(Model)
		}
		nextAny, _ := m.Update(tea.PasteMsg{Content: sampleFile})
		m = nextAny.(Model)
		assertScreen(t, m, []string{"at most 100 attachments", "keep my text"}, nil)
	})

	t.Run("stale async clipboard image from question dock never leaks into composer or another question", func(t *testing.T) {
		t.Parallel()
		extractClipboardMsg := func(t *testing.T, cmd tea.Cmd) clipboardImageMsg {
			t.Helper()
			if cmd == nil {
				t.Fatal("expected async clipboard cmd")
			}
			msg := cmd()
			if clip, ok := msg.(clipboardImageMsg); ok {
				return clip
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					if sub == nil {
						continue
					}
					if clip, ok := sub().(clipboardImageMsg); ok {
						return clip
					}
				}
			}
			t.Fatalf("expected clipboardImageMsg, got %T", msg)
			return clipboardImageMsg{}
		}

		req1 := domain.RuntimeRequest{
			ID:       "req_q_stale_1",
			ThreadID: "thr_1",
			Kind:     domain.RequestKindUserInput,
			Status:   domain.RuntimeRequestPending,
			Questions: []domain.UserInputQuestion{
				{ID: "q1", Header: "Logs", Question: "Share logs?", AllowCustomAnswer: true, Required: true},
			},
		}
		req2 := domain.RuntimeRequest{
			ID:       "req_q_stale_2",
			ThreadID: "thr_1",
			Kind:     domain.RequestKindUserInput,
			Status:   domain.RuntimeRequestPending,
			Questions: []domain.UserInputQuestion{
				{ID: "q2", Header: "Other", Question: "Share other?", AllowCustomAnswer: true, Required: true},
			},
		}

		fb := newFakeBackend()
		fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{req1}
		m := bootWithOptions(t, fb, 120, 36,
			WithInitialThread("thr_1"),
			WithClipboardImageReader(fakeClipboardReader{data: samplePNG}),
		)
		defer m.Close()
		m.promptShownAt = m.now().Add(-time.Second)

		nextAny, cmd := m.Update(press('v', tea.ModCtrl))
		m = nextAny.(Model)
		clipMsg := extractClipboardMsg(t, cmd)
		if clipMsg.questionRequestID != req1.ID {
			t.Fatalf("clipboardImageMsg.questionRequestID = %q, want %q", clipMsg.questionRequestID, req1.ID)
		}

		m = sendKey(t, m, press(tea.KeyEscape))
		if m.prompt == nil || m.prompt.Editing() {
			t.Fatalf("expected question dock to leave editing mode, got prompt=%T editing=%v", m.prompt, m.prompt != nil && m.prompt.Editing())
		}
		nextAny, dropCmd := m.Update(clipMsg)
		m = nextAny.(Model)
		if dropCmd != nil {
			t.Fatal("expected stale clipboardImageMsg while not editing to return nil cmd")
		}
		if len(m.composer.Draft().Files()) != 0 {
			t.Fatalf("expected stale clipboard image not to attach to composer, got %v", m.composer.Draft().Files())
		}
		if m.toastText != "" {
			t.Fatalf("expected no toast when dropping stale clipboard image, got %q", m.toastText)
		}

		m.activeProj.RuntimeRequests = []domain.RuntimeRequest{req2}
		m, _ = m.syncPrompt()
		nextAny, dropCmd = m.Update(clipMsg)
		m = nextAny.(Model)
		if dropCmd != nil || m.toastText != "" || len(m.composer.Draft().Files()) != 0 {
			t.Fatalf("expected stale clipboard image for %s to be ignored when %s is active (cmd=%v toast=%q composerFiles=%v)", req1.ID, req2.ID, dropCmd != nil, m.toastText, m.composer.Draft().Files())
		}
		assertScreen(t, m, []string{"Share other?"}, []string{"Attached:"})

		m.activeProj.RuntimeRequests = nil
		m, _ = m.syncPrompt()
		if m.prompt != nil {
			t.Fatalf("expected prompt to clear, got %T", m.prompt)
		}
		nextAny, dropCmd = m.Update(clipMsg)
		m = nextAny.(Model)
		if dropCmd != nil || m.toastText != "" || len(m.composer.Draft().Files()) != 0 {
			t.Fatalf("expected stale clipboard image after prompt closed to be dropped cleanly (cmd=%v toast=%q composerFiles=%v)", dropCmd != nil, m.toastText, m.composer.Draft().Files())
		}

		fbFallback := newFakeBackend()
		fbFallback.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{req1}
		mFallback := bootWithOptions(t, fbFallback, 120, 36,
			WithInitialThread("thr_1"),
			WithClipboardImageReader(fakeClipboardReader{err: ErrNoClipboardImage}),
		)
		defer mFallback.Close()
		mFallback.promptShownAt = mFallback.now().Add(-time.Second)

		nextAny, cmd = mFallback.Update(press('v', tea.ModCtrl))
		mFallback = nextAny.(Model)
		fallbackMsg := extractClipboardMsg(t, cmd)
		if fallbackMsg.questionRequestID != req1.ID || fallbackMsg.fallback == nil {
			t.Fatalf("expected fallback clipboardImageMsg targeting %s, got %+v", req1.ID, fallbackMsg)
		}
		mFallback.activeProj.RuntimeRequests = nil
		mFallback, _ = mFallback.syncPrompt()
		nextAny, dropCmd = mFallback.Update(fallbackMsg)
		mFallback = nextAny.(Model)
		if dropCmd != nil {
			t.Fatal("expected stale question fallback key not to replay into composer")
		}
		if mFallback.toastText != "" || len(mFallback.composer.Draft().Files()) != 0 {
			t.Fatalf("expected stale fallback message to leave composer untouched (toast=%q files=%v)", mFallback.toastText, mFallback.composer.Draft().Files())
		}
	})
}

func TestSyncCommandsSkipsUnchangedAndUpdatesOnChange(t *testing.T) {
	fb := newFakeBackend()
	p := fb.threads["thr_1"]
	pt := &p.ProviderThreads[0]
	p.Thread.ActiveProviderThreadID = &pt.ID
	pt.ProviderInstanceID = p.Thread.ProviderInstanceID
	pt.UpdatedAt = time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	pt.Metadata = map[string]any{"availableCommands": []map[string]string{
		{"name": "pr", "description": "Inspect active pull request"},
	}}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	if allocs := testing.AllocsPerRun(50, func() {
		_ = m.activeProviderCommands()
	}); allocs != 0 {
		t.Fatalf("expected cached activeProviderCommands() to allocate 0 times, got %.1f", allocs)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		_ = m.syncCommands()
	}); allocs != 0 {
		t.Fatalf("expected unchanged syncCommands() to allocate 0 times, got %.1f", allocs)
	}

	m = showThread(t, fb, m, func(proj *domain.ThreadProjection) {
		proj.ProviderThreads[0].UpdatedAt = pt.UpdatedAt.Add(time.Minute)
		proj.ProviderThreads[0].Metadata = map[string]any{"availableCommands": []map[string]string{
			{"name": "pr", "description": "Inspect active pull request"},
			{"name": "deploy", "description": "Deploy active branch"},
		}}
	})
	m = typeText(t, m, "/depl")
	assertScreen(t, m, []string{"/deploy", "Deploy active branch"}, nil)
	m = m.withComposer(m.composer.Reset())

	m = showThread(t, fb, m, func(proj *domain.ThreadProjection) {
		proj.ProviderThreads[0].Metadata = map[string]any{"availableCommands": []map[string]string{
			{"name": "pr", "description": "Inspect active pull request"},
			{"name": "deploy", "description": "Deploy active branch"},
			{"name": "review", "description": "Review current diff"},
		}}
	})
	m = typeText(t, m, "/revi")
	assertScreen(t, m, []string{"/review", "Review current diff"}, nil)
	m = m.withComposer(m.composer.Reset())

	m = showThread(t, fb, m, func(proj *domain.ThreadProjection) {
		runLive := domain.RunID("run_live")
		proj.Runs = append(proj.Runs,
			domain.Run{ID: runLive, ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
			domain.Run{ID: "run_queued", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q"},
		)
		proj.Subagents = append(proj.Subagents, domain.Subagent{
			ID:     "sub_1",
			RunID:  &runLive,
			Title:  "Researcher",
			Status: domain.SubagentStatusRunning,
		})
	})
	m = typeText(t, m, "/queu")
	assertScreen(t, m, []string{"/queued", "Manage queued prompts"}, nil)
	if allocs := testing.AllocsPerRun(50, func() {
		_ = m.syncCommands()
	}); allocs != 0 {
		t.Fatalf("expected unchanged syncCommands() with queued runs and subagents to allocate 0 times, got %.1f", allocs)
	}

	m = m.withComposer(m.composer.Reset())
	m, _ = m.openHelp()
	assertScreen(t, m, []string{"ctrl+x"}, nil)
	customReg, warnings := keymap.NewRegistry(keymap.Options{LeaderKey: "ctrl+b"})
	if len(warnings) != 0 {
		t.Fatalf("unexpected keymap warnings: %v", warnings)
	}
	m.keys = customReg
	nextHelp, _ := m.Update(tea.FocusMsg{})
	m = nextHelp.(Model)
	assertScreen(t, m, []string{"ctrl+b"}, nil)
}

func TestDialogDomainRefreshesCoverConnectDiffSourcesAndStatus(t *testing.T) {
	t.Run("ConnectThemeChange", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.registryAgents = []ACPRegistryAgent{{
			ID:         "codex-acp",
			Name:       "Codex ACP",
			InstallsAs: "npx",
			Configured: true,
		}}
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		var cmd tea.Cmd
		m, cmd = m.openConnect()
		m = runCmd(t, m, cmd)
		assertScreen(t, m, []string{"Connect provider", "Codex ACP"}, nil)
		darkMarker := ui.Fg(ui.Dark().Success).Background(ui.Dark().Selected).Render("✓")
		if got := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content; !strings.Contains(got, darkMarker) {
			t.Fatalf("expected Connect dialog to render dark success marker before theme switch")
		}

		m = drainMsg(t, m, tea.BackgroundColorMsg{Color: color.White})
		lightMarker := ui.Fg(ui.Light().Success).Background(ui.Light().Selected).Render("✓")
		if got := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content; !strings.Contains(got, lightMarker) {
			t.Fatalf("expected Connect dialog to refresh marker color to light palette after theme switch")
		}
	})

	t.Run("DiffSourcesLateGitStatus", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		var cmd tea.Cmd
		m, cmd = m.openDiffSources()
		m = runCmd(t, m, cmd)
		assertScreen(t, m, []string{"Diff source", "Branch changes"}, []string{"Branch changes since release/v2"})

		next, _ := m.Update(gitStatusLoadedMsg{
			workdir: m.activeWorkspaceDir(),
			status:  checkpoint.WorkspaceGitStatus{Branch: "feat/demo", BaseBranch: "release/v2"},
		})
		m = next.(Model)
		assertScreen(t, m, []string{"Diff source", "Branch changes since release/v2"}, nil)
	})

	t.Run("StatusForkedThreadRename", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		parent := &domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:        "thr_parent",
				ProjectID: "proj_1",
				Title:     "Original parent",
				UpdatedAt: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
			},
			UpdatedAt: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
		}
		fb.threads[parent.Thread.ID] = parent
		fb.threads["thr_1"].Thread.ForkedFrom = &domain.ThreadForkOrigin{ThreadID: parent.Thread.ID}
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		var cmd tea.Cmd
		m, cmd = m.openStatus()
		m = runCmd(t, m, cmd)
		assertScreen(t, m, []string{"Status", "Original parent"}, nil)

		renamed := domain.BuildThreadShell(*parent)
		renamed.Title = "Renamed parent"
		next, _ := m.Update(backendEventMsg{ok: true, event: Event{
			Type:            EventShellUpdated,
			DurableSequence: m.lastEventSeq + 1,
			ThreadID:        parent.Thread.ID,
			Shell:           &renamed,
		}})
		m = next.(Model)
		assertScreen(t, m, []string{"Status", "Renamed parent"}, []string{"Original parent"})
	})

	t.Run("PermissionsRulesLoaded", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		var cmd tea.Cmd
		m, cmd = m.openPermissions()
		_ = cmd
		assertScreen(t, m, []string{"Permissions"}, []string{"allow-go-test"})

		next, _ := m.Update(permissionRulesLoadedMsg{
			rules: []domain.ResolvedPermissionRule{{
				Tier: domain.PermissionRuleTierProject,
				Rule: domain.PermissionRule{
					Name:          "allow-go-test",
					Action:        domain.PermissionRuleAllow,
					CommandPrefix: "go test",
				},
			}},
		})
		m = next.(Model)
		assertScreen(t, m, []string{"Permissions", "allow-go-test"}, nil)
	})

	t.Run("MCPDialogAndStatusRefresh", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		var cmd tea.Cmd
		m, cmd = m.openStatus()
		_ = cmd
		assertScreen(t, m, []string{"Status"}, []string{"2 active"})

		loaded := mcpServersLoadedMsg{
			result: domain.MCPServerListResult{
				Servers: []domain.MCPServerView{
					{Name: "linear", Enabled: true, DefinedIn: domain.MCPScopeGlobal, Transport: domain.MCPServerTransport{Type: "http", URL: "https://mcp.linear.app"}},
					{Name: "github", Enabled: true, DefinedIn: domain.MCPScopeProject, Transport: domain.MCPServerTransport{Type: "stdio", Command: "gh-mcp"}},
				},
				ActiveCount: 2,
			},
		}
		next, _ := m.Update(loaded)
		m = next.(Model)
		assertScreen(t, m, []string{"Status", "2 active"}, nil)

		m = m.popDialog()
		m, _ = m.openMCP()
		next, _ = m.Update(loaded)
		m = next.(Model)
		assertScreen(t, m, []string{"MCP servers", "linear", "github"}, nil)
	})

	t.Run("LoginStateRefresh", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootModel(t, fb, 140, 40)
		defer m.Close()

		m, _ = m.openLogin("")
		assertScreen(t, m, []string{"Sign in to provider"}, []string{"auth probe failed"})

		next, _ := m.Update(providerLoginPlanMsg{
			instanceID: "codex",
			err:        errors.New("auth probe failed"),
		})
		m = next.(Model)
		assertScreen(t, m, []string{"Sign in to provider", "auth probe failed"}, nil)
	})
}

func TestActiveRunIDFallbackDuringReloadForDeltas(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	if m.activeRunInProgress() {
		t.Fatalf("expected idle thread to have no active run")
	}

	liveRun := domain.RunID("run_live_reload")
	shell := domain.BuildThreadShell(*m.activeProj)
	shell.ActiveRunID = &liveRun
	shell.Status = domain.ShellStatusRunning

	next, reloadCmd := m.Update(backendEventMsg{ok: true, event: Event{
		Type:            EventThreadUpdated,
		DurableSequence: m.lastEventSeq + 5,
		ThreadID:        "thr_1",
		Shell:           &shell,
	}})
	m = next.(Model)
	if reloadCmd == nil {
		t.Fatalf("expected sequence gap event to schedule reload")
	}
	if got := m.activeRunID(); got != liveRun {
		t.Fatalf("activeRunID() during reload = %q, want %q", got, liveRun)
	}
	if !m.activeRunInProgress() {
		t.Fatalf("expected activeRunInProgress() to stay true while activeProj is reloading")
	}
}

func TestRefreshDialogsSkipsUnchangedAndPreservesSelectionOnDomainChange(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	itemBuilds := 0
	chosen := ""
	var openCmd tea.Cmd
	m, openCmd = m.openList("Files", dialog.Medium, listSource{
		domains: domainWorkspaceFiles,
		items: func(m Model) []dialog.Item[intent] {
			itemBuilds++
			makeItem := func(key, title string) dialog.Item[intent] {
				return dialog.Item[intent]{
					Key:   key,
					Title: title,
					Intent: func(m Model) (Model, tea.Cmd) {
						chosen = key
						return m, nil
					},
				}
			}
			items := []dialog.Item[intent]{
				makeItem("a", "Alpha"),
				makeItem("b", "Beta"),
			}
			for _, f := range m.filePicker.files {
				items = append(items, makeItem(f, f))
			}
			return items
		},
	})
	m = runCmd(t, m, openCmd)
	if itemBuilds != 1 {
		t.Fatalf("expected openList to build items once, got %d", itemBuilds)
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('b'))
	m = sendKey(t, m, press(tea.KeyBackspace))
	m = showThread(t, fb, m, func(proj *domain.ThreadProjection) {
		proj.TurnItems[len(proj.TurnItems)-1].Text += " streaming"
	})
	if itemBuilds != 1 {
		t.Fatalf("expected navigation, filter typing, and unrelated streaming to skip dialog rebuilds, got %d builds", itemBuilds)
	}

	m.filePicker.workdir = "/work"
	next, _ := m.Update(workspaceFilesLoadedMsg{workdir: "/work", files: []string{"gamma.go"}})
	m = next.(Model)
	if itemBuilds != 2 {
		t.Fatalf("expected watched domain change to rebuild dialog once, got %d builds", itemBuilds)
	}
	assertScreen(t, m, []string{"gamma.go"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if chosen != "b" {
		t.Fatalf("expected selection to remain on key %q after refresh, got %q", "b", chosen)
	}

	fallbackBuilds := 0
	m, openCmd = m.openList("Fallback", dialog.Medium, listSource{
		items: func(Model) []dialog.Item[intent] {
			fallbackBuilds++
			return []dialog.Item[intent]{{Key: "x", Title: "Xray"}}
		},
	})
	m = runCmd(t, m, openCmd)
	if fallbackBuilds != 1 {
		t.Fatalf("expected openList fallback dialog to build once on open, got %d", fallbackBuilds)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	if fallbackBuilds != 2 {
		t.Fatalf("expected ungated dialog without domains or key to sync on update, got %d", fallbackBuilds)
	}
}

func TestSlashCopyThreadIDAndPullRequestLink(t *testing.T) {
	t.Parallel()
	var copied []string
	m, fb := testCopyExportModel(t, t.TempDir(), func(_ context.Context, text string) error {
		copied = append(copied, text)
		return nil
	})

	m = runSlash(t, m, "/copy pr")
	if len(copied) != 0 || m.toastLevel != toastError || !strings.Contains(m.toastText, "No pull request is linked") {
		t.Fatalf("copied = %q, toast = (%v, %q), want an unlinked error", copied, m.toastLevel, m.toastText)
	}

	fb.prFn = func(forge.PRRequest) (forge.PRResult, error) {
		return forge.PRResult{Linked: []domain.ThreadLinkedPullRequest{
			{URL: "https://github.com/o/r/pull/3", Source: domain.PRLinkAgent},
			{URL: "https://github.com/o/r/pull/7", Source: domain.PRLinkCreated},
		}}, nil
	}
	m = runSlash(t, m, "/copy id")
	m = runSlash(t, m, "/copy pr")
	want := []string{"thr_1", "https://github.com/o/r/pull/7"}
	if !slices.Equal(copied, want) {
		t.Fatalf("copied = %q, want %q", copied, want)
	}
}

func TestOpenCopyPickerBuildsOnceAndSkipsNavigationRebuilds(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	p := fb.threads["thr_1"]
	for i := range 10 {
		id := domain.RunID(fmt.Sprintf("run_cp_%d", i))
		p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 2, Status: domain.RunStatusCompleted})
		p.TurnItems = append(p.TurnItems, domain.TurnItem{
			ID:    domain.TurnItemID(fmt.Sprintf("reply_cp_%d", i)),
			RunID: &id,
			Type:  domain.TurnItemAssistantMessage,
			Text:  fmt.Sprintf("Reply number %d", i),
		})
	}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/copy pick")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Copy transcript block", "Reply number 9"}, nil)

	top := m.dialogs[len(m.dialogs)-1].(listDialog)
	builds := 0
	origItems := top.source.items
	top.source.items = func(m Model) []dialog.Item[intent] {
		builds++
		return origItems(m)
	}
	m.dialogs[len(m.dialogs)-1] = top

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('9'))
	if builds != 0 {
		t.Fatalf("expected /copy pick navigation and typing to skip copyPickerItems rebuilds, got %d", builds)
	}
}

func TestBackgroundedPRModalSuccessRefreshAndFailureRecovery(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	key := reviewKey{url: "https://example.org/o/r/pull/9", sha: "head9"}
	m.reviews = map[reviewKey][]feedback{
		key: {
			{text: "first comment"},
			{text: "second comment"},
		},
	}
	publishReq := forge.PRRequest{
		Target:          m.target(),
		Action:          "review",
		PR:              key.url,
		ExpectedHeadSHA: key.sha,
		Verdict:         "comment",
		Comments: []forge.ReviewLineComment{
			{Path: "a.go", Line: 1, Body: "first comment"},
			{Path: "a.go", Line: 2, Body: "second comment"},
		},
	}

	m, _ = m.confirmPR(publishReq)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd := m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 0 || len(m.backgroundOps) != 1 {
		t.Fatalf("expected backgrounded PR publish, dialogs=%d bgOps=%d", len(m.dialogs), len(m.backgroundOps))
	}

	m = drainMsg(t, m, opCmd())
	if len(m.dialogs) != 0 {
		t.Fatalf("backgrounded PR success must not open modal, got %d dialogs", len(m.dialogs))
	}
	if len(m.reviews[key]) != 0 {
		t.Fatalf("expected backgrounded PR publish success to clear review feedback, got %+v", m.reviews[key])
	}
	assertScreen(t, m, []string{"publish 2 comments completed"}, nil)

	m.reviews = map[reviewKey][]feedback{
		key: {
			{text: "first comment"},
			{text: "second comment"},
		},
	}
	fb.published, fb.prErr = 1, errors.New("rate limited")
	m, _ = m.confirmPR(publishReq)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd = m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())

	if len(m.reviews[key]) != 1 || m.reviews[key][0].text != "second comment" {
		t.Fatalf("expected partial background PR failure to trim published comment, got %+v", m.reviews[key])
	}
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected 1 recovery item queued, got %d", len(m.recoveryQueue))
	}
	assertScreen(t, m, []string{"publish 2 comments failed", "/recover", "1 to recover /recover"}, nil)

	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "publish 2 comments"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"publish 1 comment"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	body := "PR body text"
	fb.published, fb.prPublishedBody, fb.prErr = 0, true, errors.New("vote rejected")
	reviewReq := forge.PRRequest{Target: m.target(), Action: "review", PR: key.url, Verdict: "request_changes", Body: &body}
	m, _ = m.confirmPR(reviewReq)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd = m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected published-body failure queued, got %d", len(m.recoveryQueue))
	}
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Confirm review request_changes"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	title := "Add recovery queue"
	fb.prPublishedBody, fb.prErr = false, errors.New("validation error")
	createReq := forge.PRRequest{Target: m.target(), Action: "create", Title: &title, Body: &body}
	m, _ = m.confirmPR(createReq)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd = m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())

	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"create pull request", "Add recovery queue"}, nil)
}

func TestBackgroundedIssueModalFailureRecovery(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.issueErr = errors.New("issue tracker offline")
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	req := forge.IssueRequest{
		Target: m.target(),
		Action: "create",
		Title:  "Fix background modal loss",
		Body:   "Detailed issue description",
	}
	m, _ = m.confirmIssue(req, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd := m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())

	if len(m.dialogs) != 0 {
		t.Fatalf("expected no modal opened on background issue failure, got %d", len(m.dialogs))
	}
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected 1 issue recovery item, got %d", len(m.recoveryQueue))
	}
	assertScreen(t, m, []string{"create issue failed", "/recover", "1 to recover /recover"}, nil)

	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "create issue", "Fix background modal loss"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Create issue", "Fix background modal loss"}, nil)
}

func TestBackgroundedRollbackSuccessRefreshAndFailureRecovery(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"))
	defer m.Close()

	input := RollbackCheckpointInput{ThreadID: "thr_1", CheckpointID: "cp_1"}
	restoredDraft := composer.Plain("Restored prompt from turn 1")

	m, opCmd := m.rollbackTo(input, restoredDraft)
	m = sendKey(t, m, press(tea.KeyEscape))
	m, swCmd := m.selectThread("thr_2")
	m = runCmd(t, m, swCmd)
	m = typeText(t, m, "Active typing in thr_2")

	m = drainMsg(t, m, opCmd())
	if m.composer.Value() != "Active typing in thr_2" {
		t.Fatalf("background rollback must not clobber thr_2 composer, got %q", m.composer.Value())
	}
	stashed, ok := m.threadDrafts["thr_1"]
	if !ok || stashed.draft.Text() != "Restored prompt from turn 1" {
		t.Fatalf("expected background rollback draft stashed for thr_1, got %+v (ok=%v)", stashed, ok)
	}
	assertScreen(t, m, []string{"Reverting turn completed"}, nil)

	fb.rollbackErr = errors.New("dirty workspace conflict")
	m, opCmd = m.rollbackTo(input, restoredDraft)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())

	if len(m.dialogs) != 0 {
		t.Fatalf("background rollback failure must not open modal, got %d dialogs", len(m.dialogs))
	}
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected rollback failure queued in /recover, got %d", len(m.recoveryQueue))
	}
	if len(m.errorLog) == 0 {
		t.Fatal("expected rollback failure recorded in errorLog")
	}
	assertScreen(t, m, []string{"Reverting turn failed", "/recover"}, nil)

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "Reverting turn"}, nil)
	m = sendKey(t, m, press('i', tea.ModAlt))
	assertScreen(t, m, []string{"Reverting turn", "dirty workspace conflict"}, nil)
}

func TestBackgroundedRedoSuccessRefreshAndFailureRecovery(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	var snapshotLoads int
	fb.afterSnapshot = func() {
		snapshotLoads++
	}
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"))
	defer m.Close()

	input := RedoCheckpointInput{ThreadID: "thr_1"}
	beforeLoads := snapshotLoads

	m, opCmd := m.redoRollback(input)
	m = drainMsg(t, m, opCmd())
	if snapshotLoads <= beforeLoads {
		t.Fatalf("expected foreground redo success to call loadSnapshotCmd, loads=%d before=%d", snapshotLoads, beforeLoads)
	}
	assertScreen(t, m, []string{"Restored pre-rollback state"}, nil)

	fb.redoErr = errors.New("foreground redo failure")
	m, opCmd = m.redoRollback(input)
	m = drainMsg(t, m, opCmd())
	if len(m.errorLog) == 0 {
		t.Fatal("expected foreground redo failure recorded in errorLog")
	}
	assertScreen(t, m, []string{"Redo failed", "foreground redo failure"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.redoErr = nil
	beforeLoads = snapshotLoads
	m, opCmd = m.redoRollback(input)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())
	if snapshotLoads <= beforeLoads {
		t.Fatalf("expected background redo success to call loadSnapshotCmd, loads=%d before=%d", snapshotLoads, beforeLoads)
	}
	assertScreen(t, m, []string{"Redoing rollback completed"}, nil)

	fb.redoErr = errors.New("redo ref missing")
	m, opCmd = m.redoRollback(input)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())

	if len(m.dialogs) != 0 {
		t.Fatalf("background redo failure must not open modal, got %d dialogs", len(m.dialogs))
	}
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected redo failure queued in /recover, got %d", len(m.recoveryQueue))
	}
	item := m.recoveryQueue[0]
	if item.kind != recoveryKindRollback {
		t.Fatalf("recovery item kind = %v, want recoveryKindRollback", item.kind)
	}
	wantTitle := fb.threads["thr_1"].Thread.Title
	if item.target != wantTitle {
		t.Fatalf("recovery item target = %q, want %q", item.target, wantTitle)
	}
	if !strings.Contains(item.detail, "Thread: "+wantTitle) || !strings.Contains(item.detail, "redo ref missing") {
		t.Fatalf("unexpected recovery item detail: %q", item.detail)
	}
	if item.actionLabel != "inspect" || item.restore == nil || item.retry == nil {
		t.Fatalf("expected inspectable and retryable recovery item, got %+v", item)
	}
	assertScreen(t, m, []string{"Redoing rollback failed", "/recover"}, nil)

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "Redoing rollback"}, nil)
	m = sendKey(t, m, press('i', tea.ModAlt))
	assertScreen(t, m, []string{"Redoing rollback", "Thread: " + wantTitle, "redo ref missing"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.redoErr = nil
	redoCallsBeforeRetry := len(fb.redoInputs)
	m = sendKey(t, m, press('r', tea.ModAlt))
	if len(fb.redoInputs) != redoCallsBeforeRetry+1 {
		t.Fatalf("expected /recover retry to invoke RedoCheckpoint, calls=%d want=%d", len(fb.redoInputs), redoCallsBeforeRetry+1)
	}
	if len(m.recoveryQueue) != 0 {
		t.Fatalf("expected recovery item dismissed after retry, got %d", len(m.recoveryQueue))
	}
}

func TestBackgroundedWorkflowResumeRefreshesAndRecovers(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.workflows["prj_1"] = []WorkflowOverview{{
		Run: domain.WorkflowRun{ID: "wf_1", ProjectID: "prj_1", WorkflowName: "deploy", Status: domain.WorkflowRunRunning},
	}}
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"))
	defer m.Close()

	addr := workflow.SignalAddress{RunID: "wf_1", Wait: "approval"}
	m, opCmd := m.resumeWait(addr, `{"ok":true}`, false)
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.workflows["prj_1"] = []WorkflowOverview{{
		Run: domain.WorkflowRun{ID: "wf_1", ProjectID: "prj_1", WorkflowName: "deploy", Status: domain.WorkflowRunCompleted},
	}}
	m = drainMsg(t, m, opCmd())
	if len(m.workflows) != 1 || m.workflows[0].Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected background resumeWait success to refresh workflows, got %+v", m.workflows)
	}

	fb.signalErr = errors.New("wait expired")
	m, opCmd = m.resumeWait(addr, `{"approved":true}`, false)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected failed background resumeWait queued, got %d", len(m.recoveryQueue))
	}
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Signal JSON", `{"approved":true}`}, nil)
}

func TestFailedBackgroundPromptsToastsAndRecoverDialogFlows(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.Title = "Auth Refactor"
	fb.threads["thr_2"].Thread.Title = "Billing Cleanup"
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"))
	defer m.Close()

	m = typeText(t, m, "In-place failing prompt")
	m, sendCmd := m.sendDraft(m.composer.Draft(), "In-place failing prompt", "")
	m = m.withComposer(m.composer.Reset())
	msg := sendCmd().(actionResultMsg)
	msg.err = errors.New("temporary outage")
	m = drainMsg(t, m, msg)
	if m.composer.Value() != "In-place failing prompt" {
		t.Fatalf("expected in-place failure to restore composer, got %q", m.composer.Value())
	}
	if !strings.Contains(m.toastText, "Auth Refactor") || !strings.Contains(m.toastText, "draft restored") {
		t.Fatalf("expected thread title and draft restored in toast, got %q", m.toastText)
	}

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "Stashed prompt for thr_1")
	m, sendCmd = m.sendDraft(m.composer.Draft(), "Stashed prompt for thr_1", "")
	m = m.withComposer(m.composer.Reset())
	m, swCmd := m.selectThread("thr_2")
	m = runCmd(t, m, swCmd)
	msg = sendCmd().(actionResultMsg)
	msg.err = errors.New("network blip")
	m = drainMsg(t, m, msg)
	if m.threadDrafts["thr_1"].draft.Text() != "Stashed prompt for thr_1" {
		t.Fatalf("expected prompt stashed into threadDrafts, got %+v", m.threadDrafts["thr_1"])
	}
	if !strings.Contains(m.toastText, "Auth Refactor") || !strings.Contains(m.toastText, "draft stashed") {
		t.Fatalf("expected thread title and draft stashed in toast, got %q", m.toastText)
	}

	m = typeText(t, m, "Typing in thr_2")
	m = drainMsg(t, m, actionResultMsg{
		err:  errors.New("second send failed"),
		lost: restore{draft: composer.Plain("Colliding prompt for thr_1"), origin: viewOrigin{thread: "thr_1"}, hasOrigin: true, label: "Auth Refactor"},
	})
	if m.composer.Value() != "Typing in thr_2" {
		t.Fatalf("colliding failure must not clobber active composer, got %q", m.composer.Value())
	}
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected colliding send queued in recoveryQueue, got %d", len(m.recoveryQueue))
	}
	if !strings.Contains(m.toastText, "Auth Refactor") || !strings.Contains(m.toastText, "/recover") {
		t.Fatalf("expected thread title and /recover in toast, got %q", m.toastText)
	}
	assertScreen(t, m, []string{"1 to recover /recover"}, nil)

	m = leader(t, m, 'n')
	m = typeText(t, m, "First bg draft")
	nextModel, cmd1 := m.Update(press(tea.KeyEnter, tea.ModCtrl))
	m = nextModel.(Model)
	m = typeText(t, m, "Still typing second draft")
	createdMsg := cmd1().(threadCreatedMsg)
	createdMsg.err = errors.New("create failed")
	m = drainMsg(t, m, createdMsg)
	if m.composer.Value() != "Still typing second draft" {
		t.Fatalf("failed background draft must not clobber composer, got %q", m.composer.Value())
	}
	if len(m.recoveryQueue) != 2 {
		t.Fatalf("expected 2 recovery items, got %d", len(m.recoveryQueue))
	}
	if !strings.Contains(m.toastText, "First bg draft") || !strings.Contains(m.toastText, "/recover") {
		t.Fatalf("expected draft label and /recover in toast, got %q", m.toastText)
	}

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "First bg draft", "Auth Refactor"}, nil)

	m = sendKey(t, m, press('x', tea.ModAlt))
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected alt+x to dismiss newest recovery item, got %d", len(m.recoveryQueue))
	}

	fb.failGetThread = errors.New("Lost connection to the server")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected restoring thr_1 draft to switch to thr_1, got %q", m.ActiveThreadID())
	}
	if m.composer.Value() != "Colliding prompt for thr_1" {
		t.Fatalf("expected restored colliding prompt in composer, got %q", m.composer.Value())
	}
	m = typeText(t, m, " edited offline")
	fb.failGetThread = nil
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventConnectionStatus, ConnectionState: ConnectionConnected}})
	if m.composer.Value() != "Colliding prompt for thr_1 edited offline" {
		t.Fatalf("reconnecting displaced the recovered prompt, got %q", m.composer.Value())
	}
	if len(m.recoveryQueue) != 0 {
		t.Fatalf("expected recoveryQueue empty after restore, got %d", len(m.recoveryQueue))
	}
	assertScreen(t, m, nil, []string{"to recover /recover"})
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "Stashed prompt for thr_1" {
		t.Fatalf("recovery displaced the other thread draft, got %q", m.composer.Value())
	}

	for i := range maxRecoveryEntries + 10 {
		m = m.enqueueRecovery(recoveryItem{title: fmt.Sprintf("item-%d", i), errText: "boom"})
	}
	if len(m.recoveryQueue) != maxRecoveryEntries {
		t.Fatalf("expected recoveryQueue bounded at %d, got %d", maxRecoveryEntries, len(m.recoveryQueue))
	}
	if m.recoveryQueue[0].title != "item-10" {
		t.Fatalf("expected oldest overflow entries dropped, first=%q", m.recoveryQueue[0].title)
	}
}

func BenchmarkDialogOpenAndNavigate(b *testing.B) {
	p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thread", Title: "Bench"}}
	for i := range 100 {
		id := domain.RunID(fmt.Sprintf("run-%d", i))
		p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, Status: domain.RunStatusCompleted})
		p.TurnItems = append(p.TurnItems,
			domain.TurnItem{ID: domain.TurnItemID("prompt-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: fmt.Sprintf("Prompt %d", i)},
			domain.TurnItem{ID: domain.TurnItemID("reply-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: fmt.Sprintf("Assistant reply %d with **markdown** details.", i)},
		)
	}
	base := NewModel(nil, WithInitialThread(p.Thread.ID))
	defer base.Close()
	base, _ = base.applyThreadProjection(p, 1)

	b.Run("CopyPick", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m, _ := base.openCopyPicker()
			for _, key := range []tea.KeyPressMsg{press(tea.KeyDown), press(tea.KeyDown), press('9'), press('5')} {
				next, _ := m.Update(key)
				m = next.(Model)
			}
		}
	})

	b.Run("Quote", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m, _ := base.openQuotes()
			for _, key := range []tea.KeyPressMsg{press(tea.KeyDown), press(tea.KeyDown), press('9'), press('5')} {
				next, _ := m.Update(key)
				m = next.(Model)
			}
		}
	})

	files := make([]string, 200)
	for i := range files {
		files[i] = fmt.Sprintf("internal/pkg%02d/file_%03d.go", i/10, i)
	}
	b.Run("EditFile", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m, _ := base.openFilePicker("/work")
			next, _ := m.Update(workspaceFilesLoadedMsg{workdir: "/work", files: files})
			m = next.(Model)
			for _, key := range []tea.KeyPressMsg{press(tea.KeyDown), press(tea.KeyDown), press('p'), press('k'), press('g')} {
				next, _ = m.Update(key)
				m = next.(Model)
			}
		}
	})
}

func TestLiveVCSUpdateRefreshesStatusAndOpenWorkingDiff(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	firstPatch := "diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n@@ -1 +1 @@\n-old\n+v1\n"
	secondPatch := "diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n@@ -1 +1 @@\n-old\n+v2\n"
	fb.uncommittedDiff = checkpoint.DiffResult{Patch: firstPatch}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	var cmd tea.Cmd
	m, cmd = m.showDiff(diffSource{kind: diffUncommitted})
	m = runCmd(t, m, cmd)
	if m.diff == nil || !m.diff.loaded {
		t.Fatalf("expected initial uncommitted diff to be loaded")
	}
	initialRev := m.diff.revision
	assertScreen(t, m, []string{"+ v1"}, []string{"+ v2"})

	m, otherCmd := m.handleBackendEvent(Event{
		Type:      EventVCSUpdated,
		Workdir:   "/some/other/repo",
		GitStatus: &checkpoint.WorkspaceGitStatus{Branch: "other-branch"},
	})
	if otherCmd != nil {
		t.Fatalf("expected EventVCSUpdated for unrelated workspace to be ignored")
	}
	if m.diff.revision != initialRev {
		t.Fatalf("expected diff revision unchanged for unrelated workspace, got %q vs %q", m.diff.revision, initialRev)
	}

	fb.mu.Lock()
	fb.uncommittedDiff = checkpoint.DiffResult{Patch: secondPatch}
	fb.mu.Unlock()
	m, refreshCmd := m.handleBackendEvent(Event{
		Type:    EventVCSUpdated,
		Workdir: m.activeWorkspaceDir(),
		GitStatus: &checkpoint.WorkspaceGitStatus{
			Branch:           "feat/live-branch",
			HeadCommit:       "deadbeef",
			UncommittedFiles: 1,
		},
	})
	if m.git.status == nil || m.git.status.Branch != "feat/live-branch" {
		t.Fatalf("expected live git status branch feat/live-branch, got %+v", m.git.status)
	}
	if m.diff.revision == initialRev {
		t.Fatalf("expected diffRevision to change after live VCS update, still %q", m.diff.revision)
	}
	if refreshCmd == nil {
		t.Fatalf("expected live VCS update to trigger refreshDiff command")
	}
	m = runCmd(t, m, refreshCmd)
	assertScreen(t, m, []string{"+ v2"}, nil)

	m.projects[0].DefaultAutoPull = new(true)
	m, _ = m.handleBackendEvent(Event{
		Type:         EventVCSUpdated,
		Workdir:      m.activeWorkspaceDir(),
		VCSSyncError: "fetch: remote origin unreachable",
	})
	if m.git.syncErr != "fetch: remote origin unreachable" {
		t.Fatalf("expected health-only EventVCSUpdated to set git.syncErr, got %q", m.git.syncErr)
	}
	gitSec := m.gitStatusSection()
	rendered := strings.Join(renderStatusSections(m, 120, []statusSection{gitSec}), "\n")
	if !strings.Contains(rendered, "Auto-pull") || !strings.Contains(rendered, "Enabled") {
		t.Fatalf("expected Auto-pull Enabled in TUI Status dialog Git section:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Sync error") || !strings.Contains(rendered, "remote origin unreachable") {
		t.Fatalf("expected Sync error in TUI Status dialog Git section:\n%s", rendered)
	}

	m, _ = m.handleBackendEvent(Event{
		Type:         EventVCSUpdated,
		Workdir:      m.activeWorkspaceDir(),
		VCSSyncError: "",
	})
	if m.git.syncErr != "" {
		t.Fatalf("expected recovery EventVCSUpdated to clear git.syncErr, got %q", m.git.syncErr)
	}
}

func TestSelectDialogActionsRespectKeymapInvariants(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	fbNoProv := newFakeBackend()
	for i := range fbNoProv.providers {
		fbNoProv.providers[i].Available = false
	}
	mNoProv := bootModel(t, fbNoProv, 140, 40)
	defer mNoProv.Close()

	mWithRecovery := m.enqueueRecovery(recoveryItem{title: "Failed draft", errText: "boom"})

	cases := []struct {
		name string
		open func() (Model, tea.Cmd)
	}{
		{name: "openModels", open: m.openModels},
		{name: "openModels(no-provider)", open: mNoProv.openModels},
		{name: "openPermissions", open: m.openPermissions},
		{name: "openConnect", open: m.openConnect},
		{name: "openLogin", open: func() (Model, tea.Cmd) { return m.openLogin("") }},
		{name: "openMCP", open: m.openMCP},
		{name: "openQueued", open: m.openQueued},
		{name: "openWorkflows", open: m.openWorkflows},
		{name: "openCheckpoints", open: m.openCheckpoints},
		{name: "openThreads", open: m.openThreads},
		{name: "openRecoveryQueue", open: mWithRecovery.openRecoveryQueue},
	}

	byDialog := make(map[string][]dialog.Action[intent], len(cases))
	for _, tc := range cases {
		opened, _ := tc.open()
		if len(opened.dialogs) == 0 {
			t.Fatalf("%s did not open a dialog", tc.name)
		}
		list, ok := opened.dialogs[len(opened.dialogs)-1].(listDialog)
		if !ok {
			t.Fatalf("%s opened %T, want listDialog", tc.name, opened.dialogs[len(opened.dialogs)-1])
		}
		actions := list.Actions()
		byDialog[tc.name] = actions
		keys := make([]string, len(actions))
		for i, a := range actions {
			keys[i] = a.Key
		}
		if problems := keymap.ValidateSelectActions(tc.name, keys); len(problems) > 0 {
			t.Fatalf("%s failed action key validation:\n%s", tc.name, strings.Join(problems, "\n"))
		}
	}

	findAction := func(dialogName, label string) dialog.Action[intent] {
		t.Helper()
		for _, a := range byDialog[dialogName] {
			if a.Label == label {
				return a
			}
		}
		t.Fatalf("%s missing action %q", dialogName, label)
		return dialog.Action[intent]{}
	}

	for _, name := range []string{"openQueued", "openWorkflows"} {
		cancel := findAction(name, "cancel")
		if cancel.Key != keymap.DialogCancel || !cancel.Confirm {
			t.Fatalf("%s cancel = (key=%q, confirm=%v), want (%q, true)", name, cancel.Key, cancel.Confirm, keymap.DialogCancel)
		}
	}
	if del := findAction("openPermissions", "delete rule"); del.Key != keymap.DialogCancel || !del.Confirm {
		t.Fatalf("openPermissions delete rule = (key=%q, confirm=%v), want (%q, true)", del.Key, del.Confirm, keymap.DialogCancel)
	}
	if dismiss := findAction("openRecoveryQueue", "dismiss"); dismiss.Key != keymap.DialogCancel {
		t.Fatalf("openRecoveryQueue dismiss key = %q, want %q", dismiss.Key, keymap.DialogCancel)
	}
	for _, name := range []string{"openModels", "openConnect", "openMCP"} {
		if got := findAction(name, "refresh").Key; got != keymap.DialogRefresh {
			t.Fatalf("%s refresh key = %q, want %q", name, got, keymap.DialogRefresh)
		}
	}
	for _, name := range []string{"openModels(no-provider)", "openConnect"} {
		if got := findAction(name, "doctor").Key; got != keymap.DialogDoctor {
			t.Fatalf("%s doctor key = %q, want %q", name, got, keymap.DialogDoctor)
		}
	}
	for _, name := range []string{"openModels(no-provider)", "openLogin"} {
		if got := findAction(name, "connect").Key; got != keymap.DialogConnect {
			t.Fatalf("%s connect key = %q, want %q", name, got, keymap.DialogConnect)
		}
	}

	opened, _ := m.openModels()
	opened = typeText(t, opened, "claude sonnet")
	opened = sendKey(t, opened, press('b', tea.ModAlt))
	opened = sendKey(t, opened, press('f', tea.ModCtrl))
	opened = sendKey(t, opened, press('d', tea.ModCtrl))
	if len(fb.favoriteChanges) != 0 {
		t.Fatalf("readline keys in model picker must not toggle favorites, got %+v", fb.favoriteChanges)
	}
	if len(opened.dialogs) != 1 {
		t.Fatalf("readline keys in model picker must keep dialog open, got %d dialogs", len(opened.dialogs))
	}
	if got := opened.dialogs[0].(listDialog).Query(); got != "claude snnet" {
		t.Fatalf("expected readline keys to edit model picker query to %q, got %q", "claude snnet", got)
	}
}

func TestSidebarOverlayTrapsUnrecognizedKeysAndDismissesCleanly(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 32)
	defer m.Close()

	m = leader(t, m, 'b')
	if !m.sidebarOverlaid() {
		t.Fatal("expected overlaid sidebar at width 120")
	}
	assertScreen(t, m, []string{"esc close"}, nil)
	m = drainMsg(t, m, tea.PasteMsg{Content: "hidden input"})

	for _, key := range []tea.KeyPressMsg{
		typed('a'),
		typed('?'),
		press('p', tea.ModCtrl),
	} {
		m = sendKey(t, m, key)
		if !m.sidebarOverlaid() {
			t.Fatalf("unrecognized key %q closed the sidebar overlay", key.String())
		}
		if len(m.dialogs) != 0 {
			t.Fatalf("unrecognized key %q leaked to global shortcut and opened a dialog", key.String())
		}
		if got := m.composer.Value(); got != "" {
			t.Fatalf("unrecognized key %q leaked into composer: %q", key.String(), got)
		}
	}

	m = leader(t, m, 'n')
	if !m.sidebarOverlaid() || m.IsDraftMode() {
		t.Fatalf("non-sidebar leader chord must stay trapped while sidebar is overlaid (overlaid=%v draft=%v)", m.sidebarOverlaid(), m.IsDraftMode())
	}

	for _, dismiss := range []struct {
		name string
		send func(Model) Model
	}{
		{name: "esc", send: func(m Model) Model { return sendKey(t, m, press(tea.KeyEscape)) }},
		{name: "q", send: func(m Model) Model { return sendKey(t, m, typed('q')) }},
		{name: "ctrl+c", send: func(m Model) Model { return sendKey(t, m, press('c', tea.ModCtrl)) }},
		{name: "ctrl+x b", send: func(m Model) Model { return leader(t, m, 'b') }},
	} {
		if !m.sidebarOverlaid() {
			m = leader(t, m, 'b')
		}
		if !m.sidebarOverlaid() {
			t.Fatalf("%s: expected sidebar overlay open before dismiss", dismiss.name)
		}
		m = dismiss.send(m)
		if m.sidebarOverlaid() {
			t.Fatalf("%s: expected sidebar overlay to close", dismiss.name)
		}
		if got := m.composer.Value(); got != "" {
			t.Fatalf("%s: dismiss leaked into composer: %q", dismiss.name, got)
		}
	}
}

func TestRedoCommandAndLeaderKeyAndFileOnlyDraftPreservation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	// Without a redo snapshot, /redo and ctrl+x r show "Nothing to redo".
	m = typeText(t, m, "/redo")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Nothing to redo"}, nil)
	if len(fb.redoInputs) != 0 {
		t.Fatalf("expected no redo call without snapshot, got %+v", fb.redoInputs)
	}

	m = leader(t, m, 'r')
	assertScreen(t, m, []string{"Nothing to redo"}, nil)

	// With a redo snapshot on an isolated worktree, /redo executes immediately.
	fb.threads["thr_1"].Thread.RollbackRedo = &domain.RollbackRedoSnapshot{
		RestoredFiles:        true,
		RestoredConversation: true,
		RedoRef:              "refs/xocode/checkpoints/thr_1/redo",
	}
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_1", Projection: fb.threads["thr_1"]}})
	m = typeText(t, m, "/redo")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.redoInputs) != 1 || fb.redoInputs[0].ThreadID != "thr_1" || fb.redoInputs[0].Force {
		t.Fatalf("expected direct redo on isolated worktree, got %+v", fb.redoInputs)
	}

	// On a shared local checkout, /redo warns and requires selecting "Force redo files" before setting Force=true.
	fb.threads["thr_1"].Thread.WorktreePath = ""
	fb.threads["thr_1"].Thread.RollbackRedo = &domain.RollbackRedoSnapshot{
		RestoredFiles: true,
		RedoRef:       "refs/xocode/checkpoints/thr_1/redo",
	}
	m = drainMsg(t, m, backendEventMsg{ok: true, event: Event{Type: EventThreadUpdated, ThreadID: "thr_1", Projection: fb.threads["thr_1"]}})
	m = leader(t, m, 'r')
	assertScreen(t, m, []string{"Shared workspace warning", "Force redo files"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.redoInputs) != 2 || !fb.redoInputs[1].Force {
		t.Fatalf("expected confirmed shared checkout redo with Force=true, got %+v", fb.redoInputs)
	}

	// File-only rollback leaves the composer draft untouched.
	m = typeText(t, m, "keep my draft")
	m, _ = m.openRollback(fb.threads["thr_1"].Checkpoints[0])
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Shared workspace warning"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if got := m.composer.Draft().Text(); got != "keep my draft" {
		t.Fatalf("file-only rollback should preserve composer draft, got %q", got)
	}
}

func TestStatusDialogShowsCompactionPolicyCacheExpiryAndCapability(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers[0].Capabilities.Context.CanCompactContext = true
	expiresAt := time.Now().Add(5 * time.Minute)
	fb.threads["thr_1"].ProviderThreads[0].ContextUsage = &domain.TokenUsage{
		UsedTokens:           42_000,
		InputTokens:          30_000,
		PromptCacheExpiresAt: &expiresAt,
	}

	m := bootModel(t, fb, 140, 48)
	defer m.Close()
	m.defaultConfig.Compaction = config.CompactionConfig{
		IdleMode:          config.IdleCompactionOnReturn,
		AutoCompactTokens: 120_000,
		IdleLeadSeconds:   new(90),
		HandoffTokenCap:   6_000,
	}

	var cmd tea.Cmd
	m, cmd = m.openStatus()
	m = runCmd(t, m, cmd)
	assertScreen(t, m, []string{
		"Status",
		"Prompt cache expiry",
		"Idle compaction",
		"on_return",
		"Auto-compact",
		"120,000 tokens",
		"Idle lead",
		"90s",
		"Handoff token cap",
		"6,000 tokens",
		"Native compaction",
	}, nil)
}

func TestCompactSlashCommandProvidesFallbackGuidanceWhenUnsupported(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.providers[0].Capabilities.Context.CanCompactContext = false
	m := bootModel(t, fb, 140, 35)
	defer m.Close()

	hasCompact := slices.ContainsFunc(m.availableCommands(), func(c keymap.Command) bool {
		return c.Slash == "compact"
	})
	if !hasCompact {
		t.Fatal("expected /compact to remain registered in availableCommands when CanCompactContext is false")
	}

	m = sendKey(t, typeText(t, m, "/compact"), press(tea.KeyEnter))
	assertScreen(t, m, []string{"does not support native /compact", "/clear"}, []string{"Unknown or unavailable command /compact"})
	if len(fb.sentMessages) != 0 {
		t.Fatalf("expected unsupported /compact not to dispatch a provider message, got %+v", fb.sentMessages)
	}
}

func TestCommandPaletteTieredBrowseTabsSearchAndShortcuts(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 50)
	defer m.Close()

	var coreCount int
	var suggestedCount int
	for _, cmd := range m.availableCommands() {
		if !cmd.SearchOnly && cmd.Category != categoryCustom && cmd.Category != categoryProvider {
			coreCount++
		}
		if cmd.Suggested {
			suggestedCount++
		}
	}
	if coreCount == 0 || coreCount > 20 {
		t.Fatalf("expected <= 20 core commands in default palette browse view, got %d", coreCount)
	}
	if suggestedCount < 6 {
		t.Fatalf("expected at least 6 suggested core commands, got %d", suggestedCount)
	}

	m = sendKey(t, m, press('p', tea.ModCtrl))
	paletteView := screen(m)
	for _, want := range []string{
		"Core", "Thread", "Model", "View", "App",
		"New thread", "Switch thread or project", "Switch model", "View diff", "Toggle plan interaction mode", "View status",
		"ctrl+o, ctrl+x l", "alt+w, ctrl+x w",
	} {
		if !strings.Contains(paletteView, want) {
			t.Fatalf("expected default command palette to contain %q:\n%s", want, paletteView)
		}
	}
	for _, hiddenFromDefault := range []string{"Run doctor", "Export thread", "Snooze thread"} {
		if strings.Contains(paletteView, hiddenFromDefault) {
			t.Fatalf("expected search-only command %q to stay hidden in default browse view:\n%s", hiddenFromDefault, paletteView)
		}
	}

	m = typeText(t, m, "alt+e")
	assertScreen(t, m, []string{"Edit prompt in external editor", "alt+e, ctrl+x v"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "alt+o")
	assertScreen(t, m, []string{"Toggle focused transcript block", "alt+o, ctrl+x o"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "/doctor")
	assertScreen(t, m, []string{"Run doctor"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Doctor"}, nil)
}

func TestSwitcherConsolidationAndAliasDispatchParity(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 44)
	defer m.Close()

	helpText := ansi.Strip(strings.Join(m.helpBody(120), "\n"))
	if !strings.Contains(helpText, "ctrl+o, ctrl+x l") || !strings.Contains(helpText, "Switch thread or project") {
		t.Fatalf("expected /help to list canonical Switch command:\n%s", helpText)
	}
	for _, duplicate := range []string{"Open a thread or project", "Search conversations"} {
		if strings.Contains(helpText, duplicate) {
			t.Fatalf("expected /help not to list duplicate switcher command %q:\n%s", duplicate, helpText)
		}
	}

	m = typeText(t, m, "/threads")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Switch", "Threads", "Projects"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/search needle")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) == 0 {
		t.Fatal("expected /search needle to open Switch dialog")
	}
	l, ok := m.dialogs[len(m.dialogs)-1].(listDialog)
	if !ok || l.Query() != "needle" {
		t.Fatalf("expected /search needle to prefill switcher query with %q, got %q", "needle", l.Query())
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	emptyFB := newFakeBackend()
	emptyFB.threads = map[domain.ThreadID]*domain.ThreadProjection{}
	emptyM := bootModel(t, emptyFB, 140, 44)
	defer emptyM.Close()
	emptyM = typeText(t, emptyM, "/open")
	emptyM = sendKey(t, emptyM, press(tea.KeyEnter))
	assertScreen(t, emptyM, []string{"Switch", "Add project directory"}, nil)
}

func TestPermissionsSlashCommandValidatesRuntimeModesOnly(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/permissions plan")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "Unknown permission mode") {
		t.Fatalf("expected /permissions plan to fail with permission usage error, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if m.interactionMode() == domain.InteractionModePlan {
		t.Fatal("/permissions plan must not switch interaction mode to plan")
	}

	m.toastText, m.toastLevel = "", toastInfo
	m = typeText(t, m, "/permissions full-access")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.toastLevel == toastError {
		t.Fatalf("expected /permissions full-access to succeed, got error toast %q", m.toastText)
	}
	if m.activeProj.Thread.RuntimeMode != domain.RuntimeModeFullAccess {
		t.Fatalf("RuntimeMode = %q, want %q", m.activeProj.Thread.RuntimeMode, domain.RuntimeModeFullAccess)
	}
}

func TestNarrowHelpShowsPromptKeysAndCommandDescriptions(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.tuiConfig.SendShortcut = config.SendShortcutCtrlEnter
	m := bootModel(t, fb, 34, 24)
	defer m.Close()
	m = sendKey(t, m, typed('?'))
	assertScreen(t, m, []string{"ctrl+enter", "Send", "newline"}, nil)
	body := ansi.Strip(strings.Join(m.helpBody(24), "\n"))
	for _, want := range []string{"New thread", "Switch model", "ctrl+x m"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in narrow help:\n%s", want, body)
		}
	}
}

func TestHelpBodyMultiBindingShortcutsAndZeroPaneHelpOverlap(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 40)
	defer m.Close()

	helpText := ansi.Strip(strings.Join(m.helpBody(120), "\n"))
	for _, want := range []string{"alt+w, ctrl+x w", "alt+e, ctrl+x v", "alt+o, ctrl+x o", "ctrl+o, ctrl+x l"} {
		if !strings.Contains(helpText, want) {
			t.Fatalf("expected /help to include multi-binding shortcut %q:\n%s", want, helpText)
		}
	}

	registeredSlash := make(map[string]bool)
	registeredBindings := make(map[string]bool)
	reg := m.registry()
	for _, cmd := range m.availableCommands() {
		if cmd.Slash != "" {
			registeredSlash["/"+cmd.Slash] = true
		}
		for _, binding := range reg.DisplayBindings(cmd) {
			registeredBindings[binding] = true
		}
	}
	for _, section := range paneHelp {
		for _, entry := range section.rows {
			for part := range strings.SplitSeq(entry.key, ",") {
				token := strings.TrimSpace(part)
				if registeredBindings[token] {
					t.Fatalf("paneHelp section %q duplicates registered binding %q in row %q", section.title, token, entry.key)
				}
				if first, _, _ := strings.Cut(token, " "); registeredSlash[first] {
					t.Fatalf("paneHelp section %q duplicates registered slash command %q in row %q", section.title, first, entry.key)
				}
			}
		}
	}
}

func TestPRDetailsDistinguishApprovalGatesFromFailures(t *testing.T) {
	t.Parallel()
	details := formatPRDetails(forge.PullRequestReadResult{
		ChecksAwaitingApproval: []string{"deploy"},
		ChecksFailed:           []string{"lint"},
	})
	if !strings.Contains(details, "1 awaiting approval (deploy)") || !strings.Contains(details, "1 failed (lint)") {
		t.Fatalf("expected separate approval and failure counts in %q", details)
	}
}

func TestModalBackstackBreadcrumbsAndDismissAcrossFlows(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	pr := forge.PullRequestReadResult{
		PullRequestIdentity: forge.PullRequestIdentity{Number: 17, URL: "https://example.org/o/r/pull/17"},
		Title:               "Fix dialog layout",
		State:               domain.PullRequestStateOpen,
		HeadBranch:          "feat/dialogs",
		BaseBranch:          "main",
		HeadSHA:             "abc1234",
		CheckRuns:           []forge.PullRequestCheck{{Name: "ci/test", Status: "completed", Conclusion: "success"}},
	}
	fb.prFn = func(req forge.PRRequest) (forge.PRResult, error) {
		switch req.Action {
		case "search":
			return forge.PRResult{Items: []forge.PullRequestSummary{{
				Number: pr.Number,
				URL:    pr.URL,
				Title:  pr.Title,
			}}}, nil
		case "show", "checks":
			cp := pr
			return forge.PRResult{PR: &cp}, nil
		default:
			return forge.PRResult{}, nil
		}
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m, _ = m.openPRs()
	assertScreen(t, m, []string{"Pull requests", "esc"}, []string{"esc back"})

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Pull requests › Search", "esc back"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Pull requests › Search results", "#17 Fix dialog layout", "esc back"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Search results › #17 Fix dialog layout", "esc back"}, nil)

	m = typeText(t, m, "checks")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Checks · select to read logs", "ci/test", "esc back"}, nil)

	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"#17 Fix dialog layout", "esc back"}, []string{"ci/test"})

	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"Pull requests › Search results", "esc back"}, nil)

	panel := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize())
	m = drainMsg(t, m, tea.MouseClickMsg{X: panel.Area.Max.X - 5, Y: panel.Area.Min.Y + 1, Button: tea.MouseLeft})
	if len(m.dialogs) != 1 {
		t.Fatalf("clicking esc back should pop one level to root Pull requests, got %d dialogs", len(m.dialogs))
	}
	assertScreen(t, m, []string{"Pull requests"}, []string{"esc back"})

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 2 {
		t.Fatalf("expected 2 dialogs after drilling into Search, got %d", len(m.dialogs))
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))
	if len(m.dialogs) != 0 {
		t.Fatalf("ctrl+c must dismiss the full modal stack, got %d dialogs", len(m.dialogs))
	}

	m, _ = m.openIssues()
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Issues › Search", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"Issues"}, []string{"esc back"})
	m = drainMsg(t, m, tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft})
	if len(m.dialogs) != 0 {
		t.Fatalf("clicking outside modal must dismiss full stack, got %d dialogs", len(m.dialogs))
	}

	m, _ = m.taskActions(domain.ScheduledTask{ID: "sch_1", Title: "Nightly audit", Prompt: "Check PRs", Enabled: true})
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Nightly audit › Nightly audit", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 1 {
		t.Fatalf("esc from schedule details should return to task actions, got %d dialogs", len(m.dialogs))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = leader(t, m, 'l')
	m = sendKey(t, m, press('m', tea.ModAlt))
	assertScreen(t, m, []string{"Switch › Thread actions", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Switch › Thread actions › Rename thread", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"Switch › Thread actions", "esc back"}, nil)
	m = sendKey(t, m, press('c', tea.ModCtrl))
	if len(m.dialogs) != 0 {
		t.Fatalf("ctrl+c must close Threads modal stack, got %d dialogs", len(m.dialogs))
	}

	m = typeText(t, m, "/workflows")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press('t', tea.ModAlt))
	assertScreen(t, m, []string{"Workflows › Workflow tools", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"Workflows"}, []string{"esc back"})
}

func TestNestedLoadingDialogCancelAndCompletionPreserveParent(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, _ = m.openPRs()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	m, readCmd := operation(m, "Loading PR", func(ctx context.Context, _ Backend) (string, error) {
		started <- ctx
		<-release
		return "done", ctx.Err()
	}, func(m Model, s string) (Model, tea.Cmd) {
		return m.details("Loaded PR", s), nil
	}, nil)

	assertScreen(t, m, []string{"Pull requests › Loading PR", "Working…", "esc back"}, nil)
	resultCh := make(chan tea.Msg, 1)
	go func() { resultCh <- readCmd() }()
	opCtx := <-started

	m = sendKey(t, m, press(tea.KeyEscape))
	select {
	case <-opCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected esc to cancel nested loadingDialog")
	}
	close(release)
	m = drainMsg(t, m, <-resultCh)
	if len(m.dialogs) != 1 || m.dialogs[0].Title() != "Pull requests" {
		t.Fatalf("canceling nested loadingDialog should return to parent Pull requests, got %d dialogs", len(m.dialogs))
	}

	m, doneCmd := operation(m, "Loading PR", func(context.Context, Backend) (string, error) {
		return "PR details body", nil
	}, func(m Model, s string) (Model, tea.Cmd) {
		return m.details("Loaded PR", s), nil
	}, nil)
	m = runCmd(t, m, doneCmd)
	assertScreen(t, m, []string{"Pull requests › Loaded PR", "PR details body", "esc back"}, []string{"Working…"})
	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 1 || m.dialogs[0].Title() != "Pull requests" {
		t.Fatalf("esc after completed loadingDialog must return to parent menu without spinner, got %d dialogs", len(m.dialogs))
	}
}

func TestEditorDialogLiveThemeUpdate(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, _ = m.editBody("PR comment", "Looks good", func(string) intent {
		return func(m Model) (Model, tea.Cmd) { return m, nil }
	})
	darkRender := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content
	m = m.setPalette(ui.Light())
	lightRender := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content
	if darkRender == lightRender {
		t.Fatal("expected open dialog.Editor to restyle when palette changes")
	}
}

func TestIssueDialogEditAndTrackerSelector(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m.projects[0].IssueTrackers = []domain.IssueTracker{{
		Kind:             domain.IssueTrackerLinear,
		Scope:            "ENG",
		AdditionalScopes: []string{"INFRA"},
	}}
	m, _ = m.openIssues()
	assertScreen(t, m, []string{"Search issues", "Open by key or URL", "Create issue"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"All trackers", "Git host", "linear / ENG", "linear / INFRA"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m, _ = m.editIssue(forge.IssueRequest{
		Action:    "edit",
		Issue:     "https://linear.app/team/issue/INFRA-2",
		Title:     "Fix DNS",
		Body:      "Original details",
		Labels:    []string{"infra"},
		Assignees: []string{"ana"},
	}, []string{"Todo", "Done"})
	assertScreen(t, m, []string{"Edit issue", "Fix DNS", "infra", "ana"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Issue edit", "Original details"}, nil)
	m = sendKey(t, m, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	assertScreen(t, m, []string{"Confirm edit issue", "Title: Fix DNS", "Labels: infra", "Assignees: ana"}, nil)
}

func TestThreadSwitcherTagEditingAndHiddenTagFilter(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	now := time.Now().UTC()
	parentID := domain.ThreadID("thr_1")
	subRel := domain.ThreadRelationshipSubagent
	subID := domain.ThreadID("thr_sub")
	fb.threads[subID] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 subID,
			ProjectID:          "proj_1",
			Title:              "Delegated Worker",
			ProviderInstanceID: "claude",
			Lineage: domain.ThreadLineage{
				ParentThreadID:       &parentID,
				RelationshipToParent: &subRel,
				RootThreadID:         parentID,
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		UpdatedAt: now,
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = leader(t, m, 'l')
	m = sendKey(t, m, press('m', tea.ModAlt))
	m = typeText(t, m, "Edit tags")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Edit tags", "Comma-separated tags"}, nil)

	m = typeText(t, m, "auto, ci")
	m = sendKey(t, m, press(tea.KeyEnter))

	if !slices.Equal(fb.updatedTags[parentID], []string{"auto", "ci"}) {
		t.Fatalf("expected CmdThreadTagsUpdate to persist [auto ci], got %+v", fb.updatedTags)
	}
	assertScreen(t, m, []string{"#auto #ci"}, nil)

	m = sendKey(t, m, press('t', tea.ModAlt))
	assertScreen(t, m, []string{"Hidden tags", "#auto", "#ci"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.savedHiddenTags) == 0 || !slices.Equal(fb.savedHiddenTags[len(fb.savedHiddenTags)-1], []string{"auto"}) {
		t.Fatalf("expected SetHiddenTags([auto]), got %+v", fb.savedHiddenTags)
	}
	hidden := m.hiddenThreadIDs()
	if _, ok := hidden[parentID]; !ok {
		t.Fatalf("expected parent thread %s in hiddenThreadIDs, got %+v", parentID, hidden)
	}
	if _, ok := hidden[subID]; !ok {
		t.Fatalf("expected child subagent %s to inherit hidden state, got %+v", subID, hidden)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"1 thread hidden by tag"}, []string{"#auto #ci"})

	m = sendKey(t, m, press('t', tea.ModAlt))
	assertScreen(t, m, []string{"Show all hidden tags"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.savedHiddenTags) < 2 || len(fb.savedHiddenTags[len(fb.savedHiddenTags)-1]) != 0 {
		t.Fatalf("expected Show all hidden tags to clear persisted hidden tags, got %+v", fb.savedHiddenTags)
	}
	assertScreen(t, m, []string{"#auto #ci"}, []string{"1 thread hidden by tag"})
}

func TestActiveThreadTagsCommandAndHeaderBadges(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.tuiConfig.HiddenTags = []string{"auto"}
	fb.threads["thr_1"].Thread.Tags = []string{"auto"}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	if header := ansi.Strip(m.threadHeader(120)); !strings.Contains(header, "#auto") {
		t.Fatalf("expected active thread header to display #auto, got %q", header)
	}
	narrowHeader := ansi.Strip(m.threadHeader(28))
	if strings.Contains(narrowHeader, "\n") {
		t.Fatalf("expected narrow thread header to stay single-line, got %q", narrowHeader)
	}
	if w := ansi.StringWidth(narrowHeader); w > 28 {
		t.Fatalf("expected narrow thread header width <= 28, got %d (%q)", w, narrowHeader)
	}

	m = typeText(t, m, "/tags")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Edit tags", "Tags", "auto"}, nil)
	if !slices.Equal(m.hiddenTags, []string{"auto"}) {
		t.Fatalf("expected /tags on hidden active thread to keep hiddenTags intact, got %+v", m.hiddenTags)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/tags release, ci")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.updatedTags["thr_1"], []string{"release", "ci"}) {
		t.Fatalf("expected /tags inline update to persist [release ci], got %+v", fb.updatedTags)
	}
	if !slices.Equal(m.hiddenTags, []string{"auto"}) {
		t.Fatalf("expected inline /tags update to keep hiddenTags intact, got %+v", m.hiddenTags)
	}
	if header := ansi.Strip(m.threadHeader(120)); !strings.Contains(header, "#release #ci") {
		t.Fatalf("expected active thread header to display updated tags #release #ci, got %q", header)
	}

	m = typeText(t, m, "/tag solo")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(fb.updatedTags["thr_1"], []string{"solo"}) {
		t.Fatalf("expected /tag alias to persist [solo], got %+v", fb.updatedTags)
	}

	fb.threads["thr_1"].Thread.Tags = nil
	m.activeProj.Thread.Tags = nil
	if header := ansi.Strip(m.threadHeader(120)); strings.Contains(header, "#") {
		t.Fatalf("expected empty tags to omit # badges from header, got %q", header)
	}
}

func TestSearchNoticeCountsVisibleAndHiddenMatches(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.threads["thr_1"].Thread.Tags = []string{"auto"}
	fb.threads["thr_2"] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_2",
			ProjectID:          "proj_1",
			Title:              "Visible Thread",
			ProviderInstanceID: "claude",
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}
	fb.tuiConfig.HiddenTags = []string{"auto"}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m.search = searchState{
		input: orchestrator.SearchInput{Query: "needle"},
		page: orchestrator.SearchPage{
			Matches: []orchestrator.ThreadSearchMatch{
				{ThreadID: "thr_1", Title: "Hidden Thread", Snippet: "needle in hidden"},
			},
		},
	}
	if got := m.searchNotice(); got != "0 matches (1 hidden by tag) · all projects" {
		t.Fatalf("searchNotice() for hidden-only match = %q, want %q", got, "0 matches (1 hidden by tag) · all projects")
	}
	if hits := m.searchHits("needle"); len(hits) != 0 {
		t.Fatalf("expected 0 visible searchHits, got %d", len(hits))
	}

	m.search.page.Matches = append(m.search.page.Matches, orchestrator.ThreadSearchMatch{
		ThreadID: "thr_2", Title: "Visible Thread", Snippet: "needle in visible",
	})
	if got := m.searchNotice(); got != "1 match (1 hidden by tag) · all projects" {
		t.Fatalf("searchNotice() for mixed matches = %q, want %q", got, "1 match (1 hidden by tag) · all projects")
	}
	if hits := m.searchHits("needle"); len(hits) != 1 {
		t.Fatalf("expected 1 visible searchHit, got %d", len(hits))
	}

	m.search.input.ThreadID = "thr_1"
	m.search.page.Matches = []orchestrator.ThreadSearchMatch{
		{ThreadID: "thr_1", MessageID: "msg_1", Title: "Hidden Thread", Snippet: "needle"},
	}
	if got := m.searchNotice(); got != "1 match · all projects" {
		t.Fatalf("searchNotice() for in-thread matches = %q, want %q", got, "1 match · all projects")
	}
}

func TestHiddenTagsFooterLabelCountsAndRollbackOnSaveError(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	now := time.Now().UTC()
	parentID := domain.ThreadID("thr_1")
	fb.threads[parentID].Thread.Tags = []string{"auto"}
	subRel := domain.ThreadRelationshipSubagent
	subID := domain.ThreadID("thr_sub")
	fb.threads[subID] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 subID,
			ProjectID:          "proj_1",
			Title:              "Delegated Worker",
			ProviderInstanceID: "claude",
			Lineage: domain.ThreadLineage{
				ParentThreadID:       &parentID,
				RelationshipToParent: &subRel,
				RootThreadID:         parentID,
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		UpdatedAt: now,
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m = leader(t, m, 'l')
	assertScreen(t, m, []string{"hide tags"}, nil)

	m = sendKey(t, m, press('t', tea.ModAlt))
	assertScreen(t, m, []string{"Hidden tags", "#auto", "3 threads"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"hidden:1", "1 thread hidden by tag"}, nil)

	fb.mu.Lock()
	fb.failSaveHiddenTags = errors.New("disk full")
	fb.mu.Unlock()

	m = sendKey(t, m, press('t', tea.ModAlt))
	m = sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(m.hiddenTags, []string{"auto"}) {
		t.Fatalf("expected failed save to roll back m.hiddenTags to [auto], got %+v", m.hiddenTags)
	}
	if !slices.Equal(m.defaultConfig.TUI.HiddenTags, []string{"auto"}) {
		t.Fatalf("expected failed save to roll back defaultConfig.TUI.HiddenTags to [auto], got %+v", m.defaultConfig.TUI.HiddenTags)
	}
	assertScreen(t, m, []string{"Failed to save hidden tags"}, nil)

	m, _ = m.setHiddenTags([]string{"auto", "ci"})
	staleSeq := m.hiddenTagsSaveSeq
	m, _ = m.setHiddenTags([]string{"auto", "ci", "nightly"})
	nextModel, _ := m.Update(hiddenTagsSavedMsg{
		seq:      staleSeq,
		tags:     []string{"auto", "ci"},
		previous: []string{"auto"},
		err:      errors.New("stale failure"),
	})
	m = nextModel.(Model)
	if !slices.Equal(m.hiddenTags, []string{"auto", "ci", "nightly"}) {
		t.Fatalf("expected stale save failure not to roll back newer hiddenTags, got %+v", m.hiddenTags)
	}
}

func TestInitialDraftOverridesSeedSubmitAndDoNotLeakToNewDraft(t *testing.T) {
	t.Parallel()

	applyMsg := func(t *testing.T, m Model, msg tea.Msg) Model {
		t.Helper()
		next, _ := m.Update(msg)
		return next.(Model)
	}

	t.Run("full draft overrides survive snapshot and provider load, forward on submit, and reset on /new", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
		extraDir := t.TempDir()
		useWT := true
		m := NewModel(
			fb,
			WithInitialProject(fb.projects[0].ID),
			WithInitialDraft(DraftOverrides{
				ProviderID:      "codex",
				Model:           "gpt-5-codex",
				Options:         map[string]any{"effort": "high", "fastMode": true},
				RuntimeMode:     domain.RuntimeModeFullAccess,
				InteractionMode: domain.InteractionModePlan,
				Worktree:        &useWT,
				Branch:          "feat/seeded",
				BaseRef:         "main",
				AdditionalDirs:  []string{extraDir},
			}),
		)
		defer m.Close()

		m = applyMsg(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
		snap, err := fb.LoadSnapshot(context.Background())
		if err != nil {
			t.Fatalf("LoadSnapshot: %v", err)
		}
		m = applyMsg(t, m, snapshotLoadedMsg{snapshot: snap})
		providers, err := fb.ListProviders(context.Background())
		if err != nil {
			t.Fatalf("ListProviders: %v", err)
		}
		m = applyMsg(t, m, providersLoadedMsg{providers: providers})

		if !m.draftMode {
			t.Fatalf("expected model to start in draft mode")
		}
		if m.draft.ProviderID != "codex" || m.draft.Model != "gpt-5-codex" {
			t.Fatalf("unexpected draft provider/model: %+v", m.draft)
		}
		if m.draft.Options["effort"] != "high" || m.draft.Options["fastMode"] != true {
			t.Fatalf("unexpected draft options: %+v", m.draft.Options)
		}
		if m.draft.RuntimeMode != domain.RuntimeModeFullAccess || m.draft.InteractionMode != domain.InteractionModePlan {
			t.Fatalf("unexpected draft modes: %+v", m.draft)
		}
		if !m.draft.UseWorktree || m.draft.Branch != "feat/seeded" || m.draft.BaseRef != "main" {
			t.Fatalf("unexpected draft worktree: %+v", m.draft)
		}
		if !slices.Equal(m.draft.AdditionalDirs, []string{extraDir}) {
			t.Fatalf("unexpected draft AdditionalDirs: %v", m.draft.AdditionalDirs)
		}

		m = typeText(t, m, "Start task")
		m = sendKey(t, m, press(tea.KeyEnter))
		fb.mu.Lock()
		createdInputs := append([]CreateThreadInput(nil), fb.createdInputs...)
		fb.mu.Unlock()
		if len(createdInputs) != 1 {
			t.Fatalf("expected 1 created thread, got %d", len(createdInputs))
		}
		created := createdInputs[0]
		if created.ModelSelection.InstanceID != "codex" || created.ModelSelection.Model != "gpt-5-codex" {
			t.Fatalf("unexpected CreateThreadInput model selection: %+v", created.ModelSelection)
		}
		if created.ModelSelection.Options["effort"] != "high" || created.ModelSelection.Options["fastMode"] != true {
			t.Fatalf("unexpected CreateThreadInput options: %+v", created.ModelSelection.Options)
		}
		if created.RuntimeMode != domain.RuntimeModeFullAccess || created.InteractionMode != domain.InteractionModePlan {
			t.Fatalf("unexpected CreateThreadInput modes: %+v", created)
		}
		if !created.UseWorktree || created.Branch != "feat/seeded" || created.BaseRef != "main" {
			t.Fatalf("unexpected CreateThreadInput worktree: %+v", created)
		}
		if !slices.Equal(created.AdditionalDirs, []string{extraDir}) {
			t.Fatalf("unexpected CreateThreadInput AdditionalDirs: %v", created.AdditionalDirs)
		}

		m, _ = m.newThread("")
		if m.draft.RuntimeMode == domain.RuntimeModeFullAccess && m.defaultConfig.Defaults.RuntimeMode != domain.RuntimeModeFullAccess {
			t.Fatalf("CLI runtime mode override leaked into /new draft: %+v", m.draft)
		}
		if m.draft.InteractionMode == domain.InteractionModePlan {
			t.Fatalf("CLI interaction mode override leaked into /new draft: %+v", m.draft)
		}
		if m.draft.Branch != "" || m.draft.BaseRef != "" || len(m.draft.AdditionalDirs) != 0 {
			t.Fatalf("CLI worktree/add-dir overrides leaked into /new draft: %+v", m.draft)
		}
	})

	t.Run("background submit restores defaults for the next thread", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		m := bootWithOptions(t, fb, 120, 36, WithInitialProject(fb.projects[0].ID), WithInitialDraft(DraftOverrides{
			RuntimeMode:     domain.RuntimeModeFullAccess,
			InteractionMode: domain.InteractionModePlan,
			Branch:          "isolated",
			BaseRef:         "main",
		}))
		defer m.Close()

		m = sendKey(t, typeText(t, m, "First task"), press('n', tea.ModAlt))
		m = sendKey(t, typeText(t, m, "Next task"), press(tea.KeyEnter))
		if len(fb.createdInputs) != 2 {
			t.Fatalf("got %d threads, want two", len(fb.createdInputs))
		}
		first, next := fb.createdInputs[0], fb.createdInputs[1]
		if first.RuntimeMode != domain.RuntimeModeFullAccess || first.InteractionMode != domain.InteractionModePlan || !first.UseWorktree {
			t.Fatalf("initial thread ignored overrides: %+v", first)
		}
		defaults := fb.DefaultConfig().Defaults
		if next.RuntimeMode != defaults.RuntimeMode || next.InteractionMode != defaults.InteractionMode || next.UseWorktree != defaults.UseWorktree || next.BaseRef != "" {
			t.Fatalf("initial overrides carried over to the next thread: %+v", next)
		}
	})

	t.Run("model-only override without provider survives provider discovery", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
		m := NewModel(
			fb,
			WithInitialProject(fb.projects[0].ID),
			WithInitialDraft(DraftOverrides{
				Model:   "claude-sonnet-4-5",
				Options: map[string]any{"effort": "high"},
			}),
		)
		defer m.Close()

		m.draft.ProviderID = ""
		snap, err := fb.LoadSnapshot(context.Background())
		if err != nil {
			t.Fatalf("LoadSnapshot: %v", err)
		}
		m = applyMsg(t, m, snapshotLoadedMsg{snapshot: snap})
		providers, err := fb.ListProviders(context.Background())
		if err != nil {
			t.Fatalf("ListProviders: %v", err)
		}
		m = applyMsg(t, m, providersLoadedMsg{providers: providers})

		if m.draft.ProviderID == "" {
			t.Fatalf("expected default provider to be resolved after provider load")
		}
		if m.draft.Model != "claude-sonnet-4-5" {
			t.Fatalf("expected model override claude-sonnet-4-5 to survive provider load, got %q", m.draft.Model)
		}
		if m.draft.Options["effort"] != "high" {
			t.Fatalf("expected effort override to survive provider load, got %+v", m.draft.Options)
		}
	})

	t.Run("scratch draft can mention files in additional directories", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		dir := t.TempDir()
		file := filepath.Join(dir, "notes.txt")
		if err := os.WriteFile(file, []byte("sample"), 0o600); err != nil {
			t.Fatal(err)
		}
		m := bootWithOptions(t, fb, 120, 36, WithInitialDraft(DraftOverrides{
			Scratch: true, ProviderID: "codex", AdditionalDirs: []string{dir},
		}))
		defer m.Close()

		m = typeText(t, m, "Review @notes.txt")
		m = sendKey(t, m, press(tea.KeyTab))
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.createdInputs) != 1 {
			t.Fatalf("got %d threads, want one", len(fb.createdInputs))
		}
		input := fb.createdInputs[0]
		if !input.Scratch || input.UseWorktree || input.ProjectID != "" || input.ModelSelection.InstanceID != "codex" {
			t.Fatalf("unexpected scratch thread: %+v", input)
		}
		if !strings.Contains(input.InitialMessage, "File "+file) {
			t.Fatalf("missing file reference in %q", input.InitialMessage)
		}
	})
}

func TestMissingWorkspaceIndicatorsBannerAndInAppRelocate(t *testing.T) {
	t.Parallel()

	t.Run("switcher marks missing project, home banner warns, and relocate form updates health and warns on trust reset", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.threads = map[domain.ThreadID]*domain.ThreadProjection{}
		fb.projects[0].Title = "MovedApp"
		fb.projects[0].WorkspaceRoot = "/missing/moved-app"
		fb.projects[0].TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: "hash1", TrustedAt: time.Now().UTC()}
		fb.projects[0].TrustedWorkflowTriggers = []string{"wf1"}
		fb.missingProjects = map[domain.ProjectID]bool{fb.projects[0].ID: true}

		m := bootWithOptions(t, fb, 120, 36)
		defer m.Close()

		assertScreen(t, m, []string{"Workspace missing", "/project relocate"}, nil)

		m = sendKey(t, m, press('o', tea.ModCtrl))
		assertScreen(t, m, []string{"MovedApp", "missing", "Relocate MovedApp"}, nil)

		m = sendKey(t, m, press('r', tea.ModAlt))
		if len(m.dialogs) == 0 || !strings.Contains(m.dialogs[len(m.dialogs)-1].Title(), "Relocate MovedApp") {
			t.Fatalf("expected relocate form dialog open, got dialogs=%d", len(m.dialogs))
		}

		badDir := filepath.Join(t.TempDir(), "does-not-exist")
		m = sendKey(t, m, press('u', tea.ModCtrl))
		m = typeText(t, m, badDir)
		m = sendKey(t, m, press(tea.KeyEnter))
		if m.toastLevel != toastError || !strings.Contains(strings.ToLower(m.toastText), "does not exist") {
			t.Fatalf("expected invalid destination error toast, got level=%v text=%q", m.toastLevel, m.toastText)
		}
		if strings.Contains(m.toastText, "xocode project relocate") || strings.Contains(m.toastText, "orchestrator:") {
			t.Fatalf("invalid destination toast must not contain circular advice or raw prefix: %q", m.toastText)
		}

		newDir := t.TempDir()
		m = sendKey(t, m, press(tea.KeyEscape))
		m = typeText(t, m, "/project relocate "+newDir)
		m = sendKey(t, m, press(tea.KeyEnter))

		if m.toastLevel != toastWarn {
			t.Fatalf("expected warning toast when trust cleared, got level=%v text=%q", m.toastLevel, m.toastText)
		}
		for _, want := range []string{"repo script", "workflow trigger", "xocode project trust " + string(fb.projects[0].ID)} {
			if !strings.Contains(m.toastText, want) {
				t.Fatalf("expected %q in relocation trust toast, got %q", want, m.toastText)
			}
		}
		if got := m.findProject(fb.projects[0].ID).WorkspaceRoot; got != filepath.Clean(newDir) {
			t.Fatalf("WorkspaceRoot after relocate = %q, want %q", got, filepath.Clean(newDir))
		}
		if m.isProjectWorkspaceMissing(*m.findProject(fb.projects[0].ID)) {
			t.Fatalf("expected project health updated to reachable after relocate")
		}
		assertScreen(t, m, nil, []string{"Workspace missing"})
	})

	t.Run("opening a thread in a missing workspace project shows warning in thread header", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.projects[0].WorkspaceRoot = "/missing/thread-root"
		fb.missingProjects = map[domain.ProjectID]bool{fb.projects[0].ID: true}

		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = showThread(t, fb, m, func(*domain.ThreadProjection) {})
		assertScreen(t, m, []string{"workspace missing", "/project relocate"}, nil)
	})
}

func TestInlineTranscriptFindAndGlobalSearchHandoff(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	run1 := domain.RunID("run_1")
	run2 := domain.RunID("run_2")
	fb.threads["thr_1"].Runs = []domain.Run{{ID: run1, ThreadID: "thr_1", Status: domain.RunStatusCompleted, RequestedAt: now}}
	fb.threads["thr_1"].TurnItems = []domain.TurnItem{
		{ID: "r1", Type: domain.TurnItemAssistantMessage, ThreadID: "thr_1", RunID: &run1, Status: domain.TurnItemStatusCompleted, Text: "Active thread alpha_match line"},
		{ID: "t1", Type: domain.TurnItemDynamicTool, ThreadID: "thr_1", RunID: &run1, Status: domain.TurnItemStatusCompleted, ToolName: "check", Output: "Hidden tool alpha_match output"},
	}

	var longShell []string
	longShell = append(longShell, "deep_handoff_needle in early shell output")
	for i := range 16 {
		longShell = append(longShell, fmt.Sprintf("output line %02d", i))
	}
	longShell = append(longShell, "second deep_handoff_needle near end")

	fb.threads["thr_2"] = &domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_2", ProjectID: "proj_1", Title: "Target Thread", CreatedAt: now, UpdatedAt: now},
		Runs:   []domain.Run{{ID: run2, ThreadID: "thr_2", Status: domain.RunStatusCompleted, RequestedAt: now}},
		TurnItems: []domain.TurnItem{
			{ID: "r2", Type: domain.TurnItemAssistantMessage, ThreadID: "thr_2", RunID: &run2, Status: domain.TurnItemStatusCompleted, Text: "Intro message before shell"},
			{ID: "cmd_2", Type: domain.TurnItemCommandExecution, ThreadID: "thr_2", RunID: &run2, Status: domain.TurnItemStatusCompleted, Command: "go test ./...", Output: strings.Join(longShell, "\n")},
		},
		UpdatedAt: now,
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	// Opening in-thread find via ctrl+f opens the inline find bar without opening the cross-thread switcher modal.
	m = sendKey(t, m, tea.KeyPressMsg{Code: 'f', Mod: tea.ModCtrl})
	if len(m.dialogs) != 0 {
		t.Fatalf("expected ctrl+f not to open a modal dialog, got %d dialogs", len(m.dialogs))
	}
	if !m.timeline.FindOpen() {
		t.Fatal("expected ctrl+f to open inline transcript find bar")
	}
	m = typeText(t, m, "alpha_match")
	if q, cur, total := m.timeline.FindStatus(); q != "alpha_match" || cur != 1 || total != 2 {
		t.Fatalf("FindStatus() = (%q, %d, %d), want (alpha_match, 1, 2)", q, cur, total)
	}
	// Stepping onto the second match auto-expands the collapsed tool block.
	m = sendKey(t, m, press(tea.KeyEnter))
	if _, cur, total := m.timeline.FindStatus(); cur != 2 || total != 2 {
		t.Fatalf("after Enter FindStatus() = (%d, %d), want (2, 2)", cur, total)
	}
	assertScreen(t, m, []string{"2/2", "Hidden tool alpha_match output"}, nil)

	// Closing inline find bar returns to normal thread view.
	m = sendKey(t, m, press(tea.KeyEscape))
	if m.timeline.FindOpen() {
		t.Fatal("expected Esc to close inline find bar")
	}

	// Cross-thread switcher shortcut (ctrl+o) still works and hands off selected hit into thr_2's inline find bar.
	m = sendKey(t, m, tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if len(m.dialogs) == 0 {
		t.Fatal("expected ctrl+o to open cross-thread switcher")
	}
	m = typeText(t, m, "deep_handoff_needle")
	m = drainMsg(t, m, searchResult{
		revision: m.search.revision,
		page: orchestrator.SearchPage{
			Matches: []orchestrator.ThreadSearchMatch{{
				ThreadID:  "thr_2",
				ProjectID: "proj_1",
				Title:     "Target Thread",
				Source:    "shell",
				MessageID: "cmd_2",
				Snippet:   "deep_handoff_needle in early shell output",
			}},
		},
	})
	m = sendKey(t, m, press(tea.KeyEnter))

	if m.activeThreadID != "thr_2" {
		t.Fatalf("activeThreadID = %q, want thr_2", m.activeThreadID)
	}
	if !m.timeline.FindOpen() {
		t.Fatal("expected global search hit handoff to open inline find bar on thr_2")
	}
	if q, cur, total := m.timeline.FindStatus(); q != "deep_handoff_needle" || cur != 1 || total != 2 {
		t.Fatalf("handoff FindStatus() = (%q, %d, %d), want (deep_handoff_needle, 1, 2)", q, cur, total)
	}
	assertScreen(t, m, []string{"deep_handoff_needle", "1/2", "deep_handoff_needle in early shell output"}, nil)

	// Stepping with 'n' immediately advances to the second match in navigate mode.
	m = sendKey(t, m, tea.KeyPressMsg{Code: 'n', Text: "n"})
	if _, cur, total := m.timeline.FindStatus(); cur != 2 || total != 2 {
		t.Fatalf("after 'n' FindStatus() = (%d, %d), want (2, 2)", cur, total)
	}
}

func TestResolveBulkThreadActionsEligibilityAndCounts(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()

	mixed := []domain.ThreadShell{
		{ID: "thr_1", Pinned: true, Settled: false},
		{ID: "thr_2", Pinned: false, Settled: true},
		{ID: "thr_3", Pinned: false, Settled: false, ArchivedAt: &now},
	}
	unread := map[domain.ThreadID]bool{"thr_1": true}
	plan := resolveBulkThreadActions(mixed, unread)

	if plan.pin == nil || !plan.pin.setValue || !slices.Equal(plan.pin.threadIDs, []domain.ThreadID{"thr_2", "thr_3"}) || plan.pin.title != "Pin 2 threads" {
		t.Fatalf("unexpected mixed pin plan: %+v", plan.pin)
	}
	if plan.settle == nil || !plan.settle.setValue || !slices.Equal(plan.settle.threadIDs, []domain.ThreadID{"thr_1", "thr_3"}) || plan.settle.title != "Settle 2 threads" {
		t.Fatalf("unexpected mixed settle plan: %+v", plan.settle)
	}
	if plan.archive == nil || !plan.archive.setValue || !slices.Equal(plan.archive.threadIDs, []domain.ThreadID{"thr_1", "thr_2"}) || plan.archive.title != "Archive 2 threads" {
		t.Fatalf("unexpected mixed archive plan: %+v", plan.archive)
	}
	if plan.read == nil || plan.read.inboxAction != domain.CmdThreadReadMark || !slices.Equal(plan.read.threadIDs, []domain.ThreadID{"thr_1"}) || plan.read.title != "Mark 1 thread read" {
		t.Fatalf("unexpected mixed read plan: %+v", plan.read)
	}
	if plan.delete == nil || !plan.delete.isDelete || !slices.Equal(plan.delete.threadIDs, []domain.ThreadID{"thr_1", "thr_2", "thr_3"}) || plan.delete.title != "Delete 3 threads" {
		t.Fatalf("unexpected mixed delete plan: %+v", plan.delete)
	}

	uniform := []domain.ThreadShell{
		{ID: "thr_a", Pinned: true, Settled: true, ArchivedAt: &now},
		{ID: "thr_b", Pinned: true, Settled: true, ArchivedAt: &now},
	}
	uplan := resolveBulkThreadActions(uniform, nil)
	if uplan.pin == nil || uplan.pin.setValue || uplan.pin.title != "Unpin 2 threads" {
		t.Fatalf("unexpected uniform pin plan: %+v", uplan.pin)
	}
	if uplan.settle == nil || uplan.settle.setValue || uplan.settle.title != "Reactivate 2 threads" {
		t.Fatalf("unexpected uniform settle plan: %+v", uplan.settle)
	}
	if uplan.archive == nil || uplan.archive.setValue || uplan.archive.title != "Unarchive 2 threads" {
		t.Fatalf("unexpected uniform archive plan: %+v", uplan.archive)
	}
	if uplan.read == nil || uplan.read.inboxAction != domain.CmdThreadMarkUnread || uplan.read.title != "Mark 2 threads unread" {
		t.Fatalf("unexpected uniform read plan: %+v", uplan.read)
	}
	for _, act := range uplan.list() {
		if act.key == "rename" || act.key == "tags" {
			t.Fatalf("bulk actions must not include %q", act.key)
		}
	}
}

func TestThreadSwitcherMultiSelectBulkActionsAndDeleteConfirm(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.threads["thr_2"] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_2",
			ProjectID:          "prj_1",
			Title:              "Second thread",
			ProviderInstanceID: "claude",
			Lineage:            domain.ThreadLineage{RootThreadID: "thr_2"},
			CreatedAt:          now.Add(-2 * time.Hour),
			UpdatedAt:          now.Add(-2 * time.Minute),
		},
	}
	fb.threads["thr_3"] = &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_3",
			ProjectID:          "prj_1",
			Title:              "Third thread",
			ProviderInstanceID: "claude",
			Lineage:            domain.ThreadLineage{RootThreadID: "thr_3"},
			CreatedAt:          now.Add(-3 * time.Hour),
			UpdatedAt:          now.Add(-3 * time.Minute),
		},
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	m, _ = m.openThreads()
	m = sendKey(t, m, press('s', tea.ModAlt))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('s', tea.ModAlt))

	switcher := m.dialogs[len(m.dialogs)-1].(listDialog)
	if switcher.SelectedCount() != 2 {
		t.Fatalf("expected 2 selected threads, got %d", switcher.SelectedCount())
	}

	m = sendKey(t, m, press('m', tea.ModAlt))
	if len(m.dialogs) < 2 || m.dialogs[len(m.dialogs)-1].Title() != "Thread actions" {
		t.Fatalf("expected Thread actions dialog to open, trail=%v", m.dialogTrail())
	}
	actionsPlain := ansi.Strip(m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content)
	for _, forbidden := range []string{"Rename thread", "Edit tags"} {
		if strings.Contains(actionsPlain, forbidden) {
			t.Fatalf("bulk actions menu must not include %q:\n%s", forbidden, actionsPlain)
		}
	}
	for _, want := range []string{"Pin 2 threads", "Settle 2 threads", "Archive 2 threads", "Delete 2 threads"} {
		if !strings.Contains(actionsPlain, want) {
			t.Fatalf("bulk actions menu missing %q:\n%s", want, actionsPlain)
		}
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) < 3 || m.dialogs[len(m.dialogs)-1].Title() != "Delete 2 threads?" {
		t.Fatalf("expected bulk delete confirmation dialog, trail=%v", m.dialogTrail())
	}
	confirmPlain := strings.Join(strings.Fields(ansi.Strip(m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()).Content)), " ")
	if !strings.Contains(confirmPlain, "2 selected threads") || !strings.Contains(confirmPlain, "cannot be undone") {
		t.Fatalf("bulk delete confirm must state exact count and irreversibility:\n%s", confirmPlain)
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if switcherAfter, ok := m.dialogs[0].(listDialog); ok && switcherAfter.SelectedCount() != 0 {
		t.Fatalf("expected switcher selection to clear after bulk delete, got %d", switcherAfter.SelectedCount())
	}
	if _, exists := fb.threads["thr_1"]; exists {
		t.Fatalf("expected thr_1 to be deleted")
	}
	if _, exists := fb.threads["thr_2"]; exists {
		t.Fatalf("expected thr_2 to be deleted")
	}
	if _, exists := fb.threads["thr_3"]; !exists {
		t.Fatalf("expected unselected thr_3 to remain")
	}

	m, _ = m.finishBulkThreadAction(bulkThreadActionMsg{
		verb:      "Archived",
		succeeded: []domain.ThreadID{"thr_3"},
		failed:    []bulkThreadFailure{{threadID: "thr_missing", err: errors.New("not found")}},
	})
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "thr_3") || !strings.Contains(m.toastText, "thr_missing") {
		t.Fatalf("partial failure toast must report succeeded and failed thread IDs, got level=%v text=%q", m.toastLevel, m.toastText)
	}
}
