package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	check.NoError(t, os.MkdirAll(dir, 0o755), "mkdir repo")
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.name", "Test User")
	runGit(t, dir, "config", "user.email", "test@example.com")
	check.NoError(t, os.WriteFile(filepath.Join(dir, "README.txt"), []byte("initial\n"), 0o644), "write initial file")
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
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.RuntimeMode = domain.RuntimeModeAutoAcceptEdits
	cfg.Providers["my-acp"] = config.ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "My Custom ACP",
		Command:      "echo",
		Args:         []string{"--stdio"},
		DefaultModel: "acp-default",
	}
	check.NoError(t, config.Save(cfg), "save config")

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Agent analyzed ", "the shell output!"},
		DelayPerStep: 5 * time.Millisecond,
	})

	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithWorkerCount(2))

	for _, id := range []domain.ProviderInstanceID{"claude", "codex", "my-acp", "mock"} {
		if _, ok := a.Registry().Get(id); !ok {
			t.Fatalf("expected provider %q registered in app registry", id)
		}
	}

	project, created, err := a.EnsureProject(ctx, repoDir)
	if err != nil || !created {
		t.Fatalf("EnsureProject: created=%v err=%v", created, err)
	}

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
	check.NoError(t, err, "workflow.Parse")

	run, err := a.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, map[string]any{"target": "staging"}, "dedupe-1")
	check.NoError(t, err, "Workflows().Start")
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused run at ask gate, got %s (detail=%s)", run.Status, run.Detail)
	}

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
	agentThread, _, err := a.Engine().Threads.GetThreadProjection(ctx, agentThreadID)
	if err != nil || agentThread.Thread.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("agent step should use the configured permission mode, got %q err=%v", agentThread.Thread.RuntimeMode, err)
	}

	agentProj, ok, err := a.Engine().Threads.GetThreadProjection(ctx, agentThreadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection(agentThreadID): ok=%v err=%v", ok, err)
	}
	if !agentProj.Thread.Lineage.WorkflowStep {
		t.Fatalf("expected agent step thread to have Lineage.WorkflowStep=true")
	}
	if agentProj.Thread.WorkflowOrigin == nil || agentProj.Thread.WorkflowOrigin.RunID != run.ID {
		t.Fatalf("expected WorkflowOrigin to point to run %s, got %+v", run.ID, agentProj.Thread.WorkflowOrigin)
	}

	listedShells, err := a.Engine().Threads.ListThreadShells(ctx, store.ThreadListFilter{})
	check.NoError(t, err, "ListThreadShells")
	for _, s := range listedShells {
		if s.ID == agentThreadID {
			t.Fatalf("workflow step thread %s must be hidden from primary sidebar thread list", agentThreadID)
		}
	}

	asks, err := a.Workflows().ListOpenAsks(ctx, run.ID)
	if err != nil || len(asks) != 1 {
		t.Fatalf("ListOpenAsks: len=%d err=%v", len(asks), err)
	}
	if _, err := a.Workflows().AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "ship"}); err != nil {
		t.Fatalf("AnswerAsk: %v", err)
	}
	resumed, err := a.Workflows().Resume(ctx, run.ID)
	check.NoError(t, err, "Resume")
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed workflow run, got %s", resumed.Status)
	}

	deleted := createMockThread(t, ctx, a, project.ID, "")
	if _, err := a.Engine().Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: deleted.Thread.ID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	check.NoError(t, a.Drain(ctx), "Drain")
	const otherHomeThread = "thr_live_in_another_home"
	for _, threadID := range []string{string(deleted.Thread.ID), otherHomeThread} {
		if _, err := a.Checkpoints().CaptureBaseline(ctx, project.WorkspaceRoot, threadID); err != nil {
			t.Fatalf("CaptureBaseline %s: %v", threadID, err)
		}
	}
	report, err := a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor(fix=false)")
	if !report.Healthy || report.IntegrityCheck != "ok" {
		t.Fatalf("expected healthy DB, got %+v", report)
	}
	if len(report.OrphanCheckpointRefs) != 1 || report.OrphanCheckpointRefs[0].ThreadID != string(deleted.Thread.ID) {
		t.Fatalf("only the deleted thread's checkpoint ref is an orphan, got %+v", report.OrphanCheckpointRefs)
	}

	fixedReport, err := a.Doctor(ctx, true)
	check.NoError(t, err, "Doctor(fix=true)")
	if !fixedReport.Fix.Vacuumed || fixedReport.Fix.PrunedCheckpointRefs != 1 {
		t.Fatalf("expected vacuum and 1 pruned orphan ref, got %+v", fixedReport.Fix)
	}

	for threadID, want := range map[string]bool{string(deleted.Thread.ID): false, otherHomeThread: true} {
		ref, _ := checkpoint.RefName(threadID, 0)
		has, err := a.Checkpoints().HasRef(ctx, project.WorkspaceRoot, ref)
		if err != nil || has != want {
			t.Fatalf("checkpoint ref of %s: has=%v want=%v err=%v", threadID, has, want, err)
		}
	}

	check.NoError(t, a.Close(ctx), "Close")
	a2 := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(mockAdapter))

	projects, err := a2.Engine().Projects.ListProjects(ctx)
	if err != nil || len(projects) != 1 || projects[0].ID != project.ID {
		t.Fatalf("expected persisted project after restart, got %+v (err=%v)", projects, err)
	}
}

func TestMovedThreadsKeepTheirOrderAcrossRestarts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)
	adapter := mock.New(mock.WithInstanceID("mock"))
	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapter))
	check.NoError(t, err, "app.Open")
	project := ensureProject(t, ctx, a, repoDir)
	listed := func(a *app.App, filter store.ThreadListFilter) []domain.ThreadID {
		t.Helper()
		shells, err := a.Engine().Threads.ListThreadShells(ctx, filter)
		check.NoError(t, err, "ListThreadShells")
		ids := make([]domain.ThreadID, 0, len(shells))
		for _, shell := range domain.SortThreadShells(shells) {
			ids = append(ids, shell.ID)
		}
		return ids
	}
	pin := func(a *app.App, id domain.ThreadID) {
		t.Helper()
		if _, err := a.Submit(ctx, domain.ThreadPinSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadPinSet), Pinned: true}); err != nil {
			t.Fatalf("pin %s: %v", id, err)
		}
	}
	move := func(a *app.App, id domain.ThreadID, direction domain.ThreadMoveDirection) {
		t.Helper()
		if err := a.MoveThread(ctx, id, direction); err != nil {
			t.Fatalf("MoveThread %s: %v", id, err)
		}
	}
	for i := range 5 {
		created := createMockThread(t, ctx, a, project.ID, fmt.Sprintf("thread %d", i))
		if i >= 3 {
			pin(a, created.Thread.ID)
		}
	}
	start := listed(a, store.ThreadListFilter{})

	move(a, start[2], domain.ThreadMoveDown)
	move(a, start[4], domain.ThreadMoveUp)
	move(a, start[0], domain.ThreadMoveDown)
	pin(a, start[2])
	want := []domain.ThreadID{start[2], start[1], start[0], start[3], start[4]}
	if got := listed(a, store.ThreadListFilter{}); !slices.Equal(got, want) {
		t.Fatalf("order after moves got %v want %v", got, want)
	}

	check.NoError(t, a.Close(ctx), "Close")
	reopened := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapter))
	if got := listed(reopened, store.ThreadListFilter{}); !slices.Equal(got, want) {
		t.Fatalf("order after reopening got %v want %v", got, want)
	}

	for _, id := range []domain.ThreadID{start[3], start[4]} {
		if _, err := reopened.Submit(ctx, domain.ThreadSettleSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadSettleSet), Settled: true}); err != nil {
			t.Fatalf("settle %s: %v", id, err)
		}
	}
	assertImmovable := func(state string) {
		t.Helper()
		before := listed(reopened, store.ThreadListFilter{IncludeArchived: true})
		for _, direction := range []domain.ThreadMoveDirection{domain.ThreadMoveUp, domain.ThreadMoveDown} {
			if err := reopened.MoveThread(ctx, start[3], direction); err == nil {
				t.Fatalf("expected moving a %s thread to fail", state)
			}
		}
		if after := listed(reopened, store.ThreadListFilter{IncludeArchived: true}); !slices.Equal(after, before) {
			t.Fatalf("moving a %s thread changed the order from %v to %v", state, before, after)
		}
	}
	assertImmovable("settled")
	for _, id := range []domain.ThreadID{start[3], start[4]} {
		if _, err := reopened.Engine().Dispatch(ctx, domain.ThreadArchiveCommand{BaseCommand: domain.BaseCommand{ThreadID: id}}); err != nil {
			t.Fatalf("archive %s: %v", id, err)
		}
	}
	assertImmovable("archived")
}

func TestTUIBackendSmokeAndLiveEvents(t *testing.T) {
	t.Parallel()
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

	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.RuntimeMode = domain.RuntimeModeFullAccess
	check.NoError(t, config.Save(cfg), "save config")

	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithWorkerCount(2))

	project := ensureProject(t, ctx, a, repoDir)

	backend := a.TUIBackend()

	evCh, unsub, err := backend.Subscribe(ctx)
	check.NoError(t, err, "backend.Subscribe")
	defer unsub()

	createdProj, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "TUI Smoke Thread",
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model",
		},
		InitialMessage: "Ping from TUI",
	})
	check.NoError(t, err, "backend.CreateThread")
	if len(createdProj.Runs) == 0 {
		t.Fatalf("expected initial run created")
	}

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

	m := tui.NewModel(backend, tui.WithContext(ctx), tui.WithInitialProject(project.ID))
	defer m.Close()

	initCmd := m.Init()
	if initCmd == nil {
		t.Fatalf("expected non-nil Init tea.Cmd")
	}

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
	sized, _ = m.Update(tea.WindowSizeMsg{Width: 160, Height: 36})
	m = sized.(tui.Model)
	runBatch(initCmd)

	if !m.IsDraftMode() || m.ActiveThreadID() != "" {
		t.Fatal("expected Home on launch with a saved thread")
	}
	if home := ansi.Strip(m.View().Content); !strings.Contains(home, "Full access") {
		t.Fatalf("a new thread should start in the configured permission mode, got:\n%s", home)
	}
	leader, _ := m.Update(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
	threads, _ := leader.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	if !strings.Contains(ansi.Strip(threads.View().Content), createdProj.Thread.Title) {
		t.Fatal("created thread is missing from the threads dialog")
	}
	selected, load := threads.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = selected.(tui.Model)
	runBatch(load)

	if m.ActiveThreadID() != createdProj.Thread.ID {
		t.Fatalf("expected TUI model to select thread %s, got %s", createdProj.Thread.ID, m.ActiveThreadID())
	}

	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, createdProj.Thread.Title) || !strings.Contains(view, "real App backend!") {
		t.Fatalf("expected thread title and assistant reply, got:\n%s", view)
	}
}

type discoveringMockAdapter struct {
	*mock.Adapter
	discoverCalls atomic.Int32
	catalog       provider.ModelCatalog
}

func (d *discoveringMockAdapter) DiscoverModels(context.Context) (provider.ModelCatalog, error) {
	d.discoverCalls.Add(1)
	return d.catalog, nil
}

func TestAppProviderConfigModelsDiscoveryCacheAndDefaults(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Effort = "high"
	cfg.Defaults.FastMode = true

	claudeCfg := cfg.Providers["claude"]
	claudeCfg.Command = "nonexistent-claude-test-bin"
	claudeCfg.Models = []string{"custom-claude-slug"}
	cfg.Providers["claude"] = claudeCfg

	codexCfg := cfg.Providers["codex"]
	codexCfg.Command = "nonexistent-codex-test-bin"
	codexCfg.Models = []string{"custom-codex-slug"}
	cfg.Providers["codex"] = codexCfg

	liveAdapter := &discoveringMockAdapter{
		Adapter: mock.New(mock.WithInstanceID("mock-live")),
		catalog: provider.ModelCatalog{
			DefaultModel: "live-model-alpha",
			Source:       "live",
			Models: []provider.ModelInfo{
				{
					ID:                "live-model-alpha",
					DisplayName:       "Live Model Alpha",
					ContextWindow:     512000,
					IsDefault:         true,
					SupportsReasoning: true,
				},
			},
		},
	}

	a := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithConfig(cfg),
		app.WithExtraAdapters(liveAdapter),
	)

	hasModel := func(models []provider.ModelInfo, slug string) bool {
		for _, m := range models {
			if m.ID == slug {
				return true
			}
		}
		return false
	}
	initialProbes := a.ProbeProviders(ctx)
	probeByID := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(initialProbes))
	for _, p := range initialProbes {
		probeByID[p.InstanceID] = p
	}
	if !hasModel(probeByID["claude"].Models, "custom-claude-slug") {
		t.Fatalf("expected claude probe to include configured custom model, got %+v", probeByID["claude"].Models)
	}
	if !hasModel(probeByID["codex"].Models, "custom-codex-slug") {
		t.Fatalf("expected codex probe to include configured custom model, got %+v", probeByID["codex"].Models)
	}

	if hasModel(probeByID["mock-live"].Models, "live-model-alpha") {
		t.Fatalf("did not expect live-discovered model before DiscoverProviderModels")
	}
	if liveAdapter.discoverCalls.Load() != 0 {
		t.Fatalf("expected zero discovery calls before DiscoverProviderModels, got %d", liveAdapter.discoverCalls.Load())
	}

	discovered := a.DiscoverProviderModels(ctx)
	liveRes, ok := discovered["mock-live"]
	if !ok {
		t.Fatalf("expected mock-live in discovered map")
	}
	if liveRes.DefaultModel != "live-model-alpha" || !hasModel(liveRes.Models, "live-model-alpha") {
		t.Fatalf("expected live discovered default and model, got default=%q models=%+v", liveRes.DefaultModel, liveRes.Models)
	}

	enrichedProbes := a.ProbeProviders(ctx)
	var enrichedLive provider.ProbeResult
	for _, p := range enrichedProbes {
		if p.InstanceID == "mock-live" {
			enrichedLive = p
		}
	}
	if enrichedLive.DefaultModel != "live-model-alpha" || !hasModel(enrichedLive.Models, "live-model-alpha") {
		t.Fatalf("expected ProbeProviders to return cached discovered catalog, got default=%q models=%+v", enrichedLive.DefaultModel, enrichedLive.Models)
	}
	if liveAdapter.discoverCalls.Load() != 1 {
		t.Fatalf("expected ProbeProviders to use cache without re-running discovery, calls=%d", liveAdapter.discoverCalls.Load())
	}

	dc1 := a.Config()
	dc1.Defaults.Effort = "low"
	dc1.Providers["claude"] = config.ProviderInstanceConfig{Driver: domain.DriverClaude, DefaultModel: "mutated"}
	dc2 := a.Config()
	if dc2.Defaults.Effort != "high" || dc2.Providers["claude"].DefaultModel == "mutated" {
		t.Fatalf("expected Config to return isolated copy, got effort=%q model=%q", dc2.Defaults.Effort, dc2.Providers["claude"].DefaultModel)
	}

	selDefault, err := a.ResolveModelSelection(nil, "mock-live", "live-model-alpha")
	check.NoError(t, err, "ResolveModelSelection default")
	if selDefault.Options["effort"] != "high" || selDefault.Options["fastMode"] != true {
		t.Fatalf("expected effort=high and fastMode=true propagated, got %+v", selDefault.Options)
	}

	projectWithExplicit := &domain.Project{
		ID: "prj_explicit",
		DefaultModelSelection: &domain.ModelSelection{
			InstanceID: "mock-live",
			Model:      "live-model-alpha",
			Options: map[string]any{
				"effort":   "low",
				"fastMode": false,
			},
		},
	}
	selProject, err := a.ResolveModelSelection(projectWithExplicit, "", "")
	check.NoError(t, err, "ResolveModelSelection project override")
	if selProject.Options["effort"] != "low" || selProject.Options["fastMode"] != false {
		t.Fatalf("expected explicit project options preserved, got %+v", selProject.Options)
	}
}

func TestAppAndTUIBackendInboxAndQueue(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "gitrepo")
	initTestGitRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"part 1 ", "part 2"},
		WaitForSteer: true,
	})

	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithWorkerCount(2))

	project := ensureProject(t, ctx, a, repoDir)

	backend := a.TUIBackend()

	created, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "Initial Title",
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model-1",
		},
		InitialMessage: "Start long turn",
	})
	check.NoError(t, err, "CreateThread")
	tid := created.Thread.ID
	if _, err := a.Engine().Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status == domain.ProviderTurnRunning
		})
	}); err != nil {
		t.Fatalf("waiting for the first turn to run: %v", err)
	}

	renamed, err := backend.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadMetadataUpdate),
		Title:       new("Renamed In App"),
	})
	if err != nil || renamed.Thread.Title != "Renamed In App" {
		t.Fatalf("RenameThread: title=%q err=%v", renamed.Thread.Title, err)
	}
	pinned, err := backend.Dispatch(ctx, domain.ThreadPinSetCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadPinSet),
		Pinned:      true,
	})
	if err != nil || pinned.Thread.PinnedAt == nil {
		t.Fatalf("SetThreadPinned: pinnedAt=%v err=%v", pinned.Thread.PinnedAt, err)
	}
	if err := backend.SendMessage(ctx, tui.SendMessageInput{
		ThreadID:     tid,
		Text:         "First queued follow-up",
		DispatchMode: domain.DispatchQueueAfterActive,
	}); err != nil {
		t.Fatalf("SendMessage queue 1: %v", err)
	}
	if err := backend.SendMessage(ctx, tui.SendMessageInput{
		ThreadID:     tid,
		Text:         "Second queued follow-up",
		DispatchMode: domain.DispatchQueueAfterActive,
	}); err != nil {
		t.Fatalf("SendMessage queue 2: %v", err)
	}

	proj, err := backend.GetThread(ctx, tid)
	check.NoError(t, err, "GetThread")
	var queuedIDs []domain.RunID
	for _, r := range proj.Runs {
		if r.Status == domain.RunStatusQueued {
			queuedIDs = append(queuedIDs, r.ID)
		}
	}
	if len(queuedIDs) < 2 {
		t.Fatalf("expected 2 queued runs, got %d", len(queuedIDs))
	}

	editedProj, err := backend.EditQueuedRun(ctx, tui.EditQueuedRunInput{
		ThreadID: tid,
		RunID:    queuedIDs[0],
		Text:     "Edited queued follow-up",
	})
	check.NoError(t, err, "EditQueuedRun")
	foundEdited := false
	for _, msg := range editedProj.Messages {
		if msg.Text == "Edited queued follow-up" {
			foundEdited = true
			break
		}
	}
	if !foundEdited {
		t.Fatalf("expected edited queued message text in projection")
	}

	cancelledProj, err := backend.Dispatch(ctx, domain.QueuedRunCancelCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunCancel),
		RunID:       queuedIDs[1],
	})
	check.NoError(t, err, "CancelQueuedRun")
	cancelledFound := false
	for _, r := range cancelledProj.Runs {
		if r.ID == queuedIDs[1] && r.Status == domain.RunStatusCancelled {
			cancelledFound = true
			break
		}
	}
	if !cancelledFound {
		t.Fatalf("expected second queued run cancelled")
	}

	if _, err := backend.Dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunPromoteToSteer),
		QueuedRunID: queuedIDs[0],
	}); err != nil {
		t.Fatalf("PromoteQueuedRunToSteer: %v", err)
	}

	if _, err := a.Engine().Runs.WaitForRun(ctx, tid, created.Runs[0].ID); err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}

	settled, err := backend.Dispatch(ctx, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
		Settled:     true,
	})
	if err != nil || settled.Thread.SettledAt == nil {
		t.Fatalf("SetThreadSettled: settledAt=%v err=%v", settled.Thread.SettledAt, err)
	}

	readProj, err := backend.Dispatch(ctx, domain.ThreadReadMarkCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadReadMark),
	})
	if err != nil || readProj.Thread.LastReadAt == nil {
		t.Fatalf("MarkThreadRead: lastReadAt=%v err=%v", readProj.Thread.LastReadAt, err)
	}
}

func openMockApp(t *testing.T, ctx context.Context, homeDir string, adapter provider.ProviderAdapter, opts ...app.Option) *app.App {
	t.Helper()
	return openTestApp(t, ctx, append([]app.Option{
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(adapter),
		app.WithWorkerPollInterval(10 * time.Millisecond),
	}, opts...)...)
}

func ensureProject(t *testing.T, ctx context.Context, a *app.App, repo string) domain.Project {
	t.Helper()
	project, _, err := a.EnsureProject(ctx, repo)
	if err != nil {
		t.Fatalf("ensure project %s: %v", repo, err)
	}
	return project
}

func addTempProject(t *testing.T, ctx context.Context, a *app.App) domain.Project {
	t.Helper()
	project, err := a.Engine().Projects.AddProject(ctx, orchestrator.AddProjectInput{WorkspaceRoot: t.TempDir()})
	check.NoError(t, err, "add project")
	return project
}

func createMockThread(t *testing.T, ctx context.Context, a *app.App, projectID domain.ProjectID, title string) domain.ThreadProjection {
	t.Helper()
	thread, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      projectID,
		Title:          title,
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "create thread")
	return thread
}

func waitForPendingRelay(t *testing.T, ctx context.Context, a *app.App, id domain.CommandID) {
	t.Helper()
	for {
		if request, found, err := a.Store().Relay().Get(ctx, id); err == nil && found && request.Status == store.RelayPending {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("relay request %s never became pending: %v", id, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func holdHomeLock(t *testing.T, ctx context.Context, owner *app.App) *flock.Flock {
	t.Helper()
	lock := flock.New(owner.Store().Path() + ".lock")
	check.NoError(t, owner.Close(ctx), "close earlier owner")
	if held, err := lock.TryLock(); err != nil || !held {
		t.Fatalf("hold the home: held=%v err=%v", held, err)
	}
	t.Cleanup(func() { _ = lock.Unlock() })
	return lock
}

func openTestApp(t *testing.T, ctx context.Context, opts ...app.Option) *app.App {
	t.Helper()
	opened, err := app.Open(ctx, opts...)
	check.NoError(t, err, "open app")
	t.Cleanup(func() { _ = opened.Close(context.Background()) })
	return opened
}

func TestRelayAppliesCommandsOnlyForTheOwnerTheyWereSentTo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "relay")
	initTestGitRepo(t, repoDir)
	adapter := mock.New(mock.WithInstanceID("mock"))

	earlier := openMockApp(t, ctx, homeDir, adapter)
	project := ensureProject(t, ctx, earlier, repoDir)
	created := createMockThread(t, ctx, earlier, project.ID, "Relayed")
	dbPath := earlier.Store().Path()
	check.NoError(t, earlier.Close(ctx), "close earlier owner")
	message := func(text string) domain.MessageDispatchCommand {
		return domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdMessageDispatch},
			MessageID:   domain.NewMessageID(),
			Text:        text,
		}
	}
	crashed, err := store.Open(ctx, dbPath)
	check.NoError(t, err, "open store")
	stale := message("stale")
	payload, err := json.Marshal(stale)
	check.NoError(t, err, "encode")
	check.NoError(t, crashed.Relay().SetOwner(ctx, "crashed-owner"), "record owner")
	if submitted, err := crashed.Relay().Submit(ctx, stale.CommandID, stale.Type, payload); err != nil || !submitted {
		t.Fatalf("leave a request behind: submitted=%v err=%v", submitted, err)
	}
	check.NoError(t, crashed.Close(), "close store")

	owner := openMockApp(t, ctx, homeDir, adapter)
	second := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	if !second.IsReader() {
		t.Fatalf("the second app should not own the home")
	}
	fresh := message("fresh")
	sent, err := second.SendMessage(ctx, fresh)
	if err != nil || sent.RunID == nil || sent.DispatchMode.Type != domain.DispatchStartImmediately {
		t.Fatalf("send through the owner: %+v (err=%v)", sent, err)
	}
	run, _, err := second.WaitForSentMessage(ctx, created.Thread.ID, sent.MessageID)
	if err != nil || run.Status != domain.RunStatusCompleted {
		t.Fatalf("wait for the relayed run: %s (err=%v)", run.Status, err)
	}
	proj, _, err := owner.Engine().Threads.GetThreadProjection(ctx, created.Thread.ID)
	if err != nil || len(proj.Runs) != 1 || proj.Runs[0].UserMessageID != fresh.MessageID {
		t.Fatalf("only the fresh message should have run, got %+v (err=%v)", proj.Runs, err)
	}
	left, _, err := owner.Store().Relay().Get(ctx, stale.CommandID)
	if err != nil || left.Status != store.RelayExpired {
		t.Fatalf("the request left for the crashed owner should be expired, got %q (err=%v)", left.Status, err)
	}

	accept := domain.ApprovalAccept
	_, err = second.Submit(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   "req_missing",
		Decision:    &accept,
	})
	if !errors.Is(err, app.ErrRelayRejected) {
		t.Fatalf("the owner's refusal should reach the second process, got %v", err)
	}
}

func TestRelayReportsAnOwnerThatCannotAnswer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"))
	earlier := openMockApp(t, ctx, homeDir, adapter)
	lock := holdHomeLock(t, ctx, earlier)
	stop := func() domain.ThreadStopCommand {
		return domain.ThreadStopCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: "thr_relayed", Type: domain.CmdThreadStop},
		}
	}
	expectExpired := func(from *app.App, id domain.CommandID) {
		t.Helper()
		request, _, err := from.Store().Relay().Get(ctx, id)
		if err != nil || request.Status != store.RelayExpired {
			t.Fatalf("an abandoned request must not be applied later, got %q (err=%v)", request.Status, err)
		}
	}

	impatient := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead(), app.WithRelayClaimTimeout(300*time.Millisecond))
	if _, err := impatient.Submit(ctx, stop()); !errors.Is(err, app.ErrRelayUnclaimed) {
		t.Fatalf("a process that takes no requests should be reported, got %v", err)
	}
	check.NoError(t, impatient.Store().Relay().SetOwner(ctx, "stuck-owner"), "record owner")
	unclaimed := stop()
	if _, err := impatient.Submit(ctx, unclaimed); !errors.Is(err, app.ErrRelayUnclaimed) {
		t.Fatalf("an owner that never picks the request up should be reported, got %v", err)
	}
	expectExpired(impatient, unclaimed.CommandID)

	patient := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	orphaned := stop()
	answered := make(chan error, 1)
	go func() {
		_, err := patient.Submit(ctx, orphaned)
		answered <- err
	}()
	waitForPendingRelay(t, ctx, patient, orphaned.CommandID)
	check.NoError(t, lock.Unlock(), "release the home")
	if err := <-answered; !errors.Is(err, app.ErrRelayOwnerGone) {
		t.Fatalf("an owner that exits should be reported, got %v", err)
	}
	expectExpired(patient, orphaned.CommandID)
}

func TestOpeningAHomeAnotherProcessOwnsLeavesItsSchemaAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkOwnedHomeSchema)
}

func checkOwnedHomeSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	dbPath := config.DefaultConfig(homeDir).EffectiveDBPath()
	lock := flock.New(dbPath + ".lock")
	if held, err := lock.TryLock(); err != nil || !held {
		t.Fatalf("hold the home for an older process: held=%v err=%v", held, err)
	}
	t.Cleanup(func() { _ = lock.Unlock() })
	assertNotUpgraded := func(opened error) {
		t.Helper()
		check, err := store.OpenCurrent(ctx, dbPath)
		if err == nil {
			_ = check.Close()
		}
		if !errors.Is(err, store.ErrSchemaOutdated) {
			t.Fatalf("the schema moved under the owner's feet (open returned %v, schema check %v)", opened, err)
		}
	}

	for _, opts := range [][]app.Option{nil, {app.WithSharedRead()}} {
		openCtx, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		opened, err := app.Open(openCtx, append([]app.Option{app.WithHomeDir(homeDir)}, opts...)...)
		stop()
		if err == nil {
			_ = opened.Close(ctx)
			t.Fatalf("opening a home whose owner runs an older schema should fail")
		}
		assertNotUpgraded(err)
	}

	type opening struct {
		app *app.App
		err error
	}
	reader := make(chan opening, 1)
	go func() {
		opened, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithSharedRead())
		reader <- opening{opened, err}
	}()
	synctest.Wait()
	select {
	case early := <-reader:
		t.Fatalf("reader returned before the owner upgraded the schema: %v", early.err)
	default:
	}
	upgraded, err := store.Open(ctx, dbPath)
	check.NoError(t, err, "the owner upgrades the schema")
	t.Cleanup(func() { _ = upgraded.Close() })
	opened := <-reader
	if opened.err != nil {
		t.Fatalf("a reader that raced the owner's upgrade should open once it finishes: %v", opened.err)
	}
	t.Cleanup(func() { _ = opened.app.Close(context.Background()) })
	if !opened.app.IsReader() {
		t.Fatal("the reader should not take over a home another process owns")
	}
}

func TestOpeningAHomeLeftSharedByAnOlderVersionMakesItPrivate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := filepath.Join(t.TempDir(), "home")
	check.NoError(t, os.Mkdir(homeDir, 0o700))
	check.NoError(t, os.Chmod(homeDir, 0o755))
	openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithSharedRead())
	info, err := os.Stat(homeDir)
	check.NoError(t, err)
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Fatalf("the home still has mode %#o, other local users can read it", mode)
	}
}

func TestAttachmentsOfARelayedMessageSurviveTheSenderGivingUpAfterTheOwnerClaimedIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"))
	earlier := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, earlier)
	created := createMockThread(t, ctx, earlier, project.ID, "")
	holdHomeLock(t, ctx, earlier)
	sender := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	check.NoError(t, sender.Store().Relay().SetOwner(ctx, "owner"), "record owner")
	notes := filepath.Join(t.TempDir(), "notes.txt")
	check.NoError(t, os.WriteFile(notes, []byte("user notes"), 0o600))

	commandID := domain.NewCommandID()
	senderCtx, giveUp := context.WithCancel(ctx)
	defer giveUp()
	imported := make(chan []domain.ChatAttachment, 1)
	sent := make(chan error, 1)
	go func() {
		_, err := app.Attaching(senderCtx, sender, commandID, []string{notes}, func(attachments []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
			imported <- attachments
			return sender.SendMessage(senderCtx, domain.MessageDispatchCommand{
				BaseCommand: domain.BaseCommand{CommandID: commandID, ThreadID: created.Thread.ID, Type: domain.CmdMessageDispatch},
				Text:        "keep my attachment",
				Attachments: attachments,
			})
		})
		sent <- err
	}()
	waitForPendingRelay(t, ctx, sender, commandID)
	if _, claimed, err := sender.Store().Relay().Claim(ctx, "owner"); err != nil || !claimed {
		t.Fatalf("claim as the owner: claimed=%v err=%v", claimed, err)
	}
	giveUp()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatalf("the sender should report giving up, got %v", err)
	}
	attachments := <-imported
	if len(attachments) != 1 {
		t.Fatalf("expected the notes to be imported, got %+v", attachments)
	}
	if _, err := os.Stat(attachments[0].Path); err != nil {
		t.Fatalf("the owner may still accept the message, but its attachment is gone: %v", err)
	}
}

func TestRelayedAnswersSurviveTheSenderGivingUpAfterTheOwnerClaimedThem(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"))
	earlier := openMockApp(t, ctx, homeDir, adapter)
	holdHomeLock(t, ctx, earlier)
	sender := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	check.NoError(t, sender.Store().Relay().SetOwner(ctx, "owner"), "record owner")

	commandID := domain.NewCommandID()
	senderCtx, giveUp := context.WithCancel(ctx)
	defer giveUp()
	sent := make(chan error, 1)
	go func() {
		_, err := sender.Submit(senderCtx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.BaseCommand{CommandID: commandID, ThreadID: domain.NewThreadID(), Type: domain.CmdRuntimeRequestRespond},
			RequestID:   "req-1",
			Answers:     domain.UserInputAnswers{"token": "relayed-answer"},
		})
		sent <- err
	}()
	waitForPendingRelay(t, ctx, sender, commandID)
	claimed, ok, err := sender.Store().Relay().Claim(ctx, "owner")
	if err != nil || !ok {
		t.Fatalf("claim as the owner: claimed=%v err=%v", ok, err)
	}
	giveUp()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatalf("the sender should report giving up, got %v", err)
	}
	var sealed domain.RuntimeRequestRespondCommand
	if err := json.Unmarshal(claimed.Payload, &sealed); err != nil || sealed.AnswersRef == "" {
		t.Fatalf("the relayed command should carry sealed answers: ref=%q err=%v", sealed.AnswersRef, err)
	}
	vault, err := secrets.New(homeDir, nil)
	check.NoError(t, err, "secrets.New")
	if value, found, err := vault.TakeTemp(sealed.AnswersRef); err != nil || !found || !strings.Contains(value, "relayed-answer") {
		t.Fatalf("the owner may still apply the answers, but they are gone: value=%q found=%v err=%v", value, found, err)
	}
}

func TestTheOwnerDiscardsAttachmentsOfARelayedMessageItRejects(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	owner := openMockApp(t, ctx, t.TempDir(), mock.New(mock.WithInstanceID("mock")))
	notes := filepath.Join(t.TempDir(), "notes.txt")
	check.NoError(t, os.WriteFile(notes, []byte("user notes"), 0o600))
	commandID := domain.NewCommandID()
	handedOver, err := app.Attaching(ctx, owner, commandID, []string{notes}, func(attachments []domain.ChatAttachment) ([]domain.ChatAttachment, error) {
		payload, err := json.Marshal(domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{CommandID: commandID, ThreadID: domain.NewThreadID(), Type: domain.CmdMessageDispatch},
			Text:        "to a thread that does not exist",
			Attachments: attachments,
		})
		if err != nil {
			return nil, err
		}
		if submitted, err := owner.Store().Relay().Submit(ctx, commandID, domain.CmdMessageDispatch, payload); err != nil || !submitted {
			return nil, fmt.Errorf("hand the message to the owner: submitted=%v err=%w", submitted, err)
		}
		return attachments, nil
	})
	if err != nil || len(handedOver) != 1 {
		t.Fatalf("relay a message with one attachment and give up waiting: attachments=%+v err=%v", handedOver, err)
	}
	for {
		request, _, err := owner.Store().Relay().Get(ctx, commandID)
		check.NoError(t, err, "read the request")
		if request.Status == store.RelayRejected {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the owner never rejected the message, status %s", request.Status)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := os.Stat(handedOver[0].Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nobody is left to remove the rejected message's attachment (stat: %v)", err)
	}
}

func TestWaitingFromAnotherProcessEndsWhenTheThreadIsDeleted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, owner)
	created := createMockThread(t, ctx, owner, project.ID, "")
	sent, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdMessageDispatch},
		Text:        "hello",
	})
	check.NoError(t, err, "send")
	if _, err := owner.Engine().Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: created.Thread.ID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	check.NoError(t, owner.Drain(ctx), "drain")

	reader := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	waitCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer stopWaiting()
	if _, _, err := reader.WaitForSentMessage(waitCtx, created.Thread.ID, sent.MessageID); !errors.Is(err, orchestrator.ErrThreadDeleted) {
		t.Fatalf("waiting on a deleted thread should report the deletion, got %v", err)
	}
}

func storedText(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var tables []string
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	check.NoError(t, err, "list tables")
	for rows.Next() {
		var name string
		check.NoError(t, rows.Scan(&name), "scan table name")
		tables = append(tables, name)
	}
	check.NoError(t, errors.Join(rows.Err(), rows.Close()), "list tables")
	var dump strings.Builder
	for _, table := range tables {
		rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %q", table))
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatalf("read %s columns: %v", table, err)
		}
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				t.Fatalf("scan %s: %v", table, err)
			}
			for _, value := range values {
				fmt.Fprintf(&dump, "%s\n", value)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
	}
	return dump.String()
}

func TestDeletingAThreadForgetsPromptsRelayedFromAnotherProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, owner)
	created := createMockThread(t, ctx, owner, project.ID, "relayed-secret-title")
	reader := openMockApp(t, ctx, homeDir, adapter, app.WithSharedRead())
	approvalID := domain.NewRuntimeRequestID()
	adapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{RequestID: approvalID, Kind: domain.RequestKindCommand, Prompt: "Run it?"},
		TextDeltas: []string{"Done."},
	})
	const prompt, feedback = "relayed-secret-prompt", "approval-secret-feedback"
	sent, err := reader.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdMessageDispatch},
		Text:        prompt,
	})
	check.NoError(t, err, "relay the message")
	if _, err := owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool {
			return r.ID == approvalID && r.Status == domain.RuntimeRequestPending
		})
	}); err != nil {
		t.Fatalf("wait for the approval: %v", err)
	}
	accept := domain.ApprovalAccept
	if _, err := owner.Engine().Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   approvalID,
		Decision:    &accept,
		Feedback:    feedback,
	}); err != nil {
		t.Fatalf("answer the approval: %v", err)
	}
	if _, _, err := reader.WaitForSentMessage(ctx, created.Thread.ID, sent.MessageID); err != nil {
		t.Fatalf("wait for the relayed message: %v", err)
	}
	check.NoError(t, owner.Drain(ctx), "drain")
	if _, err := owner.Engine().Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: created.Thread.ID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	check.NoError(t, owner.Drain(ctx), "drain")
	stored := storedText(t, ctx, owner.Store().DB())
	dbPath := owner.Store().Path()
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read %s: %v", path, err)
		}
		stored += string(raw)
	}
	for _, text := range []string{prompt, feedback, "relayed-secret-title"} {
		if strings.Contains(stored, text) {
			t.Errorf("the deleted thread's %q is still stored", text)
		}
	}
}

func TestOpeningAHomePurgesThreadsDeletedBeforeTranscriptsWerePurged(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can remove attachments from a read-only directory, so no purge can get stuck")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	earlier := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, earlier)
	notes := filepath.Join(t.TempDir(), "notes.txt")
	check.NoError(t, os.WriteFile(notes, []byte("user notes"), 0o600))
	deleteTheOldWay := func(prompt string, attachmentPaths []string) domain.MessageDispatchCommand {
		t.Helper()
		created := createMockThread(t, ctx, earlier, project.ID, "Deleted long ago")
		base := domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: created.Thread.ID, Type: domain.CmdMessageDispatch}
		sent, err := app.Attaching(ctx, earlier, base.CommandID, attachmentPaths, func(attachments []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
			return earlier.SendMessage(ctx, domain.MessageDispatchCommand{BaseCommand: base, Text: prompt, Attachments: attachments})
		})
		check.NoError(t, err, "send")
		if _, _, err := earlier.WaitForSentMessage(ctx, created.Thread.ID, sent.MessageID); err != nil {
			t.Fatalf("wait: %v", err)
		}
		proj, _, err := earlier.Engine().Threads.GetThreadProjection(ctx, created.Thread.ID)
		check.NoError(t, err, "read thread")
		deletedAt := time.Now().UTC()
		proj.Thread.DeletedAt = &deletedAt
		check.NoError(t, earlier.Store().Projections().Upsert(ctx, proj, 0), "delete the thread the way older versions did")
		return domain.MessageDispatchCommand{BaseCommand: base, Text: prompt}
	}
	const prompt, reply = "legacy-secret-prompt", "legacy-secret-reply"
	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{reply}})
	purgeable := deleteTheOldWay(prompt, nil)
	deleteTheOldWay("stuck-prompt", []string{notes})
	check.NoError(t, earlier.Close(ctx), "close")
	payload, err := json.Marshal(purgeable)
	check.NoError(t, err)
	legacy, err := store.Open(ctx, config.DefaultConfig(homeDir).EffectiveDBPath())
	check.NoError(t, err, "reopen the store")
	if _, err := legacy.DB().ExecContext(ctx,
		`INSERT INTO relay_requests (request_id, owner_epoch, command_type, payload_json, status, created_at, updated_at)
		VALUES (?, 'older', ?, ?, ?, '', '')`,
		string(domain.NewCommandID()), string(purgeable.Type), string(payload), string(store.RelayApplied),
	); err != nil {
		t.Fatalf("keep a relayed copy the way older versions did: %v", err)
	}
	check.NoError(t, legacy.Close(), "close the store")
	attachmentsDir := filepath.Join(homeDir, "attachments")
	check.NoError(t, os.Chmod(attachmentsDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(attachmentsDir, 0o700) })

	upgraded := openMockApp(t, ctx, homeDir, adapter)
	check.NoError(t, upgraded.Drain(ctx), "drain")
	stored := storedText(t, ctx, upgraded.Store().DB())
	for _, text := range []string{prompt, reply} {
		if strings.Contains(stored, text) {
			t.Errorf("a thread deleted before upgrading still has %q stored", text)
		}
	}
	if tombstone, found, err := upgraded.Engine().Threads.GetThreadProjection(ctx, purgeable.ThreadID); err != nil || !found || tombstone.Thread.DeletedAt == nil {
		t.Fatalf("the deleted thread should keep its tombstone: found=%v err=%v", found, err)
	}
}

func TestAWorkflowAgentStepWhoseThreadIsDeletedReportsTheDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{WaitForSteer: true}))
	owner := openMockApp(t, ctx, t.TempDir(), adapter)
	project := addTempProject(t, ctx, owner)
	threadID := domain.NewThreadID()
	finished := make(chan error, 1)
	go func() {
		_, err := app.NewOrchestratorAgentRunner(owner.Engine(), owner.Registry(), owner.Config()).RunAgentStep(ctx, workflow.AgentStepRequest{
			RunID:        "wfr_deleted",
			ThreadID:     threadID,
			WorkflowName: "review",
			StepID:       "review",
			ProjectID:    project.ID,
			Prompt:       "Review the change",
			Provider:     "mock",
			Model:        "mock-1",
		})
		finished <- err
	}()
	for len(adapter.StartCalls()) == 0 {
		select {
		case err := <-finished:
			t.Fatalf("the step ended before its turn started: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for the step's turn")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := owner.Engine().Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := <-finished; !errors.Is(err, orchestrator.ErrThreadDeleted) {
		t.Fatalf("the step should report that its thread was deleted, got %v", err)
	}
}

func TestReadingCommandsNeverTurnAwayAProcessThatRunsWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"))
	open := func(opts ...app.Option) error {
		opened, err := app.Open(ctx, append([]app.Option{app.WithHomeDir(homeDir), app.WithExtraAdapters(adapter)}, opts...)...)
		if err != nil {
			return err
		}
		return opened.Close(ctx)
	}
	check.NoError(t, open(), "create the home")

	stop := make(chan struct{})
	readerFailures := make(chan error, 2)
	var readers sync.WaitGroup
	for range cap(readerFailures) {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := open(app.WithSharedRead()); err != nil {
					readerFailures <- err
					return
				}
			}
		})
	}
	var writerFailure error
	for range 20 {
		if writerFailure = open(); writerFailure != nil {
			break
		}
	}
	close(stop)
	readers.Wait()
	close(readerFailures)
	if writerFailure != nil {
		t.Fatalf("a process that runs work was turned away by readers: %v", writerFailure)
	}
	for err := range readerFailures {
		t.Fatalf("reader: %v", err)
	}
}

func TestWorkflowAgentStepsAreNotSentTwiceAfterACrash(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "crash")
	initTestGitRepo(t, repoDir)
	def, err := workflow.Parse([]byte(`
name: review
steps:
  - id: review
    type: agent
    provider: mock
    prompt: "Review the change"
`), "review.yaml")
	check.NoError(t, err, "parse workflow")

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapter.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{Message: "model overloaded"}})
	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Looks good"}, WaitForSteer: true})
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := ensureProject(t, ctx, owner, repoDir)

	paused, err := owner.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, nil, "")
	if !errors.Is(err, workflow.ErrStepFailed) {
		t.Fatalf("a failed agent run should pause the workflow, got %s: %v", paused.Status, err)
	}

	finished := make(chan error, 1)
	go func() {
		_, err := owner.Workflows().Resume(ctx, paused.ID)
		finished <- err
	}()
	var running domain.ThreadProjection
	for running.Thread.ID == "" {
		shells, err := owner.Store().Projections().ListShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
		check.NoError(t, err, "list threads")
		for _, shell := range shells {
			proj, _, err := owner.Engine().Threads.GetThreadProjection(ctx, shell.ID)
			check.NoError(t, err, "read thread")
			if slices.ContainsFunc(proj.ProviderTurns, func(turn domain.ProviderTurn) bool {
				return turn.Status == domain.ProviderTurnRunning
			}) {
				running = proj
			}
		}
		select {
		case err := <-finished:
			t.Fatalf("the workflow ended before the second attempt was running: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for the second attempt")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if prompts := len(adapter.StartCalls()); prompts != 2 {
		t.Fatalf("retrying a failed agent step should send the prompt again, sent %d times", prompts)
	}

	crashedRun, _, err := owner.Store().Workflows().GetRun(ctx, paused.ID)
	check.NoError(t, err, "read run")
	crashedSteps, err := owner.Store().Workflows().ListSteps(ctx, paused.ID)
	check.NoError(t, err, "read steps")
	reader := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithSharedRead())
	if seen, _, err := reader.Workflows().GetRun(ctx, paused.ID); err != nil || seen.Run.Status != domain.WorkflowRunRunning {
		t.Fatalf("reading while the owner works should leave the run alone: %s %v", seen.Run.Status, err)
	}

	if _, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: running.Thread.ID, Type: domain.CmdMessageDispatch},
		Text:         "finish",
		DispatchMode: domain.DispatchMode{Type: domain.DispatchSteerActive},
		CreatedBy:    domain.ActorUser,
	}); err != nil {
		t.Fatalf("finish the running turn: %v", err)
	}
	check.NoError(t, <-finished, "second attempt")
	answered, _, err := owner.Workflows().GetRun(ctx, paused.ID)
	if err != nil || !strings.Contains(answered.Steps[0].Output, "Looks good") {
		t.Fatalf("second attempt should record the answer: %+v %v", answered.Steps, err)
	}

	check.NoError(t, owner.Store().Workflows().UpsertRun(ctx, crashedRun), "restore crashed run")
	for _, step := range crashedSteps {
		check.NoError(t, owner.Store().Workflows().UpsertStep(ctx, step), "restore crashed step")
	}
	check.NoError(t, owner.Close(ctx), "close owner")

	restarted := mock.New(mock.WithInstanceID("mock"))
	lister := openMockApp(t, ctx, homeDir, restarted, app.WithSharedRead())
	if recovered, _, err := lister.Workflows().GetRun(ctx, paused.ID); err != nil || recovered.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("a run left running by a dead process should be paused: %s %v", recovered.Run.Status, err)
	}
	next := openMockApp(t, ctx, homeDir, restarted)
	resumed, err := next.Workflows().Resume(ctx, paused.ID)
	if err != nil || resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("resume after the crash: %s %v", resumed.Status, err)
	}
	detail, _, err := next.Workflows().GetRun(ctx, paused.ID)
	check.NoError(t, err, "read resumed run")
	if prompts := len(restarted.StartCalls()); prompts != 0 || detail.Steps[0].Output != answered.Steps[0].Output {
		t.Fatalf("resume should reuse the finished answer, sent the prompt %d more times and got %q", prompts, detail.Steps[0].Output)
	}
}

func TestAScheduledRunCutShortByAStopShowsAsFailedAfterRestart(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	stopped := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")))
	startedAt := time.Now().Add(-time.Minute).UTC()
	task := domain.ScheduledTask{
		ID:            domain.NewScheduledTaskID(),
		ProjectID:     "prj_release",
		Prompt:        "Ship the release",
		Schedule:      domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &startedAt},
		LastRunAt:     &startedAt,
		LastRunStatus: domain.ScheduledTaskStatusRunning,
		RunCount:      1,
	}
	check.NoError(t, stopped.Store().ScheduledTasks().Upsert(ctx, task), "save the claimed run")
	check.NoError(t, stopped.Close(ctx), "close")

	restarted := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")))
	settled, _, err := restarted.Store().ScheduledTasks().Get(ctx, task.ID)
	check.NoError(t, err, "read task")
	if settled.LastRunStatus != domain.ScheduledTaskStatusFailed || settled.LastRunError == "" {
		t.Fatalf("a run left running by a stopped process: lastRunStatus=%s lastRunError=%q", settled.LastRunStatus, settled.LastRunError)
	}
}

func TestResumedAgentStepIgnoresAnUnrelatedRunOnItsThread(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repoDir := filepath.Join(t.TempDir(), "unrelated")
	initTestGitRepo(t, repoDir)
	def, err := workflow.Parse([]byte(`
name: review
steps:
  - id: review
    type: agent
    provider: mock
    prompt: "Review the change"
`), "review.yaml")
	check.NoError(t, err, "parse workflow")

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapter.EnqueueScript(
		mock.TurnScript{FailWith: &domain.ProviderFailure{Message: "model overloaded"}},
		mock.TurnScript{TextDeltas: []string{"Unrelated answer"}, WaitForSteer: true},
		mock.TurnScript{TextDeltas: []string{"Task findings"}},
		mock.TurnScript{TextDeltas: []string{"Unrelated task follow-up"}},
		mock.TurnScript{TextDeltas: []string{"Workflow answer"}},
	)
	a := openMockApp(t, ctx, t.TempDir(), adapter)
	project := ensureProject(t, ctx, a, repoDir)

	paused, err := a.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, nil, "")
	if !errors.Is(err, workflow.ErrStepFailed) {
		t.Fatalf("a failed agent run should pause the workflow, got %s: %v", paused.Status, err)
	}
	detail, _, err := a.Workflows().GetRun(ctx, paused.ID)
	if err != nil || detail.Steps[0].ThreadID == nil {
		t.Fatalf("read paused run: %+v %v", detail.Steps, err)
	}
	stepThread := *detail.Steps[0].ThreadID
	send := func(text string, mode domain.DispatchModeType) {
		t.Helper()
		if _, err := a.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: stepThread, Type: domain.CmdMessageDispatch},
			Text:         text,
			DispatchMode: domain.DispatchMode{Type: mode},
			CreatedBy:    domain.ActorUser,
		}); err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
	}
	until := func(waitingFor string, ready func(domain.ThreadProjection) bool) {
		t.Helper()
		for {
			proj, _, err := a.Engine().Threads.GetThreadProjection(ctx, stepThread)
			check.NoError(t, err, "read step thread")
			if ready(proj) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s: %+v", waitingFor, proj.Runs)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	send("something else", domain.DispatchStartImmediately)
	until("the unrelated prompt to start", func(proj domain.ThreadProjection) bool {
		return slices.ContainsFunc(proj.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status == domain.ProviderTurnRunning
		})
	})
	if _, err := a.Engine().Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{ParentThreadID: stepThread, Task: "Look around"}); err != nil {
		t.Fatalf("delegate from the unrelated prompt: %v", err)
	}
	send("finish", domain.DispatchSteerActive)
	until("the unrelated task to report back", func(proj domain.ThreadProjection) bool {
		return len(proj.Runs) == 3 && proj.Runs[2].Status == domain.RunStatusCompleted
	})

	resumed, err := a.Workflows().Resume(ctx, paused.ID)
	if err != nil || resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("resume: %s %v", resumed.Status, err)
	}
	detail, _, err = a.Workflows().GetRun(ctx, paused.ID)
	check.NoError(t, err, "read resumed run")
	if output := detail.Steps[0].Output; output != "Workflow answer" {
		t.Fatalf("resume should send the workflow prompt again instead of adopting the unrelated run, got %q after %d prompts", output, len(adapter.StartCalls()))
	}
}

func TestEditingAQueuedPromptKeepsItsAttachmentsAndAddsNewOnes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repoDir := filepath.Join(t.TempDir(), "queued-attachments")
	initTestGitRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}))
	a := openTestApp(t, ctx, app.WithHomeDir(t.TempDir()), app.WithExtraAdapters(mockAdapter))
	project := ensureProject(t, ctx, a, repoDir)
	file := func(name string) string {
		path := filepath.Join(t.TempDir(), name)
		check.NoError(t, os.WriteFile(path, []byte(name), 0o644))
		return path
	}
	backend := a.TUIBackend()
	created, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:       project.ID,
		ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model-1"},
		AttachmentPaths: []string{file("first.txt")},
	})
	check.NoError(t, err, "CreateThread")
	tid := created.Thread.ID
	if err := backend.SendMessage(ctx, tui.SendMessageInput{
		ThreadID:        tid,
		Text:            "later",
		DispatchMode:    domain.DispatchQueueAfterActive,
		AttachmentPaths: []string{file("second.txt")},
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	queuedPrompt := func() (domain.RunID, []string) {
		proj, err := backend.GetThread(ctx, tid)
		check.NoError(t, err, "GetThread")
		queued := proj.Runs[len(proj.Runs)-1]
		var names []string
		for _, message := range proj.Messages {
			if message.ID == queued.UserMessageID {
				for _, attachment := range message.Attachments {
					names = append(names, attachment.Name)
				}
			}
		}
		return queued.ID, names
	}
	runID, _ := queuedPrompt()

	for _, edit := range []struct {
		text  string
		paths []string
	}{
		{text: "later with more", paths: []string{file("third.txt")}},
		{text: "later reworded"},
	} {
		if _, err := backend.EditQueuedRun(ctx, tui.EditQueuedRunInput{
			ThreadID: tid, RunID: runID, Text: edit.text, AttachmentPaths: edit.paths,
		}); err != nil {
			t.Fatalf("EditQueuedRun %q: %v", edit.text, err)
		}
		if _, names := queuedPrompt(); !slices.Equal(names, []string{"second.txt", "third.txt"}) {
			t.Fatalf("after %q the queued prompt has %v", edit.text, names)
		}
	}
}

func TestCheckpointsLeaveAnXocodeHomeInsideTheWorkspaceAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		layout func(repoDir, outside string) config.Config
	}{
		{"the home is a folder in the workspace", func(repoDir, _ string) config.Config {
			return config.DefaultConfig(filepath.Join(repoDir, ".xocode"))
		}},
		{"the home is the workspace root", func(repoDir, _ string) config.Config {
			return config.DefaultConfig(repoDir)
		}},
		{"only the database is in the workspace", func(repoDir, outside string) config.Config {
			cfg := config.DefaultConfig(outside)
			cfg.DBPath = filepath.Join(repoDir, "xocode.db")
			return cfg
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			repoDir := filepath.Join(t.TempDir(), "dotfiles")
			initTestGitRepo(t, repoDir)
			cfg := tc.layout(repoDir, t.TempDir())
			a := openTestApp(t, ctx,
				app.WithConfig(cfg),
				app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
				app.WithWorkerPollInterval(10*time.Millisecond),
			)
			vault, err := secrets.New(cfg.HomeDir, nil)
			check.NoError(t, err, "secrets.New")
			if _, err := vault.Put(ctx, "captured-api-key"); err != nil {
				t.Fatalf("Put: %v", err)
			}
			check.NoError(t, os.WriteFile(config.ConfigPath(cfg.HomeDir), []byte("[providers.mock.env]\nAPI_KEY = \"captured-api-key\"\n"), 0o600), "write config")
			installAgent := func(version string) string {
				path := filepath.Join(cfg.HomeDir, config.AgentsDirName, "demo", version, "agent")
				check.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				check.NoError(t, os.WriteFile(path, []byte("installed-agent-binary"), 0o755))
				return path
			}
			installAgent("1.0.0")
			project := ensureProject(t, ctx, a, repoDir)
			engine := a.Engine()
			thread, err := engine.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
				ProjectID:       project.ID,
				ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model-1"},
				RuntimeMode:     domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
			})
			check.NoError(t, err, "CreateThread")
			tid := thread.Thread.ID
			sent, err := engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
				BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
				Text:        "hello",
			})
			check.NoError(t, err, "SendMessage")
			if _, err := engine.Runs.WaitForRun(ctx, tid, *sent.RunID); err != nil {
				t.Fatalf("WaitForRun: %v", err)
			}
			proj, _, err := engine.Threads.GetThreadProjection(ctx, tid)
			check.NoError(t, err, "GetThreadProjection")
			database := filepath.Base(cfg.EffectiveDBPath())
			var baseline domain.Checkpoint
			for _, cp := range proj.Checkpoints {
				if cp.OrdinalWithinScope == 0 {
					baseline = cp
				}
				if err := exec.Command("git", "-C", repoDir, "grep", "-q", "-F", "captured-api-key", string(cp.Ref)).Run(); err == nil {
					t.Fatalf("checkpoint %d copied a saved secret into Git", cp.OrdinalWithinScope)
				}
				for _, path := range strings.Fields(runGit(t, repoDir, "ls-tree", "-r", "--name-only", string(cp.Ref))) {
					if strings.HasPrefix(filepath.Base(path), database) {
						t.Fatalf("checkpoint %d copied xocode's database file %s into Git", cp.OrdinalWithinScope, path)
					}
					if filepath.Base(path) == "agent" {
						t.Fatalf("checkpoint %d copied an agent installed in the home into Git: %s", cp.OrdinalWithinScope, path)
					}
				}
			}

			later, err := vault.Put(ctx, "saved-after-the-snapshot")
			check.NoError(t, err, "Put")
			laterAgent := installAgent("2.0.0")
			if _, err := engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
				BaseCommand:  domain.BaseCommand{ThreadID: tid, Type: domain.CmdCheckpointRollback},
				CheckpointID: baseline.ID,
				RestoreFiles: true,
			}, orchestrator.WithForceRollback(true)); err != nil {
				t.Fatalf("RollbackToCheckpoint: %v", err)
			}
			settled, err := engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool { return p.Thread.RollbackRequestID == nil })
			if err != nil || settled.Thread.RollbackFailure != nil {
				t.Fatalf("rollback: failure=%+v err=%v", settled.Thread.RollbackFailure, err)
			}
			if value, ok, err := vault.Get(ctx, later); err != nil || !ok || value != "saved-after-the-snapshot" {
				t.Fatalf("rollback removed a secret xocode saved: value=%q ok=%v err=%v", value, ok, err)
			}
			if _, err := os.Stat(laterAgent); err != nil {
				t.Fatalf("rollback removed an agent installed in the home: %v", err)
			}
		})
	}
}

func TestWaitingCommandsAndWorkflowStepsIncludeDelegatedWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "delegating")
	initTestGitRepo(t, repoDir)
	def, err := workflow.Parse([]byte(`
name: review
steps:
  - id: review
    type: agent
    provider: mock
    prompt: "Review the change"
`), "review.yaml")
	check.NoError(t, err, "parse workflow")
	adapter := mock.New(mock.WithInstanceID("mock"))
	adapter.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"Asked a helper"}, WaitForSteer: true},
		mock.TurnScript{TextDeltas: []string{"Helper findings"}, WaitForSteer: true},
		mock.TurnScript{TextDeltas: []string{"Review including the findings"}},
	)
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := ensureProject(t, ctx, owner, repoDir)
	finished := make(chan error, 1)
	var workflowRun domain.WorkflowRun
	go func() {
		run, err := owner.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, nil, "")
		workflowRun = run
		finished <- err
	}()
	until := func(waitingFor string, ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case err := <-finished:
				t.Fatalf("the workflow ended while waiting for %s: %v", waitingFor, err)
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", waitingFor)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	read := func(threadID domain.ThreadID) domain.ThreadProjection {
		t.Helper()
		proj, _, err := owner.Engine().Threads.GetThreadProjection(ctx, threadID)
		check.NoError(t, err, "read thread")
		return proj
	}
	hasRunningTurn := func(proj domain.ThreadProjection) bool {
		return slices.ContainsFunc(proj.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status == domain.ProviderTurnRunning
		})
	}
	var parent domain.ThreadProjection
	until("the step to start", func() bool {
		shells, err := owner.Store().Projections().ListShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
		check.NoError(t, err, "list threads")
		if len(shells) == 1 {
			parent = read(shells[0].ID)
		}
		return hasRunningTurn(parent)
	})
	task, err := owner.Engine().Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		ParentThreadID: parent.Thread.ID,
		Task:           "Look closer",
	})
	check.NoError(t, err, "delegate")
	until("the task to start", func() bool { return hasRunningTurn(read(task.ChildThreadID)) })
	snapshot, err := owner.TUIBackend().LoadSnapshot(ctx)
	if err != nil || !slices.ContainsFunc(snapshot.Threads, func(shell domain.ThreadShell) bool { return shell.ID == task.ChildThreadID }) {
		t.Fatalf("the terminal interface cannot see the delegated thread: %+v %v", snapshot.Threads, err)
	}
	finish := func(threadID domain.ThreadID) {
		t.Helper()
		if _, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdMessageDispatch},
			Text:         "finish",
			DispatchMode: domain.DispatchMode{Type: domain.DispatchSteerActive},
			CreatedBy:    domain.ActorUser,
		}); err != nil {
			t.Fatalf("finish the turn: %v", err)
		}
	}
	finish(parent.Thread.ID)
	until("the step's turn to complete", func() bool {
		return read(parent.Thread.ID).Runs[0].Status == domain.RunStatusCompleted
	})

	reader := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithSharedRead())
	waited := make(chan domain.ThreadProjection, 1)
	go func() {
		_, proj, err := reader.WaitForSentMessage(ctx, parent.Thread.ID, read(parent.Thread.ID).Runs[0].UserMessageID)
		if err != nil {
			t.Errorf("wait from another process: %v", err)
		}
		waited <- proj
	}()
	select {
	case <-waited:
		t.Fatal("a second process stopped waiting while the delegated task was running")
	case err := <-finished:
		t.Fatalf("the workflow ended while its delegated task was running: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	finish(task.ChildThreadID)
	check.NoError(t, <-finished, "workflow")
	detail, _, err := owner.Workflows().GetRun(ctx, workflowRun.ID)
	if err != nil || !strings.Contains(detail.Steps[0].Output, "Review including the findings") {
		t.Fatalf("expected the step to record the answer given after the task reported back: %+v %v", detail.Steps, err)
	}
	if seen := <-waited; len(seen.Runs) != 2 || seen.Runs[1].Status != domain.RunStatusCompleted {
		t.Fatalf("expected the second process to wait for the result turn, got %+v", seen.Runs)
	}

	adapter.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	followUp := domain.MessageID("msg_with_background_agent")
	if _, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: parent.Thread.ID, Type: domain.CmdMessageDispatch},
		MessageID:   followUp,
		Text:        "explore in the background",
		CreatedBy:   domain.ActorUser,
	}); err != nil {
		t.Fatalf("start another turn: %v", err)
	}
	until("the next turn to start", func() bool { return hasRunningTurn(read(parent.Thread.ID)) })
	current := read(parent.Thread.ID)
	run := current.Runs[len(current.Runs)-1]
	attempt := current.Attempts[slices.IndexFunc(current.Attempts, func(a domain.RunAttempt) bool { return a.ID == *run.ActiveAttemptID })]
	started := time.Now().UTC()
	background := domain.Subagent{
		ID: domain.NewNodeID(), RunID: &run.ID, ParentNodeID: attempt.RootNodeID,
		Status: domain.SubagentStatusRunning, StartedAt: &started,
	}
	report := func() {
		t.Helper()
		if err := owner.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type: provider.EventSubagentUpdated, ThreadID: parent.Thread.ID, RunID: &run.ID,
			ProviderSessionID: *attempt.ProviderSessionID, Subagent: &background,
		}); err != nil {
			t.Fatalf("report the background agent: %v", err)
		}
	}
	report()
	go func() {
		_, proj, err := reader.WaitForSentMessage(ctx, parent.Thread.ID, followUp)
		if err != nil {
			t.Errorf("wait from another process: %v", err)
		}
		waited <- proj
	}()
	finish(parent.Thread.ID)
	until("that turn to complete", func() bool {
		runs := read(parent.Thread.ID).Runs
		return runs[len(runs)-1].Status == domain.RunStatusCompleted
	})
	select {
	case <-waited:
		t.Fatal("a second process stopped waiting while a background agent was running")
	case <-time.After(300 * time.Millisecond):
	}
	background.Status = domain.SubagentStatusCompleted
	report()
	if seen := <-waited; len(seen.RunningSubagents()) != 0 {
		t.Fatalf("expected the second process to see the agent finished, got %+v", seen.Subagents)
	}
}

type failingDiscoverMockAdapter struct {
	*mock.Adapter
}

func (f *failingDiscoverMockAdapter) DiscoverModels(context.Context) (provider.ModelCatalog, error) {
	return provider.ModelCatalog{}, errors.New("live probe failed")
}

func TestAppResolveModelSelectionDoctorGuardAndDiscoverySource(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "custom-default-model"
	disabled := false
	cfg.Providers["disabled-acp"] = config.ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "Disabled ACP",
		Enabled:      &disabled,
		Command:      "disabled-acp-bin",
		DefaultModel: "disabled-model",
	}
	check.NoError(t, config.Save(cfg), "config.Save")

	liveAdapter := &discoveringMockAdapter{
		Adapter: mock.New(mock.WithInstanceID("mock-live")),
		catalog: provider.ModelCatalog{
			DefaultModel: "live-model",
			Source:       "live",
			Models:       []provider.ModelInfo{{ID: "live-model", DisplayName: "Live Model", IsDefault: true}},
		},
	}
	fallbackAdapter := &failingDiscoverMockAdapter{
		Adapter: mock.New(mock.WithInstanceID("mock-fallback")),
	}

	owner := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(liveAdapter, fallbackAdapter),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)

	selDefault, err := owner.ResolveModelSelection(nil, "", "")
	check.NoError(t, err, "ResolveModelSelection default")
	if selDefault.InstanceID != "claude" || selDefault.Model != "custom-default-model" {
		t.Fatalf("ResolveModelSelection default = %+v, want claude/custom-default-model", selDefault)
	}

	selCodex, err := owner.ResolveModelSelection(nil, "codex", "")
	check.NoError(t, err, "ResolveModelSelection codex")
	if selCodex.InstanceID != "codex" || selCodex.Model != cfg.Providers["codex"].DefaultModel {
		t.Fatalf("ResolveModelSelection codex = %+v, want codex/%s", selCodex, cfg.Providers["codex"].DefaultModel)
	}

	allDiscovered := owner.DiscoverAllProviderModels(ctx)
	sources := make(map[domain.ProviderInstanceID]string, len(allDiscovered))
	for _, entry := range allDiscovered {
		sources[entry.Probe.InstanceID] = entry.Source
	}
	if sources["mock-live"] != "live" {
		t.Fatalf("mock-live source = %q, want live", sources["mock-live"])
	}
	if sources["mock-fallback"] != "fallback" {
		t.Fatalf("mock-fallback source = %q, want fallback even when adapter is available", sources["mock-fallback"])
	}

	reader := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(liveAdapter, fallbackAdapter),
		app.WithSharedRead(),
	)

	if _, err := reader.Doctor(ctx, true); !errors.Is(err, app.ErrHomeInUse) {
		t.Fatalf("reader Doctor(fix=true) err = %v, want ErrHomeInUse", err)
	}

	report, err := reader.Doctor(ctx, false)
	check.NoError(t, err, "reader Doctor(fix=false)")
	if !report.Git.Available || report.Git.Version == "" || report.Git.Path == "" {
		t.Fatalf("expected git availability in doctor report, got %+v", report.Git)
	}
	var sawMockLive, sawDisabled bool
	for _, p := range report.Providers {
		if p.InstanceID == "mock-live" && p.Enabled && p.Available {
			sawMockLive = true
		}
		if p.InstanceID == "disabled-acp" && !p.Enabled {
			sawDisabled = true
		}
	}
	if !sawMockLive || !sawDisabled {
		t.Fatalf("expected mock-live (available) and disabled-acp (disabled) in doctor report, got %+v", report.Providers)
	}

	repoDir := filepath.Join(t.TempDir(), "wf-repo")
	initTestGitRepo(t, repoDir)
	project := ensureProject(t, ctx, owner, repoDir)
	def, err := workflow.Parse([]byte(`
name: gate-check
steps:
  - id: step1
    type: shell
    cmd: "echo ok"
  - id: ask1
    type: ask
    prompt: "Proceed?"
    choices:
      - value: yes
        label: Yes
      - value: no
        label: No
        require_reason: true
    on_choice:
      yes: continue
      no: cancel
`), "gate-check.yaml")
	check.NoError(t, err, "workflow.Parse")
	run, err := owner.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, nil, "")
	check.NoError(t, err, "Workflows().Start")
	overviews, err := owner.TUIBackend().ListWorkflows(ctx, project.ID)
	check.NoError(t, err, "ListWorkflows")
	if len(overviews) != 1 || overviews[0].Run.ID != run.ID || len(overviews[0].Steps) != 2 || len(overviews[0].Asks) != 1 {
		t.Fatalf("unexpected ListWorkflows result: %+v", overviews)
	}
}

func TestProviderEnvOverridesPreserveHostEnvironment(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "fake-claude.sh")
	script := "#!/bin/sh\nif [ -z \"$PATH\" ] || [ \"$XOCODE_ENV_TEST\" != \"present\" ]; then echo missing env >&2; exit 1; fi\necho \"2.1.350 (Claude Code)\"\n"
	check.NoError(t, os.WriteFile(fakeClaude, []byte(script), 0o755), "write fake claude")

	cfg := config.DefaultConfig(homeDir)
	claudeCfg := cfg.Providers["claude"]
	claudeCfg.Command = fakeClaude
	claudeCfg.Env = map[string]string{"XOCODE_ENV_TEST": "present"}
	cfg.Providers["claude"] = claudeCfg
	check.NoError(t, config.Save(cfg), "config.Save")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithWorkerPollInterval(10*time.Millisecond))

	adapter, ok := a.Registry().Get("claude")
	if !ok {
		t.Fatal("missing claude adapter")
	}
	probe := adapter.Probe(ctx)
	if !probe.Available {
		t.Fatalf("expected provider probe to preserve host PATH alongside config env, got %+v", probe)
	}
}

func TestDoctorPrunesOrphanAttachmentsAndCancelledDispatchCleansUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	a := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mock.New()),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)

	orphanID := domain.NewAttachmentID()
	orphanDir := filepath.Join(homeDir, "attachments", orphanID)
	check.NoError(t, os.MkdirAll(orphanDir, 0o700), "mkdir orphan attachment")
	check.NoError(t, os.WriteFile(filepath.Join(orphanDir, "note.txt"), []byte("stale"), 0o600), "write orphan attachment")

	report, err := a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor(fix=false)")
	if !slices.Contains(report.OrphanAttachments, orphanID) {
		t.Fatalf("expected orphan attachment reported, got %+v", report.OrphanAttachments)
	}

	fixed, err := a.Doctor(ctx, true)
	check.NoError(t, err, "Doctor(fix=true)")
	if fixed.Fix.PrunedAttachments != 1 {
		t.Fatalf("expected 1 pruned attachment, got %+v", fixed.Fix)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphan attachment directory removed, stat err = %v", err)
	}

	srcFile := filepath.Join(t.TempDir(), "cancelled.txt")
	check.NoError(t, os.WriteFile(srcFile, []byte("hello"), 0o600), "write srcFile")
	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, err = app.Attaching(cancelledCtx, a, domain.NewCommandID(), []string{srcFile}, func([]domain.ChatAttachment) (struct{}, error) {
		return struct{}{}, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from cancelled Attaching dispatch, got %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(homeDir, "attachments"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir attachments: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("cancelled dispatch must clean up imported attachments, found %d leftover", len(entries))
	}
}

type countingDiscoverMockAdapter struct {
	*mock.Adapter
	available bool
	calls     atomic.Int32
}

func (c *countingDiscoverMockAdapter) Probe(ctx context.Context) provider.ProbeResult {
	res := c.Adapter.Probe(ctx)
	res.Available = c.available
	return res
}

func (c *countingDiscoverMockAdapter) DiscoverModels(context.Context) (provider.ModelCatalog, error) {
	c.calls.Add(1)
	return provider.ModelCatalog{
		DefaultModel: "counted-model",
		Source:       "live",
		Models:       []provider.ModelInfo{{ID: "counted-model", DisplayName: "Counted", IsDefault: true}},
	}, nil
}

func TestCachedProviderModelsCachesAndSkipsUnavailableAdapters(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	avail := &countingDiscoverMockAdapter{
		Adapter:   mock.New(mock.WithInstanceID("mock-avail")),
		available: true,
	}
	unavail := &countingDiscoverMockAdapter{
		Adapter:   mock.New(mock.WithInstanceID("mock-unavail")),
		available: false,
	}

	a := openTestApp(t, ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithExtraAdapters(avail, unavail),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)

	_ = a.CachedProviderModels(ctx)
	_ = a.CachedProviderModels(ctx)

	if got := avail.calls.Load(); got != 1 {
		t.Fatalf("expected CachedProviderModels to invoke DiscoverModels once for available adapter, got %d", got)
	}
	if got := unavail.calls.Load(); got != 0 {
		t.Fatalf("expected DiscoverModels to be skipped for unavailable adapter, got %d calls", got)
	}
}

func TestAppConfigAndUpdateConfigAreRaceFree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := openTestApp(t, ctx, app.WithHomeDir(t.TempDir()), app.WithDisableCheckpoints(true))

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 20 {
			if _, err := a.UpdateConfig(func(cfg *config.Config) error {
				cfg.CustomInstructions = fmt.Sprintf("instructions-%d", i)
				cfg.DisabledSkills = []string{fmt.Sprintf("skill-%d", i)}
				return nil
			}); err != nil {
				t.Errorf("UpdateConfig: %v", err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 40 {
			cfg := a.Config()
			cfg.DisabledSkills = append(cfg.DisabledSkills, "local-mutation")
		}
	})
	wg.Wait()

	final := a.Config()
	if final.CustomInstructions != "instructions-19" {
		t.Fatalf("final CustomInstructions = %q, want instructions-19", final.CustomInstructions)
	}
	if len(final.DisabledSkills) != 1 || final.DisabledSkills[0] != "skill-19" {
		t.Fatalf("final DisabledSkills = %v, want [skill-19]", final.DisabledSkills)
	}
}

func TestFollowUpDuringProviderStartupWaitsForNextTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opened, release := make(chan struct{}), make(chan struct{})
	adapter := mock.New(mock.WithOpenHook(func(ctx context.Context) error {
		close(opened)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}))
	a := openMockApp(t, ctx, t.TempDir(), adapter, app.WithDisableCheckpoints(true))
	project := addTempProject(t, ctx, a)
	backend := a.TUIBackend()
	created, err := backend.CreateThread(ctx, tui.CreateThreadInput{ProjectID: project.ID, ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()}, InitialMessage: "first"})
	check.NoError(t, err, "start first turn")
	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	id := created.Thread.ID
	err = backend.SendMessage(ctx, tui.SendMessageInput{ThreadID: id, Text: "second"})
	check.NoError(t, err, "send during startup")
	pending, err := backend.GetThread(ctx, id)
	check.NoError(t, err, "load pending turns")
	close(release)
	if len(pending.QueuedPrompts()) != 1 {
		t.Fatalf("expected the follow-up to queue during startup, got %+v", pending.Runs)
	}
	check.NoError(t, a.Drain(ctx), "finish both turns")
	if len(adapter.StartCalls()) != 2 || len(adapter.SteerCalls()) != 0 {
		t.Fatalf("expected two turns, got %d starts and %d steers", len(adapter.StartCalls()), len(adapter.SteerCalls()))
	}
}

type changingDefaultAdapter struct {
	*discoveringMockAdapter
}

func (a changingDefaultAdapter) Probe(ctx context.Context) provider.ProbeResult {
	probe := a.Adapter.Probe(ctx)
	if a.discoverCalls.Load() > 0 {
		probe.DefaultModel = a.catalog.DefaultModel
	}
	return probe
}

func TestACPDiscoveryDoesNotOverrideTheSessionDefault(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	adapter := changingDefaultAdapter{&discoveringMockAdapter{
		Adapter: mock.New(mock.WithDriver(domain.DriverACP), mock.WithInstanceID("dynamic")),
		catalog: provider.ModelCatalog{DefaultModel: "discovered", Models: []provider.ModelInfo{{ID: "discovered"}}},
	}}
	a := openMockApp(t, ctx, t.TempDir(), adapter, app.WithDisableCheckpoints(true))
	project := addTempProject(t, ctx, a)
	before, err := a.ResolveModelSelection(&project, adapter.InstanceID(), "")
	check.NoError(t, err, "resolve before discovery")
	backend := a.TUIBackend()
	_, _, err = a.DiscoverProviderModelsFor(ctx, adapter.InstanceID())
	check.NoError(t, err, "discover provider models")
	created, err := backend.CreateThread(ctx, tui.CreateThreadInput{ProjectID: project.ID, ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()}})
	check.NoError(t, err, "create after discovery")
	if after := created.Thread.ModelSelection; after.Model != before.Model || after.Model != "" {
		t.Fatalf("ACP session default was overridden, before %q, after %q", before.Model, after.Model)
	}
	explicit, err := a.ResolveModelSelection(&project, adapter.InstanceID(), adapter.catalog.DefaultModel)
	check.NoError(t, err, "explicit choice")
	if explicit.Model != adapter.catalog.DefaultModel {
		t.Fatalf("lost explicit choice, got %q", explicit.Model)
	}
}
