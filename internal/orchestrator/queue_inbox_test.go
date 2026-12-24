package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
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
	check.NoError(t, err, "store.Open")

	mockAdapter := mock.New()
	reg := provider.NewRegistry()
	check.NoError(t, reg.Register(mockAdapter), "register mock adapter")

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
	check.NoError(t, err, "NewEngine")
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = engine.Close(closeCtx)
		_ = st.Close()
	})

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Test Repo",
		WorkspaceRoot: workspace,
	})
	check.NoError(t, err, "AddProject")

	return &orchestratorTestEnv{
		t:           t,
		engine:      engine,
		mockAdapter: mockAdapter,
		project:     proj,
		repoDir:     workspace,
	}
}

func (env *orchestratorTestEnv) dispatch(ctx context.Context, command domain.Command) {
	env.t.Helper()
	if _, err := env.engine.Dispatch(ctx, command); err != nil {
		env.t.Fatalf("dispatch %T: %v", command, err)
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
	check.NoError(t, os.WriteFile(filepath.Join(dir, "app.txt"), []byte("baseline\n"), 0o644), "write app.txt")
	run("add", "app.txt")
	run("commit", "-m", "initial")
}

func (env *orchestratorTestEnv) createThread(title string, createWorktree bool) domain.ThreadProjection {
	env.t.Helper()
	proj, err := env.engine.Threads.CreateThread(context.Background(), CreateThreadInput{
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

	first, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "initial prompt",
	})
	if err != nil || first.RunID == nil {
		t.Fatalf("send first message: %v (runID=%v)", err, first.RunID)
	}

	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	check.NoError(t, err, "wait for running provider turn")

	q1, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "draft follow-up one",
		ExplicitQueue: true,
	})
	if err != nil || q1.RunID == nil {
		t.Fatalf("queue q1: %v", err)
	}
	q2, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "draft follow-up two",
		ExplicitQueue: true,
	})
	if err != nil || q2.RunID == nil {
		t.Fatalf("queue q2: %v", err)
	}

	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("get projection: %v", err)
	}
	if shell := domain.BuildThreadShell(proj); shell.QueuedRunCount != 2 {
		t.Fatalf("expected 2 queued runs, got %d", shell.QueuedRunCount)
	}

	editCmd := domain.QueuedRunEditCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunEdit),
		RunID:       *q1.RunID,
		Text:        "edited follow-up one",
	}
	env.dispatch(ctx, editCmd)
	env.dispatch(ctx, editCmd)

	proj = env.projection(ctx, tid)
	msgQ1 := findMessage(&proj, q1.MessageID)
	if msgQ1 == nil || msgQ1.Text != "edited follow-up one" {
		t.Fatalf("expected edited message text, got %+v", msgQ1)
	}

	env.dispatch(ctx, domain.QueuedRunCancelCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunCancel},
		RunID:       *q2.RunID,
	})

	proj = env.projection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.QueuedRunCount != 1 {
		t.Fatalf("expected 1 queued run after cancel, got %d", shell.QueuedRunCount)
	}
	for _, vis := range proj.VisibleTurnItems {
		if vis.Item.RunID != nil && *vis.Item.RunID == *q2.RunID {
			t.Fatalf("cancelled queued run %s should be hidden from VisibleTurnItems", *q2.RunID)
		}
	}

	env.dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: *q1.RunID,
		TargetRunID: *first.RunID,
	})

	finalRun, err := env.engine.Runs.WaitForRun(ctx, tid, *first.RunID)
	check.NoError(t, err, "WaitForRun")
	if finalRun.Status != domain.RunStatusCompleted {
		t.Fatalf("expected run 1 completed after promoted steer, got %s", finalRun.Status)
	}

	steers := env.mockAdapter.SteerCalls()
	if len(steers) != 1 || steers[0].Message.Text != "edited follow-up one" {
		t.Fatalf("expected mock adapter to receive promoted steer text, got %+v", steers)
	}

	proj = env.projection(ctx, tid)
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

	check.NoError(t, edit(images, image), "expected images up to the total limit to be accepted, got ")
	proj.Messages[0].Attachments = []domain.ChatAttachment{{Kind: domain.AttachmentKindFile, Size: domain.MaxFileAttachmentTotalBytes}}
	if err := edit(1, file); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("a queued edit exceeded the combined file limit: %v", err)
	}
	proj.Messages[0].Attachments = nil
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

	first, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "run one",
	})
	if err != nil || first.RunID == nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	check.NoError(t, err, "wait for running provider turn")

	queued, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:   domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:          "must not disappear",
		ExplicitQueue: true,
	})
	if err != nil || queued.RunID == nil {
		t.Fatalf("SendMessage queued: %v", err)
	}

	env.dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: *queued.RunID,
		TargetRunID: *first.RunID,
	})

	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID == *first.RunID && r.Status == domain.RunStatusCompleted {
				return true
			}
		}
		return false
	})
	check.NoError(t, err, "wait for first run completion")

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
	steerErr := env.engine.Runs.handleProviderTurnSteer(ctx, eff)
	if !errors.Is(steerErr, provider.ErrSteerDeclined) {
		t.Fatalf("expected ErrSteerDeclined for completed run, got %v", steerErr)
	}
	env.engine.worker.reportTerminalEffectFailure(ctx, eff, steerErr)
	env.engine.worker.Wake()

	proj, err := env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID != *first.RunID && r.ID != *queued.RunID && r.UserMessageID == msgID && r.Status == domain.RunStatusCompleted {
				return true
			}
		}
		return false
	})
	check.NoError(t, err, "expected declined promoted steer message to be recovered and completed")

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
	check.NoError(t, err, "DecideQueuedRunPromoteToSteer #1")
	d2, err := CommandPolicy{}.DecideQueuedRunPromoteToSteer(proj, cmd, mock.DefaultCapabilities(), now)
	check.NoError(t, err, "DecideQueuedRunPromoteToSteer #2")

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
	env.dispatch(ctx, domain.ThreadMetadataUpdateCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Title: new("  Renamed Thread  ")})

	env.dispatch(ctx, domain.ThreadPinSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Pinned: true})
	proj := env.projection(ctx, tid)
	shell := domain.BuildThreadShell(proj)
	if shell.Title != "Renamed Thread" {
		t.Fatalf("expected renamed title, got %q", shell.Title)
	}
	if !shell.Pinned || shell.PinnedAt == nil {
		t.Fatalf("expected pinned shell with timestamp, got pinned=%v at=%v", shell.Pinned, shell.PinnedAt)
	}

	env.dispatch(ctx, domain.ThreadPinSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Pinned: false})
	proj = env.projection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.Pinned || shell.PinnedAt != nil {
		t.Fatalf("expected unpinned shell, got pinned=%v at=%v", shell.Pinned, shell.PinnedAt)
	}

	env.dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}, Settled: true})
	proj = env.projection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); !shell.Settled || shell.SettledAt == nil {
		t.Fatalf("expected settled thread, got settled=%v at=%v", shell.Settled, shell.SettledAt)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	sendRes, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "wake up thread",
	})
	if err != nil || sendRes.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}

	proj = env.projection(ctx, tid)
	if shell := domain.BuildThreadShell(proj); shell.Settled || shell.SettledAt != nil {
		t.Fatalf("expected sending a message to auto-unsettle thread, got settled=%v", shell.Settled)
	}

	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *sendRes.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}
	proj = env.projection(ctx, tid)
	shell = domain.BuildThreadShell(proj)
	if !shell.HasUnseenCompletion || shell.StatusPill() != domain.StatusPillDone {
		t.Fatalf("expected unseen completion Done pill, got unseen=%v pill=%q", shell.HasUnseenCompletion, shell.StatusPill())
	}
	updatedBeforeRead := proj.UpdatedAt

	env.dispatch(ctx, domain.ThreadReadMarkCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}})
	proj = env.projection(ctx, tid)
	shell = domain.BuildThreadShell(proj)
	if shell.HasUnseenCompletion || shell.StatusPill() != domain.StatusPillNone {
		t.Fatalf("expected MarkThreadRead to clear Done pill, got unseen=%v pill=%q", shell.HasUnseenCompletion, shell.StatusPill())
	}
	if !proj.UpdatedAt.Equal(updatedBeforeRead) {
		t.Fatalf("MarkThreadRead should not change UpdatedAt: before=%v after=%v", updatedBeforeRead, proj.UpdatedAt)
	}

	now := time.Now().UTC()
	settleEv, _ := domain.NewDomainEvent(domain.EventThreadSettledUpdated, tid, ThreadSettledUpdatedPayload{Settled: true, SettledAt: &now}, now)
	check.NoError(t, ApplyEvent(&proj, settleEv), "ApplyEvent settle")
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
	check.NoError(t, ApplyEvent(&proj, approvalEv), "ApplyEvent approval")
	if proj.Thread.SettledAt != nil {
		t.Fatal("expected pending approval to auto-unsettle thread")
	}

	check.NoError(t, ApplyEvent(&proj, settleEv), "ApplyEvent re-settle")
	failTime := now.Add(2 * time.Second)
	failEv, _ := domain.NewDomainEvent(domain.EventRunUpdated, tid, domain.Run{
		ID:          domain.NewRunID(),
		ThreadID:    tid,
		Ordinal:     99,
		Status:      domain.RunStatusFailed,
		RequestedAt: failTime,
		CompletedAt: &failTime,
	}, failTime)
	check.NoError(t, ApplyEvent(&proj, failEv), "ApplyEvent fail")
	if proj.Thread.SettledAt != nil {
		t.Fatal("expected failed run to auto-unsettle thread")
	}
}

func TestThreadSearchRanksMetadataBeforeMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newOrchestratorTestEnv(t, false)
	title := env.createThread("Release notes", false).Thread
	branch := env.createThread("Build", false).Thread
	check.NoError(t, env.engine.Threads.SyncThreadBranch(ctx, branch.ID, branch.WorktreePath, branch.Branch, "release-candidate"), "sync branch")
	pr := env.createThread("Review", false).Thread
	check.NoError(t, env.engine.store.ThreadLinks().UpsertPullRequest(ctx, pr.ID, domain.ThreadLinkedPullRequest{
		Host: "example.org", Repository: "org/repo", Number: 42, Title: "Release fixes",
	}), "link pull request")
	message := env.createThread("Discuss", false).Thread
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(message.ID, domain.CmdMessageDispatch),
		Text:        strings.Repeat("界", 260) + "Release plan",
	})
	check.NoError(t, err, "send")
	_, err = env.engine.Runs.WaitForRun(ctx, message.ID, *sent.RunID)
	check.NoError(t, err, "wait for run")

	search := func(query string, limit int) []ThreadSearchMatch {
		t.Helper()
		matches, err := env.engine.Threads.SearchThreads(ctx, query, env.project.ID, limit)
		check.NoError(t, err, "search")
		return matches
	}
	matches := search("RELEASE", 10)
	want := []domain.ThreadID{title.ID, branch.ID, pr.ID, message.ID}
	if len(matches) != len(want) {
		t.Fatalf("expected title, branch, PR and message, got %+v", matches)
	}
	for i, match := range matches {
		if match.ThreadID != want[i] || !strings.Contains(strings.ToLower(match.Snippet), "release") {
			t.Fatalf("unexpected match at rank %d: %+v", i, match)
		}
	}
	if got := search("#42", 1); len(got) != 1 || got[0].ThreadID != pr.ID {
		t.Fatalf("search by PR number: %+v", got)
	}
	if got := search(env.project.Title, 2); len(got) != 2 || got[0].Source != "project" {
		t.Fatalf("search by project with limit: %+v", got)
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
	res1, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "first turn",
	})
	if err != nil || res1.RunID == nil {
		t.Fatalf("turn 1 send: %v", err)
	}
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *res1.RunID); err != nil {
		t.Fatalf("wait turn 1: %v", err)
	}
	check.NoError(t, os.WriteFile(filepath.Join(env.repoDir, "app.txt"), []byte("v1\n"), 0o644), "write v1")

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 2 ok"}})
	res2, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second turn",
	})
	if err != nil || res2.RunID == nil {
		t.Fatalf("turn 2 send: %v", err)
	}
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *res2.RunID); err != nil {
		t.Fatalf("wait turn 2: %v", err)
	}
	check.NoError(t, os.WriteFile(filepath.Join(env.repoDir, "app.txt"), []byte("v2-keep-me\n"), 0o644), "write v2")

	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, tid)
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

	_, err = env.engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: cp1ID,
		RestoreFiles: true,
	}, WithRequireWorktree(true))
	if !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		t.Fatalf("expected ErrSharedWorkspace when RestoreFiles=true on shared checkout, got %v", err)
	}

	_, err = env.engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
		CheckpointID: cp1ID,
		RestoreFiles: false,
	})
	check.NoError(t, err, "RollbackToCheckpoint(RestoreFiles=false)")

	proj, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return p.Thread.RollbackRequestID == nil && p.Thread.RollbackFailure == nil && findRun(&p, *res2.RunID).Status == domain.RunStatusRolledBack
	})
	check.NoError(t, err, "wait for rollback completion")
	if matches, err := env.engine.Threads.SearchThreads(ctx, "second turn", env.project.ID, 10); err != nil || len(matches) != 0 {
		t.Fatalf("search after rollback: %+v err=%v", matches, err)
	}

	content, err := os.ReadFile(filepath.Join(env.repoDir, "app.txt"))
	check.NoError(t, err, "read app.txt")
	if string(content) != "v2-keep-me\n" {
		t.Fatalf("expected workspace file untouched on RestoreFiles=false, got %q", string(content))
	}

	for _, vis := range proj.VisibleTurnItems {
		if vis.Item.RunID != nil && *vis.Item.RunID == *res2.RunID {
			t.Fatalf("rolled-back run %s should be excluded from VisibleTurnItems", *res2.RunID)
		}
	}

	check.NoError(t, env.engine.WaitThreadSettled(ctx, tid), "wait for rollback cleanup")
	refs, err := env.engine.Checkpoints.checkpoints.ListRefs(ctx, env.repoDir, string(tid))
	check.NoError(t, err, "ListRefs after conversation-only rollback")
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
		if _, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: threadID},
			Text:        text,
		}); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
		for {
			proj, found, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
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

	forked, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: source.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "run", RunID: first.ID},
	})
	check.NoError(t, err, "ForkThread")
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
	created, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "Drop recovery",
		ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "hold"},
	})
	check.NoError(t, err, "CreateThread")
	tid := created.Thread.ID
	runningProj, err := env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusRunning
	})
	check.NoError(t, err, "WaitForCondition running")
	runID := runningProj.Runs[0].ID

	waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
	defer waitCancel()
	type waitResult struct {
		run domain.Run
		err error
	}
	resCh := make(chan waitResult, 1)
	go func() {
		r, err := env.engine.Runs.WaitForRun(waitCtx, tid, runID)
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
	check.NoError(t, env.engine.store.Projections().Upsert(ctx, completed, 999), "Projections.Upsert completed")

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
	check.NoError(t, env.engine.Runtime.registry.Register(other), "Register other")
	tid := env.createThread("Validation", false).Thread.ID

	if _, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "   ",
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected empty message rejected, got %v", err)
	}

	tooMany := slices.Repeat([]domain.ChatAttachment{{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "a.txt", Size: 1}}, domain.MaxAttachmentsPerMessage+1)
	if _, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "files",
		Attachments: tooMany,
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("expected attachment limit rejection, got %v", err)
	}

	if _, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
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
	deferred, err := env.engine.Runs.SendMessage(ctx, deferredCmd)
	if err != nil || deferred.RunID == nil {
		t.Fatalf("SendMessage defer_start: res=%+v err=%v", deferred, err)
	}
	if deferred.DispatchMode.Type != domain.DispatchDeferStart {
		t.Fatalf("DispatchMode = %s, want defer_start", deferred.DispatchMode.Type)
	}
	proj := env.projection(ctx, tid)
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

	replay, err := env.engine.Runs.SendMessage(ctx, deferredCmd)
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
	sw1, err := env.engine.Transfers.SwitchProvider(ctx, switchCmd)
	check.NoError(t, err, "SwitchProvider")
	sw2, err := env.engine.Transfers.SwitchProvider(ctx, switchCmd)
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
	chunks := make([]string, 100)
	for i := range chunks {
		chunks[i] = fmt.Sprintf("part %d ", i)
	}
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: chunks})
	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "do work",
	})
	if err != nil || sent.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *sent.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}

	events, err := env.engine.store.Events().Read(ctx, store.EventQuery{ThreadID: tid, EventType: domain.EventMessageUpdated})
	check.NoError(t, err, "read message events")
	var deltas []string
	for _, event := range events {
		update, err := decodePayload[MessageUpdatedPayload](event.Event)
		check.NoError(t, err, "decode message")
		if update.AppendDelta {
			deltas = append(deltas, update.Message.Text)
		}
	}
	if !slices.Equal(deltas, chunks) {
		t.Fatalf("persisted reply chunks out of order or missing: %q", deltas)
	}

	stored, ok, err := env.engine.Threads.GetThreadProjection(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
	}
	rebuilt, ok, err := env.engine.Threads.RebuildThreadProjection(ctx, tid)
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
	check.NoError(t, err, "store.Open")
	t.Cleanup(func() { _ = st.Close() })

	adapter := mock.New()
	reg := provider.NewRegistry()
	_ = reg.Register(adapter)
	eng, err := NewEngine(EngineConfig{Store: st, Registry: reg, DisableCheckpoints: true, WorkerPollInterval: 10 * time.Millisecond})
	check.NoError(t, err, "NewEngine")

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
	check.NoError(t, err, "Start retry after failed Start should succeed")
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	if summary.RetiredEffects < 1 {
		t.Fatalf("expected unsettled rollback effect retired, got %+v", summary)
	}
	eff, _, _ := st.Outbox().Get(ctx, rbEffID)
	if eff.Status != domain.OutboxStatusCancelled {
		t.Fatalf("rollback effect status = %s, want cancelled", eff.Status)
	}
	proj, _, _ := eng.Threads.GetThreadProjection(ctx, tid)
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
	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "wait until close",
	})
	if err != nil || sent.RunID == nil {
		t.Fatalf("SendMessage: %v", err)
	}
	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	check.NoError(t, err, "WaitForCondition running")

	check.NoError(t, env.engine.Close(ctx), "Close")
	proj, _, err := env.engine.Threads.GetThreadProjection(ctx, tid)
	check.NoError(t, err, "GetThreadProjection after Close")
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
	delProj, _, _ := env2.engine.Threads.GetThreadProjection(ctx, delID)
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
	if err := env2.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
		Type:     provider.EventRuntimeRequestUpdate,
		ThreadID: delID,
		RuntimeRequest: &domain.RuntimeRequest{
			ID: domain.NewRuntimeRequestID(), ThreadID: delID, Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending,
		},
	}); err != nil {
		t.Fatalf("IngestProviderEvent on deleted thread: %v", err)
	}
	afterIngest, _, _ := env2.engine.Threads.GetThreadProjection(ctx, delID)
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

	isolatedFork, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: wtSource.Thread.ID, Type: domain.CmdThreadFork},
		SourceThreadID: wtSource.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Workspace:      &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree},
	})
	check.NoError(t, err, "ForkThread isolated worktree")
	t.Cleanup(func() {
		_, _ = env.engine.Dispatch(context.Background(), domain.ThreadDeleteCommand{
			BaseCommand: domain.BaseCommand{ThreadID: isolatedFork.TargetThreadID, Type: domain.CmdThreadDelete},
		})
	})
	if isolatedFork.Projection.Thread.WorktreePath == "" || isolatedFork.Projection.Thread.WorktreePath == wtSource.Thread.WorktreePath {
		t.Fatalf("expected distinct worktree for isolated fork, src=%q fork=%q", wtSource.Thread.WorktreePath, isolatedFork.Projection.Thread.WorktreePath)
	}
	isoRes, err := env.engine.Checkpoints.CheckRollbackIsolation(ctx, wtSource.Thread.ID, true)
	if err != nil || !isoRes.Isolated {
		t.Fatalf("expected source worktree still isolated after isolated fork, res=%+v err=%v", isoRes, err)
	}

	rootFork, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.BaseCommand{ThreadID: wtSource.Thread.ID, Type: domain.CmdThreadFork},
		SourceThreadID: wtSource.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Workspace:      &domain.WorkspaceStrategy{Type: "root"},
	})
	check.NoError(t, err, "ForkThread root workspace")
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
	isoRes, err = env.engine.Checkpoints.CheckRollbackIsolation(ctx, wtSource.Thread.ID, true)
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
	r1, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "first",
	})
	check.NoError(t, err, "SendMessage 1")
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *r1.RunID); err != nil {
		t.Fatalf("WaitForRun 1: %v", err)
	}
	check.NoError(t, os.WriteFile(filepath.Join(wt.Thread.WorktreePath, "app.txt"), []byte("after run 1\n"), 0o644), "write app.txt")

	env.mockAdapter.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: "boom"}})
	r2, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second fails",
	})
	check.NoError(t, err, "SendMessage 2")
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *r2.RunID); err != nil {
		t.Fatalf("WaitForRun 2: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 3"}})
	r3, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "third succeeds",
	})
	check.NoError(t, err, "SendMessage 3")
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *r3.RunID); err != nil {
		t.Fatalf("WaitForRun 3: %v", err)
	}

	proj := env.projection(ctx, tid)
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
	check.NoError(t, err, "store.Open")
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

func TestEventSinkAsyncPublishOrderingIsolationAndShutdown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	check.NoError(t, err, "store.Open")
	t.Cleanup(func() { _ = st.Close() })

	sink := NewEventSink(st)
	t.Cleanup(sink.Close)

	var wakeCount atomic.Int64
	sink.SetWakeCallback(func() {
		wakeCount.Add(1)
	})

	const (
		threadCount    = 4
		batchesPerThd  = 10
		eventsPerBatch = 4
		totalEvents    = threadCount * batchesPerThd * eventsPerBatch
		totalBatches   = threadCount * batchesPerThd
	)

	threadIDs := make([]domain.ThreadID, threadCount)
	threadSubs := make([]*Subscription, threadCount)
	for i := range threadCount {
		threadIDs[i] = domain.NewThreadID()
		threadSubs[i] = sink.Subscribe(threadIDs[i])
	}
	globalAll1 := sink.SubscribeAll()
	globalAll2 := sink.SubscribeAll()
	globalProj1 := sink.subscribe("", committedProjections)
	globalProj2 := sink.subscribe("", committedProjections)

	type subResult struct {
		count     int
		badOrder  bool
		leakedMut bool
	}

	consume := func(sub *Subscription, mutate bool) <-chan subResult {
		out := make(chan subResult, 1)
		go func() {
			var res subResult
			var prevSeq int64
			for ev := range sub.Events() {
				res.count++
				if ev.Sequence <= prevSeq {
					res.badOrder = true
				}
				prevSeq = ev.Sequence
				if ev.Projection != nil && len(ev.Projection.Runs) > 0 && len(ev.Projection.Messages) > 0 {
					if mutate {
						ev.Projection.Runs[0].Status = domain.RunStatusFailed
						ev.Projection.Messages[0].Text = "mutated"
					} else if ev.Projection.Runs[0].Status != domain.RunStatusRunning || ev.Projection.Messages[0].Text != "original" {
						res.leakedMut = true
					}
				}
			}
			out <- res
		}()
		return out
	}

	globalAll1Res := consume(globalAll1, true)
	globalAll2Res := consume(globalAll2, false)
	globalProj1Res := consume(globalProj1, true)
	globalProj2Res := consume(globalProj2, false)
	threadRes := make([]<-chan subResult, threadCount)
	for i := range threadCount {
		threadRes[i] = consume(threadSubs[i], false)
	}

	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	churnWG.Add(1)
	go func() {
		defer churnWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopChurn:
				return
			default:
				sub := sink.Subscribe(threadIDs[i%threadCount])
				sub.Close()
				all := sink.SubscribeAll()
				all.Close()
			}
		}
	}()

	now := time.Now().UTC()
	var commitWG sync.WaitGroup
	commitErrs := make(chan error, threadCount)
	for i := range threadCount {
		commitWG.Add(1)
		go func(tid domain.ThreadID, idx int) {
			defer commitWG.Done()
			for b := range batchesPerThd {
				events := make([]domain.DomainEvent, 0, eventsPerBatch)
				for e := range eventsPerBatch {
					ev, err := domain.NewDomainEvent(domain.EventMessageUpdated, tid, map[string]any{"batch": b, "event": e}, now)
					if err != nil {
						commitErrs <- err
						return
					}
					events = append(events, ev)
				}
				proj := domain.ThreadProjection{
					Thread:   domain.AppThread{ID: tid, Title: fmt.Sprintf("thread-%d", idx)},
					Runs:     []domain.Run{{ID: domain.NewRunID(), ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning}},
					Messages: []domain.ConversationMessage{{ID: domain.MessageID(fmt.Sprintf("m-%d-%d", idx, b)), ThreadID: tid, Text: "original"}},
				}
				input := CommitInput{
					Events:      events,
					Projections: []domain.ThreadProjection{proj},
				}
				if b == 0 {
					input.Effects = []domain.PendingOutboxEffect{{
						ID:        domain.NewEffectID(),
						CommandID: domain.NewCommandID(),
						ThreadID:  tid,
						Request:   domain.OutboxEffectRequest{Type: domain.EffectThreadTitleGenerate},
					}}
				}
				if _, err := sink.Commit(ctx, input); err != nil {
					commitErrs <- err
					return
				}
			}
		}(threadIDs[i], i)
	}

	commitWG.Wait()
	close(stopChurn)
	churnWG.Wait()
	close(commitErrs)
	for err := range commitErrs {
		t.Fatalf("concurrent Commit failed: %v", err)
	}

	sink.Close()
	sink.Close()

	assertSub := func(name string, sub *Subscription, got subResult, wantCount int) {
		t.Helper()
		if got.count != wantCount {
			t.Fatalf("%s received %d events, want %d (dropped=%d)", name, got.count, wantCount, sub.Dropped())
		}
		if got.badOrder {
			t.Fatalf("%s observed non-monotonic Sequence ordering", name)
		}
		if got.leakedMut {
			t.Fatalf("%s observed leaked projection mutation from another subscriber", name)
		}
		if sub.Dropped() != 0 {
			t.Fatalf("%s dropped %d events, want 0", name, sub.Dropped())
		}
	}

	assertSub("globalAll1", globalAll1, <-globalAll1Res, totalEvents)
	assertSub("globalAll2", globalAll2, <-globalAll2Res, totalEvents)
	assertSub("globalProj1", globalProj1, <-globalProj1Res, totalBatches)
	assertSub("globalProj2", globalProj2, <-globalProj2Res, totalBatches)
	for i := range threadCount {
		assertSub(fmt.Sprintf("threadSub[%d]", i), threadSubs[i], <-threadRes[i], batchesPerThd*eventsPerBatch)
	}
	if wakeCount.Load() < threadCount {
		t.Fatalf("wake callback called %d times, want at least %d", wakeCount.Load(), threadCount)
	}
}

func TestInterruptCancelsInFlightStartAndControlWorkerAvoidsStarvation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	tid := env.createThread("Hung Start", false).Thread.ID
	env.engine.worker.Stop()

	sent1, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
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
	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{CommandID: interruptCmdID, ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "cancel startup",
	})
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("expected InterruptTurn to cancel in-flight start immediately")
	}

	unregister1()
	env.engine.worker.Start(context.Background())
	if run1, err := env.engine.Runs.WaitForRun(ctx, tid, *sent1.RunID); err != nil || run1.Status != domain.RunStatusInterrupted {
		t.Fatalf("WaitForRun 1: run=%+v err=%v", run1, err)
	}

	env.engine.worker.Stop()
	sent2, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "second turn",
	})
	if err != nil || sent2.RunID == nil {
		t.Fatalf("SendMessage 2: err=%v runID=%v", err, sent2.RunID)
	}
	startCtx2, cancelStart2 := context.WithCancel(ctx)
	unregister2 := env.engine.worker.registerStartCancel(tid, *sent2.RunID, cancelStart2)
	defer unregister2()

	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{CommandID: interruptCmdID, ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "idempotent retry",
	})
	if startCtx2.Err() != nil {
		t.Fatal("idempotent retry of an earlier interrupt must not cancel a newer run's startup")
	}

	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		RunID:       *sent1.RunID,
		Reason:      "already terminal run",
	})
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
	check.NoError(t, err, "EnsureSession t1")
	h2, _, err := env.engine.sessions.EnsureSession(ctx, t2, env.mockAdapter, provider.OpenSessionInput{ThreadID: t2, ModelSelection: model, RuntimePolicy: policy})
	check.NoError(t, err, "EnsureSession t2")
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

type stubToolGateway struct {
	grants  int
	revoked []domain.ProviderSessionID
}

func (g *stubToolGateway) Grant(req ToolGrantRequest) (provider.ToolServer, bool) {
	g.grants++
	return provider.ToolServer{
		URL:    "http://127.0.0.1:41234/mcp",
		Token:  fmt.Sprintf("tok-%d", g.grants),
		Bridge: []string{"/bin/xocode", "mcp-bridge"},
	}, true
}

func (g *stubToolGateway) Revoke(id domain.ProviderSessionID) {
	g.revoked = append(g.revoked, id)
}

type acpOpenCaptureAdapter struct {
	*mock.Adapter
	gotTools *provider.ToolServer
	openErr  error
}

func (a *acpOpenCaptureAdapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	a.gotTools = input.Tools
	if a.openErr != nil {
		return nil, a.openErr
	}
	return a.Adapter.OpenSession(ctx, input)
}

func TestEnsureSessionPreGrantsACPToolsAndRevokesOnOpenError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	gateway := &stubToolGateway{}
	env.engine.sessions.tools = gateway

	acpAdapter := &acpOpenCaptureAdapter{
		Adapter: mock.New(mock.WithInstanceID("acp-cap"), mock.WithDriver(domain.DriverACP)),
	}
	check.NoError(t, env.engine.Runtime.registry.Register(acpAdapter), "Register acp-cap")
	created, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "ACP Tools PreGrant",
		ModelSelection: domain.ModelSelection{InstanceID: acpAdapter.InstanceID(), Model: "mock-v1"},
	})
	check.NoError(t, err, "CreateThread")
	thread := created.Thread
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: env.repoDir}

	handle, _, err := env.engine.sessions.EnsureSession(ctx, thread.ID, acpAdapter, provider.OpenSessionInput{
		AppThread:      &thread,
		ThreadID:       thread.ID,
		ModelSelection: thread.ModelSelection,
		RuntimePolicy:  policy,
	})
	check.NoError(t, err, "EnsureSession")
	if acpAdapter.gotTools == nil || acpAdapter.gotTools.Token != "tok-1" {
		t.Fatalf("expected pre-granted ACP tools on OpenSession, got %+v", acpAdapter.gotTools)
	}
	reused := env.engine.sessions.ToolsFor(handle, thread)
	if reused == nil || reused.Token != "tok-1" || gateway.grants != 1 {
		t.Fatalf("ToolsFor should reuse pre-granted token without extra grant, got reused=%+v grants=%d", reused, gateway.grants)
	}

	failing := &acpOpenCaptureAdapter{
		Adapter: mock.New(mock.WithInstanceID("acp-fail"), mock.WithDriver(domain.DriverACP)),
		openErr: errors.New("spawn failed"),
	}
	t2 := env.createThread("Failing ACP", false).Thread
	t2.ProviderInstanceID = failing.InstanceID()
	if _, _, err := env.engine.sessions.EnsureSession(ctx, t2.ID, failing, provider.OpenSessionInput{
		AppThread:      &t2,
		ThreadID:       t2.ID,
		ModelSelection: domain.ModelSelection{InstanceID: failing.InstanceID(), Model: "mock-v1"},
		RuntimePolicy:  policy,
	}); err == nil {
		t.Fatal("expected OpenSession failure")
	}
	if len(gateway.revoked) != 1 {
		t.Fatalf("expected pre-granted session token revoked on OpenSession error, revoked=%v", gateway.revoked)
	}
}

func TestHandleProviderTurnSteerDeclinesStoppingRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	thread := env.createThread("Stopping steer", false)
	tid := thread.Thread.ID

	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
		Text:        "long run",
	})
	check.NoError(t, err, "SendMessage")
	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status == domain.ProviderTurnRunning
		})
	})
	check.NoError(t, err, "WaitForCondition turn running")

	env.engine.worker.Stop()
	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdRunInterrupt),
		RunID:       *sent.RunID,
	})
	steerMsgID := domain.NewMessageID()
	env.dispatch(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
		MessageID:   steerMsgID,
		Text:        "late steer",
	})
	err = env.engine.Runs.handleProviderTurnSteer(ctx, domain.OutboxEffect{
		ThreadID: tid,
		Request: domain.OutboxEffectRequest{
			Type:      domain.EffectProviderTurnSteer,
			RunID:     sent.RunID,
			MessageID: &steerMsgID,
		},
	})
	if !errors.Is(err, provider.ErrSteerDeclined) {
		t.Fatalf("handleProviderTurnSteer on stopping run = %v, want ErrSteerDeclined", err)
	}
}

func TestUnconfirmedAnswerRecordsFailureAndDeclinedSteerPreservesModel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	lossy := mock.New(mock.WithInstanceID("lossy-mock"), mock.WithRespondError(errors.New("transport write timeout")))
	check.NoError(t, env.engine.Runtime.registry.Register(lossy), "Register lossy")
	created, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "Unconfirmed And Steer",
		ModelSelection: domain.ModelSelection{InstanceID: lossy.InstanceID(), Model: "mock-v1"},
	})
	check.NoError(t, err, "CreateThread")
	tid := created.Thread.ID

	reqID := domain.NewRuntimeRequestID()
	lossy.EnqueueScript(mock.TurnScript{
		Approval: &mock.ApprovalScript{RequestID: reqID, Kind: domain.RequestKindCommand, Prompt: "Run cmd?"},
	})
	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "run approval",
	})
	check.NoError(t, err, "SendMessage")
	if _, err := env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	}); err != nil {
		t.Fatalf("wait for pending approval: %v", err)
	}
	accept := domain.ApprovalAccept
	env.dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   reqID,
		Decision:    &accept,
	})
	proj, err := env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && strings.Contains(p.RuntimeRequests[0].Reason, "Answer delivery not confirmed")
	})
	check.NoError(t, err, "wait for unconfirmed answer")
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
	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cleanup",
	})
	if _, err := env.engine.Runs.WaitForRun(ctx, tid, *sent.RunID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}

	customModel := &domain.ModelSelection{InstanceID: lossy.InstanceID(), Model: "mock-custom-steer"}
	msgID := sent.MessageID
	if err := env.engine.Runs.RecordEffectOutcome(ctx, EffectOutcome{
		EffectID:       domain.NewEffectID(),
		ThreadID:       tid,
		Type:           domain.EffectProviderTurnSteer,
		MessageID:      &msgID,
		ModelSelection: customModel,
		SteerDeclined:  true,
	}); err != nil {
		t.Fatalf("RecordEffectOutcome declined steer: %v", err)
	}
	proj = env.projection(ctx, tid)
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
	sent1, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "cancelled before start",
	})
	if err != nil || sent1.RunID == nil {
		t.Fatalf("SendMessage 1: err=%v runID=%v", err, sent1.RunID)
	}
	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cancel before open",
	})
	env.engine.worker.Start(context.Background())

	run1, err := env.engine.Runs.WaitForRun(ctx, tid, *sent1.RunID)
	check.NoError(t, err, "WaitForRun 1")
	if run1.Status != domain.RunStatusInterrupted {
		t.Fatalf("run1 status = %s, want interrupted", run1.Status)
	}
	if calls := env.mockAdapter.StartCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 provider StartTurn calls, got %d", len(calls))
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"turn 2 ok"}})
	sent2, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "establish live session",
	})
	if err != nil || sent2.RunID == nil {
		t.Fatalf("SendMessage 2: err=%v runID=%v", err, sent2.RunID)
	}
	if run2, err := env.engine.Runs.WaitForRun(ctx, tid, *sent2.RunID); err != nil || run2.Status != domain.RunStatusCompleted {
		t.Fatalf("WaitForRun 2: run=%+v err=%v", run2, err)
	}

	env.engine.worker.Stop()
	sent3, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:        "cancelled before start on live session",
	})
	if err != nil || sent3.RunID == nil {
		t.Fatalf("SendMessage 3: err=%v runID=%v", err, sent3.RunID)
	}
	env.dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdRunInterrupt},
		Reason:      "cancel before turn 3",
	})
	env.engine.worker.Start(context.Background())

	run3, err := env.engine.Runs.WaitForRun(ctx, tid, *sent3.RunID)
	check.NoError(t, err, "WaitForRun 3")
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
	deferred, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
		Text:         "run after the move",
		DispatchMode: domain.DispatchMode{Type: domain.DispatchDeferStart},
	})
	if err != nil || deferred.RunID == nil {
		t.Fatalf("SendMessage defer_start: res=%+v err=%v", deferred, err)
	}

	res, err := env.engine.Workspaces.HandoffThreadToWorktree(ctx, WorktreeHandoffInput{ThreadID: tid, Branch: "handoff"})
	if err != nil || res.WorktreePath == "" {
		t.Fatalf("HandoffThreadToWorktree: res=%+v err=%v", res, err)
	}
	run, err := env.engine.Runs.WaitForRun(ctx, tid, *deferred.RunID)
	if err != nil || run.Status != domain.RunStatusCompleted {
		t.Fatalf("the released prompt should run in the worktree, got status=%s held=%v err=%v", run.Status, run.QueueHeld, err)
	}
}

func TestCommandFailureIsAtomicAndRetryCancelsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newOrchestratorTestEnv(t, false)
	e := env.engine
	e.worker.Stop()
	id := env.createThread("parent", false).Thread.ID
	sent, err := e.Runs.SendMessage(ctx, domain.MessageDispatchCommand{BaseCommand: domain.BaseCommand{ThreadID: id}, Text: "start"})
	check.NoError(t, err, "start parent")
	child := domain.NewThreadID()
	spawn := domain.DelegatedTaskRequestCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdDelegatedTaskRequest), ChildThreadID: child, Task: "child task"}
	interrupt := domain.RunInterruptCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdRunInterrupt), RunID: *sent.RunID}
	cancels := 0
	defer e.worker.registerStartCancel(id, *sent.RunID, func() { cancels++ })()
	_, err = e.store.DB().ExecContext(ctx, "CREATE TRIGGER reject_receipt BEFORE INSERT ON command_receipts BEGIN SELECT RAISE(ABORT, 'write failed'); END")
	check.NoError(t, err, "simulate a failed receipt")
	if _, err := e.Delegation.SpawnSubagent(ctx, spawn); err == nil {
		t.Fatal("delegation succeeded without a receipt")
	}
	if _, err := e.Dispatch(ctx, interrupt); err == nil || cancels != 0 {
		t.Fatalf("failed interrupt cancelled work %d times, err %v", cancels, err)
	}
	if _, found, err := e.Threads.GetThreadProjection(ctx, child); err != nil || found {
		t.Fatalf("child survived failed commit, found %t, err %v", found, err)
	}
	parent, err := e.requireThread(ctx, id)
	check.NoError(t, err, "read parent")
	if len(parent.Subagents) != 0 || interruptRequested(&parent, *sent.RunID) {
		t.Fatal("failed commands changed parent")
	}
	_, err = e.store.DB().ExecContext(ctx, "DROP TRIGGER reject_receipt")
	check.NoError(t, err, "restore writes")
	task, err := e.Delegation.SpawnSubagent(ctx, spawn)
	check.NoError(t, err, "retry delegation")
	duplicate, err := e.Delegation.SpawnSubagent(ctx, spawn)
	check.NoError(t, err, "repeat delegation")
	if !duplicate.Duplicate || duplicate.ChildRunID != task.ChildRunID || duplicate.ChildThreadID != child || duplicate.SubagentID != task.SubagentID {
		t.Fatalf("lost delegation result %+v", duplicate)
	}
	for range 2 {
		env.dispatch(ctx, interrupt)
	}
	if cancels != 1 {
		t.Fatalf("interrupt cancelled %d times", cancels)
	}
}

func TestCreateDispatchReturnsPersistedReceiptAndReplaysNestedRun(t *testing.T) {
	t.Parallel()
	env := newOrchestratorTestEnv(t, false)
	e := env.engine
	e.worker.Stop()
	ctx := t.Context()
	cmd := domain.ThreadCreateCommand{ProjectID: env.project.ID, ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID()}, InitialMessage: &domain.InitialMessageInput{Text: "hello"}}
	receipt, err := e.Dispatch(ctx, cmd)
	check.NoError(t, err, "dispatch creation")
	if receipt.CommandID == "" || receipt.ResultSequence == 0 || receipt.CommandType != domain.CmdThreadCreate {
		t.Fatalf("missing committed receipt %+v", receipt)
	}
	cmd.CommandID = receipt.CommandID
	retry, err := e.Dispatch(ctx, cmd)
	check.NoError(t, err, "repeat creation")
	if !reflect.DeepEqual(receipt, retry) {
		t.Fatalf("receipt changed %+v %+v", receipt, retry)
	}
	id := domain.ThreadID(receipt.AggregateID)
	proj, err := e.requireThread(ctx, id)
	check.NoError(t, err, "read thread")
	replay, ok, err := e.Threads.RebuildThreadProjection(ctx, id)
	if err != nil || !ok || len(proj.Runs) != 1 || !reflect.DeepEqual(replay, proj) {
		t.Fatalf("replay differs from committed thread, err %v", err)
	}
}

func TestFailedCreateReleasesWorktreeForRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newOrchestratorTestEnv(t, true)
	input := CreateThreadInput{ProjectID: env.project.ID, CommandID: domain.NewCommandID(), ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID()}, CreateWorktree: true, WorktreePath: filepath.Join(t.TempDir(), "checkout"), Branch: "retry-create"}
	_, err := env.engine.store.DB().ExecContext(ctx, "CREATE TRIGGER reject_creation BEFORE INSERT ON command_receipts BEGIN SELECT RAISE(ABORT, 'write failed'); END")
	check.NoError(t, err, "reject creation")
	if _, err := env.engine.Threads.CreateThread(ctx, input); err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("expected commit failure, got %v", err)
	}
	if _, err := os.Stat(input.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree survived failed commit, stat %v", err)
	}
	_, err = env.engine.store.DB().ExecContext(ctx, "DROP TRIGGER reject_creation")
	check.NoError(t, err, "restore writes")
	created, err := env.engine.Threads.CreateThread(ctx, input)
	check.NoError(t, err, "retry with same branch")
	replay, err := env.engine.Threads.CreateThread(ctx, input)
	check.NoError(t, err, "repeat creation")
	if created.Thread.ID != replay.Thread.ID {
		t.Fatal("repeating creation allocated another thread")
	}
	if _, err := os.Stat(input.WorktreePath); err != nil {
		t.Fatalf("replay lost committed checkout, %v", err)
	}
}

func TestConversationSearchPagesVisibleMessagesAndHonorsArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newOrchestratorTestEnv(t, false)
	thread := env.createThread("Café au lait", false).Thread
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Café au lait answer"}})
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{BaseCommand: domain.NewBaseCommand(thread.ID, domain.CmdMessageDispatch), Text: "CAFÉ AU LAIT question"})
	check.NoError(t, err, "send")
	_, err = env.engine.Runs.WaitForRun(ctx, thread.ID, *res.RunID)
	check.NoError(t, err, "complete")
	in := SearchInput{ThreadID: thread.ID, Query: `"café au lait"`, Limit: 1}
	first, err := env.engine.Threads.Search(ctx, in)
	check.NoError(t, err, "search first page")
	if len(first.Matches) != 1 || first.Matches[0].MessageID == "" || !strings.Contains(first.Matches[0].Snippet, "answer") || first.Next == 0 {
		t.Fatalf("first page %+v", first)
	}
	in.Offset = first.Next
	second, err := env.engine.Threads.Search(ctx, in)
	check.NoError(t, err, "search next page")
	if len(second.Matches) != 1 || second.Matches[0].MessageID != res.MessageID || second.Next != 0 {
		t.Fatalf("second page %+v", second)
	}
	env.dispatch(ctx, domain.ThreadArchiveCommand{BaseCommand: domain.NewBaseCommand(thread.ID, domain.CmdThreadArchive)})
	hidden, err := env.engine.Threads.Search(ctx, in)
	check.NoError(t, err, "search archived")
	if len(hidden.Matches) != 0 {
		t.Fatal("archived messages appeared without opt-in")
	}
	in.IncludeArchived = true
	visible, err := env.engine.Threads.Search(ctx, in)
	check.NoError(t, err, "include archive")
	if !reflect.DeepEqual(visible, second) {
		t.Fatalf("lost the message after archive: %+v", visible)
	}
}

func BenchmarkSearchLongHistory(b *testing.B) {
	ctx := b.Context()
	st, err := store.Open(ctx, filepath.Join(b.TempDir(), "search.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	engine, err := NewEngine(EngineConfig{Store: st, Registry: provider.NewRegistry(), DisableCheckpoints: true})
	if err != nil {
		b.Fatal(err)
	}
	defer engine.Close(ctx)
	for i := range 10 {
		p := domain.ThreadProjection{Thread: domain.AppThread{ID: domain.ThreadID(fmt.Sprint(i)), Title: "example", ProjectID: "project"}}
		for j := range 1000 {
			p.Messages = append(p.Messages, domain.ConversationMessage{ID: domain.MessageID(fmt.Sprint(j)), ThreadID: p.Thread.ID, Text: strings.Repeat("some long text with multibyte characters 界 ", 12)})
		}
		if err := st.Projections().Upsert(ctx, p, 1); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		page, err := engine.Threads.Search(ctx, SearchInput{Query: "absent phrase"})
		if err != nil || len(page.Matches) != 0 {
			b.Fatal(err)
		}
	}
}

func TestWorktreeLaunchRejectsAPlainProjectBeforeAcceptingWork(t *testing.T) {
	t.Parallel()
	env := newOrchestratorTestEnv(t, false)
	_, err := env.engine.Threads.CreateThread(t.Context(), CreateThreadInput{
		ProjectID: env.project.ID, ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID()},
		CreateWorktree: true, InitialMessage: &domain.InitialMessageInput{Text: "review both projects"},
	})
	if !errors.Is(err, ErrCommandRejected) || !strings.Contains(err.Error(), "Git repository") {
		t.Fatalf("worktree launch = %v", err)
	}
	threads, err := env.engine.Threads.ListThreadShells(t.Context(), store.ThreadListFilter{})
	check.NoError(t, err, "list threads")
	if len(threads) != 0 {
		t.Fatalf("invalid launch left %d threads", len(threads))
	}
}

func BenchmarkEventSinkCommit(b *testing.B) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(b.TempDir(), "state.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	sink := NewEventSink(st)

	const (
		threadCount   = 4
		deltasPerCall = 64
		messagesCount = 500
	)
	now := time.Now().UTC()
	threadIDs := make([]domain.ThreadID, threadCount)
	projections := make([]domain.ThreadProjection, threadCount)
	batches := make([][]domain.DomainEvent, threadCount)

	var drainWG sync.WaitGroup
	drain := func(sub *Subscription) {
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			for range sub.Events() {
			}
		}()
	}

	subs := make([]*Subscription, 0, threadCount+3)
	subs = append(subs,
		sink.subscribe("", committedProjections),
		sink.subscribe("", committedProjections),
		sink.SubscribeAll(),
	)

	for i := range threadCount {
		tid := domain.NewThreadID()
		threadIDs[i] = tid
		proj := domain.ThreadProjection{
			Thread: domain.AppThread{ID: tid, Title: fmt.Sprintf("thread-%d", i), ProjectID: "proj-1"},
			Runs:   []domain.Run{{ID: domain.NewRunID(), ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning}},
		}
		proj.Messages = make([]domain.ConversationMessage, messagesCount)
		for m := range messagesCount {
			proj.Messages[m] = domain.ConversationMessage{
				ID:       domain.MessageID(fmt.Sprintf("msg-%d-%d", i, m)),
				ThreadID: tid,
				Text:     strings.Repeat("streaming output token ", 8),
			}
		}
		projections[i] = proj

		events := make([]domain.DomainEvent, 0, deltasPerCall*2)
		for d := range deltasPerCall {
			msgEv, err := domain.NewDomainEvent(domain.EventMessageUpdated, tid, map[string]any{"delta": d}, now)
			if err != nil {
				b.Fatal(err)
			}
			itemEv, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, tid, map[string]any{"delta": d}, now)
			if err != nil {
				b.Fatal(err)
			}
			events = append(events, msgEv, itemEv)
		}
		batches[i] = events
		subs = append(subs, sink.Subscribe(tid))
	}
	for _, sub := range subs {
		drain(sub)
	}

	var workerIdx atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		workerID := workerIdx.Add(1) - 1
		idx := int(workerID) % threadCount
		events := make([]domain.DomainEvent, len(batches[idx]))
		copy(events, batches[idx])
		proj := []domain.ThreadProjection{projections[idx]}
		var iter int64
		for pb.Next() {
			iter++
			for j := range events {
				events[j].ID = domain.EventID(fmt.Sprintf("ev-%d-%d-%d", workerID, iter, j))
			}
			if _, err := sink.Commit(ctx, CommitInput{Events: events, Projections: proj}); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	sink.Close()
	drainWG.Wait()
}
