package app_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.name", "Test User")
	runGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write initial file: %v", err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial commit")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestAppBootWorkflowAgentRunnerDoctorAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	// Persist a custom ACP provider in config.toml to verify registry auto-loading.
	cfg := config.DefaultConfig(homeDir)
	cfg.Providers["my-acp"] = config.ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "My Custom ACP",
		Command:      "echo",
		Args:         []string{"--stdio"},
		DefaultModel: "acp-default",
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Agent analyzed ", "the shell output!"},
		DelayPerStep: 5 * time.Millisecond,
	})

	a, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mockAdapter),
		app.WithWorkerCount(2),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	// Verify built-in + configured ACP + injected mock providers are registered.
	for _, id := range []domain.ProviderInstanceID{"claude", "codex", "my-acp", "mock"} {
		if _, ok := a.Registry().Get(id); !ok {
			t.Fatalf("expected provider %q registered in app registry", id)
		}
	}

	project, created, err := a.EnsureProject(ctx, repoDir)
	if err != nil || !created {
		t.Fatalf("EnsureProject: created=%v err=%v", created, err)
	}

	// Execute a real multi-step durable workflow with shell -> agent (via OrchestratorAgentRunner) -> ask -> shell.
	wfYAML := `
name: ci-pipeline
version: 1
description: Shell, real orchestrator agent step, human ask gate, and final shell
inputs:
  target:
    type: string
    default: "prod"
steps:
  - id: prep
    type: shell
    cmd: "echo prep-{{.Inputs.target}}"
  - id: agent_review
    type: agent
    provider: mock
    prompt: "Review output: {{.Steps.prep.Output}}"
  - id: gate
    type: ask
    title: "Deploy?"
    prompt: "Agent said: {{.Steps.agent_review.Output}}"
    choices:
      - value: ship
        label: Ship it
      - value: cancel
        label: Abort
    on_choice:
      ship: continue
      cancel: cancel
  - id: finish
    type: shell
    cmd: "echo shipped-{{.Steps.gate.Choice}}-{{.Steps.agent_review.Output}}"
`
	def, err := workflow.Parse([]byte(wfYAML), "ci-pipeline.yaml")
	if err != nil {
		t.Fatalf("workflow.Parse: %v", err)
	}

	run, err := a.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, map[string]any{"target": "staging"}, "dedupe-1")
	if err != nil {
		t.Fatalf("Workflows().Start: %v", err)
	}
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused run at ask gate, got %s (detail=%s)", run.Status, run.Detail)
	}

	// Verify the agent step created a hidden workflow-step thread (Lineage.WorkflowStep=true)
	// that does NOT appear in the primary sidebar thread list.
	detail, ok, err := a.Workflows().GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun: ok=%v err=%v", ok, err)
	}
	var agentThreadID domain.ThreadID
	for _, step := range detail.Steps {
		if step.Name == "agent_review" {
			if step.ThreadID == nil {
				t.Fatalf("expected agent step to link hidden ThreadID")
			}
			agentThreadID = *step.ThreadID
			if !strings.Contains(step.Output, "Agent analyzed the shell output!") {
				t.Fatalf("unexpected agent step output: %q", step.Output)
			}
		}
	}
	if agentThreadID == "" {
		t.Fatalf("agent_review step missing")
	}

	agentProj, ok, err := a.Engine().GetThreadProjection(ctx, agentThreadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection(agentThreadID): ok=%v err=%v", ok, err)
	}
	if !agentProj.Thread.Lineage.WorkflowStep {
		t.Fatalf("expected agent step thread to have Lineage.WorkflowStep=true")
	}
	if agentProj.Thread.WorkflowOrigin == nil || agentProj.Thread.WorkflowOrigin.RunID != run.ID {
		t.Fatalf("expected WorkflowOrigin to point to run %s, got %+v", run.ID, agentProj.Thread.WorkflowOrigin)
	}

	listedShells, err := a.Engine().ListThreadShells(ctx, store.ThreadListFilter{})
	if err != nil {
		t.Fatalf("ListThreadShells: %v", err)
	}
	for _, s := range listedShells {
		if s.ID == agentThreadID {
			t.Fatalf("workflow step thread %s must be hidden from primary sidebar thread list", agentThreadID)
		}
	}

	// Answer the ask gate and resume to completion.
	asks, err := a.Workflows().ListOpenAsks(ctx, run.ID)
	if err != nil || len(asks) != 1 {
		t.Fatalf("ListOpenAsks: len=%d err=%v", len(asks), err)
	}
	if _, err := a.Workflows().AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "ship"}); err != nil {
		t.Fatalf("AnswerAsk: %v", err)
	}
	resumed, err := a.Workflows().Resume(ctx, run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed workflow run, got %s", resumed.Status)
	}

	// Seed an orphan hidden Git checkpoint ref and verify Doctor detects and fixes it.
	if _, err := a.Checkpoints().CaptureBaseline(ctx, project.WorkspaceRoot, "thr_orphan_test"); err != nil {
		t.Fatalf("CaptureBaseline orphan: %v", err)
	}
	report, err := a.Doctor(ctx, false)
	if err != nil {
		t.Fatalf("Doctor(fix=false): %v", err)
	}
	if !report.Healthy || report.IntegrityCheck != "ok" {
		t.Fatalf("expected healthy DB, got %+v", report)
	}
	if len(report.OrphanCheckpointRefs) != 1 {
		t.Fatalf("expected 1 orphan checkpoint ref, got %+v", report.OrphanCheckpointRefs)
	}

	fixedReport, err := a.Doctor(ctx, true)
	if err != nil {
		t.Fatalf("Doctor(fix=true): %v", err)
	}
	if !fixedReport.Fix.Vacuumed || fixedReport.Fix.PrunedCheckpointRefs != 1 {
		t.Fatalf("expected vacuum and 1 pruned orphan ref, got %+v", fixedReport.Fix)
	}

	// Verify orphan ref is gone from Git.
	orphanRef, _ := checkpoint.RefName("thr_orphan_test", 0)
	hasOrphan, err := a.Checkpoints().HasRef(ctx, project.WorkspaceRoot, orphanRef)
	if err != nil || hasOrphan {
		t.Fatalf("expected orphan ref deleted, has=%v err=%v", hasOrphan, err)
	}

	// Close and reopen App to verify durable persistence and clean startup recovery.
	if err := a.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	a2, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(mockAdapter))
	if err != nil {
		t.Fatalf("reopen App: %v", err)
	}
	defer func() { _ = a2.Close(context.Background()) }()

	projects, err := a2.Engine().ListProjects(ctx)
	if err != nil || len(projects) != 1 || projects[0].ID != project.ID {
		t.Fatalf("expected persisted project after restart, got %+v (err=%v)", projects, err)
	}
}

func TestTUIBackendSmokeAndLiveEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Hello from ", "real App backend!"},
		DelayPerStep: 5 * time.Millisecond,
	})

	a, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mockAdapter),
		app.WithWorkerCount(2),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	backend := a.TUIBackend()

	// Subscribe to live events from the real App backend.
	evCh, unsub, err := backend.Subscribe(ctx)
	if err != nil {
		t.Fatalf("backend.Subscribe: %v", err)
	}
	defer unsub()

	// Create a thread through TUIBackend with an initial message.
	createdProj, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "TUI Smoke Thread",
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model",
		},
		InitialMessage: "Ping from TUI",
	})
	if err != nil {
		t.Fatalf("backend.CreateThread: %v", err)
	}
	if len(createdProj.Runs) == 0 {
		t.Fatalf("expected initial run created")
	}

	// Confirm we receive live thread update events until the run completes.
	gotUpdate := false
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				t.Fatalf("event channel closed unexpectedly")
			}
			if ev.Type == tui.EventThreadUpdated && ev.ThreadID == createdProj.Thread.ID && ev.Projection != nil {
				gotUpdate = true
				for _, r := range ev.Projection.Runs {
					if r.ID == createdProj.Runs[0].ID && r.Status == domain.RunStatusCompleted {
						goto doneWaiting
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for live TUI event completion (gotUpdate=%v)", gotUpdate)
		}
	}
doneWaiting:

	// Initialize the real Bubble Tea Model against the real App TUIBackend and pump Init commands.
	m := tui.NewModel(backend, tui.WithContext(ctx), tui.WithInitialProject(project.ID))
	defer m.Close()

	initCmd := m.Init()
	if initCmd == nil {
		t.Fatalf("expected non-nil Init tea.Cmd")
	}

	// Execute batch commands from Init() and feed resulting messages into Update().
	runBatch := func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, subCmd := range batch {
				if subCmd == nil {
					continue
				}
				subMsg := subCmd()
				var next tea.Model
				next, _ = m.Update(subMsg)
				m = next.(tui.Model)
			}
		} else if msg != nil {
			var next tea.Model
			next, _ = m.Update(msg)
			m = next.(tui.Model)
		}
	}

	var sized tea.Model
	sized, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = sized.(tui.Model)
	runBatch(initCmd)

	if m.ActiveThreadID() != createdProj.Thread.ID {
		t.Fatalf("expected TUI model to select thread %s, got %s", createdProj.Thread.ID, m.ActiveThreadID())
	}

	view := m.View()
	if !strings.Contains(view, "TUI Smoke Thread") {
		t.Fatalf("expected TUI View() to render thread title, got:\n%s", view)
	}
}
