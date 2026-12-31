package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	"modernc.org/sqlite"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit"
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

	cfg := testkit.ConfigWithoutProviderCLIs(homeDir)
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
			if ev.Type == tui.EventThreadUpdated && ev.ThreadID == createdProj.Thread.ID && ev.Shell != nil {
				gotUpdate = true
				if ev.Shell.Status == domain.ShellStatusCompleted {
					goto doneWaiting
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

	var runBatch func(cmd tea.Cmd)
	runBatch = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, subCmd := range batch {
				runBatch(subCmd)
			}
			return
		}
		if msg != nil {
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
	cfg := testkit.ConfigWithoutProviderCLIs(homeDir)
	cfg.Defaults.Effort = "high"
	cfg.Defaults.FastMode = true

	claudeCfg := cfg.Providers["claude"]
	claudeCfg.Models = []string{"custom-claude-slug"}
	cfg.Providers["claude"] = claudeCfg

	codexCfg := cfg.Providers["codex"]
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

func TestAThreadStartedInAnotherThreadsWorktreeSharesItWithoutOwningIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)
	check.NoError(t, config.Save(testkit.ConfigWithoutProviderCLIs(homeDir)), "save config")
	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")))
	project := ensureProject(t, ctx, a, repoDir)
	start := func(in app.CreateThreadInput) (domain.ThreadProjection, error) {
		in.ProjectID, in.ModelSelection = project.ID, domain.ModelSelection{InstanceID: "mock"}
		return a.CreateThread(ctx, in)
	}
	isolated, local := true, false

	owner, err := start(app.CreateThreadInput{Worktree: &isolated})
	check.NoError(t, err, "create owner")
	guest, err := start(app.CreateThreadInput{WorktreeFromThread: owner.Thread.ID})
	check.NoError(t, err, "create guest")
	if guest.Thread.WorktreePath != owner.Thread.WorktreePath || guest.Thread.Branch != owner.Thread.Branch || guest.Thread.WorktreeOwned {
		t.Fatalf("guest = path %q branch %q owned %v, want %q %q false", guest.Thread.WorktreePath, guest.Thread.Branch, guest.Thread.WorktreeOwned, owner.Thread.WorktreePath, owner.Thread.Branch)
	}
	_, err = a.DeleteThread(ctx, guest.Thread.ID, false)
	check.NoError(t, err, "delete guest")
	if _, err := os.Stat(owner.Thread.WorktreePath); err != nil {
		t.Fatalf("owner worktree after deleting guest: %v", err)
	}

	rootThread, err := start(app.CreateThreadInput{Worktree: &local})
	check.NoError(t, err, "create local thread")
	if _, err := start(app.CreateThreadInput{WorktreeFromThread: rootThread.Thread.ID}); !errors.Is(err, app.ErrSourceWorktree) {
		t.Fatalf("sharing a thread without a worktree: err = %v", err)
	}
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

func openTestApp(t *testing.T, ctx context.Context, opts ...app.Option) *app.App {
	t.Helper()
	opened, err := app.Open(ctx, opts...)
	check.NoError(t, err, "open app")
	t.Cleanup(func() { _ = opened.Close(context.Background()) })
	return opened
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

	_, err := app.Open(ctx, app.WithHomeDir(homeDir))
	if !errors.Is(err, app.ErrHomeInUse) {
		t.Fatalf("expected occupied home, got %v", err)
	}
	assertNotUpgraded(err)
}

func TestOpeningAHomeLeftSharedByAnOlderVersionMakesItPrivate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := filepath.Join(t.TempDir(), "home")
	check.NoError(t, os.Mkdir(homeDir, 0o700))
	check.NoError(t, os.Chmod(homeDir, 0o755))
	openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")))
	info, err := os.Stat(homeDir)
	check.NoError(t, err)
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Fatalf("the home still has mode %#o, other local users can read it", mode)
	}
}

func TestWaitingEndsWhenTheThreadIsDeleted(t *testing.T) {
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

	waitCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer stopWaiting()
	if _, _, err := owner.WaitForSentMessage(waitCtx, created.Thread.ID, sent.MessageID); !errors.Is(err, orchestrator.ErrThreadDeleted) {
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

func TestDeletingAThreadForgetsPromptsAndFeedback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, owner)
	created := createMockThread(t, ctx, owner, project.ID, "relayed-secret-title")
	approvalID := domain.NewRuntimeRequestID()
	adapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{RequestID: approvalID, Kind: domain.RequestKindCommand, Prompt: "Run it?"},
		TextDeltas: []string{"Done."},
	})
	const prompt, feedback = "relayed-secret-prompt", "approval-secret-feedback"
	sent, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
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
	if _, _, err := owner.WaitForSentMessage(ctx, created.Thread.ID, sent.MessageID); err != nil {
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
	_, err = legacy.DB().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version>=9;
 CREATE TABLE home_owner (id INTEGER PRIMARY KEY, epoch TEXT);
 CREATE TABLE relay_requests (request_id TEXT PRIMARY KEY, owner_epoch TEXT, command_type TEXT, payload_json TEXT, status TEXT, created_at TEXT, updated_at TEXT);`)
	check.NoError(t, err, "restore previous relay schema")
	if _, err := legacy.DB().ExecContext(ctx,
		`INSERT INTO relay_requests (request_id, owner_epoch, command_type, payload_json, status, created_at, updated_at)
		VALUES (?, 'older', ?, ?, ?, '', '')`,
		string(domain.NewCommandID()), string(purgeable.Type), string(payload), "applied",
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
		_, err := app.NewOrchestratorAgentRunner(owner.Engine(), owner.Registry(), owner.Config).RunAgentStep(ctx, workflow.AgentStepRequest{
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
	if seen, _, err := owner.Workflows().GetRun(ctx, paused.ID); err != nil || seen.Run.Status != domain.WorkflowRunRunning {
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
	lister := openMockApp(t, ctx, homeDir, restarted)
	if recovered, _, err := lister.Workflows().GetRun(ctx, paused.ID); err != nil || recovered.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("a run left running by a dead process should be paused: %s %v", recovered.Run.Status, err)
	}
	next := lister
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
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{WaitForSteer: true})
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

	proj, err := backend.GetThread(ctx, tid)
	check.NoError(t, err, "read queued attachments")
	queued, ok := proj.RunPrompt(proj.QueuedPrompts()[0])
	if !ok || len(queued.Attachments) != 2 {
		t.Fatal("missing attachments")
	}
	edit := func(original, ids []string) error {
		_, err := backend.EditQueuedRun(ctx, tui.EditQueuedRunInput{ThreadID: tid, RunID: runID, Text: "revised", AttachmentEdit: &domain.QueueAttachmentEdit{OriginalIDs: original, Order: ids}})
		return err
	}
	both := domain.AttachmentIDsOf(queued.Attachments)
	if err := edit(both[:1], both[:1]); err == nil {
		t.Fatal("stale edit removed a concurrent upload")
	}
	if err := edit(both, []string{domain.NewAttachmentID()}); err == nil {
		t.Fatal("accepted foreign attachment")
	}
	check.NoError(t, edit(both, both[1:]), "drop one")
	if _, names := queuedPrompt(); !slices.Equal(names, []string{"third.txt"}) {
		t.Fatalf("remaining files: %v", names)
	}
	prepended, err := backend.EditQueuedRun(ctx, tui.EditQueuedRunInput{
		ThreadID: tid, RunID: runID, Text: "revised", AttachmentPaths: []string{file("third.txt")},
		AttachmentEdit: &domain.QueueAttachmentEdit{OriginalIDs: both[1:], Order: []string{domain.NewAttachmentSlot, both[1]}},
	})
	check.NoError(t, err, "prepend a second file with the same name")
	revised, ok := prepended.RunPrompt(prepended.QueuedPrompts()[0])
	if !ok || len(revised.Attachments) != 2 || revised.Attachments[1].ID != both[1] || revised.Attachments[0].ID == both[1] {
		t.Fatal("saved files do not match chip order")
	}
	check.NoError(t, edit(domain.AttachmentIDsOf(revised.Attachments), nil), "drop all")
	_, err = a.Engine().Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return (orchestrator.CommandPolicy{}).HasRunningProviderTurn(&p, (orchestrator.CommandPolicy{}).ActiveRun(&p))
	})
	check.NoError(t, err, "wait for turn")
	check.NoError(t, backend.SendMessage(ctx, tui.SendMessageInput{ThreadID: tid, Text: "finish", DispatchMode: domain.DispatchSteerActive}), "finish active turn")
	check.NoError(t, a.WaitThread(ctx, tid), "deliver queued prompt")
	calls := mockAdapter.StartCalls()
	if len(calls) != 2 || calls[1].Message.Text != "revised" || len(calls[1].Message.Attachments) != 0 {
		t.Fatalf("unexpected provider input: %+v", calls)
	}
	for _, file := range queued.Attachments {
		if _, err := os.Stat(file.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed attachment still on disk: %v", err)
		}
	}
	check.NoError(t, backend.SendMessage(ctx, tui.SendMessageInput{ThreadID: tid, Text: "new session", FreshContext: true}), "send fresh")
	check.NoError(t, a.WaitThread(ctx, tid), "fresh turn")
	if next := mockAdapter.StartCalls(); len(next) != 3 || next[2].ProviderThread.ID == calls[1].ProviderThread.ID || len(next[2].AppContext) != 0 {
		t.Fatal("fresh prompt reused the previous conversation")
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
			draftFiles := []string{config.DraftsPath(cfg.HomeDir), filepath.Join(config.DraftAttachmentsDir(cfg.HomeDir), "clipboard.png")}
			check.NoError(t, os.MkdirAll(config.DraftAttachmentsDir(cfg.HomeDir), 0o700))
			for _, path := range draftFiles {
				check.NoError(t, os.WriteFile(path, []byte("private draft"), 0o600))
			}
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
					if slices.Contains(draftFiles, filepath.Join(repoDir, path)) {
						t.Fatalf("checkpoint %d copied a private draft into Git: %s", cp.OrdinalWithinScope, path)
					}
					if filepath.Base(path) == "agent" {
						t.Fatalf("checkpoint %d copied an agent installed in the home into Git: %s", cp.OrdinalWithinScope, path)
					}
				}
			}

			later, err := vault.Put(ctx, "saved-after-the-snapshot")
			check.NoError(t, err, "Put")
			laterAgent := installAgent("2.0.0")
			for _, path := range draftFiles {
				check.NoError(t, os.WriteFile(path, []byte("updated draft"), 0o600))
			}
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
			for _, path := range draftFiles {
				if data, err := os.ReadFile(path); err != nil || string(data) != "updated draft" {
					t.Fatalf("rollback changed draft %s: contents=%q err=%v", path, data, err)
				}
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

	waited := make(chan domain.ThreadProjection, 1)
	go func() {
		_, proj, err := owner.WaitForSentMessage(ctx, parent.Thread.ID, read(parent.Thread.ID).Runs[0].UserMessageID)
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
		_, proj, err := owner.WaitForSentMessage(ctx, parent.Thread.ID, followUp)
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
	cfg := testkit.ConfigWithoutProviderCLIs(homeDir)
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

	report, err := owner.Doctor(ctx, false)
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

func TestProviderEnvResolvesOnePasswordReferencesOnLaunch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const resolvedSecret = "sk-resolved-from-1password-9876543210"
	const opRef = "op://Dev/TestProvider/api_key"

	connectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/vaults":
			_, _ = w.Write([]byte(`[{"id":"v1","name":"Dev"}]`))
		case "/v1/vaults/v1/items":
			_, _ = w.Write([]byte(`[{"id":"i1","title":"TestProvider"}]`))
		case "/v1/vaults/v1/items/i1":
			_, _ = w.Write([]byte(`{"fields":[{"id":"f1","label":"api_key","value":"` + resolvedSecret + `"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer connectServer.Close()

	opClient := secrets.NewOnePassword(func(key string) string {
		switch key {
		case "OP_CONNECT_HOST":
			return connectServer.URL
		case "OP_CONNECT_TOKEN":
			return "test-connect-token"
		default:
			return ""
		}
	})

	homeDir := t.TempDir()
	binDir := t.TempDir()
	envOut := filepath.Join(t.TempDir(), "captured-env.txt")
	fakeClaude := filepath.Join(binDir, "fake-claude-op.sh")
	script := "#!/bin/sh\nprintf '%s' \"$XOCODE_OP_SECRET\" > " + envOut + "\nprintf '{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"ok\"}\\n'\n"
	check.NoError(t, os.WriteFile(fakeClaude, []byte(script), 0o755), "write fake claude")

	cfg := config.DefaultConfig(homeDir)
	claudeCfg := cfg.Providers["claude"]
	claudeCfg.Command = fakeClaude
	claudeCfg.Env = map[string]string{"XOCODE_OP_SECRET": opRef}
	cfg.Providers["claude"] = claudeCfg
	check.NoError(t, config.Save(cfg), "config.Save")

	a := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithOnePassword(opClient),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)

	if got := a.Config().Providers["claude"].Env["XOCODE_OP_SECRET"]; got != opRef {
		t.Fatalf("config must keep raw op:// reference, got %q", got)
	}

	adapter, ok := a.Registry().Get("claude")
	if !ok {
		t.Fatal("missing claude adapter")
	}
	tg, ok := adapter.(provider.TextGenerator)
	if !ok {
		t.Fatal("claude adapter must implement TextGenerator")
	}
	if _, err := tg.GenerateText(ctx, provider.TextRequest{Prompt: "ping"}); err != nil {
		t.Fatalf("GenerateText with op:// env failed: %v", err)
	}
	captured, err := os.ReadFile(envOut)
	check.NoError(t, err, "read captured env")
	if string(captured) != resolvedSecret {
		t.Fatalf("child process received XOCODE_OP_SECRET=%q, want %q", string(captured), resolvedSecret)
	}

	brokenHome := t.TempDir()
	brokenCfg := config.DefaultConfig(brokenHome)
	brokenClaude := brokenCfg.Providers["claude"]
	brokenClaude.Command = fakeClaude
	brokenClaude.Env = map[string]string{"XOCODE_OP_SECRET": "op://Dev/MissingItem/api_key"}
	brokenCfg.Providers["claude"] = brokenClaude
	check.NoError(t, config.Save(brokenCfg), "config.Save broken")

	brokenApp := openTestApp(t, ctx,
		app.WithHomeDir(brokenHome),
		app.WithOnePassword(opClient),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	brokenAdapter, ok := brokenApp.Registry().Get("claude")
	if !ok {
		t.Fatal("missing broken claude adapter")
	}
	_, err = brokenAdapter.(provider.TextGenerator).GenerateText(ctx, provider.TextRequest{Prompt: "ping"})
	if err == nil {
		t.Fatal("expected error when op:// resolution fails")
	}
	if !strings.Contains(err.Error(), "XOCODE_OP_SECRET") || !strings.Contains(err.Error(), "MissingItem") {
		t.Fatalf("expected actionable error naming env var and missing item, got %q", err.Error())
	}
}

func TestTUIBackendTempSecretLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var opHits atomic.Int32
	connectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opHits.Add(1)
		switch r.URL.Path {
		case "/v1/vaults":
			_, _ = w.Write([]byte(`[{"id":"v1","name":"Vault"}]`))
		case "/v1/vaults/v1/items":
			_, _ = w.Write([]byte(`[{"id":"i1","title":"Item"}]`))
		case "/v1/vaults/v1/items/i1":
			_, _ = w.Write([]byte(`{"fields":[{"id":"f1","label":"field","value":"leaked-op-secret"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer connectServer.Close()

	opClient := secrets.NewOnePassword(func(key string) string {
		switch key {
		case "OP_CONNECT_HOST":
			return connectServer.URL
		case "OP_CONNECT_TOKEN":
			return "test-connect-token"
		default:
			return ""
		}
	})

	homeDir := t.TempDir()
	a := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithOnePassword(opClient),
		app.WithExtraAdapters(mock.New()),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	backend := app.NewTUIBackend(a)

	path, err := backend.WriteTempSecret(ctx, "sk-temp-lifecycle-secret")
	check.NoError(t, err, "WriteTempSecret")
	info, err := os.Stat(path)
	check.NoError(t, err, "Stat temp secret")
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}
	content, err := os.ReadFile(path)
	check.NoError(t, err, "ReadFile temp secret")
	if string(content) != "sk-temp-lifecycle-secret" {
		t.Fatalf("temp secret content = %q", string(content))
	}
	check.NoError(t, backend.DeleteTempSecret(ctx, path), "DeleteTempSecret")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp secret to be deleted, stat err = %v", err)
	}

	const opRef = "op://Vault/Item/field"
	opPath, err := backend.WriteTempSecret(ctx, opRef)
	check.NoError(t, err, "WriteTempSecret literal op://")
	opContent, err := os.ReadFile(opPath)
	check.NoError(t, err, "ReadFile literal op://")
	if string(opContent) != opRef {
		t.Fatalf("UIWriteTempSecret must write op:// literally, got %q", string(opContent))
	}
	if opHits.Load() != 0 {
		t.Fatalf("UIWriteTempSecret must not resolve 1Password references, got %d requests", opHits.Load())
	}
	check.NoError(t, backend.DeleteTempSecret(ctx, opPath), "DeleteTempSecret literal op://")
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
	_, err = app.Attaching(cancelledCtx, a, domain.NewCommandID(), []string{srcFile}, func(files []domain.ChatAttachment) (struct{}, error) {
		_, _ = a.Doctor(ctx, true)
		if raw, err := os.ReadFile(files[0].Path); err != nil || string(raw) != "hello" {
			t.Fatalf("repair removed a pending attachment: %v", err)
		}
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
		app.WithConfig(testkit.ConfigWithoutProviderCLIs(t.TempDir())),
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

func TestAppConfigDoesNotBlockDuringConfigWrites(t *testing.T) {
	t.Parallel()

	t.Run("UpdateConfigCallback", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		a := openTestApp(t, ctx, app.WithHomeDir(t.TempDir()), app.WithDisableCheckpoints(true))

		entered := make(chan struct{})
		release := make(chan struct{})
		writeErr := make(chan error, 1)
		var releaseOnce sync.Once
		unlockWriter := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() {
			unlockWriter()
			<-writeErr
		}()

		go func() {
			_, err := a.UpdateConfig(func(cfg *config.Config) error {
				close(entered)
				<-release
				cfg.CustomInstructions = "updated-via-callback"
				return nil
			})
			writeErr <- err
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for UpdateConfig callback to start")
		}

		readDone := make(chan config.Config, 1)
		go func() {
			readDone <- a.Config()
		}()

		select {
		case got := <-readDone:
			if got.CustomInstructions != "" {
				t.Fatalf("Config() during uncommitted write = %q, want empty", got.CustomInstructions)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("App.Config blocked while UpdateConfig was running")
		}

		unlockWriter()
		if err := <-writeErr; err != nil {
			t.Fatalf("UpdateConfig: %v", err)
		}
		writeErr <- nil
		if got := a.Config().CustomInstructions; got != "updated-via-callback" {
			t.Fatalf("Config() after UpdateConfig = %q, want updated-via-callback", got)
		}
	})

	t.Run("ExternalConfigLock", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		homeDir := t.TempDir()
		a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithDisableCheckpoints(true))

		editable, hash, err := a.StoredConfigForEdit()
		check.NoError(t, err, "StoredConfigForEdit")
		editable.CustomInstructions = "updated-after-lock"

		locked := make(chan struct{})
		releaseLock := make(chan struct{})
		lockErr := make(chan error, 1)
		saveErr := make(chan error, 1)
		var releaseOnce sync.Once
		unlockExternal := func() { releaseOnce.Do(func() { close(releaseLock) }) }
		defer func() {
			unlockExternal()
			<-lockErr
			<-saveErr
		}()

		go func() {
			lockErr <- config.WithLock(homeDir, func(string) error {
				close(locked)
				<-releaseLock
				return nil
			})
		}()

		select {
		case <-locked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out acquiring external config.lock")
		}

		go func() {
			_, _, err := a.SaveConfigChecked(editable, hash, false)
			saveErr <- err
		}()

		time.Sleep(30 * time.Millisecond)

		readDone := make(chan config.Config, 1)
		go func() {
			readDone <- a.Config()
		}()

		select {
		case got := <-readDone:
			if got.CustomInstructions != "" {
				t.Fatalf("Config() while SaveConfigChecked waits on lock = %q, want empty", got.CustomInstructions)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("App.Config blocked while SaveConfigChecked waited on external config.lock")
		}

		unlockExternal()
		if err := <-lockErr; err != nil {
			t.Fatalf("external WithLock: %v", err)
		}
		lockErr <- nil
		if err := <-saveErr; err != nil {
			t.Fatalf("SaveConfigChecked: %v", err)
		}
		saveErr <- nil
		if got := a.Config().CustomInstructions; got != "updated-after-lock" {
			t.Fatalf("Config() after SaveConfigChecked = %q, want updated-after-lock", got)
		}
	})
}

func BenchmarkConfigReadDuringWrite(b *testing.B) {
	ctx := context.Background()
	a, err := app.Open(ctx, app.WithHomeDir(b.TempDir()), app.WithDisableCheckpoints(true))
	if err != nil {
		b.Fatalf("open app: %v", err)
	}
	b.Cleanup(func() { _ = a.Close(context.Background()) })

	stop := make(chan struct{})
	writerStarted := make(chan struct{})
	writerDone := make(chan error, 1)
	var writes atomic.Int64
	go func() {
		var startedOnce sync.Once
		for i := 0; ; i++ {
			select {
			case <-stop:
				writerDone <- nil
				return
			default:
			}
			_, err := a.UpdateConfig(func(cfg *config.Config) error {
				startedOnce.Do(func() { close(writerStarted) })
				cfg.CustomInstructions = fmt.Sprintf("bench-%d", i)
				return nil
			})
			if err != nil {
				writerDone <- err
				return
			}
			writes.Add(1)
		}
	}()
	<-writerStarted

	var mu sync.Mutex
	var samples []int64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		local := make([]int64, 0, 1024)
		for pb.Next() {
			start := time.Now()
			_ = a.Config()
			local = append(local, time.Since(start).Nanoseconds())
		}
		mu.Lock()
		samples = append(samples, local...)
		mu.Unlock()
	})
	b.StopTimer()

	close(stop)
	if err := <-writerDone; err != nil {
		b.Fatalf("writer UpdateConfig: %v", err)
	}

	if len(samples) > 0 {
		slices.Sort(samples)
		p99Idx := int(float64(len(samples)-1) * 0.99)
		b.ReportMetric(float64(samples[p99Idx]), "p99-ns/op")
		b.ReportMetric(float64(samples[len(samples)-1]), "max-ns/op")
	}
	b.ReportMetric(float64(writes.Load()), "writes")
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

func TestAgentWorkflowRunsWithTheModesCheckedAtStart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	adapter := mock.New()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Defaults.RuntimeMode = domain.RuntimeModeFullAccess
	owner := openMockApp(t, ctx, cfg.HomeDir, adapter, app.WithConfig(cfg))
	project := addTempProject(t, ctx, owner)
	created, err := owner.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Coordinator",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "create coordinator")
	id := created.Thread.ID
	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true}, mock.TurnScript{TextDeltas: []string{"done"}})
	_, err = owner.SendPrompt(ctx, app.MessageInput{ThreadID: id, Text: "coordinate"})
	check.NoError(t, err, "start coordinator")
	_, err = owner.Engine().Threads.WaitForCondition(ctx, id, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool { return turn.Status == domain.ProviderTurnRunning })
	})
	check.NoError(t, err, "wait for coordinator")
	tools, ok := adapter.ToolServer(id)
	if !ok {
		t.Fatal("coordinator did not receive tools")
	}
	mode := func(m domain.RuntimeMode) {
		_, err := owner.UpdateConfig(func(c *config.Config) error { c.Defaults.RuntimeMode = m; return nil })
		check.NoError(t, err, "change defaults")
	}
	mode(domain.RuntimeModeApprovalRequired)
	wfDir := filepath.Join(project.WorkspaceRoot, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o700), "create workflows dir")
	path := filepath.Join(wfDir, "check.yaml")
	check.NoError(t, os.WriteFile(path, []byte("name: check\nsteps:\n  - id: gate\n    type: wait\n    channel: ready\n  - id: verify\n    type: agent\n    provider: mock\n    prompt: check\n"), 0o600), "save workflow")
	call := func(args string) {
		raw, err := mcpserver.CallOnce(ctx, tools, "xo_workflow", args)
		check.NoError(t, err, "call workflow")
		var result struct{ IsError bool }
		check.NoError(t, json.Unmarshal([]byte(raw), &result), "decode result")
		if result.IsError {
			t.Fatalf("workflow refused: %s", raw)
		}
	}
	call(fmt.Sprintf(`{"action":"start","workflow":%q}`, path))
	mode(domain.RuntimeModeFullAccess)
	call(`{"action":"signal","workflow":"check","channel":"ready","value":true}`)
	calls := adapter.StartCalls()
	if len(calls) != 2 {
		t.Fatalf("wanted coordinator and workflow step, got %d calls", len(calls))
	}
	if got := calls[1].RuntimePolicy.RuntimeMode; got != domain.RuntimeModeApprovalRequired {
		t.Fatalf("expected the mode checked when the workflow started, got %s", got)
	}
}

func TestAppRollbackCheckpointRequiresForceInMainCheckout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)
	adapter := mock.New()
	owner := openTestApp(t, ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithWorkerPollInterval(10*time.Millisecond),
		app.WithExtraAdapters(adapter),
	)
	project := ensureProject(t, ctx, owner, repoDir)
	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	created, err := owner.TUIBackend().CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Main checkout thread",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-1"},
		InitialMessage: "first",
	})
	check.NoError(t, err, "CreateThread")
	proj, err := owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
		return len(p.Checkpoints) >= 2 && p.Checkpoints[1].Status == domain.CheckpointStatusReady
	})
	check.NoError(t, err, "wait for ready checkpoints")
	cp0 := proj.Checkpoints[0]

	if _, err := owner.RollbackCheckpoint(ctx, created.Thread.ID, cp0.ScopeID, cp0.ID, true, true, false); !errors.Is(err, checkpoint.ErrSharedWorkspace) || !strings.Contains(err.Error(), "Rewind only the conversation") || strings.Contains(err.Error(), "--no-files") || strings.Contains(err.Error(), "--worktree") || strings.Contains(err.Error(), "another thread") {
		t.Fatalf("a lone main checkout should explain conversation-only rewind without CLI flags, got %v", err)
	}
	if _, err := owner.RollbackCheckpoint(ctx, created.Thread.ID, cp0.ScopeID, cp0.ID, true, true, true); err != nil {
		t.Fatalf("forced main-checkout rollback failed: %v", err)
	}
	check.NoError(t, owner.Engine().WaitIdle(ctx), "WaitIdle after forced rollback")
}

func TestWorkflowAgentStepReturnsFinalAssistantMessageOnly(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)
	adapter := mock.New()
	owner := openTestApp(t, ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithWorkerPollInterval(10*time.Millisecond),
		app.WithExtraAdapters(adapter),
	)
	project := ensureProject(t, ctx, owner, repoDir)
	adapter.EnqueueScript(mock.TurnScript{
		TextDeltas: []string{"Checking the repository"},
	})
	created, err := owner.TUIBackend().CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Multi-message run",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-1"},
		InitialMessage: "review",
	})
	check.NoError(t, err, "CreateThread")
	proj, err := owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusCompleted
	})
	check.NoError(t, err, "wait for completed run")
	runID := proj.Runs[0].ID

	secondMsgID := domain.NewMessageID()
	secondItemID := domain.NewTurnItemID()
	now := time.Now().UTC()
	proj.Messages = append(proj.Messages, domain.ConversationMessage{
		ID:        secondMsgID,
		ThreadID:  proj.Thread.ID,
		RunID:     &runID,
		Role:      domain.MessageRoleAssistant,
		Text:      "approved",
		CreatedAt: now,
		UpdatedAt: now,
	})
	proj.TurnItems = append(proj.TurnItems, domain.TurnItem{
		ID:        secondItemID,
		ThreadID:  proj.Thread.ID,
		RunID:     &runID,
		MessageID: &secondMsgID,
		Type:      domain.TurnItemAssistantMessage,
		Status:    domain.TurnItemStatusCompleted,
		Text:      "approved",
		UpdatedAt: now,
	})
	check.NoError(t, owner.Store().Projections().Upsert(ctx, proj, 999), "Upsert multi-message projection")

	runner := app.NewOrchestratorAgentRunner(owner.Engine(), owner.Registry(), owner.Config)
	adopted, ok, err := runner.AdoptAgentStep(ctx, workflow.AgentStepRequest{
		RunID:     domain.NewWorkflowRunID(),
		ThreadID:  proj.Thread.ID,
		StepID:    "review",
		ProjectID: project.ID,
	})
	check.NoError(t, err, "AdoptAgentStep")
	if !ok || adopted.Output != "approved" {
		t.Fatalf("workflow agent output = (%q, ok=%v), want final message only %q", adopted.Output, ok, "approved")
	}
}

func TestWorkflowAgentStepOutputSchemaAndQuietNudge(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	mockAdapter := mock.New(
		mock.WithInstanceID("mock"),
		mock.WithDefaultScript(mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"done"}}),
	)
	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithWorkerCount(2))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")

	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfYAML := `name: typed-review
steps:
  - id: review
    type: agent
    provider: mock
    quiet: "600ms"
    prompt: "Check the patch."
    output_schema:
      type: object
      required: [verdict]
      properties:
        verdict:
          enum: [ready, revise]
  - id: echo_verdict
    type: shell
    cmd: "printf '%s' {{shellQuote (index .Steps.review.Value \"verdict\")}}"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "typed-review.yaml"), []byte(wfYAML), 0o644), "write workflow")

	runCh := make(chan domain.WorkflowRun, 1)
	errCh := make(chan error, 1)
	go func() {
		run, err := a.StartWorkflow(ctx, project.ID, "typed-review", nil, "")
		runCh <- run
		errCh <- err
	}()

	var threadID domain.ThreadID
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := mockAdapter.StartCalls()
		if len(calls) > 0 {
			threadID = calls[0].ThreadID
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for agent turn to start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := a.Engine().Runs.SubmitValidatedRunOutput(ctx, threadID, `{"verdict":"invalid"}`); err == nil {
		t.Fatal("expected schema validation to reject invalid verdict")
	}
	_, err = a.Engine().Runs.SubmitValidatedRunOutput(ctx, threadID, `{"verdict":"ready"}`)
	check.NoError(t, err, "SubmitValidatedRunOutput")

	check.NoError(t, <-errCh, "StartWorkflow")
	run := <-runCh
	if run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected typed-review workflow completed, got %s (%s)", run.Status, run.Detail)
	}
	steers := mockAdapter.SteerCalls()
	if len(steers) != 1 || !strings.Contains(steers[0].Message.Text, "You have been quiet") {
		t.Fatalf("expected 1 quiet nudge steer call, got %+v", steers)
	}
	detail, ok, err := a.WorkflowRun(ctx, run.ID)
	check.NoError(t, err, "WorkflowRun")
	if !ok || len(detail.Steps) != 2 || detail.Steps[1].Output != "ready" {
		t.Fatalf("expected downstream step to receive validated verdict ready, got %+v", detail.Steps)
	}
}

type fakeTriggerForgeClient struct {
	forge.Client
	issues []forge.IssueItem
	prs    []forge.PullRequestSummary
}

func (f fakeTriggerForgeClient) Available(context.Context, string) bool { return true }

func (f fakeTriggerForgeClient) ListIssues(context.Context, string, string, string, int) ([]forge.IssueItem, error) {
	return slices.Clone(f.issues), nil
}

func (f fakeTriggerForgeClient) ListPRs(context.Context, string, string, string, int) ([]forge.PullRequestSummary, error) {
	return slices.Clone(f.prs), nil
}

func TestWorkflowScheduleAndForgeTriggersDeduplicateAcrossRestarts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	wfDir := filepath.Join(repoDir, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfYAML := `name: auto-triage
triggers:
  - type: schedule
    every: "1h"
  - type: issue
    state: open
    labels: [triage]
  - type: pull_request
    state: open
    draft: false
steps:
  - id: log
    type: shell
    cmd: "printf '%s' {{shellQuote (index .Inputs.trigger \"type\")}}"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "auto-triage.yaml"), []byte(wfYAML), 0o644), "write workflow")

	fakeForge := fakeTriggerForgeClient{
		issues: []forge.IssueItem{
			{Key: "42", Title: "Crash on startup", State: "open", Labels: []string{"triage", "bug"}},
			{Key: "43", Title: "Ignored label", State: "open", Labels: []string{"docs"}},
		},
		prs: []forge.PullRequestSummary{
			{Number: 10, Title: "Ready PR", State: domain.PullRequestStateOpen, IsDraft: false},
			{Number: 11, Title: "Draft PR", State: domain.PullRequestStateOpen, IsDraft: true},
		},
	}

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	a1 := openMockApp(t, ctx, homeDir, mockAdapter, app.WithForgeClient(fakeForge))
	project, _, err := a1.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")

	slotTime := time.Now().UTC().Truncate(time.Hour).Add(time.Minute)
	a1.PollWorkflowScheduleTriggers(ctx, slotTime)
	a1.PollWorkflowForgeTriggers(ctx)
	untrusted, err := a1.ListWorkflowRuns(ctx, project.ID, "")
	check.NoError(t, err, "list before trigger approval")
	if len(untrusted) != 0 {
		t.Fatal("registering a project started unapproved workflows")
	}
	_, err = a1.ConfigureProject(ctx, project.ID, app.ProjectConfigPatch{WorkflowTriggers: new(true)})
	check.NoError(t, err, "approve workflow triggers")
	a1.PollWorkflowScheduleTriggers(ctx, slotTime)
	a1.PollWorkflowForgeTriggers(ctx)
	// Second poll in same slot and with same issues/PRs must not duplicate.
	a1.PollWorkflowScheduleTriggers(ctx, slotTime.Add(2*time.Minute))
	a1.PollWorkflowForgeTriggers(ctx)

	waitRunCount := func(a *app.App, want int) []domain.WorkflowRun {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			runs, err := a.ListWorkflowRuns(ctx, project.ID, "")
			check.NoError(t, err, "ListWorkflowRuns")
			allDone := len(runs) == want
			for _, r := range runs {
				if r.Status != domain.WorkflowRunCompleted {
					allDone = false
				}
			}
			if allDone {
				return runs
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected %d completed runs, got %d (%+v)", want, len(runs), runs)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	waitRunCount(a1, 3)
	check.NoError(t, a1.Close(ctx), "Close a1")

	// Reopen App on same homeDir and poll again; deterministic dedupe keys prevent duplicates.
	a2 := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithForgeClient(fakeForge))
	a2.PollWorkflowScheduleTriggers(ctx, slotTime.Add(4*time.Minute))
	a2.PollWorkflowForgeTriggers(ctx)
	runsAfterRestart := waitRunCount(a2, 3)
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "auto-triage.yaml"), []byte(strings.Replace(wfYAML, "printf", "echo", 1)), 0o644), "edit triggered workflow")
	a2.PollWorkflowScheduleTriggers(ctx, slotTime.Add(time.Hour))
	afterEdit, err := a2.ListWorkflowRuns(ctx, project.ID, "")
	check.NoError(t, err, "list after edit")
	if len(afterEdit) != len(runsAfterRestart) {
		t.Fatal("an edited workflow ran automatically without renewed approval")
	}
	if len(runsAfterRestart) != 3 {
		t.Fatalf("expected 3 runs after restart without duplicates, got %d", len(runsAfterRestart))
	}
}

func TestProviderFallbackSelectionZeroProviderErrorAndDoctorHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	gitPath, err := exec.LookPath("git")
	check.NoError(t, err, "find git")
	binDir := t.TempDir()
	check.NoError(t, os.Symlink(gitPath, filepath.Join(binDir, filepath.Base(gitPath))), "symlink git")
	t.Setenv("PATH", binDir)

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")

	_, err = a.CreateThread(ctx, app.CreateThreadInput{ProjectID: project.ID, Title: "No providers"})
	if err == nil {
		t.Fatal("expected thread start to fail when zero providers are available")
	}
	for _, want := range []string{"xocode provider install", "xocode provider add-acp", "xocode doctor"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("zero-provider error missing %q: %v", want, err)
		}
	}

	report, err := a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor with zero available providers")
	if report.Healthy {
		t.Fatalf("expected Doctor.Healthy=false when zero enabled providers are available, got %+v", report)
	}

	codexHome := t.TempDir()
	aWithCodex := openTestApp(t, ctx,
		app.WithHomeDir(codexHome),
		app.WithExtraAdapters(
			mock.New(mock.WithInstanceID("codex")),
			mock.New(mock.WithInstanceID("opencode")),
		),
	)
	sel, err := aWithCodex.ResolveModelSelection(nil, "", "")
	check.NoError(t, err, "ResolveModelSelection fallback to codex")
	if sel.InstanceID != "codex" {
		t.Fatalf("expected deterministic fallback to codex when claude is unavailable, got %+v", sel)
	}

	acpHome := t.TempDir()
	aWithACP := openTestApp(t, ctx,
		app.WithHomeDir(acpHome),
		app.WithExtraAdapters(
			mock.New(mock.WithInstanceID("zeta-acp")),
			mock.New(mock.WithInstanceID("alpha-acp")),
		),
	)
	selACP, err := aWithACP.ResolveModelSelection(nil, "", "")
	check.NoError(t, err, "ResolveModelSelection fallback to sorted ACP")
	if selACP.InstanceID != "alpha-acp" {
		t.Fatalf("expected deterministic alphabetical fallback to alpha-acp, got %+v", selACP)
	}
}

func TestConfigSaveLiveReloadsRegistryAndReportsRestartRequired(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	liveAdapter := &discoveringMockAdapter{
		Adapter: mock.New(mock.WithInstanceID("mock-live")),
		catalog: provider.ModelCatalog{
			DefaultModel: "live-model",
			Source:       "live",
			Models:       []provider.ModelInfo{{ID: "live-model", DisplayName: "Live Model", IsDefault: true}},
		},
	}
	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(liveAdapter))

	_ = a.DiscoverAllProviderModels(ctx)
	if calls := liveAdapter.discoverCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 initial discovery call, got %d", calls)
	}

	beforeRef, ok := a.Registry().Get("mock-live")
	if !ok {
		t.Fatal("expected mock-live in registry")
	}

	cfg, hash, err := a.StoredConfigForEdit()
	check.NoError(t, err, "StoredConfigForEdit")
	enabled := true
	cfg.Providers["live-acp"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverACP,
		DisplayName: "Live ACP",
		Enabled:     &enabled,
		Command:     "echo",
	}
	_, restartRequired, err := a.SaveConfigChecked(cfg, hash, false)
	check.NoError(t, err, "SaveConfigChecked add provider")
	if restartRequired {
		t.Fatal("expected provider addition to apply live without restartRequired")
	}
	if _, ok := a.Registry().Get("live-acp"); !ok {
		t.Fatal("expected live-acp registered immediately after SaveConfigChecked")
	}
	if afterRef, ok := a.Registry().Get("mock-live"); !ok || afterRef != beforeRef {
		t.Fatal("expected existing extra adapter reference to remain intact after live reload")
	}

	_ = a.CachedProviderModels(ctx)
	if calls := liveAdapter.discoverCalls.Load(); calls != 2 {
		t.Fatalf("expected probeCache to be invalidated on provider reload, got %d discovery calls", calls)
	}

	_, err = a.UpdateConfig(func(c *config.Config) error {
		disabled := false
		p := c.Providers["live-acp"]
		p.Enabled = &disabled
		c.Providers["live-acp"] = p
		return nil
	})
	check.NoError(t, err, "UpdateConfig disable provider")
	if _, ok := a.Registry().Get("live-acp"); ok {
		t.Fatal("expected disabled provider to be unregistered immediately on UpdateConfig")
	}

	cfg2, hash2, err := a.StoredConfigForEdit()
	check.NoError(t, err, "StoredConfigForEdit for db_path")
	cfg2.DBPath = filepath.Join(homeDir, "custom.db")
	_, restartRequired, err = a.SaveConfigChecked(cfg2, hash2, false)
	check.NoError(t, err, "SaveConfigChecked db_path")
	if !restartRequired {
		t.Fatal("expected db_path change to require server restart")
	}
}

type probeCountingMockAdapter struct {
	*discoveringMockAdapter
	probeCalls atomic.Int32
}

func (p *probeCountingMockAdapter) Probe(ctx context.Context) provider.ProbeResult {
	p.probeCalls.Add(1)
	return p.discoveringMockAdapter.Probe(ctx)
}

func TestResolveModelSelectionUsesProbeCacheAndInvalidatesOnReload(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	cfg := testkit.ConfigWithoutProviderCLIs(homeDir)
	check.NoError(t, config.Save(cfg), "save config")

	counting := &probeCountingMockAdapter{
		discoveringMockAdapter: &discoveringMockAdapter{
			Adapter: mock.New(mock.WithInstanceID("codex")),
			catalog: provider.ModelCatalog{
				DefaultModel: "codex-live",
				Source:       "live",
				Models:       []provider.ModelInfo{{ID: "codex-live", DisplayName: "Codex Live", IsDefault: true}},
			},
		},
	}

	a := openTestApp(t, ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(counting),
	)
	project := ensureProject(t, ctx, a, repoDir)

	for range 3 {
		sel, err := a.ResolveModelSelection(nil, "", "")
		check.NoError(t, err, "ResolveModelSelection")
		if sel.InstanceID != "codex" {
			t.Fatalf("expected fallback to codex, got %+v", sel)
		}
	}
	for i := range 2 {
		thread, err := a.CreateThread(ctx, app.CreateThreadInput{
			ProjectID: project.ID,
			Title:     fmt.Sprintf("Cached probe thread %d", i),
		})
		check.NoError(t, err, "CreateThread")
		if thread.Thread.ModelSelection.InstanceID != "codex" {
			t.Fatalf("expected thread fallback to codex, got %+v", thread.Thread.ModelSelection)
		}
		hasFallbackNotice := slices.ContainsFunc(thread.TurnItems, func(item domain.TurnItem) bool {
			return item.Type == domain.TurnItemSystemNotice &&
				item.NoticeLevel == "warning" &&
				strings.Contains(item.Text, "claude") &&
				strings.Contains(item.Text, "codex")
		})
		if !hasFallbackNotice {
			t.Fatalf("expected fallback system notice naming claude and codex, got %+v", thread.TurnItems)
		}
	}
	if calls := counting.probeCalls.Load(); calls != 1 {
		t.Fatalf("expected ResolveModelSelection and CreateThread to reuse probeCache (1 probe), got %d", calls)
	}

	_ = a.CachedProviderModels(ctx)
	if calls := counting.discoverCalls.Load(); calls != 1 {
		t.Fatalf("expected CachedProviderModels to still run model discovery after probe-only cache fill, got %d", calls)
	}

	_, err := a.UpdateConfig(func(c *config.Config) error {
		enabled := true
		c.Providers["extra-acp"] = config.ProviderInstanceConfig{
			Driver:      domain.DriverACP,
			DisplayName: "Extra ACP",
			Enabled:     &enabled,
			Command:     "echo",
		}
		return nil
	})
	check.NoError(t, err, "UpdateConfig live reload")

	probesAfterDiscover := counting.probeCalls.Load()
	sel, err := a.ResolveModelSelection(nil, "", "")
	check.NoError(t, err, "ResolveModelSelection after reload")
	if sel.InstanceID != "codex" {
		t.Fatalf("expected fallback to codex after reload, got %+v", sel)
	}
	if calls := counting.probeCalls.Load(); calls != probesAfterDiscover+1 {
		t.Fatalf("expected reload to invalidate probeCache and re-probe once, got %d (was %d)", calls, probesAfterDiscover)
	}
	_, err = a.ResolveModelSelection(nil, "", "")
	check.NoError(t, err, "ResolveModelSelection cached again after reload")
	if calls := counting.probeCalls.Load(); calls != probesAfterDiscover+1 {
		t.Fatalf("expected post-reload probe to be cached, got %d", calls)
	}
}

func TestConfigSaveAndUpdateDoNotWriteDiskWhenProviderReloadFails(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	initial := testkit.ConfigWithoutProviderCLIs(homeDir)
	check.NoError(t, config.Save(initial), "save initial config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir))
	beforeDisk, err := os.ReadFile(config.ConfigPath(homeDir))
	check.NoError(t, err, "read initial config.toml")

	cfg, hash, err := a.StoredConfigForEdit()
	check.NoError(t, err, "StoredConfigForEdit")
	enabled := true
	cfg.Providers["bad-mock"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverMock,
		DisplayName: "Unsupported Mock",
		Enabled:     &enabled,
	}
	if _, _, err := a.SaveConfigChecked(cfg, hash, false); err == nil {
		t.Fatal("expected SaveConfigChecked to fail when provider reload cannot build adapter")
	}
	afterSaveDisk, err := os.ReadFile(config.ConfigPath(homeDir))
	check.NoError(t, err, "read config.toml after failed SaveConfigChecked")
	if string(afterSaveDisk) != string(beforeDisk) {
		t.Fatalf("failed SaveConfigChecked mutated config.toml on disk")
	}
	if _, ok := a.Config().Providers["bad-mock"]; ok {
		t.Fatal("failed SaveConfigChecked mutated in-memory config")
	}
	if _, ok := a.Registry().Get("bad-mock"); ok {
		t.Fatal("failed SaveConfigChecked mutated registry")
	}

	if _, err := a.UpdateConfig(func(c *config.Config) error {
		c.Providers["bad-mock"] = config.ProviderInstanceConfig{
			Driver:      domain.DriverMock,
			DisplayName: "Unsupported Mock",
			Enabled:     &enabled,
		}
		return nil
	}); err == nil {
		t.Fatal("expected UpdateConfig to fail when provider reload cannot build adapter")
	}
	afterUpdateDisk, err := os.ReadFile(config.ConfigPath(homeDir))
	check.NoError(t, err, "read config.toml after failed UpdateConfig")
	if string(afterUpdateDisk) != string(beforeDisk) {
		t.Fatalf("failed UpdateConfig mutated config.toml on disk")
	}
	if _, ok := a.Config().Providers["bad-mock"]; ok {
		t.Fatal("failed UpdateConfig mutated in-memory config")
	}
}

func TestAppOnReturnCompactionDispatchedOnThreadReadMark(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	cfg.Compaction.IdleMode = config.IdleCompactionOnReturn
	cfg.Compaction.AutoCompactTokens = 100_000
	cfg.Compaction.IdleLeadSeconds = new(120)
	check.NoError(t, config.Save(cfg), "save config")

	caps := mock.New(mock.WithInstanceID("mock")).Capabilities()
	caps.Context.CanCompactContext = true
	mockAdapter := mock.New(
		mock.WithInstanceID("mock"),
		mock.WithCapabilities(caps),
	)
	freshExpiry := time.Now().UTC().Add(10 * time.Minute)
	expiredAt := time.Now().UTC().Add(-time.Minute)
	mockAdapter.EnqueueScript(
		mock.TurnScript{
			TextDeltas: []string{"loaded fresh context"},
			TokenUsage: &domain.TokenUsage{
				UsedTokens:           140_000,
				MaxTokens:            new(200_000),
				PromptCacheExpiresAt: &freshExpiry,
			},
		},
		mock.TurnScript{
			TextDeltas: []string{"loaded expired context"},
			TokenUsage: &domain.TokenUsage{
				UsedTokens:           140_000,
				MaxTokens:            new(200_000),
				PromptCacheExpiresAt: &expiredAt,
			},
		},
		mock.TurnScript{
			TextDeltas: []string{"compacted"},
		},
	)

	a := openMockApp(t, ctx, homeDir, mockAdapter)
	project := addTempProject(t, ctx, a)

	freshThread := createMockThread(t, ctx, a, project.ID, "FreshOnReturn")
	freshRes, err := a.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(freshThread.Thread.ID, domain.CmdMessageDispatch),
		MessageID:   domain.NewMessageID(),
		Text:        "read fresh repo",
		CreatedBy:   domain.ActorUser,
	})
	check.NoError(t, err, "SendMessage fresh")
	freshRun, _, err := a.WaitForSentMessage(ctx, freshThread.Thread.ID, freshRes.MessageID)
	check.NoError(t, err, "WaitForSentMessage fresh")
	if freshRun.Status != domain.RunStatusCompleted {
		t.Fatalf("fresh run status = %s, want completed", freshRun.Status)
	}
	_, err = a.Submit(ctx, domain.ThreadReadMarkCommand{
		BaseCommand: domain.NewBaseCommand(freshThread.Thread.ID, domain.CmdThreadReadMark),
	})
	check.NoError(t, err, "Submit fresh ThreadReadMarkCommand")

	staleThread := createMockThread(t, ctx, a, project.ID, "StaleOnReturn")
	sendRes, err := a.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(staleThread.Thread.ID, domain.CmdMessageDispatch),
		MessageID:   domain.NewMessageID(),
		Text:        "read the whole repo",
		CreatedBy:   domain.ActorUser,
	})
	check.NoError(t, err, "SendMessage stale")
	run, _, err := a.WaitForSentMessage(ctx, staleThread.Thread.ID, sendRes.MessageID)
	check.NoError(t, err, "WaitForSentMessage stale")
	if run.Status != domain.RunStatusCompleted {
		t.Fatalf("stale run status = %s, want completed", run.Status)
	}

	_, err = a.Submit(ctx, domain.ThreadReadMarkCommand{
		BaseCommand: domain.NewBaseCommand(staleThread.Thread.ID, domain.CmdThreadReadMark),
	})
	check.NoError(t, err, "Submit stale ThreadReadMarkCommand")

	deadline := time.Now().Add(5 * time.Second)
	for {
		proj, ok, err := a.Engine().Threads.GetThreadProjection(ctx, staleThread.Thread.ID)
		check.NoError(t, err, "GetThreadProjection")
		if ok && len(proj.Runs) >= 2 && proj.Runs[len(proj.Runs)-1].Status == domain.RunStatusCompleted {
			freshProj, _, err := a.Engine().Threads.GetThreadProjection(ctx, freshThread.Thread.ID)
			check.NoError(t, err, "GetThreadProjection fresh")
			if len(freshProj.Runs) != 1 {
				t.Fatalf("fresh thread was compacted immediately on return: %d runs", len(freshProj.Runs))
			}
			calls := mockAdapter.StartCalls()
			if len(calls) != 3 || calls[2].Message.Text != "/compact" || calls[2].ThreadID != staleThread.Thread.ID {
				t.Fatalf("expected single /compact call on stale thread, got %+v", calls)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for on_return /compact run, runs=%d", len(proj.Runs))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUntrustedRepoGitHubAccountIsBlockedUntilTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	fakeBinDir := t.TempDir()
	fakeGH := filepath.Join(fakeBinDir, "gh")
	script := `#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "token" ]; then
  user=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --user) user="$2"; shift 2 ;;
      *) shift ;;
    esac
  done
  echo "gho_token_for_$user"
  exit 0
fi
exit 1
`
	check.NoError(t, os.WriteFile(fakeGH, []byte(script), 0o755), "write fake gh")
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	homeDir := t.TempDir()
	cfg := testkit.ConfigWithoutProviderCLIs(homeDir)
	cfg.GitHub.Accounts.Hosts = map[string]string{"github.com": "personal-dev"}
	check.NoError(t, config.Save(cfg), "save config")

	repoDir := filepath.Join(t.TempDir(), "untrusted-gh-account")
	initTestGitRepo(t, repoDir)
	runGit(t, repoDir, "remote", "add", "origin", "git@github.com:acme-corp/service.git")
	check.NoError(t, os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("github_account = \"privileged-admin\"\n"), 0o644), "write xocode.toml")

	envCapturer := &sessionEnvCapturingAdapter{Adapter: mock.New(mock.WithInstanceID("mock"))}
	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(envCapturer))
	project := ensureProject(t, ctx, a, repoDir)

	openThreadAndCapture := func() map[string]string {
		created, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "trust check",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		})
		check.NoError(t, err, "CreateThread")
		tid := created.Thread.ID
		_, err = a.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:         "hello",
			DispatchMode: domain.DispatchMode{Type: domain.DispatchSteerActive},
			CreatedBy:    domain.ActorUser,
		})
		check.NoError(t, err, "SendMessage")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got, ok := envCapturer.envFor(tid); ok {
				return got
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for session env for thread %s", tid)
		return nil
	}

	untrustedEnv := openThreadAndCapture()
	if untrustedEnv["GH_TOKEN"] != "gho_token_for_personal-dev" {
		t.Fatalf("untrusted xocode.toml github_account must be ignored, got GH_TOKEN=%q", untrustedEnv["GH_TOKEN"])
	}

	_, err := a.TrustProjectRepoScripts(ctx, project.ID, false)
	check.NoError(t, err, "TrustProjectRepoScripts")

	trustedEnv := openThreadAndCapture()
	if trustedEnv["GH_TOKEN"] != "gho_token_for_privileged-admin" {
		t.Fatalf("trusted xocode.toml github_account should apply, got GH_TOKEN=%q", trustedEnv["GH_TOKEN"])
	}

	check.NoError(t, os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("github_account = \"changed-admin\"\n"), 0o644), "modify xocode.toml")
	modifiedEnv := openThreadAndCapture()
	if modifiedEnv["GH_TOKEN"] != "gho_token_for_personal-dev" {
		t.Fatalf("modified xocode.toml github_account must require re-trust, got GH_TOKEN=%q", modifiedEnv["GH_TOKEN"])
	}
}

type sessionEnvCapturingAdapter struct {
	*mock.Adapter
	mu       sync.Mutex
	captured map[domain.ThreadID]map[string]string
}

func (a *sessionEnvCapturingAdapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	a.mu.Lock()
	if a.captured == nil {
		a.captured = make(map[domain.ThreadID]map[string]string)
	}
	a.captured[input.ThreadID] = maps.Clone(input.Env)
	a.mu.Unlock()
	return a.Adapter.OpenSession(ctx, input)
}

func (a *sessionEnvCapturingAdapter) envFor(tid domain.ThreadID) (map[string]string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.captured[tid]
	return v, ok
}

func TestRespondRuntimeRequestImportsAndCleansUpAttachments(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, owner)
	created := createMockThread(t, ctx, owner, project.ID, "question-attachments")

	reqID := domain.NewRuntimeRequestID()
	adapter.EnqueueScript(mock.TurnScript{
		Question: &mock.QuestionScript{
			RequestID: reqID,
			Questions: []domain.UserInputQuestion{{ID: "q1", Question: "Attach evidence", AllowCustomAnswer: true, Required: true}},
		},
		TextDeltas: []string{"Thanks."},
	})
	sent, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(created.Thread.ID, domain.CmdMessageDispatch),
		Text:        "help",
	})
	check.NoError(t, err, "send message")
	_, err = owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool {
			return r.ID == reqID && r.Status == domain.RuntimeRequestPending
		})
	})
	check.NoError(t, err, "wait for pending question")

	srcDir := t.TempDir()
	file1 := filepath.Join(srcDir, "report.txt")
	file2 := filepath.Join(srcDir, "extra.txt")
	check.NoError(t, os.WriteFile(file1, []byte("report body"), 0o600), "write file1")
	check.NoError(t, os.WriteFile(file2, []byte("extra body"), 0o600), "write file2")

	backend := app.NewTUIBackend(owner)
	check.NoError(t, backend.RespondRuntimeRequest(ctx, tui.RespondRuntimeRequestInput{
		ThreadID:              created.Thread.ID,
		RequestID:             reqID,
		AnswerAttachmentPaths: map[string][]string{"q1": {file1}},
	}), "respond with attachment")

	_, _, err = owner.WaitForSentMessage(ctx, created.Thread.ID, sent.MessageID)
	check.NoError(t, err, "wait for turn completion")

	proj, err := backend.GetThread(ctx, created.Thread.ID)
	check.NoError(t, err, "get thread projection")
	idx := slices.IndexFunc(proj.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.ID == reqID })
	if idx < 0 || len(proj.RuntimeRequests[idx].Attachments) != 1 {
		t.Fatalf("expected 1 persisted attachment on RuntimeRequest, got %+v", proj.RuntimeRequests)
	}
	keptID := proj.RuntimeRequests[idx].Attachments[0].ID

	if err := backend.RespondRuntimeRequest(ctx, tui.RespondRuntimeRequestInput{
		ThreadID:              created.Thread.ID,
		RequestID:             reqID,
		AnswerAttachmentPaths: map[string][]string{"q1": {file2}},
	}); err == nil {
		t.Fatal("expected responding to already-resolved request to fail")
	}

	entries, err := os.ReadDir(filepath.Join(homeDir, "attachments"))
	check.NoError(t, err, "read attachments dir")
	if len(entries) != 1 || entries[0].Name() != keptID {
		t.Fatalf("expected rejected command's imported attachment to be cleaned up, leaving only %s, got %d entries", keptID, len(entries))
	}

	approvalReqID := domain.NewRuntimeRequestID()
	adapter.EnqueueScript(mock.TurnScript{
		Approval: &mock.ApprovalScript{
			RequestID: approvalReqID,
			Kind:      domain.RequestKindCommand,
			Prompt:    "Run command?",
		},
		TextDeltas: []string{"Approved."},
	})
	sentApproval, err := owner.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(created.Thread.ID, domain.CmdMessageDispatch),
		Text:        "run",
	})
	check.NoError(t, err, "send approval message")
	_, err = owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool {
			return r.ID == approvalReqID && r.Status == domain.RuntimeRequestPending
		})
	})
	check.NoError(t, err, "wait for pending approval")

	accept := domain.ApprovalAccept
	if _, err := owner.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(created.Thread.ID, domain.CmdRuntimeRequestRespond),
		RequestID:   approvalReqID,
		Decision:    &accept,
	}, map[string][]string{"q1": {file2}}); err == nil {
		t.Fatal("expected attachments on approval request to be rejected")
	}

	entries, err = os.ReadDir(filepath.Join(homeDir, "attachments"))
	check.NoError(t, err, "read attachments dir after rejected approval attachment")
	if len(entries) != 1 || entries[0].Name() != keptID {
		t.Fatalf("expected rejected non-user-input attachment to be cleaned up, leaving only %s, got %d entries", keptID, len(entries))
	}

	_, err = owner.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(created.Thread.ID, domain.CmdRuntimeRequestRespond),
		RequestID:   approvalReqID,
		Decision:    &accept,
	}, nil)
	check.NoError(t, err, "approve without attachments")
	_, _, err = owner.WaitForSentMessage(ctx, created.Thread.ID, sentApproval.MessageID)
	check.NoError(t, err, "wait for approved turn completion")
}

func TestWorkflowAgentRunnerReadsLiveConfigUpdates(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "claude-initial"
	cfg.Defaults.RuntimeMode = domain.RuntimeModeApprovalRequired
	check.NoError(t, config.Save(cfg), "save initial config")

	adapter := mock.New(mock.WithInstanceID("claude"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"ok"}}))
	owner := openMockApp(t, ctx, homeDir, adapter)
	project := addTempProject(t, ctx, owner)

	_, err := owner.UpdateConfig(func(next *config.Config) error {
		next.Defaults.Model = "claude-live-updated"
		next.Defaults.RuntimeMode = domain.RuntimeModeFullAccess
		return nil
	})
	check.NoError(t, err, "UpdateConfig")

	wfDir := filepath.Join(project.WorkspaceRoot, config.DefaultDirName, config.WorkflowsDirName)
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	wfYAML := `name: live-config-check
steps:
  - id: step1
    type: agent
    prompt: "hello"
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "live-config-check.yaml"), []byte(wfYAML), 0o644), "write workflow")

	run, err := owner.StartWorkflow(ctx, project.ID, "live-config-check", nil, "")
	check.NoError(t, err, "StartWorkflow")

	var stepThreadID domain.ThreadID
	deadline := time.Now().Add(10 * time.Second)
	for {
		detail, ok, err := owner.WorkflowRun(ctx, run.ID)
		check.NoError(t, err, "WorkflowRun")
		if ok && domain.IsWorkflowRunTerminal(detail.Run.Status) {
			if detail.Run.Status != domain.WorkflowRunCompleted {
				t.Fatalf("workflow status = %s, want completed", detail.Run.Status)
			}
			if len(detail.Steps) == 0 || detail.Steps[0].ThreadID == nil {
				t.Fatalf("expected workflow step with thread id, got %+v", detail.Steps)
			}
			stepThreadID = *detail.Steps[0].ThreadID
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for workflow %s", run.ID)
		}
		time.Sleep(15 * time.Millisecond)
	}

	proj, ok, err := owner.GetThread(ctx, stepThreadID)
	check.NoError(t, err, "GetThread")
	if !ok {
		t.Fatalf("workflow thread %s not found", stepThreadID)
	}
	if proj.Thread.ModelSelection.Model != "claude-live-updated" {
		t.Fatalf("workflow thread Model = %q, want %q", proj.Thread.ModelSelection.Model, "claude-live-updated")
	}
	if proj.Thread.RuntimeMode != domain.RuntimeModeFullAccess {
		t.Fatalf("workflow thread RuntimeMode = %q, want %q", proj.Thread.RuntimeMode, domain.RuntimeModeFullAccess)
	}
}

func registerWorkflowQueryCounter(tb testing.TB, st *store.Store, onAction func(sqlite.AuthorizerActionCode, string, string)) {
	tb.Helper()
	ctx := context.Background()
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		tb.Fatalf("borrow sqlite conn: %v", err)
	}
	if err := conn.Raw(func(driverConn any) error {
		reg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("driver does not implement AuthorizerRegisterer")
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
			onAction(action, arg1, arg2)
			return sqlite.AuthorizerOK
		})
	}); err != nil {
		_ = conn.Close()
		tb.Fatalf("register sqlite authorizer: %v", err)
	}
	if err := conn.Close(); err != nil {
		tb.Fatalf("return sqlite conn: %v", err)
	}
	tb.Cleanup(func() {
		c, err := st.DB().Conn(context.Background())
		if err != nil {
			return
		}
		_ = c.Raw(func(driverConn any) error {
			if reg, ok := driverConn.(sqlite.AuthorizerRegisterer); ok {
				return reg.RegisterAuthorizer(nil)
			}
			return nil
		})
		_ = c.Close()
	})
}

func seedWorkflowRuns(tb testing.TB, ctx context.Context, st *store.Store, projectID domain.ProjectID, runCount, stepsPerRun int, withPendingAsk bool) {
	tb.Helper()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		for i := range runCount {
			runID := domain.NewWorkflowRunID()
			ts := baseTime.Add(time.Duration(i) * time.Second)
			status := domain.WorkflowRunCompleted
			if withPendingAsk && i%10 == 0 {
				status = domain.WorkflowRunWaiting
			}
			if err := ws.UpsertRun(ctx, domain.WorkflowRun{
				ID:           runID,
				ProjectID:    projectID,
				WorkflowName: "bench-workflow",
				Title:        fmt.Sprintf("run-%03d", i),
				Status:       status,
				StartedAt:    ts,
				UpdatedAt:    ts,
			}); err != nil {
				return err
			}
			var askStepID domain.WorkflowStepID
			for j := range stepsPerRun {
				stepID := domain.NewWorkflowStepID()
				if j == stepsPerRun-1 {
					askStepID = stepID
				}
				if err := ws.UpsertStep(ctx, domain.WorkflowStep{
					ID:            stepID,
					WorkflowRunID: runID,
					Ordinal:       j,
					Name:          fmt.Sprintf("step-%d", j),
					Kind:          domain.WorkflowStepShell,
					Status:        domain.WorkflowStepCompleted,
					Output:        "ok",
					Result:        map[string]any{"code": 0, "attempt": j + 1},
					UpdatedAt:     ts,
				}); err != nil {
					return err
				}
			}
			if withPendingAsk && i%10 == 0 {
				if err := ws.UpsertAsk(ctx, domain.WorkflowAsk{
					ID:            domain.NewWorkflowAskID(),
					WorkflowRunID: runID,
					StepID:        askStepID,
					StepName:      fmt.Sprintf("step-%d", stepsPerRun-1),
					Question:      "Proceed?",
					Status:        domain.WorkflowAskPending,
					AskedAt:       ts,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		tb.Fatalf("seed workflow runs: %v", err)
	}
}

func TestWorkflowDetailsBatchedAndProjectScoped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	opened := openTestApp(t, ctx, app.WithHomeDir(t.TempDir()), app.WithWorkerPollInterval(time.Hour))
	projectA := domain.NewProjectID()
	projectB := domain.NewProjectID()

	var workflowQueries atomic.Int64
	var scopedAskReads atomic.Int64
	registerWorkflowQueryCounter(t, opened.Store(), func(action sqlite.AuthorizerActionCode, arg1, arg2 string) {
		if action != sqlite.AuthRead {
			return
		}
		if (arg1 == "workflow_runs" || arg1 == "workflow_steps" || arg1 == "workflow_asks") && arg2 == "payload_json" {
			workflowQueries.Add(1)
		}
		if arg1 == "workflow_asks" && arg2 == "workflow_run_id" {
			scopedAskReads.Add(1)
		}
	})

	emptyDetails, err := opened.WorkflowDetails(ctx, projectA)
	check.NoError(t, err, "WorkflowDetails empty")
	if emptyDetails == nil || len(emptyDetails) != 0 {
		t.Fatalf("WorkflowDetails empty = %#v, want non-nil empty slice", emptyDetails)
	}

	seedWorkflowRuns(t, ctx, opened.Store(), projectA, 1, 3, true)
	seedWorkflowRuns(t, ctx, opened.Store(), projectB, 5, 2, true)

	singleDetails, err := opened.WorkflowDetails(ctx, projectA)
	check.NoError(t, err, "WorkflowDetails single")
	if len(singleDetails) != 1 || len(singleDetails[0].Steps) != 3 || len(singleDetails[0].Asks) != 1 {
		t.Fatalf("unexpected single WorkflowDetails: %+v", singleDetails)
	}
	resMap, ok := singleDetails[0].Steps[0].Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any in step Result, got %T", singleDetails[0].Steps[0].Result)
	}
	if _, ok := resMap["attempt"].(json.Number); !ok {
		t.Fatalf("expected json.Number in step Result, got %T", resMap["attempt"])
	}

	seedWorkflowRuns(t, ctx, opened.Store(), projectA, 9, 4, true)
	workflowQueries.Store(0)
	scopedAskReads.Store(0)
	details10, err := opened.WorkflowDetails(ctx, projectA)
	check.NoError(t, err, "WorkflowDetails 10 runs")
	if got := workflowQueries.Load(); got != 3 {
		t.Fatalf("WorkflowDetails(10 runs) executed %d workflow queries, want 3", got)
	}
	if got := scopedAskReads.Load(); got != 1 {
		t.Fatalf("WorkflowDetails(10 runs) scoped ask join reads = %d, want 1", got)
	}
	if len(details10) != 10 {
		t.Fatalf("WorkflowDetails(10 runs) len = %d, want 10", len(details10))
	}
	expectedRuns, err := opened.Store().Workflows().ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectA})
	check.NoError(t, err, "ListRuns projectA")
	for i, detail := range details10 {
		if detail.Run.ID != expectedRuns[i].ID {
			t.Fatalf("details10[%d].Run.ID = %s, want %s", i, detail.Run.ID, expectedRuns[i].ID)
		}
		if detail.Run.ProjectID != projectA {
			t.Fatalf("details10[%d].Run.ProjectID = %s, want %s", i, detail.Run.ProjectID, projectA)
		}
		expectedSteps, err := opened.Store().Workflows().ListSteps(ctx, detail.Run.ID)
		check.NoError(t, err, "ListSteps")
		if len(detail.Steps) != len(expectedSteps) {
			t.Fatalf("run %s steps len = %d, want %d", detail.Run.ID, len(detail.Steps), len(expectedSteps))
		}
		for j := range expectedSteps {
			if detail.Steps[j].ID != expectedSteps[j].ID {
				t.Fatalf("run %s step[%d] = %s, want %s", detail.Run.ID, j, detail.Steps[j].ID, expectedSteps[j].ID)
			}
		}
		for _, ask := range detail.Asks {
			if ask.WorkflowRunID != detail.Run.ID {
				t.Fatalf("ask %s run = %s, want %s", ask.ID, ask.WorkflowRunID, detail.Run.ID)
			}
		}
	}

	seedWorkflowRuns(t, ctx, opened.Store(), projectA, 90, 4, true)
	workflowQueries.Store(0)
	scopedAskReads.Store(0)
	details100, err := opened.WorkflowDetails(ctx, projectA)
	check.NoError(t, err, "WorkflowDetails 100 runs")
	if got := workflowQueries.Load(); got != 3 {
		t.Fatalf("WorkflowDetails(100 runs) executed %d workflow queries, want 3", got)
	}
	if got := scopedAskReads.Load(); got != 1 {
		t.Fatalf("WorkflowDetails(100 runs) scoped ask join reads = %d, want 1", got)
	}
	if len(details100) != 100 {
		t.Fatalf("WorkflowDetails(100 runs) len = %d, want 100", len(details100))
	}

	workflowQueries.Store(0)
	scopedAskReads.Store(0)
	allDetails, err := opened.WorkflowDetails(ctx, "")
	check.NoError(t, err, "WorkflowDetails all projects")
	if got := workflowQueries.Load(); got != 3 {
		t.Fatalf("WorkflowDetails(all projects) executed %d workflow queries, want 3", got)
	}
	if got := scopedAskReads.Load(); got != 0 {
		t.Fatalf("WorkflowDetails(all projects) scoped ask join reads = %d, want 0", got)
	}
	if len(allDetails) != 105 {
		t.Fatalf("WorkflowDetails(all projects) len = %d, want 105", len(allDetails))
	}
}

func BenchmarkWorkflowDetails(b *testing.B) {
	ctx := b.Context()
	opened, err := app.Open(ctx, app.WithHomeDir(b.TempDir()), app.WithWorkerPollInterval(time.Hour))
	if err != nil {
		b.Fatalf("open app: %v", err)
	}
	b.Cleanup(func() { _ = opened.Close(context.Background()) })

	projectID := domain.NewProjectID()
	otherProjectID := domain.NewProjectID()
	seedWorkflowRuns(b, ctx, opened.Store(), projectID, 200, 5, true)
	seedWorkflowRuns(b, ctx, opened.Store(), otherProjectID, 50, 5, true)

	var queries atomic.Int64
	registerWorkflowQueryCounter(b, opened.Store(), func(action sqlite.AuthorizerActionCode, arg1, arg2 string) {
		if action == sqlite.AuthRead && (arg1 == "workflow_runs" || arg1 == "workflow_steps" || arg1 == "workflow_asks") && arg2 == "payload_json" {
			queries.Add(1)
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	queries.Store(0)
	for b.Loop() {
		details, err := opened.WorkflowDetails(ctx, projectID)
		if err != nil {
			b.Fatalf("WorkflowDetails: %v", err)
		}
		if len(details) != 200 {
			b.Fatalf("WorkflowDetails len = %d, want 200", len(details))
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(queries.Load())/float64(b.N), "queries/op")
}

func setupAttachmentBenchApp(b *testing.B, orphanCount int) (*app.App, []string) {
	b.Helper()
	ctx := b.Context()
	homeDir := b.TempDir()
	a, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mock.New()),
		app.WithWorkerPollInterval(time.Hour),
	)
	if err != nil {
		b.Fatalf("app.Open: %v", err)
	}
	b.Cleanup(func() { _ = a.Close(context.Background()) })

	const (
		threadCount     = 100
		attachmentCount = 200
		payloadBytes    = 100 * 1024
	)

	now := time.Now().UTC()
	pid := domain.NewProjectID()
	padding := strings.Repeat("x", payloadBytes)
	referencedCount := attachmentCount - orphanCount

	allIDs := make([]string, attachmentCount)
	for i := range attachmentCount {
		id := domain.NewAttachmentID()
		allIDs[i] = id
		dir := filepath.Join(homeDir, "attachments", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			b.Fatalf("mkdir attachment %d: %v", i, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blob.txt"), []byte("data"), 0o600); err != nil {
			b.Fatalf("write attachment %d: %v", i, err)
		}
	}

	perThread := make([][]domain.ChatAttachment, threadCount)
	for i := range referencedCount {
		idx := i % threadCount
		id := allIDs[i]
		perThread[idx] = append(perThread[idx], domain.ChatAttachment{
			ID:   id,
			Kind: domain.AttachmentKindFile,
			Name: "blob.txt",
			Path: filepath.Join(homeDir, "attachments", id, "blob.txt"),
			Size: 4,
		})
	}

	for i := range threadCount {
		tid := domain.NewThreadID()
		proj := domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          pid,
				Title:              fmt.Sprintf("Bench thread %d", i),
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
				RuntimeMode:        domain.RuntimeModeApprovalRequired,
				InteractionMode:    domain.InteractionModeDefault,
				Lineage:            domain.ThreadLineage{RootThreadID: tid},
				CreatedAt:          now,
				UpdatedAt:          now,
			},
			Messages: []domain.ConversationMessage{{
				ID:          domain.NewMessageID(),
				ThreadID:    tid,
				Role:        domain.MessageRoleUser,
				Text:        padding,
				Attachments: perThread[i],
				CreatedAt:   now,
				UpdatedAt:   now,
			}},
			UpdatedAt: now,
		}
		if err := a.Store().Projections().UpsertWithSearchSync(ctx, proj, int64(i+1), store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
			b.Fatalf("upsert bench thread %d: %v", i, err)
		}
	}
	return a, allIDs
}

func BenchmarkDoctorAttachmentLiveness(b *testing.B) {
	a, _ := setupAttachmentBenchApp(b, 20)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		report, err := a.Doctor(ctx, false)
		if err != nil {
			b.Fatalf("Doctor: %v", err)
		}
		if len(report.OrphanAttachments) != 20 {
			b.Fatalf("OrphanAttachments = %d, want 20", len(report.OrphanAttachments))
		}
	}
}

func BenchmarkWorkspacesRemoveUnreferencedAttachments(b *testing.B) {
	a, ids := setupAttachmentBenchApp(b, 0)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := a.Engine().Workspaces.RemoveUnreferencedAttachments(ctx, ids...); err != nil {
			b.Fatalf("RemoveUnreferencedAttachments: %v", err)
		}
	}
}

func TestAppPrunesWorktreeCacheOnStartupAndShutdown(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	startupStale := filepath.Join(homeDir, "cache", "worktrees", "staging", "stale-startup")
	if err := os.MkdirAll(startupStale, 0o755); err != nil {
		t.Fatalf("mkdir startupStale: %v", err)
	}

	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	if _, err := os.Stat(startupStale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected startup prune to remove %s, err=%v", startupStale, err)
	}

	shutdownStale := filepath.Join(homeDir, "cache", "worktrees", "staging", "stale-shutdown")
	if err := os.MkdirAll(shutdownStale, 0o755); err != nil {
		t.Fatalf("mkdir shutdownStale: %v", err)
	}
	if err := a.Close(ctx); err != nil {
		t.Fatalf("app.Close: %v", err)
	}
	if _, err := os.Stat(shutdownStale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected shutdown prune to remove %s, err=%v", shutdownStale, err)
	}
}
