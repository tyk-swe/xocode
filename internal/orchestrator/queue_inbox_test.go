package orchestrator

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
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

	// Edit q1 with idempotent CommandID.
	editCmd := domain.QueuedRunEditCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Type:      domain.CmdQueuedRunEdit,
		},
		RunID: *q1.RunID,
		Text:  "edited follow-up one",
	}
	if _, err := env.engine.EditQueuedRun(ctx, editCmd); err != nil {
		t.Fatalf("EditQueuedRun: %v", err)
	}
	if _, err := env.engine.EditQueuedRun(ctx, editCmd); err != nil {
		t.Fatalf("EditQueuedRun idempotent replay: %v", err)
	}

	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	msgQ1 := findMessage(&proj, q1.MessageID)
	if msgQ1 == nil || msgQ1.Text != "edited follow-up one" {
		t.Fatalf("expected edited message text, got %+v", msgQ1)
	}

	// Cancel q2 and verify it disappears from VisibleTurnItems and decrements QueuedRunCount.
	if _, err := env.engine.CancelQueuedRun(ctx, domain.QueuedRunCancelCommand{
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

	// Promote q1 to steer active run 1.
	if _, err := env.engine.PromoteQueuedRunToSteer(ctx, domain.QueuedRunPromoteToSteerCommand{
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

	// Pure policy check: promoting to steer when provider lacks SupportsActiveSteering fails cleanly.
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

	if _, err := env.engine.PromoteQueuedRunToSteer(ctx, domain.QueuedRunPromoteToSteerCommand{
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

	// Verify handleProviderTurnSteer declines once the target run is terminal, and that
	// reporting the terminal steer failure preserves and delivers the message on a fresh run.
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

	// Rename thread and reject blank title.
	if _, err := env.engine.RenameThread(ctx, RenameThreadInput{ThreadID: tid, Title: "   "}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected ErrCommandRejected for empty title, got %v", err)
	}
	if _, err := env.engine.RenameThread(ctx, RenameThreadInput{ThreadID: tid, Title: "  Renamed Thread  "}); err != nil {
		t.Fatalf("RenameThread: %v", err)
	}

	// Pin and unpin thread.
	if _, err := env.engine.SetThreadPinned(ctx, SetThreadPinnedInput{ThreadID: tid, Pinned: true}); err != nil {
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

	if _, err := env.engine.SetThreadPinned(ctx, SetThreadPinnedInput{ThreadID: tid, Pinned: false}); err != nil {
		t.Fatalf("SetThreadPinned(false): %v", err)
	}
	proj, _, _ = env.engine.GetThreadProjection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.Pinned || shell.PinnedAt != nil {
		t.Fatalf("expected unpinned shell, got pinned=%v at=%v", shell.Pinned, shell.PinnedAt)
	}

	// Settle thread -> sending a new message automatically un-settles it.
	if _, err := env.engine.SetThreadSettled(ctx, SetThreadSettledInput{ThreadID: tid, Settled: true}); err != nil {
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

	// MarkThreadRead clears unseen completion without bumping UpdatedAt.
	if _, err := env.engine.MarkThreadRead(ctx, tid); err != nil {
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

	// Verify auto-unsettle on pending approval, pending user input, and run failure via ApplyEvent.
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

	// Two threads sharing the main checkout -> NOT isolated.
	thread1 := env.createThread("Shared Checkout 1", false)
	_ = env.createThread("Shared Checkout 2", false)
	tid := thread1.Thread.ID

	if shell := domain.BuildThreadShell(thread1); shell.UsesIsolatedWorktree || shell.IsIsolatedWorktree() {
		t.Fatalf("expected non-worktree thread to report UsesIsolatedWorktree=false")
	}

	// Turn 1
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

	// Turn 2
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

	// RestoreFiles: true MUST be rejected on a shared checkout.
	_, err = env.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: cp1ID,
		RestoreFiles: true,
	}, WithRequireWorktree(true))
	if !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		t.Fatalf("expected ErrSharedWorkspace when RestoreFiles=true on shared checkout, got %v", err)
	}

	// RestoreFiles: false ("Revert and keep changes") succeeds cleanly and keeps workspace files!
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

	refs, err := env.engine.checkpoints.ListRefs(ctx, env.repoDir, string(tid))
	if err != nil {
		t.Fatalf("ListRefs after conversation-only rollback: %v", err)
	}
	if len(refs) != 2 || refs[0].Ordinal != 0 || refs[1].Ordinal != 1 {
		t.Fatalf("expected rolled-back ref ordinal 2 pruned, got %+v", refs)
	}

	// Isolated worktree thread reports UsesIsolatedWorktree=true.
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
