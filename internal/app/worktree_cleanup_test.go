package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func initCleanupTestRepo(t *testing.T, dir string) string {
	t.Helper()
	check.NoError(t, os.MkdirAll(dir, 0o755), "mkdir repo")
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	git("init")
	git("config", "user.name", "Cleanup Test")
	git("config", "user.email", "cleanup@test.local")
	check.NoError(t, os.WriteFile(filepath.Join(dir, "main.txt"), []byte("v1\n"), 0o644), "write main.txt")
	git("add", ".")
	git("commit", "-m", "initial")
	return dir
}

func waitForWorktreeRemoval(t *testing.T, path string, wantRemoved bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err := os.Stat(path)
		removed := os.IsNotExist(err)
		if removed == wantRemoved {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_, err := os.Stat(path)
	t.Fatalf("worktree %s removed=%v, want %v", path, os.IsNotExist(err), wantRemoved)
}

func TestWorktreeCleanupSweeperTriggersDirtyProtectionAndDoctor(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := initCleanupTestRepo(t, filepath.Join(t.TempDir(), "repo"))
	cfg := config.DefaultConfig(home)
	cfg.WorktreeCleanup.CleanSettled = new(true)
	cfg.WorktreeCleanup.CleanMergedPR = new(true)
	cfg.WorktreeCleanup.ProtectDirty = new(true)
	check.NoError(t, config.Save(cfg), "Save config")

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.RegisterProject(ctx, repo, "CleanupRepo")
	check.NoError(t, err, "RegisterProject")

	newWTThread := func(title string) domain.ThreadProjection {
		tp, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          title,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			CreateWorktree: true,
		})
		check.NoError(t, err, "CreateThread "+title)
		return tp
	}

	cleanSettled := newWTThread("clean settled")
	cleanMergedPR := newWTThread("clean merged pr")
	dirtySettled := newWTThread("dirty settled")
	unpushedSettled := newWTThread("unpushed settled")
	activeThread := newWTThread("active thread")

	// Settle cleanSettled, dirtySettled, and unpushedSettled.
	for _, tid := range []domain.ThreadID{cleanSettled.Thread.ID, dirtySettled.Thread.ID, unpushedSettled.Thread.ID} {
		_, err := a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
			Settled:     true,
		})
		check.NoError(t, err, "settle thread")
	}

	// Link merged PR to cleanMergedPR.
	merged := domain.PullRequestStateMerged
	mergedAt := time.Now().UTC().Add(time.Second)
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, cleanMergedPR.Thread.ID, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 99, State: &merged, MergedAt: &mergedAt,
	}), "UpsertPullRequest")

	// Make dirtySettled have an uncommitted file.
	check.NoError(t, os.WriteFile(filepath.Join(dirtySettled.Thread.WorktreePath, "wip.txt"), []byte("uncommitted\n"), 0o644), "write wip")

	// Make unpushedSettled have a local unpushed commit.
	check.NoError(t, os.WriteFile(filepath.Join(unpushedSettled.Thread.WorktreePath, "local.txt"), []byte("local commit\n"), 0o644), "write local")
	cmd := exec.Command("git", "add", "local.txt")
	cmd.Dir = unpushedSettled.Thread.WorktreePath
	check.NoError(t, cmd.Run(), "git add")
	cmd = exec.Command("git", "commit", "-m", "unpushed")
	cmd.Dir = unpushedSettled.Thread.WorktreePath
	check.NoError(t, cmd.Run(), "git commit")

	initial, err := a.SweepWorktreesOnce(ctx)
	check.NoError(t, err, "sweep before opt-in")
	if initial.Enqueued != 0 {
		t.Fatalf("cleanup enqueued %d worktrees before opt-in", initial.Enqueued)
	}
	_, err = a.ConfigureProject(ctx, project.ID, ProjectConfigPatch{CleanupEnabled: new(true)})
	check.NoError(t, err, "enable project cleanup")
	report, err := a.SweepWorktreesOnce(ctx)
	check.NoError(t, err, "SweepWorktreesOnce")
	if report.Enqueued < 2 {
		t.Fatalf("expected at least 2 cleanup effects enqueued, got %+v", report)
	}

	waitForWorktreeRemoval(t, cleanSettled.Thread.WorktreePath, true)
	waitForWorktreeRemoval(t, cleanMergedPR.Thread.WorktreePath, true)

	// Give the outbox worker a moment to finish processing the protected threads as well.
	time.Sleep(150 * time.Millisecond)

	waitForWorktreeRemoval(t, dirtySettled.Thread.WorktreePath, false)
	waitForWorktreeRemoval(t, unpushedSettled.Thread.WorktreePath, false)
	waitForWorktreeRemoval(t, activeThread.Thread.WorktreePath, false)

	// Verify WorktreeCleanedAt was recorded for cleaned threads.
	cleanedProj, ok, err := a.Store().Projections().Get(ctx, cleanSettled.Thread.ID)
	check.NoError(t, err, "Get cleanSettled")
	if !ok || cleanedProj.Thread.WorktreeCleanedAt == nil {
		t.Fatalf("expected WorktreeCleanedAt set on cleanSettled, got %+v", cleanedProj.Thread)
	}

	// Verify doctor --fix remains compatible after cleanup sweep.
	docReport, err := a.Doctor(ctx, true)
	check.NoError(t, err, "Doctor --fix")
	if !docReport.Healthy || !docReport.Fix.Applied {
		t.Fatalf("expected healthy doctor --fix report, got %+v", docReport)
	}
}

func TestWorktreeCleanupSweeperOrphanDiscoveryAndSafety(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := initCleanupTestRepo(t, filepath.Join(t.TempDir(), "repo"))
	worktreeBase := filepath.Join(t.TempDir(), "worktree-base")
	check.NoError(t, os.MkdirAll(worktreeBase, 0o755), "mkdir worktree base")

	cfg := config.DefaultConfig(home)
	cfg.WorktreeCleanup.ProtectDirty = new(true)
	check.NoError(t, config.Save(cfg), "Save config")

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.RegisterProject(ctx, repo, "OrphanRepo")
	check.NoError(t, err, "RegisterProject")
	_, err = a.ConfigureProject(ctx, project.ID, ProjectConfigPatch{
		CleanupEnabled:  new(true),
		WorktreeBaseDir: &worktreeBase,
	})
	check.NoError(t, err, "ConfigureProject")

	tracked, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "tracked thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	check.NoError(t, err, "CreateThread tracked")

	cleanOrphan := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "orphan-clean-branch", cleanOrphan)
	check.NoError(t, err, "CreateWorktree cleanOrphan")

	dirtyOrphan := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "orphan-dirty-branch", dirtyOrphan)
	check.NoError(t, err, "CreateWorktree dirtyOrphan")
	check.NoError(t, os.WriteFile(filepath.Join(dirtyOrphan, "wip.txt"), []byte("dirty\n"), 0o644), "write dirty orphan")

	pausedOrphan := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "orphan-paused-branch", pausedOrphan)
	check.NoError(t, err, "CreateWorktree pausedOrphan")
	pausedDirs, err := checkpoint.ResolveRepoMetadataDirs(ctx, pausedOrphan)
	check.NoError(t, err, "ResolveRepoMetadataDirs pausedOrphan")
	check.NoError(t, os.MkdirAll(filepath.Join(pausedDirs.GitDir, "rebase-merge"), 0o755), "create paused state")

	nestedOrphan := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "orphan-nested-branch", nestedOrphan)
	check.NoError(t, err, "CreateWorktree nestedOrphan")
	_ = initCleanupTestRepo(t, filepath.Join(nestedOrphan, "nested-child"))

	userWorktree := filepath.Join(worktreeBase, "my-work")
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "user-branch", userWorktree)
	check.NoError(t, err, "create unrelated worktree")
	unrelated := initCleanupTestRepo(t, filepath.Join(t.TempDir(), "unrelated"))
	otherWorktree := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, unrelated, "", "other-branch", otherWorktree)
	check.NoError(t, err, "create other repository worktree")
	ignored := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "ignored-branch", ignored)
	check.NoError(t, err, "create worktree with ignored data")
	check.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("private.txt\n"), 0o600), "exclude private file")
	check.NoError(t, os.WriteFile(filepath.Join(ignored, "private.txt"), []byte("private\n"), 0o600), "write private file")

	outsideWT := filepath.Join(t.TempDir(), "outside-wt")
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "outside-branch", outsideWT)
	check.NoError(t, err, "CreateWorktree outsideWT")
	check.NoError(t, os.Symlink(outsideWT, filepath.Join(worktreeBase, "symlink-orphan")), "symlink outside worktree")

	report, err := a.SweepWorktreesOnce(ctx)
	check.NoError(t, err, "SweepWorktreesOnce")
	if report.OrphansFound != 6 {
		t.Fatalf("expected 6 orphans found, got %+v", report)
	}
	if report.OrphansCleaned != 1 {
		t.Fatalf("expected 1 orphan cleaned, got %+v", report)
	}

	waitForWorktreeRemoval(t, cleanOrphan, true)
	waitForWorktreeRemoval(t, dirtyOrphan, false)
	waitForWorktreeRemoval(t, pausedOrphan, false)
	waitForWorktreeRemoval(t, nestedOrphan, false)
	waitForWorktreeRemoval(t, tracked.Thread.WorktreePath, false)
	waitForWorktreeRemoval(t, outsideWT, false)
	waitForWorktreeRemoval(t, userWorktree, false)
	waitForWorktreeRemoval(t, otherWorktree, false)
	waitForWorktreeRemoval(t, ignored, false)
}
