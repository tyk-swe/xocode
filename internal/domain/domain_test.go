package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRuntimeModeValidationAndCeiling(t *testing.T) {
	if !ValidRuntimeMode(RuntimeModeApprovalRequired) || !ValidRuntimeMode(RuntimeModeFullAccess) {
		t.Fatal("expected built-in runtime modes to be valid")
	}
	if ValidRuntimeMode("bogus-mode") {
		t.Fatal("expected unknown runtime mode to be invalid")
	}
	if !IsRuntimeModeAbove(RuntimeModeFullAccess, RuntimeModeApprovalRequired) {
		t.Fatal("full-access should be above approval-required")
	}
	if IsRuntimeModeAbove(RuntimeModeApprovalRequired, RuntimeModeFullAccess) {
		t.Fatal("approval-required should not be above full-access")
	}
	if IsRuntimeModeAbove(RuntimeModeFullAccess, "") {
		t.Fatal("empty ceiling should allow any mode")
	}
}

func TestParseRuntimeAndInteractionModes(t *testing.T) {
	runtimeCases := map[string]RuntimeMode{
		"approval-required": RuntimeModeApprovalRequired,
		"SUPERVISED":        RuntimeModeApprovalRequired,
		" approval ":        RuntimeModeApprovalRequired,
		"auto-accept-edits": RuntimeModeAutoAcceptEdits,
		"Auto-Edits":        RuntimeModeAutoAcceptEdits,
		"auto-edit":         RuntimeModeAutoAcceptEdits,
		"AUTO":              RuntimeModeAuto,
		"full-access":       RuntimeModeFullAccess,
		"Full":              RuntimeModeFullAccess,
	}
	for raw, want := range runtimeCases {
		got, err := ParseRuntimeMode(raw)
		if err != nil || got != want {
			t.Fatalf("ParseRuntimeMode(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := ParseRuntimeMode("bogus"); err == nil {
		t.Fatal("expected invalid runtime mode error")
	} else {
		for _, want := range []string{"approval-required", "supervised", "auto-accept-edits", "auto-edits", "auto", "full-access", "full"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ParseRuntimeMode error missing %q: %v", want, err)
			}
		}
	}

	interactionCases := map[string]InteractionMode{
		"default": InteractionModeDefault,
		"BUILD":   InteractionModeDefault,
		" plan ":  InteractionModePlan,
	}
	for raw, want := range interactionCases {
		got, err := ParseInteractionMode(raw)
		if err != nil || got != want {
			t.Fatalf("ParseInteractionMode(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := ParseInteractionMode("bogus"); err == nil {
		t.Fatal("expected invalid interaction mode error")
	} else {
		for _, want := range []string{"default", "build", "plan"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ParseInteractionMode error missing %q: %v", want, err)
			}
		}
	}

	if got := RuntimeModeInfoFor(RuntimeModeFullAccess); got.Label != "Full access" || !got.Dangerous {
		t.Fatalf("unexpected full-access info: %+v", got)
	}
	if got := InteractionModeInfoFor(InteractionModeDefault); got.Label != "Build" {
		t.Fatalf("unexpected default interaction info: %+v", got)
	}
}

func TestCapabilitiesHelpers(t *testing.T) {
	var empty ProviderCapabilities
	if !empty.SupportsRuntimeMode(RuntimeModeApprovalRequired) {
		t.Fatal("empty capabilities should default to supporting approval-required")
	}
	if empty.SupportsRuntimeMode(RuntimeModeFullAccess) {
		t.Fatal("empty capabilities should not claim full-access support")
	}
	if empty.CanRollbackWithConversation() {
		t.Fatal("empty capabilities must not claim conversation rollback")
	}

	caps := ProviderCapabilities{
		Threads:       ThreadCapabilities{CanRollbackThread: true},
		Checkpointing: CheckpointCapabilities{ProviderCanRollbackConversation: true},
		RuntimePolicy: RuntimePolicyCapabilities{
			Enforcement:           RuntimePolicyNative,
			SupportedRuntimeModes: []RuntimeMode{RuntimeModeApprovalRequired, RuntimeModeFullAccess},
			SupportedInteractionModes: []InteractionMode{
				InteractionModeDefault,
				InteractionModePlan,
			},
		},
	}
	if !caps.CanRollbackWithConversation() {
		t.Fatal("expected conversation rollback support")
	}
	if !caps.SupportsRuntimeMode(RuntimeModeFullAccess) {
		t.Fatal("expected full-access support")
	}
	if !caps.SupportsInteractionMode(InteractionModePlan) {
		t.Fatal("expected plan mode support")
	}
}

func TestLineageListingRules(t *testing.T) {
	rootID := NewThreadID()
	subRel := ThreadRelationshipSubagent
	forkRel := ThreadRelationshipFork

	if !IsListedThreadLineage(ThreadLineage{RootThreadID: rootID}) {
		t.Fatal("root thread should be listed")
	}
	if !IsListedThreadLineage(ThreadLineage{ParentThreadID: &rootID, RelationshipToParent: &forkRel, RootThreadID: rootID}) {
		t.Fatal("fork thread should be listed")
	}
	if IsListedThreadLineage(ThreadLineage{ParentThreadID: &rootID, RelationshipToParent: &subRel, RootThreadID: rootID}) {
		t.Fatal("subagent thread must not be listed in main sidebar")
	}
	if IsListedThreadLineage(ThreadLineage{RootThreadID: rootID, WorkflowStep: true}) {
		t.Fatal("workflow step thread must not be listed in main sidebar")
	}
	if IsListedThreadLineage(ThreadLineage{ParentThreadID: &rootID, RelationshipToParent: &forkRel, RootThreadID: rootID, SideChat: true, SideChatContextThreadID: &rootID}) {
		t.Fatal("side chat thread must not be listed in main sidebar")
	}
	sideChatShell := ThreadShell{
		ID: NewThreadID(),
		Lineage: ThreadLineage{
			ParentThreadID:          &rootID,
			RelationshipToParent:    &forkRel,
			RootThreadID:            rootID,
			SideChat:                true,
			SideChatContextThreadID: &rootID,
		},
		PendingRuntimeRequest: &PendingRuntimeRequestSummary{ID: NewRuntimeRequestID()},
	}
	if sideChatShell.IsListed() {
		t.Fatal("side chat shell must never be listed even with pending runtime request")
	}
}

func TestThreadGroupRulesAndLegacyDeserialization(t *testing.T) {
	if got := NormalizeThreadGroupTitle("  Fix   auth\tflow  "); got != "Fix auth flow" {
		t.Fatalf("NormalizeThreadGroupTitle = %q, want %q", got, "Fix auth flow")
	}
	if got := NormalizeThreadGroupTitle("   "); got != "Thread group" {
		t.Fatalf("NormalizeThreadGroupTitle(blank) = %q, want %q", got, "Thread group")
	}
	group := NewThreadGroup("  Refactor parser ")
	if group.ID == "" || group.Title != "Refactor parser" {
		t.Fatalf("unexpected group: %+v", group)
	}

	rootID := NewThreadID()
	subRel := ThreadRelationshipSubagent
	if !CanShareThreadGroup(AppThread{ID: rootID, Lineage: ThreadLineage{RootThreadID: rootID}}) {
		t.Fatal("listed primary thread should be able to share a group")
	}
	if CanShareThreadGroup(AppThread{ID: rootID, Lineage: ThreadLineage{RootThreadID: rootID, SideChat: true}}) {
		t.Fatal("side chat thread must not share a group")
	}
	if CanShareThreadGroup(AppThread{ID: rootID, Lineage: ThreadLineage{ParentThreadID: &rootID, RelationshipToParent: &subRel, RootThreadID: rootID}}) {
		t.Fatal("subagent thread must not share a group")
	}

	legacyThreadJSON := `{"id":"thr_legacy","projectId":"prj_1","title":"Legacy","providerInstanceId":"claude","modelSelection":{"instanceId":"claude","model":"sonnet"},"runtimeMode":"approval-required","interactionMode":"default","lineage":{"rootThreadId":"thr_legacy"},"createdBy":"user","creationSource":"cli","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	var thread AppThread
	if err := json.Unmarshal([]byte(legacyThreadJSON), &thread); err != nil {
		t.Fatalf("unmarshal legacy AppThread: %v", err)
	}
	if thread.Group != nil || thread.Lineage.SideChat || thread.Lineage.SideChatContextThreadID != nil {
		t.Fatalf("unexpected legacy thread fields: group=%+v lineage=%+v", thread.Group, thread.Lineage)
	}
	shell := BuildThreadShell(ThreadProjection{Thread: thread, UpdatedAt: thread.UpdatedAt})
	if shell.Group != nil || !shell.IsListed() {
		t.Fatalf("unexpected legacy shell: group=%+v listed=%v", shell.Group, shell.IsListed())
	}
}

func TestEffectClassificationDisjoint(t *testing.T) {
	for _, eff := range ProcessBoundEffectTypes {
		if !IsProcessBoundEffect(eff) {
			t.Fatalf("expected %s to be process-bound", eff)
		}
		if IsReplaySafeEffect(eff) {
			t.Fatalf("effect %s cannot be both process-bound and replay-safe", eff)
		}
	}
	for _, eff := range ReplaySafeEffectTypes {
		if !IsReplaySafeEffect(eff) {
			t.Fatalf("expected %s to be replay-safe", eff)
		}
		if IsProcessBoundEffect(eff) {
			t.Fatalf("effect %s cannot be both replay-safe and process-bound", eff)
		}
	}
	if !IsProcessBoundEffect(EffectProviderThreadRollback) || IsReplaySafeEffect(EffectProviderThreadRollback) {
		t.Fatal("EffectProviderThreadRollback must be process-bound and never blindly replayed")
	}
}

func TestBuildThreadShellAndProjectionRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := NewThreadID()
	pid := NewProjectID()
	run1 := NewRunID()
	run2 := NewRunID()
	reqID := NewRuntimeRequestID()
	msgID := NewMessageID()

	proj := ThreadProjection{
		Thread: AppThread{
			ID:                 tid,
			ProjectID:          pid,
			Title:              "Implement V2",
			ProviderInstanceID: DefaultInstanceIDForDriver(DriverClaude),
			ModelSelection:     ModelSelection{InstanceID: DefaultInstanceIDForDriver(DriverClaude), Model: "claude-sonnet-4-6"},
			RuntimeMode:        RuntimeModeApprovalRequired,
			InteractionMode:    InteractionModeDefault,
			Lineage:            ThreadLineage{RootThreadID: tid},
			CreatedBy:          ActorUser,
			CreationSource:     CreationSourceTUI,
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		Runs: []Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, Status: RunStatusRunning, RequestedAt: now},
			{ID: run2, ThreadID: tid, Ordinal: 2, Status: RunStatusQueued, RequestedAt: now},
		},
		RuntimeRequests: []RuntimeRequest{
			{ID: reqID, ThreadID: tid, Kind: RequestKindCommand, Status: RuntimeRequestPending, Prompt: "Run go test?", CreatedAt: now},
		},
		Messages: []ConversationMessage{
			{ID: msgID, ThreadID: tid, Role: MessageRoleAssistant, Text: "Working on it", UpdatedAt: now},
		},
		Plans: []PlanArtifact{
			{ID: NewPlanID(), ThreadID: tid, Kind: PlanKindProposedPlan, Status: PlanStatusDraft, Markdown: "# Plan"},
		},
		UpdatedAt: now,
	}

	shell := BuildThreadShell(proj)
	if shell.Status != ShellStatusRunning {
		t.Fatalf("expected status running, got %s", shell.Status)
	}
	if shell.ActiveRunID == nil || *shell.ActiveRunID != run1 {
		t.Fatalf("expected activeRunId %s, got %v", run1, shell.ActiveRunID)
	}
	if shell.QueuedRunCount != 1 {
		t.Fatalf("expected queuedRunCount 1, got %d", shell.QueuedRunCount)
	}
	if shell.PendingRuntimeRequest == nil || shell.PendingRuntimeRequest.ID != reqID {
		t.Fatalf("expected pending runtime request %s", reqID)
	}
	if !shell.HasActionablePlan {
		t.Fatal("expected HasActionablePlan to be true")
	}
	if shell.LatestVisibleMessage == nil || shell.LatestVisibleMessage.Text != "Working on it" {
		t.Fatalf("unexpected latest message: %+v", shell.LatestVisibleMessage)
	}

	raw, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	var decoded ThreadProjection
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal projection: %v", err)
	}
	if decoded.Thread.ID != tid || len(decoded.Runs) != 2 {
		t.Fatalf("unexpected decoded projection: %+v", decoded)
	}
}

func TestThreadShellStatusPillPriorityAndUnseenState(t *testing.T) {
	baseTime := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	tid := NewThreadID()
	pid := NewProjectID()

	makeProj := func() ThreadProjection {
		return ThreadProjection{
			Thread: AppThread{
				ID:                 tid,
				ProjectID:          pid,
				Title:              "Status Pill Test",
				ProviderInstanceID: DefaultInstanceIDForDriver(DriverClaude),
				RuntimeMode:        RuntimeModeApprovalRequired,
				InteractionMode:    InteractionModePlan,
				Lineage:            ThreadLineage{RootThreadID: tid},
				CreatedAt:          baseTime,
				UpdatedAt:          baseTime,
			},
			UpdatedAt: baseTime,
		}
	}

	doneAt := baseTime.Add(10 * time.Second)
	proj := makeProj()
	proj.Runs = []Run{{ID: NewRunID(), ThreadID: tid, Ordinal: 1, Status: RunStatusCompleted, RequestedAt: baseTime, CompletedAt: &doneAt}}
	shell := BuildThreadShell(proj)
	if !shell.HasUnseenCompletion || shell.HasUnseenFailure {
		t.Fatalf("expected unseen completion only, got completion=%v failure=%v", shell.HasUnseenCompletion, shell.HasUnseenFailure)
	}
	if shell.StatusPill() != StatusPillDone {
		t.Fatalf("expected StatusPillDone, got %q", shell.StatusPill())
	}
	if shell.UsesIsolatedWorktree || shell.IsIsolatedWorktree() {
		t.Fatalf("expected shared checkout to report UsesIsolatedWorktree=false")
	}

	proj.Thread.LastReadAt = &doneAt
	shell = BuildThreadShell(proj)
	if shell.HasUnseenCompletion || shell.StatusPill() != StatusPillNone {
		t.Fatalf("expected read thread to clear Done pill, got unseen=%v pill=%q", shell.HasUnseenCompletion, shell.StatusPill())
	}

	proj.Thread.LastReadAt = nil
	proj.Plans = []PlanArtifact{{ID: NewPlanID(), ThreadID: tid, Kind: PlanKindProposedPlan, Status: PlanStatusActive, Markdown: "# Plan"}}
	shell = BuildThreadShell(proj)
	if shell.StatusPill() != StatusPillPlanReady {
		t.Fatalf("expected StatusPillPlanReady, got %q", shell.StatusPill())
	}

	failAt := baseTime.Add(20 * time.Second)
	proj.Runs = append(proj.Runs, Run{ID: NewRunID(), ThreadID: tid, Ordinal: 2, Status: RunStatusFailed, RequestedAt: failAt, CompletedAt: &failAt})
	shell = BuildThreadShell(proj)
	if !shell.HasUnseenFailure || shell.StatusPill() != StatusPillFailed {
		t.Fatalf("expected StatusPillFailed, got failure=%v pill=%q", shell.HasUnseenFailure, shell.StatusPill())
	}

	proj.Runs = append(proj.Runs, Run{ID: NewRunID(), ThreadID: tid, Ordinal: 3, Status: RunStatusRunning, RequestedAt: baseTime.Add(30 * time.Second)})
	shell = BuildThreadShell(proj)
	if shell.StatusPill() != StatusPillWorking {
		t.Fatalf("expected StatusPillWorking, got %q", shell.StatusPill())
	}

	proj.RuntimeRequests = []RuntimeRequest{
		{ID: NewRuntimeRequestID(), ThreadID: tid, Kind: RequestKindUserInput, Status: RuntimeRequestPending, Prompt: "Choose target?", CreatedAt: baseTime.Add(31 * time.Second)},
	}
	shell = BuildThreadShell(proj)
	if shell.StatusPill() != StatusPillInput {
		t.Fatalf("expected StatusPillInput, got %q", shell.StatusPill())
	}

	proj.RuntimeRequests = append(proj.RuntimeRequests, RuntimeRequest{
		ID: NewRuntimeRequestID(), ThreadID: tid, Kind: RequestKindCommand, Status: RuntimeRequestPending, Prompt: "Run rm?", CreatedAt: baseTime.Add(32 * time.Second),
	})
	proj.Thread.WorktreePath = "/tmp/wt-1"
	shell = BuildThreadShell(proj)
	if shell.StatusPill() != StatusPillApproval {
		t.Fatalf("expected StatusPillApproval to outrank Input, got %q", shell.StatusPill())
	}
	if !shell.UsesIsolatedWorktree || !shell.IsIsolatedWorktree() {
		t.Fatalf("expected worktree thread to report UsesIsolatedWorktree=true")
	}
}

func TestNormalizeEffort(t *testing.T) {
	valid := map[string]string{
		"":             "",
		"   ":          "",
		"none":         "none",
		"MINIMAL":      "minimal",
		" low ":        "low",
		"Medium":       "medium",
		"HIGH":         "high",
		"xhigh":        "xhigh",
		"max":          "max",
		"ultra":        "ultra",
		" UltraThink ": "ultrathink",
	}
	for input, want := range valid {
		got, err := NormalizeEffort(input)
		if err != nil {
			t.Fatalf("NormalizeEffort(%q) returned unexpected error: %v", input, err)
		}
		if got != want {
			t.Fatalf("NormalizeEffort(%q) = %q, want %q", input, got, want)
		}
	}

	for _, bad := range []string{"extreme", "default", "fast"} {
		if got, err := NormalizeEffort(bad); err == nil {
			t.Fatalf("NormalizeEffort(%q) = %q, want error", bad, got)
		}
	}
}

func TestBuildThreadShellCountsSubagents(t *testing.T) {
	tid := NewThreadID()
	now := time.Now().UTC()
	proj := ThreadProjection{
		Thread: AppThread{
			ID:      tid,
			Lineage: ThreadLineage{RootThreadID: tid},
		},
		Subagents: []Subagent{
			{ID: NewNodeID(), Origin: SubagentOriginAppOwned, Status: SubagentStatusRunning},
			{ID: NewNodeID(), Origin: SubagentOriginAppOwned, Status: SubagentStatusPending},
			{ID: NewNodeID(), Origin: SubagentOriginAppOwned, Status: SubagentStatusCompleted},
			{ID: NewNodeID(), Origin: SubagentOriginProviderNative, Status: SubagentStatusWaiting},
			{ID: NewNodeID(), Origin: SubagentOriginProviderNative, Status: SubagentStatusFailed},
		},
		UpdatedAt: now,
	}

	shell := BuildThreadShell(proj)
	if shell.SubagentCount != 5 {
		t.Fatalf("SubagentCount = %d, want 5", shell.SubagentCount)
	}
	if shell.RunningTaskCount != 2 {
		t.Fatalf("RunningTaskCount = %d, want 2", shell.RunningTaskCount)
	}
	if shell.RunningNativeCount != 1 {
		t.Fatalf("RunningNativeCount = %d, want 1", shell.RunningNativeCount)
	}
}

func TestFollowUpRunsAreOnlyThoseLinkedToTheAttempt(t *testing.T) {
	session := ProviderSessionID("session")
	proj := ThreadProjection{}
	add := func(status RunStatus, message ConversationMessage, continues *ProviderSessionID) Run {
		run := Run{
			ID: NewRunID(), Ordinal: len(proj.Runs) + 1, UserMessageID: message.ID, Status: status, ContinuesSessionID: continues,
		}
		proj.Messages = append(proj.Messages, message)
		proj.Runs = append(proj.Runs, run)
		return run
	}
	prompt := func() ConversationMessage { return ConversationMessage{ID: NewMessageID(), CreatedBy: ActorUser} }
	reportOfTaskFrom := func(spawner Run) ConversationMessage {
		child := NewThreadID()
		proj.Subagents = append(proj.Subagents, Subagent{ID: NewNodeID(), RunID: &spawner.ID, ChildThreadID: &child})
		return ConversationMessage{ID: NewMessageID(), CreatedBy: ActorAgent, SenderThreadID: &child}
	}

	attempt := add(RunStatusFailed, prompt(), nil)
	report := add(RunStatusCompleted, reportOfTaskFrom(attempt), nil)
	continuation := add(RunStatusCompleted, prompt(), &session)
	nestedReport := add(RunStatusCompleted, reportOfTaskFrom(report), nil)
	unrelated := add(RunStatusCompleted, prompt(), nil)
	add(RunStatusCompleted, reportOfTaskFrom(unrelated), nil)
	add(RunStatusCompleted, prompt(), &session)

	running := add(RunStatusRunning, prompt(), &session)
	if proj.AwaitsDelegatedWork(attempt) || !proj.AwaitsDelegatedWork(unrelated) {
		t.Fatal("a continuation should keep only its own sender waiting")
	}
	proj.Subagents = append(proj.Subagents, Subagent{RunID: &nestedReport.ID, Status: SubagentStatusRunning})
	if !proj.AwaitsDelegatedWork(attempt) || proj.AwaitsDelegatedWork(running) {
		t.Fatal("a nested subagent should keep only its own task chain waiting")
	}
	got := proj.FollowUpRuns(attempt)
	want := []RunID{report.ID, continuation.ID, nestedReport.ID}
	if !slices.EqualFunc(got, want, func(run Run, id RunID) bool { return run.ID == id }) {
		t.Fatalf("follow-ups should be only the runs linked to the attempt, got %+v", got)
	}
}

func TestTaskResultRunsAfterLeaveOutWakesThatNeverStarted(t *testing.T) {
	child := NewThreadID()
	started := time.Now().UTC()
	report := func(status RunStatus, startedAt *time.Time) Run {
		return Run{ID: NewRunID(), UserMessageID: NewMessageID(), Status: status, StartedAt: startedAt}
	}
	sent := Run{ID: NewRunID(), Ordinal: 1, Status: RunStatusCompleted}
	reports := []Run{report(RunStatusCompleted, &started), report(RunStatusCancelled, nil), report(RunStatusCancelled, &started)}
	proj := ThreadProjection{Runs: []Run{sent}, Subagents: []Subagent{{RunID: &sent.ID, ChildThreadID: &child, Status: SubagentStatusCompleted}}}
	for i, run := range reports {
		run.Ordinal = i + 2
		proj.Runs = append(proj.Runs, run)
		proj.Messages = append(proj.Messages, ConversationMessage{ID: run.UserMessageID, CreatedBy: ActorAgent, SenderThreadID: &child})
	}

	other := report(RunStatusCompleted, &started)
	other.Ordinal = 5
	afterOther := report(RunStatusFailed, &started)
	afterOther.Ordinal = 6
	session := ProviderSessionID("other")
	afterOther.ContinuesSessionID = &session
	proj.Runs = append(proj.Runs, other, afterOther)
	got := proj.TaskResultRunsAfter(sent)
	want := []RunID{reports[0].ID, reports[2].ID}
	if !slices.EqualFunc(got, want, func(run Run, id RunID) bool { return run.ID == id }) {
		t.Fatalf("a wake withdrawn before it started reports nothing, got %+v", got)
	}
}

func TestBuildThreadShellIgnoresHiddenRunsAndClearsStaleErrors(t *testing.T) {
	now := time.Now().UTC()
	tid := NewThreadID()
	run1 := NewRunID()
	run2 := NewRunID()
	run3 := NewRunID()
	done1 := now.Add(time.Second)
	fail2 := now.Add(2 * time.Second)
	done3 := now.Add(3 * time.Second)

	proj := ThreadProjection{
		Thread: AppThread{
			ID:              tid,
			InteractionMode: InteractionModePlan,
			Lineage:         ThreadLineage{RootThreadID: tid},
		},
		Runs: []Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, Status: RunStatusCompleted, RequestedAt: now, CompletedAt: &done1},
			{ID: run2, ThreadID: tid, Ordinal: 2, Status: RunStatusRolledBack, RequestedAt: fail2, CompletedAt: &fail2},
		},
		Messages: []ConversationMessage{
			{ID: NewMessageID(), ThreadID: tid, RunID: &run1, Role: MessageRoleAssistant, Text: "kept answer", UpdatedAt: done1},
			{ID: NewMessageID(), ThreadID: tid, RunID: &run2, Role: MessageRoleAssistant, Text: "rolled back answer", UpdatedAt: fail2},
		},
		Plans: []PlanArtifact{
			{ID: NewPlanID(), ThreadID: tid, RunID: &run2, Kind: PlanKindProposedPlan, Status: PlanStatusActive, Markdown: "# Rolled back plan"},
		},
		TurnItems: []TurnItem{
			{
				ID:        NewTurnItemID(),
				Type:      TurnItemError,
				ThreadID:  tid,
				RunID:     &run2,
				Failure:   &ProviderFailure{Class: FailureClassProviderError, Message: "rolled back error"},
				UpdatedAt: fail2,
			},
		},
		UpdatedAt: fail2,
	}

	shell := BuildThreadShell(proj)
	if shell.Status != ShellStatusCompleted {
		t.Fatalf("shell.Status = %q, want %q when latest run is rolled back", shell.Status, ShellStatusCompleted)
	}
	if shell.LatestRunID == nil || *shell.LatestRunID != run1 {
		t.Fatalf("shell.LatestRunID = %v, want %s", shell.LatestRunID, run1)
	}
	if shell.LatestVisibleMessage == nil || shell.LatestVisibleMessage.Text != "kept answer" {
		t.Fatalf("LatestVisibleMessage = %+v, want kept answer", shell.LatestVisibleMessage)
	}
	if shell.LastError != "" || shell.LastErrorClass != "" {
		t.Fatalf("expected rolled-back error excluded, got %q (%s)", shell.LastError, shell.LastErrorClass)
	}
	if shell.HasActionablePlan {
		t.Fatal("expected rolled-back plan excluded from HasActionablePlan")
	}

	proj.Runs[1].Status = RunStatusFailed
	proj.Runs[1].StartedAt = &fail2
	shell = BuildThreadShell(proj)
	if shell.LastError != "rolled back error" || shell.LastErrorClass != FailureClassProviderError {
		t.Fatalf("expected failed run error surfaced, got %q (%s)", shell.LastError, shell.LastErrorClass)
	}

	hiddenSteerCancel := NewRunID()
	proj.Runs = append(proj.Runs, Run{
		ID: hiddenSteerCancel, ThreadID: tid, Ordinal: 3, Status: RunStatusCancelled, RequestedAt: done3, CompletedAt: &done3,
	})
	shell = BuildThreadShell(proj)
	if shell.Status != ShellStatusFailed {
		t.Fatalf("hidden cancelled queued run overwrote shell.Status = %q, want %q", shell.Status, ShellStatusFailed)
	}
	if shell.LatestRunID == nil || *shell.LatestRunID != run2 {
		t.Fatalf("hidden cancelled queued run overwrote shell.LatestRunID = %v, want %s", shell.LatestRunID, run2)
	}

	startedCancel := NewRunID()
	startedAt := done3.Add(time.Second)
	proj.Runs = append(proj.Runs, Run{
		ID: startedCancel, ThreadID: tid, Ordinal: 4, Status: RunStatusCancelled, RequestedAt: startedAt, StartedAt: &startedAt, CompletedAt: &startedAt,
	})
	shell = BuildThreadShell(proj)
	if shell.Status != ShellStatusCancelled || shell.LatestRunID == nil || *shell.LatestRunID != startedCancel {
		t.Fatalf("started cancelled run should stay visible: status=%q latest=%v", shell.Status, shell.LatestRunID)
	}

	proj.Runs = append(proj.Runs, Run{
		ID: run3, ThreadID: tid, Ordinal: 5, Status: RunStatusCompleted, RequestedAt: startedAt.Add(time.Second), CompletedAt: new(startedAt.Add(time.Second)),
	})
	shell = BuildThreadShell(proj)
	if shell.LastError != "" || shell.LastErrorClass != "" {
		t.Fatalf("expected subsequent completed run to clear LastError, got %q (%s)", shell.LastError, shell.LastErrorClass)
	}

	allHidden := ThreadProjection{
		Thread: AppThread{ID: tid, Lineage: ThreadLineage{RootThreadID: tid}},
		Runs: []Run{
			{ID: NewRunID(), ThreadID: tid, Ordinal: 1, Status: RunStatusRolledBack, RequestedAt: now, CompletedAt: &done1},
			{ID: NewRunID(), ThreadID: tid, Ordinal: 2, Status: RunStatusCancelled, RequestedAt: fail2, CompletedAt: &fail2},
		},
		UpdatedAt: fail2,
	}
	hiddenShell := BuildThreadShell(allHidden)
	if hiddenShell.Status != ShellStatusIdle || hiddenShell.LatestRunID != nil {
		t.Fatalf("all-hidden runs should fall back to idle with nil LatestRunID, got status=%q latest=%v", hiddenShell.Status, hiddenShell.LatestRunID)
	}
}

func TestBuildThreadShellReflectsBackgroundWaits(t *testing.T) {
	now := time.Now().UTC()
	tid := NewThreadID()
	run1 := NewRunID()
	proj := ThreadProjection{
		Thread: AppThread{
			ID:        tid,
			ProjectID: NewProjectID(),
			Title:     "Bg wait",
			CreatedAt: now,
			BackgroundWaits: []BackgroundWaitTask{
				{TaskID: "bg_1", Kind: "command", Awaited: true},
			},
		},
		Runs: []Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, Status: RunStatusCompleted, RequestedAt: now, CompletedAt: &now},
		},
		UpdatedAt: now,
	}

	shell := BuildThreadShell(proj)
	if shell.ActiveBackgroundWaitCount != 1 {
		t.Fatalf("ActiveBackgroundWaitCount = %d, want 1", shell.ActiveBackgroundWaitCount)
	}
	if shell.StatusPill() != StatusPillWorking {
		t.Fatalf("StatusPill() = %q, want %q", shell.StatusPill(), StatusPillWorking)
	}
	if shell.HasUnseenCompletion {
		t.Fatal("expected HasUnseenCompletion false while background wait is active")
	}

	proj.Thread.BackgroundWaits = nil
	shell = BuildThreadShell(proj)
	if shell.StatusPill() != StatusPillDone {
		t.Fatalf("StatusPill() after clearing waits = %q, want %q", shell.StatusPill(), StatusPillDone)
	}
}

func TestIsSlashCommandAcceptsDottedNamesAndRejectsPaths(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"/compact", "/git.commit", "/review.pr --all", "/foo:bar-baz", "  /v2.check  "} {
		if !IsSlashCommand(input) {
			t.Fatalf("IsSlashCommand(%q) = false, want true", input)
		}
	}
	for _, input := range []string{"/usr/bin/env", "/path/to/file.go", "/", "hello /compact", ""} {
		if IsSlashCommand(input) {
			t.Fatalf("IsSlashCommand(%q) = true, want false", input)
		}
	}
}

func TestThreadProjectionVisibleTurnItems(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := NewThreadID()
	completedRun := NewRunID()
	rolledBackRun := NewRunID()
	cancelledQueuedRun := NewRunID()
	cancelledStartedRun := NewRunID()

	proj := ThreadProjection{
		Thread: AppThread{ID: tid, CreatedAt: now, UpdatedAt: now},
		Runs: []Run{
			{ID: completedRun, ThreadID: tid, Ordinal: 1, Status: RunStatusCompleted, RequestedAt: now, StartedAt: &now},
			{ID: rolledBackRun, ThreadID: tid, Ordinal: 2, Status: RunStatusRolledBack, RequestedAt: now, StartedAt: &now},
			{ID: cancelledQueuedRun, ThreadID: tid, Ordinal: 3, Status: RunStatusCancelled, RequestedAt: now},
			{ID: cancelledStartedRun, ThreadID: tid, Ordinal: 4, Status: RunStatusCancelled, RequestedAt: now, StartedAt: &now},
		},
		TurnItems: []TurnItem{
			{ID: "item-1", ThreadID: tid, RunID: &completedRun, Type: TurnItemUserMessage, Text: "visible"},
			{ID: "item-2", ThreadID: tid, RunID: &rolledBackRun, Type: TurnItemAssistantMessage, Text: "rolled back"},
			{ID: "item-3", ThreadID: tid, RunID: &cancelledQueuedRun, Type: TurnItemUserMessage, Text: "cancelled queued"},
			{ID: "item-4", ThreadID: tid, RunID: &cancelledStartedRun, Type: TurnItemAssistantMessage, Text: "cancelled started"},
			{ID: "item-5", ThreadID: tid, Type: TurnItemSystemNotice, Text: "thread notice"},
		},
		UpdatedAt: now,
	}

	got := proj.VisibleTurnItems()
	if len(got) != 3 {
		t.Fatalf("VisibleTurnItems() len = %d, want 3: %+v", len(got), got)
	}
	wantIDs := []TurnItemID{"item-1", "item-4", "item-5"}
	for i, wantID := range wantIDs {
		row := got[i]
		if row.Position != i || row.Visibility != "local" || row.SourceThreadID != tid || row.SourceItemID != wantID || row.Item.ID != wantID {
			t.Fatalf("VisibleTurnItems()[%d] = %+v, want pos=%d visibility=local thread=%s item=%s", i, row, i, tid, wantID)
		}
	}
}

func TestThreadProjectionLegacyVisibleTurnItemsJSONAndNoDuplication(t *testing.T) {
	t.Parallel()
	const payloadMarker = "unique-turn-item-payload-marker-93d308b"
	legacyJSON := `{
		"thread": {"id": "thr_legacy", "projectId": "prj_1", "title": "Legacy"},
		"runs": [
			{"id": "run_keep", "threadId": "thr_legacy", "ordinal": 1, "status": "completed"},
			{"id": "run_hide", "threadId": "thr_legacy", "ordinal": 2, "status": "rolled_back"}
		],
		"turnItems": [
			{"id": "itm_1", "threadId": "thr_legacy", "runId": "run_keep", "type": "assistant_message", "text": "` + payloadMarker + `"},
			{"id": "itm_2", "threadId": "thr_legacy", "runId": "run_hide", "type": "assistant_message", "text": "hidden"}
		],
		"visibleTurnItems": [
			{"position": 0, "visibility": "local", "sourceThreadId": "thr_legacy", "sourceItemId": "itm_stale", "item": {"id": "itm_stale", "text": "stale"}}
		],
		"updatedAt": "2026-06-01T12:00:00Z"
	}`

	var decoded ThreadProjection
	if err := json.Unmarshal([]byte(legacyJSON), &decoded); err != nil {
		t.Fatalf("Unmarshal legacy projection_json: %v", err)
	}
	vis := decoded.VisibleTurnItems()
	if len(vis) != 1 || vis[0].SourceItemID != "itm_1" || vis[0].Item.Text != payloadMarker || vis[0].Position != 0 {
		t.Fatalf("VisibleTurnItems() after legacy decode = %+v", vis)
	}

	marshaled, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("Marshal projection: %v", err)
	}
	raw := string(marshaled)
	if strings.Contains(raw, `"visibleTurnItems"`) {
		t.Fatalf("marshaled ThreadProjection must not emit visibleTurnItems: %s", raw)
	}
	if count := strings.Count(raw, payloadMarker); count != 1 {
		t.Fatalf("expected turn item payload to appear once in marshaled JSON, got %d occurrences", count)
	}
}

func TestProjectMigratesLegacyIssueTrackerJSONAndMultiScopes(t *testing.T) {
	legacyJSON := `{"id":"prj_1","title":"Web","workspaceRoot":"/tmp/web","issueTracker":{"kind":"linear","scope":"ENG","tokenRef":"sec_1"}}`
	var p Project
	if err := json.Unmarshal([]byte(legacyJSON), &p); err != nil {
		t.Fatalf("Unmarshal legacy project JSON: %v", err)
	}
	if !p.HasIssueTrackers() {
		t.Fatal("expected HasIssueTrackers() to be true after legacy unmarshal")
	}
	if len(p.IssueTrackers) != 1 || p.IssueTrackers[0].Kind != IssueTrackerLinear || p.IssueTrackers[0].Scope != "ENG" || p.IssueTrackers[0].TokenRef != "sec_1" {
		t.Fatalf("IssueTrackers after legacy migration = %+v", p.IssueTrackers)
	}
	if p.IssueTracker == nil || p.IssueTracker.Scope != "ENG" {
		t.Fatalf("legacy IssueTracker field was not preserved: %+v", p.IssueTracker)
	}

	multi := IssueTracker{
		Kind:             IssueTrackerLinear,
		Scope:            "eng",
		AdditionalScopes: []string{"infra", "ENG", "ops"},
	}
	scopes := multi.Scopes()
	wantScopes := []string{"ENG", "INFRA", "OPS"}
	if len(scopes) != len(wantScopes) {
		t.Fatalf("Scopes() = %v, want %v", scopes, wantScopes)
	}
	for i := range wantScopes {
		if scopes[i] != wantScopes[i] {
			t.Fatalf("Scopes()[%d] = %q, want %q", i, scopes[i], wantScopes[i])
		}
	}
	if !multi.MatchesScope("infra") || multi.MatchesScope("web") {
		t.Fatalf("MatchesScope mismatch for %+v", multi)
	}
	scoped := multi.WithScope("infra")
	if scoped.Scope != "INFRA" || len(scoped.AdditionalScopes) != 0 {
		t.Fatalf("WithScope(infra) = %+v", scoped)
	}
}
