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
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func newCLIRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	initCLITestRepo(t, dir)
	return dir
}

func initCLITestRepo(t *testing.T, dir string) {
	t.Helper()
	check.NoError(t, os.MkdirAll(dir, 0o755), "mkdir repo")
	execGit(t, dir, "init")
	execGit(t, dir, "config", "user.name", "CLI Test")
	execGit(t, dir, "config", "user.email", "cli@test.local")
	check.NoError(t, os.WriteFile(filepath.Join(dir, "app.txt"), []byte("version 0\n"), 0o644), "write app.txt")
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

func mustRunCLI(t *testing.T, homeDir string, adapters []provider.ProviderAdapter, args ...string) string {
	t.Helper()
	out, stderr, err := runCLI(t, homeDir, adapters, args...)
	if err != nil {
		t.Fatalf("xocode %v: %v\n%s%s", args, err, out, stderr)
	}
	return out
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
		withTestServer(appOpts...),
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
	repoDir := newCLIRepo(t, "ordered-repo")
	adapter := mock.New(mock.WithInstanceID("mock"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv := serveTest(t, homeDir, app.WithExtraAdapters(adapter))
	a := srv.App
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")
	for _, title := range []string{"first", "second"} {
		if _, err := a.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          title,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		}); err != nil {
			t.Fatalf("CreateThread %s: %v", title, err)
		}
	}
	listed := func() []domain.ThreadID {
		t.Helper()
		out := mustRunCLI(t, homeDir, []provider.ProviderAdapter{adapter}, "thread", "list", "--json")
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
	check.NoError(t, a.MoveThread(ctx, before[0], domain.ThreadMoveDown), "MoveThread")
	if after := listed(); !slices.Equal(after, []domain.ThreadID{before[1], before[0]}) {
		t.Fatalf("thread list order got %v want %v", after, []domain.ThreadID{before[1], before[0]})
	}
}

func TestCLIEndToEndLifecycle(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := newCLIRepo(t, "myrepo")

	mock1 := mock.New(mock.WithInstanceID("mock"))
	mock2 := mock.New(mock.WithInstanceID("mock2"), mock.WithDriver(domain.DriverACP))
	adapters := []provider.ProviderAdapter{mock1, mock2}

	out := mustRunCLI(t, homeDir, adapters, "version", "--json")
	var ver map[string]string
	if err := json.Unmarshal([]byte(out), &ver); err != nil || ver["version"] == "" {
		t.Fatalf("unexpected version JSON: %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "project", "add", repoDir, "--json")
	var addProjResp struct {
		Project domain.Project `json:"project"`
		Created bool           `json:"created"`
	}
	if err := json.Unmarshal([]byte(out), &addProjResp); err != nil || !addProjResp.Created {
		t.Fatalf("unexpected project add output: %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "project", "list", "--json")
	var projects []domain.Project
	if err := json.Unmarshal([]byte(out), &projects); err != nil || len(projects) != 1 {
		t.Fatalf("expected 1 project, got %s (err=%v)", out, err)
	}

	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"First turn done."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "start", "Initial task",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-1",
		"--title", "CLI Integration Thread",
		"--wait", "--json",
	)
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

	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("version 2\nadded line\n"), 0o644), "write app.txt")
	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Second turn done."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "send", tid, "Follow up message",
		"--wait", "--json",
	)
	var sendResp struct {
		Run domain.Run `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &sendResp); err != nil || sendResp.Run.Status != domain.RunStatusCompleted {
		t.Fatalf("unexpected thread send output: %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "checkpoint", "list", tid, "--json")
	var cps []domain.Checkpoint
	if err := json.Unmarshal([]byte(out), &cps); err != nil || len(cps) < 3 {
		t.Fatalf("expected >= 3 checkpoints (0,1,2), got %d: %s", len(cps), out)
	}

	out = mustRunCLI(t, homeDir, adapters, "checkpoint", "diff", tid, "--checkpoint", "2", "--stat", "--json")
	if !strings.Contains(out, "app.txt") {
		t.Fatalf("expected app.txt in checkpoint diff, got:\n%s", out)
	}

	mustRunCLI(t, homeDir, adapters, "checkpoint", "rollback", tid, "1", "--force", "--json")
	restoredBytes, err := os.ReadFile(filepath.Join(repoDir, "app.txt"))
	check.NoError(t, err, "read restored app.txt")
	if string(restoredBytes) != "version 0\n" {
		t.Fatalf("expected app.txt restored to 'version 0\\n', got %q", string(restoredBytes))
	}

	out = mustRunCLI(t, homeDir, adapters, "thread", "fork", tid, "--title", "Forked CLI Thread", "--json")
	var forkResp struct {
		ThreadID domain.ThreadID `json:"threadId"`
		Strategy string          `json:"strategy"`
	}
	if err := json.Unmarshal([]byte(out), &forkResp); err != nil || forkResp.ThreadID == "" {
		t.Fatalf("unexpected fork output: %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "thread", "switch-provider", string(forkResp.ThreadID), "--provider", "mock2", "--json")
	if !strings.Contains(out, "portable_context") {
		t.Fatalf("expected portable_context strategy on cross-driver switch, got:\n%s", out)
	}

	out = mustRunCLI(t, homeDir, adapters, "thread", "list", "--project", repoDir, "--json")
	var shells []domain.ThreadShell
	if err := json.Unmarshal([]byte(out), &shells); err != nil || len(shells) != 2 {
		t.Fatalf("expected 2 threads in list, got %d (%s)", len(shells), out)
	}

	mustRunCLI(t, homeDir, adapters, "thread", "show", tid, "--json")
	mustRunCLI(t, homeDir, adapters, "thread", "stop", string(forkResp.ThreadID), "--json")
	mustRunCLI(t, homeDir, adapters, "thread", "delete", string(forkResp.ThreadID), "--force", "--json")

	wfDir := filepath.Join(repoDir, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows dir")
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
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "cli-demo.yaml"), []byte(wfContent), 0o644), "write workflow yaml")

	out = mustRunCLI(t, homeDir, adapters, "workflow", "defs", "--project", repoDir, "--json")
	if !strings.Contains(out, `"name": "cli-demo"`) {
		t.Fatalf("expected cli-demo in workflow defs, got:\n%s", out)
	}

	mock1.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"CLI workflow agent summary ok."},
		DelayPerStep: 5 * time.Millisecond,
	})
	out = mustRunCLI(t, homeDir, adapters, "workflow", "run", "cli-demo", "--project", repoDir, "--input", "who=xocode", "--key", "k1", "--json")
	var wfRunResp struct {
		Run  domain.WorkflowRun   `json:"run"`
		Asks []domain.WorkflowAsk `json:"asks"`
	}
	if err := json.Unmarshal([]byte(out), &wfRunResp); err != nil || wfRunResp.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected paused workflow run, got %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "workflow", "asks", "--run", string(wfRunResp.Run.ID), "--json")
	var asks []domain.WorkflowAsk
	if err := json.Unmarshal([]byte(out), &asks); err != nil || len(asks) != 1 {
		t.Fatalf("expected 1 open ask, got %s (err=%v)", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters,
		"workflow", "answer", string(wfRunResp.Run.ID), string(asks[0].ID),
		"--choice", "approve", "--resume", "--json",
	)
	var ansResp struct {
		Run domain.WorkflowRun `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &ansResp); err != nil || ansResp.Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("expected completed workflow after answer --resume, got %s (err=%v)", out, err)
	}

	mustRunCLI(t, homeDir, adapters, "workflow", "show", string(wfRunResp.Run.ID), "--json")
	mustRunCLI(t, homeDir, adapters, "workflow", "list", "--status", "completed", "--json")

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
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "cli-signal.yaml"), []byte(signalContent), 0o644), "write signal workflow yaml")
	out = mustRunCLI(t, homeDir, adapters, "workflow", "run", "cli-signal", "--project", repoDir, "--json")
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
	out = mustRunCLI(t, homeDir, adapters,
		"workflow", "signal", "--workflow", "cli-signal", "--channel", "cli-published", "--value", `"ready"`, "--json",
	)
	if err := json.Unmarshal([]byte(out), &signalResp); err != nil || signalResp.Run.ID != signalRunResp.Run.ID || signalResp.Run.Status != domain.WorkflowRunPaused {
		t.Fatalf("expected the signal to resume the run into its ask, got %s (err=%v)", out, err)
	}
	out = mustRunCLI(t, homeDir, adapters,
		"workflow", "signal", "--workflow", "cli-signal", "--channel", "cli-published", "--value", `"again"`, "--json",
	)
	if !strings.Contains(out, `"buffered": true`) {
		t.Fatalf("expected a signal with nothing waiting to buffer, got %s", out)
	}
	out = mustRunCLI(t, homeDir, adapters,
		"workflow", "withdraw", string(signalRunResp.Run.ID), "confirm", "--reason", "too late", "--json",
	)
	if err := json.Unmarshal([]byte(out), &withdrawResp); err != nil || withdrawResp.Run.Status != domain.WorkflowRunCompleted || len(withdrawResp.Steps) != 3 || len(withdrawResp.Asks) != 1 {
		t.Fatalf("expected withdrawal to complete the run, got %s (err=%v)", out, err)
	}
	if withdrawResp.Asks[0].Status != domain.WorkflowAskWithdrawn || withdrawResp.Steps[2].Output != "ready||too late" {
		t.Fatalf("unexpected withdrawn workflow detail: %s", out)
	}

	mustRunCLI(t, homeDir, adapters, "provider", "add-acp", "custom-acp", "--command", "echo", "--arg", "--stdio", "--json")
	out = mustRunCLI(t, homeDir, adapters, "provider", "list", "--json")
	if !strings.Contains(out, `"instanceId": "custom-acp"`) {
		t.Fatalf("expected custom-acp in provider list, got:\n%s", out)
	}
	out = mustRunCLI(t, homeDir, adapters, "provider", "status", "--json")
	if !strings.Contains(out, `"instanceId": "claude"`) {
		t.Fatalf("expected claude in provider status, got:\n%s", out)
	}

	out = mustRunCLI(t, homeDir, adapters, "doctor", "--fix", "--json")
	var doc app.DoctorReport
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.Healthy || !doc.Fix.Vacuumed {
		t.Fatalf("unexpected doctor --fix report: %s (err=%v)", out, err)
	}

	var tuiCalled bool
	var stdout, stderr bytes.Buffer
	root := cli.NewRootCommand(
		withTestServer(app.WithExtraAdapters(mock1)),
		cli.WithStreams(&stdout, &stderr),
		cli.WithTUIRunner(func(ctx context.Context, req cli.TUIRequest) error {
			tuiCalled = true
			if req.InitialProject == "" {
				t.Errorf("expected initial project ID passed to TUI runner")
			}
			if req.Version == "" {
				t.Errorf("expected non-empty version passed to TUI runner")
			}
			snap, err := req.Backend.LoadSnapshot(ctx)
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
	check.NoError(t, root.ExecuteContext(context.Background()), "root TUI launch")
	if !tuiCalled {
		t.Fatalf("expected root command to invoke TUI runner")
	}
}

func TestCLIHumanOutputWorkflowCancelAndProjectRemove(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	repoDir := newCLIRepo(t, "repo2")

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
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows dir")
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
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "pause-gate.yaml"), []byte(wfYAML), 0o644), "write yaml")

	out := mustRunCLI(t, homeDir, adapters, "workflow", "run", "pause-gate", "--project", repoDir, "--json")
	var run1 struct {
		Run domain.WorkflowRun `json:"run"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &run1), "unmarshal run 1")
	out, _, err := runCLI(t, homeDir, adapters, "workflow", "cancel", string(run1.Run.ID), "--reason", "not needed")
	if err != nil || !strings.Contains(out, "Cancelled workflow run") {
		t.Fatalf("workflow cancel: out=%q err=%v", out, err)
	}

	out = mustRunCLI(t, homeDir, adapters, "workflow", "run", "pause-gate", "--project", repoDir, "--json")
	var run2 struct {
		Run  domain.WorkflowRun   `json:"run"`
		Asks []domain.WorkflowAsk `json:"asks"`
	}
	if err := json.Unmarshal([]byte(out), &run2); err != nil || len(run2.Asks) != 1 {
		t.Fatalf("unmarshal run 2: %v (%s)", err, out)
	}
	mustRunCLI(t, homeDir, adapters, "workflow", "answer", string(run2.Run.ID), string(run2.Asks[0].ID), "--text", "yes")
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

	repoDir := newCLIRepo(t, "repo-opts")

	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Effort = "medium"
	cfg.Defaults.FastMode = false
	cfg.Defaults.FollowUpBehavior = config.FollowUpBehaviorQueue
	check.NoError(t, config.Save(cfg), "save config")

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	out := mustRunCLI(t, homeDir, adapters, "config", "show", "--json")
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

	out = mustRunCLI(t, homeDir, adapters,
		"provider", "add-acp", "acp-models",
		"--command", "echo",
		"--default-model", "alpha",
		"--model", "alpha",
		"--model", "beta",
		"--model", "alpha",
		"--json",
	)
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
	out = mustRunCLI(t, homeDir, adapters, "provider", "add-acp", "acp-relative", "--command", relative, "--json")
	var relativeResp struct {
		Provider config.ProviderInstanceConfig `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &relativeResp); err != nil {
		t.Fatalf("unmarshal add-acp: %v\n%s", err, out)
	}
	if want, _ := filepath.Abs(relative); relativeResp.Provider.Command != want {
		t.Fatalf("relative command stored as %q, want %q", relativeResp.Provider.Command, want)
	}
	mustRunCLI(t, homeDir, adapters, "config", "set", "providers.acp-relative.command", relative)
	if saved, _ := config.LoadFromDir(homeDir); !filepath.IsAbs(saved.Providers["acp-relative"].Command) {
		t.Fatalf("config set stored the relative command %q", saved.Providers["acp-relative"].Command)
	}

	out = mustRunCLI(t, homeDir, adapters, "provider", "list", "--json")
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

	out = mustRunCLI(t, homeDir, adapters, "provider", "models", "mock", "--json")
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

	humanModels := mustRunCLI(t, homeDir, adapters, "provider", "models", "mock")
	if !strings.Contains(humanModels, "* "+modelsResp[0].DefaultModel) || !strings.Contains(humanModels, "200k") || !strings.Contains(humanModels, "fast") {
		t.Fatalf("expected default marker, context window, and fast badge in human models output:\n%s", humanModels)
	}

	fallbackModels := mustRunCLI(t, homeDir, adapters, "provider", "models", "--live=false", "--json")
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
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "start", "Start with options",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-model-1",
		"--effort", "high",
		"--fast",
		"--wait", "--json",
	)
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
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Switch model and effort",
		"--model", "mock-model-2",
		"--effort", "xhigh",
		"--fast=false",
		"--wait", "--json",
	)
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
		{"provider", "add-acp", "vault-acp", "--command", "echo", "--agent-env", "API_TOKEN=" + token, "--json"},
		{"provider", "disable", "vault-acp", "--json"},
		{"provider", "enable", "vault-acp", "--json"},
		{"config", "show", "--json"},
	} {
		out := mustRunCLI(t, homeDir, nil, args...)
		if strings.Contains(out, token) {
			t.Fatalf("%v printed the provider's environment value: %s", args, out)
		}
	}
	cfg, err := config.LoadFromDir(homeDir)
	check.NoError(t, err, "load config")
	if got := cfg.Providers["vault-acp"].Env["API_TOKEN"]; got != token {
		t.Fatalf("the provider should still launch with its environment, got %q", got)
	}
}

func TestLocalProviderRegistrationFollowsPathAndExplicitSettings(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	exe := filepath.Join(bin, "opencode")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	check.NoError(t, os.WriteFile(exe, nil, 0o700))
	probe := func() provider.ProbeResult {
		t.Helper()
		out := mustRunCLI(t, home, nil, "provider", "status", "--json")
		var probes []provider.ProbeResult
		check.NoError(t, json.Unmarshal([]byte(out), &probes))
		for _, p := range probes {
			if p.InstanceID == "opencode" {
				return p
			}
		}
		return provider.ProbeResult{}
	}
	if p := probe(); p.Driver != domain.DriverOpenCode || !p.Installed || p.ExecutablePath != exe {
		t.Fatalf("the server did not register the installed agent, got %+v", p)
	}
	if _, err := os.Stat(config.ConfigPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading providers should not create config.toml, got %v", err)
	}
	mustRunCLI(t, home, nil, "config", "set", "defaults.fast_mode", "true")
	check.NoError(t, os.Remove(exe))
	if p := probe(); p.InstanceID != "" {
		t.Fatalf("an unrelated config change kept the uninstalled provider registered, got %+v", p)
	}
	check.NoError(t, os.WriteFile(exe, nil, 0o700))
	t.Run("disable from a shell without the agent", func(t *testing.T) {
		serveTest(t, home)
		t.Setenv("PATH", t.TempDir())
		mustRunCLI(t, home, nil, "config", "set", "defaults.fast_mode", "false")
		out := mustRunCLI(t, home, nil, "config", "show", "--json")
		var cfg config.Config
		check.NoError(t, json.Unmarshal([]byte(out), &cfg))
		if cfg.Providers["opencode"].Command != "opencode" {
			t.Fatalf("config show omitted the server's local provider: %s", out)
		}
		mustRunCLI(t, home, nil, "provider", "disable", "opencode")
	})
	if p := probe(); p.InstanceID != "opencode" || p.Available || p.Installed {
		t.Fatalf("expected disabled local agent to appear as disabled and unavailable, got %+v", p)
	}
	mustRunCLI(t, home, nil, "provider", "enable", "opencode")
	if !probe().Installed {
		t.Fatal("the local agent was not registered after re-enabling it")
	}
}

func TestAgentDriversLoadWithTheModesTheAgentRunsIn(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	agent := filepath.Join(t.TempDir(), "fake-acp-agent")
	if runtime.GOOS == "windows" {
		agent += ".exe"
	}
	check.NoError(t, os.WriteFile(agent, nil, 0o700))
	toml := fmt.Sprintf("[providers.fx]\ndriver = \"fx\"\ncommand = %[1]q\n\n[providers.antigravity]\ndriver = \"antigravity\"\ncommand = %[1]q\n\n[providers.cursor]\ndriver = \"cursor\"\ncommand = %[1]q\n\n[providers.pi]\ndriver = \"pi\"\ncommand = %[1]q\n", agent)
	check.NoError(t, os.WriteFile(config.ConfigPath(homeDir), []byte(toml), 0o600))
	mustRunCLI(t, homeDir, nil, "config", "set", "providers.antigravity.auth_method", "gemini-api-key")
	if cfg, err := config.LoadFromDir(homeDir); err != nil || cfg.Providers["antigravity"].AuthMethod != "gemini-api-key" {
		t.Fatalf("auth_method was not saved: %+v (err %v)", cfg.Providers["antigravity"], err)
	}

	out := mustRunCLI(t, homeDir, nil, "provider", "status", "--json")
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
		{"cursor", []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAuto, domain.RuntimeModeFullAccess}, true},
		{"pi", []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAutoAcceptEdits, domain.RuntimeModeAuto, domain.RuntimeModeFullAccess}, true},
	} {
		i := slices.IndexFunc(probes, func(p provider.ProbeResult) bool { return p.InstanceID == want.id })
		if i < 0 || !probes[i].Installed || !slices.Equal(probes[i].Capabilities.RuntimePolicy.SupportedRuntimeModes, want.modes) || probes[i].Capabilities.Approvals.SupportsCommandApproval != want.approvals {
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
		body := "#!/bin/sh\nwhile IFS= read -r line; do\n  case \"$line\" in\n    *'\"method\":\"initialize\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"demo\",\"version\":\"" + version + "\"}}}\\n' ;;\n    *'\"method\":\"session/new\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"sess-1\"}}\\n' ;;\n  esac\ndone\n"
		check.NoError(t, tw.WriteHeader(&tar.Header{Name: "dist/agent", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		check.NoError(t, tw.Close())
		check.NoError(t, gz.Close())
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
	check.NoError(t, err)
	if want := filepath.Join(workDir, homeDir, config.DefaultDBFileName); cfg.DBPath != want {
		t.Fatalf("install saved db_path %q, want %q so the home opens the same database from any directory", cfg.DBPath, want)
	}
	installed := cfg.Providers["demo"]
	wantCommand := filepath.Join(workDir, homeDir, config.AgentsDirName, "demo", "1.0.0", "dist", "agent")
	if installed.Driver != domain.DriverACP || installed.Command != wantCommand || !slices.Equal(installed.Args, []string{"acp"}) || installed.Env["DEMO_CHANNEL"] != "1.0.0" {
		t.Fatalf("installed provider = %+v, want an ACP provider launching %s acp", installed, wantCommand)
	}
	statusOut := mustRunCLI(t, homeDir, nil, "provider", "status", "--json")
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
	check.NoError(t, err)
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
	check.NoError(t, config.Save(updatedCfg))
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
	repoDir := newCLIRepo(t, "repo")

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	// Start a thread via CLI, then seed serviceTier="default" as saved by the TUI picker.
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"init"}, DelayPerStep: 5 * time.Millisecond})
	out := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "Initial prompt",
		"--project", repoDir,
		"--provider", "mock",
		"--model", "mock-model-1",
		"--wait", "--json",
	)
	var startResp struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &startResp), "unmarshal startResp")

	ctx := context.Background()
	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapters...))
	check.NoError(t, err, "app.Open")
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
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Enable fast",
		"--fast", "--wait", "--json",
	)
	var sendResp struct {
		Projection domain.ThreadProjection `json:"projection"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &sendResp), "unmarshal sendResp")
	opts := sendResp.Projection.Thread.ModelSelection.Options
	if opts["fastMode"] != true {
		t.Fatalf("expected fastMode=true, got %+v", opts)
	}
	if _, hasTier := opts["serviceTier"]; hasTier {
		t.Fatalf("expected competing serviceTier removed by --fast, got %+v", opts)
	}

	a, err = app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapters...))
	check.NoError(t, err, "app.Open 2")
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
	out = mustRunCLI(t, homeDir, adapters,
		"thread", "send", string(startResp.Thread.ID), "Disable fast",
		"--fast=false", "--wait", "--json",
	)
	check.NoError(t, json.Unmarshal([]byte(out), &sendResp), "unmarshal sendResp 2")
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
	repoDir := newCLIRepo(t, "owned")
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

	srv := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter))
	owner := srv.App
	project, _, err := owner.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "add project")
	created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Owned",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "run the tests"},
	})
	check.NoError(t, err, "create thread")
	threadID := created.Thread.ID
	waiting, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	check.NoError(t, err, "wait for approval request")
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
	mustRunCLI(t, homeDir, adapters, "thread", "rename", string(threadID), "Renamed while busy")
	updated, _, err := owner.GetThread(ctx, threadID)
	if err != nil || updated.Thread.Title != "Renamed while busy" {
		t.Fatalf("rename while busy: %v", err)
	}
	if second, err := open(); !errors.Is(err, app.ErrHomeInUse) {
		_ = second.Close(context.Background())
		t.Fatalf("a second process should not take over the home, got %v", err)
	}

	live, _, err := owner.Engine().Threads.GetThreadProjection(ctx, threadID)
	check.NoError(t, err, "read live thread")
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
	if run, err := owner.Engine().Runs.WaitForRun(ctx, threadID, runID); err != nil || run.Status != domain.RunStatusCompleted {
		t.Fatalf("the live run should finish, got %s (err=%v)", run.Status, err)
	}

	if _, err := owner.Engine().Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdMessageDispatch},
		MessageID:   domain.NewMessageID(),
		Text:        "once more",
	}); err != nil {
		t.Fatalf("send a second prompt: %v", err)
	}
	if _, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 2 && p.RuntimeRequests[1].Status == domain.RuntimeRequestPending
	}); err != nil {
		t.Fatalf("wait for the second request: %v", err)
	}
	check.NoError(t, srv.Close(), "stop server")
	reader := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter)).App
	settled, _, err := reader.Engine().Threads.GetThreadProjection(ctx, threadID)
	check.NoError(t, err, "read settled thread")
	if domain.IsRunActive(settled.Runs[1].Status) || settled.RuntimeRequests[1].Status == domain.RuntimeRequestPending {
		t.Fatalf("a read should settle what the exited process left open: run=%s request=%s", settled.Runs[1].Status, settled.RuntimeRequests[1].Status)
	}

}

func TestASecondTerminalControlsTheRunningProcess(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "relayed")
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter))
	owner := srv.App
	project, _, err := owner.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "add project")
	mockAdapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "go test ./..."},
		TextDeltas: []string{"Tests passed."},
	})
	created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Owned",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		RuntimeMode:    domain.RuntimeModeApprovalRequired,
		InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "run the tests"},
	})
	check.NoError(t, err, "create thread")
	threadID := created.Thread.ID
	wait := func(want string, ready func(domain.ThreadProjection) bool) domain.ThreadProjection {
		t.Helper()
		proj, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, ready)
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
		mustRunCLI(t, homeDir, adapters, args...)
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
	check.NoError(t, <-queuedDone, "queued send")
	finished := wait("both runs", runIs(1, domain.RunStatusCompleted))
	if finished.Runs[0].Status != domain.RunStatusCompleted || !strings.Contains(queuedOut.String(), "Done.") {
		t.Fatalf("want both runs completed and the queued reply printed, got %s and %q", finished.Runs[0].Status, queuedOut.String())
	}

	send := func(text string) {
		t.Helper()
		if _, err := owner.Engine().Runs.SendMessage(ctx, domain.MessageDispatchCommand{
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
	check.NoError(t, os.MkdirAll(workflowDir, 0o755), "mkdir workflows")
	gate := "name: gate\nversion: 1\nsteps:\n  - id: confirm\n    type: ask\n    title: Proceed?\n    prompt: Proceed?\n    choices:\n      - value: approve\n        label: Approve\n    on_choice:\n      approve: continue\n"
	check.NoError(t, os.WriteFile(filepath.Join(workflowDir, "gate.yaml"), []byte(gate), 0o644), "write workflow")
	definition, found, err := workflow.FindByName(homeDir, project.WorkspaceRoot, "gate")
	if err != nil || !found {
		t.Fatalf("load workflow: found=%v err=%v", found, err)
	}
	gated, err := owner.Workflows().Start(ctx, definition, project.ID, project.WorkspaceRoot, nil, "")
	check.NoError(t, err, "start workflow")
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
	srv := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter))
	owner := srv.App
	repoDir := newCLIRepo(t, "deploy")
	project, _, err := owner.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "add project")
	created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Deploy",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "create thread")
	threadID := created.Thread.ID
	const secret = "tok-relayed-8c1f"
	answered := make(chan orchestrator.SecretResponse, 1)
	go func() {
		_, response, _ := owner.Engine().Runtime.RequestSecret(ctx, threadID, domain.SecretRequestSpec{Label: "Deploy token", Reason: "publish"}, time.Minute)
		answered <- response
	}()
	pending, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	check.NoError(t, err, "wait for the secret request")

	out := mustRunCLI(t, homeDir, adapters, "thread", "answer", string(threadID), string(pending.RuntimeRequests[0].ID), "--answer", "value="+secret, "--json")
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
	repoDir := newCLIRepo(t, "headless")
	command := "go test " + strings.Repeat("./package/... ", 6) + "\\\n\t./integration/..."
	reason := "Include the integration suite"
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: command, Reason: reason},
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
	shown := mustRunCLI(t, homeDir, adapters, "thread", "show", printed[5])
	for _, want := range []string{"\t./integration/...", reason, strings.Join(printed[3:], " "), "--decision decline"} {
		if !strings.Contains(shown, want) {
			t.Errorf("thread show omitted %q from the pending approval:\n%s", want, shown)
		}
	}
	for _, blank := range []string{"--decision= ", "--option="} {
		args := slices.Concat(printed[3:len(printed)-2], []string{blank})
		if _, _, err := runCLI(t, printed[2], adapters, args...); err == nil {
			t.Fatalf("a blank %q must be rejected instead of approving", blank)
		}
	}
	mustRunCLI(t, printed[2], adapters, printed[3:]...)
	check.NoError(t, <-done, "thread start")
	if !strings.Contains(stdout.String(), "Tests passed.") {
		t.Fatalf("the waiting command should finish the run, got %q", stdout.String())
	}
}

func TestApprovingFromTheCLIOnlyPicksADecisionTheRequestOffers(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "offered")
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
	mustRunCLI(t, homeDir, adapters, "thread", "approve", threadID, requestID, "--decision", "deny")
	check.NoError(t, <-done, "thread start")
	request := showThread(t, homeDir, adapters, threadID).RuntimeRequests[0]
	if request.Decision == nil || *request.Decision != domain.ApprovalDecline {
		t.Fatalf("--decision deny must decline the request, got %+v", request)
	}
}

func TestAWaitingCommandIgnoresOtherThreads(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "shared")
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	serveTest(t, homeDir, app.WithExtraAdapters(adapters...))
	out := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--title", "other", "--json")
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

	mustRunCLI(t, homeDir, adapters, "thread", "send", string(other.Thread.ID), "clean", "--queue", "--wait=false")
	pending := waitForThread(t, homeDir, adapters, string(other.Thread.ID), "the other approval", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})

	mustRunCLI(t, homeDir, adapters, "thread", "send", mine, "finish", "--steer", "--wait=false")
	check.NoError(t, <-done, "thread start")
	if strings.Contains(stderr.String(), string(pending.RuntimeRequests[0].ID)) {
		t.Fatal("reported another client's approval")
	}
	mustRunCLI(t, homeDir, adapters, "thread", "approve", string(other.Thread.ID), string(pending.RuntimeRequests[0].ID))
	if !strings.Contains(stdout.String(), "Mine is done.") {
		t.Fatalf("the waiting command should print its own reply, got %q", stdout.String())
	}
}

func unsettledEffects(t *testing.T, homeDir string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(homeDir, "state.db")+"?_pragma=busy_timeout(5000)")
	check.NoError(t, err, "open state database")
	defer func() { _ = db.Close() }()
	var count int
	check.NoError(t, db.QueryRow("SELECT COUNT(*) FROM outbox_effects WHERE status IN ('pending', 'running')").Scan(&count), "count unfinished effects")
	return count
}

func showThread(t *testing.T, homeDir string, adapters []provider.ProviderAdapter, threadID string) domain.ThreadProjection {
	t.Helper()
	out := mustRunCLI(t, homeDir, adapters, "thread", "show", threadID, "--json")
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
	repoDir := newCLIRepo(t, "drained")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		TextDeltas:   []string{"Done."},
		DelayPerStep: 50 * time.Millisecond,
	}))}
	run := func(args ...string) string {
		t.Helper()
		out := mustRunCLI(t, homeDir, adapters, args...)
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
	check.NoError(t, json.Unmarshal([]byte(run("thread", "fork", threadID, "--json")), &forked), "decode fork")
	run("thread", "delete", forked.ThreadID)
	worktree := showThread(t, homeDir, adapters, threadID).Thread.WorktreePath
	run("thread", "delete", threadID)
	if _, err := os.Stat(worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleting the last thread should have removed its worktree before exiting, got %v", err)
	}
}

func TestThreadStartLaunchesOneWorktreeThreadPerModel(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "fanout")
	script := mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}})
	adapters := []provider.ProviderAdapter{
		mock.New(mock.WithInstanceID("mock"), script),
		mock.New(mock.WithInstanceID("mock2"), script),
	}

	out, _, err := runCLI(t, homeDir, adapters, "thread", "start", "compare", "--project", repoDir,
		"--model", "mock/mock-model-1", "--model", "mock/missing", "--model", "mock2/mock-model-2", "--json")
	if err == nil || !strings.Contains(err.Error(), "mock/missing") {
		t.Fatalf("expected the unknown model to fail the command, got %v\n%s", err, out)
	}
	var results []struct {
		Model  string            `json:"model"`
		Thread *domain.AppThread `json:"thread"`
		Error  string            `json:"error"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &results), "decode results")
	if len(results) != 3 || results[0].Thread == nil || results[1].Thread != nil || results[1].Error == "" || results[2].Thread == nil {
		t.Fatalf("expected two threads around one failure, got %s", out)
	}
	first := showThread(t, homeDir, adapters, string(results[0].Thread.ID))
	second := showThread(t, homeDir, adapters, string(results[2].Thread.ID))
	for _, want := range []struct {
		proj     domain.ThreadProjection
		provider domain.ProviderInstanceID
		model    string
		title    string
	}{
		{first, "mock", "mock-model-1", "compare (mock/mock-model-1)"},
		{second, "mock2", "mock-model-2", "compare (mock2/mock-model-2)"},
	} {
		got := want.proj.Thread
		if got.ModelSelection.InstanceID != want.provider || got.ModelSelection.Model != want.model || got.Title != want.title || got.WorktreePath == "" {
			t.Fatalf("thread got selection=%+v title=%q worktree=%q, want %s/%s", got.ModelSelection, got.Title, got.WorktreePath, want.provider, want.model)
		}
		if len(want.proj.Runs) != 1 || want.proj.Runs[0].Status != domain.RunStatusCompleted {
			t.Fatalf("expected a completed first run for %s, got %+v", want.title, want.proj.Runs)
		}
	}
	if first.Thread.WorktreePath == second.Thread.WorktreePath {
		t.Fatalf("expected separate worktrees, both use %s", first.Thread.WorktreePath)
	}
	if len(first.Thread.Tags) != 1 || !slices.Equal(first.Thread.Tags, second.Thread.Tags) {
		t.Fatalf("expected one shared tag, got %v and %v", first.Thread.Tags, second.Thread.Tags)
	}
}

func TestCheckpointRollbackPrintsCLIFlagHintsOnMainCheckout(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "main-rollback")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))}

	started := mustRunCLI(t, homeDir, adapters, "thread", "start", "first", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false")
	threadID := strings.Fields(started)[1]
	mustRunCLI(t, homeDir, adapters, "thread", "send", threadID, "second")

	_, _, err := runCLI(t, homeDir, adapters, "checkpoint", "rollback", threadID, "0")
	if err == nil {
		t.Fatal("expected rollback on main checkout without --force or --no-files to fail")
	}
	if !strings.Contains(err.Error(), "--no-files") || !strings.Contains(err.Error(), "--worktree") {
		t.Fatalf("expected CLI rollback error to include --no-files and --worktree hints, got %v", err)
	}
}

func TestThreadRetryRecoversAFailedWorktreeSetup(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "setup")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))}
	mustRunCLI(t, homeDir, adapters, "project", "add", repoDir)
	st, err := store.Open(context.Background(), filepath.Join(homeDir, "state.db"))
	check.NoError(t, err, "open state database")
	projects, err := st.Projects().List(context.Background(), false)
	if err != nil || len(projects) != 1 {
		t.Fatalf("expected the added project, got %v: %v", projects, err)
	}
	project := projects[0]
	project.Scripts = []domain.ProjectScript{{Name: "install", Command: "test -f ready || { echo missing; exit 3; }", Setup: true}}
	check.NoError(t, errors.Join(st.Projects().Upsert(context.Background(), project), st.Close()), "save setup script")

	started, _, err := runCLI(t, homeDir, adapters, "thread", "start", "go", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree")
	if err == nil || !strings.Contains(err.Error(), `setup script "install" exited with status 3`) || !strings.Contains(err.Error(), "thread retry") {
		t.Fatalf("expected the failed setup script and how to retry, got %v\n%s", err, started)
	}
	threadID := strings.Fields(started)[1]
	check.NoError(t, os.WriteFile(filepath.Join(showThread(t, homeDir, adapters, threadID).Thread.WorktreePath, "ready"), nil, 0o644))

	retried, _, err := runCLI(t, homeDir, adapters, "thread", "retry", threadID)
	if err != nil || !strings.Contains(retried, "status: completed") || !strings.Contains(retried, "Done.") {
		t.Fatalf("retry should run the first turn after setup succeeds, got %v\n%s", err, retried)
	}
}

func TestQueuedMessagesReportTheirOutcomeAndCanBeManaged(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "queued")
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	serveTest(t, homeDir, app.WithExtraAdapters(adapters...))
	run := func(args ...string) string {
		t.Helper()
		return mustRunCLI(t, homeDir, adapters, args...)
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
		check.NoError(t, json.Unmarshal([]byte(run("thread", "queue", "list", threadID, "--json")), &entries), "decode queue")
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

func TestInterruptingAWaitingCommandLeavesItsThreadRunning(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "interrupted")
	adapters := []provider.ProviderAdapter{mock.New(
		mock.WithInstanceID("mock"),
		mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}),
	)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	serveTest(t, homeDir, app.WithExtraAdapters(adapters...))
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
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected wait cancellation, got %v", err)
	}
	if !providerTurnRunning(0)(showThread(t, homeDir, adapters, threadID)) {
		t.Fatal("closing client stopped the provider")
	}
	mustRunCLI(t, homeDir, adapters, "thread", "stop", threadID)
	waitForThread(t, homeDir, adapters, threadID, "explicit stop", func(p domain.ThreadProjection) bool { return p.Runs[0].Status == domain.RunStatusInterrupted })
}

func TestAttachedFilesReachTheProviderAndRejectedOnesLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "attach")
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	evidence := filepath.Join(t.TempDir(), "evidence.log")
	check.NoError(t, os.WriteFile(evidence, []byte("stack trace"), 0o644))
	run := func(args ...string) string {
		t.Helper()
		return mustRunCLI(t, homeDir, adapters, args...)
	}
	stored := func() []string {
		matches, err := filepath.Glob(filepath.Join(homeDir, "attachments", "*", "*"))
		check.NoError(t, err)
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
	repoDir := newCLIRepo(t, "merged")
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	run := func(args ...string) string {
		t.Helper()
		return mustRunCLI(t, homeDir, adapters, args...)
	}

	parent := strings.Fields(run("thread", "start", "groundwork", "--project", repoDir, "--provider", "mock", "--model", "mock-1"))[1]
	var forked struct {
		ThreadID string `json:"threadId"`
	}
	check.NoError(t, json.Unmarshal([]byte(run("thread", "fork", parent, "--json")), &forked), "decode fork")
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
	repoDir := newCLIRepo(t, "delegating")
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
		mock.TurnScript{WaitForSteer: true, TextDeltas: []string{"Delegated the research."}},
		mock.TurnScript{TextDeltas: []string{"The child found it."}},
		mock.TurnScript{TextDeltas: []string{"The parent used the findings."}},
	))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	serveTest(t, homeDir, app.WithExtraAdapters(adapters...))
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeCLI(ctx, homeDir, adapters, &stdout, &stderr,
			"thread", "start", "research this", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--mode", "full-access")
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
	check.NoError(t, err, "connect through the bridge")
	delegated, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "delegate_task", Arguments: map[string]any{"task": "find the cause"}})
	if err != nil || delegated.IsError {
		t.Fatalf("delegate_task through the bridge: %v %+v", err, delegated)
	}
	waitForThread(t, homeDir, adapters, threadID, "the queued task report", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2
	})
	mustRunCLI(t, homeDir, adapters, "thread", "send", threadID, "wrap up", "--steer")
	if err := <-done; err != nil {
		t.Fatalf("thread start: %v\n%s", err, stderr.String())
	}
	if printed := stdout.String(); !strings.Contains(printed, "The parent used the findings.") {
		t.Fatalf("the waiting command should print the answer to the task report, got %q", printed)
	}
	task := showThread(t, homeDir, adapters, threadID).Subagents[0]
	shown := mustRunCLI(t, homeDir, adapters, "thread", "show", threadID)
	for _, want := range []string{"find the cause", "completed", string(*task.ChildThreadID), "The child found it."} {
		_, subagents, _ := strings.Cut(shown, "Subagents (1):")
		listed, _, _ := strings.Cut(subagents, "\n\n")
		if !strings.Contains(listed, want) {
			t.Fatalf("thread show should list the subagent with %q, got:\n%s", want, shown)
		}
	}

	check.NoError(t, agent.Close(), "close the agent connection")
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
	repoDir := newCLIRepo(t, "background")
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
		repoDir := newCLIRepo(t, "wt-repo")

		cfg := config.DefaultConfig(homeDir)
		cfg.Defaults.UseWorktree = true
		check.NoError(t, config.Save(cfg), "config.Save")
		adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		out := mustRunCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--effort", "minimal", "--json")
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

		out = mustRunCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false", "--json")
		var noWT struct {
			Thread domain.AppThread `json:"thread"`
		}
		check.NoError(t, json.Unmarshal([]byte(out), &noWT), "unmarshal no-worktree thread")
		if noWT.Thread.WorktreePath != "" {
			t.Fatalf("expected --worktree=false to override config default, got %q", noWT.Thread.WorktreePath)
		}

		if _, _, err := runCLI(t, homeDir, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false", "--branch", "feat-err"); err == nil {
			t.Fatalf("expected error when combining --worktree=false with --branch")
		}

		homeBranch := t.TempDir()
		out = mustRunCLI(t, homeBranch, adapters,
			"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--branch", "feat-implied-wt", "--json")
		var implied struct {
			Thread domain.AppThread `json:"thread"`
		}
		check.NoError(t, json.Unmarshal([]byte(out), &implied), "unmarshal implied worktree thread")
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
		repoDir := newCLIRepo(t, "wf-asks")
		wfPath := filepath.Join(repoDir, ".xocode", "workflows", "two-gates.yaml")
		check.NoError(t, os.MkdirAll(filepath.Dir(wfPath), 0o755), "mkdir workflows")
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
		check.NoError(t, os.WriteFile(wfPath, []byte(wfYAML), 0o644), "write workflow")
		adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

		out := mustRunCLI(t, homeDir, adapters, "workflow", "run", "two-gates", "--project", repoDir)
		if !strings.Contains(out, "workflow answer ") || !strings.Contains(out, "--choice go --resume") || !strings.Contains(out, "--choice abort") {
			t.Fatalf("expected workflow run to print actionable answer commands, got:\n%s", out)
		}

		asksOut := mustRunCLI(t, homeDir, adapters, "workflow", "asks", "--json")
		var asks []domain.WorkflowAsk
		if err := json.Unmarshal([]byte(asksOut), &asks); err != nil || len(asks) != 1 {
			t.Fatalf("expected 1 open ask, got %s (err=%v)", asksOut, err)
		}
		mustRunCLI(t, homeDir, adapters, "workflow", "answer", string(asks[0].WorkflowRunID), string(asks[0].ID), "--choice", "go")

		resumeOut := mustRunCLI(t, homeDir, adapters, "workflow", "resume", string(asks[0].WorkflowRunID))
		if !strings.Contains(resumeOut, "Pending ask ") || !strings.Contains(resumeOut, "--choice ship --resume") {
			t.Fatalf("expected workflow resume to print the second pending ask and answer command, got:\n%s", resumeOut)
		}
	})

	t.Run("provider models reports actual fallback source and doctor prints git and providers", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		check.NoError(t, config.Save(testkit.ConfigWithoutProviderCLIs(homeDir)))
		adapters := []provider.ProviderAdapter{
			&cliFailingDiscoverAdapter{Adapter: mock.New(mock.WithInstanceID("mock-fail-live"))},
		}

		out := mustRunCLI(t, homeDir, adapters, "provider", "models", "--json")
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

		docOut := mustRunCLI(t, homeDir, adapters, "doctor")
		for _, want := range []string{"Git:               available", "History Records:   ", "Background Queue:  ", "Providers:", "mock-fail-live [mock]: available"} {
			if !strings.Contains(docOut, want) {
				t.Fatalf("doctor output missing %q:\n%s", want, docOut)
			}
		}
	})

	t.Run("watchRequests announces a second concurrent pending approval on the same thread", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		repoDir := newCLIRepo(t, "concurrent-approvals")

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

		srv := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		owner := srv.App

		project, _, err := owner.EnsureProject(ctx, repoDir)
		check.NoError(t, err, "EnsureProject")
		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Concurrent approvals",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		check.NoError(t, err, "CreateThread")
		threadID := created.Thread.ID
		waiting, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		check.NoError(t, err, "wait for first approval")

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var queuedOut, queuedErr lockedBuffer
		queuedDone := make(chan error, 1)
		go func() {
			queuedDone <- executeCLI(watchCtx, homeDir, adapters, &queuedOut, &queuedErr,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait")
		}()

		printedCommand(t, ctx, &queuedErr, queuedDone, string(req1)+" --decision accept")

		check.NoError(t, owner.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventRuntimeRequestUpdate,
			ThreadID:  threadID,
			RunID:     waiting.RuntimeRequests[0].RunID,
			Timestamp: time.Now().UTC(),
			RuntimeRequest: &domain.RuntimeRequest{
				ID:        req2,
				ThreadID:  threadID,
				RunID:     waiting.RuntimeRequests[0].RunID,
				Kind:      domain.RequestKindCommand,
				Status:    domain.RuntimeRequestPending,
				Prompt:    "Run second command?",
				CreatedAt: time.Now().UTC(),
			},
		}), "IngestProviderEvent with second pending request")

		printedCommand(t, ctx, &queuedErr, queuedDone, string(req2)+" --decision accept")
		watchCancel()
		<-queuedDone
	})
}

func TestSubcommandErrorsPointToTheRelevantHelp(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for _, tc := range []struct{ args, help, hint string }{
		{"thread queue lst", "thread queue", "list"},
		{"completion bsh", "completion", "bash"},
		{"project lst", "project", "list"},
		{"thread approve example", "thread approve", "<request-id>"},
		{"thread list --bad-flag", "thread list", "--bad-flag"},
	} {
		_, _, err := runCLI(t, home, nil, strings.Fields(tc.args)...)
		if err == nil || !strings.Contains(err.Error(), "xocode "+tc.help+" --help") || !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("xocode %s should explain %q and point to help for %s, got %v", tc.args, tc.hint, tc.help, err)
		}
	}
	if help := mustRunCLI(t, home, nil, "thread", "queue"); !strings.Contains(help, "list") {
		t.Fatalf("bare queue command should still show its subcommands, got %q", help)
	}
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
			withTestServer(app.WithWorkerCount(2)),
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
		check.NoError(t, os.MkdirAll(nonGitDir, 0o755), "mkdir nonGitDir")
		t.Chdir(nonGitDir)

		var gotReq cli.TUIRequest
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			withTestServer(app.WithWorkerCount(2)),
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
			cli.WithTUIRunner(func(_ context.Context, req cli.TUIRequest) error {
				gotReq = req
				return nil
			}),
		)
		root.SetArgs([]string{"--home", homeDir})
		check.NoError(t, root.ExecuteContext(context.Background()), "root launch in non-git dir")
		if gotReq.InitialProject == "" {
			t.Fatalf("expected InitialProject to be auto-registered for non-git cwd")
		}
	})
}

func TestThreadScriptCanResumeWorkAndStartFreshWithoutLosingHistory(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	repo := newCLIRepo(t, "script")
	adapter := mock.New()
	srv, err := server.Start(t.Context(), home, app.WithExtraAdapters(adapter))
	check.NoError(t, err, "server")
	defer srv.Close()

	id := strings.TrimSpace(mustRunCLI(t, home, nil, "thread", "start", "--project", repo, "--provider", string(adapter.InstanceID()), "--wait=false", "-q"))
	if id == "" {
		t.Fatal("quiet background start should return a usable thread ID")
	}
	mustRunCLI(t, home, nil, "thread", "send", id, "original context")
	mustRunCLI(t, home, nil, "thread", "settle", id)
	mustRunCLI(t, home, nil, "thread", "unsettle", id)
	if proj := showThread(t, home, nil, id); proj.Thread.SettledAt != nil || len(proj.Runs) != 1 {
		t.Fatalf("unsettle should restore the thread without another turn, got %v and %d runs", proj.Thread.SettledAt, len(proj.Runs))
	}
	mustRunCLI(t, home, nil, "thread", "send", id, "--fresh", "new context")
	calls := adapter.StartCalls()
	if len(calls) != 2 || calls[0].ProviderThread.ID == calls[1].ProviderThread.ID || calls[1].Message.Text != "new context" {
		t.Fatalf("expected a new provider conversation, got %+v", calls)
	}
	for _, note := range calls[1].AppContext {
		if strings.Contains(note.Text, "original context") {
			t.Fatal("fresh send included the previous conversation")
		}
	}
	if shown := mustRunCLI(t, home, nil, "thread", "show", id); !strings.Contains(shown, "original context") || !strings.Contains(shown, "new context") {
		t.Fatalf("fresh send lost conversation history:\n%s", shown)
	}
}

func TestThreadPromptSourcesWaitFalseOutputModesAndProgress(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "prompt-repo")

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
			withTestServer(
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
		check.NoError(t, os.WriteFile(promptFile, []byte("Reply concisely from file\n"), 0o644), "write prompt file")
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
		check.NoError(t, err, "thread start --file --output-only")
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

	t.Run("--wait=false returns with a live turn", func(t *testing.T) {
		home := t.TempDir()
		repo := newCLIRepo(t, "standalone-repo")
		adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}))
		serveTest(t, home, app.WithExtraAdapters(adapter))
		detached := mustRunCLI(t, home, nil, "thread", "start", "Say hello", "--project", repo, "--provider", "mock", "--model", "mock-1", "--wait=false", "--json")
		var started struct{ Thread domain.AppThread }
		check.NoError(t, json.Unmarshal([]byte(detached), &started), "read detached thread")
		waitForThread(t, home, nil, string(started.Thread.ID), "detached turn", providerTurnRunning(0))
		mustRunCLI(t, home, nil, "thread", "stop", string(started.Thread.ID))

		waitHome := t.TempDir()
		waitRepo := newCLIRepo(t, "wait-repo")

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

		srv := serveTest(t, waitHome, app.WithExtraAdapters(blocker), app.WithDisableCheckpoints(true))
		owner := srv.App

		proj, _, err := owner.EnsureProject(ctx, waitRepo)
		check.NoError(t, err, "EnsureProject")
		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      proj.ID,
			Title:          "Blocking Thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "block"},
		})
		check.NoError(t, err, "CreateThread")
		if _, err := owner.Engine().Threads.WaitForCondition(ctx, created.Thread.ID, func(p domain.ThreadProjection) bool {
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
	repoDir := newCLIRepo(t, "prefix-repo")

	maxTok := 200000
	cost := 0.0125
	exitZero := 0
	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	mustRunCLI(t, homeDir, adapters, "project", "add", repoDir, "--title", "Atlas")

	out1 := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree", "--branch", "feat-prefix", "--title", "Thread One", "--json")
	var start1 struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out1), &start1), "unmarshal start1")
	tid1 := string(start1.Thread.ID)

	title := strings.Repeat("界", 24)
	out2 := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--title", title, "--json")
	var start2 struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out2), &start2), "unmarshal start2")
	tid2 := string(start2.Thread.ID)

	diffOut := mustRunCLI(t, homeDir, adapters, "checkpoint", "diff", tid1[:12])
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
	mustRunCLI(t, homeDir, adapters, "thread", "send", tid1[:12], "Run inspection")

	listOut := mustRunCLI(t, homeDir, adapters, "thread", "list")
	for _, want := range []string{"PROJECT", "BRANCH", "UPDATED", "Atlas", "feat-prefix (wt)", title} {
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

	showOut := mustRunCLI(t, homeDir, adapters, "thread", "show", tid1[:12])
	for _, want := range []string{"Usage:", "used=1500/200000", "cost=$0.0125", "Tools (1):", "ls -la", "Plans (1):", "Inspect files", "failure [permission_error]: API key rejected"} {
		if !strings.Contains(showOut, want) {
			t.Fatalf("expected %q in enriched thread show:\n%s", want, showOut)
		}
	}

	wfDir := filepath.Join(repoDir, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir wfDir")
	wfYAML := `name: prefix-wf
version: 1
steps:
  - id: gate
    type: ask
    prompt: "Ship it?"
    choices:
      - yes
  - id: publish
    type: wait
  - id: confirm
    type: ask
    title: "Published {{.Steps.publish.Value.id}} at {{.Steps.publish.Value.price}}?"
    choices: [stop, continue]
    on_choice: {stop: stop}
`
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "prefix-wf.yaml"), []byte(wfYAML), 0o644), "write wf")
	wfOut := mustRunCLI(t, homeDir, adapters, "workflow", "run", "prefix-wf", "--project", repoDir, "--json")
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
	mustRunCLI(t, homeDir, adapters, "workflow", "answer", wrid[:12], askID[:12], "--choice", "yes", "--resume")
	signalled := mustRunCLI(t, homeDir, adapters, "workflow", "signal", "--run", wrid[:12], "--wait", "publish",
		"--value", `{"id":9007199254740993,"price":1.00000000000000001}`)
	if !strings.Contains(signalled, "Published 9007199254740993 at 1.00000000000000001?") {
		t.Fatalf("signal rounded the publication ID or price: %s", signalled)
	}
	mustRunCLI(t, homeDir, adapters, "workflow", "signal", "--run", wrid[:12], "--wait", "confirm", "--value", `{"choice":"stop"}`)
	stopped := mustRunCLI(t, homeDir, adapters, "workflow", "list", "--status", "stopped")
	if !strings.Contains(stopped, wrid) {
		t.Fatalf("stopped workflow missing from list: %s", stopped)
	}
}

func TestCLIManagementCommandsConfigProviderAndThread(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "mgmt-repo")

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{mockAdapter}

	if out, _, err := runCLI(t, homeDir, adapters, "config", "init"); err != nil || !strings.Contains(out, "Initialized config") {
		t.Fatalf("config init: out=%q err=%v", out, err)
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "init"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected config init without --force to fail, got: %v", err)
	}
	mustRunCLI(t, homeDir, adapters, "config", "init", "--force")

	for _, kv := range [][2]string{
		{"defaults.provider", "codex"},
		{"defaults.effort", "high"},
		{"defaults.fast_mode", "true"},
		{"defaults.follow_up_behavior", "queue"},
		{"defaults.runtime_mode", "auto"},
		{"defaults.interaction_mode", "plan"},
		{"defaults.use_worktree", "true"},
		{"defaults.auto_checkpoint", "false"},
		{"defaults.theme", "light"},
		{"settlement.after_days", "2.5"},
		{"settlement.settle_on_pull_request_terminal", "false"},
		{"settlement.keep_threads_with_pull_requests", "true"},
		{"providers.codex.display_name", "Codex CLI"},
	} {
		mustRunCLI(t, homeDir, adapters, "config", "set", kv[0], kv[1])
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "unknown.key", "val"); err == nil {
		t.Fatalf("expected error for unknown config key")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "defaults.runtime_mode", "bogus"); err == nil {
		t.Fatalf("expected error for invalid runtime_mode")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "defaults.theme", "invalid"); err == nil {
		t.Fatalf("expected error for invalid theme")
	}
	cfg, err := config.LoadFromDir(homeDir)
	check.NoError(t, err, "config.LoadFromDir")
	if cfg.Defaults.Provider != "codex" || cfg.Defaults.Effort != "high" || !cfg.Defaults.FastMode ||
		cfg.Defaults.FollowUpBehavior != "queue" || cfg.Defaults.RuntimeMode != domain.RuntimeModeAuto ||
		cfg.Defaults.InteractionMode != domain.InteractionModePlan || !cfg.Defaults.UseWorktree ||
		cfg.Defaults.AutoCheckpointEnabled() || cfg.Defaults.Theme != config.ThemeLight ||
		cfg.Providers["codex"].DisplayName != "Codex CLI" ||
		cfg.Settlement.EffectiveAfterDays() != 2.5 || cfg.Settlement.EffectiveSettleOnPullRequestTerminal() ||
		!cfg.Settlement.KeepThreadsWithPullRequests {
		t.Fatalf("unexpected saved config: %+v", cfg)
	}
	mustRunCLI(t, homeDir, adapters, "config", "set", "theme", "dark")
	cfg, err = config.LoadFromDir(homeDir)
	check.NoError(t, err, "config.LoadFromDir after theme alias")
	if cfg.Defaults.Theme != config.ThemeDark {
		t.Fatalf("theme alias did not persist dark, got %q", cfg.Defaults.Theme)
	}

	mustRunCLI(t, homeDir, adapters, "provider", "add-acp", "temp-acp", "--command", "echo")
	mustRunCLI(t, homeDir, adapters, "provider", "disable", "codex")
	cfg, err = config.LoadFromDir(homeDir)
	check.NoError(t, err, "config.LoadFromDir after disabling active default provider")
	if cfg.Providers["codex"].IsEnabled() {
		t.Fatalf("expected codex disabled")
	}
	if cfg.Defaults.Provider != "claude" {
		t.Fatalf("expected defaults.provider to fall back to claude after disabling codex, got %q", cfg.Defaults.Provider)
	}
	mustRunCLI(t, homeDir, adapters, "config", "set", "providers.claude.enabled", "false")
	cfg, err = config.LoadFromDir(homeDir)
	check.NoError(t, err, "config.LoadFromDir after disabling claude via config set")
	if cfg.Defaults.Provider != "temp-acp" {
		t.Fatalf("expected defaults.provider to fall back to temp-acp, got %q", cfg.Defaults.Provider)
	}
	mustRunCLI(t, homeDir, adapters, "provider", "enable", "claude")
	mustRunCLI(t, homeDir, adapters, "provider", "enable", "codex")
	cfg, err = config.LoadFromDir(homeDir)
	check.NoError(t, err, "config.LoadFromDir after re-enabling providers")
	if !cfg.Providers["codex"].IsEnabled() || !cfg.Providers["claude"].IsEnabled() {
		t.Fatalf("expected codex and claude re-enabled")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "provider", "remove", "claude"); err == nil || !strings.Contains(err.Error(), "disable") {
		t.Fatalf("expected error removing built-in provider, got: %v", err)
	}
	mustRunCLI(t, homeDir, adapters, "provider", "remove", "temp-acp")
	cfg, _ = config.LoadFromDir(homeDir)
	if _, exists := cfg.Providers["temp-acp"]; exists {
		t.Fatalf("expected temp-acp removed from config")
	}

	out := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree=false", "--title", "Original Name", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &started), "unmarshal started")
	prefix := string(started.Thread.ID)[:12]

	mustRunCLI(t, homeDir, adapters, "thread", "rename", prefix, "Updated", "Title")
	mustRunCLI(t, homeDir, adapters, "thread", "mode", prefix, "--mode", "full-access", "--interaction", "default")
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "mode", prefix); err == nil {
		t.Fatalf("expected thread mode with no flags to fail")
	}
	mustRunCLI(t, homeDir, adapters, "thread", "archive", prefix)
	listActive, _, err := runCLI(t, homeDir, adapters, "thread", "list", "--json")
	if err != nil || strings.Contains(listActive, string(started.Thread.ID)) {
		t.Fatalf("expected archived thread hidden from default thread list, got: %s (err=%v)", listActive, err)
	}
	mustRunCLI(t, homeDir, adapters, "thread", "unarchive", prefix)
	showJSON := mustRunCLI(t, homeDir, adapters, "thread", "show", prefix, "--json")
	var proj domain.ThreadProjection
	check.NoError(t, json.Unmarshal([]byte(showJSON), &proj), "unmarshal projection")
	if proj.Thread.Title != "Updated Title" || proj.Thread.RuntimeMode != domain.RuntimeModeFullAccess ||
		proj.Thread.InteractionMode != domain.InteractionModeDefault || proj.Thread.ArchivedAt != nil {
		t.Fatalf("unexpected thread state after rename/mode/unarchive: %+v", proj.Thread)
	}
}

func TestCLIThreadConfigureChangesModelAndProvider(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "repo")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock")), mock.New(mock.WithInstanceID("mock2"))}

	out := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &started), "unmarshal started")
	id := string(started.Thread.ID)

	if shown := mustRunCLI(t, homeDir, adapters, "thread", "configure", id); strings.TrimSpace(shown) != "mock/mock-1" {
		t.Fatalf("thread configure without flags should print the current provider and model, got %q", shown)
	}

	type configured struct {
		ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
		ModelSelection     domain.ModelSelection     `json:"modelSelection"`
	}
	var changed configured
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, homeDir, adapters, "thread", "configure", id, "--model", "mock-2", "--effort", "high", "--json")), &changed), "unmarshal configure")
	if changed.ProviderInstanceID != "mock" || changed.ModelSelection.Model != "mock-2" || changed.ModelSelection.Options["effort"] != "high" {
		t.Fatalf("thread configure should save the model and effort, got %+v", changed)
	}
	if saved := showThread(t, homeDir, adapters, id).Thread.ModelSelection; saved.Model != "mock-2" || saved.Options["effort"] != "high" {
		t.Fatalf("thread should keep the configured model for its next turn, got %+v", saved)
	}

	var switched configured
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, homeDir, adapters, "thread", "configure", id, "--provider", "mock2", "--json")), &switched), "unmarshal provider configure")
	if switched.ProviderInstanceID != "mock2" || showThread(t, homeDir, adapters, id).Thread.ProviderInstanceID != "mock2" {
		t.Fatalf("thread configure --provider should switch the provider, got %+v", switched)
	}
}

func TestCLIThreadShowNamesMessageSenders(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "repo")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))}

	started := mustRunCLI(t, homeDir, adapters, "thread", "start", "hello there", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree=false")
	threadID := strings.Fields(started)[1]

	_, messages, _ := strings.Cut(mustRunCLI(t, homeDir, adapters, "thread", "show", threadID), "Messages (")
	for _, want := range []string{"[user] (user via cli) hello there", "[assistant] (agent via provider) Done."} {
		if !strings.Contains(messages, want) {
			t.Fatalf("thread show should name who sent each message with %q, got:\n%s", want, messages)
		}
	}
}

func TestCLIThreadAutoSettle(t *testing.T) {
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "repo")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

	out := mustRunCLI(t, homeDir, adapters,
		"thread", "start", "--project", repoDir, "--provider", "mock", "--model", "mock-1",
		"--worktree=false", "--title", "Auto Settle", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &started), "unmarshal started")
	prefix := string(started.Thread.ID)[:12]

	neverOut := mustRunCLI(t, homeDir, adapters, "thread", "auto-settle", prefix, "never", "--json")
	var never struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(neverOut), &never), "unmarshal never result")
	if never.Thread.AutoSettleDisabledAt == nil {
		t.Fatalf("expected never to set AutoSettleDisabledAt: %+v", never.Thread)
	}

	defaultOut := mustRunCLI(t, homeDir, adapters, "thread", "auto-settle", prefix, "default", "--json")
	var restored struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(defaultOut), &restored), "unmarshal default result")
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
		withTestServer(app.WithHTTPClient(&http.Client{Transport: linear})),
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
	check.NoError(t, err)
	return holding
}

func TestProjectTrackerKeepsItsTokenInTheSecretsStoreOnly(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "repo")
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

func runWithMultiTrackerStdin(t *testing.T, homeDir, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	transport := linearAPI(func(r *http.Request) (*http.Response, error) {
		reply := func(status int, body string) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}
		if r.URL.Host == "api.linear.app" {
			return fakeLinearTeam(r)
		}
		if strings.HasSuffix(r.URL.Host, ".atlassian.net") {
			if r.URL.Path == "/rest/api/3/myself" {
				return reply(http.StatusOK, `{"accountId":"acc-1","displayName":"Dev"}`)
			}
			if key, ok := strings.CutPrefix(r.URL.Path, "/rest/api/3/project/"); ok {
				return reply(http.StatusOK, fmt.Sprintf(`{"id":"10001","key":%q,"name":"Project"}`, key))
			}
			return reply(http.StatusOK, `{}`)
		}
		return reply(http.StatusNotFound, `{"error":"unexpected host"}`)
	})
	root := cli.NewRootCommand(
		withTestServer(app.WithHTTPClient(&http.Client{Transport: transport})),
		cli.WithStreams(&stdout, &stderr),
	)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(append([]string{"--home", homeDir}, args...))
	err := root.ExecuteContext(ctx)
	return stdout.String(), err
}

func TestProjectShowAndTrackerListRemoveWorkflow(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "multi-tracker-repo")
	if _, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "add", repoDir, "--title", "Platform"); err != nil {
		t.Fatalf("project add: %v", err)
	}

	out, err := runWithMultiTrackerStdin(t, homeDir, "lin_api_good\n", "project", "tracker", "linear", repoDir, "--team", "ENG", "--additional-scope", "INFRA")
	if err != nil || !strings.Contains(out, "Linear teams ENG, INFRA") {
		t.Fatalf("project tracker linear: %q %v", out, err)
	}
	out, err = runWithMultiTrackerStdin(t, homeDir, "jira_tok_a\n", "project", "tracker", "jira", repoDir, "--site", "site-a.atlassian.net", "--project", "WEB", "--email", "dev@site-a.test", "--additional-scope", "OPS")
	if err != nil || !strings.Contains(out, "Jira projects WEB, OPS on https://site-a.atlassian.net") || !strings.Contains(out, "Linear teams ENG, INFRA") {
		t.Fatalf("project tracker jira: %q %v", out, err)
	}

	showOut, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "show", repoDir)
	if err != nil {
		t.Fatalf("project show: %v", err)
	}
	for _, want := range []string{"Issue Trackers (2):", "linear", "ENG, INFRA", "jira", "https://site-a.atlassian.net", "dev@site-a.test", "WEB, OPS"} {
		if !strings.Contains(showOut, want) {
			t.Fatalf("project show missing %q:\n%s", want, showOut)
		}
	}

	listOut, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "tracker", "list", repoDir)
	if err != nil {
		t.Fatalf("project tracker list: %v", err)
	}
	for _, want := range []string{"KIND", "SITE", "EMAIL", "SCOPES", "linear", "ENG, INFRA", "jira", "https://site-a.atlassian.net", "WEB, OPS"} {
		if !strings.Contains(listOut, want) {
			t.Fatalf("project tracker list missing %q:\n%s", want, listOut)
		}
	}

	listJSON, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "tracker", "list", repoDir, "--json")
	if err != nil {
		t.Fatalf("project tracker list --json: %v", err)
	}
	var parsedList struct {
		Trackers []domain.IssueTracker `json:"trackers"`
	}
	check.NoError(t, json.Unmarshal([]byte(listJSON), &parsedList), "unmarshal tracker list json")
	if len(parsedList.Trackers) != 2 {
		t.Fatalf("expected 2 trackers in JSON list, got %+v", parsedList.Trackers)
	}

	if _, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "tracker", "remove", repoDir, "--kind", "linear", "--scope", "INFRA"); err != nil {
		t.Fatalf("remove linear scope INFRA: %v", err)
	}
	if held := filesHolding(t, homeDir, "lin_api_good"); len(held) != 1 {
		t.Fatalf("expected Linear token preserved after removing one scope, got %v", held)
	}

	if _, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "tracker", "remove", repoDir, "--kind", "jira", "--site", "site-a.atlassian.net"); err != nil {
		t.Fatalf("remove jira site-a: %v", err)
	}
	if held := filesHolding(t, homeDir, "jira_tok_a"); len(held) != 0 {
		t.Fatalf("expected Jira token deleted, got %v", held)
	}
	if held := filesHolding(t, homeDir, "lin_api_good"); len(held) != 1 {
		t.Fatalf("expected Linear token still preserved, got %v", held)
	}

	listAfter, err := runWithMultiTrackerStdin(t, homeDir, "", "project", "tracker", "list", repoDir)
	if err != nil {
		t.Fatalf("project tracker list after remove: %v", err)
	}
	if strings.Contains(listAfter, "jira") || strings.Contains(listAfter, "INFRA") || !strings.Contains(listAfter, "ENG") {
		t.Fatalf("unexpected tracker list after targeted removals:\n%s", listAfter)
	}
}

func TestProjectRenameTimestamps(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), t.TempDir()
	register := func(title string) domain.Project {
		t.Helper()
		out := mustRunCLI(t, home, nil, "project", "add", repo, "--title", title, "--json")
		var result struct{ Project domain.Project }
		check.NoError(t, json.Unmarshal([]byte(out), &result), "read registration")
		return result.Project
	}
	first := register("first")
	second := register("second")
	same := register(" second ")
	if second.ID != first.ID || second.Title != "second" || !second.UpdatedAt.After(first.UpdatedAt) || !same.UpdatedAt.Equal(second.UpdatedAt) || !same.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("rename or no-op changed the wrong timestamps, first %+v, renamed %+v, repeated %+v", first, second, same)
	}
}

func TestCLIAndTUIThreadDefaults(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home, repo := t.TempDir(), newCLIRepo(t, "shared")
	cfg := config.DefaultConfig(home)
	cfg.Defaults.FastMode = true
	cfg.Defaults.Effort = "low"
	cfg.Defaults.FollowUpBehavior = config.FollowUpBehaviorQueue
	check.NoError(t, config.Save(cfg), "save defaults")
	adapter := mock.New()
	restricted := mock.DefaultCapabilities()
	restricted.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeFullAccess}
	adapters := []provider.ProviderAdapter{struct{ provider.ProviderAdapter }{adapter}, mock.New(mock.WithInstanceID("restricted"), mock.WithCapabilities(restricted))}
	open := func() *app.App {
		a, err := app.Open(ctx, app.WithHomeDir(home), app.WithExtraAdapters(adapters...))
		check.NoError(t, err, "open app")
		return a
	}
	setup := open()
	project, _, err := setup.EnsureProject(ctx, repo)
	check.NoError(t, err, "ensure project")
	project.DefaultModelSelection = &domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "project-choice", Options: map[string]any{"reasoningEffort": "medium", "serviceTier": "priority"}}
	project.DefaultUseWorktree = true
	check.NoError(t, setup.Engine().Projects.UpdateProject(ctx, project), "set project defaults")
	check.NoError(t, setup.Close(ctx), "close setup")
	file := filepath.Join(repo, "app.txt")
	prompt := "First line\nsecond line"
	out := mustRunCLI(t, home, adapters, "thread", "start", prompt, "--project", repo, "--provider", string(adapter.InstanceID()), "--worktree=false", "--attach", file, "--fast=false", "--effort", "high", "--json")
	var created struct{ Thread domain.AppThread }
	check.NoError(t, json.Unmarshal([]byte(out), &created), "read thread")
	if _, _, err := runCLI(t, home, adapters, "thread", "switch-provider", string(created.Thread.ID), "--provider", "restricted"); err == nil || !strings.Contains(err.Error(), "runtime mode") {
		t.Fatalf("incompatible CLI switch returned %v", err)
	}
	srv := serveTest(t, home, app.WithExtraAdapters(adapters...))
	a := srv.App
	backend := remoteBackend(t, ctx, home)
	cliThread, err := backend.GetThread(ctx, created.Thread.ID)
	check.NoError(t, err, "load CLI thread")
	uiThread, err := backend.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID: project.ID, InitialMessage: prompt, AttachmentPaths: []string{file}, WorktreeSet: true,
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Options: map[string]any{"effort": "high", "fastMode": false}},
	})
	check.NoError(t, err, "create TUI thread")
	check.NoError(t, a.Drain(ctx), "finish first prompt")
	if err := backend.SwitchProvider(ctx, uiThread.Thread.ID, domain.ModelSelection{InstanceID: "restricted"}); err == nil || !strings.Contains(err.Error(), "runtime mode") {
		t.Fatalf("incompatible TUI switch returned %v", err)
	}
	for _, id := range []domain.ThreadID{cliThread.Thread.ID, uiThread.Thread.ID} {
		proj, err := backend.GetThread(ctx, id)
		check.NoError(t, err, "read thread")
		thread := proj.Thread
		sel := thread.ModelSelection
		if thread.Title != "First line" || thread.RuntimeMode != cfg.Defaults.RuntimeMode || thread.WorktreePath != "" || sel.InstanceID != adapter.InstanceID() || sel.Model != project.DefaultModelSelection.Model || !maps.Equal(sel.Options, map[string]any{"effort": "high", "fastMode": false}) {
			t.Fatalf("unexpected defaults for %s, %+v", thread.CreationSource, thread)
		}
		files := proj.Messages[0].Attachments
		if len(files) != 1 || files[0].Name != filepath.Base(file) || files[0].Path == file {
			t.Fatalf("attachment lost for %s, %+v", thread.CreationSource, files)
		}
	}
	adapter.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	id := uiThread.Thread.ID
	check.NoError(t, backend.SendMessage(ctx, tui.SendMessageInput{ThreadID: id, Text: "running"}), "start active turn")
	waitForThread(t, home, adapters, string(id), "running turn", providerTurnRunning(1))
	check.NoError(t, backend.SendMessage(ctx, tui.SendMessageInput{ThreadID: id, Text: "queue by default"}), "follow up")
	mustRunCLI(t, home, adapters, "thread", "send", string(id), "explicit queue", "--queue", "--wait=false")
	if queued := showThread(t, home, adapters, string(id)).QueuedPrompts(); len(queued) != 2 {
		t.Fatalf("expected both follow-ups queued, got %+v", queued)
	}
	mustRunCLI(t, home, adapters, "thread", "send", string(id), "finish", "--steer", "--wait=false")
	check.NoError(t, a.Drain(ctx), "finish queued turns")
	if len(adapter.SteerCalls()) != 1 {
		t.Fatal("only explicit steering should have steered")
	}
}

func TestCLIAndTUIShareWorkflowRuns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home, repo := t.TempDir(), t.TempDir()
	dir := filepath.Join(repo, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(dir, 0700), "workflow folder")
	check.NoError(t, os.WriteFile(filepath.Join(dir, "review.yaml"), []byte(`version: 1
name: review
steps:
  - id: confirm
    type: ask
    prompt: Continue?
`), 0600), "workflow")
	start := func() workflow.RunDetail {
		t.Helper()
		out := mustRunCLI(t, home, nil, "workflow", "run", "review", "--project", repo, "--key", "same-review", "--json")
		var detail workflow.RunDetail
		check.NoError(t, json.Unmarshal([]byte(out), &detail), "read workflow")
		return detail
	}
	first, repeated := start(), start()
	if first.Run.ID == "" || first.Run.ID != repeated.Run.ID || len(first.Asks) != 1 {
		t.Fatalf("repeat created a different run or lost its ask, %+v %+v", first, repeated)
	}
	serveTest(t, home)
	backend := remoteBackend(t, ctx, home)
	project, err := backend.AddProject(ctx, repo)
	check.NoError(t, err, "load project")
	runs, err := backend.ListWorkflows(ctx, project.ID)
	check.NoError(t, err, "list runs")
	if len(runs) != 1 || runs[0].Run.ID != first.Run.ID || len(runs[0].Asks) != 1 || runs[0].Asks[0].ID != first.Asks[0].ID {
		t.Fatalf("backend did not see CLI ask, %+v", runs)
	}
	check.NoError(t, backend.AnswerWorkflowAsk(ctx, tui.AnswerWorkflowAskInput{RunID: first.Run.ID, AskID: first.Asks[0].ID, Choice: "yes"}), "answer ask")
	check.NoError(t, backend.ResumeWorkflow(ctx, first.Run.ID), "resume workflow")
	out := mustRunCLI(t, home, nil, "workflow", "show", string(first.Run.ID), "--json")
	var final workflow.RunDetail
	check.NoError(t, json.Unmarshal([]byte(out), &final), "read completed workflow")
	if final.Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("CLI saw %s after TUI resumed the workflow", final.Run.Status)
	}
}

func TestUnsupportedInteractionPreservesRuntimeMode(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), t.TempDir()
	caps := mock.DefaultCapabilities()
	caps.RuntimePolicy.SupportedInteractionModes = []domain.InteractionMode{domain.InteractionModeDefault}
	adapter := mock.New(mock.WithCapabilities(caps))
	adapters := []provider.ProviderAdapter{adapter}
	out := mustRunCLI(t, home, adapters, "thread", "start", "--project", repo, "--provider", string(adapter.InstanceID()), "--mode", "approval-required", "--json")
	var before struct{ Thread domain.AppThread }
	check.NoError(t, json.Unmarshal([]byte(out), &before), "read thread")
	id := string(before.Thread.ID)
	if _, _, err := runCLI(t, home, adapters, "thread", "mode", id, "--mode", "full-access", "--interaction", "plan"); err == nil || !strings.Contains(err.Error(), "interaction mode") {
		t.Fatalf("expected an unsupported interaction mode error, got %v", err)
	}
	after := showThread(t, home, adapters, id).Thread
	if before.Thread.RuntimeMode != after.RuntimeMode || before.Thread.InteractionMode != after.InteractionMode {
		t.Fatalf("rejected update left thread in %s / %s", after.RuntimeMode, after.InteractionMode)
	}
}

func TestUnsupportedModeReportedBeforeWorktreeCreation(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	adapter := mock.New(mock.WithCapabilities(caps))
	_, _, err := runCLI(t, t.TempDir(), []provider.ProviderAdapter{adapter}, "thread", "start", "--project", t.TempDir(), "--provider", string(adapter.InstanceID()), "--mode", "full-access", "--worktree")
	if err == nil || !strings.Contains(err.Error(), "runtime mode") {
		t.Fatalf("expected a permission error before Git tried to create a worktree, got %v", err)
	}
}

func TestSecretRequestWaitPrintsAnswerCommandAndHandlesNullAnswersJSON(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}))
	adapters := []provider.ProviderAdapter{mockAdapter}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv := serveTest(t, homeDir, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
	owner := srv.App
	project, _, err := owner.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "add project")
	created, err := owner.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Secrets",
		InitialMessage: "deploy",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "create thread")
	threadID := created.Thread.ID
	_, err = owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusRunning
	})
	check.NoError(t, err, "wait for running turn")

	watchCtx, cancelWatch := context.WithCancel(ctx)
	var stdout, stderr lockedBuffer
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- executeCLI(watchCtx, homeDir, adapters, &stdout, &stderr, "thread", "send", string(threadID), "follow-up", "--queue", "--wait")
	}()

	singleAnswered := make(chan orchestrator.SecretResponse, 1)
	go func() {
		_, resp, _ := owner.Engine().Runtime.RequestSecret(ctx, threadID, domain.SecretRequestSpec{
			Label:  "API key",
			Reason: "authenticate",
		}, time.Minute)
		singleAnswered <- resp
	}()
	pending, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
	})
	check.NoError(t, err, "wait for single secret request")

	printedCommand(t, ctx, &stderr, waitDone, "--answer 'value=<secret>'")
	if strings.Contains(stderr.String(), "--decision accept") {
		t.Fatalf("secret request must not suggest --decision accept:\n%s", stderr.String())
	}
	mustRunCLI(t, homeDir, adapters,
		"thread", "answer", string(threadID), string(pending.RuntimeRequests[0].ID),
		"--answers-json", "null", "--answer", "value=sec-null-json", "--json",
	)
	if resp := <-singleAnswered; resp.Status != orchestrator.SecretStatusSaved || resp.Value != "sec-null-json" {
		t.Fatalf("unexpected secret response: %+v", resp)
	}

	multiAnswered := make(chan orchestrator.SecretResponse, 1)
	go func() {
		_, resp, _ := owner.Engine().Runtime.RequestSecret(ctx, threadID, domain.SecretRequestSpec{
			Label: "Registry credentials",
			Fields: []domain.SecretRequestField{
				{Name: "username", Label: "Username"},
				{Name: "password", Label: "Password"},
			},
		}, time.Minute)
		multiAnswered <- resp
	}()
	pendingMulti, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 2 && p.RuntimeRequests[1].Status == domain.RuntimeRequestPending
	})
	check.NoError(t, err, "wait for multi-field secret request")

	printedCommand(t, ctx, &stderr, waitDone, "--answer 'username=<value>' --answer 'password=<value>'")
	if strings.Contains(stderr.String(), "--decision accept") {
		t.Fatalf("multi-field secret request must not suggest --decision accept:\n%s", stderr.String())
	}
	mustRunCLI(t, homeDir, adapters,
		"thread", "answer", string(threadID), string(pendingMulti.RuntimeRequests[1].ID),
		"--answer", "username=alice", "--answer", "password=wonder", "--json",
	)
	if resp := <-multiAnswered; resp.Status != orchestrator.SecretStatusSaved || resp.Values["username"] != "alice" || resp.Values["password"] != "wonder" {
		t.Fatalf("unexpected multi-field secret response: %+v", resp)
	}
	cancelWatch()
	<-waitDone
}

func TestConcurrentConfigSetPreservesBothUpdates(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	serveTest(t, homeDir, app.WithDisableCheckpoints(true))

	type update struct {
		key   string
		value string
	}
	updates := []update{
		{key: "defaults.fast_mode", value: "true"},
		{key: "defaults.use_worktree", value: "true"},
		{key: "defaults.effort", value: "high"},
	}
	start := make(chan struct{})
	errs := make(chan error, len(updates))
	var wg sync.WaitGroup
	for _, u := range updates {
		wg.Go(func() {
			<-start
			_, _, err := runCLI(t, homeDir, nil, "config", "set", u.key, u.value)
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		check.NoError(t, err, "concurrent config set")
	}

	out := mustRunCLI(t, homeDir, nil, "config", "show", "--json")
	var cfg config.Config
	check.NoError(t, json.Unmarshal([]byte(out), &cfg), "decode config")
	if !cfg.Defaults.FastMode || !cfg.Defaults.UseWorktree || cfg.Defaults.Effort != "high" {
		t.Fatalf("concurrent config updates clobbered each other: %+v", cfg.Defaults)
	}

	if _, _, err := runCLI(t, homeDir, nil, "config", "init"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected non-forced online config init to reject existing config, got %v", err)
	}
	out = mustRunCLI(t, homeDir, nil, "config", "show", "--json")
	var afterInit config.Config
	check.NoError(t, json.Unmarshal([]byte(out), &afterInit), "decode config after rejected init")
	if !afterInit.Defaults.FastMode || !afterInit.Defaults.UseWorktree || afterInit.Defaults.Effort != "high" {
		t.Fatalf("rejected config init overwrote existing config: %+v", afterInit.Defaults)
	}

	_, err := config.Update(homeDir, func(disk *config.Config) error {
		disk.Defaults.FollowUpBehavior = config.FollowUpBehaviorQueue
		return nil
	})
	check.NoError(t, err, "external disk edit while server is running")
	mustRunCLI(t, homeDir, nil, "config", "set", "defaults.effort", "low")
	reloaded, err := config.LoadFromDir(homeDir)
	check.NoError(t, err, "reload config from disk")
	if reloaded.Defaults.FollowUpBehavior != config.FollowUpBehaviorQueue || reloaded.Defaults.Effort != "low" {
		t.Fatalf("online config set clobbered out-of-band disk edit: %+v", reloaded.Defaults)
	}

	minimalHome := t.TempDir()
	check.NoError(t, os.WriteFile(config.ConfigPath(minimalHome), []byte("[defaults]\neffort = \"medium\"\n"), 0o600), "write minimal config")
	minimalSrv := serveTest(t, minimalHome, app.WithDisableCheckpoints(true))
	runningEnvID := minimalSrv.App.Config().EnvironmentID
	mustRunCLI(t, minimalHome, nil, "config", "set", "defaults.fast_mode", "true")
	minimalLoaded, err := config.LoadFromDir(minimalHome)
	check.NoError(t, err, "load minimal config after online set")
	if !minimalLoaded.Defaults.FastMode || minimalLoaded.Defaults.Effort != "medium" || minimalLoaded.EnvironmentID != runningEnvID {
		t.Fatalf("unexpected minimal config after online set: fast=%t effort=%q env=%q wantEnv=%q",
			minimalLoaded.Defaults.FastMode, minimalLoaded.Defaults.Effort, minimalLoaded.EnvironmentID, runningEnvID)
	}
}

func serveTest(t *testing.T, home string, opts ...app.Option) *server.Server {
	t.Helper()
	srv, err := server.Start(context.Background(), home, opts...)
	check.NoError(t, err, "start server")
	t.Cleanup(func() { check.NoError(t, srv.Close(), "stop server") })
	return srv
}

func remoteBackend(t *testing.T, ctx context.Context, home string) tui.Backend {
	t.Helper()
	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect")
	t.Cleanup(c.Close)
	b, err := c.TUIBackend(ctx)
	check.NoError(t, err, "backend")
	return b
}

func withTestServer(opts ...app.Option) cli.Option {
	return cli.WithConnector(func(ctx context.Context, home string) (*client.Client, func(), error) {
		c, err := client.Dial(ctx, home)
		if err == nil {
			return c, c.Close, nil
		}
		if !errors.Is(err, client.ErrStopped) {
			return nil, nil, err
		}
		srv, err := server.Start(context.Background(), home, opts...)
		if err != nil {
			return nil, nil, err
		}
		c, err = client.Dial(ctx, home)
		if err != nil {
			_ = srv.Close()
			return nil, nil, err
		}
		return c, func() { c.Close(); _ = srv.Close() }, nil
	})
}

func TestThreadContextReachesProviderAndKeepsLiteralPrompt(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "workspace")
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"done"}}))
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	ctx := t.Context()
	p, _, err := srv.App.EnsureProject(ctx, repo)
	check.NoError(t, err, "register project")
	for _, name := range []string{"sample", "disabled"} {
		dir := filepath.Join(repo, ".agents", "skills", name)
		check.NoError(t, os.MkdirAll(dir, 0700), "skill directory")
		check.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: private metadata\n---\nUse these instructions."), 0600), "skill")
	}
	_, err = srv.App.UpdateConfig(func(c *config.Config) error { c.DisabledSkills = []string{"disabled", "sample"}; return nil })
	check.NoError(t, err, "disable skills")
	_, err = srv.App.Engine().Projects.MutateProject(ctx, p.ID, func(p *domain.Project) error { p.DisabledSkillsOverride = map[string]bool{"sample": false}; return nil })
	check.NoError(t, err, "project override")
	check.NoError(t, os.WriteFile(filepath.Join(repo, "app.txt"), []byte("replacement\n"), 0600), "make diff")
	literal := "Explain @me #1 $HOME :sample"
	start := mustRunCLI(t, home, nil, "thread", "start", "--provider", "mock", "--project", repo, "--title", "Reference test", "--json", literal, "--ref-file", "app.txt", "--ref-project", string(p.ID), "--skill", "sample", "--expand-skill", "sample", "--quote", "first\nsecond", "--quote", "last", "--diff-comment", `{"source":"uncommitted","file":"app.txt","side":"old","start":1,"comment":"keep this"}`)
	var created struct{ Thread domain.AppThread }
	check.NoError(t, json.Unmarshal([]byte(start), &created), "read thread")
	id := string(created.Thread.ID)
	calls := adapter.StartCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d turns", len(calls))
	}
	text := calls[0].Message.Text
	for _, want := range []string{literal, filepath.Join(repo, "app.txt"), p.WorkspaceRoot, "SKILL.md", "Use these instructions.", "> first\n> second", "> last", "version 0", "keep this"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	if strings.Contains(text, "private metadata") {
		t.Fatal("frontmatter reached provider")
	}
	if _, _, err := runCLI(t, home, nil, "thread", "send", id, "--skill", "disabled"); err == nil {
		t.Fatal("disabled skill dispatched")
	}
	model := adapter.Probe(ctx).Models[1].ID
	mustRunCLI(t, home, nil, "thread", "send", id, "--ref-thread", id, "--ref-model", "mock/"+model)
	sent := adapter.StartCalls()
	if len(sent) != 2 || !strings.Contains(sent[1].Message.Text, created.Thread.ID.Link()) || !strings.Contains(sent[1].Message.Text, "mock/"+model) || sent[1].ModelSelection.Model != calls[0].ModelSelection.Model {
		t.Fatalf("incorrect reference dispatch %+v", sent)
	}

	subDir := filepath.Join(repo, "sub")
	check.NoError(t, os.MkdirAll(subDir, 0o755), "create subdir")
	check.NoError(t, os.WriteFile(filepath.Join(subDir, "item.go"), []byte("package sub\n"), 0o600), "create subdir file")
	check.NoError(t, os.WriteFile(filepath.Join(repo, "app.txt"), []byte("alpha\nbeta\ngamma\n"), 0o600), "write multiline app.txt")

	mustRunCLI(t, home, nil, "thread", "send", id, "--ref-file", "sub/", "--ref-file", "app.txt#L1-L2")
	sent = adapter.StartCalls()
	if len(sent) != 3 {
		t.Fatalf("got %d turns, want 3", len(sent))
	}
	refText := sent[2].Message.Text
	for _, want := range []string{
		"Directory " + subDir,
		"item.go",
		"File " + filepath.Join(repo, "app.txt") + " (lines 1-2)\n1: alpha\n2: beta",
	} {
		if !strings.Contains(refText, want) {
			t.Fatalf("missing %q in %q", want, refText)
		}
	}
	if strings.Contains(refText, "3: gamma") {
		t.Fatalf("line outside requested range reached provider in %q", refText)
	}

	if _, _, err := runCLI(t, home, nil, "thread", "send", id, "--ref-file", ""); err == nil {
		t.Fatal("empty file reference dispatched a workspace listing")
	}
	if _, _, err := runCLI(t, home, nil, "thread", "send", id, "--ref-file", "app.txt#L5-L2"); err == nil {
		t.Fatal("inverted line range dispatched")
	}
	if _, _, err := runCLI(t, home, nil, "thread", "send", id, "--ref-file", "sub/#L1-L2"); err == nil {
		t.Fatal("directory with line range dispatched")
	}
}

func TestScheduleCLIAndSharedStoreSurviveRestart(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "work")
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"done"}}))
	adapters := []provider.ProviderAdapter{adapter}
	ctx := t.Context()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter))
	check.NoError(t, err, "start server")
	created, err := srv.App.CreateThread(ctx, app.CreateThreadInput{Scratch: true, ModelSelection: domain.ModelSelection{InstanceID: "mock"}, Title: "automation"})
	check.NoError(t, err, "start thread")
	id := string(created.Thread.ID)
	var task domain.ScheduledTask
	run := func(args ...string) string { return mustRunCLI(t, home, adapters, append(args, "--json")...) }
	check.NoError(t, json.Unmarshal([]byte(run("schedule", "create", "--thread", id, "--prompt", "review docs", "--at", "10:00", "--timezone", "UTC", "--weekdays", "1,4", "--fresh-session")), &task), "schedule")
	if task.BoundThreadID == nil || *task.BoundThreadID != created.Thread.ID || !task.FreshSession || !slices.Equal(task.Schedule.Weekdays, []int{1, 4}) || task.NextRunAt == nil {
		t.Fatalf("scheduled task %+v", task)
	}
	key := string(task.ID)
	run("schedule", "disable", key)
	run("schedule", "edit", key, "--prompt", "review again", "--schedule", "2h")
	run("workflow", "store", "set", "jobs/id", `{"id":9007199254740993,"values":[false,null]}`)
	run("workflow", "store", "set", "other", "null")
	run("project", "add", repo)
	check.NoError(t, srv.Close(), "restart server")
	restarted := serveTest(t, home, app.WithExtraAdapters(adapter))
	var loaded domain.ScheduledTask
	check.NoError(t, json.Unmarshal([]byte(run("schedule", "show", key)), &loaded), "reload schedule")
	if loaded.Enabled || loaded.NextRunAt != nil || loaded.Schedule.EveryMs != (2*time.Hour).Milliseconds() || loaded.Prompt != "review again" || loaded.RuntimeMode != created.Thread.RuntimeMode {
		t.Fatalf("after restart %+v", loaded)
	}
	run("schedule", "enable", key)
	run("schedule", "run", key)
	check.NoError(t, restarted.App.WaitThread(ctx, created.Thread.ID), "wait for accepted scheduled work")
	if calls := adapter.StartCalls(); len(calls) != 1 || calls[0].ThreadID != created.Thread.ID || calls[0].Message.Text != loaded.Prompt {
		t.Fatalf("unexpected dispatch %+v", calls)
	}
	run("schedule", "delete", key)
	if _, _, err := runCLI(t, home, nil, "schedule", "show", key); err == nil {
		t.Fatal("deleted schedule still visible")
	}
	var entries []workflow.Entry
	check.NoError(t, json.Unmarshal([]byte(run("workflow", "store", "list", "--prefix", "jobs/")), &entries), "list values")
	if len(entries) != 1 || !strings.Contains(string(entries[0].Value), "9007199254740993") {
		t.Fatalf("lost JSON precision or prefix filter: %+v", entries)
	}
	run("workflow", "store", "delete", "jobs/id")
	if _, _, err := runCLI(t, home, nil, "workflow", "store", "get", "jobs/id"); err == nil {
		t.Fatal("deleted entry was still visible")
	}
}

func TestPullRequestRoutingPaginationAndReviewedHead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	home, repo, bin := t.TempDir(), newCLIRepo(t, "pr"), t.TempDir()
	url := "https://github.com/example/repo/pull/7"
	execGit(t, repo, "remote", "add", "origin", "https://github.com/example/repo.git")
	review := filepath.Join(bin, "review")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVIEW_FILE", review)
	check.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
case "$1 $2" in
"issue list") echo '[{"number":17,"title":"local issue","url":"https://github.com/example/repo/issues/17"}]' ;;
"pr list") echo '[{"number":7},{"number":8}]' ;;
"pr view") echo '{"number":7,"url":"https://github.com/example/repo/pull/7","headRefOid":"checked"}' ;;
"api --method") cat > "$REVIEW_FILE" ;;
*) echo "unexpected command $*" >&2; exit 1 ;;
esac
`), 0700), "install fake host CLI")
	serveTest(t, home)
	mustRunCLI(t, home, nil, "project", "add", repo)
	run := func(args ...string) string {
		return mustRunCLI(t, home, nil, append([]string{"pr", "--project", repo, "--json"}, args...)...)
	}
	issues := mustRunCLI(t, home, nil, "issue", "search", "--project", repo, "--json")
	var items forge.IssueResult
	check.NoError(t, json.Unmarshal([]byte(issues), &items), "read issues")
	if len(items.Items) != 1 || items.Items[0].Title != "local issue" {
		t.Fatalf("wrong issue route %s", issues)
	}
	if _, _, err := runCLI(t, home, nil, "issue", "comment", "17", "--project", repo, "--body", "private", "--internal"); err == nil || !strings.Contains(err.Error(), forge.ErrUnsupported.Error()) {
		t.Fatalf("unsupported internal comment was not reported: %v", err)
	}
	var page forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(run("search", "--limit", "1")), &page), "decode PR page")
	if len(page.Items) != 1 || page.Items[0].Number != 7 || page.Next == nil {
		t.Fatalf("page one %+v", page)
	}
	var more forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(run("search", "--limit", "1", "--cursor", fmt.Sprint(*page.Next))), &more), "next page")
	if len(more.Items) != 1 || more.Items[0].Number != 8 || more.Next != nil {
		t.Fatalf("page two %+v", more)
	}
	if _, _, err := runCLI(t, home, nil, "pr", "update", url, "--project", repo, "--state", "close"); err == nil || !strings.Contains(err.Error(), "open or closed") {
		t.Fatalf("invalid update state: %v", err)
	}

	for _, head := range []string{"", "stale"} {
		if _, _, err := runCLI(t, home, nil, "pr", "review", url, "--project", repo, "--verdict", "approve", "--head-sha", head); err == nil {
			t.Fatal("an unreviewed head was accepted")
		}
		if _, err := os.Stat(review); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unexpected remote write")
		}
	}
	run("review", url, "--head-sha", "checked", "--comment", `{"path":"app.txt","line":1,"body":"consider renaming"}`)
	raw, err := os.ReadFile(review)
	check.NoError(t, err, "read published payload")
	if !strings.Contains(string(raw), "checked") || !strings.Contains(string(raw), "consider renaming") {
		t.Fatalf("incomplete review %s", raw)
	}
}

func TestJSONWaitReturnsThePendingRequestWithoutStoppingWork(t *testing.T) {
	home := t.TempDir()
	repo := newCLIRepo(t, "input")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	adapter := mock.New(mock.WithScripts(mock.TurnScript{Question: &mock.QuestionScript{Questions: []domain.UserInputQuestion{{ID: "format", Question: "Which format?"}}}}))
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter))
	check.NoError(t, err, "server")
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	err = executeCLI(ctx, home, nil, &stdout, &stderr, "thread", "start", "review", "--project", repo, "--provider", string(adapter.InstanceID()), "--wait", "--json")
	if _, ok := errors.AsType[*cli.InputRequiredError](err); !ok {
		t.Fatalf("wait = %v, stderr %s", err, stderr.String())
	}
	var out struct {
		Status   string
		ThreadID domain.ThreadID
		Request  domain.RuntimeRequest
	}
	check.NoError(t, json.Unmarshal(stdout.Bytes(), &out), "pending JSON")
	if out.Status != "needs_input" || out.ThreadID == "" || out.Request.ThreadID != out.ThreadID || len(out.Request.Questions) != 1 || out.Request.Questions[0].ID != "format" {
		t.Fatalf("pending response = %s", stdout.String())
	}
	if _, _, err := runCLI(t, home, nil, "thread", "send", string(out.ThreadID), "--fresh", "new message", "--wait=false"); err == nil || !strings.Contains(err.Error(), "thread answer") {
		t.Fatalf("fresh send should point to the pending question, got %v", err)
	}
	mustRunCLI(t, home, nil, "thread", "answer", string(out.Request.ThreadID), string(out.Request.ID), "--answer", "format=JSON")
}

type rpcCountingProxy struct {
	home              string
	listThreads       atomic.Int64
	listThreadsInWait atomic.Int64
	getThread         atomic.Int64
	getThreadInWait   atomic.Int64
	events            atomic.Int64
}

func startRPCCountingProxy(
	t *testing.T,
	serverHome string,
	eventsHandler func(http.ResponseWriter, *http.Request),
) *rpcCountingProxy {
	t.Helper()
	raw, err := os.ReadFile(rpc.RunPath(serverHome, "server.json"))
	check.NoError(t, err, "read server.json")
	var ep rpc.Endpoint
	check.NoError(t, json.Unmarshal(raw, &ep), "unmarshal server.json")

	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ep.Port))
	check.NoError(t, err, "parse upstream url")
	reverse := httputil.NewSingleHostReverseProxy(target)
	reverse.FlushInterval = -1
	reverse.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() != nil {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}

	listPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.ListThreads)
	getPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.GetThread)
	eventsPath := fmt.Sprintf("/v%d/events", rpc.Version)

	p := &rpcCountingProxy{home: t.TempDir()}
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case listPath:
			p.listThreads.Add(1)
			if p.events.Load() > 0 {
				p.listThreadsInWait.Add(1)
			}
		case getPath:
			p.getThread.Add(1)
			if p.events.Load() > 0 {
				p.getThreadInWait.Add(1)
			}
		case eventsPath:
			p.events.Add(1)
			if eventsHandler != nil {
				eventsHandler(w, r)
				return
			}
		}
		reverse.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)

	proxyURL, err := url.Parse(httpSrv.URL)
	check.NoError(t, err, "parse proxy url")
	proxyPort, err := strconv.Atoi(proxyURL.Port())
	check.NoError(t, err, "parse proxy port")

	proxyEp := ep
	proxyEp.Port = proxyPort
	proxyPath := rpc.RunPath(p.home, "server.json")
	check.NoError(t, os.MkdirAll(filepath.Dir(proxyPath), 0o700), "mkdir proxy run dir")
	encoded, err := json.Marshal(proxyEp)
	check.NoError(t, err, "marshal proxy server.json")
	check.NoError(t, os.WriteFile(proxyPath, encoded, 0o600), "write proxy server.json")
	return p
}

func TestCLIEventDrivenWatcher(t *testing.T) {
	t.Run("zero steady-state polling RPCs during active wait with progress", func(t *testing.T) {
		t.Parallel()
		serverHome := t.TempDir()
		repoDir := newCLIRepo(t, "steady-progress")

		req1 := domain.NewRuntimeRequestID()
		mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: req1,
					Kind:      domain.RequestKindCommand,
					Prompt:    "Approve long wait?",
				},
				TextDeltas: []string{"done"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		srv := serveTest(t, serverHome, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		owner := srv.App
		project, _, err := owner.EnsureProject(ctx, repoDir)
		check.NoError(t, err, "EnsureProject")

		for i := range 2 {
			_, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
				ProjectID:      project.ID,
				Title:          fmt.Sprintf("Background thread %d", i),
				ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			})
			check.NoError(t, err, "CreateThread background")
		}

		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Watched thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		check.NoError(t, err, "CreateThread watched")
		threadID := created.Thread.ID
		_, err = owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		check.NoError(t, err, "wait for approval")

		proxy := startRPCCountingProxy(t, serverHome, nil)

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var out, errOut lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- executeCLI(watchCtx, proxy.home, nil, &out, &errOut,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait")
		}()

		printedCommand(t, ctx, &errOut, done, string(req1)+" --decision accept")

		if got := proxy.events.Load(); got != 1 {
			t.Fatalf("expected 1 event stream open, got %d", got)
		}
		if got := proxy.listThreadsInWait.Load(); got > 1 {
			t.Fatalf("expected at most 1 initial ListThreads sync during wait, got %d", got)
		}
		initialList := proxy.listThreads.Load()
		initialGet := proxy.getThread.Load()

		time.Sleep(1500 * time.Millisecond)

		if delta := proxy.listThreads.Load() - initialList; delta != 0 {
			t.Fatalf("expected 0 steady-state ListThreads polls during 1.5s wait, got %d", delta)
		}
		if delta := proxy.getThread.Load() - initialGet; delta != 0 {
			t.Fatalf("expected 0 steady-state GetThread polls during 1.5s wait, got %d", delta)
		}
		if got := proxy.getThreadInWait.Load(); got != 1 {
			t.Fatalf("expected one thread read for approval and progress, got %d", got)
		}

		watchCancel()
		<-done
	})

	t.Run("zero steady-state polling RPCs during quiet wait and live event delivery", func(t *testing.T) {
		t.Parallel()
		serverHome := t.TempDir()
		repoDir := newCLIRepo(t, "steady-quiet")

		req1 := domain.NewRuntimeRequestID()
		req2 := domain.NewRuntimeRequestID()
		mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: req1,
					Kind:      domain.RequestKindCommand,
					Prompt:    "First approval?",
				},
				TextDeltas: []string{"done"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		srv := serveTest(t, serverHome, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		owner := srv.App
		project, _, err := owner.EnsureProject(ctx, repoDir)
		check.NoError(t, err, "EnsureProject")

		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Quiet watched thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		check.NoError(t, err, "CreateThread")
		threadID := created.Thread.ID
		waiting, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		check.NoError(t, err, "wait for first approval")

		proxy := startRPCCountingProxy(t, serverHome, nil)

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var out, errOut lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- executeCLI(watchCtx, proxy.home, nil, &out, &errOut,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait", "--quiet")
		}()

		printedCommand(t, ctx, &errOut, done, string(req1)+" --decision accept")

		initialList := proxy.listThreads.Load()
		initialGet := proxy.getThread.Load()
		time.Sleep(1500 * time.Millisecond)

		if delta := proxy.listThreads.Load() - initialList; delta != 0 {
			t.Fatalf("expected 0 steady-state ListThreads polls during quiet wait, got %d", delta)
		}
		if delta := proxy.getThread.Load() - initialGet; delta != 0 {
			t.Fatalf("expected 0 steady-state GetThread polls during quiet wait, got %d", delta)
		}

		check.NoError(t, owner.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventRuntimeRequestUpdate,
			ThreadID:  threadID,
			RunID:     waiting.RuntimeRequests[0].RunID,
			Timestamp: time.Now().UTC(),
			RuntimeRequest: &domain.RuntimeRequest{
				ID:        req2,
				ThreadID:  threadID,
				RunID:     waiting.RuntimeRequests[0].RunID,
				Kind:      domain.RequestKindCommand,
				Status:    domain.RuntimeRequestPending,
				Prompt:    "Second approval?",
				CreatedAt: time.Now().UTC(),
			},
		}), "IngestProviderEvent")

		printedCommand(t, ctx, &errOut, done, string(req2)+" --decision accept")
		if delta := proxy.listThreads.Load() - initialList; delta != 0 {
			t.Fatalf("expected live EventThreadUpdated to announce without ListThreads, got %d", delta)
		}
		if delta := proxy.getThread.Load() - initialGet; delta != 0 {
			t.Fatalf("expected live EventThreadUpdated to announce without GetThread, got %d", delta)
		}

		watchCancel()
		<-done
	})

	t.Run("resync reconciles once without re-announcing and metadata-only update fetches only when unannounced", func(t *testing.T) {
		t.Parallel()
		serverHome := t.TempDir()
		repoDir := newCLIRepo(t, "resync-meta")

		req1 := domain.NewRuntimeRequestID()
		req2 := domain.NewRuntimeRequestID()
		req3 := domain.NewRuntimeRequestID()
		mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: req1,
					Kind:      domain.RequestKindCommand,
					Prompt:    "Initial approval?",
				},
				TextDeltas: []string{"done"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		srv := serveTest(t, serverHome, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		owner := srv.App
		project, _, err := owner.EnsureProject(ctx, repoDir)
		check.NoError(t, err, "EnsureProject")

		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Resync thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		check.NoError(t, err, "CreateThread")
		threadID := created.Thread.ID
		waiting, err := owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		check.NoError(t, err, "wait for initial approval")

		streamCh := make(chan tui.Event, 8)
		proxy := startRPCCountingProxy(t, serverHome, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			flusher, _ := w.(http.Flusher)
			var seq uint64
			send := func(ev tui.Event) bool {
				seq++
				if enc.Encode(rpc.Frame{Sequence: seq, Event: ev}) != nil {
					return false
				}
				if flusher != nil {
					flusher.Flush()
				}
				return true
			}
			if !send(tui.Event{Type: tui.EventResync}) {
				return
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case ev := <-streamCh:
					if !send(ev) {
						return
					}
				}
			}
		})

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var out, errOut lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- executeCLI(watchCtx, proxy.home, nil, &out, &errOut,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait", "--quiet")
		}()

		printedCommand(t, ctx, &errOut, done, string(req1)+" --decision accept")

		withReq2 := orchestrator.CloneProjection(waiting)
		withReq2.RuntimeRequests = append([]domain.RuntimeRequest{{
			ID:        req2,
			ThreadID:  threadID,
			RunID:     waiting.RuntimeRequests[0].RunID,
			Kind:      domain.RequestKindCommand,
			Status:    domain.RuntimeRequestPending,
			Prompt:    "Missed approval?",
			CreatedAt: time.Now().UTC(),
		}}, withReq2.RuntimeRequests...)
		check.NoError(t, owner.Store().Projections().Upsert(ctx, withReq2, 999), "Upsert req2")

		streamCh <- tui.Event{Type: tui.EventResync}
		printedCommand(t, ctx, &errOut, done, string(req2)+" --decision accept")

		if count := strings.Count(errOut.String(), string(req1)+" --decision accept"); count != 1 {
			t.Fatalf("expected req1 announced exactly once after EventResync, got %d:\n%s", count, errOut.String())
		}

		withReq3 := orchestrator.CloneProjection(withReq2)
		withReq3.RuntimeRequests = append(withReq3.RuntimeRequests, domain.RuntimeRequest{
			ID:        req3,
			ThreadID:  threadID,
			RunID:     waiting.RuntimeRequests[0].RunID,
			Kind:      domain.RequestKindCommand,
			Status:    domain.RuntimeRequestPending,
			Prompt:    "Metadata-only approval?",
			CreatedAt: time.Now().UTC(),
		})
		check.NoError(t, owner.Store().Projections().Upsert(ctx, withReq3, 1000), "Upsert req3")

		shellWithReq3 := domain.BuildThreadShell(withReq3)
		shellWithReq3.PendingRuntimeRequest = &domain.PendingRuntimeRequestSummary{
			ID:        req3,
			Kind:      domain.RequestKindCommand,
			Prompt:    "Metadata-only approval?",
			CreatedAt: time.Now().UTC(),
		}
		getBeforeMeta := proxy.getThread.Load()
		streamCh <- tui.Event{Type: tui.EventThreadUpdated, ThreadID: threadID, Shell: &shellWithReq3}
		printedCommand(t, ctx, &errOut, done, string(req3)+" --decision accept")
		getAfterFirstMeta := proxy.getThread.Load()
		if getAfterFirstMeta-getBeforeMeta != 1 {
			t.Fatalf("expected metadata-only frame for unannounced request to call GetThread once, got %d", getAfterFirstMeta-getBeforeMeta)
		}

		streamCh <- tui.Event{Type: tui.EventThreadUpdated, ThreadID: threadID, Shell: &shellWithReq3}
		time.Sleep(150 * time.Millisecond)
		if delta := proxy.getThread.Load() - getAfterFirstMeta; delta != 0 {
			t.Fatalf("expected metadata-only frame for already-announced request to skip GetThread, got %d", delta)
		}
		if count := strings.Count(errOut.String(), string(req3)+" --decision accept"); count != 1 {
			t.Fatalf("expected req3 announced once, got %d", count)
		}

		watchCancel()
		<-done
	})

	t.Run("falls back to polling when event stream fails to open", func(t *testing.T) {
		t.Parallel()
		serverHome := t.TempDir()
		repoDir := newCLIRepo(t, "fallback-poll")

		req1 := domain.NewRuntimeRequestID()
		mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithScripts(
			mock.TurnScript{
				Approval: &mock.ApprovalScript{
					RequestID: req1,
					Kind:      domain.RequestKindCommand,
					Prompt:    "Fallback approval?",
				},
				TextDeltas: []string{"done"},
			},
			mock.TurnScript{TextDeltas: []string{"queued done"}},
		))

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		srv := serveTest(t, serverHome, app.WithExtraAdapters(mockAdapter), app.WithDisableCheckpoints(true))
		owner := srv.App
		project, _, err := owner.EnsureProject(ctx, repoDir)
		check.NoError(t, err, "EnsureProject")

		created, err := owner.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Fallback thread",
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			RuntimeMode:    domain.RuntimeModeApprovalRequired,
			InitialMessage: &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: "start"},
		})
		check.NoError(t, err, "CreateThread")
		threadID := created.Thread.ID
		_, err = owner.Engine().Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
			return len(p.RuntimeRequests) == 1 && p.RuntimeRequests[0].Status == domain.RuntimeRequestPending
		})
		check.NoError(t, err, "wait for approval")

		proxy := startRPCCountingProxy(t, serverHome, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "events unavailable", http.StatusServiceUnavailable)
		})

		watchCtx, watchCancel := context.WithCancel(ctx)
		defer watchCancel()
		var out, errOut lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- executeCLI(watchCtx, proxy.home, nil, &out, &errOut,
				"thread", "send", string(threadID), "queued follow-up", "--queue", "--wait", "--quiet")
		}()

		printedCommand(t, ctx, &errOut, done, string(req1)+" --decision accept")
		if proxy.listThreads.Load() == 0 {
			t.Fatal("expected fallback polling to call ListThreads when /v4/events fails")
		}

		watchCancel()
		<-done
	})
}

func startFakeRPCServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	home := t.TempDir()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	parsed, err := url.Parse(srv.URL)
	check.NoError(t, err, "parse fake rpc url")
	port, err := strconv.Atoi(parsed.Port())
	check.NoError(t, err, "parse fake rpc port")

	ep := rpc.Endpoint{
		Host:    "127.0.0.1",
		Scheme:  "http",
		Port:    port,
		Token:   "test-token",
		Version: rpc.Version,
	}
	epPath := rpc.RunPath(home, "server.json")
	check.NoError(t, os.MkdirAll(filepath.Dir(epPath), 0o700), "mkdir fake rpc run dir")
	encoded, err := json.Marshal(ep)
	check.NoError(t, err, "marshal fake rpc server.json")
	check.NoError(t, os.WriteFile(epPath, encoded, 0o600), "write fake rpc server.json")
	return home
}

func writeRPCValue[T any](w http.ResponseWriter, value T) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rpc.Response[T]{Value: value})
}

func recordMaxAtomic(maxVal *atomic.Int64, current int64) {
	for {
		prev := maxVal.Load()
		if current <= prev || maxVal.CompareAndSwap(prev, current) {
			return
		}
	}
}

func TestWorkflowWatchAndPendingRequestsGetThreadOptimization(t *testing.T) {
	t.Parallel()

	t.Run("watchWorkflowExec skips terminal steps, deduplicates active threads, and fetches concurrently within cap", func(t *testing.T) {
		t.Parallel()

		runID := domain.WorkflowRunID("wfr_opt_steps")
		termCompleted := domain.ThreadID("thr-term-completed")
		termFailed := domain.ThreadID("thr-term-failed")
		termSkipped := domain.ThreadID("thr-term-skipped")
		termCancelled := domain.ThreadID("thr-term-cancelled")
		sharedActive := domain.ThreadID("thr-shared-active")
		dupActive := domain.ThreadID("thr-dup-active")

		steps := []domain.WorkflowStep{
			{ID: "s-term-completed", WorkflowRunID: runID, Name: "completed", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepCompleted, ThreadID: &termCompleted},
			{ID: "s-term-failed", WorkflowRunID: runID, Name: "failed", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepFailed, ThreadID: &termFailed},
			{ID: "s-term-skipped", WorkflowRunID: runID, Name: "skipped", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepSkipped, ThreadID: &termSkipped},
			{ID: "s-term-cancelled", WorkflowRunID: runID, Name: "cancelled", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepCancelled, ThreadID: &termCancelled},
			{ID: "s-shared-term", WorkflowRunID: runID, Name: "shared-term", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepCompleted, ThreadID: &sharedActive},
			{ID: "s-shared-active", WorkflowRunID: runID, Name: "shared-active", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepRunning, ThreadID: &sharedActive},
			{ID: "s-dup-1", WorkflowRunID: runID, Name: "dup-1", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepRunning, ThreadID: &dupActive},
			{ID: "s-dup-2", WorkflowRunID: runID, Name: "dup-2", Kind: domain.WorkflowStepAgent, Status: domain.WorkflowStepWaiting, ThreadID: &dupActive},
		}
		activeIDs := []domain.ThreadID{sharedActive, dupActive}
		for i := range 10 {
			id := domain.ThreadID(fmt.Sprintf("thr-active-%d", i))
			activeIDs = append(activeIDs, id)
			steps = append(steps, domain.WorkflowStep{
				ID:            domain.WorkflowStepID(fmt.Sprintf("s-active-%d", i)),
				WorkflowRunID: runID,
				Name:          fmt.Sprintf("active-%d", i),
				Kind:          domain.WorkflowStepAgent,
				Status:        domain.WorkflowStepRunning,
				ThreadID:      &id,
			})
		}

		detail := workflow.RunDetail{
			Run:   domain.WorkflowRun{ID: runID, WorkflowName: "multi-step", Status: domain.WorkflowRunRunning},
			Steps: steps,
		}

		var mu sync.Mutex
		getCounts := map[domain.ThreadID]int{}
		var inFlight, maxInFlight atomic.Int64

		statusPath := fmt.Sprintf("/v%d/status", rpc.Version)
		eventsPath := fmt.Sprintf("/v%d/events", rpc.Version)
		workflowRunPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.WorkflowRun)
		resumePath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.ResumeWorkflow)
		getThreadPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.GetThread)
		listThreadsPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.ListThreads)

		fakeHome := startFakeRPCServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case statusPath:
				writeRPCValue(w, rpc.Empty{})
			case eventsPath:
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-r.Context().Done()
			case workflowRunPath:
				writeRPCValue(w, rpc.Pair[workflow.RunDetail, bool]{First: detail, Second: true})
			case listThreadsPath:
				writeRPCValue(w, []domain.ThreadShell{})
			case getThreadPath:
				var id domain.ThreadID
				_ = json.NewDecoder(r.Body).Decode(&id)
				cur := inFlight.Add(1)
				recordMaxAtomic(&maxInFlight, cur)
				time.Sleep(40 * time.Millisecond)
				inFlight.Add(-1)

				mu.Lock()
				getCounts[id]++
				mu.Unlock()

				proj := domain.ThreadProjection{
					Thread: domain.AppThread{ID: id},
					TurnItems: []domain.TurnItem{{
						ID:      domain.TurnItemID("item-" + string(id)),
						Type:    domain.TurnItemCommandExecution,
						Status:  domain.TurnItemStatusCompleted,
						Command: "echo hi",
					}},
				}
				writeRPCValue(w, rpc.Pair[domain.ThreadProjection, bool]{First: proj, Second: true})
			case resumePath:
				writeRPCValue(w, domain.WorkflowRun{ID: runID, WorkflowName: "multi-step", Status: domain.WorkflowRunCompleted})
			default:
				http.NotFound(w, r)
			}
		})

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		var out, errOut bytes.Buffer
		check.NoError(t, executeCLI(ctx, fakeHome, nil, &out, &errOut, "workflow", "resume", string(runID)), "workflow resume")

		mu.Lock()
		defer mu.Unlock()
		for _, skipped := range []domain.ThreadID{termCompleted, termFailed, termSkipped, termCancelled} {
			if got := getCounts[skipped]; got != 0 {
				t.Fatalf("expected 0 GetThread calls for terminal thread %s, got %d", skipped, got)
			}
		}
		for _, active := range activeIDs {
			if got := getCounts[active]; got != 1 {
				t.Fatalf("expected 1 GetThread call for active thread %s, got %d", active, got)
			}
		}
		if len(getCounts) != len(activeIDs) {
			t.Fatalf("expected %d unique GetThread calls, got %d (%v)", len(activeIDs), len(getCounts), getCounts)
		}
		if got := maxInFlight.Load(); got < 2 || got > 8 {
			t.Fatalf("expected bounded concurrent GetThread fan-out in [2, 8], got maxInFlight=%d", got)
		}
	})

	t.Run("pendingRequests skips announced requests on fallback polling and resync and preserves order under concurrency", func(t *testing.T) {
		t.Parallel()

		runID := domain.WorkflowRunID("wfr_opt_pending")
		detail := workflow.RunDetail{
			Run: domain.WorkflowRun{ID: runID, WorkflowName: "pending-watch", Status: domain.WorkflowRunRunning},
		}

		makeShellAndProj := func(idx int) (domain.ThreadShell, domain.ThreadProjection) {
			tid := domain.ThreadID(fmt.Sprintf("thr-pending-%02d", idx))
			rid := domain.RuntimeRequestID(fmt.Sprintf("req-pending-%02d", idx))
			now := time.Now().UTC()
			req := domain.RuntimeRequest{
				ID:        rid,
				ThreadID:  tid,
				Kind:      domain.RequestKindCommand,
				Status:    domain.RuntimeRequestPending,
				Prompt:    fmt.Sprintf("Approve %02d?", idx),
				CreatedAt: now,
			}
			proj := domain.ThreadProjection{
				Thread:          domain.AppThread{ID: tid},
				RuntimeRequests: []domain.RuntimeRequest{req},
			}
			shell := domain.BuildThreadShell(proj)
			return shell, proj
		}

		var stateMu sync.Mutex
		var shells []domain.ThreadShell
		projections := map[domain.ThreadID]domain.ThreadProjection{}
		delays := map[domain.ThreadID]time.Duration{}
		for i := range 10 {
			sh, pr := makeShellAndProj(i)
			shells = append(shells, sh)
			projections[sh.ID] = pr
			delays[sh.ID] = time.Duration(10-i) * 6 * time.Millisecond
		}

		var listCalls, getCalls, inFlight, maxInFlight atomic.Int64
		releaseResume := make(chan struct{})

		statusPath := fmt.Sprintf("/v%d/status", rpc.Version)
		eventsPath := fmt.Sprintf("/v%d/events", rpc.Version)
		workflowRunPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.WorkflowRun)
		resumePath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.ResumeWorkflow)
		getThreadPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.GetThread)
		listThreadsPath := fmt.Sprintf("/v%d/%s", rpc.Version, rpc.ListThreads)

		runWatcherCase := func(t *testing.T, useEventResync bool) {
			t.Helper()
			listCalls.Store(0)
			getCalls.Store(0)
			inFlight.Store(0)
			maxInFlight.Store(0)
			releaseResume = make(chan struct{})

			stateMu.Lock()
			shells = shells[:10]
			stateMu.Unlock()

			resyncCh := make(chan struct{}, 8)
			fakeHome := startFakeRPCServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case statusPath:
					writeRPCValue(w, rpc.Empty{})
				case eventsPath:
					if !useEventResync {
						http.Error(w, "events unavailable", http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.WriteHeader(http.StatusOK)
					enc := json.NewEncoder(w)
					flusher, _ := w.(http.Flusher)
					var seq uint64
					sendResync := func() bool {
						seq++
						if enc.Encode(rpc.Frame{Sequence: seq, Event: tui.Event{Type: tui.EventResync}}) != nil {
							return false
						}
						if flusher != nil {
							flusher.Flush()
						}
						return true
					}
					if !sendResync() {
						return
					}
					for {
						select {
						case <-r.Context().Done():
							return
						case <-resyncCh:
							if !sendResync() {
								return
							}
						}
					}
				case workflowRunPath:
					writeRPCValue(w, rpc.Pair[workflow.RunDetail, bool]{First: detail, Second: true})
				case listThreadsPath:
					listCalls.Add(1)
					stateMu.Lock()
					outShells := slices.Clone(shells)
					stateMu.Unlock()
					writeRPCValue(w, outShells)
				case getThreadPath:
					var id domain.ThreadID
					_ = json.NewDecoder(r.Body).Decode(&id)
					getCalls.Add(1)
					cur := inFlight.Add(1)
					recordMaxAtomic(&maxInFlight, cur)

					stateMu.Lock()
					proj, ok := projections[id]
					delay := delays[id]
					stateMu.Unlock()

					if delay > 0 {
						time.Sleep(delay)
					}
					inFlight.Add(-1)
					writeRPCValue(w, rpc.Pair[domain.ThreadProjection, bool]{First: proj, Second: ok})
				case resumePath:
					select {
					case <-r.Context().Done():
						return
					case <-releaseResume:
						writeRPCValue(w, domain.WorkflowRun{ID: runID, WorkflowName: "pending-watch", Status: domain.WorkflowRunCompleted})
					}
				default:
					http.NotFound(w, r)
				}
			})

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var out, errOut lockedBuffer
			done := make(chan error, 1)
			go func() {
				done <- executeCLI(ctx, fakeHome, nil, &out, &errOut, "workflow", "resume", string(runID))
			}()

			printedCommand(t, ctx, &errOut, done, "req-pending-09 --decision accept")

			if got := getCalls.Load(); got != 10 {
				t.Fatalf("expected 10 initial GetThread calls, got %d", got)
			}
			if got := maxInFlight.Load(); got < 2 || got > 8 {
				t.Fatalf("expected bounded concurrent GetThread fan-out in [2, 8], got maxInFlight=%d", got)
			}

			stderrText := errOut.String()
			lastPos := -1
			for i := range 10 {
				needle := fmt.Sprintf("req-pending-%02d --decision accept", i)
				pos := strings.Index(stderrText, needle)
				if pos < 0 {
					t.Fatalf("missing request %s in stderr:\n%s", needle, stderrText)
				}
				if pos <= lastPos {
					t.Fatalf("expected deterministic request ordering; %s appeared at %d after %d:\n%s", needle, pos, lastPos, stderrText)
				}
				lastPos = pos
			}

			if useEventResync {
				resyncCh <- struct{}{}
				resyncCh <- struct{}{}
			}
			deadline := time.Now().Add(5 * time.Second)
			for listCalls.Load() < 3 && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
			}
			if listCalls.Load() < 3 {
				t.Fatalf("expected at least 3 ListThreads reconciliations, got %d", listCalls.Load())
			}
			if got := getCalls.Load(); got != 10 {
				t.Fatalf("expected 0 additional GetThread calls for already-announced requests, got %d total", got)
			}

			newShell, newProj := makeShellAndProj(10)
			stateMu.Lock()
			shells = append(shells, newShell)
			projections[newShell.ID] = newProj
			delays[newShell.ID] = 0
			stateMu.Unlock()
			if useEventResync {
				resyncCh <- struct{}{}
			}

			printedCommand(t, ctx, &errOut, done, "req-pending-10 --decision accept")
			if got := getCalls.Load(); got != 11 {
				t.Fatalf("expected exactly 1 additional GetThread call for newly added unannounced request, got %d total", got)
			}

			close(releaseResume)
			check.NoError(t, <-done, "workflow resume completion")
		}

		t.Run("fallback polling", func(t *testing.T) {
			runWatcherCase(t, false)
		})
		t.Run("event resync", func(t *testing.T) {
			runWatcherCase(t, true)
		})
	})
}

func TestWorkflowWaitJSONNeedsInputAndStderrProgress(t *testing.T) {
	t.Parallel()

	t.Run("workflow run, resume, signal, withdraw, and answer --resume return needs_input in JSON mode while keeping work alive", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		repo := newCLIRepo(t, "wf-json-input")
		wfDir := filepath.Join(repo, ".xocode", "workflows")
		check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")

		writeWF := func(name, body string) {
			t.Helper()
			check.NoError(t, os.WriteFile(filepath.Join(wfDir, name+".yaml"), []byte(body), 0o644), "write workflow "+name)
		}
		writeWF("direct-agent", `name: direct-agent
version: 1
steps:
  - id: work
    type: agent
    provider: mock
    prompt: "Run command"
`)
		writeWF("ask-then-agent", `name: ask-then-agent
version: 1
steps:
  - id: gate
    type: ask
    prompt: "Continue?"
    choices:
      - value: go
        label: Go
    on_choice:
      go: continue
  - id: work
    type: agent
    provider: mock
    prompt: "Run after gate"
`)
		writeWF("wait-then-agent", `name: wait-then-agent
version: 1
steps:
  - id: hold
    type: wait
    channel: ready
  - id: work
    type: agent
    provider: mock
    prompt: "Run after signal"
`)

		approvalScript := func() mock.TurnScript {
			return mock.TurnScript{
				Approval: &mock.ApprovalScript{
					Kind:   domain.RequestKindCommand,
					Prompt: "Approve workflow command?",
				},
				TextDeltas: []string{"workflow step done"},
			}
		}

		adapter := mock.New(mock.WithInstanceID("mock"))
		srv := serveTest(t, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		waitWorkflowTerminal := func(runID domain.WorkflowRunID) domain.WorkflowRun {
			t.Helper()
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				detail, ok, err := srv.App.WorkflowRun(ctx, runID)
				if err == nil && ok && domain.IsWorkflowRunTerminal(detail.Run.Status) {
					return detail.Run
				}
				time.Sleep(25 * time.Millisecond)
			}
			t.Fatalf("workflow %s did not reach terminal status", runID)
			return domain.WorkflowRun{}
		}

		expectNeedsInput := func(args ...string) (domain.WorkflowRunID, domain.RuntimeRequest) {
			t.Helper()
			var stdout, stderr bytes.Buffer
			err := executeCLI(ctx, home, nil, &stdout, &stderr, args...)
			if _, ok := errors.AsType[*cli.InputRequiredError](err); !ok {
				t.Fatalf("%v = %v, stdout=%s stderr=%s", args, err, stdout.String(), stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("%v wrote unexpected stderr in --json mode: %q", args, stderr.String())
			}
			var resp struct {
				Status  string                `json:"status"`
				RunID   domain.WorkflowRunID  `json:"runId"`
				Request domain.RuntimeRequest `json:"request"`
			}
			check.NoError(t, json.Unmarshal(stdout.Bytes(), &resp), "decode needs_input JSON")
			if resp.Status != "needs_input" || resp.Request.ID == "" || resp.Request.ThreadID == "" {
				t.Fatalf("unexpected needs_input payload for %v: %s", args, stdout.String())
			}
			return resp.RunID, resp.Request
		}

		adapter.EnqueueScript(approvalScript())
		_, req := expectNeedsInput("workflow", "run", "direct-agent", "--project", repo, "--json")
		mustRunCLI(t, home, nil, "thread", "approve", string(req.ThreadID), string(req.ID), "--decision", "accept")
		runs, err := srv.App.ListWorkflowRuns(ctx, "", "")
		check.NoError(t, err, "ListWorkflowRuns")
		if len(runs) != 1 {
			t.Fatalf("expected 1 workflow run, got %d", len(runs))
		}
		if final := waitWorkflowTerminal(runs[0].ID); final.Status != domain.WorkflowRunCompleted {
			t.Fatalf("direct-agent status = %s, want completed", final.Status)
		}

		var paused struct {
			Run  domain.WorkflowRun   `json:"run"`
			Asks []domain.WorkflowAsk `json:"asks"`
		}
		check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "workflow", "run", "ask-then-agent", "--project", repo, "--json")), &paused), "decode paused run")
		mustRunCLI(t, home, nil, "workflow", "answer", string(paused.Run.ID), string(paused.Asks[0].ID), "--choice", "go", "--json")
		adapter.EnqueueScript(approvalScript())
		runID, req := expectNeedsInput("workflow", "resume", string(paused.Run.ID), "--json")
		if runID != paused.Run.ID {
			t.Fatalf("resume runId = %s, want %s", runID, paused.Run.ID)
		}
		mustRunCLI(t, home, nil, "thread", "approve", string(req.ThreadID), string(req.ID), "--decision", "accept")
		if final := waitWorkflowTerminal(paused.Run.ID); final.Status != domain.WorkflowRunCompleted {
			t.Fatalf("resumed run status = %s, want completed", final.Status)
		}

		check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "workflow", "run", "ask-then-agent", "--project", repo, "--json")), &paused), "decode paused run for answer --resume")
		adapter.EnqueueScript(approvalScript())
		runID, req = expectNeedsInput("workflow", "answer", string(paused.Run.ID), string(paused.Asks[0].ID), "--choice", "go", "--resume", "--json")
		if runID != paused.Run.ID {
			t.Fatalf("answer --resume runId = %s, want %s", runID, paused.Run.ID)
		}
		mustRunCLI(t, home, nil, "thread", "approve", string(req.ThreadID), string(req.ID), "--decision", "accept")
		if final := waitWorkflowTerminal(paused.Run.ID); final.Status != domain.WorkflowRunCompleted {
			t.Fatalf("answer --resume run status = %s, want completed", final.Status)
		}

		check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "workflow", "run", "ask-then-agent", "--project", repo, "--json")), &paused), "decode paused run for withdraw")
		adapter.EnqueueScript(approvalScript())
		runID, req = expectNeedsInput("workflow", "withdraw", string(paused.Run.ID), "gate", "--reason", "skip", "--json")
		if runID != paused.Run.ID {
			t.Fatalf("withdraw runId = %s, want %s", runID, paused.Run.ID)
		}
		mustRunCLI(t, home, nil, "thread", "approve", string(req.ThreadID), string(req.ID), "--decision", "accept")
		if final := waitWorkflowTerminal(paused.Run.ID); final.Status != domain.WorkflowRunCompleted {
			t.Fatalf("withdraw run status = %s, want completed", final.Status)
		}

		var waiting struct {
			Run domain.WorkflowRun `json:"run"`
		}
		check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "workflow", "run", "wait-then-agent", "--project", repo, "--json")), &waiting), "decode waiting run")
		adapter.EnqueueScript(approvalScript())
		runID, req = expectNeedsInput("workflow", "signal", "--run", string(waiting.Run.ID), "--wait", "hold", "--value", `"ok"`, "--json")
		if runID != waiting.Run.ID {
			t.Fatalf("signal runId = %s, want %s", runID, waiting.Run.ID)
		}
		mustRunCLI(t, home, nil, "thread", "approve", string(req.ThreadID), string(req.ID), "--decision", "accept")
		if final := waitWorkflowTerminal(waiting.Run.ID); final.Status != domain.WorkflowRunCompleted {
			t.Fatalf("signal run status = %s, want completed", final.Status)
		}
	})

	t.Run("workflow run streams step transitions and thread tool progress to stderr and honors --quiet", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		repo := newCLIRepo(t, "wf-progress")
		wfDir := filepath.Join(repo, ".xocode", "workflows")
		check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
		wfYAML := `name: progress-wf
version: 1
steps:
  - id: prep
    type: shell
    cmd: "echo ready"
  - id: agent_step
    type: agent
    provider: mock
    prompt: "Run tests"
`
		check.NoError(t, os.WriteFile(filepath.Join(wfDir, "progress-wf.yaml"), []byte(wfYAML), 0o644), "write workflow")

		adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
			DelayPerStep: 30 * time.Millisecond,
			ToolCalls: []mock.ToolCallScript{
				{Command: "go test ./...", OutputChunks: []string{"PASS\n"}},
			},
			TextDeltas: []string{"all green"},
		}))
		serveTest(t, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))

		stdout, stderr, err := runCLI(t, home, nil, "workflow", "run", "progress-wf", "--project", repo)
		check.NoError(t, err, "workflow run")
		if !strings.Contains(stdout, "completed") {
			t.Fatalf("stdout missing completed status: %q", stdout)
		}
		if !strings.Contains(stderr, "> Step ") || !strings.Contains(stderr, "> Running: go test ./...") {
			t.Fatalf("expected step transitions and tool progress on stderr, got: %q", stderr)
		}
		if strings.Contains(stdout, "> Step ") || strings.Contains(stdout, "> Running:") {
			t.Fatalf("progress leaked to stdout: %q", stdout)
		}

		quietOut, quietErr, err := runCLI(t, home, nil, "workflow", "run", "progress-wf", "--project", repo, "-q")
		check.NoError(t, err, "workflow run -q")
		if !strings.Contains(quietOut, "completed") {
			t.Fatalf("quiet stdout missing completed status: %q", quietOut)
		}
		if strings.TrimSpace(quietErr) != "" {
			t.Fatalf("expected empty stderr with -q, got: %q", quietErr)
		}
	})
}

func TestQueueWaitFlagsJSONNeedsInputAndProgress(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	repo := newCLIRepo(t, "queue-wait")
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"Done."}}))
	adapters := []provider.ProviderAdapter{adapter}
	serveTest(t, home, app.WithExtraAdapters(adapters...), app.WithDisableCheckpoints(true))
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	threadID := strings.Fields(mustRunCLI(t, home, adapters, "thread", "start", "seed", "--project", repo, "--provider", "mock", "--model", "mock-1"))[1]

	for _, bad := range [][]string{
		{"thread", "queue", "resume", threadID, "--output-only", "--json"},
		{"thread", "queue", "resume", threadID, "--output-only", "--wait=false"},
		{"thread", "queue", "start", threadID, "run-1", "--output-only", "--json"},
		{"thread", "queue", "start", threadID, "run-1", "--output-only", "--wait=false"},
	} {
		if _, _, err := runCLI(t, home, adapters, bad...); err == nil {
			t.Fatalf("expected flag validation error for %v", bad)
		}
	}

	holdQueued := func(prompt string) domain.RunID {
		t.Helper()
		adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
		var loopOut, loopErr lockedBuffer
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- executeCLI(ctx, home, adapters, &loopOut, &loopErr, "thread", "send", threadID, "hold-"+prompt)
		}()
		waitForThread(t, home, adapters, threadID, "active turn", func(p domain.ThreadProjection) bool {
			return slices.ContainsFunc(p.Runs, func(r domain.Run) bool { return r.Status == domain.RunStatusRunning })
		})
		var qOut, qErr lockedBuffer
		qDone := make(chan error, 1)
		go func() {
			qDone <- executeCLI(ctx, home, adapters, &qOut, &qErr, "thread", "send", threadID, prompt, "--queue")
		}()
		waitForThread(t, home, adapters, threadID, "queued prompt "+prompt, func(p domain.ThreadProjection) bool {
			return len(p.QueuedPrompts()) > 0
		})
		mustRunCLI(t, home, adapters, "thread", "stop", threadID)
		<-loopDone
		<-qDone
		var entries []struct {
			RunID domain.RunID `json:"runId"`
		}
		check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, adapters, "thread", "queue", "list", threadID, "--json")), &entries), "list queue")
		if len(entries) == 0 {
			t.Fatalf("expected held queued run for %s", prompt)
		}
		return entries[len(entries)-1].RunID
	}

	holdQueued("approve-resume")
	adapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "Approve queued resume?"},
		TextDeltas: []string{"resumed ok"},
	})
	var outBuf, errBuf bytes.Buffer
	err := executeCLI(ctx, home, adapters, &outBuf, &errBuf, "thread", "queue", "resume", threadID, "--json")
	if _, ok := errors.AsType[*cli.InputRequiredError](err); !ok {
		t.Fatalf("queue resume --json err = %v, stdout=%s stderr=%s", err, outBuf.String(), errBuf.String())
	}
	if errBuf.Len() != 0 {
		t.Fatalf("queue resume --json wrote stderr: %q", errBuf.String())
	}
	var needsInput struct {
		Status   string                `json:"status"`
		ThreadID domain.ThreadID       `json:"threadId"`
		Request  domain.RuntimeRequest `json:"request"`
	}
	check.NoError(t, json.Unmarshal(outBuf.Bytes(), &needsInput), "decode queue resume needs_input")
	if needsInput.Status != "needs_input" || needsInput.ThreadID != domain.ThreadID(threadID) || needsInput.Request.ID == "" {
		t.Fatalf("unexpected queue resume needs_input JSON: %s", outBuf.String())
	}
	mustRunCLI(t, home, adapters, "thread", "approve", string(needsInput.Request.ThreadID), string(needsInput.Request.ID), "--decision", "accept")
	waitForThread(t, home, adapters, threadID, "resume completed", func(p domain.ThreadProjection) bool {
		return !slices.ContainsFunc(p.Runs, func(r domain.Run) bool { return r.Status == domain.RunStatusRunning }) && len(p.QueuedPrompts()) == 0
	})

	startRunID := holdQueued("approve-start")
	adapter.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "Approve queued start?"},
		TextDeltas: []string{"started ok"},
	})
	outBuf.Reset()
	errBuf.Reset()
	err = executeCLI(ctx, home, adapters, &outBuf, &errBuf, "thread", "queue", "start", threadID, string(startRunID), "--json")
	if _, ok := errors.AsType[*cli.InputRequiredError](err); !ok {
		t.Fatalf("queue start --json err = %v, stdout=%s stderr=%s", err, outBuf.String(), errBuf.String())
	}
	check.NoError(t, json.Unmarshal(outBuf.Bytes(), &needsInput), "decode queue start needs_input")
	if needsInput.Status != "needs_input" || needsInput.Request.ID == "" {
		t.Fatalf("unexpected queue start needs_input JSON: %s", outBuf.String())
	}
	mustRunCLI(t, home, adapters, "thread", "approve", string(needsInput.Request.ThreadID), string(needsInput.Request.ID), "--decision", "accept")
	waitForThread(t, home, adapters, threadID, "start completed", func(p domain.ThreadProjection) bool {
		return !slices.ContainsFunc(p.Runs, func(r domain.Run) bool { return r.Status == domain.RunStatusRunning }) && len(p.QueuedPrompts()) == 0
	})

	holdQueued("progress-check")
	adapter.EnqueueScript(mock.TurnScript{
		DelayPerStep: 30 * time.Millisecond,
		ToolCalls:    []mock.ToolCallScript{{Command: "echo queued-progress", OutputChunks: []string{"ok\n"}}},
		TextDeltas:   []string{"progress reply"},
	})
	stdout, stderr, err := runCLI(t, home, adapters, "thread", "queue", "resume", threadID)
	check.NoError(t, err, "queue resume text mode")
	if !strings.Contains(stderr, "> Running: echo queued-progress") {
		t.Fatalf("expected tool progress on stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "progress reply") || strings.Contains(stdout, "> Running:") {
		t.Fatalf("unexpected stdout: %q", stdout)
	}

	holdQueued("output-only-check")
	adapter.EnqueueScript(mock.TurnScript{
		ToolCalls:  []mock.ToolCallScript{{Command: "echo hidden", OutputChunks: []string{"ok\n"}}},
		TextDeltas: []string{"ONLY_REPLY"},
	})
	stdout, stderr, err = runCLI(t, home, adapters, "thread", "queue", "resume", threadID, "--output-only")
	check.NoError(t, err, "queue resume --output-only")
	if strings.TrimSpace(stdout) != "ONLY_REPLY" || strings.TrimSpace(stderr) != "" {
		t.Fatalf("expected clean ONLY_REPLY stdout and empty stderr, got stdout=%q stderr=%q", stdout, stderr)
	}

	noWaitRunID := holdQueued("no-wait-check")
	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	stdout, stderr, err = runCLI(t, home, adapters, "thread", "queue", "start", threadID, string(noWaitRunID), "--wait=false", "-q")
	check.NoError(t, err, "queue start --wait=false -q")
	if strings.TrimSpace(stdout) != "" || strings.TrimSpace(stderr) != "" {
		t.Fatalf("expected silent output for --wait=false -q, got stdout=%q stderr=%q", stdout, stderr)
	}
	mustRunCLI(t, home, adapters, "thread", "stop", threadID)
}

func TestSynchronousCommandsEmitStderrPhaseStatusLines(t *testing.T) {
	t.Parallel()

	t.Run("provider install emits index and install status lines to stderr", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		var archive bytes.Buffer
		gz := gzip.NewWriter(&archive)
		tw := tar.NewWriter(gz)
		body := "#!/bin/sh\nexit 0\n"
		check.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin/demo", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		check.NoError(t, err)
		check.NoError(t, tw.Close())
		check.NoError(t, gz.Close())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/index.json" {
				raw, _ := json.Marshal(acpregistry.Index{Version: "1.0.0", Agents: []acpregistry.Agent{{
					ID: "demo", Name: "Demo Agent", Version: "1.0.0",
					Distribution: acpregistry.Distribution{Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
						acpregistry.HostPlatform(): {Archive: "https://" + r.Host + "/demo.tar.gz", Cmd: "./bin/demo"},
					}},
				}}})
				_, _ = w.Write(raw)
				return
			}
			_, _ = w.Write(archive.Bytes())
		}))
		defer srv.Close()

		runInstall := func(extra ...string) (string, string, error) {
			var stdout, stderr bytes.Buffer
			root := cli.NewRootCommand(
				cli.WithStreams(&stdout, &stderr),
				cli.WithACPRegistry(acpregistry.Client{HTTP: srv.Client(), IndexURL: srv.URL + "/index.json"}),
			)
			root.SetArgs(append([]string{"--home", home, "provider", "install", "demo"}, extra...))
			err := root.ExecuteContext(t.Context())
			return stdout.String(), stderr.String(), err
		}

		stdout, stderr, err := runInstall()
		check.NoError(t, err, "provider install")
		if !strings.Contains(stderr, "Fetching ACP registry index") || !strings.Contains(stderr, "Installing") {
			t.Fatalf("expected phase status lines on stderr, got: %q", stderr)
		}
		if strings.Contains(stdout, "Fetching ACP registry index") {
			t.Fatalf("status line leaked to stdout: %q", stdout)
		}

		_, jsonStderr, err := runInstall("--json")
		check.NoError(t, err, "provider install --json")
		if jsonStderr != "" {
			t.Fatalf("expected empty stderr in --json mode, got: %q", jsonStderr)
		}

		_, quietStderr, err := runInstall("-q")
		check.NoError(t, err, "provider install -q")
		if quietStderr != "" {
			t.Fatalf("expected empty stderr in -q mode, got: %q", quietStderr)
		}
	})

	t.Run("provider models, checkpoint rollback, and thread settle emit phase status lines to stderr", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		repo := newCLIRepo(t, "sync-status")
		adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"ok"}}))
		adapters := []provider.ProviderAdapter{adapter}
		serveTest(t, home, app.WithExtraAdapters(adapters...))

		stdout, stderr, err := runCLI(t, home, adapters, "provider", "models")
		check.NoError(t, err, "provider models")
		if !strings.Contains(stderr, "Probing") || strings.Contains(stdout, "Probing") {
			t.Fatalf("expected probing status on stderr only, stdout=%q stderr=%q", stdout, stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "provider", "models", "--live=false")
		check.NoError(t, err, "provider models --live=false")
		if stderr != "" {
			t.Fatalf("expected empty stderr with --live=false, got: %q", stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "provider", "models", "--json")
		check.NoError(t, err, "provider models --json")
		if stderr != "" {
			t.Fatalf("expected empty stderr with --json, got: %q", stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "provider", "models", "-q")
		check.NoError(t, err, "provider models -q")
		if stderr != "" {
			t.Fatalf("expected empty stderr with -q, got: %q", stderr)
		}

		threadID := strings.Fields(mustRunCLI(t, home, adapters, "thread", "start", "hello", "--project", repo, "--provider", "mock", "--model", "mock-1"))[1]

		stdout, stderr, err = runCLI(t, home, adapters, "checkpoint", "rollback", threadID, "1", "--force")
		check.NoError(t, err, "checkpoint rollback")
		if !strings.Contains(stderr, "Waiting for rollback") || strings.Contains(stdout, "Waiting for rollback") {
			t.Fatalf("expected rollback status on stderr only, stdout=%q stderr=%q", stdout, stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "checkpoint", "rollback", threadID, "1", "--force", "--json")
		check.NoError(t, err, "checkpoint rollback --json")
		if stderr != "" {
			t.Fatalf("expected empty stderr for checkpoint rollback --json, got: %q", stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "checkpoint", "rollback", threadID, "1", "--force", "-q")
		check.NoError(t, err, "checkpoint rollback -q")
		if stderr != "" {
			t.Fatalf("expected empty stderr for checkpoint rollback -q, got: %q", stderr)
		}

		stdout, stderr, err = runCLI(t, home, adapters, "thread", "settle", threadID)
		check.NoError(t, err, "thread settle")
		if !strings.Contains(stderr, "Running settle scripts") || strings.Contains(stdout, "Running settle scripts") {
			t.Fatalf("expected settle status on stderr only, stdout=%q stderr=%q", stdout, stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "thread", "settle", threadID, "--json")
		check.NoError(t, err, "thread settle --json")
		if stderr != "" {
			t.Fatalf("expected empty stderr for thread settle --json, got: %q", stderr)
		}
		_, stderr, err = runCLI(t, home, adapters, "thread", "settle", threadID, "-q")
		check.NoError(t, err, "thread settle -q")
		if stderr != "" {
			t.Fatalf("expected empty stderr for thread settle -q, got: %q", stderr)
		}
	})
}

func TestModeAliasesAndValidationAcrossCLI(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "modes")
	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}
	serveTest(t, home, app.WithExtraAdapters(adapter))

	mustRunCLI(t, home, adapters, "config", "set", "runtime_mode", "Full")
	mustRunCLI(t, home, adapters, "config", "set", "interaction_mode", "Build")
	cfgOut := mustRunCLI(t, home, adapters, "config", "show", "--json")
	var cfg config.Config
	check.NoError(t, json.Unmarshal([]byte(cfgOut), &cfg), "decode config")
	if cfg.Defaults.RuntimeMode != domain.RuntimeModeFullAccess || cfg.Defaults.InteractionMode != domain.InteractionModeDefault {
		t.Fatalf("config aliases did not normalize: runtime=%q interaction=%q", cfg.Defaults.RuntimeMode, cfg.Defaults.InteractionMode)
	}

	if _, _, err := runCLI(t, home, adapters, "config", "set", "runtime_mode", "invalid-mode"); err == nil {
		t.Fatal("expected invalid runtime_mode error")
	} else {
		for _, want := range []string{"approval-required", "supervised", "auto-accept-edits", "auto-edits", "auto", "full-access", "full"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("config runtime_mode error missing %q: %v", want, err)
			}
		}
	}
	if _, _, err := runCLI(t, home, adapters, "config", "set", "interaction_mode", "invalid-mode"); err == nil {
		t.Fatal("expected invalid interaction_mode error")
	} else {
		for _, want := range []string{"default", "build", "plan"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("config interaction_mode error missing %q: %v", want, err)
			}
		}
	}

	startJSON := mustRunCLI(t, home, adapters, "thread", "start", "--project", repo, "--provider", "mock", "--mode", "Auto-Edits", "--interaction", "Build", "--wait=false", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(startJSON), &started), "decode started thread")
	if started.Thread.RuntimeMode != domain.RuntimeModeAutoAcceptEdits || started.Thread.InteractionMode != domain.InteractionModeDefault {
		t.Fatalf("thread start aliases did not normalize: runtime=%q interaction=%q", started.Thread.RuntimeMode, started.Thread.InteractionMode)
	}

	modeJSON := mustRunCLI(t, home, adapters, "thread", "mode", string(started.Thread.ID), "--mode", "SUPERVISED", "--interaction", "PLAN", "--json")
	var updated struct {
		RuntimeMode     domain.RuntimeMode     `json:"runtimeMode"`
		InteractionMode domain.InteractionMode `json:"interactionMode"`
	}
	check.NoError(t, json.Unmarshal([]byte(modeJSON), &updated), "decode mode update")
	if updated.RuntimeMode != domain.RuntimeModeApprovalRequired || updated.InteractionMode != domain.InteractionModePlan {
		t.Fatalf("thread mode aliases did not normalize: runtime=%q interaction=%q", updated.RuntimeMode, updated.InteractionMode)
	}

	permStartJSON := mustRunCLI(t, home, adapters, "thread", "start", "--project", repo, "--provider", "mock", "--permissions", "full-access", "--interaction", "plan", "--wait=false", "--json")
	var permStarted struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(permStartJSON), &permStarted), "decode permissions started thread")
	if permStarted.Thread.RuntimeMode != domain.RuntimeModeFullAccess || permStarted.Thread.InteractionMode != domain.InteractionModePlan {
		t.Fatalf("thread start --permissions did not apply: runtime=%q interaction=%q", permStarted.Thread.RuntimeMode, permStarted.Thread.InteractionMode)
	}

	permModeJSON := mustRunCLI(t, home, adapters, "thread", "mode", string(permStarted.Thread.ID), "--permissions", "auto-edits", "--json")
	var permUpdated struct {
		RuntimeMode domain.RuntimeMode `json:"runtimeMode"`
	}
	check.NoError(t, json.Unmarshal([]byte(permModeJSON), &permUpdated), "decode permissions mode update")
	if permUpdated.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("thread mode --permissions did not apply: runtime=%q", permUpdated.RuntimeMode)
	}

	if _, _, err := runCLI(t, home, adapters, "thread", "start", "--project", repo, "--permissions", "full-access", "--mode", "supervised", "--wait=false"); err == nil {
		t.Fatal("expected thread start to reject both --permissions and --mode together")
	}
	if _, _, err := runCLI(t, home, adapters, "thread", "mode", string(started.Thread.ID), "--mode", "nope"); err == nil || !strings.Contains(err.Error(), "supervised") {
		t.Fatalf("thread mode error missing valid choices: %v", err)
	}
	if _, _, err := runCLI(t, home, adapters, "thread", "start", "--project", repo, "--mode", "nope", "--wait=false"); err == nil || !strings.Contains(err.Error(), "supervised") {
		t.Fatalf("thread start error missing valid choices: %v", err)
	}
}

func TestScheduleHumanDefaultAndJSONOutput(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"ok"}}))
	adapters := []provider.ProviderAdapter{adapter}
	ctx := t.Context()
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	created, err := srv.App.CreateThread(ctx, app.CreateThreadInput{Scratch: true, ModelSelection: domain.ModelSelection{InstanceID: "mock"}, Title: "sched"})
	check.NoError(t, err, "create thread")
	tid := string(created.Thread.ID)

	createOut := mustRunCLI(t, home, adapters, "schedule", "create", "--thread", tid, "--title", "Daily Check", "--prompt", "check status", "--schedule", "1h", "--gate-script", "exit 0")
	if strings.HasPrefix(strings.TrimSpace(createOut), "{") || !strings.Contains(createOut, "Created schedule") || !strings.Contains(createOut, "Daily Check") {
		t.Fatalf("expected human output for schedule create, got:\n%s", createOut)
	}

	var tasks []domain.ScheduledTask
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, adapters, "schedule", "list", "--thread", tid, "--json")), &tasks), "list schedules")
	if len(tasks) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(tasks))
	}
	id := string(tasks[0].ID)

	showOut := mustRunCLI(t, home, adapters, "schedule", "show", id)
	if strings.HasPrefix(strings.TrimSpace(showOut), "{") || !strings.Contains(showOut, "Daily Check") || !strings.Contains(showOut, "Schedule:") || !strings.Contains(showOut, "Gate:      exit 0") {
		t.Fatalf("expected human output for schedule show, got:\n%s", showOut)
	}
	var showJSON domain.ScheduledTask
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, adapters, "schedule", "show", id, "--json")), &showJSON), "schedule show --json")
	if showJSON.ID != tasks[0].ID || showJSON.GateScript != "exit 0" {
		t.Fatalf("schedule show --json = %+v, want ID=%q GateScript=%q", showJSON, tasks[0].ID, "exit 0")
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"schedule", "edit", id, "--title", "Hourly Check"}, "Updated schedule"},
		{[]string{"schedule", "disable", id}, "Disabled schedule"},
		{[]string{"schedule", "enable", id}, "Enabled schedule"},
		{[]string{"schedule", "run", id}, "Triggered schedule"},
	} {
		out := mustRunCLI(t, home, adapters, tc.args...)
		if strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, tc.want) {
			t.Fatalf("%v expected human output containing %q, got:\n%s", tc.args, tc.want, out)
		}
	}
	check.NoError(t, srv.App.WaitThread(ctx, created.Thread.ID), "wait scheduled run")

	var preservedJSON domain.ScheduledTask
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, adapters, "schedule", "show", id, "--json")), &preservedJSON), "schedule show after unrelated edit")
	if preservedJSON.GateScript != "exit 0" {
		t.Fatalf("expected gateScript preserved on unrelated edit, got %q", preservedJSON.GateScript)
	}
	mustRunCLI(t, home, adapters, "schedule", "edit", id, "--gate-script", "")
	var clearedJSON domain.ScheduledTask
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, adapters, "schedule", "show", id, "--json")), &clearedJSON), "schedule show after clearing gate")
	if clearedJSON.GateScript != "" {
		t.Fatalf("expected gateScript cleared after --gate-script \"\", got %q", clearedJSON.GateScript)
	}
}

func TestPRAndIssueHumanDefaultAndJSONOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	home, repo, bin := t.TempDir(), newCLIRepo(t, "forge-human"), t.TempDir()
	prURL := "https://github.com/example/repo/pull/7"
	issueURL := "https://github.com/example/repo/issues/17"
	execGit(t, repo, "remote", "add", "origin", "https://github.com/example/repo.git")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	check.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
case "$1 $2" in
"pr view") echo '{"number":7,"title":"Fix CLI output","state":"OPEN","url":"https://github.com/example/repo/pull/7","headRefName":"feat/cli","baseRefName":"main","headRefOid":"abc123","statusCheckRollup":[{"name":"ci","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://ci.example/1"}]}' ;;
"pr list") echo '[]' ;;
"pr create") echo 'https://github.com/example/repo/pull/7' ;;
"pr edit") echo 'https://github.com/example/repo/pull/7' ;;
"pr comment") echo 'https://github.com/example/repo/pull/7#issuecomment-1' ;;
"api graphql") echo '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}' ;;
"api "*) echo '{}' ;;
"issue view") echo '{"number":17,"title":"Track output","state":"OPEN","url":"https://github.com/example/repo/issues/17","body":"Details here"}' ;;
"issue create") echo 'https://github.com/example/repo/issues/17' ;;
"issue comment") echo 'https://github.com/example/repo/issues/17#issuecomment-1' ;;
"issue close") echo 'closed' ;;
*) echo "unexpected command $*" >&2; exit 1 ;;
esac
`), 0700), "install fake gh")

	adapter := mock.New(mock.WithInstanceID("mock"))
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	mustRunCLI(t, home, nil, "project", "add", repo)
	created, err := srv.App.CreateThread(t.Context(), app.CreateThreadInput{ProjectID: mustProjectID(t, home, repo), ModelSelection: domain.ModelSelection{InstanceID: "mock"}, Title: "pr-work"})
	check.NoError(t, err, "create thread")
	tid := string(created.Thread.ID)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"pr", "show", prURL, "--project", repo}, "#7 Fix CLI output"},
		{[]string{"pr", "checks", "list", prURL, "--project", repo}, "CHECK"},
		{[]string{"pr", "create", "--project", repo, "--title", "Fix CLI output"}, "Created pull request"},
		{[]string{"pr", "update", prURL, "--project", repo, "--title", "Updated title"}, "Updated pull request"},
		{[]string{"pr", "comment", prURL, "--project", repo, "--body", "looks good"}, "Posted comment"},
		{[]string{"pr", "link", prURL, "--thread", tid}, "Linked pull request"},
		{[]string{"pr", "linked", "--thread", tid}, "#7"},
		{[]string{"pr", "watch", prURL, "--thread", tid, "--until", "checks"}, "Watching pull request"},
		{[]string{"pr", "unwatch", prURL, "--thread", tid}, "Stopped watching pull request"},
		{[]string{"pr", "unlink", prURL, "--thread", tid}, "Unlinked pull request"},
		{[]string{"pr", "guide", prURL, "--project", repo}, "No review guide available"},
		{[]string{"issue", "show", "17", "--project", repo}, "17: Track output"},
		{[]string{"issue", "create", "--project", repo, "--title", "Track output"}, "Created issue"},
		{[]string{"issue", "comment", "17", "--project", repo, "--body", "noted"}, "Commented on issue"},
		{[]string{"issue", "transition", "17", "--project", repo, "--state", "closed"}, "Updated issue"},
		{[]string{"issue", "link", issueURL, "--thread", tid}, "Linked issue"},
		{[]string{"issue", "linked", "--thread", tid}, "17"},
		{[]string{"issue", "unlink", issueURL, "--thread", tid}, "Unlinked issue"},
	} {
		out := mustRunCLI(t, home, nil, tc.args...)
		if strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, tc.want) {
			t.Fatalf("%v expected human output containing %q, got:\n%s", tc.args, tc.want, out)
		}
	}

	var prRes forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "pr", "show", prURL, "--project", repo, "--json")), &prRes), "pr show --json")
	if prRes.PR == nil || prRes.PR.Number != 7 {
		t.Fatalf("unexpected pr show --json: %+v", prRes)
	}
	var issueRes forge.IssueResult
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "issue", "show", "17", "--project", repo, "--json")), &issueRes), "issue show --json")
	if issueRes.Issue == nil || issueRes.Issue.Key != "17" {
		t.Fatalf("unexpected issue show --json: %+v", issueRes)
	}
}

func mustProjectID(t *testing.T, home, repo string) domain.ProjectID {
	t.Helper()
	var projects []domain.Project
	check.NoError(t, json.Unmarshal([]byte(mustRunCLI(t, home, nil, "project", "list", "--json")), &projects), "list projects")
	for _, p := range projects {
		if p.WorkspaceRoot == repo {
			return p.ID
		}
	}
	t.Fatalf("project for %s not found in %+v", repo, projects)
	return ""
}

func TestThreadArchiveAliasesAndSearchStderrPagination(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "search-flags")
	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}
	serveTest(t, home, app.WithExtraAdapters(adapter))

	t1Out := mustRunCLI(t, home, adapters, "thread", "start", "--project", repo, "--provider", "mock", "--title", "alpha-token-one", "--wait=false", "--json")
	t2Out := mustRunCLI(t, home, adapters, "thread", "start", "--project", repo, "--provider", "mock", "--title", "alpha-token-two", "--wait=false", "--json")
	var s1, s2 struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(t1Out), &s1), "decode thread 1")
	check.NoError(t, json.Unmarshal([]byte(t2Out), &s2), "decode thread 2")

	mustRunCLI(t, home, adapters, "thread", "archive", string(s2.Thread.ID))

	listArchived := mustRunCLI(t, home, adapters, "thread", "list", "--project", repo, "--archived")
	if !strings.Contains(listArchived, "alpha-token-two") {
		t.Fatalf("thread list --archived omitted archived thread:\n%s", listArchived)
	}

	stdout, stderr, err := runCLI(t, home, adapters, "thread", "search", "alpha-token", "--project", repo, "--all", "--limit", "1")
	check.NoError(t, err, "thread search --all")
	if strings.Contains(stdout, "More results with --offset") {
		t.Fatalf("pagination hint leaked to stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "More results with --offset 1") {
		t.Fatalf("expected pagination hint on stderr, got:\n%s", stderr)
	}
}

func TestWorkflowHooksHeaderAndSubcommandShortDescriptions(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "hooks-header")
	wfDir := filepath.Join(repo, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(wfDir, 0o755), "mkdir workflows")
	check.NoError(t, os.WriteFile(filepath.Join(wfDir, "deploy.yaml"), []byte(`name: deploy
hooks: [release]
steps:
  - id: done
    type: shell
    cmd: echo ok
`), 0o644), "write workflow")

	serveTest(t, home)
	mustRunCLI(t, home, nil, "project", "add", repo)
	for _, sub := range []string{"webhooks", "hooks"} {
		hooksOut := mustRunCLI(t, home, nil, "workflow", sub, "--project", repo)
		firstLine, _, _ := strings.Cut(hooksOut, "\n")
		for _, col := range []string{"WORKFLOW", "WEBHOOK", "URL"} {
			if !strings.Contains(firstLine, col) {
				t.Fatalf("workflow %s header missing %q: %q", sub, col, firstLine)
			}
		}
	}

	root := cli.NewRootCommand()
	stubPrefixes := []string{"Pull request ", "Issue ", "Schedule ", "Workflow store ", "Mark a thread "}
	checkGroup := func(path ...string) {
		cmd, _, err := root.Find(path)
		check.NoError(t, err, fmt.Sprintf("find %v", path))
		for _, sub := range cmd.Commands() {
			if strings.TrimSpace(sub.Short) == "" {
				t.Fatalf("command %q has empty Short description", sub.CommandPath())
			}
			for _, bad := range stubPrefixes {
				if strings.HasPrefix(sub.Short, bad) && !(sub.Name() == "read" || sub.Name() == "unread") {
					t.Fatalf("command %q still has stub Short %q", sub.CommandPath(), sub.Short)
				}
			}
			if sub.Name() == "snooze" || sub.Name() == "unsnooze" {
				if strings.HasPrefix(sub.Short, "Mark a thread ") {
					t.Fatalf("command %q has ungrammatical Short %q", sub.CommandPath(), sub.Short)
				}
			}
		}
	}
	checkGroup("pr")
	checkGroup("pr", "checks")
	checkGroup("issue")
	checkGroup("schedule")
	checkGroup("workflow", "store")
	checkGroup("thread")
}

func TestCLIGitCopyAndPRCreateGenerate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}

	home, repo, bin := t.TempDir(), newCLIRepo(t, "copy-repo"), t.TempDir()
	execGit(t, repo, "remote", "add", "origin", "https://github.com/example/repo.git")
	check.NoError(t, os.WriteFile(filepath.Join(repo, "app.txt"), []byte("version 1\nadded http textgen\n"), 0o644), "update app.txt")
	execGit(t, repo, "add", "app.txt")

	var mu sync.Mutex
	var seenModels []string
	textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer super-secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenModels = append(seenModels, req.Model)
		mu.Unlock()
		prompt := req.Messages[0].Content
		var reply string
		switch {
		case strings.Contains(prompt, "Git commit message"):
			reply = "feat: add http text generation"
		case strings.Contains(prompt, "Git branch name"):
			reply = "feat/http-text-generation"
		default:
			reply = `{"title":"feat: add http textgen","body":"Adds lightweight HTTP text generation."}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": reply}},
			},
		})
	}))
	t.Cleanup(textSrv.Close)

	t.Setenv("XOCODE_TEST_TEXTGEN_KEY", "super-secret-key")
	rawCfg := fmt.Sprintf(`[text_generation]
provider = "openai-compatible"
base_url = %q
api_key_env = "XOCODE_TEST_TEXTGEN_KEY"
model = "default-mini"

[text_generation.models]
commit = "commit-mini"
branch = "branch-mini"
pr_copy = "pr-copy-mini"
`, textSrv.URL+"/v1")
	check.NoError(t, os.WriteFile(config.ConfigPath(home), []byte(rawCfg), 0o600), "write config.toml")

	prArgsFile := filepath.Join(bin, "pr-args")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PR_ARGS_FILE", prArgsFile)
	check.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
case "$1 $2" in
"pr create")
  printf '%s\n' "$@" > "$PR_ARGS_FILE"
  echo 'https://github.com/example/repo/pull/42'
  ;;
*)
  echo "unexpected command $*" >&2
  exit 1
  ;;
esac
`), 0o700), "install fake gh")

	serveTest(t, home)
	mustRunCLI(t, home, nil, "project", "add", repo)

	commitOut := strings.TrimSpace(mustRunCLI(t, home, nil, "git", "commit-message", "--project", repo))
	if commitOut != "feat: add http text generation" {
		t.Fatalf("commit-message = %q", commitOut)
	}

	branchOut := strings.TrimSpace(mustRunCLI(t, home, nil, "git", "branch-name", "--project", repo))
	if branchOut != "feat/http-text-generation" {
		t.Fatalf("branch-name = %q", branchOut)
	}

	prOut := mustRunCLI(t, home, nil, "pr", "create", "--project", repo, "--generate", "--json")
	var prRes forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(prOut), &prRes), "decode pr create")
	if prRes.Outcome != "created" || prRes.URL != "https://github.com/example/repo/pull/42" {
		t.Fatalf("unexpected pr create result: %+v", prRes)
	}
	prArgsRaw, err := os.ReadFile(prArgsFile)
	check.NoError(t, err, "read gh args")
	if !strings.Contains(string(prArgsRaw), "feat: add http textgen") || !strings.Contains(string(prArgsRaw), "Adds lightweight HTTP text generation.") {
		t.Fatalf("generated PR copy not forwarded to gh: %s", string(prArgsRaw))
	}

	mu.Lock()
	gotModels := slices.Clone(seenModels)
	mu.Unlock()
	if !slices.Equal(gotModels, []string{"commit-mini", "branch-mini", "pr-copy-mini"}) {
		t.Fatalf("models = %v, want [commit-mini branch-mini pr-copy-mini]", gotModels)
	}

	cfgShow := mustRunCLI(t, home, nil, "config", "show")
	if !strings.Contains(cfgShow, "Text Generation:") || !strings.Contains(cfgShow, "XOCODE_TEST_TEXTGEN_KEY") {
		t.Fatalf("config show missing text_generation details:\n%s", cfgShow)
	}
	if strings.Contains(cfgShow, "super-secret-key") {
		t.Fatalf("config show leaked API key secret:\n%s", cfgShow)
	}
}

func TestThreadExportMarkdownJSONAndOutputFile(t *testing.T) {
	home := t.TempDir()
	repo := newCLIRepo(t, "export-repo")

	adapter := mock.New(
		mock.WithInstanceID("mock"),
		mock.WithScripts(mock.TurnScript{
			ReasoningDeltas: []string{"Checking repository files."},
			ToolCalls: []mock.ToolCallScript{{
				Type:         domain.TurnItemCommandExecution,
				Command:      "echo hello-tool",
				OutputChunks: []string{"hello-tool\n"},
			}},
			TextDeltas: []string{"Here is the **exported** reply."},
		}),
	)
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	defer srv.Close()

	startOut := mustRunCLI(t, home, nil, "thread", "start", "Write a summary", "--project", repo, "--provider", "mock", "--title", "Export Demo", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(startOut), &started), "parse thread start json")
	threadID := string(started.Thread.ID)
	if threadID == "" {
		t.Fatalf("missing thread ID in %s", startOut)
	}

	mdOut := mustRunCLI(t, home, nil, "thread", "export", threadID)
	if !strings.Contains(mdOut, "# Export Demo") || !strings.Contains(mdOut, "## User\n\nWrite a summary") || !strings.Contains(mdOut, "Here is the **exported** reply.") {
		t.Fatalf("unexpected markdown export:\n%s", mdOut)
	}
	if strings.Contains(mdOut, "Checking repository files.") || strings.Contains(mdOut, "echo hello-tool") {
		t.Fatalf("expected thoughts and tools omitted by default:\n%s", mdOut)
	}

	fullPath := filepath.Join(t.TempDir(), "thread.md")
	fileOut := mustRunCLI(t, home, nil, "thread", "export", threadID, "--format", "md", "--include-tools", "--include-thoughts", "--output", fullPath)
	if fileOut != "" {
		t.Fatalf("expected empty stdout when --output is set, got %q", fileOut)
	}
	written, err := os.ReadFile(fullPath)
	check.NoError(t, err, "read exported file")
	if !strings.Contains(string(written), "Checking repository files.") || !strings.Contains(string(written), "echo hello-tool") {
		t.Fatalf("expected thoughts and tools in full export:\n%s", string(written))
	}

	jsonOut := mustRunCLI(t, home, nil, "thread", "export", threadID, "--format", "json")
	var exported export.PortableEnvelope
	check.NoError(t, json.Unmarshal([]byte(jsonOut), &exported), "decode exported json envelope")
	if exported.SchemaVersion != export.PortableSchemaVersion {
		t.Fatalf("exported schemaVersion = %d, want %d", exported.SchemaVersion, export.PortableSchemaVersion)
	}
	if exported.ExportedAt.IsZero() {
		t.Fatalf("expected non-zero exportedAt timestamp")
	}
	if exported.Sanitized {
		t.Fatalf("expected sanitized=false without --sanitize")
	}
	if exported.Data.Thread.ID != started.Thread.ID {
		t.Fatalf("exported thread id = %q, want %q", exported.Data.Thread.ID, started.Thread.ID)
	}

	if _, _, err := runCLI(t, home, nil, "thread", "export", threadID, "--format", "yaml"); err == nil || !strings.Contains(err.Error(), "unsupported format") {
		t.Fatalf("expected unsupported format error, got %v", err)
	}
}

func TestThreadPortableExportSanitizeAndImportRoundTripAndCompetitors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repoA := newCLIRepo(t, "export-src")
	repoB := newCLIRepo(t, "import-dst")

	syntheticKey := "sk-proj-1234567890abcdefghijklmnop"
	syntheticBearer := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.syntheticpayloadtoken"
	promptWithSecrets := "Check " + filepath.Join(home, "secret-dir", "cfg.toml") + " with " + syntheticKey + " and " + syntheticBearer

	adapter := mock.New(
		mock.WithInstanceID("mock"),
		mock.WithScripts(
			mock.TurnScript{TextDeltas: []string{"Reviewed config at " + filepath.Join(home, "secret-dir", "cfg.toml")}},
			mock.TurnScript{TextDeltas: []string{"Continuing imported conversation cleanly."}},
		),
	)
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	defer srv.Close()

	startOut := mustRunCLI(t, home, nil, "thread", "start", promptWithSecrets, "--project", repoA, "--provider", "mock", "--title", "Portable Demo", "--json")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(startOut), &started), "parse thread start json")

	exportPath := filepath.Join(t.TempDir(), "session.json")
	mustRunCLI(t, home, nil, "thread", "export", string(started.Thread.ID), "--format", "json", "--sanitize", "-o", exportPath)

	rawExport, err := os.ReadFile(exportPath)
	check.NoError(t, err, "read sanitized export")
	if strings.Contains(string(rawExport), syntheticKey) || strings.Contains(string(rawExport), "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9") || strings.Contains(string(rawExport), filepath.Join(home, "secret-dir")) {
		t.Fatalf("sanitized export leaked secret or home path:\n%s", string(rawExport))
	}
	var env export.PortableEnvelope
	check.NoError(t, json.Unmarshal(rawExport, &env), "decode sanitized envelope")
	if !env.Sanitized || env.SchemaVersion != export.PortableSchemaVersion {
		t.Fatalf("unexpected envelope metadata: %+v", env)
	}

	importOut := mustRunCLI(t, home, nil, "thread", "import", "--file", exportPath, "--project", repoB, "--provider", "mock", "--json")
	var imported struct {
		ThreadID domain.ThreadID `json:"threadId"`
		Title    string          `json:"title"`
	}
	check.NoError(t, json.Unmarshal([]byte(importOut), &imported), "decode import json")
	if imported.ThreadID == "" || imported.ThreadID == started.Thread.ID {
		t.Fatalf("expected distinct imported thread ID, got %q (source %q)", imported.ThreadID, started.Thread.ID)
	}

	showOut := mustRunCLI(t, home, nil, "thread", "show", string(imported.ThreadID), "--json")
	var shown domain.ThreadProjection
	check.NoError(t, json.Unmarshal([]byte(showOut), &shown), "decode imported thread projection")
	if len(shown.ContextHandoffs) != 1 || shown.ContextHandoffs[0].History == nil || len(shown.ContextHandoffs[0].History.Messages) < 2 {
		t.Fatalf("expected imported handoff history, got %+v", shown.ContextHandoffs)
	}

	if _, _, err := runCLI(t, home, nil, "thread", "import", "--file", exportPath, "--project", repoB, "--provider", "mock"); err == nil || !strings.Contains(err.Error(), "already imported") {
		t.Fatalf("expected duplicate conflict error, got %v", err)
	}

	forcedOut := mustRunCLI(t, home, nil, "thread", "import", "--file", exportPath, "--project", repoB, "--provider", "mock", "--force", "--json")
	var forced struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}
	check.NoError(t, json.Unmarshal([]byte(forcedOut), &forced), "decode forced import json")
	if forced.ThreadID == "" || forced.ThreadID == imported.ThreadID {
		t.Fatalf("expected distinct thread ID on --force, got %q vs %q", forced.ThreadID, imported.ThreadID)
	}

	claudePath := filepath.Join(t.TempDir(), "claude.jsonl")
	claudeBody := `{"type":"summary","summary":"Claude Migration","sessionId":"claude-123"}` + "\n" +
		`{"type":"user","sessionId":"claude-123","message":{"role":"user","content":"Help debug flaky test"}}` + "\n" +
		`{"type":"assistant","sessionId":"claude-123","message":{"role":"assistant","content":[{"type":"text","text":"Check the race condition in worker.go."}]}}` + "\n"
	check.NoError(t, os.WriteFile(claudePath, []byte(claudeBody), 0o644), "write claude fixture")
	claudeOut := mustRunCLI(t, home, nil, "thread", "import", "--file", claudePath, "--from", "claude", "--project", repoB, "--provider", "mock", "--json")
	var claudeImported struct {
		ThreadID domain.ThreadID `json:"threadId"`
		Title    string          `json:"title"`
	}
	check.NoError(t, json.Unmarshal([]byte(claudeOut), &claudeImported), "decode claude import")
	if claudeImported.ThreadID == "" || claudeImported.Title != "Claude Migration" {
		t.Fatalf("unexpected claude import result: %+v", claudeImported)
	}

	openCodePath := filepath.Join(t.TempDir(), "opencode.json")
	openCodeBody := `{"info":{"id":"oc-99","title":"OpenCode Migration"},"messages":[{"info":{"role":"user"},"parts":[{"type":"text","text":"Explain cache invalidation"}]},{"info":{"role":"assistant"},"parts":[{"type":"text","text":"Invalidate on write."}]}]}`
	check.NoError(t, os.WriteFile(openCodePath, []byte(openCodeBody), 0o644), "write opencode fixture")
	openCodeOut := mustRunCLI(t, home, nil, "thread", "import", "--file", openCodePath, "--from", "opencode", "--project", repoB, "--provider", "mock", "--json")
	var openCodeImported struct {
		ThreadID domain.ThreadID `json:"threadId"`
		Title    string          `json:"title"`
	}
	check.NoError(t, json.Unmarshal([]byte(openCodeOut), &openCodeImported), "decode opencode import")
	if openCodeImported.ThreadID == "" || openCodeImported.Title != "OpenCode Migration" {
		t.Fatalf("unexpected opencode import result: %+v", openCodeImported)
	}

	sendOut := mustRunCLI(t, home, nil, "thread", "send", string(claudeImported.ThreadID), "What should we fix first?", "--json")
	if !strings.Contains(sendOut, "Continuing imported conversation cleanly.") {
		t.Fatalf("expected imported thread to be resumable on mock provider, got:\n%s", sendOut)
	}

	if _, _, err := runCLI(t, home, nil, "thread", "import", "--file", "file:///etc/hosts", "--project", repoB); err == nil || !strings.Contains(err.Error(), "unsupported URL scheme") {
		t.Fatalf("expected non-http scheme rejection, got %v", err)
	}
}

func TestCLIDoctorUnhealthyLiveProviderReloadAndDisabledProviderOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fake ACP agent")
	}
	homeDir := t.TempDir()
	binDir := t.TempDir()
	gitPath, err := exec.LookPath("git")
	check.NoError(t, err, "find git")
	check.NoError(t, os.Symlink(gitPath, filepath.Join(binDir, "git")), "symlink git into isolated PATH")
	t.Setenv("PATH", binDir)

	longErrPath := filepath.Join(t.TempDir(), "a-very-long-directory-name-exceeding-sixty-characters-for-doctor-error-check", "missing-acp-binary")
	cfg := config.DefaultConfig(homeDir)
	enabled := true
	cfg.Providers["broken-acp"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverACP,
		DisplayName: "Broken ACP",
		Enabled:     &enabled,
		Command:     longErrPath,
	}
	check.NoError(t, config.Save(cfg), "save initial config")

	serveTest(t, homeDir)

	docOut, _, docErr := runCLI(t, homeDir, nil, "doctor")
	if docErr == nil {
		t.Fatalf("expected doctor to exit non-zero when zero providers are available, got output:\n%s", docOut)
	}
	for _, want := range []string{
		longErrPath,
		"Unused Attachments: 0",
		"Unused Checkpoints: 0",
		"xocode provider install",
		"xocode provider add-acp",
	} {
		if !strings.Contains(docOut, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, docOut)
		}
	}
	for _, forbid := range []string{"VACUUM", "Orphan Refs", "Orphan refs", "Pruned outbox", "Pruned refs", "outbox=", "toolItems="} {
		if strings.Contains(docOut, forbid) {
			t.Fatalf("doctor output must not contain %q:\n%s", forbid, docOut)
		}
	}

	docJSON, _, docJSONErr := runCLI(t, homeDir, nil, "doctor", "--json")
	if docJSONErr == nil {
		t.Fatalf("expected doctor --json to exit non-zero when unhealthy, got:\n%s", docJSON)
	}
	var report app.DoctorReport
	check.NoError(t, json.Unmarshal([]byte(docJSON), &report), "decode doctor json")
	if report.Healthy {
		t.Fatalf("expected doctor JSON healthy=false, got %+v", report)
	}

	fakeACP := filepath.Join(t.TempDir(), "fake-acp")
	script := "#!/bin/sh\nwhile IFS= read -r line; do\n  case \"$line\" in\n    *'\"method\":\"initialize\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"fake-acp\",\"version\":\"1.0.0\"}}}\\n' ;;\n    *'\"method\":\"session/new\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"sess-1\"}}\\n' ;;\n  esac\ndone\n"
	check.NoError(t, os.WriteFile(fakeACP, []byte(script), 0o755), "write fake acp")

	_, addStderr, err := runCLI(t, homeDir, nil, "provider", "add-acp", "live-agent", "--command", fakeACP)
	check.NoError(t, err, "provider add-acp")
	if strings.Contains(addStderr, "xocode server restart") {
		t.Fatalf("provider add-acp should apply live without restart warning, got stderr: %q", addStderr)
	}

	statusOut := mustRunCLI(t, homeDir, nil, "provider", "status")
	if !strings.Contains(statusOut, "live-agent") || !strings.Contains(statusOut, "available") {
		t.Fatalf("expected live-agent available immediately without server restart, got:\n%s", statusOut)
	}

	_, disableStderr, err := runCLI(t, homeDir, nil, "provider", "disable", "claude")
	check.NoError(t, err, "provider disable claude")
	if strings.Contains(disableStderr, "xocode server restart") {
		t.Fatalf("provider disable should apply live without restart warning, got stderr: %q", disableStderr)
	}

	listOut := mustRunCLI(t, homeDir, nil, "provider", "list")
	if !strings.Contains(listOut, "claude") || !strings.Contains(listOut, "disabled") {
		t.Fatalf("expected disabled claude in provider list output, got:\n%s", listOut)
	}

	statusAfterDisable := mustRunCLI(t, homeDir, nil, "provider", "status")
	if !strings.Contains(statusAfterDisable, "claude") || !strings.Contains(statusAfterDisable, "disabled") {
		t.Fatalf("expected disabled claude in provider status output, got:\n%s", statusAfterDisable)
	}

	_, dbStderr, err := runCLI(t, homeDir, nil, "config", "set", "db_path", filepath.Join(homeDir, "next.db"))
	check.NoError(t, err, "config set db_path")
	if !strings.Contains(dbStderr, "xocode server restart") {
		t.Fatalf("expected db_path change to print restart warning, got stderr: %q", dbStderr)
	}
}

func TestCLIConfigInitPreservesAutomaticProviderFallback(t *testing.T) {
	binDir := t.TempDir()
	gitPath, err := exec.LookPath("git")
	check.NoError(t, err, "find git")
	check.NoError(t, os.Symlink(gitPath, filepath.Join(binDir, filepath.Base(gitPath))), "symlink git")
	t.Setenv("PATH", binDir)

	assertFallback := func(t *testing.T, home string) {
		t.Helper()
		cfg, err := config.LoadFromDir(home)
		check.NoError(t, err, "LoadFromDir")
		if cfg.Explicit.Provider || cfg.HasExplicitDefaultProvider() {
			t.Fatalf("expected Explicit.Provider=false after config init, got %+v", cfg.Explicit)
		}
		a, err := app.Open(context.Background(), app.WithHomeDir(home), app.WithExtraAdapters(mock.New(mock.WithInstanceID("codex"))))
		check.NoError(t, err, "app.Open")
		defer func() { _ = a.Close(context.Background()) }()
		sel, err := a.ResolveModelSelection(nil, "", "")
		check.NoError(t, err, "ResolveModelSelection")
		if sel.InstanceID != "codex" {
			t.Fatalf("expected automatic fallback to codex after config init, got %+v", sel)
		}
	}

	offlineHome := t.TempDir()
	mustRunCLI(t, offlineHome, nil, "config", "init")
	assertFallback(t, offlineHome)

	onlineHome := t.TempDir()
	srv := serveTest(t, onlineHome, app.WithDisableCheckpoints(true))
	mustRunCLI(t, onlineHome, nil, "config", "init")
	mustRunCLI(t, onlineHome, nil, "config", "set", "defaults.theme", "dark")
	check.NoError(t, srv.Close(), "stop server")
	assertFallback(t, onlineHome)

	mustRunCLI(t, onlineHome, nil, "config", "set", "defaults.provider", "claude")
	explicitCfg, err := config.LoadFromDir(onlineHome)
	check.NoError(t, err, "LoadFromDir after explicit provider set")
	if !explicitCfg.Explicit.Provider || !explicitCfg.HasExplicitDefaultProvider() {
		t.Fatalf("expected Explicit.Provider=true after config set defaults.provider claude, got %+v", explicitCfg.Explicit)
	}
}

func TestRootContinueResumeAndThreadOpen(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	repoWithThreads := newCLIRepo(t, "resume-repo")
	emptyRepo := newCLIRepo(t, "empty-repo")

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"first reply"}})
	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"second reply"}})
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	defer srv.Close()

	startThread := func(title string) domain.AppThread {
		t.Helper()
		out := mustRunCLI(t, home, nil, "thread", "start", "hello "+title, "--project", repoWithThreads, "--provider", "mock", "--title", title, "--json")
		var res struct {
			Thread domain.AppThread `json:"thread"`
		}
		check.NoError(t, json.Unmarshal([]byte(out), &res), "parse thread start json")
		return res.Thread
	}

	first := startThread("First Thread")
	time.Sleep(15 * time.Millisecond)
	second := startThread("Second Thread")

	runTUI := func(interactive bool, args ...string) (cli.TUIRequest, bool, error) {
		var got cli.TUIRequest
		called := false
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return interactive }),
			cli.WithTUIRunner(func(_ context.Context, req cli.TUIRequest) error {
				called = true
				got = req
				return nil
			}),
		)
		root.SetArgs(append([]string{"--home", home}, args...))
		err := root.ExecuteContext(context.Background())
		return got, called, err
	}

	t.Run("continue resumes most recently updated thread", func(t *testing.T) {
		for _, flag := range []string{"-c", "--continue"} {
			req, called, err := runTUI(true, flag, repoWithThreads)
			check.NoError(t, err, "xocode "+flag)
			if !called {
				t.Fatalf("expected TUI runner to be called for %s", flag)
			}
			if req.InitialThread != second.ID {
				t.Fatalf("%s InitialThread = %q, want %q", flag, req.InitialThread, second.ID)
			}
			if req.InitialProject != second.ProjectID {
				t.Fatalf("%s InitialProject = %q, want %q", flag, req.InitialProject, second.ProjectID)
			}
			if req.OpenThreadPicker {
				t.Fatalf("%s expected OpenThreadPicker=false", flag)
			}
		}
	})

	t.Run("continue prefers most recently updated thread over older pinned thread", func(t *testing.T) {
		ctx := context.Background()
		backend := remoteBackend(t, ctx, home)
		pinned, err := backend.Dispatch(ctx, domain.ThreadPinSetCommand{
			BaseCommand: domain.NewBaseCommand(first.ID, domain.CmdThreadPinSet),
			Pinned:      true,
		})
		check.NoError(t, err, "pin older thread")
		if pinned.Thread.PinnedAt == nil {
			t.Fatalf("expected %s to be pinned", first.ID)
		}

		time.Sleep(15 * time.Millisecond)
		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"third reply"}})
		mustRunCLI(t, home, nil, "thread", "send", string(second.ID), "follow up")

		for _, flag := range []string{"-c", "--continue"} {
			req, called, err := runTUI(true, flag, repoWithThreads)
			check.NoError(t, err, "xocode "+flag+" with pinned older thread")
			if !called {
				t.Fatalf("expected TUI runner to be called for %s", flag)
			}
			if req.InitialThread != second.ID {
				t.Fatalf("%s InitialThread = %q, want newer unpinned %q (not older pinned %q)", flag, req.InitialThread, second.ID, first.ID)
			}
			if req.InitialProject != second.ProjectID {
				t.Fatalf("%s InitialProject = %q, want %q", flag, req.InitialProject, second.ProjectID)
			}
			if req.OpenThreadPicker {
				t.Fatalf("%s expected OpenThreadPicker=false", flag)
			}
		}
	})

	t.Run("continue with no threads falls back to home draft mode", func(t *testing.T) {
		req, called, err := runTUI(true, "-c", emptyRepo)
		check.NoError(t, err, "xocode -c emptyRepo")
		if !called {
			t.Fatalf("expected TUI runner to be called")
		}
		if req.InitialProject == "" {
			t.Fatalf("expected InitialProject to be set for emptyRepo")
		}
		if req.InitialThread != "" {
			t.Fatalf("expected empty InitialThread for emptyRepo, got %q", req.InitialThread)
		}
		if req.OpenThreadPicker {
			t.Fatalf("expected OpenThreadPicker=false")
		}
	})

	t.Run("resume with thread ID supports space and equals forms", func(t *testing.T) {
		cases := [][]string{
			{"-r", string(first.ID)},
			{"-r=" + string(first.ID)},
			{"--resume", string(first.ID)},
			{"--resume=" + string(first.ID)},
		}
		for _, args := range cases {
			req, called, err := runTUI(true, args...)
			check.NoError(t, err, fmt.Sprintf("xocode %v", args))
			if !called {
				t.Fatalf("expected TUI runner to be called for %v", args)
			}
			if req.InitialThread != first.ID {
				t.Fatalf("%v InitialThread = %q, want %q", args, req.InitialThread, first.ID)
			}
			if req.InitialProject != first.ProjectID {
				t.Fatalf("%v InitialProject = %q, want %q", args, req.InitialProject, first.ProjectID)
			}
			if req.OpenThreadPicker {
				t.Fatalf("%v expected OpenThreadPicker=false", args)
			}
		}
	})

	t.Run("bare resume opens thread picker without misparsing path as thread ID", func(t *testing.T) {
		for _, args := range [][]string{{"-r"}, {"--resume"}, {"-r", repoWithThreads}, {"--resume", repoWithThreads}} {
			req, called, err := runTUI(true, args...)
			check.NoError(t, err, fmt.Sprintf("xocode %v", args))
			if !called {
				t.Fatalf("expected TUI runner to be called for %v", args)
			}
			if !req.OpenThreadPicker {
				t.Fatalf("%v expected OpenThreadPicker=true", args)
			}
			if req.InitialThread != "" {
				t.Fatalf("%v expected empty InitialThread, got %q", args, req.InitialThread)
			}
			if len(args) == 2 && req.InitialProject != first.ProjectID {
				t.Fatalf("%v InitialProject = %q, want %q", args, req.InitialProject, first.ProjectID)
			}
		}
	})

	t.Run("conflicting continue and resume flags are rejected", func(t *testing.T) {
		for _, args := range [][]string{{"-c", "-r"}, {"--continue", "--resume=" + string(first.ID)}, {"-c", "-r", string(first.ID)}} {
			_, called, err := runTUI(true, args...)
			if err == nil {
				t.Fatalf("expected error for conflicting flags %v", args)
			}
			if called {
				t.Fatalf("expected TUI runner not to be called for %v", args)
			}
			if !strings.Contains(err.Error(), "--continue") || !strings.Contains(err.Error(), "--resume") {
				t.Fatalf("unexpected conflict error for %v: %v", args, err)
			}
		}
	})

	t.Run("unknown thread ID fails cleanly for resume and thread open", func(t *testing.T) {
		for _, args := range [][]string{
			{"-r", "thr_missing_123"},
			{"-r=thr_missing_123"},
			{"-r=picker"},
			{"--resume=picker"},
			{"thread", "open", "thr_missing_123"},
		} {
			_, called, err := runTUI(true, args...)
			if !errors.Is(err, orchestrator.ErrThreadNotFound) {
				t.Fatalf("%v expected ErrThreadNotFound, got %v", args, err)
			}
			if called {
				t.Fatalf("expected TUI runner not to be called for %v", args)
			}
		}
	})

	t.Run("root help renders resume flag cleanly", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(cli.WithStreams(&stdout, &stderr))
		root.SetArgs([]string{"--help"})
		check.NoError(t, root.ExecuteContext(context.Background()), "xocode --help")
		help := stdout.String()
		if !strings.Contains(help, "--resume") {
			t.Fatalf("expected --resume in help output:\n%s", help)
		}
		if strings.ContainsRune(help, '\x00') {
			t.Fatalf("unexpected NUL byte in help output:\n%q", help)
		}
	})

	t.Run("thread open launches TUI into target thread and requires TTY", func(t *testing.T) {
		req, called, err := runTUI(true, "thread", "open", string(first.ID))
		check.NoError(t, err, "xocode thread open")
		if !called {
			t.Fatalf("expected TUI runner to be called")
		}
		if req.InitialThread != first.ID || req.InitialProject != first.ProjectID {
			t.Fatalf("thread open got thread=%q project=%q, want thread=%q project=%q",
				req.InitialThread, req.InitialProject, first.ID, first.ProjectID)
		}
		if req.OpenThreadPicker {
			t.Fatalf("expected OpenThreadPicker=false for thread open")
		}

		_, called, err = runTUI(false, "thread", "open", string(first.ID))
		if err == nil || !strings.Contains(err.Error(), "terminal") {
			t.Fatalf("expected non-TTY error for thread open, got %v", err)
		}
		if called {
			t.Fatalf("expected TUI runner not to be called when non-TTY")
		}
	})
}

func TestConfigSetTUILeaderKeyAndSendShortcut(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	mustRunCLI(t, home, nil, "config", "set", "tui.leader_key", "ctrl+a")
	mustRunCLI(t, home, nil, "config", "set", "tui.send_shortcut", "ctrl+enter")
	mustRunCLI(t, home, nil, "config", "set", "tui.tool_call_visibility", "zen")

	showOut := mustRunCLI(t, home, nil, "config", "show")
	if !strings.Contains(showOut, "Leader Key:         ctrl+a") ||
		!strings.Contains(showOut, "Send Shortcut:      ctrl+enter") ||
		!strings.Contains(showOut, "Tool Visibility:    zen") {
		t.Fatalf("unexpected config show output:\n%s", showOut)
	}

	mustRunCLI(t, home, nil, "config", "set", "tui.tool_call_visibility", "default")
	resetOut := mustRunCLI(t, home, nil, "config", "show")
	if !strings.Contains(resetOut, "Tool Visibility:    show_all") {
		t.Fatalf("expected default tool_call_visibility after reset:\n%s", resetOut)
	}

	if _, _, err := runCLI(t, home, nil, "config", "set", "tui.send_shortcut", "alt+enter"); err == nil || !strings.Contains(err.Error(), "tui.send_shortcut") {
		t.Fatalf("expected invalid tui.send_shortcut error, got %v", err)
	}
	if _, _, err := runCLI(t, home, nil, "config", "set", "tui.leader_key", "ctrl+x y"); err == nil || !strings.Contains(err.Error(), "tui.leader_key") {
		t.Fatalf("expected invalid tui.leader_key error, got %v", err)
	}
	if _, _, err := runCLI(t, home, nil, "config", "set", "tui.tool_call_visibility", "quiet"); err == nil || !strings.Contains(err.Error(), "tui.tool_call_visibility") {
		t.Fatalf("expected invalid tui.tool_call_visibility error, got %v", err)
	}
}

func TestPullRequestMergeStackAndRebaseStack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	gitOut := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	home, bin := t.TempDir(), t.TempDir()
	gitRoot := t.TempDir()
	bareRemote := filepath.Join(gitRoot, "origin.git")
	execGit(t, gitRoot, "init", "--bare", bareRemote)
	execGit(t, bareRemote, "symbolic-ref", "HEAD", "refs/heads/main")

	seed := filepath.Join(gitRoot, "seed")
	execGit(t, gitRoot, "clone", bareRemote, seed)
	execGit(t, seed, "config", "user.name", "Test")
	execGit(t, seed, "config", "user.email", "test@example.com")
	execGit(t, seed, "checkout", "-b", "main")
	check.NoError(t, os.WriteFile(filepath.Join(seed, "base.txt"), []byte("v1\n"), 0o644), "write base")
	execGit(t, seed, "add", "base.txt")
	execGit(t, seed, "commit", "-m", "initial")
	execGit(t, seed, "push", "-u", "origin", "main")

	execGit(t, seed, "checkout", "-b", "feat-1", "main")
	check.NoError(t, os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("l1\n"), 0o644), "write f1")
	execGit(t, seed, "add", "f1.txt")
	execGit(t, seed, "commit", "-m", "feat-1")
	execGit(t, seed, "push", "-u", "origin", "feat-1")
	sha1 := gitOut(seed, "rev-parse", "HEAD")

	execGit(t, seed, "checkout", "-b", "feat-2", "feat-1")
	check.NoError(t, os.WriteFile(filepath.Join(seed, "f2.txt"), []byte("l2\n"), 0o644), "write f2")
	execGit(t, seed, "add", "f2.txt")
	execGit(t, seed, "commit", "-m", "feat-2")
	execGit(t, seed, "push", "-u", "origin", "feat-2")
	sha2 := gitOut(seed, "rev-parse", "HEAD")

	execGit(t, seed, "checkout", "main")
	check.NoError(t, os.WriteFile(filepath.Join(seed, "upstream.txt"), []byte("up\n"), 0o644), "write upstream")
	execGit(t, seed, "add", "upstream.txt")
	execGit(t, seed, "commit", "-m", "advance main")
	execGit(t, seed, "push", "origin", "main")

	repo := filepath.Join(gitRoot, "local")
	execGit(t, gitRoot, "clone", bareRemote, repo)
	execGit(t, repo, "remote", "set-url", "origin", "https://github.com/example/repo.git")
	execGit(t, repo, "config", "url."+bareRemote+".insteadOf", "https://github.com/example/repo.git")
	beforeHead := gitOut(repo, "rev-parse", "HEAD")

	logFile := filepath.Join(bin, "gh.log")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_LOG", logFile)
	t.Setenv("SHA1", sha1)
	t.Setenv("SHA2", sha2)
	check.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
echo "$@" >> "$GH_LOG"
case "$1 $2" in
"pr list")
  case "$*" in
  *"--state merged"*) echo '[]' ;;
  *) echo '[{"number":1,"title":"Layer 1","url":"https://github.com/example/repo/pull/1","headRefName":"feat-1","baseRefName":"main","state":"OPEN"},{"number":2,"title":"Layer 2","url":"https://github.com/example/repo/pull/2","headRefName":"feat-2","baseRefName":"feat-1","state":"OPEN"}]' ;;
  esac
  ;;
"pr view")
  case "$3" in
  *pull/1|1) printf '{"number":1,"title":"Layer 1","url":"https://github.com/example/repo/pull/1","headRefName":"feat-1","baseRefName":"main","headRefOid":"%s","state":"OPEN"}\n' "$SHA1" ;;
  *pull/2|2) printf '{"number":2,"title":"Layer 2","url":"https://github.com/example/repo/pull/2","headRefName":"feat-2","baseRefName":"feat-1","headRefOid":"%s","state":"OPEN"}\n' "$SHA2" ;;
  *) echo "unknown pr $3" >&2; exit 1 ;;
  esac
  ;;
"api graphql")
  printf '{"data":{"viewer":{"login":"tester"},"repository":{"n0":{"number":1,"title":"Layer 1","url":"https://github.com/example/repo/pull/1","headRefName":"feat-1","baseRefName":"main","headRefOid":"%s","state":"OPEN"}}}}\n' "$SHA1"
  ;;
"pr edit") exit 0 ;;
"pr merge") exit 0 ;;
*) echo "unexpected command $*" >&2; exit 1 ;;
esac
`), 0o700), "install fake gh")

	serveTest(t, home)
	mustRunCLI(t, home, nil, "project", "add", repo)

	if _, _, err := runCLI(t, home, nil, "pr", "merge-stack", "2", "--project", repo); err == nil || !strings.Contains(err.Error(), "--head-sha") {
		t.Fatalf("expected missing --head-sha error for merge-stack, got %v", err)
	}
	if _, _, err := runCLI(t, home, nil, "pr", "rebase-stack", "2", "--project", repo); err == nil || !strings.Contains(err.Error(), "--head-sha") {
		t.Fatalf("expected missing --head-sha error for rebase-stack, got %v", err)
	}

	mustRunCLI(t, home, nil, "pr", "update", "2", "--project", repo, "--base", "main")
	rawLog, err := os.ReadFile(logFile)
	check.NoError(t, err, "read gh log")
	if !strings.Contains(string(rawLog), "pr edit https://github.com/example/repo/pull/2 --base main") {
		t.Fatalf("expected gh pr edit --base main, got:\n%s", rawLog)
	}

	outRebase := mustRunCLI(t, home, nil, "pr", "rebase-stack", "2", "--project", repo, "--head-sha", sha2, "--json")
	var rebaseRes forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(outRebase), &rebaseRes), "decode rebase-stack json")
	if rebaseRes.Outcome != "rebased" || len(rebaseRes.StackSteps) != 2 {
		t.Fatalf("unexpected rebase-stack result: %+v", rebaseRes)
	}
	if rebaseRes.StackSteps[0].Status != forge.StackStepCompleted || rebaseRes.StackSteps[1].Status != forge.StackStepCompleted {
		t.Fatalf("unexpected rebase-stack steps: %+v", rebaseRes.StackSteps)
	}
	if gotHead := gitOut(repo, "rev-parse", "HEAD"); gotHead != beforeHead {
		t.Fatalf("local checkout HEAD changed from %s to %s", beforeHead, gotHead)
	}
	remoteMain := gitOut(bareRemote, "rev-parse", "refs/heads/main")
	remoteF1 := gitOut(bareRemote, "rev-parse", "refs/heads/feat-1")
	remoteF2 := gitOut(bareRemote, "rev-parse", "refs/heads/feat-2")
	execGit(t, bareRemote, "merge-base", "--is-ancestor", remoteMain, remoteF1)
	execGit(t, bareRemote, "merge-base", "--is-ancestor", remoteF1, remoteF2)

	outJSON := mustRunCLI(t, home, nil, "pr", "merge-stack", "2", "--project", repo, "--head-sha", sha2, "--method", "squash", "--json")
	var res forge.PRResult
	check.NoError(t, json.Unmarshal([]byte(outJSON), &res), "decode merge-stack json")
	if res.Outcome != "merged" || len(res.StackSteps) != 2 {
		t.Fatalf("unexpected merge-stack result: %+v", res)
	}
	if res.StackSteps[0].Number != 1 || res.StackSteps[0].Status != forge.StackStepCompleted ||
		res.StackSteps[1].Number != 2 || res.StackSteps[1].Status != forge.StackStepCompleted || res.StackSteps[1].Retargeted != "main" {
		t.Fatalf("unexpected stack steps: %+v", res.StackSteps)
	}

	outText := mustRunCLI(t, home, nil, "pr", "merge-stack", "2", "--project", repo, "--head-sha", sha2, "--auto")
	if !strings.Contains(outText, "#1") || !strings.Contains(outText, "auto-merge enabled") || !strings.Contains(outText, "waiting for #1 to merge") {
		t.Fatalf("unexpected merge-stack --auto text output:\n%s", outText)
	}
}

func TestCheckpointFilesOnlyRollbackAndRedoCLI(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "files-only-redo")
	caps := mock.DefaultCapabilities()
	caps.Threads.CanRollbackThread = false
	caps.Checkpointing.ProviderCanRollbackConversation = false
	mockAdapter := mock.New(mock.WithInstanceID("mock"), mock.WithCapabilities(caps))
	adapters := []provider.ProviderAdapter{mockAdapter}

	if _, _, err := runCLI(t, homeDir, adapters, "checkpoint", "rollback", "thr_1", "0", "--files-only", "--no-files"); err == nil {
		t.Fatal("expected error when combining --files-only and --no-files")
	}

	mockAdapter.EnqueueScript(
		mock.TurnScript{TextDeltas: []string{"First."}},
		mock.TurnScript{TextDeltas: []string{"Second."}},
	)
	started := mustRunCLI(t, homeDir, adapters, "thread", "start", "first", "--project", repoDir, "--provider", "mock", "--model", "mock-1", "--worktree")
	threadID := strings.Fields(started)[1]
	wtPath := showThread(t, homeDir, adapters, threadID).Thread.WorktreePath
	check.NoError(t, os.WriteFile(filepath.Join(wtPath, "README.md"), []byte("v2\n"), 0o644), "write v2")
	mustRunCLI(t, homeDir, adapters, "thread", "send", threadID, "second")

	rbOut := mustRunCLI(t, homeDir, adapters, "checkpoint", "rollback", threadID, "1", "--files-only")
	if !strings.Contains(rbOut, "Restored files for thread") {
		t.Fatalf("expected rollback output to confirm restoring files, got %q", rbOut)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("README.md should have been removed when restoring checkpoint 1, stat err=%v", err)
	}
	if proj := showThread(t, homeDir, adapters, threadID); proj.Runs[1].Status != domain.RunStatusCompleted {
		t.Fatalf("files-only rollback should keep run 2 completed, got %s", proj.Runs[1].Status)
	}

	redoOut := mustRunCLI(t, homeDir, adapters, "checkpoint", "redo", threadID)
	if !strings.Contains(redoOut, "Redid rollback for thread") {
		t.Fatalf("expected redo output to confirm redo, got %q", redoOut)
	}
	got, err := os.ReadFile(filepath.Join(wtPath, "README.md"))
	check.NoError(t, err, "read README.md after redo")
	if string(got) != "v2\n" {
		t.Fatalf("README.md after redo = %q, want v2", string(got))
	}

	if _, _, err := runCLI(t, homeDir, adapters, "checkpoint", "redo", threadID); err == nil {
		t.Fatal("expected second checkpoint redo without snapshot to fail")
	}
}

func TestConfigShowExpandedSectionsAndConfigSetRegistryParity(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	mustRunCLI(t, homeDir, nil, "config", "set", "server.port", "8420")
	mustRunCLI(t, homeDir, nil, "config", "set", "diagnostics.keep_awake", "false")

	showJSON := mustRunCLI(t, homeDir, nil, "--json", "config", "show")
	var payload struct {
		NewWorktreesStartFromOrigin bool                         `json:"newWorktreesStartFromOrigin"`
		WorktreeCleanup             config.WorktreeCleanupConfig `json:"worktreeCleanup"`
		Server                      config.ServerConfig          `json:"server"`
		Diagnostics                 config.DiagnosticsConfig     `json:"diagnostics"`
	}
	check.NoError(t, json.Unmarshal([]byte(showJSON), &payload), "unmarshal config show json")
	if payload.Server.Port != 8420 {
		t.Fatalf("expected server.port=8420 in config show json, got %+v", payload.Server)
	}
	if payload.Diagnostics.KeepAwake == nil || *payload.Diagnostics.KeepAwake {
		t.Fatalf("expected diagnostics.keep_awake=false in config show json, got %+v", payload.Diagnostics)
	}
	if !strings.Contains(showJSON, `"newWorktreesStartFromOrigin"`) || !strings.Contains(showJSON, `"worktreeCleanup"`) {
		t.Fatalf("expected newWorktreesStartFromOrigin and worktreeCleanup keys in config show json:\n%s", showJSON)
	}

	showText := mustRunCLI(t, homeDir, nil, "config", "show")
	for _, want := range []string{
		"Start From Origin:",
		"Worktree Cleanup:",
		"Server:",
		"Port:          8420",
		"Diagnostics:",
		"Keep Awake:                  false",
	} {
		if !strings.Contains(showText, want) {
			t.Fatalf("expected %q in config show text output:\n%s", want, showText)
		}
	}

	// Verify config set --help and unknown-key error list the exact same supported keys.
	helpOut := mustRunCLI(t, homeDir, nil, "config", "set", "--help")
	_, _, unknownErr := runCLI(t, homeDir, nil, "config", "set", "not.a.real.key", "1")
	if unknownErr == nil {
		t.Fatal("expected error for unknown config key")
	}
	errMsg := unknownErr.Error()
	const helpMarker = "Supported keys:"
	_, afterHelp, ok := strings.Cut(helpOut, helpMarker)
	if !ok {
		t.Fatalf("expected %q in config set --help:\n%s", helpMarker, helpOut)
	}
	beforeUsage, _, _ := strings.Cut(afterHelp, "\n\nUsage:")
	rawHelpKeys := strings.Split(beforeUsage, ",")
	if len(rawHelpKeys) == 0 {
		t.Fatalf("parsed zero keys from config set --help:\n%s", helpOut)
	}
	for _, raw := range rawHelpKeys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if !strings.Contains(errMsg, key) {
			t.Fatalf("unknown-key error omitted key %q listed in --help:\nerr: %s", key, errMsg)
		}
	}
}

func TestProviderAddACPRejectsKeyValueInEnvFlag(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	_, _, err := runCLI(t, homeDir, nil, "provider", "add-acp", "my-agent", "--command", "echo", "--env", "FOO=bar")
	if err == nil {
		t.Fatal("expected actionable error when passing KEY=VALUE to --env on provider add-acp")
	}
	if !strings.Contains(err.Error(), "--agent-env") {
		t.Fatalf("expected error to direct user to --agent-env, got: %v", err)
	}
}

func TestThreadTagAndListTagFilters(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	projectDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}
	mustRunCLI(t, homeDir, adapters, "project", "add", projectDir, "--title", "tag-proj")

	startThread := func(title string) domain.ThreadID {
		out := mustRunCLI(t, homeDir, adapters, "--json", "thread", "start", "--project", projectDir, "--provider", "mock", "--title", title)
		var resp struct {
			Thread domain.AppThread `json:"thread"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("unmarshal thread start: %v\n%s", err, out)
		}
		return resp.Thread.ID
	}

	autoID := startThread("Auto CI Thread")
	manualID := startThread("Manual Work Thread")

	tagOut := mustRunCLI(t, homeDir, adapters, "thread", "tag", string(autoID), "  auto  ", "ci", "auto")
	if !strings.Contains(tagOut, "auto, ci") {
		t.Fatalf("expected normalized tags output, got:\n%s", tagOut)
	}

	showOut := mustRunCLI(t, homeDir, adapters, "thread", "show", string(autoID))
	if !strings.Contains(showOut, "Tags:        auto, ci") {
		t.Fatalf("expected Tags line in thread show output, got:\n%s", showOut)
	}

	mustRunCLI(t, homeDir, adapters, "thread", "tag", string(manualID), "--add", "manual")
	mustRunCLI(t, homeDir, adapters, "thread", "tag", string(autoID), "--remove", "ci", "--add", "nightly")

	onlyAutoTable := mustRunCLI(t, homeDir, adapters, "thread", "list", "--tag", "auto")
	if !strings.Contains(onlyAutoTable, "TAGS") || !strings.Contains(onlyAutoTable, "auto, nightly") {
		t.Fatalf("expected TAGS column with 'auto, nightly' in thread list table, got:\n%s", onlyAutoTable)
	}

	untaggedID := startThread("Untagged Thread")
	allTable := mustRunCLI(t, homeDir, adapters, "thread", "list")
	if !strings.Contains(allTable, "TAGS") || !strings.Contains(allTable, "auto, nightly") || !strings.Contains(allTable, string(untaggedID)) {
		t.Fatalf("expected TAGS column and untagged thread in thread list table, got:\n%s", allTable)
	}

	onlyAutoJSON := mustRunCLI(t, homeDir, adapters, "--json", "thread", "list", "--tag", "auto")
	var onlyAuto []domain.ThreadShell
	if err := json.Unmarshal([]byte(onlyAutoJSON), &onlyAuto); err != nil {
		t.Fatalf("unmarshal thread list --tag: %v\n%s", err, onlyAutoJSON)
	}
	if len(onlyAuto) != 1 || onlyAuto[0].ID != autoID || !slices.Equal(onlyAuto[0].Tags, []string{"auto", "nightly"}) {
		t.Fatalf("thread list --tag auto = %+v, want only %s with [auto nightly]", onlyAuto, autoID)
	}

	hideAutoJSON := mustRunCLI(t, homeDir, adapters, "--json", "thread", "list", "--hide-tag", "auto")
	var hideAuto []domain.ThreadShell
	if err := json.Unmarshal([]byte(hideAutoJSON), &hideAuto); err != nil {
		t.Fatalf("unmarshal thread list --hide-tag: %v\n%s", err, hideAutoJSON)
	}
	if len(hideAuto) != 2 {
		t.Fatalf("thread list --hide-tag auto = %+v, want 2 visible threads (%s and %s)", hideAuto, manualID, untaggedID)
	}

	archivedOtherID := startThread("Archived Other Thread")
	mustRunCLI(t, homeDir, adapters, "thread", "archive", string(archivedOtherID))

	ctx := context.Background()
	a, err := app.Open(ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(adapters...))
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	projects, err := a.ListProjects(ctx)
	if err != nil || len(projects) == 0 {
		_ = a.Close(ctx)
		t.Fatalf("ListProjects: %v (%d)", err, len(projects))
	}
	childID := domain.NewThreadID()
	subRel := domain.ThreadRelationshipSubagent
	if _, err := a.Apply(ctx, domain.ThreadCreateCommand{
		BaseCommand:     domain.NewBaseCommand(childID, domain.CmdThreadCreate),
		ProjectID:       projects[0].ID,
		Title:           "Active Child Of Archived Auto Parent",
		ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Lineage: &domain.ThreadLineage{
			ParentThreadID:       &autoID,
			RelationshipToParent: &subRel,
			RootThreadID:         autoID,
		},
		CreationSource: domain.CreationSourceCLI,
	}); err != nil {
		_ = a.Close(ctx)
		t.Fatalf("apply child thread create: %v", err)
	}
	_ = a.Close(ctx)

	mustRunCLI(t, homeDir, adapters, "thread", "archive", string(autoID))

	hideArchivedParentJSON := mustRunCLI(t, homeDir, adapters, "--json", "thread", "list", "--hide-tag", "auto")
	var hideArchivedParent []domain.ThreadShell
	if err := json.Unmarshal([]byte(hideArchivedParentJSON), &hideArchivedParent); err != nil {
		t.Fatalf("unmarshal thread list --hide-tag with archived parent: %v\n%s", err, hideArchivedParentJSON)
	}
	for _, s := range hideArchivedParent {
		if s.ID == autoID || s.ID == childID || s.ID == archivedOtherID {
			t.Fatalf("thread list --hide-tag auto unexpectedly included %s (%s): %+v", s.ID, s.Title, hideArchivedParent)
		}
	}
	if len(hideArchivedParent) != 2 {
		t.Fatalf("thread list --hide-tag auto after archiving parent = %+v, want only %s and %s", hideArchivedParent, manualID, untaggedID)
	}

	mustRunCLI(t, homeDir, adapters, "thread", "tag", string(autoID), "--clear")
	clearedJSON := mustRunCLI(t, homeDir, adapters, "--json", "thread", "list", "--tag", "auto")
	var cleared []domain.ThreadShell
	if err := json.Unmarshal([]byte(clearedJSON), &cleared); err != nil {
		t.Fatalf("unmarshal cleared thread list: %v\n%s", err, clearedJSON)
	}
	if len(cleared) != 0 {
		t.Fatalf("expected no threads with tag auto after --clear, got %+v", cleared)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "thread", "tag", string(autoID), "bad\ntag"); err == nil {
		t.Fatal("expected error for multi-line tag")
	}
	if _, _, err := runCLI(t, homeDir, adapters, "thread", "tag", string(autoID), strings.Repeat("x", domain.MaxThreadTagLength+1)); err == nil {
		t.Fatal("expected error for over-64-char tag")
	}
}

func TestCLIConfigGetAndSetFallbackAndModelVisibility(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	mustRunCLI(t, homeDir, nil, "config", "set", "defaults.fallback_provider", "codex")
	mustRunCLI(t, homeDir, nil, "config", "set", "defaults.fallback_model", "mock-backup")
	mustRunCLI(t, homeDir, nil, "config", "set", "providers.claude.hidden_models", "legacy-1, legacy-2, legacy-1")
	mustRunCLI(t, homeDir, nil, "config", "set", "providers.claude.model_order", "mock-first,mock-second")

	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "defaults.fallback_provider")); got != "codex" {
		t.Fatalf("config get defaults.fallback_provider = %q, want codex", got)
	}
	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "fallback_model")); got != "mock-backup" {
		t.Fatalf("config get fallback_model = %q, want mock-backup", got)
	}
	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "providers.claude.hidden_models")); got != "legacy-1,legacy-2" {
		t.Fatalf("config get providers.claude.hidden_models = %q, want legacy-1,legacy-2", got)
	}
	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "providers.claude.model_order")); got != "mock-first,mock-second" {
		t.Fatalf("config get providers.claude.model_order = %q, want mock-first,mock-second", got)
	}

	jsonOut := mustRunCLI(t, homeDir, nil, "config", "get", "providers.claude.hidden_models", "--json")
	var payload struct {
		Key   string   `json:"key"`
		Value []string `json:"value"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
		t.Fatalf("unmarshal config get --json: %v\n%s", err, jsonOut)
	}
	if payload.Key != "providers.claude.hidden_models" || !slices.Equal(payload.Value, []string{"legacy-1", "legacy-2"}) {
		t.Fatalf("unexpected config get --json payload: %+v", payload)
	}

	showOut := mustRunCLI(t, homeDir, nil, "config", "show")
	if !strings.Contains(showOut, "Fallback Provider:  codex") || !strings.Contains(showOut, "Fallback Model:     mock-backup") {
		t.Fatalf("expected fallback defaults in config show:\n%s", showOut)
	}
	if !strings.Contains(showOut, "claude visibility:") || !strings.Contains(showOut, "hidden_models=legacy-1,legacy-2") || !strings.Contains(showOut, "model_order=mock-first,mock-second") {
		t.Fatalf("expected provider visibility rules in config show:\n%s", showOut)
	}

	mustRunCLI(t, homeDir, nil, "config", "set", "defaults.fallback_provider", "")
	mustRunCLI(t, homeDir, nil, "config", "set", "providers.claude.hidden_models", "")
	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "defaults.fallback_provider")); got != "" {
		t.Fatalf("expected cleared fallback_provider, got %q", got)
	}
	if got := strings.TrimSpace(mustRunCLI(t, homeDir, nil, "config", "get", "providers.claude.hidden_models")); got != "" {
		t.Fatalf("expected cleared hidden_models, got %q", got)
	}
}

func TestCLIConfigGetParityWithSupportedKeysAndCompletion(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	mustRunCLI(t, homeDir, nil, "config", "init")

	items, _, _ := runComplete(t, homeDir, "config", "get", "")
	getCandidates := completionValues(items)
	if len(getCandidates) == 0 {
		t.Fatal("expected non-empty config get completion candidates")
	}

	// Verify previously rejected key families and read-only keys are present and readable.
	requiredKeys := []string{
		"settlement.after_days",
		"settlement.settle_on_pull_request_terminal",
		"settlement.keep_threads_with_pull_requests",
		"compaction.auto_compact_tokens",
		"compaction.idle_mode",
		"compaction.idle_lead_seconds",
		"compaction.handoff_token_cap",
		"notifications.enabled",
		"notifications.method",
		"notifications.only_when_unfocused",
		"notifications.tmux_passthrough",
		"notifications.on_complete",
		"notifications.on_failure",
		"notifications.on_prompt",
		"server.host",
		"server.port",
		"server.tls_cert_file",
		"server.tls_key_file",
		"server.tailscale_serve",
		"server.tailscale_serve_port",
		"diagnostics.otlp_endpoint",
		"diagnostics.keep_awake",
		"diagnostics.prune_interval_hours",
		"diagnostics.outbox_retention_hours",
		"diagnostics.tool_payload_retention_days",
		"text_generation.provider",
		"text_generation.base_url",
		"text_generation.api_key_env",
		"text_generation.api_key_ref",
		"text_generation.model",
		"text_generation.models.default",
		"text_generation.models.thread_title",
		"text_generation.models.pr_guide",
		"text_generation.models.commit",
		"text_generation.models.branch",
		"text_generation.models.pr_copy",
		"mcp.bind_address",
		"mcp.port",
		"mcp.allow_local_webhooks",
		"new_worktrees_start_from_origin",
		"providers.claude.models",
	}
	for _, key := range requiredKeys {
		if !slices.Contains(getCandidates, key) {
			t.Fatalf("expected %q in config get completion candidates", key)
		}
	}

	for _, key := range getCandidates {
		if _, stderr, err := runCLI(t, homeDir, nil, "config", "get", key); err != nil {
			t.Fatalf("config get %s failed: %v (stderr: %s)", key, err, stderr)
		}
		jsonOut, stderr, err := runCLI(t, homeDir, nil, "config", "get", key, "--json")
		if err != nil {
			t.Fatalf("config get %s --json failed: %v (stderr: %s)", key, err, stderr)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
			t.Fatalf("config get %s --json invalid JSON: %v\n%s", key, err, jsonOut)
		}
		if payload["key"] != key {
			t.Fatalf("config get %s --json key = %v, want %s", key, payload["key"], key)
		}
	}

	// Read-only keys must not be accepted by config set.
	if _, _, err := runCLI(t, homeDir, nil, "config", "set", "new_worktrees_start_from_origin", "true"); err == nil {
		t.Fatal("expected config set new_worktrees_start_from_origin to fail")
	}
	if _, _, err := runCLI(t, homeDir, nil, "config", "set", "providers.claude.models", "m1"); err == nil {
		t.Fatal("expected config set providers.claude.models to fail")
	}
}

func TestCLIFailoverWarningsForScheduleAndCopy(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	repo := newCLIRepo(t, "failover-cli")

	primary := mock.New(mock.WithInstanceID("claude"))
	fallback := mock.New(mock.WithInstanceID("codex"), mock.WithDefaultScript(mock.TurnScript{
		TextDeltas: []string{"feat/failover-cli"},
	}))
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "mock-model-1"
	cfg.Defaults.FallbackProvider = "codex"
	cfg.Defaults.FallbackModel = "mock-model-2"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {Driver: domain.DriverClaude, DefaultModel: "mock-model-1"},
		"codex":  {Driver: domain.DriverCodex, DefaultModel: "mock-model-1"},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	srv := serveTest(t, homeDir, app.WithExtraAdapters(primary, fallback))
	ctx := t.Context()
	proj, _, err := srv.App.EnsureProject(ctx, repo)
	check.NoError(t, err, "ensure project")

	future := time.Now().UTC().Add(time.Hour)
	check.NoError(t, srv.App.Store().Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude",
		Driver:             domain.DriverClaude,
		LimitID:            "five_hour",
		Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
		UpdatedAt:          time.Now().UTC(),
	}), "seed exhausted primary quota")

	schedOut, schedErr, err := runCLI(t, homeDir, nil, "schedule", "create", "--project", string(proj.ID), "--title", "Warn check", "--prompt", "run", "--schedule", "1h")
	check.NoError(t, err, "schedule create text")
	if !strings.Contains(schedOut, "Created schedule") {
		t.Fatalf("expected Created schedule in stdout, got:\n%s", schedOut)
	}
	if !strings.Contains(schedErr, "Warning:") || !strings.Contains(schedErr, "codex/mock-model-2") {
		t.Fatalf("expected failover warning on stderr for schedule create, got:\n%s", schedErr)
	}

	schedJSON, _, err := runCLI(t, homeDir, nil, "schedule", "create", "--project", string(proj.ID), "--title", "Warn check json", "--prompt", "run", "--schedule", "1h", "--json")
	check.NoError(t, err, "schedule create json")
	var schedPayload struct {
		ID             string `json:"scheduledTaskId"`
		FallbackNotice string `json:"fallbackNotice"`
	}
	check.NoError(t, json.Unmarshal([]byte(schedJSON), &schedPayload), "unmarshal schedule json")
	if schedPayload.ID == "" || !strings.Contains(schedPayload.FallbackNotice, "codex/mock-model-2") {
		t.Fatalf("expected id and fallbackNotice in schedule create --json, got %+v", schedPayload)
	}

	copyOut, copyErr, err := runCLI(t, homeDir, nil, "git", "branch-name", "--project", string(proj.ID), "add failover warnings")
	check.NoError(t, err, "git branch-name text")
	if strings.TrimSpace(copyOut) == "" {
		t.Fatal("expected generated branch name on stdout")
	}
	if !strings.Contains(copyErr, "Warning:") || !strings.Contains(copyErr, "codex/mock-model-2") {
		t.Fatalf("expected failover warning on stderr for git branch-name, got:\n%s", copyErr)
	}

	copyJSON, _, err := runCLI(t, homeDir, nil, "git", "branch-name", "--project", string(proj.ID), "add failover warnings", "--json")
	check.NoError(t, err, "git branch-name json")
	var copyPayload app.CopyResult
	check.NoError(t, json.Unmarshal([]byte(copyJSON), &copyPayload), "unmarshal copy json")
	if !strings.Contains(copyPayload.FallbackNotice, "codex/mock-model-2") {
		t.Fatalf("expected fallbackNotice in git branch-name --json, got %+v", copyPayload)
	}
}

func TestRootSessionFlagsPromptAutostartAndDraftOverrides(t *testing.T) {
	home := t.TempDir()
	repo := newCLIRepo(t, "launch-repo")
	extraDir := filepath.Join(t.TempDir(), "shared-lib")
	check.NoError(t, os.MkdirAll(extraDir, 0o755), "mkdir extraDir")
	canonExtra, err := filepath.EvalSymlinks(extraDir)
	check.NoError(t, err, "eval symlinks extraDir")
	attachFile := filepath.Join(t.TempDir(), "notes.txt")
	check.NoError(t, os.WriteFile(attachFile, []byte("context notes\n"), 0o644), "write attachFile")
	promptFile := filepath.Join(t.TempDir(), "prompt.txt")
	check.NoError(t, os.WriteFile(promptFile, []byte("Summarize repo from file\n"), 0o644), "write promptFile")

	adapter := mock.New(mock.WithInstanceID("mock"))
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	defer srv.Close()

	runRoot := func(args ...string) (cli.TUIRequest, bool, error) {
		var got cli.TUIRequest
		called := false
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
			cli.WithTUIRunner(func(_ context.Context, req cli.TUIRequest) error {
				called = true
				got = req
				return nil
			}),
		)
		root.SetArgs(append([]string{"--home", home}, args...))
		err := root.ExecuteContext(context.Background())
		return got, called, err
	}

	t.Run("flag prompt with session overrides creates thread and opens TUI on it", func(t *testing.T) {
		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"summary ready"}})
		req, called, err := runRoot(
			"-C", repo,
			"-p", "Summarize repo",
			"--provider", "mock",
			"-m", "mock-fast",
			"--effort", "high",
			"--fast",
			"--permissions", "full-access",
			"--interaction", "plan",
			"--worktree",
			"--branch", "feat/autostart",
			"--add-dir", extraDir,
		)
		check.NoError(t, err, "root prompted launch")
		if !called {
			t.Fatalf("expected TUI runner to be called")
		}
		if req.InitialThread == "" || req.InitialProject == "" {
			t.Fatalf("expected InitialThread and InitialProject, got %+v", req)
		}
		if req.InitialDraft != nil {
			t.Fatalf("expected nil InitialDraft when thread auto-started, got %+v", req.InitialDraft)
		}

		backend := remoteBackend(t, context.Background(), home)
		proj, err := backend.GetThread(context.Background(), req.InitialThread)
		check.NoError(t, err, "get created thread")
		if proj.Thread.ProviderInstanceID != "mock" || proj.Thread.ModelSelection.Model != "mock-fast" {
			t.Fatalf("unexpected model selection: provider=%q model=%q", proj.Thread.ProviderInstanceID, proj.Thread.ModelSelection.Model)
		}
		if proj.Thread.ModelSelection.Options["effort"] != "high" || proj.Thread.ModelSelection.Options["fastMode"] != true {
			t.Fatalf("unexpected model options: %+v", proj.Thread.ModelSelection.Options)
		}
		if proj.Thread.RuntimeMode != domain.RuntimeModeFullAccess || proj.Thread.InteractionMode != domain.InteractionModePlan {
			t.Fatalf("unexpected modes: runtime=%q interaction=%q", proj.Thread.RuntimeMode, proj.Thread.InteractionMode)
		}
		if proj.Thread.WorktreePath == "" || proj.Thread.Branch != "feat/autostart" {
			t.Fatalf("expected worktree on branch feat/autostart, got path=%q branch=%q", proj.Thread.WorktreePath, proj.Thread.Branch)
		}
		if !slices.Contains(proj.Thread.AdditionalDirs, canonExtra) {
			t.Fatalf("expected AdditionalDirs to contain %q, got %v", canonExtra, proj.Thread.AdditionalDirs)
		}
		if len(proj.Messages) == 0 || proj.Messages[0].Text != "Summarize repo" {
			t.Fatalf("expected initial user message, got %+v", proj.Messages)
		}
	})

	t.Run("positional prompt in cwd and prompt with slashes auto-start threads", func(t *testing.T) {
		t.Chdir(repo)
		for _, promptText := range []string{
			"Fix the failing unit test",
			"Fix internal/cli/root.go tests",
			"CI/CD pipeline is failing",
		} {
			adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
			req, called, err := runRoot("--provider", "mock", promptText)
			check.NoError(t, err, "positional prompt "+promptText)
			if !called || req.InitialThread == "" {
				t.Fatalf("expected auto-started thread for %q, got called=%v req=%+v", promptText, called, req)
			}
			backend := remoteBackend(t, context.Background(), home)
			proj, err := backend.GetThread(context.Background(), req.InitialThread)
			check.NoError(t, err, "get thread for positional prompt")
			if len(proj.Messages) == 0 || proj.Messages[0].Text != promptText {
				t.Fatalf("expected message %q, got %+v", promptText, proj.Messages)
			}
		}
	})

	t.Run("path plus -p, -f prompt file, and attachment-only launch auto-start threads", func(t *testing.T) {
		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"from path+p"}})
		req, called, err := runRoot(repo, "--provider", "mock", "-p", "Inspect")
		check.NoError(t, err, "path + -p")
		if !called || req.InitialThread == "" {
			t.Fatalf("expected auto-started thread for path + -p, got %+v", req)
		}

		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"from file"}})
		reqFile, called, err := runRoot("-C", repo, "--provider", "mock", "-f", promptFile)
		check.NoError(t, err, "-f prompt file")
		if !called || reqFile.InitialThread == "" {
			t.Fatalf("expected auto-started thread for -f, got %+v", reqFile)
		}
		backend := remoteBackend(t, context.Background(), home)
		projFile, err := backend.GetThread(context.Background(), reqFile.InitialThread)
		check.NoError(t, err, "get -f thread")
		if len(projFile.Messages) == 0 || projFile.Messages[0].Text != "Summarize repo from file" {
			t.Fatalf("expected prompt from file, got %+v", projFile.Messages)
		}

		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"from attachment"}})
		reqAttach, called, err := runRoot("-C", repo, "--provider", "mock", "--attach", attachFile)
		check.NoError(t, err, "attachment-only launch")
		if !called || reqAttach.InitialThread == "" {
			t.Fatalf("expected auto-started thread for --attach, got %+v", reqAttach)
		}
	})

	t.Run("unprompted session overrides seed InitialDraft without creating a thread", func(t *testing.T) {
		req, called, err := runRoot(
			repo,
			"--provider", "mock",
			"-m", "mock-1",
			"--effort", "medium",
			"--fast",
			"--permissions", "full-access",
			"--interaction", "plan",
			"--worktree",
			"--branch", "feat/draft",
			"--base", "main",
			"--add-dir", extraDir,
		)
		check.NoError(t, err, "unprompted draft overrides")
		if !called {
			t.Fatalf("expected TUI runner to be called")
		}
		if req.InitialThread != "" {
			t.Fatalf("expected empty InitialThread for draft mode, got %q", req.InitialThread)
		}
		if req.InitialProject == "" {
			t.Fatalf("expected InitialProject to be resolved")
		}
		if req.InitialDraft == nil {
			t.Fatalf("expected InitialDraft to be populated")
		}
		d := req.InitialDraft
		if d.ProviderID != "mock" || d.Model != "mock-1" {
			t.Fatalf("unexpected draft provider/model: %+v", d)
		}
		if d.Options["effort"] != "medium" || d.Options["fastMode"] != true {
			t.Fatalf("unexpected draft options: %+v", d.Options)
		}
		if d.RuntimeMode != domain.RuntimeModeFullAccess || d.InteractionMode != domain.InteractionModePlan {
			t.Fatalf("unexpected draft modes: %+v", d)
		}
		if d.Worktree == nil || !*d.Worktree || d.Branch != "feat/draft" || d.BaseRef != "main" {
			t.Fatalf("unexpected draft worktree fields: %+v", d)
		}
		if !slices.Equal(d.AdditionalDirs, []string{canonExtra}) {
			t.Fatalf("unexpected draft AdditionalDirs: %v", d.AdditionalDirs)
		}
	})

	t.Run("relative --add-dir resolves against -C workspace root in draft mode", func(t *testing.T) {
		parent := t.TempDir()
		targetRepo := filepath.Join(parent, "repo")
		siblingShared := filepath.Join(parent, "shared")
		check.NoError(t, os.MkdirAll(targetRepo, 0o755), "mkdir targetRepo")
		check.NoError(t, os.MkdirAll(siblingShared, 0o755), "mkdir siblingShared")
		canonShared, err := filepath.EvalSymlinks(siblingShared)
		check.NoError(t, err, "eval symlinks siblingShared")
		t.Chdir(t.TempDir())

		req, called, err := runRoot("-C", targetRepo, "--provider", "mock", "--add-dir", "../shared")
		check.NoError(t, err, "relative add-dir with -C")
		if !called || req.InitialDraft == nil {
			t.Fatalf("expected draft TUI launch, got called=%v req=%+v", called, req)
		}
		if !slices.Equal(req.InitialDraft.AdditionalDirs, []string{canonShared}) {
			t.Fatalf("expected canonical AdditionalDirs [%q], got %v", canonShared, req.InitialDraft.AdditionalDirs)
		}
	})

	t.Run("existing directory with spaces classifies as path", func(t *testing.T) {
		parent := t.TempDir()
		spacedDir := filepath.Join(parent, "dir with spaces")
		check.NoError(t, os.MkdirAll(spacedDir, 0o755), "mkdir spacedDir")
		t.Chdir(parent)

		for _, arg := range []string{spacedDir, "./dir with spaces", "dir with spaces"} {
			req, called, err := runRoot(arg)
			check.NoError(t, err, "launch with spaced dir "+arg)
			if !called || req.InitialThread != "" || req.InitialProject == "" {
				t.Fatalf("expected project draft launch for %q, got called=%v req=%+v", arg, called, req)
			}
		}
	})

	t.Run("scratch unprompted draft leaves InitialProject empty and sets Scratch", func(t *testing.T) {
		req, called, err := runRoot("--scratch", "--provider", "mock")
		check.NoError(t, err, "scratch draft")
		if !called || req.InitialThread != "" || req.InitialProject != "" {
			t.Fatalf("expected empty InitialThread and InitialProject for scratch draft, got %+v", req)
		}
		if req.InitialDraft == nil || !req.InitialDraft.Scratch || req.InitialDraft.ProviderID != "mock" {
			t.Fatalf("unexpected scratch InitialDraft: %+v", req.InitialDraft)
		}
	})

	t.Run("single-word subcommand typos still return unknown command suggestion", func(t *testing.T) {
		for _, args := range [][]string{
			{"thred"},
			{"threads"},
			{"threads", "list"},
		} {
			_, called, err := runRoot(args...)
			if err == nil {
				t.Fatalf("expected typo error for %v", args)
			}
			if called {
				t.Fatalf("expected TUI runner not to be called for typo %v", args)
			}
			if !strings.Contains(err.Error(), "Did you mean this?\n\tthread") {
				t.Fatalf("expected thread suggestion for %v, got: %v", args, err)
			}
		}
	})

	t.Run("incompatible flag combinations and invalid values fail before TUI launch", func(t *testing.T) {
		t.Chdir(repo)
		cases := []struct {
			name string
			args []string
			want string
		}{
			{name: "unknown single word", args: []string{"--provider", "mock", "unknown-command"}, want: "unknown command"},
			{name: "missing path with spaces", args: []string{"--provider", "mock", filepath.Join(repo, "missing folder")}, want: "workspace path"},
			{name: "missing explicit relative path with spaces", args: []string{"--provider", "mock", "./dir with spaces"}, want: "workspace path"},
			{name: "unknown provider", args: []string{"--provider", "nonexistent"}, want: "mock"},
			{name: "nonexistent local add-dir", args: []string{"--add-dir", filepath.Join(t.TempDir(), "does-not-exist")}, want: "does not exist"},
			{name: "continue with worktree", args: []string{"-c", "--worktree"}, want: "--continue"},
			{name: "resume with scratch", args: []string{"-r", "--scratch"}, want: "--resume"},
			{name: "continue with prompt", args: []string{"-c", "-p", "hi"}, want: "--continue"},
			{name: "resume with model", args: []string{"-r", "-m", "mock-1"}, want: "--resume"},
			{name: "worktree false with branch", args: []string{"--worktree=false", "--branch", "feat"}, want: "--worktree=false"},
			{name: "worktree false with base", args: []string{"--worktree=false", "--base", "main"}, want: "--worktree=false"},
			{name: "scratch with path", args: []string{"--scratch", repo}, want: "--scratch"},
			{name: "scratch with cd", args: []string{"--scratch", "-C", repo}, want: "--scratch"},
			{name: "scratch with worktree", args: []string{"--scratch", "--worktree"}, want: "--scratch"},
			{name: "cd with positional path", args: []string{"-C", repo, repo}, want: "--cd"},
			{name: "prompt with file", args: []string{"-p", "hi", "-f", promptFile}, want: "--prompt"},
			{name: "prompt with positional", args: []string{"-p", "hi", "extra"}, want: "--prompt"},
			{name: "file stdin on root", args: []string{"-f", "-"}, want: "thread start -f -"},
			{name: "empty prompt flag", args: []string{"-p", "   "}, want: "must not be empty"},
			{name: "invalid effort", args: []string{"--effort", "bogus"}, want: "effort"},
			{name: "invalid permissions", args: []string{"--permissions", "bogus"}, want: "runtime mode"},
			{name: "invalid interaction", args: []string{"--interaction", "bogus"}, want: "interaction mode"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, called, err := runRoot(tc.args...)
				if err == nil {
					t.Fatalf("expected error for %v", tc.args)
				}
				if called {
					t.Fatalf("expected TUI runner not to be called for %v", tc.args)
				}
				if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
					t.Fatalf("expected error containing %q for %v, got: %v", tc.want, tc.args, err)
				}
			})
		}
	})

	t.Run("thread start accepts shared -m shorthand", func(t *testing.T) {
		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok"}})
		out := mustRunCLI(t, home, nil, "thread", "start", "hello", "--project", repo, "--provider", "mock", "-m", "mock-short", "--json")
		var res struct {
			Thread domain.AppThread `json:"thread"`
		}
		check.NoError(t, json.Unmarshal([]byte(out), &res), "parse thread start json")
		if res.Thread.ModelSelection.Model != "mock-short" {
			t.Fatalf("expected model mock-short via -m, got %q", res.Thread.ModelSelection.Model)
		}
	})
}

func TestCLIThreadTriageVariadicCommands(t *testing.T) {
	t.Parallel()
	home, repo := t.TempDir(), newCLIRepo(t, "variadic-triage")
	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}
	serveTest(t, home, app.WithExtraAdapters(adapter))

	createThread := func(title string) string {
		t.Helper()
		adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
		out := mustRunCLI(t, home, adapters, "thread", "start", "hi", "--project", repo, "--provider", "mock", "--title", title, "--json")
		var res struct {
			Thread domain.AppThread `json:"thread"`
		}
		check.NoError(t, json.Unmarshal([]byte(out), &res), "parse created thread")
		return string(res.Thread.ID)
	}

	id1 := createThread("Batch one")
	id2 := createThread("Batch two")
	id3 := createThread("Batch three")

	singleArchiveJSON := mustRunCLI(t, home, adapters, "thread", "archive", id1, "--json")
	var singleArchive map[string]any
	check.NoError(t, json.Unmarshal([]byte(singleArchiveJSON), &singleArchive), "parse single archive json")
	if singleArchive["archived"] != true || singleArchive["threadId"] != id1 {
		t.Fatalf("single-ID archive JSON contract changed: %+v", singleArchive)
	}

	singleUnarchiveOut := mustRunCLI(t, home, adapters, "thread", "unarchive", id1)
	if !strings.Contains(singleUnarchiveOut, "Unarchived thread "+id1) {
		t.Fatalf("single-ID unarchive stdout changed: %q", singleUnarchiveOut)
	}

	type batchResp struct {
		Action    string `json:"action"`
		Succeeded int    `json:"succeeded"`
		Failed    int    `json:"failed"`
		Results   []struct {
			Input    string `json:"input"`
			ThreadID string `json:"threadId"`
			OK       bool   `json:"ok"`
			Error    string `json:"error"`
		} `json:"results"`
	}

	archiveBatchOut := mustRunCLI(t, home, adapters, "thread", "archive", id1, id2)
	if !strings.Contains(archiveBatchOut, "Archived thread "+id1) || !strings.Contains(archiveBatchOut, "Archived thread "+id2) || !strings.Contains(archiveBatchOut, "Summary: 2 succeeded, 0 failed") {
		t.Fatalf("unexpected batch archive stdout:\n%s", archiveBatchOut)
	}

	unarchiveJSON := mustRunCLI(t, home, adapters, "thread", "unarchive", id1, id2, "--json")
	var unarchiveRes batchResp
	check.NoError(t, json.Unmarshal([]byte(unarchiveJSON), &unarchiveRes), "parse batch unarchive json")
	if unarchiveRes.Action != "unarchive" || unarchiveRes.Succeeded != 2 || unarchiveRes.Failed != 0 || len(unarchiveRes.Results) != 2 {
		t.Fatalf("unexpected batch unarchive json: %+v", unarchiveRes)
	}

	settleJSON := mustRunCLI(t, home, adapters, "thread", "settle", id1, id2, "--json")
	var settleRes batchResp
	check.NoError(t, json.Unmarshal([]byte(settleJSON), &settleRes), "parse batch settle json")
	if settleRes.Action != "settle" || settleRes.Succeeded != 2 || settleRes.Failed != 0 {
		t.Fatalf("unexpected batch settle json: %+v", settleRes)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "snooze", args: []string{"thread", "snooze", id1, id2, "--until", "2h", "--json"}},
		{name: "unsnooze", args: []string{"thread", "unsnooze", id1, id2, "--json"}},
		{name: "unread", args: []string{"thread", "unread", id1, id2, "--json"}},
		{name: "read", args: []string{"thread", "read", id1, id2, "--json"}},
	} {
		out := mustRunCLI(t, home, adapters, tc.args...)
		var res batchResp
		check.NoError(t, json.Unmarshal([]byte(out), &res), "parse batch "+tc.name+" json")
		if res.Action != tc.name || res.Succeeded != 2 || res.Failed != 0 {
			t.Fatalf("unexpected batch %s json: %+v", tc.name, res)
		}
	}

	singleReadJSON := mustRunCLI(t, home, adapters, "thread", "read", id1, "--json")
	var receipt domain.CommandReceipt
	check.NoError(t, json.Unmarshal([]byte(singleReadJSON), &receipt), "parse single read receipt")
	if receipt.CommandID == "" {
		t.Fatalf("single-ID inbox JSON contract changed: %+v", receipt)
	}

	stdout, stderr, err := runCLI(t, home, adapters, "thread", "archive", id1, "thr_does_not_exist")
	if err == nil {
		t.Fatalf("expected non-zero error on partial failure")
	}
	if !strings.Contains(stdout, "Archived thread "+id1) || !strings.Contains(stdout, "Summary: 1 succeeded, 1 failed") {
		t.Fatalf("expected partial failure summary on stdout, got:\n%s", stdout)
	}
	if !strings.Contains(stderr, "Failed thr_does_not_exist:") {
		t.Fatalf("expected failed ID on stderr, got:\n%s", stderr)
	}

	stdout, _, err = runCLI(t, home, adapters, "thread", "archive", id2, "thr_does_not_exist", "--json")
	if err == nil {
		t.Fatalf("expected non-zero error on partial failure with --json")
	}
	var partial batchResp
	check.NoError(t, json.Unmarshal([]byte(stdout), &partial), "parse partial failure json")
	if partial.Succeeded != 1 || partial.Failed != 1 || len(partial.Results) != 2 || !partial.Results[0].OK || partial.Results[1].OK || partial.Results[1].Error == "" {
		t.Fatalf("unexpected partial failure json: %+v", partial)
	}

	delJSON := mustRunCLI(t, home, adapters, "thread", "delete", id1, id2, "--force", "--json")
	var delRes batchResp
	check.NoError(t, json.Unmarshal([]byte(delJSON), &delRes), "parse batch delete json")
	if delRes.Action != "delete" || delRes.Succeeded != 2 || delRes.Failed != 0 {
		t.Fatalf("unexpected batch delete json: %+v", delRes)
	}

	singleDelJSON := mustRunCLI(t, home, adapters, "thread", "delete", id3, "--json")
	var singleDel map[string]any
	check.NoError(t, json.Unmarshal([]byte(singleDelJSON), &singleDel), "parse single delete json")
	if singleDel["deleted"] != true || singleDel["threadId"] != id3 {
		t.Fatalf("single-ID delete JSON contract changed: %+v", singleDel)
	}
}
