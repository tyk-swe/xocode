package server_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/trace"
)

func TestServerWritesRotatingJSONLTracesAndAggregatesDiagnostics(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Diagnostics.TraceMaxBytes = 1024
	cfg.Diagnostics.TraceMaxFiles = 3
	cfg.Diagnostics.TraceBatchWindowMs = 20
	check.NoError(t, config.Save(cfg), "save config")

	srv, err := server.Start(ctx, home, app.WithExtraAdapters(mock.New()), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start server")
	closed := false
	defer func() {
		if !closed {
			_ = srv.Close()
		}
	}()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial server")
	defer c.Close()

	// Generate enough RPC traffic to trigger rotation under maxBytes=1024, maxFiles=3.
	for range 12 {
		_, _ = c.ListProjects(ctx)
	}

	// Subscribe to POST /events and hold it open longer than normal RPCs.
	subCtx, subCancel := context.WithCancel(ctx)
	_, unsubscribe, err := c.Subscribe(subCtx)
	check.NoError(t, err, "subscribe events")
	time.Sleep(60 * time.Millisecond)
	subCancel()
	unsubscribe()

	// Trigger repeated RPC errors with the same method and cause.
	for range 3 {
		_, _ = c.ResolveProject(ctx, "/nonexistent/project/path")
	}

	summary, err := c.TraceSummary(ctx, app.TraceSummaryInput{})
	check.NoError(t, err, "trace summary")

	if summary.LocalTraces == nil {
		t.Fatalf("expected LocalTraces in TraceSummary")
	}
	if summary.LocalTraces.TotalSpans == 0 {
		t.Fatalf("expected recorded spans in LocalTraces")
	}
	for _, sp := range summary.LocalTraces.SlowSpans {
		if sp.Name == "POST /events" {
			t.Fatalf("POST /events should be excluded from SlowSpans: %+v", sp)
		}
	}

	var foundResolveGroup bool
	for _, grp := range summary.LocalTraces.GroupedFailures {
		if grp.Name == "POST /ResolveProject" && grp.Count == 3 {
			foundResolveGroup = true
			break
		}
	}
	if !foundResolveGroup {
		t.Fatalf("expected grouped failure for POST /ResolveProject with count=3, got %+v", summary.LocalTraces.GroupedFailures)
	}

	// Shut down server and verify rotated trace files respect maxBytes and maxFiles on disk.
	check.NoError(t, srv.Close(), "close server")
	closed = true

	traceDir := trace.TracesDir(home)
	files, err := trace.DiscoverTraceFiles(traceDir)
	check.NoError(t, err, "discover trace files")
	if len(files) == 0 || len(files) > 3 {
		t.Fatalf("rotated trace files = %d, want 1..3 (%v)", len(files), files)
	}
	for _, path := range files {
		info, statErr := os.Stat(path)
		check.NoError(t, statErr, "stat trace file")
		if info.Size() > 1024 {
			t.Fatalf("trace file %s size %d exceeds maxBytes=1024", filepath.Base(path), info.Size())
		}
	}

	// Verify offline summary works after daemon stops.
	offline := app.BuildOfflineTraceSummary(home, nil)
	if !offline.Offline || offline.LocalTraces == nil || offline.LocalTraces.TotalSpans == 0 {
		t.Fatalf("unexpected offline trace summary: %+v", offline)
	}
}
