package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
)

func streamingApp(t testing.TB, adapter *mock.Adapter) (*App, domain.ProjectID) {
	t.Helper()
	a, err := Open(t.Context(), WithHomeDir(t.TempDir()), WithDisableCheckpoints(true), WithExtraAdapters(adapter))
	check.NoError(t, err, "Open")
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	project, err := a.TUIBackend().AddProject(t.Context(), t.TempDir())
	check.NoError(t, err, "AddProject")
	return a, project.ID
}

func TestTUIBackendStreamsEachCommittedReplyOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	adapter := mock.New()
	a, project := streamingApp(t, adapter)
	backend := a.TUIBackend()
	thread, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID: project, Title: "Streaming",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()},
	})
	check.NoError(t, err, "CreateThread")
	updates, unsubscribe, err := backend.Subscribe(ctx)
	check.NoError(t, err, "Subscribe")
	defer unsubscribe()

	id := domain.NewMessageID()
	for _, delta := range []string{"first", " second"} {
		check.NoError(t, a.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type: provider.EventTextDelta, ThreadID: thread.Thread.ID, MessageID: &id, Delta: delta,
		}), "stream reply")
	}
	proj := thread
	for _, want := range []string{"first", "first second"} {
		select {
		case event := <-updates:
			if event.Projection != nil {
				t.Fatalf("expected live streaming event %s to omit Projection", event.Type)
			}
			if event.Shell == nil || len(event.DomainEvents) == 0 {
				t.Fatalf("expected shell and domain events in %s, got %+v", event.Type, event)
			}
			for _, de := range event.DomainEvents {
				check.NoError(t, orchestrator.ApplyEvent(&proj, de), "ApplyEvent")
			}
			if len(proj.Messages) != 1 || len(proj.TurnItems) != 1 {
				t.Fatalf("expected a reply and a transcript item after %s", event.Type)
			}
			if proj.Messages[0].Text != want || proj.TurnItems[0].Text != want {
				t.Fatalf("want %q, got message %q and transcript %q", want, proj.Messages[0].Text, proj.TurnItems[0].Text)
			}
			if event.Shell.LatestVisibleMessage == nil || event.Shell.LatestVisibleMessage.Text != want {
				t.Fatalf("want shell latest message %q, got %+v", want, event.Shell.LatestVisibleMessage)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func BenchmarkStreamToolOutput(b *testing.B) {
	chunks := slices.Repeat([]string{"building\n", "passed\n"}, 125)
	tools := slices.Repeat([]mock.ToolCallScript{{
		Type: domain.TurnItemFileRead, FileName: "app.go", OutputChunks: []string{strings.Repeat("package main\n", 64)},
	}}, 32)
	adapter := mock.New(mock.WithDefaultScript(mock.TurnScript{
		ToolCalls:  append(tools, mock.ToolCallScript{Command: "make check", OutputChunks: chunks}),
		TextDeltas: []string{"All checks passed."},
	}))
	a, project := streamingApp(b, adapter)
	output := strings.Join(chunks, "")
	b.ReportAllocs()
	for b.Loop() {
		thread, err := a.CreateThread(b.Context(), CreateThreadInput{
			ProjectID: project, Title: "Build", InitialMessage: "Run checks",
			ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()},
		})
		check.NoError(b, err, "CreateThread")
		run, p, err := a.WaitForSentMessage(b.Context(), thread.Thread.ID, thread.Runs[0].UserMessageID)
		check.NoError(b, err, "WaitForSentMessage")
		if run.Status != domain.RunStatusCompleted || !slices.ContainsFunc(p.TurnItems, func(item domain.TurnItem) bool {
			return item.Command == "make check" && item.Output == output
		}) {
			b.Fatal("missing completed run or tool output")
		}
	}
}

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

func TestTUIBackendSubscribeEmitsResyncOnWorkflowDrop(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := t.TempDir()
	wfDir := filepath.Join(repo, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfYAML := `version: 1
name: burst
steps:
  - id: s1
    type: shell
    cmd: "echo 1"
  - id: s2
    type: shell
    cmd: "echo 2"
  - id: s3
    type: shell
    cmd: "echo 3"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "burst.yaml"), []byte(wfYAML), 0o644), "write workflow")

	a, err := Open(ctx, WithHomeDir(home), WithDisableCheckpoints(true))
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	wfSub := a.SubscribeWorkflowsTracked(1)
	defer wfSub.Close()

	backend := &TUIBackend{app: a, subscribeSize: 512, workflowSub: wfSub}
	proj, err := backend.AddProject(ctx, repo)
	check.NoError(t, err, "AddProject")

	_, err = backend.StartWorkflow(ctx, proj.ID, "burst", nil)
	check.NoError(t, err, "StartWorkflow")
	if wfSub.Dropped() == 0 {
		t.Fatal("expected blocked buffer-1 workflow subscription to drop events before consumption")
	}

	evCh, unsub, err := backend.Subscribe(ctx)
	check.NoError(t, err, "Subscribe")
	defer unsub()

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				t.Fatal("event channel closed before EventResync")
			}
			if ev.Type == tui.EventResync {
				return
			}
		case <-deadline:
			t.Fatal("expected EventResync after upstream workflow subscription overflow with non-full output channel")
		}
	}
}
