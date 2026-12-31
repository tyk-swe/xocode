package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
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

func TestIngestProviderEventsCoalescesContiguousDeltas(t *testing.T) {
	t.Parallel()

	t.Run("collapses_text_reasoning_and_command_output_deltas", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		tid := env.createThread("Coalesce deltas", false).Thread.ID
		runID, turnID := seedActiveRunForIngestTest(t, ctx, env, tid)
		ptID := domain.NewProviderThreadID()
		msgID := domain.NewMessageID()
		reasonID := domain.NewTurnItemID()
		cmdID := domain.NewTurnItemID()

		before, err := env.engine.store.Events().Read(ctx, store.EventQuery{ThreadID: tid})
		check.NoError(t, err, "read events before batch")

		baseTime := time.Now().UTC().Truncate(time.Millisecond)
		batch := make([]provider.ProviderEvent, 0, 30)
		var wantText, wantReason, wantOut strings.Builder
		for i := range 10 {
			chunk := fmt.Sprintf("txt-%d ", i)
			wantText.WriteString(chunk)
			batch = append(batch, provider.ProviderEvent{
				Type:             provider.EventTextDelta,
				Driver:           domain.DriverMock,
				ThreadID:         tid,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				MessageID:        &msgID,
				Delta:            chunk,
				Timestamp:        baseTime.Add(time.Duration(i) * time.Millisecond),
			})
		}
		for i := range 10 {
			chunk := fmt.Sprintf("rsn-%d ", i)
			wantReason.WriteString(chunk)
			batch = append(batch, provider.ProviderEvent{
				Type:             provider.EventReasoningDelta,
				Driver:           domain.DriverMock,
				ThreadID:         tid,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				ItemID:           &reasonID,
				Delta:            chunk,
				Timestamp:        baseTime.Add(time.Duration(10+i) * time.Millisecond),
			})
		}
		for i := range 10 {
			chunk := fmt.Sprintf("out-%d\n", i)
			wantOut.WriteString(chunk)
			batch = append(batch, provider.ProviderEvent{
				Type:             provider.EventCommandOutputDelta,
				Driver:           domain.DriverMock,
				ThreadID:         tid,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				ItemID:           &cmdID,
				Delta:            chunk,
				Timestamp:        baseTime.Add(time.Duration(20+i) * time.Millisecond),
			})
		}

		check.NoError(t, env.engine.Runtime.ingestProviderEvents(ctx, batch), "ingestProviderEvents")

		after, err := env.engine.store.Events().Read(ctx, store.EventQuery{ThreadID: tid})
		check.NoError(t, err, "read events after batch")
		added := after[len(before):]
		if len(added) != 4 {
			t.Fatalf("stored %d events for 30 contiguous delta chunks, want 4", len(added))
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
			t.Fatalf("stored and rebuilt projections diverged:\nstored:  %+v\nrebuilt: %+v", stored, rebuilt)
		}
		if len(stored.Messages) != 1 || stored.Messages[0].Text != wantText.String() {
			t.Fatalf("message text = %+v, want %q", stored.Messages, wantText.String())
		}
		if !slices.ContainsFunc(stored.TurnItems, func(it domain.TurnItem) bool {
			return it.ID == reasonID && it.Text == wantReason.String()
		}) {
			t.Fatalf("missing coalesced reasoning text %q", wantReason.String())
		}
		if !slices.ContainsFunc(stored.TurnItems, func(it domain.TurnItem) bool {
			return it.ID == cmdID && it.Output == wantOut.String()
		}) {
			t.Fatalf("missing coalesced command output %q", wantOut.String())
		}
	})

	t.Run("flushes_on_interleaved_targets_metadata_and_non_delta_events", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newOrchestratorTestEnv(t, false)
		tid := env.createThread("Interleaved deltas", false).Thread.ID
		run1, turn1 := seedActiveRunForIngestTest(t, ctx, env, tid)
		run2 := domain.NewRunID()
		cmd1 := domain.NewTurnItemID()
		cmd2 := domain.NewTurnItemID()
		msg1 := domain.NewMessageID()
		baseTime := time.Now().UTC().Truncate(time.Millisecond)

		before, err := env.engine.store.Events().Read(ctx, store.EventQuery{ThreadID: tid})
		check.NoError(t, err, "read events before batch")

		batch := []provider.ProviderEvent{
			{Type: provider.EventCommandOutputDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, ProviderTurnID: &turn1, ItemID: &cmd1, Delta: "a", Timestamp: baseTime},
			{Type: provider.EventCommandOutputDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, ProviderTurnID: &turn1, ItemID: &cmd1, Delta: "b", Timestamp: baseTime.Add(time.Millisecond)},
			{Type: provider.EventCommandOutputDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, ProviderTurnID: &turn1, ItemID: &cmd2, Delta: "x", Timestamp: baseTime.Add(2 * time.Millisecond)},
			{Type: provider.EventCommandOutputDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, ProviderTurnID: &turn1, ItemID: &cmd2, Delta: "y", Timestamp: baseTime.Add(3 * time.Millisecond)},
			{Type: provider.EventCommandOutputDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, ProviderTurnID: &turn1, ItemID: &cmd1, Delta: "c", Timestamp: baseTime.Add(4 * time.Millisecond)},
			{
				Type:     provider.EventTurnItemUpdated,
				Driver:   domain.DriverMock,
				ThreadID: tid,
				RunID:    &run1,
				TurnItem: &domain.TurnItem{
					ID:        cmd1,
					Type:      domain.TurnItemCommandExecution,
					ThreadID:  tid,
					RunID:     &run1,
					Status:    domain.TurnItemStatusCompleted,
					Command:   "echo abc",
					Output:    "abc",
					UpdatedAt: baseTime.Add(5 * time.Millisecond),
				},
				Timestamp: baseTime.Add(5 * time.Millisecond),
			},
			{Type: provider.EventTextDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, MessageID: &msg1, Delta: "r1-", Timestamp: baseTime.Add(6 * time.Millisecond)},
			{Type: provider.EventTextDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, MessageID: &msg1, Delta: "end ", Timestamp: baseTime.Add(7 * time.Millisecond)},
			{Type: provider.EventTextDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run2, MessageID: &msg1, Delta: "r2-", Timestamp: baseTime.Add(8 * time.Millisecond)},
			{Type: provider.EventTextDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run2, MessageID: &msg1, Delta: "end", Timestamp: baseTime.Add(9 * time.Millisecond)},
			{Type: provider.EventReasoningDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, Delta: "anon1", Timestamp: baseTime.Add(10 * time.Millisecond)},
			{Type: provider.EventReasoningDelta, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, Delta: "anon2", Timestamp: baseTime.Add(11 * time.Millisecond)},
			{Type: provider.EventTurnTerminal, Driver: domain.DriverMock, ThreadID: tid, RunID: &run1, TerminalStatus: domain.RunStatusCompleted, Timestamp: baseTime.Add(12 * time.Millisecond)},
		}

		check.NoError(t, env.engine.Runtime.ingestProviderEvents(ctx, batch), "ingest interleaved batch")

		after, err := env.engine.store.Events().Read(ctx, store.EventQuery{ThreadID: tid})
		check.NoError(t, err, "read events after batch")
		added := after[len(before):]

		var cmd1Events []TurnItemUpdatedPayload
		var msgDeltas []string
		for _, se := range added {
			switch se.Event.Type {
			case domain.EventTurnItemUpdated:
				p, err := decodePayload[TurnItemUpdatedPayload](se.Event)
				check.NoError(t, err, "decode turn item event")
				if p.Item.ID == cmd1 {
					cmd1Events = append(cmd1Events, p)
				}
			case domain.EventMessageUpdated:
				p, err := decodePayload[MessageUpdatedPayload](se.Event)
				check.NoError(t, err, "decode message event")
				if p.AppendDelta {
					msgDeltas = append(msgDeltas, p.Message.Text)
				}
			}
		}
		if len(cmd1Events) != 3 ||
			!cmd1Events[0].AppendOutputDelta || cmd1Events[0].Item.Output != "ab" ||
			!cmd1Events[1].AppendOutputDelta || cmd1Events[1].Item.Output != "c" ||
			cmd1Events[2].AppendOutputDelta || cmd1Events[2].Item.Status != domain.TurnItemStatusCompleted {
			t.Fatalf("unexpected cmd1 event sequence: %+v", cmd1Events)
		}
		if !slices.Equal(msgDeltas, []string{"r1-end ", "r2-end"}) {
			t.Fatalf("unexpected message deltas across run boundary: %q", msgDeltas)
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
			t.Fatalf("stored and rebuilt projections diverged:\nstored:  %+v\nrebuilt: %+v", stored, rebuilt)
		}
		var anonCount int
		for _, it := range stored.TurnItems {
			if it.Type == domain.TurnItemReasoning {
				anonCount++
			}
		}
		if anonCount != 2 {
			t.Fatalf("expected 2 separate reasoning items for nil ItemID deltas, got %d", anonCount)
		}
	})
}

func TestTypedProjectionDispatchParityAndNoRedundantUnmarshal(t *testing.T) {
	t.Parallel()

	t.Run("typed_emit_matches_apply_event_replay", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		tid := domain.NewThreadID()
		pid := domain.NewProjectID()
		runID := domain.NewRunID()
		attID := domain.NewRunAttemptID()
		nodeID := domain.NewNodeID()
		sessID := domain.NewProviderSessionID()
		ptID := domain.NewProviderThreadID()
		turnID := domain.NewProviderTurnID()
		reqID := domain.NewRuntimeRequestID()
		msgID := domain.NewMessageID()
		itemID := domain.NewTurnItemID()
		planID := domain.NewPlanID()
		scopeID := domain.NewCheckpointScopeID()
		cpID := domain.NewCheckpointID()
		handoffID := domain.NewContextHandoffID()
		transferID := domain.NewContextTransferID()

		change := &threadChange{
			cmdID:  domain.NewCommandID(),
			driver: domain.DriverMock,
			now:    now,
			proj:   &domain.ThreadProjection{Thread: domain.AppThread{ID: tid}},
		}

		check.NoError(t, change.emit(domain.EventThreadCreated, domain.AppThread{
			ID:                 tid,
			ProjectID:          pid,
			Title:              "Parity Thread",
			ProviderInstanceID: "mock",
			CreatedAt:          now,
			UpdatedAt:          now,
		}, nil, nil), "emit ThreadCreated")

		newTitle := "Updated Title"
		check.NoError(t, change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{Title: &newTitle}, nil, nil), "emit MetadataUpdated")
		check.NoError(t, change.emit(domain.EventThreadTagsUpdated, ThreadTagsUpdatedPayload{Tags: []string{"perf", "streaming"}}, nil, nil), "emit TagsUpdated")
		check.NoError(t, change.emit(domain.EventThreadPinnedUpdated, ThreadPinnedUpdatedPayload{Pinned: true, PinnedAt: &now}, nil, nil), "emit PinnedUpdated")
		check.NoError(t, change.emit(domain.EventRunCreated, domain.Run{
			ID:        runID,
			ThreadID:  tid,
			Ordinal:   1,
			Status:    domain.RunStatusRunning,
			StartedAt: &now,
		}, &runID, &nodeID), "emit RunCreated")
		check.NoError(t, change.emit(domain.EventRunAttemptCreated, domain.RunAttempt{
			ID:         attID,
			RunID:      runID,
			RootNodeID: nodeID,
			Status:     domain.RunAttemptStatusRunning,
		}, &runID, &nodeID), "emit RunAttemptCreated")
		check.NoError(t, change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
			ID:         nodeID,
			ThreadID:   tid,
			RunID:      &runID,
			RootNodeID: nodeID,
			Status:     domain.NodeStatusRunning,
		}, &runID, &nodeID), "emit NodeUpdated")
		check.NoError(t, change.emit(domain.EventProviderSessionAttached, domain.ProviderSession{
			ID:                 sessID,
			ProviderInstanceID: "mock",
			Status:             domain.ProviderSessionReady,
		}, &runID, nil), "emit ProviderSessionAttached")
		check.NoError(t, change.emit(domain.EventProviderThreadUpdated, domain.ProviderThread{
			ID:                 ptID,
			AppThreadID:        &tid,
			ProviderInstanceID: "mock",
			Status:             domain.ProviderThreadActive,
		}, &runID, nil), "emit ProviderThreadUpdated")
		check.NoError(t, change.emit(domain.EventProviderTurnUpdated, domain.ProviderTurn{
			ID:     turnID,
			NodeID: nodeID,
			Status: domain.ProviderTurnRunning,
		}, &runID, &nodeID), "emit ProviderTurnUpdated")
		check.NoError(t, change.emit(domain.EventRuntimeRequestUpdated, domain.RuntimeRequest{
			ID:       reqID,
			ThreadID: tid,
			RunID:    &runID,
			NodeID:   nodeID,
			Status:   domain.RuntimeRequestPending,
		}, &runID, &nodeID), "emit RuntimeRequestUpdated")
		check.NoError(t, change.emitMessage(domain.ConversationMessage{
			ID:        msgID,
			ThreadID:  tid,
			RunID:     &runID,
			Role:      domain.MessageRoleAssistant,
			Text:      "hello ",
			Streaming: true,
			CreatedAt: now,
			UpdatedAt: now,
		}, true), "emit MessageUpdated delta 1")
		check.NoError(t, change.emitMessage(domain.ConversationMessage{
			ID:        msgID,
			ThreadID:  tid,
			RunID:     &runID,
			Role:      domain.MessageRoleAssistant,
			Text:      "world",
			Streaming: false,
			UpdatedAt: now.Add(time.Second),
		}, true), "emit MessageUpdated delta 2")
		check.NoError(t, change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				Type:      domain.TurnItemCommandExecution,
				ThreadID:  tid,
				RunID:     &runID,
				Status:    domain.TurnItemStatusRunning,
				Output:    "line1\n",
				UpdatedAt: now,
			},
			AppendOutputDelta: true,
		}, &runID, nil), "emit TurnItemUpdated delta 1")
		check.NoError(t, change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				Type:      domain.TurnItemCommandExecution,
				ThreadID:  tid,
				RunID:     &runID,
				Status:    domain.TurnItemStatusRunning,
				Output:    "line2\n",
				UpdatedAt: now.Add(time.Second),
			},
			AppendOutputDelta: true,
		}, &runID, nil), "emit TurnItemUpdated delta 2")
		check.NoError(t, change.emit(domain.EventPlanUpdated, domain.PlanArtifact{
			ID:       planID,
			ThreadID: tid,
			RunID:    &runID,
			NodeID:   nodeID,
			Status:   domain.PlanStatusDraft,
		}, &runID, &nodeID), "emit PlanUpdated")
		check.NoError(t, change.emit(domain.EventCheckpointScopeCreated, domain.CheckpointScope{
			ID:       scopeID,
			ThreadID: tid,
			RunID:    &runID,
		}, &runID, nil), "emit CheckpointScopeCreated")
		check.NoError(t, change.emit(domain.EventCheckpointCaptured, domain.Checkpoint{
			ID:       cpID,
			ThreadID: tid,
			RunID:    &runID,
			ScopeID:  scopeID,
			Status:   domain.CheckpointStatusReady,
		}, &runID, nil), "emit CheckpointCaptured")
		check.NoError(t, change.emit(domain.EventContextHandoffUpdated, domain.ContextHandoff{
			ID:       handoffID,
			ThreadID: tid,
		}, nil, nil), "emit ContextHandoffUpdated")
		check.NoError(t, change.emit(domain.EventContextTransferCreated, domain.ContextTransfer{
			ID:             transferID,
			SourceThreadID: tid,
			TargetThreadID: tid,
		}, nil, nil), "emit ContextTransferCreated")

		var replayed domain.ThreadProjection
		for _, ev := range change.events {
			check.NoError(t, ApplyEvent(&replayed, ev), "ApplyEvent replay")
		}
		if !reflect.DeepEqual(*change.proj, replayed) {
			t.Fatalf("typed projection diverged from ApplyEvent replay:\nlive:     %+v\nreplayed: %+v", *change.proj, replayed)
		}
	})

	t.Run("typed_apply_and_search_sync_skip_payload_unmarshal", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		tid := domain.NewThreadID()
		msgID := domain.NewMessageID()
		itemID := domain.NewTurnItemID()
		badJSON := json.RawMessage("{not valid json")

		proj := domain.ThreadProjection{Thread: domain.AppThread{ID: tid}}
		msgPayload := MessageUpdatedPayload{
			Message: domain.ConversationMessage{
				ID:        msgID,
				ThreadID:  tid,
				Role:      domain.MessageRoleAssistant,
				Text:      "typed-delta",
				Streaming: true,
				UpdatedAt: now,
			},
			AppendDelta: true,
		}
		msgEv := domain.DomainEvent{
			Type:       domain.EventMessageUpdated,
			ThreadID:   tid,
			Payload:    badJSON,
			OccurredAt: now,
		}
		check.NoError(t, applyEvent(&proj, msgEv, msgPayload), "applyEvent typed message")
		if len(proj.Messages) != 1 || proj.Messages[0].Text != "typed-delta" {
			t.Fatalf("unexpected message after typed apply: %+v", proj.Messages)
		}
		plan := updateSearchSyncPlan(initialSearchSyncPlan(), msgEv, msgPayload)
		if plan.Mode != store.SearchSyncSkip || !plan.SkipAttachments || !plan.SkipWorktrees {
			t.Fatalf("typed streaming message delta triggered fallback or wrong plan: %+v", plan)
		}

		itemPayload := TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				Type:      domain.TurnItemCommandExecution,
				ThreadID:  tid,
				Output:    "typed-output",
				UpdatedAt: now,
			},
			AppendOutputDelta: true,
		}
		itemEv := domain.DomainEvent{
			Type:       domain.EventTurnItemUpdated,
			ThreadID:   tid,
			Payload:    badJSON,
			OccurredAt: now,
		}
		check.NoError(t, applyEvent(&proj, itemEv, itemPayload), "applyEvent typed turn item")
		if len(proj.TurnItems) != 1 || proj.TurnItems[0].Output != "typed-output" {
			t.Fatalf("unexpected turn item after typed apply: %+v", proj.TurnItems)
		}
		plan = updateSearchSyncPlan(plan, itemEv, itemPayload)
		if plan.Mode != store.SearchSyncSkip || !plan.SkipAttachments || !plan.SkipWorktrees {
			t.Fatalf("typed output delta triggered fallback or wrong plan: %+v", plan)
		}
	})
}

func TestPrecomputedSearchSyncPlanMatchesClassifySearchSync(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	tid := domain.NewThreadID()
	pid := domain.NewProjectID()
	runID := domain.NewRunID()
	msg1 := domain.NewMessageID()
	msg2 := domain.NewMessageID()
	itemID := domain.NewTurnItemID()
	title := "Renamed"
	worktrees := []domain.ThreadRepoWorktree{{Name: "r1", RepoPath: "/tmp/r1", WorktreePath: "/tmp/wt"}}

	cases := []struct {
		name string
		emit func(c *threadChange) error
	}{
		{
			name: "thread_created",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventThreadCreated, domain.AppThread{ID: tid, ProjectID: pid}, nil, nil)
			},
		},
		{
			name: "thread_deleted",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventThreadDeleted, ThreadDeletedPayload{DeletedAt: now}, nil, nil)
			},
		},
		{
			name: "checkpoint_rollback_completed",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventCheckpointRollbackCompleted, CheckpointRollbackCompletedPayload{}, nil, nil)
			},
		},
		{
			name: "context_handoff_updated",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventContextHandoffUpdated, domain.ContextHandoff{ID: domain.NewContextHandoffID(), ThreadID: tid}, nil, nil)
			},
		},
		{
			name: "runtime_request_updated",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventRuntimeRequestUpdated, domain.RuntimeRequest{ID: domain.NewRuntimeRequestID(), ThreadID: tid}, nil, nil)
			},
		},
		{
			name: "metadata_title_only",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{Title: &title}, nil, nil)
			},
		},
		{
			name: "metadata_project_change",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{ProjectID: &pid}, nil, nil)
			},
		},
		{
			name: "metadata_worktrees",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{RepoWorktrees: &worktrees}, nil, nil)
			},
		},
		{
			name: "run_running",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventRunCreated, domain.Run{ID: runID, ThreadID: tid, Status: domain.RunStatusRunning, StartedAt: &now}, &runID, nil)
			},
		},
		{
			name: "run_hidden_cancelled",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventRunUpdated, domain.Run{ID: runID, ThreadID: tid, Status: domain.RunStatusCancelled}, &runID, nil)
			},
		},
		{
			name: "message_streaming_delta",
			emit: func(c *threadChange) error {
				return c.emitMessage(domain.ConversationMessage{ID: msg1, ThreadID: tid, Streaming: true, Text: "hi"}, true)
			},
		},
		{
			name: "message_streaming_delta_with_attachments",
			emit: func(c *threadChange) error {
				return c.emitMessage(domain.ConversationMessage{
					ID:          msg1,
					ThreadID:    tid,
					Streaming:   true,
					Text:        "hi",
					Attachments: []domain.ChatAttachment{{ID: "att_1"}},
				}, true)
			},
		},
		{
			name: "message_settled_non_delta_deduped",
			emit: func(c *threadChange) error {
				if err := c.emitMessage(domain.ConversationMessage{ID: msg1, ThreadID: tid, Streaming: false, Text: "one"}, false); err != nil {
					return err
				}
				if err := c.emitMessage(domain.ConversationMessage{ID: msg1, ThreadID: tid, Streaming: false, Text: "one-updated"}, false); err != nil {
					return err
				}
				return c.emitMessage(domain.ConversationMessage{ID: msg2, ThreadID: tid, Streaming: false, Text: "two"}, false)
			},
		},
		{
			name: "turn_item_output_delta",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
					Item:              domain.TurnItem{ID: itemID, ThreadID: tid, Output: "ok"},
					AppendOutputDelta: true,
				}, nil, nil)
			},
		},
		{
			name: "turn_item_text_delta_with_attachments",
			emit: func(c *threadChange) error {
				return c.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
					Item: domain.TurnItem{
						ID:          itemID,
						ThreadID:    tid,
						Text:        "ok",
						Attachments: []domain.ChatAttachment{{ID: "att_2"}},
					},
					AppendTextDelta: true,
				}, nil, nil)
			},
		},
		{
			name: "turn_item_non_delta",
			emit: func(c *threadChange) error {
				return c.emitItem(domain.TurnItem{ID: itemID, ThreadID: tid, Text: "final"})
			},
		},
		{
			name: "absorbed_subchange",
			emit: func(c *threadChange) error {
				if err := c.emitMessage(domain.ConversationMessage{ID: msg1, ThreadID: tid, Streaming: false, Text: "a"}, false); err != nil {
					return err
				}
				sub := &threadChange{cmdID: domain.NewCommandID(), now: now, proj: c.proj}
				if err := sub.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{ClearWorktree: true}, nil, nil); err != nil {
					return err
				}
				if err := sub.emitMessage(domain.ConversationMessage{ID: msg2, ThreadID: tid, Streaming: false, Text: "b"}, false); err != nil {
					return err
				}
				c.absorb(sub)
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &threadChange{
				cmdID: domain.NewCommandID(),
				now:   now,
				proj:  &domain.ThreadProjection{Thread: domain.AppThread{ID: tid}},
			}
			check.NoError(t, tc.emit(c), "emit events")
			want := classifySearchSync(c.events)[tid]
			if !reflect.DeepEqual(c.searchSync, want) {
				t.Fatalf("precomputed SearchSyncPlan = %+v, want %+v", c.searchSync, want)
			}
		})
	}
}
