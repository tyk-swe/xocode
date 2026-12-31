package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	DefaultIncrementalVacuumBatchPages  = 128
	DefaultIncrementalVacuumMaxBatches  = 16
	DefaultIncrementalVacuumRest        = 25 * time.Millisecond
	DefaultIncrementalVacuumMaxWALBytes = 32 * 1024 * 1024
	DefaultCompactSafetyMarginBytes     = 16 * 1024 * 1024
)

var (
	ErrDatabaseLocked        = errors.New("store: database is locked by another process")
	ErrInsufficientDiskSpace = errors.New("store: insufficient free disk space for compaction")
)

type AutoVacuumMode int

const (
	AutoVacuumNone        AutoVacuumMode = 0
	AutoVacuumFull        AutoVacuumMode = 1
	AutoVacuumIncremental AutoVacuumMode = 2
)

func (m AutoVacuumMode) String() string {
	switch m {
	case AutoVacuumNone:
		return "none"
	case AutoVacuumFull:
		return "full"
	case AutoVacuumIncremental:
		return "incremental"
	default:
		return fmt.Sprintf("unknown(%d)", int(m))
	}
}

type StorageStats struct {
	AutoVacuum    AutoVacuumMode `json:"autoVacuum"`
	PageCount     int64          `json:"pageCount"`
	FreelistCount int64          `json:"freelistCount"`
	PageSize      int64          `json:"pageSize"`
	FreelistBytes int64          `json:"freelistBytes"`
	WALSizeBytes  int64          `json:"walSizeBytes"`
}

type IncrementalVacuumOptions struct {
	BatchPages      int
	MaxBatches      int
	RestInterval    time.Duration
	MaxWALSizeBytes int64
	SkipWALCheck    bool
	Sleep           func(context.Context, time.Duration) error
}

type IncrementalVacuumResult struct {
	AutoVacuum     AutoVacuumMode `json:"autoVacuum"`
	PagesReclaimed int64          `json:"pagesReclaimed"`
	BytesReclaimed int64          `json:"bytesReclaimed"`
	BatchesRun     int            `json:"batchesRun"`
	FreelistPages  int64          `json:"freelistPages"`
	FreelistBytes  int64          `json:"freelistBytes"`
	WALSizeBytes   int64          `json:"walSizeBytes"`
	DeferredByWAL  bool           `json:"deferredByWal"`
}

type VolumeSpace struct {
	DeviceID       string
	AvailableBytes uint64
}

func volumeBytes(blocks uint64, fragmentSize, blockSize int64) uint64 {
	if fragmentSize > 0 {
		return blocks * uint64(fragmentSize)
	}
	return blocks * uint64(blockSize)
}

type CompactOptions struct {
	TempDir           string
	SafetyMarginBytes int64
	VolumeSpaceProbe  func(dir string) (VolumeSpace, error)
}

type CompactResult struct {
	DBPath              string `json:"dbPath"`
	AutoVacuumBefore    string `json:"autoVacuumBefore"`
	AutoVacuumAfter     string `json:"autoVacuumAfter"`
	DBSizeBeforeBytes   int64  `json:"dbSizeBeforeBytes"`
	DBSizeAfterBytes    int64  `json:"dbSizeAfterBytes"`
	FreelistBeforeBytes int64  `json:"freelistBeforeBytes"`
	FreelistAfterBytes  int64  `json:"freelistAfterBytes"`
	WALSizeBeforeBytes  int64  `json:"walSizeBeforeBytes"`
	WALSizeAfterBytes   int64  `json:"walSizeAfterBytes"`
	PagesReclaimed      int64  `json:"pagesReclaimed"`
	BytesSaved          int64  `json:"bytesSaved"`
}

func (s *Store) AutoVacuum(ctx context.Context) (AutoVacuumMode, error) {
	v, err := queryPragmaInt64(ctx, s.db, "auto_vacuum")
	if err != nil {
		return AutoVacuumNone, err
	}
	return AutoVacuumMode(v), nil
}

func (s *Store) PageCount(ctx context.Context) (int64, error) {
	return queryPragmaInt64(ctx, s.db, "page_count")
}

func (s *Store) FreelistCount(ctx context.Context) (int64, error) {
	return queryPragmaInt64(ctx, s.db, "freelist_count")
}

func (s *Store) PageSize(ctx context.Context) (int64, error) {
	return queryPragmaInt64(ctx, s.db, "page_size")
}

func (s *Store) WALSizeBytes() (int64, error) {
	return walFileSizeBytes(s.path)
}

func (s *Store) StorageStats(ctx context.Context) (StorageStats, error) {
	return readStorageStats(ctx, s.db, s.path)
}

func (s *Store) IncrementalVacuum(ctx context.Context, pages int) error {
	if pages <= 0 {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages)); err != nil {
		return fmt.Errorf("store: incremental_vacuum(%d): %w", pages, err)
	}
	return nil
}

func (s *Store) CheckpointWAL(ctx context.Context, mode string) (busy int, logFrames int, checkpointed int, err error) {
	switch mode {
	case "PASSIVE", "FULL", "RESTART", "TRUNCATE":
	default:
		return 0, 0, 0, fmt.Errorf("store: unsupported wal checkpoint mode %q", mode)
	}
	if err := s.db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA wal_checkpoint(%s)", mode)).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return 0, 0, 0, fmt.Errorf("store: wal_checkpoint(%s): %w", mode, err)
	}
	return busy, logFrames, checkpointed, nil
}

func (s *Store) ReclaimIncremental(ctx context.Context, opts IncrementalVacuumOptions) (IncrementalVacuumResult, error) {
	stats, err := s.StorageStats(ctx)
	if err != nil {
		return IncrementalVacuumResult{}, err
	}
	res := IncrementalVacuumResult{
		AutoVacuum:    stats.AutoVacuum,
		FreelistPages: stats.FreelistCount,
		FreelistBytes: stats.FreelistBytes,
		WALSizeBytes:  stats.WALSizeBytes,
	}
	if stats.AutoVacuum != AutoVacuumIncremental || stats.FreelistCount <= 0 {
		return res, nil
	}

	batchPages := opts.BatchPages
	if batchPages <= 0 {
		batchPages = DefaultIncrementalVacuumBatchPages
	}
	maxBatches := opts.MaxBatches
	if maxBatches <= 0 {
		maxBatches = DefaultIncrementalVacuumMaxBatches
	}
	rest := opts.RestInterval
	if rest < 0 {
		rest = 0
	}
	maxWAL := opts.MaxWALSizeBytes
	if !opts.SkipWALCheck && maxWAL <= 0 {
		maxWAL = DefaultIncrementalVacuumMaxWALBytes
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}

	freelist := stats.FreelistCount
	for batchIdx := 0; batchIdx < maxBatches && freelist > 0; batchIdx++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if maxWAL > 0 {
			walSize, err := s.WALSizeBytes()
			if err != nil {
				return res, err
			}
			if walSize > maxWAL {
				if err := s.tryShrinkWALNonBlocking(ctx); err != nil {
					return res, err
				}
				walSize, err = s.WALSizeBytes()
				if err != nil {
					return res, err
				}
				if walSize > maxWAL {
					res.DeferredByWAL = true
					break
				}
			}
		}

		toReclaim := int(min(int64(batchPages), freelist))
		if err := s.IncrementalVacuum(ctx, toReclaim); err != nil {
			return res, err
		}
		res.BatchesRun++

		afterFreelist, err := s.FreelistCount(ctx)
		if err != nil {
			return res, err
		}
		reclaimed := max(int64(0), freelist-afterFreelist)
		res.PagesReclaimed += reclaimed
		freelist = afterFreelist
		if freelist == 0 || reclaimed == 0 {
			break
		}
		if batchIdx+1 < maxBatches && rest > 0 {
			if err := sleepFn(ctx, rest); err != nil {
				return res, err
			}
		}
	}

	finalStats, err := s.StorageStats(ctx)
	if err != nil {
		return res, err
	}
	res.AutoVacuum = finalStats.AutoVacuum
	res.FreelistPages = finalStats.FreelistCount
	res.FreelistBytes = finalStats.FreelistBytes
	res.WALSizeBytes = finalStats.WALSizeBytes
	res.BytesReclaimed = res.PagesReclaimed * finalStats.PageSize
	return res, nil
}

func (s *Store) tryShrinkWALNonBlocking(ctx context.Context) error {
	busy, _, _, err := s.CheckpointWAL(ctx, "PASSIVE")
	if err != nil {
		return err
	}
	if busy != 0 {
		return nil
	}
	if err := s.TruncateWAL(ctx); err != nil && !errors.Is(err, ErrWALInUse) {
		return err
	}
	return nil
}

func ResolveSQLiteTempDir() string {
	for _, key := range []string{"SQLITE_TMPDIR", "TMPDIR"} {
		if dir := strings.TrimSpace(os.Getenv(key)); dir != "" {
			return dir
		}
	}
	return os.TempDir()
}

func CompactOffline(ctx context.Context, dbPath string, opts CompactOptions) (CompactResult, error) {
	if dbPath == "" || dbPath == ":memory:" {
		return CompactResult{}, fmt.Errorf("store: offline compaction requires a file-backed database path")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return CompactResult{}, fmt.Errorf("store: resolve db path %s: %w", dbPath, err)
	}
	dbInfo, err := os.Stat(absPath)
	if err != nil {
		return CompactResult{}, fmt.Errorf("store: stat %s: %w", absPath, err)
	}
	walBefore, err := walFileSizeBytes(absPath)
	if err != nil {
		return CompactResult{}, err
	}

	if err := verifyCompactDiskSpace(absPath, dbInfo.Size(), walBefore, opts); err != nil {
		return CompactResult{}, err
	}

	dsn, err := offlineCompactDSN(absPath)
	if err != nil {
		return CompactResult{}, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return CompactResult{}, fmt.Errorf("store: open sqlite for compaction %s: %w", absPath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(ctx)
	if err != nil {
		return CompactResult{}, fmt.Errorf("store: connect sqlite for compaction %s: %w", absPath, err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA locking_mode = NORMAL")
		_ = conn.Close()
	}()

	if err := acquireExclusiveSQLiteLock(ctx, conn); err != nil {
		return CompactResult{}, err
	}

	beforeStats, err := readStorageStats(ctx, conn, absPath)
	if err != nil {
		return CompactResult{}, err
	}

	if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
		return CompactResult{}, fmt.Errorf("store: set auto_vacuum=INCREMENTAL: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		if isSQLiteBusyOrLocked(err) {
			return CompactResult{}, fmt.Errorf("%w: %v", ErrDatabaseLocked, err)
		}
		return CompactResult{}, fmt.Errorf("store: vacuum %s: %w", absPath, err)
	}

	var busy, logFrames, checkpointed int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return CompactResult{}, fmt.Errorf("store: post-vacuum wal_checkpoint: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA locking_mode = NORMAL"); err != nil {
		return CompactResult{}, fmt.Errorf("store: release exclusive lock: %w", err)
	}

	afterStats, err := readStorageStats(ctx, conn, absPath)
	if err != nil {
		return CompactResult{}, err
	}

	for _, path := range []string{absPath, absPath + "-wal", absPath + "-shm"} {
		if err := KeepPrivate(path); err != nil {
			return CompactResult{}, err
		}
	}

	afterInfo, err := os.Stat(absPath)
	if err != nil {
		return CompactResult{}, fmt.Errorf("store: stat compacted %s: %w", absPath, err)
	}

	pagesReclaimed := max(int64(0), beforeStats.FreelistCount-afterStats.FreelistCount)
	if beforeStats.PageCount > afterStats.PageCount {
		pagesReclaimed = max(pagesReclaimed, beforeStats.PageCount-afterStats.PageCount)
	}
	bytesSaved := max(int64(0), (dbInfo.Size()+walBefore)-(afterInfo.Size()+afterStats.WALSizeBytes))

	return CompactResult{
		DBPath:              absPath,
		AutoVacuumBefore:    beforeStats.AutoVacuum.String(),
		AutoVacuumAfter:     afterStats.AutoVacuum.String(),
		DBSizeBeforeBytes:   dbInfo.Size(),
		DBSizeAfterBytes:    afterInfo.Size(),
		FreelistBeforeBytes: beforeStats.FreelistBytes,
		FreelistAfterBytes:  afterStats.FreelistBytes,
		WALSizeBeforeBytes:  walBefore,
		WALSizeAfterBytes:   afterStats.WALSizeBytes,
		PagesReclaimed:      pagesReclaimed,
		BytesSaved:          bytesSaved,
	}, nil
}

func offlineCompactDSN(absPath string) (string, error) {
	query := url.Values{
		"_busy_timeout": {"0"},
		"_foreign_keys": {"1"},
	}.Encode()
	uri := url.URL{
		Scheme:   "file",
		Path:     "/" + strings.TrimPrefix(filepath.ToSlash(absPath), "/"),
		RawQuery: query,
	}
	return uri.String(), nil
}

func acquireExclusiveSQLiteLock(ctx context.Context, conn *sql.Conn) error {
	// locking_mode = EXCLUSIVE does not take the file lock until the first transaction begins.
	if _, err := conn.ExecContext(ctx, "PRAGMA locking_mode = EXCLUSIVE"); err != nil {
		if isSQLiteBusyOrLocked(err) {
			return fmt.Errorf("%w: %v", ErrDatabaseLocked, err)
		}
		return fmt.Errorf("store: set locking_mode=EXCLUSIVE: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		if isSQLiteBusyOrLocked(err) {
			return fmt.Errorf("%w: %v", ErrDatabaseLocked, err)
		}
		return fmt.Errorf("store: begin exclusive: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return fmt.Errorf("store: commit exclusive probe: %w", err)
	}
	var busy, logFrames, checkpointed int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		if isSQLiteBusyOrLocked(err) {
			return fmt.Errorf("%w: %v", ErrDatabaseLocked, err)
		}
		return fmt.Errorf("store: pre-vacuum wal_checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("%w: another connection still holds the write-ahead log", ErrDatabaseLocked)
	}
	return nil
}

func verifyCompactDiskSpace(absDBPath string, dbSizeBytes, walSizeBytes int64, opts CompactOptions) error {
	probe := opts.VolumeSpaceProbe
	if probe == nil {
		probe = probeVolumeSpace
	}
	dbDir := filepath.Dir(absDBPath)
	tempDir := strings.TrimSpace(opts.TempDir)
	if tempDir == "" {
		tempDir = ResolveSQLiteTempDir()
	}

	dbVol, err := probe(dbDir)
	if err != nil {
		return fmt.Errorf("store: check database volume free space (%s): %w", dbDir, err)
	}
	tempVol, err := probe(tempDir)
	if err != nil {
		return fmt.Errorf("store: check temp volume free space (%s): %w", tempDir, err)
	}

	dbTotal := max(int64(0), dbSizeBytes) + max(int64(0), walSizeBytes)
	margin := opts.SafetyMarginBytes
	if margin <= 0 {
		margin = max(int64(DefaultCompactSafetyMarginBytes), dbTotal/10)
	}
	requiredPerVolume := uint64(dbTotal + margin)

	sameVolume := dbVol.DeviceID != "" && dbVol.DeviceID == tempVol.DeviceID
	if sameVolume {
		requiredCombined := uint64(2*dbTotal + margin)
		if dbVol.AvailableBytes < requiredCombined {
			return fmt.Errorf(
				"%w: volume containing %s and %s has %d bytes free, need at least %d bytes",
				ErrInsufficientDiskSpace, dbDir, tempDir, dbVol.AvailableBytes, requiredCombined,
			)
		}
		return nil
	}
	if dbVol.AvailableBytes < requiredPerVolume {
		return fmt.Errorf(
			"%w: database volume (%s) has %d bytes free, need at least %d bytes",
			ErrInsufficientDiskSpace, dbDir, dbVol.AvailableBytes, requiredPerVolume,
		)
	}
	if tempVol.AvailableBytes < requiredPerVolume {
		return fmt.Errorf(
			"%w: temp volume (%s) has %d bytes free, need at least %d bytes",
			ErrInsufficientDiskSpace, tempDir, tempVol.AvailableBytes, requiredPerVolume,
		)
	}
	return nil
}

func readStorageStats(ctx context.Context, exec dbExecutor, dbPath string) (StorageStats, error) {
	av, err := queryPragmaInt64(ctx, exec, "auto_vacuum")
	if err != nil {
		return StorageStats{}, err
	}
	pageCount, err := queryPragmaInt64(ctx, exec, "page_count")
	if err != nil {
		return StorageStats{}, err
	}
	freelistCount, err := queryPragmaInt64(ctx, exec, "freelist_count")
	if err != nil {
		return StorageStats{}, err
	}
	pageSize, err := queryPragmaInt64(ctx, exec, "page_size")
	if err != nil {
		return StorageStats{}, err
	}
	walSize, err := walFileSizeBytes(dbPath)
	if err != nil {
		return StorageStats{}, err
	}
	return StorageStats{
		AutoVacuum:    AutoVacuumMode(av),
		PageCount:     pageCount,
		FreelistCount: freelistCount,
		PageSize:      pageSize,
		FreelistBytes: freelistCount * pageSize,
		WALSizeBytes:  walSize,
	}, nil
}

func queryPragmaInt64(ctx context.Context, exec dbExecutor, pragma string) (int64, error) {
	var val int64
	if err := exec.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&val); err != nil {
		return 0, fmt.Errorf("store: pragma %s: %w", pragma, err)
	}
	return val, nil
}

func walFileSizeBytes(dbPath string) (int64, error) {
	if dbPath == "" || dbPath == ":memory:" {
		return 0, nil
	}
	info, err := os.Stat(dbPath + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: stat wal %s: %w", dbPath+"-wal", err)
	}
	return info.Size(), nil
}

func isSQLiteBusyOrLocked(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
