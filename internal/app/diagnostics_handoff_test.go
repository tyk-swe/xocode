package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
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
