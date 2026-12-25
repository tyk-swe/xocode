package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func seedActiveRunForIngestTest(t *testing.T, ctx context.Context, env *orchestratorTestEnv, threadID domain.ThreadID) (domain.RunID, domain.ProviderTurnID) {
	t.Helper()
	now := time.Now().UTC()
	runID := domain.NewRunID()
	nodeID := domain.NewNodeID()
	turnID := domain.NewProviderTurnID()
	err := env.engine.updateThread(ctx, threadID, func(change *threadChange) error {
		run := domain.Run{
			ID:         runID,
			ThreadID:   threadID,
			Ordinal:    len(change.proj.Runs) + 1,
			Status:     domain.RunStatusRunning,
			RootNodeID: &nodeID,
			StartedAt:  &now,
		}
		if err := change.emit(domain.EventRunCreated, run, &runID, &nodeID); err != nil {
			return err
		}
		turn := domain.ProviderTurn{
			ID:        turnID,
			NodeID:    nodeID,
			Status:    domain.ProviderTurnRunning,
			StartedAt: &now,
		}
		return change.emit(domain.EventProviderTurnUpdated, turn, &runID, &nodeID)
	})
	check.NoError(t, err, "seed active run")
	return runID, turnID
}

func TestIngestProviderEventsCachesActiveStreamingProjection(t *testing.T) {
	t.Parallel()

	t.Run("multi_batch_turn_loads_once_and_evicts_on_terminal_or_exit", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Cache streaming", false)
		tid := thread.Thread.ID
		runID, _ := seedActiveRunForIngestTest(t, ctx, env, tid)

		var loads atomic.Int64
		env.engine.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
			if id == tid {
				loads.Add(1)
			}
			return env.engine.store.Projections().Get(ctx, id)
		}

		msgID := domain.NewMessageID()
		itemID := domain.NewTurnItemID()
		const batchCount = 25
		for i := range batchCount {
			err := env.engine.Runtime.ingestProviderEvents(ctx, []provider.ProviderEvent{
				{
					Type:      provider.EventTextDelta,
					ThreadID:  tid,
					RunID:     &runID,
					MessageID: &msgID,
					Delta:     fmt.Sprintf("m%d ", i),
				},
				{
					Type:     provider.EventCommandOutputDelta,
					ThreadID: tid,
					RunID:    &runID,
					ItemID:   &itemID,
					Delta:    fmt.Sprintf("o%d\n", i),
				},
			})
			check.NoError(t, err, "ingest streaming batch")
		}

		if got := loads.Load(); got != 1 {
			t.Fatalf("ProjectionStore.Get called %d times across %d streaming batches, want 1", got, batchCount)
		}

		check.NoError(t, env.engine.Runtime.ingestProviderEvents(ctx, []provider.ProviderEvent{
			{
				Type:           provider.EventTurnTerminal,
				ThreadID:       tid,
				RunID:          &runID,
				TerminalStatus: domain.RunStatusCompleted,
			},
		}), "ingest turn terminal")

		if got := loads.Load(); got != 1 {
			t.Fatalf("ProjectionStore.Get called %d times through turn terminal, want 1", got)
		}

		proj, found, err := env.engine.store.Projections().Get(ctx, tid)
		check.NoError(t, err, "get persisted projection")
		if !found {
			t.Fatal("expected thread projection in store")
		}
		var wantText, wantOut strings.Builder
		for i := range batchCount {
			fmt.Fprintf(&wantText, "m%d ", i)
			fmt.Fprintf(&wantOut, "o%d\n", i)
		}
		if len(proj.Messages) != 1 || proj.Messages[0].Text != wantText.String() {
			t.Fatalf("message text = %+v, want %q", proj.Messages, wantText.String())
		}
		if !slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
			return it.ID == itemID && it.Output == wantOut.String()
		}) {
			t.Fatalf("missing accumulated command output %q", wantOut.String())
		}

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			MessageID: &msgID,
			Delta:     "idle1",
		}), "ingest idle event 1")
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			MessageID: &msgID,
			Delta:     "idle2",
		}), "ingest idle event 2")
		if got := loads.Load(); got != 3 {
			t.Fatalf("expected idle ingests to reload each time (loads=%d, want 3)", got)
		}

		runID2, _ := seedActiveRunForIngestTest(t, ctx, env, tid)
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID2,
			MessageID: &msgID,
			Delta:     "run2",
		}), "populate cache for run2")
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:              provider.EventSessionExited,
			ThreadID:          tid,
			RunID:             &runID2,
			ProviderSessionID: domain.NewProviderSessionID(),
			Reason:            "session closed",
		}), "ingest session exited")
		if _, cached := env.engine.takeCachedProjection(tid); cached {
			t.Fatal("expected EventSessionExited to leave thread evicted from cache")
		}
	})

	t.Run("end_to_end_stream_tool_output_and_close_clears_cache", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		chunks := slices.Repeat([]string{"step-a\n", "step-b\n"}, 125)
		env.mockAdapter.EnqueueScript(mock.TurnScript{
			ToolCalls:  []mock.ToolCallScript{{Command: "make test", OutputChunks: chunks}},
			TextDeltas: []string{"done"},
		})

		thread := env.createThread("E2E stream cache", false)
		tid := thread.Thread.ID

		var loads atomic.Int64
		env.engine.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
			if id == tid {
				loads.Add(1)
			}
			return env.engine.store.Projections().Get(ctx, id)
		}

		res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid},
			Text:        "run tests",
		})
		check.NoError(t, err, "SendMessage")

		run, proj, err := env.engine.WaitForSentMessage(ctx, tid, res.MessageID)
		check.NoError(t, err, "WaitForSentMessage")
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("run status = %s, want completed", run.Status)
		}
		wantOutput := strings.Join(chunks, "")
		if !slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
			return it.Command == "make test" && it.Output == wantOutput
		}) {
			t.Fatal("missing full streamed command output")
		}
		if got := loads.Load(); got > 2 {
			t.Fatalf("ProjectionStore.Get called %d times during 250-chunk streamed turn, want <= 2", got)
		}

		runID, _ := seedActiveRunForIngestTest(t, ctx, env, tid)
		msgID := domain.NewMessageID()
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "before close",
		}), "populate cache before close")
		check.NoError(t, env.engine.Close(ctx), "Engine.Close")
		if _, cached := env.engine.takeCachedProjection(tid); cached {
			t.Fatal("expected Engine.Close to clear cached projections")
		}
	})
}

func TestIngestProviderEventsFailureEvictsCachedProjection(t *testing.T) {
	t.Parallel()

	t.Run("apply_provider_event_error", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Apply error eviction", false)
		tid := thread.Thread.ID
		runID, turnID := seedActiveRunForIngestTest(t, ctx, env, tid)

		var loads atomic.Int64
		env.engine.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
			if id == tid {
				loads.Add(1)
			}
			return env.engine.store.Projections().Get(ctx, id)
		}

		msgID := domain.NewMessageID()
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "hello",
		}), "initial cached batch")

		nanCost := math.NaN()
		err := env.engine.Runtime.ingestProviderEvents(ctx, []provider.ProviderEvent{
			{
				Type:      provider.EventTextDelta,
				ThreadID:  tid,
				RunID:     &runID,
				MessageID: &msgID,
				Delta:     " CORRUPT",
			},
			{
				Type:           provider.EventTokenUsageUpdated,
				ThreadID:       tid,
				RunID:          &runID,
				ProviderTurnID: &turnID,
				TokenUsage: &domain.TokenUsage{
					InputTokens:  10,
					OutputTokens: 5,
					TotalCostUSD: &nanCost,
				},
			},
		})
		if err == nil {
			t.Fatal("expected applyProviderEvent error for NaN TotalCostUSD")
		}

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     " world",
		}), "retry after apply error")

		if got := loads.Load(); got != 2 {
			t.Fatalf("expected reload after apply error (loads=%d, want 2)", got)
		}
		proj, found, err := env.engine.store.Projections().Get(ctx, tid)
		check.NoError(t, err, "get projection")
		if !found || len(proj.Messages) != 1 || proj.Messages[0].Text != "hello world" {
			t.Fatalf("got messages %+v, want single message %q", proj.Messages, "hello world")
		}
	})

	t.Run("sink_commit_error", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Commit error eviction", false)
		tid := thread.Thread.ID
		runID, _ := seedActiveRunForIngestTest(t, ctx, env, tid)

		var loads atomic.Int64
		env.engine.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
			if id == tid {
				loads.Add(1)
			}
			return env.engine.store.Projections().Get(ctx, id)
		}

		msgID := domain.NewMessageID()
		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "hello",
		}), "initial cached batch")

		canceledCtx, cancelNow := context.WithCancel(ctx)
		cancelNow()
		err := env.engine.Runtime.IngestProviderEvent(canceledCtx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     " LOST",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("commit error = %v, want context.Canceled", err)
		}

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     " world",
		}), "retry after commit error")

		if got := loads.Load(); got != 2 {
			t.Fatalf("expected reload after commit error (loads=%d, want 2)", got)
		}
		proj, found, err := env.engine.store.Projections().Get(ctx, tid)
		check.NoError(t, err, "get projection")
		if !found || len(proj.Messages) != 1 || proj.Messages[0].Text != "hello world" {
			t.Fatalf("got messages %+v, want single message %q", proj.Messages, "hello world")
		}
	})
}

func TestIngestProviderEventsConcurrentMutationAndDeletionEviction(t *testing.T) {
	t.Parallel()

	t.Run("interleaved_execute_never_serves_stale_state", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Initial title", false)
		tid := thread.Thread.ID
		runID, _ := seedActiveRunForIngestTest(t, ctx, env, tid)
		msgID := domain.NewMessageID()

		const streamBatches = 40
		const renameCount = 20

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range streamBatches {
				if err := env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
					Type:      provider.EventTextDelta,
					ThreadID:  tid,
					RunID:     &runID,
					MessageID: &msgID,
					Delta:     fmt.Sprintf("[%d]", i),
				}); err != nil {
					errCh <- err
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range renameCount {
				title := fmt.Sprintf("Title %d", i)
				if _, err := env.engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
					BaseCommand: domain.BaseCommand{ThreadID: tid},
					Title:       &title,
				}); err != nil {
					errCh <- err
					return
				}
			}
			if _, err := env.engine.Dispatch(ctx, domain.ThreadPinSetCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid},
				Pinned:      true,
			}); err != nil {
				errCh <- err
			}
		}()

		wg.Wait()
		close(errCh)
		for err := range errCh {
			check.NoError(t, err, "concurrent stream and execute")
		}

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "[final]",
		}), "final stream delta")

		proj, found, err := env.engine.store.Projections().Get(ctx, tid)
		check.NoError(t, err, "get final projection")
		if !found {
			t.Fatal("expected projection in store")
		}
		wantTitle := fmt.Sprintf("Title %d", renameCount-1)
		if proj.Thread.Title != wantTitle {
			t.Fatalf("thread title = %q, want %q", proj.Thread.Title, wantTitle)
		}
		if proj.Thread.PinnedAt == nil {
			t.Fatal("expected thread to remain pinned after streaming batches")
		}
		var wantText strings.Builder
		for i := range streamBatches {
			fmt.Fprintf(&wantText, "[%d]", i)
		}
		wantText.WriteString("[final]")
		if len(proj.Messages) != 1 || proj.Messages[0].Text != wantText.String() {
			t.Fatalf("message text = %+v, want %q", proj.Messages, wantText.String())
		}
	})

	t.Run("interleaved_delete_and_purge_never_resurrects_thread", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		thread := env.createThread("Delete during stream", false)
		tid := thread.Thread.ID
		runID, _ := seedActiveRunForIngestTest(t, ctx, env, tid)
		msgID := domain.NewMessageID()

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "warm",
		}), "warm cache")

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 30 {
				if err := env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
					Type:      provider.EventTextDelta,
					ThreadID:  tid,
					RunID:     &runID,
					MessageID: &msgID,
					Delta:     fmt.Sprintf("chunk-%d ", i),
				}); err != nil {
					errCh <- err
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := env.engine.Dispatch(ctx, domain.ThreadDeleteCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid},
			}); err != nil {
				errCh <- err
				return
			}
			if err := env.engine.Workspaces.purgeDeletedThread(ctx, tid); err != nil {
				errCh <- err
			}
		}()

		wg.Wait()
		close(errCh)
		for err := range errCh {
			check.NoError(t, err, "concurrent stream and delete/purge")
		}

		check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTextDelta,
			ThreadID:  tid,
			RunID:     &runID,
			MessageID: &msgID,
			Delta:     "after-purge",
		}), "ingest after purge")

		if _, cached := env.engine.takeCachedProjection(tid); cached {
			t.Fatal("deleted thread must not remain in streaming projection cache")
		}
		proj, found, err := env.engine.store.Projections().Get(ctx, tid)
		check.NoError(t, err, "get deleted projection")
		if !found || proj.Thread.DeletedAt == nil {
			t.Fatalf("expected deleted tombstone projection, got found=%v deletedAt=%v", found, proj.Thread.DeletedAt)
		}
		if len(proj.Messages) != 0 {
			t.Fatalf("expected purged thread to have 0 messages, got %d", len(proj.Messages))
		}
	})
}
