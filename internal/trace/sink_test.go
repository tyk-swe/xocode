package trace

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSinkRotationMaxBytesAndMaxFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sink, err := NewSink(SinkConfig{
		Dir:         dir,
		MaxBytes:    350,
		MaxFiles:    3,
		BatchWindow: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}

	now := time.Now().UTC()
	for i := range 20 {
		sink.Record(Record{
			Name:       "POST /GetThread",
			Kind:       "rpc",
			StartTime:  now.Add(time.Duration(i) * time.Millisecond),
			DurationMs: float64(10 + i),
			Status:     StatusOK,
			Level:      LevelInfo,
			Cause:      strings.Repeat("x", 60),
		})
	}
	if err := sink.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	files, err := DiscoverTraceFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverTraceFiles: %v", err)
	}
	if len(files) == 0 || len(files) > 3 {
		t.Fatalf("rotated file count = %d, want 1..3 (%v)", len(files), files)
	}
	if _, err := os.Stat(filepath.Join(dir, "trace.jsonl.3")); !os.IsNotExist(err) {
		t.Fatalf("expected trace.jsonl.3 to be pruned under maxFiles=3")
	}

	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatalf("stat %s: %v", f, err)
		}
		if info.Size() > 350 {
			t.Fatalf("file %s size = %d, exceeds maxBytes=350", filepath.Base(f), info.Size())
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("file %s perm = %o, want 0600", filepath.Base(f), info.Mode().Perm())
		}
	}
}

func TestSinkBatchWindowFlushAndRedaction(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fakeBearer := "Bearer " + "supersecret_token_value_1234567890"
	fakeAPIKey := "sk_" + "live_" + "1234567890abcdefghij"
	customSecret := "custom_literal_secret_98765"

	sink, err := NewSink(SinkConfig{
		Dir:         dir,
		MaxBytes:    1024 * 1024,
		MaxFiles:    2,
		BatchWindow: 20 * time.Millisecond,
		RedactLiterals: func() []string {
			return []string{customSecret}
		},
	})
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	sink.Record(Record{
		Name:       "POST /ProxyPeer",
		Kind:       "rpc",
		DurationMs: 42.5,
		Status:     StatusError,
		ErrorCode:  "http_502",
		Cause:      "Authorization: " + fakeBearer + " key=" + fakeAPIKey + " literal=" + customSecret,
		Attributes: map[string]string{
			"authorization": "secret-header-val",
			"peer":          "prod-box",
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	var raw []byte
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(filepath.Join(dir, ActiveFileName))
		if readErr == nil && len(data) > 0 {
			raw = data
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(raw) == 0 {
		t.Fatalf("expected batch window to flush trace record automatically")
	}

	text := string(raw)
	for _, forbidden := range []string{"supersecret_token_value_1234567890", fakeAPIKey, customSecret, "secret-header-val"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("trace file leaked sensitive value %q in %s", forbidden, text)
		}
	}

	var rec Record
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.Attributes["authorization"] != "[REDACTED]" {
		t.Fatalf("expected authorization attribute to be redacted, got %q", rec.Attributes["authorization"])
	}
	if rec.Attributes["peer"] != "prod-box" {
		t.Fatalf("expected peer attribute preserved, got %q", rec.Attributes["peer"])
	}
}

func TestSinkNonBlockingDropsExcessSpans(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sink, err := NewSink(SinkConfig{
		Dir:         dir,
		MaxBytes:    1024 * 1024,
		MaxFiles:    2,
		BatchWindow: 500 * time.Millisecond,
		BufferSize:  4,
	})
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}

	for i := range 200 {
		sink.Record(Record{
			Name:       "POST /Status",
			Kind:       "rpc",
			DurationMs: float64(i),
			Status:     StatusOK,
		})
	}
	if err := sink.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	summary := AnalyzeDir(dir, AnalyzeOptions{DroppedSpans: sink.Dropped()})
	if int64(summary.TotalSpans)+sink.Dropped() != 200 {
		t.Fatalf("recorded(%d) + dropped(%d) != 200", summary.TotalSpans, sink.Dropped())
	}
}
