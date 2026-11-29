package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/tui"
)

func initCLITestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	execGit(t, dir, "init")
	execGit(t, dir, "config", "user.name", "CLI Test")
	execGit(t, dir, "config", "user.email", "cli@test.local")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("version 0\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	execGit(t, dir, "add", ".")
	execGit(t, dir, "commit", "-m", "initial")
}

func execGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}

func runCLI(t *testing.T, homeDir string, adapters []provider.ProviderAdapter, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	fullArgs := append([]string{"--home", homeDir}, args...)

	var appOpts []app.Option
	appOpts = append(appOpts,
		app.WithWorkerCount(2),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	if len(adapters) > 0 {
		appOpts = append(appOpts, app.WithExtraAdapters(adapters...))
	}

	root := cli.NewRootCommand(
		cli.WithAppOptions(appOpts...),
		cli.WithStreams(&stdout, &stderr),
	)
	root.SetArgs(fullArgs)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestCLIEndToEndLifecycle(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := filepath.Join(t.TempDir(), "myrepo")
	initCLITestRepo(t, repoDir)

	// Configure two mock adapters: primary "mock" and secondary "mock2" (for cross-provider handoff test).
	mock1 := mock.New(mock.WithInstanceID("mock"))
	mock2 := mock.New(mock.WithInstanceID("mock2"), mock.WithDriver(domain.DriverACP))
	adapters := []provider.ProviderAdapter{mock1, mock2}

	// 1. version --json
	out, _, err := runCLI(t, homeDir, adapters, "version", "--json")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	var ver map[string]string
	if err := json.Unmarshal([]byte(out), &ver); err != nil || ver["version"] == "" {
		t.Fatalf("unexpected version JSON: %s (err=%v)", out, err)
	}

	// 2. project add & list
	out, _, err = runCLI(t, homeDir, adapters, "project", "add", repoDir, "--json")
	if err != nil {
		t.Fatalf("project add: %v", err)
	}
	var addProjResp struct {
		Project domain.Project `json:"project"`
		Created bool           `json:"created"`
	}
	if err := json.Unmarshal([]byte(out), &addProjResp); err != nil || !addProjResp.Created {
		t.Fatalf("unexpected project add output: %s (err=%v)", out, err)
	}

	out, _, err = runCLI(t, homeDir, adapters, "project", "list", "--json")
	if err != nil {
		t.Fatalf("project list: %v", err)
	}
	var projects []domain.Project
	if err := json.Unmarshal([]byte(out), &projects); err != nil || len(projects) != 1 {
		t.Fatalf("expected 1 project, got %s (err=%v)", out, err)
	}

	// 3. thread start --wait --json (captures baseline 0 + turn 1 checkpoints)
	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"First turn done."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "start", "Initial task",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-1",
		"--title", "CLI Integration Thread",
		"--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread start: %v", err)
	}
	var startResp struct {
		Thread     domain.AppThread        `json:"thread"`
		Run        domain.Run              `json:"run"`
		Projection domain.ThreadProjection `json:"projection"`
	}
	if err := json.Unmarshal([]byte(out), &startResp); err != nil {
		t.Fatalf("unmarshal thread start: %v\n%s", err, out)
	}
	tid := string(startResp.Thread.ID)
	if startResp.Run.Status != domain.RunStatusCompleted {
		t.Fatalf("expected completed run 1, got %s", startResp.Run.Status)
	}
	if len(startResp.Projection.Checkpoints) < 2 {
		t.Fatalf("expected baseline + turn 1 checkpoints, got %d", len(startResp.Projection.Checkpoints))
	}

	// 4. Mutate repo file before turn 2, then thread send --wait --json (captures checkpoint 2 with diff).
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("version 2\nadded line\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Second turn done."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "send", tid, "Follow up message",
		"--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread send: %v", err)
	}
	var sendResp struct {
		Run domain.Run `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &sendResp); err != nil || sendResp.Run.Status != domain.RunStatusCompleted {
		t.Fatalf("unexpected thread send output: %s (err=%v)", out, err)
	}

	// 5. checkpoint list, diff (--stat and full), and rollback to checkpoint 1
	out, _, err = runCLI(t, homeDir, adapters, "checkpoint", "list", tid, "--json")
	if err != nil {
		t.Fatalf("checkpoint list: %v", err)
	}
	var cps []domain.Checkpoint
	if err := json.Unmarshal([]byte(out), &cps); err != nil || len(cps) < 3 {
		t.Fatalf("expected >= 3 checkpoints (0,1,2), got %d: %s", len(cps), out)
	}

	out, _, err = runCLI(t, homeDir, adapters, "checkpoint", "diff", tid, "--checkpoint", "2", "--stat", "--json")
	if err != nil {
		t.Fatalf("checkpoint diff: %v", err)
	}
	if !strings.Contains(out, "app.txt") {
		t.Fatalf("expected app.txt in checkpoint diff, got:\n%s", out)
	}

	out, _, err = runCLI(t, homeDir, adapters, "checkpoint", "rollback", tid, "1", "--force", "--json")
	if err != nil {
		t.Fatalf("checkpoint rollback: %v\n%s", err, out)
	}
	restoredBytes, err := os.ReadFile(filepath.Join(repoDir, "app.txt"))
	if err != nil {
		t.Fatalf("read restored app.txt: %v", err)
	}
	if string(restoredBytes) != "version 0\n" {
		t.Fatalf("expected app.txt restored to 'version 0\\n', got %q", string(restoredBytes))
	}

	// 6. thread fork & switch-provider
	out, _, err = runCLI(t, homeDir, adapters, "thread", "fork", tid, "--title", "Forked CLI Thread", "--json")
	if err != nil {
		t.Fatalf("thread fork: %v", err)
	}
	var forkResp struct {
		ThreadID domain.ThreadID `json:"threadId"`
		Strategy string          `json:"strategy"`
	}
	if err := json.Unmarshal([]byte(out), &forkResp); err != nil || forkResp.ThreadID == "" {
		t.Fatalf("unexpected fork output: %s (err=%v)", out, err)
	}

	out, _, err = runCLI(t, homeDir, adapters, "thread", "switch-provider", string(forkResp.ThreadID), "--provider", "mock2", "--json")
	if err != nil {
		t.Fatalf("thread switch-provider: %v", err)
	}
	if !strings.Contains(out, "portable_context") {
		t.Fatalf("expected portable_context strategy on cross-driver switch, got:\n%s", out)
	}

	// 7. thread list, show, stop, delete
	out, _, err = runCLI(t, homeDir, adapters, "thread", "list", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("thread list: %v", err)
	}
	var shells []domain.ThreadShell
	if err := json.Unmarshal([]byte(out), &shells); err != nil || len(shells) != 2 {
		t.Fatalf("expected 2 threads in list, got %d (%s)", len(shells), out)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "show", tid, "--json"); err != nil {
		t.Fatalf("thread show: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "stop", string(forkResp.ThreadID), "--json"); err != nil {
		t.Fatalf("thread stop: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "delete", string(forkResp.ThreadID), "--force", "--json"); err != nil {
		t.Fatalf("thread delete: %v", err)
	}

	// 8. workflow defs, run (with real OrchestratorAgentRunner agent step!), asks, answer --resume, show, list, cancel
	wfDir := filepath.Join(repoDir, ".xocode", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows dir: %v", err)
	}
	wfContent := `
name: cli-demo
version: 1
description: End-to-end CLI workflow demo
inputs:
  who:
    type: string
    default: "world"
steps:
  - id: greet
    type: shell
    cmd: "echo hello-{{.Inputs.who}}"
  - id: agent_step
    type: agent
    provider: mock
    prompt: "Summarize: {{.Steps.greet.Output}}"
  - id: confirm
    type: ask
    title: "Proceed?"
    prompt: "Agent summary: {{.Steps.agent_step.Output}}"
    choices:
      - value: approve
        label: Approve
      - value: cancel
        label: Cancel
    on_choice:
      approve: continue
      cancel: cancel
  - id: done
    type: shell
    cmd: "echo completed-{{.Steps.confirm.Choice}}"
`
	if err := os.WriteFile(filepath.Join(wfDir, "cli-demo.yaml"), []byte(wfContent), 0o644); err != nil {
		t.Fatalf("write workflow yaml: %v", err)
	}

	out, _, err = runCLI(t, homeDir, adapters, "workflow", "defs", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("workflow defs: %v", err)
	}
	if !strings.Contains(out, `"name": "cli-demo"`) {
		t.Fatalf("expected cli-demo in workflow defs, got:\n%s", out)
	}

	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"CLI workflow agent summary ok."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out, _, err = runCLI(t, homeDir, adapters, "workflow", "run", "cli-demo", "--project", repoDir, "--input", "who=xocode", "--key", "k1", "--json")
	if err != nil {
		t.Fatalf("workflow run: %v\n%s", err, out)
	}
	var wfRunResp struct {
		Run  domain.WorkflowRun   `json:"run"`
		Asks []domain.WorkflowAsk `json:"asks"`
	}
	if err := json.Unmarshal([]byte(out), &wfRunResp); err != nil || wfRunResp.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused workflow run, got %s (err=%v)", out, err)
	}

	out, _, err = runCLI(t, homeDir, adapters, "workflow", "asks", "--run", string(wfRunResp.Run.ID), "--json")
	if err != nil {
		t.Fatalf("workflow asks: %v", err)
	}
	var asks []domain.WorkflowAsk
	if err := json.Unmarshal([]byte(out), &asks); err != nil || len(asks) != 1 {
		t.Fatalf("expected 1 open ask, got %s (err=%v)", out, err)
	}

	out, _, err = runCLI(t, homeDir, adapters,
		"workflow", "answer", string(wfRunResp.Run.ID), string(asks[0].ID),
		"--choice", "approve", "--resume", "--json",
	)
	if err != nil {
		t.Fatalf("workflow answer --resume: %v\n%s", err, out)
	}
	var ansResp struct {
		Run domain.WorkflowRun `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &ansResp); err != nil || ansResp.Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed workflow after answer --resume, got %s (err=%v)", out, err)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "workflow", "show", string(wfRunResp.Run.ID), "--json"); err != nil {
		t.Fatalf("workflow show: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "workflow", "list", "--status", "completed", "--json"); err != nil {
		t.Fatalf("workflow list: %v", err)
	}

	// 9. provider list, status, add-acp
	out, _, err = runCLI(t, homeDir, adapters, "provider", "add-acp", "custom-acp", "--command", "echo", "--arg", "--stdio", "--json")
	if err != nil {
		t.Fatalf("provider add-acp: %v", err)
	}
	out, _, err = runCLI(t, homeDir, adapters, "provider", "list", "--json")
	if err != nil {
		t.Fatalf("provider list: %v", err)
	}
	if !strings.Contains(out, `"instanceId": "custom-acp"`) {
		t.Fatalf("expected custom-acp in provider list, got:\n%s", out)
	}
	out, _, err = runCLI(t, homeDir, adapters, "provider", "status", "--json")
	if err != nil {
		t.Fatalf("provider status: %v", err)
	}
	if !strings.Contains(out, `"instanceId": "claude"`) {
		t.Fatalf("expected claude in provider status, got:\n%s", out)
	}

	// 10. doctor --fix --json
	out, _, err = runCLI(t, homeDir, adapters, "doctor", "--fix", "--json")
	if err != nil {
		t.Fatalf("doctor --fix: %v", err)
	}
	var doc app.DoctorReport
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.Healthy || !doc.Fix.Vacuumed {
		t.Fatalf("unexpected doctor --fix report: %s (err=%v)", out, err)
	}

	// 11. Root command `xocode <repo>` launches TUI runner with real TUIBackend
	var tuiCalled bool
	var stdout, stderr bytes.Buffer
	root := cli.NewRootCommand(
		cli.WithAppOptions(app.WithExtraAdapters(mock1)),
		cli.WithStreams(&stdout, &stderr),
		cli.WithTUIRunner(func(ctx context.Context, backend tui.Backend, opts ...tui.Option) error {
			tuiCalled = true
			snap, err := backend.LoadSnapshot(ctx)
			if err != nil {
				return err
			}
			if len(snap.Projects) == 0 {
				t.Errorf("expected project registered before launching TUI")
			}
			return nil
		}),
	)
	root.SetArgs([]string{"--home", homeDir, repoDir})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("root TUI launch: %v", err)
	}
	if !tuiCalled {
		t.Fatalf("expected root command to invoke TUI runner")
	}
}

func TestCLIHumanOutputWorkflowCancelAndProjectRemove(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := filepath.Join(t.TempDir(), "repo2")
	initCLITestRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	// Human-readable output smoke tests
	if out, _, err := runCLI(t, homeDir, adapters, "project", "add", repoDir, "--title", "Demo Repo"); err != nil || !strings.Contains(out, "Demo Repo") {
		t.Fatalf("project add human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "project", "list"); err != nil || !strings.Contains(out, "Demo Repo") {
		t.Fatalf("project list human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "provider", "list"); err != nil || !strings.Contains(out, "claude") {
		t.Fatalf("provider list human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "doctor"); err != nil || !strings.Contains(out, "Integrity Check:  ok") {
		t.Fatalf("doctor human: out=%q err=%v", out, err)
	}

	// Workflow cancel + separate answer/resume test
	wfDir := filepath.Join(repoDir, ".xocode", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows dir: %v", err)
	}
	wfYAML := `
name: pause-gate
version: 1
steps:
  - id: gate
    type: ask
    title: "Continue?"
    choices:
      - yes
      - no
  - id: after
    type: shell
    cmd: "echo after-{{.Steps.gate.Choice}}"
`
	if err := os.WriteFile(filepath.Join(wfDir, "pause-gate.yaml"), []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	// Run 1: cancel while paused
	out, _, err := runCLI(t, homeDir, adapters, "workflow", "run", "pause-gate", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("workflow run 1: %v", err)
	}
	var run1 struct {
		Run domain.WorkflowRun `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &run1); err != nil {
		t.Fatalf("unmarshal run 1: %v", err)
	}
	out, _, err = runCLI(t, homeDir, adapters, "workflow", "cancel", string(run1.Run.ID), "--reason", "not needed")
	if err != nil || !strings.Contains(out, "Cancelled workflow run") {
		t.Fatalf("workflow cancel: out=%q err=%v", out, err)
	}

	// Run 2: answer without --resume, then explicit `workflow resume`
	out, _, err = runCLI(t, homeDir, adapters, "workflow", "run", "pause-gate", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("workflow run 2: %v", err)
	}
	var run2 struct {
		Run  domain.WorkflowRun   `json:"run"`
		Asks []domain.WorkflowAsk `json:"asks"`
	}
	if err := json.Unmarshal([]byte(out), &run2); err != nil || len(run2.Asks) != 1 {
		t.Fatalf("unmarshal run 2: %v (%s)", err, out)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "workflow", "answer", string(run2.Run.ID), string(run2.Asks[0].ID), "--text", "yes"); err != nil {
		t.Fatalf("workflow answer: %v", err)
	}
	out, _, err = runCLI(t, homeDir, adapters, "workflow", "resume", string(run2.Run.ID), "--json")
	if err != nil || !strings.Contains(out, `"status": "completed"`) {
		t.Fatalf("workflow resume: out=%q err=%v", out, err)
	}

	// Remove project
	if out, _, err := runCLI(t, homeDir, adapters, "project", "remove", "Demo Repo"); err != nil || !strings.Contains(out, "Removed project") {
		t.Fatalf("project remove: out=%q err=%v", out, err)
	}
}
