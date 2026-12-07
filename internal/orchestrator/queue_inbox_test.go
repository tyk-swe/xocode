package orchestrator

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

type orchestratorTestEnv struct {
	t           *testing.T
	engine      *Engine
	mockAdapter *mock.Adapter
	project     domain.Project
	repoDir     string
}

func newOrchestratorTestEnv(t *testing.T, withGitRepo bool) *orchestratorTestEnv {
	t.Helper()
	ctx := context.Background()

	workspace := t.TempDir()
	if withGitRepo {
		initTestGitRepo(t, workspace)
	}

	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	mockAdapter := mock.New()
	reg := provider.NewRegistry()
	if err := reg.Register(mockAdapter); err != nil {
		t.Fatalf("register mock adapter: %v", err)
	}

	var cpStore *checkpoint.Store
	disableCP := true
	if withGitRepo {
		cpStore = checkpoint.NewStore()
		disableCP = false
	}

	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		DisableCheckpoints: disableCP,
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = engine.Close(closeCtx)
		_ = st.Close()
	})

	proj, err := engine.AddProject(ctx, AddProjectInput{
		Title:         "Test Repo",
		WorkspaceRoot: workspace,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	return &orchestratorTestEnv{
		t:           t,
		engine:      engine,
		mockAdapter: mockAdapter,
		project:     proj,
		repoDir:     workspace,
	}
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(out))
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("baseline\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	run("add", "app.txt")
	run("commit", "-m", "initial")
}

func (env *orchestratorTestEnv) createThread(title string, createWorktree bool) domain.ThreadProjection {
	env.t.Helper()
	proj, err := env.engine.CreateThread(context.Background(), CreateThreadInput{
		ProjectID:       env.project.ID,
		Title:           title,
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		CreateWorktree:  createWorktree,
	})
	if err != nil {
		env.t.Fatalf("CreateThread: %v", err)
	}
	return proj
}

func TestQueuedRunCancelEditAndPromoteToSteer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	env.mockAdapter.EnqueueScript(mock.TurnScript{
		WaitForSteer: true,
		TextDeltas:   []string{"steered reply"},
	})

	thread := env.createThread("Queue Test", false)
	tid := thread.Thread.ID

	first, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "initial prompt",
	})
	if err != nil || first.RunID == nil {
		t.Fatalf("send first message: %v (runID=%v)", err, first.RunID)
	}

	_, err = env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	if err != nil {
		t.Fatalf("wait for running provider turn: %v", err)
	}

	q1, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "draft follow-up one",
		ExplicitQueue: true,
	})
	if err != nil || q1.RunID == nil {
		t.Fatalf("queue q1: %v", err)
	}
	q2, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "draft follow-up two",
		ExplicitQueue: true,
	})
	if err != nil || q2.RunID == nil {
		t.Fatalf("queue q2: %v", err)
	}

	proj, ok, err := env.engine.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("get projection: %v", err)
	}
	if shell := domain.BuildThreadShell(proj); shell.QueuedRunCount != 2 {
		t.Fatalf("expected 2 queued runs, got %d", shell.QueuedRunCount)
	}

	editCmd := domain.QueuedRunEditCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Type:      domain.CmdQueuedRunEdit,
		},
		RunID: *q1.RunID,
		Text:  "edited follow-up one",
	}
	if _, err := env.engine.Dispatch(ctx, editCmd); err != nil {
		t.Fatalf("EditQueuedRun: %v", err)
	}
	if _, err := env.engine.Dispatch(ctx, editCmd); err != nil {
		t.Fatalf("EditQueuedRun idempotent replay: %v", err)
	}

	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	msgQ1 := findMessage(&proj, q1.MessageID)
	if msgQ1 == nil || msgQ1.Text != "edited follow-up one" {
		t.Fatalf("expected edited message text, got %+v", msgQ1)
	}

	if _, err := env.engine.Dispatch(ctx, domain.QueuedRunCancelCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunCancel},
		RunID:       *q2.RunID,
	}); err != nil {
		t.Fatalf("CancelQueuedRun: %v", err)
	}

	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.QueuedRunCount != 1 {
		t.Fatalf("expected 1 queued run after cancel, got %d", shell.QueuedRunCount)
	}
	for _, vis := range proj.VisibleTurnItems {
		if vis.Item.RunID != nil && *vis.Item.RunID == *q2.RunID {
			t.Fatalf("cancelled queued run %s should be hidden from VisibleTurnItems", *q2.RunID)
		}
	}

	if _, err := env.engine.Dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: *q1.RunID,
		TargetRunID: *first.RunID,
	}); err != nil {
		t.Fatalf("PromoteQueuedRunToSteer: %v", err)
	}

	finalRun, err := env.engine.WaitForRun(ctx, tid, *first.RunID)
	if err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}
	if finalRun.Status != domain.RunStatusCompleted {
		t.Fatalf("expected run 1 completed after promoted steer, got %s", finalRun.Status)
	}

	steers := env.mockAdapter.SteerCalls()
	if len(steers) != 1 || steers[0].Message.Text != "edited follow-up one" {
		t.Fatalf("expected mock adapter to receive promoted steer text, got %+v", steers)
	}

	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.QueuedRunCount != 0 {
		t.Fatalf("expected 0 queued runs after promote-to-steer, got %d", shell.QueuedRunCount)
	}
	var foundSteerItem bool
	for _, vis := range proj.VisibleTurnItems {
		if vis.Item.MessageID != nil && *vis.Item.MessageID == q1.MessageID && vis.Item.InputIntent == domain.InputIntentSteer {
			foundSteerItem = true
		}
	}
	if !foundSteerItem {
		t.Fatalf("expected promoted message to appear as steer TurnItem on active run")
	}

	noSteerCaps := mock.DefaultCapabilities()
	noSteerCaps.Turns.SupportsActiveSteering = false
	noSteerCaps.Turns.SupportsSteeringByInterruptRestart = false
	activeRunID := domain.NewRunID()
	queuedRunID := domain.NewRunID()
	queuedMsgID := domain.NewMessageID()
	now := time.Now().UTC()
	syntheticProj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProviderInstanceID: "no-steer"},
		Runs: []domain.Run{
			{ID: activeRunID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now},
			{ID: queuedRunID, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusQueued, UserMessageID: queuedMsgID, RequestedAt: now},
		},
		Messages: []domain.ConversationMessage{
			{ID: queuedMsgID, ThreadID: tid, RunID: &queuedRunID, Role: domain.MessageRoleUser, Text: "steer me"},
		},
	}
	_, err = CommandPolicy{}.DecideQueuedRunPromoteToSteer(syntheticProj, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: queuedRunID,
	}, noSteerCaps, now)
	if !errors.Is(err, ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for non-steering provider, got %v", err)
	}
}

func TestQueuedRunEditKeepsTheAttachmentLimits(t *testing.T) {
	t.Parallel()
	threadID := domain.NewThreadID()
	runID := domain.NewRunID()
	messageID := domain.NewMessageID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: threadID},
		Runs:   []domain.Run{{ID: runID, ThreadID: threadID, Ordinal: 1, Status: domain.RunStatusQueued, UserMessageID: messageID}},
		Messages: []domain.ConversationMessage{
			{ID: messageID, ThreadID: threadID, RunID: &runID, Role: domain.MessageRoleUser, Text: "look at these"},
		},
	}
	edit := func(count int, attachment domain.ChatAttachment) error {
		_, err := CommandPolicy{}.DecideQueuedRunEdit(proj, domain.QueuedRunEditCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdQueuedRunEdit},
			RunID:       runID,
			Text:        "look at these",
			Attachments: slices.Repeat([]domain.ChatAttachment{attachment}, count),
		}, time.Now().UTC())
		return err
	}
	image := domain.ChatAttachment{Kind: domain.AttachmentKindImage, Size: domain.MaxImageAttachmentBytes}
	file := domain.ChatAttachment{Kind: domain.AttachmentKindFile, Size: 1}
	images := domain.MaxImageAttachmentTotalBytes / domain.MaxImageAttachmentBytes

	if err := edit(images, image); err != nil {
		t.Fatalf("expected images up to the total limit to be accepted, got %v", err)
	}
	if err := edit(images+1, image); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected images over the total limit to be rejected, got %v", err)
	}
	if err := edit(domain.MaxAttachmentsPerMessage+1, file); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected too many attachments to be rejected, got %v", err)
	}
}

func TestDeclinedPromotedSteerPreservesAndDeliversQueuedMessage(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	env.mockAdapter.EnqueueScript(mock.TurnScript{
		WaitForSteer: true,
		TextDeltas:   []string{"first run"},
	})
	env.mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"recovered queued instruction"},
		DelayPerStep: 5 * time.Millisecond,
	})

	thread := env.createThread("Steer Decline Recovery", false)
	tid := thread.Thread.ID

	first, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "run one",
	})
	if err != nil || first.RunID == nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	_, err = env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	if err != nil {
		t.Fatalf("wait for running provider turn: %v", err)
	}

	queued, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "must not disappear",
		ExplicitQueue: true,
	})
	if err != nil || queued.RunID == nil {
		t.Fatalf("SendMessage queued: %v", err)
	}

	if _, err := env.engine.Dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: *queued.RunID,
		TargetRunID: *first.RunID,
	}); err != nil {
		t.Fatalf("PromoteQueuedRunToSteer: %v", err)
	}

	_, err = env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID == *first.RunID && r.Status == domain.RunStatusCompleted {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("wait for first run completion: %v", err)
	}

	msgID := queued.MessageID
	eff := domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: tid,
		Request: domain.OutboxEffectRequest{
			Type:      domain.EffectProviderTurnSteer,
			RunID:     first.RunID,
			MessageID: &msgID,
		},
	}
	steerErr := env.engine.worker.handleProviderTurnSteer(ctx, eff)
	if !errors.Is(steerErr, provider.ErrSteerDeclined) {
		t.Fatalf("expected ErrSteerDeclined for completed run, got %v", steerErr)
	}
	env.engine.worker.reportTerminalEffectFailure(ctx, eff, steerErr)
	env.engine.worker.Wake()

	proj, err := env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID != *first.RunID && r.ID != *queued.RunID && r.UserMessageID == msgID && r.Status == domain.RunStatusCompleted {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("expected declined promoted steer message to be recovered and completed: %v", err)
	}

	userItemCount := 0
	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemUserMessage && it.MessageID != nil && *it.MessageID == msgID {
			userItemCount++
		}
	}
	if userItemCount != 1 {
		t.Fatalf("expected exactly 1 user TurnItem for recovered message, got %d", userItemCount)
	}
}

func TestDecideCommandPolicyDeterministicIDs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 5, 0, 0, 0, time.UTC)
	tid := domain.ThreadID("thr_det_1")
	queuedRunID := domain.RunID("run_det_q1")
	msgID := domain.MessageID("msg_det_1")
	cmdID := domain.CommandID("cmd_det_promote_1")

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProviderInstanceID: "mock",
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
		},
		Runs: []domain.Run{
			{
				ID:                 queuedRunID,
				ThreadID:           tid,
				Ordinal:            1,
				ProviderInstanceID: "mock",
				UserMessageID:      msgID,
				Status:             domain.RunStatusQueued,
				RequestedAt:        now,
			},
		},
		Messages: []domain.ConversationMessage{
			{ID: msgID, ThreadID: tid, RunID: &queuedRunID, Role: domain.MessageRoleUser, Text: "promote deterministically"},
		},
	}

	cmd := domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  tid,
			Type:      domain.CmdQueuedRunPromoteToSteer,
		},
		QueuedRunID: queuedRunID,
	}

	d1, err := CommandPolicy{}.DecideQueuedRunPromoteToSteer(proj, cmd, mock.DefaultCapabilities(), now)
	if err != nil {
		t.Fatalf("DecideQueuedRunPromoteToSteer #1: %v", err)
	}
	d2, err := CommandPolicy{}.DecideQueuedRunPromoteToSteer(proj, cmd, mock.DefaultCapabilities(), now)
	if err != nil {
		t.Fatalf("DecideQueuedRunPromoteToSteer #2: %v", err)
	}

	if len(d1.Events) != len(d2.Events) || len(d1.Effects) != len(d2.Effects) {
		t.Fatalf("event/effect counts diverged: (%d,%d) vs (%d,%d)", len(d1.Events), len(d1.Effects), len(d2.Events), len(d2.Effects))
	}
	for i := range d1.Events {
		if d1.Events[i].ID != d2.Events[i].ID {
			t.Fatalf("event[%d] ID nondeterministic: %q vs %q", i, d1.Events[i].ID, d2.Events[i].ID)
		}
	}
	for i := range d1.Effects {
		if d1.Effects[i].ID != d2.Effects[i].ID {
			t.Fatalf("effect[%d] ID nondeterministic: %q vs %q", i, d1.Effects[i].ID, d2.Effects[i].ID)
		}
	}
	if len(d1.Projection.Attempts) != 1 || len(d2.Projection.Attempts) != 1 || d1.Projection.Attempts[0].ID != d2.Projection.Attempts[0].ID {
		t.Fatalf("attempt ID nondeterministic: %+v vs %+v", d1.Projection.Attempts, d2.Projection.Attempts)
	}
	if len(d1.Projection.Nodes) != 1 || len(d2.Projection.Nodes) != 1 || d1.Projection.Nodes[0].ID != d2.Projection.Nodes[0].ID {
		t.Fatalf("node ID nondeterministic: %+v vs %+v", d1.Projection.Nodes, d2.Projection.Nodes)
	}
}

func TestThreadRenamePinSettleAutoUnsettleAndRead(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	thread := env.createThread("Initial Title", false)
	tid := thread.Thread.ID

	if _, err := env.engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Title: new("   ")}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected ErrCommandRejected for empty title, got %v", err)
	}
	if _, err := env.engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Title: new("  Renamed Thread  ")}); err != nil {
		t.Fatalf("RenameThread: %v", err)
	}

	if _, err := env.engine.Dispatch(ctx, domain.ThreadPinSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Pinned: true}); err != nil {
		t.Fatalf("SetThreadPinned(true): %v", err)
	}
	proj, _, _ := env.engine.GetThreadProjection(ctx, tid)
	shell := domain.BuildThreadShell(proj)
	if shell.Title != "Renamed Thread" {
		t.Fatalf("expected renamed title, got %q", shell.Title)
	}
	if !shell.Pinned || shell.PinnedAt == nil {
		t.Fatalf("expected pinned shell with timestamp, got pinned=%v at=%v", shell.Pinned, shell.PinnedAt)
	}

	if _, err := env.engine.Dispatch(ctx, domain.ThreadPinSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Pinned: false}); err != nil {
		t.Fatalf("SetThreadPinned(false): %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.Pinned || shell.PinnedAt != nil {
		t.Fatalf("expected unpinned shell, got pinned=%v at=%v", shell.Pinned, shell.PinnedAt)
	}

	if _, err := env.engine.Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true}); err != nil {
		t.Fatalf("SetThreadSettled(true): %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); !shell.Settled || shell.SettledAt == nil {
		t.Fatalf("expected settled thread, got settled=%v at=%v", shell.Settled, shell.SettledAt)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	sendRes, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "wake up thread",
	})
	if err != nil || sendRes.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}

	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.Settled || shell.SettledAt != nil {
		t.Fatalf("expected sending a message to auto-unsettle thread, got settled=%v", shell.Settled)
	}

	if _, err := env.engine.WaitForRun(ctx, tid, *sendRes.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	shell = domain.BuildThreadShell(proj)
	if !shell.HasUnseenCompletion || shell.StatusPill() != domain.StatusPillDone {
		t.Fatalf("expected unseen completion Done pill, got unseen=%v pill=%q", shell.HasUnseenCompletion, shell.StatusPill())
	}
	updatedBeforeRead := proj.UpdatedAt

	if _, err := env.engine.Dispatch(ctx, domain.ThreadReadMarkCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}}); err != nil {
		t.Fatalf("MarkThreadRead: %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	shell = domain.BuildThreadShell(proj)
	if shell.HasUnseenCompletion || shell.StatusPill() != domain.StatusPillNone {
		t.Fatalf("expected MarkThreadRead to clear Done pill, got unseen=%v pill=%q", shell.HasUnseenCompletion, shell.StatusPill())
	}
	if !proj.UpdatedAt.Equal(updatedBeforeRead) {
		t.Fatalf("MarkThreadRead should not change UpdatedAt: before=%v after=%v", updatedBeforeRead, proj.UpdatedAt)
	}

	now := time.Now().UTC()
	settleEv, _ := domain.NewDomainEvent(domain.EventThreadSettledUpdated, tid, ThreadSettledUpdatedPayload{Settled: true, SettledAt: &now}, now)
	if err := ApplyEvent(&proj, settleEv); err != nil {
		t.Fatalf("ApplyEvent settle: %v", err)
	}
	if proj.Thread.SettledAt == nil {
		t.Fatal("expected settled projection")
	}

	approvalEv, _ := domain.NewDomainEvent(domain.EventRuntimeRequestUpdated, tid, domain.RuntimeRequest{
		ID:        domain.NewRuntimeRequestID(),
		ThreadID:  tid,
		Kind:      domain.RequestKindCommand,
		Status:    domain.RuntimeRequestPending,
		Prompt:    "Allow command?",
		CreatedAt: now.Add(time.Second),
	}, now.Add(time.Second))
	if err := ApplyEvent(&proj, approvalEv); err != nil {
		t.Fatalf("ApplyEvent approval: %v", err)
	}
	if proj.Thread.SettledAt != nil {
		t.Fatal("expected pending approval to auto-unsettle thread")
	}

	if err := ApplyEvent(&proj, settleEv); err != nil {
		t.Fatalf("ApplyEvent re-settle: %v", err)
	}
	failTime := now.Add(2 * time.Second)
	failEv, _ := domain.NewDomainEvent(domain.EventRunUpdated, tid, domain.Run{
		ID:          domain.NewRunID(),
		ThreadID:    tid,
		Ordinal:     99,
		Status:      domain.RunStatusFailed,
		RequestedAt: failTime,
		CompletedAt: &failTime,
	}, failTime)
	if err := ApplyEvent(&proj, failEv); err != nil {
		t.Fatalf("ApplyEvent fail: %v", err)
	}
	if proj.Thread.SettledAt != nil {
		t.Fatal("expected failed run to auto-unsettle thread")
	}
}

func TestRollbackRestoreFilesFalseKeepsWorkspaceChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, true)

	thread1 := env.createThread("Shared Checkout 1", false)
	_ = env.createThread("Shared Checkout 2", false)
	tid := thread1.Thread.ID

	if shell := domain.BuildThreadShell(thread1); shell.UsesIsolatedWorktree || shell.IsIsolatedWorktree() {
		t.Fatalf("expected non-worktree thread to report UsesIsolatedWorktree=false")
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 1 ok"}})
	res1, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "first turn",
	})
	if err != nil || res1.RunID == nil {
		t.Fatalf("turn 1 send: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *res1.RunID); err != nil {
		t.Fatalf("wait turn 1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.repoDir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write v1: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 2 ok"}})
	res2, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second turn",
	})
	if err != nil || res2.RunID == nil {
		t.Fatalf("turn 2 send: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *res2.RunID); err != nil {
		t.Fatalf("wait turn 2: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.repoDir, "app.txt"), []byte("v2-keep-me\n"), 0o644); err != nil {
		t.Fatalf("write v2: %v", err)
	}

	proj, ok, err := env.engine.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("get projection: %v", err)
	}
	var cp1ID domain.CheckpointID
	for _, cp := range proj.Checkpoints {
		if cp.OrdinalWithinScope == 1 {
			cp1ID = cp.ID
			break
		}
	}
	if cp1ID == "" {
		t.Fatalf("expected checkpoint ordinal 1, got %+v", proj.Checkpoints)
	}

	_, err = env.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: cp1ID,
		RestoreFiles: true,
	}, WithRequireWorktree(true))
	if !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		t.Fatalf("expected ErrSharedWorkspace when RestoreFiles=true on shared checkout, got %v", err)
	}

	_, err = env.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: cp1ID,
		RestoreFiles: false,
	})
	if err != nil {
		t.Fatalf("RollbackToCheckpoint(RestoreFiles=false): %v", err)
	}

	proj, err = env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRequestID == nil && p.Thread.RollbackFailure == nil && findRun(&p, *res2.RunID).Status == domain.RunStatusRolledBack
	})
	if err != nil {
		t.Fatalf("wait for rollback completion: %v", err)
	}

	content, err := os.ReadFile(filepath.Join(env.repoDir, "app.txt"))
	if err != nil {
		t.Fatalf("read app.txt: %v", err)
	}
	if string(content) != "v2-keep-me\n" {
		t.Fatalf("expected workspace file untouched on RestoreFiles=false, got %q", string(content))
	}

	for _, vis := range proj.VisibleTurnItems {
		if vis.Item.RunID != nil && *vis.Item.RunID == *res2.RunID {
			t.Fatalf("rolled-back run %s should be excluded from VisibleTurnItems", *res2.RunID)
		}
	}

	if err := env.engine.WaitThreadSettled(ctx, tid); err != nil {
		t.Fatalf("wait for rollback cleanup: %v", err)
	}
	refs, err := env.engine.checkpoints.ListRefs(ctx, env.repoDir, string(tid))
	if err != nil {
		t.Fatalf("ListRefs after conversation-only rollback: %v", err)
	}
	if len(refs) != 2 || refs[0].Ordinal != 0 || refs[1].Ordinal != 1 {
		t.Fatalf("expected rolled-back ref ordinal 2 pruned, got %+v", refs)
	}

	wtThread := env.createThread("Isolated Worktree", true)
	if shell := domain.BuildThreadShell(wtThread); !shell.UsesIsolatedWorktree || !shell.IsIsolatedWorktree() {
		t.Fatalf("expected worktree thread to report UsesIsolatedWorktree=true")
	}
}

func TestForkFromARunStopsTheProviderForkAtThatTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env := newOrchestratorTestEnv(t, false)
	source := env.createThread("Fork source", false)

	send := func(threadID domain.ThreadID, text string, completed int) domain.ThreadProjection {
		t.Helper()
		if _, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: threadID},
			Text:        text,
		}); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
		for {
			proj, found, err := env.engine.GetThreadProjection(ctx, threadID)
			if err != nil || !found {
				t.Fatalf("GetThreadProjection: found=%v err=%v", found, err)
			}
			done := 0
			for _, run := range proj.Runs {
				if run.Status == domain.RunStatusCompleted {
					done++
				}
			}
			if done == completed {
				return proj
			}
			select {
			case <-ctx.Done():
				t.Fatalf("run %q did not complete", text)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	send(source.Thread.ID, "first", 1)
	proj := send(source.Thread.ID, "second", 2)
	first := proj.Runs[0]
	var boundary domain.ProviderTurnID
	for _, turn := range proj.ProviderTurns {
		if turn.RunAttemptID != nil && *turn.RunAttemptID == *first.ActiveAttemptID {
			boundary = turn.ID
		}
	}

	forked, err := env.engine.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: source.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "run", RunID: first.ID},
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	send(forked.TargetThreadID, "continue", 1)

	calls := env.mockAdapter.ForkCalls()
	if len(calls) != 1 {
		t.Fatalf("native fork calls = %d, want 1", len(calls))
	}
	if got := calls[0].ProviderTurnID; got == nil || *got != boundary {
		t.Fatalf("fork boundary = %v, want the first run's turn %s", got, boundary)
	}
}

func TestWaitForRunRecoversWhenLiveEventsDrop(t *testing.T) {
	t.Parallel()
	env := newOrchestratorTestEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	created, err := env.engine.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "Drop recovery",
		ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "hold"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	tid := created.Thread.ID
	runningProj, err := env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusRunning
	})
	if err != nil {
		t.Fatalf("WaitForCondition running: %v", err)
	}
	runID := runningProj.Runs[0].ID

	waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
	defer waitCancel()
	type waitResult struct {
		run domain.Run
		err error
	}
	resCh := make(chan waitResult, 1)
	go func() {
		r, err := env.engine.WaitForRun(waitCtx, tid, runID)
		resCh <- waitResult{run: r, err: err}
	}()

	deadline := time.Now().Add(time.Second)
	for {
		env.engine.sink.subMu.RLock()
		count := len(env.engine.sink.byThread[tid])
		env.engine.sink.subMu.RUnlock()
		if count > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("WaitForRun never subscribed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	stale := CloneProjection(runningProj)
	completed := CloneProjection(runningProj)
	now := time.Now().UTC()
	completed.Runs[0].Status = domain.RunStatusCompleted
	completed.Runs[0].CompletedAt = &now
	completed.UpdatedAt = now
	if err := env.engine.store.Projections().Upsert(ctx, completed, 999); err != nil {
		t.Fatalf("Projections.Upsert completed: %v", err)
	}

	env.engine.sink.publish(
		[]domain.StoredEvent{{Sequence: 999, Event: domain.DomainEvent{ThreadID: tid}}},
		map[domain.ThreadID]domain.ThreadProjection{tid: stale},
	)

	res := <-resCh
	if res.err != nil {
		t.Fatalf("WaitForRun failed after dropped terminal event: %v", res.err)
	}
	if res.run.Status != domain.RunStatusCompleted {
		t.Fatalf("WaitForRun status = %s, want completed", res.run.Status)
	}
}

func TestSendMessageValidationModelOverrideDeferStartAndReceiptReplay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	other := mock.New(mock.WithInstanceID("other"))
	if err := env.engine.Registry().Register(other); err != nil {
		t.Fatalf("Register other: %v", err)
	}
	tid := env.createThread("Validation", false).Thread.ID

	if _, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "   ",
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected empty message rejected, got %v", err)
	}

	tooMany := slices.Repeat([]domain.ChatAttachment{{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "a.txt", Size: 1}}, domain.MaxAttachmentsPerMessage+1)
	if _, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "files",
		Attachments: tooMany,
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected attachment limit rejection, got %v", err)
	}

	if _, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:           "wrong provider",
		ModelSelection: &domain.ModelSelection{InstanceID: "other", Model: "other-v1"},
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected cross-provider SendMessage rejected, got %v", err)
	}

	deferredCmd := domain.MessageDispatchCommand{
		BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:           "hold this",
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchDeferStart},
		ModelSelection: &domain.ModelSelection{Model: "mock-v2"},
	}
	deferred, err := env.engine.SendMessage(ctx, deferredCmd)
	if err != nil || deferred.RunID == nil {
		t.Fatalf("SendMessage defer_start: res=%+v err=%v", deferred, err)
	}
	if deferred.DispatchMode.Type != domain.DispatchDeferStart {
		t.Fatalf("DispatchMode = %s, want defer_start", deferred.DispatchMode.Type)
	}
	proj, _, _ := env.engine.GetThreadProjection(ctx, tid)
	deferredRun := findRun(&proj, *deferred.RunID)
	if deferredRun == nil || deferredRun.Status != domain.RunStatusQueued || !deferredRun.QueueHeld {
		t.Fatalf("expected deferred run queued+held, got %+v", deferredRun)
	}
	if deferredRun.ModelSelection.InstanceID != env.mockAdapter.InstanceID() || deferredRun.ModelSelection.Model != "mock-v2" {
		t.Fatalf("expected model-only override preserved instanceId, got %+v", deferredRun.ModelSelection)
	}

	if _, err := env.engine.Dispatch(ctx, domain.QueuedRunEditCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunEdit},
		RunID:          *deferred.RunID,
		Text:           "still wrong provider",
		ModelSelection: &domain.ModelSelection{InstanceID: "other", Model: "other-v1"},
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected cross-provider EditQueuedRun rejected, got %v", err)
	}

	replay, err := env.engine.SendMessage(ctx, deferredCmd)
	if err != nil || !replay.Duplicate {
		t.Fatalf("duplicate SendMessage: res=%+v err=%v", replay, err)
	}
	if replay.RunID == nil || *replay.RunID != *deferred.RunID || replay.MessageID != deferred.MessageID || replay.DispatchMode.Type != domain.DispatchDeferStart {
		t.Fatalf("duplicate SendMessage did not reconstruct payload: got %+v want run=%s msg=%s", replay, *deferred.RunID, deferred.MessageID)
	}

	if _, err := env.engine.Dispatch(ctx, domain.ThreadArchiveCommand{
		BaseCommand: domain.BaseCommand{CommandID: deferredCmd.CommandID, ThreadID: tid, Type: domain.CmdThreadArchive},
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected mismatched CommandID reuse rejected, got %v", err)
	}

	switchCmd := domain.ProviderSwitchCommand{
		BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdProviderSwitch},
		ModelSelection: domain.ModelSelection{InstanceID: "other", Model: "other-v1"},
	}
	sw1, err := env.engine.SwitchProvider(ctx, switchCmd)
	if err != nil {
		t.Fatalf("SwitchProvider: %v", err)
	}
	sw2, err := env.engine.SwitchProvider(ctx, switchCmd)
	if err != nil || !sw2.Duplicate || sw2.Strategy != handoff.StrategyPortableContext || sw2.Transfer.ID != sw1.Transfer.ID || sw2.Handoff == nil {
		t.Fatalf("duplicate SwitchProvider mismatch: sw1=%+v sw2=%+v err=%v", sw1, sw2, err)
	}
}

func TestRebuildThreadProjectionMatchesStoredProjection(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, true)
	tid := env.createThread("Rebuild Parity", true).Thread.ID
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"part 1 ", "part 2"}})
	sent, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "do work",
	})
	if err != nil || sent.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *sent.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}

	stored, ok, err := env.engine.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
	}
	rebuilt, ok, err := env.engine.RebuildThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("RebuildThreadProjection: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(stored, rebuilt) {
		t.Fatalf("rebuilt projection diverged from stored:\nstored:  %+v\nrebuilt: %+v", stored, rebuilt)
	}
}

func TestRecoveryCancelsRollbackWithoutReplayAndStartRecoversAfterFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	adapter := mock.New()
	reg := provider.NewRegistry()
	_ = reg.Register(adapter)
	eng, err := NewEngine(EngineConfig{Store: st, Registry: reg, DisableCheckpoints: true, WorkerPollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := eng.Start(cancelledCtx); err == nil {
		t.Fatal("expected Start with cancelled ctx to fail")
	}

	tid := domain.NewThreadID()
	reqID := domain.NewCommandID()
	cpID := domain.NewCheckpointID()
	now := time.Now().UTC()
	if err := st.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProviderInstanceID: adapter.InstanceID(),
			RollbackRequestID:  &reqID,
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		Checkpoints: []domain.Checkpoint{{ID: cpID, ThreadID: tid, OrdinalWithinScope: 0, Status: domain.CheckpointStatusReady}},
		UpdatedAt:   now,
	}, 1); err != nil {
		t.Fatalf("Upsert projection: %v", err)
	}
	rbEffID := domain.NewEffectID()
	if err := st.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:        rbEffID,
		CommandID: reqID,
		ThreadID:  tid,
		Request:   domain.OutboxEffectRequest{Type: domain.EffectProviderThreadRollback, CheckpointID: &cpID},
	}}); err != nil {
		t.Fatalf("Enqueue rollback effect: %v", err)
	}

	summary, err := eng.Start(ctx)
	if err != nil {
		t.Fatalf("Start retry after failed Start should succeed: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	if summary.RetiredEffects < 1 {
		t.Fatalf("expected unsettled rollback effect retired, got %+v", summary)
	}
	eff, _, _ := st.Outbox().Get(ctx, rbEffID)
	if eff.Status != domain.OutboxStatusCancelled {
		t.Fatalf("rollback effect status = %s, want cancelled", eff.Status)
	}
	proj, _, _ := eng.GetThreadProjection(ctx, tid)
	if proj.Thread.RollbackRequestID != nil || proj.Thread.RollbackFailure == nil {
		t.Fatalf("expected orphaned rollback cleared with failure, req=%v fail=%+v", proj.Thread.RollbackRequestID, proj.Thread.RollbackFailure)
	}
	if len(adapter.RollbackCalls()) != 0 {
		t.Fatalf("expected rollback never replayed on recovery, got %d calls", len(adapter.RollbackCalls()))
	}
}

func TestEngineCloseInterruptsActiveRunAndDeletedThreadGuardsHold(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	tid := env.createThread("Close Interrupt", false).Thread.ID
	sent, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "wait until close",
	})
	if err != nil || sent.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}
	_, err = env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	if err != nil {
		t.Fatalf("WaitForCondition running: %v", err)
	}

	if err := env.engine.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	proj, _, err := env.engine.GetThreadProjection(ctx, tid)
	if err != nil {
		t.Fatalf("GetThreadProjection after Close: %v", err)
	}
	run := findRun(&proj, *sent.RunID)
	if run == nil || run.Status != domain.RunStatusInterrupted {
		t.Fatalf("expected clean Close to settle active run as interrupted, got %+v", run)
	}

	env2 := newOrchestratorTestEnv(t, false)
	delID := env2.createThread("Deleted Guards", false).Thread.ID
	subID := domain.NewNodeID()
	rbReq := domain.NewCommandID()
	if err := env2.engine.updateThread(ctx, delID, func(change *threadChange) error {
		if err := change.emit(domain.EventSubagentUpdated, domain.Subagent{
			ID: subID, ThreadID: delID, Origin: domain.SubagentOriginProviderNative, Status: domain.SubagentStatusRunning, UpdatedAt: change.now,
		}, nil, &subID); err != nil {
			return err
		}
		return change.emit(domain.EventCheckpointRollbackRequested, CheckpointRollbackRequestedPayload{
			RequestID: rbReq, CheckpointID: domain.NewCheckpointID(), RequestedAt: change.now,
		}, nil, nil)
	}); err != nil {
		t.Fatalf("seed thread state: %v", err)
	}
	if _, err := env2.engine.Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: delID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	delProj, _, _ := env2.engine.GetThreadProjection(ctx, delID)
	if delProj.Thread.RollbackRequestID != nil {
		t.Fatal("expected DeleteThread to clear RollbackRequestID")
	}
	if len(delProj.RunningSubagents()) != 0 {
		t.Fatalf("expected DeleteThread to settle running native subagents, got %+v", delProj.Subagents)
	}
	if _, err := env2.engine.Dispatch(ctx, domain.RunInterruptCommand{BaseCommand: domain.BaseCommand{ThreadID: delID}}); !errors.Is(err, ErrThreadDeleted) {
		t.Fatalf("InterruptTurn on deleted thread = %v, want ErrThreadDeleted", err)
	}
	if _, err := env2.engine.Dispatch(ctx, domain.ThreadStopCommand{BaseCommand: domain.BaseCommand{ThreadID: delID}}); !errors.Is(err, ErrThreadDeleted) {
		t.Fatalf("StopThread on deleted thread = %v, want ErrThreadDeleted", err)
	}
	if _, err := env2.engine.Dispatch(ctx, domain.RuntimeRequestRespondCommand{BaseCommand: domain.BaseCommand{ThreadID: delID}, RequestID: domain.NewRuntimeRequestID()}); !errors.Is(err, ErrThreadDeleted) {
		t.Fatalf("RespondRuntimeRequest on deleted thread = %v, want ErrThreadDeleted", err)
	}
	if _, err := env2.engine.Dispatch(ctx, domain.SubagentStopCommand{BaseCommand: domain.BaseCommand{ThreadID: delID}, SubagentID: subID}); !errors.Is(err, ErrThreadDeleted) {
		t.Fatalf("StopSubagent on deleted thread = %v, want ErrThreadDeleted", err)
	}
	if err := env2.engine.IngestProviderEvent(ctx, provider.ProviderEvent{
		Type:     provider.EventRuntimeRequestUpdate,
		ThreadID: delID,
		RuntimeRequest: &domain.RuntimeRequest{
			ID: domain.NewRuntimeRequestID(), ThreadID: delID, Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
		},
	}); err != nil {
		t.Fatalf("IngestProviderEvent on deleted thread: %v", err)
	}
	afterIngest, _, _ := env2.engine.GetThreadProjection(ctx, delID)
	if len(afterIngest.RuntimeRequests) != 0 {
		t.Fatalf("expected IngestProviderEvent ignored for deleted thread, got %+v", afterIngest.RuntimeRequests)
	}
}

func TestForkThreadWorkspaceStrategyAndFailedSubagentRollbackIsolation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, true)
	wtSource := env.createThread("Worktree Source", true)

	isolatedFork, err := env.engine.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: wtSource.Thread.ID, Type: domain.CmdThreadFork},
		SourceThreadID: wtSource.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Workspace:      &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree},
	})
	if err != nil {
		t.Fatalf("ForkThread isolated worktree: %v", err)
	}
	t.Cleanup(func() {
		_, _ = env.engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
			BaseCommand: domain.BaseCommand{ThreadID: isolatedFork.TargetThreadID, Type: domain.CmdThreadDelete},
		})
	})
	if isolatedFork.Projection.Thread.WorktreePath == "" || isolatedFork.Projection.Thread.WorktreePath == wtSource.Thread.WorktreePath {
		t.Fatalf("expected distinct worktree for isolated fork, src=%q fork=%q", wtSource.Thread.WorktreePath, isolatedFork.Projection.Thread.WorktreePath)
	}
	isoRes, err := env.engine.CheckRollbackIsolation(ctx, wtSource.Thread.ID, true)
	if err != nil || !isoRes.Isolated {
		t.Fatalf("expected source worktree still isolated after isolated fork, res=%+v err=%v", isoRes, err)
	}

	rootFork, err := env.engine.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: wtSource.Thread.ID, Type: domain.CmdThreadFork},
		SourceThreadID: wtSource.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Workspace:      &domain.WorkspaceStrategy{Type: "root"},
	})
	if err != nil {
		t.Fatalf("ForkThread root workspace: %v", err)
	}
	if rootFork.Projection.Thread.WorktreePath != "" {
		t.Fatalf("expected root fork to clear WorktreePath, got %q", rootFork.Projection.Thread.WorktreePath)
	}

	rel := domain.ThreadRelationshipSubagent
	parentID := wtSource.Thread.ID
	childID := domain.NewThreadID()
	now := time.Now().UTC()
	if err := env.engine.store.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:           childID,
			ProjectID:    env.project.ID,
			Title:        "Failed Subagent",
			WorktreePath: wtSource.Thread.WorktreePath,
			Lineage: domain.ThreadLineage{
				ParentThreadID:       &parentID,
				RelationshipToParent: &rel,
				RootThreadID:         parentID,
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		Runs:      []domain.Run{{ID: domain.NewRunID(), ThreadID: childID, Ordinal: 1, Status: domain.RunStatusFailed, RequestedAt: now, CompletedAt: &now}},
		UpdatedAt: now,
	}, 1); err != nil {
		t.Fatalf("Upsert failed subagent: %v", err)
	}
	isoRes, err = env.engine.CheckRollbackIsolation(ctx, wtSource.Thread.ID, true)
	if err != nil || !isoRes.Isolated {
		t.Fatalf("expected failed delegated subagent not to block parent rollback, res=%+v err=%v", isoRes, err)
	}
}

func TestCheckpointCaptureParentChainAcrossOrdinalGaps(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, true)
	wt := env.createThread("Ordinal Gap", true)
	tid := wt.Thread.ID

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 1"}})
	r1, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "first",
	})
	if err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *r1.RunID); err != nil {
		t.Fatalf("WaitForRun 1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt.Thread.WorktreePath, "app.txt"), []byte("after run 1\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: "boom"}})
	r2, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second fails",
	})
	if err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *r2.RunID); err != nil {
		t.Fatalf("WaitForRun 2: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 3"}})
	r3, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "third succeeds",
	})
	if err != nil {
		t.Fatalf("SendMessage 3: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *r3.RunID); err != nil {
		t.Fatalf("WaitForRun 3: %v", err)
	}

	proj, _, _ := env.engine.GetThreadProjection(ctx, tid)
	var cp1, cp3 *domain.Checkpoint
	for i := range proj.Checkpoints {
		switch proj.Checkpoints[i].OrdinalWithinScope {
		case 1:
			cp1 = &proj.Checkpoints[i]
		case 3:
			cp3 = &proj.Checkpoints[i]
		}
	}
	if cp1 == nil || cp3 == nil {
		t.Fatalf("expected checkpoints at ordinals 1 and 3, got %+v", proj.Checkpoints)
	}
	cmd := exec.Command("git", "rev-parse", string(cp3.Ref)+"^")
	cmd.Dir = wt.Thread.WorktreePath
	parentOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse parent: %v (%s)", err, string(parentOut))
	}
	if gotParent := strings.TrimSpace(string(parentOut)); gotParent != cp1.CommitSHA {
		t.Fatalf("checkpoint 3 parent = %s, want checkpoint 1 commit %s", gotParent, cp1.CommitSHA)
	}
}

func TestEventSinkSubscriberIsolationAndDropCounter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sink := NewEventSink(st)
	t.Cleanup(sink.Close)
	tid := domain.NewThreadID()
	sub1 := sink.Subscribe(tid)
	sub2 := sink.Subscribe(tid)
	defer sub1.Close()
	defer sub2.Close()

	ev, _ := domain.NewDomainEvent(domain.EventThreadMetadataUpdated, tid, map[string]any{}, time.Now().UTC())
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, Title: "Original"},
		Runs:   []domain.Run{{ID: domain.NewRunID(), ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning}},
	}
	if _, err := sink.Commit(ctx, CommitInput{Events: []domain.DomainEvent{ev}, Projections: []domain.ThreadProjection{proj}}); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	got1 := <-sub1.Events()
	got2 := <-sub2.Events()
	got1.Projection.Runs[0].Status = domain.RunStatusFailed
	if got2.Projection.Runs[0].Status != domain.RunStatusRunning {
		t.Fatalf("subscriber 1 mutation leaked into subscriber 2: %s", got2.Projection.Runs[0].Status)
	}

	overflowSub := sink.Subscribe(tid)
	defer overflowSub.Close()
	for range defaultSubscriberBuffer + 5 {
		sink.publish([]domain.StoredEvent{{Sequence: 1, Event: domain.DomainEvent{ThreadID: tid}}}, nil)
	}
	if overflowSub.Dropped() == 0 {
		t.Fatal("expected Dropped() > 0 when subscriber buffer overflows")
	}
}

func TestInterruptCancelsInFlightStartAndControlWorkerAvoidsStarvation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	tid := env.createThread("Hung Start", false).Thread.ID
	env.engine.worker.Stop()

	sent1, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "first turn",
	})
	if err != nil || sent1.RunID == nil {
		t.Fatalf("SendMessage 1: err=%v runID=%v", err, sent1.RunID)
	}

	started := make(chan struct{})
	cancelled := make(chan struct{})
	startCtx1, cancelStart1 := context.WithCancel(ctx)
	unregister1 := env.engine.worker.registerStartCancel(tid, *sent1.RunID, cancelStart1)
	defer unregister1()

	go func() {
		close(started)
		<-startCtx1.Done()
		close(cancelled)
	}()
	<-started

	interruptCmdID := domain.NewCommandID()
	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{CommandID: interruptCmdID, ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "cancel startup",
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("expected InterruptTurn to cancel in-flight start immediately")
	}

	unregister1()
	env.engine.worker.Start(context.Background())
	if run1, err := env.engine.WaitForRun(ctx, tid, *sent1.RunID); err != nil || run1.Status != domain.RunStatusInterrupted {
		t.Fatalf("WaitForRun 1: run=%+v err=%v", run1, err)
	}

	env.engine.worker.Stop()
	sent2, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second turn",
	})
	if err != nil || sent2.RunID == nil {
		t.Fatalf("SendMessage 2: err=%v runID=%v", err, sent2.RunID)
	}
	startCtx2, cancelStart2 := context.WithCancel(ctx)
	unregister2 := env.engine.worker.registerStartCancel(tid, *sent2.RunID, cancelStart2)
	defer unregister2()

	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{CommandID: interruptCmdID, ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "idempotent retry",
	}); err != nil {
		t.Fatalf("InterruptTurn idempotent retry: %v", err)
	}
	if startCtx2.Err() != nil {
		t.Fatal("idempotent retry of an earlier interrupt must not cancel a newer run's startup")
	}

	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "already terminal run",
	}); err != nil {
		t.Fatalf("InterruptTurn terminal run: %v", err)
	}
	if startCtx2.Err() != nil {
		t.Fatal("interrupt targeting a terminal run must not cancel a newer run's startup")
	}
}

func TestShareSessionClosesZeroRefReplacedSession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	t1 := env.createThread("Source", false).Thread.ID
	t2 := env.createThread("Target", false).Thread.ID
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: env.repoDir}
	model := domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"}

	h1, _, err := env.engine.sessions.EnsureSession(ctx, t1, env.mockAdapter, provider.OpenSessionInput{ThreadID: t1, ModelSelection: model, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureSession t1: %v", err)
	}
	h2, _, err := env.engine.sessions.EnsureSession(ctx, t2, env.mockAdapter, provider.OpenSessionInput{ThreadID: t2, ModelSelection: model, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureSession t2: %v", err)
	}
	if h1.SessionID() == h2.SessionID() {
		t.Fatal("expected distinct initial sessions")
	}

	shared, ok := env.engine.sessions.ShareSession(t1, t2, env.mockAdapter, policy, model.Model)
	if !ok || shared.SessionID() != h1.SessionID() {
		t.Fatalf("ShareSession = (%v, %v), want %s", shared, ok, h1.SessionID())
	}
	env.engine.sessions.mu.RLock()
	_, oldStillRegistered := env.engine.sessions.bySession[h2.SessionID()]
	env.engine.sessions.mu.RUnlock()
	if oldStillRegistered {
		t.Fatal("expected zero-ref replaced session removed and closed")
	}
}

func TestUnconfirmedAnswerRecordsFailureAndDeclinedSteerPreservesModel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	lossy := mock.New(mock.WithInstanceID("lossy-mock"), mock.WithRespondError(errors.New("transport write timeout")))
	if err := env.engine.registry.Register(lossy); err != nil {
		t.Fatalf("Register lossy: %v", err)
	}
	created, err := env.engine.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "Unconfirmed And Steer",
		ModelSelection: domain.ModelSelection{InstanceID: lossy.InstanceID(), Model: "mock-v1"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	tid := created.Thread.ID

	reqID := domain.NewRuntimeRequestID()
	lossy.EnqueueScript(mock.TurnScript{
		Approval: &mock.ApprovalScript{RequestID: reqID, Kind: domain.RequestKindCommand, Prompt: "Run cmd?"},
	})
	sent, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "run approval",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if _, err := env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	}); err != nil {
		t.Fatalf("wait for pending approval: %v", err)
	}
	accept := domain.ApprovalAccept
	if _, err := env.engine.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   reqID,
		Decision:    &accept,
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest: %v", err)
	}
	proj, err := env.engine.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && strings.Contains(p.RuntimeRequests[0].Reason, "Answer delivery not confirmed")
	})
	if err != nil {
		t.Fatalf("wait for unconfirmed answer: %v", err)
	}
	var sawFailedRequestItem bool
	for _, item := range proj.TurnItems {
		if item.RequestID != nil && *item.RequestID == reqID {
			if item.Status != domain.TurnItemStatusFailed || !strings.Contains(item.Reason, "transport write timeout") {
				t.Fatalf("expected request turn item failed with error reason, got %+v", item)
			}
			sawFailedRequestItem = true
		}
	}
	if !sawFailedRequestItem {
		t.Fatalf("expected request turn item for %s in %+v", reqID, proj.TurnItems)
	}
	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cleanup",
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	if _, err := env.engine.WaitForRun(ctx, tid, *sent.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}

	customModel := &domain.ModelSelection{InstanceID: lossy.InstanceID(), Model: "mock-custom-steer"}
	msgID := sent.MessageID
	if err := env.engine.RecordEffectOutcome(ctx, EffectOutcome{
		EffectID:       domain.NewEffectID(),
		ThreadID:       tid,
		Type:           domain.EffectProviderTurnSteer,
		MessageID:      &msgID,
		ModelSelection: customModel,
		SteerDeclined:  true,
	}); err != nil {
		t.Fatalf("RecordEffectOutcome declined steer: %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	var foundSteerRun bool
	for _, run := range proj.Runs {
		if run.ModelSelection.Model == "mock-custom-steer" {
			foundSteerRun = true
			break
		}
	}
	if !foundSteerRun {
		t.Fatalf("expected requeued declined steer to preserve ModelSelection, runs=%+v", proj.Runs)
	}
}

func TestInterruptBeforeTurnStartSkipsProviderAndSettlesInterrupted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	tid := env.createThread("Interrupt Before Start", false).Thread.ID

	env.engine.worker.Stop()
	sent1, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "cancelled before start",
	})
	if err != nil || sent1.RunID == nil {
		t.Fatalf("SendMessage 1: err=%v runID=%v", err, sent1.RunID)
	}
	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cancel before open",
	}); err != nil {
		t.Fatalf("InterruptTurn 1: %v", err)
	}
	env.engine.worker.Start(context.Background())

	run1, err := env.engine.WaitForRun(ctx, tid, *sent1.RunID)
	if err != nil {
		t.Fatalf("WaitForRun 1: %v", err)
	}
	if run1.Status != domain.RunStatusInterrupted {
		t.Fatalf("run1 status = %s, want interrupted", run1.Status)
	}
	if calls := env.mockAdapter.StartCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 provider StartTurn calls, got %d", len(calls))
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 2 ok"}})
	sent2, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "establish live session",
	})
	if err != nil || sent2.RunID == nil {
		t.Fatalf("SendMessage 2: err=%v runID=%v", err, sent2.RunID)
	}
	if run2, err := env.engine.WaitForRun(ctx, tid, *sent2.RunID); err != nil || run2.Status != domain.RunStatusCompleted {
		t.Fatalf("WaitForRun 2: run=%+v err=%v", run2, err)
	}

	env.engine.worker.Stop()
	sent3, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "cancelled before start on live session",
	})
	if err != nil || sent3.RunID == nil {
		t.Fatalf("SendMessage 3: err=%v runID=%v", err, sent3.RunID)
	}
	if _, err := env.engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cancel before turn 3",
	}); err != nil {
		t.Fatalf("InterruptTurn 3: %v", err)
	}
	env.engine.worker.Start(context.Background())

	run3, err := env.engine.WaitForRun(ctx, tid, *sent3.RunID)
	if err != nil {
		t.Fatalf("WaitForRun 3: %v", err)
	}
	if run3.Status != domain.RunStatusInterrupted {
		t.Fatalf("run3 status = %s, want interrupted", run3.Status)
	}
	if calls := env.mockAdapter.StartCalls(); len(calls) != 1 {
		t.Fatalf("expected exactly 1 provider StartTurn call (turn 2 only), got %d", len(calls))
	}
}

func TestWorktreeHandoffWithoutAContinuationStartsTheReleasedQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	env := newOrchestratorTestEnv(t, true)
	tid := env.createThread("Handoff", false).Thread.ID
	deferred, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:         "run after the move",
		DispatchMode: domain.DispatchMode{Type: domain.DispatchDeferStart},
	})
	if err != nil || deferred.RunID == nil {
		t.Fatalf("SendMessage defer_start: res=%+v err=%v", deferred, err)
	}

	res, err := env.engine.HandoffThreadToWorktree(ctx, WorktreeHandoffInput{ThreadID: tid, Branch: "handoff"})
	if err != nil || res.WorktreePath == "" {
		t.Fatalf("HandoffThreadToWorktree: res=%+v err=%v", res, err)
	}
	run, err := env.engine.WaitForRun(ctx, tid, *deferred.RunID)
	if err != nil || run.Status != domain.RunStatusCompleted {
		t.Fatalf("the released prompt should run in the worktree, got status=%s held=%v err=%v", run.Status, run.QueueHeld, err)
	}
}
