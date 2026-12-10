package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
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
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	backend := &TUIBackend{app: a, subscribeSize: 1}
	proj, err := backend.AddProject(ctx, repo)
	check.NoError(t, err, "AddProject")

	evCh, unsub, err := backend.Subscribe(ctx)
	check.NoError(t, err, "Subscribe")
	defer unsub()

	th, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Burst thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
		InitialMessage: "Trigger multiple events",
	})
	check.NoError(t, err, "CreateThread")
	for range 5 {
		if _, err := backend.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
			BaseCommand: domain.NewBaseCommand(th.Thread.ID, domain.CmdThreadMetadataUpdate),
			Title:       new("Renamed burst"),
		}); err != nil {
			t.Fatalf("RenameThread: %v", err)
		}
	}
	check.NoError(t, a.Drain(ctx), "Drain")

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
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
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
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "greet.yaml"), []byte(wfYAML), 0o644), "write workflow")

	a, err := Open(ctx, WithHomeDir(home), WithDisableCheckpoints(true))
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	backend := a.TUIBackend()
	proj, err := backend.AddProject(ctx, repo)
	check.NoError(t, err, "AddProject")
	defs, err := backend.ListWorkflowDefs(ctx, proj.ID)
	check.NoError(t, err, "ListWorkflowDefs")
	if len(defs) != 1 || defs[0].Name != "greet" || len(defs[0].Inputs) != 1 {
		t.Fatalf("unexpected workflow defs: %+v", defs)
	}

	overview, err := backend.StartWorkflow(ctx, proj.ID, "greet", map[string]any{"target": "tui"})
	check.NoError(t, err, "StartWorkflow")
	if overview.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused workflow at ask gate, got %s", overview.Run.Status)
	}
	check.NoError(t, backend.CancelWorkflow(ctx, overview.Run.ID, "done testing"), "CancelWorkflow")
	runs, err := backend.ListWorkflows(ctx, proj.ID)
	if err != nil || len(runs) != 1 || runs[0].Run.Status != domain.WorkflowRunCancelled {
		t.Fatalf("expected cancelled workflow run, got err=%v runs=%+v", err, runs)
	}
}
