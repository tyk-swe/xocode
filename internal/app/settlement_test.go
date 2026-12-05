package app

import (
	"context"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func openSettlementTestApp(t *testing.T, home string) *App {
	t.Helper()
	a, err := Open(context.Background(),
		WithHomeDir(home),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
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
	if err := config.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	first := openSettlementTestApp(t, home)
	project, _, err := first.EnsureProject(ctx, workspace)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	created, err := first.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatalf("Close first app: %v", err)
	}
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
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	created, err := a.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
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

	if _, err := a.Engine().SetThreadSettled(ctx, orchestrator.SetThreadSettledInput{ThreadID: created.Thread.ID, Settled: false}); err != nil {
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
