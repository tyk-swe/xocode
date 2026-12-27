package trace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultMaxBytes    int64 = 10 * 1024 * 1024
	DefaultMaxFiles          = 5
	DefaultBatchWindow       = 200 * time.Millisecond
	DefaultBufferSize        = 1024
	defaultFlushBatch        = 128
)

type SinkConfig struct {
	Dir            string
	HomeDir        string
	MaxBytes       int64
	MaxFiles       int
	BatchWindow    time.Duration
	BufferSize     int
	RedactLiterals func() []string
}

type Sink struct {
	dir            string
	homeDir        string
	maxBytes       int64
	maxFiles       int
	batchWindow    time.Duration
	redactLiterals func() []string

	ch       chan Record
	flushCh  chan chan error
	closeCh  chan struct{}
	done     chan struct{}
	closing  atomic.Bool
	dropped  atomic.Int64
	writeErr atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

func NewSink(cfg SinkConfig) (*Sink, error) {
	dir := strings.TrimSpace(cfg.Dir)
	if dir == "" {
		return nil, fmt.Errorf("trace: sink directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("trace: create dir %s: %w", dir, err)
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	maxFiles := cfg.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}
	batchWindow := cfg.BatchWindow
	if batchWindow <= 0 {
		batchWindow = DefaultBatchWindow
	}
	bufSize := cfg.BufferSize
	if bufSize <= 0 {
		bufSize = DefaultBufferSize
	}

	s := &Sink{
		dir:            dir,
		homeDir:        cfg.HomeDir,
		maxBytes:       maxBytes,
		maxFiles:       maxFiles,
		batchWindow:    batchWindow,
		redactLiterals: cfg.RedactLiterals,
		ch:             make(chan Record, bufSize),
		flushCh:        make(chan chan error, 8),
		closeCh:        make(chan struct{}),
		done:           make(chan struct{}),
	}
	go s.run()
	return s, nil
}

func (s *Sink) Record(rec Record) {
	if s == nil || s.closing.Load() {
		return
	}
	if rec.StartTime.IsZero() {
		rec.StartTime = time.Now().UTC()
	} else {
		rec.StartTime = rec.StartTime.UTC()
	}
	if rec.Status == "" {
		rec.Status = StatusOK
	}
	if rec.Level == "" {
		switch rec.Status {
		case StatusError:
			rec.Level = LevelError
		case StatusInterrupted:
			rec.Level = LevelWarn
		default:
			rec.Level = LevelInfo
		}
	}
	select {
	case s.ch <- rec:
	default:
		s.dropped.Add(1)
	}
}

func (s *Sink) Dropped() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

func (s *Sink) Flush(ctx context.Context) error {
	if s == nil || s.closing.Load() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reply := make(chan error, 1)
	select {
	case s.flushCh <- reply:
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-reply:
		return err
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Sink) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		close(s.closeCh)
		if ctx == nil {
			<-s.done
			return
		}
		select {
		case <-s.done:
		case <-ctx.Done():
			s.closeErr = ctx.Err()
		}
	})
	return s.closeErr
}

type rotatingWriter struct {
	dir         string
	maxBytes    int64
	maxFiles    int
	file        *os.File
	currentSize int64
}

func (w *rotatingWriter) activePath() string {
	return filepath.Join(w.dir, ActiveFileName)
}

func (w *rotatingWriter) rotatedPath(index int) string {
	return filepath.Join(w.dir, fmt.Sprintf("%s.%d", ActiveFileName, index))
}

func (w *rotatingWriter) ensureOpen() error {
	if w.file != nil {
		return nil
	}
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(w.activePath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_ = os.Chmod(w.activePath(), 0o600)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.currentSize = info.Size()
	return nil
}

func (w *rotatingWriter) writeLine(line []byte) error {
	if err := w.ensureOpen(); err != nil {
		return err
	}
	lineLen := int64(len(line))
	if w.currentSize > 0 && w.currentSize+lineLen > w.maxBytes {
		if err := w.rotate(); err != nil {
			return err
		}
	}
	n, err := w.file.Write(line)
	w.currentSize += int64(n)
	return err
}

func (w *rotatingWriter) rotate() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
		w.currentSize = 0
	}

	if w.maxFiles <= 1 {
		f, err := os.OpenFile(w.activePath(), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_ = os.Chmod(w.activePath(), 0o600)
		w.file = f
		w.currentSize = 0
		w.pruneOverflow()
		return nil
	}

	oldest := w.rotatedPath(w.maxFiles - 1)
	_ = os.Remove(oldest)

	for i := w.maxFiles - 1; i >= 2; i-- {
		src := w.rotatedPath(i - 1)
		dst := w.rotatedPath(i)
		if _, err := os.Stat(src); err == nil {
			_ = os.Remove(dst)
			if err := os.Rename(src, dst); err != nil {
				return err
			}
		}
	}

	active := w.activePath()
	if _, err := os.Stat(active); err == nil {
		dst := w.rotatedPath(1)
		_ = os.Remove(dst)
		if err := os.Rename(active, dst); err != nil {
			return err
		}
	}

	w.pruneOverflow()

	f, err := os.OpenFile(active, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_ = os.Chmod(active, 0o600)
	w.file = f
	w.currentSize = 0
	return nil
}

func (w *rotatingWriter) pruneOverflow() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	prefix := ActiveFileName + "."
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil {
			continue
		}
		if idx >= w.maxFiles {
			_ = os.Remove(filepath.Join(w.dir, name))
		}
	}
}

func (w *rotatingWriter) close() error {
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	w.currentSize = 0
	return err
}

func (s *Sink) run() {
	defer close(s.done)

	writer := &rotatingWriter{
		dir:      s.dir,
		maxBytes: s.maxBytes,
		maxFiles: s.maxFiles,
	}
	defer func() {
		_ = writer.close()
	}()

	ticker := time.NewTicker(s.batchWindow)
	defer ticker.Stop()

	batch := make([]Record, 0, defaultFlushBatch)

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var literals []string
		if s.redactLiterals != nil {
			literals = s.redactLiterals()
		}
		var firstErr error
		for _, rec := range batch {
			redacted := RedactRecord(rec, s.homeDir, literals)
			raw, err := json.Marshal(redacted)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			raw = append(raw, '\n')
			if err := writer.writeLine(raw); err != nil {
				s.writeErr.Add(1)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		batch = batch[:0]
		return firstErr
	}

	drainQueued := func() {
		for {
			select {
			case rec, ok := <-s.ch:
				if !ok {
					return
				}
				batch = append(batch, rec)
				if len(batch) >= defaultFlushBatch {
					_ = flush()
				}
			default:
				return
			}
		}
	}

	for {
		select {
		case rec := <-s.ch:
			batch = append(batch, rec)
			if len(batch) >= defaultFlushBatch {
				_ = flush()
			}
		case <-ticker.C:
			_ = flush()
		case reply := <-s.flushCh:
			drainQueued()
			err := flush()
			if errors.Is(err, os.ErrClosed) {
				err = nil
			}
			reply <- err
		case <-s.closeCh:
			drainQueued()
			_ = flush()
			return
		}
	}
}
