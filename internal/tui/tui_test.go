package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// fakeBackend is a rich, thread-safe in-memory Backend used by headless Bubble Tea tests.
type fakeBackend struct {
	mu sync.Mutex

	projects  []domain.Project
	threads   map[domain.ThreadID]*domain.ThreadProjection
	providers []provider.ProbeResult
	workflows map[domain.ProjectID][]WorkflowOverview
	diffs     map[domain.CheckpointID]*checkpoint.DiffResult
	thrDiffs  map[domain.ThreadID]*checkpoint.DiffResult

	// Recorded calls for assertions
	sentMessages       []SendMessageInput
	interruptedRuns    []domain.RunID
	stoppedThreads     []domain.ThreadID
	runtimeModeSets    []domain.RuntimeMode
	interactionSets    []domain.InteractionMode
	modelSelections    []domain.ModelSelection
	providerSwitches   []domain.ModelSelection
	forkInputs         []ForkThreadInput
	createdInputs      []CreateThreadInput
	requestResponses   []RespondRuntimeRequestInput
	dismissedRequests  []domain.RuntimeRequestID
	rollbackInputs     []RollbackCheckpointInput
	answeredAsks       []AnswerWorkflowAskInput
	resumedWorkflows   []domain.WorkflowRunID
	archivedThreads    []domain.ThreadID
	deletedThreads     []domain.ThreadID
	diffCheckpointHits []domain.CheckpointID
	diffThreadHits     []domain.ThreadID

	// Subscription channels
	subs []chan Event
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

	// Subagent child thread should NOT appear in main sidebar thread list.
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
				Patch:           "diff --git a/internal/tui/backend.go b/internal/tui/backend.go\n@@ -0,0 +1,3 @@\n+package tui\n+// backend\n",
			},
			cp2ID: {
				FromRef:         "refs/xocode/checkpoints/thr_1/0",
				ToRef:           "refs/xocode/checkpoints/thr_1/1",
				Files:           []checkpoint.FileDiffStat{{Path: "internal/tui/app.go", Status: checkpoint.FileModified, Insertions: 45, Deletions: 12}},
				TotalInsertions: 45,
				TotalDeletions:  12,
				Patch:           "diff --git a/internal/tui/app.go b/internal/tui/app.go\n@@ -10,3 +10,4 @@\n-oldLine()\n+newLine()\n+extraLine()\n",
			},
		},
		thrDiffs: map[domain.ThreadID]*checkpoint.DiffResult{
			"thr_1": {
				FromRef:         "refs/xocode/checkpoints/thr_1/0",
				ToRef:           "refs/xocode/checkpoints/thr_1/1",
				Files:           []checkpoint.FileDiffStat{{Path: "internal/tui/app.go", Status: checkpoint.FileModified, Insertions: 45, Deletions: 12}},
				TotalInsertions: 45,
				TotalDeletions:  12,
				Patch:           "diff --git a/internal/tui/app.go b/internal/tui/app.go\n@@ -1,2 +1,2 @@\n-before\n+after\n",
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
	}, nil
}

func (f *fakeBackend) GetThread(_ context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	return *p, nil
}

func (f *fakeBackend) CreateThread(_ context.Context, input CreateThreadInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
			Lineage:            domain.ThreadLineage{RootThreadID: id},
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}
	f.threads[id] = proj
	return *proj, nil
}

func (f *fakeBackend) ArchiveThread(_ context.Context, threadID domain.ThreadID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archivedThreads = append(f.archivedThreads, threadID)
	if p, ok := f.threads[threadID]; ok {
		now := time.Now().UTC()
		p.Thread.ArchivedAt = &now
	}
	return nil
}

func (f *fakeBackend) UnarchiveThread(_ context.Context, threadID domain.ThreadID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.threads[threadID]; ok {
		p.Thread.ArchivedAt = nil
	}
	return nil
}

func (f *fakeBackend) DeleteThread(_ context.Context, threadID domain.ThreadID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedThreads = append(f.deletedThreads, threadID)
	delete(f.threads, threadID)
	return nil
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
		title = src.Thread.Title + " (fork)"
	}
	now := time.Now().UTC()
	cp := *src
	cp.Thread.ID = id
	cp.Thread.Title = title
	cp.Thread.ForkedFrom = &domain.ThreadForkOrigin{Type: "latest_stable", ThreadID: input.SourceThreadID}
	cp.Thread.UpdatedAt = now
	cp.UpdatedAt = now
	f.threads[id] = &cp
	return cp, nil
}

func (f *fakeBackend) SwitchProvider(_ context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.providerSwitches = append(f.providerSwitches, selection)
	if p, ok := f.threads[threadID]; ok {
		p.Thread.ProviderInstanceID = selection.InstanceID
		p.Thread.ModelSelection = selection
	}
	return nil
}

func (f *fakeBackend) SetModelSelection(_ context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelSelections = append(f.modelSelections, selection)
	if p, ok := f.threads[threadID]; ok {
		p.Thread.ModelSelection = selection
	}
	return nil
}

func (f *fakeBackend) SetRuntimeMode(_ context.Context, threadID domain.ThreadID, mode domain.RuntimeMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runtimeModeSets = append(f.runtimeModeSets, mode)
	if p, ok := f.threads[threadID]; ok {
		p.Thread.RuntimeMode = mode
	}
	return nil
}

func (f *fakeBackend) SetInteractionMode(_ context.Context, threadID domain.ThreadID, mode domain.InteractionMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interactionSets = append(f.interactionSets, mode)
	if p, ok := f.threads[threadID]; ok {
		p.Thread.InteractionMode = mode
	}
	return nil
}

func (f *fakeBackend) SendMessage(_ context.Context, input SendMessageInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentMessages = append(f.sentMessages, input)
	if p, ok := f.threads[input.ThreadID]; ok {
		intent := domain.InputIntentTurnStart
		if input.DispatchMode == domain.DispatchQueueAfterActive {
			intent = domain.InputIntentQueuedTurn
			p.Runs = append(p.Runs, domain.Run{
				ID:       domain.RunID(fmt.Sprintf("run_q_%d", len(f.sentMessages))),
				ThreadID: input.ThreadID,
				Ordinal:  len(p.Runs) + 1,
				Status:   domain.RunStatusQueued,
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

func (f *fakeBackend) InterruptRun(_ context.Context, _ domain.ThreadID, runID domain.RunID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interruptedRuns = append(f.interruptedRuns, runID)
	return nil
}

func (f *fakeBackend) StopThread(_ context.Context, threadID domain.ThreadID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stoppedThreads = append(f.stoppedThreads, threadID)
	return nil
}

func (f *fakeBackend) RespondRuntimeRequest(_ context.Context, input RespondRuntimeRequestInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requestResponses = append(f.requestResponses, input)
	if p, ok := f.threads[input.ThreadID]; ok {
		for i := range p.RuntimeRequests {
			if p.RuntimeRequests[i].ID == input.RequestID {
				p.RuntimeRequests[i].Status = domain.RuntimeRequestResolved
				p.RuntimeRequests[i].Decision = input.Decision
				p.RuntimeRequests[i].Feedback = input.Feedback
				p.RuntimeRequests[i].Answers = input.Answers
			}
		}
	}
	return nil
}

func (f *fakeBackend) DismissRuntimeRequest(_ context.Context, threadID domain.ThreadID, requestID domain.RuntimeRequestID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dismissedRequests = append(f.dismissedRequests, requestID)
	if p, ok := f.threads[threadID]; ok {
		for i := range p.RuntimeRequests {
			if p.RuntimeRequests[i].ID == requestID {
				p.RuntimeRequests[i].Status = domain.RuntimeRequestCancelled
			}
		}
	}
	return nil
}

func (f *fakeBackend) ListCheckpoints(_ context.Context, threadID domain.ThreadID) ([]domain.Checkpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return nil, errors.New("thread not found")
	}
	return append([]domain.Checkpoint(nil), p.Checkpoints...), nil
}

func (f *fakeBackend) DiffCheckpoint(_ context.Context, _ domain.ThreadID, cpID domain.CheckpointID) (*checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffCheckpointHits = append(f.diffCheckpointHits, cpID)
	d, ok := f.diffs[cpID]
	if !ok {
		return &checkpoint.DiffResult{}, nil
	}
	return d, nil
}

func (f *fakeBackend) DiffThread(_ context.Context, threadID domain.ThreadID) (*checkpoint.DiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffThreadHits = append(f.diffThreadHits, threadID)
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
	return nil
}

func (f *fakeBackend) ListProviders(context.Context) ([]provider.ProbeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.ProbeResult(nil), f.providers...), nil
}

func (f *fakeBackend) DiscoverProviderModels(context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(f.providers))
	for _, p := range f.providers {
		out[p.InstanceID] = p
	}
	return out
}

func (f *fakeBackend) DefaultConfig() config.Config {
	return config.DefaultConfig("")
}

func (f *fakeBackend) RenameThread(_ context.Context, threadID domain.ThreadID, title string) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	p.Thread.Title = strings.TrimSpace(title)
	return *p, nil
}

func (f *fakeBackend) SetThreadPinned(_ context.Context, threadID domain.ThreadID, pinned bool) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	if pinned {
		now := time.Now().UTC()
		p.Thread.PinnedAt = &now
	} else {
		p.Thread.PinnedAt = nil
	}
	return *p, nil
}

func (f *fakeBackend) SetThreadSettled(_ context.Context, threadID domain.ThreadID, settled bool) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	if settled {
		now := time.Now().UTC()
		p.Thread.SettledAt = &now
	} else {
		p.Thread.SettledAt = nil
	}
	return *p, nil
}

func (f *fakeBackend) MarkThreadRead(_ context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	now := time.Now().UTC()
	p.Thread.LastReadAt = &now
	return *p, nil
}

func (f *fakeBackend) CancelQueuedRun(_ context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	for i := range p.Runs {
		if p.Runs[i].ID == runID {
			p.Runs[i].Status = domain.RunStatusCancelled
		}
	}
	return *p, nil
}

func (f *fakeBackend) EditQueuedRun(_ context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[input.ThreadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", input.ThreadID)
	}
	return *p, nil
}

func (f *fakeBackend) PromoteQueuedRunToSteer(_ context.Context, threadID domain.ThreadID, queuedRunID domain.RunID, _ domain.RunID) (domain.ThreadProjection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.threads[threadID]
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s not found", threadID)
	}
	for i := range p.Runs {
		if p.Runs[i].ID == queuedRunID {
			p.Runs[i].Status = domain.RunStatusCancelled
		}
	}
	return *p, nil
}

func (f *fakeBackend) InspectWorkspaceGit(_ context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error) {
	return checkpoint.WorkspaceGitStatus{RepoRoot: workdir}, nil
}

func (f *fakeBackend) UncommittedDiff(_ context.Context, _ string) (checkpoint.DiffResult, error) {
	return checkpoint.DiffResult{}, nil
}

func (f *fakeBackend) BranchDiff(_ context.Context, _, baseRef string) (checkpoint.DiffResult, error) {
	return checkpoint.DiffResult{FromRef: baseRef, ToRef: "HEAD"}, nil
}

func (f *fakeBackend) RecentCommits(_ context.Context, _ string, _ int) ([]checkpoint.GitCommitSummary, error) {
	return nil, nil
}

func (f *fakeBackend) CommitDiff(_ context.Context, _, sha string) (checkpoint.DiffResult, error) {
	return checkpoint.DiffResult{ToRef: sha}, nil
}

func (f *fakeBackend) ListBranches(_ context.Context, _ string) ([]string, error) {
	return []string{"main"}, nil
}

func (f *fakeBackend) ListWorkflows(_ context.Context, projectID domain.ProjectID) ([]WorkflowOverview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowOverview(nil), f.workflows[projectID]...), nil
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

func (f *fakeBackend) Subscribe(context.Context) (<-chan Event, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

// --- Headless Bubble Tea test driver helpers ---

func runCmd(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	// Run with a short timeout so cursor.Blink timers don't stall headless test steps.
	done := make(chan tea.Msg, 1)
	go func() {
		done <- cmd()
	}()
	select {
	case msg := <-done:
		return drainMsg(t, m, msg)
	case <-time.After(15 * time.Millisecond):
		return m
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
	// When subscribedMsg is processed, Update returns waitForEventCmd(ch) which blocks
	// until an event arrives. Do not spawn a stray goroutine on it during headless setup;
	// tests drive waitForEventCmd explicitly when testing live events.
	if _, isSub := msg.(subscribedMsg); isSub {
		next, _ := m.Update(msg)
		return next.(Model)
	}
	next, cmd := m.Update(msg)
	m = next.(Model)
	if cmd != nil {
		return runCmd(t, m, cmd)
	}
	return m
}

func sendKey(t *testing.T, m Model, key tea.KeyMsg) Model {
	t.Helper()
	next, cmd := m.Update(key)
	m = next.(Model)
	return runCmd(t, m, cmd)
}

func typeText(t *testing.T, m Model, s string) Model {
	t.Helper()
	for _, r := range s {
		m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return m
}

func bootModel(t *testing.T, fb *fakeBackend, width, height int) Model {
	t.Helper()
	m := NewModel(fb)
	next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = next.(Model)
	m = runCmd(t, m, m.Init())
	return m
}

// --- Tests ---

func TestStartupLoadThreadSelectionAndResponsiveResize(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected active thread thr_1, got %q", m.ActiveThreadID())
	}

	viewWide := m.View()
	for _, want := range []string{"XOCODE", "Implement TUI", "Fix SQLite WAL lock", "feat/tui", "Build the Bubble Tea TUI layout", "CHECKPOINTS"} {
		if !strings.Contains(viewWide, want) {
			t.Errorf("wide view missing expected text %q", want)
		}
	}
	if strings.Contains(viewWide, "Hidden Subagent Thread") {
		t.Errorf("subagent child thread should be hidden from primary sidebar list")
	}

	// Select second thread via sidebar navigation.
	m.setFocus(FocusSidebar)
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected thread switch to thr_2, got %q", m.ActiveThreadID())
	}
	if !strings.Contains(m.View(), "SQLite busy_timeout increased") {
		t.Errorf("expected thr_2 timeline message after selection")
	}

	// Responsive resize checks: wide (160x45), medium (100x30), narrow (80x24), tiny (44x14).
	sizes := [][2]int{{160, 45}, {100, 30}, {80, 24}, {44, 14}}
	for _, sz := range sizes {
		next, _ := m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		m = next.(Model)
		v := m.View()
		if strings.TrimSpace(v) == "" {
			t.Fatalf("empty view at size %dx%d", sz[0], sz[1])
		}
		if sz[0] < 90 && (m.showSidebar || m.showInspector) {
			t.Errorf("expected sidebar & inspector auto-collapsed at narrow width %d", sz[0])
		}
		if h := lipgloss.Height(v); h > sz[1]+4 {
			t.Errorf("view height %d significantly exceeded terminal height %d at %dx%d", h, sz[1], sz[0], sz[1])
		}
	}
}

func TestLiveStreamingEventUpdatesTimelineAndBadges(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	// Push live streaming projection update through Subscribe channel.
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

	// Receive the event through waitForEventCmd from the live subscription channel.
	ch := m.sub.channel()
	if ch == nil {
		t.Fatalf("expected active subscription channel")
	}
	evMsg := waitForEventCmd(ch)()
	next, _ := m.Update(evMsg)
	m = next.(Model)

	view := m.View()
	if !strings.Contains(view, "Streaming delta: refactoring viewport render loop...") {
		t.Errorf("expected streaming text in timeline view")
	}
	if !strings.Contains(view, "running") {
		t.Errorf("expected running status pill after live update")
	}
	if !strings.Contains(view, "streaming") {
		t.Errorf("expected streaming pill on active assistant card")
	}
}

func TestSendMessageSlashCommandsQueueingAndSteering(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	// 1. Send normal message when idle -> DispatchStartImmediately.
	m = typeText(t, m, "Add unit tests for parser")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].DispatchMode != domain.DispatchStartImmediately {
		t.Fatalf("expected 1 immediate message, got %+v", fb.sentMessages)
	}

	// 2. Simulate active run on backend -> normal message should queue, /steer should steer, /stop should interrupt.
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

	m = typeText(t, m, "Follow up after this turn")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.sentMessages) != 2 || fb.sentMessages[1].DispatchMode != domain.DispatchQueueAfterActive {
		t.Fatalf("expected queued message while active run, got %+v", fb.sentMessages)
	}

	// Reload projection to verify queued-message badge renders.
	m = runCmd(t, m, m.loadThreadCmd(m.ActiveThreadID()))
	if !strings.Contains(m.View(), "Queued: 1") {
		t.Errorf("expected Queued: 1 badge in composer view")
	}

	// /steer
	m = typeText(t, m, "/steer focus on edge cases first")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.sentMessages) != 3 || fb.sentMessages[2].DispatchMode != domain.DispatchSteerActive || fb.sentMessages[2].Text != "focus on edge cases first" {
		t.Fatalf("expected steer dispatch, got %+v", fb.sentMessages)
	}

	// /stop
	m = typeText(t, m, "/stop enough for now")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.interruptedRuns) != 1 || fb.interruptedRuns[0] != activeRunID {
		t.Fatalf("expected interrupt on %s, got %+v", activeRunID, fb.interruptedRuns)
	}

	// /mode (both runtime mode & interaction mode)
	m = typeText(t, m, "/mode auto-edit")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.runtimeModeSets) != 1 || fb.runtimeModeSets[0] != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("expected RuntimeModeAutoAcceptEdits, got %+v", fb.runtimeModeSets)
	}

	m = typeText(t, m, "/mode plan")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.interactionSets) != 1 || fb.interactionSets[0] != domain.InteractionModePlan {
		t.Fatalf("expected InteractionModePlan, got %+v", fb.interactionSets)
	}

	// /model & /provider
	m = typeText(t, m, "/model claude-opus-4")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "claude-opus-4" {
		t.Fatalf("expected model switch to claude-opus-4, got %+v", fb.modelSelections)
	}

	m = typeText(t, m, "/provider codex gpt-5-codex")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.providerSwitches) != 1 || fb.providerSwitches[0].InstanceID != "codex" || fb.providerSwitches[0].Model != "gpt-5-codex" {
		t.Fatalf("expected provider switch to codex/gpt-5-codex, got %+v", fb.providerSwitches)
	}

	// /diff opens inspector and loads thread diff
	m = typeText(t, m, "/diff")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.diffThreadHits) == 0 {
		t.Fatalf("expected /diff to invoke DiffThread")
	}
	if !strings.Contains(m.View(), "+after") {
		t.Errorf("expected unified diff content in inspector view")
	}

	// /help opens help overlay and Esc closes it
	m = typeText(t, m, "/help")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Overlay() != OverlayHelp || !strings.Contains(m.View(), "XOCODE SHORTCUTS") {
		t.Fatalf("expected OverlayHelp rendered")
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.Overlay() != OverlayNone {
		t.Fatalf("expected OverlayHelp closed on Esc")
	}

	// /fork creates and switches to forked thread
	m = typeText(t, m, "/fork experiment branch")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.forkInputs) != 1 || fb.forkInputs[0].Title != "experiment branch" {
		t.Fatalf("expected fork call, got %+v", fb.forkInputs)
	}
	if m.ActiveThreadID() != "thr_fork_1" {
		t.Fatalf("expected active thread switched to thr_fork_1, got %q", m.ActiveThreadID())
	}
}

func TestInteractiveApprovalAndStructuredQuestionFlows(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	// 1. Approval request with option selection + feedback.
	approvalReq := domain.RuntimeRequest{
		ID:       "req_approve_1",
		ThreadID: "thr_1",
		NodeID:   "nod_1",
		Kind:     domain.RequestKindCommand,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Allow running `rm -rf tmp/`?",
		Reason:   "Clean temporary build files",
		Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalAcceptForSession, Label: "Allow session"},
			{Decision: domain.ApprovalDecline, Label: "Deny"},
		},
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:             "live",
			SupportsFeedback: true,
		},
	}

	proj := *m.ActiveProjection()
	proj.RuntimeRequests = []domain.RuntimeRequest{approvalReq}
	m, _ = m.applyThreadProjection(proj, false)

	if m.Focus() != FocusRuntimeRequest {
		t.Fatalf("expected auto-focus on pending runtime request, got %v", m.Focus())
	}
	view := m.View()
	if !strings.Contains(view, "APPROVAL REQUIRED") || !strings.Contains(view, "Allow running") {
		t.Errorf("expected inline approval card rendered in timeline")
	}

	// Move right to "Allow session", add feedback, and press Enter.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRight})
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'f'}})
	m = typeText(t, m, "only inside tmp")
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(fb.requestResponses) != 1 {
		t.Fatalf("expected 1 runtime request response, got %d", len(fb.requestResponses))
	}
	resp := fb.requestResponses[0]
	if resp.RequestID != "req_approve_1" || resp.Decision == nil || *resp.Decision != domain.ApprovalAcceptForSession {
		t.Fatalf("unexpected approval decision: %+v", resp)
	}
	if resp.Feedback != "only inside tmp" {
		t.Fatalf("unexpected approval feedback: %q", resp.Feedback)
	}

	// 2. Structured agent question (user_input).
	questionReq := domain.RuntimeRequest{
		ID:       "req_question_1",
		ThreadID: "thr_1",
		NodeID:   "nod_2",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Prompt:   "Clarify architecture choice",
		Questions: []domain.UserInputQuestion{
			{
				ID:       "q_storage",
				Header:   "Storage Engine",
				Question: "Which storage backend should be used?",
				Options: []domain.UserInputQuestionOption{
					{Label: "SQLite WAL", Value: "sqlite", Description: "Pure Go"},
					{Label: "Postgres", Value: "postgres", Description: "External DB"},
				},
			},
		},
	}
	proj2 := *m.ActiveProjection()
	proj2.RuntimeRequests = []domain.RuntimeRequest{questionReq}
	m, _ = m.applyThreadProjection(proj2, false)

	if !strings.Contains(m.View(), "AGENT QUESTION") || !strings.Contains(m.View(), "SQLite WAL") {
		t.Errorf("expected inline structured question card in timeline")
	}

	// Select second option ("postgres") and submit with Enter.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(fb.requestResponses) != 2 {
		t.Fatalf("expected 2nd runtime request response, got %d", len(fb.requestResponses))
	}
	qResp := fb.requestResponses[1]
	if qResp.RequestID != "req_question_1" || qResp.Answers["q_storage"] != "postgres" {
		t.Fatalf("unexpected question answers: %+v", qResp.Answers)
	}
}

func TestInspectorCheckpointDiffRollbackAndWorkflows(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	// Inspector starts on Checkpoints tab and auto-loaded checkpoint #0 diff.
	if len(fb.diffCheckpointHits) == 0 {
		t.Fatalf("expected initial checkpoint diff load")
	}

	// Focus inspector, move down to checkpoint #1, verify diff updates, then press 'r' to rollback.
	m.setFocus(FocusInspector)
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if !strings.Contains(m.View(), "+newLine()") {
		t.Errorf("expected checkpoint #1 unified diff patch in inspector")
	}

	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	if m.Overlay() != OverlayRollbackConfirm {
		t.Fatalf("expected OverlayRollbackConfirm, got %v", m.Overlay())
	}
	if !strings.Contains(m.View(), "COORDINATED ROLLBACK") {
		t.Errorf("expected rollback confirmation dialog")
	}

	// Confirm rollback.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.rollbackInputs) != 1 || fb.rollbackInputs[0].CheckpointID != "chk_2" || !fb.rollbackInputs[0].RestoreFiles {
		t.Fatalf("unexpected rollback dispatch: %+v", fb.rollbackInputs)
	}

	// Verify capability-driven refusal when provider cannot roll back conversation.
	m = typeText(t, m, "") // no-op
	_ = fb.SwitchProvider(context.Background(), "thr_1", domain.ModelSelection{InstanceID: "acp-local", Model: "acp-default"})
	m = runCmd(t, m, m.loadThreadCmd("thr_1"))
	m.setFocus(FocusInspector)
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	if !strings.Contains(m.View(), "Provider does not support conversation rollback") {
		t.Errorf("expected honest capability warning when provider cannot roll back conversation")
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.rollbackInputs) != 1 {
		t.Fatalf("rollback must be blocked when provider lacks conversation rollback capability")
	}

	// Switch to Info (2), Subagents (3), Workflows (4) tabs and verify content + Ask answering.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	infoView := m.View()
	if !strings.Contains(infoView, "TOKEN USAGE") || !strings.Contains(infoView, "CAPABILITIES") {
		t.Errorf("expected token usage and capabilities on Info tab")
	}

	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	if !strings.Contains(m.View(), "Verifier Agent") {
		t.Errorf("expected subagent listed on Subagents tab")
	}

	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}})
	wfView := m.View()
	if !strings.Contains(wfView, "Release Verification") || !strings.Contains(wfView, "Ship release v1.0.0?") {
		t.Errorf("expected workflow run & open ask on Workflows tab")
	}
	// Answer open ask (default choice "ship") and resume workflow.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(fb.answeredAsks) != 1 || fb.answeredAsks[0].Choice != "ship" {
		t.Fatalf("expected workflow ask answered with 'ship', got %+v", fb.answeredAsks)
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'R'}})
	if len(fb.resumedWorkflows) != 1 || fb.resumedWorkflows[0] != "wfr_1" {
		t.Fatalf("expected workflow wfr_1 resumed, got %+v", fb.resumedWorkflows)
	}
}

func TestCommandPaletteToolToggleAndNewThreadModal(t *testing.T) {
	fb := newFakeBackend()
	m := bootModel(t, fb, 160, 45)
	defer m.Close()

	// Tool output starts collapsed and expands on Ctrl+E.
	if strings.Contains(m.View(), "internal/domain 0.142s") {
		t.Errorf("expected tool stdout collapsed by default")
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlE})
	if !strings.Contains(m.View(), "internal/domain 0.142s") {
		t.Errorf("expected tool stdout visible after Ctrl+E expand")
	}

	// Command Palette (Ctrl+K): fuzzy filter to thr_2 ("SQLite") and jump.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlK})
	if m.Overlay() != OverlayPalette {
		t.Fatalf("expected OverlayPalette, got %v", m.Overlay())
	}
	m = typeText(t, m, "SQLite")
	if !strings.Contains(m.View(), "Fix SQLite WAL lock") {
		t.Errorf("expected palette fuzzy filter to match Fix SQLite WAL lock")
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Overlay() != OverlayNone {
		t.Fatalf("expected palette closed after Enter")
	}
	if m.ActiveThreadID() != "thr_2" {
		t.Fatalf("expected palette jump to thr_2, got %q", m.ActiveThreadID())
	}

	// New Thread Modal (Ctrl+N) with title + worktree toggle.
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlN})
	if m.Overlay() != OverlayNewThread {
		t.Fatalf("expected OverlayNewThread, got %v", m.Overlay())
	}
	m = typeText(t, m, "Worktree Refactor")
	// Tab through Provider -> Model -> Runtime -> Interact -> Worktree (5 tabs)
	for i := 0; i < 5; i++ {
		m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyTab})
	}
	// Toggle worktree on
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeySpace})
	// Submit with Enter
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(fb.createdInputs) != 1 {
		t.Fatalf("expected 1 created thread, got %d", len(fb.createdInputs))
	}
	created := fb.createdInputs[0]
	if created.Title != "Worktree Refactor" || !created.UseWorktree {
		t.Fatalf("unexpected CreateThreadInput: %+v", created)
	}
	if m.ActiveThreadID() != "thr_new_1" {
		t.Fatalf("expected active thread switched to thr_new_1, got %q", m.ActiveThreadID())
	}
}
