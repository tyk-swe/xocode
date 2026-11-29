package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	busyTimeout          = 5 * time.Second
	connectRetryInterval = 10 * time.Millisecond
)

// dbExecutor abstracts *sql.DB and *sql.Tx so all sub-stores work seamlessly inside or outside transactions.
type dbExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store is the root SQLite persistence handle for xocode.
type Store struct {
	db   *sql.DB
	path string
}

// Tx wraps an active SQLite transaction and provides transactional access to all sub-stores.
type Tx struct {
	tx *sql.Tx
}

// Open opens (or creates) a SQLite database at dbPath in WAL mode and runs all migrations.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("store: dbPath must not be empty")
	}
	if dbPath != ":memory:" {
		dir := filepath.Dir(dbPath)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("store: create db dir %s: %w", dir, err)
		}
	}

	dsn, err := dataSourceName(dbPath)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %s: %w", dbPath, err)
	}

	// SQLite handles concurrent readers well in WAL mode, while a single Go connection
	// eliminates intra-process SQLITE_BUSY writer races in our embedded single-process engine.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := connectRetryingBusy(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: connect sqlite %s: %w", dbPath, err)
	}

	s := &Store{db: db, path: dbPath}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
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

func dataSourceName(dbPath string) (string, error) {
	query := url.Values{
		"_busy_timeout": {strconv.FormatInt(busyTimeout.Milliseconds(), 10)},
		"_foreign_keys": {"1"},
		"_journal_mode": {"WAL"},
		"_pragma":       {"temp_store(MEMORY)"},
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

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path returns the filesystem path of the SQLite database.
func (s *Store) Path() string { return s.path }

// DB exposes the underlying *sql.DB for diagnostics (e.g., doctor integrity checks).
func (s *Store) DB() *sql.DB { return s.db }

// WithTx executes fn inside an atomic SQLite transaction.
// If fn returns an error or panics, the transaction is rolled back.
func (s *Store) WithTx(ctx context.Context, fn func(tx *Tx) error) error {
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = sqlTx.Rollback()
		}
	}()

	if err := fn(&Tx{tx: sqlTx}); err != nil {
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) ReadTx(ctx context.Context, fn func(tx *Tx) error) error {
	sqlTx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("store: begin read tx: %w", err)
	}
	defer func() { _ = sqlTx.Rollback() }()
	return fn(&Tx{tx: sqlTx})
}

// Sub-store accessors on *Store (non-transactional / auto-commit).
func (s *Store) Events() *EventStore            { return &EventStore{exec: s.db} }
func (s *Store) Projections() *ProjectionStore  { return &ProjectionStore{exec: s.db} }
func (s *Store) Receipts() *CommandReceiptStore { return &CommandReceiptStore{exec: s.db} }
func (s *Store) Outbox() *OutboxStore           { return &OutboxStore{exec: s.db} }
func (s *Store) Projects() *ProjectStore        { return &ProjectStore{exec: s.db} }
func (s *Store) Workflows() *WorkflowStore      { return &WorkflowStore{exec: s.db} }
func (s *Store) Relay() *RelayStore             { return &RelayStore{exec: s.db} }

// Sub-store accessors on *Tx (participate in the surrounding atomic transaction).
func (t *Tx) Events() *EventStore            { return &EventStore{exec: t.tx} }
func (t *Tx) Projections() *ProjectionStore  { return &ProjectionStore{exec: t.tx} }
func (t *Tx) Receipts() *CommandReceiptStore { return &CommandReceiptStore{exec: t.tx} }
func (t *Tx) Outbox() *OutboxStore           { return &OutboxStore{exec: t.tx} }
func (t *Tx) Projects() *ProjectStore        { return &ProjectStore{exec: t.tx} }
func (t *Tx) Workflows() *WorkflowStore      { return &WorkflowStore{exec: t.tx} }

// IntegrityCheck runs SQLite's PRAGMA integrity_check and returns "ok" when healthy.
func (s *Store) IntegrityCheck(ctx context.Context) (string, error) {
	var res string
	if err := s.db.QueryRowContext(ctx, "PRAGMA integrity_check;").Scan(&res); err != nil {
		return "", fmt.Errorf("store: integrity_check: %w", err)
	}
	return res, nil
}

const sqliteTimeFormat = "2006-01-02T15:04:05.000000000Z"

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
		return time.Parse(time.RFC3339, s)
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
