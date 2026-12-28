package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/store"
)

func TestNewDatabaseInitializesIncrementalAutoVacuum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fresh.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	stats, err := st.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	if stats.AutoVacuum != store.AutoVacuumIncremental {
		t.Fatalf("AutoVacuum = %d (%s), want %d (incremental)", stats.AutoVacuum, stats.AutoVacuum, store.AutoVacuumIncremental)
	}
	if stats.PageCount <= 0 || stats.PageSize <= 0 {
		t.Fatalf("expected positive pageCount and pageSize, got %+v", stats)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer func() { _ = raw.Close() }()

	var av int
	if err := raw.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&av); err != nil {
		t.Fatalf("PRAGMA auto_vacuum: %v", err)
	}
	if av != int(store.AutoVacuumIncremental) {
		t.Fatalf("persisted PRAGMA auto_vacuum = %d, want 2", av)
	}
	var journalMode string
	if err := raw.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("persisted PRAGMA journal_mode = %q, want wal", journalMode)
	}
}

func TestLegacyNoneDatabasePreservesAutoVacuumModeUntilOfflineCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	createLegacyNoneDB(t, ctx, dbPath)

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open legacy: %v", err)
	}
	stats, err := st.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	if stats.AutoVacuum != store.AutoVacuumNone {
		t.Fatalf("legacy AutoVacuum = %d (%s), want 0 (none)", stats.AutoVacuum, stats.AutoVacuum)
	}
	reclaimRes, err := st.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
		BatchPages: 16,
		MaxBatches: 4,
	})
	if err != nil {
		t.Fatalf("ReclaimIncremental on legacy DB: %v", err)
	}
	if reclaimRes.BatchesRun != 0 || reclaimRes.PagesReclaimed != 0 {
		t.Fatalf("expected no incremental vacuum on legacy DB, got %+v", reclaimRes)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	compactRes, err := store.CompactOffline(ctx, dbPath, store.CompactOptions{})
	if err != nil {
		t.Fatalf("CompactOffline: %v", err)
	}
	if compactRes.AutoVacuumBefore != "none" || compactRes.AutoVacuumAfter != "incremental" {
		t.Fatalf("unexpected auto_vacuum transition: %+v", compactRes)
	}
	if compactRes.PagesReclaimed <= 0 {
		t.Fatalf("expected PagesReclaimed > 0, got %+v", compactRes)
	}

	reopened, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen compacted DB: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	after, err := reopened.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats after compaction: %v", err)
	}
	if after.AutoVacuum != store.AutoVacuumIncremental {
		t.Fatalf("after compaction AutoVacuum = %s, want incremental", after.AutoVacuum)
	}
	if after.FreelistCount != 0 {
		t.Fatalf("after compaction FreelistCount = %d, want 0", after.FreelistCount)
	}
}

func TestReclaimIncrementalBatchingAndRestIntervals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "incremental.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	populateAndDeleteScratchTable(t, ctx, st.DB(), 600)

	before, err := st.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats before: %v", err)
	}
	if before.FreelistCount < 30 {
		t.Fatalf("expected at least 30 freelist pages before reclaim, got %+v", before)
	}

	var sleepCalls int
	res, err := st.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
		BatchPages:   10,
		MaxBatches:   2,
		RestInterval: 5 * time.Millisecond,
		SkipWALCheck: true,
		Sleep: func(_ context.Context, _ time.Duration) error {
			sleepCalls++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ReclaimIncremental bounded: %v", err)
	}
	if res.BatchesRun != 2 {
		t.Fatalf("BatchesRun = %d, want 2", res.BatchesRun)
	}
	if sleepCalls != 1 {
		t.Fatalf("sleepCalls = %d, want 1 rest between 2 batches", sleepCalls)
	}
	if res.PagesReclaimed <= 0 || res.PagesReclaimed > 20 {
		t.Fatalf("PagesReclaimed = %d, want in (0, 20]", res.PagesReclaimed)
	}
	if res.FreelistPages <= 0 {
		t.Fatalf("expected remaining freelist pages after bounded pass, got %+v", res)
	}

	drainRes, err := st.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
		BatchPages:   512,
		MaxBatches:   8,
		SkipWALCheck: true,
	})
	if err != nil {
		t.Fatalf("ReclaimIncremental drain: %v", err)
	}
	if drainRes.FreelistPages != 0 || drainRes.FreelistBytes != 0 {
		t.Fatalf("expected all freelist pages reclaimed, got %+v", drainRes)
	}
}

func TestReclaimIncrementalDefersWhenWALExceedsLimitAndReaderBlocksCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "wal-guard.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	populateAndDeleteScratchTable(t, ctx, st.DB(), 300)

	// Hold an active read snapshot on a separate connection so WAL truncation cannot shrink the WAL.
	readerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = readerDB.Close() }()
	readTx, err := readerDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	defer func() { _ = readTx.Rollback() }()
	var n int
	if err := readTx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&n); err != nil {
		t.Fatalf("read snapshot query: %v", err)
	}

	// Write more data after the reader snapshot started so the WAL grows past a small threshold.
	populateAndDeleteScratchTable(t, ctx, st.DB(), 200)

	walSize, err := st.WALSizeBytes()
	if err != nil {
		t.Fatalf("WALSizeBytes: %v", err)
	}
	if walSize <= 1024 {
		t.Fatalf("expected WAL size > 1024 bytes, got %d", walSize)
	}

	res, err := st.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
		BatchPages:      32,
		MaxBatches:      4,
		MaxWALSizeBytes: 1024,
	})
	if err != nil {
		t.Fatalf("ReclaimIncremental: %v", err)
	}
	if !res.DeferredByWAL {
		t.Fatalf("expected DeferredByWAL=true when WAL (%d) exceeds limit and reader blocks truncation, got %+v", walSize, res)
	}
	if res.BatchesRun != 0 || res.PagesReclaimed != 0 {
		t.Fatalf("expected 0 batches run when deferred by WAL, got %+v", res)
	}
}

func TestCompactOfflineRejectsLockedDatabaseFast(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "locked.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	holderTx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder tx: %v", err)
	}
	defer func() { _ = holderTx.Rollback() }()
	if _, err := holderTx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS lock_probe (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("lock probe write: %v", err)
	}

	start := time.Now()
	_, err = store.CompactOffline(ctx, dbPath, store.CompactOptions{})
	elapsed := time.Since(start)
	if !errors.Is(err, store.ErrDatabaseLocked) {
		t.Fatalf("expected ErrDatabaseLocked, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected fast rejection on locked DB, took %v", elapsed)
	}
}

func TestCompactOfflineRejectsLowDiskSpace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lowspace.db")
	tempDir := t.TempDir()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	dbDir := filepath.Dir(dbPath)

	t.Run("database volume low on separate filesystems", func(t *testing.T) {
		t.Parallel()
		_, err := store.CompactOffline(ctx, dbPath, store.CompactOptions{
			TempDir:           tempDir,
			SafetyMarginBytes: 1024 * 1024,
			VolumeSpaceProbe: func(dir string) (store.VolumeSpace, error) {
				if dir == dbDir {
					return store.VolumeSpace{DeviceID: "dev-db", AvailableBytes: 512}, nil
				}
				return store.VolumeSpace{DeviceID: "dev-tmp", AvailableBytes: 1 << 30}, nil
			},
		})
		if !errors.Is(err, store.ErrInsufficientDiskSpace) || !strings.Contains(err.Error(), "database volume") {
			t.Fatalf("expected database volume ErrInsufficientDiskSpace, got %v", err)
		}
	})

	t.Run("temp volume low on separate filesystems", func(t *testing.T) {
		t.Parallel()
		_, err := store.CompactOffline(ctx, dbPath, store.CompactOptions{
			TempDir:           tempDir,
			SafetyMarginBytes: 1024 * 1024,
			VolumeSpaceProbe: func(dir string) (store.VolumeSpace, error) {
				if dir == dbDir {
					return store.VolumeSpace{DeviceID: "dev-db", AvailableBytes: 1 << 30}, nil
				}
				return store.VolumeSpace{DeviceID: "dev-tmp", AvailableBytes: 512}, nil
			},
		})
		if !errors.Is(err, store.ErrInsufficientDiskSpace) || !strings.Contains(err.Error(), "temp volume") {
			t.Fatalf("expected temp volume ErrInsufficientDiskSpace, got %v", err)
		}
	})

	t.Run("shared volume low", func(t *testing.T) {
		t.Parallel()
		_, err := store.CompactOffline(ctx, dbPath, store.CompactOptions{
			TempDir:           tempDir,
			SafetyMarginBytes: 1024 * 1024,
			VolumeSpaceProbe: func(_ string) (store.VolumeSpace, error) {
				return store.VolumeSpace{DeviceID: "dev-shared", AvailableBytes: 1024}, nil
			},
		})
		if !errors.Is(err, store.ErrInsufficientDiskSpace) {
			t.Fatalf("expected shared volume ErrInsufficientDiskSpace, got %v", err)
		}
	})
}

func createLegacyNoneDB(t *testing.T, ctx context.Context, dbPath string) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, "PRAGMA auto_vacuum = NONE; PRAGMA journal_mode = WAL;"); err != nil {
		t.Fatalf("init legacy pragmas: %v", err)
	}
	populateAndDeleteScratchTable(t, ctx, raw, 250)
}

func populateAndDeleteScratchTable(t *testing.T, ctx context.Context, db *sql.DB, rows int) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS scratch_bloat (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT NOT NULL)"); err != nil {
		t.Fatalf("create scratch_bloat: %v", err)
	}
	payload := strings.Repeat("a", 2048)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin scratch insert: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO scratch_bloat (body) VALUES (?)")
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare scratch insert: %v", err)
	}
	for range rows {
		if _, err := stmt.ExecContext(ctx, payload); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert scratch row: %v", err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit scratch insert: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM scratch_bloat"); err != nil {
		t.Fatalf("delete scratch_bloat: %v", err)
	}
}
