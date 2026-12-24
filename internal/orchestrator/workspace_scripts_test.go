package orchestrator_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@local"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "skip.txt"), []byte("skip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	return dir
}

func openTestEngine(t *testing.T) (*orchestrator.Engine, *mock.Adapter) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	adapter := mock.New(mock.WithInstanceID("mock"))
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register mock adapter: %v", err)
	}
	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
		DisableCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng, adapter
}

func TestRepoScriptsTrustAsyncAndStopOnSettle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix sh and signals")
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	markerDir := t.TempDir()
	syncMarker := filepath.Join(markerDir, "sync.done")
	pidFile := filepath.Join(markerDir, "watcher.pid")
	settleMarker := filepath.Join(markerDir, "settle.done")

	repoTOML := fmt.Sprintf(`
[[scripts]]
name = "bootstrap"
command = "printf ok > '%s'"
setup = true

[[scripts]]
name = "watcher"
command = "echo $$ > '%s'; sleep 60"
setup = true
async = true
stop_on_settle = true

[[scripts]]
name = "cleanup"
command = "printf settled > '%s'"
settle = true
`, syncMarker, pidFile, settleMarker)
	if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(repoTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, adapter := openTestEngine(t)
	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "Repo Scripts",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	// 1. Untrusted repo scripts must block worktree preparation without executing.
	untrustedThread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Untrusted Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		CreateWorktree:  true,
		RunSetupScripts: true,
		InitialMessage:  &domain.InitialMessageInput{Text: "hello"},
	})
	if err != nil {
		t.Fatalf("CreateThread untrusted: %v", err)
	}
	failedProj, err := eng.Threads.WaitForCondition(ctx, untrustedThread.Thread.ID, func(p domain.ThreadProjection) bool {
		return len(p.Runs) > 0 && domain.IsRunTerminal(p.Runs[0].Status)
	})
	if err != nil {
		t.Fatalf("WaitForCondition untrusted: %v", err)
	}
	if failedProj.Runs[0].Status != domain.RunStatusFailed {
		t.Fatalf("expected failed run for untrusted repo scripts, got %s", failedProj.Runs[0].Status)
	}
	foundTrustErr := false
	for _, it := range failedProj.TurnItems {
		if it.Failure != nil && strings.Contains(it.Failure.Message, "xocode project trust") {
			foundTrustErr = true
			break
		}
	}
	if !foundTrustErr {
		t.Fatalf("expected actionable trust error in turn items, got %+v", failedProj.TurnItems)
	}
	if _, err := os.Stat(syncMarker); !os.IsNotExist(err) {
		t.Fatal("untrusted sync setup script executed unexpectedly")
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatal("untrusted async setup script executed unexpectedly")
	}

	// 2. Trust the script hash in SQLite and verify sync + async setup + stopOnSettle + settle script.
	_, repoHash, found, err := config.LoadRepoConfig(repoDir)
	if err != nil || !found || repoHash == "" {
		t.Fatalf("LoadRepoConfig: found=%v hash=%q err=%v", found, repoHash, err)
	}
	_, err = eng.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.TrustedRepoScripts = &domain.RepoScriptTrust{
			ScriptsHash: repoHash,
			TrustedAt:   time.Now().UTC(),
		}
		return nil
	})
	if err != nil {
		t.Fatalf("trust project: %v", err)
	}

	trustedThread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Trusted Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		CreateWorktree:  true,
		RunSetupScripts: true,
		InitialMessage:  &domain.InitialMessageInput{Text: "run after async setup"},
	})
	if err != nil {
		t.Fatalf("CreateThread trusted: %v", err)
	}

	// The first turn must complete quickly even though watcher sleeps 60s.
	completedProj, err := eng.Threads.WaitForCondition(ctx, trustedThread.Thread.ID, func(p domain.ThreadProjection) bool {
		return len(p.Runs) > 0 && domain.IsRunTerminal(p.Runs[0].Status)
	})
	if err != nil {
		t.Fatalf("WaitForCondition trusted: %v", err)
	}
	if completedProj.Runs[0].Status != domain.RunStatusCompleted {
		t.Fatalf("expected completed run after trusting scripts, got %s", completedProj.Runs[0].Status)
	}
	if _, err := os.Stat(syncMarker); err != nil {
		t.Fatalf("expected sync setup marker: %v", err)
	}

	var watcherPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil && pid > 0 {
				watcherPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if watcherPID == 0 {
		t.Fatal("async watcher did not write its PID")
	}
	if err := syscall.Kill(watcherPID, 0); err != nil {
		t.Fatalf("expected async watcher pid %d to still be running before settle: %v", watcherPID, err)
	}

	// Settle the thread and verify watcher process group is stopped and settle script runs.
	receipt, err := eng.Dispatch(ctx, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(trustedThread.Thread.ID, domain.CmdThreadSettleSet),
		Settled:     true,
	})
	if err != nil {
		t.Fatalf("settle thread: %v", err)
	}
	if err := eng.WaitForCommandEffects(ctx, receipt.CommandID); err != nil {
		t.Fatalf("WaitForCommandEffects settle: %v", err)
	}
	if err := syscall.Kill(watcherPID, 0); err == nil {
		t.Fatalf("expected StopOnSettle watcher pid %d to be terminated after settle", watcherPID)
	}
	data, err := os.ReadFile(settleMarker)
	if err != nil || string(data) != "settled" {
		t.Fatalf("expected settle marker with 'settled', got %q err=%v", string(data), err)
	}
}

func TestWorktreeSparseCheckoutFromRepoConfig(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, ".xocode-sparse"), []byte("keep.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("worktree_sparse_patterns_path = \".xocode-sparse\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, adapter := openTestEngine(t)
	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "Sparse Repo",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	created, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Sparse Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		CreateWorktree:  true,
		RunSetupScripts: false,
	})
	if err != nil {
		t.Fatalf("CreateThread sparse: %v", err)
	}
	if _, err := os.Stat(filepath.Join(created.Thread.WorktreePath, "keep.txt")); err != nil {
		t.Fatalf("expected keep.txt in sparse worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(created.Thread.WorktreePath, "docs", "skip.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected docs/skip.txt to be excluded from sparse worktree, got err=%v", err)
	}
}
