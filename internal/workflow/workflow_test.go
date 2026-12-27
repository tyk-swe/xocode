package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/workflow"
	"modernc.org/sqlite"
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
	check.NoError(t, err, "open test store")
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
		check.NoError(t, err, "expected valid workflow, got error")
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
		check.NoError(t, err, "ResolveInputs failed")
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
		check.NoError(t, os.MkdirAll(globalWfDir, 0o755))
		check.NoError(t, os.MkdirAll(projWfDir, 0o755))
		check.NoError(t, os.MkdirAll(filepath.Join(globalWfDir, "helpers"), 0o755))
		check.NoError(t, os.WriteFile(filepath.Join(globalWfDir, ".ignored.yaml"), []byte("not: valid: yaml: ["), 0o644))

		globalShared := "name: shared\nversion: 1\ndescription: global\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo global\n"
		globalOnly := "name: global-only\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo only\n"
		projOverride := "name: shared\nversion: 2\ndescription: project\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo project\n"

		check.NoError(t, os.WriteFile(filepath.Join(globalWfDir, "shared.yaml"), []byte(globalShared), 0o644))
		check.NoError(t, os.WriteFile(filepath.Join(globalWfDir, "global.yml"), []byte(globalOnly), 0o644))
		check.NoError(t, os.WriteFile(filepath.Join(projWfDir, "shared.yml"), []byte(projOverride), 0o644))

		defs, err := workflow.Discover(homeDir, projDir)
		check.NoError(t, err, "Discover failed")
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
	check.NoError(t, os.MkdirAll(wfDir, 0o755))
	trusted := filepath.Join(wfDir, "deploy.yaml")
	check.NoError(t, os.WriteFile(trusted, []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo trusted\n"), 0o644))
	cwd := t.TempDir()
	check.NoError(t, os.WriteFile(filepath.Join(cwd, "deploy"), []byte("name: deploy\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo shadow\n"), 0o644))
	t.Chdir(cwd)

	found, ok, err := workflow.FindByNameOrPath(homeDir, "", "deploy")
	if err != nil || !ok || found.SourcePath != trusted {
		t.Fatalf("FindByNameOrPath should return the discovered workflow at %s, got ok=%v err=%v source=%q", trusted, ok, err, found.SourcePath)
	}
}

func TestFindByNameOrAllowedPathConfinesPathsToWorkflowDirectories(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	outsideDir := t.TempDir()

	homeWfDir := filepath.Join(homeDir, "workflows")
	projWfDir := filepath.Join(projDir, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(homeWfDir, 0o755))
	check.NoError(t, os.MkdirAll(projWfDir, 0o755))

	homeWfPath := filepath.Join(homeWfDir, "global.yml")
	projWfPath := filepath.Join(projWfDir, "local.yaml")
	outsidePath := filepath.Join(outsideDir, "secret.yaml")
	workspaceRootPath := filepath.Join(projDir, "root.yaml")

	check.NoError(t, os.WriteFile(homeWfPath, []byte("name: global-wf\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo global\n"), 0o644))
	check.NoError(t, os.WriteFile(projWfPath, []byte("name: local-wf\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo local\n"), 0o644))
	check.NoError(t, os.WriteFile(outsidePath, []byte("name: secret-wf\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo CANARY_SECRET\n"), 0o644))
	check.NoError(t, os.WriteFile(workspaceRootPath, []byte("name: root-wf\nsteps:\n  - id: s1\n    type: shell\n    cmd: echo root\n"), 0o644))

	if def, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, "local-wf"); err != nil || !ok || def.Name != "local-wf" {
		t.Fatalf("name lookup failed: ok=%v err=%v def=%+v", ok, err, def)
	}
	if def, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, projWfPath); err != nil || !ok || def.Name != "local-wf" {
		t.Fatalf("project workflow absolute path failed: ok=%v err=%v def=%+v", ok, err, def)
	}
	if def, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, filepath.Join(".xocode", "workflows", "local.yaml")); err != nil || !ok || def.Name != "local-wf" {
		t.Fatalf("project workflow relative path failed: ok=%v err=%v def=%+v", ok, err, def)
	}
	if def, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, homeWfPath); err != nil || !ok || def.Name != "global-wf" {
		t.Fatalf("home workflow absolute path failed: ok=%v err=%v def=%+v", ok, err, def)
	}

	if runtime.GOOS != "windows" {
		insideLink := filepath.Join(projWfDir, "alias.yaml")
		check.NoError(t, os.Symlink(projWfPath, insideLink))
		if def, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, insideLink); err != nil || !ok || def.Name != "local-wf" {
			t.Fatalf("in-bounds symlink failed: ok=%v err=%v def=%+v", ok, err, def)
		}

		escapeLink := filepath.Join(projWfDir, "escape.yaml")
		check.NoError(t, os.Symlink(outsidePath, escapeLink))
		if _, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, escapeLink); err == nil || ok {
			t.Fatalf("expected symlink escape to be rejected, got ok=%v err=%v", ok, err)
		}

		danglingLink := filepath.Join(projWfDir, "dangling.yaml")
		check.NoError(t, os.Symlink(filepath.Join(outsideDir, "missing.yaml"), danglingLink))
		if _, ok, err := workflow.FindByNameOrAllowedPath(homeDir, projDir, danglingLink); err == nil || ok {
			t.Fatalf("expected dangling symlink to be rejected, got ok=%v err=%v", ok, err)
		}
	}

	relOutside, err := filepath.Rel(projDir, outsidePath)
	check.NoError(t, err)

	_, existingOutsideOK, existingOutsideErr := workflow.FindByNameOrAllowedPath(homeDir, projDir, outsidePath)
	_, missingOutsideOK, missingOutsideErr := workflow.FindByNameOrAllowedPath(homeDir, projDir, filepath.Join(outsideDir, "does-not-exist.yaml"))
	if existingOutsideErr == nil || existingOutsideOK || missingOutsideErr == nil || missingOutsideOK {
		t.Fatalf("expected outside paths to be rejected: existing=(%v,%v) missing=(%v,%v)", existingOutsideOK, existingOutsideErr, missingOutsideOK, missingOutsideErr)
	}
	if existingOutsideErr.Error() != missingOutsideErr.Error() {
		t.Fatalf("outside path errors must not disclose existence: existing=%q missing=%q", existingOutsideErr.Error(), missingOutsideErr.Error())
	}

	for _, rejected := range []struct {
		name       string
		home       string
		project    string
		nameOrPath string
	}{
		{"relative traversal", homeDir, projDir, relOutside},
		{"workspace root outside workflows dir", homeDir, projDir, workspaceRootPath},
		{"relative path with empty projectDir", homeDir, "", filepath.Join(".xocode", "workflows", "local.yaml")},
		{"empty home and project dirs", "", "", outsidePath},
		{"nul byte in path", homeDir, projDir, projWfPath + "\x00.yaml"},
	} {
		t.Run(rejected.name, func(t *testing.T) {
			if _, ok, err := workflow.FindByNameOrAllowedPath(rejected.home, rejected.project, rejected.nameOrPath); err == nil || ok {
				t.Fatalf("expected %s to be rejected, got ok=%v err=%v", rejected.name, ok, err)
			}
		})
	}

	t.Chdir(projDir)
	if _, ok, err := workflow.FindByNameOrAllowedPath("", "", filepath.Join(".xocode", "workflows", "local.yaml")); err == nil || ok {
		t.Fatalf("expected empty projectDir not to fall back to cwd, got ok=%v err=%v", ok, err)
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
	check.NoError(t, err, "Parse failed")

	projID := domain.NewProjectID()
	run, err := runner.Start(ctx, def, projID, workDir, map[string]any{"env": "prod"}, "dedupe-1")
	check.NoError(t, err, "Start failed")
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected run paused at ask step, got %s", run.Status)
	}
	if run.Title != "Ship prod" {
		t.Fatalf("unexpected rendered run title: %q", run.Title)
	}

	openAsks, err := runner.ListOpenAsks(ctx, run.ID)
	check.NoError(t, err, "ListOpenAsks failed")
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
	check.NoError(t, err, "deduplicated Start failed")
	if dupRun.ID != run.ID {
		t.Fatalf("expected deduplicated run %s, got %s", run.ID, dupRun.ID)
	}

	stillPaused, err := runner.Resume(ctx, run.ID)
	check.NoError(t, err, "Resume while pending ask failed")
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
	check.NoError(t, err, "AnswerAsk failed")
	if answered.Status != domain.WorkflowAskAnswered || answered.Choice != "approve" || answered.Reason != "looks great" {
		t.Fatalf("unexpected answered ask: %+v", answered)
	}

	completedRun, err := runner.Resume(ctx, run.ID)
	check.NoError(t, err, "Resume failed")
	if completedRun.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run, got %s (detail=%s)", completedRun.Status, completedRun.Detail)
	}

	counterBytes, err := os.ReadFile(counterFile)
	check.NoError(t, err, "read shell counter file")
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
	check.NoError(t, err, "open store 1")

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
	check.NoError(t, err, "Parse failed")

	runner1 := workflow.NewRunner(st1, &fakeAgentRunner{})
	run, err := runner1.Start(ctx, def, domain.NewProjectID(), workDir, map[string]any{"count": 3}, "")
	check.NoError(t, err, "Start failed")
	if run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused at ask_confirm, got %s", run.Status)
	}

	check.NoError(t, st1.Close(), "close store 1")

	st2, err := store.Open(ctx, dbPath)
	check.NoError(t, err, "reopen store 2")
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
	check.NoError(t, st2.Workflows().UpsertRun(ctx, persistedRun), "UpsertRun failed")
	crashedStep := domain.WorkflowStep{
		ID:            domain.NewWorkflowStepID(),
		WorkflowRunID: run.ID,
		Ordinal:       2,
		Name:          "agent_work",
		Kind:          domain.WorkflowStepAgent,
		Status:        domain.WorkflowStepRunning,
		Attempts:      1,
	}
	check.NoError(t, st2.Workflows().UpsertStep(ctx, crashedStep), "UpsertStep failed")

	check.NoError(t, runner2.RecoverOnStartup(ctx), "RecoverOnStartup failed")
	recovered, ok, err := runner2.GetRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("GetRun failed: %v", err)
	}
	if recovered.Run.Status != domain.WorkflowRunPaused || recovered.Steps[2].Status != domain.WorkflowStepFailed || recovered.Steps[0].Status != domain.WorkflowStepCompleted {
		t.Fatalf("expected the interrupted step failed and the run paused, got run=%s steps=%+v", recovered.Run.Status, recovered.Steps)
	}

	resumed, err := runner2.Resume(ctx, run.ID)
	check.NoError(t, err, "Resume after crash failed")
	if resumed.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run after crash recovery, got %s (%s)", resumed.Status, resumed.Detail)
	}

	marker, err := os.ReadFile(step1Marker)
	check.NoError(t, err, "read step1 marker")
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
	check.NoError(t, err)
	run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), map[string]any{"supplied": supplied}, "")
	check.NoError(t, err)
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
	check.NoError(t, st.Workflows().UpsertRun(ctx, savedRun))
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
	check.NoError(t, err, "Parse failed")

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

	check.NoError(t, os.WriteFile(gateFile, []byte("ok"), 0o644))

	resumed, err := runner.Resume(ctx, run.ID)
	check.NoError(t, err, "Resume failed")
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

func TestAgentRetryDoesNotPublishTheFailedAttemptsOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)
	for _, retries := range []int{1, math.MaxInt} {
		var attempts atomic.Int32
		agent := &fakeAgentRunner{handler: func(_ context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if attempts.Add(1) == 1 {
				return workflow.AgentStepResult{ThreadID: req.ThreadID, Output: "partial", Result: "failed"}, errors.New("interrupted")
			}
			return workflow.AgentStepResult{ThreadID: req.ThreadID}, nil
		}}
		runner := workflow.NewRunner(st, agent)
		def := workflow.Definition{Name: "retry", Steps: []workflow.StepSpec{
			{ID: "draft", Type: workflow.StepTypeAgent, Prompt: "Draft notes", Retries: retries},
			{ID: "check", Type: workflow.StepTypeAsk, Title: "Publish [{{.Steps.draft.Output}}]?"},
		}}
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "start")
		detail, ok, err := runner.GetRun(ctx, run.ID)
		if err != nil || !ok || len(detail.Asks) != 1 || detail.Asks[0].Question != "Publish []?" ||
			detail.Steps[0].Attempts != 2 || detail.Steps[0].Result != nil {
			t.Errorf("after retry with limit %d: steps=%+v asks=%+v err=%v", retries, detail.Steps, detail.Asks, err)
		}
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
		check.NoError(t, err, "Parse failed")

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
		check.NoError(t, err, "Cancel failed")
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
		check.NoError(t, err, "Parse failed")

		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "Start failed")

		cancelled, err := runner.Cancel(ctx, run.ID, "no longer needed")
		check.NoError(t, err, "Cancel failed")
		if cancelled.Status != domain.WorkflowRunCancelled {
			t.Fatalf("expected cancelled run, got %s", cancelled.Status)
		}

		openAsks, err := runner.ListOpenAsks(ctx, run.ID)
		check.NoError(t, err, "ListOpenAsks failed")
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
		check.NoError(t, err, "Parse failed")

		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "Start failed")
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %d (err=%v)", len(asks), err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "fast"}); err != nil {
			t.Fatalf("AnswerAsk failed: %v", err)
		}

		doneRun, err := runner.Resume(ctx, run.ID)
		check.NoError(t, err, "Resume failed")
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

	t.Run("concurrency limit queues excess simultaneous runs in FIFO order", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		agent := &fakeAgentRunner{
			handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
				select {
				case <-started:
				default:
					close(started)
				}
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
		check.NoError(t, err, "Parse failed")

		errCh := make(chan error, 1)
		go func() {
			_, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
			errCh <- err
		}()

		<-started
		queuedRun, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "queued Start failed")
		if queuedRun.Status != domain.WorkflowRunPending {
			t.Fatalf("expected excess run to be queued as pending, got %s", queuedRun.Status)
		}
		close(release)
		check.NoError(t, <-errCh, "first run failed")

		deadline := time.Now().Add(5 * time.Second)
		for {
			detail, ok, err := runner.GetRun(ctx, queuedRun.ID)
			check.NoError(t, err, "GetRun queued")
			if ok && detail.Run.Status == domain.WorkflowRunCompleted {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("queued run did not drain to completed, status=%s", detail.Run.Status)
			}
			time.Sleep(10 * time.Millisecond)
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
		check.NoError(t, err, "Parse failed")
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "Start failed")
		asks, err := runner.ListOpenAsks(ctx, run.ID)
		if err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %d (err=%v)", len(asks), err)
		}
		if _, err := runner.AnswerAsk(ctx, run.ID, asks[0].ID, workflow.AskAnswer{Choice: "hold", Reason: "not ready"}); err != nil {
			t.Fatalf("AnswerAsk failed: %v", err)
		}
		stopped, err := runner.Resume(ctx, run.ID)
		check.NoError(t, err, "Resume failed")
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
		check.NoError(t, err, "Parse failed")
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
		check.NoError(t, err, "Parse failed")
		payload := fmt.Sprintf("hello'; touch %s; echo 'world", pwned)
		run, err := runner.Start(ctx, def, domain.NewProjectID(), workDir, map[string]any{"note": payload}, "")
		check.NoError(t, err, "Start failed")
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
		check.NoError(t, err, "Parse")
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "Start")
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
		check.NoError(t, st.Workflows().UpsertAsk(ctx, stillPending), "UpsertAsk pending")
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
		check.NoError(t, err, "Parse")
		run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
		check.NoError(t, err, "Start")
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
		check.NoError(t, <-errCh, "first Resume failed")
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
	check.NoError(t, err, "Parse")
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
	check.NoError(t, err, "Parse")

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
	check.NoError(t, err, "Resume after parent ctx cancel failed")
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
	check.NoError(t, err, "Parse")

	caller, hangUp := context.WithCancel(context.Background())
	run, err := runner.StartInBackground(caller, def, domain.NewProjectID(), t.TempDir(), map[string]any{"body": "push"}, "")
	check.NoError(t, err, "StartInBackground")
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
		check.NoError(t, err)
		def, err := workflow.Parse([]byte(`
name: owner-dies
steps:
  - id: slow
    type: shell
    cmd: "echo $$ > pid.tmp && mv pid.tmp pid && sleep 60"
`), "owner-dies.yaml")
		check.NoError(t, err)
		_, err = workflow.NewRunner(st, nil).Start(t.Context(), def, "", dir, nil, "")
		t.Fatalf("the owner should be killed before the step ends, got %v", err)
	}
	t.Parallel()
	dir := t.TempDir()
	owner := exec.Command(os.Args[0], "-test.run=^TestShellStepStopsWhenTheProcessRunningItDies$")
	owner.Env = append(os.Environ(), "XOCODE_TEST_SHELL_OWNER_DIR="+dir)
	check.NoError(t, owner.Start())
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
	check.NoError(t, owner.Process.Kill())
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
	check.NoError(t, err, "Parse")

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
	check.NoError(t, err, "Start")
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
	queuedCross, err := runner2.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
	check.NoError(t, err, "cross-runner Start over concurrency limit")
	if queuedCross.Status != domain.WorkflowRunPending {
		t.Fatalf("cross-runner Start over concurrency limit status = %s, want pending", queuedCross.Status)
	}
	_, err = runner2.Cancel(ctx, queuedCross.ID, "cleanup")
	check.NoError(t, err, "cancel queued cross-runner run")

	close(release)
	check.NoError(t, <-done1, "runner1 Resume")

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
		check.NoError(t, err, "Start race run")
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
	check.NoError(t, err, "Parse intDef")
	if inputs, err := workflow.ResolveInputs(intDef, map[string]any{"n": json.Number("1.25e2")}); err != nil || inputs["n"] != 125 {
		t.Fatalf("integer in exponent notation: %v err=%v", inputs, err)
	}
	for _, bad := range []any{uint64(math.MaxUint64), float64(math.MaxInt), 1e30, -1e30, json.Number("1.00000000000000001")} {
		if _, err := workflow.ResolveInputs(intDef, map[string]any{"n": bad}); err == nil {
			t.Fatalf("expected ResolveInputs to reject invalid integer %v (%T)", bad, bad)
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
	check.NoError(t, err, "Parse")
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
	check.NoError(t, err, "Start")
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
	check.NoError(t, st.Workflows().UpsertRun(ctx, active), "mark run running")
	if _, err := signal(workflow.SignalAddress{RunID: run.ID, Wait: "external"}, "while-running"); !errors.Is(err, workflow.ErrRunAlreadyActive) {
		t.Fatalf("signal while the run is running = %v, want ErrRunAlreadyActive", err)
	}
	if _, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: run.ID, Wait: "external"}); err != nil {
		t.Fatalf("a signal rejected while the run was running consumed the wait: %v", err)
	}
	check.NoError(t, st.Workflows().UpsertRun(ctx, run), "restore waiting run")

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
	check.NoError(t, err, "Start channel run")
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
	check.NoError(t, err, "Parse")
	openGate := func() workflow.OpenWait {
		run, err := runner.Start(ctx, def, projectID, workDir, nil, "")
		if err != nil || run.Status != domain.WorkflowRunPaused {
			t.Fatalf("Start: status=%s err=%v", run.Status, err)
		}
		wait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: run.ID, Wait: "gate"})
		check.NoError(t, err, "FindOpenWait")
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

func TestWhenRejectsUnsupportedComparisonOperators(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{
		"{{.Inputs.count}} > 10",
		"{{.Inputs.count}} < 10",
		"{{.Inputs.count}} >= 10",
		"{{.Inputs.count}} <= 10",
		"{{.Inputs.mode}} === prod",
		"{{.Inputs.mode}} !== dev",
	} {
		raw := fmt.Sprintf("name: bad-when\ninputs:\n  count:\n    default: 1\n  mode:\n    default: dev\nsteps:\n  - id: run\n    type: shell\n    when: %q\n    cmd: echo hi\n", expr)
		if _, err := workflow.Parse([]byte(raw), "bad.yaml"); err == nil {
			t.Errorf("Parse(%q) succeeded, want unsupported operator error", expr)
		}
		if _, err := workflow.EvalWhen(expr, workflow.TemplateContext{Inputs: map[string]any{"count": 1, "mode": "dev"}}); err == nil {
			t.Errorf("EvalWhen(%q) succeeded, want unsupported operator error", expr)
		}
	}

	okYAML := `name: good-when
inputs:
  count:
    type: number
    default: 1
  op:
    default: ">"
steps:
  - id: template_gt
    type: shell
    when: "{{gt .Inputs.count 10}}"
    cmd: echo hi
  - id: quoted_gt
    type: shell
    when: "{{.Inputs.op}} == '>'"
    cmd: echo hi
`
	def, err := workflow.Parse([]byte(okYAML), "good.yaml")
	check.NoError(t, err, "Parse valid template and quoted >")
	gotFalse, err := workflow.EvalWhen(def.Steps[0].When, workflow.TemplateContext{Inputs: map[string]any{"count": 1}})
	check.NoError(t, err, "EvalWhen template_gt")
	if gotFalse {
		t.Fatal("expected {{gt .Inputs.count 10}} with count=1 to evaluate false")
	}
	gotTrue, err := workflow.EvalWhen(def.Steps[1].When, workflow.TemplateContext{Inputs: map[string]any{"op": ">"}})
	check.NoError(t, err, "EvalWhen quoted_gt")
	if !gotTrue {
		t.Fatal("expected quoted '>' equality to evaluate true")
	}
}

func TestAskChoiceRejectsUnknownYAMLField(t *testing.T) {
	t.Parallel()
	badYAML := `name: typo-choice
steps:
  - id: gate
    type: ask
    prompt: Approve?
    choices:
      - value: reject
        requires_reason: true
`
	_, err := workflow.Parse([]byte(badYAML), "typo.yaml")
	if err == nil || !strings.Contains(err.Error(), "requires_reason") {
		t.Fatalf("Parse with misspelled requires_reason = %v, want unknown field error", err)
	}
}

func TestChannelSignalWakesLongestWaitingStepNotEarliestStartedRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)
	workDir := t.TempDir()
	runner := workflow.NewRunner(st, nil)
	projectID := domain.ProjectID("proj-test")
	startedFile := filepath.Join(workDir, "started-a")
	gateFile := filepath.Join(workDir, "release-a")

	defA, err := workflow.Parse([]byte(fmt.Sprintf(`name: release
concurrency: 2
steps:
  - id: prep
    type: shell
    cmd: "touch %s; while [ ! -f %s ]; do sleep 0.01; done"
  - id: gate
    type: wait
    channel: deploy
`, startedFile, gateFile)), "a.yaml")
	check.NoError(t, err, "Parse defA")
	defB, err := workflow.Parse([]byte(`name: release
concurrency: 2
steps:
  - id: gate
    type: wait
    channel: deploy
`), "b.yaml")
	check.NoError(t, err, "Parse defB")

	type startRes struct {
		run domain.WorkflowRun
		err error
	}
	runACh := make(chan startRes, 1)
	go func() {
		r, startErr := runner.Start(ctx, defA, projectID, workDir, nil, "")
		runACh <- startRes{run: r, err: startErr}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, statErr := os.Stat(startedFile); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for runA prep step to start")
		}
		time.Sleep(5 * time.Millisecond)
	}

	runB, err := runner.Start(ctx, defB, projectID, workDir, nil, "")
	check.NoError(t, err, "Start runB")
	if runB.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected runB waiting immediately, got %s", runB.Status)
	}
	check.NoError(t, os.WriteFile(gateFile, []byte("go"), 0o600), "release runA gate")

	resA := <-runACh
	check.NoError(t, resA.err, "Start runA")
	runA := resA.run
	if runA.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected runA waiting, got %s", runA.Status)
	}
	if !runA.StartedAt.Before(runB.StartedAt) {
		t.Fatalf("expected runA started before runB: A=%v B=%v", runA.StartedAt, runB.StartedAt)
	}

	wait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{Workflow: "release", Channel: "deploy"})
	check.NoError(t, err, "FindOpenWait")
	if wait.Run.ID != runB.ID {
		t.Fatalf("FindOpenWait woke run %s (started %v), want longest-waiting runB %s", wait.Run.ID, wait.Run.StartedAt, runB.ID)
	}
}

func TestWaitAndAskTimeoutSweepExpiresDeadlines(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)
	workDir := t.TempDir()
	start := time.Now().UTC()
	var elapsed atomic.Int64
	runner := workflow.NewRunner(st, nil, workflow.WithClock(func() time.Time { return start.Add(time.Duration(elapsed.Load())) }))
	projectID := domain.ProjectID("proj-test")

	waitDef, err := workflow.Parse([]byte(`name: wait-timeout
concurrency: 4
steps:
  - id: gate
    type: wait
    channel: ready
    timeout: 40ms
`), "wait.yaml")
	check.NoError(t, err, "Parse waitDef")
	longWaitDef, err := workflow.Parse([]byte(`name: wait-timeout
concurrency: 4
steps:
  - id: gate
    type: wait
    channel: ready
    timeout: 5s
`), "long-wait.yaml")
	check.NoError(t, err, "Parse longWaitDef")
	askDef, err := workflow.Parse([]byte(`name: ask-timeout
concurrency: 2
steps:
  - id: approve
    type: ask
    prompt: Approve?
    choices: [yes, no]
    timeout: 40ms
`), "ask.yaml")
	check.NoError(t, err, "Parse askDef")

	openRun, err := runner.Start(ctx, longWaitDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start openRun")
	beforeResume, ok, err := runner.GetRun(ctx, openRun.ID)
	check.NoError(t, err, "GetRun openRun before Resume")
	if !ok || beforeResume.Steps[0].WaitOpenedAt == nil || beforeResume.Steps[0].WaitDeadline == nil {
		t.Fatalf("open wait missing WaitOpenedAt/WaitDeadline: %+v", beforeResume.Steps)
	}
	resumedOpen, err := runner.Resume(ctx, openRun.ID)
	check.NoError(t, err, "Resume open wait")
	if resumedOpen.Status != domain.WorkflowRunWaiting {
		t.Fatalf("resuming non-expired wait = %s, want waiting", resumedOpen.Status)
	}
	afterResume, ok, err := runner.GetRun(ctx, openRun.ID)
	check.NoError(t, err, "GetRun openRun after Resume")
	if !ok || afterResume.Steps[0].Attempts != beforeResume.Steps[0].Attempts ||
		!afterResume.Steps[0].WaitOpenedAt.Equal(*beforeResume.Steps[0].WaitOpenedAt) ||
		!afterResume.Steps[0].WaitDeadline.Equal(*beforeResume.Steps[0].WaitDeadline) {
		t.Fatalf("Resume must preserve wait attempts/openedAt/deadline: before=%+v after=%+v", beforeResume.Steps[0], afterResume.Steps[0])
	}

	waitRun, err := runner.Start(ctx, waitDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start waitRun")
	cachedWait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: waitRun.ID, Wait: "gate"})
	check.NoError(t, err, "FindOpenWait before expiry")

	askRun, err := runner.Start(ctx, askDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start askRun")
	openAsks, err := runner.ListOpenAsks(ctx, askRun.ID)
	check.NoError(t, err, "ListOpenAsks")
	if len(openAsks) != 1 {
		t.Fatalf("expected 1 open ask, got %d", len(openAsks))
	}

	expiredResumeRun, err := runner.Start(ctx, waitDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start expiredResumeRun")

	elapsed.Add(int64(60 * time.Millisecond))

	if _, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: waitRun.ID, Wait: "gate"}); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("expired wait must be rejected by FindOpenWait before sweep, got %v", err)
	}
	if _, err := runner.Signal(ctx, cachedWait, "late"); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("expired wait must reject Signal before sweep, got %v", err)
	}
	channelMatch, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{Workflow: "wait-timeout", Channel: "ready"})
	check.NoError(t, err, "FindOpenWait channel skips expired waits")
	if channelMatch.Run.ID != openRun.ID {
		t.Fatalf("channel lookup returned %s, want non-expired %s", channelMatch.Run.ID, openRun.ID)
	}
	if _, err := runner.AnswerAsk(ctx, askRun.ID, openAsks[0].ID, workflow.AskAnswer{Choice: "yes"}); !errors.Is(err, workflow.ErrAskNotPending) {
		t.Fatalf("expired ask must reject AnswerAsk before sweep, got %v", err)
	}
	if resumedExpired, err := runner.Resume(ctx, expiredResumeRun.ID); !errors.Is(err, workflow.ErrStepFailed) || resumedExpired.Status != domain.WorkflowRunPaused {
		t.Fatalf("resuming expired wait = (%s, %v), want (paused, ErrStepFailed)", resumedExpired.Status, err)
	}

	check.NoError(t, runner.SweepTimeouts(ctx), "SweepTimeouts")

	waitDetail, ok, err := runner.GetRun(ctx, waitRun.ID)
	check.NoError(t, err, "GetRun waitRun")
	if !ok || waitDetail.Run.Status != domain.WorkflowRunPaused || waitDetail.Steps[0].Status != domain.WorkflowStepFailed {
		t.Fatalf("expired wait should fail step and pause run, got run=%s step=%s", waitDetail.Run.Status, waitDetail.Steps[0].Status)
	}
	if _, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: waitRun.ID, Wait: "gate"}); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("expired wait must no longer be open, got %v", err)
	}

	askDetail, ok, err := runner.GetRun(ctx, askRun.ID)
	check.NoError(t, err, "GetRun askRun")
	if !ok || askDetail.Run.Status != domain.WorkflowRunPaused || askDetail.Steps[0].Status != domain.WorkflowStepFailed || askDetail.Asks[0].Status != domain.WorkflowAskCancelled {
		t.Fatalf("expired ask should cancel ask, fail step, and pause run, got run=%s step=%s ask=%s", askDetail.Run.Status, askDetail.Steps[0].Status, askDetail.Asks[0].Status)
	}

	reopened, err := runner.Resume(ctx, waitRun.ID)
	check.NoError(t, err, "Resume swept waitRun")
	if reopened.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected swept waitRun to reopen waiting, got %s", reopened.Status)
	}
	if _, err := runner.Signal(ctx, cachedWait, "stale-attempt"); !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("stale cached OpenWait from previous attempt must not satisfy reopened wait, got %v", err)
	}
	reopenedDetail, ok, err := runner.GetRun(ctx, waitRun.ID)
	check.NoError(t, err, "GetRun reopened waitRun")
	if !ok || reopenedDetail.Run.Status != domain.WorkflowRunWaiting || reopenedDetail.Steps[0].Status != domain.WorkflowStepWaiting || reopenedDetail.Steps[0].EndedAt != nil {
		t.Fatalf("reopened wait must remain waiting with nil EndedAt, got run=%s step=%+v", reopenedDetail.Run.Status, reopenedDetail.Steps[0])
	}

	reopenedAskRun, err := runner.Resume(ctx, askRun.ID)
	check.NoError(t, err, "Resume swept askRun")
	if reopenedAskRun.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected swept askRun to reopen paused, got %s", reopenedAskRun.Status)
	}
	reopenedAskDetail, ok, err := runner.GetRun(ctx, askRun.ID)
	check.NoError(t, err, "GetRun reopened askRun")
	if !ok || reopenedAskDetail.Steps[0].Status != domain.WorkflowStepWaiting || reopenedAskDetail.Steps[0].EndedAt != nil {
		t.Fatalf("reopened ask must have waiting status and nil EndedAt, got %+v", reopenedAskDetail.Steps[0])
	}

	expiredAskResumeRun, err := runner.Start(ctx, askDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start expiredAskResumeRun")
	elapsed.Add(int64(60 * time.Millisecond))
	if resAsk, err := runner.Resume(ctx, expiredAskResumeRun.ID); !errors.Is(err, workflow.ErrStepFailed) || resAsk.Status != domain.WorkflowRunPaused {
		t.Fatalf("resuming expired ask = (%s, %v), want (paused, ErrStepFailed)", resAsk.Status, err)
	}
	expiredAskDetail, ok, err := runner.GetRun(ctx, expiredAskResumeRun.ID)
	check.NoError(t, err, "GetRun expiredAskResumeRun")
	if !ok || expiredAskDetail.Steps[0].Status != domain.WorkflowStepFailed || expiredAskDetail.Asks[0].Status != domain.WorkflowAskCancelled {
		t.Fatalf("resuming expired ask must atomically cancel ask and fail step, got step=%s ask=%s", expiredAskDetail.Steps[0].Status, expiredAskDetail.Asks[0].Status)
	}

	raceAskDef, err := workflow.Parse([]byte(`name: ask-answer-expiry-race
concurrency: 4
steps:
  - id: approve
    type: ask
    prompt: Approve?
    choices: [yes, no]
    timeout: 1m
  - id: finish
    type: shell
    cmd: "printf '%s|%s' {{shellQuote .Steps.approve.Choice}} {{shellQuote .Steps.approve.Reason}}"
`), "ask-race.yaml")
	check.NoError(t, err, "Parse raceAskDef")

	runConcurrentAskExpiryCase := func(t *testing.T, withdraw, expire bool) {
		t.Helper()
		t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		settledAt := t0.Add(10 * time.Second)
		var clockMu sync.Mutex
		curTime := t0
		var injected bool
		var injectErr error
		var onResume func()
		var approveCompletedEvents atomic.Int32

		raceRunner := workflow.NewRunner(
			st,
			nil,
			workflow.WithClock(func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			}),
			workflow.WithOnEvent(func(ev workflow.Event) {
				if ev.Type == workflow.EventStepCompleted && ev.Step != nil && ev.Step.Name == "approve" {
					approveCompletedEvents.Add(1)
				}
				if ev.Type == workflow.EventRunResumed && onResume != nil {
					fn := onResume
					onResume = nil
					fn()
				}
			}),
		)

		raceRun, err := raceRunner.Start(ctx, raceAskDef, projectID, workDir, nil, "")
		check.NoError(t, err, "Start raceRun")
		raceAsks, err := raceRunner.ListOpenAsks(ctx, raceRun.ID)
		check.NoError(t, err, "ListOpenAsks raceRun")
		if len(raceAsks) != 1 {
			t.Fatalf("expected 1 open ask, got %d", len(raceAsks))
		}
		openWait, err := raceRunner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: raceRun.ID, Wait: "approve"})
		check.NoError(t, err, "FindOpenWait raceRun")

		onResume = func() {
			clockMu.Lock()
			curTime = settledAt
			clockMu.Unlock()
			if withdraw {
				_, withdrawErr := raceRunner.Withdraw(ctx, openWait, "withdrawn-in-race")
				if withdrawErr != nil && !errors.Is(withdrawErr, workflow.ErrRunAlreadyActive) {
					injectErr = withdrawErr
				}
			} else {
				_, injectErr = raceRunner.AnswerAsk(ctx, raceRun.ID, raceAsks[0].ID, workflow.AskAnswer{Choice: "yes", Reason: "approved-in-race"})
			}
			clockMu.Lock()
			if expire {
				curTime = t0.Add(2 * time.Minute)
			} else {
				curTime = t0.Add(20 * time.Second)
			}
			injected = true
			clockMu.Unlock()
		}

		resumed, err := raceRunner.Resume(ctx, raceRun.ID)
		check.NoError(t, err, "Resume during concurrent settlement")
		if !injected || injectErr != nil {
			t.Fatalf("expected deterministic injection to succeed: injected=%v err=%v", injected, injectErr)
		}
		if resumed.Status != domain.WorkflowRunCompleted {
			t.Fatalf("expected completed run after concurrent settlement (withdraw=%v expire=%v), got %s (%s)", withdraw, expire, resumed.Status, resumed.Detail)
		}
		got, ok, err := raceRunner.GetRun(ctx, raceRun.ID)
		check.NoError(t, err, "GetRun raceRun")
		if !ok || len(got.Asks) != 1 {
			t.Fatalf("expected exactly 1 ask (never reopened), got ok=%v asks=%+v", ok, got.Asks)
		}
		if got.Steps[0].EndedAt == nil || !got.Steps[0].EndedAt.Equal(settledAt) {
			t.Fatalf("step completion timestamp overwritten: got %v, want %v", got.Steps[0].EndedAt, settledAt)
		}
		if events := approveCompletedEvents.Load(); events != 1 {
			t.Fatalf("expected exactly 1 EventStepCompleted for approve, got %d", events)
		}
		if withdraw {
			if got.Asks[0].Status != domain.WorkflowAskWithdrawn || got.Steps[1].Output != "|withdrawn-in-race" {
				t.Fatalf("withdrawn ask was overwritten or reopened: ask=%+v finish=%+v", got.Asks[0], got.Steps[1])
			}
			return
		}
		if got.Asks[0].Status != domain.WorkflowAskAnswered || got.Steps[1].Output != "yes|approved-in-race" {
			t.Fatalf("accepted answer was overwritten by timeout cancellation: ask=%+v finish=%+v", got.Asks[0], got.Steps[1])
		}
	}
	runConcurrentAskExpiryCase(t, false, false)
	runConcurrentAskExpiryCase(t, false, true)
	runConcurrentAskExpiryCase(t, true, false)
	runConcurrentAskExpiryCase(t, true, true)

	futureClockRunner := workflow.NewRunner(st, nil, workflow.WithClock(func() time.Time {
		return time.Now().UTC().Add(10 * time.Minute)
	}))

	withdrawnStepWaitingRun, err := runner.Start(ctx, raceAskDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start withdrawnStepWaitingRun")
	withdrawnAsks, err := runner.ListOpenAsks(ctx, withdrawnStepWaitingRun.ID)
	check.NoError(t, err, "ListOpenAsks withdrawnStepWaitingRun")
	withdrawnAsk := withdrawnAsks[0]
	withdrawnAsk.Status = domain.WorkflowAskWithdrawn
	withdrawnAsk.Reason = "withdrawn-before-step-update"
	check.NoError(t, st.Workflows().UpsertAsk(ctx, withdrawnAsk), "UpsertAsk withdrawn")
	check.NoError(t, futureClockRunner.SweepTimeouts(ctx), "SweepTimeouts before resuming withdrawn ask")
	resumedWithdrawn, err := futureClockRunner.Resume(ctx, withdrawnStepWaitingRun.ID)
	check.NoError(t, err, "Resume with settled withdrawn ask and waiting step")
	if resumedWithdrawn.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run from resumeWaitingAsk withdrawn path, got %s", resumedWithdrawn.Status)
	}
	withdrawnDetail, ok, err := runner.GetRun(ctx, withdrawnStepWaitingRun.ID)
	check.NoError(t, err, "GetRun withdrawnStepWaitingRun")
	if !ok || len(withdrawnDetail.Asks) != 1 || withdrawnDetail.Steps[1].Output != "|withdrawn-before-step-update" {
		t.Fatalf("resumeWaitingAsk reopened or mishandled withdrawn ask: asks=%+v steps=%+v", withdrawnDetail.Asks, withdrawnDetail.Steps)
	}

	answeredStepWaitingRun, err := runner.Start(ctx, raceAskDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start answeredStepWaitingRun")
	answeredAsks, err := runner.ListOpenAsks(ctx, answeredStepWaitingRun.ID)
	check.NoError(t, err, "ListOpenAsks answeredStepWaitingRun")
	answeredAsk := answeredAsks[0]
	answeredAsk.Status = domain.WorkflowAskAnswered
	answeredAsk.Choice = "yes"
	answeredAsk.Reason = "answered-before-step-update"
	check.NoError(t, st.Workflows().UpsertAsk(ctx, answeredAsk), "UpsertAsk answered")
	check.NoError(t, futureClockRunner.SweepTimeouts(ctx), "SweepTimeouts before resuming answered ask")
	resumedAnswered, err := futureClockRunner.Resume(ctx, answeredStepWaitingRun.ID)
	check.NoError(t, err, "Resume with settled answered ask and waiting step past deadline")
	if resumedAnswered.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run from resumeWaitingAsk answered path past deadline, got %s", resumedAnswered.Status)
	}
	answeredDetail, ok, err := runner.GetRun(ctx, answeredStepWaitingRun.ID)
	check.NoError(t, err, "GetRun answeredStepWaitingRun")
	if !ok || len(answeredDetail.Asks) != 1 || answeredDetail.Asks[0].Status != domain.WorkflowAskAnswered || answeredDetail.Steps[1].Output != "yes|answered-before-step-update" {
		t.Fatalf("resumeWaitingAsk overwrote or mishandled answered ask past deadline: asks=%+v steps=%+v", answeredDetail.Asks, answeredDetail.Steps)
	}

	txWaitRun, err := runner.Start(ctx, waitDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start txWaitRun")
	txWait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{RunID: txWaitRun.ID, Wait: "gate"})
	check.NoError(t, err, "FindOpenWait txWaitRun")
	txAskRun, err := runner.Start(ctx, askDef, projectID, workDir, nil, "")
	check.NoError(t, err, "Start txAskRun")
	txAsks, err := runner.ListOpenAsks(ctx, txAskRun.ID)
	check.NoError(t, err, "ListOpenAsks txAskRun")

	txHeld := make(chan struct{})
	txRelease := make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- st.WithTx(ctx, func(_ *store.Tx) error {
			close(txHeld)
			<-txRelease
			return nil
		})
	}()
	<-txHeld

	sigErrCh := make(chan error, 1)
	askErrCh := make(chan error, 1)
	go func() {
		_, err := runner.Signal(ctx, txWait, "late-after-tx-lock")
		sigErrCh <- err
	}()
	go func() {
		_, err := runner.AnswerAsk(ctx, txAskRun.ID, txAsks[0].ID, workflow.AskAnswer{Choice: "yes"})
		askErrCh <- err
	}()
	time.Sleep(60 * time.Millisecond)
	elapsed.Add(int64(60 * time.Millisecond))
	close(txRelease)
	check.NoError(t, <-txDone, "holding tx")

	if err := <-sigErrCh; !errors.Is(err, workflow.ErrNothingWaiting) {
		t.Fatalf("Signal delayed across deadline by tx lock must fail with ErrNothingWaiting, got %v", err)
	}
	if err := <-askErrCh; !errors.Is(err, workflow.ErrAskNotPending) {
		t.Fatalf("AnswerAsk delayed across deadline by tx lock must fail with ErrAskNotPending, got %v", err)
	}
}

func TestSubscribeTrackedCountsDroppedWorkflowEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, &fakeAgentRunner{})
	sub := runner.SubscribeTracked(1)
	defer sub.Close()

	def, err := workflow.Parse([]byte(`
name: burst
steps:
  - id: s1
    type: shell
    cmd: "echo 1"
  - id: s2
    type: shell
    cmd: "echo 2"
`), "")
	check.NoError(t, err, "Parse")

	run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), nil, "")
	check.NoError(t, err, "Start")
	if run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run, got %s", run.Status)
	}
	if sub.Dropped() == 0 {
		t.Fatalf("expected unread buffer-1 subscription to count dropped workflow events, got 0")
	}
}

func TestConcurrencyQueueFIFODrainOnCompleteCancelAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	var (
		mu       sync.Mutex
		order    []string
		started1 = make(chan struct{})
		release1 = make(chan struct{})
	)
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if req.Prompt == "job-1" {
				close(started1)
				select {
				case <-release1:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			}
			mu.Lock()
			order = append(order, req.Prompt)
			mu.Unlock()
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	defer func() { _ = runner.Shutdown(ctx) }()

	def, err := workflow.Parse([]byte(`
name: fifo-queue
concurrency: 1
inputs:
  job:
    type: string
    required: true
steps:
  - id: run
    type: agent
    prompt: "{{.Inputs.job}}"
`), "fifo.yaml")
	check.NoError(t, err, "Parse")

	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	done1 := make(chan error, 1)
	go func() {
		_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"job": "job-1"}, "")
		done1 <- err
	}()
	<-started1

	run2, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"job": "job-2"}, "")
	check.NoError(t, err, "Start job-2")
	run3, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"job": "job-3"}, "")
	check.NoError(t, err, "Start job-3")
	if run2.Status != domain.WorkflowRunPending || run3.Status != domain.WorkflowRunPending {
		t.Fatalf("expected queued runs to be pending, got run2=%s run3=%s", run2.Status, run3.Status)
	}

	close(release1)
	check.NoError(t, <-done1, "job-1 completion")

	waitCompleted := func(id domain.WorkflowRunID) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			detail, ok, err := runner.GetRun(ctx, id)
			check.NoError(t, err, "GetRun")
			if ok && detail.Run.Status == domain.WorkflowRunCompleted {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %s did not complete, status=%s", id, detail.Run.Status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitCompleted(run2.ID)
	waitCompleted(run3.ID)

	mu.Lock()
	gotOrder := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(gotOrder, []string{"job-1", "job-2", "job-3"}) {
		t.Fatalf("expected FIFO execution order [job-1 job-2 job-3], got %v", gotOrder)
	}

	// Verify startup recovery drains pending runs after pausing interrupted runs.
	st2, _ := openTestStore(t)
	var recovered []string
	var recMu sync.Mutex
	recRunner := workflow.NewRunner(st2, &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			recMu.Lock()
			recovered = append(recovered, req.Prompt)
			recMu.Unlock()
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	})
	defer func() { _ = recRunner.Shutdown(ctx) }()

	interrupted := domain.WorkflowRun{
		ID:            domain.NewWorkflowRunID(),
		ProjectID:     projectID,
		WorkflowName:  def.Name,
		Status:        domain.WorkflowRunRunning,
		DefinitionRaw: run2.DefinitionRaw,
		Inputs:        map[string]any{"job": "crashed"},
	}
	check.NoError(t, st2.Workflows().UpsertRun(ctx, interrupted), "persist interrupted run")
	p1, err := recRunner.Start(ctx, def, projectID, workDir, map[string]any{"job": "after-crash-1"}, "")
	check.NoError(t, err, "queue p1")
	p2, err := recRunner.Start(ctx, def, projectID, workDir, map[string]any{"job": "after-crash-2"}, "")
	check.NoError(t, err, "queue p2")
	if p1.Status != domain.WorkflowRunPending || p2.Status != domain.WorkflowRunPending {
		t.Fatalf("expected pending runs before crash recovery, got %s %s", p1.Status, p2.Status)
	}

	check.NoError(t, recRunner.RecoverOnStartup(ctx), "RecoverOnStartup")
	paused, found, err := recRunner.GetRun(ctx, interrupted.ID)
	check.NoError(t, err, "read interrupted run")
	if !found || paused.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected interrupted run to be paused, found=%v status=%s", found, paused.Run.Status)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		d1, ok1, _ := recRunner.GetRun(ctx, p1.ID)
		d2, ok2, _ := recRunner.GetRun(ctx, p2.ID)
		if ok1 && ok2 && d1.Run.Status == domain.WorkflowRunCompleted && d2.Run.Status == domain.WorkflowRunCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending runs did not drain on recovery: p1=%s p2=%s", d1.Run.Status, d2.Run.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	recMu.Lock()
	gotRec := slices.Clone(recovered)
	recMu.Unlock()
	if !slices.Equal(gotRec, []string{"after-crash-1", "after-crash-2"}) {
		t.Fatalf("expected FIFO recovery order [after-crash-1 after-crash-2], got %v", gotRec)
	}
}

func TestSignalQueuesWhenConcurrencyFullAndDrainsAutomatically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	started := make(chan struct{})
	release := make(chan struct{})
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if req.Prompt == "blocker" {
				close(started)
				<-release
			}
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	defer func() { _ = runner.Shutdown(ctx) }()

	def, err := workflow.Parse([]byte(`
name: signal-concurrency
concurrency: 1
inputs:
  mode:
    type: string
    required: true
steps:
  - id: hold
    type: wait
    when: '{{eq .Inputs.mode "waiter"}}'
    channel: "ready"
  - id: work
    type: agent
    prompt: "{{.Inputs.mode}}"
`), "signal-concurrency.yaml")
	check.NoError(t, err, "Parse")

	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	waiterRun, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "waiter"}, "")
	check.NoError(t, err, "Start waiter")
	if waiterRun.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected waiter run waiting, got %s", waiterRun.Status)
	}

	blockerDone := make(chan error, 1)
	go func() {
		_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "blocker"}, "")
		blockerDone <- err
	}()
	<-started

	openWait, err := runner.FindOpenWait(ctx, projectID, workflow.SignalAddress{Workflow: "signal-concurrency", Channel: "ready"})
	check.NoError(t, err, "FindOpenWait")

	signaled, err := runner.Signal(ctx, openWait, "go")
	check.NoError(t, err, "Signal while concurrency full must queue instead of failing")
	if signaled.Status != domain.WorkflowRunPending {
		t.Fatalf("expected signaled run to queue as pending, got %s", signaled.Status)
	}

	close(release)
	check.NoError(t, <-blockerDone, "blocker completion")

	deadline := time.Now().Add(5 * time.Second)
	for {
		detail, ok, err := runner.GetRun(ctx, waiterRun.ID)
		check.NoError(t, err, "GetRun waiter")
		if ok && detail.Run.Status == domain.WorkflowRunCompleted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("signaled run did not drain after blocker finished, status=%s", detail.Run.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBufferedChannelSignalPreArrivalDeliveryAndSevenDayExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	runner := workflow.NewRunner(st, nil, workflow.WithClock(clock))
	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	def, err := workflow.Parse([]byte(`
name: buffered-release
steps:
  - id: wait_pkg
    type: wait
    channel: "pkg-ready"
  - id: finish
    type: shell
    cmd: "printf '%s' {{shellQuote .Steps.wait_pkg.Value}}"
`), "buffered.yaml")
	check.NoError(t, err, "Parse")

	res, err := runner.SendSignal(ctx, projectID, workflow.SignalAddress{Workflow: "buffered-release", Channel: "pkg-ready"}, "v1.2.3", workflow.ResumeOptions{SignalID: "sig-1"})
	check.NoError(t, err, "SendSignal pre-arrival")
	if !res.Buffered || res.Duplicate {
		t.Fatalf("expected buffered=true duplicate=false, got %+v", res)
	}

	dupRes, err := runner.SendSignal(ctx, projectID, workflow.SignalAddress{Workflow: "buffered-release", Channel: "pkg-ready"}, "v1.2.3", workflow.ResumeOptions{SignalID: "sig-1"})
	check.NoError(t, err, "SendSignal duplicate")
	if !dupRes.Buffered || !dupRes.Duplicate {
		t.Fatalf("expected duplicate buffered signal, got %+v", dupRes)
	}

	run, err := runner.Start(ctx, def, projectID, workDir, nil, "")
	check.NoError(t, err, "Start with buffered signal")
	if run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected buffered signal to complete wait step immediately, got status=%s", run.Status)
	}
	detail, ok, err := runner.GetRun(ctx, run.ID)
	check.NoError(t, err, "GetRun")
	if !ok || len(detail.Steps) != 2 || detail.Steps[1].Output != "v1.2.3" {
		t.Fatalf("expected downstream step to receive buffered payload v1.2.3, got %+v", detail.Steps)
	}

	// Buffer another signal and expire it after 7 days.
	_, err = runner.SendSignal(ctx, projectID, workflow.SignalAddress{Workflow: "buffered-release", Channel: "pkg-ready"}, "stale-payload", workflow.ResumeOptions{})
	check.NoError(t, err, "SendSignal for expiry test")

	clockMu.Lock()
	now = now.Add(workflow.DefaultSignalBufferTTL + time.Second)
	clockMu.Unlock()

	check.NoError(t, runner.SweepTimeouts(ctx), "SweepTimeouts purges expired buffered signals")

	run2, err := runner.Start(ctx, def, projectID, workDir, nil, "")
	check.NoError(t, err, "Start after expiry")
	if run2.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected expired buffered signal to be purged so run waits, got %s", run2.Status)
	}
}

func TestStepPoolLeasesContentionAndCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
		firstIn  = make(chan struct{})
		release  = make(chan struct{})
	)
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			if req.Prompt == "fail" {
				return workflow.AgentStepResult{}, errors.New("boom")
			}
			if req.Prompt == "first" {
				close(firstIn)
				select {
				case <-release:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			}
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	defer func() { _ = runner.Shutdown(ctx) }()

	def, err := workflow.Parse([]byte(`
name: pooled-wf
pools:
  deploy: 1
inputs:
  mode:
    type: string
    default: "first"
steps:
  - id: work
    type: agent
    pool: deploy
    prompt: "{{.Inputs.mode}}"
`), "pooled.yaml")
	check.NoError(t, err, "Parse pooled workflow")

	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() {
		_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "first"}, "")
		done1 <- err
	}()
	<-firstIn

	go func() {
		_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "second"}, "")
		done2 <- err
	}()

	time.Sleep(50 * time.Millisecond)
	if count, err := st.Workflows().CountPoolLeases(ctx, "deploy"); err != nil || count != 1 {
		t.Fatalf("expected 1 active pool lease while blocked, got count=%d err=%v", count, err)
	}
	close(release)
	check.NoError(t, <-done1, "first pooled run")
	check.NoError(t, <-done2, "second pooled run")
	if maxSeen.Load() != 1 {
		t.Fatalf("pool concurrency violated: max simultaneous steps = %d, want 1", maxSeen.Load())
	}
	if count, err := st.Workflows().CountPoolLeases(ctx, "deploy"); err != nil || count != 0 {
		t.Fatalf("expected 0 leases after completion, got count=%d err=%v", count, err)
	}

	// Failure releases lease.
	if _, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "fail"}, ""); err == nil {
		t.Fatal("expected failure run to error")
	}
	if count, err := st.Workflows().CountPoolLeases(ctx, "deploy"); err != nil || count != 0 {
		t.Fatalf("expected 0 leases after failure, got count=%d err=%v", count, err)
	}

	// Crash recovery releases stale leases.
	staleRun := domain.WorkflowRun{
		ID:           domain.NewWorkflowRunID(),
		ProjectID:    projectID,
		WorkflowName: "pooled-wf",
		Status:       domain.WorkflowRunRunning,
		StartedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	check.NoError(t, st.Workflows().UpsertRun(ctx, staleRun), "seed stale run")
	acquired, err := st.Workflows().AcquirePoolLease(ctx, "stale-lease", "deploy", 1, staleRun.ID, domain.NewWorkflowStepID(), time.Now().UTC())
	check.NoError(t, err, "seed stale lease")
	if !acquired {
		t.Fatal("expected stale lease to acquire")
	}
	check.NoError(t, runner.RecoverOnStartup(ctx), "RecoverOnStartup")
	if count, err := st.Workflows().CountPoolLeases(ctx, "deploy"); err != nil || count != 0 {
		t.Fatalf("expected RecoverOnStartup to clear stale pool leases, got count=%d err=%v", count, err)
	}
}

func TestStepPoolWaitEmitsZeroIdleSQLiteQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)

	firstIn := make(chan struct{})
	release := make(chan struct{})
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if req.Prompt == "holder" {
				close(firstIn)
				select {
				case <-release:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			}
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	defer func() { _ = runner.Shutdown(ctx) }()

	def, err := workflow.Parse([]byte(`
name: pooled-zero-poll
pools:
  deploy: 1
inputs:
  mode:
    type: string
    default: "waiter"
steps:
  - id: work
    type: agent
    pool: deploy
    prompt: "{{.Inputs.mode}}"
`), "pooled-zero-poll.yaml")
	check.NoError(t, err, "Parse")

	var txBegins atomic.Int64
	var poolReads atomic.Int64
	var sqlWrites atomic.Int64
	registerQueryCounter(t, st, func(action sqlite.AuthorizerActionCode, arg1, _ string) {
		switch action {
		case sqlite.AuthTransaction:
			if arg1 == "BEGIN" {
				txBegins.Add(1)
			}
		case sqlite.AuthRead:
			if arg1 == "workflow_pool_leases" {
				poolReads.Add(1)
			}
		case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
			sqlWrites.Add(1)
		}
	})

	projectID := domain.NewProjectID()
	workDir := t.TempDir()
	const waiterCount = 5

	doneCh := make(chan error, waiterCount+1)
	go func() {
		_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "holder"}, "")
		doneCh <- err
	}()
	<-firstIn

	beforeWaiters := poolReads.Load()
	for range waiterCount {
		go func() {
			_, err := runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "waiter"}, "")
			doneCh <- err
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for poolReads.Load() < beforeWaiters+waiterCount {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d pool waiters to block (reads=%d)", waiterCount, poolReads.Load()-beforeWaiters)
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)

	txBegins.Store(0)
	poolReads.Store(0)
	sqlWrites.Store(0)

	time.Sleep(250 * time.Millisecond)

	if got := txBegins.Load(); got != 0 {
		t.Fatalf("expected 0 SQLite transactions while %d steps wait on full pool, got %d", waiterCount, got)
	}
	if got := poolReads.Load(); got != 0 {
		t.Fatalf("expected 0 workflow_pool_leases reads while %d steps wait on full pool, got %d", waiterCount, got)
	}
	if got := sqlWrites.Load(); got != 0 {
		t.Fatalf("expected 0 SQLite write queries while %d steps wait on full pool, got %d", waiterCount, got)
	}

	close(release)
	for range waiterCount + 1 {
		select {
		case err := <-doneCh:
			check.NoError(t, err, "pooled run")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pooled runs to finish")
		}
	}
	if count, err := st.Workflows().CountPoolLeases(ctx, "deploy"); err != nil || count != 0 {
		t.Fatalf("expected 0 active pool leases after completion, got count=%d err=%v", count, err)
	}
}

func TestStepPoolCrossPoolIsolationAndCancelWakeup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)

	poolAIn := make(chan struct{})
	poolARelease := make(chan struct{})
	poolBIn := make(chan struct{})
	poolBWaiterIn := make(chan struct{})
	poolBRelease := make(chan struct{})
	var poolBReleaseOnce sync.Once
	releasePoolB := func() { poolBReleaseOnce.Do(func() { close(poolBRelease) }) }

	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			switch req.Prompt {
			case "hold-a":
				close(poolAIn)
				select {
				case <-poolARelease:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			case "hold-b":
				close(poolBIn)
				select {
				case <-poolBRelease:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			case "wait-b":
				select {
				case <-poolBWaiterIn:
				default:
					close(poolBWaiterIn)
				}
			}
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	defer func() {
		releasePoolB()
		_ = runner.Shutdown(ctx)
	}()

	defA, err := workflow.Parse([]byte(`
name: wf-pool-a
pools:
  poolA: 1
inputs:
  mode:
    type: string
    default: "hold-a"
steps:
  - id: work
    type: agent
    pool: poolA
    prompt: "{{.Inputs.mode}}"
`), "wf-pool-a.yaml")
	check.NoError(t, err, "Parse defA")

	defATimeout, err := workflow.Parse([]byte(`
name: wf-pool-a-timeout
pools:
  poolA: 1
steps:
  - id: work
    type: agent
    pool: poolA
    timeout: 50ms
    prompt: "timeout-a"
`), "wf-pool-a-timeout.yaml")
	check.NoError(t, err, "Parse defATimeout")

	defB, err := workflow.Parse([]byte(`
name: wf-pool-b
pools:
  poolB: 1
inputs:
  mode:
    type: string
    default: "hold-b"
steps:
  - id: work
    type: agent
    pool: poolB
    prompt: "{{.Inputs.mode}}"
`), "wf-pool-b.yaml")
	check.NoError(t, err, "Parse defB")

	var poolSelects atomic.Int64
	registerQueryCounter(t, st, func(action sqlite.AuthorizerActionCode, arg1, arg2 string) {
		if action == sqlite.AuthRead && arg1 == "workflow_pool_leases" && arg2 == "pool_name" {
			poolSelects.Add(1)
		}
	})

	projectID := domain.NewProjectID()
	workDir := t.TempDir()

	doneA := make(chan error, 1)
	go func() {
		_, err := runner.Start(ctx, defA, projectID, workDir, map[string]any{"mode": "hold-a"}, "")
		doneA <- err
	}()
	<-poolAIn

	timeoutRun, timeoutErr := runner.Start(ctx, defATimeout, projectID, workDir, nil, "")
	if timeoutErr == nil || !strings.Contains(timeoutErr.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("expected timed-out step waiting on full poolA to report deadline exceeded, got %v", timeoutErr)
	}
	if timeoutRun.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected timed-out run status paused, got %s", timeoutRun.Status)
	}
	timeoutDetail, ok, err := runner.GetRun(ctx, timeoutRun.ID)
	check.NoError(t, err, "GetRun timeoutRun")
	if !ok || len(timeoutDetail.Steps) != 1 || timeoutDetail.Steps[0].Status != domain.WorkflowStepFailed {
		t.Fatalf("expected failed step on timed-out pool wait, got ok=%v steps=%+v", ok, timeoutDetail.Steps)
	}

	doneBHolder := make(chan error, 1)
	go func() {
		_, err := runner.Start(ctx, defB, projectID, workDir, map[string]any{"mode": "hold-b"}, "")
		doneBHolder <- err
	}()
	<-poolBIn

	runsB, err := runner.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID})
	check.NoError(t, err, "ListRuns wf-pool-b")
	var holderBRunID domain.WorkflowRunID
	for _, r := range runsB {
		if r.WorkflowName == "wf-pool-b" {
			holderBRunID = r.ID
			break
		}
	}
	if holderBRunID == "" {
		t.Fatal("expected active wf-pool-b run")
	}

	const bWaiters = 3
	doneBWaiters := make(chan error, bWaiters)
	beforeBWaiters := poolSelects.Load()
	for range bWaiters {
		go func() {
			_, err := runner.Start(ctx, defB, projectID, workDir, map[string]any{"mode": "wait-b"}, "")
			doneBWaiters <- err
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for poolSelects.Load() < beforeBWaiters+bWaiters {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d poolB waiters to block", bWaiters)
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)

	poolSelects.Store(0)
	close(poolARelease)
	select {
	case err := <-doneA:
		check.NoError(t, err, "poolA holder run")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for poolA holder to finish")
	}
	time.Sleep(60 * time.Millisecond)
	if got := poolSelects.Load(); got != 0 {
		t.Fatalf("releasing poolA woke poolB waiters: observed %d workflow_pool_leases reads, want 0", got)
	}

	cancelled, err := runner.Cancel(ctx, holderBRunID, "cancel holder")
	check.NoError(t, err, "Cancel poolB holder")
	if cancelled.Status != domain.WorkflowRunCancelled {
		t.Fatalf("expected cancelled status, got %s", cancelled.Status)
	}

	select {
	case <-poolBWaiterIn:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Runner.Cancel to wake poolB waiters immediately")
	}

	for range bWaiters {
		select {
		case err := <-doneBWaiters:
			check.NoError(t, err, "poolB waiter run")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for poolB waiters to complete")
		}
	}
	select {
	case <-doneBHolder:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled poolB holder to exit")
	}
	if count, err := st.Workflows().CountPoolLeases(ctx, "poolB"); err != nil || count != 0 {
		t.Fatalf("expected 0 poolB leases after cancel and waiter completion, got count=%d err=%v", count, err)
	}
}

func TestTypedAgentStepOutputSchemaAndQuietParsing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	var seenReq workflow.AgentStepRequest
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			seenReq = req
			if req.Prompt == "bad" {
				return workflow.AgentStepResult{Output: `{"verdict":"invalid"}`}, nil
			}
			return workflow.AgentStepResult{
				Output: `{"verdict":"ready"}`,
				Result: map[string]any{"value": map[string]any{"verdict": "ready"}},
			}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)

	def, err := workflow.Parse([]byte(`
name: typed-agent
inputs:
  mode:
    type: string
    default: "good"
steps:
  - id: review
    type: agent
    prompt: "{{.Inputs.mode}}"
    quiet: "2m"
    output_schema:
      type: object
      required: [verdict]
      properties:
        verdict:
          enum: [ready, revise]
  - id: report
    type: shell
    cmd: "printf '%s' {{shellQuote (index .Steps.review.Value \"verdict\")}}"
`), "typed.yaml")
	check.NoError(t, err, "Parse typed agent workflow")

	run, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), map[string]any{"mode": "good"}, "")
	check.NoError(t, err, "Start valid typed agent")
	if run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed run, got %s", run.Status)
	}
	if seenReq.Quiet != 2*time.Minute || seenReq.OutputSchema == nil {
		t.Fatalf("expected Quiet=2m and OutputSchema forwarded, got quiet=%v schema=%v", seenReq.Quiet, seenReq.OutputSchema)
	}
	detail, ok, err := runner.GetRun(ctx, run.ID)
	check.NoError(t, err, "GetRun")
	if !ok || len(detail.Steps) != 2 || detail.Steps[1].Output != "ready" {
		t.Fatalf("expected downstream step to read structured verdict=ready, got %+v", detail.Steps)
	}

	if _, err := runner.Start(ctx, def, domain.NewProjectID(), t.TempDir(), map[string]any{"mode": "bad"}, ""); err == nil {
		t.Fatal("expected schema mismatch to fail agent step")
	}
}

func TestWorkflowTriggerParsingAndValidation(t *testing.T) {
	t.Parallel()
	def, err := workflow.Parse([]byte(`
name: triggered
triggers:
  - type: schedule
    every: "15m"
  - type: issue
    state: open
    labels: [bug]
  - type: pr
    state: open
    draft: false
steps:
  - id: ok
    type: shell
    cmd: "echo ok"
`), "triggered.yaml")
	check.NoError(t, err, "Parse triggers")
	if len(def.Triggers) != 3 || def.Triggers[2].Type != workflow.TriggerTypePullRequest {
		t.Fatalf("expected 3 normalized triggers, got %+v", def.Triggers)
	}

	if _, err := workflow.Parse([]byte(`
name: bad-trigger
triggers:
  - type: schedule
steps:
  - id: ok
    type: shell
    cmd: "echo ok"
`), "bad-trigger.yaml"); err == nil {
		t.Fatal("expected schedule trigger without every or time_of_day to fail validation")
	}
}

func registerQueryCounter(tb testing.TB, st *store.Store, onAction func(sqlite.AuthorizerActionCode, string, string)) {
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

func BenchmarkSweepTimeoutsIdle200Runs(b *testing.B) {
	ctx := b.Context()
	st, err := store.Open(ctx, filepath.Join(b.TempDir(), "state.sqlite"))
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	future := now.Add(time.Hour)
	projectID := domain.NewProjectID()
	payload := strings.Repeat("x", 64*1024)

	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		for i := range 200 {
			runID := domain.NewWorkflowRunID()
			status := domain.WorkflowRunPaused
			if i%2 == 0 {
				status = domain.WorkflowRunWaiting
			}
			if err := ws.UpsertRun(ctx, domain.WorkflowRun{
				ID:           runID,
				ProjectID:    projectID,
				WorkflowName: "bench-workflow",
				Title:        fmt.Sprintf("run-%d", i),
				Status:       status,
				StartedAt:    now,
				UpdatedAt:    now,
			}); err != nil {
				return err
			}
			for j := range 15 {
				step := domain.WorkflowStep{
					ID:            domain.NewWorkflowStepID(),
					WorkflowRunID: runID,
					Ordinal:       j,
					Name:          fmt.Sprintf("step-%d", j),
					Kind:          domain.WorkflowStepShell,
					Status:        domain.WorkflowStepCompleted,
					Output:        payload,
					Result:        map[string]any{"stdout": payload},
					UpdatedAt:     now,
				}
				if status == domain.WorkflowRunWaiting && j == 14 {
					step.Kind = domain.WorkflowStepWait
					step.Status = domain.WorkflowStepWaiting
					step.WaitOpenedAt = &now
					step.WaitDeadline = &future
					step.Output = ""
					step.Result = nil
				}
				if err := ws.UpsertStep(ctx, step); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed benchmark runs: %v", err)
	}

	runner := workflow.NewRunner(st, nil, workflow.WithClock(func() time.Time { return now }))

	var queries atomic.Int64
	registerQueryCounter(b, st, func(action sqlite.AuthorizerActionCode, _, _ string) {
		switch action {
		case sqlite.AuthSelect, sqlite.AuthDelete, sqlite.AuthInsert, sqlite.AuthUpdate:
			queries.Add(1)
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	queries.Store(0)
	for b.Loop() {
		if err := runner.SweepTimeouts(ctx); err != nil {
			b.Fatalf("SweepTimeouts: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(queries.Load())/float64(b.N), "queries/op")
}

func TestSweepTimeoutsUsesIndexedQueryWithoutIdleListSteps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t)
	now := time.Now().UTC()
	var elapsed atomic.Int64
	runner := workflow.NewRunner(st, nil, workflow.WithClock(func() time.Time { return now.Add(time.Duration(elapsed.Load())) }))
	projectID := domain.NewProjectID()

	waitDef, err := workflow.Parse([]byte(`name: indexed-wait
concurrency: 4
steps:
  - id: gate
    type: wait
    channel: ready
    timeout: 40ms
`), "indexed-wait.yaml")
	check.NoError(t, err, "Parse waitDef")
	expiringRun, err := runner.Start(ctx, waitDef, projectID, t.TempDir(), nil, "")
	check.NoError(t, err, "Start expiringRun")

	future := now.Add(time.Hour)
	err = st.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		for i := range 25 {
			runID := domain.NewWorkflowRunID()
			status := domain.WorkflowRunPaused
			if i%2 == 0 {
				status = domain.WorkflowRunWaiting
			}
			if err := ws.UpsertRun(ctx, domain.WorkflowRun{
				ID:           runID,
				ProjectID:    projectID,
				WorkflowName: "idle-wf",
				Title:        fmt.Sprintf("idle-%d", i),
				Status:       status,
				StartedAt:    now,
				UpdatedAt:    now,
			}); err != nil {
				return err
			}
			step := domain.WorkflowStep{
				ID:            domain.NewWorkflowStepID(),
				WorkflowRunID: runID,
				Ordinal:       0,
				Name:          "step-0",
				Kind:          domain.WorkflowStepWait,
				Status:        domain.WorkflowStepCompleted,
				UpdatedAt:     now,
			}
			if status == domain.WorkflowRunWaiting {
				step.Status = domain.WorkflowStepWaiting
				step.WaitOpenedAt = &now
				step.WaitDeadline = &future
			}
			if err := ws.UpsertStep(ctx, step); err != nil {
				return err
			}
		}
		return nil
	})
	check.NoError(t, err, "seed idle runs")

	var stmtCount atomic.Int64
	var payloadReads atomic.Int64
	registerQueryCounter(t, st, func(action sqlite.AuthorizerActionCode, arg1, arg2 string) {
		switch action {
		case sqlite.AuthSelect, sqlite.AuthDelete, sqlite.AuthInsert, sqlite.AuthUpdate:
			stmtCount.Add(1)
		case sqlite.AuthRead:
			if (arg1 == "workflow_steps" || arg1 == "workflow_runs") && arg2 == "payload_json" {
				payloadReads.Add(1)
			}
		}
	})

	check.NoError(t, runner.SweepTimeouts(ctx), "idle SweepTimeouts")
	if got := stmtCount.Load(); got != 2 {
		t.Fatalf("idle SweepTimeouts executed %d SQL statements, want 2", got)
	}
	if got := payloadReads.Load(); got != 0 {
		t.Fatalf("idle SweepTimeouts read payload_json %d times, want 0", got)
	}

	elapsed.Add(int64(60 * time.Millisecond))
	check.NoError(t, runner.SweepTimeouts(ctx), "expiring SweepTimeouts")

	detail, ok, err := runner.GetRun(ctx, expiringRun.ID)
	check.NoError(t, err, "GetRun expiringRun")
	if !ok || detail.Run.Status != domain.WorkflowRunPaused || detail.Steps[0].Status != domain.WorkflowStepFailed {
		t.Fatalf("expired run should pause with failed step, got run=%s step=%s", detail.Run.Status, detail.Steps[0].Status)
	}

	stmtCount.Store(0)
	payloadReads.Store(0)
	check.NoError(t, runner.SweepTimeouts(ctx), "post-expiry idle SweepTimeouts")
	if got := stmtCount.Load(); got != 2 {
		t.Fatalf("post-expiry idle SweepTimeouts executed %d SQL statements, want 2", got)
	}
	if got := payloadReads.Load(); got != 0 {
		t.Fatalf("post-expiry idle SweepTimeouts read payload_json %d times, want 0", got)
	}
}

func BenchmarkWorkflowRunnerDedupePoll5000Runs(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	runner := workflow.NewRunner(st, &fakeAgentRunner{})
	def, err := workflow.Parse([]byte(`
name: pr-review
steps:
  - id: ok
    type: shell
    cmd: "echo ok"
`), "pr-review.yaml")
	if err != nil {
		b.Fatalf("Parse: %v", err)
	}

	projID := domain.NewProjectID()
	workDir := b.TempDir()
	now := time.Now().UTC()
	const historySize = 5000
	const pollBatch = 20
	expectedIDs := make([]domain.WorkflowRunID, pollBatch)

	err = st.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		for i := range historySize {
			id := domain.NewWorkflowRunID()
			if i >= historySize-pollBatch {
				expectedIDs[i-(historySize-pollBatch)] = id
			}
			if err := ws.UpsertRun(ctx, domain.WorkflowRun{
				ID:             id,
				ProjectID:      projID,
				WorkflowName:   def.Name,
				IdempotencyKey: fmt.Sprintf("pr-%d", i),
				Status:         domain.WorkflowRunCompleted,
				StartedAt:      now.Add(time.Duration(i) * time.Second),
				UpdatedAt:      now.Add(time.Duration(i) * time.Second),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatalf("seed runs: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for j := range pollBatch {
			key := fmt.Sprintf("pr-%d", historySize-pollBatch+j)
			run, err := runner.Start(ctx, def, projID, workDir, nil, key)
			if err != nil {
				b.Fatalf("Start(%s): %v", key, err)
			}
			if run.ID != expectedIDs[j] {
				b.Fatalf("Start(%s) returned %s, want %s", key, run.ID, expectedIDs[j])
			}
		}
	}
}

func TestSendSignalHonorsAuthorizeAndProjectScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	runner := workflow.NewRunner(st, nil)
	projectA := domain.NewProjectID()
	projectB := domain.NewProjectID()
	workDir := t.TempDir()

	def, err := workflow.Parse([]byte(`
name: auth-gate
steps:
  - id: wait_go
    type: wait
    channel: go
  - id: finish
    type: shell
    cmd: "printf done"
`), "auth-gate.yaml")
	check.NoError(t, err, "Parse")

	runA, err := runner.Start(ctx, def, projectA, workDir, nil, "")
	check.NoError(t, err, "Start")

	if _, err := runner.FindOpenWait(ctx, projectB, workflow.SignalAddress{RunID: runA.ID, Wait: "wait_go"}); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Fatalf("FindOpenWait across projects = %v, want ErrRunNotFound", err)
	}

	denyErr := errors.New("denied")
	if _, err := runner.SendSignal(ctx, projectA, workflow.SignalAddress{Workflow: "auth-gate", Channel: "go"}, "ok", workflow.ResumeOptions{
		Authorize: func(domain.WorkflowRun) error { return denyErr },
	}); !errors.Is(err, denyErr) {
		t.Fatalf("SendSignal channel with failing Authorize = %v, want %v", err, denyErr)
	}
	if _, err := runner.SendSignal(ctx, projectA, workflow.SignalAddress{RunID: runA.ID, Wait: "wait_go"}, "ok", workflow.ResumeOptions{
		Authorize: func(domain.WorkflowRun) error { return denyErr },
	}); !errors.Is(err, denyErr) {
		t.Fatalf("SendSignal run with failing Authorize = %v, want %v", err, denyErr)
	}

	detail, ok, err := runner.GetRun(ctx, runA.ID)
	check.NoError(t, err, "GetRun")
	if !ok || detail.Run.Status != domain.WorkflowRunWaiting || detail.Steps[0].Status != domain.WorkflowStepWaiting {
		t.Fatalf("denied SendSignal must leave wait untouched, got run=%s step=%s", detail.Run.Status, detail.Steps[0].Status)
	}
}

func BenchmarkPoolWaitContentionGetRunLatency(b *testing.B) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(b.TempDir(), "state.sqlite"))
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	firstIn := make(chan struct{})
	release := make(chan struct{})
	agent := &fakeAgentRunner{
		handler: func(ctx context.Context, req workflow.AgentStepRequest) (workflow.AgentStepResult, error) {
			if req.Prompt == "holder" {
				close(firstIn)
				select {
				case <-release:
				case <-ctx.Done():
					return workflow.AgentStepResult{}, ctx.Err()
				}
			}
			return workflow.AgentStepResult{Output: req.Prompt}, nil
		},
	}
	runner := workflow.NewRunner(st, agent)
	b.Cleanup(func() { _ = runner.Shutdown(ctx) })

	def, err := workflow.Parse([]byte(`
name: pooled-bench
pools:
  deploy: 1
inputs:
  mode:
    type: string
    default: "waiter"
steps:
  - id: work
    type: agent
    pool: deploy
    prompt: "{{.Inputs.mode}}"
`), "pooled-bench.yaml")
	if err != nil {
		b.Fatalf("Parse: %v", err)
	}

	var txBegins atomic.Int64
	var poolReads atomic.Int64
	registerQueryCounter(b, st, func(action sqlite.AuthorizerActionCode, arg1, _ string) {
		switch action {
		case sqlite.AuthTransaction:
			if arg1 == "BEGIN" {
				txBegins.Add(1)
			}
		case sqlite.AuthRead:
			if arg1 == "workflow_pool_leases" {
				poolReads.Add(1)
			}
		}
	})

	projectID := domain.NewProjectID()
	workDir := b.TempDir()
	const waiterCount = 10

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "holder"}, "")
	}()
	<-firstIn

	runs, err := runner.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID})
	if err != nil || len(runs) == 0 {
		b.Fatalf("ListRuns: len=%d err=%v", len(runs), err)
	}
	holderRunID := runs[0].ID

	beforeWaiters := poolReads.Load()
	for range waiterCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = runner.Start(ctx, def, projectID, workDir, map[string]any{"mode": "waiter"}, "")
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for poolReads.Load() < beforeWaiters+waiterCount {
		if time.Now().After(deadline) {
			b.Fatalf("timed out waiting for %d pool waiters to block", waiterCount)
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	b.ReportAllocs()
	txBegins.Store(0)
	poolReads.Store(0)
	b.ResetTimer()
	for b.Loop() {
		detail, ok, err := runner.GetRun(ctx, holderRunID)
		if err != nil || !ok || detail.Run.ID != holderRunID {
			b.Fatalf("GetRun: ok=%v err=%v", ok, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(txBegins.Load())/float64(b.N), "tx/op")
	b.ReportMetric(float64(poolReads.Load())/float64(b.N), "pool-reads/op")

	close(release)
	wg.Wait()
}
