package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/trace"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func TestPollWorkflowScheduleTriggersCachesUnchangedDirsAndPicksUpChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	homeDir := t.TempDir()

	globalDir := filepath.Join(homeDir, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(globalDir, 0o755), "mkdir global workflows")
	globalYAML := `name: global-check
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf global"
`
	check.NoError(t, os.WriteFile(filepath.Join(globalDir, "global-check.yaml"), []byte(globalYAML), 0o644), "write global workflow")

	repo1 := t.TempDir()
	wfDir1 := filepath.Join(repo1, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir1, 0o755), "mkdir repo1 workflows")
	wf1YAML := `name: repo-one
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf one"
`
	wf1Path := filepath.Join(wfDir1, "repo-one.yaml")
	check.NoError(t, os.WriteFile(wf1Path, []byte(wf1YAML), 0o644), "write repo1 workflow")

	repo2 := t.TempDir()
	wfDir2 := filepath.Join(repo2, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir2, 0o755), "mkdir repo2 workflows")
	wf2YAML := `name: repo-two
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf two"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir2, "repo-two.yaml"), []byte(wf2YAML), 0o644), "write repo2 workflow")

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	p1, _, err := a.EnsureProject(ctx, repo1)
	check.NoError(t, err, "EnsureProject repo1")
	p2, _, err := a.EnsureProject(ctx, repo2)
	check.NoError(t, err, "EnsureProject repo2")
	_, err = a.ConfigureProject(ctx, p1.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve repo1")
	_, err = a.ConfigureProject(ctx, p2.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve repo2")

	var totalLoads atomic.Int64
	var globalLoads atomic.Int64
	cache := a.workflowDirCache()
	cache.mu.Lock()
	clear(cache.entries)
	cache.loadDir = func(dir string) ([]workflow.Definition, error) {
		totalLoads.Add(1)
		if dir == globalDir {
			globalLoads.Add(1)
		}
		return workflow.DiscoverDir(dir)
	}
	cache.mu.Unlock()

	slot := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	a.PollWorkflowScheduleTriggers(ctx, slot)
	if got := globalLoads.Load(); got != 1 {
		t.Fatalf("first tick loaded global workflows dir %d times across 2 projects, want 1", got)
	}
	if got := totalLoads.Load(); got != 3 {
		t.Fatalf("first tick total dir loads = %d, want 3 (1 global + 2 projects)", got)
	}

	for i := 1; i <= 5; i++ {
		a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Duration(i)*time.Minute))
	}
	if got := totalLoads.Load(); got != 3 {
		t.Fatalf("unchanged polls triggered YAML reloads: totalLoads = %d, want 3", got)
	}

	modifiedYAML := `name: repo-one
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf one-updated"
`
	check.NoError(t, os.WriteFile(wf1Path, []byte(modifiedYAML), 0o644), "modify repo1 workflow")
	nextSlot := slot.Add(time.Hour)
	a.PollWorkflowScheduleTriggers(ctx, nextSlot)
	if got := totalLoads.Load(); got != 4 {
		t.Fatalf("modifying workflow file did not trigger reload: totalLoads = %d, want 4", got)
	}

	addedYAML := `name: repo-one-added
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf added"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir1, "repo-one-added.yaml"), []byte(addedYAML), 0o644), "add workflow")
	_, err = a.ConfigureProject(ctx, p1.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "re-approve repo1")
	addedSlot := slot.Add(2 * time.Hour)
	a.PollWorkflowScheduleTriggers(ctx, addedSlot)
	if got := totalLoads.Load(); got != 5 {
		t.Fatalf("adding workflow file did not trigger reload: totalLoads = %d, want 5", got)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, err := a.ListWorkflowRuns(ctx, p1.ID, "")
		check.NoError(t, err, "ListWorkflowRuns")
		found := false
		for _, r := range runs {
			if r.WorkflowName == "repo-one-added" {
				found = true
				break
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("newly added workflow was not triggered: runs=%+v", runs)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestPollWorkflowScheduleTriggersInvalidatesCacheWhenSymlinkTargetChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	homeDir := t.TempDir()

	targetDir := t.TempDir()
	targetPath := filepath.Join(targetDir, "linked.yaml")
	v1YAML := `name: linked-v1
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf v1"
`
	check.NoError(t, os.WriteFile(targetPath, []byte(v1YAML), 0o644), "write symlink target v1")

	repoDir := t.TempDir()
	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows dir")
	linkPath := filepath.Join(wfDir, "linked.yaml")
	check.NoError(t, os.Symlink(targetPath, linkPath), "create workflow symlink")

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	proj, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve v1")

	var projectLoads atomic.Int64
	cache := a.workflowDirCache()
	cache.mu.Lock()
	clear(cache.entries)
	cache.loadDir = func(dir string) ([]workflow.Definition, error) {
		if dir == wfDir {
			projectLoads.Add(1)
		}
		return workflow.DiscoverDir(dir)
	}
	cache.mu.Unlock()

	slot := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	a.PollWorkflowScheduleTriggers(ctx, slot)
	if got := projectLoads.Load(); got != 1 {
		t.Fatalf("first poll loaded symlinked workflows dir %d times, want 1", got)
	}

	a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Minute))
	if got := projectLoads.Load(); got != 1 {
		t.Fatalf("unchanged symlinked workflow reloaded: loads = %d, want 1", got)
	}

	v2YAML := `name: linked-v2
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf v2-updated"
`
	check.NoError(t, os.WriteFile(targetPath, []byte(v2YAML), 0o644), "update symlink target v2")
	futureMod := time.Now().Add(2 * time.Second)
	check.NoError(t, os.Chtimes(targetPath, futureMod, futureMod), "bump symlink target mtime")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve v2")

	a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Hour))
	if got := projectLoads.Load(); got != 2 {
		t.Fatalf("editing symlink target did not invalidate cache: loads = %d, want 2", got)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, err := a.ListWorkflowRuns(ctx, proj.ID, "")
		check.NoError(t, err, "ListWorkflowRuns")
		for _, r := range runs {
			if r.WorkflowName == "linked-v2" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("updated symlinked workflow did not trigger: runs=%+v", runs)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestAppWorkflowDirCacheConcurrentLazyInit(t *testing.T) {
	t.Parallel()
	var a App
	const workers = 8
	got := make([]*workflowDirCache, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i] = a.workflowDirCache()
		}()
	}
	close(start)
	wg.Wait()

	if got[0] == nil {
		t.Fatal("workflowDirCache returned nil")
	}
	for i := 1; i < workers; i++ {
		if got[i] != got[0] {
			t.Fatalf("goroutine %d got different cache instance", i)
		}
	}
}

func waitForCompletedRuns(t testing.TB, events <-chan workflow.Event, writeTxs *atomic.Int64, want int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for completed := 0; completed < want; {
		select {
		case ev := <-events:
			if ev.Type == workflow.EventRunCompleted {
				completed++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %d completed workflow runs (got %d)", want, completed)
		}
	}
	if writeTxs == nil {
		return
	}
	wantTxs := int64(want * 2)
	txDeadline := time.Now().Add(5 * time.Second)
	for writeTxs.Load() < wantTxs {
		if time.Now().After(txDeadline) {
			t.Fatalf("timed out waiting for %d workflow write transactions (got %d)", wantTxs, writeTxs.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPollWorkflowScheduleTriggersCachesFiredSlotsAcrossWindowAndRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	homeDir := t.TempDir()
	repoDir := t.TempDir()

	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	hourlyYAML := `name: hourly-job
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf hourly"
`
	dailyYAML := `name: daily-job
triggers:
  - type: schedule
    time_of_day: "09:00"
steps:
  - id: log
    type: shell
    cmd: "printf daily"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "hourly.yaml"), []byte(hourlyYAML), 0o644), "write hourly workflow")
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "daily.yaml"), []byte(dailyYAML), 0o644), "write daily workflow")

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	proj, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve triggers")

	events, unsub := a.workflows.Subscribe(64)
	t.Cleanup(unsub)

	var writeTxs atomic.Int64
	a.store.SetTraceRecorder(trace.RecorderFunc(func(r trace.Record) {
		if r.Name == "sqlite.tx" {
			writeTxs.Add(1)
		}
	}))

	slot1 := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)
	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, slot1)
	waitForCompletedRuns(t, events, &writeTxs, 2)

	writeTxs.Store(0)
	for _, offset := range []time.Duration{5 * time.Second, time.Minute, 54 * time.Minute} {
		a.PollWorkflowScheduleTriggers(ctx, slot1.Add(offset))
	}
	if got := writeTxs.Load(); got != 0 {
		t.Fatalf("steady-state polls within active window opened %d sqlite write transactions, want 0", got)
	}
	runs, err := a.ListWorkflowRuns(ctx, proj.ID, "")
	check.NoError(t, err, "ListWorkflowRuns")
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs within first window, got %d", len(runs))
	}

	nextHourly := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, nextHourly)
	waitForCompletedRuns(t, events, &writeTxs, 1)

	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, nextHourly.Add(5*time.Second))
	if got := writeTxs.Load(); got != 0 {
		t.Fatalf("poll after hourly slot advance opened %d sqlite write transactions, want 0", got)
	}

	nextDay := time.Date(2026, 12, 2, 9, 5, 0, 0, time.UTC)
	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, nextDay)
	waitForCompletedRuns(t, events, &writeTxs, 2)

	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(false)})
	check.NoError(t, err, "pause triggers before restart")
	check.NoError(t, a.Close(ctx), "close before restart")
	restarted, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
	)
	check.NoError(t, err, "reopen")
	t.Cleanup(func() { _ = restarted.Close(context.Background()) })
	restarted.scheduler.Close()
	_, err = restarted.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "resume triggers")
	restarted.PollWorkflowScheduleTriggers(ctx, nextDay.Add(time.Minute))
	runs, err = restarted.ListWorkflowRuns(ctx, proj.ID, "")
	check.NoError(t, err, "ListWorkflowRuns after restart")
	if len(runs) != 5 {
		t.Fatalf("restart created duplicate runs: got %d, want 5", len(runs))
	}
}

func TestPollWorkflowScheduleTriggersRetriesAfterStartError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	homeDir := t.TempDir()
	repoDir := t.TempDir()

	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfPath := filepath.Join(wfDir, "retryable.yaml")
	brokenYAML := `name: retryable-job
inputs:
  required_arg:
    required: true
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf ok"
`
	check.NoError(t, os.WriteFile(wfPath, []byte(brokenYAML), 0o644), "write broken workflow")

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	proj, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve broken workflow")

	slot := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	a.PollWorkflowScheduleTriggers(ctx, slot)
	runs, err := a.ListWorkflowRuns(ctx, proj.ID, "")
	check.NoError(t, err, "ListWorkflowRuns")
	if len(runs) != 0 {
		t.Fatalf("expected 0 runs when StartInBackground fails, got %d", len(runs))
	}

	fixedYAML := `name: retryable-job
inputs:
  required_arg:
    default: "ok"
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf ok"
`
	check.NoError(t, os.WriteFile(wfPath, []byte(fixedYAML), 0o644), "write fixed workflow")
	futureMod := time.Now().Add(2 * time.Second)
	check.NoError(t, os.Chtimes(wfPath, futureMod, futureMod), "bump mtime")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve fixed workflow")

	events, unsub := a.workflows.Subscribe(16)
	t.Cleanup(unsub)

	var writeTxs atomic.Int64
	a.store.SetTraceRecorder(trace.RecorderFunc(func(r trace.Record) {
		if r.Name == "sqlite.tx" {
			writeTxs.Add(1)
		}
	}))

	a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Minute))
	waitForCompletedRuns(t, events, &writeTxs, 1)

	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, slot.Add(2*time.Minute))
	if got := writeTxs.Load(); got != 0 {
		t.Fatalf("poll after successful retry opened %d sqlite write transactions, want 0", got)
	}
}

func TestPollWorkflowScheduleTriggersConcurrentPolling(t *testing.T) {
	t.Parallel()
	const workers = 8
	ctx := t.Context()
	homeDir := t.TempDir()
	repoDir := t.TempDir()
	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "concurrent.yaml"), []byte(`name: concurrent-job
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf concurrent"
`), 0o644), "write workflow")

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	proj, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve triggers")

	events, unsub := a.workflows.Subscribe(16)
	t.Cleanup(unsub)

	slot := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	pollStart := make(chan struct{})
	var pollWG sync.WaitGroup
	for i := range workers {
		pollWG.Add(1)
		go func(offset int) {
			defer pollWG.Done()
			<-pollStart
			for j := range 5 {
				a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Duration(offset+j)*time.Second))
			}
		}(i)
	}
	close(pollStart)
	pollWG.Wait()

	waitForCompletedRuns(t, events, nil, 1)
	runs, err := a.ListWorkflowRuns(ctx, proj.ID, "")
	check.NoError(t, err, "ListWorkflowRuns")
	if len(runs) != 1 {
		t.Fatalf("expected 1 workflow run under concurrent polls, got %d", len(runs))
	}
}

type spyForgeIssueClient struct {
	forge.Client
	listIssueCalls atomic.Int32
}

func (s *spyForgeIssueClient) Available(context.Context, string) bool { return true }

func (s *spyForgeIssueClient) ListIssues(context.Context, string, string, string, int) ([]forge.IssueItem, error) {
	s.listIssueCalls.Add(1)
	return []forge.IssueItem{{Key: "GH-1", Title: "Should not trigger", State: "open"}}, nil
}

func (s *spyForgeIssueClient) ListPRs(context.Context, string, string, string, int) ([]forge.PullRequestSummary, error) {
	return nil, nil
}

func TestFireIssueTriggerDoesNotFallbackToForgeWhenConfiguredTrackerFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	homeDir := t.TempDir()
	repoDir := t.TempDir()

	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfYAML := `name: issue-triage
triggers:
  - type: issue
    state: open
steps:
  - id: log
    type: shell
    cmd: "printf triggered"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "issue-triage.yaml"), []byte(wfYAML), 0o644), "write workflow")

	spyForge := &spyForgeIssueClient{}
	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithForgeClient(spyForge),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
	)
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.scheduler.Close()
	a.prWatcher.Close()

	proj, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	_, err = a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve triggers")
	_, err = a.engine.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.IssueTracker = &domain.IssueTracker{
			Kind:     "linear",
			Scope:    "ENG",
			TokenRef: "sec_missing_token_ref",
		}
		return nil
	})
	check.NoError(t, err, "attach broken issue tracker")

	a.PollWorkflowForgeTriggers(ctx)

	if calls := spyForge.listIssueCalls.Load(); calls != 0 {
		t.Fatalf("fireIssueTrigger fell back to forgeClient.ListIssues (%d calls) when configured tracker failed to open", calls)
	}
	runs, err := a.ListWorkflowRuns(ctx, proj.ID, "")
	check.NoError(t, err, "ListWorkflowRuns")
	if len(runs) != 0 {
		t.Fatalf("expected 0 workflow runs when configured tracker fails to open, got %+v", runs)
	}
}

func BenchmarkPollWorkflowScheduleTriggers(b *testing.B) {
	ctx := b.Context()
	homeDir := b.TempDir()

	globalDir := filepath.Join(homeDir, config.WorkflowsDirName)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		b.Fatal(err)
	}
	globalYAML := `name: global-daily
triggers:
  - type: schedule
    time_of_day: "23:59"
steps:
  - id: log
    type: shell
    cmd: "printf global"
`
	if err := os.WriteFile(filepath.Join(globalDir, "global-daily.yaml"), []byte(globalYAML), 0o644); err != nil {
		b.Fatal(err)
	}

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(50*time.Millisecond),
	)
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close(context.Background())
	a.scheduler.Close()
	a.prWatcher.Close()

	for i := range 10 {
		repoDir := b.TempDir()
		wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
		if err := os.MkdirAll(wfDir, 0o755); err != nil {
			b.Fatal(err)
		}
		wfYAML := fmt.Sprintf(`name: proj-wf-%d
triggers:
  - type: schedule
    time_of_day: "23:59"
steps:
  - id: log
    type: shell
    cmd: "printf %d"
`, i, i)
		if err := os.WriteFile(filepath.Join(wfDir, "sched.yaml"), []byte(wfYAML), 0o644); err != nil {
			b.Fatal(err)
		}
		proj, _, err := a.EnsureProject(ctx, repoDir)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)}); err != nil {
			b.Fatal(err)
		}
	}

	var dirLoads atomic.Int64
	cache := a.workflowDirCache()
	cache.mu.Lock()
	clear(cache.entries)
	cache.loadDir = func(dir string) ([]workflow.Definition, error) {
		dirLoads.Add(1)
		return workflow.DiscoverDir(dir)
	}
	cache.mu.Unlock()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a.PollWorkflowScheduleTriggers(ctx, now)
	dirLoads.Store(0)

	b.ResetTimer()
	for b.Loop() {
		a.PollWorkflowScheduleTriggers(ctx, now)
	}
	b.ReportMetric(float64(dirLoads.Load())/float64(b.N), "yaml-dir-loads/tick")
}

func BenchmarkPollWorkflowScheduleTriggersDueSlot(b *testing.B) {
	ctx := b.Context()
	homeDir := b.TempDir()

	globalDir := filepath.Join(homeDir, config.WorkflowsDirName)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		b.Fatal(err)
	}
	globalYAML := `name: global-daily
triggers:
  - type: schedule
    time_of_day: "09:00"
steps:
  - id: log
    type: shell
    cmd: "printf global"
`
	if err := os.WriteFile(filepath.Join(globalDir, "global-daily.yaml"), []byte(globalYAML), 0o644); err != nil {
		b.Fatal(err)
	}

	a, err := Open(ctx,
		WithHomeDir(homeDir),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(50*time.Millisecond),
	)
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close(context.Background())
	a.scheduler.Close()
	a.prWatcher.Close()

	var projectIDs []domain.ProjectID
	for i := range 10 {
		repoDir := b.TempDir()
		wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
		if err := os.MkdirAll(wfDir, 0o755); err != nil {
			b.Fatal(err)
		}
		wfYAML := fmt.Sprintf(`name: proj-wf-%d
triggers:
  - type: schedule
    every: 1h
steps:
  - id: log
    type: shell
    cmd: "printf %d"
`, i, i)
		if err := os.WriteFile(filepath.Join(wfDir, "sched.yaml"), []byte(wfYAML), 0o644); err != nil {
			b.Fatal(err)
		}
		proj, _, err := a.EnsureProject(ctx, repoDir)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := a.ConfigureProject(ctx, proj.ID, ProjectConfigPatch{WorkflowTriggers: new(true)}); err != nil {
			b.Fatal(err)
		}
		projectIDs = append(projectIDs, proj.ID)
	}

	var dirLoads atomic.Int64
	cache := a.workflowDirCache()
	cache.mu.Lock()
	clear(cache.entries)
	cache.loadDir = func(dir string) ([]workflow.Definition, error) {
		dirLoads.Add(1)
		return workflow.DiscoverDir(dir)
	}
	cache.mu.Unlock()

	var writeTxs atomic.Int64
	a.store.SetTraceRecorder(trace.RecorderFunc(func(r trace.Record) {
		if r.Name == "sqlite.tx" {
			writeTxs.Add(1)
		}
	}))

	events, unsub := a.workflows.Subscribe(len(projectIDs) * 16)
	defer unsub()

	now := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	writeTxs.Store(0)
	a.PollWorkflowScheduleTriggers(ctx, now)
	waitForCompletedRuns(b, events, &writeTxs, len(projectIDs)*2)

	dirLoads.Store(0)
	writeTxs.Store(0)

	b.ResetTimer()
	for b.Loop() {
		a.PollWorkflowScheduleTriggers(ctx, now)
	}
	b.ReportMetric(float64(dirLoads.Load())/float64(b.N), "yaml-dir-loads/tick")
	b.ReportMetric(float64(writeTxs.Load())/float64(b.N), "sqlite-write-txs/tick")
}
