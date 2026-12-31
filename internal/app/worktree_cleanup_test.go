package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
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

	last := a.worktreeCleanup.LastReport()
	if last == nil || last.RanAt.IsZero() {
		t.Fatalf("expected LastReport with RanAt after sweep, got %+v", last)
	}
	if last.OrphansFound != 6 || last.OrphansCleaned != 1 {
		t.Fatalf("unexpected LastReport orphan counts: %+v", last)
	}
	ignoredCanon, err := checkpoint.CanonicalizePath(ignored)
	check.NoError(t, err, "canonicalize ignored orphan")
	foundIgnoredReason := false
	for _, orphan := range last.Orphans {
		if orphan.Path == ignoredCanon {
			if orphan.Cleaned || orphan.Reason != "contains gitignored files" {
				t.Fatalf("expected ignored orphan reason %q, got %+v", "contains gitignored files", orphan)
			}
			foundIgnoredReason = true
		}
	}
	if !foundIgnoredReason {
		t.Fatalf("expected ignored orphan %s in LastReport: %+v", ignoredCanon, last.Orphans)
	}

	docReport, err := a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor(false)")
	if docReport.LastWorktreeCleanup == nil || docReport.LastWorktreeCleanup.OrphansFound != 6 {
		t.Fatalf("expected DoctorReport.LastWorktreeCleanup populated, got %+v", docReport.LastWorktreeCleanup)
	}
	tuiReport := DoctorReportForTUI(docReport)
	if tuiReport.LastWorktreeCleanup == nil || len(tuiReport.LastWorktreeCleanup.Orphans) != len(docReport.LastWorktreeCleanup.Orphans) {
		t.Fatalf("expected DoctorReportForTUI to preserve LastWorktreeCleanup, got %+v", tuiReport.LastWorktreeCleanup)
	}

	secondCleanOrphan := filepath.Join(worktreeBase, string(domain.NewThreadID()))
	_, err = checkpoint.CreateWorktree(ctx, repo, "", "orphan-clean-branch-2", secondCleanOrphan)
	check.NoError(t, err, "CreateWorktree secondCleanOrphan")

	fixReport, err := a.Doctor(ctx, true)
	check.NoError(t, err, "Doctor(true)")
	if fixReport.Fix.CleanedOrphanWorktrees != 1 || fixReport.Fix.SkippedOrphanWorktrees != 5 {
		t.Fatalf("expected Doctor --fix to clean 1 and skip 5 orphans, got %+v", fixReport.Fix)
	}
	waitForWorktreeRemoval(t, secondCleanOrphan, true)
}

func setupWorktreeCleanupSweepFixture(
	tb testing.TB,
	ineligibleCount int,
	eligibleCount int,
	messagesPerThread int,
	turnItemsPerThread int,
) *worktreeCleanupSweeper {
	tb.Helper()
	ctx := context.Background()

	st, err := store.Open(ctx, filepath.Join(tb.TempDir(), "state.db"))
	if err != nil {
		tb.Fatalf("store.Open: %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	engine, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:    st,
		Registry: provider.NewRegistry(),
	})
	if err != nil {
		tb.Fatalf("orchestrator.NewEngine: %v", err)
	}

	now := time.Now().UTC()
	project := domain.Project{
		ID:            domain.NewProjectID(),
		Title:         "SweepFixture",
		WorkspaceRoot: tb.TempDir(),
		CreatedAt:     now.Add(-48 * time.Hour),
		UpdatedAt:     now.Add(-48 * time.Hour),
		WorktreeCleanup: &domain.WorktreeCleanupPolicy{
			Enabled: new(true),
		},
	}
	if err := st.Projects().Upsert(ctx, project); err != nil {
		tb.Fatalf("Projects.Upsert: %v", err)
	}

	msgPayload := strings.Repeat("assistant message payload line with realistic coding context\n", 16)
	itemOutput := strings.Repeat("diff --git a/internal/app/worktree_cleanup.go b/internal/app/worktree_cleanup.go\n", 24)

	buildPayload := func(threadID domain.ThreadID, ts time.Time) ([]domain.ConversationMessage, []domain.TurnItem) {
		messages := make([]domain.ConversationMessage, messagesPerThread)
		for i := range messages {
			role := domain.MessageRoleAssistant
			if i%2 == 0 {
				role = domain.MessageRoleUser
			}
			messages[i] = domain.ConversationMessage{
				ID:             domain.NewMessageID(),
				ThreadID:       threadID,
				Role:           role,
				Text:           fmt.Sprintf("turn %d: %s", i, msgPayload),
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceTUI,
				CreatedAt:      ts,
				UpdatedAt:      ts,
			}
		}
		items := make([]domain.TurnItem, turnItemsPerThread)
		for i := range items {
			items[i] = domain.TurnItem{
				ID:        domain.TurnItemID(fmt.Sprintf("itm_%s_%d", threadID, i)),
				Type:      domain.TurnItemCommandExecution,
				ThreadID:  threadID,
				Ordinal:   i + 1,
				Status:    domain.TurnItemStatusCompleted,
				Command:   fmt.Sprintf("go test ./internal/pkg%d", i),
				Output:    itemOutput,
				DiffStr:   itemOutput,
				UpdatedAt: ts,
			}
		}
		return messages, items
	}

	worktreeRoot := tb.TempDir()
	for i := range ineligibleCount {
		tid := domain.NewThreadID()
		ts := now.Add(-time.Hour)
		messages, items := buildPayload(tid, ts)
		thread := domain.AppThread{
			ID:                 tid,
			ProjectID:          project.ID,
			Title:              fmt.Sprintf("ineligible-%d", i),
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			WorktreePath:       filepath.Join(worktreeRoot, string(tid)),
			WorktreeOwned:      true,
			CreatedAt:          ts,
			UpdatedAt:          ts,
		}
		var runs []domain.Run
		switch i % 5 {
		case 0:
			pinnedAt := ts
			thread.PinnedAt = &pinnedAt
			settledAt := ts
			thread.SettledAt = &settledAt
		case 1:
			thread.WorktreeOwned = false
			settledAt := ts
			thread.SettledAt = &settledAt
		case 2:
			settledAt := ts
			thread.SettledAt = &settledAt
			runs = []domain.Run{{
				ID:          domain.NewRunID(),
				ThreadID:    tid,
				Ordinal:     1,
				Status:      domain.RunStatusRunning,
				RequestedAt: ts,
			}}
		case 3:
			settledAt := ts
			thread.SettledAt = &settledAt
			runs = []domain.Run{{
				ID:          domain.NewRunID(),
				ThreadID:    tid,
				Ordinal:     1,
				Status:      domain.RunStatusQueued,
				RequestedAt: ts,
			}}
		case 4:
		}
		proj := domain.ThreadProjection{
			Thread:    thread,
			Runs:      runs,
			Messages:  messages,
			TurnItems: items,
			UpdatedAt: ts,
		}
		if err := st.Projections().Upsert(ctx, proj, 1); err != nil {
			tb.Fatalf("Projections.Upsert ineligible %d: %v", i, err)
		}
	}

	for i := range eligibleCount {
		tid := domain.NewThreadID()
		ts := now.Add(-2 * time.Hour)
		settledAt := ts
		messages, items := buildPayload(tid, ts)
		proj := domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          project.ID,
				Title:              fmt.Sprintf("eligible-%d", i),
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
				WorktreePath:       filepath.Join(worktreeRoot, string(tid)),
				WorktreeOwned:      true,
				SettledAt:          &settledAt,
				CreatedAt:          ts,
				UpdatedAt:          ts,
			},
			Messages:  messages,
			TurnItems: items,
			UpdatedAt: ts,
		}
		if err := st.Projections().Upsert(ctx, proj, 1); err != nil {
			tb.Fatalf("Projections.Upsert eligible %d: %v", i, err)
		}
	}

	rules := config.WorktreeCleanupConfig{
		Enabled:       new(true),
		CleanSettled:  new(true),
		CleanMergedPR: new(true),
		ProtectDirty:  new(true),
	}
	return newWorktreeCleanupSweeper(st, engine, nil, rules)
}

func TestWorktreeCleanupSweeperSkipsProjectionDecodeForIneligibleThreads(t *testing.T) {
	ctx := context.Background()
	const (
		ineligibleCount = 5
		eligibleCount   = 2
	)
	sweeper := setupWorktreeCleanupSweepFixture(t, ineligibleCount, eligibleCount, 0, 0)
	load := sweeper.loadProjection
	var loads int
	sweeper.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
		loads++
		return load(ctx, id)
	}

	report := sweeper.sweepOnce(ctx)
	if report.Evaluated != ineligibleCount+eligibleCount {
		t.Fatalf("report.Evaluated = %d, want %d", report.Evaluated, ineligibleCount+eligibleCount)
	}
	if report.Enqueued != eligibleCount {
		t.Fatalf("report.Enqueued = %d, want %d", report.Enqueued, eligibleCount)
	}
	if loads != eligibleCount {
		t.Fatalf("loaded %d full projections for %d eligible threads", loads, eligibleCount)
	}
}

func writeSparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	check.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "mkdir "+path)
	f, err := os.Create(path)
	check.NoError(t, err, "create "+path)
	check.NoError(t, f.Truncate(size), "truncate "+path)
	check.NoError(t, f.Close(), "close "+path)
}

func TestWorktreeCleanupReclaimsRebuildableCachesAndPrunesCoWCache(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := initCleanupTestRepo(t, filepath.Join(t.TempDir(), "repo"))
	check.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n"), 0o644), "write .gitignore")
	cmd := exec.Command("git", "add", ".gitignore")
	cmd.Dir = repo
	check.NoError(t, cmd.Run(), "git add .gitignore")
	cmd = exec.Command("git", "commit", "-m", "ignore node_modules")
	cmd.Dir = repo
	check.NoError(t, cmd.Run(), "git commit .gitignore")

	cfg := config.DefaultConfig(home)
	cfg.WorktreeCleanup.CleanSettled = new(true)
	cfg.WorktreeCleanup.ProtectDirty = new(true)
	check.NoError(t, config.Save(cfg), "Save config")

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.RegisterProject(ctx, repo, "CacheReclaimRepo")
	check.NoError(t, err, "RegisterProject")
	_, err = a.ConfigureProject(ctx, project.ID, ProjectConfigPatch{CleanupEnabled: new(true)})
	check.NoError(t, err, "ConfigureProject")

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

	const (
		overThreshold  = checkpoint.RebuildableCacheMinBytes + 1024*1024
		underThreshold = checkpoint.RebuildableCacheMinBytes - 1024*1024
	)

	// 1. Kept pinned worktree with a merged PR (kept because pinned) and various cache candidates.
	keptIdle := newWTThread("kept pinned merged-pr")
	_, err = a.Engine().Dispatch(ctx, domain.ThreadPinSetCommand{
		BaseCommand: domain.NewBaseCommand(keptIdle.Thread.ID, domain.CmdThreadPinSet),
		Pinned:      true,
	})
	check.NoError(t, err, "pin keptIdle")
	merged := domain.PullRequestStateMerged
	mergedAt := time.Now().UTC().Add(time.Second)
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, keptIdle.Thread.ID, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 101, State: &merged, MergedAt: &mergedAt,
	}), "UpsertPullRequest keptIdle")

	largeNodeModules := filepath.Join(keptIdle.Thread.WorktreePath, "node_modules")
	writeSparseFile(t, filepath.Join(largeNodeModules, "pkg.bin"), overThreshold)

	largeTaggedCache := filepath.Join(keptIdle.Thread.WorktreePath, ".cache-large")
	check.NoError(t, os.MkdirAll(largeTaggedCache, 0o755), "mkdir largeTaggedCache")
	check.NoError(t, os.WriteFile(filepath.Join(largeTaggedCache, checkpoint.CacheDirTagFileName), []byte(checkpoint.CacheDirTagSignature+"\n# test cache\n"), 0o644), "write CACHEDIR.TAG")
	writeSparseFile(t, filepath.Join(largeTaggedCache, "data.bin"), overThreshold)

	smallTaggedCache := filepath.Join(keptIdle.Thread.WorktreePath, ".cache-small")
	check.NoError(t, os.MkdirAll(smallTaggedCache, 0o755), "mkdir smallTaggedCache")
	check.NoError(t, os.WriteFile(filepath.Join(smallTaggedCache, checkpoint.CacheDirTagFileName), []byte(checkpoint.CacheDirTagSignature+"\n"), 0o644), "write small CACHEDIR.TAG")
	writeSparseFile(t, filepath.Join(smallTaggedCache, "data.bin"), underThreshold)

	trackedTaggedCache := filepath.Join(keptIdle.Thread.WorktreePath, ".cache-tracked")
	check.NoError(t, os.MkdirAll(trackedTaggedCache, 0o755), "mkdir trackedTaggedCache")
	check.NoError(t, os.WriteFile(filepath.Join(trackedTaggedCache, checkpoint.CacheDirTagFileName), []byte(checkpoint.CacheDirTagSignature+"\n"), 0o644), "write tracked CACHEDIR.TAG")
	check.NoError(t, os.WriteFile(filepath.Join(trackedTaggedCache, "tracked.txt"), []byte("keep me\n"), 0o644), "write tracked.txt")
	cmd = exec.Command("git", "add", ".cache-tracked/tracked.txt")
	cmd.Dir = keptIdle.Thread.WorktreePath
	check.NoError(t, cmd.Run(), "git add tracked.txt")
	writeSparseFile(t, filepath.Join(trackedTaggedCache, "big.bin"), overThreshold)

	outsideDir := filepath.Join(t.TempDir(), "outside-target")
	writeSparseFile(t, filepath.Join(outsideDir, "big.bin"), overThreshold)
	check.NoError(t, os.WriteFile(filepath.Join(outsideDir, checkpoint.CacheDirTagFileName), []byte(checkpoint.CacheDirTagSignature+"\n"), 0o644), "write outside CACHEDIR.TAG")
	symlinkCache := filepath.Join(keptIdle.Thread.WorktreePath, "linked-cache")
	check.NoError(t, os.Symlink(outsideDir, symlinkCache), "symlink outside cache")

	// 2. Dirty settled worktree skipped by ProtectDirty should still have its large node_modules reclaimed.
	dirtySettled := newWTThread("dirty settled")
	_, err = a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(dirtySettled.Thread.ID, domain.CmdThreadSettleSet),
		Settled:     true,
	})
	check.NoError(t, err, "settle dirtySettled")
	check.NoError(t, os.WriteFile(filepath.Join(dirtySettled.Thread.WorktreePath, "wip.txt"), []byte("dirty\n"), 0o644), "write wip.txt")
	dirtyNodeModules := filepath.Join(dirtySettled.Thread.WorktreePath, "node_modules")
	writeSparseFile(t, filepath.Join(dirtyNodeModules, "dep.bin"), overThreshold)

	// 3. Kept pinned worktree with an active workspace lease must be skipped.
	leasedIdle := newWTThread("leased idle")
	_, err = a.Engine().Dispatch(ctx, domain.ThreadPinSetCommand{
		BaseCommand: domain.NewBaseCommand(leasedIdle.Thread.ID, domain.CmdThreadPinSet),
		Pinned:      true,
	})
	check.NoError(t, err, "pin leasedIdle")
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, leasedIdle.Thread.ID, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 102, State: &merged, MergedAt: &mergedAt,
	}), "UpsertPullRequest leasedIdle")
	leasedNodeModules := filepath.Join(leasedIdle.Thread.WorktreePath, "node_modules")
	writeSparseFile(t, filepath.Join(leasedNodeModules, "dep.bin"), overThreshold)
	releaseLease, acquired := a.Engine().Workspaces.TryAcquireCacheReclaimLease(leasedIdle.Thread.WorktreePath)
	if !acquired {
		t.Fatalf("expected to acquire test lease on leasedIdle")
	}
	defer releaseLease()

	// 4. Seed a stale CoW staging folder (>24h old) to verify sweepOnce invokes worktreeCache.Prune.
	staleCoWStage := filepath.Join(a.worktreeCache.RootDir(), "staging", "abandoned-stage")
	check.NoError(t, os.MkdirAll(staleCoWStage, 0o755), "mkdir staleCoWStage")
	staleTime := time.Now().Add(-25 * time.Hour)
	check.NoError(t, os.Chtimes(staleCoWStage, staleTime, staleTime), "chtimes staleCoWStage")

	report, err := a.SweepWorktreesOnce(ctx)
	check.NoError(t, err, "SweepWorktreesOnce")
	if report.ReclaimedCacheDirs != 2 {
		t.Fatalf("report.ReclaimedCacheDirs = %d, want 2 (report=%+v)", report.ReclaimedCacheDirs, report)
	}
	if report.ReclaimedCacheBytes < 2*overThreshold {
		t.Fatalf("report.ReclaimedCacheBytes = %d, want >= %d", report.ReclaimedCacheBytes, 2*overThreshold)
	}

	waitForWorktreeRemoval(t, largeNodeModules, true)
	waitForWorktreeRemoval(t, largeTaggedCache, true)
	waitForWorktreeRemoval(t, smallTaggedCache, false)
	waitForWorktreeRemoval(t, trackedTaggedCache, false)
	waitForWorktreeRemoval(t, outsideDir, false)
	waitForWorktreeRemoval(t, leasedNodeModules, false)

	// Dirty worktree itself stays on disk, while its >50 MiB node_modules is reclaimed asynchronously by ProtectDirty handler.
	waitForWorktreeRemoval(t, dirtyNodeModules, true)
	waitForWorktreeRemoval(t, dirtySettled.Thread.WorktreePath, false)
	waitForWorktreeRemoval(t, filepath.Join(dirtySettled.Thread.WorktreePath, "wip.txt"), false)

	// Stale CoW staging dir was pruned during sweepOnce.
	waitForWorktreeRemoval(t, staleCoWStage, true)
}

func BenchmarkWorktreeCleanupSweep(b *testing.B) {
	ctx := context.Background()
	sweeper := setupWorktreeCleanupSweepFixture(b, 95, 5, 16, 32)
	b.ReportAllocs()
	for b.Loop() {
		report := sweeper.sweepOnce(ctx)
		if report.Evaluated != 100 {
			b.Fatalf("report.Evaluated = %d, want 100", report.Evaluated)
		}
	}
}
