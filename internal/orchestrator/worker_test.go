package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func readAndResetSQLitePageOps(t *testing.T, ctx context.Context, st *store.Store) (hits, misses, writes int) {
	t.Helper()
	conn, err := st.DB().Conn(ctx)
	check.NoError(t, err, "DB().Conn")
	defer conn.Close()

	err = conn.Raw(func(driverConn any) error {
		status, ok := driverConn.(sqlite.DBStatus)
		if !ok {
			return errors.New("driverConn does not implement sqlite.DBStatus")
		}
		var statusErr error
		if hits, _, statusErr = status.Status(sqlite.DBStatusCacheHit, true); statusErr != nil {
			return statusErr
		}
		if misses, _, statusErr = status.Status(sqlite.DBStatusCacheMiss, true); statusErr != nil {
			return statusErr
		}
		if writes, _, statusErr = status.Status(sqlite.DBStatusCacheWrite, true); statusErr != nil {
			return statusErr
		}
		return nil
	})
	check.NoError(t, err, "read sqlite DBStatus")
	return hits, misses, writes
}

func newWorkerTestEngine(t *testing.T, workerCount int) (*store.Store, *Engine) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "worker.db"))
	check.NoError(t, err, "store.Open")
	t.Cleanup(func() { _ = st.Close() })

	reg := provider.NewRegistry()
	reg.Register(mock.New(mock.WithInstanceID("mock")))
	eng, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		WorkerCount:        workerCount,
	})
	check.NoError(t, err, "NewEngine")
	return st, eng
}

func TestEffectWorkerIdleZeroSQLiteQueries(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, eng := newWorkerTestEngine(t, 4)
	_, err := eng.Start(ctx)
	check.NoError(t, err, "engine.Start")
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	time.Sleep(150 * time.Millisecond)

	_, _, _ = readAndResetSQLitePageOps(t, ctx, st)
	_, err = st.Outbox().HasUnsettled(ctx, nil)
	check.NoError(t, err, "sanity query")
	sanityHits, sanityMisses, _ := readAndResetSQLitePageOps(t, ctx, st)
	if sanityHits+sanityMisses == 0 {
		t.Fatal("expected SQLite DBStatus instrumentation to observe page access on query")
	}

	time.Sleep(3 * time.Second)
	hits, misses, writes := readAndResetSQLitePageOps(t, ctx, st)
	if hits != 0 || misses != 0 || writes != 0 {
		t.Fatalf("expected zero SQLite page accesses during 3s idle window, got hits=%d misses=%d writes=%d", hits, misses, writes)
	}
}

func TestEffectWorkerDelayedRetryWakesOnceAtAvailableAt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, eng := newWorkerTestEngine(t, 2)

	executedCh := make(chan struct{}, 2)
	var attempts atomic.Int32
	eng.worker.handlers[domain.EffectAttachmentCleanup] = func(_ context.Context, _ domain.OutboxEffect) error {
		if attempts.Add(1) == 1 {
			return errors.New("transient cleanup error")
		}
		executedCh <- struct{}{}
		return nil
	}

	_, err := eng.Start(ctx)
	check.NoError(t, err, "engine.Start")
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	time.Sleep(100 * time.Millisecond)

	availableAt := time.Now().UTC().Add(1300 * time.Millisecond)
	effID := domain.NewEffectID()
	_, err = eng.sink.Commit(ctx, CommitInput{
		Effects: []domain.PendingOutboxEffect{{
			ID:          effID,
			CommandID:   domain.NewCommandID(),
			ThreadID:    domain.NewThreadID(),
			AvailableAt: &availableAt,
			Request:     domain.OutboxEffectRequest{Type: domain.EffectAttachmentCleanup},
		}},
	})
	check.NoError(t, err, "commit delayed effect")

	time.Sleep(100 * time.Millisecond)
	_, _, _ = readAndResetSQLitePageOps(t, ctx, st)

	time.Sleep(1050 * time.Millisecond)
	hits, misses, writes := readAndResetSQLitePageOps(t, ctx, st)
	if hits != 0 || misses != 0 || writes != 0 {
		t.Fatalf("expected zero intermediate SQLite polls before available_at, got hits=%d misses=%d writes=%d", hits, misses, writes)
	}
	if got := attempts.Load(); got != 0 {
		t.Fatalf("effect executed before available_at: attempts=%d", got)
	}

	select {
	case <-executedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for delayed effect and retry (attempts=%d)", attempts.Load())
	}

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (initial attempt + retry)", got)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		row, ok, err := st.Outbox().Get(ctx, effID)
		check.NoError(t, err, "outbox.Get")
		if ok && row.Status == domain.OutboxStatusSucceeded {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	row, _, _ := st.Outbox().Get(ctx, effID)
	t.Fatalf("effect status = %s, want succeeded", row.Status)
}

func TestEffectWorkerControlPreemptsBlockedGeneralWorkers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const generalCount = 2
	st, eng := newWorkerTestEngine(t, generalCount)

	generalStarted := make(chan struct{}, generalCount)
	releaseGeneral := make(chan struct{})
	controlRan := make(chan struct{}, 1)

	eng.worker.handlers[domain.EffectAttachmentCleanup] = func(ctx context.Context, _ domain.OutboxEffect) error {
		generalStarted <- struct{}{}
		select {
		case <-releaseGeneral:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	eng.worker.handlers[domain.EffectProviderTurnInterrupt] = func(_ context.Context, _ domain.OutboxEffect) error {
		controlRan <- struct{}{}
		return nil
	}

	_, err := eng.Start(ctx)
	check.NoError(t, err, "engine.Start")
	t.Cleanup(func() {
		select {
		case <-releaseGeneral:
		default:
			close(releaseGeneral)
		}
		_ = eng.Close(context.Background())
	})

	for range generalCount {
		_, err := eng.sink.Commit(ctx, CommitInput{
			Effects: []domain.PendingOutboxEffect{{
				CommandID: domain.NewCommandID(),
				ThreadID:  domain.NewThreadID(),
				Request:   domain.OutboxEffectRequest{Type: domain.EffectAttachmentCleanup},
			}},
		})
		check.NoError(t, err, "commit blocking general effect")
	}

	for range generalCount {
		select {
		case <-generalStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for general workers to block")
		}
	}

	ctrlID := domain.NewEffectID()
	_, err = eng.sink.Commit(ctx, CommitInput{
		Effects: []domain.PendingOutboxEffect{{
			ID:        ctrlID,
			CommandID: domain.NewCommandID(),
			ThreadID:  domain.NewThreadID(),
			Request:   domain.OutboxEffectRequest{Type: domain.EffectProviderTurnInterrupt},
		}},
	})
	check.NoError(t, err, "commit control effect")

	select {
	case <-controlRan:
	case <-time.After(2 * time.Second):
		t.Fatal("control effect did not execute promptly while all general workers were blocked")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		row, ok, err := st.Outbox().Get(ctx, ctrlID)
		check.NoError(t, err, "outbox.Get control effect")
		if ok && row.Status == domain.OutboxStatusSucceeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	row, _, _ := st.Outbox().Get(ctx, ctrlID)
	if row.Status != domain.OutboxStatusSucceeded {
		t.Fatalf("control effect status = %s, want succeeded", row.Status)
	}

	close(releaseGeneral)
}

func TestWorkspacesEnqueueLeftoverPurgesWakesCoordinator(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, eng := newWorkerTestEngine(t, 2)
	_, err := eng.Start(ctx)
	check.NoError(t, err, "engine.Start")
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	now := time.Now().UTC()
	tid := domain.NewThreadID()
	createdEv, err := domain.NewDomainEvent(domain.EventThreadCreated, tid, domain.AppThread{
		ID:        tid,
		CreatedAt: now,
		UpdatedAt: now,
	}, now)
	check.NoError(t, err, "EventThreadCreated")
	msgEv, err := domain.NewDomainEvent(domain.EventMessageUpdated, tid, MessageUpdatedPayload{
		Message: domain.ConversationMessage{
			ID:        domain.NewMessageID(),
			ThreadID:  tid,
			Role:      domain.MessageRoleUser,
			Text:      "leftover content",
			CreatedAt: now,
			UpdatedAt: now,
		},
	}, now)
	check.NoError(t, err, "EventMessageUpdated")
	deletedEv, err := domain.NewDomainEvent(domain.EventThreadDeleted, tid, ThreadDeletedPayload{DeletedAt: now}, now)
	check.NoError(t, err, "EventThreadDeleted")

	_, err = st.Events().Append(ctx, nil, []domain.DomainEvent{createdEv, msgEv, deletedEv})
	check.NoError(t, err, "append events")
	err = st.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			CreatedAt: now,
			UpdatedAt: now,
			DeletedAt: &now,
		},
		UpdatedAt: now,
	}, 3)
	check.NoError(t, err, "upsert deleted projection")

	err = eng.Workspaces.enqueueLeftoverPurges(ctx)
	check.NoError(t, err, "enqueueLeftoverPurges")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ids, err := st.Projections().ListDeletedThreadIDsWithEventsBesides(ctx, tombstoneEvents...)
		check.NoError(t, err, "ListDeletedThreadIDsWithEventsBesides")
		if len(ids) == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("leftover deleted thread was not purged promptly after enqueueLeftoverPurges")
}
