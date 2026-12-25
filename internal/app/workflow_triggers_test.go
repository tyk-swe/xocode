package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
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
	a.workflowCache = newWorkflowDirCache()
	a.workflowCache.loadDir = func(dir string) ([]workflow.Definition, error) {
		totalLoads.Add(1)
		if dir == globalDir {
			globalLoads.Add(1)
		}
		return workflow.DiscoverDir(dir)
	}

	slot := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	a.PollWorkflowScheduleTriggers(ctx, slot)
	if got := globalLoads.Load(); got != 1 {
		t.Fatalf("first tick loaded global workflows dir %d times across 2 projects, want 1", got)
	}
	if got := totalLoads.Load(); got != 3 {
		t.Fatalf("first tick total dir loads = %d, want 3 (1 global + 2 projects)", got)
	}

	// Repeated polls with unchanged files must perform zero YAML reloads.
	for i := 1; i <= 5; i++ {
		a.PollWorkflowScheduleTriggers(ctx, slot.Add(time.Duration(i)*time.Minute))
	}
	if got := totalLoads.Load(); got != 3 {
		t.Fatalf("unchanged polls triggered YAML reloads: totalLoads = %d, want 3", got)
	}

	// Modifying an existing workflow file triggers an immediate reload and invalidates approval.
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

	// Adding a new workflow file triggers an immediate reload and runs once trusted.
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
	a.workflowCache = newWorkflowDirCache()
	a.workflowCache.loadDir = func(dir string) ([]workflow.Definition, error) {
		dirLoads.Add(1)
		return workflow.DiscoverDir(dir)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// Warm the cache once before steady-state tick measurement.
	a.PollWorkflowScheduleTriggers(ctx, now)
	dirLoads.Store(0)

	b.ResetTimer()
	for b.Loop() {
		a.PollWorkflowScheduleTriggers(ctx, now)
	}
	b.ReportMetric(float64(dirLoads.Load())/float64(b.N), "yaml-dir-loads/tick")
}
