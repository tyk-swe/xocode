package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type fakeAgentRunner struct {
	mu       sync.Mutex
	calls    []workflow.AgentStepRequest
	handler  func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error)
	callHook func(req workflow.AgentStepRequest)
}

func (f *fakeAgentRunner) RunAgentStep(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	h := f.handler
	hook := f.callHook
	f.mu.Unlock()

	if hook != nil {
		hook(req)
	}
	if h != nil {
		return h(ctx, req)
	}
	return workflow.AgentStepResult{
		ThreadID: domain.NewThreadID(),
		Output:   "agent-ok:" + req.StepID,
	}, nil
}

func (f *fakeAgentRunner) AdoptAgentStep(context.Context, workflow.AgentStepRequest) (workflow.AgentStepResult, bool, error) {
	return workflow.AgentStepResult{}, false, nil
}

func (f *fakeAgentRunner) Calls() []workflow.AgentStepRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]workflow.AgentStepRequest, len(f.calls))
	copy(out, f.calls)
	return out
}

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dbPath
}

func TestLoaderParseValidateAndDiscover(t *testing.T) {
	t.Parallel()
	t.Run("valid multi-step pipeline", func(t *testing.T) {
		raw := `
name: release-pipeline
version: 2
description: Build, review with agent, approve, and release
title: "Release {{.Inputs.tag}}"
concurrency: 2
inputs:
  tag:
    type: string
    required: true
    description: Release tag
  retries_note:
    type: string
    default: standard
  dry_run:
    type: bool
    default: false
  batch_size:
    type: int
    default: 5
steps:
  - id: build
    type: shell
    cmd: "echo built-{{.Inputs.tag}}"
    cwd: "."
    env:
      RELEASE_TAG: "{{.Inputs.tag}}"
    timeout: 30s
    retries: 1
  - id: review
    type: agent
    prompt: "Review build output: {{.Steps.build.Output}}"
    provider: claude
    model: claude-sonnet-4-6
    runtime_mode: auto-accept-edits
    interaction_mode: plan
    worktree: true
  - id: approve
    type: ask
    title: "Approve release {{.Inputs.tag}}?"
    prompt: "Agent notes: {{.Steps.review.Output}}"
    choices:
      - value: ship
        label: Ship it
        description: Publish release artifacts
      - value: hold
        label: Hold back
        description: Pause release
        require_reason: true
    on_choice:
      ship: continue
      hold: stop
  - id: publish
    type: shell
    when: '{{eq .Steps.approve.Choice "ship"}}'
    cmd: "echo publishing-{{.Inputs.tag}}"
`
		def, err := workflow.Parse([]byte(raw), "release.yaml")
		if err != nil {
			t.Fatalf("expected valid workflow, got error: %v", err)
		}
		if def.Name != "release-pipeline" || def.Version != 2 || def.Concurrency != 2 {
			t.Fatalf("unexpected metadata: %+v", def)
		}
		if len(def.Steps) != 4 {
			t.Fatalf("expected 4 steps, got %d", len(def.Steps))
		}
		if !def.Steps[2].Choices[1].RequireReason {
			t.Fatalf("expected hold choice require_reason=true")
		}

		if _, err := workflow.ResolveInputs(def, map[string]any{}); err == nil {
			t.Fatalf("expected missing required input error")
		}
		resolved, err := workflow.ResolveInputs(def, map[string]any{"tag": "v1.4.0"})
		if err != nil {
			t.Fatalf("ResolveInputs failed: %v", err)
		}
		if resolved["tag"] != "v1.4.0" || resolved["retries_note"] != "standard" || resolved["dry_run"] != false || resolved["batch_size"] != 5 {
			t.Fatalf("unexpected resolved inputs: %#v", resolved)
		}
	})

	t.Run("invalid step type", func(t *testing.T) {
		raw := `
name: bad-type
steps:
  - id: s1
    type: webhook
    cmd: echo hi
`
		_, err := workflow.Parse([]byte(raw), "")
		if err == nil || !strings.Contains(err.Error(), "invalid type") {
			t.Fatalf("expected invalid type error, got: %v", err)
		}
	})

	t.Run("duplicate step id", func(t *testing.T) {
		raw := `
name: dup-id
steps:
  - id: check
    type: shell
    cmd: echo 1
  - id: check
    type: shell
    cmd: echo 2
`
		_, err := workflow.Parse([]byte(raw), "")
		if err == nil || !strings.Contains(err.Error(), "duplicate step id") {
			t.Fatalf("expected duplicate step id error, got: %v", err)
		}
	})

	t.Run("duplicate hook", func(t *testing.T) {
		raw := `
name: dup-hook
hooks: [ci, ci]
steps:
  - id: check
    type: shell
    cmd: echo 1
`
		_, err := workflow.Parse([]byte(raw), "")
		if err == nil || !strings.Contains(err.Error(), "duplicate hook") {
			t.Fatalf("expected duplicate hook error, got: %v", err)
		}
	})

	t.Run("invalid runtime_mode and template syntax", func(t *testing.T) {
		badMode := `
name: bad-mode
steps:
  - id: a1
    type: agent
    prompt: hello
    runtime_mode: yolo-mode
`
		if _, err := workflow.Parse([]byte(badMode), ""); err == nil {
			t.Fatalf("expected invalid runtime_mode error")
		}

		badTmpl := `
name: bad-tmpl
steps:
  - id: s1
    type: shell
    cmd: "echo {{.Inputs.foo"
`
		if _, err := workflow.Parse([]byte(badTmpl), ""); err == nil {
			t.Fatalf("expected invalid template syntax error")
		}
	})

	t.Run("unknown on_choice key rejected", func(t *testing.T) {
		badChoice := `
name: bad-on-choice
steps:
  - id: approve
    type: ask
    title: Proceed?
    choices: [yes, no]
    on_choice:
      maybe: stop
`
		if _, err := workflow.Parse([]byte(badChoice), ""); err == nil || !strings.Contains(err.Error(), "undeclared choice") {
			t.Fatalf("expected undeclared on_choice error, got: %v", err)
		}
	})

	t.Run("discover global and project workflows with override", func(t *testing.T) {
		homeDir := t.TempDir()
		projDir := t.TempDir()

		globalWfDir := filepath.Join(homeDir, "workflows")
		projWfDir := filepath.Join(projDir, ".xocode", "workflows")
		if err := os.MkdirAll(globalWfDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(projWfDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(globalWfDir, "helpers"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalWfDir, ".ignored.yaml"), []byte("not: valid: yaml: ["), 0o644); err != nil {
			t.Fatal(err)
		}

		globalShared := "name: shared\nversion: 1\ndescription: global\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo global\n"
		globalOnly := "name: global-only\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo only\n"
		projOverride := "name: shared\nversion: 2\ndescription: project\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo project\n"

		if err := os.WriteFile(filepath.Join(globalWfDir, "shared.yaml"), []byte(globalShared), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalWfDir, "global.yml"), []byte(globalOnly), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projWfDir, "shared.yml"), []byte(projOverride), 0o644); err != nil {
			t.Fatal(err)
		}

		defs, err := workflow.Discover(homeDir, projDir)
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if len(defs) != 2 {
			t.Fatalf("expected 2 workflows, got %d: %+v", len(defs), defs)
		}
		if defs[0].Name != "global-only" || defs[1].Name != "shared" {
			t.Fatalf("unexpected sorted workflows: %+v", defs)
		}
		if defs[1].Version != 2 || defs[1].Description != "project" {
			t.Fatalf("expected project workflow to override global workflow, got: %+v", defs[1])
		}

		found, ok, err := workflow.FindByName(homeDir, projDir, "shared")
		if err != nil || !ok || found.Version != 2 {
			t.Fatalf("FindByName failed: ok=%v err=%v def=%+v", ok, err, found)
		}
		byPath, ok, err := workflow.FindByNameOrPath(homeDir, projDir, filepath.Join(globalWfDir, "global.yml"))
		if err != nil || !ok || byPath.Name != "global-only" {
			t.Fatalf("FindByNameOrPath by path failed: ok=%v err=%v def=%+v", ok, err, byPath)
		}
	})
}

func TestFindByNameOrPathIgnoresAFileNamedLikeTheWorkflow(t *testing.T) {
	homeDir := t.TempDir()
	wfDir := filepath.Join(homeDir, "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trusted := filepath.Join(wfDir, "deploy.yaml")
	if err := os.WriteFile(trusted, []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo trusted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "deploy"), []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo shadow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	found, ok, err := workflow.FindByNameOrPath(homeDir, "", "deploy")
	if err != nil || !ok || found.SourcePath != trusted {
		t.Fatalf("FindByNameOrPath should return the discovered workflow at %s, got ok=%v err=%v source=%q", trusted, ok, err, found.SourcePath)
	}
}

func TestEndToEndShellAgentAskResumeAndInterpolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	workDir := t.TempDir()
	counterFile := filepath.Join(workDir, "shell_runs.txt")

	agentThreadID := domain.NewThreadID()
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			return workflow.AgentStepResult{
				ThreadID: agentThreadID,
				Output:   "reviewed[" + req.Prompt + "]",
			}, nil
		},
	}

	var mu sync.Mutex
	var recordedEvents []workflow.EventType
	runner := workflow.NewRunner(st, agent, workflow.WithOnEvent(func(ev workflow.Event) {
		mu.Lock()
		recordedEvents = append(recordedEvents, ev.Type)
		mu.Unlock()
	}))

	subCh, unsub := runner.Subscribe(64)
	defer unsub()

	yamlDef := fmt.Sprintf(`
name: e2e-pipeline
version: 1
title: "Ship {{.Inputs.env}}"
inputs:
  env:
    type: string
    required: true
  version:
    type: string
    default: "1.0.0"
steps:
  - id: build
    type: shell
    cmd: "printf x >> %s && echo artifact-{{.Inputs.env}}-{{.Inputs.version}}"
    env:
      TARGET_ENV: "{{.Inputs.env}}"
  - id: analyze
    type: agent
    prompt: "inspect {{.Steps.build.Output}}"
    provider: claude
    model: claude-sonnet-4-6
    runtime_mode: auto-accept-edits
    interaction_mode: plan
    worktree: true
  - id: gate
    type: ask
    title: "Deploy {{.Inputs.env}}?"
    prompt: "Summary: {{.Steps.analyze.Output}}"
    choices:
      - value: approve
        label: Approve
        description: Proceed to deploy
      - value: reject
        label: Reject
        require_reason: true
  - id: deploy
    type: shell
    cmd: "printf '%%s' {{shellQuote (printf \"deployed:%%s|%%s|%%s|%%s|%%s\" .Inputs.env .Steps.build.Output .Steps.analyze.Output .Steps.gate.Choice .Steps.gate.Reason)}}"
`, counterFile)

	def, err := workflow.Parse([]byte(yamlDef), "e2e.yaml")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	projID := domain.NewProjectID()
	run, err := runner.Start(ctx, def, projID, workDir, map[string]any{"env": "prod"}, "dedupe-1")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected run paused at ask step, got %s", run.Status)
	}
	if run.Title != "Ship prod" {
		t.Fatalf("unexpected rendered run title: %q", run.Title)
	}

	openAsks, err := runner.ListOpenAsks(ctx, run.ID)
	if err != nil {
		t.Fatalf("ListOpenAsks failed: %v", err)
	}
	if len(openAsks) != 1 {
		t.Fatalf("expected 1 open ask, got %d", len(openAsks))
	}
	ask := openAsks[0]
	if ask.StepName != "gate" || !strings.Contains(ask.Question, "Deploy prod?") || !strings.Contains(ask.Question, "reviewed[inspect artifact-prod-1.0.0]") {
		t.Fatalf("unexpected ask content: %+v", ask)
	}
	if len(ask.Choices) != 2 || ask.Choices[0].RequireReason || !ask.Choices[1].RequireReason {
		t.Fatalf("expected persisted RequireReason metadata on choices, got %+v", ask.Choices)
	}

	dupRun, err := runner.Start(ctx, def, projID, workDir, map[string]any{"env": "prod"}, "dedupe-1")
	if err != nil {
		t.Fatalf("deduplicated Start failed: %v", err)
	}
	if dupRun.ID != run.ID {
		t.Fatalf("expected deduplicated run %s, got %s", run.ID, dupRun.ID)
	}

	stillPaused, err := runner.Resume(ctx, run.ID)
	if err != nil {
		t.Fatalf("Resume while pending ask failed: %v", err)
	}
	if stillPaused.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected still paused, got %s", stillPaused.Status)
	}
	openAsks2, err := runner.ListOpenAsks(ctx, run.ID)
	if err != nil || len(openAsks2) != 1 {
		t.Fatalf("expected still 1 open ask, got %d (err=%v)", len(openAsks2), err)
	}

	if _, err := runner.AnswerAsk(ctx, run.ID, ask.ID, workflow.AskAnswer{Choice: "bogus"}); err == nil {
		t.Fatalf("expected invalid choice error")
	}
	if _, err := runner.AnswerAsk(ctx, run.ID, ask.ID, workflow.AskAnswer{Choice: "reject"}); err == nil {
		t.Fatalf("expected require_reason validation error")
	}

	answered, err := runner.AnswerAsk(ctx, run.ID, ask.ID, workflow.AskAnswer{
		Choice: "approve",
		Reason: "looks great",
	})
	if err != nil {
		t.Fatalf("AnswerAsk failed: %v", err)
	}
	if answered.Status != domain.WorkflowAskAnswered || answered.Choice != "approve" || answered.Reason != "looks great" {
		t.Fatalf("unexpected answered ask: %+v", answered)
	}

	completedRun, err := runner.Resume(ctx, run.ID)
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if completedRun.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run, got %s (detail=%s)", completedRun.Status, completedRun.Detail)
	}

	counterBytes, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read shell counter file: %v", err)
	}
	if string(counterBytes) != "x" {
		t.Fatalf("expected build shell step to execute exactly once, got %q", string(counterBytes))
	}

	agentCalls := agent.Calls()
	if len(agentCalls) != 1 {
		t.Fatalf("expected agent step to execute exactly once, got %d calls", len(agentCalls))
	}
	if agentCalls[0].Provider != "claude" || agentCalls[0].Model != "claude-sonnet-4-6" ||
		agentCalls[0].RuntimeMode != domain.RuntimeModeAutoAcceptEdits ||
		agentCalls[0].InteractionMode != domain.InteractionModePlan ||
		!agentCalls[0].UseWorktree {
		t.Fatalf("unexpected agent request fields: %+v", agentCalls[0])
	}

	detail, ok, err := runner.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: ok=%v err=%v", ok, err)
	}
	if len(detail.Steps) != 4 {
		t.Fatalf("expected 4 persisted steps, got %d", len(detail.Steps))
	}
	if detail.Steps[1].ThreadID == nil || *detail.Steps[1].ThreadID != agentThreadID {
		t.Fatalf("expected agent threadID %s persisted on step, got %v", agentThreadID, detail.Steps[1].ThreadID)
	}
	expectedDeployOut := "deployed:prod|artifact-prod-1.0.0|reviewed[inspect artifact-prod-1.0.0]|approve|looks great"
	if detail.Steps[3].Output != expectedDeployOut {
		t.Fatalf("unexpected deploy output:\n got: %q\nwant: %q", detail.Steps[3].Output, expectedDeployOut)
	}
	if detail.Steps[3].ExitCode == nil || *detail.Steps[3].ExitCode != 0 {
		t.Fatalf("expected exit code 0 on deploy step, got %v", detail.Steps[3].ExitCode)
	}
	if len(detail.Asks) != 1 || detail.Asks[0].Status != domain.WorkflowAskAnswered {
		t.Fatalf("expected 1 answered ask in RunDetail, got %+v", detail.Asks)
	}

	runs, err := runner.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projID})
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("ListRuns unexpected: len=%d err=%v", len(runs), err)
	}
	if len(subCh) == 0 {
		t.Fatalf("expected events on subscription channel")
	}
	mu.Lock()
	eventCount := len(recordedEvents)
	mu.Unlock()
	if eventCount == 0 {
		t.Fatalf("expected OnEvent callback invocations")
	}
}

func TestCrashRecoveryNewRunnerOverSameSQLite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "crash.db")
	workDir := t.TempDir()
	step1Marker := filepath.Join(workDir, "step1_count.txt")

	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store 1: %v", err)
	}

	yamlDef := fmt.Sprintf(`
name: crash-recovery
inputs:
  count:
    type: int
    required: true
steps:
  - id: prepare
    type: shell
    cmd: "printf 1 >> %s && echo prep-{{.Inputs.count}}"
  - id: ask_confirm
    type: ask
    title: "Proceed after {{.Steps.prepare.Output}}?"
    choices:
      - yes
      - no
  - id: agent_work
    type: agent
    prompt: "process {{.Steps.prepare.Output}} count={{.Inputs.count}} choice={{.Steps.ask_confirm.Choice}}"
  - id: finalize
    type: shell
    cmd: "printf '%%s:%%s:%%s' final {{shellQuote .Steps.prepare.Output}} {{shellQuote .Steps.agent_work.Output}}"
`, step1Marker)

	def, err := workflow.Parse([]byte(yamlDef), "crash.yaml")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	runner1 := workflow.NewRunner(st1, &fakeAgentRunner{})
	run, err := runner1.Start(ctx, def, domain.NewProjectID(), workDir, map[string]any{"count": 3}, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused at ask_confirm, got %s", run.Status)
	}

	if err := st1.Close(); err != nil {
		t.Fatalf("close store 1: %v", err)
	}

	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen store 2: %v", err)
	}
	defer st2.Close()

	agent2 := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			return workflow.AgentStepResult{
				ThreadID: domain.NewThreadID(),
				Output:   "agent2(" + req.Prompt + ")",
			}, nil
		},
	}
	runner2 := workflow.NewRunner(st2, agent2)

	asks, err := runner2.ListOpenAsks(ctx, run.ID)
	if err != nil || len(asks) != 1 {
		t.Fatalf("expected 1 persisted open ask after restart, got %d (err=%v)", len(asks), err)
	}

	if _, err := runner2.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "yes"}); err != nil {
		t.Fatalf("AnswerAsk on runner2 failed: %v", err)
	}

	persistedRun, ok, err := st2.Workflows().GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: %v", err)
	}
	persistedRun.Status = domain.WorkflowRunRunning
	if err := st2.Workflows().UpsertRun(ctx, persistedRun); err != nil {
		t.Fatalf("UpsertRun failed: %v", err)
	}
	crashedStep := domain.WorkflowStep{
		ID:            domain.NewWorkflowStepID(),
		WorkflowRunID: run.ID,
		Ordinal:       2,
		Name:          "agent_work",
		Kind:          domain.WorkflowStepAgent,
		Status:        domain.WorkflowStepRunning,
		Attempts:      1,
	}
	if err := st2.Workflows().UpsertStep(ctx, crashedStep); err != nil {
		t.Fatalf("UpsertStep failed: %v", err)
	}

	if err := runner2.RecoverOnStartup(ctx); err != nil {
		t.Fatalf("RecoverOnStartup failed: %v", err)
	}
	recovered, ok, err := runner2.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: %v", err)
	}
	if recovered.Run.Status != domain.WorkflowRunPaused || recovered.Steps[2].Status != domain.WorkflowStepFailed || recovered.Steps[0].Status != domain.WorkflowStepCompleted {
		t.Fatalf("expected the interrupted step failed and the run paused, got run=%s steps=%+v", recovered.Run.Status, recovered.Steps)
	}

	resumed, err := runner2.Resume(ctx, run.ID)
	if err != nil {
		t.Fatalf("Resume after crash failed: %v", err)
	}
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run after crash recovery, got %s (%s)", resumed.Status, resumed.Detail)
	}

	marker, err := os.ReadFile(step1Marker)
	if err != nil {
		t.Fatalf("read step1 marker: %v", err)
	}
	if string(marker) != "1" {
		t.Fatalf("expected prepare step to run only once across restart, got %q", string(marker))
	}

	detail, ok, err := runner2.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: %v", err)
	}
	if detail.Steps[2].ID != crashedStep.ID || detail.Steps[2].Attempts != 2 {
		t.Fatalf("expected crashed step reused with attempts=2, got id=%s attempts=%d", detail.Steps[2].ID, detail.Steps[2].Attempts)
	}
	expectedFinal := "final:prep-3:agent2(process prep-3 count=3 choice=yes)"
	if detail.Steps[3].Output != expectedFinal {
		t.Fatalf("unexpected finalize output:\n got: %q\nwant: %q", detail.Steps[3].Output, expectedFinal)
	}
}

func TestResumePreservesLargeIntegerInputs(t *testing.T) {
	t.Parallel()
	if strconv.IntSize < 64 {
		t.Skip("requires 64-bit workflow integers")
	}
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, nil)
	const supplied = "9007199254740993"
	const defaultValue = "9007199254740995"
	const legacyFloatDefault = "-9223372036854775808"
	def, err := workflow.Parse([]byte(`
name: exact-integers
inputs:
  supplied:
    type: int
    required: true
  fallback:
    type: int
    default: `+defaultValue+`
  minimum:
    type: int
    default: `+legacyFloatDefault+`.0
steps:
  - id: before
    type: shell
    cmd: "echo {{.Inputs.supplied}} {{.Inputs.fallback}} {{.Inputs.minimum}}"
  - id: gate
    type: ask
    title: Continue?
    choices: [continue]
  - id: after
    type: shell
    cmd: "echo {{.Inputs.supplied}} {{.Inputs.fallback}} {{.Inputs.minimum}}"
`), "exact-integers.yaml")
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), map[string]any{"supplied": supplied}, "")
	if err != nil {
		t.Fatal(err)
	}
	asks, err := runner.ListOpenAsks(ctx, run.ID)
	if err != nil || len(asks) != 1 {
		t.Fatalf("expected one open ask, got %v, err=%v", asks, err)
	}
	resuming := workflow.NewRunner(st, nil)
	if _, err := resuming.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "continue"}); err != nil {
		t.Fatal(err)
	}
	savedRun, found, err := st.Workflows().GetRun(ctx, run.ID)
	if err != nil || !found {
		t.Fatalf("read answered workflow run: found=%v, err=%v", found, err)
	}
	savedRun.Inputs["minimum"] = float64(math.MinInt)
	if err := st.Workflows().UpsertRun(ctx, savedRun); err != nil {
		t.Fatal(err)
	}
	if resumed, err := resuming.Resume(ctx, run.ID); err != nil || resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("resume status = %s, err = %v", resumed.Status, err)
	}
	detail, found, err := resuming.GetRun(ctx, run.ID)
	if err != nil || !found || len(detail.Steps) != 3 {
		t.Fatalf("expected three steps, got %+v, found=%v, err=%v", detail.Steps, found, err)
	}
	for _, step := range []domain.WorkflowStep{detail.Steps[0], detail.Steps[2]} {
		if got := strings.TrimSpace(step.Output); got != supplied+" "+defaultValue+" "+legacyFloatDefault {
			t.Fatalf("step %s printed %q", step.Name, got)
		}
	}
}

func TestStepFailurePauseManualResumeRetryAndAutoRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	workDir := t.TempDir()
	gateFile := filepath.Join(workDir, "allow_step2")
	autoRetryFile := filepath.Join(workDir, "auto_retry_count")

	var step1Count atomic.Int32
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			step1Count.Add(1)
			return workflow.AgentStepResult{
				ThreadID: domain.NewThreadID(),
				Output:   "agent-ready",
			}, nil
		},
	}

	runner := workflow.NewRunner(st, agent, workflow.WithRetryDelay(1*time.Millisecond))

	yamlDef := fmt.Sprintf(`
name: retry-test
steps:
  - id: setup
    type: agent
    prompt: prepare environment
  - id: flaky_auto
    type: shell
    retries: 2
    cmd: "if [ -f %s ]; then echo auto-recovered; else touch %s && exit 1; fi"
  - id: manual_retry
    type: shell
    retries: 1
    cmd: "test -f %s && echo manual-ok-{{.Steps.setup.Output}}-{{.Steps.flaky_auto.Output}}"
`, autoRetryFile, autoRetryFile, gateFile)

	def, err := workflow.Parse([]byte(yamlDef), "retry.yaml")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	run, err := runner.Start(ctx, def, domain.NewProjectID(), workDir, nil, "")
	if !errors.Is(err, workflow.ErrStepFailed) {
		t.Fatalf("expected ErrStepFailed, got: %v", err)
	}
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused run after step failure, got %s", run.Status)
	}

	detail, ok, err := runner.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: %v", err)
	}
	if detail.Steps[1].Status != domain.WorkflowStepCompleted || detail.Steps[1].Attempts != 2 {
		t.Fatalf("expected flaky_auto completed on attempt 2, got status=%s attempts=%d", detail.Steps[1].Status, detail.Steps[1].Attempts)
	}
	if detail.Steps[2].Status != domain.WorkflowStepFailed || detail.Steps[2].Attempts != 2 {
		t.Fatalf("expected manual_retry failed after 2 attempts, got status=%s attempts=%d", detail.Steps[2].Status, detail.Steps[2].Attempts)
	}

	if err := os.WriteFile(gateFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	resumed, err := runner.Resume(ctx, run.ID)
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run after manual resume, got %s", resumed.Status)
	}

	if step1Count.Load() != 1 {
		t.Fatalf("expected setup agent step called once, got %d", step1Count.Load())
	}

	detail2, ok, err := runner.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun after resume failed: %v", err)
	}
	if detail2.Steps[2].Attempts != 3 || detail2.Steps[2].Output != "manual-ok-agent-ready-auto-recovered" {
		t.Fatalf("unexpected final step state: attempts=%d output=%q", detail2.Steps[2].Attempts, detail2.Steps[2].Output)
	}
}

func TestCancelMidRunAndWhilePausedAtAsk(t *testing.T) {
	t.Parallel()
	t.Run("cancel mid-run cancels active step and persists durably", func(t *testing.T) {
		ctx := context.Background()
		st, _ := openTestStore(t)
		workDir := t.TempDir()

		startedCh := make(chan struct{})
		agent := &fakeAgentRunner{
			handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
				close(startedCh)
				<-ctx.Done()
				return workflow.AgentStepResult{}, ctx.Err()
			},
		}

		runner := workflow.NewRunner(st, agent)
		def, err := workflow.Parse([]byte(`
name: cancel-mid-run
steps:
  - id: long_agent
    type: agent
    prompt: hang until cancelled
  - id: never_runs
    type: shell
    cmd: echo should-not-run
`), "cancel.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		evCh, unsub := runner.Subscribe(16)
		defer unsub()

		type startRes struct {
			run domain.WorkflowRun
			err error
		}
		doneCh := make(chan startRes, 1)
		go func() {
			r, err := runner.Start(ctx, def, domain.NewProjectID(), workDir, nil, "")
			doneCh <- startRes{run: r, err: err}
		}()

		var runID domain.WorkflowRunID
		for runID == "" {
			select {
			case ev := <-evCh:
				if ev.Type == workflow.EventRunStarted {
					runID = ev.Run.ID
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for EventRunStarted")
			}
		}

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for agent step to start")
		}

		cancelledRun, err := runner.Cancel(ctx, runID, "user aborted")
		if err != nil {
			t.Fatalf("Cancel failed: %v", err)
		}
		if cancelledRun.Status != domain.WorkflowRunCancelled || cancelledRun.Detail != "user aborted" {
			t.Fatalf("unexpected cancelled run: %+v", cancelledRun)
		}

		res := <-doneCh
		if !errors.Is(res.err, workflow.ErrRunCancelled) {
			t.Fatalf("expected Start to return ErrRunCancelled, got: %v", res.err)
		}

		detail, ok, err := runner.GetRun(ctx, runID)
		if err != nil || !ok {
			t.Fatalf("GetRun failed: %v", err)
		}
		if detail.Run.Status != domain.WorkflowRunCancelled {
			t.Fatalf("expected persisted status cancelled, got %s", detail.Run.Status)
		}
		if len(detail.Steps) != 1 || detail.Steps[0].Status != domain.WorkflowStepCancelled {
			t.Fatalf("expected 1 cancelled step, got %+v", detail.Steps)
		}

		if _, err := runner.Resume(ctx, runID); !errors.Is(err, workflow.ErrRunTerminal) {
			t.Fatalf("expected ErrRunTerminal on resuming cancelled run, got %v", err)
		}
	})

	t.Run("cancel while paused at ask cancels open ask", func(t *testing.T) {
		ctx := context.Background()
		st, _ := openTestStore(t)
		runner := workflow.NewRunner(st, &fakeAgentRunner{})

		def, err := workflow.Parse([]byte(`
name: cancel-ask
steps:
  - id: approve
    type: ask
    title: Approve?
    choices: ["yes", "no"]
`), "cancel-ask.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		cancelled, err := runner.Cancel(ctx, run.ID, "no longer needed")
		if err != nil {
			t.Fatalf("Cancel failed: %v", err)
		}
		if cancelled.Status != domain.WorkflowRunCancelled {
			t.Fatalf("expected cancelled run, got %s", cancelled.Status)
		}

		openAsks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil {
			t.Fatalf("ListOpenAsks failed: %v", err)
		}
		if len(openAsks) != 0 {
			t.Fatalf("expected 0 open asks after cancel, got %d", len(openAsks))
		}

		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun failed: %v", err)
		}
		if len(detail.Asks) != 1 || detail.Asks[0].Status != domain.WorkflowAskCancelled {
			t.Fatalf("expected ask marked cancelled, got %+v", detail.Asks)
		}
	})
}

func TestWhenConditionOnChoiceBranchingAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	t.Run("when condition skips step and on_choice jumps forward", func(t *testing.T) {
		runner := workflow.NewRunner(st, &fakeAgentRunner{})
		def, err := workflow.Parse([]byte(`
name: branching
inputs:
  run_optional:
    type: bool
    default: false
steps:
  - id: optional_step
    type: shell
    when: "{{.Inputs.run_optional}}"
    cmd: echo should-skip
  - id: choose_path
    type: ask
    title: Pick path
    choices: [fast, full, abort]
    on_choice:
      fast: finish
      full: continue
      abort: stop
  - id: slow_step
    type: shell
    cmd: echo slow-work
  - id: finish
    type: shell
    cmd: "echo done:{{.Steps.optional_step.Status}}:{{.Steps.choose_path.Choice}}"
`), "branching.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %d (err=%v)", len(asks), err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "fast"}); err != nil {
			t.Fatalf("AnswerAsk failed: %v", err)
		}

		doneRun, err := runner.Resume(ctx, run.ID)
		if err != nil {
			t.Fatalf("Resume failed: %v", err)
		}
		if doneRun.Status != domain.WorkflowRunCompleted {
			t.Fatalf("expected completed run, got %s", doneRun.Status)
		}

		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun failed: %v", err)
		}
		if detail.Steps[0].Status != domain.WorkflowStepSkipped {
			t.Fatalf("expected optional_step skipped, got %s", detail.Steps[0].Status)
		}
		if detail.Steps[2].Status != domain.WorkflowStepSkipped {
			t.Fatalf("expected slow_step skipped by on_choice jump, got %s", detail.Steps[2].Status)
		}
		if detail.Steps[3].Output != "done:skipped:fast" {
			t.Fatalf("unexpected finish output: %q", detail.Steps[3].Output)
		}
	})

	t.Run("concurrency limit blocks excess simultaneous runs", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		agent := &fakeAgentRunner{
			handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
				close(started)
				<-release
				return workflow.AgentStepResult{Output: "ok"}, nil
			},
		}
		runner := workflow.NewRunner(st, agent)
		def, err := workflow.Parse([]byte(`
name: limited-wf
concurrency: 1
steps:
  - id: work
    type: agent
    prompt: do work
`), "limited.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
			errCh <- err
		}()

		<-started
		_, err = runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if !errors.Is(err, workflow.ErrConcurrencyLimit) {
			t.Fatalf("expected ErrConcurrencyLimit, got %v", err)
		}
		close(release)
		if err := <-errCh; err != nil {
			t.Fatalf("first run failed: %v", err)
		}
	})

	t.Run("on_choice stop terminates run cleanly", func(t *testing.T) {
		runner := workflow.NewRunner(st, &fakeAgentRunner{})
		def, err := workflow.Parse([]byte(`
name: stop-on-hold
steps:
  - id: confirm
    type: ask
    title: Ship release?
    choices: [ship, hold]
    on_choice:
      ship: continue
      hold: stop
  - id: ship_it
    type: shell
    cmd: echo shipped
`), "stop.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %d (err=%v)", len(asks), err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "hold", Reason: "not ready"}); err != nil {
			t.Fatalf("AnswerAsk failed: %v", err)
		}
		stopped, err := runner.Resume(ctx, run.ID)
		if err != nil {
			t.Fatalf("Resume failed: %v", err)
		}
		if stopped.Status != domain.WorkflowRunStopped {
			t.Fatalf("expected stopped run, got %s", stopped.Status)
		}
		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun failed: %v", err)
		}
		if len(detail.Steps) != 1 {
			t.Fatalf("expected ship_it never ran, got %d steps", len(detail.Steps))
		}
	})

	t.Run("shell step timeout pauses run and kills child cleanly", func(t *testing.T) {
		runner := workflow.NewRunner(st, &fakeAgentRunner{})
		def, err := workflow.Parse([]byte(`
name: shell-timeout
steps:
  - id: slow
    type: shell
    timeout: 150ms
    cmd: "sleep 10"
`), "timeout.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		start := time.Now()
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		elapsed := time.Since(start)
		if !errors.Is(err, workflow.ErrStepFailed) {
			t.Fatalf("expected ErrStepFailed on step timeout, got: %v", err)
		}
		if run.Status != domain.WorkflowRunPaused {
			t.Fatalf("expected paused run after step-local timeout, got %s", run.Status)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("shell timeout took too long to kill child process: %v", elapsed)
		}
	})

	t.Run("shellQuote prevents shell injection in interpolated inputs", func(t *testing.T) {
		workDir := t.TempDir()
		pwned := filepath.Join(workDir, "pwned")
		runner := workflow.NewRunner(st, &fakeAgentRunner{})
		def, err := workflow.Parse([]byte(`
name: safe-quote
inputs:
  note:
    type: string
    required: true
steps:
  - id: echo_note
    type: shell
    cmd: "printf '%s' {{shellQuote .Inputs.note}}"
`), "safe.yaml")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		payload := fmt.Sprintf("hello'; touch %s; echo 'world", pwned)
		run, err := runner.Start(ctx, def, domain.NewProjectID(), workDir, map[string]any{"note": payload}, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if run.Status != domain.WorkflowRunCompleted {
			t.Fatalf("expected completed run, got %s", run.Status)
		}
		if _, err := os.Stat(pwned); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("shell injection occurred: %s exists", pwned)
		}
		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun failed: %v", err)
		}
		if detail.Steps[0].Output != payload {
			t.Fatalf("expected exact payload %q, got %q", payload, detail.Steps[0].Output)
		}
	})
}

func TestAnswerAskAndResumeRejectRaceWithCancelAndDoubleResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	t.Run("answering ask on cancelled run does not resurrect it", func(t *testing.T) {
		runner := workflow.NewRunner(st, &fakeAgentRunner{})
		def, err := workflow.Parse([]byte(`
name: cancel-race
steps:
  - id: gate
    type: ask
    title: Proceed?
    choices: [yes, no]
`), "cancel-race.yaml")
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("ListOpenAsks: len=%d err=%v", len(asks), err)
		}
		if _, err := runner.Cancel(ctx, run.ID, "cancelled first"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "yes"}); !errors.Is(err, workflow.ErrAskNotPending) && !errors.Is(err, workflow.ErrRunTerminal) {
			t.Fatalf("AnswerAsk on cancelled run = %v, want ErrAskNotPending or ErrRunTerminal", err)
		}
		stillPending := asks[0]
		stillPending.Status = domain.WorkflowAskPending
		if err := st.Workflows().UpsertAsk(ctx, stillPending); err != nil {
			t.Fatalf("UpsertAsk pending: %v", err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "yes"}); !errors.Is(err, workflow.ErrRunTerminal) {
			t.Fatalf("AnswerAsk on terminal run with pending ask = %v, want ErrRunTerminal", err)
		}
		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun: ok=%v err=%v", ok, err)
		}
		if detail.Run.Status != domain.WorkflowRunCancelled || detail.Asks[0].Status != domain.WorkflowAskPending {
			t.Fatalf("cancelled run/ask mutated unexpectedly: run=%s ask=%s", detail.Run.Status, detail.Asks[0].Status)
		}
	})

	t.Run("concurrent Resume calls execute next step at most once", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		agent := &fakeAgentRunner{
			handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return workflow.AgentStepResult{Output: "done"}, nil
			},
		}
		runner := workflow.NewRunner(st, agent)
		def, err := workflow.Parse([]byte(`
name: concurrent-resume
steps:
  - id: gate
    type: ask
    title: Go?
    choices: [go]
  - id: work
    type: agent
    prompt: run once
`), "concurrent-resume.yaml")
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("ListOpenAsks: len=%d err=%v", len(asks), err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "go"}); err != nil {
			t.Fatalf("AnswerAsk: %v", err)
		}

		errCh := make(chan error, 2)
		go func() {
			_, err := runner.Resume(ctx, run.ID)
			errCh <- err
		}()
		<-started
		_, secondErr := runner.Resume(ctx, run.ID)
		if !errors.Is(secondErr, workflow.ErrRunAlreadyActive) {
			t.Fatalf("second concurrent Resume = %v, want ErrRunAlreadyActive", secondErr)
		}
		close(release)
		if err := <-errCh; err != nil {
			t.Fatalf("first Resume failed: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected agent step to run once, ran %d times", got)
		}
	})
}

func TestShellStepDeduplicatesOverriddenEnv(t *testing.T) {
	t.Setenv("XOCODE_WORKFLOW_ENV_TEST", "inherited")
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, &fakeAgentRunner{})

	def, err := workflow.Parse([]byte(`
name: env-dedupe
steps:
  - id: check_env
    type: shell
    env:
      XOCODE_WORKFLOW_ENV_TEST: overridden
    cmd: "printf '%s:%s' \"$XOCODE_WORKFLOW_ENV_TEST\" \"$(env | grep -c '^XOCODE_WORKFLOW_ENV_TEST=')\""
`), "env-dedupe.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
	if err != nil || run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("Start: status=%s err=%v", run.Status, err)
	}
	detail, ok, err := runner.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun: ok=%v err=%v", ok, err)
	}
	if detail.Steps[0].Output != "overridden:1" {
		t.Fatalf("expected single overridden env entry, got %q", detail.Steps[0].Output)
	}
}

func TestParentContextCancelPausesRunResumably(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t)
	workDir := t.TempDir()

	started := make(chan struct{})
	var calls atomic.Int32
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				return workflow.AgentStepResult{ThreadID: req.ThreadID}, ctx.Err()
			}
			return workflow.AgentStepResult{ThreadID: req.ThreadID, Output: "resumed-ok"}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	def, err := workflow.Parse([]byte(`
name: graceful-shutdown
steps:
  - id: step1
    type: agent
    prompt: long work
  - id: step2
    type: shell
    cmd: "echo after:{{.Steps.step1.Output}}"
`), "shutdown.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	parentCtx, cancelParent := context.WithCancel(context.Background())
	type res struct {
		run domain.WorkflowRun
		err error
	}
	done := make(chan res, 1)
	go func() {
		r, err := runner.Start(parentCtx, def, domain.NewProjectID(), workDir, nil, "")
		done <- res{run: r, err: err}
	}()

	<-started
	cancelParent()
	first := <-done
	if !errors.Is(first.err, context.Canceled) {
		t.Fatalf("expected context.Canceled on parent shutdown, got %v", first.err)
	}
	if first.run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused run on parent ctx cancel, got %s", first.run.Status)
	}

	resumed, err := runner.Resume(context.Background(), first.run.ID)
	if err != nil {
		t.Fatalf("Resume after parent ctx cancel failed: %v", err)
	}
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run after resume, got %s", resumed.Status)
	}
	detail, ok, err := runner.GetRun(context.Background(), first.run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun: ok=%v err=%v", ok, err)
	}
	if detail.Steps[1].Output != "after:resumed-ok" {
		t.Fatalf("unexpected step2 output: %q", detail.Steps[1].Output)
	}
}

func TestStartInBackgroundReturnsOnceStoredAndOutlivesItsCaller(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t)
	started := make(chan struct{})
	release := make(chan struct{})
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			close(started)
			<-release
			return workflow.AgentStepResult{ThreadID: req.ThreadID, Output: "done"}, ctx.Err()
		},
	}
	runner := workflow.NewRunner(st, agent)
	events, unsubscribe := runner.Subscribe(16)
	defer unsubscribe()
	def, err := workflow.Parse([]byte(`
name: from-a-hook
steps:
  - id: work
    type: agent
    prompt: "handle {{.Inputs.body}}"
`), "from-a-hook.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	caller, hangUp := context.WithCancel(context.Background())
	run, err := runner.StartInBackground(caller, def, domain.NewProjectID(), t.TempDir(), map[string]any{"body": "push"})
	if err != nil {
		t.Fatalf("StartInBackground: %v", err)
	}
	stored, ok, err := st.Workflows().GetRun(context.Background(), run.ID)
	if err != nil || !ok || stored.Status != domain.WorkflowRunRunning {
		t.Fatalf("expected the run stored as running when StartInBackground returns, got %+v (ok=%v err=%v)", stored, ok, err)
	}
	<-started
	hangUp()
	close(release)

	timeout := time.After(10 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Run.ID != run.ID || (event.Type != workflow.EventRunCompleted && event.Type != workflow.EventRunPaused) {
				continue
			}
			if event.Type != workflow.EventRunCompleted {
				t.Fatalf("the run stopped with its caller: %s", event.Type)
			}
			if prompt := agent.Calls()[0].Prompt; prompt != "handle push" {
				t.Fatalf("the run did not get its inputs, prompt %q", prompt)
			}
			return
		case <-timeout:
			t.Fatal("timed out waiting for the run to finish")
		}
	}
}

func TestShellStepStopsWhenTheProcessRunningItDies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	if dir := os.Getenv("XOCODE_TEST_SHELL_OWNER_DIR"); dir != "" {
		st, err := store.Open(t.Context(), filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		def, err := workflow.Parse([]byte(`
name: owner-dies
steps:
  - id: slow
    type: shell
    cmd: "echo $$ > pid.tmp && mv pid.tmp pid && sleep 60"
`), "owner-dies.yaml")
		if err != nil {
			t.Fatal(err)
		}
		_, err = workflow.NewRunner(st, nil).Start(t.Context(), def, "", dir, nil, "")
		t.Fatalf("the owner should be killed before the step ends, got %v", err)
	}
	t.Parallel()
	dir := t.TempDir()
	owner := exec.Command(os.Args[0], "-test.run=^TestShellStepStopsWhenTheProcessRunningItDies$")
	owner.Env = append(os.Environ(), "XOCODE_TEST_SHELL_OWNER_DIR="+dir)
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = owner.Process.Kill()
		_ = owner.Wait()
	})
	poll := func(waitingFor string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", waitingFor)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	pid := 0
	poll("the shell step to start", func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, "pid"))
		parsed, err := strconv.Atoi(strings.TrimSpace(string(data)))
		pid = parsed
		return err == nil
	})
	t.Cleanup(func() {
		if step, err := os.FindProcess(pid); err == nil {
			_ = step.Kill()
		}
	})
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = owner.Wait()

	poll("the shell step to stop after the process running it was killed", func() bool {
		status, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		return err != nil || strings.HasPrefix(strings.TrimSpace(string(status)), "Z")
	})
}

func TestCancelSerializesWithResumeAndDBEnforcesConcurrencyAndRunningStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	def, err := workflow.Parse([]byte(`
name: cross-runner-limit
concurrency: 1
steps:
  - id: gate
    type: ask
    title: Proceed?
    choices: [go]
  - id: work
    type: agent
    prompt: do work
`), "limit.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	agent1 := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			close(started)
			<-release
			return workflow.AgentStepResult{Output: "done"}, nil
		},
	}
	runner1 := workflow.NewRunner(st, agent1)
	runner2 := workflow.NewRunner(st, &fakeAgentRunner{})

	run, err := runner1.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	asks, err := runner1.ListOpenAsks(ctx, run.ID)
	if err != nil || len(asks) != 1 {
		t.Fatalf("ListOpenAsks: len=%d err=%v", len(asks), err)
	}
	if _, err := runner1.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "go"}); err != nil {
		t.Fatalf("AnswerAsk: %v", err)
	}

	done1 := make(chan error, 1)
	go func() {
		_, err := runner1.Resume(ctx, run.ID)
		done1 <- err
	}()
	<-started

	if _, err := runner2.Resume(ctx, run.ID); !errors.Is(err, workflow.ErrRunAlreadyActive) {
		t.Fatalf("cross-runner Resume on running run = %v, want ErrRunAlreadyActive", err)
	}
	if _, err := runner2.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, ""); !errors.Is(err, workflow.ErrConcurrencyLimit) {
		t.Fatalf("cross-runner Start over concurrency limit = %v, want ErrConcurrencyLimit", err)
	}

	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("runner1 Resume: %v", err)
	}

	raceAgent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			select {
			case <-ctx.Done():
				return workflow.AgentStepResult{ThreadID: req.ThreadID}, ctx.Err()
			case <-time.After(10 * time.Millisecond):
				return workflow.AgentStepResult{ThreadID: req.ThreadID, Output: "finished"}, nil
			}
		},
	}
	raceRunner := workflow.NewRunner(st, raceAgent)
	for range 8 {
		r, err := raceRunner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		if err != nil {
			t.Fatalf("Start race run: %v", err)
		}
		open, err := raceRunner.ListOpenAsks(ctx, r.ID)
		if err != nil || len(open) != 1 {
			t.Fatalf("ListOpenAsks: len=%d err=%v", len(open), err)
		}
		if _, err := raceRunner.AnswerAsk(ctx, r.ID, open[0].ID, workflow.AskAnswer{Choice: "go"}); err != nil {
			t.Fatalf("AnswerAsk: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		var cancelErr error
		go func() {
			defer wg.Done()
			_, _ = raceRunner.Resume(ctx, r.ID)
		}()
		go func() {
			defer wg.Done()
			_, cancelErr = raceRunner.Cancel(ctx, r.ID, "race cancel")
		}()
		wg.Wait()
		detail, ok, err := raceRunner.GetRun(ctx, r.ID)
		if err != nil || !ok {
			t.Fatalf("GetRun: ok=%v err=%v", ok, err)
		}
		if cancelErr == nil && detail.Run.Status != domain.WorkflowRunCancelled {
			t.Fatalf("Cancel succeeded but persisted status is %s", detail.Run.Status)
		}
		if cancelErr != nil && !errors.Is(cancelErr, workflow.ErrRunTerminal) {
			t.Fatalf("unexpected Cancel error: %v", cancelErr)
		}
	}
}

func TestEvalWhenPreInterpolationAskMetadataAndIntOverflow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmplCtx := workflow.TemplateContext{
		Inputs: map[string]any{"env": "prod", "b64": "YWJj=="},
		Steps: map[string]workflow.StepTemplateData{
			"diff": {Output: "a==b"},
		},
	}

	cases := []struct {
		expr    string
		want    bool
		wantErr bool
	}{
		{expr: `{{.Steps.diff.Output}}`, want: true},
		{expr: `{{.Inputs.b64}}`, want: true},
		{expr: `{{.Steps.diff.Output}} == "a==b"`, want: true},
		{expr: `{{.Steps.diff.Output}} == ok`, want: false},
		{expr: `{{.Steps.diff.Output}} != "a==b"`, want: false},
		{expr: `{{.Inputs.env}} == "prod"`, want: true},
		{expr: `{{eq .Inputs.env "prod"}}`, want: true},
		{expr: `{{.Inputs.env}} && true`, wantErr: true},
		{expr: `{{.Inputs.env}} || false`, wantErr: true},
		{expr: `a == b == c`, wantErr: true},
	}
	for _, tc := range cases {
		got, err := workflow.EvalWhen(tc.expr, tmplCtx)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("EvalWhen(%q) = (%v, nil), want error", tc.expr, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("EvalWhen(%q) = (%v, %v), want (%v, nil)", tc.expr, got, err, tc.want)
		}
	}

	if _, err := workflow.Parse([]byte("name: bad-when\nsteps:\n  - id: s1\n    type: shell\n    when: 'a && b'\n    cmd: echo hi\n"), ""); err == nil {
		t.Fatalf("expected Parse to reject unsupported && in when")
	}

	intDef, err := workflow.Parse([]byte("name: int-overflow\ninputs:\n  n:\n    type: int\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo {{.Inputs.n}}\n"), "")
	if err != nil {
		t.Fatalf("Parse intDef: %v", err)
	}
	for _, bad := range []any{uint64(math.MaxUint64), float64(math.MaxInt), 1e30, -1e30} {
		if _, err := workflow.ResolveInputs(intDef, map[string]any{"n": bad}); err == nil {
			t.Fatalf("expected ResolveInputs to reject overflow value %v (%T)", bad, bad)
		}
	}

	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, &fakeAgentRunner{})
	runID := domain.NewWorkflowRunID()
	stepID := domain.NewWorkflowStepID()
	askID := domain.NewWorkflowAskID()
	if err := st.Workflows().UpsertRun(ctx, domain.WorkflowRun{
		ID:            runID,
		ProjectID:     domain.NewProjectID(),
		WorkflowName:  "corrupt-meta",
		Status:        domain.WorkflowRunPaused,
		DefinitionRaw: "",
	}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	if err := st.Workflows().UpsertAsk(ctx, domain.WorkflowAsk{
		ID:            askID,
		WorkflowRunID: runID,
		StepID:        stepID,
		StepName:      "gate",
		Status:        domain.WorkflowAskPending,
		Question:      "Proceed?",
	}); err != nil {
		t.Fatalf("UpsertAsk: %v", err)
	}
	if _, err := runner.AnswerAsk(ctx, runID, askID, workflow.AskAnswer{Choice: "anything"}); err == nil {
		t.Fatalf("expected AnswerAsk to fail when persisted workflow metadata cannot be decoded")
	}
}

func TestSignalWakesWaitStepsByRunOrChannel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, nil)
	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	def, err := workflow.Parse([]byte(`
name: signal-wait
inputs:
  env:
    type: string
    required: true
steps:
  - id: external
    type: wait
    channel: published-{{.Inputs.env}}
  - id: finish
    type: shell
    cmd: "printf '%s' {{shellQuote .Steps.external.Value}}"
`), "signal-wait.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	signal := func(addr workflow.SignalAddress, value any) (domain.WorkflowRun, error) {
		wait, err := runner.FindOpenWait(ctx, projectID, addr)
		if err != nil {
			return domain.WorkflowRun{}, err
		}
		return runner.Signal(ctx, wait, value)
	}
	finishOutput := func(runID domain.WorkflowRunID) string {
		detail, ok, err := runner.GetRun(ctx, runID)
		if err != nil || !ok || len(detail.Steps) != 2 {
			t.Fatalf("GetRun %s: ok=%v err=%v detail=%+v", runID, ok, err, detail)
		}
		return detail.Steps[1].Output
	}

	run, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"env": "prod"}, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if run.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected run waiting at external wait, got %s (%s)", run.Status, run.Detail)
	}
	resumed, err := runner.Resume(ctx, run.ID)
	if err != nil || resumed.Status != domain.WorkflowRunWaiting {
		t.Fatalf("resuming without a signal must keep the run waiting, got %s err=%v", resumed.Status, err)
	}
	if _, err := signal(workflow.SignalAddress{Workflow: "signal-wait", Channel: "published-dev"}, "wrong-channel"); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("signal on a channel nobody waits on = %v, want ErrNothingWaiting", err)
	}
	if _, err := signal(workflow.SignalAddress{RunID: run.ID, Wait: "external", Channel: "published-prod"}, "mixed"); err == nil {
		t.Fatal("a signal mixing run and channel addresses was accepted")
	}
	active := run
	active.Status = domain.WorkflowRunRunning
	if err := st.Workflows().UpsertRun(ctx, active); err != nil {
		t.Fatalf("mark run running: %v", err)
	}
	if _, err := signal(workflow.SignalAddress{RunID: run.ID, Wait: "external"}, "while-running"); !errors.Is(err, workflow.ErrRunAlreadyActive) {
		t.Fatalf("signal while the run is running = %v, want ErrRunAlreadyActive", err)
	}
	if _, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: run.ID, Wait: "external"}); err != nil {
		t.Fatalf("a signal rejected while the run was running consumed the wait: %v", err)
	}
	if err := st.Workflows().UpsertRun(ctx, run); err != nil {
		t.Fatalf("restore waiting run: %v", err)
	}

	signalled, err := signal(workflow.SignalAddress{RunID: run.ID, Wait: "external"}, "artifact-1")
	if err != nil || signalled.Status != domain.WorkflowRunCompleted {
		t.Fatalf("signal by run and wait: status=%s err=%v", signalled.Status, err)
	}
	if got := finishOutput(run.ID); got != "artifact-1" {
		t.Fatalf("expected the next step to see the signal value, got %q", got)
	}
	if _, err := signal(workflow.SignalAddress{RunID: run.ID, Wait: "external"}, "artifact-2"); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("second signal to a finished wait = %v, want ErrNothingWaiting", err)
	}

	channelRun, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"env": "prod"}, "")
	if err != nil {
		t.Fatalf("Start channel run: %v", err)
	}
	channelSignal, err := signal(workflow.SignalAddress{Workflow: "signal-wait", Channel: "published-prod"}, "artifact-channel")
	if err != nil || channelSignal.ID != channelRun.ID || channelSignal.Status != domain.WorkflowRunCompleted {
		t.Fatalf("signal by workflow and channel: run=%s status=%s err=%v, want run %s completed", channelSignal.ID, channelSignal.Status, err, channelRun.ID)
	}
	if got := finishOutput(channelRun.ID); got != "artifact-channel" {
		t.Fatalf("expected the channel run to see the signal value, got %q", got)
	}
	if _, err := signal(workflow.SignalAddress{Workflow: "signal-wait", Channel: "published-prod"}, "late"); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("signal with nothing waiting = %v, want ErrNothingWaiting", err)
	}
}

func TestSignalAnswersAskAndWithdrawContinuesUnanswered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, nil)
	projectID := domain.NewProjectID()
	workDir := t.TempDir()
	def, err := workflow.Parse([]byte(`
name: signal-ask
steps:
  - id: gate
    type: ask
    prompt: Ship?
    choices:
      - value: ship
      - value: hold
        require_reason: true
  - id: finish
    type: shell
    cmd: "printf '%s|%s' {{shellQuote .Steps.gate.Choice}} {{shellQuote .Steps.gate.Reason}}"
`), "signal-ask.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	openGate := func() workflow.OpenWait {
		run, err := runner.Start(ctx, def, projectID, workDir, nil, "")
		if err != nil || run.Status != domain.WorkflowRunPaused {
			t.Fatalf("Start: status=%s err=%v", run.Status, err)
		}
		wait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: run.ID, Wait: "gate"})
		if err != nil {
			t.Fatalf("FindOpenWait: %v", err)
		}
		return wait
	}

	answered := openGate()
	if _, err := runner.Signal(ctx, answered, map[string]any{"choice": "hold"}); err == nil {
		t.Fatalf("expected a required-reason choice signal to be rejected")
	}
	if asks, err := runner.ListOpenAsks(ctx, answered.Run.ID); err != nil || len(asks) != 1 {
		t.Fatalf("invalid signal must leave the ask open, got %d err=%v", len(asks), err)
	}
	run, err := runner.Signal(ctx, answered, map[string]any{"choice": "ship"})
	if err != nil || run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("Signal ask: status=%s err=%v", run.Status, err)
	}
	detail, ok, err := runner.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun answered: ok=%v err=%v", ok, err)
	}
	if detail.Asks[0].Status != domain.WorkflowAskAnswered || detail.Steps[1].Output != "ship|" {
		t.Fatalf("unexpected answered detail: asks=%+v finish=%+v", detail.Asks, detail.Steps[1])
	}

	withdrawn := openGate()
	withdrawnRun, err := runner.Withdraw(ctx, withdrawn, "release window passed")
	if err != nil || withdrawnRun.Status != domain.WorkflowRunCompleted {
		t.Fatalf("Withdraw: status=%s err=%v", withdrawnRun.Status, err)
	}
	withdrawnDetail, ok, err := runner.GetRun(ctx, withdrawnRun.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun withdrawn: ok=%v err=%v", ok, err)
	}
	if withdrawnDetail.Asks[0].Status != domain.WorkflowAskWithdrawn || withdrawnDetail.Asks[0].Reason != "release window passed" {
		t.Fatalf("unexpected withdrawn ask: %+v", withdrawnDetail.Asks[0])
	}
	if withdrawnDetail.Steps[1].Output != "|release window passed" {
		t.Fatalf("expected withdrawn gate to continue with an empty choice, got %+v", withdrawnDetail.Steps[1])
	}
	if _, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: withdrawnRun.ID, Wait: "gate"}); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("withdrawn question must no longer be open, got %v", err)
	}
}
