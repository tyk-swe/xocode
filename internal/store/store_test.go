package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/tyk-swe/xocode/internal/domain"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenWALAndIdempotentMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	s1, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	res, err := s1.IntegrityCheck(ctx)
	if err != nil || res != "ok" {
		t.Fatalf("IntegrityCheck: res=%q err=%v", res, err)
	}
	var mode string
	if err := s1.DB().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	_ = s1.Close()

	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	_ = s2.Close()
}

func TestVolumeBytesCountsFragmentsWhenTransferSizeIsLarger(t *testing.T) {
	t.Parallel()
	const gib = uint64(1) << 30
	if got := volumeBytes(gib/4096, 4096, 1<<20); got != gib {
		t.Fatalf("volumeBytes with 4 KiB fragments and 1 MiB transfer size = %d, want %d", got, gib)
	}
	if got := volumeBytes(gib/4096, 0, 4096); got != gib {
		t.Fatalf("volumeBytes without fragment size = %d, want %d", got, gib)
	}
}

func TestWithTxAtomicityAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	tid := domain.NewThreadID()
	cmdID := domain.NewCommandID()
	ev, err := domain.NewDomainEvent(domain.EventThreadCreated, tid, map[string]string{"k": "v"}, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewDomainEvent: %v", err)
	}

	sentinel := errors.New("abort tx")
	err = s.WithTx(ctx, func(tx *Tx) error {
		if _, err := tx.Events().Append(ctx, &cmdID, []domain.DomainEvent{ev}); err != nil {
			return err
		}
		if _, err := tx.Receipts().InsertIfAbsent(ctx, domain.CommandReceipt{
			CommandID:     cmdID,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(tid),
			CommandType:   domain.CmdThreadCreate,
			Status:        domain.ReceiptAccepted,
		}); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}

	seq, err := s.Events().LatestSequence(ctx, tid)
	if err != nil || seq != 0 {
		t.Fatalf("expected seq 0 after rollback, got seq=%d err=%v", seq, err)
	}
	if _, ok, err := s.Receipts().GetByCommandID(ctx, cmdID); err != nil || ok {
		t.Fatalf("expected no receipt after rollback, ok=%v err=%v", ok, err)
	}
}

func TestEventStoreBoundedReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	t1 := domain.NewThreadID()
	t2 := domain.NewThreadID()
	cmd1 := domain.NewCommandID()
	now := time.Now().UTC()

	var batch []domain.DomainEvent
	for i := 0; i < 5; i++ {
		tid := t1
		if i%2 == 1 {
			tid = t2
		}
		ev, _ := domain.NewDomainEvent(domain.EventMessageUpdated, tid, map[string]int{"i": i}, now.Add(time.Duration(i)*time.Second))
		batch = append(batch, ev)
	}

	stored, err := s.Events().Append(ctx, &cmd1, batch)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if len(stored) != 5 {
		t.Fatalf("expected 5 stored events, got %d", len(stored))
	}
	for i := 1; i < len(stored); i++ {
		if stored[i].Sequence <= stored[i-1].Sequence {
			t.Fatalf("sequences not strictly increasing: %d <= %d", stored[i].Sequence, stored[i-1].Sequence)
		}
	}

	through := stored[3].Sequence
	replayed, err := s.Events().Read(ctx, EventQuery{
		AfterSequence:   stored[0].Sequence,
		ThroughSequence: &through,
		ThreadID:        t1,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	// t1 has indices 0, 2, 4; after index 0 and through index 3 => only index 2.
	if len(replayed) != 1 || replayed[0].Sequence != stored[2].Sequence {
		t.Fatalf("unexpected bounded replay: %+v", replayed)
	}

	latestT2, err := s.Events().LatestSequence(ctx, t2)
	if err != nil || latestT2 != stored[3].Sequence {
		t.Fatalf("LatestSequence(t2) = %d (err=%v), want %d", latestT2, err, stored[3].Sequence)
	}
}

func TestProjectionStoreAndFiltering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC()
	pid := domain.NewProjectID()
	rootID := domain.NewThreadID()
	subID := domain.NewThreadID()
	archID := domain.NewThreadID()
	subRel := domain.ThreadRelationshipSubagent

	makeProj := func(id domain.ThreadID, title string, lineage domain.ThreadLineage, archived bool) domain.ThreadProjection {
		var archAt *time.Time
		if archived {
			archAt = &now
		}
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 id,
				ProjectID:          pid,
				Title:              title,
				ProviderInstanceID: "claude",
				ModelSelection:     domain.ModelSelection{InstanceID: "claude", Model: "claude-sonnet-4-6"},
				RuntimeMode:        domain.RuntimeModeApprovalRequired,
				InteractionMode:    domain.InteractionModeDefault,
				Lineage:            lineage,
				CreatedAt:          now,
				UpdatedAt:          now,
				ArchivedAt:         archAt,
			},
			UpdatedAt: now,
		}
	}

	if err := s.Projections().Upsert(ctx, makeProj(rootID, "Root", domain.ThreadLineage{RootThreadID: rootID}, false), 1); err != nil {
		t.Fatalf("upsert root: %v", err)
	}
	if err := s.Projections().Upsert(ctx, makeProj(subID, "Subagent", domain.ThreadLineage{
		ParentThreadID:       &rootID,
		RelationshipToParent: &subRel,
		RootThreadID:         rootID,
	}, false), 2); err != nil {
		t.Fatalf("upsert sub: %v", err)
	}
	if err := s.Projections().Upsert(ctx, makeProj(archID, "Archived", domain.ThreadLineage{RootThreadID: archID}, true), 3); err != nil {
		t.Fatalf("upsert archived: %v", err)
	}

	listed, err := s.Projections().ListShells(ctx, ThreadListFilter{ProjectID: pid})
	if err != nil {
		t.Fatalf("ListShells default: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != rootID {
		t.Fatalf("expected only root thread, got %+v", listed)
	}

	children, err := s.Projections().ListShells(ctx, ThreadListFilter{
		ParentThreadID:   rootID,
		IncludeSubagents: true,
	})
	if err != nil {
		t.Fatalf("ListShells children: %v", err)
	}
	if len(children) != 1 || children[0].ID != subID {
		t.Fatalf("expected subagent child, got %+v", children)
	}

	all, err := s.Projections().ListAllProjections(ctx)
	if err != nil || len(all) != 3 {
		t.Fatalf("ListAllProjections = %d (err=%v), want 3", len(all), err)
	}

	deletedID := domain.NewThreadID()
	delProj := makeProj(deletedID, "Deleted", domain.ThreadLineage{RootThreadID: deletedID}, false)
	delProj.Thread.DeletedAt = &now
	if err := s.Projections().Upsert(ctx, delProj, 4); err != nil {
		t.Fatalf("upsert deleted: %v", err)
	}
	liveIDs, err := s.Projections().ListLiveThreadIDs(ctx)
	if err != nil || len(liveIDs) != 3 {
		t.Fatalf("ListLiveThreadIDs = %v (err=%v), want 3 live threads", liveIDs, err)
	}
	for _, id := range liveIDs {
		if id == deletedID {
			t.Fatalf("ListLiveThreadIDs included deleted thread %s", deletedID)
		}
	}
}

func TestOutboxPerThreadOrderedLanesAndProcessLossReconcile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC()
	threadA := domain.NewThreadID()
	threadB := domain.NewThreadID()
	cmdA1 := domain.NewCommandID()
	cmdA2 := domain.NewCommandID()
	cmdB1 := domain.NewCommandID()

	effA1 := domain.NewEffectID()
	effA2 := domain.NewEffectID()
	effB1 := domain.NewEffectID()

	err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{
			ID:          effA1,
			CommandID:   cmdA1,
			ThreadID:    threadA,
			Request:     domain.OutboxEffectRequest{Type: domain.EffectCheckpointCapture},
			AvailableAt: &now,
		},
		{
			ID:          effA2,
			CommandID:   cmdA2,
			ThreadID:    threadA,
			Request:     domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart},
			AvailableAt: &now,
		},
		{
			ID:          effB1,
			CommandID:   cmdB1,
			ThreadID:    threadB,
			Request:     domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart},
			AvailableAt: &now,
		},
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	claimed1, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now)
	if err != nil || !ok || claimed1.ID != effA1 {
		t.Fatalf("claim 1 = (%v, %v, %v), want %s", claimed1.ID, ok, err, effA1)
	}

	// Second claim MUST skip A2 (since A1 is running on threadA) and claim B1 on threadB!
	claimed2, ok, err := s.Outbox().ClaimNext(ctx, "worker-2", now)
	if err != nil || !ok || claimed2.ID != effB1 {
		t.Fatalf("claim 2 = (%v, %v, %v), want %s", claimed2.ID, ok, err, effB1)
	}

	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-3", now); err != nil || ok {
		t.Fatalf("expected no claimable effect while both lanes running, ok=%v err=%v", ok, err)
	}

	if retried, err := s.Outbox().Retry(ctx, effA1, "worker-1", "transient git lock", 10*time.Second, now); err != nil || !retried {
		t.Fatalf("Retry A1: retried=%v err=%v", retried, err)
	}
	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-3", now.Add(time.Second)); err != nil || ok {
		t.Fatalf("A2 must not bypass backoff-retrying A1! ok=%v err=%v", ok, err)
	}

	claimedA1Again, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now.Add(11*time.Second))
	if err != nil || !ok || claimedA1Again.ID != effA1 {
		t.Fatalf("reclaim A1 failed: id=%s ok=%v err=%v", claimedA1Again.ID, ok, err)
	}

	reconcile, err := s.Outbox().ReconcileAfterProcessLoss(ctx, now.Add(12*time.Second))
	if err != nil {
		t.Fatalf("ReconcileAfterProcessLoss: %v", err)
	}
	// A2 (pending process-bound) + B1 (running process-bound) => 2 cancelled.
	// A1 (running replay-safe checkpoint.capture) => 1 requeued.
	if reconcile.Cancelled != 2 || reconcile.Requeued != 1 {
		t.Fatalf("reconcile = %+v, want Cancelled=2 Requeued=1", reconcile)
	}

	gotA1, _, _ := s.Outbox().Get(ctx, effA1)
	gotA2, _, _ := s.Outbox().Get(ctx, effA2)
	gotB1, _, _ := s.Outbox().Get(ctx, effB1)
	if gotA1.Status != domain.OutboxStatusPending {
		t.Fatalf("A1 should be requeued pending, got %s", gotA1.Status)
	}
	if gotA2.Status != domain.OutboxStatusCancelled || gotB1.Status != domain.OutboxStatusCancelled {
		t.Fatalf("process-bound effects should be cancelled: A2=%s B1=%s", gotA2.Status, gotB1.Status)
	}
}

func TestProjectAndWorkflowStores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()

	proj := domain.Project{
		ID:            domain.NewProjectID(),
		Title:         "xocode",
		WorkspaceRoot: "/tmp/xocode-repo",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.Projects().Upsert(ctx, proj); err != nil {
		t.Fatalf("Upsert project: %v", err)
	}
	found, ok, err := s.Projects().FindActiveByWorkspaceRoot(ctx, "/tmp/xocode-repo")
	if err != nil || !ok || found.ID != proj.ID {
		t.Fatalf("FindActiveByWorkspaceRoot: found=%+v ok=%v err=%v", found, ok, err)
	}

	run := domain.WorkflowRun{
		ID:           domain.NewWorkflowRunID(),
		ProjectID:    proj.ID,
		WorkflowName: "release",
		Version:      1,
		Title:        "Release v0.1",
		Status:       domain.WorkflowRunWaiting,
		StartedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.Workflows().UpsertRun(ctx, run); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	step := domain.WorkflowStep{
		ID:            domain.NewWorkflowStepID(),
		WorkflowRunID: run.ID,
		Ordinal:       0,
		Name:          "approve-deploy",
		Kind:          domain.WorkflowStepAsk,
		Status:        domain.WorkflowStepWaiting,
		Attempts:      1,
		UpdatedAt:     now,
	}
	if err := s.Workflows().UpsertStep(ctx, step); err != nil {
		t.Fatalf("UpsertStep: %v", err)
	}
	ask := domain.WorkflowAsk{
		ID:            domain.NewWorkflowAskID(),
		WorkflowRunID: run.ID,
		StepID:        step.ID,
		StepName:      step.Name,
		Status:        domain.WorkflowAskPending,
		Question:      "Ship to production?",
		Choices:       []domain.WorkflowAskOption{{Value: "yes", Label: "Yes"}, {Value: "no", Label: "No"}},
		AskedAt:       now,
	}
	if err := s.Workflows().UpsertAsk(ctx, ask); err != nil {
		t.Fatalf("UpsertAsk: %v", err)
	}

	pending, err := s.Workflows().ListPendingAsks(ctx, run.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != ask.ID {
		t.Fatalf("ListPendingAsks = %+v err=%v", pending, err)
	}

	answered, err := s.Workflows().AnswerAsk(ctx, ask.ID, "yes", "LGTM", now.Add(time.Minute))
	if err != nil || !answered {
		t.Fatalf("AnswerAsk 1: answered=%v err=%v", answered, err)
	}
	answeredAgain, err := s.Workflows().AnswerAsk(ctx, ask.ID, "no", "too late", now.Add(2*time.Minute))
	if err != nil || answeredAgain {
		t.Fatalf("AnswerAsk 2 should be false: answered=%v err=%v", answeredAgain, err)
	}

	gotAsk, ok, err := s.Workflows().GetAsk(ctx, ask.ID)
	if err != nil || !ok || gotAsk.Choice != "yes" || gotAsk.Status != domain.WorkflowAskAnswered {
		t.Fatalf("GetAsk = %+v ok=%v err=%v", gotAsk, ok, err)
	}

	allAsks, err := s.Workflows().ListAsks(ctx, run.ID)
	if err != nil || len(allAsks) != 1 || allAsks[0].ID != ask.ID {
		t.Fatalf("ListAsks = %+v err=%v", allAsks, err)
	}
}

func TestWorkflowKeyPrefixesAreLiteral(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ws := openTestStore(t).Workflows()
	for _, key := range []string{"run_10%/state", "run_100/state", "runX10%/state", "Run_10%/state"} {
		if err := ws.SetKV(ctx, key, "ready"); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := ws.ListKV(ctx, "run_10%")
	if err != nil || len(entries) != 1 || entries[0].Key != "run_10%/state" {
		t.Fatalf("unexpected prefix matches: %v err=%v", entries, err)
	}
}

func TestConcurrentFirstOpensAllSucceed(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	opened := make(chan error, 8)
	for range cap(opened) {
		go func() {
			s, err := Open(context.Background(), dbPath)
			if err == nil {
				err = s.Close()
			}
			opened <- err
		}()
	}
	for range cap(opened) {
		if err := <-opened; err != nil {
			t.Errorf("open a new database from several processes: %v", err)
		}
	}
}

func TestOpenWaitsForAWriterOnANewDatabase(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*busyTimeout)
	defer cancel()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	other, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	writer, err := other.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	for _, statement := range []string{
		fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()),
		"BEGIN IMMEDIATE",
		"CREATE TABLE unrelated (id INTEGER)",
	} {
		if _, err := writer.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	opened := make(chan error, 1)
	go func() {
		s, err := Open(ctx, dbPath)
		if err == nil {
			err = s.Close()
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		t.Fatalf("Open returned while another process was writing: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := writer.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	if err := <-opened; err != nil {
		t.Fatalf("Open after the writer finished: %v", err)
	}
}

func TestStoresSharingADatabaseCanBothReadThenWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	finished := make(chan error, 2)
	for range cap(finished) {
		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		s.db.SetMaxIdleConns(0)
		go func() {
			var err error
			for range 25 {
				err = errors.Join(err, s.WithTx(ctx, func(tx *Tx) error {
					var favorites int
					if err := tx.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM favorite_models").Scan(&favorites); err != nil {
						return err
					}
					time.Sleep(time.Millisecond)
					_, err := tx.tx.ExecContext(ctx, "INSERT OR REPLACE INTO favorite_models (instance_id, model_id) VALUES ('mock', 'test')")
					return err
				}))
			}
			finished <- err
		}()
	}
	for range cap(finished) {
		if err := <-finished; err != nil {
			t.Errorf("transactions from two processes should wait for each other: %v", err)
		}
	}
}

func TestOpenRejectsNewerSchemaVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	futureVersion := len(migrations) + 1
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'future_migration', ?)`,
		futureVersion, formatTime(time.Now()),
	); err != nil {
		t.Fatalf("insert future migration: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err == nil {
		_ = reopened.Close()
		t.Fatalf("expected Open to reject schema version %d > %d", futureVersion, len(migrations))
	}
}

func TestOpenKeepsTheDatabaseAndItsDirectoryPrivate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assertPrivate := func(t *testing.T, paths ...string) {
		t.Helper()
		for _, path := range paths {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if mode := info.Mode().Perm(); mode&0o077 != 0 {
				t.Errorf("%s has mode %#o, other local users can read it", path, mode)
			}
		}
	}
	openAndWrite := func(t *testing.T, dbPath string) *Store {
		t.Helper()
		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.Projects().Upsert(ctx, domain.Project{ID: "proj_private", Title: "private", WorkspaceRoot: dbPath}); err != nil {
			t.Fatalf("write: %v", err)
		}
		return s
	}

	t.Run("fresh home", func(t *testing.T) {
		t.Parallel()
		probe := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(probe, nil, 0o644); err != nil {
			t.Fatalf("probe umask: %v", err)
		}
		if info, err := os.Stat(probe); err != nil || info.Mode().Perm()&0o044 == 0 {
			t.Skipf("the umask already hides new files from other users, so it would mask a shared default (probe %v)", err)
		}
		home := filepath.Join(t.TempDir(), "fresh")
		dbPath := filepath.Join(home, "state.db")
		openAndWrite(t, dbPath)
		assertPrivate(t, home, dbPath, dbPath+"-wal", dbPath+"-shm")
	})

	t.Run("database left shared by an older version", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "state.db")
		if err := openAndWrite(t, dbPath).Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			if err := os.WriteFile(path, nil, 0o644); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatalf("leave %s behind: %v", path, err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatalf("chmod %s: %v", path, err)
			}
		}
		openAndWrite(t, dbPath)
		assertPrivate(t, dbPath, dbPath+"-wal", dbPath+"-shm")
	})
}

func TestDeletedRowsDoNotLingerInTheDatabaseFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	const secret = "lingering-secret-transcript"
	threadID := domain.ThreadID("thr_secure_delete")
	if _, err := s.Events().Append(ctx, nil, []domain.DomainEvent{{
		ID:         domain.NewEventID(),
		ThreadID:   threadID,
		Type:       domain.EventMessageUpdated,
		Payload:    []byte(`{"text":"` + secret + `"}`),
		OccurredAt: time.Now(),
	}}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.Events().DeleteThreadEventsExcept(ctx, threadID, domain.EventThreadCreated); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := s.TruncateWAL(ctx); err != nil {
		t.Fatalf("truncate wal: %v", err)
	}
	for _, path := range []string{s.Path(), s.Path() + "-wal"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%s still holds the deleted row's bytes", path)
		}
	}
}

func TestTruncatingTheWALReportsAReaderStillUsingIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	other, err := Open(ctx, s.Path())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	reader, err := other.db.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer reader.Close()
	if _, err := s.Events().Append(ctx, nil, []domain.DomainEvent{{
		ID: domain.NewEventID(), ThreadID: "thr_wal", Type: domain.EventMessageUpdated, Payload: []byte(`{}`), OccurredAt: time.Now(),
	}}); err != nil {
		t.Fatalf("append: %v", err)
	}
	var events int
	if _, err := reader.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM events").Scan(&events); err != nil {
		t.Fatalf("read: %v", err)
	}

	started := time.Now()
	err = s.TruncateWAL(ctx)
	if elapsed := time.Since(started); !errors.Is(err, ErrWALInUse) || elapsed >= busyTimeout {
		t.Fatalf("TruncateWAL with a reader open returned %v after %v, want ErrWALInUse well before %v", err, elapsed, busyTimeout)
	}
	if _, err := reader.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := s.TruncateWAL(ctx); err != nil {
		t.Fatalf("TruncateWAL after the reader finished: %v", err)
	}

	if _, err := reader.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("begin immediate: %v", err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(2 * walTruncateBusyTimeout)
		_, err := reader.ExecContext(ctx, "COMMIT")
		released <- err
	}()
	if err := s.WithTx(ctx, func(tx *Tx) error {
		_, err := tx.tx.ExecContext(ctx, "INSERT OR REPLACE INTO favorite_models (instance_id, model_id) VALUES ('mock', 'test')")
		return err
	}); err != nil {
		t.Fatalf("after truncating the WAL, a write no longer waits for another writer: %v", err)
	}
	if err := <-released; err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestParseTimeNormalizesRFC3339OffsetToUTC(t *testing.T) {
	t.Parallel()
	got, err := parseTime("2026-01-02T05:04:05+02:00")
	if err != nil {
		t.Fatalf("parseTime: %v", err)
	}
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("parseTime = %v (%v), want %v (UTC)", got, got.Location(), want)
	}
}

func TestOutboxReconcileCancelsRollbackAndUnknownRunningEffects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	rbEff := domain.NewEffectID()
	unknownEff := domain.NewEffectID()
	nextEff := domain.NewEffectID()

	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{
			ID:          rbEff,
			CommandID:   domain.NewCommandID(),
			ThreadID:    tid,
			Request:     domain.OutboxEffectRequest{Type: domain.EffectProviderThreadRollback},
			AvailableAt: &now,
		},
		{
			ID:          unknownEff,
			CommandID:   domain.NewCommandID(),
			ThreadID:    domain.NewThreadID(),
			Request:     domain.OutboxEffectRequest{Type: domain.OutboxEffectType("unknown.future-effect")},
			AvailableAt: &now,
		},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now); err != nil || !ok {
		t.Fatalf("ClaimNext 1: ok=%v err=%v", ok, err)
	}
	claimedUnknown, ok, err := s.Outbox().ClaimNext(ctx, "worker-2", now)
	if err != nil || !ok || claimedUnknown.ID != unknownEff {
		t.Fatalf("ClaimNext 2: id=%s ok=%v err=%v", claimedUnknown.ID, ok, err)
	}
	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:          nextEff,
		CommandID:   domain.NewCommandID(),
		ThreadID:    claimedUnknown.ThreadID,
		Request:     domain.OutboxEffectRequest{Type: domain.EffectCheckpointCapture},
		AvailableAt: &now,
	}}); err != nil {
		t.Fatalf("Enqueue follow-up: %v", err)
	}

	res, err := s.Outbox().ReconcileAfterProcessLoss(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReconcileAfterProcessLoss: %v", err)
	}
	if res.Cancelled != 2 || res.Requeued != 0 {
		t.Fatalf("reconcile = %+v, want Cancelled=2 Requeued=0", res)
	}
	gotRB, _, _ := s.Outbox().Get(ctx, rbEff)
	gotUnknown, _, _ := s.Outbox().Get(ctx, unknownEff)
	if gotRB.Status != domain.OutboxStatusCancelled || gotUnknown.Status != domain.OutboxStatusCancelled {
		t.Fatalf("expected rollback & unknown effects cancelled, got rb=%s unknown=%s", gotRB.Status, gotUnknown.Status)
	}
	claimedNext, ok, err := s.Outbox().ClaimNext(ctx, "worker-3", now.Add(2*time.Second))
	if err != nil || !ok || claimedNext.ID != nextEff {
		t.Fatalf("expected lane unblocked after unknown running effect cancelled, got id=%s ok=%v err=%v", claimedNext.ID, ok, err)
	}
}

func TestOutboxClaimNextOfTypesRespectsLaneFIFO(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	tidBlocked := domain.NewThreadID()
	tidFree := domain.NewThreadID()

	startEff := domain.NewEffectID()
	blockedCtrl := domain.NewEffectID()
	freeCtrl := domain.NewEffectID()
	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{ID: startEff, CommandID: domain.NewCommandID(), ThreadID: tidBlocked, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart}, AvailableAt: &now},
		{ID: blockedCtrl, CommandID: domain.NewCommandID(), ThreadID: tidBlocked, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnInterrupt}, AvailableAt: &now},
		{ID: freeCtrl, CommandID: domain.NewCommandID(), ThreadID: tidFree, Request: domain.OutboxEffectRequest{Type: domain.EffectRuntimeRequestRespond}, AvailableAt: &now},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	ctrlTypes := []domain.OutboxEffectType{domain.EffectProviderTurnInterrupt, domain.EffectRuntimeRequestRespond}
	claimed, ok, err := s.Outbox().ClaimNextOfTypes(ctx, "ctrl-1", now, ctrlTypes)
	if err != nil || !ok || claimed.ID != freeCtrl {
		t.Fatalf("expected free thread control effect %s, got id=%s ok=%v err=%v", freeCtrl, claimed.ID, ok, err)
	}
	if _, ok, err := s.Outbox().ClaimNextOfTypes(ctx, "ctrl-1", now, ctrlTypes); err != nil || ok {
		t.Fatalf("expected blocked control effect to stay behind pending start effect, ok=%v err=%v", ok, err)
	}
}

func TestOutboxInterruptOvertakesSteer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	tid := domain.NewThreadID()

	steerEff := domain.NewEffectID()
	interruptEff := domain.NewEffectID()
	startEff := domain.NewEffectID()
	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{ID: steerEff, CommandID: domain.NewCommandID(), ThreadID: tid, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnSteer}, AvailableAt: &now},
		{ID: interruptEff, CommandID: domain.NewCommandID(), ThreadID: tid, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnInterrupt}, AvailableAt: &now},
		{ID: startEff, CommandID: domain.NewCommandID(), ThreadID: tid, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart}, AvailableAt: &now},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	claimedSteer, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now)
	if err != nil || !ok || claimedSteer.ID != steerEff {
		t.Fatalf("expected steer %s first, got id=%s ok=%v err=%v", steerEff, claimedSteer.ID, ok, err)
	}
	claimedInt, ok, err := s.Outbox().ClaimNextOfTypes(ctx, "worker-control", now, []domain.OutboxEffectType{domain.EffectProviderTurnInterrupt})
	if err != nil || !ok || claimedInt.ID != interruptEff {
		t.Fatalf("expected interrupt %s to overtake running steer, got id=%s ok=%v err=%v", interruptEff, claimedInt.ID, ok, err)
	}
	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-2", now); err != nil || ok {
		t.Fatalf("expected start effect to stay blocked behind running steer/interrupt, ok=%v err=%v", ok, err)
	}
}

func TestOutboxTitleGenerationRunsBesideTheThreadsOtherEffects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	thread := domain.NewThreadID()
	title, retitle, start := domain.NewEffectID(), domain.NewEffectID(), domain.NewEffectID()
	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{ID: title, CommandID: domain.NewCommandID(), ThreadID: thread, Request: domain.OutboxEffectRequest{Type: domain.EffectThreadTitleGenerate}, AvailableAt: &now},
		{ID: retitle, CommandID: domain.NewCommandID(), ThreadID: domain.NewThreadID(), Request: domain.OutboxEffectRequest{Type: domain.EffectThreadTitleGenerate}, AvailableAt: &now},
		{ID: start, CommandID: domain.NewCommandID(), ThreadID: thread, Request: domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart}, AvailableAt: &now},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	for _, want := range []domain.EffectID{title, start} {
		claimed, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now)
		if err != nil || !ok || claimed.ID != want {
			t.Fatalf("expected to claim %s, got id=%s ok=%v err=%v", want, claimed.ID, ok, err)
		}
	}
	if claimed, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now); err != nil || ok {
		t.Fatalf("a second thread's title request took another worker: id=%s ok=%v err=%v", claimed.ID, ok, err)
	}
}

func TestOutboxClaimNextSkipsWriteUpdateWhenNoRowDue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	var outboxUpdates atomic.Int64
	conn, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("DB().Conn: %v", err)
	}
	if err := conn.Raw(func(driverConn any) error {
		reg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("driverConn %T does not implement AuthorizerRegisterer", driverConn)
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, _, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite3.SQLITE_UPDATE && arg1 == "outbox_effects" {
				outboxUpdates.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
	}); err != nil {
		_ = conn.Close()
		t.Fatalf("RegisterAuthorizer: %v", err)
	}
	_ = conn.Close()

	now := time.Now().UTC()
	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now); err != nil || ok {
		t.Fatalf("empty ClaimNext: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.Outbox().ClaimNextOfTypes(ctx, "worker-control", now, []domain.OutboxEffectType{domain.EffectProviderTurnInterrupt}); err != nil || ok {
		t.Fatalf("empty ClaimNextOfTypes: ok=%v err=%v", ok, err)
	}
	if got := outboxUpdates.Load(); got != 0 {
		t.Fatalf("expected 0 UPDATE statements on empty outbox, got %d", got)
	}

	future := now.Add(time.Minute)
	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:          domain.NewEffectID(),
		CommandID:   domain.NewCommandID(),
		ThreadID:    domain.NewThreadID(),
		AvailableAt: &future,
		Request:     domain.OutboxEffectRequest{Type: domain.EffectAttachmentCleanup},
	}}); err != nil {
		t.Fatalf("Enqueue future: %v", err)
	}
	if _, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", now); err != nil || ok {
		t.Fatalf("future ClaimNext: ok=%v err=%v", ok, err)
	}
	if got := outboxUpdates.Load(); got != 0 {
		t.Fatalf("expected 0 UPDATE statements when only future row exists, got %d", got)
	}

	claimed, ok, err := s.Outbox().ClaimNext(ctx, "worker-1", future)
	if err != nil || !ok {
		t.Fatalf("due ClaimNext: ok=%v err=%v", ok, err)
	}
	if claimed.Status != domain.OutboxStatusRunning {
		t.Fatalf("claimed status = %s, want running", claimed.Status)
	}
	if got := outboxUpdates.Load(); got == 0 {
		t.Fatal("expected UPDATE statement when claiming due row")
	}
}

func TestWorkflowAnswerAskIsConditional(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC()
	runID := domain.NewWorkflowRunID()
	stepID := domain.NewWorkflowStepID()
	askID := domain.NewWorkflowAskID()
	if err := s.Workflows().UpsertRun(ctx, domain.WorkflowRun{
		ID: runID, ProjectID: domain.NewProjectID(), WorkflowName: "wf", Status: domain.WorkflowRunPaused, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	if err := s.Workflows().UpsertAsk(ctx, domain.WorkflowAsk{
		ID: askID, WorkflowRunID: runID, StepID: stepID, StepName: "gate", Status: domain.WorkflowAskCancelled, Question: "Proceed?", AskedAt: now,
	}); err != nil {
		t.Fatalf("UpsertAsk: %v", err)
	}
	answered, err := s.Workflows().AnswerAsk(ctx, askID, "yes", "", now)
	if err != nil || answered {
		t.Fatalf("expected cancelled ask not to be answerable, answered=%v err=%v", answered, err)
	}
}

func TestFavoriteModelsPersistAcrossReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	quick := domain.ModelRef{InstanceID: "claude", Model: "sc-quick"}
	nova := domain.ModelRef{InstanceID: "codex", Model: "cx-nova"}
	for _, ref := range []domain.ModelRef{nova, quick, quick} {
		if err := s.Favorites().Set(ctx, ref, true); err != nil {
			t.Fatalf("Set %+v: %v", ref, err)
		}
	}
	_ = s.Close()

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.Favorites().List(ctx)
	if err != nil || !reflect.DeepEqual(got, []domain.ModelRef{quick, nova}) {
		t.Fatalf("favorites after reopen = %+v, %v", got, err)
	}
	if err := reopened.Favorites().Set(ctx, domain.ModelRef{InstanceID: "claude", Model: "SC-Quick"}, false); err != nil {
		t.Fatalf("unset: %v", err)
	}
	got, err = reopened.Favorites().List(ctx)
	if err != nil || !reflect.DeepEqual(got, []domain.ModelRef{nova}) {
		t.Fatalf("unstarring by another case should remove the favorite, got %+v, %v", got, err)
	}
}

func TestProjectUpdateActiveDoesNotResurrectDeletedProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()

	proj := domain.Project{
		ID:            domain.NewProjectID(),
		Title:         "alpha",
		WorkspaceRoot: filepath.Join(t.TempDir(), "alpha"),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.Projects().Upsert(ctx, proj); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := s.Projects().SoftDelete(ctx, proj.ID, now.Add(time.Second)); err != nil {
		t.Fatalf("SoftDelete: %v", err)
	}
	proj.Title = "resurrected"
	proj.UpdatedAt = now.Add(2 * time.Second)
	ok, err := s.Projects().UpdateActive(ctx, proj)
	if err != nil || ok {
		t.Fatalf("UpdateActive on deleted project = (%v, %v), want (false, nil)", ok, err)
	}
	if _, found, err := s.Projects().Get(ctx, proj.ID, false); err != nil || found {
		t.Fatalf("deleted project became active again: found=%v err=%v", found, err)
	}
}

func TestReconcileAfterProcessLossReportsRetiredRuntimeResponseRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	reqID := domain.NewRuntimeRequestID()
	decision := domain.ApprovalAccept

	err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		ID:          domain.NewEffectID(),
		CommandID:   domain.NewCommandID(),
		ThreadID:    tid,
		AvailableAt: &now,
		Request: domain.OutboxEffectRequest{
			Type:      domain.EffectRuntimeRequestRespond,
			RequestID: &reqID,
			Decision:  &decision,
		},
	}})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	res, err := s.Outbox().ReconcileAfterProcessLoss(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReconcileAfterProcessLoss: %v", err)
	}
	if !reflect.DeepEqual(res.RetiredRequests[tid], []domain.RuntimeRequestID{reqID}) {
		t.Fatalf("RetiredRequests[%s] = %+v, want [%s]", tid, res.RetiredRequests[tid], reqID)
	}
}

func syntheticLargeProjection(itemCount int) domain.ThreadProjection {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tid := domain.NewThreadID()
	pid := domain.NewProjectID()
	runs := make([]domain.Run, 10)
	for i := range runs {
		status := domain.RunStatusCompleted
		if i == 0 {
			status = domain.RunStatusRolledBack
		}
		started := now.Add(time.Duration(i) * time.Minute)
		completed := started.Add(30 * time.Second)
		runs[i] = domain.Run{
			ID:          domain.NewRunID(),
			ThreadID:    tid,
			Ordinal:     i + 1,
			Status:      status,
			RequestedAt: started,
			StartedAt:   &started,
			CompletedAt: &completed,
		}
	}
	cmdOutput := strings.Repeat("PASS ok github.com/tyk-swe/xocode/internal/orchestrator 0.42s\n", 24)
	diffText := strings.Repeat("@@ -12,7 +12,9 @@ func Handle(ctx context.Context) error {\n- old line\n+ new line\n", 18)
	assistantText := strings.Repeat("Updated the handler and verified all tests pass across packages. ", 12)
	exitZero := 0

	items := make([]domain.TurnItem, itemCount)
	for i := range items {
		runID := runs[i%len(runs)].ID
		ts := now.Add(time.Duration(i) * time.Second)
		item := domain.TurnItem{
			ID:        domain.NewTurnItemID(),
			ThreadID:  tid,
			RunID:     &runID,
			Ordinal:   i,
			Status:    domain.TurnItemStatusCompleted,
			StartedAt: &ts,
			UpdatedAt: ts,
		}
		switch i % 4 {
		case 0:
			item.Type = domain.TurnItemUserMessage
			item.Text = fmt.Sprintf("Implement step %d and verify tests", i)
		case 1:
			item.Type = domain.TurnItemCommandExecution
			item.Command = "go test -race ./internal/..."
			item.Output = cmdOutput
			item.ExitCode = &exitZero
		case 2:
			item.Type = domain.TurnItemFileChange
			item.FileName = fmt.Sprintf("internal/pkg/file_%d.go", i)
			item.DiffStr = diffText
			item.FileChanges = []domain.FileChangeDetail{{Path: item.FileName, Operation: "edit"}}
		default:
			item.Type = domain.TurnItemAssistantMessage
			item.Text = assistantText
		}
		items[i] = item
	}

	return domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProjectID:          pid,
			Title:              "Benchmark large thread",
			ProviderInstanceID: "mock",
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		Runs:      runs,
		TurnItems: items,
		UpdatedAt: now,
	}
}

func BenchmarkProjectionStoreUpsert(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	proj := syntheticLargeProjection(220)
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		b.Fatalf("seed Upsert: %v", err)
	}
	var jsonLen int
	if err := s.DB().QueryRowContext(ctx, "SELECT length(projection_json) FROM thread_projections WHERE thread_id = ?", string(proj.Thread.ID)).Scan(&jsonLen); err != nil {
		b.Fatalf("measure projection_json: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := s.Projections().Upsert(ctx, proj, int64(i+2)); err != nil {
			b.Fatalf("Upsert: %v", err)
		}
	}
	b.ReportMetric(float64(jsonLen), "json-bytes")
}

func BenchmarkProjectionStoreGet(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	proj := syntheticLargeProjection(220)
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		b.Fatalf("seed Upsert: %v", err)
	}
	var jsonLen int
	if err := s.DB().QueryRowContext(ctx, "SELECT length(projection_json) FROM thread_projections WHERE thread_id = ?", string(proj.Thread.ID)).Scan(&jsonLen); err != nil {
		b.Fatalf("measure projection_json: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, ok, err := s.Projections().Get(ctx, proj.Thread.ID)
		if err != nil || !ok || len(got.TurnItems) != 220 {
			b.Fatalf("Get: ok=%v items=%d err=%v", ok, len(got.TurnItems), err)
		}
	}
	b.ReportMetric(float64(jsonLen), "json-bytes")
}

func TestThreadSearchMigrationBackfillsExistingProjections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pre_m10.db")

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	now := time.Now().UTC()
	for _, m := range migrations {
		if m.version >= 10 {
			break
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
		if _, err := rawDB.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = rawDB.Close()
			t.Fatalf("record migration %d: %v", m.version, err)
		}
	}

	pid := domain.NewProjectID()
	liveID := domain.NewThreadID()
	archID := domain.NewThreadID()
	delID := domain.NewThreadID()
	rolledBackRun := domain.NewRunID()
	cancelledRun := domain.NewRunID()
	startedAt := now.Add(-time.Minute)
	startedCancelledRun := domain.NewRunID()

	insertPreMigrationProjection := func(proj domain.ThreadProjection) {
		t.Helper()
		shellBytes, err := json.Marshal(domain.BuildThreadShell(proj))
		if err != nil {
			t.Fatalf("marshal shell: %v", err)
		}
		projBytes, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal proj: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at
) VALUES (?, ?, ?, NULL, NULL, 0, 'idle', NULL, 1, ?, ?, ?, ?, ?, ?)`,
			string(proj.Thread.ID),
			string(proj.Thread.ProjectID),
			string(proj.Thread.ID),
			string(shellBytes),
			string(projBytes),
			formatTime(proj.Thread.CreatedAt),
			formatTime(proj.UpdatedAt),
			formatNullTime(proj.Thread.ArchivedAt),
			formatNullTime(proj.Thread.DeletedAt),
		); err != nil {
			t.Fatalf("insert pre-migration projection: %v", err)
		}
	}

	insertPreMigrationProjection(domain.ThreadProjection{
		Thread: domain.AppThread{ID: liveID, ProjectID: pid, Title: "Live", CreatedAt: now, UpdatedAt: now},
		Runs: []domain.Run{
			{ID: rolledBackRun, ThreadID: liveID, Status: domain.RunStatusRolledBack, RequestedAt: now},
			{ID: cancelledRun, ThreadID: liveID, Status: domain.RunStatusCancelled, RequestedAt: now},
			{ID: startedCancelledRun, ThreadID: liveID, Status: domain.RunStatusCancelled, RequestedAt: now, StartedAt: &startedAt},
		},
		Messages: []domain.ConversationMessage{
			{ID: "m_vis", ThreadID: liveID, Role: domain.MessageRoleUser, Text: "CAFÉ au lait release", CreatedAt: now},
			{ID: "m_rb", ThreadID: liveID, RunID: &rolledBackRun, Role: domain.MessageRoleAssistant, Text: "CAFÉ rolled back secret", CreatedAt: now},
			{ID: "m_can", ThreadID: liveID, RunID: &cancelledRun, Role: domain.MessageRoleUser, Text: "CAFÉ unstarted cancelled", CreatedAt: now},
			{ID: "m_scan", ThreadID: liveID, RunID: &startedCancelledRun, Role: domain.MessageRoleAssistant, Text: "CAFÉ started cancelled", CreatedAt: now},
		},
		UpdatedAt: now,
	})
	insertPreMigrationProjection(domain.ThreadProjection{
		Thread: domain.AppThread{ID: archID, ProjectID: pid, Title: "Archived", CreatedAt: now, UpdatedAt: now, ArchivedAt: &now},
		Messages: []domain.ConversationMessage{
			{ID: "m_arch", ThreadID: archID, Role: domain.MessageRoleUser, Text: "Archived CAFÉ note", CreatedAt: now},
		},
		UpdatedAt: now,
	})
	insertPreMigrationProjection(domain.ThreadProjection{
		Thread: domain.AppThread{ID: delID, ProjectID: pid, Title: "Deleted", CreatedAt: now, UpdatedAt: now, DeletedAt: &now},
		Messages: []domain.ConversationMessage{
			{ID: "m_del", ThreadID: delID, Role: domain.MessageRoleUser, Text: "Deleted CAFÉ note", CreatedAt: now},
		},
		UpdatedAt: now,
	})
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrating db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	liveMsgs, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid, ThreadID: liveID},
		Needle:           "café",
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchMessages live: %v", err)
	}
	if len(liveMsgs) != 2 || liveMsgs[0].MessageID != "m_scan" || liveMsgs[1].MessageID != "m_vis" {
		t.Fatalf("expected only visible messages in newest-first order, got %+v", liveMsgs)
	}

	shortMsgs, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid, ThreadID: liveID},
		Needle:           "é",
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchMessages short: %v", err)
	}
	if len(shortMsgs) != 2 {
		t.Fatalf("expected 2 short-query matches, got %+v", shortMsgs)
	}

	crossLive, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid},
		Needle:           "café",
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchMessages cross live: %v", err)
	}
	if len(crossLive) != 1 || crossLive[0].ThreadID != liveID {
		t.Fatalf("expected only live thread without IncludeArchived, got %+v", crossLive)
	}

	crossAll, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid, IncludeArchived: true},
		Needle:           "café",
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchMessages cross archived: %v", err)
	}
	if len(crossAll) != 2 {
		t.Fatalf("expected live and archived threads (excluding deleted), got %+v", crossAll)
	}
}

func TestThreadSearchIncrementalSyncAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	runID := domain.NewRunID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProjectID: pid, Title: "Sync", CreatedAt: now, UpdatedAt: now},
		Runs:   []domain.Run{{ID: runID, ThreadID: tid, Status: domain.RunStatusCompleted, RequestedAt: now}},
		Messages: []domain.ConversationMessage{
			{ID: "m1", ThreadID: tid, Role: domain.MessageRoleUser, Text: "Unchanged Alpha", CreatedAt: now},
			{ID: "m2", ThreadID: tid, Role: domain.MessageRoleAssistant, Text: "Original Beta", CreatedAt: now},
		},
		UpdatedAt: now,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("Upsert 1: %v", err)
	}

	var m1RowIDBefore int64
	if err := s.DB().QueryRowContext(ctx,
		"SELECT rowid FROM thread_search_docs WHERE thread_id = ? AND item_id = 'm1'", string(tid),
	).Scan(&m1RowIDBefore); err != nil {
		t.Fatalf("query m1 rowid before: %v", err)
	}

	proj.Messages[1].Text = "Updated Gamma"
	proj.Messages = append(proj.Messages, domain.ConversationMessage{
		ID: "m3", ThreadID: tid, RunID: &runID, Role: domain.MessageRoleAssistant, Text: "Added Delta", CreatedAt: now,
	})
	if err := s.Projections().Upsert(ctx, proj, 2); err != nil {
		t.Fatalf("Upsert 2: %v", err)
	}

	var m1RowIDAfter int64
	if err := s.DB().QueryRowContext(ctx,
		"SELECT rowid FROM thread_search_docs WHERE thread_id = ? AND item_id = 'm1'", string(tid),
	).Scan(&m1RowIDAfter); err != nil {
		t.Fatalf("query m1 rowid after: %v", err)
	}
	if m1RowIDAfter != m1RowIDBefore {
		t.Fatalf("unchanged message m1 rowid changed from %d to %d", m1RowIDBefore, m1RowIDAfter)
	}

	if got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ThreadID: tid},
		Needle:           "original beta",
		Limit:            5,
	}); err != nil || len(got) != 0 {
		t.Fatalf("stale text still matched: %+v, err=%v", got, err)
	}
	if got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ThreadID: tid},
		Needle:           "updated gamma",
		Limit:            5,
	}); err != nil || len(got) != 1 || got[0].MessageID != "m2" {
		t.Fatalf("updated text not matched: %+v, err=%v", got, err)
	}

	proj.Runs[0].Status = domain.RunStatusRolledBack
	if err := s.Projections().Upsert(ctx, proj, 3); err != nil {
		t.Fatalf("Upsert 3 rollback: %v", err)
	}
	if got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ThreadID: tid},
		Needle:           "added delta",
		Limit:            5,
	}); err != nil || len(got) != 0 {
		t.Fatalf("rolled-back message still matched: %+v, err=%v", got, err)
	}

	if err := s.Projections().Delete(ctx, tid); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var remaining int
	if err := s.DB().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM thread_search_docs WHERE thread_id = ?", string(tid),
	).Scan(&remaining); err != nil {
		t.Fatalf("count search docs after delete: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 search docs after Delete, got %d", remaining)
	}
}

func TestThreadSearchMigration27BackfillsNormalizedTextAndCJKBigrams(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "pre_m27.db")

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	now := time.Now().UTC()
	for _, m := range migrations {
		if m.version >= 27 {
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin migration %d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d sql: %v", m.version, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d run: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d: %v", m.version, err)
		}
	}

	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProjectID: pid, Title: "Legacy", CreatedAt: now, UpdatedAt: now},
		Messages: []domain.ConversationMessage{
			{
				ID:        "m1",
				ThreadID:  tid,
				Role:      domain.MessageRoleUser,
				Text:      `See [Retry Guide](https://example.com/path) for Café résumé, foo\_bar, don’t, and 東京タワー 検索エンジン`,
				CreatedAt: now,
			},
		},
		UpdatedAt: now,
	}
	shellBytes, err := json.Marshal(domain.BuildThreadShell(proj))
	if err != nil {
		t.Fatalf("marshal shell: %v", err)
	}
	projBytes, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal proj: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at,
	needs_recovery, side_chat, usage_limit_retry_candidate
) VALUES (?, ?, ?, NULL, NULL, 0, 'idle', NULL, 1, ?, ?, ?, ?, NULL, NULL, 0, 0, 0)`,
		string(tid), string(pid), string(tid), string(shellBytes), string(projBytes), formatTime(now), formatTime(now),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert pre-m27 projection: %v", err)
	}
	rawText := proj.Messages[0].Text
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_search_docs (
	thread_id, item_id, project_id, source, msg_ordinal, text, text_lower, created_at
) VALUES (?, 'm1', ?, 'user', 0, ?, ?, ?)`,
		string(tid), string(pid), rawText, strings.ToLower(rawText), formatTime(now),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert pre-m27 search doc: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	verify := func(s *Store) {
		t.Helper()
		for _, needle := range []string{"cafe resume", "retry guide", "foo_bar", "don't", "東京", "検索", "retry 検索"} {
			got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
				ThreadListFilter: ThreadListFilter{ProjectID: pid},
				Needle:           needle,
				Limit:            10,
			})
			if err != nil {
				t.Fatalf("SearchMessages(%q): %v", needle, err)
			}
			if len(got) != 1 || got[0].MessageID != "m1" {
				t.Fatalf("SearchMessages(%q) = %+v, want m1", needle, got)
			}
		}
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrating db to v27: %v", err)
	}
	verify(s)

	if _, err := s.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 27"); err != nil {
		_ = s.Close()
		t.Fatalf("delete schema_migrations >= 27: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open idempotent migration 27 replay: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	verify(reopened)
}

func TestThreadSearchTwoCharCJKUsesBigramIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProjectID: pid, Title: "CJK", CreatedAt: now, UpdatedAt: now},
		Messages: []domain.ConversationMessage{
			{ID: "m_cjk", ThreadID: tid, Role: domain.MessageRoleUser, Text: "billing 検索エンジン integration", CreatedAt: now},
			{ID: "m_other", ThreadID: tid, Role: domain.MessageRoleUser, Text: "unrelated english text", CreatedAt: now},
		},
		UpdatedAt: now,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	filter := MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid},
		Tokens:           []string{"検索"},
		Limit:            10,
	}
	query, args, ok := buildMessageSearchSQL(filter)
	if !ok {
		t.Fatal("buildMessageSearchSQL returned ok=false")
	}

	rows, err := s.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "thread_search_cjk_fts") {
		t.Fatalf("expected 2-char CJK query to use thread_search_cjk_fts, plan:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN d") {
		t.Fatalf("expected 2-char CJK query not to full-scan thread_search_docs, plan:\n%s", plan)
	}

	got, err := s.ThreadSearch().SearchMessages(ctx, filter)
	if err != nil {
		t.Fatalf("SearchMessages 2-char CJK: %v", err)
	}
	if len(got) != 1 || got[0].MessageID != "m_cjk" {
		t.Fatalf("SearchMessages 2-char CJK = %+v", got)
	}

	mixed, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ProjectID: pid},
		Tokens:           []string{"billing", "検索"},
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchMessages mixed ASCII+CJK: %v", err)
	}
	if len(mixed) != 1 || mixed[0].MessageID != "m_cjk" {
		t.Fatalf("SearchMessages mixed ASCII+CJK = %+v", mixed)
	}
}
func TestCloseWaitsForTheLastDatabaseConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := openTestStore(t)
		conn, err := s.DB().Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		done := make(chan error, 1)
		go func() { done <- s.Close() }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Close returned while the database was still in use: %v", err)
		default:
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestCloseWaitsForInFlightTxEventAppend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "state.db")
		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		tid := domain.NewThreadID()
		cmdID := domain.NewCommandID()
		ev, err := domain.NewDomainEvent(domain.EventThreadCreated, tid, map[string]string{"k": "v"}, time.Now().UTC())
		if err != nil {
			t.Fatalf("NewDomainEvent: %v", err)
		}

		eventStore := s.Events()
		txStarted := make(chan struct{})
		releaseTx := make(chan struct{})
		txDone := make(chan struct{})
		closeDone := make(chan struct{})
		var txErr, closeErr error
		release := func() {
			select {
			case <-releaseTx:
			default:
				close(releaseTx)
			}
		}

		go func() {
			defer close(txDone)
			txErr = s.WithTx(ctx, func(tx *Tx) error {
				close(txStarted)
				<-releaseTx
				_, err := tx.Events().Append(ctx, &cmdID, []domain.DomainEvent{ev})
				return err
			})
		}()
		defer func() { <-txDone }()

		<-txStarted

		go func() {
			defer close(closeDone)
			closeErr = s.Close()
		}()
		defer func() { <-closeDone }()
		defer release()
		synctest.Wait()

		select {
		case <-closeDone:
			t.Fatalf("Close returned while WithTx was still in flight: %v", closeErr)
		default:
		}

		probeCtx, cancelProbe := context.WithTimeout(ctx, time.Millisecond)
		defer cancelProbe()
		if _, err := eventStore.Append(probeCtx, &cmdID, []domain.DomainEvent{ev}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Append while Close waits for WithTx returned %v, want %v", err, context.DeadlineExceeded)
		}

		release()

		<-txDone
		if txErr != nil {
			t.Fatalf("WithTx Append during Close: %v", txErr)
		}
		<-closeDone
		if closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}

		reopened, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		events, err := reopened.Events().Read(ctx, EventQuery{ThreadID: tid})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if len(events) != 1 || events[0].Event.ID != ev.ID {
			t.Fatalf("reopened events = %+v, want 1 event with ID %s", events, ev.ID)
		}
	})
}

func TestWorkflowStepWaitDeadlineMigrationBackfillAndQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "state.sqlite")
	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	baseNow := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	for _, m := range migrations {
		if m.version >= 15 {
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin tx for migration %d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d: %v", m.version, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(baseNow),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d: %v", m.version, err)
		}
	}

	insertPreMigrationRun := func(runID domain.WorkflowRunID, status domain.WorkflowRunStatus) {
		t.Helper()
		raw, err := json.Marshal(domain.WorkflowRun{
			ID:           runID,
			ProjectID:    "proj-1",
			WorkflowName: "wf",
			Status:       status,
			StartedAt:    baseNow,
			UpdatedAt:    baseNow,
		})
		if err != nil {
			t.Fatalf("marshal run: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO workflow_runs (run_id, project_id, workflow_name, status, payload_json, started_at, updated_at)
VALUES (?, 'proj-1', 'wf', ?, ?, ?, ?)`,
			string(runID), string(status), string(raw), formatTime(baseNow), formatTime(baseNow),
		); err != nil {
			t.Fatalf("insert pre-migration run: %v", err)
		}
	}
	insertPreMigrationStep := func(stepID domain.WorkflowStepID, runID domain.WorkflowRunID, ordinal int, status domain.WorkflowStepStatus, payloadJSON string) {
		t.Helper()
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO workflow_steps (step_id, workflow_run_id, ordinal, name, kind, status, payload_json, updated_at)
VALUES (?, ?, ?, ?, 'wait', ?, ?, ?)`,
			string(stepID), string(runID), ordinal, fmt.Sprintf("step-%d", ordinal), string(status), payloadJSON, formatTime(baseNow),
		); err != nil {
			t.Fatalf("insert pre-migration step: %v", err)
		}
	}

	expiredWaitingRun := domain.WorkflowRunID("run-1-expired-waiting")
	expiredPausedRun := domain.WorkflowRunID("run-2-expired-paused")
	futureWaitingRun := domain.WorkflowRunID("run-3-future-waiting")
	noDeadlineRun := domain.WorkflowRunID("run-4-no-deadline")
	completedRun := domain.WorkflowRunID("run-5-completed")

	insertPreMigrationRun(expiredWaitingRun, domain.WorkflowRunWaiting)
	insertPreMigrationRun(expiredPausedRun, domain.WorkflowRunPaused)
	insertPreMigrationRun(futureWaitingRun, domain.WorkflowRunWaiting)
	insertPreMigrationRun(noDeadlineRun, domain.WorkflowRunWaiting)
	insertPreMigrationRun(completedRun, domain.WorkflowRunCompleted)

	exactBoundaryStep := domain.NewWorkflowStepID()
	offsetExpiredStep := domain.NewWorkflowStepID()
	pausedExpiredStep := domain.NewWorkflowStepID()
	futureStep := domain.NewWorkflowStepID()
	noDeadlineStep := domain.NewWorkflowStepID()
	completedStep := domain.NewWorkflowStepID()
	nonWaitingStep := domain.NewWorkflowStepID()

	insertPreMigrationStep(exactBoundaryStep, expiredWaitingRun, 0, domain.WorkflowStepWaiting,
		`{"id":"s1","workflowRunId":"run-1-expired-waiting","status":"waiting","waitDeadline":"2026-04-01T12:00:00Z"}`)
	insertPreMigrationStep(offsetExpiredStep, expiredWaitingRun, 1, domain.WorkflowStepWaiting,
		`{"id":"s2","workflowRunId":"run-1-expired-waiting","status":"waiting","waitDeadline":"2026-04-01T13:59:59+02:00"}`)
	insertPreMigrationStep(pausedExpiredStep, expiredPausedRun, 0, domain.WorkflowStepWaiting,
		`{"id":"s3","workflowRunId":"run-2-expired-paused","status":"waiting","waitDeadline":"2026-04-01T11:59:59.5Z"}`)
	insertPreMigrationStep(futureStep, futureWaitingRun, 0, domain.WorkflowStepWaiting,
		`{"id":"s4","workflowRunId":"run-3-future-waiting","status":"waiting","waitDeadline":"2026-04-01T12:00:00.000000001Z"}`)
	insertPreMigrationStep(noDeadlineStep, noDeadlineRun, 0, domain.WorkflowStepWaiting,
		`{"id":"s5","workflowRunId":"run-4-no-deadline","status":"waiting"}`)
	insertPreMigrationStep(completedStep, completedRun, 0, domain.WorkflowStepWaiting,
		`{"id":"s6","workflowRunId":"run-5-completed","status":"waiting","waitDeadline":"2026-04-01T11:00:00Z"}`)
	insertPreMigrationStep(nonWaitingStep, futureWaitingRun, 1, domain.WorkflowStepFailed,
		`{"id":"s7","workflowRunId":"run-3-future-waiting","status":"failed","waitDeadline":"2026-04-01T11:00:00Z"}`)

	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrating db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var backfilled sql.NullString
	if err := s.DB().QueryRowContext(ctx, "SELECT wait_deadline FROM workflow_steps WHERE step_id = ?", string(exactBoundaryStep)).Scan(&backfilled); err != nil {
		t.Fatalf("query backfilled wait_deadline: %v", err)
	}
	if !backfilled.Valid || backfilled.String != formatTime(baseNow) {
		t.Fatalf("backfilled wait_deadline = %+v, want %q", backfilled, formatTime(baseNow))
	}
	var nullDeadline sql.NullString
	if err := s.DB().QueryRowContext(ctx, "SELECT wait_deadline FROM workflow_steps WHERE step_id = ?", string(noDeadlineStep)).Scan(&nullDeadline); err != nil {
		t.Fatalf("query null wait_deadline: %v", err)
	}
	if nullDeadline.Valid {
		t.Fatalf("expected NULL wait_deadline for step without deadline, got %q", nullDeadline.String)
	}

	dueRunIDs, err := s.Workflows().ListExpiredWaitRunIDs(ctx, baseNow)
	if err != nil {
		t.Fatalf("ListExpiredWaitRunIDs: %v", err)
	}
	wantRunIDs := []domain.WorkflowRunID{expiredWaitingRun, expiredPausedRun}
	if len(dueRunIDs) != len(wantRunIDs) || dueRunIDs[0] != wantRunIDs[0] || dueRunIDs[1] != wantRunIDs[1] {
		t.Fatalf("ListExpiredWaitRunIDs = %v, want %v", dueRunIDs, wantRunIDs)
	}

	newDeadline := baseNow.Add(-time.Second)
	if err := s.Workflows().UpsertStep(ctx, domain.WorkflowStep{
		ID:            futureStep,
		WorkflowRunID: futureWaitingRun,
		Ordinal:       0,
		Name:          "step-0",
		Kind:          domain.WorkflowStepWait,
		Status:        domain.WorkflowStepWaiting,
		WaitDeadline:  &newDeadline,
		UpdatedAt:     baseNow,
	}); err != nil {
		t.Fatalf("UpsertStep update deadline: %v", err)
	}
	dueAfterUpdate, err := s.Workflows().ListExpiredWaitRunIDs(ctx, baseNow)
	if err != nil {
		t.Fatalf("ListExpiredWaitRunIDs after UpsertStep: %v", err)
	}
	if len(dueAfterUpdate) != 3 || dueAfterUpdate[2] != futureWaitingRun {
		t.Fatalf("ListExpiredWaitRunIDs after UpsertStep = %v, want %s included", dueAfterUpdate, futureWaitingRun)
	}

	planLines, err := queryRows(
		ctx, s.DB(), "explain expired wait run ids query",
		func(r rowScanner) (string, error) {
			var id, parent, notused int
			var detail string
			return detail, r.Scan(&id, &parent, &notused, &detail)
		},
		"EXPLAIN QUERY PLAN "+expiredWaitRunIDsQuery,
		formatTime(baseNow),
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "idx_workflow_steps_wait_deadline") {
		t.Fatalf("expected query plan to use idx_workflow_steps_wait_deadline, got:\n%s", planText)
	}
	if strings.Contains(planText, "SCAN ") {
		t.Fatalf("expected query plan to avoid table scans, got:\n%s", planText)
	}
}

func TestWorkflowGetRunByIdempotencyKeyUsesPartialIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	ws := s.Workflows()
	now := time.Now().UTC()

	projA := domain.NewProjectID()
	projB := domain.NewProjectID()

	runA := domain.WorkflowRun{
		ID:             domain.NewWorkflowRunID(),
		ProjectID:      projA,
		WorkflowName:   "deploy",
		IdempotencyKey: "pr-42",
		Status:         domain.WorkflowRunCompleted,
		StartedAt:      now,
		UpdatedAt:      now,
	}
	runEmptyKey := domain.WorkflowRun{
		ID:           domain.NewWorkflowRunID(),
		ProjectID:    projA,
		WorkflowName: "deploy",
		Status:       domain.WorkflowRunCompleted,
		StartedAt:    now,
		UpdatedAt:    now,
	}
	runOtherWorkflow := domain.WorkflowRun{
		ID:             domain.NewWorkflowRunID(),
		ProjectID:      projA,
		WorkflowName:   "triage",
		IdempotencyKey: "pr-42",
		Status:         domain.WorkflowRunCompleted,
		StartedAt:      now,
		UpdatedAt:      now,
	}
	runOtherProject := domain.WorkflowRun{
		ID:             domain.NewWorkflowRunID(),
		ProjectID:      projB,
		WorkflowName:   "deploy",
		IdempotencyKey: "pr-42",
		Status:         domain.WorkflowRunCompleted,
		StartedAt:      now,
		UpdatedAt:      now,
	}
	for _, r := range []domain.WorkflowRun{runA, runEmptyKey, runOtherWorkflow, runOtherProject} {
		if err := ws.UpsertRun(ctx, r); err != nil {
			t.Fatalf("UpsertRun(%s): %v", r.ID, err)
		}
	}

	got, ok, err := ws.GetRunByIdempotencyKey(ctx, projA, "deploy", "pr-42")
	if err != nil || !ok || got.ID != runA.ID || got.IdempotencyKey != "pr-42" {
		t.Fatalf("GetRunByIdempotencyKey(projA, deploy, pr-42) = (%+v, %v, %v), want ID=%s", got, ok, err, runA.ID)
	}

	got, ok, err = ws.GetRunByIdempotencyKey(ctx, projA, "triage", "pr-42")
	if err != nil || !ok || got.ID != runOtherWorkflow.ID {
		t.Fatalf("GetRunByIdempotencyKey(projA, triage, pr-42) = (%+v, %v, %v), want ID=%s", got, ok, err, runOtherWorkflow.ID)
	}

	got, ok, err = ws.GetRunByIdempotencyKey(ctx, projB, "deploy", "pr-42")
	if err != nil || !ok || got.ID != runOtherProject.ID {
		t.Fatalf("GetRunByIdempotencyKey(projB, deploy, pr-42) = (%+v, %v, %v), want ID=%s", got, ok, err, runOtherProject.ID)
	}

	if got, ok, err := ws.GetRunByIdempotencyKey(ctx, projA, "deploy", "missing"); err != nil || ok || got.ID != "" {
		t.Fatalf("GetRunByIdempotencyKey(missing) = (%+v, %v, %v), want zero/false/nil", got, ok, err)
	}
	if got, ok, err := ws.GetRunByIdempotencyKey(ctx, projA, "deploy", ""); err != nil || ok || got.ID != "" {
		t.Fatalf("GetRunByIdempotencyKey(empty) = (%+v, %v, %v), want zero/false/nil", got, ok, err)
	}

	rows, err := s.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+workflowRunByIdempotencyKeyQuery, string(projA), "deploy", "pr-42")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var plans []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		plans = append(plans, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}

	joined := strings.Join(plans, "\n")
	wantPlan := "SEARCH workflow_runs USING INDEX idx_workflow_runs_idempotency (project_id=? AND workflow_name=? AND idempotency_key=?)"
	if !strings.Contains(joined, wantPlan) {
		t.Fatalf("query plan = %q, want substring %q", joined, wantPlan)
	}
	if strings.Contains(joined, "SCAN") || strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("query plan unexpectedly uses scan or temp B-tree: %q", joined)
	}
}

func BenchmarkWorkflowStoreGetRunByIdempotencyKey(b *testing.B) {
	for _, historySize := range []int{100, 5000} {
		b.Run(fmt.Sprintf("runs=%d", historySize), func(b *testing.B) {
			ctx := context.Background()
			dbPath := filepath.Join(b.TempDir(), "bench.db")
			s, err := Open(ctx, dbPath)
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			b.Cleanup(func() { _ = s.Close() })

			projID := domain.NewProjectID()
			now := time.Now().UTC()
			targetIdx := historySize / 2
			var targetID domain.WorkflowRunID

			err = s.WithTx(ctx, func(tx *Tx) error {
				ws := tx.Workflows()
				for i := range historySize {
					id := domain.NewWorkflowRunID()
					if i == targetIdx {
						targetID = id
					}
					if err := ws.UpsertRun(ctx, domain.WorkflowRun{
						ID:             id,
						ProjectID:      projID,
						WorkflowName:   "pr-review",
						IdempotencyKey: fmt.Sprintf("pr-%d", i),
						Status:         domain.WorkflowRunCompleted,
						StartedAt:      now.Add(time.Duration(i) * time.Second),
						UpdatedAt:      now.Add(time.Duration(i) * time.Second),
					}); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatalf("seed runs: %v", err)
			}

			ws := s.Workflows()
			targetKey := fmt.Sprintf("pr-%d", targetIdx)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, ok, err := ws.GetRunByIdempotencyKey(ctx, projID, "pr-review", targetKey)
				if err != nil || !ok || got.ID != targetID {
					b.Fatalf("GetRunByIdempotencyKey: ok=%v id=%s want=%s err=%v", ok, got.ID, targetID, err)
				}
			}
		})
	}
}

func makePrunableProjection(
	pid domain.ProjectID,
	tid domain.ThreadID,
	updatedAt time.Time,
	outputSize int,
	active bool,
) domain.ThreadProjection {
	runStatus := domain.RunStatusCompleted
	if active {
		runStatus = domain.RunStatusRunning
	}
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProjectID:          pid,
			Title:              string(tid),
			ProviderInstanceID: "mock",
			CreatedAt:          updatedAt,
			UpdatedAt:          updatedAt,
		},
		Runs: []domain.Run{{
			ID:          domain.NewRunID(),
			ThreadID:    tid,
			Status:      runStatus,
			RequestedAt: updatedAt,
		}},
		UpdatedAt: updatedAt,
	}
	if outputSize > 0 {
		proj.TurnItems = []domain.TurnItem{{
			ID:        domain.NewTurnItemID(),
			ThreadID:  tid,
			Type:      domain.TurnItemCommandExecution,
			Command:   "cat output.log",
			Output:    strings.Repeat("a", outputSize),
			Status:    domain.TurnItemStatusCompleted,
			UpdatedAt: updatedAt,
		}}
	}
	return proj
}

func TestPruneOldToolPayloadsBatchParityAndIdempotentSkip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-24 * time.Hour)
	newTime := cutoff.Add(time.Hour)
	pid := domain.NewProjectID()

	const (
		oldPrunableThreads = 36
		oldCleanThreads    = 6
		oldWrappedEvents   = 80
		oldUnwrappedEvents = 40
		oldSmallEvents     = 50
		bigSize            = 4096
	)

	prunableIDs := make([]domain.ThreadID, 0, oldPrunableThreads)
	expectedUpdatedAt := make(map[domain.ThreadID]string, oldPrunableThreads)
	for i := range oldPrunableThreads {
		tid := domain.NewThreadID()
		ts := oldTime.Add(time.Duration(i) * time.Second)
		if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, tid, ts, bigSize, false), int64(i+1)); err != nil {
			t.Fatalf("upsert prunable thread %d: %v", i, err)
		}
		prunableIDs = append(prunableIDs, tid)
		expectedUpdatedAt[tid] = formatTime(ts)
	}
	for i := range oldCleanThreads {
		tid := domain.NewThreadID()
		if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, tid, oldTime, 128, false), 1); err != nil {
			t.Fatalf("upsert clean thread %d: %v", i, err)
		}
	}

	activeID := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, activeID, oldTime, bigSize, true), 1); err != nil {
		t.Fatalf("upsert active thread: %v", err)
	}
	newID := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, newID, newTime, bigSize, false), 1); err != nil {
		t.Fatalf("upsert new thread: %v", err)
	}

	var events []domain.DomainEvent
	bigOutput := strings.Repeat("b", bigSize)
	for i := range oldWrappedEvents {
		item := domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: prunableIDs[0],
			Type:     domain.TurnItemCommandExecution,
			Output:   bigOutput,
		}
		ev, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, prunableIDs[0], wrappedTurnItemPayload{Item: item}, oldTime.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatalf("new wrapped event: %v", err)
		}
		events = append(events, ev)
	}
	for i := range oldUnwrappedEvents {
		item := domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: prunableIDs[0],
			Type:     domain.TurnItemFileChange,
			DiffStr:  bigOutput,
		}
		ev, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, prunableIDs[0], item, oldTime.Add(time.Duration(oldWrappedEvents+i)*time.Second))
		if err != nil {
			t.Fatalf("new unwrapped event: %v", err)
		}
		events = append(events, ev)
	}
	for i := range oldSmallEvents {
		item := domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: prunableIDs[0],
			Type:     domain.TurnItemCommandExecution,
			Output:   "short",
		}
		ev, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, prunableIDs[0], wrappedTurnItemPayload{Item: item}, oldTime.Add(time.Duration(i)*time.Millisecond))
		if err != nil {
			t.Fatalf("new small event: %v", err)
		}
		events = append(events, ev)
	}
	newEv, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, newID, wrappedTurnItemPayload{
		Item: domain.TurnItem{ID: domain.NewTurnItemID(), ThreadID: newID, Type: domain.TurnItemCommandExecution, Output: bigOutput},
	}, newTime)
	if err != nil {
		t.Fatalf("new recent event: %v", err)
	}
	events = append(events, newEv)
	if _, err := s.Events().Append(ctx, nil, events); err != nil {
		t.Fatalf("append events: %v", err)
	}

	res1, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads pass 1: %v", err)
	}
	expectedOutputSaved := int64(bigSize - len(fmt.Sprintf("[pruned tool output: %d bytes]", bigSize)))
	expectedDiffSaved := int64(bigSize - len(fmt.Sprintf("[pruned tool diff: %d bytes]", bigSize)))
	wantSaved := int64(oldPrunableThreads+oldWrappedEvents)*expectedOutputSaved + int64(oldUnwrappedEvents)*expectedDiffSaved
	if res1.PrunedThreads != oldPrunableThreads ||
		res1.PrunedItems != oldPrunableThreads ||
		res1.PrunedEvents != oldWrappedEvents+oldUnwrappedEvents ||
		res1.BytesSaved != wantSaved {
		t.Fatalf("pass 1 result = %+v, want threads=%d items=%d events=%d saved=%d",
			res1, oldPrunableThreads, oldPrunableThreads, oldWrappedEvents+oldUnwrappedEvents, wantSaved)
	}

	for _, tid := range prunableIDs {
		var gotUpdatedAt string
		var prunedAt sql.NullString
		if err := s.DB().QueryRowContext(
			ctx,
			"SELECT updated_at, tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?",
			string(tid),
		).Scan(&gotUpdatedAt, &prunedAt); err != nil {
			t.Fatalf("query thread %s: %v", tid, err)
		}
		if gotUpdatedAt != expectedUpdatedAt[tid] {
			t.Fatalf("thread %s updated_at changed from %s to %s", tid, expectedUpdatedAt[tid], gotUpdatedAt)
		}
		if !prunedAt.Valid || prunedAt.String == "" {
			t.Fatalf("thread %s tool_payloads_pruned_at not set", tid)
		}
	}

	activeGot, ok, err := s.Projections().Get(ctx, activeID)
	if err != nil || !ok || len(activeGot.TurnItems[0].Output) != bigSize {
		t.Fatalf("active thread should remain unpruned: ok=%v err=%v", ok, err)
	}
	newGot, ok, err := s.Projections().Get(ctx, newID)
	if err != nil || !ok || len(newGot.TurnItems[0].Output) != bigSize {
		t.Fatalf("recent thread should remain unpruned: ok=%v err=%v", ok, err)
	}

	res2, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads pass 2: %v", err)
	}
	if res2 != (ToolPayloadPruneResult{}) {
		t.Fatalf("pass 2 expected zero work, got %+v", res2)
	}

	reopenedID := prunableIDs[0]
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, reopenedID, oldTime.Add(time.Minute), bigSize, false), 999); err != nil {
		t.Fatalf("upsert reopened thread: %v", err)
	}
	res3, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads pass 3: %v", err)
	}
	if res3.PrunedThreads != 1 || res3.PrunedItems != 1 || res3.PrunedEvents != 0 {
		t.Fatalf("pass 3 after Upsert reset = %+v, want 1 thread / 1 item / 0 events", res3)
	}

	stricterID := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, stricterID, oldTime, 1500, false), 1); err != nil {
		t.Fatalf("upsert medium thread: %v", err)
	}
	if _, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes); err != nil {
		t.Fatalf("prune at 2048: %v", err)
	}
	resStrict, err := s.PruneOldToolPayloads(ctx, cutoff, 512)
	if err != nil {
		t.Fatalf("prune at 512: %v", err)
	}
	if resStrict.PrunedThreads != 1 || resStrict.PrunedItems != 1 {
		t.Fatalf("stricter maxBytes pass = %+v, want 1 thread / 1 item", resStrict)
	}
}

func TestPruneOldToolPayloadsExplainQueryPlanUsesIndexes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	cutoffStr := formatTime(time.Now().UTC())
	explain := func(query string, args ...any) string {
		t.Helper()
		rows, err := s.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows err: %v", err)
		}
		return strings.Join(details, " | ")
	}

	projPlanFirst := explain(
		`SELECT thread_id, last_sequence, updated_at, projection_json
		FROM thread_projections
		WHERE deleted_at IS NULL AND tool_payloads_pruned_at IS NULL AND updated_at < ?
		ORDER BY updated_at ASC, thread_id ASC LIMIT ?`,
		cutoffStr, pruneProjectionBatchSize,
	)
	if !strings.Contains(projPlanFirst, "idx_projections_prune") || strings.Contains(projPlanFirst, "SCAN thread_projections") || strings.Contains(projPlanFirst, "TEMP B-TREE") {
		t.Fatalf("unexpected first-page projection query plan: %s", projPlanFirst)
	}

	projPlanNext := explain(
		`SELECT thread_id, last_sequence, updated_at, projection_json
		FROM thread_projections
		WHERE deleted_at IS NULL AND tool_payloads_pruned_at IS NULL AND updated_at < ?
			AND (updated_at, thread_id) > (?, ?)
		ORDER BY updated_at ASC, thread_id ASC LIMIT ?`,
		cutoffStr, cutoffStr, "thr_1", pruneProjectionBatchSize,
	)
	if !strings.Contains(projPlanNext, "idx_projections_prune") || strings.Contains(projPlanNext, "SCAN thread_projections") || strings.Contains(projPlanNext, "TEMP B-TREE") {
		t.Fatalf("unexpected keyset projection query plan: %s", projPlanNext)
	}

	eventPlanFirst := explain(
		`SELECT sequence, occurred_at, CASE WHEN length(payload_json) > ? THEN payload_json ELSE '' END
		FROM events
		WHERE event_type = ? AND occurred_at < ?
		ORDER BY occurred_at ASC, sequence ASC LIMIT ?`,
		DefaultPruneToolPayloadMaxBytes, string(domain.EventTurnItemUpdated), cutoffStr, pruneEventBatchSize,
	)
	if !strings.Contains(eventPlanFirst, "idx_events_type_occurred_seq") || strings.Contains(eventPlanFirst, "SCAN events") || strings.Contains(eventPlanFirst, "TEMP B-TREE") {
		t.Fatalf("unexpected first-page event query plan: %s", eventPlanFirst)
	}

	eventPlanNext := explain(
		`SELECT sequence, occurred_at, CASE WHEN length(payload_json) > ? THEN payload_json ELSE '' END
		FROM events
		WHERE event_type = ? AND occurred_at < ? AND (occurred_at, sequence) > (?, ?)
		ORDER BY occurred_at ASC, sequence ASC LIMIT ?`,
		DefaultPruneToolPayloadMaxBytes, string(domain.EventTurnItemUpdated), cutoffStr, cutoffStr, 10, pruneEventBatchSize,
	)
	if !strings.Contains(eventPlanNext, "idx_events_type_occurred_seq") || strings.Contains(eventPlanNext, "SCAN events") || strings.Contains(eventPlanNext, "TEMP B-TREE") {
		t.Fatalf("unexpected keyset event query plan: %s", eventPlanNext)
	}
}

func TestPruneOldToolPayloadsConcurrentUpsertPreservesForegroundWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	pid := domain.NewProjectID()

	racedID := domain.NewThreadID()
	otherID := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, racedID, oldTime, 4096, false), 1); err != nil {
		t.Fatalf("upsert raced thread: %v", err)
	}
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, otherID, oldTime.Add(time.Second), 4096, false), 1); err != nil {
		t.Fatalf("upsert other thread: %v", err)
	}

	updatedProj := makePrunableProjection(pid, racedID, now, 4096, false)
	updatedProj.Thread.Title = "foreground-update"
	updatedProj.Messages = []domain.ConversationMessage{{
		ID:        "msg_fg",
		ThreadID:  racedID,
		Role:      domain.MessageRoleUser,
		Text:      "fresh user message",
		CreatedAt: now,
	}}

	hookCalls := 0
	res, err := s.pruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes, func() {
		hookCalls++
		if hookCalls == 1 {
			if err := s.Projections().Upsert(ctx, updatedProj, 2); err != nil {
				t.Errorf("concurrent foreground upsert: %v", err)
			}
		}
	})
	if err != nil {
		t.Fatalf("pruneOldToolPayloads: %v", err)
	}
	if res.PrunedThreads != 1 || res.PrunedItems != 1 {
		t.Fatalf("expected only non-raced thread pruned, got %+v", res)
	}

	gotRaced, ok, err := s.Projections().Get(ctx, racedID)
	if err != nil || !ok {
		t.Fatalf("get raced thread: ok=%v err=%v", ok, err)
	}
	if gotRaced.Thread.Title != "foreground-update" || len(gotRaced.Messages) != 1 || len(gotRaced.TurnItems[0].Output) != 4096 {
		t.Fatalf("foreground update was lost or overwritten: %+v", gotRaced)
	}
	var prunedAt sql.NullString
	if err := s.DB().QueryRowContext(ctx, "SELECT tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?", string(racedID)).Scan(&prunedAt); err != nil {
		t.Fatalf("query pruned marker: %v", err)
	}
	if prunedAt.Valid {
		t.Fatalf("expected raced thread prune marker to stay NULL, got %q", prunedAt.String)
	}

	gotOther, ok, err := s.Projections().Get(ctx, otherID)
	if err != nil || !ok || !strings.HasPrefix(gotOther.TurnItems[0].Output, "[pruned tool output:") {
		t.Fatalf("expected other thread to be pruned, got %+v ok=%v err=%v", gotOther, ok, err)
	}
}

func TestPruneOldToolPayloadsCancellationPreservesCommittedBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	pid := domain.NewProjectID()

	const totalThreads = pruneProjectionBatchSize*2 + 5
	for i := range totalThreads {
		tid := domain.NewThreadID()
		if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, tid, oldTime.Add(time.Duration(i)*time.Second), 4096, false), 1); err != nil {
			t.Fatalf("upsert thread %d: %v", i, err)
		}
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reads := 0
	partial, err := s.pruneOldToolPayloads(cancelCtx, cutoff, DefaultPruneToolPayloadMaxBytes, func() {
		reads++
		if reads == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if partial.PrunedThreads != pruneProjectionBatchSize {
		t.Fatalf("expected first batch (%d threads) committed before cancel, got %+v", pruneProjectionBatchSize, partial)
	}

	rest, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("resume PruneOldToolPayloads: %v", err)
	}
	if rest.PrunedThreads != totalThreads-pruneProjectionBatchSize {
		t.Fatalf("expected remaining %d threads pruned after resume, got %+v", totalThreads-pruneProjectionBatchSize, rest)
	}
}

func TestPruneOldToolPayloadsLenientAfterStrictWatermarkMaxBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	pid := domain.NewProjectID()

	t1 := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, t1, oldTime, 1024, false), 1); err != nil {
		t.Fatalf("upsert t1: %v", err)
	}
	ev1, err := domain.NewDomainEvent(
		domain.EventTurnItemUpdated,
		t1,
		wrappedTurnItemPayload{Item: domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: t1,
			Type:     domain.TurnItemCommandExecution,
			Output:   strings.Repeat("a", 1024),
		}},
		oldTime,
	)
	if err != nil {
		t.Fatalf("new ev1: %v", err)
	}
	if _, err := s.Events().Append(ctx, nil, []domain.DomainEvent{ev1}); err != nil {
		t.Fatalf("append ev1: %v", err)
	}

	resStrict1, err := s.PruneOldToolPayloads(ctx, cutoff, 512)
	if err != nil {
		t.Fatalf("pass 1 (512): %v", err)
	}
	if resStrict1.PrunedThreads != 1 || resStrict1.PrunedEvents != 1 {
		t.Fatalf("pass 1 (512) = %+v, want 1 thread and 1 event", resStrict1)
	}

	t2 := domain.NewThreadID()
	laterOld := oldTime.Add(10 * time.Second)
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, t2, laterOld, 1500, false), 1); err != nil {
		t.Fatalf("upsert t2: %v", err)
	}
	ev2, err := domain.NewDomainEvent(
		domain.EventTurnItemUpdated,
		t2,
		wrappedTurnItemPayload{Item: domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: t2,
			Type:     domain.TurnItemCommandExecution,
			Output:   strings.Repeat("b", 1500),
		}},
		laterOld,
	)
	if err != nil {
		t.Fatalf("new ev2: %v", err)
	}
	appended, err := s.Events().Append(ctx, nil, []domain.DomainEvent{ev2})
	if err != nil {
		t.Fatalf("append ev2: %v", err)
	}
	ev2Seq := appended[0].Sequence

	resLenient, err := s.PruneOldToolPayloads(ctx, cutoff, 4096)
	if err != nil {
		t.Fatalf("pass 2 (4096): %v", err)
	}
	if resLenient != (ToolPayloadPruneResult{}) {
		t.Fatalf("pass 2 (4096) = %+v, want zero pruned", resLenient)
	}

	resStrict2, err := s.PruneOldToolPayloads(ctx, cutoff, 512)
	if err != nil {
		t.Fatalf("pass 3 (512): %v", err)
	}
	if resStrict2.PrunedThreads != 1 || resStrict2.PrunedItems != 1 || resStrict2.PrunedEvents != 1 {
		t.Fatalf("pass 3 (512) = %+v, want 1 thread / 1 item / 1 event", resStrict2)
	}

	gotT2, ok, err := s.Projections().Get(ctx, t2)
	if err != nil || !ok || gotT2.TurnItems[0].Output != "[pruned tool output: 1500 bytes]" {
		t.Fatalf("t2 projection output not pruned: ok=%v err=%v output=%q", ok, err, gotT2.TurnItems[0].Output)
	}
	var ev2Payload string
	if err := s.DB().QueryRowContext(ctx, "SELECT payload_json FROM events WHERE sequence = ?", ev2Seq).Scan(&ev2Payload); err != nil {
		t.Fatalf("query ev2 payload: %v", err)
	}
	if !strings.Contains(ev2Payload, "[pruned tool output: 1500 bytes]") {
		t.Fatalf("ev2 payload not pruned: %s", ev2Payload)
	}
}

func TestPruneOldToolPayloadsCancelledInitialPassThenStricterMaxBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	pid := domain.NewProjectID()

	const totalThreads = pruneProjectionBatchSize + 2
	for i := range totalThreads {
		tid := domain.NewThreadID()
		if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, tid, oldTime.Add(time.Duration(i)*time.Second), 1500, false), 1); err != nil {
			t.Fatalf("upsert thread %d: %v", i, err)
		}
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reads := 0
	_, err := s.pruneOldToolPayloads(cancelCtx, cutoff, 4096, func() {
		reads++
		if reads == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	var markedBeforeStrict int
	if err := s.DB().QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM thread_projections WHERE tool_payloads_pruned_at IS NOT NULL",
	).Scan(&markedBeforeStrict); err != nil {
		t.Fatalf("count marked rows: %v", err)
	}
	if markedBeforeStrict != pruneProjectionBatchSize {
		t.Fatalf("expected %d rows marked in batch 1, got %d", pruneProjectionBatchSize, markedBeforeStrict)
	}

	resStrict, err := s.PruneOldToolPayloads(ctx, cutoff, 512)
	if err != nil {
		t.Fatalf("stricter PruneOldToolPayloads: %v", err)
	}
	if resStrict.PrunedThreads != totalThreads || resStrict.PrunedItems != totalThreads {
		t.Fatalf("stricter pass = %+v, want all %d threads and items pruned", resStrict, totalThreads)
	}
}

func TestPruneOldToolPayloadsMixedExpiredAndDeferredItems(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	deferredTime := cutoff.Add(time.Hour)
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProjectID:          pid,
			Title:              "mixed-items",
			ProviderInstanceID: "mock",
			CreatedAt:          oldTime,
			UpdatedAt:          oldTime,
		},
		Runs: []domain.Run{{
			ID:          domain.NewRunID(),
			ThreadID:    tid,
			Status:      domain.RunStatusCompleted,
			RequestedAt: oldTime,
		}},
		TurnItems: []domain.TurnItem{
			{
				ID:        domain.NewTurnItemID(),
				ThreadID:  tid,
				Type:      domain.TurnItemCommandExecution,
				Command:   "cat old.log",
				Output:    strings.Repeat("a", 4096),
				Status:    domain.TurnItemStatusCompleted,
				UpdatedAt: oldTime,
			},
			{
				ID:        domain.NewTurnItemID(),
				ThreadID:  tid,
				Type:      domain.TurnItemCommandExecution,
				Command:   "cat recent.log",
				Output:    strings.Repeat("b", 4096),
				Status:    domain.TurnItemStatusCompleted,
				UpdatedAt: deferredTime,
			},
		},
		UpdatedAt: oldTime,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("upsert mixed thread: %v", err)
	}

	res1, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if res1.PrunedThreads != 1 || res1.PrunedItems != 1 {
		t.Fatalf("pass 1 = %+v, want 1 thread / 1 item", res1)
	}

	got1, ok, err := s.Projections().Get(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("get after pass 1: ok=%v err=%v", ok, err)
	}
	if !strings.HasPrefix(got1.TurnItems[0].Output, "[pruned tool output:") {
		t.Fatalf("expired item not pruned: %q", got1.TurnItems[0].Output)
	}
	if len(got1.TurnItems[1].Output) != 4096 {
		t.Fatalf("deferred item should remain intact, got len=%d", len(got1.TurnItems[1].Output))
	}
	var prunedAt sql.NullString
	if err := s.DB().QueryRowContext(ctx, "SELECT tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?", string(tid)).Scan(&prunedAt); err != nil {
		t.Fatalf("query pruned marker after pass 1: %v", err)
	}
	if prunedAt.Valid {
		t.Fatalf("expected tool_payloads_pruned_at to stay NULL while deferred item exists, got %q", prunedAt.String)
	}

	res2, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if res2 != (ToolPayloadPruneResult{}) {
		t.Fatalf("pass 2 before deferred item expires = %+v, want zero", res2)
	}

	laterCutoff := deferredTime.Add(time.Hour)
	res3, err := s.PruneOldToolPayloads(ctx, laterCutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("pass 3 after deferred item expires: %v", err)
	}
	if res3.PrunedThreads != 1 || res3.PrunedItems != 1 {
		t.Fatalf("pass 3 = %+v, want 1 thread / 1 item", res3)
	}

	got3, ok, err := s.Projections().Get(ctx, tid)
	if err != nil || !ok {
		t.Fatalf("get after pass 3: ok=%v err=%v", ok, err)
	}
	if !strings.HasPrefix(got3.TurnItems[1].Output, "[pruned tool output:") {
		t.Fatalf("formerly deferred item not pruned: %q", got3.TurnItems[1].Output)
	}
	if err := s.DB().QueryRowContext(ctx, "SELECT tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?", string(tid)).Scan(&prunedAt); err != nil {
		t.Fatalf("query pruned marker after pass 3: %v", err)
	}
	if !prunedAt.Valid || prunedAt.String == "" {
		t.Fatalf("expected tool_payloads_pruned_at to be stamped once no deferred items remain")
	}

	res4, err := s.PruneOldToolPayloads(ctx, laterCutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("pass 4: %v", err)
	}
	if res4 != (ToolPayloadPruneResult{}) {
		t.Fatalf("pass 4 expected zero work, got %+v", res4)
	}
}

func TestToolPayloadPruningMigrationUpgrade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pre_prune_migration.db")

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	foundTarget := false
	for _, m := range migrations {
		if m.name == "tool_payload_pruning_indexes_and_watermarks" {
			foundTarget = true
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin tx for migration %d (%s): %v", m.version, m.name, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d (%s): %v", m.version, m.name, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d (%s): %v", m.version, m.name, err)
		}
	}
	if !foundTarget {
		_ = rawDB.Close()
		t.Fatalf("migration tool_payload_pruning_indexes_and_watermarks not found")
	}

	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	proj := makePrunableProjection(pid, tid, oldTime, 4096, false)
	shellBytes, err := json.Marshal(domain.BuildThreadShell(proj))
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("marshal shell: %v", err)
	}
	projBytes, err := json.Marshal(proj)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("marshal proj: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at
) VALUES (?, ?, ?, NULL, NULL, 0, 'idle', NULL, 1, ?, ?, ?, ?, NULL, NULL)`,
		string(tid), string(pid), string(tid), string(shellBytes), string(projBytes), formatTime(oldTime), formatTime(oldTime),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert pre-migration projection: %v", err)
	}

	evPayload, err := json.Marshal(wrappedTurnItemPayload{
		Item: domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			ThreadID: tid,
			Type:     domain.TurnItemCommandExecution,
			Output:   strings.Repeat("z", 4096),
		},
	})
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("marshal event payload: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO events (event_id, thread_id, event_type, occurred_at, payload_json)
VALUES (?, ?, ?, ?, ?)`,
		string(domain.NewEventID()), string(tid), string(domain.EventTurnItemUpdated), formatTime(oldTime), string(evPayload),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert pre-migration event: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var prunedAt sql.NullString
	if err := s.DB().QueryRowContext(ctx, "SELECT tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?", string(tid)).Scan(&prunedAt); err != nil {
		t.Fatalf("query migrated column: %v", err)
	}
	if prunedAt.Valid {
		t.Fatalf("expected upgraded row to start with NULL tool_payloads_pruned_at, got %q", prunedAt.String)
	}

	res1, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads after upgrade: %v", err)
	}
	if res1.PrunedThreads != 1 || res1.PrunedItems != 1 || res1.PrunedEvents != 1 {
		t.Fatalf("upgrade prune result = %+v, want 1 thread / 1 item / 1 event", res1)
	}

	res2, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads second pass: %v", err)
	}
	if res2 != (ToolPayloadPruneResult{}) {
		t.Fatalf("second pass after upgrade = %+v, want zero", res2)
	}

	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, tid, now, 64, false), 2); err != nil {
		t.Fatalf("Upsert after upgrade: %v", err)
	}
	if err := s.DB().QueryRowContext(ctx, "SELECT tool_payloads_pruned_at FROM thread_projections WHERE thread_id = ?", string(tid)).Scan(&prunedAt); err != nil {
		t.Fatalf("query pruned marker after Upsert: %v", err)
	}
	if prunedAt.Valid {
		t.Fatalf("expected Upsert to clear tool_payloads_pruned_at, got %q", prunedAt.String)
	}
}

func TestPruneOldToolPayloadsConcurrentReadsAndWritesInterleave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	pid := domain.NewProjectID()

	const (
		threadCount = pruneProjectionBatchSize*3 + 2
		eventCount  = pruneEventBatchSize*3 + 2
		payloadSize = 3072
	)

	var firstThreadID domain.ThreadID
	if err := s.WithTx(ctx, func(tx *Tx) error {
		for i := range threadCount {
			tid := domain.NewThreadID()
			if i == 0 {
				firstThreadID = tid
			}
			ts := oldTime.Add(time.Duration(i) * time.Second)
			if err := tx.Projections().Upsert(ctx, makePrunableProjection(pid, tid, ts, payloadSize, false), int64(i+1)); err != nil {
				return err
			}
		}
		bigOutput := strings.Repeat("x", payloadSize)
		batch := make([]domain.DomainEvent, 0, eventCount)
		for i := range eventCount {
			ev, err := domain.NewDomainEvent(
				domain.EventTurnItemUpdated,
				firstThreadID,
				wrappedTurnItemPayload{Item: domain.TurnItem{
					ID:       domain.NewTurnItemID(),
					ThreadID: firstThreadID,
					Type:     domain.TurnItemCommandExecution,
					Output:   bigOutput,
				}},
				oldTime.Add(time.Duration(i)*time.Millisecond),
			)
			if err != nil {
				return err
			}
			batch = append(batch, ev)
		}
		_, err := tx.Events().Append(ctx, nil, batch)
		return err
	}); err != nil {
		t.Fatalf("seed data: %v", err)
	}

	fgThread := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, makePrunableProjection(pid, fgThread, now, 64, false), 1); err != nil {
		t.Fatalf("seed fg thread: %v", err)
	}

	type fgReply struct {
		prunedSoFar int
		err         error
	}
	fgReq := make(chan int)
	fgResp := make(chan fgReply)
	go func() {
		for batchNum := range fgReq {
			fgCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if _, ok, err := s.Projections().Get(fgCtx, fgThread); err != nil || !ok {
				cancel()
				fgResp <- fgReply{err: fmt.Errorf("batch %d fg get: ok=%v err=%v", batchNum, ok, err)}
				continue
			}
			var prunedSoFar int
			if err := s.DB().QueryRowContext(
				fgCtx,
				"SELECT COUNT(*) FROM thread_projections WHERE tool_payloads_pruned_at IS NOT NULL",
			).Scan(&prunedSoFar); err != nil {
				cancel()
				fgResp <- fgReply{err: fmt.Errorf("batch %d count pruned: %w", batchNum, err)}
				continue
			}
			ev, err := domain.NewDomainEvent(domain.EventMessageUpdated, fgThread, map[string]int{"batch": batchNum}, now.Add(time.Duration(batchNum)*time.Millisecond))
			if err != nil {
				cancel()
				fgResp <- fgReply{err: err}
				continue
			}
			if _, err := s.Events().Append(fgCtx, nil, []domain.DomainEvent{ev}); err != nil {
				cancel()
				fgResp <- fgReply{err: fmt.Errorf("batch %d fg append: %w", batchNum, err)}
				continue
			}
			cancel()
			fgResp <- fgReply{prunedSoFar: prunedSoFar}
		}
	}()

	var observedCounts []int
	var fgErr error
	batchReads := 0
	res1, err := s.pruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes, func() {
		batchReads++
		fgReq <- batchReads
		reply := <-fgResp
		if reply.err != nil && fgErr == nil {
			fgErr = reply.err
		}
		observedCounts = append(observedCounts, reply.prunedSoFar)
	})
	close(fgReq)
	if err != nil {
		t.Fatalf("pruneOldToolPayloads pass 1: %v", err)
	}
	if fgErr != nil {
		t.Fatalf("foreground interleaved op error: %v", fgErr)
	}
	if res1.PrunedThreads != threadCount || res1.PrunedItems != threadCount || res1.PrunedEvents != eventCount {
		t.Fatalf("pass 1 totals = %+v, want threads=%d items=%d events=%d", res1, threadCount, threadCount, eventCount)
	}
	wantObserved := []int{0, pruneProjectionBatchSize, pruneProjectionBatchSize * 2, pruneProjectionBatchSize * 3}
	if !reflect.DeepEqual(observedCounts, wantObserved) {
		t.Fatalf("interleaved committed batch counts = %v, want %v", observedCounts, wantObserved)
	}

	fgEvents, err := s.Events().Read(ctx, EventQuery{ThreadID: fgThread})
	if err != nil {
		t.Fatalf("list fg events: %v", err)
	}
	if len(fgEvents) != len(wantObserved) {
		t.Fatalf("expected %d interleaved foreground events, got %d", len(wantObserved), len(fgEvents))
	}

	res2, err := s.PruneOldToolPayloads(ctx, cutoff, DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		t.Fatalf("PruneOldToolPayloads pass 2: %v", err)
	}
	if res2 != (ToolPayloadPruneResult{}) {
		t.Fatalf("pass 2 expected zero work, got %+v", res2)
	}
}

func TestProjectionStoreProjectID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			ProjectID: pid,
			Title:     "Test Thread",
			Lineage:   domain.ThreadLineage{RootThreadID: tid},
			CreatedAt: now,
			UpdatedAt: now,
		},
		UpdatedAt: now,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = 'not-json' WHERE thread_id = ?", string(tid)); err != nil {
		t.Fatalf("corrupt projection_json: %v", err)
	}

	got, ok, err := s.Projections().ProjectID(ctx, tid)
	if err != nil || !ok || got != pid {
		t.Fatalf("ProjectID(%s) = (%q, %v, %v), want (%q, true, nil)", tid, got, ok, err, pid)
	}
	missing, ok, err := s.Projections().ProjectID(ctx, domain.NewThreadID())
	if err != nil || ok || missing != "" {
		t.Fatalf("ProjectID(missing) = (%q, %v, %v), want (\"\", false, nil)", missing, ok, err)
	}
}

func TestEventStoreReadWithProjectAndMilestoneIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Now().UTC()
	p1 := domain.NewProjectID()
	p2 := domain.NewProjectID()
	t1 := domain.NewThreadID()
	t2 := domain.NewThreadID()
	orphan := domain.NewThreadID()

	for _, pair := range []struct {
		tid domain.ThreadID
		pid domain.ProjectID
	}{{t1, p1}, {t2, p2}} {
		if err := s.Projections().Upsert(ctx, domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:        pair.tid,
				ProjectID: pair.pid,
				Title:     "Thread",
				Lineage:   domain.ThreadLineage{RootThreadID: pair.tid},
				CreatedAt: now,
				UpdatedAt: now,
			},
			UpdatedAt: now,
		}, 1); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
	}

	events := []domain.DomainEvent{
		{ID: domain.NewEventID(), Type: domain.EventMessageUpdated, ThreadID: t1, Payload: []byte(`{}`), OccurredAt: now},
		{ID: domain.NewEventID(), Type: domain.EventThreadCreated, ThreadID: t1, Payload: []byte(`{}`), OccurredAt: now},
		{ID: domain.NewEventID(), Type: domain.EventTurnItemUpdated, ThreadID: t2, Payload: []byte(`{}`), OccurredAt: now},
		{ID: domain.NewEventID(), Type: domain.EventRunUpdated, ThreadID: t2, Payload: []byte(`{"status":"completed"}`), OccurredAt: now},
		{ID: domain.NewEventID(), Type: domain.EventRunOutputSubmitted, ThreadID: orphan, Payload: []byte(`{}`), OccurredAt: now},
		{ID: domain.NewEventID(), Type: domain.EventThreadArchived, ThreadID: t1, Payload: []byte(`{}`), OccurredAt: now},
	}
	if _, err := s.Events().Append(ctx, nil, events); err != nil {
		t.Fatalf("Append: %v", err)
	}

	if _, err := s.Events().ReadWithProject(ctx, EventQuery{Limit: 0}); err == nil {
		t.Fatal("expected ReadWithProject with Limit 0 to fail")
	}

	milestoneTypes := []domain.EventType{
		domain.EventThreadCreated,
		domain.EventThreadSettledUpdated,
		domain.EventThreadArchived,
		domain.EventThreadUnarchived,
		domain.EventThreadDeleted,
		domain.EventRunCreated,
		domain.EventRunUpdated,
		domain.EventRunOutputSubmitted,
		domain.EventRuntimeRequestUpdated,
	}

	var collected []StoredEventWithProject
	var cursor int64
	for {
		page, err := s.Events().ReadWithProject(ctx, EventQuery{
			AfterSequence: cursor,
			EventTypes:    milestoneTypes,
			Limit:         2,
		})
		if err != nil {
			t.Fatalf("ReadWithProject page: %v", err)
		}
		if len(page) == 0 {
			break
		}
		collected = append(collected, page...)
		cursor = page[len(page)-1].StoredEvent.Sequence
		if len(page) < 2 {
			break
		}
	}
	if len(collected) != 4 {
		t.Fatalf("collected %d milestone events, want 4", len(collected))
	}
	if collected[0].ProjectID != p1 || collected[1].ProjectID != p2 || collected[2].ProjectID != "" || collected[3].ProjectID != p1 {
		t.Fatalf("unexpected project IDs: %+v", collected)
	}

	p1Only, err := s.Events().ReadWithProject(ctx, EventQuery{
		ProjectID:  p1,
		EventTypes: milestoneTypes,
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("ReadWithProject p1: %v", err)
	}
	if len(p1Only) != 2 || p1Only[0].StoredEvent.Event.Type != domain.EventThreadCreated || p1Only[1].StoredEvent.Event.Type != domain.EventThreadArchived {
		t.Fatalf("unexpected p1 events: %+v", p1Only)
	}

	explain := func(q EventQuery) string {
		t.Helper()
		query, args := buildReadWithProjectQuery(q)
		rows, err := s.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan explain: %v", err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}

	for _, tc := range []struct {
		name  string
		query EventQuery
	}{
		{
			name: "all milestones",
			query: EventQuery{
				AfterSequence: 1,
				EventTypes:    milestoneTypes,
				Limit:         500,
			},
		},
		{
			name: "project and subset filtered",
			query: EventQuery{
				AfterSequence: 1,
				ProjectID:     p1,
				EventTypes:    []domain.EventType{domain.EventRunUpdated},
				Limit:         500,
			},
		},
	} {
		plan := explain(tc.query)
		if !strings.Contains(plan, "idx_events_milestone_seq") {
			t.Fatalf("%s query plan did not use idx_events_milestone_seq:\n%s", tc.name, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("%s query plan unexpectedly used TEMP B-TREE:\n%s", tc.name, plan)
		}
	}
}

func TestEventStoreAppendBatchDirectTxAndReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}

	tid := domain.NewThreadID()
	runID := domain.NewRunID()
	nodeID := domain.NewNodeID()
	cmd1 := domain.NewCommandID()
	cmd2 := domain.NewCommandID()
	fixedOffset := time.FixedZone("UTC+2", 2*3600)
	t1 := time.Date(2026, 5, 1, 12, 0, 0, 123456000, fixedOffset)

	directBatch := []domain.DomainEvent{
		{
			Type:               domain.EventThreadCreated,
			ThreadID:           tid,
			RunID:              &runID,
			NodeID:             &nodeID,
			Driver:             domain.DriverClaude,
			ProviderInstanceID: "claude",
			OccurredAt:         t1,
		},
		{
			ID:         domain.NewEventID(),
			Type:       domain.EventMessageUpdated,
			ThreadID:   tid,
			Payload:    json.RawMessage(`{"delta":"direct"}`),
			OccurredAt: time.Time{},
		},
	}

	directStored, err := s.Events().Append(ctx, &cmd1, directBatch)
	if err != nil {
		t.Fatalf("direct Append: %v", err)
	}
	if len(directStored) != len(directBatch) {
		t.Fatalf("direct stored len = %d, want %d", len(directStored), len(directBatch))
	}
	if directStored[0].Event.ID == "" {
		t.Fatal("expected generated event ID for first event")
	}
	if string(directStored[0].Event.Payload) != "" {
		t.Fatalf("expected original empty payload on returned struct, got %q", string(directStored[0].Event.Payload))
	}
	if directStored[1].Event.OccurredAt.IsZero() || directStored[1].Event.OccurredAt.Location() != time.UTC {
		t.Fatalf("expected UTC OccurredAt for zero timestamp, got %v", directStored[1].Event.OccurredAt)
	}
	if directStored[0].CommandID == nil || *directStored[0].CommandID != cmd1 || directStored[0].CommandID == &cmd1 {
		t.Fatalf("expected copied CommandID %q, got %v", cmd1, directStored[0].CommandID)
	}

	var txStored []domain.StoredEvent
	err = s.WithTx(ctx, func(tx *Tx) error {
		var appendErr error
		txStored, appendErr = tx.Events().Append(ctx, &cmd2, []domain.DomainEvent{
			{
				Type:       domain.EventMessageUpdated,
				ThreadID:   tid,
				Payload:    json.RawMessage(`{"delta":"tx-1"}`),
				OccurredAt: t1.Add(time.Second),
			},
			{
				Type:       domain.EventMessageUpdated,
				ThreadID:   tid,
				OccurredAt: t1.Add(2 * time.Second),
			},
		})
		return appendErr
	})
	if err != nil {
		t.Fatalf("tx Append: %v", err)
	}

	fallbackStore := &EventStore{exec: s.DB()}
	fallbackStored, err := fallbackStore.Append(ctx, nil, []domain.DomainEvent{
		{
			Type:       domain.EventMessageUpdated,
			ThreadID:   tid,
			Payload:    json.RawMessage(`{"delta":"fallback"}`),
			OccurredAt: t1.Add(3 * time.Second),
		},
	})
	if err != nil {
		t.Fatalf("fallback Append: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close 1 repeat: %v", err)
	}

	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var reopenStored []domain.StoredEvent
	err = s2.WithTx(ctx, func(tx *Tx) error {
		var appendErr error
		reopenStored, appendErr = tx.Events().Append(ctx, &cmd2, []domain.DomainEvent{
			{
				Type:       domain.EventMessageUpdated,
				ThreadID:   tid,
				Payload:    json.RawMessage(`{"delta":"after-reopen"}`),
				OccurredAt: t1.Add(4 * time.Second),
			},
		})
		return appendErr
	})
	if err != nil {
		t.Fatalf("reopen tx Append: %v", err)
	}

	expected := make([]domain.StoredEvent, 0, len(directStored)+len(txStored)+len(fallbackStored)+len(reopenStored))
	expected = append(expected, directStored...)
	expected = append(expected, txStored...)
	expected = append(expected, fallbackStored...)
	expected = append(expected, reopenStored...)

	for i := 1; i < len(expected); i++ {
		if expected[i].Sequence <= expected[i-1].Sequence {
			t.Fatalf("sequences not strictly ascending at %d: %d <= %d", i, expected[i].Sequence, expected[i-1].Sequence)
		}
	}

	replayed, err := s2.Events().Read(ctx, EventQuery{ThreadID: tid})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(replayed) != len(expected) {
		t.Fatalf("replayed len = %d, want %d", len(replayed), len(expected))
	}
	for i, want := range expected {
		got := replayed[i]
		wantPayload := string(want.Event.Payload)
		if wantPayload == "" {
			wantPayload = "{}"
		}
		if got.Sequence != want.Sequence {
			t.Fatalf("event %d sequence = %d, want %d", i, got.Sequence, want.Sequence)
		}
		if got.Event.ID != want.Event.ID || got.Event.Type != want.Event.Type || got.Event.ThreadID != want.Event.ThreadID {
			t.Fatalf("event %d identity mismatch: got=%+v want=%+v", i, got.Event, want.Event)
		}
		if !reflect.DeepEqual(got.CommandID, want.CommandID) {
			t.Fatalf("event %d CommandID = %v, want %v", i, got.CommandID, want.CommandID)
		}
		if !reflect.DeepEqual(got.Event.RunID, want.Event.RunID) || !reflect.DeepEqual(got.Event.NodeID, want.Event.NodeID) {
			t.Fatalf("event %d RunID/NodeID mismatch: got=(%v,%v) want=(%v,%v)", i, got.Event.RunID, got.Event.NodeID, want.Event.RunID, want.Event.NodeID)
		}
		if got.Event.Driver != want.Event.Driver || got.Event.ProviderInstanceID != want.Event.ProviderInstanceID {
			t.Fatalf("event %d provider mismatch: got=(%q,%q) want=(%q,%q)", i, got.Event.Driver, got.Event.ProviderInstanceID, want.Event.Driver, want.Event.ProviderInstanceID)
		}
		if string(got.Event.Payload) != wantPayload {
			t.Fatalf("event %d payload = %q, want %q", i, string(got.Event.Payload), wantPayload)
		}
		if !got.Event.OccurredAt.Equal(want.Event.OccurredAt.UTC()) {
			t.Fatalf("event %d OccurredAt = %v, want %v", i, got.Event.OccurredAt, want.Event.OccurredAt.UTC())
		}
	}
}

func TestListShellsFilteredMaintenanceCandidates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pid := domain.NewProjectID()
	completedAt := now.Add(-10 * time.Minute)
	resetAt := now.Add(-time.Minute)
	inWindowUTC := now.Add(time.Minute)
	inWindowOffset := now.Add(90 * time.Second).In(time.FixedZone("UTC+2", 2*3600))
	expiredCache := now.Add(-5 * time.Minute)
	farFutureCache := now.Add(30 * time.Minute)
	archivedAt := now.Add(-time.Hour)

	upsertThread := func(proj domain.ThreadProjection) domain.ThreadID {
		t.Helper()
		proj.Thread.ProjectID = pid
		proj.Thread.CreatedAt = now.Add(-time.Hour)
		proj.UpdatedAt = now
		if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
			t.Fatalf("Upsert %s: %v", proj.Thread.ID, err)
		}
		return proj.Thread.ID
	}

	usageLimitFailedRunID := domain.RunID("run_ul_failed")
	usageLimitFailedID := upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_ul_failed", Title: "usage limit failed"},
		Runs: []domain.Run{{
			ID:          usageLimitFailedRunID,
			Ordinal:     1,
			Status:      domain.RunStatusFailed,
			CompletedAt: &completedAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:      "item_ul_failed",
			RunID:   &usageLimitFailedRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	usageLimitHeldRunID := domain.RunID("run_ul_held_1")
	usageLimitHeldQueuedID := upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_ul_held", Title: "usage limit held queued"},
		Runs: []domain.Run{
			{
				ID:          usageLimitHeldRunID,
				Ordinal:     1,
				Status:      domain.RunStatusFailed,
				CompletedAt: &completedAt,
			},
			{
				ID:        "run_ul_held_2",
				Ordinal:   2,
				Status:    domain.RunStatusQueued,
				QueueHeld: true,
			},
		},
		TurnItems: []domain.TurnItem{{
			ID:      "item_ul_held",
			RunID:   &usageLimitHeldRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	ptUTC := domain.ProviderThreadID("pt_cache_utc")
	cacheInWindowUTCID := upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_cache_utc", Title: "cache in window utc", ActiveProviderThreadID: &ptUTC},
		Runs: []domain.Run{{
			ID:          "run_cache_utc",
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			CompletedAt: &completedAt,
		}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptUTC,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &inWindowUTC,
				UpdatedAt:            completedAt,
			},
		}},
	})

	ptOffset := domain.ProviderThreadID("pt_cache_offset")
	cacheInWindowOffsetID := upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_cache_offset", Title: "cache in window offset", ActiveProviderThreadID: &ptOffset},
		Runs: []domain.Run{{
			ID:          "run_cache_offset",
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			CompletedAt: &completedAt,
		}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptOffset,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &inWindowOffset,
				UpdatedAt:            completedAt,
			},
		}},
	})

	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_unrelated_idle", Title: "unrelated idle"},
		Runs: []domain.Run{{
			ID:          "run_unrelated_idle",
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			CompletedAt: &completedAt,
		}},
	})
	otherFailRunID := domain.RunID("run_other_failure")
	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_other_failure", Title: "other failure"},
		Runs: []domain.Run{{
			ID:          otherFailRunID,
			Ordinal:     1,
			Status:      domain.RunStatusFailed,
			CompletedAt: &completedAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:      "item_other_failure",
			RunID:   &otherFailRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassTransportError},
		}},
	})
	unheldRunID := domain.RunID("run_ul_unheld_1")
	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_ul_unheld_queued", Title: "usage limit unheld queued"},
		Runs: []domain.Run{
			{
				ID:          unheldRunID,
				Ordinal:     1,
				Status:      domain.RunStatusFailed,
				CompletedAt: &completedAt,
			},
			{
				ID:      "run_ul_unheld_2",
				Ordinal: 2,
				Status:  domain.RunStatusQueued,
			},
		},
		TurnItems: []domain.TurnItem{{
			ID:      "item_ul_unheld",
			RunID:   &unheldRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})
	ptExpired := domain.ProviderThreadID("pt_cache_expired")
	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_cache_expired", Title: "cache expired", ActiveProviderThreadID: &ptExpired},
		Runs: []domain.Run{{
			ID:          "run_cache_expired",
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			CompletedAt: &completedAt,
		}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptExpired,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &expiredCache,
				UpdatedAt:            completedAt,
			},
		}},
	})
	ptFuture := domain.ProviderThreadID("pt_cache_future")
	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_cache_future", Title: "cache far future", ActiveProviderThreadID: &ptFuture},
		Runs: []domain.Run{{
			ID:          "run_cache_future",
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			CompletedAt: &completedAt,
		}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptFuture,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &farFutureCache,
				UpdatedAt:            completedAt,
			},
		}},
	})
	archivedRunID := domain.RunID("run_archived_ul")
	upsertThread(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_archived_ul", Title: "archived usage limit", ArchivedAt: &archivedAt},
		Runs: []domain.Run{{
			ID:          archivedRunID,
			Ordinal:     1,
			Status:      domain.RunStatusFailed,
			CompletedAt: &completedAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:      "item_archived_ul",
			RunID:   &archivedRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	after := now.Add(-time.Second)
	before := now.Add(2*time.Minute + time.Second)
	got, err := s.Projections().ListShells(ctx, ThreadListFilter{
		UsageLimitRetryCandidates: true,
		PromptCacheCandidates:     true,
		PromptCacheAfter:          &after,
		PromptCacheBefore:         &before,
	})
	if err != nil {
		t.Fatalf("ListShells filtered: %v", err)
	}

	gotIDs := make(map[domain.ThreadID]bool, len(got))
	for _, shell := range got {
		gotIDs[shell.ID] = true
	}
	wantIDs := map[domain.ThreadID]bool{
		usageLimitFailedID:     true,
		usageLimitHeldQueuedID: true,
		cacheInWindowUTCID:     true,
		cacheInWindowOffsetID:  true,
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("filtered candidate IDs = %v, want %v", gotIDs, wantIDs)
	}
}

type searchDocQuerySpy struct {
	exec    dbExecutor
	queries []string
}

func (s *searchDocQuerySpy) record(query string) {
	if strings.Contains(query, "thread_search_docs") || strings.Contains(query, "thread_search_fts") {
		s.queries = append(s.queries, query)
	}
}

func (s *searchDocQuerySpy) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	s.record(query)
	return s.exec.ExecContext(ctx, query, args...)
}

func (s *searchDocQuerySpy) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	s.record(query)
	return s.exec.QueryContext(ctx, query, args...)
}

func (s *searchDocQuerySpy) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	s.record(query)
	return s.exec.QueryRowContext(ctx, query, args...)
}

func installSearchDocAuditTriggers(t *testing.T, db *sql.DB) func() (ins, upd, del int) {
	t.Helper()
	ctx := t.Context()
	const ddl = `
CREATE TEMP TABLE _search_doc_audit (op TEXT NOT NULL);
CREATE TEMP TRIGGER _search_doc_audit_ai AFTER INSERT ON thread_search_docs BEGIN
	INSERT INTO _search_doc_audit(op) VALUES ('insert');
END;
CREATE TEMP TRIGGER _search_doc_audit_au AFTER UPDATE ON thread_search_docs BEGIN
	INSERT INTO _search_doc_audit(op) VALUES ('update');
END;
CREATE TEMP TRIGGER _search_doc_audit_ad AFTER DELETE ON thread_search_docs BEGIN
	INSERT INTO _search_doc_audit(op) VALUES ('delete');
END;`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		t.Fatalf("install audit triggers: %v", err)
	}
	return func() (ins, upd, del int) {
		rows, err := db.QueryContext(ctx, "SELECT op, COUNT(*) FROM _search_doc_audit GROUP BY op")
		if err != nil {
			t.Fatalf("query audit counts: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var op string
			var count int
			if err := rows.Scan(&op, &count); err != nil {
				t.Fatalf("scan audit count: %v", err)
			}
			switch op {
			case "insert":
				ins = count
			case "update":
				upd = count
			case "delete":
				del = count
			}
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM _search_doc_audit"); err != nil {
			t.Fatalf("clear audit table: %v", err)
		}
		return ins, upd, del
	}
}

func TestProjectionUpsertSearchSyncModes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	runID := domain.NewRunID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProjectID: pid, Title: "SyncModes", CreatedAt: now, UpdatedAt: now},
		Runs:   []domain.Run{{ID: runID, ThreadID: tid, Status: domain.RunStatusRunning, RequestedAt: now}},
		Messages: []domain.ConversationMessage{
			{ID: "m1", ThreadID: tid, Role: domain.MessageRoleUser, Text: "Historical Anchor Alpha", CreatedAt: now},
			{ID: "m2", ThreadID: tid, RunID: &runID, Role: domain.MessageRoleAssistant, Text: "Streaming Draft Beta", Streaming: true, CreatedAt: now},
		},
		UpdatedAt: now,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("initial Upsert: %v", err)
	}

	if got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ThreadID: tid},
		Needle:           "streaming draft",
		Limit:            5,
	}); err != nil || len(got) != 0 {
		t.Fatalf("streaming message should not be indexed on full sync: %+v, err=%v", got, err)
	}

	var m1RowIDBefore int64
	if err := s.DB().QueryRowContext(ctx,
		"SELECT rowid FROM thread_search_docs WHERE thread_id = ? AND item_id = 'm1'", string(tid),
	).Scan(&m1RowIDBefore); err != nil {
		t.Fatalf("query m1 rowid before: %v", err)
	}

	readAudit := installSearchDocAuditTriggers(t, s.DB())
	spy := &searchDocQuerySpy{exec: s.DB()}
	spiedStore := &ProjectionStore{exec: spy}

	proj.Messages[1].Text = "Streaming Draft Beta Plus Delta"
	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 2, SearchSyncPlan{Mode: SearchSyncSkip}); err != nil {
		t.Fatalf("UpsertWithSearchSync skip: %v", err)
	}
	if len(spy.queries) != 0 {
		t.Fatalf("expected 0 search-doc queries on SearchSyncSkip, got %d: %v", len(spy.queries), spy.queries)
	}
	if ins, upd, del := readAudit(); ins != 0 || upd != 0 || del != 0 {
		t.Fatalf("expected 0 search-doc writes on SearchSyncSkip, got ins=%d upd=%d del=%d", ins, upd, del)
	}

	proj.Messages[1].Streaming = false
	proj.Messages[1].Text = "Settled Final Gamma"
	spy.queries = nil
	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 3, SearchSyncPlan{
		Mode:       SearchSyncMessages,
		MessageIDs: []domain.MessageID{"m2"},
	}); err != nil {
		t.Fatalf("UpsertWithSearchSync settled insert: %v", err)
	}
	if len(spy.queries) != 1 {
		t.Fatalf("expected exactly 1 targeted upsert query, got %d: %v", len(spy.queries), spy.queries)
	}
	if ins, upd, del := readAudit(); ins != 1 || upd != 0 || del != 0 {
		t.Fatalf("expected 1 insert on settled message, got ins=%d upd=%d del=%d", ins, upd, del)
	}

	var m1RowIDAfter int64
	if err := s.DB().QueryRowContext(ctx,
		"SELECT rowid FROM thread_search_docs WHERE thread_id = ? AND item_id = 'm1'", string(tid),
	).Scan(&m1RowIDAfter); err != nil {
		t.Fatalf("query m1 rowid after: %v", err)
	}
	if m1RowIDAfter != m1RowIDBefore {
		t.Fatalf("untouched m1 rowid changed from %d to %d", m1RowIDBefore, m1RowIDAfter)
	}

	if got, err := s.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
		ThreadListFilter: ThreadListFilter{ThreadID: tid},
		Needle:           "settled final gamma",
		Limit:            5,
	}); err != nil || len(got) != 1 || got[0].MessageID != "m2" {
		t.Fatalf("settled message not searchable: %+v, err=%v", got, err)
	}

	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 4, SearchSyncPlan{
		Mode:       SearchSyncMessages,
		MessageIDs: []domain.MessageID{"m2"},
	}); err != nil {
		t.Fatalf("UpsertWithSearchSync unchanged settled: %v", err)
	}
	if ins, upd, del := readAudit(); ins != 0 || upd != 0 || del != 0 {
		t.Fatalf("expected 0 trigger fires on unchanged settled upsert, got ins=%d upd=%d del=%d", ins, upd, del)
	}

	proj.Messages[1].Text = ""
	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 5, SearchSyncPlan{
		Mode:       SearchSyncMessages,
		MessageIDs: []domain.MessageID{"m2"},
	}); err != nil {
		t.Fatalf("UpsertWithSearchSync empty text: %v", err)
	}
	if ins, upd, del := readAudit(); ins != 0 || upd != 0 || del != 1 {
		t.Fatalf("expected 1 delete when text became empty, got ins=%d upd=%d del=%d", ins, upd, del)
	}

	proj.Messages[1].Text = "Visible Before Hidden"
	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 6, SearchSyncPlan{
		Mode:       SearchSyncMessages,
		MessageIDs: []domain.MessageID{"m2"},
	}); err != nil {
		t.Fatalf("UpsertWithSearchSync re-populate: %v", err)
	}
	readAudit()

	proj.Runs[0].Status = domain.RunStatusRolledBack
	if err := spiedStore.UpsertWithSearchSync(ctx, proj, 7, SearchSyncPlan{
		Mode:       SearchSyncMessages,
		MessageIDs: []domain.MessageID{"m2"},
	}); err != nil {
		t.Fatalf("UpsertWithSearchSync hidden run: %v", err)
	}
	if ins, upd, del := readAudit(); ins != 0 || upd != 0 || del != 1 {
		t.Fatalf("expected 1 delete when run is hidden, got ins=%d upd=%d del=%d", ins, upd, del)
	}
}

func TestProjectionUpsertSyncPlanGating(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	attInitial := domain.NewAttachmentID()
	attAdded := domain.NewAttachmentID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			ProjectID: pid,
			Title:     "SyncPlanGating",
			RepoWorktrees: []domain.ThreadRepoWorktree{
				{Name: "api", RepoPath: "/repos/api", WorktreePath: "/wt/api-1", Branch: "feat/a", Owned: true},
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		Messages: []domain.ConversationMessage{
			{
				ID:       "m1",
				ThreadID: tid,
				Role:     domain.MessageRoleUser,
				Text:     "Initial prompt",
				Attachments: []domain.ChatAttachment{{
					ID:   attInitial,
					Kind: domain.AttachmentKindFile,
					Name: "initial.txt",
				}},
				CreatedAt: now,
				UpdatedAt: now,
			},
			{
				ID:        "m2",
				ThreadID:  tid,
				Role:      domain.MessageRoleAssistant,
				Text:      "Streaming chunk 1",
				Streaming: true,
				CreatedAt: now,
				UpdatedAt: now,
			},
		},
		UpdatedAt: now,
	}

	if err := s.Projections().UpsertWithSearchSync(ctx, proj, 1, SearchSyncPlan{}); err != nil {
		t.Fatalf("zero-value UpsertWithSearchSync: %v", err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, attInitial); err != nil || !ref {
		t.Fatalf("expected attInitial referenced after zero-value sync, ref=%v err=%v", ref, err)
	}
	var wtPath string
	if err := s.DB().QueryRowContext(ctx,
		"SELECT worktree_path FROM thread_worktrees WHERE thread_id = ? AND repo_path = '/repos/api'", string(tid),
	).Scan(&wtPath); err != nil || wtPath != "/wt/api-1" {
		t.Fatalf("initial thread_worktrees lookup = (%q, %v), want /wt/api-1", wtPath, err)
	}

	proj.Thread.RepoWorktrees[0].WorktreePath = "/wt/api-2"
	proj.Messages[0].Attachments = append(proj.Messages[0].Attachments, domain.ChatAttachment{
		ID:   attAdded,
		Kind: domain.AttachmentKindFile,
		Name: "added.txt",
	})
	if err := s.Projections().UpsertWithSearchSync(ctx, proj, 3, SearchSyncPlan{
		Mode:            SearchSyncSkip,
		SkipAttachments: true,
	}); err != nil {
		t.Fatalf("worktree-only UpsertWithSearchSync: %v", err)
	}
	if err := s.DB().QueryRowContext(ctx,
		"SELECT worktree_path FROM thread_worktrees WHERE thread_id = ? AND repo_path = '/repos/api'", string(tid),
	).Scan(&wtPath); err != nil || wtPath != "/wt/api-2" {
		t.Fatalf("relocated thread_worktrees lookup = (%q, %v), want /wt/api-2", wtPath, err)
	}

	if ref, err := s.Projections().ReferencedByLiveThread(ctx, attAdded); err != nil || ref {
		t.Fatalf("unexpected attachment in worktree-only sync, ref=%v err=%v", ref, err)
	}
	proj.Thread.RepoWorktrees[0].WorktreePath = "/wt/api-3"
	if err := s.Projections().UpsertWithSearchSync(ctx, proj, 4, SearchSyncPlan{
		Mode:          SearchSyncSkip,
		SkipWorktrees: true,
	}); err != nil {
		t.Fatalf("attachment-only UpsertWithSearchSync: %v", err)
	}
	if err := s.DB().QueryRowContext(ctx,
		"SELECT worktree_path FROM thread_worktrees WHERE thread_id = ? AND repo_path = '/repos/api'", string(tid),
	).Scan(&wtPath); err != nil || wtPath != "/wt/api-2" {
		t.Fatalf("worktree after attachment-only sync = (%q, %v), want /wt/api-2", wtPath, err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, attAdded); err != nil || !ref {
		t.Fatalf("expected attAdded referenced after attachment-only sync, ref=%v err=%v", ref, err)
	}
}

func makeBenchmarkProjection(msgCount int) domain.ThreadProjection {
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	payload := strings.Repeat("The quick brown fox jumps over the lazy dog 0123456789. ", 8)
	msgs := make([]domain.ConversationMessage, 0, msgCount)
	for i := range msgCount {
		role := domain.MessageRoleAssistant
		var attachments []domain.ChatAttachment
		if i%2 == 0 {
			role = domain.MessageRoleUser
			attachments = []domain.ChatAttachment{{
				ID:   fmt.Sprintf("atch_00000000-0000-0000-0000-%012d", i),
				Kind: domain.AttachmentKindFile,
				Name: fmt.Sprintf("file-%d.txt", i),
			}}
		}
		msgs = append(msgs, domain.ConversationMessage{
			ID:          domain.MessageID(fmt.Sprintf("msg_%04d", i)),
			ThreadID:    tid,
			Role:        role,
			Text:        fmt.Sprintf("Message %d: %s", i, payload),
			Attachments: attachments,
			CreatedAt:   now.Add(time.Duration(i) * time.Second),
			UpdatedAt:   now.Add(time.Duration(i) * time.Second),
		})
	}
	return domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			ProjectID: pid,
			Title:     "Bench",
			RepoWorktrees: []domain.ThreadRepoWorktree{
				{Name: "api", RepoPath: "/repos/api", WorktreePath: "/worktrees/api", Branch: "feat/bench", Owned: true},
				{Name: "web", RepoPath: "/repos/web", WorktreePath: "/worktrees/web", Branch: "feat/bench", Owned: true},
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		Messages:  msgs,
		UpdatedAt: now,
	}
}

func BenchmarkProjectionUpsertSearchSync(b *testing.B) {
	for _, msgCount := range []int{10, 50, 200} {
		b.Run(fmt.Sprintf("msgs=%d/full_noop", msgCount), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			proj := makeBenchmarkProjection(msgCount)
			if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var seq int64 = 2
			for b.Loop() {
				if err := s.Projections().Upsert(ctx, proj, seq); err != nil {
					b.Fatal(err)
				}
				seq++
			}
		})

		b.Run(fmt.Sprintf("msgs=%d/skip", msgCount), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			proj := makeBenchmarkProjection(msgCount)
			if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var seq int64 = 2
			for b.Loop() {
				if err := s.Projections().UpsertWithSearchSync(ctx, proj, seq, SearchSyncPlan{
					Mode:            SearchSyncSkip,
					SkipWorktrees:   true,
					SkipAttachments: true,
				}); err != nil {
					b.Fatal(err)
				}
				seq++
			}
		})

		b.Run(fmt.Sprintf("msgs=%d/targeted_settled", msgCount), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			proj := makeBenchmarkProjection(msgCount)
			if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
				b.Fatal(err)
			}
			lastIdx := len(proj.Messages) - 1
			targetID := proj.Messages[lastIdx].ID
			plan := SearchSyncPlan{Mode: SearchSyncMessages, MessageIDs: []domain.MessageID{targetID}}
			b.ReportAllocs()
			b.ResetTimer()
			var seq int64 = 2
			for b.Loop() {
				proj.Messages[lastIdx].Text = fmt.Sprintf("Settled revision %d with searchable content", seq)
				if err := s.Projections().UpsertWithSearchSync(ctx, proj, seq, plan); err != nil {
					b.Fatal(err)
				}
				seq++
			}
		})
	}
}

func BenchmarkSyncThreadSearchDocs(b *testing.B) {
	for _, msgCount := range []int{10, 50, 200} {
		b.Run(fmt.Sprintf("msgs=%d/full_noop", msgCount), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "sync-bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			proj := makeBenchmarkProjection(msgCount)
			if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := syncThreadSearchDocs(ctx, s.DB(), proj); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(fmt.Sprintf("msgs=%d/targeted_settled", msgCount), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "sync-bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			proj := makeBenchmarkProjection(msgCount)
			if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
				b.Fatal(err)
			}
			lastIdx := len(proj.Messages) - 1
			targetIDs := []domain.MessageID{proj.Messages[lastIdx].ID}
			b.ReportAllocs()
			b.ResetTimer()
			var rev int64 = 1
			for b.Loop() {
				proj.Messages[lastIdx].Text = fmt.Sprintf("Settled revision %d with searchable content", rev)
				if err := syncThreadSearchDocMessages(ctx, s.DB(), proj, targetIDs); err != nil {
					b.Fatal(err)
				}
				rev++
			}
		})
	}
}

func TestWorkflowListStepsByRunsAndQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	ws := s.Workflows()
	now := time.Now().UTC()

	emptySteps, err := ws.ListStepsByRuns(ctx, nil)
	if err != nil {
		t.Fatalf("ListStepsByRuns(nil): %v", err)
	}
	if len(emptySteps) != 0 {
		t.Fatalf("ListStepsByRuns(nil) len = %d, want 0", len(emptySteps))
	}

	projA := domain.NewProjectID()
	projB := domain.NewProjectID()
	runA1 := domain.WorkflowRunID("run-a1")
	runA2 := domain.WorkflowRunID("run-a2")
	runB1 := domain.WorkflowRunID("run-b1")

	for _, run := range []domain.WorkflowRun{
		{ID: runA1, ProjectID: projA, WorkflowName: "wf", Status: domain.WorkflowRunCompleted, StartedAt: now, UpdatedAt: now},
		{ID: runA2, ProjectID: projA, WorkflowName: "wf", Status: domain.WorkflowRunCompleted, StartedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
		{ID: runB1, ProjectID: projB, WorkflowName: "wf", Status: domain.WorkflowRunCompleted, StartedAt: now.Add(2 * time.Second), UpdatedAt: now.Add(2 * time.Second)},
	} {
		if err := ws.UpsertRun(ctx, run); err != nil {
			t.Fatalf("UpsertRun(%s): %v", run.ID, err)
		}
	}

	seedSteps := []domain.WorkflowStep{
		{ID: "step-b", WorkflowRunID: runA1, Ordinal: 1, Name: "second-b", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted, Result: map[string]any{"count": 42}, UpdatedAt: now},
		{ID: "step-a", WorkflowRunID: runA1, Ordinal: 1, Name: "second-a", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted, UpdatedAt: now},
		{ID: "step-0", WorkflowRunID: runA1, Ordinal: 0, Name: "first", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted, UpdatedAt: now},
		{ID: "step-a2", WorkflowRunID: runA2, Ordinal: 0, Name: "only", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted, UpdatedAt: now},
		{ID: "step-b1", WorkflowRunID: runB1, Ordinal: 0, Name: "other-project", Kind: domain.WorkflowStepShell, Status: domain.WorkflowStepCompleted, UpdatedAt: now},
	}
	for _, step := range seedSteps {
		if err := ws.UpsertStep(ctx, step); err != nil {
			t.Fatalf("UpsertStep(%s): %v", step.ID, err)
		}
	}

	got, err := ws.ListStepsByRuns(ctx, []domain.WorkflowRunID{runA2, runA1})
	if err != nil {
		t.Fatalf("ListStepsByRuns: %v", err)
	}
	wantIDs := []domain.WorkflowStepID{"step-0", "step-a", "step-b", "step-a2"}
	if len(got) != len(wantIDs) {
		t.Fatalf("ListStepsByRuns len = %d, want %d", len(got), len(wantIDs))
	}
	for i, wantID := range wantIDs {
		if got[i].ID != wantID {
			t.Fatalf("ListStepsByRuns[%d].ID = %s, want %s", i, got[i].ID, wantID)
		}
	}
	resMap, ok := got[2].Result.(map[string]any)
	if !ok {
		t.Fatalf("step-b Result = %T(%v), want map[string]any", got[2].Result, got[2].Result)
	}
	countVal, ok := resMap["count"].(json.Number)
	if !ok || countVal.String() != "42" {
		t.Fatalf("step-b Result[count] = %T(%v), want json.Number(42)", resMap["count"], resMap["count"])
	}

	const chunkedRuns = workflowStepsBatchSize + 20
	chunkRunIDs := make([]domain.WorkflowRunID, chunkedRuns)
	if err := s.WithTx(ctx, func(tx *Tx) error {
		txWS := tx.Workflows()
		for i := range chunkedRuns {
			id := domain.NewWorkflowRunID()
			chunkRunIDs[i] = id
			if err := txWS.UpsertRun(ctx, domain.WorkflowRun{
				ID:           id,
				ProjectID:    projA,
				WorkflowName: "wf-chunk",
				Status:       domain.WorkflowRunCompleted,
				StartedAt:    now.Add(time.Duration(i) * time.Millisecond),
				UpdatedAt:    now.Add(time.Duration(i) * time.Millisecond),
			}); err != nil {
				return err
			}
			if err := txWS.UpsertStep(ctx, domain.WorkflowStep{
				ID:            domain.NewWorkflowStepID(),
				WorkflowRunID: id,
				Ordinal:       0,
				Name:          "step-0",
				Kind:          domain.WorkflowStepShell,
				Status:        domain.WorkflowStepCompleted,
				UpdatedAt:     now,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed chunked runs: %v", err)
	}
	chunkedSteps, err := ws.ListStepsByRuns(ctx, chunkRunIDs)
	if err != nil {
		t.Fatalf("ListStepsByRuns(%d runs): %v", chunkedRuns, err)
	}
	if len(chunkedSteps) != chunkedRuns {
		t.Fatalf("ListStepsByRuns(%d runs) len = %d, want %d", chunkedRuns, len(chunkedSteps), chunkedRuns)
	}

	planLines, err := queryRows(
		ctx, s.DB(), "explain list steps by runs query",
		func(r rowScanner) (string, error) {
			var id, parent, notused int
			var detail string
			return detail, r.Scan(&id, &parent, &notused, &detail)
		},
		"EXPLAIN QUERY PLAN "+listStepsByRunsQuery(2),
		string(runA1), string(runA2),
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "idx_workflow_steps_run") {
		t.Fatalf("expected query plan to use idx_workflow_steps_run, got:\n%s", planText)
	}
	if strings.Contains(planText, "SCAN ") {
		t.Fatalf("expected query plan to avoid table scans, got:\n%s", planText)
	}
}

func TestProjectionListRecoveryCandidateThreadIDsUsesPartialIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	pid := domain.NewProjectID()

	cleanID := domain.NewThreadID()
	dirtyOlderID := domain.NewThreadID()
	dirtyNewerID := domain.NewThreadID()
	deletedDirtyID := domain.NewThreadID()
	deletedAt := now.Add(time.Minute)

	makeProj := func(tid domain.ThreadID, ts time.Time, runStatus domain.RunStatus, del *time.Time) domain.ThreadProjection {
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          pid,
				Title:              string(tid),
				ProviderInstanceID: "mock",
				Lineage:            domain.ThreadLineage{RootThreadID: tid},
				CreatedAt:          ts,
				UpdatedAt:          ts,
				DeletedAt:          del,
			},
			Runs: []domain.Run{{
				ID:                 domain.NewRunID(),
				ThreadID:           tid,
				Ordinal:            1,
				ProviderInstanceID: "mock",
				Status:             runStatus,
				RequestedAt:        ts,
			}},
			UpdatedAt: ts,
		}
	}

	for _, proj := range []domain.ThreadProjection{
		makeProj(cleanID, now, domain.RunStatusCompleted, nil),
		makeProj(dirtyOlderID, now.Add(time.Second), domain.RunStatusRunning, nil),
		makeProj(dirtyNewerID, now.Add(2*time.Second), domain.RunStatusWaiting, nil),
		makeProj(deletedDirtyID, now.Add(3*time.Second), domain.RunStatusRunning, &deletedAt),
	} {
		if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
			t.Fatalf("Upsert(%s): %v", proj.Thread.ID, err)
		}
	}

	got, err := s.Projections().ListRecoveryCandidateThreadIDs(ctx)
	if err != nil {
		t.Fatalf("ListRecoveryCandidateThreadIDs: %v", err)
	}
	want := []domain.ThreadID{dirtyNewerID, dirtyOlderID}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListRecoveryCandidateThreadIDs = %v, want %v", got, want)
	}

	planLines, err := queryRows(
		ctx, s.DB(), "explain recovery candidate thread ids query",
		func(r rowScanner) (string, error) {
			var id, parent, notused int
			var detail string
			return detail, r.Scan(&id, &parent, &notused, &detail)
		},
		"EXPLAIN QUERY PLAN "+listRecoveryCandidateThreadIDsQuery,
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "idx_projections_needs_recovery") {
		t.Fatalf("expected query plan to use idx_projections_needs_recovery, got:\n%s", planText)
	}
	if strings.Contains(planText, "TEMP B-TREE") {
		t.Fatalf("expected query plan to avoid temporary B-tree, got:\n%s", planText)
	}
	if strings.Contains(planText, "SCAN thread_projections\n") || planText == "SCAN thread_projections" {
		t.Fatalf("expected query plan to avoid full table scan, got:\n%s", planText)
	}
}

func TestOutboxListUnsettledByTypesGroupsByThread(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	tidA := domain.NewThreadID()
	tidB := domain.NewThreadID()
	runA := domain.NewRunID()
	effPendingCheckpoint := domain.NewEffectID()
	effRunningRollback := domain.NewEffectID()
	effPendingUnrelated := domain.NewEffectID()
	effSucceededCheckpoint := domain.NewEffectID()

	if err := s.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{
		{
			ID:        effPendingCheckpoint,
			CommandID: domain.NewCommandID(),
			ThreadID:  tidA,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectCheckpointCapture, RunID: &runA},
		},
		{
			ID:        effRunningRollback,
			CommandID: domain.NewCommandID(),
			ThreadID:  tidB,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectCheckpointRollbackFinish},
		},
		{
			ID:        effPendingUnrelated,
			CommandID: domain.NewCommandID(),
			ThreadID:  tidA,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectThreadTitleGenerate},
		},
		{
			ID:        effSucceededCheckpoint,
			CommandID: domain.NewCommandID(),
			ThreadID:  tidA,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectCheckpointRedo},
		},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	if _, err := s.DB().ExecContext(ctx, "UPDATE outbox_effects SET status = 'running' WHERE effect_id = ?", string(effRunningRollback)); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx, "UPDATE outbox_effects SET status = 'succeeded', completed_at = ? WHERE effect_id = ?", formatTime(now), string(effSucceededCheckpoint)); err != nil {
		t.Fatalf("mark succeeded: %v", err)
	}

	got, err := s.Outbox().ListUnsettledByTypes(ctx, []domain.OutboxEffectType{
		domain.EffectCheckpointCapture,
		domain.EffectCheckpointRollbackFinish,
		domain.EffectCheckpointRedo,
	})
	if err != nil {
		t.Fatalf("ListUnsettledByTypes: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("grouped threads = %d, want 2 (%v)", len(got), got)
	}
	if len(got[tidA]) != 1 || got[tidA][0].ID != effPendingCheckpoint {
		t.Fatalf("thread A effects = %v, want [%s]", got[tidA], effPendingCheckpoint)
	}
	if len(got[tidB]) != 1 || got[tidB][0].ID != effRunningRollback {
		t.Fatalf("thread B effects = %v, want [%s]", got[tidB], effRunningRollback)
	}
}

func TestMigration20BackfillsNeedsRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v19.db")
	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	foundTarget := false
	for _, m := range migrations {
		if m.version == 20 {
			foundTarget = true
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin tx for migration %d (%s): %v", m.version, m.name, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d (%s): %v", m.version, m.name, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d (%s): %v", m.version, m.name, err)
		}
	}
	if !foundTarget {
		_ = rawDB.Close()
		t.Fatal("migration 20 not found")
	}

	pid := domain.NewProjectID()
	cleanID := domain.NewThreadID()
	dirtyRunID := domain.NewThreadID()
	dirtyGoalID := domain.NewThreadID()
	deletedDirtyID := domain.NewThreadID()
	deletedAt := now.Add(time.Minute)

	insertV19Row := func(proj domain.ThreadProjection) {
		shellBytes, err := json.Marshal(domain.BuildThreadShell(proj))
		if err != nil {
			t.Fatalf("marshal shell: %v", err)
		}
		projBytes, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal proj: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at, tool_payloads_pruned_at
) VALUES (?, ?, ?, NULL, NULL, 0, ?, NULL, 1, ?, ?, ?, ?, NULL, ?, NULL)`,
			string(proj.Thread.ID), string(proj.Thread.ProjectID), string(proj.Thread.Lineage.RootThreadID),
			string(domain.BuildThreadShell(proj).Status), string(shellBytes), string(projBytes),
			formatTime(proj.Thread.CreatedAt), formatTime(proj.UpdatedAt), formatNullTime(proj.Thread.DeletedAt),
		); err != nil {
			t.Fatalf("insert v19 row %s: %v", proj.Thread.ID, err)
		}
	}

	insertV19Row(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID: cleanID, ProjectID: pid, Title: "clean", ProviderInstanceID: "mock",
			Lineage: domain.ThreadLineage{RootThreadID: cleanID}, CreatedAt: now, UpdatedAt: now,
		},
		Runs:      []domain.Run{{ID: domain.NewRunID(), ThreadID: cleanID, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now}},
		UpdatedAt: now,
	})
	insertV19Row(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID: dirtyRunID, ProjectID: pid, Title: "dirty-run", ProviderInstanceID: "mock",
			Lineage: domain.ThreadLineage{RootThreadID: dirtyRunID}, CreatedAt: now, UpdatedAt: now.Add(time.Second),
		},
		Runs:      []domain.Run{{ID: domain.NewRunID(), ThreadID: dirtyRunID, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now}},
		UpdatedAt: now.Add(time.Second),
	})
	insertV19Row(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID: dirtyGoalID, ProjectID: pid, Title: "dirty-goal", ProviderInstanceID: "mock",
			Lineage:   domain.ThreadLineage{RootThreadID: dirtyGoalID},
			Goal:      &domain.ThreadGoal{Criteria: "ship", Status: domain.ThreadGoalActive, UpdatedAt: now},
			CreatedAt: now, UpdatedAt: now.Add(2 * time.Second),
		},
		UpdatedAt: now.Add(2 * time.Second),
	})
	insertV19Row(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID: deletedDirtyID, ProjectID: pid, Title: "deleted-dirty", ProviderInstanceID: "mock",
			Lineage: domain.ThreadLineage{RootThreadID: deletedDirtyID}, CreatedAt: now, UpdatedAt: now.Add(3 * time.Second), DeletedAt: &deletedAt,
		},
		Runs:      []domain.Run{{ID: domain.NewRunID(), ThreadID: deletedDirtyID, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now}},
		UpdatedAt: now.Add(3 * time.Second),
	})
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (migrate v19 -> v20): %v", err)
	}
	defer s.Close()

	got, err := s.Projections().ListRecoveryCandidateThreadIDs(ctx)
	if err != nil {
		t.Fatalf("ListRecoveryCandidateThreadIDs: %v", err)
	}
	want := []domain.ThreadID{dirtyGoalID, dirtyRunID}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListRecoveryCandidateThreadIDs after migration = %v, want %v", got, want)
	}

	// Verify idempotency when re-running migration 20 (matching app_test.go schema_migrations replay).
	if _, err := s.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 20"); err != nil {
		t.Fatalf("delete schema_migrations >= 20: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after clearing migration 20: %v", err)
	}
	defer s2.Close()
	got2, err := s2.Projections().ListRecoveryCandidateThreadIDs(ctx)
	if err != nil {
		t.Fatalf("ListRecoveryCandidateThreadIDs after replay: %v", err)
	}
	if !reflect.DeepEqual(got2, want) {
		t.Fatalf("ListRecoveryCandidateThreadIDs after replay = %v, want %v", got2, want)
	}
}

func TestThreadAttachmentsMigrationBackfillSyncAndQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "state.sqlite")
	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	baseNow := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	for _, m := range migrations {
		if m.version >= 20 {
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin tx for migration %d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d: %v", m.version, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(baseNow),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d: %v", m.version, err)
		}
	}

	pid := domain.NewProjectID()
	liveID := domain.NewThreadID()
	deletedID := domain.NewThreadID()

	msgAtt := domain.NewAttachmentID()
	turnItemAtt := domain.NewAttachmentID()
	turnItemAnsAtt := domain.NewAttachmentID()
	handoffAtt := domain.NewAttachmentID()
	reqAtt := domain.NewAttachmentID()
	reqAnsAtt := domain.NewAttachmentID()
	sharedAtt := domain.NewAttachmentID()
	deletedOnlyAtt := domain.NewAttachmentID()
	textOnlyAtt := domain.NewAttachmentID()

	makeAttachment := func(id string) domain.ChatAttachment {
		return domain.ChatAttachment{ID: id, Kind: domain.AttachmentKindFile, Name: "f.txt", Size: 1}
	}

	liveProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 liveID,
			ProjectID:          pid,
			Title:              "Live",
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: liveID},
			CreatedAt:          baseNow,
			UpdatedAt:          baseNow,
		},
		Messages: []domain.ConversationMessage{{
			ID:          domain.NewMessageID(),
			ThreadID:    liveID,
			Role:        domain.MessageRoleUser,
			Text:        "mentioning " + textOnlyAtt + " in text only",
			Attachments: []domain.ChatAttachment{makeAttachment(msgAtt), makeAttachment(sharedAtt)},
			CreatedAt:   baseNow,
			UpdatedAt:   baseNow,
		}},
		TurnItems: []domain.TurnItem{{
			ID:                domain.NewTurnItemID(),
			ThreadID:          liveID,
			Attachments:       []domain.ChatAttachment{makeAttachment(turnItemAtt)},
			AnswerAttachments: map[string][]string{"q1": {turnItemAnsAtt}},
			UpdatedAt:         baseNow,
		}},
		ContextHandoffs: []domain.ContextHandoff{{
			ID:          domain.NewContextHandoffID(),
			ThreadID:    liveID,
			Attachments: []domain.ChatAttachment{makeAttachment(handoffAtt)},
			CreatedAt:   baseNow,
		}},
		RuntimeRequests: []domain.RuntimeRequest{{
			ID:                domain.NewRuntimeRequestID(),
			ThreadID:          liveID,
			Attachments:       []domain.ChatAttachment{makeAttachment(reqAtt)},
			AnswerAttachments: map[string][]string{"q2": {reqAnsAtt}},
			CreatedAt:         baseNow,
		}},
		UpdatedAt: baseNow,
	}

	deletedAt := baseNow.Add(time.Minute)
	deletedProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 deletedID,
			ProjectID:          pid,
			Title:              "Deleted",
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: deletedID},
			CreatedAt:          baseNow,
			UpdatedAt:          deletedAt,
			DeletedAt:          &deletedAt,
		},
		Messages: []domain.ConversationMessage{{
			ID:          domain.NewMessageID(),
			ThreadID:    deletedID,
			Role:        domain.MessageRoleUser,
			Attachments: []domain.ChatAttachment{makeAttachment(deletedOnlyAtt), makeAttachment(sharedAtt)},
			CreatedAt:   baseNow,
			UpdatedAt:   baseNow,
		}},
		UpdatedAt: deletedAt,
	}

	insertV19Projection := func(proj domain.ThreadProjection) {
		t.Helper()
		shellBytes, err := json.Marshal(domain.BuildThreadShell(proj))
		if err != nil {
			t.Fatalf("marshal shell: %v", err)
		}
		projBytes, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal proj: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, workflow_step, status,
	last_sequence, shell_json, projection_json, created_at, updated_at, deleted_at
) VALUES (?, ?, ?, 0, 'idle', 1, ?, ?, ?, ?, ?)`,
			string(proj.Thread.ID), string(proj.Thread.ProjectID), string(proj.Thread.Lineage.RootThreadID),
			string(shellBytes), string(projBytes),
			formatTime(proj.Thread.CreatedAt), formatTime(proj.UpdatedAt), formatNullTime(proj.Thread.DeletedAt),
		); err != nil {
			t.Fatalf("insert v19 projection %s: %v", proj.Thread.ID, err)
		}
	}

	insertV19Projection(liveProj)
	insertV19Projection(deletedProj)
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrating db to v21: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	allExpectedLive := []string{msgAtt, turnItemAtt, turnItemAnsAtt, handoffAtt, reqAtt, reqAnsAtt, sharedAtt}
	for _, id := range allExpectedLive {
		ref, err := s.Projections().ReferencedByLiveThread(ctx, id)
		if err != nil {
			t.Fatalf("ReferencedByLiveThread(%s): %v", id, err)
		}
		if !ref {
			t.Fatalf("expected attachment %s to be referenced after v21 backfill", id)
		}
	}
	for _, id := range []string{deletedOnlyAtt, textOnlyAtt, ""} {
		ref, err := s.Projections().ReferencedByLiveThread(ctx, id)
		if err != nil {
			t.Fatalf("ReferencedByLiveThread(%q): %v", id, err)
		}
		if ref {
			t.Fatalf("expected %q not to be referenced by live thread", id)
		}
	}

	batchIDs := make([]string, 0, attachmentLookupChunkSize+150)
	batchIDs = append(batchIDs, msgAtt, deletedOnlyAtt)
	for range attachmentLookupChunkSize + 100 {
		batchIDs = append(batchIDs, domain.NewAttachmentID())
	}
	batchIDs = append(batchIDs, reqAnsAtt, turnItemAnsAtt, handoffAtt, "")
	gotBatch, err := s.Projections().ReferencedAttachmentIDs(ctx, batchIDs)
	if err != nil {
		t.Fatalf("ReferencedAttachmentIDs: %v", err)
	}
	for _, want := range []string{msgAtt, reqAnsAtt, turnItemAnsAtt, handoffAtt} {
		if _, ok := gotBatch[want]; !ok {
			t.Fatalf("ReferencedAttachmentIDs missing %s", want)
		}
	}
	if _, ok := gotBatch[deletedOnlyAtt]; ok {
		t.Fatalf("ReferencedAttachmentIDs unexpectedly included deleted-only attachment %s", deletedOnlyAtt)
	}

	liveProj.Messages[0].Text = "updated streaming text without attachment changes"
	if err := s.Projections().UpsertWithSearchSync(ctx, liveProj, 2, SearchSyncPlan{Mode: SearchSyncSkip}); err != nil {
		t.Fatalf("UpsertWithSearchSync unchanged attachments: %v", err)
	}
	var totalBefore, totalAfter int
	if err := s.DB().QueryRowContext(ctx, "SELECT total_changes()").Scan(&totalBefore); err != nil {
		t.Fatalf("total_changes before: %v", err)
	}
	if err := syncThreadAttachments(ctx, s.DB(), liveProj); err != nil {
		t.Fatalf("syncThreadAttachments noop: %v", err)
	}
	if err := s.DB().QueryRowContext(ctx, "SELECT total_changes()").Scan(&totalAfter); err != nil {
		t.Fatalf("total_changes after: %v", err)
	}
	if totalAfter != totalBefore {
		t.Fatalf("expected zero SQL writes when attachments unchanged, got %d changes", totalAfter-totalBefore)
	}

	secondID := domain.NewThreadID()
	secondOnlyAtt := domain.NewAttachmentID()
	secondProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 secondID,
			ProjectID:          pid,
			Title:              "Second",
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: secondID},
			CreatedAt:          baseNow,
			UpdatedAt:          baseNow,
		},
		Messages: []domain.ConversationMessage{{
			ID:          domain.NewMessageID(),
			ThreadID:    secondID,
			Role:        domain.MessageRoleUser,
			Attachments: []domain.ChatAttachment{makeAttachment(sharedAtt), makeAttachment(secondOnlyAtt)},
			CreatedAt:   baseNow,
			UpdatedAt:   baseNow,
		}},
		UpdatedAt: baseNow,
	}
	if err := s.Projections().Upsert(ctx, secondProj, 1); err != nil {
		t.Fatalf("Upsert second thread: %v", err)
	}

	editedAtt := domain.NewAttachmentID()
	liveProj.Messages[0].Attachments = []domain.ChatAttachment{makeAttachment(editedAtt), makeAttachment(sharedAtt)}
	if err := s.Projections().Upsert(ctx, liveProj, 3); err != nil {
		t.Fatalf("Upsert edited live thread: %v", err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, msgAtt); err != nil || ref {
		t.Fatalf("expected removed msgAtt unreferenced, ref=%v err=%v", ref, err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, editedAtt); err != nil || !ref {
		t.Fatalf("expected added editedAtt referenced, ref=%v err=%v", ref, err)
	}

	softDelAt := baseNow.Add(2 * time.Minute)
	liveProj.Thread.DeletedAt = &softDelAt
	if err := s.Projections().Upsert(ctx, liveProj, 4); err != nil {
		t.Fatalf("Upsert soft-deleted live thread: %v", err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, editedAtt); err != nil || ref {
		t.Fatalf("expected soft-deleted thread attachment unreferenced, ref=%v err=%v", ref, err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, sharedAtt); err != nil || !ref {
		t.Fatalf("expected sharedAtt still referenced by second thread, ref=%v err=%v", ref, err)
	}

	if err := s.Projections().Delete(ctx, secondID); err != nil {
		t.Fatalf("Delete second thread: %v", err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, sharedAtt); err != nil || ref {
		t.Fatalf("expected sharedAtt unreferenced after hard delete, ref=%v err=%v", ref, err)
	}
	if ref, err := s.Projections().ReferencedByLiveThread(ctx, secondOnlyAtt); err != nil || ref {
		t.Fatalf("expected secondOnlyAtt unreferenced after hard delete, ref=%v err=%v", ref, err)
	}

	explainPlan := func(query string, args ...any) string {
		t.Helper()
		lines, err := queryRows(
			ctx, s.DB(), "explain attachment query",
			func(r rowScanner) (string, error) {
				var id, parent, notused int
				var detail string
				return detail, r.Scan(&id, &parent, &notused, &detail)
			},
			"EXPLAIN QUERY PLAN "+query,
			args...,
		)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN (%s): %v", query, err)
		}
		return strings.Join(lines, "\n")
	}

	singlePlan := explainPlan(referencedByLiveThreadQuery, msgAtt)
	if !strings.Contains(singlePlan, "SEARCH thread_attachments USING COVERING INDEX") ||
		strings.Contains(singlePlan, "thread_projections") ||
		strings.Contains(singlePlan, "SCAN thread_") {
		t.Fatalf("unexpected query plan for ReferencedByLiveThread:\n%s", singlePlan)
	}
	batchPlan := explainPlan(referencedAttachmentIDsQuery(3), msgAtt, editedAtt, sharedAtt)
	if !strings.Contains(batchPlan, "SEARCH thread_attachments USING COVERING INDEX") ||
		strings.Contains(batchPlan, "thread_projections") ||
		strings.Contains(batchPlan, "SCAN ") {
		t.Fatalf("unexpected query plan for ReferencedAttachmentIDs:\n%s", batchPlan)
	}
}

func TestMigrateProjectionMaintenanceCandidates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "xocode.db")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	foundTarget := false
	for _, m := range migrations {
		if m.version >= 23 {
			foundTarget = true
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin migration %d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d (%s): %v", m.version, m.name, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d (%s): %v", m.version, m.name, err)
		}
	}
	if !foundTarget {
		_ = rawDB.Close()
		t.Fatal("migration 23 not found")
	}

	pid := domain.NewProjectID()
	completedAt := now.Add(-10 * time.Minute)
	resetAt := now.Add(-time.Minute)
	inWindowOffset := now.Add(90 * time.Second).In(time.FixedZone("UTC+2", 2*3600))
	expiredCache := now.Add(-5 * time.Minute)

	insertV22Row := func(proj domain.ThreadProjection) domain.ThreadID {
		t.Helper()
		proj.Thread.ProjectID = pid
		proj.Thread.CreatedAt = now.Add(-time.Hour)
		if proj.Thread.Lineage.RootThreadID == "" {
			proj.Thread.Lineage.RootThreadID = proj.Thread.ID
		}
		proj.UpdatedAt = now
		shell := domain.BuildThreadShell(proj)
		shellBytes, err := json.Marshal(shell)
		if err != nil {
			t.Fatalf("marshal shell: %v", err)
		}
		projBytes, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal proj: %v", err)
		}
		wfStep := 0
		if proj.Thread.Lineage.WorkflowStep {
			wfStep = 1
		}
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at,
	tool_payloads_pruned_at, needs_recovery
) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, 1, ?, ?, ?, ?, ?, ?, NULL, 0)`,
			string(proj.Thread.ID), string(proj.Thread.ProjectID), string(proj.Thread.Lineage.RootThreadID),
			nullStringPtr(proj.Thread.Lineage.ParentThreadID), nullStringPtr(proj.Thread.Lineage.RelationshipToParent),
			wfStep, string(shell.Status), string(shellBytes), string(projBytes),
			formatTime(proj.Thread.CreatedAt), formatTime(proj.UpdatedAt),
			formatNullTime(proj.Thread.ArchivedAt), formatNullTime(proj.Thread.DeletedAt),
		); err != nil {
			t.Fatalf("insert v22 row %s: %v", proj.Thread.ID, err)
		}
		return proj.Thread.ID
	}

	ulRunID := domain.RunID("run_mig_ul")
	ulID := insertV22Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_mig_ul", Title: "usage limit"},
		Runs: []domain.Run{{
			ID:          ulRunID,
			Ordinal:     1,
			Status:      domain.RunStatusFailed,
			CompletedAt: &completedAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:      "item_mig_ul",
			RunID:   &ulRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	heldRunID := domain.RunID("run_mig_held_1")
	heldID := insertV22Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_mig_held", Title: "held queued"},
		Runs: []domain.Run{
			{ID: heldRunID, Ordinal: 1, Status: domain.RunStatusFailed, CompletedAt: &completedAt},
			{ID: "run_mig_held_2", Ordinal: 2, Status: domain.RunStatusQueued, QueueHeld: true},
		},
		TurnItems: []domain.TurnItem{{
			ID:      "item_mig_held",
			RunID:   &heldRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	ptOffset := domain.ProviderThreadID("pt_mig_offset")
	offsetID := insertV22Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_mig_offset", Title: "offset cache", ActiveProviderThreadID: &ptOffset},
		Runs:   []domain.Run{{ID: "run_mig_offset", Ordinal: 1, Status: domain.RunStatusCompleted, CompletedAt: &completedAt}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptOffset,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &inWindowOffset,
				UpdatedAt:            completedAt,
			},
		}},
	})

	sideChatRunID := domain.RunID("run_mig_sidechat")
	insertV22Row(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:      "thr_mig_sidechat",
			Title:   "side chat usage limit",
			Lineage: domain.ThreadLineage{SideChat: true},
		},
		Runs: []domain.Run{{ID: sideChatRunID, Ordinal: 1, Status: domain.RunStatusFailed, CompletedAt: &completedAt}},
		TurnItems: []domain.TurnItem{{
			ID:      "item_mig_sidechat",
			RunID:   &sideChatRunID,
			Type:    domain.TurnItemError,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	})

	ptExpired := domain.ProviderThreadID("pt_mig_expired")
	insertV22Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_mig_expired", Title: "expired cache", ActiveProviderThreadID: &ptExpired},
		Runs:   []domain.Run{{ID: "run_mig_expired", Ordinal: 1, Status: domain.RunStatusCompleted, CompletedAt: &completedAt}},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptExpired,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           150_000,
				PromptCacheExpiresAt: &expiredCache,
				UpdatedAt:            completedAt,
			},
		}},
	})

	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (migrate v22 -> v23): %v", err)
	}
	defer s.Close()

	after := now.Add(-time.Second)
	before := now.Add(2*time.Minute + time.Second)
	filter := ThreadListFilter{
		UsageLimitRetryCandidates: true,
		PromptCacheCandidates:     true,
		PromptCacheAfter:          &after,
		PromptCacheBefore:         &before,
	}

	checkCandidates := func(st *Store, label string) {
		t.Helper()
		got, err := st.Projections().ListShells(ctx, filter)
		if err != nil {
			t.Fatalf("ListShells (%s): %v", label, err)
		}
		gotIDs := make(map[domain.ThreadID]bool, len(got))
		for _, shell := range got {
			gotIDs[shell.ID] = true
		}
		wantIDs := map[domain.ThreadID]bool{
			ulID:     true,
			heldID:   true,
			offsetID: true,
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("ListShells (%s) = %v, want %v", label, gotIDs, wantIDs)
		}
	}

	checkCandidates(s, "after v23 migration")

	if _, err := s.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 23"); err != nil {
		t.Fatalf("delete schema_migrations >= 23: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after clearing migration 23: %v", err)
	}
	defer s2.Close()
	checkCandidates(s2, "after v23 replay")
}

func TestMigrateProjectionBusyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v27.db")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		t.Fatalf("dataSourceName: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	foundTarget := false
	for _, m := range migrations {
		if m.version >= 28 {
			foundTarget = true
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			_ = rawDB.Close()
			t.Fatalf("begin migration %d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("apply migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if m.run != nil {
			if err := m.run(ctx, tx); err != nil {
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatalf("run migration %d (%s): %v", m.version, m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, formatTime(now),
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("record migration %d (%s): %v", m.version, m.name, err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatalf("commit migration %d (%s): %v", m.version, m.name, err)
		}
	}
	if !foundTarget {
		_ = rawDB.Close()
		t.Fatal("migration 28 not found")
	}

	pid := domain.NewProjectID()
	archivedAt := now.Add(-5 * time.Minute)
	deletedAt := now.Add(-2 * time.Minute)

	insertV27Row := func(proj domain.ThreadProjection, updatedAt time.Time) domain.ThreadID {
		t.Helper()
		proj.Thread.ProjectID = pid
		proj.Thread.CreatedAt = now.Add(-time.Hour)
		if proj.Thread.Lineage.RootThreadID == "" {
			proj.Thread.Lineage.RootThreadID = proj.Thread.ID
		}
		proj.UpdatedAt = updatedAt
		shell := domain.BuildThreadShell(proj)
		shellBytes, err := json.Marshal(shell)
		if err != nil {
			t.Fatalf("marshal shell: %v", err)
		}
		projBytes, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal proj: %v", err)
		}
		sideChat, usageLimitCandidate, promptCacheExpiresAt, _ := shellMaintenanceColumns(shell)
		if _, err := rawDB.ExecContext(ctx, `
INSERT INTO thread_projections (
	thread_id, project_id, root_thread_id, parent_thread_id,
	relationship_to_parent, workflow_step, status, worktree_path,
	last_sequence, shell_json, projection_json,
	created_at, updated_at, archived_at, deleted_at,
	tool_payloads_pruned_at, needs_recovery,
	side_chat, usage_limit_retry_candidate, prompt_cache_expires_at
) VALUES (?, ?, ?, NULL, NULL, 0, ?, NULL, 1, ?, ?, ?, ?, ?, ?, NULL, 0, ?, ?, ?)`,
			string(proj.Thread.ID), string(proj.Thread.ProjectID), string(proj.Thread.Lineage.RootThreadID),
			string(shell.Status), string(shellBytes), string(projBytes),
			formatTime(proj.Thread.CreatedAt), formatTime(proj.UpdatedAt),
			formatNullTime(proj.Thread.ArchivedAt), formatNullTime(proj.Thread.DeletedAt),
			sideChat, usageLimitCandidate, promptCacheExpiresAt,
		); err != nil {
			t.Fatalf("insert v27 row %s: %v", proj.Thread.ID, err)
		}
		return proj.Thread.ID
	}

	insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_idle", Title: "idle"},
		Runs:   []domain.Run{{ID: "run_v27_idle", Ordinal: 1, Status: domain.RunStatusCompleted}},
	}, now.Add(1*time.Second))

	insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_held_only", Title: "held only"},
		Runs:   []domain.Run{{ID: "run_v27_held", Ordinal: 1, Status: domain.RunStatusQueued, QueueHeld: true}},
	}, now.Add(2*time.Second))

	activeID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_active", Title: "active"},
		Runs:   []domain.Run{{ID: "run_v27_active", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(3*time.Second))

	queuedID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_queued", Title: "queued"},
		Runs: []domain.Run{
			{ID: "run_v27_q1", Ordinal: 1, Status: domain.RunStatusQueued, QueueHeld: true},
			{ID: "run_v27_q2", Ordinal: 2, Status: domain.RunStatusQueued, QueueHeld: false},
		},
	}, now.Add(4*time.Second))

	taskID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_task", Title: "running task"},
		Subagents: []domain.Subagent{{
			ID:     "sub_v27_task",
			Origin: domain.SubagentOriginAppOwned,
			Status: domain.SubagentStatusRunning,
		}},
	}, now.Add(5*time.Second))

	nativeID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_native", Title: "running native"},
		Subagents: []domain.Subagent{{
			ID:     "sub_v27_native",
			Origin: domain.SubagentOriginProviderNative,
			Status: domain.SubagentStatusRunning,
		}},
	}, now.Add(6*time.Second))

	archivedBusyID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_archived_busy", Title: "archived busy", ArchivedAt: &archivedAt},
		Runs:   []domain.Run{{ID: "run_v27_archived", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(7*time.Second))

	deletedBusyID := insertV27Row(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_v27_deleted_busy", Title: "deleted busy", DeletedAt: &deletedAt},
		Runs:   []domain.Run{{ID: "run_v27_deleted", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(8*time.Second))

	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	if _, err := OpenCurrent(ctx, dbPath); !errors.Is(err, ErrSchemaOutdated) {
		t.Fatalf("OpenCurrent on v27 db = %v, want ErrSchemaOutdated", err)
	}

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (migrate v27 -> v28): %v", err)
	}
	defer s.Close()

	wantLive := []domain.ThreadID{archivedBusyID, nativeID, taskID, queuedID, activeID}
	wantWithDeleted := []domain.ThreadID{deletedBusyID, archivedBusyID, nativeID, taskID, queuedID, activeID}

	checkBusy := func(st *Store, label string) {
		t.Helper()
		live, err := st.Projections().ListShells(ctx, ThreadListFilter{
			IncludeArchived:  true,
			IncludeSubagents: true,
			Busy:             true,
		})
		if err != nil {
			t.Fatalf("ListShells live (%s): %v", label, err)
		}
		gotLive := make([]domain.ThreadID, len(live))
		for i, sh := range live {
			gotLive[i] = sh.ID
		}
		if !reflect.DeepEqual(gotLive, wantLive) {
			t.Fatalf("ListShells live (%s) = %v, want %v", label, gotLive, wantLive)
		}

		all, err := st.Projections().ListShells(ctx, ThreadListFilter{
			IncludeArchived:  true,
			IncludeDeleted:   true,
			IncludeSubagents: true,
			Busy:             true,
		})
		if err != nil {
			t.Fatalf("ListShells with deleted (%s): %v", label, err)
		}
		gotAll := make([]domain.ThreadID, len(all))
		for i, sh := range all {
			gotAll[i] = sh.ID
		}
		if !reflect.DeepEqual(gotAll, wantWithDeleted) {
			t.Fatalf("ListShells with deleted (%s) = %v, want %v", label, gotAll, wantWithDeleted)
		}
	}

	checkBusy(s, "after v28 migration")

	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	sCurrent, err := OpenCurrent(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenCurrent after v28 migration: %v", err)
	}
	checkBusy(sCurrent, "via OpenCurrent")

	if _, err := sCurrent.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 28"); err != nil {
		_ = sCurrent.Close()
		t.Fatalf("delete schema_migrations >= 28: %v", err)
	}
	if err := sCurrent.Close(); err != nil {
		t.Fatalf("close sCurrent: %v", err)
	}

	sReplay, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after clearing migration 28: %v", err)
	}
	defer sReplay.Close()
	checkBusy(sReplay, "after v28 replay")
}

func TestListShellsBusyAndQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pid := domain.NewProjectID()
	archivedAt := now.Add(-10 * time.Minute)
	deletedAt := now.Add(-5 * time.Minute)
	relSubagent := domain.ThreadRelationshipSubagent

	upsert := func(proj domain.ThreadProjection, updatedAt time.Time) domain.ThreadID {
		t.Helper()
		proj.Thread.ProjectID = pid
		proj.Thread.ProviderInstanceID = "mock"
		proj.Thread.CreatedAt = now.Add(-time.Hour)
		if proj.Thread.Lineage.RootThreadID == "" {
			proj.Thread.Lineage.RootThreadID = proj.Thread.ID
		}
		proj.UpdatedAt = updatedAt
		if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
			t.Fatalf("Upsert(%s): %v", proj.Thread.ID, err)
		}
		return proj.Thread.ID
	}

	idleID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_idle", Title: "idle"},
		Runs:   []domain.Run{{ID: "run_idle", Ordinal: 1, Status: domain.RunStatusCompleted}},
	}, now.Add(1*time.Second))

	heldOnlyID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_held_only", Title: "held only"},
		Runs:   []domain.Run{{ID: "run_held", Ordinal: 1, Status: domain.RunStatusQueued, QueueHeld: true}},
	}, now.Add(2*time.Second))

	activeProj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_active", Title: "active"},
		Runs:   []domain.Run{{ID: "run_active", Ordinal: 1, Status: domain.RunStatusRunning}},
	}
	activeID := upsert(activeProj, now.Add(3*time.Second))

	queuedID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_queued", Title: "queued"},
		Runs: []domain.Run{
			{ID: "run_q1", Ordinal: 1, Status: domain.RunStatusQueued, QueueHeld: true},
			{ID: "run_q2", Ordinal: 2, Status: domain.RunStatusQueued, QueueHeld: false},
		},
	}, now.Add(4*time.Second))

	taskID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_task", Title: "task"},
		Subagents: []domain.Subagent{{
			ID:     "sub_task",
			Origin: domain.SubagentOriginAppOwned,
			Status: domain.SubagentStatusRunning,
		}},
	}, now.Add(5*time.Second))

	nativeID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_native", Title: "native"},
		Subagents: []domain.Subagent{{
			ID:     "sub_native",
			Origin: domain.SubagentOriginProviderNative,
			Status: domain.SubagentStatusRunning,
		}},
	}, now.Add(6*time.Second))

	subagentBusyID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:    "thr_subagent_busy",
			Title: "subagent busy",
			Lineage: domain.ThreadLineage{
				RootThreadID:         activeID,
				ParentThreadID:       &activeID,
				RelationshipToParent: &relSubagent,
			},
		},
		Runs: []domain.Run{{ID: "run_sub", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(7*time.Second))

	archivedBusyID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_archived_busy", Title: "archived busy", ArchivedAt: &archivedAt},
		Runs:   []domain.Run{{ID: "run_arch", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(8*time.Second))

	deletedBusyID := upsert(domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_deleted_busy", Title: "deleted busy", DeletedAt: &deletedAt},
		Runs:   []domain.Run{{ID: "run_del", Ordinal: 1, Status: domain.RunStatusRunning}},
	}, now.Add(9*time.Second))

	listIDs := func(filter ThreadListFilter) []domain.ThreadID {
		t.Helper()
		shells, err := s.Projections().ListShells(ctx, filter)
		if err != nil {
			t.Fatalf("ListShells(%+v): %v", filter, err)
		}
		ids := make([]domain.ThreadID, len(shells))
		for i, sh := range shells {
			ids[i] = sh.ID
		}
		return ids
	}

	if got, want := listIDs(ThreadListFilter{IncludeArchived: true, IncludeSubagents: true, Busy: true}),
		[]domain.ThreadID{archivedBusyID, subagentBusyID, nativeID, taskID, queuedID, activeID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("drain busy filter = %v, want %v", got, want)
	}

	if got, want := listIDs(ThreadListFilter{Busy: true, IncludeSubagents: true, Limit: 1}),
		[]domain.ThreadID{subagentBusyID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("keep-awake busy filter = %v, want %v", got, want)
	}

	if got, want := listIDs(ThreadListFilter{Busy: true}),
		[]domain.ThreadID{nativeID, taskID, queuedID, activeID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("default busy filter = %v, want %v", got, want)
	}

	if got, want := listIDs(ThreadListFilter{IncludeArchived: true, IncludeDeleted: true, IncludeSubagents: true, Busy: true}),
		[]domain.ThreadID{deletedBusyID, archivedBusyID, subagentBusyID, nativeID, taskID, queuedID, activeID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("include-deleted busy filter = %v, want %v", got, want)
	}

	if got, want := listIDs(ThreadListFilter{ThreadID: activeID, Busy: true}), []domain.ThreadID{activeID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("busy + ThreadID(active) = %v, want %v", got, want)
	}
	if got := listIDs(ThreadListFilter{ThreadID: idleID, Busy: true}); len(got) != 0 {
		t.Fatalf("busy + ThreadID(idle) = %v, want empty", got)
	}
	if got := listIDs(ThreadListFilter{ThreadID: heldOnlyID, Busy: true}); len(got) != 0 {
		t.Fatalf("busy + ThreadID(heldOnly) = %v, want empty", got)
	}

	activeProj.Runs[0].Status = domain.RunStatusCompleted
	upsert(activeProj, now.Add(10*time.Second))
	if got := listIDs(ThreadListFilter{ThreadID: activeID, Busy: true}); len(got) != 0 {
		t.Fatalf("busy after transition to idle = %v, want empty", got)
	}

	for _, tc := range []struct {
		name   string
		filter ThreadListFilter
	}{
		{
			name:   "drain_pending_work",
			filter: ThreadListFilter{IncludeArchived: true, IncludeSubagents: true, Busy: true},
		},
		{
			name:   "sync_keep_awake",
			filter: ThreadListFilter{Busy: true, IncludeSubagents: true, Limit: 1},
		},
	} {
		query, args := tc.filter.selectThreads("shell_json")
		planLines, err := queryRows(
			ctx, s.DB(), "explain busy shells query "+tc.name,
			func(r rowScanner) (string, error) {
				var id, parent, notused int
				var detail string
				return detail, r.Scan(&id, &parent, &notused, &detail)
			},
			"EXPLAIN QUERY PLAN "+query,
			args...,
		)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN (%s): %v", tc.name, err)
		}
		planText := strings.Join(planLines, "\n")
		if !strings.Contains(planText, "USING INDEX idx_projections_busy") {
			t.Fatalf("%s: expected query plan to use idx_projections_busy, got:\n%s", tc.name, planText)
		}
		if strings.Contains(planText, "SCAN thread_projections\n") || planText == "SCAN thread_projections" {
			t.Fatalf("%s: expected query plan to avoid full table scan, got:\n%s", tc.name, planText)
		}
		if strings.Contains(planText, "TEMP B-TREE") {
			t.Fatalf("%s: expected query plan to avoid temporary B-tree, got:\n%s", tc.name, planText)
		}
	}
}

func makeTraceTestProjection(
	projectID domain.ProjectID,
	threadID domain.ThreadID,
	updatedAt time.Time,
	runRequestedAt time.Time,
	msgPayload string,
	toolOutput string,
) domain.ThreadProjection {
	runID := domain.NewRunID()
	attemptID := domain.NewRunAttemptID()
	startAt := runRequestedAt.Add(25 * time.Millisecond)
	doneAt := runRequestedAt.Add(150 * time.Millisecond)
	toolStart := runRequestedAt.Add(40 * time.Millisecond)
	toolDone := runRequestedAt.Add(120 * time.Millisecond)
	return domain.ThreadProjection{
		UpdatedAt: updatedAt,
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projectID,
			Title:              "trace-" + string(threadID),
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			CreatedAt:          runRequestedAt,
			UpdatedAt:          updatedAt,
		},
		Runs: []domain.Run{{
			ID:                 runID,
			ThreadID:           threadID,
			Ordinal:            1,
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			Status:             domain.RunStatusCompleted,
			ExecutedModel:      "mock-model-v2",
			RequestedAt:        runRequestedAt,
			StartedAt:          &startAt,
			CompletedAt:        &doneAt,
		}},
		Attempts: []domain.RunAttempt{{
			ID:     attemptID,
			RunID:  runID,
			Status: domain.RunAttemptStatusCompleted,
		}},
		ProviderTurns: []domain.ProviderTurn{{
			ID:           domain.NewProviderTurnID(),
			RunAttemptID: &attemptID,
			Status:       domain.ProviderTurnCompleted,
			TokenUsage: &domain.TokenUsage{
				InputTokens:  300,
				OutputTokens: 120,
				UpdatedAt:    doneAt,
			},
		}},
		Messages: []domain.ConversationMessage{{
			ID:        domain.NewMessageID(),
			ThreadID:  threadID,
			RunID:     &runID,
			Role:      domain.MessageRoleAssistant,
			Text:      msgPayload,
			CreatedAt: doneAt,
			UpdatedAt: doneAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:          domain.NewTurnItemID(),
			ThreadID:    threadID,
			RunID:       &runID,
			Type:        domain.TurnItemCommandExecution,
			Status:      domain.TurnItemStatusCompleted,
			ToolName:    "bash",
			Output:      toolOutput,
			StartedAt:   &toolStart,
			CompletedAt: &toolDone,
			UpdatedAt:   toolDone,
		}},
	}
}

func TestProjectionStoreTraceQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	projA := domain.NewProjectID()
	projB := domain.NewProjectID()
	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	thrAOld := domain.NewThreadID()
	thrANew := domain.NewThreadID()
	thrBNew := domain.NewThreadID()
	thrDel := domain.NewThreadID()

	pAOld := makeTraceTestProjection(projA, thrAOld, anchor.Add(-4*time.Hour), anchor.Add(-4*time.Hour), "old-msg", "old-out")
	pANew := makeTraceTestProjection(projA, thrANew, anchor.Add(-30*time.Minute), anchor.Add(-30*time.Minute), "new-msg", "new-out")
	pBNew := makeTraceTestProjection(projB, thrBNew, anchor.Add(-15*time.Minute), anchor.Add(-15*time.Minute), "b-msg", "b-out")
	pDel := makeTraceTestProjection(projA, thrDel, anchor.Add(-5*time.Minute), anchor.Add(-5*time.Minute), "del-msg", "del-out")
	delAt := anchor.Add(-1 * time.Minute)
	pDel.Thread.DeletedAt = &delAt

	for i, p := range []domain.ThreadProjection{pAOld, pANew, pBNew, pDel} {
		if err := s.Projections().Upsert(ctx, p, int64(i+1)); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
	}

	since := anchor.Add(-1 * time.Hour)
	all, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{})
	if err != nil {
		t.Fatalf("ListTraceProjections unfiltered: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("unfiltered count = %d, want 3", len(all))
	}

	byProj, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{ProjectID: projA})
	if err != nil {
		t.Fatalf("ListTraceProjections project: %v", err)
	}
	if len(byProj) != 2 || byProj[0].Thread.ID != thrANew || byProj[1].Thread.ID != thrAOld {
		t.Fatalf("project-filtered threads = %+v, want [%s, %s]", byProj, thrANew, thrAOld)
	}

	sinceNonUTC := since.In(time.FixedZone("EST", -5*3600))
	bySince, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{Since: &sinceNonUTC})
	if err != nil {
		t.Fatalf("ListTraceProjections since: %v", err)
	}
	if len(bySince) != 2 || bySince[0].Thread.ID != thrBNew || bySince[1].Thread.ID != thrANew {
		t.Fatalf("since-filtered threads = %+v, want [%s, %s]", bySince, thrBNew, thrANew)
	}

	byBoth, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{ProjectID: projA, Since: &sinceNonUTC})
	if err != nil {
		t.Fatalf("ListTraceProjections project+since: %v", err)
	}
	if len(byBoth) != 1 || byBoth[0].Thread.ID != thrANew {
		t.Fatalf("project+since threads = %+v, want [%s]", byBoth, thrANew)
	}
	got := byBoth[0]
	if got.Thread.ProjectID != projA || len(got.Runs) != 1 || len(got.Attempts) != 1 || len(got.ProviderTurns) != 1 || len(got.TurnItems) != 1 {
		t.Fatalf("decoded slim projection missing trace fields: %+v", got)
	}
	if got.ProviderTurns[0].TokenUsage == nil || got.ProviderTurns[0].TokenUsage.InputTokens != 300 || got.ProviderTurns[0].TokenUsage.OutputTokens != 120 {
		t.Fatalf("unexpected token usage: %+v", got.ProviderTurns[0].TokenUsage)
	}
	if got.Runs[0].ExecutedModel != "mock-model-v2" || got.Runs[0].ModelSelection.Model != "mock-model" {
		t.Fatalf("unexpected run model fields: %+v", got.Runs[0])
	}

	single, found, err := s.Projections().GetTraceProjection(ctx, thrANew)
	if err != nil || !found || single.Thread.ID != thrANew {
		t.Fatalf("GetTraceProjection(%s) = (%+v, %v, %v)", thrANew, single, found, err)
	}
	if _, found, err := s.Projections().GetTraceProjection(ctx, domain.NewThreadID()); err != nil || found {
		t.Fatalf("GetTraceProjection(missing) = (found=%v, err=%v), want (false, nil)", found, err)
	}
}

func BenchmarkTraceSummaryStore(b *testing.B) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	const (
		numProjects = 5
		numThreads  = 200
	)
	projectIDs := make([]domain.ProjectID, numProjects)
	for i := range numProjects {
		projectIDs[i] = domain.ProjectID(fmt.Sprintf("proj_store_bench_%d", i))
	}
	msgPayload := strings.Repeat("conversation message content ", 512)
	toolOutput := strings.Repeat("command execution output line\n", 1024)
	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	for i := range numThreads {
		pid := projectIDs[i%numProjects]
		tid := domain.ThreadID(fmt.Sprintf("thr_store_bench_%03d", i))
		ts := anchor.Add(-time.Duration(numThreads-1-i) * time.Hour)
		proj := makeTraceTestProjection(pid, tid, ts, ts, msgPayload, toolOutput)
		if err := s.Projections().UpsertWithSearchSync(ctx, proj, int64(i+1), SearchSyncPlan{Mode: SearchSyncSkip}); err != nil {
			b.Fatalf("upsert %d: %v", i, err)
		}
	}

	recentSince := anchor.Add(-19 * time.Hour)
	targetProject := projectIDs[0]

	b.Run("ListAllProjections_Baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			all, err := s.Projections().ListAllProjections(ctx)
			if err != nil {
				b.Fatalf("ListAllProjections: %v", err)
			}
			if len(all) != numThreads {
				b.Fatalf("len = %d, want %d", len(all), numThreads)
			}
		}
	})

	b.Run("ListTraceProjections_ProjectFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rows, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{ProjectID: targetProject})
			if err != nil {
				b.Fatalf("ListTraceProjections: %v", err)
			}
			if len(rows) != numThreads/numProjects {
				b.Fatalf("len = %d, want %d", len(rows), numThreads/numProjects)
			}
		}
	})

	b.Run("ListTraceProjections_SinceFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rows, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{Since: &recentSince})
			if err != nil {
				b.Fatalf("ListTraceProjections: %v", err)
			}
			if len(rows) != 20 {
				b.Fatalf("len = %d, want 20", len(rows))
			}
		}
	})

	b.Run("ListTraceProjections_ProjectAndSinceFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rows, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{ProjectID: targetProject, Since: &recentSince})
			if err != nil {
				b.Fatalf("ListTraceProjections: %v", err)
			}
			if len(rows) != 4 {
				b.Fatalf("len = %d, want 4", len(rows))
			}
		}
	})

	b.Run("ListTraceProjections_Unfiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rows, err := s.Projections().ListTraceProjections(ctx, TraceProjectionFilter{})
			if err != nil {
				b.Fatalf("ListTraceProjections: %v", err)
			}
			if len(rows) != numThreads {
				b.Fatalf("len = %d, want %d", len(rows), numThreads)
			}
		}
	})
}

func TestSearchDocsIndexesAllBlockTypesCapsPayloadAndBackfills(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := t.TempDir() + "/xocode.db"
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	runID := domain.NewRunID()

	hugeTail := strings.Repeat("A", maxSearchDocBlockBytes+2048) + "BEYOND_CAP_TOKEN"
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			ProjectID: pid,
			Title:     "Full Block FTS5",
			CreatedAt: now,
			UpdatedAt: now,
		},
		Runs: []domain.Run{
			{ID: runID, ThreadID: tid, Status: domain.RunStatusCompleted, RequestedAt: now, StartedAt: &now},
		},
		Messages: []domain.ConversationMessage{
			{ID: "msg_user", ThreadID: tid, RunID: &runID, Role: domain.MessageRoleUser, Text: "Please inspect the logs", CreatedAt: now},
			{ID: "msg_streaming", ThreadID: tid, RunID: &runID, Role: domain.MessageRoleAssistant, Text: "PARTIAL_STREAM_SECRET", Streaming: true, CreatedAt: now},
		},
		TurnItems: []domain.TurnItem{
			{ID: "item_tool", Type: domain.TurnItemDynamicTool, ThreadID: tid, RunID: &runID, Ordinal: 1, Status: domain.TurnItemStatusCompleted, ToolName: "fetch_metrics", Output: "tool_unique_token_91", UpdatedAt: now},
			{ID: "item_explored", Type: domain.TurnItemFileSearch, ThreadID: tid, RunID: &runID, Ordinal: 2, Status: domain.TurnItemStatusCompleted, ToolName: "Grep", Pattern: "find_me_pattern", FileResults: []domain.FileSearchResult{{FileName: "pkg/a.go", Line: 12, Preview: "explored_preview_token_92"}}, UpdatedAt: now},
			{ID: "item_shell", Type: domain.TurnItemCommandExecution, ThreadID: tid, RunID: &runID, Ordinal: 3, Status: domain.TurnItemStatusCompleted, Command: "go test ./...", Output: "shell_output_token_93\n" + hugeTail, UpdatedAt: now},
			{ID: "item_plan", Type: domain.TurnItemProposedPlan, ThreadID: tid, RunID: &runID, Ordinal: 4, Status: domain.TurnItemStatusCompleted, Title: "Migration Plan", Markdown: "plan_markdown_token_94", UpdatedAt: now},
			{ID: "item_todos", Type: domain.TurnItemTodoList, ThreadID: tid, RunID: &runID, Ordinal: 5, Status: domain.TurnItemStatusCompleted, Steps: []domain.PlanStep{{Text: "todos_step_token_95", Status: "pending"}}, UpdatedAt: now},
			{ID: "item_subagent", Type: domain.TurnItemSubagent, ThreadID: tid, RunID: &runID, Ordinal: 6, Status: domain.TurnItemStatusCompleted, Title: "Investigator", Prompt: "Check DB", Result: "subagent_result_token_96", UpdatedAt: now},
			{ID: "item_running_shell", Type: domain.TurnItemCommandExecution, ThreadID: tid, RunID: &runID, Ordinal: 7, Status: domain.TurnItemStatusRunning, Command: "tail -f", Output: "RUNNING_UNFINALIZED_TOKEN", UpdatedAt: now},
		},
		UpdatedAt: now,
	}
	if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	assertFound := func(storeRef *Store, needle, wantID, wantSource string) {
		t.Helper()
		rows, err := storeRef.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
			ThreadListFilter: ThreadListFilter{ThreadID: tid},
			Needle:           strings.ToLower(needle),
			Limit:            10,
		})
		if err != nil {
			t.Fatalf("SearchMessages(%q): %v", needle, err)
		}
		if len(rows) != 1 || string(rows[0].MessageID) != wantID || rows[0].Source != wantSource {
			t.Fatalf("SearchMessages(%q) = %+v, want item=%s source=%s", needle, rows, wantID, wantSource)
		}
	}
	assertAbsent := func(storeRef *Store, needle string) {
		t.Helper()
		rows, err := storeRef.ThreadSearch().SearchMessages(ctx, MessageSearchFilter{
			ThreadListFilter: ThreadListFilter{ThreadID: tid},
			Needle:           strings.ToLower(needle),
			Limit:            10,
		})
		if err != nil {
			t.Fatalf("SearchMessages(%q): %v", needle, err)
		}
		if len(rows) != 0 {
			t.Fatalf("expected %q to be absent from FTS5 index, got %+v", needle, rows)
		}
	}

	assertFound(s, "tool_unique_token_91", "item_tool", "tool")
	assertFound(s, "explored_preview_token_92", "item_explored", "explored")
	assertFound(s, "shell_output_token_93", "item_shell", "shell")
	assertFound(s, "plan_markdown_token_94", "item_plan", "plan")
	assertFound(s, "todos_step_token_95", "item_todos", "todos")
	assertFound(s, "subagent_result_token_96", "item_subagent", "subagent")
	assertAbsent(s, "partial_stream_secret")
	assertAbsent(s, "running_unfinalized_token")
	assertAbsent(s, "beyond_cap_token")

	var shellDocBytes int
	if err := s.DB().QueryRowContext(ctx,
		"SELECT LENGTH(CAST(text AS BLOB)) FROM thread_search_docs WHERE thread_id = ? AND item_id = 'item_shell'",
		string(tid),
	).Scan(&shellDocBytes); err != nil {
		t.Fatalf("query shell doc bytes: %v", err)
	}
	if shellDocBytes > maxSearchDocBlockBytes {
		t.Fatalf("shell doc byte length = %d, exceeds cap %d", shellDocBytes, maxSearchDocBlockBytes)
	}

	// Simulate a pre-v25 database: clear thread_search_docs and roll back schema_migrations to v24,
	// then reopen to verify forward migration v25 backfills all block types without losing data.
	if _, err := s.DB().ExecContext(ctx, "DELETE FROM thread_search_docs"); err != nil {
		t.Fatalf("clear thread_search_docs: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx, "DELETE FROM schema_migrations WHERE version >= 25"); err != nil {
		t.Fatalf("delete schema_migrations >= 25: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen after simulated v24: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	assertFound(reopened, "tool_unique_token_91", "item_tool", "tool")
	assertFound(reopened, "explored_preview_token_92", "item_explored", "explored")
	assertFound(reopened, "shell_output_token_93", "item_shell", "shell")
	assertFound(reopened, "plan_markdown_token_94", "item_plan", "plan")
	assertFound(reopened, "todos_step_token_95", "item_todos", "todos")
	assertFound(reopened, "subagent_result_token_96", "item_subagent", "subagent")
}

func TestProjectionStoreGetMany(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	empty, err := s.Projections().GetMany(ctx, nil)
	if err != nil {
		t.Fatalf("GetMany(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("GetMany(nil) len = %d, want 0", len(empty))
	}

	blankOnly, err := s.Projections().GetMany(ctx, []domain.ThreadID{"", ""})
	if err != nil {
		t.Fatalf("GetMany(blank): %v", err)
	}
	if len(blankOnly) != 0 {
		t.Fatalf("GetMany(blank) len = %d, want 0", len(blankOnly))
	}

	now := time.Now().UTC().Truncate(time.Second)
	pid := domain.NewProjectID()
	makeProj := func(id domain.ThreadID, title string) domain.ThreadProjection {
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 id,
				ProjectID:          pid,
				Title:              title,
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
				RuntimeMode:        domain.RuntimeModeApprovalRequired,
				InteractionMode:    domain.InteractionModeDefault,
				Lineage:            domain.ThreadLineage{RootThreadID: id},
				CreatedAt:          now,
				UpdatedAt:          now,
			},
			UpdatedAt: now,
		}
	}

	storedIDs := make([]domain.ThreadID, 0, 5)
	for i := range 5 {
		id := domain.NewThreadID()
		storedIDs = append(storedIDs, id)
		if err := s.Projections().Upsert(ctx, makeProj(id, fmt.Sprintf("Thread %d", i)), int64(i+1)); err != nil {
			t.Fatalf("Upsert %d: %v", i, err)
		}
	}

	missingID := domain.NewThreadID()
	input := []domain.ThreadID{storedIDs[2], missingID, storedIDs[0], "", storedIDs[2]}
	origInput := append([]domain.ThreadID(nil), input...)

	got, err := s.Projections().GetMany(ctx, input)
	if err != nil {
		t.Fatalf("GetMany: %v", err)
	}
	if !reflect.DeepEqual(input, origInput) {
		t.Fatalf("GetMany mutated input slice: got %v, want %v", input, origInput)
	}
	if len(got) != 2 {
		t.Fatalf("GetMany len = %d, want 2", len(got))
	}
	if got[storedIDs[0]].Thread.Title != "Thread 0" || got[storedIDs[2]].Thread.Title != "Thread 2" {
		t.Fatalf("unexpected projections returned: %+v", got)
	}
	if _, ok := got[missingID]; ok {
		t.Fatalf("GetMany unexpectedly returned missing id %s", missingID)
	}

	largeIDs := make([]domain.ThreadID, 0, projectionLookupChunkSize+150)
	largeIDs = append(largeIDs, storedIDs[0], storedIDs[1])
	for range projectionLookupChunkSize + 100 {
		largeIDs = append(largeIDs, domain.NewThreadID())
	}
	largeIDs = append(largeIDs, storedIDs[3], storedIDs[4], "")

	gotLarge, err := s.Projections().GetMany(ctx, largeIDs)
	if err != nil {
		t.Fatalf("GetMany large: %v", err)
	}
	if len(gotLarge) != 4 {
		t.Fatalf("GetMany large len = %d, want 4", len(gotLarge))
	}
	for _, idx := range []int{0, 1, 3, 4} {
		proj, ok := gotLarge[storedIDs[idx]]
		if !ok {
			t.Fatalf("GetMany large missing %s", storedIDs[idx])
		}
		wantTitle := fmt.Sprintf("Thread %d", idx)
		if proj.Thread.Title != wantTitle {
			t.Fatalf("GetMany large[%s].Title = %q, want %q", storedIDs[idx], proj.Thread.Title, wantTitle)
		}
	}

	planLines, err := queryRows(
		ctx, s.DB(), "explain projection get many",
		func(r rowScanner) (string, error) {
			var id, parent, notused int
			var detail string
			return detail, r.Scan(&id, &parent, &notused, &detail)
		},
		"EXPLAIN QUERY PLAN "+projectionsByThreadIDsQuery(3),
		string(storedIDs[0]), string(storedIDs[1]), string(storedIDs[2]),
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "SEARCH thread_projections USING INDEX sqlite_autoindex_thread_projections_1") ||
		strings.Contains(plan, "SCAN ") {
		t.Fatalf("unexpected query plan for GetMany:\n%s", plan)
	}
}

func BenchmarkListShellsBusy(b *testing.B) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	const (
		idleCount = 10_000
		busyCount = 5
	)
	pid := domain.ProjectID("proj_busy_bench")
	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	err = s.WithTx(ctx, func(tx *Tx) error {
		ps := tx.Projections()
		for i := range idleCount {
			tid := domain.ThreadID(fmt.Sprintf("thr_idle_%05d", i))
			ts := anchor.Add(-time.Duration(idleCount-i) * time.Second)
			proj := domain.ThreadProjection{
				Thread: domain.AppThread{
					ID:                 tid,
					ProjectID:          pid,
					Title:              "idle",
					ProviderInstanceID: "mock",
					Lineage:            domain.ThreadLineage{RootThreadID: tid},
					CreatedAt:          ts,
					UpdatedAt:          ts,
				},
				Runs: []domain.Run{{
					ID:          domain.RunID(fmt.Sprintf("run_idle_%05d", i)),
					ThreadID:    tid,
					Ordinal:     1,
					Status:      domain.RunStatusCompleted,
					RequestedAt: ts,
				}},
				UpdatedAt: ts,
			}
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, SearchSyncPlan{
				Mode:            SearchSyncSkip,
				SkipWorktrees:   true,
				SkipAttachments: true,
			}); err != nil {
				return err
			}
		}
		for i := range busyCount {
			tid := domain.ThreadID(fmt.Sprintf("thr_busy_%02d", i))
			ts := anchor.Add(time.Duration(i+1) * time.Second)
			proj := domain.ThreadProjection{
				Thread: domain.AppThread{
					ID:                 tid,
					ProjectID:          pid,
					Title:              "busy",
					ProviderInstanceID: "mock",
					Lineage:            domain.ThreadLineage{RootThreadID: tid},
					CreatedAt:          ts,
					UpdatedAt:          ts,
				},
				Runs: []domain.Run{{
					ID:          domain.RunID(fmt.Sprintf("run_busy_%02d", i)),
					ThreadID:    tid,
					Ordinal:     1,
					Status:      domain.RunStatusRunning,
					RequestedAt: ts,
				}},
				UpdatedAt: ts,
			}
			if err := ps.UpsertWithSearchSync(ctx, proj, 1, SearchSyncPlan{
				Mode:            SearchSyncSkip,
				SkipWorktrees:   true,
				SkipAttachments: true,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatalf("seed projections: %v", err)
	}

	b.Run("DrainPendingWork", func(b *testing.B) {
		filter := ThreadListFilter{IncludeArchived: true, IncludeSubagents: true, Busy: true}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			shells, err := s.Projections().ListShells(ctx, filter)
			if err != nil {
				b.Fatalf("ListShells: %v", err)
			}
			if len(shells) != busyCount {
				b.Fatalf("len = %d, want %d", len(shells), busyCount)
			}
		}
	})

	b.Run("SyncKeepAwake", func(b *testing.B) {
		filter := ThreadListFilter{Busy: true, IncludeSubagents: true, Limit: 1}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			shells, err := s.Projections().ListShells(ctx, filter)
			if err != nil {
				b.Fatalf("ListShells: %v", err)
			}
			if len(shells) != 1 {
				b.Fatalf("len = %d, want 1", len(shells))
			}
		}
	})
}
