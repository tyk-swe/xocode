package trace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func writeJSONLLines(t *testing.T, path string, lines []string) {
	t.Helper()
	var content string
	for _, line := range lines {
		content += line + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mustJSON(t *testing.T, rec Record) string {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	return string(b)
}

func TestAnalyzeDirExcludesStreamingGroupsFailuresAndCountsLevels(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	writeJSONLLines(t, filepath.Join(dir, "trace.jsonl.1"), []string{
		mustJSON(t, Record{
			Name:       "POST /events",
			Kind:       "rpc",
			StartTime:  now.Add(-5 * time.Minute),
			DurationMs: 999999,
			Status:     StatusOK,
			Level:      LevelInfo,
			Streaming:  true,
		}),
		mustJSON(t, Record{
			Name:       "POST /peer/events",
			Kind:       "rpc",
			StartTime:  now.Add(-4 * time.Minute),
			DurationMs: 888888,
			Status:     StatusOK,
			Level:      LevelInfo,
		}),
		mustJSON(t, Record{
			Name:       "POST /GetThread",
			Kind:       "rpc",
			StartTime:  now.Add(-3 * time.Minute),
			DurationMs: 250.5,
			Status:     StatusError,
			Level:      LevelError,
			ErrorCode:  "not_found",
			Cause:      "thread thr_abc12345 not found",
		}),
	})

	writeJSONLLines(t, filepath.Join(dir, ActiveFileName), []string{
		mustJSON(t, Record{
			Name:       "POST /GetThread",
			Kind:       "rpc",
			StartTime:  now.Add(-2 * time.Minute),
			DurationMs: 120.0,
			Status:     StatusError,
			Level:      LevelError,
			ErrorCode:  "not_found",
			Cause:      "thread thr_xyz98765 not found",
		}),
		mustJSON(t, Record{
			Name:        "POST /SendMessage",
			Kind:        "rpc",
			StartTime:   now.Add(-1 * time.Minute),
			DurationMs:  410.0,
			Status:      StatusInterrupted,
			Level:       LevelWarn,
			Interrupted: true,
			Cause:       "broken pipe",
		}),
		mustJSON(t, Record{
			Name:       "sqlite.tx",
			Kind:       "store",
			StartTime:  now.Add(-30 * time.Second),
			DurationMs: 85.0,
			WaitMs:     70.0,
			Status:     StatusOK,
			Level:      LevelWarn,
		}),
	})

	summary := AnalyzeDir(dir, AnalyzeOptions{TopN: 5})

	if summary.FilesScanned != 2 {
		t.Fatalf("FilesScanned = %d, want 2", summary.FilesScanned)
	}
	if summary.TotalSpans != 6 {
		t.Fatalf("TotalSpans = %d, want 6", summary.TotalSpans)
	}
	if summary.StreamingSpans != 2 {
		t.Fatalf("StreamingSpans = %d, want 2", summary.StreamingSpans)
	}
	if summary.ErrorSpans != 2 {
		t.Fatalf("ErrorSpans = %d, want 2", summary.ErrorSpans)
	}
	if summary.InterruptedCount != 1 {
		t.Fatalf("InterruptedCount = %d, want 1", summary.InterruptedCount)
	}
	if summary.PartialFailure != nil {
		t.Fatalf("unexpected PartialFailure: %+v", summary.PartialFailure)
	}

	for _, sp := range summary.SlowSpans {
		if sp.Name == "POST /events" || sp.Name == "POST /peer/events" {
			t.Fatalf("streaming span %q should be excluded from SlowSpans", sp.Name)
		}
	}
	if len(summary.SlowSpans) != 4 {
		t.Fatalf("len(SlowSpans) = %d, want 4", len(summary.SlowSpans))
	}
	if summary.SlowSpans[0].Name != "POST /SendMessage" || summary.SlowSpans[0].DurationMs != 410.0 {
		t.Fatalf("slowest span = %+v, want POST /SendMessage 410ms", summary.SlowSpans[0])
	}

	if len(summary.GroupedFailures) != 1 {
		t.Fatalf("len(GroupedFailures) = %d, want 1 (%+v)", len(summary.GroupedFailures), summary.GroupedFailures)
	}
	if summary.GroupedFailures[0].Count != 2 || summary.GroupedFailures[0].Name != "POST /GetThread" {
		t.Fatalf("unexpected failure group: %+v", summary.GroupedFailures[0])
	}

	if summary.LogLevels["info"] != 2 || summary.LogLevels["warn"] != 2 || summary.LogLevels["error"] != 2 {
		t.Fatalf("unexpected LogLevels histogram: %+v", summary.LogLevels)
	}
}

func TestAnalyzeDirPartialFailureResilience(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now().UTC()

	writeJSONLLines(t, filepath.Join(dir, ActiveFileName), []string{
		mustJSON(t, Record{
			Name:       "POST /Status",
			Kind:       "rpc",
			StartTime:  now,
			DurationMs: 15.0,
			Status:     StatusOK,
			Level:      LevelInfo,
		}),
		`{"name":"POST /Broken", "durationMs":`,
	})

	unreadable := filepath.Join(dir, "trace.jsonl.1")
	writeJSONLLines(t, unreadable, []string{
		mustJSON(t, Record{Name: "POST /Hidden", StartTime: now, DurationMs: 5, Status: StatusOK}),
	})
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatalf("chmod unreadable: %v", err)
		}
		defer func() { _ = os.Chmod(unreadable, 0o600) }()
	}

	summary := AnalyzeDir(dir, AnalyzeOptions{})
	if summary.TotalSpans < 1 {
		t.Fatalf("expected valid spans from readable file to be aggregated, got TotalSpans=%d", summary.TotalSpans)
	}
	if summary.PartialFailure == nil {
		t.Fatalf("expected non-nil PartialFailure")
	}
	if summary.PartialFailure.MalformedLines != 1 {
		t.Fatalf("MalformedLines = %d, want 1", summary.PartialFailure.MalformedLines)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if summary.PartialFailure.UnreadableFiles != 1 {
			t.Fatalf("UnreadableFiles = %d, want 1", summary.PartialFailure.UnreadableFiles)
		}
	}
	if len(summary.PartialFailure.Warnings) == 0 {
		t.Fatalf("expected typed diagnostic warnings in PartialFailure")
	}
}
