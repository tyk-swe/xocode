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
