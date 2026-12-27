package orchestrator

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func newRecoveryTestEngine(t *testing.T, dbPath string) (*Engine, *store.Store, domain.ProjectID) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg := provider.NewRegistry()
	if err := reg.Register(mock.New()); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		WorkerCount:        1,
		WorkerPollInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close(context.Background()) })

	projectID := domain.NewProjectID()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projectID,
		Title:         "Recovery Test Project",
		WorkspaceRoot: t.TempDir(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("Projects.Upsert: %v", err)
	}
	return engine, st, projectID
}

func makeCleanRecoveryBase(projectID domain.ProjectID, threadID domain.ThreadID, ts time.Time) domain.ThreadProjection {
	return domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projectID,
			Title:              "Recovery test thread",
			ProviderInstanceID: "mock",
			RuntimeMode:        domain.RuntimeModeFullAccess,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: threadID},
			CreatedAt:          ts,
			UpdatedAt:          ts,
		},
		UpdatedAt: ts,
	}
}

func TestRecoverOnStartupParityWithProjectionNeedsRecovery(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		dirty func(p *domain.ThreadProjection)
	}{
		{
			name: "non_stopped_provider_session",
			dirty: func(p *domain.ThreadProjection) {
				p.ProviderSessions = append(p.ProviderSessions, domain.ProviderSession{
					ID:                 domain.NewProviderSessionID(),
					Driver:             domain.DriverMock,
					ProviderInstanceID: "mock",
					Status:             domain.ProviderSessionReady,
					CreatedAt:          now,
					UpdatedAt:          now,
				})
			},
		},
		{
			name: "active_provider_thread",
			dirty: func(p *domain.ThreadProjection) {
				tid := p.Thread.ID
				p.ProviderThreads = append(p.ProviderThreads, domain.ProviderThread{
					ID:                 domain.NewProviderThreadID(),
					Driver:             domain.DriverMock,
					ProviderInstanceID: "mock",
					AppThreadID:        &tid,
					Status:             domain.ProviderThreadActive,
					CreatedAt:          now,
					UpdatedAt:          now,
				})
			},
		},
		{
			name: "active_run",
			dirty: func(p *domain.ThreadProjection) {
				p.Runs = append(p.Runs, domain.Run{
					ID:                 domain.NewRunID(),
					ThreadID:           p.Thread.ID,
					Ordinal:            1,
					ProviderInstanceID: "mock",
					Status:             domain.RunStatusRunning,
					RequestedAt:        now,
				})
			},
		},
		{
			name: "queued_continuation",
			dirty: func(p *domain.ThreadProjection) {
				sessID := domain.NewProviderSessionID()
				p.Runs = append(p.Runs, domain.Run{
					ID:                 domain.NewRunID(),
					ThreadID:           p.Thread.ID,
					Ordinal:            1,
					ProviderInstanceID: "mock",
					Status:             domain.RunStatusQueued,
					QueueHeld:          true,
					ContinuesSessionID: &sessID,
					RequestedAt:        now,
				})
			},
		},
		{
			name: "queued_goal_continuation",
			dirty: func(p *domain.ThreadProjection) {
				p.Runs = append(p.Runs, domain.Run{
					ID:                 domain.NewRunID(),
					ThreadID:           p.Thread.ID,
					Ordinal:            1,
					ProviderInstanceID: "mock",
					Status:             domain.RunStatusQueued,
					QueueHeld:          true,
					GoalContinuation:   true,
					RequestedAt:        now,
				})
			},
		},
		{
			name: "unheld_queued_run",
			dirty: func(p *domain.ThreadProjection) {
				p.Runs = append(p.Runs, domain.Run{
					ID:                 domain.NewRunID(),
					ThreadID:           p.Thread.ID,
					Ordinal:            1,
					ProviderInstanceID: "mock",
					Status:             domain.RunStatusQueued,
					QueueHeld:          false,
					RequestedAt:        now,
				})
			},
		},
		{
			name: "background_waits",
			dirty: func(p *domain.ThreadProjection) {
				p.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{
					TaskID:  string(domain.NewNodeID()),
					RunID:   domain.NewRunID(),
					Awaited: true,
				}}
			},
		},
		{
			name: "pending_runtime_request",
			dirty: func(p *domain.ThreadProjection) {
				p.RuntimeRequests = append(p.RuntimeRequests, domain.RuntimeRequest{
					ID:        domain.NewRuntimeRequestID(),
					ThreadID:  p.Thread.ID,
					NodeID:    domain.NewNodeID(),
					Kind:      domain.RequestKindCommand,
					Status:    domain.RuntimeRequestPending,
					Prompt:    "approve?",
					CreatedAt: now,
				})
			},
		},
		{
			name: "open_attempt",
			dirty: func(p *domain.ThreadProjection) {
				p.Attempts = append(p.Attempts, domain.RunAttempt{
					ID:                 domain.NewRunAttemptID(),
					RunID:              domain.NewRunID(),
					AttemptOrdinal:     1,
					RootNodeID:         domain.NewNodeID(),
					ProviderInstanceID: "mock",
					ProviderThreadID:   domain.NewProviderThreadID(),
					Status:             domain.RunAttemptStatusRunning,
				})
			},
		},
		{
			name: "open_provider_turn",
			dirty: func(p *domain.ThreadProjection) {
				p.ProviderTurns = append(p.ProviderTurns, domain.ProviderTurn{
					ID:               domain.NewProviderTurnID(),
					ProviderThreadID: domain.NewProviderThreadID(),
					NodeID:           domain.NewNodeID(),
					Ordinal:          1,
					Status:           domain.ProviderTurnRunning,
				})
			},
		},
		{
			name: "active_node",
			dirty: func(p *domain.ThreadProjection) {
				nodeID := domain.NewNodeID()
				p.Nodes = append(p.Nodes, domain.ExecutionNode{
					ID:         nodeID,
					ThreadID:   p.Thread.ID,
					RootNodeID: nodeID,
					Kind:       domain.NodeKindRootTurn,
					Status:     domain.NodeStatusRunning,
				})
			},
		},
		{
			name: "streaming_message",
			dirty: func(p *domain.ThreadProjection) {
				p.Messages = append(p.Messages, domain.ConversationMessage{
					ID:        domain.NewMessageID(),
					ThreadID:  p.Thread.ID,
					Role:      domain.MessageRoleAssistant,
					Text:      "partial",
					Streaming: true,
					CreatedAt: now,
					UpdatedAt: now,
				})
			},
		},
		{
			name: "open_turn_item",
			dirty: func(p *domain.ThreadProjection) {
				p.TurnItems = append(p.TurnItems, domain.TurnItem{
					ID:        domain.NewTurnItemID(),
					Type:      domain.TurnItemCommandExecution,
					ThreadID:  p.Thread.ID,
					Status:    domain.TurnItemStatusRunning,
					UpdatedAt: now,
				})
			},
		},
		{
			name: "streaming_turn_item",
			dirty: func(p *domain.ThreadProjection) {
				p.TurnItems = append(p.TurnItems, domain.TurnItem{
					ID:        domain.NewTurnItemID(),
					Type:      domain.TurnItemAssistantMessage,
					ThreadID:  p.Thread.ID,
					Status:    domain.TurnItemStatusCompleted,
					Streaming: true,
					UpdatedAt: now,
				})
			},
		},
		{
			name: "running_non_app_owned_subagent",
			dirty: func(p *domain.ThreadProjection) {
				p.Subagents = append(p.Subagents, domain.Subagent{
					ID:                 domain.NewNodeID(),
					ThreadID:           p.Thread.ID,
					ParentNodeID:       domain.NewNodeID(),
					Origin:             domain.SubagentOriginProviderNative,
					Driver:             domain.DriverMock,
					ProviderInstanceID: "mock",
					Status:             domain.SubagentStatusRunning,
					UpdatedAt:          now,
				})
			},
		},
		{
			name: "active_goal",
			dirty: func(p *domain.ThreadProjection) {
				p.Thread.Goal = &domain.ThreadGoal{
					Criteria:  "finish task",
					Status:    domain.ThreadGoalActive,
					MaxTurns:  5,
					UpdatedAt: now,
				}
			},
		},
		{
			name: "pending_rollback_request",
			dirty: func(p *domain.ThreadProjection) {
				reqID := domain.NewCommandID()
				p.Thread.RollbackRequestID = &reqID
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			engine, st, projectID := newRecoveryTestEngine(t, filepath.Join(t.TempDir(), "state.db"))
			tid := domain.NewThreadID()
			proj := makeCleanRecoveryBase(projectID, tid, now)
			tc.dirty(&proj)

			if !domain.ProjectionNeedsRecovery(proj) {
				t.Fatalf("ProjectionNeedsRecovery = false before recovery, want true")
			}
			if err := st.Projections().Upsert(ctx, proj, 1); err != nil {
				t.Fatalf("Upsert: %v", err)
			}

			summary, err := engine.RecoverOnStartup(ctx)
			if err != nil {
				t.Fatalf("RecoverOnStartup: %v", err)
			}
			if summary.SettledThreads != 1 {
				t.Fatalf("SettledThreads = %d, want 1", summary.SettledThreads)
			}

			after, ok, err := st.Projections().Get(ctx, tid)
			if err != nil || !ok {
				t.Fatalf("Get after recovery: ok=%v err=%v", ok, err)
			}
			if domain.ProjectionNeedsRecovery(after) {
				t.Fatalf("ProjectionNeedsRecovery = true after recovery committed, want false")
			}
			candidates, err := st.Projections().ListRecoveryCandidateThreadIDs(ctx)
			if err != nil {
				t.Fatalf("ListRecoveryCandidateThreadIDs: %v", err)
			}
			if len(candidates) != 0 {
				t.Fatalf("recovery candidates after recovery = %v, want empty", candidates)
			}
		})
	}
}

func TestRecoverOnStartupPreservesCheckpointWaitAndHandlesRetiredRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	engine, st, projectID := newRecoveryTestEngine(t, filepath.Join(t.TempDir(), "state.db"))

	// 1. Waiting run with pending checkpoint.capture effect must keep RunStatusWaiting.
	waitingTID := domain.NewThreadID()
	waitingRunID := domain.NewRunID()
	waitingProj := makeCleanRecoveryBase(projectID, waitingTID, now)
	waitingProj.Runs = []domain.Run{{
		ID:                 waitingRunID,
		ThreadID:           waitingTID,
		Ordinal:            1,
		ProviderInstanceID: "mock",
		Status:             domain.RunStatusWaiting,
		RequestedAt:        now,
	}}
	if err := st.Projections().Upsert(ctx, waitingProj, 1); err != nil {
		t.Fatalf("Upsert waiting thread: %v", err)
	}
	if err := st.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:        domain.NewEffectID(),
		CommandID: domain.NewCommandID(),
		ThreadID:  waitingTID,
		Request: domain.OutboxEffectRequest{
			Type:  domain.EffectCheckpointCapture,
			RunID: &waitingRunID,
		},
	}}); err != nil {
		t.Fatalf("Enqueue checkpoint.capture: %v", err)
	}

	// 2. Clean projection with resolved RuntimeRequest + unsettled runtime_request.respond outbox effect.
	retiredTID := domain.NewThreadID()
	reqID := domain.NewRuntimeRequestID()
	retiredProj := makeCleanRecoveryBase(projectID, retiredTID, now)
	retiredProj.RuntimeRequests = []domain.RuntimeRequest{{
		ID:        reqID,
		ThreadID:  retiredTID,
		NodeID:    domain.NewNodeID(),
		Kind:      domain.RequestKindCommand,
		Status:    domain.RuntimeRequestResolved,
		CreatedAt: now,
	}}
	if domain.ProjectionNeedsRecovery(retiredProj) {
		t.Fatal("expected resolved runtime request projection to have ProjectionNeedsRecovery == false")
	}
	if err := st.Projections().Upsert(ctx, retiredProj, 1); err != nil {
		t.Fatalf("Upsert retired request thread: %v", err)
	}
	if err := st.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:        domain.NewEffectID(),
		CommandID: domain.NewCommandID(),
		ThreadID:  retiredTID,
		Request: domain.OutboxEffectRequest{
			Type:      domain.EffectRuntimeRequestRespond,
			RequestID: &reqID,
		},
	}}); err != nil {
		t.Fatalf("Enqueue runtime_request.respond: %v", err)
	}

	// 3. Clean thread with app-owned subagent + held normal queued run + queued user message item.
	appOwnedTID := domain.NewThreadID()
	appSubID := domain.NewNodeID()
	appOwnedProj := makeCleanRecoveryBase(projectID, appOwnedTID, now)
	appOwnedProj.Subagents = []domain.Subagent{{
		ID:                 appSubID,
		ThreadID:           appOwnedTID,
		ParentNodeID:       domain.NewNodeID(),
		Origin:             domain.SubagentOriginAppOwned,
		Driver:             domain.DriverMock,
		ProviderInstanceID: "mock",
		Status:             domain.SubagentStatusRunning,
		UpdatedAt:          now,
	}}
	appOwnedProj.Nodes = []domain.ExecutionNode{{
		ID:         appSubID,
		ThreadID:   appOwnedTID,
		RootNodeID: appSubID,
		Kind:       domain.NodeKindSubagent,
		Status:     domain.NodeStatusRunning,
	}}
	appOwnedProj.Runs = []domain.Run{{
		ID:                 domain.NewRunID(),
		ThreadID:           appOwnedTID,
		Ordinal:            1,
		ProviderInstanceID: "mock",
		Status:             domain.RunStatusQueued,
		QueueHeld:          true,
		RequestedAt:        now,
	}}
	appOwnedProj.TurnItems = []domain.TurnItem{{
		ID:          domain.NewTurnItemID(),
		Type:        domain.TurnItemUserMessage,
		ThreadID:    appOwnedTID,
		Status:      domain.TurnItemStatusPending,
		InputIntent: domain.InputIntentQueuedTurn,
		UpdatedAt:   now,
	}}
	if domain.ProjectionNeedsRecovery(appOwnedProj) {
		t.Fatal("expected app-owned subagent + held queue thread to have ProjectionNeedsRecovery == false")
	}
	if err := st.Projections().Upsert(ctx, appOwnedProj, 1); err != nil {
		t.Fatalf("Upsert app-owned thread: %v", err)
	}

	summary, err := engine.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if summary.InterruptedRuns != 0 {
		t.Fatalf("InterruptedRuns = %d, want 0 (waiting run with pending checkpoint must be preserved)", summary.InterruptedRuns)
	}
	if summary.ClosedRequests != 1 {
		t.Fatalf("ClosedRequests = %d, want 1 (retired request must be cancelled)", summary.ClosedRequests)
	}
	if summary.SettledThreads != 1 {
		t.Fatalf("SettledThreads = %d, want 1", summary.SettledThreads)
	}

	gotWaiting, ok, err := st.Projections().Get(ctx, waitingTID)
	if err != nil || !ok {
		t.Fatalf("Get waiting thread: ok=%v err=%v", ok, err)
	}
	if gotWaiting.Runs[0].Status != domain.RunStatusWaiting {
		t.Fatalf("waiting run status = %s, want waiting", gotWaiting.Runs[0].Status)
	}

	gotRetired, ok, err := st.Projections().Get(ctx, retiredTID)
	if err != nil || !ok {
		t.Fatalf("Get retired thread: ok=%v err=%v", ok, err)
	}
	if gotRetired.RuntimeRequests[0].Status != domain.RuntimeRequestCancelled {
		t.Fatalf("retired request status = %s, want cancelled", gotRetired.RuntimeRequests[0].Status)
	}
}

func TestRecoverOnStartupQueryCountScalesWithDirtyThreads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	engine, st, projectID := newRecoveryTestEngine(t, filepath.Join(t.TempDir(), "state.db"))

	const (
		idleCount  = 500
		dirtyCount = 3
	)
	dirtyIDs := make([]domain.ThreadID, 0, dirtyCount)
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		ps := tx.Projections()
		for i := range idleCount {
			tid := domain.NewThreadID()
			proj := makeIdleBenchmarkProjection(projectID, tid, now.Add(-time.Duration(i+1)*time.Minute), "idle message", 2)
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
				return err
			}
		}
		for i := range dirtyCount {
			tid := domain.NewThreadID()
			dirtyIDs = append(dirtyIDs, tid)
			proj := makeDirtyBenchmarkProjection(projectID, tid, now.Add(time.Duration(i+1)*time.Second), "dirty message")
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed threads: %v", err)
	}

	var projJSONReads atomic.Int64
	var outboxRowReads atomic.Int64

	conn, err := st.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("DB().Conn: %v", err)
	}
	if err := conn.Raw(func(driverConn any) error {
		reg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("driverConn %T does not implement AuthorizerRegisterer", driverConn)
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite3.SQLITE_READ {
				if arg1 == "thread_projections" && arg2 == "projection_json" {
					projJSONReads.Add(1)
				}
				if arg1 == "outbox_effects" && arg2 == "attempt_count" {
					outboxRowReads.Add(1)
				}
			}
			return sqlite3.SQLITE_OK
		})
	}); err != nil {
		_ = conn.Close()
		t.Fatalf("RegisterAuthorizer: %v", err)
	}
	_ = conn.Close()

	summary, err := engine.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	if summary.SettledThreads != dirtyCount {
		t.Fatalf("SettledThreads = %d, want %d", summary.SettledThreads, dirtyCount)
	}
	if got := projJSONReads.Load(); got != dirtyCount {
		t.Fatalf("projection_json reads = %d, want %d (must not scan all %d idle threads)", got, dirtyCount, idleCount)
	}
	if got := outboxRowReads.Load(); got != 1 {
		t.Fatalf("unsettled outbox queries = %d, want 1 batched query", got)
	}

	for _, tid := range dirtyIDs {
		proj, ok, err := st.Projections().Get(ctx, tid)
		if err != nil || !ok {
			t.Fatalf("Get(%s): ok=%v err=%v", tid, ok, err)
		}
		if domain.ProjectionNeedsRecovery(proj) {
			t.Fatalf("thread %s still needs recovery after RecoverOnStartup", tid)
		}
	}

	// Second recovery on now-idle workspace must decode zero projections and run zero unsettled outbox queries.
	projJSONReads.Store(0)
	outboxRowReads.Store(0)
	summary2, err := engine.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("second RecoverOnStartup: %v", err)
	}
	if summary2.SettledThreads != 0 {
		t.Fatalf("second SettledThreads = %d, want 0", summary2.SettledThreads)
	}
	if got := projJSONReads.Load(); got != 0 {
		t.Fatalf("idle restart projection_json reads = %d, want 0", got)
	}
	if got := outboxRowReads.Load(); got != 0 {
		t.Fatalf("idle restart unsettled outbox queries = %d, want 0", got)
	}
}

func TestRecoverOnStartupAfterMigration20Backfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")

	engine1, st1, projectID := newRecoveryTestEngine(t, dbPath)
	cleanID := domain.NewThreadID()
	dirtyID1 := domain.NewThreadID()
	dirtyID2 := domain.NewThreadID()
	for _, proj := range []domain.ThreadProjection{
		makeIdleBenchmarkProjection(projectID, cleanID, now, "clean", 1),
		makeDirtyBenchmarkProjection(projectID, dirtyID1, now.Add(time.Second), "dirty 1"),
		makeDirtyBenchmarkProjection(projectID, dirtyID2, now.Add(2*time.Second), "dirty 2"),
	} {
		if err := st1.Projections().Upsert(ctx, proj, 1); err != nil {
			t.Fatalf("Upsert(%s): %v", proj.Thread.ID, err)
		}
	}

	// Simulate pre-v20 state: clear needs_recovery back to 0 and roll schema_migrations back to 19.
	if _, err := st1.DB().ExecContext(ctx, "DROP INDEX idx_projections_needs_recovery"); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if _, err := st1.DB().ExecContext(ctx, "ALTER TABLE thread_projections DROP COLUMN needs_recovery"); err != nil {
		t.Fatalf("drop needs_recovery: %v", err)
	}
	if _, err := st1.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 20"); err != nil {
		t.Fatalf("rollback schema_migrations: %v", err)
	}
	_ = engine1.Close(ctx)
	_ = st1.Close()

	// Reopen store (runs migration 20 backfill) and launch fresh engine.
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open (upgrade to v20): %v", err)
	}
	defer st2.Close()

	candidates, err := st2.Projections().ListRecoveryCandidateThreadIDs(ctx)
	if err != nil {
		t.Fatalf("ListRecoveryCandidateThreadIDs: %v", err)
	}
	slices.Sort(candidates)
	wantCandidates := []domain.ThreadID{dirtyID1, dirtyID2}
	slices.Sort(wantCandidates)
	if !slices.Equal(candidates, wantCandidates) {
		t.Fatalf("candidates after v20 backfill = %v, want %v", candidates, wantCandidates)
	}

	reg := provider.NewRegistry()
	if err := reg.Register(mock.New()); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}
	engine2, err := NewEngine(EngineConfig{
		Store:              st2,
		Registry:           reg,
		DisableCheckpoints: true,
		WorkerCount:        1,
		WorkerPollInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer engine2.Close(ctx)

	summary, err := engine2.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverOnStartup after migration: %v", err)
	}
	if summary.SettledThreads != 2 || summary.InterruptedRuns != 2 {
		t.Fatalf("summary = %+v, want SettledThreads=2 InterruptedRuns=2", summary)
	}
}

func seedBenchmarkRecoveryWorkspace(b *testing.B, idleCount, dirtyCount int) (*Engine, *store.Store, []domain.ThreadProjection) {
	b.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	mockAdapter := mock.New()
	reg := provider.NewRegistry()
	if err := reg.Register(mockAdapter); err != nil {
		b.Fatalf("reg.Register: %v", err)
	}

	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		WorkerCount:        1,
		WorkerPollInterval: time.Hour,
	})
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	b.Cleanup(func() { _ = engine.Close(context.Background()) })

	projectID := domain.NewProjectID()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projectID,
		Title:         "Bench Project",
		WorkspaceRoot: b.TempDir(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		b.Fatalf("Projects.Upsert: %v", err)
	}

	largeBody := strings.Repeat("assistant response transcript payload line for benchmark coverage.\n", 24)
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		ps := tx.Projections()
		for i := range idleCount {
			tid := domain.NewThreadID()
			ts := now.Add(-time.Duration(i+1) * time.Minute)
			proj := makeIdleBenchmarkProjection(projectID, tid, ts, largeBody, 12)
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed idle threads: %v", err)
	}

	dirtyTemplates := make([]domain.ThreadProjection, 0, dirtyCount)
	for i := range dirtyCount {
		tid := domain.NewThreadID()
		ts := now.Add(time.Duration(i+1) * time.Second)
		dirtyTemplates = append(dirtyTemplates, makeDirtyBenchmarkProjection(projectID, tid, ts, largeBody))
	}
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		ps := tx.Projections()
		for _, proj := range dirtyTemplates {
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed dirty threads: %v", err)
	}

	return engine, st, dirtyTemplates
}

func makeIdleBenchmarkProjection(
	projectID domain.ProjectID,
	threadID domain.ThreadID,
	ts time.Time,
	body string,
	turns int,
) domain.ThreadProjection {
	runID := domain.NewRunID()
	rootNodeID := domain.NewNodeID()
	messages := make([]domain.ConversationMessage, 0, turns*2)
	items := make([]domain.TurnItem, 0, turns*2)
	for i := range turns {
		userMsgID := domain.NewMessageID()
		asstMsgID := domain.NewMessageID()
		messages = append(messages,
			domain.ConversationMessage{
				ID:        userMsgID,
				ThreadID:  threadID,
				RunID:     &runID,
				Role:      domain.MessageRoleUser,
				Text:      fmt.Sprintf("user prompt %d", i),
				CreatedAt: ts,
				UpdatedAt: ts,
			},
			domain.ConversationMessage{
				ID:        asstMsgID,
				ThreadID:  threadID,
				RunID:     &runID,
				Role:      domain.MessageRoleAssistant,
				Text:      body,
				CreatedAt: ts,
				UpdatedAt: ts,
			},
		)
		items = append(items,
			domain.TurnItem{
				ID:          domain.TurnItemID(fmt.Sprintf("itm_u_%d", i)),
				Type:        domain.TurnItemUserMessage,
				ThreadID:    threadID,
				RunID:       &runID,
				Ordinal:     i * 2,
				Status:      domain.TurnItemStatusCompleted,
				MessageID:   &userMsgID,
				Text:        fmt.Sprintf("user prompt %d", i),
				CompletedAt: &ts,
				UpdatedAt:   ts,
			},
			domain.TurnItem{
				ID:          domain.TurnItemID(fmt.Sprintf("itm_a_%d", i)),
				Type:        domain.TurnItemAssistantMessage,
				ThreadID:    threadID,
				RunID:       &runID,
				Ordinal:     i*2 + 1,
				Status:      domain.TurnItemStatusCompleted,
				MessageID:   &asstMsgID,
				Text:        body,
				CompletedAt: &ts,
				UpdatedAt:   ts,
			},
		)
	}
	return domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projectID,
			Title:              "Idle historical thread",
			ProviderInstanceID: "mock",
			RuntimeMode:        domain.RuntimeModeFullAccess,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: threadID},
			CreatedAt:          ts,
			UpdatedAt:          ts,
		},
		Runs: []domain.Run{{
			ID:                 runID,
			ThreadID:           threadID,
			Ordinal:            1,
			ProviderInstanceID: "mock",
			UserMessageID:      messages[0].ID,
			RootNodeID:         &rootNodeID,
			Status:             domain.RunStatusCompleted,
			RequestedAt:        ts,
			StartedAt:          &ts,
			CompletedAt:        &ts,
		}},
		Messages:  messages,
		TurnItems: items,
		UpdatedAt: ts,
	}
}

func makeDirtyBenchmarkProjection(
	projectID domain.ProjectID,
	threadID domain.ThreadID,
	ts time.Time,
	body string,
) domain.ThreadProjection {
	proj := makeIdleBenchmarkProjection(projectID, threadID, ts, body, 4)
	runID := domain.NewRunID()
	nodeID := domain.NewNodeID()
	attID := domain.NewRunAttemptID()
	sessID := domain.NewProviderSessionID()
	ptID := domain.NewProviderThreadID()
	turnID := domain.NewProviderTurnID()
	userMsgID := domain.NewMessageID()
	proj.ProviderSessions = append(proj.ProviderSessions, domain.ProviderSession{
		ID:                 sessID,
		Driver:             domain.DriverMock,
		ProviderInstanceID: "mock",
		Status:             domain.ProviderSessionRunning,
		CreatedAt:          ts,
		UpdatedAt:          ts,
	})
	proj.ProviderThreads = append(proj.ProviderThreads, domain.ProviderThread{
		ID:                 ptID,
		Driver:             domain.DriverMock,
		ProviderInstanceID: "mock",
		ProviderSessionID:  &sessID,
		AppThreadID:        &threadID,
		Status:             domain.ProviderThreadActive,
		CreatedAt:          ts,
		UpdatedAt:          ts,
	})
	proj.Runs = append(proj.Runs, domain.Run{
		ID:                 runID,
		ThreadID:           threadID,
		Ordinal:            2,
		ProviderInstanceID: "mock",
		ProviderThreadID:   &ptID,
		UserMessageID:      userMsgID,
		RootNodeID:         &nodeID,
		ActiveAttemptID:    &attID,
		Status:             domain.RunStatusRunning,
		RequestedAt:        ts,
		StartedAt:          &ts,
	})
	proj.Attempts = append(proj.Attempts, domain.RunAttempt{
		ID:                 attID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         nodeID,
		ProviderInstanceID: "mock",
		ProviderThreadID:   ptID,
		ProviderSessionID:  &sessID,
		ProviderTurnID:     &turnID,
		Status:             domain.RunAttemptStatusRunning,
		StartedAt:          &ts,
	})
	proj.ProviderTurns = append(proj.ProviderTurns, domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: ptID,
		NodeID:           nodeID,
		RunAttemptID:     &attID,
		Ordinal:          1,
		Status:           domain.ProviderTurnRunning,
		StartedAt:        &ts,
	})
	proj.Nodes = append(proj.Nodes, domain.ExecutionNode{
		ID:         nodeID,
		ThreadID:   threadID,
		RunID:      &runID,
		RootNodeID: nodeID,
		Kind:       domain.NodeKindRootTurn,
		Status:     domain.NodeStatusRunning,
		StartedAt:  &ts,
	})
	return proj
}

func BenchmarkRecoverOnStartup(b *testing.B) {
	cases := []struct {
		name       string
		idleCount  int
		dirtyCount int
	}{
		{name: "100_idle_5_dirty", idleCount: 100, dirtyCount: 5},
		{name: "1000_idle_5_dirty", idleCount: 1000, dirtyCount: 5},
		{name: "1000_idle_0_dirty", idleCount: 1000, dirtyCount: 0},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			engine, st, dirtyTemplates := seedBenchmarkRecoveryWorkspace(b, tc.idleCount, tc.dirtyCount)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if len(dirtyTemplates) > 0 && i > 0 {
					b.StopTimer()
					if err := st.WithTx(ctx, func(tx *store.Tx) error {
						ps := tx.Projections()
						for _, proj := range dirtyTemplates {
							if err := ps.UpsertWithSearchSync(ctx, proj, int64(i+1), store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						b.Fatalf("reset dirty threads: %v", err)
					}
					b.StartTimer()
				}
				summary, err := engine.RecoverOnStartup(ctx)
				if err != nil {
					b.Fatalf("RecoverOnStartup: %v", err)
				}
				if summary.SettledThreads != tc.dirtyCount {
					b.Fatalf("SettledThreads = %d, want %d", summary.SettledThreads, tc.dirtyCount)
				}
			}
		})
	}
}
