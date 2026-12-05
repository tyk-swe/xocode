package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/tui"
)

func TestTUIBackendSubscribeEmitsResyncOnOverflow(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := t.TempDir()
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	a, err := Open(ctx,
		WithHomeDir(home),
		WithDisableCheckpoints(true),
		WithWorkerCount(1),
		WithWorkerPollInterval(10*time.Millisecond),
		WithExtraAdapters(mockAdapter),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	backend := &TUIBackend{app: a, subscribeSize: 1}
	proj, err := backend.AddProject(ctx, repo)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	evCh, unsub, err := backend.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer unsub()

	th, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Burst thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
		InitialMessage: "Trigger multiple events",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	for range 5 {
		if _, err := backend.RenameThread(ctx, th.Thread.ID, "Renamed burst"); err != nil {
			t.Fatalf("RenameThread: %v", err)
		}
	}
	if err := a.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	sawResync := false
	deadline := time.After(3 * time.Second)
	for !sawResync {
		select {
		case ev, ok := <-evCh:
			if !ok {
				t.Fatal("event channel closed before EventResync")
			}
			if ev.Type == tui.EventResync {
				sawResync = true
			}
		case <-deadline:
			t.Fatal("expected EventResync after subscriber buffer overflow")
		}
	}
}

func TestTUIBackendAddProjectAndWorkflows(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := t.TempDir()
	wfDir := filepath.Join(repo, ".xocode", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows: %v", err)
	}
	wfYAML := `version: 1
name: greet
description: Simple workflow with ask gate
inputs:
  target:
    default: world
steps:
  - id: confirm
    type: ask
    prompt: "Say hello?"
  - id: echo
    type: shell
    cmd: "echo hi"
`
	if err := os.WriteFile(filepath.Join(wfDir, "greet.yaml"), []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	a, err := Open(ctx, WithHomeDir(home), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	backend := a.TUIBackend()
	proj, err := backend.AddProject(ctx, repo)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	defs, err := backend.ListWorkflowDefs(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListWorkflowDefs: %v", err)
	}
	if len(defs) != 1 || defs[0].Name != "greet" || len(defs[0].Inputs) != 1 {
		t.Fatalf("unexpected workflow defs: %+v", defs)
	}

	overview, err := backend.StartWorkflow(ctx, proj.ID, "greet", map[string]any{"target": "tui"})
	if err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}
	if overview.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused workflow at ask gate, got %s", overview.Run.Status)
	}
	if err := backend.CancelWorkflow(ctx, overview.Run.ID, "done testing"); err != nil {
		t.Fatalf("CancelWorkflow: %v", err)
	}
	runs, err := backend.ListWorkflows(ctx, proj.ID)
	if err != nil || len(runs) != 1 || runs[0].Run.Status != domain.WorkflowRunCancelled {
		t.Fatalf("expected cancelled workflow run, got err=%v runs=%+v", err, runs)
	}
}

func TestTUIBackendStartsThePickedWorkflowNotAFileWithItsName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	wfDir := filepath.Join(home, "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "deploy.yaml"), []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo picked\n"), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "deploy"), []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo shadow\n"), 0o644); err != nil {
		t.Fatalf("write shadow file: %v", err)
	}
	t.Chdir(cwd)

	a, err := Open(ctx, WithHomeDir(home), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()
	backend := a.TUIBackend()
	proj, err := backend.AddProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	overview, err := backend.StartWorkflow(ctx, proj.ID, "deploy", nil)
	if err != nil || len(overview.Steps) != 1 {
		t.Fatalf("StartWorkflow: steps=%+v err=%v", overview.Steps, err)
	}
	if output := overview.Steps[0].Output; output != "picked" {
		t.Fatalf("the workflow picked in the TUI should run, got output %q", output)
	}
}
