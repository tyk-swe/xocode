package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/store"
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

func TestServerTraceSummaryAndOTLPExportFilters(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(mock.New()), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start server")
	defer func() { _ = srv.Close() }()

	cfg, err := config.LoadFromDir(home)
	check.NoError(t, err, "load config")
	st, err := store.Open(ctx, cfg.EffectiveDBPath())
	check.NoError(t, err, "open store")
	defer st.Close()

	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	since := anchor.Add(-1 * time.Hour)
	projA := domain.NewProjectID()
	projB := domain.NewProjectID()

	makeProj := func(pid domain.ProjectID, tid domain.ThreadID, ts time.Time) domain.ThreadProjection {
		runID := domain.NewRunID()
		attID := domain.NewRunAttemptID()
		startAt := ts.Add(10 * time.Millisecond)
		doneAt := ts.Add(110 * time.Millisecond)
		return domain.ThreadProjection{
			UpdatedAt: doneAt,
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          pid,
				Title:              string(tid),
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
				CreatedAt:          ts,
				UpdatedAt:          doneAt,
			},
			Runs: []domain.Run{{
				ID:                 runID,
				ThreadID:           tid,
				Ordinal:            1,
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
				Status:             domain.RunStatusCompleted,
				RequestedAt:        ts,
				StartedAt:          &startAt,
				CompletedAt:        &doneAt,
			}},
			Attempts: []domain.RunAttempt{{ID: attID, RunID: runID, Status: domain.RunAttemptStatusCompleted}},
			ProviderTurns: []domain.ProviderTurn{{
				ID:           domain.NewProviderTurnID(),
				RunAttemptID: &attID,
				TokenUsage:   &domain.TokenUsage{InputTokens: 200, OutputTokens: 80},
			}},
			Messages: []domain.ConversationMessage{{
				ID:        domain.NewMessageID(),
				ThreadID:  tid,
				RunID:     &runID,
				Role:      domain.MessageRoleAssistant,
				Text:      strings.Repeat("payload ", 2048),
				CreatedAt: doneAt,
				UpdatedAt: doneAt,
			}},
			TurnItems: []domain.TurnItem{{
				ID:          domain.NewTurnItemID(),
				ThreadID:    tid,
				RunID:       &runID,
				Type:        domain.TurnItemCommandExecution,
				Status:      domain.TurnItemStatusCompleted,
				Output:      strings.Repeat("stdout\n", 2048),
				DiffStr:     strings.Repeat("+diff\n", 2048),
				StartedAt:   &startAt,
				CompletedAt: &doneAt,
				UpdatedAt:   doneAt,
			}},
			Checkpoints: []domain.Checkpoint{{ID: domain.NewCheckpointID(), ThreadID: tid}},
		}
	}

	thrAOld := domain.NewThreadID()
	thrANew := domain.NewThreadID()
	thrBNew := domain.NewThreadID()
	for i, p := range []domain.ThreadProjection{
		makeProj(projA, thrAOld, anchor.Add(-3*time.Hour)),
		makeProj(projA, thrANew, anchor.Add(-20*time.Minute)),
		makeProj(projB, thrBNew, anchor.Add(-10*time.Minute)),
	} {
		check.NoError(t, st.Projections().UpsertWithSearchSync(ctx, p, int64(i+1), store.SearchSyncPlan{Mode: store.SearchSyncSkip}), "upsert projection")
	}

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial server")
	defer c.Close()

	unfiltered, err := c.TraceSummary(ctx, app.TraceSummaryInput{})
	check.NoError(t, err, "TraceSummary unfiltered")
	if unfiltered.TotalRuns != 3 {
		t.Fatalf("unfiltered TotalRuns = %d, want 3", unfiltered.TotalRuns)
	}

	byProject, err := c.TraceSummary(ctx, app.TraceSummaryInput{ProjectID: projA})
	check.NoError(t, err, "TraceSummary project")
	if byProject.TotalRuns != 2 {
		t.Fatalf("project TotalRuns = %d, want 2", byProject.TotalRuns)
	}

	bySince, err := c.TraceSummary(ctx, app.TraceSummaryInput{Since: &since})
	check.NoError(t, err, "TraceSummary since")
	if bySince.TotalRuns != 2 {
		t.Fatalf("since TotalRuns = %d, want 2", bySince.TotalRuns)
	}

	byThread, err := c.TraceSummary(ctx, app.TraceSummaryInput{ThreadID: thrANew})
	check.NoError(t, err, "TraceSummary thread")
	if byThread.TotalRuns != 1 {
		t.Fatalf("thread TotalRuns = %d, want 1", byThread.TotalRuns)
	}

	var received map[string]any
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	exported, err := rpc.ExportTraces.Invoke(ctx, c, rpc.ExportTracesInput{
		Query:    app.TraceSummaryInput{ProjectID: projA, Since: &since},
		Endpoint: otlpSrv.URL,
	})
	check.NoError(t, err, "ExportTracesOTLP project+since")
	if exported.ExportedSpans != 2 {
		t.Fatalf("ExportedSpans = %d, want 2", exported.ExportedSpans)
	}
	if _, ok := received["resourceSpans"]; !ok {
		t.Fatalf("missing resourceSpans in OTLP payload: %+v", received)
	}
}
