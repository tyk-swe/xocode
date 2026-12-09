package cli_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := executeCLI(ctx, homeDir, adapters, &stdout, &stderr, args...)
	return stdout.String(), stderr.String(), err
}

func executeCLI(
	ctx context.Context,
	homeDir string,
	adapters []provider.ProviderAdapter,
	stdout, stderr io.Writer,
	args ...string,
) error {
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
		cli.WithStreams(stdout, stderr),
	)
	root.SetArgs(fullArgs)
	return root.ExecuteContext(ctx)
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func printedCommand(t *testing.T, ctx context.Context, output *lockedBuffer, done <-chan error, suffix string) []string {
	t.Helper()
	for {
		for line := range strings.Lines(output.String()) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "xocode ") && strings.HasSuffix(line, suffix) {
				return strings.Fields(line)
			}
		}
		select {
		case err := <-done:
			t.Fatalf("the command ended without printing how to answer (err=%v): %q", err, output.String())
		case <-ctx.Done():
			t.Fatalf("timed out waiting for a printed command: %q", output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestThreadListShowsMovedThreadsInTheirNewOrder(t *testing.T) {
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "ordered-repo")
	initCLITestRepo(t, repoDir)
	adapter := mock.New(mock.WithInstanceID("mock"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapter))
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()
	project, _, err := a.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	for _, title := range []string{"first", "second"} {
		if _, err := a.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          title,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		}); err != nil {
			t.Fatalf("CreateThread %s: %v", title, err)
		}
	}
	listed := func() []domain.ThreadID {
		t.Helper()
		out, _, err := runCLI(t, homeDir, []provider.ProviderAdapter{adapter}, "thread", "list", "--json")
		if err != nil {
			t.Fatalf("thread list: %v", err)
		}
		var shells []domain.ThreadShell
		if err := json.Unmarshal([]byte(out), &shells); err != nil {
			t.Fatalf("decode thread list: %v\n%s", err, out)
		}
		ids := make([]domain.ThreadID, 0, len(shells))
		for _, shell := range shells {
			ids = append(ids, shell.ID)
		}
		return ids
	}

	before := listed()
	if len(before) != 2 {
		t.Fatalf("expected two listed threads, got %v", before)
	}
	if err := a.MoveThread(ctx, before[0], domain.ThreadMoveDown); err != nil {
		t.Fatalf("MoveThread: %v", err)
	}
	if after := listed(); !slices.Equal(after, []domain.ThreadID{before[1], before[0]}) {
		t.Fatalf("thread list order got %v want %v", after, []domain.ThreadID{before[1], before[0]})
	}
}

func TestCLIEndToEndLifecycle(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := filepath.Join(t.TempDir(), "myrepo")
	initCLITestRepo(t, repoDir)

	mock1 := mock.New(mock.WithInstanceID("mock"))
	mock2 := mock.New(mock.WithInstanceID("mock2"), mock.WithDriver(domain.DriverACP))
	adapters := []provider.ProviderAdapter{mock1, mock2}

	out, _, err := runCLI(t, homeDir, adapters, "version", "--json")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	var ver map[string]string
	if err := json.Unmarshal([]byte(out), &ver); err != nil || ver["version"] == "" {
		t.Fatalf("unexpected version JSON: %s (err=%v)", out, err)
	}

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

	signalContent := `
name: cli-signal
steps:
  - id: external
    type: wait
    channel: cli-published
  - id: confirm
    type: ask
    prompt: Continue?
    choices: [yes, no]
  - id: done
    type: shell
    cmd: "printf '%s|%s|%s' {{shellQuote .Steps.external.Value}} {{shellQuote .Steps.confirm.Choice}} {{shellQuote .Steps.confirm.Reason}}"
`
	if err := os.WriteFile(filepath.Join(wfDir, "cli-signal.yaml"), []byte(signalContent), 0o644); err != nil {
		t.Fatalf("write signal workflow yaml: %v", err)
	}
	out, _, err = runCLI(t, homeDir, adapters, "workflow", "run", "cli-signal", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("workflow run cli-signal: %v\n%s", err, out)
	}
	var signalRunResp struct {
		Run domain.WorkflowRun `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &signalRunResp); err != nil || signalRunResp.Run.Status != domain.WorkflowRunWaiting {
		t.Fatalf("expected waiting workflow run, got %s (err=%v)", out, err)
	}
	var signalResp, withdrawResp struct {
		Run   domain.WorkflowRun    `json:"run"`
		Steps []domain.WorkflowStep `json:"steps"`
		Asks  []domain.WorkflowAsk  `json:"asks"`
	}
	out, _, err = runCLI(t, homeDir, adapters,
		"workflow", "signal", "--workflow", "cli-signal", "--channel", "cli-published", "--value", `"ready"`, "--json",
	)
	if err != nil {
		t.Fatalf("workflow signal: %v\n%s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &signalResp); err != nil || signalResp.Run.ID != signalRunResp.Run.ID || signalResp.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected the signal to resume the run into its ask, got %s (err=%v)", out, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters,
		"workflow", "signal", "--workflow", "cli-signal", "--channel", "cli-published", "--value", `"again"`,
	); err == nil || !strings.Contains(err.Error(), "nothing is waiting") {
		t.Fatalf("expected a signal with nothing waiting to fail, got %v", err)
	}
	out, _, err = runCLI(t, homeDir, adapters,
		"workflow", "withdraw", string(signalRunResp.Run.ID), "confirm", "--reason", "too late", "--json",
	)
	if err != nil {
		t.Fatalf("workflow withdraw: %v\n%s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &withdrawResp); err != nil || withdrawResp.Run.Status != domain.WorkflowRunCompleted || len(withdrawResp.Steps) != 3 || len(withdrawResp.Asks) != 1 {
		t.Fatalf("expected withdrawal to complete the run, got %s (err=%v)", out, err)
	}
	if withdrawResp.Asks[0].Status != domain.WorkflowAskWithdrawn || withdrawResp.Steps[2].Output != "ready||too late" {
		t.Fatalf("unexpected withdrawn workflow detail: %s", out)
	}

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

	out, _, err = runCLI(t, homeDir, adapters, "doctor", "--fix", "--json")
	if err != nil {
		t.Fatalf("doctor --fix: %v", err)
	}
	var doc app.DoctorReport
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.Healthy || !doc.Fix.Vacuumed {
		t.Fatalf("unexpected doctor --fix report: %s (err=%v)", out, err)
	}

	var tuiCalled bool
	var stdout, stderr bytes.Buffer
	root := cli.NewRootCommand(
		cli.WithAppOptions(app.WithExtraAdapters(mock1)),
		cli.WithStreams(&stdout, &stderr),
		cli.WithTUIRunner(func(ctx context.Context, req cli.TUIRequest) error {
			tuiCalled = true
			if req.InitialProject == "" {
				t.Errorf("expected initial project ID passed to TUI runner")
			}
			if req.Version == "" {
				t.Errorf("expected non-empty version passed to TUI runner")
			}
			snap, err := req.App.TUIBackend().LoadSnapshot(ctx)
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

	if out, _, err := runCLI(t, homeDir, adapters, "project", "add", repoDir, "--title", "Demo Repo"); err != nil || !strings.Contains(out, "Demo Repo") {
		t.Fatalf("project add human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "project", "list"); err != nil || !strings.Contains(out, "Demo Repo") {
		t.Fatalf("project list human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "provider", "list"); err != nil || !strings.Contains(out, "claude") {
		t.Fatalf("provider list human: out=%q err=%v", out, err)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "doctor"); err != nil || !strings.Contains(out, "Integrity Check:   ok") {
		t.Fatalf("doctor human: out=%q err=%v", out, err)
	}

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

	if out, _, err := runCLI(t, homeDir, adapters, "project", "remove", "Demo Repo"); err != nil || !strings.Contains(out, "Removed project") {
		t.Fatalf("project remove: out=%q err=%v", out, err)
	}
}

func TestCLIModelOptionsProviderModelsAndConfigShow(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := filepath.Join(t.TempDir(), "repo-opts")
	initCLITestRepo(t, repoDir)

	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Effort = "medium"
	cfg.Defaults.FastMode = false
	cfg.Defaults.FollowUpBehavior = config.FollowUpBehaviorQueue
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	out, _, err := runCLI(t, homeDir, adapters, "config", "show", "--json")
	if err != nil {
		t.Fatalf("config show --json: %v", err)
	}
	var cfgResp struct {
		Defaults struct {
			Effort           string `json:"effort"`
			FastMode         bool   `json:"fastMode"`
			FollowUpBehavior string `json:"followUpBehavior"`
		} `json:"defaults"`
		Providers map[string]config.ProviderInstanceConfig `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &cfgResp); err != nil {
		t.Fatalf("unmarshal config show: %v\n%s", err, out)
	}
	if cfgResp.Defaults.Effort != "medium" || cfgResp.Defaults.FollowUpBehavior != config.FollowUpBehaviorQueue {
		t.Fatalf("unexpected config defaults: %+v", cfgResp.Defaults)
	}
	if len(cfgResp.Providers) < 2 {
		t.Fatalf("expected built-in providers in config show, got %d", len(cfgResp.Providers))
	}

	humanCfg, _, err := runCLI(t, homeDir, adapters, "config", "show")
	if err != nil || !strings.Contains(humanCfg, "Follow-Up Behavior: queue") {
		t.Fatalf("config show human: out=%q err=%v", humanCfg, err)
	}

	out, _, err = runCLI(t, homeDir, adapters,
		"provider", "add-acp", "acp-models",
		"--command", "echo",
		"--default-model", "alpha",
		"--model", "alpha",
		"--model", "beta",
		"--model", "alpha",
		"--json",
	)
	if err != nil {
		t.Fatalf("provider add-acp --model: %v", err)
	}
	var addACPResp struct {
		Provider config.ProviderInstanceConfig `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &addACPResp); err != nil {
		t.Fatalf("unmarshal add-acp: %v\n%s", err, out)
	}
	if len(addACPResp.Provider.Models) != 2 || addACPResp.Provider.Models[0] != "alpha" || addACPResp.Provider.Models[1] != "beta" {
		t.Fatalf("expected deduplicated models [alpha beta], got %v", addACPResp.Provider.Models)
	}

	relative := filepath.Join("bin", "agent")
	out, _, err = runCLI(t, homeDir, adapters, "provider", "add-acp", "acp-relative", "--command", relative, "--json")
	if err != nil {
		t.Fatalf("provider add-acp relative command: %v", err)
	}
	var relativeResp struct {
		Provider config.ProviderInstanceConfig `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &relativeResp); err != nil {
		t.Fatalf("unmarshal add-acp: %v\n%s", err, out)
	}
	if want, _ := filepath.Abs(relative); relativeResp.Provider.Command != want {
		t.Fatalf("relative command stored as %q, want %q", relativeResp.Provider.Command, want)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "providers.acp-relative.command", relative); err != nil {
		t.Fatalf("config set relative command: %v", err)
	}
	if saved, _ := config.LoadFromDir(homeDir); !filepath.IsAbs(saved.Providers["acp-relative"].Command) {
		t.Fatalf("config set stored the relative command %q", saved.Providers["acp-relative"].Command)
	}

	out, _, err = runCLI(t, homeDir, adapters, "provider", "list", "--json")
	if err != nil {
		t.Fatalf("provider list --json: %v", err)
	}
	var listed []struct {
		InstanceID   string `json:"instanceId"`
		DefaultModel string `json:"defaultModel"`
		ModelCount   int    `json:"modelCount"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("unmarshal provider list: %v\n%s", err, out)
	}
	foundACP := false
	foundMock := false
	for _, entry := range listed {
		if entry.InstanceID == "acp-models" {
			foundACP = true
			if entry.DefaultModel != "alpha" || entry.ModelCount < 2 {
				t.Fatalf("unexpected acp-models list entry: %+v", entry)
			}
		}
		if entry.InstanceID == "mock" {
			foundMock = true
			if entry.DefaultModel == "" || entry.ModelCount < 2 {
				t.Fatalf("unexpected mock list entry: %+v", entry)
			}
		}
	}
	if !foundACP || !foundMock {
		t.Fatalf("expected acp-models and mock in provider list, got %+v", listed)
	}

	out, _, err = runCLI(t, homeDir, adapters, "provider", "models", "mock", "--json")
	if err != nil {
		t.Fatalf("provider models mock --json: %v", err)
	}
	var modelsResp []struct {
		InstanceID   string               `json:"instanceId"`
		DefaultModel string               `json:"defaultModel"`
		Models       []provider.ModelInfo `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &modelsResp); err != nil || len(modelsResp) != 1 {
		t.Fatalf("unmarshal provider models: %v\n%s", err, out)
	}
	if modelsResp[0].InstanceID != "mock" || modelsResp[0].DefaultModel == "" || len(modelsResp[0].Models) < 2 {
		t.Fatalf("unexpected mock models payload: %+v", modelsResp[0])
	}

	humanModels, _, err := runCLI(t, homeDir, adapters, "provider", "models", "mock")
	if err != nil {
		t.Fatalf("provider models mock human: %v", err)
	}
	if !strings.Contains(humanModels, "* "+modelsResp[0].DefaultModel) || !strings.Contains(humanModels, "200k") || !strings.Contains(humanModels, "fast") {
		t.Fatalf("expected default marker, context window, and fast badge in human models output:\n%s", humanModels)
	}

	fallbackModels, _, err := runCLI(t, homeDir, adapters, "provider", "models", "--live=false", "--json")
	if err != nil {
		t.Fatalf("provider models --live=false --json: %v", err)
	}
	var allModels []struct {
		InstanceID string `json:"instanceId"`
		Source     string `json:"source"`
	}
	if err := json.Unmarshal([]byte(fallbackModels), &allModels); err != nil || len(allModels) < 3 {
		t.Fatalf("expected all registered providers in fallback models output: %s (err=%v)", fallbackModels, err)
	}
	for _, entry := range allModels {
		if entry.Source != "fallback" {
			t.Fatalf("expected fallback source when --live=false, got %+v", entry)
		}
	}

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "start", "Bad effort", "--project", repoDir, "--provider", "mock", "--effort", "invalid-tier"); err == nil {
		t.Fatalf("expected error for invalid --effort")
	}

	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"First turn with effort and fast"},
		DelayPerStep: 5 * time.Millisecond,
	})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "start", "Start with options",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-model-1",
		"--effort", "high",
		"--fast",
		"--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread start with effort/fast: %v", err)
	}
	var startResp struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &startResp); err != nil {
		t.Fatalf("unmarshal thread start: %v\n%s", err, out)
	}
	if startResp.Thread.ModelSelection.Options["effort"] != "high" || startResp.Thread.ModelSelection.Options["fastMode"] != true {
		t.Fatalf("expected effort=high and fastMode=true on created thread, got %+v", startResp.Thread.ModelSelection.Options)
	}

	mockAdapter.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Second turn with updated model"},
		DelayPerStep: 5 * time.Millisecond,
	})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Switch model and effort",
		"--model", "mock-model-2",
		"--effort", "xhigh",
		"--fast=false",
		"--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread send with model/effort/fast: %v", err)
	}
	var sendResp struct {
		Projection domain.ThreadProjection `json:"projection"`
	}
	if err := json.Unmarshal([]byte(out), &sendResp); err != nil {
		t.Fatalf("unmarshal thread send: %v\n%s", err, out)
	}
	gotSel := sendResp.Projection.Thread.ModelSelection
	if gotSel.Model != "mock-model-2" || gotSel.Options["effort"] != "xhigh" || gotSel.Options["fastMode"] != false {
		t.Fatalf("expected updated model/options on thread projection, got %+v", gotSel)
	}
}

func TestProviderCommandsKeepEnvironmentValuesOutOfTheirOutput(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	const token = "tok-env-51d7"
	for _, args := range [][]string{
		{"provider", "add-acp", "vault-acp", "--command", "echo", "--env", "API_TOKEN=" + token, "--json"},
		{"provider", "disable", "vault-acp", "--json"},
		{"provider", "enable", "vault-acp", "--json"},
		{"config", "show", "--json"},
	} {
		out, _, err := runCLI(t, homeDir, nil, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if strings.Contains(out, token) {
			t.Fatalf("%v printed the provider's environment value: %s", args, out)
		}
	}
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := cfg.Providers["vault-acp"].Env["API_TOKEN"]; got != token {
		t.Fatalf("the provider should still launch with its environment, got %q", got)
	}
}

func TestAgentDriversLoadWithTheModesTheAgentRunsIn(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	agent, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	toml := fmt.Sprintf("[providers.fx]\ndriver = \"fx\"\ncommand = %[1]q\n\n[providers.antigravity]\ndriver = \"antigravity\"\ncommand = %[1]q\n\n[providers.pi]\ndriver = \"pi\"\ncommand = %[1]q\n", agent)
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, homeDir, nil, "config", "set", "providers.antigravity.auth_method", "gemini-api-key"); err != nil {
		t.Fatalf("config set auth_method: %v", err)
	}
	if cfg, err := config.LoadFromDir(homeDir); err != nil || cfg.Providers["antigravity"].AuthMethod != "gemini-api-key" {
		t.Fatalf("auth_method was not saved: %+v (err %v)", cfg.Providers["antigravity"], err)
	}

	out, _, err := runCLI(t, homeDir, nil, "provider", "status", "--json")
	if err != nil {
		t.Fatalf("provider status: %v", err)
	}
	var probes []provider.ProbeResult
	if err := json.Unmarshal([]byte(out), &probes); err != nil {
		t.Fatalf("decode status: %v\n%s", err, out)
	}
	for _, want := range []struct {
		id        domain.ProviderInstanceID
		modes     []domain.RuntimeMode
		approvals bool
	}{
		{"fx", []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAuto, domain.RuntimeModeFullAccess}, true},
		{"antigravity", []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAutoAcceptEdits, domain.RuntimeModeFullAccess}, true},
		{"pi", []domain.RuntimeMode{domain.RuntimeModeFullAccess}, false},
	} {
		i := slices.IndexFunc(probes, func(p provider.ProbeResult) bool { return p.InstanceID == want.id })
		if i < 0 || !probes[i].Available || !slices.Equal(probes[i].Capabilities.RuntimePolicy.SupportedRuntimeModes, want.modes) || probes[i].Capabilities.Approvals.SupportsCommandApproval != want.approvals {
			t.Fatalf("provider status should list %s with runtime modes %v and command approvals %v, got:\n%s", want.id, want.modes, want.approvals, out)
		}
	}
}

func TestProviderInstallAddsARegistryAgentAndKeepsYourSettingsWhenItUpdates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	workDir := t.TempDir()
	t.Chdir(workDir)
	const homeDir = "state"
	agentArchive := func(version string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := "#!/bin/sh\necho " + version + "\n"
		if err := tw.WriteHeader(&tar.Header{Name: "dist/agent", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	index := func(base, version string) []byte {
		body, err := json.Marshal(acpregistry.Index{Version: "1.0.0", Agents: []acpregistry.Agent{{
			ID: "demo", Name: "Demo Agent", Version: version,
			Distribution: acpregistry.Distribution{Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
				acpregistry.HostPlatform(): {Archive: base + "/demo-" + version + ".tar.gz", Cmd: "./dist/agent", Args: []string{"acp"}, Env: map[string]string{"DEMO_CHANNEL": version}},
			}},
		}}})
		if err != nil {
			t.Error(err)
		}
		return body
	}
	editWhileDownloading := func() {
		cfg, err := config.LoadFromDir(homeDir)
		if err != nil {
			t.Error(err)
			return
		}
		edited := cfg.Providers["demo"]
		edited.DefaultModel = "demo-model"
		edited.AuthMethod = "agent-login"
		edited.Env = map[string]string{"MY_TOKEN": "kept", "DEMO_CHANNEL": "mine"}
		cfg.Providers["demo"] = edited
		if err := config.Save(cfg); err != nil {
			t.Error(err)
		}
	}
	archives := map[string][]byte{"/demo-1.0.0.tar.gz": agentArchive("1.0.0"), "/demo-2.0.0.tar.gz": agentArchive("2.0.0")}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v"), ".json"); ok {
			_, _ = w.Write(index("https://"+r.Host, version))
			return
		}
		if r.URL.Path == "/demo-2.0.0.tar.gz" {
			editWhileDownloading()
		}
		_, _ = w.Write(archives[r.URL.Path])
	}))
	t.Cleanup(srv.Close)
	install := func(indexPath string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithStreams(&stdout, &stderr),
			cli.WithACPRegistry(acpregistry.Client{HTTP: srv.Client(), IndexURL: srv.URL + indexPath}),
		)
		root.SetArgs(append([]string{"--home", homeDir, "provider"}, args...))
		err := root.ExecuteContext(context.Background())
		return stdout.String(), err
	}

	out, err := install("/v1.0.0.json", "install", "demo")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if info, err := os.Stat(homeDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("install created the xocode home as %v (err %v), want it private to you", info.Mode().Perm(), err)
	}
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(workDir, homeDir, config.DefaultDBFileName); cfg.DBPath != want {
		t.Fatalf("install saved db_path %q, want %q so the home opens the same database from any directory", cfg.DBPath, want)
	}
	installed := cfg.Providers["demo"]
	wantCommand := filepath.Join(workDir, homeDir, config.AgentsDirName, "demo", "1.0.0", "dist", "agent")
	if installed.Driver != domain.DriverACP || installed.Command != wantCommand || !slices.Equal(installed.Args, []string{"acp"}) || installed.Env["DEMO_CHANNEL"] != "1.0.0" {
		t.Fatalf("installed provider = %+v, want an ACP provider launching %s acp", installed, wantCommand)
	}
	statusOut, _, err := runCLI(t, homeDir, nil, "provider", "status", "--json")
	if err != nil {
		t.Fatalf("provider status: %v", err)
	}
	var probes []provider.ProbeResult
	if err := json.Unmarshal([]byte(statusOut), &probes); err != nil {
		t.Fatalf("decode status: %v\n%s", err, statusOut)
	}
	if i := slices.IndexFunc(probes, func(p provider.ProbeResult) bool { return p.InstanceID == "demo" }); i < 0 || !probes[i].Available || probes[i].ExecutablePath != wantCommand {
		t.Fatalf("provider status does not find the installed agent: %s", statusOut)
	}

	if out, err := install("/v2.0.0.json", "install", "demo"); err != nil {
		t.Fatalf("update: %v\n%s", err, out)
	}
	updatedCfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatal(err)
	}
	updated := updatedCfg.Providers["demo"]
	if updated.Command != filepath.Join(workDir, homeDir, config.AgentsDirName, "demo", "2.0.0", "dist", "agent") {
		t.Fatalf("update did not switch to the new version: %+v", updated)
	}
	if updated.DefaultModel != "demo-model" || updated.AuthMethod != "agent-login" || updated.Env["MY_TOKEN"] != "kept" || updated.Env["DEMO_CHANNEL"] != "mine" {
		t.Fatalf("update dropped settings you made while it downloaded: %+v", updated)
	}

	dedicated := updated
	dedicated.Driver = domain.DriverFx
	updatedCfg.Providers["demo"] = dedicated
	if err := config.Save(updatedCfg); err != nil {
		t.Fatal(err)
	}
	if _, err := install("/v2.0.0.json", "install", "demo"); err == nil || !strings.Contains(err.Error(), "fx driver") {
		t.Fatalf("installing over a provider that runs another agent's driver = %v, want it refused", err)
	}

	if _, err := install("/v2.0.0.json", "install", "unknown-agent"); err == nil || !strings.Contains(err.Error(), "unknown-agent") {
		t.Fatalf("installing an agent the registry lacks = %v, want an error naming it", err)
	}
}

func TestThreadSendFastFlagReconcilesSavedServiceTier(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initCLITestRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	// Start a thread via CLI, then seed serviceTier="default" as saved by the TUI picker.
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"init"}, DelayPerStep: 5 * time.Millisecond})
	out, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "Initial prompt",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-model-1",
		"--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread start: %v", err)
	}
	var startResp struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &startResp); err != nil {
		t.Fatalf("unmarshal startResp: %v", err)
	}

	ctx := context.Background()
	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapters...))
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	if _, err := a.TUIBackend().Dispatch(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand: domain.NewBaseCommand(startResp.Thread.ID, domain.CmdThreadModelSelectionSet),
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model-1",
			Options:    map[string]any{"effort": "medium", "serviceTier": "default"},
		},
	}); err != nil {
		t.Fatalf("SetModelSelection: %v", err)
	}
	_ = a.Close(ctx)

	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"fast on"}, DelayPerStep: 5 * time.Millisecond})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Enable fast",
		"--fast", "--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread send --fast: %v", err)
	}
	var sendResp struct {
		Projection domain.ThreadProjection `json:"projection"`
	}
	if err := json.Unmarshal([]byte(out), &sendResp); err != nil {
		t.Fatalf("unmarshal sendResp: %v", err)
	}
	opts := sendResp.Projection.Thread.ModelSelection.Options
	if opts["fastMode"] != true {
		t.Fatalf("expected fastMode=true, got %+v", opts)
	}
	if _, hasTier := opts["serviceTier"]; hasTier {
		t.Fatalf("expected competing serviceTier removed by --fast, got %+v", opts)
	}

	a, err = app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapters...))
	if err != nil {
		t.Fatalf("app.Open 2: %v", err)
	}
	if _, err := a.TUIBackend().Dispatch(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand: domain.NewBaseCommand(startResp.Thread.ID, domain.CmdThreadModelSelectionSet),
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model-1",
			Options:    map[string]any{"effort": "medium", "serviceTier": "priority"},
		},
	}); err != nil {
		t.Fatalf("SetModelSelection 2: %v", err)
	}
	_ = a.Close(ctx)

	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"fast off"}, DelayPerStep: 5 * time.Millisecond})
	out, _, err = runCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Disable fast",
		"--fast=false", "--wait", "--json",
	)
	if err != nil {
		t.Fatalf("thread send --fast=false: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &sendResp); err != nil {
		t.Fatalf("unmarshal sendResp 2: %v", err)
	}
	opts = sendResp.Projection.Thread.ModelSelection.Options
	if opts["fastMode"] != false {
		t.Fatalf("expected fastMode=false, got %+v", opts)
	}
	if _, hasTier := opts["serviceTier"]; hasTier {
		t.Fatalf("expected competing serviceTier removed by --fast=false, got %+v", opts)
	}
}

func TestCommandsLeaveTheProcessUsingTheHomeAlone(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)
	repoDir := filepath.Join(t.TempDir(), "owned")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "go test ./..."},
		TextDeltas: []string{"Done."},
	}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	open := func(extra ...app.Option) (*app.App, error) {
		return app.Open(ctx, append([]app.Option{
			app.WithHomeDir(homeDir),
			app.WithExtraAdapters(mockAdapter),
			app.WithWorkerPollInterval(10 * time.Millisecond),
		}, extra...)...)
	}

	owner, err := open()
	if err != nil {
		t.Fatalf("open owner: %v", err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	project, _, err := owner.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("add project: %v", err)
	}
	created, err := owner.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Owned",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "run the tests"},
	})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	threadID := created.Thread.ID
	waiting, err := owner.Engine().WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	if err != nil {
		t.Fatalf("wait for approval request: %v", err)
	}
	requestID, runID := waiting.RuntimeRequests[0].ID, waiting.Runs[0].ID

	for _, args := range [][]string{
		{"project", "list"},
		{"thread", "list"},
		{"thread", "show", string(threadID)},
		{"checkpoint", "list", string(threadID)},
		{"checkpoint", "diff", string(threadID)},
		{"workflow", "defs", "--project", string(project.ID)},
		{"workflow", "list"},
		{"workflow", "asks"},
		{"provider", "list"},
		{"doctor"},
	} {
		if _, _, err := runCLI(t, homeDir, adapters, args...); err != nil {
			t.Errorf("%v should work while the home is in use: %v", args, err)
		}
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", string(threadID), "again"); err == nil ||
		!strings.Contains(err.Error(), "--queue or --steer") {
		t.Errorf("a plain send should say how to reach the running process, got %v", err)
	}
	for _, args := range [][]string{
		{"thread", "send", string(threadID), "again"},
		{"thread", "delete", string(threadID)},
		{"project", "remove", string(project.ID)},
		{"workflow", "resume", "wfr_missing"},
		{"doctor", "--fix"},
	} {
		if _, _, err := runCLI(t, homeDir, adapters, args...); !errors.Is(err, app.ErrHomeInUse) {
			t.Errorf("%v should be refused while the home is in use, got %v", args, err)
		}
	}
	if second, err := open(); !errors.Is(err, app.ErrHomeInUse) {
		_ = second.Close(context.Background())
		t.Fatalf("a second process should not take over the home, got %v", err)
	}

	live, _, err := owner.Engine().GetThreadProjection(ctx, threadID)
	if err != nil {
		t.Fatalf("read live thread: %v", err)
	}
	if !domain.IsRunActive(live.Runs[0].Status) || live.RuntimeRequests[0].Status != domain.RuntimeRequestPending {
		t.Fatalf("other commands disturbed the live run: run=%s request=%s", live.Runs[0].Status, live.RuntimeRequests[0].Status)
	}
	accept := domain.ApprovalAccept
	if _, err := owner.Engine().Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   requestID,
		Decision:    &accept,
	}); err != nil {
		t.Fatalf("approve in the owner: %v", err)
	}
	if run, err := owner.Engine().WaitForRun(ctx, threadID, runID); err != nil || run.Status != domain.RunStatusCompleted {
		t.Fatalf("the live run should finish, got %s (err=%v)", run.Status, err)
	}

	if _, err := owner.Engine().SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdMessageDispatch},
		MessageID:   domain.NewMessageID(),
		Text:        "once more",
	}); err != nil {
		t.Fatalf("send a second prompt: %v", err)
	}
	if _, err := owner.Engine().WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 2 && p.RuntimeRequests[1].Status == domain.RuntimeRequestPending
	}); err != nil {
		t.Fatalf("wait for the second request: %v", err)
	}
	if err := owner.Close(context.Background()); err != nil {
		t.Fatalf("close owner: %v", err)
	}

	reader, err := open(app.WithSharedRead())
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close(context.Background()) }()
	settled, _, err := reader.Engine().GetThreadProjection(ctx, threadID)
	if err != nil {
		t.Fatalf("read settled thread: %v", err)
	}
	if domain.IsRunActive(settled.Runs[1].Status) || settled.RuntimeRequests[1].Status == domain.RuntimeRequestPending {
		t.Fatalf("a read should settle what the exited process left open: run=%s request=%s", settled.Runs[1].Status, settled.RuntimeRequests[1].Status)
	}
	next, err := open()
	if err != nil {
		t.Fatalf("an open reader should not keep the home from being used: %v", err)
	}
	_ = next.Close(context.Background())
}

func TestASecondTerminalControlsTheRunningProcess(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "relayed")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mockAdapter),
		app.WithWorkerPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("open owner: %v", err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	project, _, err := owner.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("add project: %v", err)
	}
	mockAdapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "go test ./..."},
		TextDeltas: []string{"Tests passed."},
	})
	created, err := owner.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Owned",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "run the tests"},
	})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	threadID := created.Thread.ID
	wait := func(want string, ready func(domain.ThreadProjection) bool) domain.ThreadProjection {
		t.Helper()
		proj, err := owner.Engine().WaitForCondition(ctx, threadID, ready)
		if err != nil {
			t.Fatalf("wait for %s: %v", want, err)
		}
		return proj
	}
	runIs := func(index int, status domain.RunStatus) func(domain.ThreadProjection) bool {
		return func(p domain.ThreadProjection) bool { return len(p.Runs) > index && p.Runs[index].Status == status }
	}
	turnRunning := func(index int) func(domain.ThreadProjection) bool {
		return func(p domain.ThreadProjection) bool {
			return len(p.ProviderTurns) > index && p.ProviderTurns[index].Status == domain.ProviderTurnRunning
		}
	}
	secondTerminal := func(args ...string) {
		t.Helper()
		if _, _, err := runCLI(t, homeDir, adapters, args...); err != nil {
			t.Fatalf("%v from a second terminal: %v", args, err)
		}
	}
	waiting := wait("an approval request", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	requestID := waiting.RuntimeRequests[0].ID

	var queuedOut, queuedErr lockedBuffer
	queuedDone := make(chan error, 1)
	go func() {
		queuedDone <- executeCLI(ctx, homeDir, adapters, &queuedOut, &queuedErr,
			"thread", "send", string(threadID), "then lint", "--queue", "--wait", "--effort", "high")
	}()
	queued := wait("the queued prompt", runIs(1, domain.RunStatusQueued))
	if queued.Thread.ModelSelection.Options["effort"] != "high" {
		t.Fatalf("model flags should reach the running process, got %+v", queued.Thread.ModelSelection)
	}
	printedCommand(t, ctx, &queuedErr, queuedDone, string(requestID)+" --decision accept")
	select {
	case err := <-queuedDone:
		t.Fatalf("a waiting send returned before its run finished: %v", err)
	default:
	}
	secondTerminal("thread", "approve", string(threadID), string(requestID))
	if err := <-queuedDone; err != nil {
		t.Fatalf("queued send: %v", err)
	}
	finished := wait("both runs", runIs(1, domain.RunStatusCompleted))
	if finished.Runs[0].Status != domain.RunStatusCompleted || !strings.Contains(queuedOut.String(), "Done.") {
		t.Fatalf("want both runs completed and the queued reply printed, got %s and %q", finished.Runs[0].Status, queuedOut.String())
	}

	send := func(text string) {
		t.Helper()
		if _, err := owner.Engine().SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdMessageDispatch},
			MessageID:   domain.NewMessageID(),
			Text:        text,
		}); err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
	}
	mockAdapter.EnqueueScript(mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"Vetted."}})
	send("build it")
	wait("the turn to steer", turnRunning(2))
	secondTerminal("thread", "send", string(threadID), "also vet", "--steer")
	wait("the steered run", runIs(2, domain.RunStatusCompleted))
	if steers := mockAdapter.SteerCalls(); len(steers) != 1 || !strings.Contains(steers[0].Message.Text, "also vet") {
		t.Fatalf("the steer should reach the running turn, got %+v", steers)
	}

	mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	send("loop forever")
	wait("the turn to stop", turnRunning(3))
	secondTerminal("thread", "stop", string(threadID))
	wait("the stopped run", runIs(3, domain.RunStatusInterrupted))

	mockAdapter.EnqueueScript(mock.TurnScript{IgnoreInterrupt: true})
	send("hang")
	wait("the turn to hang", turnRunning(4))
	secondTerminal("thread", "stop", "--force", string(threadID))
	wait("the force stopped run", runIs(4, domain.RunStatusInterrupted))

	workflowDir := filepath.Join(repoDir, ".xocode", "workflows")
	if err := os.MkdirAll(workflowDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows: %v", err)
	}
	gate := "name: gate\nversion: 1\nsteps:\n  - id: confirm\n    type: ask\n    title: Proceed?\n    prompt: Proceed?\n    choices:\n      - value: approve\n        label: Approve\n    on_choice:\n      approve: continue\n"
	if err := os.WriteFile(filepath.Join(workflowDir, "gate.yaml"), []byte(gate), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	definition, found, err := workflow.FindByName(homeDir, project.WorkspaceRoot, "gate")
	if err != nil || !found {
		t.Fatalf("load workflow: found=%v err=%v", found, err)
	}
	gated, err := owner.Workflows().Start(ctx, definition, project.ID, project.WorkspaceRoot, nil, "")
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	secondTerminal("workflow", "cancel", string(gated.ID))
	detail, _, err := owner.Workflows().GetRun(ctx, gated.ID)
	if err != nil || detail.Run.Status != domain.WorkflowRunCancelled {
		t.Fatalf("want the workflow cancelled in the running process, got %s (err=%v)", detail.Run.Status, err)
	}
}

func TestASecretAnsweredFromASecondTerminalIsNeverWrittenDown(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(mockAdapter), app.WithWorkerPollInterval(10*time.Millisecond))
	if err != nil {
		t.Fatalf("open owner: %v", err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	repoDir := filepath.Join(t.TempDir(), "deploy")
	initCLITestRepo(t, repoDir)
	project, _, err := owner.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("add project: %v", err)
	}
	created, err := owner.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Deploy",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	threadID := created.Thread.ID
	const secret = "tok-relayed-8c1f"
	answered := make(chan orchestrator.SecretResponse, 1)
	go func() {
		_, response, _ := owner.Engine().RequestSecret(ctx, threadID, domain.SecretRequestSpec{Label: "Deploy token", Reason: "publish"}, time.Minute)
		answered <- response
	}()
	pending, err := owner.Engine().WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	if err != nil {
		t.Fatalf("wait for the secret request: %v", err)
	}

	out, _, err := runCLI(t, homeDir, adapters, "thread", "answer", string(threadID), string(pending.RuntimeRequests[0].ID), "--answer", "value="+secret, "--json")
	if err != nil {
		t.Fatalf("answer from a second terminal: %v", err)
	}
	if response := <-answered; response.Status != orchestrator.SecretStatusSaved || response.Value != secret {
		t.Fatalf("the running process should receive the secret, got %+v", response)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("the answer command must not print the secret, got %s", out)
	}
	if err := filepath.WalkDir(homeDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte(secret)) {
			return fmt.Errorf("%s holds the secret", path)
		}
		return err
	}); err != nil {
		t.Fatalf("the secret must not be stored in the home: %v", err)
	}
}

func TestAWaitingCommandPrintsHowToAnswerFromAnotherTerminal(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", t.TempDir())
	repoDir := filepath.Join(t.TempDir(), "headless")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "go test ./..."},
		TextDeltas: []string{"Tests passed."},
	}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(ctx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "run the tests", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--wait")
	}()
	printed := printedCommand(t, ctx, &stderr, done, "--decision accept")
	if printed[1] != "--home" || printed[2] != homeDir {
		t.Fatalf("the printed command must name the home in use, got %v", printed)
	}
	for _, blank := range []string{"--decision= ", "--option="} {
		args := slices.Concat(printed[3:len(printed)-2], []string{blank})
		if _, _, err := runCLI(t, printed[2], adapters, args...); err == nil {
			t.Fatalf("a blank %q must be rejected instead of approving", blank)
		}
	}
	if _, _, err := runCLI(t, printed[2], adapters, printed[3:]...); err != nil {
		t.Fatalf("run the printed command %v: %v", printed, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("thread start: %v", err)
	}
	if !strings.Contains(stdout.String(), "Tests passed.") {
		t.Fatalf("the waiting command should finish the run, got %q", stdout.String())
	}
}

func TestApprovingFromTheCLIOnlyPicksADecisionTheRequestOffers(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "offered")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		Approval: &mock.ApprovalScript{Kind: domain.RequestKindFileChange, Prompt: "write notes.txt", Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "deny"},
			{Decision: domain.ApprovalDecline, Label: "Reject"},
		}},
		TextDeltas: []string{"Done."},
	}))}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(ctx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "write notes", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--wait")
	}()
	printed := printedCommand(t, ctx, &stderr, done, "--decision accept")
	threadID, requestID := printed[5], printed[6]
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "approve", threadID, requestID, "--decision", "always"); err == nil {
		t.Fatal("approving with a decision the request never offered must fail")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "approve", threadID, requestID, "--decision", "deny"); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("thread start: %v", err)
	}
	request := showThread(t, homeDir, adapters, threadID).RuntimeRequests[0]
	if request.Decision == nil || *request.Decision != domain.ApprovalDecline {
		t.Fatalf("--decision deny must decline the request, got %+v", request)
	}
}

func TestAWaitingCommandPrintsApprovalsOfWorkItKeepsWaitingOn(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "shared")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	out, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--title", "other", "--json")
	if err != nil {
		t.Fatalf("create the other thread: %v", err)
	}
	var other struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &other); err != nil {
		t.Fatalf("decode the other thread: %v\n%s", err, out)
	}
	mockAdapter.EnqueueScript(
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"Mine is done."}},
		mock.TurnScript{
			Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "rm -rf build"},
			TextDeltas: []string{"Other is done."},
		},
	)

	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(ctx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "mine", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--wait")
	}()
	for !strings.Contains(stdout.String(), " started\n") {
		select {
		case err := <-done:
			t.Fatalf("the waiting command ended early: %v", err)
		case <-ctx.Done():
			t.Fatalf("the run was never announced: %q", stdout.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	mine := strings.Fields(stdout.String())[1]
	waitForThread(t, homeDir, adapters, mine, "the running turn", providerTurnRunning(0))

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", string(other.Thread.ID), "clean", "--queue", "--wait=false"); err != nil {
		t.Fatalf("send to the other thread from a second terminal: %v", err)
	}
	pending := waitForThread(t, homeDir, adapters, string(other.Thread.ID), "the other approval", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	printed := printedCommand(t, ctx, &stderr, done, string(pending.RuntimeRequests[0].ID)+" --decision accept")
	if _, _, err := runCLI(t, homeDir, adapters, printed[3:]...); err != nil {
		t.Fatalf("run the printed command %v: %v", printed, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", mine, "finish", "--steer", "--wait=false"); err != nil {
		t.Fatalf("steer the waited run: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("thread start: %v", err)
	}
	if !strings.Contains(stdout.String(), "Mine is done.") {
		t.Fatalf("the waiting command should print its own reply, got %q", stdout.String())
	}
}

func unsettledEffects(t *testing.T, homeDir string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(homeDir, "state.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open state database: %v", err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM outbox_effects WHERE status IN ('pending', 'running')").Scan(&count); err != nil {
		t.Fatalf("count unfinished effects: %v", err)
	}
	return count
}

func showThread(t *testing.T, homeDir string, adapters []provider.ProviderAdapter, threadID string) domain.ThreadProjection {
	t.Helper()
	out, _, err := runCLI(t, homeDir, adapters, "thread", "show", threadID, "--json")
	if err != nil {
		t.Fatalf("thread show: %v", err)
	}
	var proj domain.ThreadProjection
	if err := json.Unmarshal([]byte(out), &proj); err != nil {
		t.Fatalf("decode thread: %v\n%s", err, out)
	}
	return proj
}

func waitForThread(
	t *testing.T,
	homeDir string,
	adapters []provider.ProviderAdapter,
	threadID, want string,
	ready func(domain.ThreadProjection) bool,
) domain.ThreadProjection {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		proj := showThread(t, homeDir, adapters, threadID)
		if ready(proj) {
			return proj
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s, runs %+v", want, proj.Runs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func providerTurnRunning(runIndex int) func(domain.ThreadProjection) bool {
	return func(p domain.ThreadProjection) bool {
		return len(p.Runs) > runIndex && slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool {
			attempt := p.Runs[runIndex].ActiveAttemptID
			return turn.Status == domain.ProviderTurnRunning &&
				turn.RunAttemptID != nil && attempt != nil && *turn.RunAttemptID == *attempt
		})
	}
}

func TestMutatingCommandsFinishTheirWorkBeforeExiting(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "drained")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		TextDeltas:   []string{"Done."},
		DelayPerStep: 50 * time.Millisecond,
	}))}
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runCLI(t, homeDir, adapters, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if left := unsettledEffects(t, homeDir); left != 0 {
			t.Fatalf("%v exited with %d effects unfinished", args, left)
		}
		return out
	}

	started := run("thread", "start", "first", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree")
	if !strings.Contains(started, "status: completed") || !strings.Contains(started, "Done.") {
		t.Fatalf("start should print the finished run and its reply, got %q", started)
	}
	threadID := strings.Fields(started)[1]
	sent := run("thread", "send", threadID, "second")
	if !strings.Contains(sent, "status: completed") || !strings.Contains(sent, "Done.") {
		t.Fatalf("send should print the finished run and its reply, got %q", sent)
	}
	run("checkpoint", "rollback", threadID, "1")
	if proj := showThread(t, homeDir, adapters, threadID); proj.Runs[1].Status != domain.RunStatusRolledBack {
		t.Fatalf("expected the second run rolled back, got %s", proj.Runs[1].Status)
	}
	var forked struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(run("thread", "fork", threadID, "--json")), &forked); err != nil {
		t.Fatalf("decode fork: %v", err)
	}
	run("thread", "delete", forked.ThreadID)
	worktree := showThread(t, homeDir, adapters, threadID).Thread.WorktreePath
	run("thread", "delete", threadID)
	if _, err := os.Stat(worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleting the last thread should have removed its worktree before exiting, got %v", err)
	}
}

func TestThreadRetryRecoversAFailedWorktreeSetup(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "setup")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))}
	if _, _, err := runCLI(t, homeDir, adapters, "project", "add", repoDir); err != nil {
		t.Fatalf("project add: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatalf("open state database: %v", err)
	}
	projects, err := st.Projects().List(context.Background(), false)
	if err != nil || len(projects) != 1 {
		t.Fatalf("expected the added project, got %v: %v", projects, err)
	}
	project := projects[0]
	project.Scripts = []domain.ProjectScript{{Name: "install", Command: "test -f ready || { echo missing; exit 3; }", Setup: true}}
	if err := errors.Join(st.Projects().Upsert(context.Background(), project), st.Close()); err != nil {
		t.Fatalf("save setup script: %v", err)
	}

	started, _, err := runCLI(t, homeDir, adapters, "thread", "start", "go", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree")
	if err == nil || !strings.Contains(err.Error(), `setup script "install" exited with status 3`) || !strings.Contains(err.Error(), "thread retry") {
		t.Fatalf("expected the failed setup script and how to retry, got %v\n%s", err, started)
	}
	threadID := strings.Fields(started)[1]
	if err := os.WriteFile(filepath.Join(showThread(t, homeDir, adapters, threadID).Thread.WorktreePath, "ready"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	retried, _, err := runCLI(t, homeDir, adapters, "thread", "retry", threadID)
	if err != nil || !strings.Contains(retried, "status: completed") || !strings.Contains(retried, "Done.") {
		t.Fatalf("retry should run the first turn after setup succeeds, got %v\n%s", err, retried)
	}
}

func TestQueuedMessagesReportTheirOutcomeAndCanBeManaged(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "queued")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runCLI(t, homeDir, adapters, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	threadID := strings.Fields(run(
		"thread", "start", "first", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
	))[1]
	queue := func() []string {
		t.Helper()
		var entries []struct {
			RunID string `json:"runId"`
			Text  string `json:"text"`
			Held  bool   `json:"held"`
		}
		if err := json.Unmarshal([]byte(run("thread", "queue", "list", threadID, "--json")), &entries); err != nil {
			t.Fatalf("decode queue: %v", err)
		}
		described := make([]string, len(entries))
		for i, entry := range entries {
			described[i] = fmt.Sprintf("%s held=%v %s", entry.Text, entry.Held, entry.RunID)
		}
		return described
	}
	expectQueue := func(want ...string) []string {
		t.Helper()
		got := queue()
		runIDs := make([]string, len(got))
		prefixes := make([]string, len(got))
		for i, entry := range got {
			cut := strings.LastIndex(entry, " ")
			prefixes[i], runIDs[i] = entry[:cut], entry[cut+1:]
		}
		if !slices.Equal(prefixes, want) {
			t.Fatalf("queue = %q, want %q", prefixes, want)
		}
		return runIDs
	}
	send := func(args ...string) <-chan error {
		done := make(chan error, 1)
		go func() {
			var out, errOut lockedBuffer
			done <- executeCLI(ctx, homeDir, adapters, &out, &errOut, append([]string{"thread", "send", threadID}, args...)...)
		}()
		return done
	}
	expectFailure := func(done <-chan error, parts ...string) {
		t.Helper()
		err := <-done
		for _, part := range parts {
			if err == nil || !strings.Contains(err.Error(), part) {
				t.Fatalf("send error = %v, want it to mention %q", err, part)
			}
		}
	}

	mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	looping := send("loop")
	waitForThread(t, homeDir, adapters, threadID, "the running turn", providerTurnRunning(1))
	alpha := send("alpha", "--queue")
	waitForThread(t, homeDir, adapters, threadID, "alpha", func(p domain.ThreadProjection) bool { return len(p.Runs) == 3 })
	beta := send("beta", "--queue")
	waitForThread(t, homeDir, adapters, threadID, "beta", func(p domain.ThreadProjection) bool { return len(p.Runs) == 4 })
	runIDs := expectQueue("alpha held=false", "beta held=false")
	run("thread", "queue", "move", threadID, runIDs[1], "--before", runIDs[0])
	expectQueue("beta held=false", "alpha held=false")
	run("thread", "stop", threadID)
	expectFailure(looping, "ended with status interrupted")
	resumeHint := "thread queue resume " + threadID
	expectFailure(alpha, "held in the queue", resumeHint)
	expectFailure(beta, "held in the queue", resumeHint)

	runIDs = expectQueue("beta held=true", "alpha held=true")
	run("thread", "queue", "cancel", threadID, runIDs[1])
	expectQueue("beta held=true")

	mockAdapter.EnqueueScript(mock.TurnScript{StartTurnErr: errors.New("provider unavailable")})
	expectFailure(send("gamma"), "held in the queue", resumeHint)
	runIDs = expectQueue("gamma held=true")

	started := run("thread", "queue", "start", threadID, runIDs[0])
	if !strings.Contains(started, "status: completed") {
		t.Fatalf("queue start should wait for the run, got %q", started)
	}
	expectQueue()

	mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	looping = send("loop again")
	waitForThread(t, homeDir, adapters, threadID, "the second loop", providerTurnRunning(5))
	delta := send("delta", "--queue")
	waitForThread(t, homeDir, adapters, threadID, "delta", func(p domain.ThreadProjection) bool { return len(p.Runs) == 7 })
	run("thread", "stop", threadID)
	expectFailure(looping, "ended with status interrupted")
	expectFailure(delta, "held in the queue")
	resumed := run("thread", "queue", "resume", threadID)
	if !strings.Contains(resumed, "status: completed") {
		t.Fatalf("queue resume should wait for the released run, got %q", resumed)
	}
	expectQueue()

	mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	looping = send("third loop")
	waitForThread(t, homeDir, adapters, threadID, "the third loop", providerTurnRunning(7))
	epsilon := send("epsilon", "--queue")
	waitForThread(t, homeDir, adapters, threadID, "epsilon", func(p domain.ThreadProjection) bool { return len(p.Runs) == 9 })
	run("thread", "stop", threadID)
	expectFailure(looping, "ended with status interrupted")
	expectFailure(epsilon, "held in the queue")
	mockAdapter.EnqueueScript(mock.TurnScript{BackgroundWork: true})
	mockAdapter.EnqueueScript(mock.TurnScript{FailWith: &domain.ProviderFailure{
		Class: domain.FailureClassProviderError, Message: "the build broke",
	}})
	resumed, _, err := runCLI(t, homeDir, adapters, "thread", "queue", "resume", threadID)
	if err == nil || !strings.Contains(err.Error(), "the build broke") || !strings.Contains(resumed, "status: failed") {
		t.Fatalf("queue resume should report the failed continuation, got %v\n%s", err, resumed)
	}
	if left := unsettledEffects(t, homeDir); left != 0 {
		t.Fatalf("%d effects left unfinished", left)
	}
}

func TestInterruptingAWaitingCommandStopsItsThread(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "interrupted")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(
		mock.WithInstanceID("mock"),
		mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}),
	)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	commandCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(commandCtx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "loop", "--project", repoDir, "--provider", "mock", "--model", "mock-1")
	}()
	for !strings.Contains(stdout.String(), " started\n") {
		select {
		case err := <-done:
			t.Fatalf("start ended before it was interrupted: %v", err)
		case <-ctx.Done():
			t.Fatalf("the run was never announced: %q", stdout.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	threadID := strings.Fields(stdout.String())[1]
	waitForThread(t, homeDir, adapters, threadID, "the running turn", providerTurnRunning(0))

	interrupt()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("an interrupted command should say so, got %v", err)
	}
	proj := showThread(t, homeDir, adapters, threadID)
	if proj.Runs[0].Status != domain.RunStatusInterrupted || proj.ProviderTurns[0].Status != domain.ProviderTurnInterrupted {
		t.Fatalf("the provider turn should have been interrupted, got run=%s turn=%s",
			proj.Runs[0].Status, proj.ProviderTurns[0].Status)
	}
	if left := unsettledEffects(t, homeDir); left != 0 {
		t.Fatalf("%d effects left unfinished", left)
	}
}

func TestAttachedFilesReachTheProviderAndRejectedOnesLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "attach")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	evidence := filepath.Join(t.TempDir(), "evidence.log")
	if err := os.WriteFile(evidence, []byte("stack trace"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runCLI(t, homeDir, adapters, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	stored := func() []string {
		matches, err := filepath.Glob(filepath.Join(homeDir, "attachments", "*", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return matches
	}

	started := run("thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--attach", evidence)
	threadID := strings.Fields(started)[1]
	run("thread", "send", threadID, "--attach", evidence, "--attach", evidence)

	var sent []domain.ChatAttachment
	for i, start := range mockAdapter.StartCalls() {
		if len(start.Message.Attachments) != i+1 {
			t.Fatalf("turn %d received %+v", i+1, start.Message.Attachments)
		}
		sent = append(sent, start.Message.Attachments...)
	}
	if len(sent) != 3 {
		t.Fatalf("expected both prompts to carry their attachments, got %+v", sent)
	}
	shown := run("thread", "show", threadID)
	for _, attachment := range sent {
		content, err := os.ReadFile(attachment.Path)
		if err != nil || string(content) != "stack trace" || !strings.HasPrefix(attachment.Path, filepath.Join(homeDir, "attachments")) {
			t.Fatalf("attachment %+v is not a readable copy in the home: %q %v", attachment, content, err)
		}
		if !strings.Contains(shown, fmt.Sprintf("attached file %q at %s", "evidence.log", attachment.Path)) {
			t.Fatalf("thread show does not list %s:\n%s", attachment.Path, shown)
		}
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", threadID, "look", "--attach", evidence, "--attach", missing); err == nil {
		t.Fatal("a missing attachment should reject the message")
	}
	if got := len(stored()); got != 3 || len(mockAdapter.StartCalls()) != 2 {
		t.Fatalf("a rejected attachment left %d copies and %d turns", got, len(mockAdapter.StartCalls()))
	}

	run("thread", "delete", threadID)
	if left := stored(); len(left) != 0 {
		t.Fatalf("deleting the thread left its attachments behind: %v", left)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "thread", "show", threadID, "--json"); err == nil {
		t.Fatalf("a deleted thread should not be shown:\n%s", out)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", threadID, "look", "--attach", evidence); err == nil {
		t.Fatal("a deleted thread should reject the message")
	}
	if left := stored(); len(left) != 0 {
		t.Fatalf("a refused message left its attachment behind: %v", left)
	}
}

func TestMergeBackHandsAForkToItsParent(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "merged")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runCLI(t, homeDir, adapters, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}

	parent := strings.Fields(run("thread", "start", "groundwork", "--project", repoDir, "--provider", "mock", "--model", "mock-1"))[1]
	var forked struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(run("thread", "fork", parent, "--json")), &forked); err != nil {
		t.Fatalf("decode fork: %v", err)
	}
	run("thread", "send", forked.ThreadID, "an idea from the fork")
	run("thread", "send", forked.ThreadID, "a later fork detail")
	forkRuns := showThread(t, homeDir, adapters, forked.ThreadID).Runs

	if out := run("thread", "merge-back", forked.ThreadID, "--run", string(forkRuns[0].ID)); !strings.Contains(out, "into "+parent) {
		t.Fatalf("merge-back should name the parent thread, got %q", out)
	}
	run("thread", "send", parent, "use it")
	starts := mockAdapter.StartCalls()
	received := fmt.Sprint(starts[len(starts)-1].AppContext)
	if !strings.Contains(received, "an idea from the fork") || strings.Contains(received, "a later fork detail") {
		t.Fatalf("the parent should receive the fork up to the chosen run, got %q", received)
	}
	if out, _, err := runCLI(t, homeDir, adapters, "thread", "merge-back", parent); err == nil {
		t.Fatalf("merging back a thread that is not a fork should fail, got %q", out)
	}
}

func TestAnAgentDelegatesThroughTheBridgeAndTheCommandPrintsTheReport(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", t.TempDir())
	repoDir := filepath.Join(t.TempDir(), "delegating")
	initCLITestRepo(t, repoDir)
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"Delegated the research."}},
		mock.TurnScript{TextDeltas: []string{"The child found it."}},
		mock.TurnScript{TextDeltas: []string{"The parent used the findings."}},
	))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(ctx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "research this", "--project", repoDir, "--provider", "mock", "--model", "mock-1")
	}()
	var threadID string
	var tools provider.ToolServer
	for offered := false; !offered; time.Sleep(10 * time.Millisecond) {
		if _, started, found := strings.Cut(stdout.String(), "thr_"); found {
			fields := strings.FieldsFunc(started, func(r rune) bool { return r != '-' && !unicode.IsLetter(r) && !unicode.IsDigit(r) })
			if len(fields) > 0 {
				threadID = "thr_" + fields[0]
				tools, offered = mockAdapter.ToolServer(domain.ThreadID(threadID))
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("the running agent was never offered tools: %s%s", stdout.String(), stderr.String())
		}
	}
	waitForThread(t, homeDir, adapters, threadID, "the running turn", providerTurnRunning(0))

	t.Setenv(provider.ToolServerURLEnv, tools.URL)
	t.Setenv(provider.ToolServerTokenEnv, tools.Token)
	bridgeIn, agentOut := io.Pipe()
	agentIn, bridgeOut := io.Pipe()
	bridge := cli.NewRootCommand()
	bridge.SetIn(bridgeIn)
	bridge.SetOut(bridgeOut)
	bridge.SetArgs([]string{app.MCPBridgeCommand})
	bridged := make(chan error, 1)
	go func() { bridged <- bridge.ExecuteContext(ctx) }()
	agent, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx, &mcp.IOTransport{Reader: agentIn, Writer: agentOut}, nil)
	if err != nil {
		t.Fatalf("connect through the bridge: %v", err)
	}
	delegated, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "delegate_task", Arguments: map[string]any{"task": "find the cause"}})
	if err != nil || delegated.IsError {
		t.Fatalf("delegate_task through the bridge: %v %+v", err, delegated)
	}
	waitForThread(t, homeDir, adapters, threadID, "the queued task report", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2
	})
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", threadID, "wrap up", "--steer"); err != nil {
		t.Fatalf("finish the parent turn: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("thread start: %v\n%s", err, stderr.String())
	}
	if printed := stdout.String(); !strings.Contains(printed, "The parent used the findings.") {
		t.Fatalf("the waiting command should print the answer to the task report, got %q", printed)
	}
	task := showThread(t, homeDir, adapters, threadID).Subagents[0]
	shown, _, err := runCLI(t, homeDir, adapters, "thread", "show", threadID)
	if err != nil {
		t.Fatalf("thread show: %v", err)
	}
	for _, want := range []string{"find the cause", "completed", string(*task.ChildThreadID), "The child found it."} {
		_, subagents, _ := strings.Cut(shown, "Subagents (1):")
		listed, _, _ := strings.Cut(subagents, "\n\n")
		if !strings.Contains(listed, want) {
			t.Fatalf("thread show should list the subagent with %q, got:\n%s", want, shown)
		}
	}

	if err := agent.Close(); err != nil {
		t.Fatalf("close the agent connection: %v", err)
	}
	select {
	case <-bridged:
	case <-ctx.Done():
		t.Fatal("the bridge should exit when its agent disconnects")
	}
}

func TestTheBridgeRefusesToRunWithoutItsServer(t *testing.T) {
	t.Setenv(provider.ToolServerURLEnv, "")
	t.Setenv(provider.ToolServerTokenEnv, "")
	_, _, err := runCLI(t, t.TempDir(), nil, app.MCPBridgeCommand)
	if err == nil || !strings.Contains(err.Error(), provider.ToolServerTokenEnv) {
		t.Fatalf("running the bridge by hand should explain what it needs, got %v", err)
	}
}

func TestAWaitingCommandCoversBackgroundWorkAndItsContinuation(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "background")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
		mock.TurnScript{BackgroundWork: true, TextDeltas: []string{"Started the build."}},
		mock.TurnScript{DelayPerStep: 50 * time.Millisecond, TextDeltas: []string{"The build passed."}},
	))}

	stdout, stderr, err := runCLI(t, homeDir, adapters,
		"thread", "start", "build it", "--project", repoDir, "--provider", "mock", "--model", "mock-1")
	if err != nil {
		t.Fatalf("thread start: %v\n%s", err, stderr)
	}
	for _, want := range []string{"Started the build.", "Note: Continuing after background work finished", "The build passed."} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("the command should report %q, got:\n%s", want, stdout)
		}
	}
	if left := unsettledEffects(t, homeDir); left != 0 {
		t.Fatalf("the command left %d effects unfinished", left)
	}

	failedHome := t.TempDir()
	background := mock.TurnScript{BackgroundWork: true, TextDeltas: []string{"Started the build."}}
	broken := mock.TurnScript{FailWith: &domain.ProviderFailure{
		Class: domain.FailureClassProviderError, Message: "the build broke",
	}}
	failing := []provider.ProviderAdapter{
		mock.New(mock.WithInstanceID("mock"), mock.WithScripts(background, broken, background, broken)),
	}
	stdout, _, err = runCLI(t, failedHome, failing,
		"thread", "start", "build it", "--project", repoDir, "--provider", "mock", "--model", "mock-1")
	if err == nil || !strings.Contains(err.Error(), "the build broke") {
		t.Fatalf("thread start should fail with the continuation, got %v\n%s", err, stdout)
	}
	threadID := strings.Fields(stdout)[1]
	stdout, _, err = runCLI(t, failedHome, failing, "thread", "send", threadID, "build again", "--json")
	var sent struct {
		Error string `json:"error"`
	}
	if decodeErr := json.Unmarshal([]byte(stdout), &sent); decodeErr != nil {
		t.Fatalf("decode send output: %v\n%s", decodeErr, stdout)
	}
	if err == nil || !strings.Contains(sent.Error, "the build broke") {
		t.Fatalf("thread send should fail with the continuation, got %v and %q", err, sent.Error)
	}
}

type cliFailingDiscoverAdapter struct {
	*mock.Adapter
}

func (a *cliFailingDiscoverAdapter) DiscoverModels(context.Context) (provider.ModelCatalog, error) {
	return provider.ModelCatalog{}, errors.New("discovery unavailable")
}

func TestCLIBuildInfoWorktreeDefaultsValidationAndDiagnostics(t *testing.T) {
	t.Parallel()

	t.Run("ResolveBuildInfo falls back to debug.BuildInfo and respects ldflags", func(t *testing.T) {
		t.Parallel()
		info := &debug.BuildInfo{
			Main: debug.Module{Version: "v0.9.1"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "abcdef0123456789deadbeef"},
				{Key: "vcs.time", Value: "2026-12-01T12:00:00Z"},
				{Key: "vcs.modified", Value: "true"},
			},
		}
		got := cli.ResolveBuildInfo("0.1.0", "dev", "unknown", info)
		if got.Version != "0.9.1" || got.Commit != "abcdef012345-dirty" || got.BuildDate != "2026-12-01T12:00:00Z" {
			t.Fatalf("unexpected fallback BuildInfo: %+v", got)
		}
		overridden := cli.ResolveBuildInfo("1.2.3", "cafebabe", "2026-12-02", info)
		if overridden.Version != "1.2.3" || overridden.Commit != "cafebabe" || overridden.BuildDate != "2026-12-02" {
			t.Fatalf("expected explicit ldflags to win, got %+v", overridden)
		}
	})

	t.Run("thread start honors defaults.use_worktree and --branch/--base", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		repoDir := filepath.Join(t.TempDir(), "wt-repo")
		initCLITestRepo(t, repoDir)

		cfg := config.DefaultConfig(homeDir)
		cfg.Defaults.UseWorktree = true
		if err := config.Save(cfg); err != nil {
			t.Fatalf("config.Save: %v", err)
		}
		adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		out, _, err := runCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--effort", "minimal", "--json")
		if err != nil {
			t.Fatalf("thread start with default use_worktree: %v", err)
		}
		var started struct {
			Thread domain.AppThread `json:"thread"`
		}
		if err := json.Unmarshal([]byte(out), &started); err != nil {
			t.Fatalf("unmarshal started thread: %v\n%s", err, out)
		}
		if started.Thread.WorktreePath == "" {
			t.Fatalf("expected worktree created from config defaults.use_worktree=true, got %+v", started.Thread)
		}
		if started.Thread.ModelSelection.Options["effort"] != "minimal" {
			t.Fatalf("expected effort=minimal preserved, got %+v", started.Thread.ModelSelection.Options)
		}

		out, _, err = runCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false", "--json")
		if err != nil {
			t.Fatalf("thread start with --worktree=false: %v", err)
		}
		var noWT struct {
			Thread domain.AppThread `json:"thread"`
		}
		if err := json.Unmarshal([]byte(out), &noWT); err != nil {
			t.Fatalf("unmarshal no-worktree thread: %v", err)
		}
		if noWT.Thread.WorktreePath != "" {
			t.Fatalf("expected --worktree=false to override config default, got %q", noWT.Thread.WorktreePath)
		}

		if _, _, err := runCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false", "--branch", "feat-err"); err == nil {
			t.Fatalf("expected error when combining --worktree=false with --branch")
		}

		homeBranch := t.TempDir()
		out, _, err = runCLI(t, homeBranch, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--branch", "feat-implied-wt", "--json")
		if err != nil {
			t.Fatalf("thread start with --branch implying worktree: %v", err)
		}
		var implied struct {
			Thread domain.AppThread `json:"thread"`
		}
		if err := json.Unmarshal([]byte(out), &implied); err != nil {
			t.Fatalf("unmarshal implied worktree thread: %v", err)
		}
		if implied.Thread.WorktreePath == "" || implied.Thread.Branch != "feat-implied-wt" {
			t.Fatalf("expected --branch to imply worktree, got path=%q branch=%q", implied.Thread.WorktreePath, implied.Thread.Branch)
		}
	})

	t.Run("mutually exclusive flags and workflow status validation reject invalid input", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		for _, args := range [][]string{
			{"thread", "send", "thr_1", "hello", "--steer", "--queue"},
			{"thread", "fork", "thr_1", "--run", "run_1", "--checkpoint", "cp_1"},
			{"thread", "approve", "thr_1", "req_1", "--decision", "accept", "--option", "1"},
			{"workflow", "list", "--status", "bogus"},
		} {
			if _, _, err := runCLI(t, homeDir, adapters, args...); err == nil {
				t.Fatalf("expected validation error for %v", args)
			}
		}
	})

	t.Run("workflow run and resume print actionable pending ask commands", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		repoDir := filepath.Join(t.TempDir(), "wf-asks")
		initCLITestRepo(t, repoDir)
		wfPath := filepath.Join(repoDir, ".xocode", "workflows", "two-gates.yaml")
		if err := os.MkdirAll(filepath.Dir(wfPath), 0o755); err != nil {
			t.Fatalf("mkdir workflows: %v", err)
		}
		wfYAML := `name: two-gates
version: 1
steps:
  - id: first_gate
    type: ask
    prompt: "Approve first gate?"
    choices:
      - value: go
        label: Go
      - value: abort
        label: Abort
        require_reason: true
    on_choice:
      go: continue
      abort: cancel
  - id: second_gate
    type: ask
    prompt: "Approve second gate?"
    choices:
      - value: ship
        label: Ship
    on_choice:
      ship: continue
`
		if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
			t.Fatalf("write workflow: %v", err)
		}
		adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		out, _, err := runCLI(t, homeDir, adapters, "workflow", "run", "two-gates", "--project", repoDir)
		if err != nil {
			t.Fatalf("workflow run: %v", err)
		}
		if !strings.Contains(out, "workflow answer ") || !strings.Contains(out, "--choice go --resume") || !strings.Contains(out, "--choice abort") {
			t.Fatalf("expected workflow run to print actionable answer commands, got:\n%s", out)
		}

		asksOut, _, err := runCLI(t, homeDir, adapters, "workflow", "asks", "--json")
		if err != nil {
			t.Fatalf("workflow asks: %v", err)
		}
		var asks []domain.WorkflowAsk
		if err := json.Unmarshal([]byte(asksOut), &asks); err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %s (err=%v)", asksOut, err)
		}
		if _, _, err := runCLI(t, homeDir, adapters, "workflow", "answer", string(asks[0].WorkflowRunID), string(asks[0].ID), "--choice", "go"); err != nil {
			t.Fatalf("workflow answer first gate: %v", err)
		}

		resumeOut, _, err := runCLI(t, homeDir, adapters, "workflow", "resume", string(asks[0].WorkflowRunID))
		if err != nil {
			t.Fatalf("workflow resume: %v", err)
		}
		if !strings.Contains(resumeOut, "Pending ask ") || !strings.Contains(resumeOut, "--choice ship --resume") {
			t.Fatalf("expected workflow resume to print the second pending ask and answer command, got:\n%s", resumeOut)
		}
	})

	t.Run("provider models reports actual fallback source and doctor prints git and providers", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		adapters := []provider.ProviderAdapter{
			&cliFailingDiscoverAdapter{Adapter: mock.New(mock.WithInstanceID("mock-fail-live"))},
		}

		out, _, err := runCLI(t, homeDir, adapters, "provider", "models", "--json")
		if err != nil {
			t.Fatalf("provider models --json: %v", err)
		}
		var entries []struct {
			InstanceID string `json:"instanceId"`
			Available  bool   `json:"available"`
			Source     string `json:"source"`
		}
		if err := json.Unmarshal([]byte(out), &entries); err != nil {
			t.Fatalf("unmarshal provider models: %v\n%s", err, out)
		}
		var found bool
		for _, entry := range entries {
			if entry.InstanceID == "mock-fail-live" {
				found = true
				if !entry.Available || entry.Source != "fallback" {
					t.Fatalf("expected available adapter with failed live discovery to report source=fallback, got %+v", entry)
				}
			}
		}
		if !found {
			t.Fatalf("mock-fail-live missing from provider models output: %+v", entries)
		}

		docOut, _, err := runCLI(t, homeDir, adapters, "doctor")
		if err != nil {
			t.Fatalf("doctor: %v", err)
		}
		for _, want := range []string{"Git:               available", "Events / Receipts: ", "Providers:", "mock-fail-live [mock]: available"} {
			if !strings.Contains(docOut, want) {
				t.Fatalf("doctor output missing %q:\n%s", want, docOut)
			}
		}
	})

	t.Run("watchRequests announces a second concurrent pending approval on the same thread", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		repoDir := filepath.Join(t.TempDir(), "concurrent-approvals")
		initCLITestRepo(t, repoDir)

		req1 := domain.NewRuntimeRequestID()
		req2 := domain.NewRuntimeRequestID()
		mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: req1,
					Kind:      domain.RequestKindCommand,
					Prompt:    "Run first command?",
				},
				TextDeltas: []string{"first done"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))
		adapters := []provider.ProviderAdapter{mockAdapter}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		owner, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		if err != nil {
			t.Fatalf("open owner app: %v", err)
		}
		defer func() { _ = owner.Close(context.Background()) }()

		project, _, err := owner.EnsureProject(ctx, repoDir)
		if err != nil {
			t.Fatalf("EnsureProject: %v", err)
		}
		created, err := owner.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Concurrent approvals",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		threadID := created.Thread.ID
		waiting, err := owner.Engine().WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		if err != nil {
			t.Fatalf("wait for first approval: %v", err)
		}

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var queuedOut, queuedErr lockedBuffer
		queuedDone := make(chan error, 1)
		go func() {
			queuedDone <- executeCLI(watchCtx, homeDir, adapters, &queuedOut, &queuedErr,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait")
		}()

		printedCommand(t, ctx, &queuedErr, queuedDone, string(req1)+" --decision accept")

		updated := orchestrator.CloneProjection(waiting)
		updated.RuntimeRequests = append(updated.RuntimeRequests, domain.RuntimeRequest{
			ID:        req2,
			ThreadID:  threadID,
			RunID:     waiting.RuntimeRequests[0].RunID,
			Kind:      domain.RequestKindCommand,
			Status:    domain.RuntimeRequestPending,
			Prompt:    "Run second command?",
			CreatedAt: time.Now().UTC(),
		})
		if err := owner.Store().Projections().Upsert(ctx, updated, 999); err != nil {
			t.Fatalf("Projections.Upsert with second pending request: %v", err)
		}

		printedCommand(t, ctx, &queuedErr, queuedDone, string(req2)+" --decision accept")
		watchCancel()
		<-queuedDone
	})
}

func TestRootNonTTYNonGitAndTypoSuggestions(t *testing.T) {
	t.Run("non-TTY stdin and stdout reject interactive TUI cleanly", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open %s: %v", os.DevNull, err)
		}
		defer func() { _ = devNull.Close() }()

		if cli.IsInteractiveTTY(devNull, devNull) {
			t.Fatalf("expected IsInteractiveTTY(%s) to be false", os.DevNull)
		}

		called := false
		var stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithStdin(devNull),
			cli.WithStreams(devNull, &stderr),
			cli.WithTUIRunner(func(context.Context, cli.TUIRequest) error {
				called = true
				return nil
			}),
		)
		root.SetArgs([]string{"--home", homeDir})
		err = root.ExecuteContext(context.Background())
		if err == nil {
			t.Fatalf("expected non-TTY TUI invocation to fail")
		}
		if called {
			t.Fatalf("expected TUI runner not to be called when non-TTY")
		}
		for _, want := range []string{"terminal", "xocode --help", "xocode thread start"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("expected non-TTY error to mention %q, got: %v", want, err)
			}
		}
	})

	t.Run("typoed subcommands report unknown command with suggestion instead of workspace path", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		for _, args := range [][]string{
			{"--home", homeDir, "threads"},
			{"--home", homeDir, "threads", "list"},
		} {
			root := cli.NewRootCommand(
				cli.WithStreams(&stdout, &stderr),
				cli.WithTUIRunner(func(context.Context, cli.TUIRequest) error { return nil }),
			)
			root.SetArgs(args)
			err := root.ExecuteContext(context.Background())
			if err == nil {
				t.Fatalf("expected error for typoed subcommand %v", args)
			}
			if !strings.Contains(err.Error(), `unknown command "threads"`) || !strings.Contains(err.Error(), "Did you mean this?\n\tthread") {
				t.Fatalf("expected unknown command with suggestion for thread on %v, got: %v", args, err)
			}
		}

		rootPath := cli.NewRootCommand(
			cli.WithStreams(&stdout, &stderr),
			cli.WithTUIRunner(func(context.Context, cli.TUIRequest) error { return nil }),
		)
		rootPath.SetArgs([]string{"--home", homeDir, "./definitely-missing-dir"})
		err := rootPath.ExecuteContext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "workspace path") {
			t.Fatalf("expected workspace path error for explicit relative path, got: %v", err)
		}
	})

	t.Run("non-git cwd auto-registers project on root TUI launch", func(t *testing.T) {
		homeDir := t.TempDir()
		nonGitDir := filepath.Join(t.TempDir(), "plain-folder")
		if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
			t.Fatalf("mkdir nonGitDir: %v", err)
		}
		t.Chdir(nonGitDir)

		var gotReq cli.TUIRequest
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
			cli.WithTUIRunner(func(_ context.Context, req cli.TUIRequest) error {
				gotReq = req
				return nil
			}),
		)
		root.SetArgs([]string{"--home", homeDir})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("root launch in non-git dir: %v", err)
		}
		if gotReq.InitialProject == "" {
			t.Fatalf("expected InitialProject to be auto-registered for non-git cwd")
		}
	})
}

func TestThreadPromptSourcesWaitFalseOutputModesAndProgress(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "prompt-repo")
	initCLITestRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	t.Run("stdin and --file prompt sources with --output-only and progress streaming", func(t *testing.T) {
		mockAdapter.EnqueueScript(mock.TurnScript{
			ToolCalls: []mock.ToolCallScript{
				{
					ItemID:   "itm_cmd_1",
					Type:     domain.TurnItemCommandExecution,
					ToolName: "bash",
					Command:  "go test ./...",
					ExitCode: 0,
				},
				{
					ItemID:   "itm_late_meta",
					Type:     domain.TurnItemCommandExecution,
					ToolName: "bash",
					Command:  "",
					ExitCode: 0,
				},
				{
					ItemID:   "itm_late_meta",
					Type:     domain.TurnItemCommandExecution,
					ToolName: "bash",
					Command:  "make check",
					ExitCode: 0,
				},
			},
			TextDeltas:   []string{"All tests green."},
			DelayPerStep: 5 * time.Millisecond,
		})

		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithAppOptions(
				app.WithExtraAdapters(adapters...),
				app.WithWorkerCount(2),
				app.WithWorkerPollInterval(10*time.Millisecond),
			),
			cli.WithStdin(strings.NewReader("Check test suite\n")),
			cli.WithStreams(&stdout, &stderr),
		)
		root.SetArgs([]string{"--home", homeDir, "thread", "start", "-", "--project", repoDir, "--provider", "mock", "--model", "mock-1"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("thread start from stdin: %v\nstderr=%s", err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "All tests green.") {
			t.Fatalf("expected assistant reply on stdout, got: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "> Running: go test ./...") {
			t.Fatalf("expected streamed tool progress on stderr, got: %q", stderr.String())
		}
		if !strings.Contains(stderr.String(), "> Running: make check") {
			t.Fatalf("expected late-populated command progress on stderr, got: %q", stderr.String())
		}

		promptFile := filepath.Join(t.TempDir(), "prompt.txt")
		if err := os.WriteFile(promptFile, []byte("Reply concisely from file\n"), 0o644); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		mockAdapter.EnqueueScript(mock.TurnScript{
			ToolCalls: []mock.ToolCallScript{
				{
					ItemID:   "itm_read_1",
					Type:     domain.TurnItemFileRead,
					FileName: "README.md",
				},
			},
			TextDeltas:   []string{"Concise reply."},
			DelayPerStep: 5 * time.Millisecond,
		})
		outOnly, errOnly, err := runCLI(t, homeDir, adapters,
			"thread", "start", "--file", promptFile, "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--output-only")
		if err != nil {
			t.Fatalf("thread start --file --output-only: %v", err)
		}
		if outOnly != "Concise reply.\n" {
			t.Fatalf("expected only assistant reply on stdout, got: %q", outOnly)
		}
		if errOnly != "" {
			t.Fatalf("expected no stderr progress with --output-only, got: %q", errOnly)
		}

		if _, _, err := runCLI(t, homeDir, adapters, "thread", "start", "extra", "--file", promptFile); err == nil {
			t.Fatalf("expected error combining --file with positional prompt")
		}
		if _, _, err := runCLI(t, homeDir, adapters, "thread", "start", "hi", "--output-only", "--json"); err == nil {
			t.Fatalf("expected error combining --output-only with --json")
		}
		if _, _, err := runCLI(t, homeDir, adapters, "thread", "start", "hi", "--output-only", "--wait=false"); err == nil {
			t.Fatalf("expected error combining --output-only with --wait=false")
		}
	})

	t.Run("--wait=false rejects standalone turns and returns immediately when relayed", func(t *testing.T) {
		standaloneHome := t.TempDir()
		standaloneRepo := filepath.Join(t.TempDir(), "standalone-repo")
		initCLITestRepo(t, standaloneRepo)
		standaloneAdapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		if _, _, err := runCLI(t, standaloneHome, standaloneAdapters,
			"thread", "start", "Say hello", "--project", standaloneRepo, "--provider", "mock", "--model", "mock-1", "--wait=false"); err == nil ||
			!strings.Contains(err.Error(), "no background daemon") {
			t.Fatalf("expected standalone thread start with prompt and --wait=false to fail cleanly, got: %v", err)
		}

		idleOut, _, err := runCLI(t, standaloneHome, standaloneAdapters,
			"thread", "start", "--project", standaloneRepo, "--provider", "mock", "--model", "mock-1", "--title", "Idle", "--wait=false", "--json")
		if err != nil {
			t.Fatalf("idle thread start --wait=false should succeed: %v", err)
		}
		var idleResp struct {
			Thread domain.AppThread `json:"thread"`
		}
		if err := json.Unmarshal([]byte(idleOut), &idleResp); err != nil || idleResp.Thread.ID == "" {
			t.Fatalf("unexpected idle thread JSON: %s (err=%v)", idleOut, err)
		}
		if _, _, err := runCLI(t, standaloneHome, standaloneAdapters,
			"thread", "send", string(idleResp.Thread.ID), "Say hello", "--wait=false"); err == nil ||
			!strings.Contains(err.Error(), "running xocode session") {
			t.Fatalf("expected standalone thread send --wait=false to fail cleanly, got: %v", err)
		}
		showAfter, _, err := runCLI(t, standaloneHome, standaloneAdapters, "thread", "show", string(idleResp.Thread.ID), "--json")
		if err != nil {
			t.Fatalf("thread show after rejected --wait=false: %v", err)
		}
		var projAfter domain.ThreadProjection
		if err := json.Unmarshal([]byte(showAfter), &projAfter); err != nil {
			t.Fatalf("unmarshal projAfter: %v", err)
		}
		if len(projAfter.Runs) != 0 {
			t.Fatalf("expected no interrupted runs left behind, got %d runs", len(projAfter.Runs))
		}

		waitHome := t.TempDir()
		waitRepo := filepath.Join(t.TempDir(), "wait-repo")
		initCLITestRepo(t, waitRepo)

		blocker := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: domain.NewRuntimeRequestID(),
					Kind:      domain.RequestKindCommand,
					Prompt:    "Block until approved",
				},
				TextDeltas: []string{"done after approval"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))
		waitAdapters := []provider.ProviderAdapter{blocker}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		owner, err := app.Open(ctx, app.WithHomeDir(waitHome), app.WithExtraAdapters(blocker), app.WithDisableCheckpoints(true))
		if err != nil {
			t.Fatalf("open owner: %v", err)
		}
		defer func() { _ = owner.Close(context.Background()) }()

		proj, _, err := owner.EnsureProject(ctx, waitRepo)
		if err != nil {
			t.Fatalf("EnsureProject: %v", err)
		}
		created, err := owner.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      proj.ID,
			Title:          "Blocking Thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "block"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		if _, err := owner.Engine().WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		}); err != nil {
			t.Fatalf("wait for pending approval: %v", err)
		}

		var out, errBuf bytes.Buffer
		sendCtx, sendCancel := context.WithTimeout(ctx, 2*time.Second)
		defer sendCancel()
		if err := executeCLI(sendCtx, waitHome, waitAdapters, &out, &errBuf,
			"thread", "send", string(created.Thread.ID), "queued no-wait", "--queue", "--wait=false", "--json"); err != nil {
			t.Fatalf("thread send --queue --wait=false: %v", err)
		}
		var resp struct {
			ThreadID  domain.ThreadID  `json:"threadId"`
			MessageID domain.MessageID `json:"messageId"`
			RunID     domain.RunID     `json:"runId"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.RunID == "" {
			t.Fatalf("unexpected --wait=false JSON: %s (err=%v)", out.String(), err)
		}
	})
}

func TestUniquePrefixResolutionAndEnrichedViews(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "prefix-repo")
	initCLITestRepo(t, repoDir)

	maxTok := 200000
	cost := 0.0125
	exitZero := 0
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	if _, _, err := runCLI(t, homeDir, adapters, "project", "add", repoDir, "--title", "Atlas"); err != nil {
		t.Fatalf("project add: %v", err)
	}

	out1, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree", "--branch", "feat-prefix", "--title", "Thread One", "--json")
	if err != nil {
		t.Fatalf("thread start 1: %v", err)
	}
	var start1 struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out1), &start1); err != nil {
		t.Fatalf("unmarshal start1: %v", err)
	}
	tid1 := string(start1.Thread.ID)

	out2, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--title", "Thread Two", "--json")
	if err != nil {
		t.Fatalf("thread start 2: %v", err)
	}
	var start2 struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out2), &start2); err != nil {
		t.Fatalf("unmarshal start2: %v", err)
	}
	tid2 := string(start2.Thread.ID)

	diffOut, _, err := runCLI(t, homeDir, adapters, "checkpoint", "diff", tid1[:12])
	if err != nil {
		t.Fatalf("checkpoint diff with 0 checkpoints: %v", err)
	}
	if !strings.Contains(diffOut, "No checkpoints captured yet") {
		t.Fatalf("expected friendly 0-checkpoint message, got: %q", diffOut)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "show", "thr_"); err == nil ||
		!strings.Contains(err.Error(), "ambiguous thread ID prefix") ||
		!strings.Contains(err.Error(), tid1) || !strings.Contains(err.Error(), tid2) {
		t.Fatalf("expected ambiguous thread prefix error listing both IDs, got: %v", err)
	}

	mockAdapter.EnqueueScript(mock.TurnScript{
		ToolCalls: []mock.ToolCallScript{
			{
				ItemID:   "itm_tool_1",
				Type:     domain.TurnItemCommandExecution,
				ToolName: "bash",
				Command:  "ls -la",
				ExitCode: exitZero,
			},
		},
		TodoSteps: []domain.PlanStep{
			{ID: "s1", Text: "Inspect files", Status: "completed"},
			{ID: "s2", Text: "Run build", Status: "running"},
		},
		TokenUsage: &domain.TokenUsage{
			UsedTokens:   1500,
			MaxTokens:    &maxTok,
			InputTokens:  1000,
			OutputTokens: 500,
			TotalCostUSD: &cost,
			UpdatedAt:    time.Now().UTC(),
		},
		TextDeltas:   []string{"Inspected."},
		DelayPerStep: 5 * time.Millisecond,
	})
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "send", tid1[:12], "Run inspection"); err != nil {
		t.Fatalf("thread send by prefix: %v", err)
	}

	listOut, _, err := runCLI(t, homeDir, adapters, "thread", "list")
	if err != nil {
		t.Fatalf("thread list: %v", err)
	}
	for _, want := range []string{"PROJECT", "BRANCH", "UPDATED", "Atlas", "feat-prefix (wt)"} {
		if !strings.Contains(listOut, want) {
			t.Fatalf("expected %q in enriched thread list:\n%s", want, listOut)
		}
	}

	mockAdapter.EnqueueScript(mock.TurnScript{
		FailWith: &domain.ProviderFailure{
			Class:   domain.FailureClassPermissionError,
			Message: "API key rejected",
		},
		DelayPerStep: 5 * time.Millisecond,
	})
	_, _, _ = runCLI(t, homeDir, adapters, "thread", "send", tid1[:12], "Trigger auth error")

	showOut, _, err := runCLI(t, homeDir, adapters, "thread", "show", tid1[:12])
	if err != nil {
		t.Fatalf("thread show by prefix: %v", err)
	}
	for _, want := range []string{"Usage:", "used=1500/200000", "cost=$0.0125", "Tools (1):", "ls -la", "Plans (1):", "Inspect files", "failure [permission_error]: API key rejected"} {
		if !strings.Contains(showOut, want) {
			t.Fatalf("expected %q in enriched thread show:\n%s", want, showOut)
		}
	}

	wfDir := filepath.Join(repoDir, ".xocode", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir wfDir: %v", err)
	}
	wfYAML := `name: prefix-wf
version: 1
steps:
  - id: gate
    type: ask
    prompt: "Ship it?"
    choices:
      - yes
`
	if err := os.WriteFile(filepath.Join(wfDir, "prefix-wf.yaml"), []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write wf: %v", err)
	}
	wfOut, _, err := runCLI(t, homeDir, adapters, "workflow", "run", "prefix-wf", "--project", repoDir, "--json")
	if err != nil {
		t.Fatalf("workflow run: %v", err)
	}
	var wfResp struct {
		Run  domain.WorkflowRun   `json:"run"`
		Asks []domain.WorkflowAsk `json:"asks"`
	}
	if err := json.Unmarshal([]byte(wfOut), &wfResp); err != nil || len(wfResp.Asks) != 1 {
		t.Fatalf("unmarshal wfResp: %v (%s)", err, wfOut)
	}
	wrid := string(wfResp.Run.ID)
	askID := string(wfResp.Asks[0].ID)

	if out, _, err := runCLI(t, homeDir, adapters, "workflow", "show", wrid[:12]); err != nil || !strings.Contains(out, wrid) {
		t.Fatalf("workflow show by prefix: out=%q err=%v", out, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "workflow", "answer", wrid[:12], askID[:12], "--choice", "yes", "--resume"); err != nil {
		t.Fatalf("workflow answer by prefix: %v", err)
	}
}

func TestCLIManagementCommandsConfigProviderAndThread(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "mgmt-repo")
	initCLITestRepo(t, repoDir)

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	if out, _, err := runCLI(t, homeDir, adapters, "config", "init"); err != nil || !strings.Contains(out, "Initialized config") {
		t.Fatalf("config init: out=%q err=%v", out, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "init"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected config init without --force to fail, got: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "init", "--force"); err != nil {
		t.Fatalf("config init --force: %v", err)
	}

	for _, kv := range [][2]string{
		{"defaults.provider", "codex"},
		{"defaults.effort", "high"},
		{"defaults.fast_mode", "true"},
		{"defaults.follow_up_behavior", "queue"},
		{"defaults.runtime_mode", "auto"},
		{"defaults.interaction_mode", "plan"},
		{"defaults.use_worktree", "true"},
		{"defaults.auto_checkpoint", "false"},
		{"settlement.after_days", "2.5"},
		{"settlement.settle_on_pull_request_terminal", "false"},
		{"settlement.keep_threads_with_pull_requests", "true"},
		{"providers.codex.display_name", "Codex CLI"},
	} {
		if _, _, err := runCLI(t, homeDir, adapters, "config", "set", kv[0], kv[1]); err != nil {
			t.Fatalf("config set %s=%s: %v", kv[0], kv[1], err)
		}
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "unknown.key", "val"); err == nil {
		t.Fatalf("expected error for unknown config key")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "defaults.runtime_mode", "bogus"); err == nil {
		t.Fatalf("expected error for invalid runtime_mode")
	}
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir: %v", err)
	}
	if cfg.Defaults.Provider != "codex" || cfg.Defaults.Effort != "high" || !cfg.Defaults.FastMode ||
		cfg.Defaults.FollowUpBehavior != "queue" || cfg.Defaults.RuntimeMode != domain.RuntimeModeAuto ||
		cfg.Defaults.InteractionMode != domain.InteractionModePlan || !cfg.Defaults.UseWorktree ||
		cfg.Defaults.AutoCheckpointEnabled() || cfg.Providers["codex"].DisplayName != "Codex CLI" ||
		cfg.Settlement.EffectiveAfterDays() != 2.5 || cfg.Settlement.EffectiveSettleOnPullRequestTerminal() ||
		!cfg.Settlement.KeepThreadsWithPullRequests {
		t.Fatalf("unexpected saved config: %+v", cfg)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "provider", "add-acp", "temp-acp", "--command", "echo"); err != nil {
		t.Fatalf("provider add-acp: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "disable", "codex"); err != nil {
		t.Fatalf("provider disable codex: %v", err)
	}
	cfg, err = config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir after disabling active default provider: %v", err)
	}
	if cfg.Providers["codex"].IsEnabled() {
		t.Fatalf("expected codex disabled")
	}
	if cfg.Defaults.Provider != "claude" {
		t.Fatalf("expected defaults.provider to fall back to claude after disabling codex, got %q", cfg.Defaults.Provider)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "providers.claude.enabled", "false"); err != nil {
		t.Fatalf("config set providers.claude.enabled=false: %v", err)
	}
	cfg, err = config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir after disabling claude via config set: %v", err)
	}
	if cfg.Defaults.Provider != "temp-acp" {
		t.Fatalf("expected defaults.provider to fall back to temp-acp, got %q", cfg.Defaults.Provider)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "enable", "claude"); err != nil {
		t.Fatalf("provider enable claude: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "enable", "codex"); err != nil {
		t.Fatalf("provider enable codex: %v", err)
	}
	cfg, err = config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir after re-enabling providers: %v", err)
	}
	if !cfg.Providers["codex"].IsEnabled() || !cfg.Providers["claude"].IsEnabled() {
		t.Fatalf("expected codex and claude re-enabled")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "remove", "claude"); err == nil || !strings.Contains(err.Error(), "disable") {
		t.Fatalf("expected error removing built-in provider, got: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "remove", "temp-acp"); err != nil {
		t.Fatalf("provider remove temp-acp: %v", err)
	}
	cfg, _ = config.LoadFromDir(homeDir)
	if _, exists := cfg.Providers["temp-acp"]; exists {
		t.Fatalf("expected temp-acp removed from config")
	}

	out, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree=false", "--title", "Original Name", "--json")
	if err != nil {
		t.Fatalf("thread start: %v", err)
	}
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("unmarshal started: %v", err)
	}
	prefix := string(started.Thread.ID)[:12]

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "rename", prefix, "Updated", "Title"); err != nil {
		t.Fatalf("thread rename: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "mode", prefix, "--mode", "full-access", "--interaction", "default"); err != nil {
		t.Fatalf("thread mode: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "mode", prefix); err == nil {
		t.Fatalf("expected thread mode with no flags to fail")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "archive", prefix); err != nil {
		t.Fatalf("thread archive: %v", err)
	}
	listActive, _, err := runCLI(t, homeDir, adapters, "thread", "list", "--json")
	if err != nil || strings.Contains(listActive, string(started.Thread.ID)) {
		t.Fatalf("expected archived thread hidden from default thread list, got: %s (err=%v)", listActive, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "unarchive", prefix); err != nil {
		t.Fatalf("thread unarchive: %v", err)
	}
	showJSON, _, err := runCLI(t, homeDir, adapters, "thread", "show", prefix, "--json")
	if err != nil {
		t.Fatalf("thread show after management ops: %v", err)
	}
	var proj domain.ThreadProjection
	if err := json.Unmarshal([]byte(showJSON), &proj); err != nil {
		t.Fatalf("unmarshal projection: %v", err)
	}
	if proj.Thread.Title != "Updated Title" || proj.Thread.RuntimeMode != domain.RuntimeModeFullAccess ||
		proj.Thread.InteractionMode != domain.InteractionModeDefault || proj.Thread.ArchivedAt != nil {
		t.Fatalf("unexpected thread state after rename/mode/unarchive: %+v", proj.Thread)
	}
}

func TestCLIThreadAutoSettle(t *testing.T) {
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initCLITestRepo(t, repoDir)
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

	out, _, err := runCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree=false", "--title", "Auto Settle", "--json")
	if err != nil {
		t.Fatalf("thread start: %v", err)
	}
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("unmarshal started: %v", err)
	}
	prefix := string(started.Thread.ID)[:12]

	neverOut, _, err := runCLI(t, homeDir, adapters, "thread", "auto-settle", prefix, "never", "--json")
	if err != nil {
		t.Fatalf("thread auto-settle never: %v", err)
	}
	var never struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(neverOut), &never); err != nil {
		t.Fatalf("unmarshal never result: %v", err)
	}
	if never.Thread.AutoSettleDisabledAt == nil {
		t.Fatalf("expected never to set AutoSettleDisabledAt: %+v", never.Thread)
	}

	defaultOut, _, err := runCLI(t, homeDir, adapters, "thread", "auto-settle", prefix, "default", "--json")
	if err != nil {
		t.Fatalf("thread auto-settle default: %v", err)
	}
	var restored struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(defaultOut), &restored); err != nil {
		t.Fatalf("unmarshal default result: %v", err)
	}
	if restored.Thread.AutoSettleDisabledAt != nil {
		t.Fatalf("expected default to clear AutoSettleDisabledAt: %+v", restored.Thread)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "auto-settle", prefix, "sometimes"); err == nil {
		t.Fatal("expected an invalid auto-settle behavior to fail")
	}
}

type linearAPI func(*http.Request) (*http.Response, error)

func (f linearAPI) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeLinearTeam(r *http.Request) (*http.Response, error) {
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if r.URL.Host != "api.linear.app" || r.Header.Get("Authorization") != "lin_api_good" {
		return reply(http.StatusUnauthorized, `{"errors":[{"message":"Authentication required, not authenticated"}]}`)
	}
	return reply(http.StatusOK, `{"data":{"teams":{"nodes":[{"id":"team-eng","labels":{"nodes":[]},"members":{"nodes":[]}}]},"issueLabels":{"nodes":[]}}}`)
}

func runWithStdin(t *testing.T, homeDir, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	linear := linearAPI(func(r *http.Request) (*http.Response, error) {
		if held := filesHolding(t, homeDir, r.Header.Get("Authorization")); len(held) != 0 {
			t.Errorf("the API key was written to %v before Linear accepted it", held)
		}
		return fakeLinearTeam(r)
	})
	root := cli.NewRootCommand(
		cli.WithAppOptions(app.WithHTTPClient(&http.Client{Transport: linear})),
		cli.WithStreams(&stdout, &stderr),
	)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(append([]string{"--home", homeDir}, args...))
	err := root.ExecuteContext(ctx)
	return stdout.String(), err
}

func filesHolding(t *testing.T, root, secret string) []string {
	t.Helper()
	var holding []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), secret) {
			rel, _ := filepath.Rel(root, path)
			holding = append(holding, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return holding
}

func TestProjectTrackerKeepsItsTokenInTheSecretsStoreOnly(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initCLITestRepo(t, repoDir)
	if _, err := runWithStdin(t, homeDir, "", "project", "add", repoDir, "--title", "Web"); err != nil {
		t.Fatalf("project add: %v", err)
	}
	trackerOf := func() *domain.IssueTracker {
		out, err := runWithStdin(t, homeDir, "", "project", "list", "--json")
		var projects []domain.Project
		if err != nil || json.Unmarshal([]byte(out), &projects) != nil || len(projects) != 1 {
			t.Fatalf("project list: %s %v", out, err)
		}
		return projects[0].IssueTracker
	}

	if _, err := runWithStdin(t, homeDir, "lin_api_wrong\n", "project", "tracker", "linear", repoDir, "--team", "eng"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a rejected API key returned %v", err)
	}
	if held := filesHolding(t, homeDir, "lin_api_wrong"); len(held) != 0 || trackerOf() != nil {
		t.Fatalf("a rejected API key was kept in %v or set the tracker %+v", held, trackerOf())
	}

	out, err := runWithStdin(t, homeDir, "lin_api_good\n", "project", "tracker", "linear", repoDir, "--team", "eng")
	if err != nil || !strings.Contains(out, "Linear team ENG") {
		t.Fatalf("project tracker linear: %q %v", out, err)
	}
	tracker := trackerOf()
	if tracker == nil || tracker.Kind != domain.IssueTrackerLinear || tracker.Scope != "ENG" || tracker.TokenRef == "" {
		t.Fatalf("the project's tracker is %+v", tracker)
	}
	held := filesHolding(t, homeDir, "lin_api_good")
	if len(held) != 1 || filepath.Dir(held[0]) != config.SecretsDirName {
		t.Fatalf("the API key is stored in %v, want one file in %s", held, config.SecretsDirName)
	}

	if _, err := runWithStdin(t, homeDir, "", "project", "tracker", "clear", repoDir); err != nil {
		t.Fatalf("project tracker clear: %v", err)
	}
	if held := filesHolding(t, homeDir, "lin_api_good"); len(held) != 0 || trackerOf() != nil {
		t.Fatalf("after clearing, the API key is still in %v and the tracker is %+v", held, trackerOf())
	}

	if _, err := runWithStdin(t, homeDir, "lin_api_good\n", "project", "tracker", "linear", repoDir, "--team", "eng"); err != nil {
		t.Fatalf("project tracker linear again: %v", err)
	}
	if _, err := runWithStdin(t, homeDir, "", "project", "remove", repoDir); err != nil {
		t.Fatalf("project remove: %v", err)
	}
	if held := filesHolding(t, homeDir, "lin_api_good"); len(held) != 0 {
		t.Fatalf("the API key outlived its project in %v", held)
	}
}
