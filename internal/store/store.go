package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/tyk-swe/xocode/internal/trace"
)

const (
	busyTimeout            = 5 * time.Second
	walTruncateBusyTimeout = 250 * time.Millisecond
	connectRetryInterval   = 10 * time.Millisecond
)

var ErrWALInUse = errors.New("store: another connection still reads the write-ahead log, so it was not truncated")

type dbExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type rowScanner interface {
	Scan(dest ...any) error
}

type Store struct {
	outbox          OutboxStore
	db              *sql.DB
	path            string
	eventStmtMu     sync.Mutex
	eventInsertStmt *sql.Stmt
	traceRecorder   atomic.Pointer[trace.Recorder]
	quotaVersion    atomic.Uint64
	projectVersion  atomic.Uint64
}

func (s *Store) QuotaVersion() uint64 {
	if s == nil {
		return 0
	}
	return s.quotaVersion.Load()
}

func (s *Store) ProjectVersion() uint64 {
	if s == nil {
		return 0
	}
	return s.projectVersion.Load()
}

func (s *Store) SetTraceRecorder(r trace.Recorder) {
	if s == nil {
		return
	}
	if r == nil {
		s.traceRecorder.Store(nil)
		return
	}
	s.traceRecorder.Store(&r)
}

func (s *Store) recordTxSpan(name string, start time.Time, wait time.Duration, err error) {
	ptr := s.traceRecorder.Load()
	if ptr == nil || *ptr == nil {
		return
	}
	dur := time.Since(start)
	status := trace.StatusOK
	level := trace.LevelInfo
	cause := ""
	errCode := ""
	if err != nil {
		status = trace.StatusError
		level = trace.LevelError
		cause = err.Error()
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) {
			errCode = fmt.Sprintf("sqlite_%d", sqliteErr.Code())
		}
	} else if wait >= 50*time.Millisecond {
		level = trace.LevelWarn
	}
	(*ptr).Record(trace.Record{
		Name:       name,
		Kind:       "store",
		StartTime:  start.UTC(),
		DurationMs: float64(dur) / float64(time.Millisecond),
		WaitMs:     float64(wait) / float64(time.Millisecond),
		Status:     status,
		Level:      level,
		ErrorCode:  errCode,
		Cause:      cause,
	})
}

type Tx struct {
	tx              *sql.Tx
	eventInsertStmt *sql.Stmt
	quotaVersion    *atomic.Uint64
	projectVersion  *atomic.Uint64
}

func Open(ctx context.Context, dbPath string) (*Store, error) {
	return open(ctx, dbPath, (*Store).migrate)
}

func OpenCurrent(ctx context.Context, dbPath string) (*Store, error) {
	return open(ctx, dbPath, (*Store).requireCurrentSchema)
}

func open(ctx context.Context, dbPath string, prepareSchema func(*Store, context.Context) error) (*Store, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("store: dbPath must not be empty")
	}
	newDB := isNewDatabasePath(dbPath)
	if dbPath != ":memory:" {
		if err := createPrivateDatabase(dbPath); err != nil {
			return nil, err
		}
	}

	dsn, err := dataSourceNameForOpen(dbPath, newDB)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %s: %w", dbPath, err)
	}

	// Single connection eliminates intra-process SQLITE_BUSY writer races in this embedded engine.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := connectRetryingBusy(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: connect sqlite %s: %w", dbPath, err)
	}

	s := &Store{db: db, path: dbPath, outbox: OutboxStore{exec: db, statements: make(map[string]*sql.Stmt)}}
	if err := prepareSchema(s, ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.prepareEventInsertStmt(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func createPrivateDatabase(dbPath string) error {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create db dir %s: %w", dir, err)
	}
	file, err := os.OpenFile(dbPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("store: create db %s: %w", dbPath, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("store: create db %s: %w", dbPath, err)
	}
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := KeepPrivate(path); err != nil {
			return err
		}
	}
	return nil
}

func KeepPrivate(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: stat %s: %w", path, err)
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(path, info.Mode().Perm()&0o700); err != nil && !errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("store: make %s private: %w", path, err)
	}
	return nil
}

func connectRetryingBusy(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(busyTimeout)
	for {
		err := db.PingContext(ctx)
		var failure *sqlite.Error
		if !errors.As(err, &failure) || failure.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(connectRetryInterval):
		}
	}
}

func isNewDatabasePath(dbPath string) bool {
	if dbPath == ":memory:" {
		return true
	}
	info, err := os.Stat(dbPath)
	return errors.Is(err, fs.ErrNotExist) || (err == nil && info.Size() == 0)
}

func dataSourceName(dbPath string) (string, error) {
	return dataSourceNameForOpen(dbPath, isNewDatabasePath(dbPath))
}

func dataSourceNameForOpen(dbPath string, newDB bool) (string, error) {
	// auto_vacuum must run before journal_mode(WAL) initializes page 1 on a new database.
	pragmas := make([]string, 0, 4)
	if newDB {
		pragmas = append(pragmas, "auto_vacuum(INCREMENTAL)")
	}
	pragmas = append(pragmas, "journal_mode(WAL)", "secure_delete(ON)", "temp_store(MEMORY)")
	query := url.Values{
		"_busy_timeout": {strconv.FormatInt(busyTimeout.Milliseconds(), 10)},
		"_foreign_keys": {"1"},
		"_pragma":       pragmas,
		"_synchronous":  {"NORMAL"},
		"_txlock":       {"immediate"},
	}.Encode()
	if dbPath == ":memory:" {
		return "file::memory:?" + query, nil
	}
	absolute, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("store: resolve db path %s: %w", dbPath, err)
	}
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(absolute), "/"), RawQuery: query}
	return uri.String(), nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if s.db.Stats().InUse == 0 {
		s.outbox.closeStatements()
		s.closeEventInsertStmt()
		return s.db.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), busyTimeout)
	defer cancel()
	pingErr := s.db.PingContext(ctx)
	s.outbox.closeStatements()
	s.closeEventInsertStmt()
	return errors.Join(pingErr, s.db.Close())
}

func (s *Store) prepareEventInsertStmt(ctx context.Context) error {
	s.eventStmtMu.Lock()
	defer s.eventStmtMu.Unlock()
	if s.eventInsertStmt != nil {
		return nil
	}
	stmt, err := s.db.PrepareContext(ctx, eventInsertSQL)
	if err != nil {
		return fmt.Errorf("store: prepare event insert: %w", err)
	}
	s.eventInsertStmt = stmt
	return nil
}

func (s *Store) cachedEventInsertStmt() *sql.Stmt {
	s.eventStmtMu.Lock()
	defer s.eventStmtMu.Unlock()
	return s.eventInsertStmt
}

func (s *Store) closeEventInsertStmt() {
	s.eventStmtMu.Lock()
	defer s.eventStmtMu.Unlock()
	if s.eventInsertStmt != nil {
		_ = s.eventInsertStmt.Close()
		s.eventInsertStmt = nil
	}
}

func (s *Store) Path() string { return s.path }
func (s *Store) DB() *sql.DB  { return s.db }

func (s *Store) TruncateWAL(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: truncate wal: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", walTruncateBusyTimeout.Milliseconds())); err != nil {
		return fmt.Errorf("store: truncate wal: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()))
	}()
	var busy, logFrames, checkpointed int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("store: truncate wal: %w", err)
	}
	if busy != 0 {
		return ErrWALInUse
	}
	return nil
}

func (s *Store) WithTx(ctx context.Context, fn func(tx *Tx) error) (txErr error) {
	start := time.Now().UTC()
	var wait time.Duration
	defer func() {
		s.recordTxSpan("sqlite.tx", start, wait, txErr)
	}()
	sqlTx, err := s.db.BeginTx(ctx, nil)
	wait = time.Since(start)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = sqlTx.Rollback()
		}
	}()
	if err := fn(&Tx{
		tx:              sqlTx,
		eventInsertStmt: s.cachedEventInsertStmt(),
		quotaVersion:    &s.quotaVersion,
		projectVersion:  &s.projectVersion,
	}); err != nil {
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) ReadTx(ctx context.Context, fn func(tx *Tx) error) (txErr error) {
	start := time.Now().UTC()
	var wait time.Duration
	defer func() {
		s.recordTxSpan("sqlite.read_tx", start, wait, txErr)
	}()
	sqlTx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	wait = time.Since(start)
	if err != nil {
		return fmt.Errorf("store: begin read tx: %w", err)
	}
	defer func() { _ = sqlTx.Rollback() }()
	return fn(&Tx{
		tx:              sqlTx,
		eventInsertStmt: s.cachedEventInsertStmt(),
		quotaVersion:    &s.quotaVersion,
		projectVersion:  &s.projectVersion,
	})
}

func (s *Store) Events() *EventStore {
	return &EventStore{exec: s.db, insertStmt: s.cachedEventInsertStmt()}
}
func (s *Store) Projections() *ProjectionStore  { return &ProjectionStore{exec: s.db} }
func (s *Store) Receipts() *CommandReceiptStore { return &CommandReceiptStore{exec: s.db} }
func (s *Store) Outbox() *OutboxStore           { return &s.outbox }
func (s *Store) Projects() *ProjectStore {
	return &ProjectStore{exec: s.db, projectVersion: &s.projectVersion}
}
func (s *Store) Workflows() *WorkflowStore           { return &WorkflowStore{exec: s.db} }
func (s *Store) Favorites() *FavoriteModelStore      { return &FavoriteModelStore{exec: s.db} }
func (s *Store) ScheduledTasks() *ScheduledTaskStore { return &ScheduledTaskStore{exec: s.db} }
func (s *Store) WebhookDeliveries() *WebhookDeliveryStore {
	return &WebhookDeliveryStore{exec: s.db}
}
func (s *Store) PRGuides() *PRGuideStore          { return &PRGuideStore{exec: s.db} }
func (s *Store) ThreadLinks() *ThreadLinkStore    { return &ThreadLinkStore{exec: s.db} }
func (s *Store) ThreadSearch() *ThreadSearchStore { return &ThreadSearchStore{exec: s.db} }
func (s *Store) Usage() *UsageStore {
	return &UsageStore{exec: s.db, quotaVersion: &s.quotaVersion}
}
func (s *Store) MCPTokens() *MCPTokenStore         { return &MCPTokenStore{exec: s.db} }
func (s *Store) ToolApprovals() *ToolApprovalStore { return &ToolApprovalStore{exec: s.db} }
func (s *Store) PeerLinks() *PeerLinkStore         { return &PeerLinkStore{exec: s.db} }

func (t *Tx) Events() *EventStore            { return &EventStore{exec: t.tx, insertStmt: t.eventInsertStmt} }
func (t *Tx) Projections() *ProjectionStore  { return &ProjectionStore{exec: t.tx} }
func (t *Tx) Receipts() *CommandReceiptStore { return &CommandReceiptStore{exec: t.tx} }
func (t *Tx) Outbox() *OutboxStore           { return &OutboxStore{exec: t.tx} }
func (t *Tx) Projects() *ProjectStore {
	return &ProjectStore{exec: t.tx, projectVersion: t.projectVersion}
}
func (t *Tx) Workflows() *WorkflowStore           { return &WorkflowStore{exec: t.tx} }
func (t *Tx) ScheduledTasks() *ScheduledTaskStore { return &ScheduledTaskStore{exec: t.tx} }
func (t *Tx) WebhookDeliveries() *WebhookDeliveryStore {
	return &WebhookDeliveryStore{exec: t.tx}
}
func (t *Tx) PRGuides() *PRGuideStore       { return &PRGuideStore{exec: t.tx} }
func (t *Tx) ThreadLinks() *ThreadLinkStore { return &ThreadLinkStore{exec: t.tx} }
func (t *Tx) Usage() *UsageStore {
	return &UsageStore{exec: t.tx, quotaVersion: t.quotaVersion}
}
func (t *Tx) ThreadSearch() *ThreadSearchStore  { return &ThreadSearchStore{exec: t.tx} }
func (t *Tx) MCPTokens() *MCPTokenStore         { return &MCPTokenStore{exec: t.tx} }
func (t *Tx) ToolApprovals() *ToolApprovalStore { return &ToolApprovalStore{exec: t.tx} }
func (t *Tx) PeerLinks() *PeerLinkStore         { return &PeerLinkStore{exec: t.tx} }

func (s *Store) IntegrityCheck(ctx context.Context) (string, error) {
	var res string
	if err := s.db.QueryRowContext(ctx, "PRAGMA integrity_check;").Scan(&res); err != nil {
		return "", fmt.Errorf("store: integrity_check: %w", err)
	}
	return res, nil
}

const sqliteTimeFormat = "2006-01-02T15:04:05.000000000Z"

func nowOrUTC(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

func formatTime(t time.Time) string {
	return t.UTC().Format(sqliteTimeFormat)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}, err
		}
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullStringPtr[S ~string](p *S) sql.NullString {
	if p == nil || *p == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: string(*p), Valid: true}
}

func optStringPtr[S ~string](ns sql.NullString) *S {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	v := S(ns.String)
	return &v
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func buildSelect(base string, where []string, orderBy string, limit int, args []any) (string, []any) {
	var b strings.Builder
	b.WriteString(base)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	if orderBy != "" {
		b.WriteString(" ORDER BY ")
		b.WriteString(orderBy)
	}
	if limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, limit)
	}
	return b.String(), args
}

func execAffectedOne(ctx context.Context, exec dbExecutor, op, query string, args ...any) (bool, error) {
	res, err := exec.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("%s: %w", op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%s rows affected: %w", op, err)
	}
	return n == 1, nil
}

func queryRows[T any](
	ctx context.Context,
	exec dbExecutor,
	op string,
	scan func(rowScanner) (T, error),
	query string,
	args ...any,
) ([]T, error) {
	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return out, nil
}

func queryOne[T any](
	ctx context.Context,
	exec dbExecutor,
	op string,
	scan func(rowScanner) (T, error),
	query string,
	args ...any,
) (T, bool, error) {
	return scanOne(exec.QueryRowContext(ctx, query, args...), op, scan)
}

func scanOne[T any](row rowScanner, op string, scan func(rowScanner) (T, error)) (T, bool, error) {
	item, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		var zero T
		return zero, false, nil
	}
	if err != nil {
		var zero T
		return zero, false, fmt.Errorf("%s: %w", op, err)
	}
	return item, true, nil
}

func scanJSON[T any](decode func([]byte) (T, error)) func(rowScanner) (T, error) {
	return func(r rowScanner) (T, error) {
		var raw string
		if err := r.Scan(&raw); err != nil {
			var zero T
			return zero, err
		}
		if decode != nil {
			return decode([]byte(raw))
		}
		var out T
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			var zero T
			return zero, err
		}
		return out, nil
	}
}

func scanStringID[S ~string](r rowScanner) (S, error) {
	var id string
	if err := r.Scan(&id); err != nil {
		return "", err
	}
	return S(id), nil
}
