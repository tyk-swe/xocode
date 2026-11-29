package domain

import (
	"encoding/json"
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
