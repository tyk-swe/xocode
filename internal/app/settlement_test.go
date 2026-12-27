package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func openSettlementTestApp(t *testing.T, home string) *App {
	t.Helper()
	a, err := Open(context.Background(),
		WithHomeDir(home),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	return a
}

func TestAutomaticSettlementSweepsInactiveThreadOnOpen(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()

	days := 0.000001
	cfg := config.DefaultConfig(home)
	cfg.Settlement.AfterDays = &days
	check.NoError(t, config.Save(cfg), "Save")

	first := openSettlementTestApp(t, home)
	project, _, err := first.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")
	created, err := first.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "CreateThread")
	check.NoError(t, first.Close(ctx), "Close first app")
	time.Sleep(100 * time.Millisecond)

	second := openSettlementTestApp(t, home)
	defer func() { _ = second.Close(context.Background()) }()
	proj, ok, err := second.Store().Projections().Get(ctx, created.Thread.ID)
	if err != nil || !ok {
		t.Fatalf("get projection: ok=%v err=%v", ok, err)
	}
	if proj.Thread.SettledAt == nil {
		t.Fatal("expected startup settlement sweep to settle the inactive thread")
	}
}

func TestAThreadSettlesWhenItsPullRequestMergesAndStaysReactivatedAfterwards(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")
	created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "CreateThread")
	merged := domain.PullRequestStateMerged
	mergedAt := time.Now().UTC()
	if err := a.Store().ThreadLinks().UpsertPullRequest(ctx, created.Thread.ID, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 42, State: &merged, MergedAt: &mergedAt,
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	sweeper := newSettlementSweeper(a.Store(), a.Engine(), config.DefaultConfig(home).Settlement)

	sweeper.sweepOnce(ctx)
	if !settled(t, a, created.Thread.ID) {
		t.Fatal("a thread whose pull request merged was not settled")
	}

	if _, err := a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.NewBaseCommand(created.Thread.ID, domain.CmdThreadSettleSet), Settled: false}); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	sweeper.sweepOnce(ctx)
	if settled(t, a, created.Thread.ID) {
		t.Fatal("a thread the user reactivated after its pull request merged was settled again")
	}
}

func settled(t *testing.T, a *App, threadID domain.ThreadID) bool {
	t.Helper()
	proj, ok, err := a.Store().Projections().Get(context.Background(), threadID)
	if err != nil || !ok {
		t.Fatalf("get projection: ok=%v err=%v", ok, err)
	}
	return proj.Thread.SettledAt != nil
}

func TestAnIdleCompactionDoesNotKeepAThreadFromSettling(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()
	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")
	created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "CreateThread")
	send := func(text string, actor domain.Actor, source domain.CreationSource) {
		t.Helper()
		sent, err := a.Engine().Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:    domain.NewBaseCommand(created.Thread.ID, domain.CmdMessageDispatch),
			MessageID:      domain.NewMessageID(),
			Text:           text,
			DispatchMode:   domain.DispatchMode{Type: domain.DispatchStartImmediately},
			CreatedBy:      actor,
			CreationSource: source,
		})
		if err != nil {
			t.Fatalf("SendMessage(%q): %v", text, err)
		}
		if _, err := a.Engine().Runs.WaitForRun(ctx, created.Thread.ID, *sent.RunID); err != nil {
			t.Fatalf("WaitForRun(%q): %v", text, err)
		}
	}
	send("finish the refactor", domain.ActorUser, domain.CreationSourceTUI)
	time.Sleep(400 * time.Millisecond)
	send(domain.CompactCommand, domain.ActorSystem, domain.CreationSourceSystem)

	days := (200 * time.Millisecond).Hours() / 24
	rules := config.DefaultConfig(home).Settlement
	rules.AfterDays = &days
	newSettlementSweeper(a.Store(), a.Engine(), rules).sweepOnce(ctx)
	if !settled(t, a, created.Thread.ID) {
		t.Fatal("an idle compaction kept a thread nobody touched from settling")
	}
}

func TestAutomaticSettlementRunsSettleScriptsOnlyInThreadWorktrees(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=t@x", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", workspace}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: "touch settle-script-ran", Settle: true}}
	check.NoError(t, a.Engine().Projects.UpdateProject(ctx, project), "UpdateProject")
	create := func(worktree bool) domain.ThreadProjection {
		created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			CreateWorktree: worktree,
		})
		check.NoError(t, err, "CreateThread")
		return created
	}
	inWorktree, inRoot := create(true), create(false)
	time.Sleep(100 * time.Millisecond)

	days := 0.000001
	rules := config.DefaultConfig(home).Settlement
	rules.AfterDays = &days
	newSettlementSweeper(a.Store(), a.Engine(), rules).sweepOnce(ctx)
	check.NoError(t, a.Drain(ctx), "Drain")
	if !settled(t, a, inWorktree.Thread.ID) || !settled(t, a, inRoot.Thread.ID) {
		t.Fatal("the inactive threads were not settled")
	}
	if _, err := os.Stat(filepath.Join(inWorktree.Thread.WorktreePath, "settle-script-ran")); err != nil {
		t.Fatalf("automatic settlement did not run the settle script in the thread's worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "settle-script-ran")); !os.IsNotExist(err) {
		t.Fatalf("a settle script ran in the shared project folder: %v", err)
	}
}

func TestSettleScriptsNeverRunInAWorktreeAnotherThreadUses(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=t@x", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", workspace}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")
	project.Scripts = []domain.ProjectScript{{Name: "cleanup", Command: "touch settle-script-ran", Settle: true}}
	check.NoError(t, a.Engine().Projects.UpdateProject(ctx, project), "UpdateProject")
	create := func(input orchestrator.CreateThreadInput) domain.ThreadID {
		input.ProjectID = project.ID
		input.ModelSelection = domain.ModelSelection{InstanceID: "mock", Model: "mock-1"}
		created, err := a.Engine().Threads.CreateThread(ctx, input)
		check.NoError(t, err, "CreateThread")
		return created.Thread.ID
	}
	owner := create(orchestrator.CreateThreadInput{CreateWorktree: true})
	ownerProj, _, err := a.Store().Projections().Get(ctx, owner)
	check.NoError(t, err, "get owner")
	worktree := ownerProj.Thread.WorktreePath
	sharer := create(orchestrator.CreateThreadInput{WorktreePath: worktree})
	settle := func(thread domain.ThreadID, value bool) {
		if _, err := a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.NewBaseCommand(thread, domain.CmdThreadSettleSet), Settled: value}); err != nil {
			t.Fatalf("SetThreadSettled(%s, %v): %v", thread, value, err)
		}
		check.NoError(t, a.Drain(ctx), "Drain")
	}
	marker := filepath.Join(worktree, "settle-script-ran")

	settle(owner, true)
	settle(sharer, true)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("settle scripts ran in a worktree another thread also uses: %v", err)
	}
}

func TestSettlementSweepSkipsFullProjectionLoadForIneligibleThreads(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()

	a := openSettlementTestApp(t, home)
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, workspace)
	check.NoError(t, err, "EnsureProject")

	now := time.Now().UTC()
	oldAt := now.Add(-14 * 24 * time.Hour)
	openState := domain.PullRequestStateOpen
	mergedState := domain.PullRequestStateMerged
	mergedAt := now.Add(-time.Hour)

	seedThread := func(mutate func(*domain.ThreadProjection)) domain.ThreadID {
		t.Helper()
		created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		})
		check.NoError(t, err, "CreateThread")
		if mutate != nil {
			mutate(&created)
			check.NoError(t, a.Store().Projections().Upsert(ctx, created, 1), "Upsert")
		}
		return created.Thread.ID
	}

	openPRThread := seedThread(nil)
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, openPRThread, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 1, State: &openState,
	}), "UpsertPullRequest open")

	watchedPRThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
	})
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, watchedPRThread, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 2, State: &mergedState, MergedAt: &mergedAt, Watching: true,
	}), "UpsertPullRequest watched")

	activeGoalThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.Thread.Goal = &domain.ThreadGoal{Criteria: "finish", Status: domain.ThreadGoalActive, UpdatedAt: oldAt}
	})

	busyRunThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.Runs = []domain.Run{{
			ID: domain.NewRunID(), ThreadID: p.Thread.ID, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: oldAt,
		}}
	})

	queuedRunThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.Runs = []domain.Run{{
			ID: domain.NewRunID(), ThreadID: p.Thread.ID, Ordinal: 1, Status: domain.RunStatusQueued, RequestedAt: oldAt,
		}}
	})

	runningSubagentThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.Subagents = []domain.Subagent{{
			ID: domain.NewNodeID(), ThreadID: p.Thread.ID, Origin: domain.SubagentOriginAppOwned, Status: domain.SubagentStatusRunning,
		}}
	})

	pendingRequestThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.RuntimeRequests = []domain.RuntimeRequest{{
			ID: domain.NewRuntimeRequestID(), ThreadID: p.Thread.ID, Status: domain.RuntimeRequestPending,
		}}
	})

	backgroundWaitThread := seedThread(func(p *domain.ThreadProjection) {
		p.Thread.CreatedAt = oldAt
		p.Thread.UpdatedAt = oldAt
		p.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{TaskID: "wait-1", Awaited: true}}
	})

	runSweep := func(rules config.SettlementConfig) []domain.ThreadID {
		sweeper := newSettlementSweeper(a.Store(), a.Engine(), rules)
		var loaded []domain.ThreadID
		baseLoad := sweeper.loadProjection
		sweeper.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
			loaded = append(loaded, id)
			return baseLoad(ctx, id)
		}
		sweeper.sweepOnce(ctx)
		return loaded
	}

	rules := config.DefaultConfig(home).Settlement
	if loaded := runSweep(rules); len(loaded) != 0 {
		t.Fatalf("expected zero full projection loads for ineligible threads, got %d (%v)", len(loaded), loaded)
	}

	mergedPRThread := seedThread(func(p *domain.ThreadProjection) {
		recentBeforeMerge := now.Add(-2 * time.Hour)
		p.Thread.CreatedAt = recentBeforeMerge
		p.Thread.UpdatedAt = recentBeforeMerge
	})
	check.NoError(t, a.Store().ThreadLinks().UpsertPullRequest(ctx, mergedPRThread, domain.ThreadLinkedPullRequest{
		Host: "github.com", Repository: "owner/repo", Number: 3, State: &mergedState, MergedAt: &mergedAt,
	}), "UpsertPullRequest merged")

	keepRules := rules
	keepRules.KeepThreadsWithPullRequests = true
	if loaded := runSweep(keepRules); len(loaded) != 0 {
		t.Fatalf("expected zero full projection loads when KeepThreadsWithPullRequests is set, got %d (%v)", len(loaded), loaded)
	}

	loaded := runSweep(rules)
	if len(loaded) != 1 || loaded[0] != mergedPRThread {
		t.Fatalf("expected only the eligible merged-PR thread %s to load its full projection, got %v", mergedPRThread, loaded)
	}
	if !settled(t, a, mergedPRThread) {
		t.Fatal("expected the eligible merged-PR thread to settle")
	}
	for _, id := range []domain.ThreadID{
		openPRThread, watchedPRThread, activeGoalThread, busyRunThread,
		queuedRunThread, runningSubagentThread, pendingRequestThread, backgroundWaitThread,
	} {
		if settled(t, a, id) {
			t.Fatalf("expected ineligible thread %s to remain unsettled", id)
		}
	}
}

func BenchmarkSettlementSweepOnce(b *testing.B) {
	ctx := context.Background()
	home, workspace := b.TempDir(), b.TempDir()
	a, err := Open(ctx,
		WithHomeDir(home),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.EnsureProject(ctx, workspace)
	if err != nil {
		b.Fatalf("EnsureProject: %v", err)
	}

	openState := domain.PullRequestStateOpen
	for i := range 50 {
		created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		})
		if err != nil {
			b.Fatalf("CreateThread(%d): %v", i, err)
		}
		if err := a.Store().ThreadLinks().UpsertPullRequest(ctx, created.Thread.ID, domain.ThreadLinkedPullRequest{
			Host:       "github.com",
			Repository: "owner/repo",
			Number:     i + 1,
			State:      &openState,
		}); err != nil {
			b.Fatalf("UpsertPullRequest(%d): %v", i, err)
		}
	}

	sweeper := newSettlementSweeper(a.Store(), a.Engine(), config.DefaultConfig(home).Settlement)
	var projectionLoads int
	baseLoad := sweeper.loadProjection
	sweeper.loadProjection = func(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
		projectionLoads++
		return baseLoad(ctx, id)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sweeper.sweepOnce(ctx)
	}
	b.StopTimer()
	b.ReportMetric(float64(projectionLoads)/float64(b.N), "proj-gets/op")
}
