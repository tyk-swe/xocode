package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestEventSinkLifecycleWakeFiltersStreamingDeltas(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	thread := env.createThread("Lifecycle wake filter", false)
	tid := thread.Thread.ID

	lifecycleSub := env.engine.sink.subscribe(tid, wakeLifecycle)
	defer lifecycleSub.Close()
	wakeSub := env.engine.sink.subscribe(tid, wakeOnly)
	defer wakeSub.Close()
	allSub := env.engine.sink.Subscribe(tid)
	defer allSub.Close()

	msgID := domain.NewMessageID()
	itemID := domain.NewTurnItemID()
	for range 20 {
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			MessageID: &msgID,
			Delta:     "chunk ",
		}), "ingest text delta")
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:     provider.EventCommandOutputDelta,
			ThreadID: tid,
			ItemID:   &itemID,
			Delta:    "out\n",
		}), "ingest command output delta")
	}

	select {
	case <-lifecycleSub.Events():
		t.Fatal("wakeLifecycle woke on streaming delta events")
	default:
	}

	select {
	case <-wakeSub.Events():
	default:
		t.Fatal("expected wakeOnly to wake on streaming delta events")
	}

	select {
	case <-allSub.Events():
	default:
		t.Fatal("expected everyEvent to receive streaming delta events")
	}

	drainWake := func(sub *Subscription, label string) {
		t.Helper()
		select {
		case <-sub.Events():
		case <-time.After(time.Second):
			t.Fatalf("expected wakeLifecycle wakeup for %s", label)
		}
	}

	now := time.Now().UTC()
	lifecycleEvents := []struct {
		name string
		typ  domain.EventType
		body any
	}{
		{"run.created", domain.EventRunCreated, domain.Run{ID: domain.NewRunID(), ThreadID: tid, Status: domain.RunStatusQueued, RequestedAt: now}},
		{"run.updated", domain.EventRunUpdated, domain.Run{ID: domain.NewRunID(), ThreadID: tid, Status: domain.RunStatusRunning, RequestedAt: now}},
		{"subagent.updated", domain.EventSubagentUpdated, domain.Subagent{ID: domain.NewNodeID(), ThreadID: tid, Status: domain.SubagentStatusRunning, UpdatedAt: now}},
		{"thread.background-waits-updated", domain.EventThreadBackgroundWaitsUpdated, ThreadBackgroundWaitsUpdatedPayload{}},
		{"thread.deleted", domain.EventThreadDeleted, ThreadDeletedPayload{DeletedAt: now}},
	}
	for _, tc := range lifecycleEvents {
		lifecycleEv, err := domain.NewDomainEvent(tc.typ, tid, tc.body, now)
		check.NoError(t, err, tc.name)
		trailingEv, err := domain.NewDomainEvent(domain.EventMessageUpdated, tid, MessageUpdatedPayload{
			Message: domain.ConversationMessage{ID: domain.NewMessageID(), ThreadID: tid, Role: domain.MessageRoleAssistant, Text: "tail", CreatedAt: now, UpdatedAt: now},
		}, now)
		check.NoError(t, err, "trailing message event")
		_, err = env.engine.sink.Commit(ctx, CommitInput{
			Events: []domain.DomainEvent{lifecycleEv, trailingEv},
		})
		check.NoError(t, err, "commit "+tc.name)
		drainWake(lifecycleSub, tc.name)
	}

	env.engine.sink.effectSettled(tid, domain.NewCommandID())
	drainWake(lifecycleSub, "effectSettled")
}

func TestWaitForSentMessageStreamingAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("streaming_chunks", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		chunks := slices.Repeat([]string{"line-a\n", "line-b\n"}, 25)
		env.mockAdapter.EnqueueScript(mock.TurnScript{
			WaitForInterrupt: true,
		})

		thread := env.createThread("Streaming wait", false)
		tid := thread.Thread.ID
		sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
			Text:        "stream output",
		})
		check.NoError(t, err, "SendMessage")

		_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
			return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
		})
		check.NoError(t, err, "wait for running turn")

		type waitResult struct {
			run  domain.Run
			proj domain.ThreadProjection
			err  error
		}
		done := make(chan waitResult, 1)
		go func() {
			run, proj, err := env.engine.WaitForSentMessage(ctx, tid, sent.MessageID)
			done <- waitResult{run: run, proj: proj, err: err}
		}()

		msgID := domain.NewMessageID()
		itemID := domain.NewTurnItemID()
		for _, chunk := range chunks {
			check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
				Type:     provider.EventCommandOutputDelta,
				ThreadID: tid,
				RunID:    sent.RunID,
				ItemID:   &itemID,
				Delta:    chunk,
			}), "ingest command output")
			check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
				Type:      provider.EventTextDelta,
				ThreadID:  tid,
				RunID:     sent.RunID,
				MessageID: &msgID,
				Delta:     chunk,
			}), "ingest text delta")
		}

		env.dispatch(ctx, domain.RunInterruptCommand{BaseCommand: domain.BaseCommand{ThreadID: tid}})

		select {
		case res := <-done:
			check.NoError(t, res.err, "WaitForSentMessage")
			if res.run.Status != domain.RunStatusInterrupted {
				t.Fatalf("run status = %s, want interrupted", res.run.Status)
			}
			wantOutput := strings.Join(chunks, "")
			if !slices.ContainsFunc(res.proj.TurnItems, func(item domain.TurnItem) bool {
				return item.ID == itemID && item.Output == wantOutput
			}) {
				t.Fatal("returned projection missing streamed command output")
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for WaitForSentMessage")
		}
	})

	t.Run("steering", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		env.mockAdapter.EnqueueScript(mock.TurnScript{
			WaitForSteer: true,
			TextDeltas:   []string{"steered done"},
		})

		thread := env.createThread("Steer wait", false)
		tid := thread.Thread.ID
		_, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:        "initial",
		})
		check.NoError(t, err, "SendMessage initial")

		_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
			return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
		})
		check.NoError(t, err, "wait for running turn")

		steered, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:         "steer now",
			DispatchMode: domain.DispatchMode{Type: domain.DispatchSteerActive},
		})
		check.NoError(t, err, "SendMessage steer")

		run, proj, err := env.engine.WaitForSentMessage(ctx, tid, steered.MessageID)
		check.NoError(t, err, "WaitForSentMessage steered")
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("run status = %s, want completed", run.Status)
		}
		if !slices.ContainsFunc(proj.Messages, func(m domain.ConversationMessage) bool {
			return m.Role == domain.MessageRoleAssistant && strings.Contains(m.Text, "steered done")
		}) {
			t.Fatal("expected steered assistant reply in projection")
		}
	})

	t.Run("delegated_work", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"parent finished"}})

		thread := env.createThread("Delegated wait", false)
		tid := thread.Thread.ID
		sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:        "start work",
		})
		check.NoError(t, err, "SendMessage")

		_, err = env.engine.Runs.WaitForRun(ctx, tid, *sent.RunID)
		check.NoError(t, err, "WaitForRun")

		subID := domain.NewNodeID()
		check.NoError(t, env.engine.updateThread(ctx, tid, func(change *threadChange) error {
			return change.emit(domain.EventSubagentUpdated, domain.Subagent{
				ID:        subID,
				ThreadID:  tid,
				RunID:     sent.RunID,
				Origin:    domain.SubagentOriginProviderNative,
				Status:    domain.SubagentStatusRunning,
				UpdatedAt: change.now,
			}, sent.RunID, &subID)
		}), "emit running subagent")

		done := make(chan error, 1)
		go func() {
			_, _, err := env.engine.WaitForSentMessage(ctx, tid, sent.MessageID)
			done <- err
		}()

		select {
		case err := <-done:
			t.Fatalf("WaitForSentMessage returned while delegated subagent was still running: %v", err)
		case <-time.After(80 * time.Millisecond):
		}

		check.NoError(t, env.engine.updateThread(ctx, tid, func(change *threadChange) error {
			return change.emit(domain.EventSubagentUpdated, domain.Subagent{
				ID:        subID,
				ThreadID:  tid,
				RunID:     sent.RunID,
				Origin:    domain.SubagentOriginProviderNative,
				Status:    domain.SubagentStatusCompleted,
				UpdatedAt: change.now,
			}, sent.RunID, &subID)
		}), "emit completed subagent")

		select {
		case err := <-done:
			check.NoError(t, err, "WaitForSentMessage after subagent completion")
		case <-time.After(time.Second):
			t.Fatal("WaitForSentMessage did not return promptly after delegated subagent completed")
		}
	})

	t.Run("held_queue", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Held queue wait", false)
		tid := thread.Thread.ID
		deferred, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:         "hold this",
			DispatchMode: domain.DispatchMode{Type: domain.DispatchDeferStart},
		})
		check.NoError(t, err, "SendMessage defer_start")

		run, _, err := env.engine.WaitForSentMessage(ctx, tid, deferred.MessageID)
		check.NoError(t, err, "WaitForSentMessage held queue")
		if run.Status != domain.RunStatusQueued || !run.QueueHeld {
			t.Fatalf("expected queued+held run, got status=%s held=%v", run.Status, run.QueueHeld)
		}
	})

	t.Run("deleted_thread", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
		thread := env.createThread("Delete while waiting", false)
		tid := thread.Thread.ID
		_, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:        "block",
		})
		check.NoError(t, err, "SendMessage")

		_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
			return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
		})
		check.NoError(t, err, "wait for running turn")

		done := make(chan error, 1)
		go func() {
			_, _, err := env.engine.WaitForSentMessage(ctx, tid, domain.NewMessageID())
			done <- err
		}()

		env.dispatch(ctx, domain.ThreadDeleteCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdThreadDelete},
		})

		select {
		case err := <-done:
			if !errors.Is(err, ErrThreadDeleted) {
				t.Fatalf("WaitForSentMessage err = %v, want ErrThreadDeleted", err)
			}
		case <-time.After(time.Second):
			t.Fatal("WaitForSentMessage did not return promptly after thread deletion")
		}
	})
}
