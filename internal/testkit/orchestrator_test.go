package testkit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestScenario1_SendStreamToolsCheckpointAndDiff(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)

	h.Mock.EnqueueScript(mock.TurnScript{
		ReasoningDeltas: []string{"Thinking ", "about app.txt..."},
		ToolCalls: []mock.ToolCallScript{
			{
				Type:         domain.TurnItemCommandExecution,
				ToolName:     "bash",
				Command:      "echo building",
				OutputChunks: []string{"build ", "ok\n"},
				ExitCode:     0,
			},
		},
		TextDeltas:   []string{"Updated ", "the ", "workspace."},
		DelayPerStep: 5 * time.Millisecond,
	})

	thread := h.CreateThread("Feature work")
	tid := thread.Thread.ID

	sub := h.Engine.Subscribe(tid)
	defer sub.Close()

	res := h.Send(tid, "Update app.txt")
	if res.RunID == nil {
		t.Fatalf("expected non-nil RunID")
	}

	h.WaitFor(tid, "baseline captured", func(p domain.ThreadProjection) bool {
		for _, cp := range p.Checkpoints {
			if cp.OrdinalWithinScope == 0 && cp.Status == domain.CheckpointStatusReady {
				return true
			}
		}
		return false
	})
	h.WriteFile("app.txt", "version 1\nnew line\n")
	h.WriteFile("newfile.txt", "hello checkpoint\n")

	finalRun := h.WaitForRun(tid, *res.RunID)
	if finalRun.Status != domain.RunStatusCompleted {
		t.Fatalf("expected completed run, got %s", finalRun.Status)
	}
	if finalRun.CheckpointID == nil {
		t.Fatalf("expected decoupled turn-end checkpoint linked on completed run")
	}

	proj, ok, err := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	if err != nil || !ok {
		t.Fatalf("get projection: %v (ok=%v)", err, ok)
	}

	var foundAssistant bool
	for _, m := range proj.Messages {
		if m.Role == domain.MessageRoleAssistant && m.Text == "Updated the workspace." && !m.Streaming {
			foundAssistant = true
		}
	}
	if !foundAssistant {
		t.Fatalf("expected completed assistant message, got %+v", proj.Messages)
	}

	var foundTool bool
	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemCommandExecution && it.Command == "echo building" && it.Output == "build ok\n" && it.Status == domain.TurnItemStatusCompleted {
			foundTool = true
		}
	}
	if !foundTool {
		t.Fatalf("expected completed tool item with output, got %+v", proj.TurnItems)
	}

	refs, err := h.Checkpoints.ListRefs(context.Background(), h.RepoDir, string(tid))
	check.NoError(t, err, "ListRefs")
	if len(refs) != 2 || refs[0].Ordinal != 0 || refs[1].Ordinal != 1 {
		t.Fatalf("expected hidden refs 0 and 1, got %+v", refs)
	}

	diffRes, err := h.Engine.Checkpoints.DiffCheckpoint(context.Background(), tid, *finalRun.CheckpointID, false)
	check.NoError(t, err, "DiffCheckpoint")
	if len(diffRes.Files) != 2 || !strings.Contains(diffRes.Patch, "+version 1") || !strings.Contains(diffRes.Patch, "+hello checkpoint") {
		t.Fatalf("unexpected diff result: files=%+v patch=%s", diffRes.Files, diffRes.Patch)
	}

	receivedEvents := 0
	for {
		select {
		case <-sub.Events():
			receivedEvents++
		default:
			goto doneDrain
		}
	}
doneDrain:
	if receivedEvents == 0 {
		t.Fatalf("expected live events on subscriber channel")
	}
}

type stallingToolGateway struct {
	stalled  atomic.Pointer[domain.ThreadID]
	granting chan struct{}
	release  chan struct{}
}

func (g *stallingToolGateway) Grant(req orchestrator.ToolGrantRequest) (provider.ToolServer, bool) {
	if stalled := g.stalled.Load(); stalled != nil && *stalled == req.ThreadID {
		close(g.granting)
		<-g.release
	}
	return provider.ToolServer{}, false
}

func (g *stallingToolGateway) Revoke(domain.ProviderSessionID) {}

func TestScenario1_ASlowToolGrantDoesNotHoldUpOtherThreads(t *testing.T) {
	t.Parallel()
	gateway := &stallingToolGateway{granting: make(chan struct{}), release: make(chan struct{})}
	h := NewScenarioHarness(t, WithEngineConfig(func(c *orchestrator.EngineConfig) { c.Tools = gateway }))
	t.Cleanup(func() { close(gateway.release) })

	slow := h.CreateThread("Waiting on 1Password").Thread.ID
	gateway.stalled.Store(&slow)
	h.Send(slow, "Use the deploy token")
	select {
	case <-gateway.granting:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow thread never asked for its tools")
	}

	other := h.CreateThread("Unrelated").Thread.ID
	h.WaitForRun(other, *h.Send(other, "Say hi").RunID)
}

func TestScenario2_CommandReceiptIdempotency(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Once only."}})

	thread := h.CreateThread("Idempotency test")
	tid := thread.Thread.ID

	cmdID := domain.NewCommandID()
	msgID := domain.NewMessageID()
	cmd := domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  tid,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID: msgID,
		Text:      "Do it once",
		DispatchMode: domain.DispatchMode{
			Type: domain.DispatchStartImmediately,
		},
	}

	res1, err := h.Engine.Runs.SendMessage(context.Background(), cmd)
	check.NoError(t, err, "first SendMessage")
	if res1.Duplicate {
		t.Fatalf("first call must not be duplicate")
	}

	res2, err := h.Engine.Runs.SendMessage(context.Background(), cmd)
	check.NoError(t, err, "second SendMessage")
	if !res2.Duplicate {
		t.Fatalf("second call with same CommandID must return Duplicate=true")
	}
	if res2.Receipt.CommandID != res1.Receipt.CommandID || res2.Receipt.ResultSequence != res1.Receipt.ResultSequence {
		t.Fatalf("expected identical cached receipt: first=%+v second=%+v", res1.Receipt, res2.Receipt)
	}

	h.WaitForRun(tid, *res1.RunID)

	proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	if len(proj.Runs) != 1 {
		t.Fatalf("expected exactly 1 run despite duplicate command, got %d", len(proj.Runs))
	}
	if len(h.Mock.StartCalls()) != 1 {
		t.Fatalf("expected exactly 1 StartTurn call, got %d", len(h.Mock.StartCalls()))
	}
}

func TestScenario3_QueueDrainSteerAndInterrupt(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	thread := h.CreateThread("Turn control")
	tid := thread.Thread.ID

	h.Mock.EnqueueScript(
		mock.TurnScript{
			WaitForSteer: true,
			TextDeltas:   []string{"Turn 1 done"},
		},
		mock.TurnScript{
			TextDeltas: []string{"Turn 2 from queue"},
		},
	)

	r1 := h.Send(tid, "Start turn 1")

	h.WaitFor(tid, "run 1 running", func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID == *r1.RunID && r.Status == domain.RunStatusRunning {
				return true
			}
		}
		return false
	})

	r2 := h.Send(tid, "Queued follow-up", func(c *domain.MessageDispatchCommand) {
		c.ExplicitQueue = true
	})
	if r2.DispatchMode.Type != domain.DispatchQueueAfterActive {
		t.Fatalf("expected DispatchQueueAfterActive, got %s", r2.DispatchMode.Type)
	}

	steerRes := h.Send(tid, "Focus on edge cases", func(c *domain.MessageDispatchCommand) {
		c.DeliveryIntent = "steer"
	})
	if steerRes.DispatchMode.Type != domain.DispatchSteerActive {
		t.Fatalf("expected DispatchSteerActive, got %s", steerRes.DispatchMode.Type)
	}

	run1Final := h.WaitForRun(tid, *r1.RunID)
	if run1Final.Status != domain.RunStatusCompleted {
		t.Fatalf("expected run 1 completed, got %s", run1Final.Status)
	}
	run2Final := h.WaitForRun(tid, *r2.RunID)
	if run2Final.Status != domain.RunStatusCompleted {
		t.Fatalf("expected queued run 2 auto-drained and completed, got %s", run2Final.Status)
	}

	proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	var sawSteered, sawTurn2 bool
	for _, m := range proj.Messages {
		if m.Role == domain.MessageRoleAssistant && strings.Contains(m.Text, "[steered: Focus on edge cases]") {
			sawSteered = true
		}
		if m.Role == domain.MessageRoleAssistant && strings.Contains(m.Text, "Turn 2 from queue") {
			sawTurn2 = true
		}
	}
	if !sawSteered || !sawTurn2 {
		t.Fatalf("expected both steered turn 1 and drained turn 2 outputs; messages=%+v", proj.Messages)
	}
	if len(h.Mock.SteerCalls()) != 1 {
		t.Fatalf("expected 1 SteerTurn call, got %d", len(h.Mock.SteerCalls()))
	}

	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	r3 := h.Send(tid, "Long running turn")
	h.WaitFor(tid, "run 3 running", func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID == *r3.RunID && r.Status == domain.RunStatusRunning {
				return true
			}
		}
		return false
	})

	_, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRunInterrupt),
		RunID:       *r3.RunID,
		Reason:      "User pressed stop",
	})
	check.NoError(t, err, "InterruptTurn")
	run3Final := h.WaitForRun(tid, *r3.RunID)
	if run3Final.Status != domain.RunStatusInterrupted {
		t.Fatalf("expected run 3 interrupted, got %s", run3Final.Status)
	}
	if len(h.Mock.InterruptCalls()) != 1 {
		t.Fatalf("expected 1 InterruptTurn call, got %d", len(h.Mock.InterruptCalls()))
	}
}

func TestScenario4_InteractiveApprovalsAndQuestions(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	thread := h.CreateThread("Interactive requests")
	tid := thread.Thread.ID

	approvalReqID := domain.NewRuntimeRequestID()
	questionReqID := domain.NewRuntimeRequestID()

	h.Mock.EnqueueScript(
		mock.TurnScript{
			Approval: &mock.ApprovalScript{
				RequestID: approvalReqID,
				Kind:      domain.RequestKindCommand,
				Prompt:    "Run `rm -rf build/`?",
				Reason:    "Clean build output",
				Options: []domain.ApprovalOption{
					{Decision: domain.ApprovalAccept, Label: "Allow once"},
					{Decision: domain.ApprovalDecline, Label: "Deny"},
				},
			},
			Question: &mock.QuestionScript{
				RequestID: questionReqID,
				Questions: []domain.UserInputQuestion{
					{
						ID:       "target_env",
						Header:   "Environment",
						Question: "Which environment should I configure?",
						Options: []domain.UserInputQuestionOption{
							{Label: "staging", Value: "staging"},
							{Label: "prod", Value: "prod"},
						},
					},
				},
			},
			TextDeltas: []string{"Configured staging after approval."},
		},
		mock.TurnScript{
			Approval: &mock.ApprovalScript{
				Kind:   domain.RequestKindFileChange,
				Prompt: "Overwrite secrets.env?",
			},
			TextDeltas: []string{"Understood, skipped file change."},
		},
	)

	r1 := h.Send(tid, "Deploy setup")

	h.WaitFor(tid, "pending approval", func(p domain.ThreadProjection) bool {
		for _, req := range p.RuntimeRequests {
			if req.ID == approvalReqID && req.Status == domain.RuntimeRequestPending {
				return true
			}
		}
		return false
	})

	accept := domain.ApprovalAccept
	if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
		RequestID:   approvalReqID,
		Decision:    &accept,
		Feedback:    "Proceed carefully",
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest approval: %v", err)
	}

	h.WaitFor(tid, "pending question", func(p domain.ThreadProjection) bool {
		for _, req := range p.RuntimeRequests {
			if req.ID == questionReqID && req.Status == domain.RuntimeRequestPending {
				return true
			}
		}
		return false
	})

	if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
		RequestID:   questionReqID,
		Answers:     domain.UserInputAnswers{"target_env": "staging"},
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest question: %v", err)
	}

	run1 := h.WaitForRun(tid, *r1.RunID)
	if run1.Status != domain.RunStatusCompleted {
		t.Fatalf("expected run 1 completed, got %s", run1.Status)
	}

	r2 := h.Send(tid, "Edit secrets")
	projWithDeny := h.WaitFor(tid, "pending second approval", func(p domain.ThreadProjection) bool {
		for _, req := range p.RuntimeRequests {
			if req.Status == domain.RuntimeRequestPending {
				return true
			}
		}
		return false
	})
	var denyReqID domain.RuntimeRequestID
	for _, req := range projWithDeny.RuntimeRequests {
		if req.Status == domain.RuntimeRequestPending {
			denyReqID = req.ID
			break
		}
	}
	decline := domain.ApprovalDecline
	if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
		RequestID:   denyReqID,
		Decision:    &decline,
		Feedback:    "Do not touch secrets",
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest deny: %v", err)
	}
	h.WaitForRun(tid, *r2.RunID)

	responses := h.Mock.Responses()
	if len(responses) != 3 {
		t.Fatalf("expected 3 recorded responses (accept, question, decline), got %d", len(responses))
	}
	if responses[0].Decision == nil || *responses[0].Decision != domain.ApprovalAccept {
		t.Fatalf("expected first response to be accept, got %+v", responses[0])
	}
	if responses[1].Answers["target_env"] != "staging" {
		t.Fatalf("expected structured answer staging, got %+v", responses[1].Answers)
	}
	if responses[2].Decision == nil || *responses[2].Decision != domain.ApprovalDecline {
		t.Fatalf("expected third response to be decline, got %+v", responses[2])
	}
}

func TestScenario5_CoordinatedRollback(t *testing.T) {
	t.Parallel()
	noRollbackCaps := mock.DefaultCapabilities()
	noRollbackCaps.Threads.CanRollbackThread = false
	noRollbackCaps.Checkpointing.ProviderCanRollbackConversation = false
	noRollbackAdapter := mock.New(
		mock.WithInstanceID("mock-no-rollback"),
		mock.WithDriver("acp"),
		mock.WithCapabilities(noRollbackCaps),
	)

	h := NewScenarioHarness(t, WithAdapters(noRollbackAdapter))

	tNoRB := h.CreateThread("No rollback thread", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: "mock-no-rollback", Model: "acp-1"}
	})
	noRollbackAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 1"}})
	rA := h.Send(tNoRB.Thread.ID, "Edit file")
	h.WaitFor(tNoRB.Thread.ID, "baseline", func(p domain.ThreadProjection) bool { return len(p.Checkpoints) >= 1 })
	h.WriteFile("app.txt", "mutated by non-rollback provider\n")
	h.WaitForRun(tNoRB.Thread.ID, *rA.RunID)

	projNoRB, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tNoRB.Thread.ID)
	var baseCPID domain.CheckpointID
	for _, cp := range projNoRB.Checkpoints {
		if cp.OrdinalWithinScope == 0 {
			baseCPID = cp.ID
		}
	}
	_, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tNoRB.Thread.ID, Type: domain.CmdCheckpointRollback},
		CheckpointID: baseCPID,
		RestoreFiles: true,
	}, orchestrator.WithForceRollback(true))
	if !errors.Is(err, orchestrator.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for non-rollback provider, got %v", err)
	}
	if got := h.ReadFile("app.txt"); got != "mutated by non-rollback provider\n" {
		t.Fatalf("workspace file was mutated despite rollback rejection! got %q", got)
	}
	if len(noRollbackAdapter.RollbackCalls()) != 0 {
		t.Fatalf("expected 0 provider rollback calls, got %d", len(noRollbackAdapter.RollbackCalls()))
	}

	h.WriteFile("app.txt", "version 0\n")
	_, _ = h.Engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tNoRB.Thread.ID, Type: domain.CmdThreadDelete},
	})

	thread := h.CreateThread("Rollback capable")
	tid := thread.Thread.ID

	h.Mock.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"turn 1 ok"}, DelayPerStep: 5 * time.Millisecond},
		mock.TurnScript{TextDeltas: []string{"turn 2 ok"}, DelayPerStep: 5 * time.Millisecond},
	)

	r1 := h.Send(tid, "Make change 1")
	h.WaitFor(tid, "baseline 0", func(p domain.ThreadProjection) bool { return len(p.Checkpoints) >= 1 })
	h.WriteFile("app.txt", "version 1\n")
	h.WaitForRun(tid, *r1.RunID)

	r2 := h.Send(tid, "Make change 2")
	h.WriteFile("app.txt", "version 2\n")
	h.WriteFile("extra.txt", "should disappear on rollback\n")
	h.WaitForRun(tid, *r2.RunID)

	proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	var cp1 domain.Checkpoint
	for _, cp := range proj.Checkpoints {
		if cp.OrdinalWithinScope == 1 {
			cp1 = cp
		}
	}
	if cp1.ID == "" {
		t.Fatalf("expected checkpoint ordinal 1, got %+v", proj.Checkpoints)
	}

	sibling := h.CreateThread("Sibling sharing workspace")
	_, err = h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdCheckpointRollback},
		ScopeID:      cp1.ScopeID,
		CheckpointID: cp1.ID,
		RestoreFiles: true,
	})
	if !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		t.Fatalf("expected ErrSharedWorkspace when another thread shares workspace, got %v", err)
	}
	if got := h.ReadFile("app.txt"); got != "version 2\n" {
		t.Fatalf("files touched despite shared workspace rejection: %q", got)
	}

	_, _ = h.Engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: sibling.Thread.ID, Type: domain.CmdThreadDelete},
	})

	_, err = h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdCheckpointRollback},
		ScopeID:      cp1.ScopeID,
		CheckpointID: cp1.ID,
		RestoreFiles: true,
	})
	check.NoError(t, err, "RollbackToCheckpoint")

	afterRB := h.WaitFor(tid, "rollback completed", func(p domain.ThreadProjection) bool {
		if p.Thread.RollbackRequestID != nil {
			return false
		}
		for _, r := range p.Runs {
			if r.ID == *r2.RunID && r.Status == domain.RunStatusRolledBack {
				return true
			}
		}
		return false
	})

	if afterRB.Thread.RollbackFailure != nil {
		t.Fatalf("unexpected rollback failure: %+v", afterRB.Thread.RollbackFailure)
	}
	if len(h.Mock.RollbackCalls()) != 1 {
		t.Fatalf("expected 1 provider RollbackThread call, got %d", len(h.Mock.RollbackCalls()))
	}
	if got := h.ReadFile("app.txt"); got != "version 1\n" {
		t.Fatalf("expected app.txt reverted to version 1, got %q", got)
	}
	if h.FileExists("extra.txt") {
		t.Fatalf("expected extra.txt removed on rollback to checkpoint 1")
	}
	waitForSettledEffects(t, h, tid)
	refs, err := h.Checkpoints.ListRefs(context.Background(), h.RepoDir, string(tid))
	check.NoError(t, err, "ListRefs after rollback")
	if len(refs) != 3 || refs[0].Ordinal != 0 || refs[1].Ordinal != 1 || refs[2].Ordinal != 2 {
		t.Fatalf("expected refs [0, 1, 2] preserved for redo until next run, got %+v", refs)
	}
	redoRef, err := checkpoint.RedoRefName(string(tid))
	check.NoError(t, err, "RedoRefName")
	if hasRedo, err := h.Checkpoints.HasRef(context.Background(), h.RepoDir, redoRef); err != nil || !hasRedo {
		t.Fatalf("expected redo ref %s captured before rollback, hasRedo=%v err=%v", redoRef, hasRedo, err)
	}

	h.WriteFile("app.txt", "version 3\n")
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 3 ok"}})
	nextRun := h.WaitForRun(tid, *h.Send(tid, "Make a change after rollback").RunID)
	if nextRun.CheckpointID == nil {
		t.Fatal("expected a checkpoint for the turn after rollback")
	}
	waitForSettledEffects(t, h, tid)
	if hasRedo, err := h.Checkpoints.HasRef(context.Background(), h.RepoDir, redoRef); err != nil || hasRedo {
		t.Fatalf("expected redo ref pruned when next run started, hasRedo=%v err=%v", hasRedo, err)
	}
	refsAfterNext, err := h.Checkpoints.ListRefs(context.Background(), h.RepoDir, string(tid))
	check.NoError(t, err, "ListRefs after next run")
	if len(refsAfterNext) != 3 || refsAfterNext[0].Ordinal != 0 || refsAfterNext[1].Ordinal != 1 || refsAfterNext[2].Ordinal != 3 {
		t.Fatalf("expected stale ordinal 2 pruned and new ordinal 3 captured, got %+v", refsAfterNext)
	}
	turnDiff, err := h.Engine.Checkpoints.DiffCheckpoint(context.Background(), tid, *nextRun.CheckpointID, false)
	check.NoError(t, err, "diff after rollback")
	if !strings.Contains(turnDiff.Patch, "-version 1\n+version 3\n") {
		t.Fatalf("turn diff did not use the surviving checkpoint:\n%s", turnDiff.Patch)
	}
	fullDiff, err := h.Engine.Checkpoints.DiffCheckpoint(context.Background(), tid, *nextRun.CheckpointID, true)
	check.NoError(t, err, "full diff after rollback")
	if !strings.Contains(fullDiff.Patch, "-version 0\n+version 3\n") {
		t.Fatalf("full diff did not use the baseline:\n%s", fullDiff.Patch)
	}
}

func TestScenario6_ForkAndMidThreadProviderSwitch(t *testing.T) {
	t.Parallel()
	codexCaps := mock.DefaultCapabilities()
	codexAdapter := mock.New(
		mock.WithInstanceID("codex"),
		mock.WithDriver(domain.DriverCodex),
		mock.WithCapabilities(codexCaps),
	)
	acpNoForkCaps := mock.DefaultCapabilities()
	acpNoForkCaps.Threads.CanForkThread = false
	acpAdapter := mock.New(
		mock.WithInstanceID("acp-agent"),
		mock.WithDriver(domain.DriverACP),
		mock.WithCapabilities(acpNoForkCaps),
	)

	h := NewScenarioHarness(t, WithAdapters(codexAdapter, acpAdapter), WithDisableCheckpoints(true))

	h.Mock.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"Original analysis complete."}},
		mock.TurnScript{TextDeltas: []string{"Native fork continuation."}},
	)
	src := h.CreateThread("Source thread")
	r1 := h.Send(src.Thread.ID, "Analyze authentication module")
	h.WaitForRun(src.Thread.ID, *r1.RunID)

	nativeFork, err := h.Engine.Transfers.ForkThread(context.Background(), domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(src.Thread.ID, domain.CmdThreadFork),
		SourceThreadID: src.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Title:          "Native fork",
	})
	check.NoError(t, err, "ForkThread native")
	if nativeFork.Strategy != handoff.StrategyNativeFork {
		t.Fatalf("expected StrategyNativeFork, got %s", nativeFork.Strategy)
	}
	rf1 := h.Send(nativeFork.TargetThreadID, "Continue on native fork")
	h.WaitForRun(nativeFork.TargetThreadID, *rf1.RunID)
	if len(h.Mock.ForkCalls()) != 1 {
		t.Fatalf("expected 1 native ForkThread call on mock adapter, got %d", len(h.Mock.ForkCalls()))
	}

	acpAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Continued on ACP."}})
	portableFork, err := h.Engine.Transfers.ForkThread(context.Background(), domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(src.Thread.ID, domain.CmdThreadFork),
		SourceThreadID: src.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Title:          "Portable ACP fork",
		ModelSelection: &domain.ModelSelection{InstanceID: "acp-agent", Model: "acp-1"},
	})
	check.NoError(t, err, "ForkThread portable")
	if portableFork.Strategy != handoff.StrategyPortableContext || portableFork.Handoff == nil {
		t.Fatalf("expected StrategyPortableContext with handoff, got %+v", portableFork)
	}
	rf2 := h.Send(portableFork.TargetThreadID, "Now finish in ACP")
	h.WaitForRun(portableFork.TargetThreadID, *rf2.RunID)

	acpStarts := acpAdapter.StartCalls()
	if len(acpStarts) != 1 || len(acpStarts[0].AppContext) == 0 || !strings.Contains(acpStarts[0].AppContext[0].Text, "Analyze authentication module") {
		t.Fatalf("expected portable handoff injected into ACP StartTurn AppContext, got %+v", acpStarts)
	}

	codexAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Codex took over cleanly."}})
	sw, err := h.Engine.Transfers.SwitchProvider(context.Background(), domain.ProviderSwitchCommand{
		BaseCommand:    domain.NewBaseCommand(src.Thread.ID, domain.CmdProviderSwitch),
		ModelSelection: domain.ModelSelection{InstanceID: "codex", Model: "gpt-5-codex"},
	})
	check.NoError(t, err, "SwitchProvider")
	if sw.Strategy != handoff.StrategyPortableContext || sw.Handoff == nil {
		t.Fatalf("expected portable handoff on cross-driver switch, got %+v", sw)
	}

	rSw := h.Send(src.Thread.ID, "Keep going with Codex")
	h.WaitForRun(src.Thread.ID, *rSw.RunID)

	codexStarts := codexAdapter.StartCalls()
	if len(codexStarts) != 1 || len(codexStarts[0].AppContext) == 0 || !strings.Contains(codexStarts[0].AppContext[0].Text, "Original analysis complete.") {
		t.Fatalf("expected portable handoff injected into Codex after SwitchProvider, got %+v", codexStarts)
	}
}

func TestScenario7_ADelegatedTaskWakesItsParentOnce(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(
		mock.TurnScript{WaitForSteer: true},
		mock.TurnScript{TextDeltas: []string{"Subagent audit found 0 issues."}},
	)
	parentRun := startTurn(h, pid, "audit this")
	commandID := domain.NewCommandID()
	request := func(c *domain.DelegatedTaskRequestCommand) { c.CommandID = commandID }
	task := mustDelegate(h, pid, "Audit security headers", request)

	child, ok, err := h.Engine.Threads.GetThreadProjection(ctx, task.ChildThreadID)
	if err != nil || !ok {
		t.Fatalf("get child projection: %v", err)
	}
	lineage := child.Thread.Lineage
	if !lineage.IsDelegatedTask() || lineage.RootThreadID != pid || *lineage.ParentThreadID != pid {
		t.Fatalf("unexpected child lineage: %+v", lineage)
	}
	listed, err := h.Engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{})
	check.NoError(t, err, "ListThreadShells")
	if len(listed) != 1 || listed[0].ID != pid {
		t.Fatalf("expected only the parent in the thread list, got %+v", listed)
	}
	again := mustDelegate(h, pid, "Audit security headers", request)
	if !again.Duplicate || again.ChildThreadID != task.ChildThreadID || again.ChildRunID != task.ChildRunID {
		t.Fatalf("expected a replayed request to return the same task, got %+v and %+v", again, task)
	}

	reported := waitForTask(h, pid, task.SubagentID, domain.SubagentStatusCompleted)
	if result := taskByID(reported, task.SubagentID).Result; result != "Subagent audit found 0 issues." {
		t.Fatalf("expected the child's reply as the task result, got %q", result)
	}
	if len(reported.Subagents) != 1 || len(reported.Runs) != 2 || reported.Runs[1].Status != domain.RunStatusQueued {
		t.Fatalf("expected one task and a result waiting behind the running turn, got tasks=%d runs=%+v",
			len(reported.Subagents), reported.Runs)
	}

	h.Send(pid, "wrap up", steer)
	h.WaitForRun(pid, parentRun)
	h.WaitForRun(pid, reported.Runs[1].ID)
	if _, err := h.Engine.Dispatch(ctx, domain.DelegatedTaskCompleteCommand{
		BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: pid, Type: domain.CmdDelegatedTaskComplete},
		ParentThreadID: pid,
		SubagentID:     task.SubagentID,
		Status:         domain.SubagentStatusFailed,
	}); err != nil {
		t.Fatalf("repeat completion: %v", err)
	}
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	settled, _, _ := h.Engine.Threads.GetThreadProjection(ctx, pid)
	if len(settled.Runs) != 2 || settled.Runs[1].Status != domain.RunStatusCompleted ||
		taskByID(settled, task.SubagentID).Status != domain.SubagentStatusCompleted {
		t.Fatalf("expected exactly one completed result turn, got runs=%+v tasks=%+v", settled.Runs, settled.Subagents)
	}
	texts := startedTexts(h.Mock)
	if len(texts) != 3 || !strings.Contains(texts[2], string(task.SubagentID)) {
		t.Fatalf("expected the parent to be told which task finished, got %q", texts)
	}
}

func TestScenario7_ADelegatedTaskWaitsForItsBackgroundSubagents(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"Started a helper."}},
	)
	startTurn(h, pid, "audit this")
	task := mustDelegate(h, pid, "Audit security headers")
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)
	running := waitForRunningRun(h, task.ChildThreadID, task.ChildRunID)
	child := nativeSubagentRun{
		h: h, threadID: task.ChildThreadID, runID: task.ChildRunID,
		attempt: activeAttempt(running, task.ChildRunID),
	}
	helper := child.start("helper")
	child.finishTurn()
	waitForSettledEffects(t, h, pid)
	_, err := h.Engine.Dispatch(t.Context(), domain.DelegatedTaskCompleteCommand{
		BaseCommand:    domain.NewBaseCommand(pid, domain.CmdDelegatedTaskComplete),
		ParentThreadID: pid, SubagentID: task.SubagentID,
		Status: domain.SubagentStatusCompleted, Result: "early result",
	})
	check.NoError(t, err, "delayed completion")

	parent, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), pid)
	if status := taskByID(parent, task.SubagentID).Status; status != domain.SubagentStatusRunning {
		t.Fatalf("expected the task to wait for its background subagent, got %s", status)
	}

	helper.Status = domain.SubagentStatusCompleted
	child.report(helper)
	waitForTask(h, pid, task.SubagentID, domain.SubagentStatusCompleted)
}

func TestScenario7_ATaskThatChangesOnlyOptionsKeepsTheParentModel(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	selection := domain.ModelSelection{
		InstanceID: h.Mock.InstanceID(),
		Model:      "chosen-model",
		Options:    map[string]any{"effort": "low", "fastMode": true},
	}
	pid := h.CreateThread("Parent thread", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = selection
	}).Thread.ID
	startTurn(h, pid, "coordinate")
	task := mustDelegate(h, pid, "think harder", func(c *domain.DelegatedTaskRequestCommand) {
		c.ModelSelection = domain.ModelSelection{Options: map[string]any{"effort": "high"}}
	})

	child, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), task.ChildThreadID)
	check.NoError(t, err, "load the task thread")
	want := domain.ModelSelection{
		InstanceID: selection.InstanceID,
		Model:      selection.Model,
		Options:    map[string]any{"effort": "high", "fastMode": true},
	}
	if !reflect.DeepEqual(child.Thread.ModelSelection, want) {
		t.Fatalf("expected the parent model with the new option, got %+v", child.Thread.ModelSelection)
	}
}

func TestScenario7_DelegationStaysWithinTheRunningTurnAndItsPermissions(t *testing.T) {
	t.Parallel()
	holding := mock.New(mock.WithInstanceID("holding"),
		mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}))
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithAdapters(holding))
	ctx := context.Background()
	pid := h.CreateThread("Parent thread", onInstance(holding)).Thread.ID
	rejected := func(name string, parent domain.ThreadID, task string, opts ...func(*domain.DelegatedTaskRequestCommand)) {
		t.Helper()
		if _, err := delegateTask(h, parent, task, opts...); !errors.Is(err, orchestrator.ErrCommandRejected) {
			t.Fatalf("expected delegation to be rejected for %s, got %v", name, err)
		}
	}

	rejected("an idle parent", pid, "too early")
	parentRun := startTurn(h, pid, "coordinate")
	rejected("a blank task", pid, "  ")
	rejected("more permissions than the parent", pid, "escalate", func(c *domain.DelegatedTaskRequestCommand) {
		c.RuntimeMode = domain.RuntimeModeFullAccess
	})
	rejected("another run", pid, "misdirected", func(c *domain.DelegatedTaskRequestCommand) {
		c.ParentRunID = domain.NewRunID()
	})

	var tasks []orchestrator.SpawnSubagentResult
	for i := range 8 {
		tasks = append(tasks, mustDelegate(h, pid, fmt.Sprintf("task %d", i)))
	}
	rejected("a ninth running task", pid, "one too many")
	waitForRunningTurn(h, tasks[0].ChildThreadID, tasks[0].ChildRunID)
	rejected("a delegated task", tasks[0].ChildThreadID, "grandchild")

	stop := func(id domain.NodeID) error {
		_, err := h.Engine.Dispatch(ctx, domain.SubagentStopCommand{
			BaseCommand: domain.BaseCommand{ThreadID: pid, Type: domain.CmdSubagentStop},
			SubagentID:  id,
		})
		return err
	}
	if err := stop(domain.NewNodeID()); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("expected stopping an unknown task to be rejected, got %v", err)
	}
	check.NoError(t, stop(tasks[0].SubagentID), "StopSubagent")
	afterStop := waitForTask(h, pid, tasks[0].SubagentID, domain.SubagentStatusInterrupted)
	if len(afterStop.RunningTasks()) != 7 || len(afterStop.Runs) != 1 {
		t.Fatalf("expected only the stopped task to end without waking the parent, got running=%d runs=%d",
			len(afterStop.RunningTasks()), len(afterStop.Runs))
	}
	tasks = append(tasks, mustDelegate(h, pid, "replacement"))

	if _, err := h.Engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: pid}, RunID: parentRun,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	for _, task := range tasks[1:] {
		waitForTask(h, pid, task.SubagentID, domain.SubagentStatusInterrupted)
		if run := h.WaitForRun(task.ChildThreadID, task.ChildRunID); run.Status != domain.RunStatusInterrupted {
			t.Fatalf("expected the interrupt to reach %s, got %s", task.ChildThreadID, run.Status)
		}
	}
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	proj, _, _ := h.Engine.Threads.GetThreadProjection(ctx, pid)
	if len(proj.Runs) != 1 {
		t.Fatalf("expected an interrupted parent not to be woken, got %+v", proj.Runs)
	}
}

func TestScenario7_TighteningAParentReachesItsDelegatedTasks(t *testing.T) {
	t.Parallel()
	hold := mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true})
	live := mock.New(mock.WithInstanceID("live"), hold, mock.WithLivePermissions(nil))
	caps := mock.DefaultCapabilities()
	caps.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeFullAccess}
	loose := mock.New(mock.WithInstanceID("loose"), hold, mock.WithCapabilities(caps))
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithAdapters(live, loose))
	pid := h.CreateThread("Parent thread", onInstance(live), withFullAccess).Thread.ID
	startTurn(h, pid, "coordinate")
	follower := mustDelegate(h, pid, "can follow")
	stuck := mustDelegate(h, pid, "cannot follow", func(c *domain.DelegatedTaskRequestCommand) {
		c.ModelSelection = domain.ModelSelection{InstanceID: loose.InstanceID(), Model: "mock-model-1"}
	})
	waitForRunningTurn(h, follower.ChildThreadID, follower.ChildRunID)
	waitForRunningTurn(h, stuck.ChildThreadID, stuck.ChildRunID)

	setRuntimeMode(h, pid, domain.RuntimeModeApprovalRequired)

	h.WaitFor(follower.ChildThreadID, "child to be tightened", func(p domain.ThreadProjection) bool {
		return p.Thread.RuntimeMode == domain.RuntimeModeApprovalRequired
	})
	reported := waitForTask(h, pid, stuck.SubagentID, domain.SubagentStatusInterrupted)
	if run := h.WaitForRun(stuck.ChildThreadID, stuck.ChildRunID); run.Status != domain.RunStatusInterrupted {
		t.Fatalf("expected a task that cannot be tightened to stop, got %s", run.Status)
	}
	if taskByID(reported, follower.SubagentID).Status != domain.SubagentStatusRunning {
		t.Fatalf("expected the tightened task to keep running, got %+v", reported.Subagents)
	}
	if len(reported.Runs) != 2 || reported.Runs[1].Status != domain.RunStatusQueued {
		t.Fatalf("expected the parent to be told its task stopped, got %+v", reported.Runs)
	}
}

func TestScenario7_ATaskResultIsHeldAfterACrash(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true}, mock.TurnScript{WaitForInterrupt: true})
	parentRun := startTurn(h, pid, "coordinate")
	task := mustDelegate(h, pid, "long work")
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)
	h.Send(pid, "wrap up", steer)
	h.WaitForRun(pid, parentRun)

	heal := rejectEvents(t, h, "crash", "1 = 1")
	h.Close()
	heal()
	h.Restart()

	reported := waitForTask(h, pid, task.SubagentID, domain.SubagentStatusInterrupted)
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	if len(reported.Runs) != 2 || reported.Runs[1].Status != domain.RunStatusQueued || !reported.Runs[1].QueueHeld {
		t.Fatalf("expected the task result to wait for the user after a restart, got %+v", reported.Runs)
	}
	if calls := h.Mock.StartCalls(); len(calls) != 0 {
		t.Fatalf("expected nothing to be sent after a restart, got %+v", calls)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.QueueResumeCommand{
		BaseCommand: domain.BaseCommand{ThreadID: pid},
	}); err != nil {
		t.Fatalf("ResumeQueue: %v", err)
	}
	if run := h.WaitForRun(pid, reported.Runs[1].ID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected the resumed result turn to complete, got %s", run.Status)
	}
}

func TestScenario7_AResultTheParentReadWakesItOnlyIfItAskedForAlways(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true}, mock.TurnScript{}, mock.TurnScript{})
	parentRun := startTurn(h, pid, "coordinate")
	settled := mustDelegate(h, pid, "quiet work")
	always := mustDelegate(h, pid, "loud work", func(c *domain.DelegatedTaskRequestCommand) {
		c.CompletionWake = domain.CompletionWakeAlways
	})
	waitForTask(h, pid, settled.SubagentID, domain.SubagentStatusCompleted)
	waitForTask(h, pid, always.SubagentID, domain.SubagentStatusCompleted)
	for _, task := range []domain.NodeID{settled.SubagentID, always.SubagentID} {
		if _, err := h.Engine.Dispatch(ctx, domain.DelegatedTaskAcknowledgeCommand{
			BaseCommand: domain.BaseCommand{ThreadID: pid},
			SubagentID:  task,
		}); err != nil {
			t.Fatalf("acknowledge %s: %v", task, err)
		}
	}
	read, _, _ := h.Engine.Threads.GetThreadProjection(ctx, pid)
	if reader := taskByID(read, settled.SubagentID).ObservedByRunID; reader == nil || *reader != parentRun {
		t.Fatalf("expected the running turn to be recorded as the reader, got %v", reader)
	}

	heal := rejectEvents(t, h, "crash", "1 = 1")
	h.Close()
	heal()
	h.Restart()

	restarted, _, _ := h.Engine.Threads.GetThreadProjection(ctx, pid)
	queued := restarted.QueuedPrompts()
	wakes := func(run domain.Run) bool {
		return slices.ContainsFunc(restarted.Messages, func(m domain.ConversationMessage) bool {
			return m.ID == run.UserMessageID && strings.Contains(m.Text, string(always.SubagentID))
		})
	}
	if len(queued) != 1 || !wakes(queued[0]) {
		t.Fatalf("expected only the always task to still wake the parent after a restart, got %+v", queued)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.QueueResumeCommand{BaseCommand: domain.BaseCommand{ThreadID: pid}}); err != nil {
		t.Fatalf("ResumeQueue: %v", err)
	}
	h.WaitForRun(pid, queued[0].ID)
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	texts := startedTexts(h.Mock)
	var wakeTexts []string
	for _, text := range texts {
		if strings.Contains(text, string(settled.SubagentID)) {
			t.Fatalf("expected wake to leave out the result the parent read, got %q", texts)
		}
		if strings.Contains(text, string(always.SubagentID)) {
			wakeTexts = append(wakeTexts, text)
		}
	}
	if len(wakeTexts) != 1 {
		t.Fatalf("expected one wake for the always task, got %q", texts)
	}
}

func TestScenario7_WaitingOnAThreadCoversItsDelegatedTasks(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithEngineConfig(stallQuickly))
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true}, mock.TurnScript{WaitForSteer: true})
	parentRun := startTurn(h, pid, "coordinate")
	task := mustDelegate(h, pid, "slow work")
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)
	h.Send(pid, "wrap up", steer)
	h.WaitForRun(pid, parentRun)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- h.Engine.WaitThreadSettled(ctx, pid) }()
	select {
	case err := <-waited:
		t.Fatalf("expected waiting to continue while the task runs, got %v", err)
	case <-time.After(3 * quickStall):
	}

	h.Send(task.ChildThreadID, "finish", steer)
	check.NoError(t, <-waited, "WaitThreadSettled")
	proj, _, _ := h.Engine.Threads.GetThreadProjection(ctx, pid)
	if len(proj.Runs) != 2 || proj.Runs[1].Status != domain.RunStatusCompleted {
		t.Fatalf("expected waiting to end after the result turn, got %+v", proj.Runs)
	}
}

func TestScenario9_DeletingAParentRemovesItsDelegatedThreadsButNotItsForks(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	pid := h.CreateThread("Parent thread").Thread.ID
	first := h.Send(pid, "first")
	h.WaitForRun(pid, *first.RunID)
	forkID := forkLatest(h, pid)
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{WaitForInterrupt: true})
	startTurn(h, pid, "coordinate")
	h.WriteFile("uncommitted.txt", "only in the parent")
	task := mustDelegate(h, pid, "isolated work", func(c *domain.DelegatedTaskRequestCommand) {
		c.Workspace = &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree}
	})
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)
	child, _, _ := h.Engine.Threads.GetThreadProjection(ctx, task.ChildThreadID)
	worktree := child.Thread.WorktreePath
	if _, err := os.Stat(filepath.Join(worktree, "app.txt")); worktree == "" || worktree == h.RepoDir || err != nil {
		t.Fatalf("expected the task to get its own checkout of HEAD, got %q: %v", worktree, err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "uncommitted.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected uncommitted parent files to stay out of the task checkout, got %v", err)
	}

	deleteThreadAndSettle(t, h, pid)

	h.WaitFor(task.ChildThreadID, "delegated thread to be deleted", func(p domain.ThreadProjection) bool {
		return p.Thread.DeletedAt != nil
	})
	waitForSettledEffects(t, h, task.ChildThreadID)
	if _, err := os.Stat(worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the task checkout to be removed, got %v", err)
	}
	fork, _, _ := h.Engine.Threads.GetThreadProjection(ctx, forkID)
	if fork.Thread.DeletedAt != nil || !h.FileExists("uncommitted.txt") {
		t.Fatalf("expected the fork and the parent's files to survive, deleted=%v", fork.Thread.DeletedAt)
	}
}

const quickStall = 200 * time.Millisecond

func stallQuickly(config *orchestrator.EngineConfig) { config.StallTimeout = quickStall }

func TestScenario7_ATaskThatCannotReportBackIsReportedAsAStall(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithEngineConfig(stallQuickly))
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true}, mock.TurnScript{TextDeltas: []string{"done"}})
	parentRun := startTurn(h, pid, "coordinate")
	loseEffects(t, h, domain.EffectSubagentDeliver)
	task := mustDelegate(h, pid, "quick work")
	h.WaitForRun(task.ChildThreadID, task.ChildRunID)
	h.Send(pid, "wrap up", steer)
	h.WaitForRun(pid, parentRun)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Engine.WaitThreadSettled(ctx, pid); !errors.Is(err, orchestrator.ErrStalled) {
		t.Fatalf("expected the missing task result to be reported, got %v", err)
	}
}

func TestScenario7_StoppingAnIdleThreadStopsItsDelegatedTasks(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	pid := h.CreateThread("Parent thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true}, mock.TurnScript{WaitForInterrupt: true})
	parentRun := startTurn(h, pid, "coordinate")
	task := mustDelegate(h, pid, "slow work")
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)
	h.Send(pid, "wrap up", steer)
	h.WaitForRun(pid, parentRun)

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
		BaseCommand:        domain.BaseCommand{ThreadID: pid, Type: domain.CmdThreadStop},
		StopDelegatedTasks: true,
	}); err != nil {
		t.Fatalf("StopThread: %v", err)
	}
	stopped := waitForTask(h, pid, task.SubagentID, domain.SubagentStatusInterrupted)
	if run := h.WaitForRun(task.ChildThreadID, task.ChildRunID); run.Status != domain.RunStatusInterrupted || len(stopped.Runs) != 1 {
		t.Fatalf("expected the task to be interrupted without waking its parent, task=%s runs=%+v", run.Status, stopped.Runs)
	}
}

func TestScenario7_ATurnBeingStoppedCannotDelegate(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	slow := mock.New(mock.WithInstanceID("slow"),
		mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}),
		mock.WithInterruptHook(func(ctx context.Context) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithAdapters(slow))
	defer unblock()
	pid := h.CreateThread("Parent thread", onInstance(slow)).Thread.ID
	runID := startTurn(h, pid, "coordinate")
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: pid}, RunID: runID,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	if _, err := delegateTask(h, pid, "too late"); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("expected a turn that is being stopped not to delegate, got %v", err)
	}
	unblock()
	h.WaitForRun(pid, runID)
}

func TestScenario9_ADelegatedCheckoutStartsFromTheParentsCommit(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	parent := h.CreateThread("Parent thread", func(in *orchestrator.CreateThreadInput) { in.CreateWorktree = true }).Thread
	commitFile(t, parent.WorktreePath, "parent.txt", "committed by the parent")
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{WaitForInterrupt: true})
	startTurn(h, parent.ID, "coordinate")
	task := mustDelegate(h, parent.ID, "isolated work", func(c *domain.DelegatedTaskRequestCommand) {
		c.Workspace = &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree}
	})
	waitForRunningTurn(h, task.ChildThreadID, task.ChildRunID)

	child, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), task.ChildThreadID)
	content, err := os.ReadFile(filepath.Join(child.Thread.WorktreePath, "parent.txt"))
	if err != nil || string(content) != "committed by the parent" || child.Thread.WorktreePath == parent.WorktreePath {
		t.Fatalf("expected a separate checkout of the parent's commit, got %q %q: %v", child.Thread.WorktreePath, content, err)
	}
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	for _, args := range [][]string{{"add", name}, {"commit", "-m", "add " + name}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=xocode-test",
			"GIT_AUTHOR_EMAIL=test@xocode.local",
			"GIT_COMMITTER_NAME=xocode-test",
			"GIT_COMMITTER_EMAIL=test@xocode.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func delegateTask(
	h *ScenarioHarness,
	parentID domain.ThreadID,
	task string,
	opts ...func(*domain.DelegatedTaskRequestCommand),
) (orchestrator.SpawnSubagentResult, error) {
	cmd := domain.DelegatedTaskRequestCommand{
		BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: parentID, Type: domain.CmdDelegatedTaskRequest},
		ParentThreadID: parentID,
		Task:           task,
	}
	for _, opt := range opts {
		opt(&cmd)
	}
	return h.Engine.Delegation.SpawnSubagent(context.Background(), cmd)
}

func mustDelegate(
	h *ScenarioHarness,
	parentID domain.ThreadID,
	task string,
	opts ...func(*domain.DelegatedTaskRequestCommand),
) orchestrator.SpawnSubagentResult {
	h.T.Helper()
	result, err := delegateTask(h, parentID, task, opts...)
	if err != nil {
		h.T.Fatalf("delegate %q: %v", task, err)
	}
	return result
}

func waitForRunningTurn(h *ScenarioHarness, threadID domain.ThreadID, runID domain.RunID) {
	h.T.Helper()
	h.WaitFor(threadID, "provider turn is running", func(p domain.ThreadProjection) bool {
		attempt := activeAttempt(p, runID).ID
		return slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.RunAttemptID != nil && *turn.RunAttemptID == attempt && turn.Status == domain.ProviderTurnRunning
		})
	})
}

func startTurn(h *ScenarioHarness, threadID domain.ThreadID, text string) domain.RunID {
	h.T.Helper()
	runID := *h.Send(threadID, text).RunID
	waitForRunningTurn(h, threadID, runID)
	return runID
}

func taskByID(proj domain.ThreadProjection, id domain.NodeID) domain.Subagent {
	for _, sub := range proj.Subagents {
		if sub.ID == id {
			return sub
		}
	}
	return domain.Subagent{}
}

func waitForTask(
	h *ScenarioHarness,
	parentID domain.ThreadID,
	taskID domain.NodeID,
	status domain.SubagentStatus,
) domain.ThreadProjection {
	h.T.Helper()
	return h.WaitFor(parentID, "task to be "+string(status), func(p domain.ThreadProjection) bool {
		return taskByID(p, taskID).Status == status
	})
}

func TestScenario8_CrashAndProcessLossRecovery(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))

	thread := h.CreateThread("Crash recovery thread")
	tid := thread.Thread.ID
	now := time.Now().UTC()

	proj, ok, err := h.Store.Projections().Get(context.Background(), tid)
	if err != nil || !ok {
		t.Fatalf("load projection: %v", err)
	}

	psID := domain.NewProviderSessionID()
	ptID := domain.NewProviderThreadID()
	turnID := domain.NewProviderTurnID()
	runID := domain.NewRunID()
	attID := domain.NewRunAttemptID()
	nodeID := domain.NewNodeID()
	reqID := domain.NewRuntimeRequestID()
	subID := domain.NewNodeID()
	toolItemID := domain.NewTurnItemID()

	proj.ProviderSessions = append(proj.ProviderSessions, domain.ProviderSession{
		ID:                 psID,
		Driver:             domain.DriverMock,
		ProviderInstanceID: h.Mock.InstanceID(),
		Status:             domain.ProviderSessionRunning,
		Cwd:                h.RepoDir,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	proj.ProviderThreads = append(proj.ProviderThreads, domain.ProviderThread{
		ID:                 ptID,
		Driver:             domain.DriverMock,
		ProviderInstanceID: h.Mock.InstanceID(),
		ProviderSessionID:  &psID,
		AppThreadID:        &tid,
		Status:             domain.ProviderThreadActive,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	proj.Thread.ActiveProviderThreadID = &ptID
	proj.Runs = append(proj.Runs, domain.Run{
		ID:                 runID,
		ThreadID:           tid,
		Ordinal:            1,
		ProviderInstanceID: h.Mock.InstanceID(),
		ModelSelection:     proj.Thread.ModelSelection,
		ProviderThreadID:   &ptID,
		RootNodeID:         &nodeID,
		ActiveAttemptID:    &attID,
		Status:             domain.RunStatusRunning,
		RequestedAt:        now,
		StartedAt:          &now,
	})
	proj.Attempts = append(proj.Attempts, domain.RunAttempt{
		ID:                 attID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         nodeID,
		ProviderInstanceID: h.Mock.InstanceID(),
		ProviderThreadID:   ptID,
		ProviderTurnID:     &turnID,
		Status:             domain.RunAttemptStatusRunning,
		StartedAt:          &now,
	})
	proj.ProviderTurns = append(proj.ProviderTurns, domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: ptID,
		NodeID:           nodeID,
		RunAttemptID:     &attID,
		Ordinal:          1,
		Status:           domain.ProviderTurnRunning,
		StartedAt:        &now,
	})
	proj.TurnItems = append(proj.TurnItems, domain.TurnItem{
		ID:        toolItemID,
		Type:      domain.TurnItemCommandExecution,
		ThreadID:  tid,
		RunID:     &runID,
		Status:    domain.TurnItemStatusRunning,
		Command:   "go test ./...",
		StartedAt: &now,
		UpdatedAt: now,
	})
	proj.RuntimeRequests = append(proj.RuntimeRequests, domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       tid,
		RunID:          &runID,
		NodeID:         nodeID,
		ProviderTurnID: &turnID,
		Kind:           domain.RequestKindCommand,
		Status:         domain.RuntimeRequestPending,
		Prompt:         "Allow command?",
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &psID,
		},
		CreatedAt: now,
	})
	proj.Subagents = append(proj.Subagents, domain.Subagent{
		ID:                 subID,
		ThreadID:           tid,
		RunID:              &runID,
		ParentNodeID:       nodeID,
		Origin:             domain.SubagentOriginProviderNative,
		ProviderInstanceID: h.Mock.InstanceID(),
		Status:             domain.SubagentStatusRunning,
		Title:              "Orphaned subagent",
		UpdatedAt:          now,
	})

	// Stop worker first so it doesn't touch the injected dead-process effect before we simulate crash!
	h.Close()
	st, err := store.Open(context.Background(), h.DBPath)
	check.NoError(t, err, "reopen db to inject crash state")
	check.NoError(t, st.Projections().Upsert(context.Background(), proj, 10), "upsert crashed projection")
	deadEffID := domain.NewEffectID()
	if err := st.Outbox().Enqueue(context.Background(), []domain.PendingOutboxEffect{
		{
			ID:        deadEffID,
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Request: domain.OutboxEffectRequest{
				Type:  domain.EffectProviderTurnStart,
				RunID: &runID,
			},
		},
	}); err != nil {
		t.Fatalf("enqueue dead-process effect: %v", err)
	}
	_ = st.Close()

	summary := h.Restart()

	if summary.RetiredEffects < 1 {
		t.Fatalf("expected dead-process effect to be retired, got summary=%+v", summary)
	}
	if summary.InterruptedRuns != 1 || summary.StoppedSessions != 1 || summary.ClosedRequests != 1 || summary.SettledTurnItems < 1 || summary.SettledSubagents != 1 {
		t.Fatalf("unexpected recovery summary: %+v", summary)
	}

	time.Sleep(60 * time.Millisecond)
	if len(h.Mock.StartCalls()) != 0 {
		t.Fatalf("V2 invariant violation: dead-process prompt was re-sent on restart! calls=%d", len(h.Mock.StartCalls()))
	}

	effRow, found, err := h.Store.Outbox().Get(context.Background(), deadEffID)
	if err != nil || !found || effRow.Status != domain.OutboxStatusCancelled {
		t.Fatalf("expected dead-process effect cancelled, got found=%v status=%s err=%v", found, effRow.Status, err)
	}

	recovered, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	if recovered.Runs[0].Status != domain.RunStatusInterrupted || recovered.Runs[0].RecoveryNote == "" {
		t.Fatalf("expected stale run interrupted with recovery note, got %+v", recovered.Runs[0])
	}
	if recovered.ProviderSessions[0].Status != domain.ProviderSessionStopped {
		t.Fatalf("expected stale session stopped, got %s", recovered.ProviderSessions[0].Status)
	}
	if recovered.RuntimeRequests[0].Status != domain.RuntimeRequestCancelled || recovered.RuntimeRequests[0].ResponseCapability.Type != "not_resumable" {
		t.Fatalf("expected pending request cancelled & not_resumable, got %+v", recovered.RuntimeRequests[0])
	}
	if recovered.TurnItems[0].Status != domain.TurnItemStatusInterrupted {
		t.Fatalf("expected running tool item interrupted, got %s", recovered.TurnItems[0].Status)
	}
	if recovered.Subagents[0].Status != domain.SubagentStatusInterrupted {
		t.Fatalf("expected running subagent interrupted, got %s", recovered.Subagents[0].Status)
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Resumed cleanly after restart."}})
	res := h.Send(tid, "Continue where we left off")
	r2 := h.WaitForRun(tid, *res.RunID)
	if r2.Status != domain.RunStatusCompleted {
		t.Fatalf("expected resumed run completed, got %s", r2.Status)
	}
}

func TestScenario9_WorktreeLifecycleAndDeleteCleanup(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)

	wtPath := filepath.Join(h.TempDir, "wt-feature")
	thread := h.CreateThread("Worktree thread", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.Branch = "feat/wt-test"
		in.WorktreePath = wtPath
	})
	tid := thread.Thread.ID

	if thread.Thread.WorktreePath == "" || thread.Thread.Branch != "feat/wt-test" {
		t.Fatalf("expected worktree populated on thread, got path=%q branch=%q", thread.Thread.WorktreePath, thread.Thread.Branch)
	}
	if _, err := os.Stat(thread.Thread.WorktreePath); err != nil {
		t.Fatalf("expected worktree directory to exist: %v", err)
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Worktree turn done."}})
	r1 := h.Send(tid, "Work inside isolated worktree")
	h.WaitForRun(tid, *r1.RunID)

	refsBefore, err := h.Checkpoints.ListRefs(context.Background(), h.RepoDir, string(tid))
	if err != nil || len(refsBefore) == 0 {
		t.Fatalf("expected checkpoint refs before delete, got %+v err=%v", refsBefore, err)
	}

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadDelete),
	}); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		unsettled, _ := h.Store.Outbox().ListByThread(context.Background(), tid, true)
		if len(unsettled) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	refsAfter, err := h.Checkpoints.ListRefs(context.Background(), h.RepoDir, string(tid))
	check.NoError(t, err, "ListRefs after delete")
	if len(refsAfter) != 0 {
		t.Fatalf("expected all hidden checkpoint refs purged on DeleteThread, remaining: %+v", refsAfter)
	}
	if _, err := os.Stat(thread.Thread.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktree directory removed on DeleteThread, stat err=%v", err)
	}
}

func TestScenario9_SharedWorktreeSurvivesUntilItsLastThreadIsDeleted(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	source := h.CreateThread("Source", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.Branch = "feat/shared"
		in.WorktreePath = filepath.Join(h.TempDir, "wt-shared")
	})
	sourceID := source.Thread.ID
	wt := source.Thread.WorktreePath
	first := h.Send(sourceID, "Work inside the worktree")
	h.WaitForRun(sourceID, *first.RunID)

	fork, err := h.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: sourceID, Type: domain.CmdThreadFork},
		SourceThreadID: sourceID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
	})
	check.NoError(t, err, "ForkThread")

	unsaved := filepath.Join(wt, "uncommitted.txt")
	check.NoError(t, os.WriteFile(unsaved, []byte("not committed\n"), 0o644), "write uncommitted file")

	deleteThreadAndSettle(t, h, fork.TargetThreadID)
	if _, err := os.Stat(unsaved); err != nil {
		t.Fatalf("deleting a fork removed the source thread's uncommitted work: %v", err)
	}

	second, err := h.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: sourceID, Type: domain.CmdThreadFork},
		SourceThreadID: sourceID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
	})
	check.NoError(t, err, "second ForkThread")
	if _, err := h.Engine.Dispatch(ctx, domain.ThreadArchiveCommand{
		BaseCommand: domain.BaseCommand{ThreadID: second.TargetThreadID, Type: domain.CmdThreadArchive},
	}); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}

	deleteThreadAndSettle(t, h, sourceID)
	if _, err := os.Stat(unsaved); err != nil {
		t.Fatalf("deleting the source removed a worktree an archived fork still uses: %v", err)
	}
	if refs, err := h.Checkpoints.ListRefs(ctx, h.RepoDir, string(sourceID)); err != nil || len(refs) != 0 {
		t.Fatalf("expected the deleted source's checkpoint refs purged, refs=%+v err=%v", refs, err)
	}

	deleteThreadAndSettle(t, h, second.TargetThreadID)
	if _, err := os.Stat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the worktree removed with its last thread, stat err=%v", err)
	}
}

func TestScenario9_DeletePurgesRefsAfterTheWorktreeWasRemovedByHand(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	thread := h.CreateThread("Removed by hand", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.WorktreePath = filepath.Join(h.TempDir, "wt-gone")
	})
	id := thread.Thread.ID
	run := h.Send(id, "Work inside the worktree")
	h.WaitForRun(id, *run.RunID)
	h.WaitFor(id, "checkpoint captured", func(p domain.ThreadProjection) bool { return len(p.Checkpoints) > 0 })
	check.NoError(t, checkpoint.RemoveWorktree(ctx, h.RepoDir, thread.Thread.WorktreePath, true), "remove worktree")

	deleteThreadAndSettle(t, h, id)
	if refs, err := h.Checkpoints.ListRefs(ctx, h.RepoDir, string(id)); err != nil || len(refs) != 0 {
		t.Fatalf("expected checkpoint refs purged, refs=%+v err=%v", refs, err)
	}
}

func TestScenario9_DeleteKeepsABorrowedCheckout(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	info, err := checkpoint.CreateWorktree(ctx, h.RepoDir, "main", "feat/mine", filepath.Join(h.TempDir, "wt-mine"))
	check.NoError(t, err, "create the user's worktree")
	unsaved := filepath.Join(info.Path, "local-note.txt")
	check.NoError(t, os.WriteFile(unsaved, []byte("not committed\n"), 0o644), "write uncommitted file")

	thread := h.CreateThread("Borrowed checkout", func(in *orchestrator.CreateThreadInput) {
		in.WorktreePath = info.Path
		in.Branch = info.Branch
	})
	deleteThreadAndSettle(t, h, thread.Thread.ID)

	if _, err := os.Stat(unsaved); err != nil {
		t.Fatalf("deleting the thread removed the pre-existing checkout it only borrowed: %v", err)
	}
}

func TestScenario9_FailedCreateRemovesTheWorktreeItMade(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	db, err := sql.Open("sqlite", "file:"+h.DBPath+"?_pragma=busy_timeout(5000)")
	check.NoError(t, err, "open database")
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_threads BEFORE INSERT ON thread_projections
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	input := orchestrator.CreateThreadInput{
		ProjectID:      h.Project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: h.Mock.InstanceID(), Model: "mock-model-1"},
		CreateWorktree: true,
		Branch:         "feat/doomed",
		BaseBranch:     "main",
		WorktreePath:   filepath.Join(h.TempDir, "wt-doomed"),
	}
	if _, err := h.Engine.Threads.CreateThread(ctx, input); err == nil {
		t.Fatal("expected the injected storage failure to fail CreateThread")
	}
	if _, err := os.Stat(input.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed create left its worktree behind, stat err=%v", err)
	}

	if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_threads`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := h.Engine.Threads.CreateThread(ctx, input); err != nil {
		t.Fatalf("retrying the same create must work after the failure: %v", err)
	}
}

func TestScenario9_DeletedThreadsRejectLifecycleCommands(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	id := h.CreateThread("Short lived").Thread.ID
	deleteThreadAndSettle(t, h, id)

	base := func(kind domain.CommandType) domain.BaseCommand {
		return domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: id, Type: kind}
	}
	_, deleteErr := h.Engine.Dispatch(ctx, domain.ThreadDeleteCommand{BaseCommand: base(domain.CmdThreadDelete)})
	_, archiveErr := h.Engine.Dispatch(ctx, domain.ThreadArchiveCommand{BaseCommand: base(domain.CmdThreadArchive)})
	_, unarchiveErr := h.Engine.Dispatch(ctx, domain.ThreadUnarchiveCommand{BaseCommand: base(domain.CmdThreadUnarchive)})
	for name, err := range map[string]error{"delete": deleteErr, "archive": archiveErr, "unarchive": unarchiveErr} {
		if !errors.Is(err, orchestrator.ErrThreadDeleted) {
			t.Errorf("%s on a deleted thread: got %v, want ErrThreadDeleted", name, err)
		}
	}
}

func TestScenario9_DeletingAThreadPurgesItsTranscript(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	const prompt, reply = "purge-me-prompt", "purge-me-reply"
	id := h.CreateThread("Short lived").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{reply}})
	sent := h.Send(id, prompt)
	if run := h.WaitForRun(id, *sent.RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("run status = %s", run.Status)
	}
	deleteThreadAndSettle(t, h, id)

	proj, found, err := h.Store.Projections().Get(ctx, id)
	if err != nil || !found || proj.Thread.DeletedAt == nil {
		t.Fatalf("the deleted thread should keep a tombstone: found=%v deletedAt=%v err=%v", found, proj.Thread.DeletedAt, err)
	}
	stored, err := json.Marshal(proj)
	check.NoError(t, err)
	events, err := h.Store.Events().Read(ctx, store.EventQuery{ThreadID: id})
	check.NoError(t, err)
	for _, ev := range events {
		stored = append(stored, ev.Event.Payload...)
	}
	for _, text := range []string{prompt, reply} {
		if strings.Contains(string(stored), text) {
			t.Errorf("the deleted thread's storage still holds %q", text)
		}
	}
	rebuilt, found, err := h.Engine.Threads.RebuildThreadProjection(ctx, id)
	if err != nil || !found || rebuilt.Thread.DeletedAt == nil {
		t.Fatalf("the remaining events should rebuild the tombstone: found=%v err=%v", found, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := h.Engine.Runs.WaitForRun(waitCtx, id, *sent.RunID); !errors.Is(err, orchestrator.ErrThreadDeleted) {
		t.Fatalf("waiting on a purged thread should report the deletion, got %v", err)
	}
}

func deleteThreadAndSettle(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID) {
	t.Helper()
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("DeleteThread(%s): %v", threadID, err)
	}
	waitForSettledEffects(t, h, threadID)
}

func waitForSettledEffects(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		unsettled, err := h.Store.Outbox().ListByThread(context.Background(), threadID, true)
		check.NoError(t, err, "list effects")
		if len(unsettled) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("effects never settled: %+v", unsettled)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScenario3_MessagesSentAfterAStopRequestRunNext(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	slow := mock.New(mock.WithInstanceID("slow-stop"), mock.WithInterruptHook(func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	h := NewScenarioHarness(t, WithAdapters(slow), WithDisableCheckpoints(true))
	tid := h.CreateThread("Slow stop", onInstance(slow)).Thread.ID
	slow.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})

	first := h.Send(tid, "first")
	waitForRunningRun(h, tid, *first.RunID)
	h.Send(tid, "second", queued)
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *first.RunID,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	third := h.Send(tid, "third")
	close(release)

	if run := h.WaitForRun(tid, *third.RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected the message sent after the stop to run, got %s", run.Status)
	}
	if got, want := startedTexts(slow), []string{"first", "second", "third"}; !slices.Equal(got, want) {
		t.Fatalf("turns started as %q, want %q", got, want)
	}
}

func TestScenario3_FailedInterruptStopsTheSessionAndSettlesTheRun(t *testing.T) {
	t.Parallel()
	stubborn := mock.New(mock.WithInstanceID("stubborn"), mock.WithInterruptHook(func(context.Context) error {
		return errors.New("interrupt rejected")
	}))
	h := NewScenarioHarness(t, WithAdapters(stubborn), WithDisableCheckpoints(true))
	tid := h.CreateThread("Stubborn", onInstance(stubborn)).Thread.ID
	stubborn.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})

	stuck := h.Send(tid, "Run forever")
	waitForRunningRun(h, tid, *stuck.RunID)
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *stuck.RunID,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	if run := h.WaitForRun(tid, *stuck.RunID); run.Status != domain.RunStatusInterrupted {
		t.Fatalf("expected the run to settle as interrupted, got %s", run.Status)
	}

	next := h.Send(tid, "Try again")
	if run := h.WaitForRun(tid, *next.RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected the next turn to complete on a new session, got %s", run.Status)
	}
	proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	before, after := activeAttempt(proj, *stuck.RunID), activeAttempt(proj, *next.RunID)
	if before.ProviderSessionID == nil || after.ProviderSessionID == nil || *before.ProviderSessionID == *after.ProviderSessionID {
		t.Fatalf("expected the stubborn session to be replaced, before=%v after=%v", before.ProviderSessionID, after.ProviderSessionID)
	}
}

func TestScenario3_AStopTheProviderNeverConfirmsCanBeForced(t *testing.T) {
	t.Parallel()
	for name, interrupt := range map[string]func(context.Context) error{
		"acknowledged without ending the turn": nil,
		"timed out":                            func(context.Context) error { return provider.ErrInterruptTimeout },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hung := mock.New(mock.WithInstanceID("hung"), mock.WithInterruptHook(interrupt), mock.WithScripts(mock.TurnScript{IgnoreInterrupt: true}))
			h := NewScenarioHarness(t, WithAdapters(hung), WithDisableCheckpoints(true),
				WithEngineConfig(func(c *orchestrator.EngineConfig) { c.InterruptTimeout = 100 * time.Millisecond }))
			ctx := context.Background()
			tid := h.CreateThread("Hung", onInstance(hung)).Thread.ID
			stuck := *h.Send(tid, "never stops").RunID
			waitForRunningRun(h, tid, stuck)
			if _, err := h.Engine.Runs.SetBackgroundWait(ctx, tid, []string{"bg_watch"}, true); err != nil {
				t.Fatalf("SetBackgroundWait: %v", err)
			}
			if _, err := h.Engine.Dispatch(ctx, domain.RunInterruptCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
				RunID:       stuck,
			}); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
			h.WaitFor(tid, "the stop to be reported unresponsive", func(p domain.ThreadProjection) bool {
				request, found := p.StopRequest(stuck)
				return found && request.UnresponsiveAt != nil && runByID(p, stuck).Status == domain.RunStatusRunning
			})
			next := h.Send(tid, "Try again")

			if _, err := h.Engine.Dispatch(ctx, domain.RunForceStopCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunForceStop},
				RunID:       stuck,
			}); err != nil {
				t.Fatalf("ForceStop: %v", err)
			}
			if run := h.WaitForRun(tid, stuck); run.Status != domain.RunStatusInterrupted {
				t.Fatalf("force stopped run = %s, want interrupted", run.Status)
			}
			if run := h.WaitForRun(tid, *next.RunID); run.Status != domain.RunStatusCompleted {
				t.Fatalf("expected the message sent after the stop to run, got %s", run.Status)
			}
			proj, _, _ := h.Engine.Threads.GetThreadProjection(ctx, tid)
			before, after := activeAttempt(proj, stuck), activeAttempt(proj, *next.RunID)
			if before.ProviderSessionID == nil || after.ProviderSessionID == nil || *before.ProviderSessionID == *after.ProviderSessionID {
				t.Fatalf("expected the hung session to be ended, before=%v after=%v", before.ProviderSessionID, after.ProviderSessionID)
			}
			if len(proj.Thread.BackgroundWaits) != 0 {
				t.Fatalf("background work of the ended session is still awaited: %+v", proj.Thread.BackgroundWaits)
			}
		})
	}
}

func TestScenario3_StoppingATurnTheProviderNeverAcceptedSettlesItAsInterrupted(t *testing.T) {
	t.Parallel()
	stalled := stalledStartAdapter{Adapter: mock.New(mock.WithInstanceID("stalled-start")), reached: make(chan struct{}, 1)}
	h := NewScenarioHarness(t, WithAdapters(stalled), WithDisableCheckpoints(true))
	tid := h.CreateThread("Stalled start", onInstance(stalled.Adapter)).Thread.ID
	sent := h.Send(tid, "never accepted")
	select {
	case <-stalled.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never reached the provider")
	}

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid},
		Reason:      "stop",
	}); err != nil {
		t.Fatalf("StopThread: %v", err)
	}
	if run := h.WaitForRun(tid, *sent.RunID); run.Status != domain.RunStatusInterrupted {
		t.Fatalf("stopped run = %s, want interrupted", run.Status)
	}
}

type stalledStartAdapter struct {
	*mock.Adapter
	reached chan struct{}
}

func (a stalledStartAdapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	session, err := a.Adapter.OpenSession(ctx, input)
	if err != nil {
		return nil, err
	}
	return stalledStartSession{SessionHandle: session, reached: a.reached}, nil
}

type stalledStartSession struct {
	provider.SessionHandle
	reached chan struct{}
}

func (s stalledStartSession) StartTurn(ctx context.Context, _ provider.StartTurnInput) error {
	s.reached <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

func (s stalledStartSession) Close(ctx context.Context) error {
	err := s.SessionHandle.Close(ctx)
	time.Sleep(500 * time.Millisecond)
	return err
}

func TestScenario4_UnconfirmedAnswerIsReportedWithoutReopeningTheRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		respondErr  error
		runSurvives bool
	}{
		{name: "session still live", respondErr: errors.New("pipe is full"), runSurvives: true},
		{name: "session gone", respondErr: provider.ErrSessionStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lossy := mock.New(mock.WithInstanceID("lossy"), mock.WithRespondError(tc.respondErr))
			h := NewScenarioHarness(t, WithAdapters(lossy), WithDisableCheckpoints(true))
			tid := h.CreateThread("Lossy answers", onInstance(lossy)).Thread.ID
			requestID := domain.NewRuntimeRequestID()
			lossy.EnqueueScript(mock.TurnScript{Approval: &mock.ApprovalScript{RequestID: requestID, Kind: domain.RequestKindCommand, Prompt: "Run it?"}})

			sent := h.Send(tid, "Do it")
			h.WaitFor(tid, "pending approval", func(p domain.ThreadProjection) bool { return len(p.RuntimeRequests) == 1 })
			accept := domain.ApprovalAccept
			if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRuntimeRequestRespond},
				RequestID:   requestID,
				Decision:    &accept,
			}); err != nil {
				t.Fatalf("RespondRuntimeRequest: %v", err)
			}

			waitForSettledEffects(t, h, tid)
			proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
			if !hasErrorItem(proj, *sent.RunID, "Answer delivery not confirmed") {
				t.Fatalf("expected the lost answer to be reported, items=%+v", proj.TurnItems)
			}
			if status := proj.RuntimeRequests[0].Status; status == domain.RuntimeRequestPending {
				t.Fatalf("an unconfirmed answer must not be asked again, request is %s", status)
			}
			run := runByID(proj, *sent.RunID)
			if tc.runSurvives != domain.IsRunActive(run.Status) {
				t.Fatalf("run survives=%v expected, run is %s", tc.runSurvives, run.Status)
			}
		})
	}
}

func TestScenario5_UnwritableCheckpointResultsDoNotLeaveWorkPending(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	tid := h.CreateThread("Unwritable checkpoints").Thread.ID

	allowCheckpoints := rejectEvents(t, h, "reject_checkpoints",
		`NEW.event_type = 'checkpoint.captured' AND NEW.payload_json LIKE '%"status":"ready"%'`)
	first := h.Send(tid, "First change")
	if run := h.WaitForRun(tid, *first.RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected the run to complete without a checkpoint, got %s", run.Status)
	}
	proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	if len(proj.Checkpoints) != 1 || proj.Checkpoints[0].Status != domain.CheckpointStatusError {
		t.Fatalf("expected one checkpoint recording the failure, got %+v", proj.Checkpoints)
	}
	allowCheckpoints()

	second := h.Send(tid, "Second change")
	h.WaitForRun(tid, *second.RunID)
	third := h.Send(tid, "Third change")
	h.WaitForRun(tid, *third.RunID)
	proj, _, _ = h.Engine.Threads.GetThreadProjection(context.Background(), tid)
	var target domain.Checkpoint
	for _, cp := range proj.Checkpoints {
		if cp.Status == domain.CheckpointStatusReady && cp.RunID != nil && *cp.RunID == *second.RunID {
			target = cp
		}
	}
	rejectEvents(t, h, "reject_rollbacks", `NEW.event_type = 'checkpoint.rollback-completed'`)
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		ScopeID:      target.ScopeID,
		CheckpointID: target.ID,
		RestoreFiles: true,
	}); err != nil {
		t.Fatalf("RollbackToCheckpoint: %v", err)
	}
	settled := h.WaitFor(tid, "rollback request settled", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	for _, cp := range settled.Checkpoints {
		if cp.Status != domain.CheckpointStatusReady {
			continue
		}
		if exists, err := h.Checkpoints.HasRef(context.Background(), h.RepoDir, string(cp.Ref)); err != nil || !exists {
			t.Fatalf("checkpoint %d is still offered after the unfinished rollback, but its snapshot is gone (err=%v)", cp.OrdinalWithinScope, err)
		}
	}
}

func TestScenario8_ARecoveredCheckpointCaptureKeepsTheSnapshotItRecorded(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	tid := h.CreateThread("Replayed capture").Thread.ID
	h.WriteFile("app.txt", "end of the turn\n")
	run := h.WaitForRun(tid, *h.Send(tid, "change the file").RunID)
	if run.CheckpointID == nil {
		t.Fatalf("run finished without a checkpoint: %+v", run)
	}
	waitForSettledEffects(t, h, tid)
	if _, err := h.Store.DB().ExecContext(ctx,
		`UPDATE outbox_effects SET status = 'running', lease_owner = 'crashed-worker', completed_at = NULL
		WHERE thread_id = ? AND effect_type = ?`,
		string(tid), string(domain.EffectCheckpointCapture),
	); err != nil {
		t.Fatalf("leave the capture running as a crash would: %v", err)
	}
	h.WriteFile("app.txt", "edited while xocode was down\n")
	h.Restart()
	waitForSettledEffects(t, h, tid)

	proj, _, _ := h.Engine.Threads.GetThreadProjection(ctx, tid)
	cp := findCheckpointByID(proj, *run.CheckpointID)
	if cp == nil {
		t.Fatalf("checkpoint %s is gone after the restart", *run.CheckpointID)
	}
	if got, err := h.Checkpoints.ResolveRef(ctx, h.RepoDir, string(cp.Ref)); err != nil || got != cp.CommitSHA {
		t.Fatalf("checkpoint ref points at %s (err=%v), want the recorded snapshot %s", got, err, cp.CommitSHA)
	}
}

func TestScenario8_LateEventsOfAReplacedSessionLeaveTheNewRunAlone(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Replaced session").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	sent := h.Send(tid, "Keep working")
	attempt := activeAttempt(waitForRunningRun(h, tid, *sent.RunID), *sent.RunID)
	if attempt.ProviderSessionID == nil {
		t.Fatalf("expected the attempt to record its provider session: %+v", attempt)
	}
	ingest := func(ev provider.ProviderEvent) domain.Run {
		t.Helper()
		ev.ThreadID = tid
		if err := h.Engine.Runtime.IngestProviderEvent(context.Background(), ev); err != nil {
			t.Fatalf("ingest %s: %v", ev.Type, err)
		}
		proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
		return runByID(proj, *sent.RunID)
	}

	replacedAttempt := domain.NewRunAttemptID()
	run := ingest(provider.ProviderEvent{
		Type:           provider.EventTurnTerminal,
		RunID:          sent.RunID,
		TerminalStatus: domain.RunStatusInterrupted,
		ProviderTurn: &domain.ProviderTurn{
			ID:               domain.NewProviderTurnID(),
			ProviderThreadID: attempt.ProviderThreadID,
			NodeID:           attempt.RootNodeID,
			RunAttemptID:     &replacedAttempt,
			Status:           domain.ProviderTurnInterrupted,
		},
	})
	if run.Status != domain.RunStatusRunning {
		t.Fatalf("a replaced attempt's turn settled the run: %s", run.Status)
	}
	run = ingest(provider.ProviderEvent{Type: provider.EventSessionExited, ProviderSessionID: domain.NewProviderSessionID()})
	if run.Status != domain.RunStatusRunning {
		t.Fatalf("another session's exit settled the run: %s", run.Status)
	}
	run = ingest(provider.ProviderEvent{Type: provider.EventSessionExited, ProviderSessionID: *attempt.ProviderSessionID})
	if run.Status != domain.RunStatusFailed {
		t.Fatalf("the run's own session exit must fail it, got %s", run.Status)
	}
}

func TestScenario8_ProviderCancelledTurnSaysTheProviderStoppedIt(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	cancelTurn := func(title string, refused bool) domain.ThreadProjection {
		t.Helper()
		tid := h.CreateThread(title).Thread.ID
		h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
		runID := *h.Send(tid, "Keep working").RunID
		attempt := activeAttempt(waitForRunningRun(h, tid, runID), runID)
		turnID := domain.NewProviderTurnID()
		if refused {
			cancel := domain.ApprovalCancel
			now := time.Now().UTC()
			if err := h.Engine.Runtime.IngestProviderEvent(t.Context(), provider.ProviderEvent{
				Type: provider.EventRuntimeRequestUpdate, ThreadID: tid, RunID: &runID,
				RuntimeRequest: &domain.RuntimeRequest{
					ID: domain.NewRuntimeRequestID(), ThreadID: tid, RunID: &runID, NodeID: domain.NewNodeID(),
					ProviderTurnID: &turnID, Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestCancelled,
					Decision: &cancel, ResolvedAt: &now,
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.Engine.Runtime.IngestProviderEvent(t.Context(), provider.ProviderEvent{
			Type: provider.EventTurnTerminal, ThreadID: tid, RunID: &runID, ProviderTurnID: &turnID,
			TerminalStatus: domain.RunStatusCancelled, ThreadDisposition: provider.ThreadDispositionReusable,
			ProviderTurn: &domain.ProviderTurn{
				ID: turnID, ProviderThreadID: attempt.ProviderThreadID, NodeID: attempt.RootNodeID,
				RunAttemptID: &attempt.ID, Status: domain.ProviderTurnCancelled,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return h.WaitFor(tid, "run cancelled", func(p domain.ThreadProjection) bool {
			return runByID(p, runID).Status == domain.RunStatusCancelled
		})
	}
	notices := func(p domain.ThreadProjection) []string {
		var texts []string
		for _, item := range p.TurnItems {
			if item.Type == domain.TurnItemSystemNotice {
				texts = append(texts, item.Text)
			}
		}
		return texts
	}
	if got := notices(cancelTurn("Provider stop", false)); !slices.Equal(got, []string{domain.RunStoppedByProviderReason}) {
		t.Fatalf("a cancel nobody asked for must say the provider stopped the turn, notices = %q", got)
	}
	if got := notices(cancelTurn("Approval cancelled", true)); len(got) != 0 {
		t.Fatalf("cancelling an approval must not blame the provider, notices = %q", got)
	}
}

func TestScenario8_SharedSessionExitFailsEveryRunOnIt(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	source := h.CreateThread("Source").Thread.ID
	first := h.Send(source, "Investigate")
	h.WaitForRun(source, *first.RunID)
	fork, err := h.Engine.Transfers.ForkThread(context.Background(), domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: source, Type: domain.CmdThreadFork},
		SourceThreadID: source,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
	})
	check.NoError(t, err, "ForkThread")

	exitCode := 7
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{SimulateExitCode: &exitCode})
	forked := h.Send(fork.TargetThreadID, "Continue in the fork")
	waitForRunningRun(h, fork.TargetThreadID, *forked.RunID)
	crashing := h.Send(source, "Crash the shared process")

	if run := h.WaitForRun(source, *crashing.RunID); run.Status != domain.RunStatusFailed {
		t.Fatalf("expected the source run to fail, got %s", run.Status)
	}
	if run := h.WaitForRun(fork.TargetThreadID, *forked.RunID); run.Status != domain.RunStatusFailed {
		t.Fatalf("expected the fork's run on the same process to fail, got %s", run.Status)
	}
}

func TestScenario8_SessionThatClosesWithoutAnExitFailsItsRun(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Silent exit").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{DropSession: true})
	sent := h.Send(tid, "Vanish")
	if run := h.WaitForRun(tid, *sent.RunID); run.Status != domain.RunStatusFailed {
		t.Fatalf("expected the run to fail, got %s", run.Status)
	}
}

func TestScenario8_UnwritableProviderEventsFailWaiters(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Unwritable events").Thread.ID
	rejectEvents(t, h, "reject_reasoning", `NEW.payload_json LIKE '%unpersistable%'`)
	h.Mock.EnqueueScript(mock.TurnScript{ReasoningDeltas: []string{"unpersistable"}, WaitForInterrupt: true})
	sent := h.Send(tid, "Think")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := h.Engine.Runs.WaitForRun(ctx, tid, *sent.RunID); !errors.Is(err, orchestrator.ErrPersistence) {
		t.Fatalf("expected ErrPersistence, got %v", err)
	}
	if _, _, err := h.Engine.WaitForSentMessage(ctx, tid, sent.MessageID); !errors.Is(err, orchestrator.ErrPersistence) {
		t.Fatalf("message wait should report the failed write, got %v", err)
	}
}

func TestScenario8_UnwritableEffectSettlementFailsCommandWait(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	tid := h.CreateThread("Unwritable effect settlement").Thread.ID
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := domain.NewBaseCommand(tid, domain.CmdThreadDelete)
	_, err := h.Store.DB().ExecContext(ctx, `CREATE TRIGGER reject_settlement BEFORE UPDATE OF status ON outbox_effects
 WHEN NEW.status = 'succeeded' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	check.NoError(t, err, "block effect settlement")
	_, err = h.Engine.Dispatch(ctx, domain.ThreadDeleteCommand{BaseCommand: cmd})
	check.NoError(t, err, "delete thread")
	if err := h.Engine.WaitForCommandEffects(ctx, cmd.CommandID); !errors.Is(err, orchestrator.ErrPersistence) {
		t.Fatalf("command wait should report the failed write, got %v", err)
	}
}

func TestScenario9_DeletingARunningThreadSettlesItsRunAndCancelsTheQueue(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Delete while busy").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	running := h.Send(tid, "Long task")
	waitForRunningRun(h, tid, *running.RunID)
	queued := h.Send(tid, "Afterwards", func(c *domain.MessageDispatchCommand) { c.ExplicitQueue = true })
	sub := h.Engine.Subscribe(tid)
	defer sub.Close()

	deleteThreadAndSettle(t, h, tid)

	var proj domain.ThreadProjection
	for proj.Thread.DeletedAt == nil {
		select {
		case live := <-sub.Events():
			if live.Projection != nil {
				proj = *live.Projection
			}
		default:
			t.Fatal("the deletion was never published")
		}
	}
	if got := runByID(proj, *running.RunID).Status; got != domain.RunStatusInterrupted {
		t.Fatalf("expected the active run to be interrupted, got %s", got)
	}
	if got := runByID(proj, *queued.RunID).Status; got != domain.RunStatusCancelled {
		t.Fatalf("expected the queued run to be cancelled, got %s", got)
	}
	if len(h.Mock.StartCalls()) != 1 {
		t.Fatalf("a deleted thread must not start queued work, starts=%d", len(h.Mock.StartCalls()))
	}
}

func TestScenario3_OnlyACompletedRunStartsTheNextQueuedMessage(t *testing.T) {
	t.Parallel()
	interrupted := mock.TurnScript{WaitForInterrupt: true}
	failing := mock.TurnScript{
		Approval: &mock.ApprovalScript{Prompt: "Allow command?"},
		FailWith: &domain.ProviderFailure{Message: "model overloaded"},
	}
	cases := []struct {
		name   string
		first  mock.TurnScript
		end    func(h *ScenarioHarness, threadID domain.ThreadID, runID domain.RunID) error
		status domain.RunStatus
	}{
		{"interrupted", interrupted, func(h *ScenarioHarness, threadID domain.ThreadID, runID domain.RunID) error {
			_, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
				BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdRunInterrupt},
				RunID:       runID,
			})
			return err
		}, domain.RunStatusInterrupted},
		{"stopped", interrupted, func(h *ScenarioHarness, threadID domain.ThreadID, _ domain.RunID) error {
			_, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
				BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadStop},
			})
			return err
		}, domain.RunStatusInterrupted},
		{"failed", failing, func(h *ScenarioHarness, threadID domain.ThreadID, _ domain.RunID) error {
			proj := h.WaitFor(threadID, "approval", func(p domain.ThreadProjection) bool { return len(p.RuntimeRequests) == 1 })
			accept := domain.ApprovalAccept
			_, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdRuntimeRequestRespond},
				RequestID:   proj.RuntimeRequests[0].ID,
				Decision:    &accept,
			})
			return err
		}, domain.RunStatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewScenarioHarness(t)
			tid := h.CreateThread("Held queue").Thread.ID
			h.Mock.EnqueueScript(tc.first)

			first := h.Send(tid, "first")
			waitForRunningRun(h, tid, *first.RunID)
			second := h.Send(tid, "second", queued)
			third := h.Send(tid, "third", queued)
			check.NoError(t, tc.end(h, tid, *first.RunID), "ending the first run")
			if run := h.WaitForRun(tid, *first.RunID); run.Status != tc.status {
				t.Fatalf("expected the first run to end as %s, got %s", tc.status, run.Status)
			}
			waitForSettledEffects(t, h, tid)

			agent := h.Send(tid, "from an agent", func(c *domain.MessageDispatchCommand) { c.CreatedBy = domain.ActorAgent })
			proj, _, _ := h.Engine.Threads.GetThreadProjection(context.Background(), tid)
			for _, id := range []domain.RunID{*second.RunID, *third.RunID, *agent.RunID} {
				if run := runByID(proj, id); run.Status != domain.RunStatusQueued || !run.QueueHeld {
					t.Fatalf("expected run %s to stay queued and held, got %s held=%v", id, run.Status, run.QueueHeld)
				}
			}
			if calls := len(h.Mock.StartCalls()); calls != 1 {
				t.Fatalf("expected nothing to start after the first run, got %d turns", calls)
			}

			fourth := h.Send(tid, "fourth")
			if run := h.WaitForRun(tid, *fourth.RunID); run.Status != domain.RunStatusCompleted {
				t.Fatalf("expected the released queue to drain, got %s", run.Status)
			}
			want := []string{"first", "second", "third", "from an agent", "fourth"}
			if got := startedTexts(h.Mock); !slices.Equal(got, want) {
				t.Fatalf("turns started as %q, want %q", got, want)
			}
			proj, _, _ = h.Engine.Threads.GetThreadProjection(context.Background(), tid)
			order := []domain.RunID{*first.RunID, *second.RunID, *third.RunID, *agent.RunID, *fourth.RunID}
			latest := 0
			for _, item := range proj.VisibleTurnItems() {
				if item.Item.RunID == nil {
					continue
				}
				position := slices.Index(order, *item.Item.RunID)
				if position < latest {
					t.Fatalf("%s %q of run %d is shown after run %d", item.Item.Type, item.Item.Text, position+1, latest+1)
				}
				latest = position
			}
		})
	}
}

func TestScenario3_HeldQueueCanBeResumedStartedAndReordered(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	tid := h.CreateThread("Queue controls").Thread.ID
	base := domain.BaseCommand{ThreadID: tid}
	if _, err := h.Engine.Dispatch(ctx, domain.QueueResumeCommand{BaseCommand: base}); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("expected resuming an empty queue to be rejected, got %v", err)
	}
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})

	first := h.Send(tid, "first")
	waitForRunningRun(h, tid, *first.RunID)
	second := h.Send(tid, "second", queued)
	third := h.Send(tid, "third", queued)
	fourth := h.Send(tid, "fourth", queued)
	if _, err := h.Engine.Dispatch(ctx, domain.QueuedRunStartCommand{BaseCommand: base, RunID: *second.RunID}); !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
		t.Fatalf("expected starting beside an active run to be rejected, got %v", err)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.QueuedRunReorderCommand{BaseCommand: base, RunID: *fourth.RunID, BeforeRunID: first.RunID}); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("expected moving before a running run to be rejected, got %v", err)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.QueuedRunReorderCommand{BaseCommand: base, RunID: *fourth.RunID, BeforeRunID: second.RunID}); err != nil {
		t.Fatalf("ReorderQueuedRun: %v", err)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.RunInterruptCommand{BaseCommand: base, RunID: *first.RunID}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	h.WaitForRun(tid, *first.RunID)

	if _, err := h.Engine.Dispatch(ctx, domain.QueuedRunStartCommand{BaseCommand: base, RunID: *third.RunID}); err != nil {
		t.Fatalf("StartQueuedRun: %v", err)
	}
	h.WaitForRun(tid, *second.RunID)
	if got, want := startedTexts(h.Mock), []string{"first", "third", "fourth", "second"}; !slices.Equal(got, want) {
		t.Fatalf("turns started as %q, want %q", got, want)
	}

	proj := h.WaitFor(tid, "checkpoint of the fourth run", func(p domain.ThreadProjection) bool {
		return checkpointAfter(p, *fourth.RunID) != ""
	})
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  base,
		CheckpointID: checkpointAfter(proj, *fourth.RunID),
		RestoreFiles: true,
	}, orchestrator.WithForceRollback(true)); err != nil {
		t.Fatalf("RollbackToCheckpoint: %v", err)
	}
	proj = h.WaitFor(tid, "rollback", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	for id, want := range map[domain.RunID]domain.RunStatus{
		*third.RunID:  domain.RunStatusCompleted,
		*fourth.RunID: domain.RunStatusCompleted,
		*second.RunID: domain.RunStatusRolledBack,
	} {
		if got := runByID(proj, id).Status; got != want {
			t.Fatalf("run %q is %s after rolling back to the fourth message, want %s", runByID(proj, id).ID, got, want)
		}
	}
}

func TestScenario3_ArchivingAndSettlingNeedAnIdleThread(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	tid := h.CreateThread("Archive rules").Thread.ID
	base := domain.BaseCommand{ThreadID: tid}
	archive := func() error {
		_, err := h.Engine.Dispatch(ctx, domain.ThreadArchiveCommand{BaseCommand: base})
		return err
	}
	settle := func() error {
		_, err := h.Engine.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true})
		return err
	}
	h.Mock.EnqueueScript(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{WaitForSteer: true},
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{WaitForInterrupt: true},
	)
	interrupt := func(runID domain.RunID) {
		if _, err := h.Engine.Dispatch(ctx, domain.RunInterruptCommand{BaseCommand: base, RunID: runID}); err != nil {
			t.Fatalf("InterruptTurn: %v", err)
		}
		h.WaitForRun(tid, runID)
	}

	first := startTurn(h, tid, "first")
	second := h.Send(tid, "second", queued)
	for name, command := range map[string]func() error{"archive": archive, "settle": settle} {
		if err := command(); !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
			t.Fatalf("expected %s to be rejected while a run is active, got %v", name, err)
		}
	}
	interrupt(first)
	if _, err := h.Engine.Dispatch(ctx, domain.QueueResumeCommand{BaseCommand: base}); err != nil {
		t.Fatalf("ResumeQueue: %v", err)
	}
	waitForRunningTurn(h, tid, *second.RunID)
	child := mustDelegate(h, tid, "Audit headers")
	waitForRunningTurn(h, child.ChildThreadID, child.ChildRunID)
	h.Send(tid, "wrap up", steer)
	h.WaitForRun(tid, *second.RunID)
	for name, command := range map[string]func() error{"archive": archive, "settle": settle} {
		if err := command(); !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
			t.Fatalf("expected %s to be rejected while a delegated task runs, got %v", name, err)
		}
	}
	third := startTurn(h, tid, "third")
	fourth := h.Send(tid, "fourth", queued)
	interrupt(third)
	waitForTask(h, tid, child.SubagentID, domain.SubagentStatusInterrupted)

	check.NoError(t, archive(), "ArchiveThread")
	proj, _, _ := h.Engine.Threads.GetThreadProjection(ctx, tid)
	if run := runByID(proj, *fourth.RunID); run.Status != domain.RunStatusCancelled {
		t.Fatalf("expected archiving to cancel the queued run, got %s", run.Status)
	}
	if _, err := h.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		MessageID:    domain.NewMessageID(),
		Text:         "too late",
		DispatchMode: domain.DispatchMode{Type: domain.DispatchStartImmediately},
	}); !errors.Is(err, orchestrator.ErrThreadArchived) {
		t.Fatalf("expected an archived thread to reject messages, got %v", err)
	}
	if _, err := h.Engine.Dispatch(ctx, domain.ThreadUnarchiveCommand{BaseCommand: base}); err != nil {
		t.Fatalf("UnarchiveThread: %v", err)
	}
	back := h.Send(tid, "welcome back")
	if run := h.WaitForRun(tid, *back.RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected the unarchived thread to work again, got %s", run.Status)
	}
}

func TestScenario5_MessagesSentDuringARollbackAreNotLost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		outcome  error
		second   domain.RunStatus
		stayHeld bool
	}{
		{"rollback succeeds", nil, domain.RunStatusRolledBack, false},
		{"rollback fails", errors.New("provider refused"), domain.RunStatusCompleted, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			gated := mock.New(mock.WithInstanceID("gated"), mock.WithRollbackHook(func(ctx context.Context) error {
				select {
				case <-release:
					return tc.outcome
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
			h := NewScenarioHarness(t, WithAdapters(gated))
			ctx := context.Background()
			tid := h.CreateThread("Rollback queue", onInstance(gated)).Thread.ID
			first := h.Send(tid, "first")
			h.WaitForRun(tid, *first.RunID)
			second := h.Send(tid, "second")
			h.WaitForRun(tid, *second.RunID)
			proj := h.WaitFor(tid, "checkpoint of the first run", func(p domain.ThreadProjection) bool {
				return checkpointAfter(p, *first.RunID) != ""
			})
			if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
				BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
				CheckpointID: checkpointAfter(proj, *first.RunID),
				RestoreFiles: true,
			}, orchestrator.WithForceRollback(true)); err != nil {
				t.Fatalf("RollbackToCheckpoint: %v", err)
			}

			third := h.Send(tid, "third")
			close(release)
			h.WaitFor(tid, "rollback to finish", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
			if tc.stayHeld {
				proj, _, _ = h.Engine.Threads.GetThreadProjection(ctx, tid)
				if run := runByID(proj, *third.RunID); run.Status != domain.RunStatusQueued || !run.QueueHeld {
					t.Fatalf("expected the message to be held after a failed rollback, got %s held=%v", run.Status, run.QueueHeld)
				}
				if _, err := h.Engine.Dispatch(ctx, domain.QueueResumeCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}}); err != nil {
					t.Fatalf("ResumeQueue: %v", err)
				}
			}
			if run := h.WaitForRun(tid, *third.RunID); run.Status != domain.RunStatusCompleted {
				t.Fatalf("expected the message sent during the rollback to run, got %s", run.Status)
			}
			proj, _, _ = h.Engine.Threads.GetThreadProjection(ctx, tid)
			if got := runByID(proj, *second.RunID).Status; got != tc.second {
				t.Fatalf("second run is %s, want %s", got, tc.second)
			}
		})
	}
}

func TestScenario8_RecoveryHoldsQueuedMessagesLeftBehind(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	tid := h.CreateThread("Stranded queue").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	first := h.Send(tid, "first")
	waitForRunningRun(h, tid, *first.RunID)
	second := h.Send(tid, "second", queued)
	h.Close()

	st, err := store.Open(ctx, h.DBPath)
	check.NoError(t, err, "reopen db")
	proj, _, err := st.Projections().Get(ctx, tid)
	check.NoError(t, err, "load projection")
	for i := range proj.Runs {
		proj.Runs[i].QueueHeld = false
	}
	check.NoError(t, st.Projections().Upsert(ctx, proj, 1000), "strand the queued run")
	_ = st.Close()

	h.Restart()
	proj, _, _ = h.Engine.Threads.GetThreadProjection(ctx, tid)
	if run := runByID(proj, *second.RunID); run.Status != domain.RunStatusQueued || !run.QueueHeld {
		t.Fatalf("expected recovery to hold the queued run, got %s held=%v", run.Status, run.QueueHeld)
	}
	third := h.Send(tid, "third")
	h.WaitForRun(tid, *third.RunID)
	if got, want := startedTexts(h.Mock), []string{"second", "third"}; !slices.Equal(got, want) {
		t.Fatalf("turns started as %q, want %q", got, want)
	}
}

func TestScenario3_SteeringWithoutLiveSteeringRestartsTheTurn(t *testing.T) {
	t.Parallel()
	adapter := restartOnly(mock.WithScripts(
		mock.TurnScript{Approval: &mock.ApprovalScript{Prompt: "run the migration?"}, WaitForInterrupt: true},
		mock.TurnScript{Approval: &mock.ApprovalScript{Prompt: "use staging?"}},
	))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	thread := h.CreateThread("Restart", onInstance(adapter)).Thread.ID
	run := *h.Send(thread, "migrate the database").RunID
	h.WaitFor(thread, "approval request", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1
	})

	automatic := h.Send(thread, "then update the docs", func(c *domain.MessageDispatchCommand) {
		c.DispatchMode = domain.DispatchMode{}
		c.DeliveryIntent = "auto"
	})
	if automatic.DispatchMode.Type != domain.DispatchQueueAfterActive {
		t.Fatalf("automatic delivery = %s, want it queued", automatic.DispatchMode.Type)
	}
	redirected := h.Send(thread, "use the staging copy instead", steer)
	if redirected.DispatchMode.Type != domain.DispatchRestartActive || *redirected.RunID != run {
		t.Fatalf("steer = %s on %v, want a restart of %s", redirected.DispatchMode.Type, redirected.RunID, run)
	}
	running := h.WaitFor(thread, "the new turn has the message", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 2 && slices.ContainsFunc(p.TurnItems, func(item domain.TurnItem) bool {
			return item.Text == "use the staging copy instead" && item.Status == domain.TurnItemStatusCompleted
		})
	})
	if attempt := activeAttempt(running, run); attempt.CompletedAt != nil || attempt.Status != domain.RunAttemptStatusRunning {
		t.Fatalf("the new attempt was closed with the old turn: %+v", attempt)
	}
	allow := domain.ApprovalAccept
	if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread},
		RequestID:   running.RuntimeRequests[1].ID,
		Decision:    &allow,
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest: %v", err)
	}
	h.WaitForRun(thread, run)
	h.WaitForRun(thread, *automatic.RunID)
	waitForSettledEffects(t, h, thread)

	proj := h.WaitFor(thread, "settled", func(domain.ThreadProjection) bool { return true })
	if got := runByID(proj, run).Status; got != domain.RunStatusCompleted {
		t.Fatalf("restarted run = %s, want completed", got)
	}
	want := []string{"migrate the database", "use the staging copy instead", "then update the docs"}
	if got := startedTexts(adapter); !slices.Equal(got, want) {
		t.Fatalf("started turns = %q, want %q", got, want)
	}
	if got := attemptStatuses(proj, run); !slices.Equal(got, []domain.RunAttemptStatus{
		domain.RunAttemptStatusSuperseded, domain.RunAttemptStatusCompleted,
	}) {
		t.Fatalf("attempts = %v", got)
	}
	if len(adapter.InterruptCalls()) != 1 {
		t.Fatalf("interrupts = %+v, want the old turn interrupted once", adapter.InterruptCalls())
	}
	if status := proj.RuntimeRequests[0].Status; status != domain.RuntimeRequestCancelled {
		t.Fatalf("approval of the replaced turn = %s, want cancelled", status)
	}
	for _, item := range proj.TurnItems {
		if item.Status == domain.TurnItemStatusPending || item.Status == domain.TurnItemStatusRunning {
			t.Fatalf("item left open after the run: %+v", item)
		}
	}
}

func TestScenario3_RestartReplacesASessionThatIgnoresTheInterrupt(t *testing.T) {
	t.Parallel()
	adapter := restartOnly(
		mock.WithScripts(mock.TurnScript{WaitForInterrupt: true}),
		mock.WithInterruptHook(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}),
	)
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true),
		WithEngineConfig(func(c *orchestrator.EngineConfig) { c.InterruptTimeout = 100 * time.Millisecond }))
	thread := h.CreateThread("Stubborn", onInstance(adapter)).Thread.ID
	run := *h.Send(thread, "keep working").RunID
	waitForRunningRun(h, thread, run)
	h.Send(thread, "stop and do this", steer)
	if got := h.WaitForRun(thread, run).Status; got != domain.RunStatusCompleted {
		t.Fatalf("restarted run = %s, want completed", got)
	}
	proj := h.WaitFor(thread, "settled", func(domain.ThreadProjection) bool { return true })
	var sessions []domain.ProviderSessionID
	for _, attempt := range proj.Attempts {
		if attempt.ProviderSessionID != nil {
			sessions = append(sessions, *attempt.ProviderSessionID)
		}
	}
	if len(sessions) != 2 || sessions[0] == sessions[1] {
		t.Fatalf("sessions = %v, want the new turn on a new session", sessions)
	}
}

func TestScenario3_RestartThatCannotStartFailsTheRunAndHoldsTheQueue(t *testing.T) {
	t.Parallel()
	adapter := restartOnly(mock.WithScripts(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{StartTurnErr: errors.New("provider is down")},
	))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	thread := h.CreateThread("Down", onInstance(adapter)).Thread.ID
	run := *h.Send(thread, "keep working").RunID
	waitForRunningRun(h, thread, run)
	later := *h.Send(thread, "later", queued).RunID
	h.Send(thread, "new plan", steer)
	if got := h.WaitForRun(thread, run).Status; got != domain.RunStatusFailed {
		t.Fatalf("run = %s, want failed", got)
	}
	waitForSettledEffects(t, h, thread)
	proj := h.WaitFor(thread, "settled", func(domain.ThreadProjection) bool { return true })
	if held := runByID(proj, later); held.Status != domain.RunStatusQueued || !held.QueueHeld {
		t.Fatalf("queued run = %s held=%v, want held", held.Status, held.QueueHeld)
	}
	if !hasErrorItem(proj, run, "provider is down") {
		t.Fatalf("the failure is not shown: %+v", proj.TurnItems)
	}
}

func TestScenario3_PromotingAQueuedMessageRestartsOnlyARunningTurn(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	adapter := restartOnly(
		mock.WithScripts(mock.TurnScript{WaitForInterrupt: true}),
		mock.WithOpenHook(func(ctx context.Context) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
	)
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	thread := h.CreateThread("Promote", onInstance(adapter)).Thread.ID
	run := *h.Send(thread, "keep working").RunID
	early := h.Send(thread, "too early to interrupt", steer)
	if early.DispatchMode.Type != domain.DispatchQueueAfterActive {
		t.Fatalf("steering a starting run = %s, want it queued", early.DispatchMode.Type)
	}
	promote := domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread},
		QueuedRunID: *early.RunID,
		TargetRunID: run,
	}
	if _, err := h.Engine.Dispatch(context.Background(), promote); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("promoting before the turn runs = %v, want rejection", err)
	}
	close(release)
	waitForRunningRun(h, thread, run)
	h.WaitFor(thread, "provider turn", func(p domain.ThreadProjection) bool {
		return orchestrator.CommandPolicy{}.HasRunningProviderTurn(&p, &p.Runs[0])
	})

	promote.CommandID = domain.NewCommandID()
	if _, err := h.Engine.Dispatch(context.Background(), promote); err != nil {
		t.Fatalf("PromoteQueuedRunToSteer: %v", err)
	}
	if got := h.WaitForRun(thread, run).Status; got != domain.RunStatusCompleted {
		t.Fatalf("restarted run = %s, want completed", got)
	}
	waitForSettledEffects(t, h, thread)
	want := []string{"keep working", "too early to interrupt"}
	if got := startedTexts(adapter); !slices.Equal(got, want) {
		t.Fatalf("started turns = %q, want %q", got, want)
	}
}

func TestScenario3_RestartRecoversALostConversationWithoutRepeatingTheNewMessage(t *testing.T) {
	t.Parallel()
	var resumes atomic.Int32
	adapter := restartOnly(
		mock.WithScripts(mock.TurnScript{WaitForInterrupt: true}),
		mock.WithResumeHook(func(context.Context) error {
			if resumes.Add(1) == 1 {
				return provider.ErrNativeThreadUnavailable
			}
			return nil
		}),
	)
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	thread := h.CreateThread("Lost", onInstance(adapter)).Thread.ID
	run := *h.Send(thread, "migrate the database").RunID
	waitForRunningRun(h, thread, run)
	h.Send(thread, "use the staging copy instead", steer)
	h.WaitForRun(thread, run)

	starts := adapter.StartCalls()
	handoff := contextOf(starts[len(starts)-1])
	if len(starts) != 2 || !strings.Contains(handoff, "migrate the database") || strings.Contains(handoff, "staging copy") {
		t.Fatalf("starts=%d recovery context = %q", len(starts), handoff)
	}
}

func steer(c *domain.MessageDispatchCommand) {
	c.DispatchMode = domain.DispatchMode{Type: domain.DispatchSteerActive}
}

func restartOnly(options ...mock.Option) *mock.Adapter {
	caps := mock.DefaultCapabilities()
	caps.Turns.SupportsActiveSteering = false
	caps.Turns.SupportsSteeringByInterruptRestart = true
	return mock.New(append(options, mock.WithInstanceID("restarting"), mock.WithCapabilities(caps))...)
}

func attemptStatuses(proj domain.ThreadProjection, runID domain.RunID) []domain.RunAttemptStatus {
	var statuses []domain.RunAttemptStatus
	for _, attempt := range proj.Attempts {
		if attempt.RunID == runID {
			statuses = append(statuses, attempt.Status)
		}
	}
	return statuses
}

func queued(c *domain.MessageDispatchCommand) { c.ExplicitQueue = true }

func startedTexts(adapter *mock.Adapter) []string {
	var texts []string
	for _, call := range adapter.StartCalls() {
		texts = append(texts, call.Message.Text)
	}
	return texts
}

func checkpointAfter(proj domain.ThreadProjection, runID domain.RunID) domain.CheckpointID {
	for _, cp := range proj.Checkpoints {
		if cp.RunID != nil && *cp.RunID == runID && cp.OrdinalWithinScope > 0 {
			return cp.ID
		}
	}
	return ""
}

func onInstance(adapter *mock.Adapter) func(*orchestrator.CreateThreadInput) {
	return func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-1"}
	}
}

func runByID(proj domain.ThreadProjection, runID domain.RunID) domain.Run {
	for _, run := range proj.Runs {
		if run.ID == runID {
			return run
		}
	}
	return domain.Run{}
}

func activeAttempt(proj domain.ThreadProjection, runID domain.RunID) domain.RunAttempt {
	active := runByID(proj, runID).ActiveAttemptID
	for _, attempt := range proj.Attempts {
		if active != nil && attempt.ID == *active {
			return attempt
		}
	}
	return domain.RunAttempt{}
}

func waitForRunningRun(h *ScenarioHarness, threadID domain.ThreadID, runID domain.RunID) domain.ThreadProjection {
	h.T.Helper()
	return h.WaitFor(threadID, "run is running", func(p domain.ThreadProjection) bool {
		return runByID(p, runID).Status == domain.RunStatusRunning && activeAttempt(p, runID).ProviderThreadID != ""
	})
}

func hasErrorItem(proj domain.ThreadProjection, runID domain.RunID, message string) bool {
	for _, item := range proj.TurnItems {
		if item.Type == domain.TurnItemError && item.RunID != nil && *item.RunID == runID &&
			item.Failure != nil && strings.Contains(item.Failure.Message, message) {
			return true
		}
	}
	return false
}

func rejectEvents(t *testing.T, h *ScenarioHarness, trigger, condition string) func() {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+h.DBPath+"?_pragma=busy_timeout(5000)")
	check.NoError(t, err, "open database")
	t.Cleanup(func() { _ = db.Close() })
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec("CREATE TRIGGER " + trigger + " BEFORE INSERT ON events WHEN " + condition +
		" BEGIN SELECT RAISE(ABORT, 'injected failure'); END")
	return func() { t.Helper(); exec("DROP TRIGGER " + trigger) }
}

func TestScenario6_NativeForkRunsInItsOwnSessionWhenSessionsHoldOneThread(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Sessions.SupportsMultipleProviderThreadsPerSession = false
	adapter := mock.New(mock.WithInstanceID("solo"), mock.WithCapabilities(caps))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	source := h.CreateThread("Source", onInstance(adapter)).Thread.ID
	first := *h.Send(source, "first").RunID
	h.WaitForRun(source, first)

	fork := forkLatest(h, source)
	forkRun := *h.Send(fork, "on the fork").RunID
	h.WaitForRun(fork, forkRun)
	again := *h.Send(source, "back on the source").RunID
	h.WaitForRun(source, again)

	sourceProj := h.WaitFor(source, "source runs", func(domain.ThreadProjection) bool { return true })
	forkProj := h.WaitFor(fork, "fork run", func(domain.ThreadProjection) bool { return true })
	forkAttempt := activeAttempt(forkProj, forkRun)
	sourceSession := sessionOf(t, sourceProj, first)
	forkSession := sessionOf(t, forkProj, forkRun)
	if forkSession == sourceSession {
		t.Fatalf("fork ran in the source session %s", sourceSession)
	}
	if resumed := sessionOf(t, sourceProj, again); resumed != sourceSession {
		t.Fatalf("source moved from session %s to %s after the fork", sourceSession, resumed)
	}
	for _, providerThread := range forkProj.ProviderThreads {
		if providerThread.ID == forkAttempt.ProviderThreadID &&
			(providerThread.ProviderSessionID == nil || *providerThread.ProviderSessionID != forkSession) {
			t.Fatalf("provider fork was made outside the session that runs it: %+v", providerThread)
		}
	}
}

func TestScenario6_ForkIsNotForkedNativelyPastItsForkPoint(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Threads.CanForkFromTurn = false
	adapter := mock.New(mock.WithInstanceID("head-only"), mock.WithCapabilities(caps))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	source := h.CreateThread("Source", onInstance(adapter)).Thread.ID
	h.WaitForRun(source, *h.Send(source, "before the fork point").RunID)
	cmd := domain.ThreadForkCommand{BaseCommand: domain.NewBaseCommand(source, domain.CmdThreadFork), SourceThreadID: source, SourcePoint: domain.ThreadForkSourcePoint{Type: "latest_stable"}}
	original, err := h.Engine.Transfers.ForkThread(t.Context(), cmd)
	check.NoError(t, err, "fork")
	fork := original.TargetThreadID
	h.WaitForRun(source, *h.Send(source, "after the fork point").RunID)

	h.WaitForRun(fork, *h.Send(fork, "on the fork").RunID)

	retry, err := h.Engine.Transfers.ForkThread(t.Context(), cmd)
	check.NoError(t, err, "repeat fork after delivery")
	if !retry.Duplicate || retry.Strategy != original.Strategy || !reflect.DeepEqual(retry.Transfer, original.Transfer) || !reflect.DeepEqual(retry.Handoff, original.Handoff) || len(retry.Projection.Runs) != 1 {
		t.Fatalf("retry lost the original fork result or current target state, original %s, retry %s", original.Strategy, retry.Strategy)
	}
	if forks := adapter.ForkCalls(); len(forks) != 0 {
		t.Fatalf("provider forked at its head, past the fork point: %+v", forks)
	}
	starts := adapter.StartCalls()
	context := fmt.Sprint(starts[len(starts)-1].AppContext)
	if !strings.Contains(context, "before the fork point") || strings.Contains(context, "after the fork point") {
		t.Fatalf("fork context = %s, want history up to the fork point only", context)
	}
}

func TestScenario4_PermissionChangeAppliesFromTheNextTurn(t *testing.T) {
	t.Parallel()
	for name, switchesInSession := range map[string]bool{"new session": false, "same session": true} {
		t.Run(name, func(t *testing.T) {
			caps := mock.DefaultCapabilities()
			caps.Sessions.SupportsRuntimeModeSwitchInSession = switchesInSession
			adapter := mock.New(mock.WithInstanceID("modes"), mock.WithCapabilities(caps))
			h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
			thread := h.CreateThread("Permissions", onInstance(adapter), withFullAccess).Thread.ID
			first := *h.Send(thread, "first").RunID
			h.WaitForRun(thread, first)

			setRuntimeMode(h, thread, domain.RuntimeModeApprovalRequired)
			second := *h.Send(thread, "second").RunID
			h.WaitForRun(thread, second)

			proj := h.WaitFor(thread, "both runs", func(domain.ThreadProjection) bool { return true })
			if sameSession := sessionOf(t, proj, first) == sessionOf(t, proj, second); sameSession != switchesInSession {
				t.Fatalf("session reused = %v, want %v", sameSession, switchesInSession)
			}
			starts := adapter.StartCalls()
			if mode := starts[len(starts)-1].RuntimePolicy.RuntimeMode; mode != domain.RuntimeModeApprovalRequired {
				t.Fatalf("second turn ran with %s", mode)
			}
		})
	}
}

func TestScenario4_TighteningPermissionsDuringARunIsAppliedOrReported(t *testing.T) {
	t.Parallel()
	plan := domain.InteractionModePlan
	supervised := domain.RuntimeModeApprovalRequired
	full := domain.RuntimeModeFullAccess
	cases := []struct {
		name    string
		from    domain.RuntimeMode
		options []mock.Option
		change  func(domain.ThreadID) domain.Command
		notice  string
		applied int
	}{
		{"live", full, []mock.Option{mock.WithLivePermissions(nil)},
			func(tid domain.ThreadID) domain.Command {
				return domain.ThreadRuntimeModeSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, RuntimeMode: supervised}
			},
			"now apply to the running turn", 1},
		{"live plan", full, []mock.Option{mock.WithLivePermissions(nil)},
			func(tid domain.ThreadID) domain.Command {
				return domain.ThreadInteractionModeSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, InteractionMode: plan}
			},
			"now apply to the running turn", 1},
		{"next turn", full, nil,
			func(tid domain.ThreadID) domain.Command {
				return domain.ThreadRuntimeModeSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, RuntimeMode: supervised}
			},
			"apply from the next turn", 0},
		{"rejected", full, []mock.Option{mock.WithLivePermissions(errors.New("refused"))},
			func(tid domain.ThreadID) domain.Command {
				return domain.ThreadRuntimeModeSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, RuntimeMode: supervised}
			},
			"could not be applied", 1},
		{"loosened", supervised, []mock.Option{mock.WithLivePermissions(nil)},
			func(tid domain.ThreadID) domain.Command {
				return domain.ThreadRuntimeModeSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, RuntimeMode: full}
			},
			"Looser permissions apply from the next turn", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := mock.New(append(tc.options,
				mock.WithInstanceID("running"),
				mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}),
			)...)
			h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
			thread := h.CreateThread("Tighten", onInstance(adapter), func(in *orchestrator.CreateThreadInput) {
				in.RuntimeMode = tc.from
			}).Thread.ID
			run := *h.Send(thread, "keep working").RunID
			waitForRunningRun(h, thread, run)

			if _, err := h.Engine.Dispatch(context.Background(), tc.change(thread)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
				BaseCommand: domain.BaseCommand{ThreadID: thread},
				RunID:       run,
			}); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
			h.WaitForRun(thread, run)
			waitForSettledEffects(t, h, thread)

			proj := h.WaitFor(thread, "settled", func(domain.ThreadProjection) bool { return true })
			var notices []string
			for _, item := range proj.TurnItems {
				if item.Type == domain.TurnItemSystemNotice {
					notices = append(notices, item.Text)
				}
			}
			if tc.notice == "" && len(notices) != 0 {
				t.Fatalf("unexpected notices %q", notices)
			}
			if tc.notice != "" && (len(notices) != 1 || !strings.Contains(notices[0], tc.notice)) {
				t.Fatalf("notices = %q, want one containing %q", notices, tc.notice)
			}
			applied := adapter.AppliedPolicies()
			if len(applied) != tc.applied {
				t.Fatalf("applied policies = %+v, want %d", applied, tc.applied)
			}
			for _, policy := range applied {
				if policy.RuntimeMode != supervised && policy.InteractionMode != plan {
					t.Fatalf("applied policy was not tighter: %+v", policy)
				}
			}
		})
	}
}

func TestScenario4_ModeChangesCannotBypassProviderLimits(t *testing.T) {
	t.Parallel()
	noPlan := mock.DefaultCapabilities()
	noPlan.RuntimePolicy.SupportedInteractionModes = []domain.InteractionMode{domain.InteractionModeDefault}
	planner := mock.New(mock.WithInstanceID("planner"))
	builder := mock.New(mock.WithInstanceID("builder"), mock.WithCapabilities(noPlan))
	h := NewScenarioHarness(t, WithAdapters(planner, builder), WithDisableCheckpoints(true))
	thread := h.CreateThread("Planning", onInstance(planner), func(in *orchestrator.CreateThreadInput) {
		in.InteractionMode = domain.InteractionModePlan
	}).Thread.ID
	h.WaitForRun(thread, *h.Send(thread, "plan it").RunID)
	ctx := context.Background()
	other := domain.ModelSelection{InstanceID: builder.InstanceID(), Model: "mock-model-1"}

	_, err := h.Engine.Dispatch(ctx, domain.ThreadModelSelectionSetCommand{BaseCommand: domain.BaseCommand{ThreadID: thread}, ModelSelection: other})
	if !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("changing provider through the model selection = %v, want rejection", err)
	}
	_, err = h.Engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread}, ModelSelection: other,
	})
	if !errors.Is(err, orchestrator.ErrCapabilityUnsupported) {
		t.Fatalf("switching a plan thread to a provider without plan mode = %v", err)
	}
	_, err = h.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: thread},
		SourceThreadID: thread,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		ModelSelection: &other,
	})
	if !errors.Is(err, orchestrator.ErrCapabilityUnsupported) {
		t.Fatalf("forking a plan thread to a provider without plan mode = %v", err)
	}
}

func withFullAccess(in *orchestrator.CreateThreadInput) {
	in.RuntimeMode = domain.RuntimeModeFullAccess
}

func setRuntimeMode(h *ScenarioHarness, threadID domain.ThreadID, mode domain.RuntimeMode) {
	h.T.Helper()
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadRuntimeModeSetCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID},
		RuntimeMode: mode,
	}); err != nil {
		h.T.Fatalf("Dispatch(RuntimeMode): %v", err)
	}
}

func forkLatest(h *ScenarioHarness, source domain.ThreadID) domain.ThreadID {
	h.T.Helper()
	fork, err := h.Engine.Transfers.ForkThread(context.Background(), domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: source},
		SourceThreadID: source,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
	})
	if err != nil {
		h.T.Fatalf("ForkThread: %v", err)
	}
	return fork.TargetThreadID
}

func sessionOf(t *testing.T, proj domain.ThreadProjection, runID domain.RunID) domain.ProviderSessionID {
	t.Helper()
	session := activeAttempt(proj, runID).ProviderSessionID
	if session == nil {
		t.Fatalf("run %s recorded no provider session", runID)
	}
	return *session
}

func TestScenario8_WaitingReportsAStallInsteadOfHanging(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true), WithEngineConfig(func(c *orchestrator.EngineConfig) {
		c.StallTimeout = 100 * time.Millisecond
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	healthy := h.CreateThread("Slow").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"slow ", "reply"}, DelayPerStep: 250 * time.Millisecond})
	slow := *h.Send(healthy, "take your time").RunID
	check.NoError(t, h.Engine.WaitIdle(ctx), "a slow turn is not a stall")
	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, healthy)
	if err != nil || runByID(proj, slow).Status != domain.RunStatusCompleted {
		t.Fatalf("waiting should last until the run completes, got %s (err=%v)", runByID(proj, slow).Status, err)
	}

	loseEffects(t, h, domain.EffectProviderTurnStart)
	stuck := h.CreateThread("Stuck").Thread.ID
	h.Send(stuck, "never delivered")
	err = h.Engine.WaitIdle(ctx)
	if !errors.Is(err, orchestrator.ErrStalled) || !strings.Contains(err.Error(), string(stuck)) {
		t.Fatalf("want a stall naming the stuck thread, got %v", err)
	}
}

func loseEffects(t *testing.T, h *ScenarioHarness, effectType domain.OutboxEffectType) (restore func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+h.DBPath+"?_pragma=busy_timeout(5000)")
	check.NoError(t, err, "open database")
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(context.Background(),
		"CREATE TRIGGER lose_effects AFTER INSERT ON outbox_effects WHEN NEW.effect_type = '"+string(effectType)+
			"' BEGIN DELETE FROM outbox_effects WHERE seq = NEW.seq; END",
	); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	return func() {
		if _, err := db.ExecContext(context.Background(), "DROP TRIGGER lose_effects"); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
	}
}

func TestScenario8_ProviderSetupThatHangsFailsTheRun(t *testing.T) {
	t.Parallel()
	hung := mock.New(mock.WithInstanceID("hung"), mock.WithOpenHook(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}))
	h := NewScenarioHarness(t, WithAdapters(hung), WithDisableCheckpoints(true), WithEngineConfig(func(c *orchestrator.EngineConfig) {
		c.ProviderSetupTimeout = 100 * time.Millisecond
	}))
	threadID := h.CreateThread("Hung", onInstance(hung)).Thread.ID
	run := h.WaitForRun(threadID, *h.Send(threadID, "hello").RunID)
	if run.Status != domain.RunStatusFailed {
		t.Fatalf("a provider that never starts should fail the run, got %s", run.Status)
	}
}

func TestScenario6_HandoffsSurviveFailedStartsAndOnlyTheNewestIsDelivered(t *testing.T) {
	t.Parallel()
	failing := mock.New(mock.WithInstanceID("failing"), mock.WithDriver(domain.DriverACP),
		mock.WithScripts(mock.TurnScript{StartTurnErr: errors.New("provider is down")}))
	next := mock.New(mock.WithInstanceID("next"), mock.WithDriver(domain.DriverCodex))
	h := NewScenarioHarness(t, WithAdapters(failing, next), WithDisableCheckpoints(true))
	tid := h.CreateThread("Handoff delivery").Thread.ID
	h.WaitForRun(tid, *h.Send(tid, "original question").RunID)

	switchTo(h, tid, failing)
	h.WaitForRun(tid, *h.Send(tid, "first try").RunID)
	h.WaitForRun(tid, *h.Send(tid, "second try").RunID)
	if starts := failing.StartCalls(); !strings.Contains(contextOf(starts[len(starts)-1]), "original question") {
		t.Fatalf("history was lost with the failed start: %+v", starts)
	}

	switchTo(h, tid, h.Mock)
	switchTo(h, tid, next)
	h.WaitForRun(tid, *h.Send(tid, "after two switches").RunID)
	h.WaitForRun(tid, *h.Send(tid, "one more").RunID)
	starts := next.StartCalls()
	if len(starts[0].AppContext) != 1 || !strings.Contains(contextOf(starts[0]), "original question") {
		t.Fatalf("first turn after switching got %+v, want one handoff", starts[0].AppContext)
	}
	if len(starts[1].AppContext) != 0 {
		t.Fatalf("a superseded handoff was delivered later: %+v", starts[1].AppContext)
	}
}

func TestScenario6_SwitchingWithinAProviderKeepsItsConversation(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Model change").Thread.ID
	h.WaitForRun(tid, *h.Send(tid, "original question").RunID)

	switchTo(h, tid, h.Mock)
	h.WaitForRun(tid, *h.Send(tid, "continue").RunID)

	starts := h.Mock.StartCalls()
	if len(starts[1].AppContext) != 0 || len(h.Mock.ForkCalls()) != 0 || nativeID(starts[1]) != nativeID(starts[0]) {
		t.Fatalf("switching to the same provider restarted its conversation: context %+v, forks %d, thread %s then %s",
			starts[1].AppContext, len(h.Mock.ForkCalls()), nativeID(starts[0]), nativeID(starts[1]))
	}
}

func TestScenario6_ForkHistoryFollowsLaterProviderSwitches(t *testing.T) {
	t.Parallel()
	other := mock.New(mock.WithInstanceID("other"), mock.WithDriver(domain.DriverACP))
	h := NewScenarioHarness(t, WithAdapters(other), WithDisableCheckpoints(true))
	source := h.CreateThread("Source").Thread.ID
	h.WaitForRun(source, *h.Send(source, "inherited question").RunID)

	untouched := forkLatest(h, source)
	switchTo(h, untouched, other)
	h.WaitForRun(untouched, *h.Send(untouched, "switched at once").RunID)

	used := forkLatest(h, source)
	h.WaitForRun(used, *h.Send(used, "asked on the fork").RunID)
	switchTo(h, used, other)
	h.WaitForRun(used, *h.Send(used, "switched later").RunID)

	starts := other.StartCalls()
	if first := contextOf(starts[0]); !strings.Contains(first, "inherited question") {
		t.Fatalf("fork switched before its first turn got %q", first)
	}
	if second := contextOf(starts[1]); !strings.Contains(second, "inherited question") || !strings.Contains(second, "asked on the fork") {
		t.Fatalf("fork switched after a turn got %q", second)
	}
}

func TestScenario6_HandoffWaitsForAPromptAndCarriesOnlySentMessages(t *testing.T) {
	t.Parallel()
	other := mock.New(mock.WithInstanceID("other"), mock.WithDriver(domain.DriverACP))
	h := NewScenarioHarness(t, WithAdapters(other), WithDisableCheckpoints(true))
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	tid := h.CreateThread("Held queue").Thread.ID
	first := *h.Send(tid, "original question").RunID
	waitForRunningRun(h, tid, first)
	h.Send(tid, "queued follow-up", queued)
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid},
		RunID:       first,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	h.WaitForRun(tid, first)
	switchTo(h, tid, other)

	h.WaitForRun(tid, *h.Send(tid, "/status").RunID)
	h.WaitForRun(tid, *h.Send(tid, "carry on").RunID)

	starts := other.StartCalls()
	if got := startedTexts(other); !slices.Equal(got, []string{"queued follow-up", "/status", "carry on"}) {
		t.Fatalf("started %v", got)
	}
	delivered := contextOf(starts[0])
	if !strings.Contains(delivered, "original question") || strings.Contains(delivered, "queued follow-up") {
		t.Fatalf("handoff = %q, want only messages that were sent", delivered)
	}
	switchTo(h, tid, h.Mock)
	h.WaitForRun(tid, *h.Send(tid, "/status").RunID)
	h.WaitForRun(tid, *h.Send(tid, "now continue").RunID)
	calls := h.Mock.StartCalls()
	if command := calls[len(calls)-2]; len(command.AppContext) != 0 {
		t.Fatalf("slash command consumed the handoff: %+v", command.AppContext)
	}
	if prompt := contextOf(calls[len(calls)-1]); !strings.Contains(prompt, "carry on") {
		t.Fatalf("first prompt after a slash command got %q, want the waiting handoff", prompt)
	}
}

func TestScenario6_FreshContextStartsACleanProviderSession(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Fresh").Thread.ID
	first := *h.Send(tid, "original question").RunID
	h.WaitForRun(tid, first)
	fresh := *h.Send(tid, "start over", func(c *domain.MessageDispatchCommand) { c.FreshContext = true }).RunID
	h.WaitForRun(tid, fresh)

	proj := h.WaitFor(tid, "runs", func(domain.ThreadProjection) bool { return true })
	starts := h.Mock.StartCalls()
	if sessionOf(t, proj, fresh) == sessionOf(t, proj, first) || nativeID(starts[1]) == nativeID(starts[0]) {
		t.Fatalf("fresh context reused session %s or conversation %s", sessionOf(t, proj, fresh), nativeID(starts[1]))
	}
}

func TestScenario6_OnlyALostConversationIsReplaced(t *testing.T) {
	t.Parallel()
	failures := make(chan error, 1)
	adapter := mock.New(mock.WithInstanceID("resumable"), mock.WithDriver(domain.DriverACP), mock.WithResumeHook(func(context.Context) error {
		select {
		case err := <-failures:
			return err
		default:
			return nil
		}
	}))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	tid := h.CreateThread("Resume", onInstance(adapter)).Thread.ID
	run := func(text string, want domain.RunStatus) {
		t.Helper()
		id := *h.Send(tid, text).RunID
		if got := h.WaitForRun(tid, id).Status; got != want {
			t.Fatalf("run %q ended %s, want %s", text, got, want)
		}
	}
	run("original question", domain.RunStatusCompleted)

	failures <- errors.New("temporarily unreachable")
	run("while unreachable", domain.RunStatusFailed)
	run("reachable again", domain.RunStatusCompleted)
	starts := adapter.StartCalls()
	original := nativeID(starts[0])
	if len(starts) != 2 || nativeID(starts[1]) != original || len(starts[1].AppContext) != 0 {
		t.Fatalf("a temporary resume failure replaced the conversation: %+v", starts)
	}

	failures <- fmt.Errorf("deleted by the provider: %w", provider.ErrNativeThreadUnavailable)
	run("after it was deleted", domain.RunStatusCompleted)
	starts = adapter.StartCalls()
	replaced := starts[2]
	if got := contextOf(replaced); nativeID(replaced) == original || !strings.Contains(got, "original question") || strings.Contains(got, "after it was deleted") {
		t.Fatalf("replacement conversation %s (was %s) got context %q", nativeID(replaced), original, got)
	}

	adapter.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{
		Code:    provider.FailureNativeThreadUnavailable,
		Class:   domain.FailureClassProviderError,
		Message: "no conversation found",
	}})
	run("lost during the turn", domain.RunStatusFailed)
	run("send again", domain.RunStatusCompleted)
	starts = adapter.StartCalls()
	recovered := starts[len(starts)-1]
	if got := contextOf(recovered); nativeID(recovered) == nativeID(replaced) || !strings.Contains(got, "after it was deleted") || strings.Contains(got, "lost during the turn") {
		t.Fatalf("conversation after a lost turn %s (was %s) got context %q", nativeID(recovered), nativeID(replaced), got)
	}
}

func TestScenario5_RollbackCountsOnlyTurnsTheProviderStillHolds(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	tid := h.CreateThread("Two rollbacks").Thread.ID
	var runs []domain.RunID
	send := func(text string) {
		runs = append(runs, *h.Send(tid, text).RunID)
		h.WaitForRun(tid, runs[len(runs)-1])
	}
	send("one")
	send("two")
	send("three")
	rollbackTo(h, tid, runs[1])
	send("four")
	rollbackTo(h, tid, runs[1])

	proj := h.WaitFor(tid, "runs", func(domain.ThreadProjection) bool { return true })
	calls := h.Mock.RollbackCalls()
	var held []domain.RunAttemptID
	for _, turn := range calls[len(calls)-1].ProviderThreadTurns {
		held = append(held, *turn.RunAttemptID)
	}
	want := []domain.RunAttemptID{activeAttempt(proj, runs[0]).ID, activeAttempt(proj, runs[1]).ID, activeAttempt(proj, runs[3]).ID}
	if !slices.Equal(held, want) {
		t.Fatalf("second rollback saw turns of attempts %v, want %v", held, want)
	}
}

func TestScenario5_RollbackBeyondTheProviderConversationRebuildsIt(t *testing.T) {
	t.Parallel()
	other := mock.New(mock.WithInstanceID("other"), mock.WithDriver(domain.DriverCodex))
	h := NewScenarioHarness(t, WithAdapters(other))
	run := func(tid domain.ThreadID, text string) domain.RunID {
		id := *h.Send(tid, text).RunID
		h.WaitForRun(tid, id)
		return id
	}
	rebuilt := func(tid domain.ThreadID, previous provider.StartTurnInput, keep, drop string) {
		t.Helper()
		run(tid, "after the rollback")
		starts := other.StartCalls()
		last := starts[len(starts)-1]
		if got := contextOf(last); !strings.Contains(got, keep) || strings.Contains(got, drop) {
			t.Fatalf("context after rollback = %q, want %q without %q", got, keep, drop)
		}
		if previous.ThreadID == tid && nativeID(last) == nativeID(previous) {
			t.Fatalf("rolled back conversation %s was continued", nativeID(last))
		}
		if previous.ThreadID == tid && *last.ProviderThread.ProviderSessionID == *previous.ProviderThread.ProviderSessionID {
			t.Fatalf("the session holding the rolled back conversation was reused: %s", *last.ProviderThread.ProviderSessionID)
		}
	}

	switched := h.CreateThread("Rolled back past a switch").Thread.ID
	kept := run(switched, "kept question")
	switchTo(h, switched, other)
	run(switched, "dropped question")
	before := other.StartCalls()[0]
	rollbackTo(h, switched, kept)
	if calls := other.RollbackCalls(); len(calls) != 0 {
		t.Fatalf("provider was asked to roll back turns it never held: %+v", calls)
	}
	late := before.ProviderThread
	late.Status = domain.ProviderThreadIdle
	if err := h.Engine.Runtime.IngestProviderEvent(context.Background(), provider.ProviderEvent{
		Type:           provider.EventThreadUpdated,
		ThreadID:       switched,
		ProviderThread: &late,
	}); err != nil {
		t.Fatalf("late provider thread report: %v", err)
	}
	rebuilt(switched, before, "kept question", "dropped question")
	deleteThreadAndSettle(t, h, switched)

	unused := h.CreateThread("Rolled back before the new provider ran").Thread.ID
	kept = run(unused, "early question")
	run(unused, "late question")
	reverted := h.Mock.StartCalls()[len(h.Mock.StartCalls())-1]
	switchTo(h, unused, other)
	rollbackTo(h, unused, kept)
	rebuilt(unused, provider.StartTurnInput{}, "early question", "late question")
	switchTo(h, unused, h.Mock)
	run(unused, "back on the first provider")
	back := h.Mock.StartCalls()[len(h.Mock.StartCalls())-1]
	if nativeID(back) == nativeID(reverted) {
		t.Fatalf("switching back resumed conversation %s, which still holds the rolled back run", nativeID(back))
	}
	deleteThreadAndSettle(t, h, unused)

	returned := h.CreateThread("Switched away and back before rolling back").Thread.ID
	kept = run(returned, "first question")
	run(returned, "second question")
	switchTo(h, returned, other)
	switchTo(h, returned, h.Mock)
	rollbackTo(h, returned, kept)
	run(returned, "after the rollback")
	starts := h.Mock.StartCalls()
	if got := contextOf(starts[len(starts)-1]); !strings.Contains(got, "first question") || strings.Contains(got, "second question") {
		t.Fatalf("pending context after rollback = %q, want it without the rolled back run", got)
	}
	deleteThreadAndSettle(t, h, returned)

	source := h.CreateThread("Fork source").Thread.ID
	run(source, "inherited question")
	fork := forkLatest(h, source)
	switchTo(h, fork, other)
	run(fork, "forked question")
	before = other.StartCalls()[len(other.StartCalls())-1]
	rollbackTo(h, fork, "")
	rebuilt(fork, before, "inherited question", "forked question")
}

func TestScenario5_RollbackWithoutTheTargetTurnLeavesTheWorkspaceAlone(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	tid := h.CreateThread("Missing turn").Thread.ID
	first := *h.Send(tid, "one").RunID
	h.WaitForRun(tid, first)
	h.WriteFile("notes.txt", "written after the first run")
	second := *h.Send(tid, "two").RunID
	h.WaitForRun(tid, second)

	proj := h.WaitFor(tid, "checkpoints", func(p domain.ThreadProjection) bool { return checkpointAfter(p, second) != "" })
	attempt := activeAttempt(proj, first).ID
	proj.ProviderTurns = slices.DeleteFunc(proj.ProviderTurns, func(turn domain.ProviderTurn) bool {
		return turn.RunAttemptID != nil && *turn.RunAttemptID == attempt
	})
	check.NoError(t, h.Store.Projections().Upsert(context.Background(), proj, 1000), "forget the first turn")
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid},
		CheckpointID: checkpointAfter(proj, first),
		RestoreFiles: true,
	}, orchestrator.WithForceRollback(true)); err != nil {
		t.Fatalf("RollbackToCheckpoint: %v", err)
	}
	settled := h.WaitFor(tid, "rollback", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	if settled.Thread.RollbackFailure == nil || len(h.Mock.RollbackCalls()) != 0 || !h.FileExists("notes.txt") {
		t.Fatalf("failure=%+v provider calls=%d file kept=%v, want a failure that changes nothing",
			settled.Thread.RollbackFailure, len(h.Mock.RollbackCalls()), h.FileExists("notes.txt"))
	}
}

func TestScenario5_RollbackRefusesToRestoreFilesOfASiblingProject(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	threadIn := func(dir string) domain.ThreadID {
		t.Helper()
		h.WriteFile(filepath.Join(dir, "README.md"), "# "+dir+"\n")
		project, err := h.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{WorkspaceRoot: filepath.Join(h.RepoDir, dir)})
		if err != nil {
			t.Fatalf("AddProject(%s): %v", dir, err)
		}
		return h.CreateThread(dir, func(in *orchestrator.CreateThreadInput) { in.ProjectID = project.ID }).Thread.ID
	}
	target := threadIn("first")
	threadIn("second")
	done := completeRun(h, target, "change the first project")
	h.WriteFile("second/draft.txt", "unsaved sibling work\n")
	proj := h.WaitFor(target, "checkpoint", func(p domain.ThreadProjection) bool { return checkpointAfter(p, done) != "" })

	_, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: target, Type: domain.CmdCheckpointRollback},
		CheckpointID: checkpointAfter(proj, done),
		RestoreFiles: true,
	})
	if !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		t.Fatalf("restoring files a sibling project shares returned %v, want ErrSharedWorkspace", err)
	}
	if !h.FileExists("second/draft.txt") {
		t.Fatal("rollback removed the sibling project's draft")
	}
}

func TestScenario5_AnUnreadableFolderOfAnUnrelatedProjectDoesNotBlockRollback(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	parent := filepath.Join(t.TempDir(), "elsewhere")
	check.NoError(t, os.MkdirAll(filepath.Join(parent, "project"), 0o755))
	unrelated, err := h.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{WorkspaceRoot: filepath.Join(parent, "project")})
	check.NoError(t, err, "AddProject")
	h.CreateThread("Unrelated", func(in *orchestrator.CreateThreadInput) { in.ProjectID = unrelated.ID })
	check.NoError(t, os.RemoveAll(parent))
	check.NoError(t, os.WriteFile(parent, []byte("now a file\n"), 0o644))
	target := h.CreateThread("Target").Thread.ID
	done := completeRun(h, target, "change the main project")
	proj := h.WaitFor(target, "checkpoint", func(p domain.ThreadProjection) bool { return checkpointAfter(p, done) != "" })

	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: target, Type: domain.CmdCheckpointRollback},
		CheckpointID: checkpointAfter(proj, done),
		RestoreFiles: true,
	}); err != nil {
		t.Fatalf("a folder outside the restored repository blocked the rollback: %v", err)
	}
	settled := h.WaitFor(target, "rollback settled", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	if settled.Thread.RollbackFailure != nil {
		t.Fatalf("rollback failed: %+v", settled.Thread.RollbackFailure)
	}
}

func TestScenario5_RollbackRestoresFilesBesideAWorktreeOfTheSameProject(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	h.WriteFile("app/README.md", "# app\n")
	project, err := h.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{WorkspaceRoot: filepath.Join(h.RepoDir, "app")})
	check.NoError(t, err, "AddProject")
	inProject := func(in *orchestrator.CreateThreadInput) { in.ProjectID = project.ID }
	target := h.CreateThread("Main checkout", inProject).Thread.ID
	isolated := h.CreateThread("Own worktree", inProject, func(in *orchestrator.CreateThreadInput) { in.CreateWorktree = true }).Thread
	mainRoot, _ := checkpoint.CanonicalizePath(h.RepoDir)
	if root, err := checkpoint.RepoRoot(ctx, filepath.Dir(isolated.WorktreePath)); err != nil || root != mainRoot {
		t.Fatalf("worktree %s is not inside the main checkout %s (root=%q err=%v)", isolated.WorktreePath, h.RepoDir, root, err)
	}
	draft := filepath.Join(isolated.WorktreePath, "draft.txt")
	check.NoError(t, os.WriteFile(draft, []byte("work in the other worktree\n"), 0o644), "write draft")
	done := completeRun(h, target, "change the app")
	proj := h.WaitFor(target, "checkpoint", func(p domain.ThreadProjection) bool { return checkpointAfter(p, done) != "" })

	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: target, Type: domain.CmdCheckpointRollback},
		CheckpointID: checkpointAfter(proj, done),
		RestoreFiles: true,
	}); err != nil {
		t.Fatalf("restoring files next to a separate worktree returned %v, want it allowed", err)
	}
	settled := h.WaitFor(target, "rollback settled", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	if settled.Thread.RollbackFailure != nil {
		t.Fatalf("rollback failed: %+v", settled.Thread.RollbackFailure)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("rollback touched the other worktree: %v", err)
	}
}

func TestScenario5_AnUnfinishedRollbackDoesNotContinueTheRewoundConversation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stage string
	}{
		{"the files cannot be restored", "restore"},
		{"the provider reports an error after it may have rewound", "provider"},
		{"xocode stops during the provider rollback", "crash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rewind := make(chan func(context.Context) error, 1)
			gated := mock.New(mock.WithInstanceID("gated"), mock.WithRollbackHook(func(ctx context.Context) error {
				return (<-rewind)(ctx)
			}))
			h := NewScenarioHarness(t, WithAdapters(gated))
			tid := h.CreateThread("Unfinished rollback", onInstance(gated)).Thread.ID
			first := completeRun(h, tid, "first question")
			completeRun(h, tid, "second question")
			rewound := gated.StartCalls()[1]
			proj := h.WaitFor(tid, "checkpoint of the first run", func(p domain.ThreadProjection) bool { return checkpointAfter(p, first) != "" })
			target := *findCheckpointByID(proj, checkpointAfter(proj, first))

			stopped := make(chan struct{})
			rewind <- func(ctx context.Context) error {
				switch tc.stage {
				case "crash":
					close(stopped)
					<-ctx.Done()
					return ctx.Err()
				case "provider":
					return context.DeadlineExceeded
				}
				return exec.Command("git", "-C", h.RepoDir, "update-ref", "-d", string(target.Ref)).Run()
			}
			if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
				BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
				CheckpointID: target.ID,
				RestoreFiles: true,
			}, orchestrator.WithForceRollback(true)); err != nil {
				t.Fatalf("RollbackToCheckpoint: %v", err)
			}
			if tc.stage == "crash" {
				select {
				case <-stopped:
				case <-time.After(10 * time.Second):
					t.Fatal("the provider rollback never started")
				}
				h.Restart(gated)
			}
			settled := h.WaitFor(tid, "rollback settled", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
			if settled.Thread.RollbackFailure == nil {
				t.Fatal("the unfinished rollback was reported as done")
			}

			completeRun(h, tid, "after the rollback")
			next := gated.StartCalls()[len(gated.StartCalls())-1]
			if nativeID(next) == nativeID(rewound) || !strings.Contains(contextOf(next), "second question") {
				t.Fatalf("next turn continued conversation %s with context %q, want a new conversation that carries the kept history",
					nativeID(next), contextOf(next))
			}
		})
	}
}

func TestScenario5_ARollbackStoppedWhileRestoringFilesFinishesAfterARestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stands in for git with a POSIX shell script")
	}
	h := NewScenarioHarness(t)
	tid := h.CreateThread("Rollback stopped mid-restore").Thread.ID
	first := completeRun(h, tid, "first change")
	h.WriteFile("app.txt", "second turn\n")
	second := completeRun(h, tid, "second change")
	proj := h.WaitFor(tid, "checkpoint of the first run", func(p domain.ThreadProjection) bool { return checkpointAfter(p, first) != "" })
	target := checkpointAfter(proj, first)

	realGit, err := exec.LookPath("git")
	check.NoError(t, err, "find git")
	bin := t.TempDir()
	restoring := filepath.Join(bin, "restoring")
	shim := "#!/bin/sh\nfor arg in \"$@\"; do\n" +
		"\tif [ \"$arg\" = restore ] && [ ! -e \"$XOCODE_TEST_RESTORING\" ]; then : > \"$XOCODE_TEST_RESTORING\"; exec sleep 30; fi\n" +
		"done\nexec \"$XOCODE_TEST_GIT\" \"$@\"\n"
	check.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755), "write git stand-in")
	t.Setenv("XOCODE_TEST_GIT", realGit)
	t.Setenv("XOCODE_TEST_RESTORING", restoring)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: target,
		RestoreFiles: true,
	}); err != nil {
		t.Fatalf("RollbackToCheckpoint: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(restoring); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rollback never started restoring files")
		}
	}
	h.Restart()

	settled := h.WaitFor(tid, "rollback settled", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	if settled.Thread.RollbackFailure != nil || runByID(settled, second).Status != domain.RunStatusRolledBack {
		t.Fatalf("rollback after restart: failure=%+v second run=%s, want it finished", settled.Thread.RollbackFailure, runByID(settled, second).Status)
	}
	if got := h.ReadFile("app.txt"); got != "version 0\n" {
		t.Fatalf("app.txt = %q after the rollback finished, want the first checkpoint's content", got)
	}
}

func findCheckpointByID(proj domain.ThreadProjection, id domain.CheckpointID) *domain.Checkpoint {
	for _, cp := range proj.Checkpoints {
		if cp.ID == id {
			return &cp
		}
	}
	return nil
}

func switchTo(h *ScenarioHarness, threadID domain.ThreadID, adapter *mock.Adapter) {
	h.T.Helper()
	if _, err := h.Engine.Transfers.SwitchProvider(context.Background(), domain.ProviderSwitchCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: threadID},
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-2"},
	}); err != nil {
		h.T.Fatalf("SwitchProvider: %v", err)
	}
}

func rollbackTo(h *ScenarioHarness, threadID domain.ThreadID, runID domain.RunID) {
	h.T.Helper()
	proj := h.WaitFor(threadID, "checkpoints", func(domain.ThreadProjection) bool { return true })
	var target domain.CheckpointID
	if runID != "" {
		target = checkpointAfter(proj, runID)
	}
	for _, cp := range proj.Checkpoints {
		if runID == "" && cp.OrdinalWithinScope == 0 {
			target = cp.ID
		}
	}
	command := domain.NewCommandID()
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: command, ThreadID: threadID},
		CheckpointID: target,
		RestoreFiles: true,
	}, orchestrator.WithForceRollback(true)); err != nil {
		h.T.Fatalf("RollbackToCheckpoint: %v", err)
	}
	settled := h.WaitFor(threadID, "rollback", func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
	if settled.Thread.RollbackFailure != nil {
		h.T.Fatalf("rollback failed: %+v", settled.Thread.RollbackFailure)
	}
}

func contextOf(start provider.StartTurnInput) string {
	return fmt.Sprint(start.AppContext)
}

func nativeID(start provider.StartTurnInput) string {
	if start.ProviderThread.NativeThreadRef == nil {
		return ""
	}
	return start.ProviderThread.NativeThreadRef.NativeID
}

func TestScenario9_AttachmentsLastAsLongAsAThreadThatRefersToThem(t *testing.T) {
	t.Parallel()
	files, err := attachment.New(t.TempDir())
	check.NoError(t, err)
	other := mock.New(mock.WithInstanceID("elsewhere"), mock.WithDriver(domain.DriverCodex))
	h := NewScenarioHarness(t, WithAdapters(other), WithEngineConfig(func(cfg *orchestrator.EngineConfig) {
		cfg.Attachments = files
	}))
	original := filepath.Join(t.TempDir(), "evidence.log")
	check.NoError(t, os.WriteFile(original, []byte("stack trace"), 0o644))
	imported, err := files.Import([]string{original, original})
	check.NoError(t, err)
	shared, private := imported[0], imported[1]
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	source := h.CreateThread("source", func(in *orchestrator.CreateThreadInput) {
		in.InitialMessage = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Attachments: []domain.ChatAttachment{shared}}
	})
	if len(source.Runs) != 1 {
		t.Fatalf("a prompt made only of attachments started %d runs", len(source.Runs))
	}
	h.WaitForRun(source.Thread.ID, source.Runs[0].ID)

	fork := forkLatest(h, source.Thread.ID)
	switchTo(h, fork, other)
	h.WaitForRun(fork, *h.Send(fork, "carry on").RunID)
	starts := other.StartCalls()
	if len(starts) != 1 || !strings.Contains(contextOf(starts[0]), shared.Path) {
		t.Fatalf("the handoff did not tell the next provider where the attachment is: %+v", starts)
	}

	late := h.Send(source.Thread.ID, "and this", func(cmd *domain.MessageDispatchCommand) {
		cmd.Attachments = []domain.ChatAttachment{private}
	})
	h.WaitForRun(source.Thread.ID, *late.RunID)

	deleteThreadAndSettle(t, h, source.Thread.ID)
	if !exists(shared.Path) {
		t.Fatal("deleting the source removed an attachment the fork still refers to")
	}
	if exists(private.Path) {
		t.Fatal("an attachment only the deleted thread referred to was left behind")
	}
	deleteThreadAndSettle(t, h, fork)
	if exists(shared.Path) {
		t.Fatal("the attachment outlived every thread that referred to it")
	}
}

func forkOnto(h *ScenarioHarness, source domain.ThreadID, adapter *mock.Adapter) domain.ThreadID {
	h.T.Helper()
	fork, err := h.Engine.Transfers.ForkThread(context.Background(), domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: source},
		SourceThreadID: source,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		ModelSelection: &domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-1"},
	})
	if err != nil {
		h.T.Fatalf("ForkThread: %v", err)
	}
	return fork.TargetThreadID
}

func mergeBack(h *ScenarioHarness, fork domain.ThreadID, upTo *domain.RunID) error {
	_, err := h.Engine.Transfers.MergeBackThread(context.Background(), domain.ThreadMergeBackCommand{
		BaseCommand: domain.BaseCommand{ThreadID: fork},
		SourceRunID: upTo,
	})
	return err
}

func completeRun(h *ScenarioHarness, threadID domain.ThreadID, text string) domain.RunID {
	h.T.Helper()
	runID := *h.Send(threadID, text).RunID
	if run := h.WaitForRun(threadID, runID); run.Status != domain.RunStatusCompleted {
		h.T.Fatalf("run %q ended %s", text, run.Status)
	}
	return runID
}

func TestScenario6_MergingAForkBackSendsItsWorkWithTheParentsNextMessage(t *testing.T) {
	t.Parallel()
	forkAgent := mock.New(mock.WithInstanceID("fork-agent"))
	later := mock.New(mock.WithInstanceID("later"))
	h := NewScenarioHarness(t, WithAdapters(forkAgent, later))
	parent := h.CreateThread("Parent").Thread.ID
	completeRun(h, parent, "shared groundwork")
	fork := forkOnto(h, parent, forkAgent)
	first := completeRun(h, fork, "first idea in the fork")
	completeRun(h, fork, "second idea in the fork")
	received := func(text string) []provider.AppContextNote {
		t.Helper()
		completeRun(h, parent, text)
		starts := h.Mock.StartCalls()
		return starts[len(starts)-1].AppContext
	}

	check.NoError(t, mergeBack(h, fork, &first), "merge back up to the first run")
	got := fmt.Sprint(received("take the first idea"))
	if !strings.Contains(got, "first idea in the fork") || strings.Contains(got, "second idea") || strings.Contains(got, "shared groundwork") {
		t.Fatalf("the parent received %q, want only the fork's first run", got)
	}

	for range 2 {
		check.NoError(t, mergeBack(h, fork, nil), "merge back")
	}
	if notes := received("/status"); len(notes) != 0 {
		t.Fatalf("a slash command carried merged work: %+v", notes)
	}
	notes := received("take everything")
	if len(notes) != 1 || !strings.Contains(notes[0].Text, "second idea in the fork") || strings.Contains(notes[0].Text, "shared groundwork") {
		t.Fatalf("merging the same fork twice delivered %+v, want the fork's own work once", notes)
	}
	if notes := received("carry on"); len(notes) != 0 {
		t.Fatalf("merged work was delivered twice: %+v", notes)
	}

	switchTo(h, parent, later)
	completeRun(h, parent, "continue elsewhere")
	handedOff := contextOf(later.StartCalls()[0])
	if !strings.Contains(handedOff, "second idea in the fork") || !strings.Contains(handedOff, "shared groundwork") {
		t.Fatalf("switching providers lost the merged work: %q", handedOff)
	}
}

func TestScenario6_MergeBackIsRefusedWhenTheParentCannotTakeIt(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	parent := h.CreateThread("Parent").Thread.ID
	completeRun(h, parent, "shared groundwork")
	fork := forkLatest(h, parent)
	refused := func(label string, source domain.ThreadID, upTo *domain.RunID, want error) {
		t.Helper()
		if err := mergeBack(h, source, upTo); !errors.Is(err, want) {
			t.Fatalf("%s: err=%v, want %v", label, err, want)
		}
	}
	refused("a thread that is not a fork", parent, nil, orchestrator.ErrCommandRejected)
	refused("a fork with no work of its own", fork, nil, orchestrator.ErrCommandRejected)

	h.Mock.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: "broke"}})
	failed := *h.Send(fork, "a failed attempt").RunID
	h.WaitForRun(fork, failed)
	refused("a failed run", fork, &failed, orchestrator.ErrCommandRejected)
	completeRun(h, fork, "work worth keeping")

	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	busy := *h.Send(parent, "still working").RunID
	waitForRunningRun(h, parent, busy)
	refused("a busy parent", fork, nil, orchestrator.ErrActiveRunInProgress)
	h.Send(parent, "waiting in line", queued)
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: parent},
		RunID:       busy,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	h.WaitForRun(parent, busy)
	refused("a parent with a held message", fork, nil, orchestrator.ErrCommandRejected)
	completeRun(h, parent, "clear the queue")
	h.WaitFor(parent, "an empty queue", func(p domain.ThreadProjection) bool {
		return !slices.ContainsFunc(p.Runs, func(run domain.Run) bool { return !domain.IsRunTerminal(run.Status) })
	})

	other := forkLatest(h, parent)
	completeRun(h, other, "a competing idea")
	check.NoError(t, mergeBack(h, fork, nil), "merge back")
	refused("a second fork while the first is undelivered", other, nil, orchestrator.ErrCommandRejected)

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadArchiveCommand{BaseCommand: domain.BaseCommand{ThreadID: parent}}); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}
	refused("an archived parent", fork, nil, orchestrator.ErrThreadArchived)
}

func TestScenario5_UndoingTheTurnThatReceivedAForkSendsItAgain(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	parent := h.CreateThread("Parent").Thread.ID
	base := completeRun(h, parent, "shared groundwork")
	fork := forkLatest(h, parent)
	completeRun(h, fork, "fork finding")
	sentContext := func() string {
		starts := h.Mock.StartCalls()
		return contextOf(starts[len(starts)-1])
	}
	check.NoError(t, mergeBack(h, fork, nil), "merge back")
	completeRun(h, parent, "use the finding")

	rollbackTo(h, parent, base)
	completeRun(h, parent, "use it differently")
	if got := sentContext(); !strings.Contains(got, "fork finding") {
		t.Fatalf("after rolling back the turn that received the fork, the parent got %q", got)
	}

	completeRun(h, fork, "a later discovery")
	check.NoError(t, mergeBack(h, fork, nil), "merge back again")
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{
		Code:    provider.FailureNativeThreadUnavailable,
		Class:   domain.FailureClassProviderError,
		Message: "no conversation found",
	}})
	lost := *h.Send(parent, "lost with the conversation").RunID
	h.WaitForRun(parent, lost)
	completeRun(h, parent, "send it once more")
	if got := sentContext(); !strings.Contains(got, "a later discovery") {
		t.Fatalf("after the conversation was lost, the parent got %q", got)
	}
}

type nativeSubagentRun struct {
	h        *ScenarioHarness
	threadID domain.ThreadID
	runID    domain.RunID
	attempt  domain.RunAttempt
}

func runWithNativeSubagents(h *ScenarioHarness, adapter *mock.Adapter) nativeSubagentRun {
	h.T.Helper()
	adapter.EnqueueScript(mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"done"}})
	threadID := h.CreateThread("native subagents", onInstance(adapter)).Thread.ID
	runID := startTurn(h, threadID, "explore the code")
	proj := waitForRunningRun(h, threadID, runID)
	return nativeSubagentRun{h: h, threadID: threadID, runID: runID, attempt: activeAttempt(proj, runID)}
}

func (n nativeSubagentRun) ingest(ev provider.ProviderEvent) {
	n.h.T.Helper()
	ev.ThreadID = n.threadID
	ev.RunID = &n.runID
	ev.ProviderSessionID = *n.attempt.ProviderSessionID
	if err := n.h.Engine.Runtime.IngestProviderEvent(context.Background(), ev); err != nil {
		n.h.T.Fatalf("ingest %s: %v", ev.Type, err)
	}
}

func (n nativeSubagentRun) report(sub domain.Subagent) {
	n.h.T.Helper()
	sub.RunID = &n.runID
	sub.ParentNodeID = n.attempt.RootNodeID
	n.ingest(provider.ProviderEvent{Type: provider.EventSubagentUpdated, Subagent: &sub})
}

func (n nativeSubagentRun) start(title string) domain.Subagent {
	n.h.T.Helper()
	started := time.Now().UTC()
	sub := domain.Subagent{ID: domain.NewNodeID(), Title: title, Status: domain.SubagentStatusRunning, StartedAt: &started}
	n.report(sub)
	return sub
}

func (n nativeSubagentRun) ask(sub domain.Subagent) domain.RuntimeRequestID {
	n.h.T.Helper()
	requestID := domain.NewRuntimeRequestID()
	n.ingest(provider.ProviderEvent{Type: provider.EventRuntimeRequestUpdate, RuntimeRequest: &domain.RuntimeRequest{
		ID:         requestID,
		ThreadID:   n.threadID,
		RunID:      &n.runID,
		NodeID:     domain.NewNodeID(),
		SubagentID: &sub.ID,
		Kind:       domain.RequestKindCommand,
		Status:     domain.RuntimeRequestPending,
		Prompt:     "run the tests",
		CreatedAt:  time.Now().UTC(),
	}})
	return requestID
}

func (n nativeSubagentRun) finishTurn() {
	n.h.T.Helper()
	n.h.Send(n.threadID, "wrap up", steer)
	if run := n.h.WaitForRun(n.threadID, n.runID); run.Status != domain.RunStatusCompleted {
		n.h.T.Fatalf("parent run ended %s", run.Status)
	}
	waitForSettledEffects(n.h.T, n.h, n.threadID)
}

func (n nativeSubagentRun) projection() domain.ThreadProjection {
	n.h.T.Helper()
	proj, found, err := n.h.Engine.Threads.GetThreadProjection(context.Background(), n.threadID)
	if err != nil || !found {
		n.h.T.Fatalf("load thread: found=%v %v", found, err)
	}
	return proj
}

func requestStatus(proj domain.ThreadProjection, id domain.RuntimeRequestID) domain.RuntimeRequestStatus {
	for _, req := range proj.RuntimeRequests {
		if req.ID == id {
			return req.Status
		}
	}
	return ""
}

func subagentStates(proj domain.ThreadProjection, id domain.NodeID) (domain.SubagentStatus, domain.ExecutionNodeStatus, domain.TurnItemStatus) {
	var node domain.ExecutionNodeStatus
	var item domain.TurnItemStatus
	for _, n := range proj.Nodes {
		if n.ID == id {
			node = n.Status
		}
	}
	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemSubagent && it.SubagentID != nil && *it.SubagentID == id {
			item = it.Status
		}
	}
	return taskByID(proj, id).Status, node, item
}

func TestScenario7_NativeSubagentsOutliveTheirTurn(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithEngineConfig(stallQuickly))
	n := runWithNativeSubagents(h, h.Mock)
	sub := n.start("explore")
	requestID := n.ask(sub)
	n.finishTurn()

	proj := n.projection()
	if status, node, item := subagentStates(proj, sub.ID); status != domain.SubagentStatusRunning ||
		node != domain.NodeStatusRunning || item != domain.TurnItemStatusRunning {
		t.Fatalf("a background subagent should keep running after its turn: %s %s %s", status, node, item)
	}
	if got := requestStatus(proj, requestID); got != domain.RuntimeRequestPending {
		t.Fatalf("a background subagent's question should survive its turn, request is %q", got)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 3*quickStall)
	defer cancelShort()
	if err := h.Engine.WaitThreadSettled(short, n.threadID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting should cover the background subagent, got %v", err)
	}
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(context.Background(), domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID},
		CheckpointID: checkpointAfter(proj, n.runID),
	}); !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
		t.Fatalf("files must not be rolled back under a running subagent, got %v", err)
	}
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadArchiveCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID},
	}); !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
		t.Fatalf("a thread with a running subagent must not be archived, got %v", err)
	}

	ended := sub
	ended.Status, ended.Result = domain.SubagentStatusCompleted, "found it"
	n.report(ended)
	proj = n.projection()
	if status, node, item := subagentStates(proj, sub.ID); status != domain.SubagentStatusCompleted ||
		node != domain.NodeStatusCompleted || item != domain.TurnItemStatusCompleted {
		t.Fatalf("the finished subagent should be settled: %s %s %s", status, node, item)
	}
	if got := requestStatus(proj, requestID); got != domain.RuntimeRequestCancelled {
		t.Fatalf("a finished subagent's question should be withdrawn, request is %q", got)
	}
	settled, cancelSettled := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSettled()
	check.NoError(t, h.Engine.WaitThreadSettled(settled, n.threadID), "the thread should settle once the subagent ends")

	n.report(sub)
	late := taskByID(n.projection(), sub.ID)
	if late.Status != domain.SubagentStatusCompleted || late.Result != "found it" {
		t.Fatalf("a late progress report must not revive a finished subagent: %+v", late)
	}
	restarted := sub
	again := time.Now().UTC().Add(time.Second)
	restarted.StartedAt = &again
	n.report(restarted)
	if got := taskByID(n.projection(), sub.ID); got.Status != domain.SubagentStatusRunning || got.CompletedAt != nil {
		t.Fatalf("a subagent given more work should run again: %+v", got)
	}
}

func TestScenario7_InterruptingAFinishedTurnStopsItsNativeSubagents(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	n := runWithNativeSubagents(h, h.Mock)
	sub := n.start("explore")
	loseEffects(t, h, domain.EffectCheckpointCapture)
	h.Send(n.threadID, "wrap up", steer)
	h.WaitFor(n.threadID, "the turn waits for its checkpoint", func(p domain.ThreadProjection) bool {
		return runByID(p, n.runID).Status == domain.RunStatusWaiting
	})
	requestID := n.ask(sub)

	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID}, RunID: n.runID,
	}); err != nil {
		t.Fatalf("interrupt the run: %v", err)
	}
	waitForSettledEffects(t, h, n.threadID)

	if calls := h.Mock.InterruptCalls(); len(calls) != 1 {
		t.Fatalf("the provider should be told to stop the thread's subagents, got %+v", calls)
	}
	proj := n.projection()
	if status, node, item := subagentStates(proj, sub.ID); status != domain.SubagentStatusCancelled ||
		node != domain.NodeStatusCancelled || item != domain.TurnItemStatusCancelled {
		t.Fatalf("the stopped subagent should be cancelled: %s %s %s", status, node, item)
	}
	if got := requestStatus(proj, requestID); got != domain.RuntimeRequestCancelled {
		t.Fatalf("a stopped subagent's question should be withdrawn, request is %q", got)
	}
}

func TestScenario7_StoppingAnIdleThreadStopsItsNativeSubagents(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	n := runWithNativeSubagents(h, h.Mock)
	sub := n.start("explore")
	n.finishTurn()
	requestID := n.ask(sub)

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID},
	}); err != nil {
		t.Fatalf("stop the thread: %v", err)
	}
	waitForSettledEffects(t, h, n.threadID)

	if calls := h.Mock.InterruptCalls(); len(calls) != 1 || calls[0].ProviderThread.ID == "" {
		t.Fatalf("the provider should be told to stop the thread's subagents, got %+v", calls)
	}
	proj := n.projection()
	if status, node, item := subagentStates(proj, sub.ID); status != domain.SubagentStatusCancelled ||
		node != domain.NodeStatusCancelled || item != domain.TurnItemStatusCancelled {
		t.Fatalf("the stopped subagent should be cancelled: %s %s %s", status, node, item)
	}
	if got := requestStatus(proj, requestID); got != domain.RuntimeRequestCancelled {
		t.Fatalf("a stopped subagent's question should be withdrawn, request is %q", got)
	}
}

func TestScenario7_AProviderThatCannotStopItsSubagentsLosesItsSession(t *testing.T) {
	t.Parallel()
	stubborn := mock.New(mock.WithInstanceID("stubborn"), mock.WithInterruptHook(func(context.Context) error {
		return errors.New("interrupt refused")
	}))
	h := NewScenarioHarness(t, WithAdapters(stubborn))
	n := runWithNativeSubagents(h, stubborn)
	sub := n.start("explore")
	n.finishTurn()

	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID},
	}); err != nil {
		t.Fatalf("stop the thread: %v", err)
	}
	proj := h.WaitFor(n.threadID, "the provider session to end", func(p domain.ThreadProjection) bool {
		return len(p.ProviderSessions) == 1 && p.ProviderSessions[0].Status == domain.ProviderSessionStopped &&
			len(p.RunningSubagents()) == 0
	})
	if status, _, _ := subagentStates(proj, sub.ID); status == domain.SubagentStatusCompleted {
		t.Fatalf("a stopped subagent must not look finished: %s", status)
	}
}

func TestScenario7_ALostSubagentAnswerLeavesTheFinishedRunAlone(t *testing.T) {
	t.Parallel()
	gone := mock.New(mock.WithInstanceID("gone"), mock.WithRespondError(provider.ErrSessionStopped))
	h := NewScenarioHarness(t, WithAdapters(gone))
	n := runWithNativeSubagents(h, gone)
	sub := n.start("explore")
	n.finishTurn()
	requestID := n.ask(sub)

	accept := domain.ApprovalAccept
	if _, err := h.Engine.Dispatch(context.Background(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: n.threadID},
		RequestID:   requestID,
		Decision:    &accept,
	}); err != nil {
		t.Fatalf("answer the subagent: %v", err)
	}
	waitForSettledEffects(t, h, n.threadID)
	proj := n.projection()
	if !hasErrorItem(proj, n.runID, "Answer delivery not confirmed") {
		t.Fatalf("the lost answer should be reported: %+v", proj.TurnItems)
	}
	if run := runByID(proj, n.runID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("the finished run should stay completed, got %s", run.Status)
	}
}

func TestScenario8_NativeSubagentsEndWithTheirProviderSession(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	n := runWithNativeSubagents(h, h.Mock)
	sub := n.start("explore")
	n.finishTurn()

	n.ingest(provider.ProviderEvent{Type: provider.EventSessionExited, Reason: "exit status 1"})
	proj := n.projection()
	if status, _, item := subagentStates(proj, sub.ID); status != domain.SubagentStatusInterrupted ||
		item != domain.TurnItemStatusInterrupted {
		t.Fatalf("a subagent cannot outlive its provider process: %s %s", status, item)
	}
	if run := runByID(proj, n.runID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("the finished run should stay completed, got %s", run.Status)
	}

	lost := n.start("review")
	heal := rejectEvents(t, h, "crash", "1 = 1")
	h.Close()
	heal()
	h.Restart()
	if status, _, _ := subagentStates(n.projection(), lost.ID); status != domain.SubagentStatusInterrupted {
		t.Fatalf("recovery should end subagents lost with the process, got %s", status)
	}
}

func continueAfterBackground(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID, sessionID domain.ProviderSessionID) {
	t.Helper()
	if err := h.Engine.Runtime.IngestProviderEvent(context.Background(), provider.ProviderEvent{
		Type:              provider.EventContinuationRequested,
		ThreadID:          threadID,
		ProviderSessionID: sessionID,
	}); err != nil {
		t.Fatalf("request a continuation: %v", err)
	}
}

func continuations(proj domain.ThreadProjection) []domain.Run {
	var runs []domain.Run
	for _, run := range proj.Runs {
		if run.IsContinuation() {
			runs = append(runs, run)
		}
	}
	return runs
}

func completedRun(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID, text string) (domain.RunID, domain.ProviderSessionID) {
	t.Helper()
	runID := *h.Send(threadID, text).RunID
	h.WaitForRun(threadID, runID)
	proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
	check.NoError(t, err, "GetThreadProjection")
	return runID, sessionOf(t, proj, runID)
}

func TestScenario7_BackgroundResultsContinueTheThreadInTheirOwnRun(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	threadID := h.CreateThread("Background").Thread.ID
	h.Mock.EnqueueScript(
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"started"}},
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"background report"}},
	)
	first := startTurn(h, threadID, "watch the build")
	running := waitForRunningRun(h, threadID, first)
	session := sessionOf(t, running, first)

	continueAfterBackground(t, h, threadID, session)
	if during, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID); err != nil || len(during.Runs) != 1 {
		t.Fatalf("a running turn reads its own background results, got %d runs (err=%v)", len(during.Runs), err)
	}
	h.Send(threadID, "go on", steer)
	h.WaitForRun(threadID, first)

	continueAfterBackground(t, h, threadID, session)
	proj := h.WaitFor(threadID, "the continuation is running", func(p domain.ThreadProjection) bool {
		runs := continuations(p)
		return len(runs) == 1 && runs[0].Status == domain.RunStatusRunning && activeAttempt(p, runs[0].ID).ProviderThreadID != ""
	})
	continuation := continuations(proj)[0]
	continueAfterBackground(t, h, threadID, session)
	h.Send(threadID, "thanks", steer)
	if run := h.WaitForRun(threadID, continuation.ID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("continuation ended %s", run.Status)
	}

	proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
	if err != nil || len(proj.Runs) != 2 {
		t.Fatalf("one wake-up should add exactly one run, got %d (err=%v)", len(proj.Runs), err)
	}
	if starts := h.Mock.StartCalls(); len(starts) != 2 || !starts[1].Continuation || starts[1].Message.Text != "" {
		t.Fatalf("the continuation must reach the provider without a prompt: %+v", starts)
	}
	var reported, announced bool
	for _, message := range proj.Messages {
		if message.RunID == nil || *message.RunID != continuation.ID {
			continue
		}
		reported = reported || message.Role == domain.MessageRoleAssistant && strings.Contains(message.Text, "background report")
		announced = announced || message.ID == continuation.UserMessageID && message.Role == domain.MessageRoleSystem
	}
	if !reported || !announced {
		t.Fatalf("the continuation should be announced by xocode and hold the report, reported=%v announced=%v", reported, announced)
	}
}

func TestScenario7_AWakeDuringAContinuationsCheckpointGetsItsOwnRun(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	threadID := h.CreateThread("Back to back reports").Thread.ID
	_, session := completedRun(t, h, threadID, "start background work")

	restore := loseEffects(t, h, domain.EffectCheckpointCapture)
	continueAfterBackground(t, h, threadID, session)
	proj := h.WaitFor(threadID, "the first continuation waits for its checkpoint", func(p domain.ThreadProjection) bool {
		runs := continuations(p)
		return len(runs) == 1 && runs[0].Status == domain.RunStatusWaiting
	})
	first := continuations(proj)[0].ID
	continueAfterBackground(t, h, threadID, session)
	restore()
	if _, err := h.Engine.Dispatch(context.Background(), domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdCheckpointCaptureComplete},
		Checkpoint: domain.Checkpoint{
			ID: domain.NewCheckpointID(), ThreadID: threadID, RunID: &first,
			Status: domain.CheckpointStatusReady, CapturedAt: time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("finish the checkpoint: %v", err)
	}

	h.WaitFor(threadID, "the second report runs in its own continuation", func(p domain.ThreadProjection) bool {
		runs := continuations(p)
		return len(runs) == 2 && runs[1].Status == domain.RunStatusCompleted
	})
}

func TestScenario7_ContinuationsLeaveTheQueueAsItWas(t *testing.T) {
	t.Parallel()
	t.Run("a held queue stays held", func(t *testing.T) {
		h := NewScenarioHarness(t, WithDisableCheckpoints(true))
		threadID := h.CreateThread("Held").Thread.ID
		h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{TextDeltas: []string{"report"}})
		first := startTurn(h, threadID, "work")
		waiting := *h.Send(threadID, "next please", queued).RunID
		if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
			BaseCommand: domain.BaseCommand{ThreadID: threadID}, RunID: first,
		}); err != nil {
			t.Fatalf("InterruptTurn: %v", err)
		}
		h.WaitForRun(threadID, first)
		proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
		check.NoError(t, err, "GetThreadProjection")

		continueAfterBackground(t, h, threadID, sessionOf(t, proj, first))
		proj = h.WaitFor(threadID, "the continuation finishes", func(p domain.ThreadProjection) bool {
			runs := continuations(p)
			return len(runs) == 1 && runs[0].Status == domain.RunStatusCompleted
		})
		if run := runByID(proj, waiting); run.Status != domain.RunStatusQueued || !run.QueueHeld {
			t.Fatalf("a continuation must not release the held queue, run is %s held=%v", run.Status, run.QueueHeld)
		}
	})

	t.Run("a failed continuation does not hold the queue", func(t *testing.T) {
		h := NewScenarioHarness(t, WithDisableCheckpoints(true))
		threadID := h.CreateThread("Failing").Thread.ID
		h.Mock.EnqueueScript(
			mock.TurnScript{},
			mock.TurnScript{WaitForSteer: true, FailWith: &domain.ProviderFailure{Message: "could not read the results"}},
			mock.TurnScript{TextDeltas: []string{"ran"}},
		)
		_, session := completedRun(t, h, threadID, "work")
		continueAfterBackground(t, h, threadID, session)
		proj := h.WaitFor(threadID, "the continuation is running", func(p domain.ThreadProjection) bool {
			runs := continuations(p)
			return len(runs) == 1 && runs[0].Status == domain.RunStatusRunning && activeAttempt(p, runs[0].ID).ProviderThreadID != ""
		})
		waiting := *h.Send(threadID, "next please", queued).RunID
		h.Send(threadID, "go on", steer)
		if run := h.WaitForRun(threadID, continuations(proj)[0].ID); run.Status != domain.RunStatusFailed {
			t.Fatalf("continuation ended %s", run.Status)
		}
		if run := h.WaitForRun(threadID, waiting); run.Status != domain.RunStatusCompleted {
			t.Fatalf("the queued message should still run, ended %s", run.Status)
		}
	})
}

func TestScenario7_AContinuationFollowsTheFinishingTurnAheadOfTheQueue(t *testing.T) {
	t.Parallel()
	for name, interrupted := range map[string]bool{"queued messages run after it": false, "an interrupt holds the messages but not the report": true} {
		t.Run(name, func(t *testing.T) {
			h := NewScenarioHarness(t)
			restore := loseEffects(t, h, domain.EffectCheckpointCapture)
			threadID := h.CreateThread("Finishing").Thread.ID
			first := *h.Send(threadID, "work").RunID
			proj := h.WaitFor(threadID, "the turn waits for its checkpoint", func(p domain.ThreadProjection) bool {
				return runByID(p, first).Status == domain.RunStatusWaiting
			})
			restore()
			next := *h.Send(threadID, "next please", queued).RunID
			continueAfterBackground(t, h, threadID, sessionOf(t, proj, first))
			if interrupted {
				if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
					BaseCommand: domain.BaseCommand{ThreadID: threadID}, RunID: first,
				}); err != nil {
					t.Fatalf("InterruptTurn: %v", err)
				}
			}
			if _, err := h.Engine.Dispatch(context.Background(), domain.CheckpointCaptureCompleteCommand{
				BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdCheckpointCaptureComplete},
				Checkpoint: domain.Checkpoint{
					ID: domain.NewCheckpointID(), ThreadID: threadID, RunID: &first,
					Status: domain.CheckpointStatusError, CapturedAt: time.Now().UTC(),
				},
			}); err != nil {
				t.Fatalf("finish the checkpoint: %v", err)
			}

			proj = h.WaitFor(threadID, "the continuation finishes", func(p domain.ThreadProjection) bool {
				runs := continuations(p)
				return len(runs) == 1 && runs[0].Status == domain.RunStatusCompleted
			})
			if interrupted {
				if run := runByID(proj, next); run.Status != domain.RunStatusQueued || !run.QueueHeld {
					t.Fatalf("the interrupt should hold the queued message, run is %s held=%v", run.Status, run.QueueHeld)
				}
				return
			}
			h.WaitForRun(threadID, next)
			if texts := startedTexts(h.Mock); !slices.Equal(texts, []string{"work", "", "next please"}) {
				t.Fatalf("the report belongs to the turn that finished, so it runs first: %q", texts)
			}
		})
	}
}

func TestScenario7_AContinuationDoesNotReleaseAnInterruptedThread(t *testing.T) {
	t.Parallel()
	for name, whileRunning := range map[string]bool{"while it runs": true, "after it finishes": false} {
		t.Run(name, func(t *testing.T) {
			h := NewScenarioHarness(t, WithDisableCheckpoints(true))
			threadID := h.CreateThread("Interrupted").Thread.ID
			h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{WaitForSteer: true})
			first := startTurn(h, threadID, "work")
			if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
				BaseCommand: domain.BaseCommand{ThreadID: threadID}, RunID: first,
			}); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
			h.WaitForRun(threadID, first)
			proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
			check.NoError(t, err, "GetThreadProjection")
			continueAfterBackground(t, h, threadID, sessionOf(t, proj, first))
			proj = h.WaitFor(threadID, "the continuation is running", func(p domain.ThreadProjection) bool {
				runs := continuations(p)
				return len(runs) == 1 && runs[0].Status == domain.RunStatusRunning && activeAttempt(p, runs[0].ID).ProviderThreadID != ""
			})
			if !whileRunning {
				h.Send(threadID, "go on", steer)
				h.WaitForRun(threadID, continuations(proj)[0].ID)
			}

			report := *h.Send(threadID, "a delegated task finished", queued, func(c *domain.MessageDispatchCommand) {
				c.CreatedBy = domain.ActorAgent
			}).RunID
			proj, _, err = h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
			if run := runByID(proj, report); err != nil || run.Status != domain.RunStatusQueued || !run.QueueHeld {
				t.Fatalf("only the user resumes an interrupted thread, run is %s held=%v (err=%v)", run.Status, run.QueueHeld, err)
			}
		})
	}
}

func TestScenario8_AContinuationWaitingForItsTurnEndsWithItsSession(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *ScenarioHarness, domain.ThreadID, domain.ProviderSessionID){
		"stopping the thread": func(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID, _ domain.ProviderSessionID) {
			if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadStopCommand{
				BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadStop},
			}); err != nil {
				t.Fatalf("StopThread: %v", err)
			}
		},
		"the session exiting": func(t *testing.T, h *ScenarioHarness, threadID domain.ThreadID, session domain.ProviderSessionID) {
			if err := h.Engine.Runtime.IngestProviderEvent(context.Background(), provider.ProviderEvent{
				Type: provider.EventSessionExited, ThreadID: threadID, ProviderSessionID: session,
			}); err != nil {
				t.Fatalf("ingest the exit: %v", err)
			}
		},
		"a crash": func(t *testing.T, h *ScenarioHarness, _ domain.ThreadID, _ domain.ProviderSessionID) {
			heal := rejectEvents(t, h, "crash", "1 = 1")
			h.Close()
			heal()
			h.Restart()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewScenarioHarness(t)
			loseEffects(t, h, domain.EffectCheckpointCapture)
			threadID := h.CreateThread("Waiting").Thread.ID
			first := *h.Send(threadID, "work").RunID
			proj := h.WaitFor(threadID, "the turn waits for its checkpoint", func(p domain.ThreadProjection) bool {
				return runByID(p, first).Status == domain.RunStatusWaiting
			})
			session := sessionOf(t, proj, first)
			continueAfterBackground(t, h, threadID, session)
			continueAfterBackground(t, h, threadID, session)
			proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
			if runs := continuations(proj); err != nil || len(runs) != 1 || runs[0].Status != domain.RunStatusQueued {
				t.Fatalf("expected one queued continuation, got %+v (err=%v)", runs, err)
			}

			end(t, h, threadID, session)
			proj, _, err = h.Engine.Threads.GetThreadProjection(context.Background(), threadID)
			if runs := continuations(proj); err != nil || runs[0].Status != domain.RunStatusCancelled {
				t.Fatalf("expected the continuation to be cancelled, got %+v (err=%v)", runs, err)
			}
		})
	}
}

func TestScenario4_TighteningPermissionsReachesBackgroundSubagents(t *testing.T) {
	t.Parallel()
	adapter := mock.New(mock.WithInstanceID("live"), mock.WithLivePermissions(nil))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	adapter.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	threadID := h.CreateThread("native subagents", onInstance(adapter), withFullAccess).Thread.ID
	runID := startTurn(h, threadID, "explore the code")
	n := nativeSubagentRun{h: h, threadID: threadID, runID: runID, attempt: activeAttempt(waitForRunningRun(h, threadID, runID), runID)}
	n.start("explore")
	n.finishTurn()

	setRuntimeMode(h, threadID, domain.RuntimeModeApprovalRequired)
	h.WaitFor(threadID, "the subagent is held to the tighter permissions", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.TurnItems, func(item domain.TurnItem) bool {
			return item.Type == domain.TurnItemSystemNotice && strings.Contains(item.Text, "background subagents")
		})
	})
	applied := adapter.AppliedPolicies()
	if len(applied) != 1 || applied[0].RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("expected the live session to receive the stricter mode, got %+v", applied)
	}
}

func TestScenario3_ArchivingAThreadClosesItsProviderSession(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	threadID := h.CreateThread("Done").Thread.ID
	_, session := completedRun(t, h, threadID, "work")
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadArchiveCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID},
	}); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}
	h.WaitFor(threadID, "the session is detached", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.ProviderSessions, func(ps domain.ProviderSession) bool {
			return ps.ID == session && ps.Status == domain.ProviderSessionStopped
		})
	})
}

func TestScenario4_AContinuationRunsUnderTheCurrentPermissions(t *testing.T) {
	t.Parallel()
	continueAfterTightening := func(t *testing.T, adapter *mock.Adapter) domain.Run {
		t.Helper()
		h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
		threadID := h.CreateThread("Background", onInstance(adapter), withFullAccess).Thread.ID
		_, session := completedRun(t, h, threadID, "watch the build")
		setRuntimeMode(h, threadID, domain.RuntimeModeApprovalRequired)
		continueAfterBackground(t, h, threadID, session)
		proj := h.WaitFor(threadID, "the continuation ends", func(p domain.ThreadProjection) bool {
			runs := continuations(p)
			return len(runs) == 1 && domain.IsRunTerminal(runs[0].Status)
		})
		return continuations(proj)[0]
	}

	t.Run("a live session is tightened first", func(t *testing.T) {
		adapter := mock.New(mock.WithInstanceID("live"), mock.WithLivePermissions(nil))
		if run := continueAfterTightening(t, adapter); run.Status != domain.RunStatusCompleted {
			t.Fatalf("continuation ended %s", run.Status)
		}
		applied := adapter.AppliedPolicies()
		if len(applied) != 1 || applied[0].RuntimeMode != domain.RuntimeModeApprovalRequired {
			t.Fatalf("expected the stricter mode before continuing, got %+v", applied)
		}
	})

	t.Run("a session that cannot be tightened is not continued", func(t *testing.T) {
		adapter := mock.New(mock.WithInstanceID("fixed"))
		if run := continueAfterTightening(t, adapter); run.Status != domain.RunStatusFailed {
			t.Fatalf("continuation ended %s under looser permissions", run.Status)
		}
		if starts := adapter.StartCalls(); len(starts) != 1 {
			t.Fatalf("the provider must not be resumed, got %d turn starts", len(starts))
		}
	})
}

func TestScenario4_MidTurnModelChangeDefersDetachUntilNextTurn(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Sessions.SupportsModelSwitchInSession = false
	adapter := mock.New(mock.WithInstanceID("no-live-model"), mock.WithCapabilities(caps))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))

	adapter.EnqueueScript(
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"turn 1 ok"}},
		mock.TurnScript{TextDeltas: []string{"turn 2 ok"}},
	)
	threadID := h.CreateThread("Mid-turn model change", onInstance(adapter)).Thread.ID
	run1 := startTurn(h, threadID, "first turn")

	ctx := context.Background()
	cmdID := domain.NewCommandID()
	nextModel := domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-2"}
	if _, err := h.Engine.Dispatch(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand:    domain.BaseCommand{CommandID: cmdID, ThreadID: threadID, Type: domain.CmdThreadModelSelectionSet},
		ModelSelection: nextModel,
	}); err != nil {
		t.Fatalf("Dispatch(ModelSelection): %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		effects, err := h.Store.Outbox().ListByCommandID(ctx, cmdID)
		check.NoError(t, err, "ListByCommandID")
		if len(effects) > 0 && effects[0].Status == domain.OutboxStatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for apply-model-selection effect to settle: %+v", effects)
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.Send(threadID, "finish turn 1", steer)
	if finished := h.WaitForRun(threadID, run1); finished.Status != domain.RunStatusCompleted {
		t.Fatalf("mid-turn model change should not kill active turn, ended %s", finished.Status)
	}

	run2, session2 := completedRun(t, h, threadID, "second turn")
	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, threadID)
	check.NoError(t, err, "GetThreadProjection")
	session1 := sessionOf(t, proj, run1)
	if session2 == session1 {
		t.Fatalf("expected next turn to open a new session for the new model, reused %s", session1)
	}
	if runByID(proj, run2).Status != domain.RunStatusCompleted {
		t.Fatalf("run 2 did not complete: %+v", runByID(proj, run2))
	}
	starts := adapter.StartCalls()
	if len(starts) != 2 || starts[1].ModelSelection.Model != "mock-model-2" {
		t.Fatalf("expected second turn to run with mock-model-2, got %+v", starts)
	}
}

func TestScenario4_UpdateRuntimePolicyRecordsExactReceiptType(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	threadID := h.CreateThread("Receipt types").Thread.ID
	ctx := context.Background()

	r1, err := h.Engine.Dispatch(ctx, domain.ThreadInteractionModeSetCommand{
		BaseCommand:     domain.BaseCommand{ThreadID: threadID},
		InteractionMode: domain.InteractionModePlan,
	})
	check.NoError(t, err, "Dispatch(interaction)")
	if r1.CommandType != domain.CmdThreadInteractionModeSet {
		t.Fatalf("receipt CommandType = %s, want %s", r1.CommandType, domain.CmdThreadInteractionModeSet)
	}

	sel := domain.ModelSelection{InstanceID: h.Mock.InstanceID(), Model: "mock-model-2"}
	r2, err := h.Engine.Dispatch(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: threadID},
		ModelSelection: sel,
	})
	check.NoError(t, err, "Dispatch(model)")
	if r2.CommandType != domain.CmdThreadModelSelectionSet {
		t.Fatalf("receipt CommandType = %s, want %s", r2.CommandType, domain.CmdThreadModelSelectionSet)
	}
}

func TestSettleScriptsRunInThreadFolderAndRecordResults(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	pwdFile := filepath.Join(h.TempDir, "settle-pwd")
	project := h.Project
	project.Scripts = []domain.ProjectScript{
		{Name: "setup only", Command: "exit 99", Setup: true},
		{Name: "cleanup", Command: fmt.Sprintf("printf cleanup-ok; pwd > %q", pwdFile), Settle: true},
		{Name: "broken cleanup", Command: "printf broken-output; exit 7", Settle: true},
		{Name: "ordinary", Command: "exit 99"},
	}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	thread := h.CreateThread("Settle scripts", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	tid := thread.Thread.ID
	if _, err := h.Engine.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true}); err != nil {
		t.Fatalf("SetThreadSettled: %v", err)
	}

	proj := h.WaitFor(tid, "settle script results", func(p domain.ThreadProjection) bool {
		count := 0
		for _, item := range p.TurnItems {
			if item.Type == domain.TurnItemCommandExecution && (item.Command == project.Scripts[1].Command || item.Command == project.Scripts[2].Command) {
				count++
			}
		}
		return count == 2
	})

	byCommand := make(map[string]domain.TurnItem)
	for _, item := range proj.TurnItems {
		byCommand[item.Command] = item
	}
	cleanup := byCommand[project.Scripts[1].Command]
	if cleanup.Status != domain.TurnItemStatusCompleted || cleanup.Output != "cleanup-ok" || cleanup.ExitCode == nil || *cleanup.ExitCode != 0 {
		t.Fatalf("unexpected successful settle script result: %+v", cleanup)
	}
	broken := byCommand[project.Scripts[2].Command]
	if broken.Status != domain.TurnItemStatusFailed || broken.Output != "broken-output" || broken.ExitCode == nil || *broken.ExitCode != 7 {
		t.Fatalf("unexpected failing settle script result: %+v", broken)
	}
	if _, ok := byCommand[project.Scripts[0].Command]; ok {
		t.Fatalf("setup-only script ran at settle time")
	}
	if _, ok := byCommand[project.Scripts[3].Command]; ok {
		t.Fatalf("script without settle=true ran at settle time")
	}

	pwd, err := os.ReadFile(pwdFile)
	check.NoError(t, err, "read settle script pwd")
	if got := strings.TrimSpace(string(pwd)); got != thread.Thread.WorktreePath {
		t.Fatalf("settle script ran in %q, want thread worktree %q", got, thread.Thread.WorktreePath)
	}
}

func TestSettleScriptRunsWhenRunCompletionSettlesThread(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	command := "printf auto-settle"
	project := h.Project
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: command, Settle: true}}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	thread := h.CreateThread("Pending settle", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	tid := thread.Thread.ID
	if _, err := h.Engine.Threads.SetThreadPendingSettle(ctx, tid, true); err != nil {
		t.Fatalf("SetThreadPendingSettle: %v", err)
	}
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	res := h.Send(tid, "finish and settle")
	h.WaitForRun(tid, *res.RunID)

	proj := h.WaitFor(tid, "automatic settle script result", func(p domain.ThreadProjection) bool {
		if p.Thread.SettledAt == nil || p.Thread.PendingSettle {
			return false
		}
		for _, item := range p.TurnItems {
			if item.Type == domain.TurnItemCommandExecution && item.Command == command && item.Status == domain.TurnItemStatusCompleted {
				return true
			}
		}
		return false
	})
	for _, item := range proj.TurnItems {
		if item.Command == command && item.Output != "auto-settle" {
			t.Fatalf("unexpected automatic settle script output: %+v", item)
		}
	}
}

func TestSettleScriptDoesNotReplayAfterStartOnRestart(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	countFile := filepath.Join(h.TempDir, "settle-count")
	secondFile := filepath.Join(h.TempDir, "settle-second")
	firstCmd := fmt.Sprintf(`count=$(cat %q 2>/dev/null || printf 0); count=$((count + 1)); printf %%s "$count" > %q; while :; do sleep 1; done`, countFile, countFile)
	secondCmd := fmt.Sprintf(`printf done > %q`, secondFile)
	project := h.Project
	project.Scripts = []domain.ProjectScript{
		{Name: "already started cleanup", Command: firstCmd, Settle: true},
		{Name: "remaining cleanup", Command: secondCmd, Settle: true},
	}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	thread := h.CreateThread("Restart settle script", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	tid := thread.Thread.ID
	if _, err := h.Engine.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true}); err != nil {
		t.Fatalf("SetThreadSettled: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(countFile)
		if err == nil && string(data) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("settle script did not start before restart")
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.Restart()
	h.WaitFor(tid, "remaining settle script result", func(p domain.ThreadProjection) bool {
		for _, item := range p.TurnItems {
			if item.Type == domain.TurnItemCommandExecution && item.Command == secondCmd && item.Status == domain.TurnItemStatusCompleted {
				return true
			}
		}
		return false
	})
	if data, err := os.ReadFile(countFile); err != nil || string(data) != "1" {
		t.Fatalf("already-started settle script replayed on restart: count=%q err=%v, want 1", string(data), err)
	}
	if data, err := os.ReadFile(secondFile); err != nil || string(data) != "done" {
		t.Fatalf("unstarted second settle script did not run after restart: data=%q err=%v", string(data), err)
	}
}

func TestScenario6_ForkFromBaselineCheckpointStartsWithEmptyHandoff(t *testing.T) {
	t.Parallel()
	otherAdapter := mock.New(mock.WithInstanceID("other-provider"), mock.WithDriver(domain.DriverCodex))
	h := NewScenarioHarness(t, WithAdapters(otherAdapter))

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"secret-turn-1-answer"}})
	src := h.CreateThread("Baseline fork source")
	r1 := h.Send(src.Thread.ID, "secret-turn-1-prompt")
	h.WaitForRun(src.Thread.ID, *r1.RunID)

	ctx := context.Background()
	proj, ok, err := h.Engine.Threads.GetThreadProjection(ctx, src.Thread.ID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
	}
	var baselineCP domain.CheckpointID
	for _, cp := range proj.Checkpoints {
		if cp.OrdinalWithinScope == 0 {
			baselineCP = cp.ID
			break
		}
	}
	if baselineCP == "" {
		t.Fatalf("expected baseline checkpoint ordinal 0, got %+v", proj.Checkpoints)
	}

	otherSel := domain.ModelSelection{InstanceID: otherAdapter.InstanceID(), Model: "mock-model-1"}
	forked, err := h.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: src.Thread.ID, Type: domain.CmdThreadFork},
		SourceThreadID: src.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "checkpoint", CheckpointID: baselineCP},
		ModelSelection: &otherSel,
	})
	check.NoError(t, err, "ForkThread from baseline checkpoint")
	for _, hnd := range forked.Projection.ContextHandoffs {
		if strings.Contains(hnd.SummaryText, "secret-turn-1") {
			t.Fatalf("baseline checkpoint fork leaked later turn history into summary: %q", hnd.SummaryText)
		}
		if hnd.History != nil && len(hnd.History.Messages) > 0 {
			t.Fatalf("baseline checkpoint fork leaked history messages: %+v", hnd.History.Messages)
		}
	}
}

func TestPendingSettleWaitsForNativeSubagents(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()
	marker := filepath.Join(h.TempDir, "settle-script-ran")
	project := h.Project
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: fmt.Sprintf("touch %q", marker), Settle: true}}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"done"}})
	threadID := h.CreateThread("native subagents", onInstance(h.Mock), func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	}).Thread.ID
	runID := startTurn(h, threadID, "explore the code")
	n := nativeSubagentRun{h: h, threadID: threadID, runID: runID, attempt: activeAttempt(waitForRunningRun(h, threadID, runID), runID)}
	if _, err := h.Engine.Threads.SetThreadPendingSettle(ctx, threadID, true); err != nil {
		t.Fatalf("SetThreadPendingSettle: %v", err)
	}
	sub := n.start("explore")
	n.finishTurn()
	if n.projection().Thread.SettledAt != nil {
		t.Fatal("settled the thread while a native subagent was running")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("settle scripts ran while a native subagent was still working in the worktree: %v", err)
	}

	ended := sub
	ended.Status = domain.SubagentStatusCompleted
	n.report(ended)
	waitForSettledEffects(t, h, threadID)
	if _, err := os.Stat(marker); err != nil || n.projection().Thread.SettledAt == nil {
		t.Fatalf("expected settlement and cleanup after the last subagent finished: %v", err)
	}
}

func launchInNewWorktree(h *ScenarioHarness, title, base string) domain.ThreadProjection {
	h.T.Helper()
	return h.CreateThread(title, func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.BaseBranch = base
		in.RunSetupScripts = true
		in.InitialMessage = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start working"}
	})
}

func saveScripts(t *testing.T, h *ScenarioHarness, scripts ...domain.ProjectScript) {
	t.Helper()
	project := h.Project
	project.Scripts = scripts
	check.NoError(t, h.Store.Projects().Upsert(context.Background(), project), "save project scripts")
}

func retryPreparation(h *ScenarioHarness, threadID domain.ThreadID) error {
	_, err := h.Engine.Dispatch(context.Background(), domain.PreparedRunRetryCommand{
		BaseCommand: domain.NewBaseCommand(threadID, domain.CmdPreparedRunRetry),
	})
	return err
}

func runFailure(proj domain.ThreadProjection, runID domain.RunID) string {
	for _, item := range slices.Backward(proj.TurnItems) {
		if item.Type == domain.TurnItemError && item.RunID != nil && *item.RunID == runID && item.Failure != nil {
			return item.Failure.Message
		}
	}
	return ""
}

func TestWorktreeLaunchRunsSetupScriptsBeforeTheFirstTurn(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	setup := "pwd > setup-ran"
	saveScripts(t, h,
		domain.ProjectScript{Name: "install", Command: setup, Setup: true},
		domain.ProjectScript{Name: "ordinary", Command: "exit 9"},
	)

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	launched := launchInNewWorktree(h, "Prepared launch", "main")
	run := launched.Runs[0]
	if run.Status != domain.RunStatusPreparing || run.WorkspacePreparation == nil || run.WorkspacePreparation.Phase != domain.PreparationPhaseWorktree {
		t.Fatalf("a worktree launch must start by preparing its worktree, got %+v", run)
	}
	if finished := h.WaitForRun(launched.Thread.ID, run.ID); finished.Status != domain.RunStatusCompleted {
		t.Fatalf("prepared run ended %s", finished.Status)
	}

	proj, _, err := h.Store.Projections().Get(context.Background(), launched.Thread.ID)
	check.NoError(t, err)
	worktree := proj.Thread.WorktreePath
	ran, err := os.ReadFile(filepath.Join(worktree, "setup-ran"))
	if err != nil || strings.TrimSpace(string(ran)) != worktree {
		t.Fatalf("setup script did not run inside the new worktree %q: %q, %v", worktree, ran, err)
	}
	if len(proj.ProviderSessions) != 1 || proj.ProviderSessions[0].Cwd != worktree {
		t.Fatalf("provider session did not open in the new worktree %q: %+v", worktree, proj.ProviderSessions)
	}
	order := map[string]int{}
	for _, item := range proj.TurnItems {
		switch {
		case item.Title == "Create worktree" && item.Status == domain.TurnItemStatusCompleted:
			order["worktree"] = item.Ordinal
		case item.Command == setup && item.Status == domain.TurnItemStatusCompleted:
			order["setup"] = item.Ordinal
		case item.Command == "exit 9":
			t.Fatalf("a script without setup=true ran at launch: %+v", item)
		case item.Type == domain.TurnItemAssistantMessage && order["reply"] == 0:
			order["reply"] = item.Ordinal
		}
	}
	if order["worktree"] == 0 || order["setup"] <= order["worktree"] || order["reply"] <= order["setup"] {
		t.Fatalf("expected worktree, then setup, then the first turn, got ordinals %v", order)
	}
}

func TestFailedSetupScriptFailsTheRunUntilRetried(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	saveScripts(t, h, domain.ProjectScript{Name: "install", Command: "test -f ready || { echo dependencies missing; exit 3; }", Setup: true})

	launched := launchInNewWorktree(h, "Broken setup", "main")
	tid, runID := launched.Thread.ID, launched.Runs[0].ID
	failed := h.WaitForRun(tid, runID)
	proj := h.WaitFor(tid, "setup failure", func(p domain.ThreadProjection) bool { return runFailure(p, runID) != "" })
	if failed.Status != domain.RunStatusFailed || !strings.Contains(runFailure(proj, runID), `setup script "install" exited with status 3: dependencies missing`) {
		t.Fatalf("expected the run to fail with the setup script's exit status, got %s: %q", failed.Status, runFailure(proj, runID))
	}
	if calls := h.Mock.StartCalls(); len(calls) != 0 {
		t.Fatalf("the provider turn started although setup failed: %+v", calls)
	}

	check.NoError(t, os.WriteFile(filepath.Join(proj.Thread.WorktreePath, "ready"), nil, 0o644))
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done after retry"}})
	check.NoError(t, retryPreparation(h, tid), "retry workspace preparation")
	if retried := h.WaitForRun(tid, runID); retried.Status != domain.RunStatusCompleted {
		t.Fatalf("retried run ended %s", retried.Status)
	}
	if calls := h.Mock.StartCalls(); len(calls) != 1 {
		t.Fatalf("expected one provider turn after the retry, got %d", len(calls))
	}
	if err := retryPreparation(h, tid); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("retrying a prepared run that already started must be rejected, got %v", err)
	}
}

func TestFailedWorktreeCreationHoldsMessagesUntilRetried(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))

	launched := launchInNewWorktree(h, "Missing base", "release")
	tid, runID := launched.Thread.ID, launched.Runs[0].ID
	if failed := h.WaitForRun(tid, runID); failed.Status != domain.RunStatusFailed {
		t.Fatalf("expected worktree creation from a missing base to fail the run, got %s", failed.Status)
	}
	if _, err := os.Stat(launched.Thread.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no worktree after a failed creation, stat err=%v", err)
	}

	followUp := h.Send(tid, "and then this")
	proj, _, err := h.Store.Projections().Get(context.Background(), tid)
	check.NoError(t, err)
	if i := slices.IndexFunc(proj.Runs, func(r domain.Run) bool { return r.ID == *followUp.RunID }); i < 0 || proj.Runs[i].Status != domain.RunStatusQueued || !proj.Runs[i].QueueHeld {
		t.Fatalf("a message sent before the worktree exists must be held until it does, got %+v", proj.Runs)
	}

	if out, err := exec.Command("git", "-C", h.RepoDir, "branch", "release", "main").CombinedOutput(); err != nil {
		t.Fatalf("create base branch: %v: %s", err, out)
	}
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"first"}}, mock.TurnScript{TextDeltas: []string{"second"}})
	check.NoError(t, retryPreparation(h, tid), "retry workspace preparation")
	if retried := h.WaitForRun(tid, runID); retried.Status != domain.RunStatusCompleted {
		t.Fatalf("retried run ended %s", retried.Status)
	}
	if next := h.WaitForRun(tid, *followUp.RunID); next.Status != domain.RunStatusCompleted {
		t.Fatalf("held follow-up ended %s", next.Status)
	}
	settled, _, err := h.Store.Projections().Get(context.Background(), tid)
	check.NoError(t, err)
	if len(settled.ProviderSessions) == 0 {
		t.Fatal("expected the turns to record their provider session")
	}
	for _, session := range settled.ProviderSessions {
		if session.Cwd != launched.Thread.WorktreePath {
			t.Fatalf("a turn ran outside the thread's worktree %q: %+v", launched.Thread.WorktreePath, session)
		}
	}
}

func TestSetupInterruptedByTheUserCanBeRetried(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	saveScripts(t, h, domain.ProjectScript{Name: "install", Command: "until [ -f proceed ]; do sleep 0.05; done", Setup: true})

	launched := launchInNewWorktree(h, "Interrupted setup", "main")
	tid, runID := launched.Thread.ID, launched.Runs[0].ID
	h.WaitFor(tid, "setup phase", func(p domain.ThreadProjection) bool {
		prep := runByID(p, runID).WorkspacePreparation
		return prep != nil && prep.Phase == domain.PreparationPhaseSetup
	})
	if _, err := h.Engine.Dispatch(context.Background(), domain.RunInterruptCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRunInterrupt),
		RunID:       runID,
	}); err != nil {
		t.Fatalf("interrupt setup: %v", err)
	}
	if stopped := h.WaitForRun(tid, runID); stopped.Status != domain.RunStatusInterrupted {
		t.Fatalf("interrupted setup ended %s", stopped.Status)
	}

	check.NoError(t, os.WriteFile(filepath.Join(launched.Thread.WorktreePath, "proceed"), nil, 0o644))
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done after retry"}})
	check.NoError(t, retryPreparation(h, tid), "retry workspace preparation")
	if retried := h.WaitForRun(tid, runID); retried.Status != domain.RunStatusCompleted {
		t.Fatalf("retried run ended %s", retried.Status)
	}
}

func TestDeletingAThreadWhoseWorktreeCreationFailedKeepsTheExistingWorktree(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	existing := filepath.Join(t.TempDir(), "mine")
	if out, err := exec.Command("git", "-C", h.RepoDir, "worktree", "add", "-b", "mine", existing, "main").CombinedOutput(); err != nil {
		t.Fatalf("add user worktree: %v: %s", err, out)
	}
	work := filepath.Join(existing, "unsaved.txt")
	check.NoError(t, os.WriteFile(work, []byte("work in progress"), 0o644))

	launched := h.CreateThread("Taken path", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.WorktreePath = existing
		in.BaseBranch = "main"
		in.InitialMessage = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start working"}
	})
	tid := launched.Thread.ID
	if failed := h.WaitForRun(tid, launched.Runs[0].ID); failed.Status != domain.RunStatusFailed {
		t.Fatalf("creating a worktree over an existing one ended %s", failed.Status)
	}
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadDelete),
	}); err != nil {
		t.Fatalf("delete thread: %v", err)
	}
	waitForSettledEffects(t, h, tid)
	if _, err := os.Stat(work); err != nil {
		t.Fatalf("deleting the thread removed a worktree it never created: %v", err)
	}
}

func TestQueuedMessageCannotSteerARunStillPreparingItsWorktree(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	saveScripts(t, h, domain.ProjectScript{Name: "install", Command: "until [ -f proceed ]; do sleep 0.05; done", Setup: true})

	launched := launchInNewWorktree(h, "Steer during setup", "main")
	tid, runID := launched.Thread.ID, launched.Runs[0].ID
	h.WaitFor(tid, "setup phase", func(p domain.ThreadProjection) bool {
		prep := runByID(p, runID).WorkspacePreparation
		return prep != nil && prep.Phase == domain.PreparationPhaseSetup
	})
	followUp := h.Send(tid, "and then this", steer)
	promote := domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunPromoteToSteer),
		QueuedRunID: *followUp.RunID,
		TargetRunID: runID,
	}
	if _, err := h.Engine.Dispatch(context.Background(), promote); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("steering a run that is still running setup scripts = %v, want rejection", err)
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"first"}}, mock.TurnScript{TextDeltas: []string{"second"}})
	check.NoError(t, os.WriteFile(filepath.Join(launched.Thread.WorktreePath, "proceed"), nil, 0o644))
	if next := h.WaitForRun(tid, *followUp.RunID); next.Status != domain.RunStatusCompleted {
		t.Fatalf("queued follow-up ended %s", next.Status)
	}
	if got, want := startedTexts(h.Mock), []string{"start working", "and then this"}; !slices.Equal(got, want) {
		t.Fatalf("started turns = %q, want %q", got, want)
	}
}

func TestScenario8_RecoveryReleasesWaitsOnDeadProviderCommands(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Background work").Thread.ID
	if _, err := h.Engine.Runs.SetBackgroundWait(t.Context(), tid, []string{"old-command"}, true); err != nil {
		t.Fatal(err)
	}
	h.Restart()
	proj, found, err := h.Engine.Threads.GetThreadProjection(t.Context(), tid)
	if err != nil || !found || domain.BuildThreadShell(proj).ActiveBackgroundWaitCount != 0 {
		t.Fatalf("a dead command is still awaited: %v, %v", proj.Thread.BackgroundWaits, err)
	}
}

type disconnectOnCloseProvider struct {
	*mock.Adapter
	disconnect context.CancelFunc
}

type disconnectOnCloseSession struct {
	provider.SessionHandle
	disconnect context.CancelFunc
}

func (a disconnectOnCloseProvider) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	handle, err := a.Adapter.OpenSession(ctx, input)
	if err != nil {
		return nil, err
	}
	return disconnectOnCloseSession{handle, a.disconnect}, nil
}

func (s disconnectOnCloseSession) Close(ctx context.Context) error {
	s.disconnect()
	return s.SessionHandle.Close(ctx)
}

func TestWorktreeContinuationSurvivesTheCallingProviderDisconnecting(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	adapter := disconnectOnCloseProvider{mock.New(mock.WithInstanceID("handoff")), cancel}
	h := NewScenarioHarness(t, WithAdapters(adapter))
	thread := h.CreateThread("Handoff", func(in *orchestrator.CreateThreadInput) { in.ModelSelection.InstanceID = adapter.InstanceID() }).Thread.ID
	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{TextDeltas: []string{"continued"}})
	first := startTurn(h, thread, "begin")
	result, err := h.Engine.Workspaces.HandoffThreadToWorktree(ctx, orchestrator.WorktreeHandoffInput{
		ThreadID: thread, Branch: "isolated", ContinuationPrompt: "finish in the new checkout",
	})
	if err != nil || result.Continuation != "scheduled" {
		t.Fatalf("handoff lost the continuation: %+v, %v", result, err)
	}
	if ended := h.WaitForRun(thread, first); ended.Status != domain.RunStatusInterrupted {
		t.Fatalf("original turn %s", ended.Status)
	}
	h.WaitFor(thread, "continuation", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	starts := adapter.StartCalls()
	if ctx.Err() == nil || len(starts) != 2 || starts[1].RuntimePolicy.Cwd != result.WorktreePath || starts[1].Message.Text != "finish in the new checkout" {
		t.Fatalf("continuation was not delivered in the new checkout after disconnect, got %d turns", len(starts))
	}
}

func TestPendingSettleAppliesWithAutomaticCheckpointsEnabled(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	marker := filepath.Join(h.TempDir, "settled-with-cp")
	project := h.Project
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: fmt.Sprintf("printf ok > %q", marker), Settle: true}}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	thread := h.CreateThread("Pending settle with checkpoints", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	tid := thread.Thread.ID
	if _, err := h.Engine.Threads.SetThreadPendingSettle(ctx, tid, true); err != nil {
		t.Fatalf("SetThreadPendingSettle: %v", err)
	}
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	res := h.Send(tid, "finish and settle")
	h.WaitForRun(tid, *res.RunID)

	h.WaitFor(tid, "settled after checkpoint", func(p domain.ThreadProjection) bool {
		if p.Thread.SettledAt == nil || p.Thread.PendingSettle {
			return false
		}
		for _, item := range p.TurnItems {
			if item.Type == domain.TurnItemCommandExecution && item.Status == domain.TurnItemStatusCompleted {
				return true
			}
		}
		return false
	})
	if data, err := os.ReadFile(marker); err != nil || string(data) != "ok" {
		t.Fatalf("settle script did not execute with checkpoints enabled: data=%q err=%v", string(data), err)
	}
}

func TestSettleScriptsDoNotRunAfterThreadReopened(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	marker := filepath.Join(h.TempDir, "should-not-run")
	project := h.Project
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: fmt.Sprintf("printf ran > %q", marker), Settle: true}}
	check.NoError(t, h.Store.Projects().Upsert(ctx, project), "save project scripts")

	thread := h.CreateThread("Reopened before settle script", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	tid := thread.Thread.ID
	h.Close()

	st, err := store.Open(ctx, h.DBPath)
	check.NoError(t, err, "reopen store")
	reg := provider.NewRegistry()
	check.NoError(t, reg.Register(mock.New()), "register mock")
	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{Store: st, Registry: reg, DisableCheckpoints: true})
	check.NoError(t, err, "new engine without worker")
	if _, err := eng.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if _, err := eng.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: false}); err != nil {
		t.Fatalf("unsettle: %v", err)
	}
	check.NoError(t, st.Close(), "close store")

	h.Restart()
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("settle script executed on reopened thread (stat err=%v)", err)
	}
}

func TestCrashRecoveryMarksUndeliveredRuntimeResponseUnconfirmed(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	h.Mock.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "Approve?"},
		TextDeltas: []string{"done"},
	})
	tid := h.CreateThread("Crash after answer commit").Thread.ID
	res := h.Send(tid, "need approval")
	proj := h.WaitFor(tid, "pending approval", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	reqID := proj.RuntimeRequests[0].ID

	crashDB := filepath.Join(t.TempDir(), "crash.db")
	_, err := h.Store.DB().ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(crashDB, "'", "''")))
	check.NoError(t, err, "snapshot db before shutdown")

	st, err := store.Open(ctx, crashDB)
	check.NoError(t, err, "open crash db")
	reg := provider.NewRegistry()
	check.NoError(t, reg.Register(mock.New()), "register mock")
	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{Store: st, Registry: reg, DisableCheckpoints: true})
	check.NoError(t, err, "new engine without worker")
	decision := domain.ApprovalAccept
	if _, err := eng.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
		RequestID:   reqID,
		Decision:    &decision,
	}); err != nil {
		t.Fatalf("respond: %v", err)
	}
	check.NoError(t, st.Close(), "close crash db")

	recoveredStore, err := store.Open(ctx, crashDB)
	check.NoError(t, err, "reopen crash db")
	t.Cleanup(func() { _ = recoveredStore.Close() })
	recoveredReg := provider.NewRegistry()
	check.NoError(t, recoveredReg.Register(mock.New()), "register recovered mock")
	recoveredEng, err := orchestrator.NewEngine(orchestrator.EngineConfig{Store: recoveredStore, Registry: recoveredReg, DisableCheckpoints: true})
	check.NoError(t, err, "new recovered engine")
	_, err = recoveredEng.Start(ctx)
	check.NoError(t, err, "start recovered engine")
	t.Cleanup(func() { _ = recoveredEng.Close(context.Background()) })

	after, ok, err := recoveredEng.Threads.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
	}
	if after.RuntimeRequests[0].Status != domain.RuntimeRequestCancelled {
		t.Fatalf("undelivered runtime request status = %s, want cancelled", after.RuntimeRequests[0].Status)
	}
	if !strings.Contains(after.RuntimeRequests[0].Reason, "Answer delivery not confirmed") {
		t.Fatalf("undelivered runtime request reason = %q, want delivery warning", after.RuntimeRequests[0].Reason)
	}
	var foundFailedItem bool
	for _, item := range after.TurnItems {
		if item.RequestID != nil && *item.RequestID == reqID && item.Status == domain.TurnItemStatusFailed {
			foundFailedItem = true
		}
	}
	if !foundFailedItem {
		t.Fatalf("expected runtime request turn item to be marked failed after undelivered crash recovery (run %s)", *res.RunID)
	}
}

func TestForceStopInterruptsSharedSessionFork(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Sessions.SupportsMultipleProviderThreadsPerSession = true
	adapter := mock.New(mock.WithInstanceID("shared-codex"), mock.WithDriver(domain.DriverCodex), mock.WithCapabilities(caps))
	h := NewScenarioHarness(t, WithAdapters(adapter), WithDisableCheckpoints(true))
	ctx := context.Background()

	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"source done"}})
	src := h.CreateThread("Source", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection.InstanceID = adapter.InstanceID()
	})
	r1 := h.Send(src.Thread.ID, "first turn")
	h.WaitForRun(src.Thread.ID, *r1.RunID)

	forked, err := h.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand("", domain.CmdThreadFork),
		SourceThreadID: src.Thread.ID,
		Title:          "Fork",
	})
	check.NoError(t, err, "ForkThread")

	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	forkRun := startTurn(h, forked.TargetThreadID, "stuck fork turn")
	if _, err := h.Engine.Dispatch(ctx, domain.RunForceStopCommand{
		BaseCommand: domain.NewBaseCommand(forked.TargetThreadID, domain.CmdRunForceStop),
		RunID:       forkRun,
		Reason:      "force stop fork",
	}); err != nil {
		t.Fatalf("RunForceStop: %v", err)
	}
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	forkProj, found, err := h.Engine.Threads.GetThreadProjection(ctx, forked.TargetThreadID)
	if err != nil || !found || len(forkProj.ProviderThreads) == 0 || len(forkProj.ProviderTurns) == 0 {
		t.Fatalf("expected fork provider thread/turn, found=%v err=%v", found, err)
	}
	wantThread := forkProj.ProviderThreads[len(forkProj.ProviderThreads)-1].ID
	wantTurn := forkProj.ProviderTurns[len(forkProj.ProviderTurns)-1].ID
	var matched bool
	for _, call := range adapter.InterruptCalls() {
		if call.ProviderThread.ID == wantThread && call.ProviderTurnID == wantTurn {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("expected force stop on shared-session fork to interrupt thread=%s turn=%s, got calls=%+v", wantThread, wantTurn, adapter.InterruptCalls())
	}
}

func TestRejectedCommandIDPersistsAcrossRetries(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	tid := h.CreateThread("Rejected receipt").Thread.ID
	activeRun := startTurn(h, tid, "first")
	queued := h.Send(tid, "queued second", func(c *domain.MessageDispatchCommand) {
		c.DispatchMode = domain.DispatchMode{Type: domain.DispatchQueueAfterActive}
	})

	cmdID := domain.NewCommandID()
	_, err := h.Engine.Dispatch(ctx, domain.QueuedRunStartCommand{
		BaseCommand: domain.BaseCommand{CommandID: cmdID, ThreadID: tid, Type: domain.CmdQueuedRunStart},
		RunID:       *queued.RunID,
	})
	if !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
		t.Fatalf("initial QueuedRunStart while active = %v, want ErrActiveRunInProgress", err)
	}

	_, err = h.Engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRunInterrupt),
		RunID:       activeRun,
	})
	check.NoError(t, err, "interrupt active")
	h.WaitForRun(tid, activeRun)

	_, retryErr := h.Engine.Dispatch(ctx, domain.QueuedRunStartCommand{
		BaseCommand: domain.BaseCommand{CommandID: cmdID, ThreadID: tid, Type: domain.CmdQueuedRunStart},
		RunID:       *queued.RunID,
	})
	if !errors.Is(retryErr, orchestrator.ErrCommandRejected) {
		t.Fatalf("retry of rejected CommandID = %v, want persisted ErrCommandRejected", retryErr)
	}
}

func TestWorktreeHandoffInvalidatesOldCheckpoints(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 1"}})
	tid := h.CreateThread("Main checkout thread").Thread.ID
	r1 := h.Send(tid, "first")
	h.WaitForRun(tid, *r1.RunID)
	before := h.WaitFor(tid, "checkpoints before handoff", func(p domain.ThreadProjection) bool {
		return len(p.Checkpoints) >= 2
	})

	_, err := h.Engine.Workspaces.HandoffThreadToWorktree(ctx, orchestrator.WorktreeHandoffInput{
		ThreadID: tid, Branch: "handoff-branch",
	})
	check.NoError(t, err, "HandoffThreadToWorktree")
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(tid, domain.CmdCheckpointRollback),
		CheckpointID: before.Checkpoints[0].ID,
		RestoreFiles: true,
	}); !errors.Is(err, orchestrator.ErrRollbackNotAllowed) {
		t.Fatalf("rollback to pre-handoff checkpoint = %v, want ErrRollbackNotAllowed", err)
	}
}

func TestDeleteThreadDoesNotRemoveWorktreeUsedAsAnotherProjectRoot(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	ctx := context.Background()

	thread := h.CreateThread("Owned worktree", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
	})
	wtPath := thread.Thread.WorktreePath
	if wtPath == "" {
		t.Fatal("expected owned worktree path")
	}
	secondProject, err := h.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "Registered Worktree Project",
		WorkspaceRoot: wtPath,
	})
	check.NoError(t, err, "AddProject on worktree path")
	_ = secondProject

	if _, err := h.Engine.Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadDelete),
	}); err != nil {
		t.Fatalf("delete thread: %v", err)
	}
	check.NoError(t, h.Engine.WaitIdle(ctx), "WaitIdle")
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("worktree registered as another project was deleted: %v", err)
	}
}

func TestSingleWorkerRollbackDoesNotDeadlockWithConcurrentTurnStart(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithEngineConfig(func(cfg *orchestrator.EngineConfig) {
		cfg.WorkerCount = 1
	}))
	ctx := context.Background()

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 1"}})
	t1 := h.CreateThread("Rollback thread")
	r1 := h.Send(t1.Thread.ID, "first")
	h.WaitForRun(t1.Thread.ID, *r1.RunID)
	proj := h.WaitFor(t1.Thread.ID, "checkpoints ready", func(p domain.ThreadProjection) bool {
		return len(p.Checkpoints) >= 2
	})
	cp0 := proj.Checkpoints[0]

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"concurrent turn"}})
	t2 := h.CreateThread("Concurrent overlapping thread")
	if _, err := h.Engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(t1.Thread.ID, domain.CmdCheckpointRollback),
		ScopeID:      cp0.ScopeID,
		CheckpointID: cp0.ID,
		RestoreFiles: true,
	}, orchestrator.WithForceRollback(true)); err != nil {
		t.Fatalf("RollbackToCheckpoint: %v", err)
	}
	r2 := h.Send(t2.Thread.ID, "second thread turn")
	h.WaitForRun(t2.Thread.ID, *r2.RunID)
	check.NoError(t, h.Engine.WaitIdle(ctx), "single-worker rollback and overlapping turn must complete without deadlock")
}

func TestScenario6_ClearKeepsOldHistoryOutOfProviderSwitches(t *testing.T) {
	t.Parallel()
	other := mock.New(mock.WithInstanceID("other"), mock.WithDriver(domain.DriverACP))
	h := NewScenarioHarness(t, WithAdapters(other), WithDisableCheckpoints(true))
	parent := h.CreateThread("Parent").Thread.ID
	h.WaitForRun(parent, *h.Send(parent, "inherited question").RunID)
	id := forkLatest(h, parent)
	h.WaitForRun(id, *h.Send(id, "before clear").RunID)
	switchTo(h, id, other)
	h.WaitForRun(id, *h.Send(id, "new scope", func(c *domain.MessageDispatchCommand) { c.FreshContext = true }).RunID)
	switchTo(h, id, h.Mock)
	h.WaitForRun(id, *h.Send(id, "scheduled report", func(c *domain.MessageDispatchCommand) {
		c.FreshContext = true
		c.ScheduledTaskID = domain.NewScheduledTaskID()
	}).RunID)
	h.WaitForRun(id, *h.Send(id, "continue").RunID)
	starts := h.Mock.StartCalls()
	last := starts[len(starts)-1]
	if text := contextOf(last); strings.Contains(text, "inherited question") || strings.Contains(text, "before clear") || strings.Contains(text, "scheduled report") || !strings.Contains(text, "new scope") || nativeID(last) == nativeID(starts[1]) {
		t.Fatalf("switch after clear got conversation %s and context %s", nativeID(last), text)
	}
}

func TestScenario4_AsyncAnswersSteerOrStartOneFollowUp(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Questions").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	run := *h.Send(tid, "review").RunID
	waitForRunningRun(h, tid, run)
	ask := func(run domain.RunID, question string) domain.RuntimeRequestID {
		t.Helper()
		id := domain.NewRuntimeRequestID()
		err := h.Engine.Runtime.IngestProviderEvent(t.Context(), provider.ProviderEvent{
			Type: provider.EventRuntimeRequestUpdate, ThreadID: tid, RunID: &run,
			RuntimeRequest: &domain.RuntimeRequest{
				ID: id, ThreadID: tid, RunID: &run, NodeID: domain.NewNodeID(),
				Kind: domain.RequestKindUserInput, Status: domain.RuntimeRequestPending,
				ResponseCapability: domain.RuntimeRequestResponseCapability{Type: "message"},
				Questions:          []domain.UserInputQuestion{{ID: "0", Question: question}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	respond := func(id domain.RuntimeRequestID, value string) {
		t.Helper()
		cmd := domain.RuntimeRequestRespondCommand{BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond), RequestID: id, Answers: domain.UserInputAnswers{"0": []string{value}}}
		if value == "" {
			cmd.Decision = new(domain.ApprovalCancel)
			cmd.Answers = nil
		}
		for range 2 {
			if _, err := h.Engine.Dispatch(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
		}
	}
	first, second, third := ask(run, "Format?"), ask(run, "Style?"), ask(run, "Notes?")
	respond(first, "JSON")
	h.WaitForRun(tid, run)
	respond(third, "")
	respond(second, "Compact")
	h.WaitFor(tid, "follow-up", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	if calls := h.Mock.SteerCalls(); len(calls) != 1 || !strings.Contains(calls[0].Message.Text, "JSON") {
		t.Fatalf("steers = %+v", calls)
	}
	if calls := h.Mock.StartCalls(); len(calls) != 2 || !strings.Contains(calls[1].Message.Text, "Compact") || !strings.Contains(calls[1].Message.Text, "Style?") {
		t.Fatalf("turns = %+v", calls)
	}

	h.Mock.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	isolated := *h.Send(tid, "report", func(c *domain.MessageDispatchCommand) {
		c.ScheduledTaskID = domain.NewScheduledTaskID()
		c.FreshContext = true
	}).RunID
	waitForRunningRun(h, tid, isolated)
	pending := ask(isolated, "Report details?")
	respond(ask(isolated, "Report format?"), "JSON")
	h.WaitForRun(tid, isolated)
	if _, err := h.Engine.Dispatch(t.Context(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond), RequestID: pending, Answers: domain.UserInputAnswers{"0": "late answer"},
	}); !errors.Is(err, orchestrator.ErrCommandRejected) {
		t.Fatalf("late answer to isolated report = %v", err)
	}
}

func TestProactiveOverflowRolloverWithAttachments(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Proactive rollover").Thread.ID

	maxTokens := 10_000
	h.Mock.EnqueueScript(mock.TurnScript{
		TextDeltas: []string{"First reply"},
		TokenUsage: &domain.TokenUsage{UsedTokens: 9_000, MaxTokens: &maxTokens},
	})
	firstRun := *h.Send(tid, "initial context").RunID
	if got := h.WaitForRun(tid, firstRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("first run status = %s, want completed", got)
	}

	secondRun := *h.Send(tid, "analyze screenshot", func(c *domain.MessageDispatchCommand) {
		c.Attachments = []domain.ChatAttachment{{
			ID:   domain.NewAttachmentID(),
			Kind: domain.AttachmentKindImage,
			Name: "screen.png",
			Size: 50_000,
		}}
	}).RunID
	if got := h.WaitForRun(tid, secondRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("second run status = %s, want completed", got)
	}

	starts := h.Mock.StartCalls()
	if len(starts) != 2 {
		t.Fatalf("expected 2 StartTurn calls, got %d", len(starts))
	}
	if starts[0].ProviderThread.ID == starts[1].ProviderThread.ID {
		t.Fatalf("expected proactive rollover to fresh provider thread, both used %s", starts[0].ProviderThread.ID)
	}
	if len(starts[1].AppContext) == 0 || !strings.Contains(starts[1].AppContext[0].Text, "initial context") {
		t.Fatalf("expected portable handoff with prior context, got %+v", starts[1].AppContext)
	}
}

func TestReactiveSyncOverflowRolloverCappedToOneRetry(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Sync overflow").Thread.ID

	firstRun := *h.Send(tid, "seed history").RunID
	if got := h.WaitForRun(tid, firstRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("first run status = %s, want completed", got)
	}

	h.Mock.EnqueueScript(mock.TurnScript{StartTurnErr: provider.ErrContextLengthExceeded})
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"recovered"}})
	secondRun := *h.Send(tid, "overflow turn").RunID
	if got := h.WaitForRun(tid, secondRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("second run status = %s, want completed", got)
	}
	starts := h.Mock.StartCalls()
	if len(starts) != 3 {
		t.Fatalf("expected 3 StartTurn calls (1 initial + 1 overflow + 1 retry), got %d", len(starts))
	}
	if starts[1].ProviderThread.ID == starts[2].ProviderThread.ID {
		t.Fatalf("expected sync rollover to new provider thread, got same %s", starts[1].ProviderThread.ID)
	}
	if len(starts[2].AppContext) == 0 || !strings.Contains(starts[2].AppContext[0].Text, "seed history") {
		t.Fatalf("expected handoff context on retry, got %+v", starts[2].AppContext)
	}
	afterRollover, ok, err := h.Engine.Threads.GetThreadProjection(t.Context(), tid)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection after rollover: ok=%v err=%v", ok, err)
	}
	hasOverflowNotice := slices.ContainsFunc(afterRollover.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice &&
			item.NoticeLevel == "warning" &&
			strings.Contains(strings.ToLower(item.Text), "overflow") &&
			strings.Contains(strings.ToLower(item.Text), "retrying")
	})
	if !hasOverflowNotice {
		t.Fatalf("expected overflow rollover system notice in transcript, got %+v", afterRollover.TurnItems)
	}
	hasOverflowHandoff := slices.ContainsFunc(afterRollover.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemHandoff &&
			item.Reason == domain.HandoffReasonContextOverflow &&
			item.HandoffTokenCap > 0
	})
	if !hasOverflowHandoff {
		t.Fatalf("expected overflow rollover handoff item with reason and token cap, got %+v", afterRollover.TurnItems)
	}

	h.Mock.EnqueueScript(mock.TurnScript{StartTurnErr: provider.ErrContextLengthExceeded})
	h.Mock.EnqueueScript(mock.TurnScript{StartTurnErr: provider.ErrContextLengthExceeded})
	thirdRun := *h.Send(tid, "still too big").RunID
	if got := h.WaitForRun(tid, thirdRun).Status; got != domain.RunStatusFailed {
		t.Fatalf("third run status = %s, want failed after single rollover cap", got)
	}
	if got := len(h.Mock.StartCalls()); got != 5 {
		t.Fatalf("expected at most 2 StartTurn attempts for third run (5 total), got %d", got)
	}
}

func TestReactiveAsyncOverflowRolloverCappedToOneRetry(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t, WithDisableCheckpoints(true))
	tid := h.CreateThread("Async overflow").Thread.ID

	firstRun := *h.Send(tid, "prior async history").RunID
	if got := h.WaitForRun(tid, firstRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("first run status = %s, want completed", got)
	}

	overflowFailure := &domain.ProviderFailure{
		Class:   domain.FailureClassProviderError,
		Code:    provider.FailureContextLengthExceeded,
		Message: "prompt is too long: maximum context length exceeded",
	}
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: overflowFailure})
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"async recovered"}})
	secondRun := *h.Send(tid, "async overflow turn").RunID
	if got := h.WaitForRun(tid, secondRun).Status; got != domain.RunStatusCompleted {
		t.Fatalf("second run status = %s, want completed", got)
	}
	starts := h.Mock.StartCalls()
	if len(starts) != 3 {
		t.Fatalf("expected 3 StartTurn calls, got %d", len(starts))
	}
	if starts[1].ProviderThread.ID == starts[2].ProviderThread.ID {
		t.Fatalf("expected async rollover to fresh provider thread, got same %s", starts[1].ProviderThread.ID)
	}
	if len(starts[2].AppContext) == 0 || !strings.Contains(starts[2].AppContext[0].Text, "prior async history") {
		t.Fatalf("expected handoff context on async retry, got %+v", starts[2].AppContext)
	}

	h.Mock.EnqueueScript(mock.TurnScript{FailWith: overflowFailure})
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: overflowFailure})
	thirdRun := *h.Send(tid, "async always too big").RunID
	if got := h.WaitForRun(tid, thirdRun).Status; got != domain.RunStatusFailed {
		t.Fatalf("third run status = %s, want failed after single rollover cap", got)
	}
	if got := len(h.Mock.StartCalls()); got != 5 {
		t.Fatalf("expected at most 2 StartTurn attempts for third run (5 total), got %d", got)
	}
}

func TestFileOnlyRollbackOnProviderWithoutConversationRollbackAndRedo(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Threads.CanRollbackThread = false
	caps.Checkpointing.ProviderCanRollbackConversation = false
	noRollbackAdapter := mock.New(mock.WithInstanceID("claude-like"), mock.WithCapabilities(caps))

	h := NewScenarioHarness(t, WithAdapters(noRollbackAdapter))
	ctx := context.Background()
	wtPath := filepath.Join(h.TempDir, "wt-file-only")
	created := h.CreateThread("File-only restore", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: noRollbackAdapter.InstanceID(), Model: "mock-1"}
		in.CreateWorktree = true
		in.WorktreePath = wtPath
	})
	tid := created.Thread.ID
	workDir := created.Thread.WorktreePath

	noRollbackAdapter.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"Applied edit one."}},
		mock.TurnScript{TextDeltas: []string{"Applied edit two."}},
	)
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "app.txt"), []byte("turn 1 content\n"), 0o644), "write turn 1")
	r1 := h.Send(tid, "edit one")
	h.WaitForRun(tid, *r1.RunID)
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "app.txt"), []byte("turn 2 content\n"), 0o644), "write turn 2")
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "extra.txt"), []byte("turn 2 extra\n"), 0o644), "write turn 2 extra")
	r2 := h.Send(tid, "edit two")
	h.WaitForRun(tid, *r2.RunID)
	waitForSettledEffects(t, h, tid)

	projBefore, _, err := h.Engine.Threads.GetThreadProjection(ctx, tid)
	check.NoError(t, err, "get projection before file-only rollback")
	if len(projBefore.Checkpoints) < 3 {
		t.Fatalf("expected baseline + 2 turn checkpoints, got %d", len(projBefore.Checkpoints))
	}
	targetCP := projBefore.Checkpoints[1]
	activePTBefore := *projBefore.Thread.ActiveProviderThreadID

	restoreConv := false
	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:         domain.NewBaseCommand(tid, domain.CmdCheckpointRollback),
		CheckpointID:        targetCP.ID,
		RestoreFiles:        true,
		RestoreConversation: &restoreConv,
	})
	check.NoError(t, err, "file-only rollback on non-rollback provider")

	projAfter := h.WaitFor(tid, "file-only rollback redo snapshot recorded", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRedo != nil
	})
	waitForSettledEffects(t, h, tid)

	gotApp, err := os.ReadFile(filepath.Join(workDir, "app.txt"))
	check.NoError(t, err, "read app.txt after file-only rollback")
	if string(gotApp) != "turn 1 content\n" {
		t.Fatalf("app.txt = %q, want turn 1 content", string(gotApp))
	}
	if _, err := os.Stat(filepath.Join(workDir, "extra.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected extra.txt removed after file-only rollback, err=%v", err)
	}
	for _, run := range projAfter.Runs {
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("file-only rollback must keep run %s completed, got %s", run.ID, run.Status)
		}
	}
	for _, cp := range projAfter.Checkpoints {
		if cp.Status != domain.CheckpointStatusReady {
			t.Fatalf("file-only rollback must keep checkpoint %s ready, got %s", cp.ID, cp.Status)
		}
	}
	if projAfter.Thread.ActiveProviderThreadID == nil || *projAfter.Thread.ActiveProviderThreadID != activePTBefore {
		t.Fatalf("file-only rollback must keep active provider thread %s, got %v", activePTBefore, projAfter.Thread.ActiveProviderThreadID)
	}
	if projAfter.Thread.RollbackRedo.RestoredConversation || !projAfter.Thread.RollbackRedo.RestoredFiles {
		t.Fatalf("unexpected RollbackRedo flags: %+v", projAfter.Thread.RollbackRedo)
	}

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRedoCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointRedo),
	})
	check.NoError(t, err, "redo file-only rollback")
	h.WaitFor(tid, "redo snapshot cleared", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRedo == nil
	})
	waitForSettledEffects(t, h, tid)

	gotApp, err = os.ReadFile(filepath.Join(workDir, "app.txt"))
	check.NoError(t, err, "read app.txt after redo")
	if string(gotApp) != "turn 2 content\n" {
		t.Fatalf("app.txt after redo = %q, want turn 2 content", string(gotApp))
	}
	gotExtra, err := os.ReadFile(filepath.Join(workDir, "extra.txt"))
	check.NoError(t, err, "read extra.txt after redo")
	if string(gotExtra) != "turn 2 extra\n" {
		t.Fatalf("extra.txt after redo = %q, want turn 2 extra", string(gotExtra))
	}

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRedoCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointRedo),
	})
	if !errors.Is(err, orchestrator.ErrRollbackNotAllowed) {
		t.Fatalf("second redo without snapshot err = %v, want ErrRollbackNotAllowed", err)
	}
}

func TestCombinedRollbackRedoAndDeferredPruneOnNewRun(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)
	ctx := context.Background()
	wtPath := filepath.Join(h.TempDir, "wt-combined-redo")
	created := h.CreateThread("Combined redo", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.WorktreePath = wtPath
	})
	tid := created.Thread.ID
	workDir := created.Thread.WorktreePath

	h.Mock.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"First turn done."}},
		mock.TurnScript{TextDeltas: []string{"Second turn done."}},
	)
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "app.txt"), []byte("v1\n"), 0o644), "write v1")
	r1 := h.Send(tid, "first prompt")
	h.WaitForRun(tid, *r1.RunID)
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "app.txt"), []byte("v2\n"), 0o644), "write v2")
	r2 := h.Send(tid, "second prompt")
	h.WaitForRun(tid, *r2.RunID)
	waitForSettledEffects(t, h, tid)

	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, tid)
	check.NoError(t, err, "get projection")
	cp1 := proj.Checkpoints[1]
	cp2 := proj.Checkpoints[2]

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(tid, domain.CmdCheckpointRollback),
		CheckpointID: cp1.ID,
		RestoreFiles: true,
	})
	check.NoError(t, err, "combined rollback")
	h.WaitFor(tid, "combined rollback completed", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRedo != nil && p.Runs[1].Status == domain.RunStatusRolledBack
	})
	waitForSettledEffects(t, h, tid)

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRedoCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointRedo),
	})
	check.NoError(t, err, "redo combined rollback")
	redone := h.WaitFor(tid, "combined redo completed", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRedo == nil && p.Runs[1].Status == domain.RunStatusCompleted
	})
	waitForSettledEffects(t, h, tid)

	gotApp, err := os.ReadFile(filepath.Join(workDir, "app.txt"))
	check.NoError(t, err, "read app.txt after combined redo")
	if string(gotApp) != "v2\n" {
		t.Fatalf("app.txt after combined redo = %q, want v2", string(gotApp))
	}
	if redone.Checkpoints[2].Status != domain.CheckpointStatusReady {
		t.Fatalf("expected checkpoint 2 restored to ready, got %s", redone.Checkpoints[2].Status)
	}
	redoRef, err := checkpoint.RedoRefName(string(tid))
	check.NoError(t, err, "RedoRefName")
	if has, err := h.Checkpoints.HasRef(ctx, workDir, redoRef); err != nil || has {
		t.Fatalf("expected redo ref deleted after redo, has=%v err=%v", has, err)
	}

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(tid, domain.CmdCheckpointRollback),
		CheckpointID: cp1.ID,
		RestoreFiles: true,
	})
	check.NoError(t, err, "second combined rollback")
	h.WaitFor(tid, "second rollback completed", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRedo != nil && p.Runs[1].Status == domain.RunStatusRolledBack
	})
	waitForSettledEffects(t, h, tid)

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Branching turn."}})
	r3 := h.Send(tid, "new direction")
	h.WaitForRun(tid, *r3.RunID)
	waitForSettledEffects(t, h, tid)

	if has, err := h.Checkpoints.HasRef(ctx, workDir, redoRef); err != nil || has {
		t.Fatalf("expected redo ref pruned after new run, has=%v err=%v", has, err)
	}
	if has, err := h.Checkpoints.HasRef(ctx, workDir, string(cp2.Ref)); err != nil || has {
		t.Fatalf("expected stale forward ref %s pruned after new run, has=%v err=%v", cp2.Ref, has, err)
	}
	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRedoCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointRedo),
	})
	if !errors.Is(err, orchestrator.ErrRollbackNotAllowed) {
		t.Fatalf("redo after new run err = %v, want ErrRollbackNotAllowed", err)
	}
}

func TestRollbackFinishRestoreFailurePreservesRedoSnapshotAndDoesNotRetry(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory restore failure requires non-root POSIX permissions")
	}
	h := NewScenarioHarness(t)
	ctx := context.Background()
	wtPath := filepath.Join(h.TempDir, "wt-rollback-restore-fail")
	created := h.CreateThread("Rollback restore fail", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree = true
		in.WorktreePath = wtPath
	})
	tid := created.Thread.ID
	workDir := created.Thread.WorktreePath
	lockedDir := filepath.Join(workDir, "locked")
	check.NoError(t, os.MkdirAll(lockedDir, 0o755), "mkdir locked")
	defer func() { _ = os.Chmod(lockedDir, 0o755) }()

	h.Mock.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"First turn done."}},
		mock.TurnScript{TextDeltas: []string{"Second turn done."}},
	)
	check.NoError(t, os.WriteFile(filepath.Join(lockedDir, "keep.txt"), []byte("v1\n"), 0o644), "write keep v1")
	r1 := h.Send(tid, "first prompt")
	h.WaitForRun(tid, *r1.RunID)

	check.NoError(t, os.WriteFile(filepath.Join(lockedDir, "keep.txt"), []byte("v2\n"), 0o644), "write keep v2")
	check.NoError(t, os.WriteFile(filepath.Join(workDir, "added.txt"), []byte("pre-rollback work\n"), 0o644), "write added.txt")
	r2 := h.Send(tid, "second prompt")
	h.WaitForRun(tid, *r2.RunID)
	waitForSettledEffects(t, h, tid)

	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, tid)
	check.NoError(t, err, "get projection")
	cp1 := proj.Checkpoints[1]

	check.NoError(t, os.Chmod(lockedDir, 0o555), "chmod locked dir read-only")

	_, err = h.Engine.Dispatch(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(tid, domain.CmdCheckpointRollback),
		CheckpointID: cp1.ID,
		RestoreFiles: true,
	})
	check.NoError(t, err, "dispatch rollback")

	settled := h.WaitFor(tid, "rollback settled with failure", func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRequestID == nil && p.Thread.RollbackFailure != nil
	})
	waitForSettledEffects(t, h, tid)

	if !strings.Contains(settled.Thread.RollbackFailure.Message, "workspace restore failed") {
		t.Fatalf("RollbackFailure.Message = %q, want workspace restore failed", settled.Thread.RollbackFailure.Message)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "added.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected mid-flight restore to have deleted added.txt before failing, stat err = %v", statErr)
	}

	effects, err := h.Store.Outbox().ListByThread(ctx, tid, false)
	check.NoError(t, err, "list outbox effects")
	var finishAttempts int
	for _, eff := range effects {
		if eff.Request.Type == domain.EffectCheckpointRollbackFinish {
			finishAttempts += eff.AttemptCount
		}
	}
	if finishAttempts != 1 {
		t.Fatalf("EffectCheckpointRollbackFinish total AttemptCount = %d, want 1", finishAttempts)
	}

	redoRef, err := checkpoint.RedoRefName(string(tid))
	check.NoError(t, err, "RedoRefName")
	hasRedo, err := h.Checkpoints.HasRef(ctx, workDir, redoRef)
	check.NoError(t, err, "HasRef redo")
	if !hasRedo {
		t.Fatalf("expected redo ref %s to exist after restore failure", redoRef)
	}

	showAdded := exec.CommandContext(ctx, "git", "show", redoRef+":added.txt")
	showAdded.Dir = workDir
	out, err := showAdded.CombinedOutput()
	if err != nil {
		t.Fatalf("git show %s:added.txt failed (redo snapshot overwritten?): %v\n%s", redoRef, err, string(out))
	}
	if string(out) != "pre-rollback work\n" {
		t.Fatalf("redo snapshot added.txt = %q, want %q", string(out), "pre-rollback work\n")
	}
}
