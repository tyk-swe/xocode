package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func runGitWithAuthor(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCrossMachineThreadHandoffAndSafetyGuards(t *testing.T) {
	ctx := context.Background()

	// Create a bare origin repo and two separate working clones (source & peer).
	originDir := filepath.Join(t.TempDir(), "origin.git")
	runGitWithAuthor(t, filepath.Dir(originDir), "init", "--bare", originDir)

	srcRepo := filepath.Join(t.TempDir(), "src-repo")
	runGitWithAuthor(t, filepath.Dir(srcRepo), "clone", originDir, srcRepo)
	if err := os.WriteFile(filepath.Join(srcRepo, "README.md"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitWithAuthor(t, srcRepo, "add", "README.md")
	runGitWithAuthor(t, srcRepo, "commit", "-m", "initial commit")
	runGitWithAuthor(t, srcRepo, "push", "-u", "origin", "HEAD")

	dstRepo := filepath.Join(t.TempDir(), "dst-repo")
	runGitWithAuthor(t, filepath.Dir(dstRepo), "clone", originDir, dstRepo)

	srcMock := mock.New(mock.WithInstanceID("mock"))
	srcMock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Repo summary ready."}, DelayPerStep: 5 * time.Millisecond})
	srcApp := openMockApp(t, ctx, t.TempDir(), srcMock)

	dstMock := mock.New(mock.WithInstanceID("mock"))
	dstApp := openMockApp(t, ctx, t.TempDir(), dstMock)

	srcProj, _, err := srcApp.EnsureProject(ctx, srcRepo)
	if err != nil {
		t.Fatalf("src EnsureProject: %v", err)
	}
	dstProj, _, err := dstApp.EnsureProject(ctx, dstRepo)
	if err != nil {
		t.Fatalf("dst EnsureProject: %v", err)
	}

	thread, err := srcApp.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: srcProj.ID,
		Title:     "Cross-machine feature",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Run a completed turn so the thread has real portable history.
	if _, err := srcApp.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: thread.Thread.ID, Type: domain.CmdMessageDispatch},
		Text:        "summarize the repo",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		proj, ok, err := srcApp.GetThread(ctx, thread.Thread.ID)
		if err == nil && ok && len(proj.Runs) > 0 && !domain.IsRunActive(proj.Runs[0].Status) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Create an unpushed commit, an uncommitted edit, and an untracked file in srcRepo.
	if err := os.WriteFile(filepath.Join(srcRepo, "committed.txt"), []byte("unpushed commit data\n"), 0o644); err != nil {
		t.Fatalf("write committed.txt: %v", err)
	}
	runGitWithAuthor(t, srcRepo, "add", "committed.txt")
	runGitWithAuthor(t, srcRepo, "commit", "-m", "unpushed feature commit")
	if err := os.WriteFile(filepath.Join(srcRepo, "README.md"), []byte("initial\nlocal edit\n"), 0o644); err != nil {
		t.Fatalf("edit README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "notes.tmp"), []byte("untracked note\n"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}

	bundle, err := srcApp.ExportThreadHandoff(ctx, thread.Thread.ID)
	if err != nil {
		t.Fatalf("ExportThreadHandoff: %v", err)
	}
	if bundle.UnpushedCommitCount != 1 {
		t.Fatalf("UnpushedCommitCount = %d, want 1", bundle.UnpushedCommitCount)
	}
	if bundle.UncommittedPatch == "" {
		t.Fatalf("expected non-empty UncommittedPatch")
	}
	if len(bundle.UntrackedFiles) != 1 || bundle.UntrackedFiles[0].Path != "notes.tmp" {
		t.Fatalf("unexpected UntrackedFiles: %+v", bundle.UntrackedFiles)
	}
	if bundle.ContextHandoff == nil {
		t.Fatalf("expected portable ContextHandoff")
	}

	// Refuse import when target workspace is dirty.
	dirtyMarker := filepath.Join(dstRepo, "dirty.txt")
	if err := os.WriteFile(dirtyMarker, []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write dirty marker: %v", err)
	}
	if _, err := dstApp.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Bundle:  bundle,
		Project: string(dstProj.ID),
	}); !errors.Is(err, app.ErrDirtyTargetWorkspace) {
		t.Fatalf("expected ErrDirtyTargetWorkspace, got %v", err)
	}
	_ = os.Remove(dirtyMarker)

	original := runGitWithAuthor(t, dstRepo, "rev-parse", "HEAD")
	runGitWithAuthor(t, dstRepo, "switch", "-c", "peer-only")
	runGitWithAuthor(t, dstRepo, "commit", "--allow-empty", "-m", "peer-only work")
	peerCommit := runGitWithAuthor(t, dstRepo, "rev-parse", "HEAD")
	runGitWithAuthor(t, dstRepo, "switch", "-")
	if _, err := dstApp.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Bundle: bundle, Project: string(dstProj.ID), Branch: "peer-only",
	}); err == nil {
		t.Fatal("handoff replaced a divergent branch")
	}
	if got := runGitWithAuthor(t, dstRepo, "rev-parse", "peer-only"); got != peerCommit {
		t.Fatalf("handoff moved peer branch to %s", got)
	}
	if got := runGitWithAuthor(t, dstRepo, "rev-parse", "HEAD"); got != original {
		t.Fatalf("rejected handoff changed checkout to %s", got)
	}

	isolated, err := dstApp.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{Bundle: bundle, Project: string(dstProj.ID), UseWorktree: true})
	if err != nil {
		t.Fatalf("handoff to isolated worktree: %v", err)
	}
	if got := runGitWithAuthor(t, isolated.Thread.WorktreePath, "rev-parse", "HEAD"); got != bundle.HeadSHA {
		t.Fatalf("handoff worktree head = %s, want %s", got, bundle.HeadSHA)
	}
	if got := runGitWithAuthor(t, dstRepo, "rev-parse", "HEAD"); got != original {
		t.Fatalf("isolated handoff changed checkout to %s", got)
	}

	imported, err := dstApp.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Bundle:  bundle,
		Project: string(dstProj.ID),
	})
	if err != nil {
		t.Fatalf("ImportThreadHandoff: %v", err)
	}
	if imported.Thread.ID == "" || imported.Thread.ID == thread.Thread.ID {
		t.Fatalf("expected new target thread ID, got %s", imported.Thread.ID)
	}
	if len(imported.ContextTransfers) == 0 {
		t.Fatalf("expected ContextTransfer on imported thread")
	}
	if got, err := os.ReadFile(filepath.Join(dstRepo, "committed.txt")); err != nil || string(got) != "unpushed commit data\n" {
		t.Fatalf("committed.txt on peer = %q, err=%v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(dstRepo, "README.md")); err != nil || string(got) != "initial\nlocal edit\n" {
		t.Fatalf("README.md on peer = %q, err=%v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(dstRepo, "notes.tmp")); err != nil || string(got) != "untracked note\n" {
		t.Fatalf("notes.tmp on peer = %q, err=%v", string(got), err)
	}
}

func TestPruneNowTraceSummaryAndOTLPExport(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"mock done"}, DelayPerStep: 5 * time.Millisecond})
	a := openMockApp(t, ctx, home, mockAdapter)

	proj, _, err := a.EnsureProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	thread, err := a.CreateThread(ctx, app.CreateThreadInput{ProjectID: proj.ID, Title: "trace-thread"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := a.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: thread.Thread.ID, Type: domain.CmdMessageDispatch},
		Text:        "run a mock turn",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tp, ok, err := a.GetThread(ctx, thread.Thread.ID)
		if err == nil && ok && len(tp.Runs) > 0 && !domain.IsRunActive(tp.Runs[0].Status) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify TraceSummary aggregates runs and threads.
	summary, err := a.TraceSummary(ctx, app.TraceSummaryInput{})
	if err != nil {
		t.Fatalf("TraceSummary: %v", err)
	}
	if summary.TotalRuns < 1 {
		t.Fatalf("unexpected TraceSummary: %+v", summary)
	}

	// Verify OTLP HTTP export posts valid resourceSpans payload to /v1/traces.
	var receivedPath string
	var receivedBody map[string]any
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &receivedBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	exportRes, err := a.ExportTracesOTLP(ctx, app.TraceSummaryInput{}, otlpSrv.URL)
	if err != nil {
		t.Fatalf("ExportTracesOTLP: %v", err)
	}
	if exportRes.ExportedSpans < 1 {
		t.Fatalf("exportRes.ExportedSpans = %d, want >= 1", exportRes.ExportedSpans)
	}
	if receivedPath != "/v1/traces" {
		t.Fatalf("OTLP path = %q, want /v1/traces", receivedPath)
	}
	if _, ok := receivedBody["resourceSpans"]; !ok {
		t.Fatalf("missing resourceSpans in OTLP body: %+v", receivedBody)
	}

	// Verify SQLite pruning of old settled tool payloads.
	st, err := store.Open(ctx, a.Config().EffectiveDBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	oldTime := time.Now().UTC().Add(-30 * 24 * time.Hour)
	oldThreadID := domain.NewThreadID()
	bigOutput := strings.Repeat("x", 16384)
	oldProj := domain.ThreadProjection{
		UpdatedAt: oldTime,
		Thread: domain.AppThread{
			ID:        oldThreadID,
			ProjectID: proj.ID,
			Title:     "old-settled",
			CreatedAt: oldTime,
			UpdatedAt: oldTime,
			SettledAt: &oldTime,
		},
		TurnItems: []domain.TurnItem{
			{
				ID:        domain.NewTurnItemID(),
				ThreadID:  oldThreadID,
				Type:      domain.TurnItemCommandExecution,
				Command:   "cat huge.log",
				Output:    bigOutput,
				Status:    domain.TurnItemStatusCompleted,
				StartedAt: &oldTime,
			},
		},
	}
	if err := st.Projections().Upsert(ctx, oldProj, 1); err != nil {
		t.Fatalf("Projections.Upsert: %v", err)
	}

	pruneRes, err := a.PruneNow(ctx)
	if err != nil {
		t.Fatalf("PruneNow: %v", err)
	}
	if pruneRes.PrunedThreads < 1 || pruneRes.PrunedToolItems < 1 || pruneRes.BytesSaved <= 0 {
		t.Fatalf("expected tool payload pruning, got %+v", pruneRes)
	}

	// Verify DoctorReport surfaces HostHealth and LastPrune.
	report, err := a.Doctor(ctx, false)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if report.Host.CPUCores <= 0 || report.LastPrune == nil {
		t.Fatalf("expected Host and LastPrune in DoctorReport, got %+v", report)
	}
	tuiReport := app.DoctorReportForTUI(report)
	if tuiReport.Host.CPUCores != report.Host.CPUCores || tuiReport.LastPrune == nil || tuiReport.LastPrune.PrunedToolItems != report.LastPrune.PrunedToolItems {
		t.Fatalf("expected DoctorReportForTUI to preserve Host and LastPrune, got %+v", tuiReport)
	}
	if len(tuiReport.HealthIssues) != len(report.HealthIssues) {
		t.Fatalf("expected DoctorReportForTUI to preserve HealthIssues (%v), got %v", report.HealthIssues, tuiReport.HealthIssues)
	}
}

func makeHeavyTraceProjection(
	projectID domain.ProjectID,
	threadID domain.ThreadID,
	baseTime time.Time,
	msgPayload string,
	toolOutput string,
	diffPayload string,
) domain.ThreadProjection {
	runID := domain.NewRunID()
	attemptID := domain.NewRunAttemptID()
	reqAt := baseTime
	startAt := baseTime.Add(50 * time.Millisecond)
	doneAt := baseTime.Add(350 * time.Millisecond)
	toolStart := baseTime.Add(100 * time.Millisecond)
	toolDone := baseTime.Add(220 * time.Millisecond)

	return domain.ThreadProjection{
		UpdatedAt: doneAt,
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projectID,
			Title:              "bench-thread-" + string(threadID),
			ProviderInstanceID: "mock",
			ModelSelection: domain.ModelSelection{
				InstanceID: "mock",
				Model:      "mock-model",
			},
			CreatedAt: reqAt,
			UpdatedAt: doneAt,
		},
		Runs: []domain.Run{{
			ID:                 runID,
			ThreadID:           threadID,
			Ordinal:            1,
			ProviderInstanceID: "mock",
			ModelSelection: domain.ModelSelection{
				InstanceID: "mock",
				Model:      "mock-model",
				Options:    map[string]any{"reasoning": "high"},
			},
			Status:        domain.RunStatusCompleted,
			ExecutedModel: "mock-model-v2",
			RequestedAt:   reqAt,
			StartedAt:     &startAt,
			CompletedAt:   &doneAt,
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
				InputTokens:  1200,
				OutputTokens: 450,
				UpdatedAt:    doneAt,
			},
		}},
		Messages: []domain.ConversationMessage{
			{
				ID:        domain.NewMessageID(),
				ThreadID:  threadID,
				RunID:     &runID,
				Role:      domain.MessageRoleUser,
				Text:      msgPayload,
				CreatedAt: reqAt,
				UpdatedAt: reqAt,
			},
			{
				ID:        domain.NewMessageID(),
				ThreadID:  threadID,
				RunID:     &runID,
				Role:      domain.MessageRoleAssistant,
				Text:      msgPayload,
				CreatedAt: doneAt,
				UpdatedAt: doneAt,
			},
		},
		TurnItems: []domain.TurnItem{
			{
				ID:          domain.NewTurnItemID(),
				ThreadID:    threadID,
				RunID:       &runID,
				Type:        domain.TurnItemCommandExecution,
				Status:      domain.TurnItemStatusCompleted,
				Command:     "go test ./...",
				Output:      toolOutput,
				StartedAt:   &toolStart,
				CompletedAt: &toolDone,
				UpdatedAt:   toolDone,
			},
			{
				ID:          domain.NewTurnItemID(),
				ThreadID:    threadID,
				RunID:       &runID,
				Type:        domain.TurnItemFileChange,
				Status:      domain.TurnItemStatusCompleted,
				FileName:    "internal/app/trace.go",
				DiffStr:     diffPayload,
				StartedAt:   &toolStart,
				CompletedAt: &toolDone,
				UpdatedAt:   toolDone,
			},
		},
		Checkpoints: []domain.Checkpoint{{
			ID:       domain.NewCheckpointID(),
			ThreadID: threadID,
		}},
	}
}

func BenchmarkTraceSummary(b *testing.B) {
	ctx := context.Background()
	home := b.TempDir()
	a, err := app.Open(ctx,
		app.WithHomeDir(home),
		app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		b.Fatalf("app.Open: %v", err)
	}
	b.Cleanup(func() { _ = a.Close(context.Background()) })

	st, err := store.Open(ctx, a.Config().EffectiveDBPath())
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const (
		numProjects = 5
		numThreads  = 200
	)
	projectIDs := make([]domain.ProjectID, numProjects)
	for i := range numProjects {
		projectIDs[i] = domain.ProjectID(fmt.Sprintf("proj_bench_%d", i))
	}

	msgPayload := strings.Repeat("conversation message content ", 512)
	toolOutput := strings.Repeat("command execution output line\n", 1024)
	diffPayload := strings.Repeat("+added line in unified diff\n", 512)
	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	for i := range numThreads {
		pid := projectIDs[i%numProjects]
		tid := domain.ThreadID(fmt.Sprintf("thr_bench_%03d", i))
		ts := anchor.Add(-time.Duration(numThreads-1-i) * time.Hour)
		proj := makeHeavyTraceProjection(pid, tid, ts, msgPayload, toolOutput, diffPayload)
		if err := st.Projections().UpsertWithSearchSync(ctx, proj, int64(i+1), store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
			b.Fatalf("upsert projection %d: %v", i, err)
		}
	}

	recentSince := anchor.Add(-19 * time.Hour)
	targetProject := projectIDs[0]

	b.Run("ProjectFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			sum, err := a.TraceSummary(ctx, app.TraceSummaryInput{ProjectID: targetProject})
			if err != nil {
				b.Fatalf("TraceSummary: %v", err)
			}
			if sum.TotalRuns != numThreads/numProjects {
				b.Fatalf("TotalRuns = %d, want %d", sum.TotalRuns, numThreads/numProjects)
			}
		}
	})

	b.Run("SinceFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			sum, err := a.TraceSummary(ctx, app.TraceSummaryInput{Since: &recentSince})
			if err != nil {
				b.Fatalf("TraceSummary: %v", err)
			}
			if sum.TotalRuns != 20 {
				b.Fatalf("TotalRuns = %d, want 20", sum.TotalRuns)
			}
		}
	})

	b.Run("ProjectAndSinceFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			sum, err := a.TraceSummary(ctx, app.TraceSummaryInput{ProjectID: targetProject, Since: &recentSince})
			if err != nil {
				b.Fatalf("TraceSummary: %v", err)
			}
			if sum.TotalRuns != 4 {
				b.Fatalf("TotalRuns = %d, want 4", sum.TotalRuns)
			}
		}
	})

	b.Run("Unfiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			sum, err := a.TraceSummary(ctx, app.TraceSummaryInput{})
			if err != nil {
				b.Fatalf("TraceSummary: %v", err)
			}
			if sum.TotalRuns != numThreads {
				b.Fatalf("TotalRuns = %d, want %d", sum.TotalRuns, numThreads)
			}
		}
	})
}

func TestTraceSummaryAndOTLPExportFilterParityAndRegression(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	a := openMockApp(t, ctx, home, mockAdapter, app.WithDisableCheckpoints(true))

	st, err := store.Open(ctx, a.Config().EffectiveDBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	since := anchor.Add(-1 * time.Hour)

	projA := domain.NewProjectID()
	projB := domain.NewProjectID()
	bigMsg := strings.Repeat("large conversation body ", 4096)
	bigOut := strings.Repeat("large command stdout\n", 4096)
	bigDiff := strings.Repeat("+large unified diff line\n", 4096)

	thrAMixed := domain.NewThreadID()
	oldRunID := domain.NewRunID()
	oldAttemptID := domain.NewRunAttemptID()
	oldReq := anchor.Add(-3 * time.Hour)
	oldStart := oldReq.Add(20 * time.Millisecond)
	oldDone := oldReq.Add(220 * time.Millisecond)

	newRunID := domain.NewRunID()
	newAttemptID := domain.NewRunAttemptID()
	newReq := anchor.Add(-20 * time.Minute)
	newStart := newReq.Add(40 * time.Millisecond)
	newDone := newReq.Add(340 * time.Millisecond)
	toolStart := newReq.Add(80 * time.Millisecond)
	toolDone := newReq.Add(180 * time.Millisecond)

	mixedProj := domain.ThreadProjection{
		UpdatedAt: newDone,
		Thread: domain.AppThread{
			ID:                 thrAMixed,
			ProjectID:          projA,
			Title:              "mixed-window-thread",
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "model-a"},
			CreatedAt:          oldReq,
			UpdatedAt:          newDone,
		},
		Runs: []domain.Run{
			{
				ID:                 oldRunID,
				ThreadID:           thrAMixed,
				Ordinal:            1,
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "model-a"},
				Status:             domain.RunStatusFailed,
				RequestedAt:        oldReq,
				StartedAt:          &oldStart,
				CompletedAt:        &oldDone,
			},
			{
				ID:                 newRunID,
				ThreadID:           thrAMixed,
				Ordinal:            2,
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "model-a"},
				ExecutedModel:      "model-a-exec",
				Status:             domain.RunStatusCompleted,
				RequestedAt:        newReq,
				StartedAt:          &newStart,
				CompletedAt:        &newDone,
			},
		},
		Attempts: []domain.RunAttempt{
			{ID: oldAttemptID, RunID: oldRunID, Status: domain.RunAttemptStatusFailed},
			{ID: newAttemptID, RunID: newRunID, Status: domain.RunAttemptStatusCompleted},
		},
		ProviderTurns: []domain.ProviderTurn{
			{
				ID:           domain.NewProviderTurnID(),
				RunAttemptID: &oldAttemptID,
				TokenUsage:   &domain.TokenUsage{InputTokens: 100, OutputTokens: 50},
			},
			{
				ID:           domain.NewProviderTurnID(),
				RunAttemptID: &newAttemptID,
				TokenUsage:   &domain.TokenUsage{InputTokens: 500, OutputTokens: 250},
			},
		},
		Messages: []domain.ConversationMessage{
			{ID: domain.NewMessageID(), ThreadID: thrAMixed, RunID: &newRunID, Role: domain.MessageRoleAssistant, Text: bigMsg, CreatedAt: newDone, UpdatedAt: newDone},
		},
		TurnItems: []domain.TurnItem{
			{
				ID:          domain.NewTurnItemID(),
				ThreadID:    thrAMixed,
				RunID:       &oldRunID,
				Type:        domain.TurnItemCommandExecution,
				Status:      domain.TurnItemStatusFailed,
				Output:      bigOut,
				StartedAt:   &oldStart,
				CompletedAt: &oldDone,
				UpdatedAt:   oldDone,
			},
			{
				ID:          domain.NewTurnItemID(),
				ThreadID:    thrAMixed,
				RunID:       &newRunID,
				Type:        domain.TurnItemDynamicTool,
				ToolName:    "custom_tool",
				Status:      domain.TurnItemStatusCompleted,
				Output:      bigOut,
				DiffStr:     bigDiff,
				StartedAt:   &toolStart,
				CompletedAt: &toolDone,
				UpdatedAt:   toolDone,
			},
		},
		Checkpoints: []domain.Checkpoint{{ID: domain.NewCheckpointID(), ThreadID: thrAMixed}},
	}

	thrAOld := domain.NewThreadID()
	oldOnlyProj := makeHeavyTraceProjection(projA, thrAOld, anchor.Add(-5*time.Hour), bigMsg, bigOut, bigDiff)

	thrBNew := domain.NewThreadID()
	projBRecent := makeHeavyTraceProjection(projB, thrBNew, anchor.Add(-10*time.Minute), bigMsg, bigOut, bigDiff)

	allFull := []domain.ThreadProjection{mixedProj, oldOnlyProj, projBRecent}
	for i, p := range allFull {
		if err := st.Projections().UpsertWithSearchSync(ctx, p, int64(i+1), store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
	}

	compareSummary := func(name string, got, want app.TraceSummary) {
		t.Helper()
		got.GeneratedAt = time.Time{}
		want.GeneratedAt = time.Time{}
		got.LocalTraces = nil
		want.LocalTraces = nil
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s TraceSummary mismatch:\ngot:  %+v\nwant: %+v", name, got, want)
		}
	}

	cases := []struct {
		name         string
		in           app.TraceSummaryInput
		expectedFull []domain.ThreadProjection
		wantSpans    int
	}{
		{
			name:         "unfiltered",
			in:           app.TraceSummaryInput{},
			expectedFull: allFull,
			wantSpans:    10,
		},
		{
			name:         "project_A",
			in:           app.TraceSummaryInput{ProjectID: projA},
			expectedFull: []domain.ThreadProjection{mixedProj, oldOnlyProj},
			wantSpans:    7,
		},
		{
			name:         "since",
			in:           app.TraceSummaryInput{Since: &since},
			expectedFull: allFull,
			wantSpans:    5,
		},
		{
			name:         "project_A_and_since",
			in:           app.TraceSummaryInput{ProjectID: projA, Since: &since},
			expectedFull: []domain.ThreadProjection{mixedProj},
			wantSpans:    2,
		},
		{
			name:         "thread_mixed",
			in:           app.TraceSummaryInput{ThreadID: thrAMixed},
			expectedFull: []domain.ThreadProjection{mixedProj},
			wantSpans:    4,
		},
		{
			name:         "thread_mixed_and_since",
			in:           app.TraceSummaryInput{ThreadID: thrAMixed, Since: &since},
			expectedFull: []domain.ThreadProjection{mixedProj},
			wantSpans:    2,
		},
	}

	type otlpPayload struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					TraceID           string `json:"traceId"`
					SpanID            string `json:"spanId"`
					ParentSpanID      string `json:"parentSpanId"`
					Name              string `json:"name"`
					StartTimeUnixNano string `json:"startTimeUnixNano"`
					EndTimeUnixNano   string `json:"endTimeUnixNano"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}

	for _, tc := range cases {
		got, err := a.TraceSummary(ctx, tc.in)
		if err != nil {
			t.Fatalf("%s TraceSummary: %v", tc.name, err)
		}
		want := app.BuildTraceSummary(tc.expectedFull, tc.in.Since)
		compareSummary(tc.name, got, want)

		var payload otlpPayload
		otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &payload)
			w.WriteHeader(http.StatusOK)
		}))
		exportRes, err := a.ExportTracesOTLP(ctx, tc.in, otlpSrv.URL)
		otlpSrv.Close()
		if err != nil {
			t.Fatalf("%s ExportTracesOTLP: %v", tc.name, err)
		}
		if exportRes.ExportedSpans != tc.wantSpans {
			t.Fatalf("%s ExportedSpans = %d, want %d", tc.name, exportRes.ExportedSpans, tc.wantSpans)
		}
		if len(payload.ResourceSpans) != 1 || len(payload.ResourceSpans[0].ScopeSpans) != 1 || len(payload.ResourceSpans[0].ScopeSpans[0].Spans) != tc.wantSpans {
			t.Fatalf("%s unexpected OTLP span count: %+v", tc.name, payload)
		}
	}

	corruptUpdatedOld := anchor.Add(-10 * time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z")
	corruptUpdatedNew := anchor.Add(-5 * time.Minute).UTC().Format("2006-01-02T15:04:05.000000000Z")
	if _, err := st.DB().ExecContext(
		ctx,
		`INSERT INTO thread_projections (
			thread_id, project_id, root_thread_id, status, last_sequence,
			shell_json, projection_json, created_at, updated_at, needs_recovery
		) VALUES
			('thr_corrupt_other_proj', ?, 'thr_corrupt_other_proj', 'completed', 1, '{}', '{corrupt json', ?, ?, 0),
			('thr_corrupt_old_window', ?, 'thr_corrupt_old_window', 'completed', 1, '{}', '{corrupt json', ?, ?, 0)`,
		string(projB), corruptUpdatedNew, corruptUpdatedNew,
		string(projA), corruptUpdatedOld, corruptUpdatedOld,
	); err != nil {
		t.Fatalf("insert corrupt sentinel rows: %v", err)
	}

	slimOnlyJSON := fmt.Sprintf(`{
		"thread": {"id": "thr_slim_only", "projectId": %q},
		"runs": [{"id": "run_slim", "providerInstanceId": "mock", "modelSelection": {"model": "m1"}, "status": "completed", "requestedAt": %q, "startedAt": %q, "completedAt": %q}],
		"messages": "non-array-payload-that-fails-full-domain-unmarshal",
		"checkpoints": 12345
	}`, string(projA), newReq.Format(time.RFC3339Nano), newStart.Format(time.RFC3339Nano), newDone.Format(time.RFC3339Nano))
	if _, err := st.DB().ExecContext(
		ctx,
		`INSERT INTO thread_projections (
			thread_id, project_id, root_thread_id, status, last_sequence,
			shell_json, projection_json, created_at, updated_at, needs_recovery
		) VALUES ('thr_slim_only', ?, 'thr_slim_only', 'completed', 1, '{}', ?, ?, ?, 0)`,
		string(projA), slimOnlyJSON, corruptUpdatedNew, corruptUpdatedNew,
	); err != nil {
		t.Fatalf("insert slim-only sentinel row: %v", err)
	}

	regSum, err := a.TraceSummary(ctx, app.TraceSummaryInput{ProjectID: projA, Since: &since})
	if err != nil {
		t.Fatalf("regression: TraceSummary scanned out-of-project/out-of-window rows or decoded full domain.ThreadProjection: %v", err)
	}
	if regSum.TotalRuns != 2 {
		t.Fatalf("regression TotalRuns = %d, want 2", regSum.TotalRuns)
	}

	regSingle, err := a.TraceSummary(ctx, app.TraceSummaryInput{ThreadID: "thr_slim_only"})
	if err != nil {
		t.Fatalf("regression: single-thread TraceSummary decoded full domain.ThreadProjection: %v", err)
	}
	if regSingle.TotalRuns != 1 {
		t.Fatalf("regression single TotalRuns = %d, want 1", regSingle.TotalRuns)
	}
}

func TestPruneNowReclaimsFreelistPagesAndReportsStorageMetrics(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	a := openMockApp(t, ctx, home, mockAdapter)

	proj, _, err := a.EnsureProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	st, err := store.Open(ctx, a.Config().EffectiveDBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	oldTime := time.Now().UTC().Add(-30 * 24 * time.Hour)
	bigOutput := strings.Repeat("z", 64*1024)
	for i := range 6 {
		tid := domain.NewThreadID()
		oldProj := domain.ThreadProjection{
			UpdatedAt: oldTime,
			Thread: domain.AppThread{
				ID:        tid,
				ProjectID: proj.ID,
				Title:     fmt.Sprintf("old-settled-%d", i),
				CreatedAt: oldTime,
				UpdatedAt: oldTime,
				SettledAt: &oldTime,
			},
			TurnItems: []domain.TurnItem{
				{
					ID:        domain.NewTurnItemID(),
					ThreadID:  tid,
					Type:      domain.TurnItemCommandExecution,
					Command:   "cat huge.log",
					Output:    bigOutput,
					Status:    domain.TurnItemStatusCompleted,
					StartedAt: &oldTime,
				},
			},
		}
		if err := st.Projections().Upsert(ctx, oldProj, 1); err != nil {
			t.Fatalf("Projections.Upsert: %v", err)
		}
	}

	pruneRes, err := a.PruneNow(ctx)
	if err != nil {
		t.Fatalf("PruneNow: %v", err)
	}
	if pruneRes.AutoVacuum != "incremental" {
		t.Fatalf("PruneResult.AutoVacuum = %q, want incremental", pruneRes.AutoVacuum)
	}
	if pruneRes.PagesReclaimed <= 0 {
		t.Fatalf("expected PagesReclaimed > 0 after pruning large tool payloads, got %+v", pruneRes)
	}

	report, err := a.Doctor(ctx, false)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if report.AutoVacuum != "incremental" || report.OfflineCompactionNeeded {
		t.Fatalf("unexpected Doctor storage stats: %+v", report)
	}
	if report.LastPrune == nil || report.LastPrune.PagesReclaimed != pruneRes.PagesReclaimed {
		t.Fatalf("expected LastPrune to include PagesReclaimed=%d, got %+v", pruneRes.PagesReclaimed, report.LastPrune)
	}
}

func TestDoctorLegacyDatabaseRefusesOnlineFullVacuumAndOfflineCompactConvertsIt(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	dbPath := config.DefaultConfig(home).EffectiveDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	if _, err := raw.ExecContext(ctx, "PRAGMA auto_vacuum = NONE; PRAGMA journal_mode = WAL; CREATE TABLE legacy_bloat (id INTEGER PRIMARY KEY, body TEXT);"); err != nil {
		_ = raw.Close()
		t.Fatalf("init legacy db: %v", err)
	}
	payload := strings.Repeat("b", 4096)
	for range 120 {
		if _, err := raw.ExecContext(ctx, "INSERT INTO legacy_bloat (body) VALUES (?)", payload); err != nil {
			_ = raw.Close()
			t.Fatalf("insert legacy bloat: %v", err)
		}
	}
	if _, err := raw.ExecContext(ctx, "DELETE FROM legacy_bloat"); err != nil {
		_ = raw.Close()
		t.Fatalf("delete legacy bloat: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	a, err := app.Open(ctx, app.WithHomeDir(home), app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("app.Open legacy: %v", err)
	}

	fixed, err := a.Doctor(ctx, true)
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("Doctor --fix on legacy DB: %v", err)
	}
	if fixed.AutoVacuum != "none" || !fixed.OfflineCompactionNeeded {
		_ = a.Close(ctx)
		t.Fatalf("expected legacy DB to report autoVacuum=none and offlineCompactionNeeded=true, got %+v", fixed)
	}
	if fixed.Fix.Vacuumed || !fixed.Fix.OfflineCompactionNeeded {
		_ = a.Close(ctx)
		t.Fatalf("expected online Doctor --fix to refuse full VACUUM on legacy DB, got %+v", fixed.Fix)
	}

	// Offline compaction must fail fast while App holds the database lock.
	if _, err := app.CompactDatabaseOffline(ctx, dbPath, store.CompactOptions{}); !errors.Is(err, app.ErrHomeInUse) {
		_ = a.Close(ctx)
		t.Fatalf("expected ErrHomeInUse while App is open, got %v", err)
	}

	if err := a.Close(ctx); err != nil {
		t.Fatalf("app.Close: %v", err)
	}

	compactRes, err := app.CompactDatabaseOffline(ctx, dbPath, store.CompactOptions{})
	if err != nil {
		t.Fatalf("CompactDatabaseOffline: %v", err)
	}
	if compactRes.AutoVacuumBefore != "none" || compactRes.AutoVacuumAfter != "incremental" {
		t.Fatalf("unexpected compaction result: %+v", compactRes)
	}
	if compactRes.PagesReclaimed <= 0 {
		t.Fatalf("expected PagesReclaimed > 0, got %+v", compactRes)
	}
}
