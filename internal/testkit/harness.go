package testkit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

// HarnessOption customizes a ScenarioHarness.
type HarnessOption func(*harnessConfig)

type harnessConfig struct {
	adapters           []provider.ProviderAdapter
	disableCheckpoints bool
	maxHandoffChars    int
	configureEngine    func(*orchestrator.EngineConfig)
}

// WithAdapters registers additional or custom ProviderAdapters in the harness registry.
func WithAdapters(adapters ...provider.ProviderAdapter) HarnessOption {
	return func(c *harnessConfig) {
		c.adapters = append(c.adapters, adapters...)
	}
}

// WithDisableCheckpoints disables hidden-ref Git checkpoints for tests that don't need them.
func WithDisableCheckpoints(disable bool) HarnessOption {
	return func(c *harnessConfig) {
		c.disableCheckpoints = disable
	}
}

// WithMaxHandoffChars sets the Engine's portable context handoff character budget.
func WithMaxHandoffChars(n int) HarnessOption {
	return func(c *harnessConfig) {
		c.maxHandoffChars = n
	}
}

func WithEngineConfig(configure func(*orchestrator.EngineConfig)) HarnessOption {
	return func(c *harnessConfig) {
		c.configureEngine = configure
	}
}

// ScenarioHarness wires real SQLite (in t.TempDir()), a real temp Git repository with
// checkpoint.Store, provider.Registry + mock.Adapter, and orchestrator.Engine for deterministic
// end-to-end Orchestrator V2 scenario tests.
type ScenarioHarness struct {
	T           *testing.T
	TempDir     string
	DBPath      string
	RepoDir     string
	Store       *store.Store
	Registry    *provider.Registry
	Checkpoints *checkpoint.Store
	Mock        *mock.Adapter
	Engine      *orchestrator.Engine
	Project     domain.Project

	disableCheckpoints bool
	maxHandoffChars    int
}

// NewScenarioHarness creates and starts a complete deterministic V2 test environment.
func NewScenarioHarness(t *testing.T, opts ...HarnessOption) *ScenarioHarness {
	t.Helper()

	var cfg harnessConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "state.db")
	repoDir := filepath.Join(tmpDir, "repo")
	initTempGitRepo(t, repoDir)

	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}

	reg := provider.NewRegistry()
	primaryMock := mock.New()
	if err := reg.Register(primaryMock); err != nil {
		t.Fatalf("register primary mock adapter: %v", err)
	}
	for _, a := range cfg.adapters {
		if err := reg.Register(a); err != nil {
			t.Fatalf("register custom adapter %s: %v", a.InstanceID(), err)
		}
	}

	cpStore := checkpoint.NewStore()
	engineConfig := orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
		DisableCheckpoints: cfg.disableCheckpoints,
		MaxHandoffChars:    cfg.maxHandoffChars,
	}
	if cfg.configureEngine != nil {
		cfg.configureEngine(&engineConfig)
	}
	eng, err := orchestrator.NewEngine(engineConfig)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	if _, err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}

	project, err := eng.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "test-repo",
		WorkspaceRoot: repoDir,
		DefaultModelSelection: &domain.ModelSelection{
			InstanceID: primaryMock.InstanceID(),
			Model:      "mock-model-1",
		},
		DefaultRuntimeMode: domain.RuntimeModeApprovalRequired,
	})
	if err != nil {
		t.Fatalf("add project: %v", err)
	}

	h := &ScenarioHarness{
		T:                  t,
		TempDir:            tmpDir,
		DBPath:             dbPath,
		RepoDir:            repoDir,
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		Mock:               primaryMock,
		Engine:             eng,
		Project:            project,
		disableCheckpoints: cfg.disableCheckpoints,
		maxHandoffChars:    cfg.maxHandoffChars,
	}

	t.Cleanup(func() {
		h.Close()
	})
	return h
}

// Close shuts down the active Engine and Store cleanly (idempotent).
func (h *ScenarioHarness) Close() {
	if h.Engine != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.Engine.Close(ctx)
		cancel()
		h.Engine = nil
	}
	if h.Store != nil {
		_ = h.Store.Close()
		h.Store = nil
	}
}

// Restart closes the current engine & store, opens a fresh Engine over the same SQLite DB
// with fresh mock adapter(s), and runs Start(ctx) (which executes RecoverOnStartup).
func (h *ScenarioHarness) Restart(extraAdapters ...provider.ProviderAdapter) orchestrator.RecoverySummary {
	h.T.Helper()
	h.Close()

	ctx := context.Background()
	st, err := store.Open(ctx, h.DBPath)
	if err != nil {
		h.T.Fatalf("reopen sqlite store: %v", err)
	}
	reg := provider.NewRegistry()
	freshMock := mock.New()
	if err := reg.Register(freshMock); err != nil {
		h.T.Fatalf("register fresh mock: %v", err)
	}
	for _, a := range extraAdapters {
		if err := reg.Register(a); err != nil {
			h.T.Fatalf("register extra adapter %s: %v", a.InstanceID(), err)
		}
	}

	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        h.Checkpoints,
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
		DisableCheckpoints: h.disableCheckpoints,
		MaxHandoffChars:    h.maxHandoffChars,
	})
	if err != nil {
		h.T.Fatalf("new restarted engine: %v", err)
	}
	summary, err := eng.Start(ctx)
	if err != nil {
		h.T.Fatalf("start restarted engine: %v", err)
	}
	h.Store = st
	h.Registry = reg
	h.Mock = freshMock
	h.Engine = eng
	return summary
}

// CreateThread creates a thread on the harness project using the primary mock adapter unless overridden.
func (h *ScenarioHarness) CreateThread(title string, opts ...func(*orchestrator.CreateThreadInput)) domain.ThreadProjection {
	h.T.Helper()
	in := orchestrator.CreateThreadInput{
		ProjectID: h.Project.ID,
		Title:     title,
		ModelSelection: domain.ModelSelection{
			InstanceID: h.Mock.InstanceID(),
			Model:      "mock-model-1",
		},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&in)
		}
	}
	proj, err := h.Engine.CreateThread(context.Background(), in)
	if err != nil {
		h.T.Fatalf("CreateThread(%q): %v", title, err)
	}
	return proj
}

// Send dispatches a user message on threadID and returns the SendMessageResult.
func (h *ScenarioHarness) Send(threadID domain.ThreadID, text string, opts ...func(*domain.MessageDispatchCommand)) orchestrator.SendMessageResult {
	h.T.Helper()
	cmd := domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID: domain.NewMessageID(),
		Text:      text,
		DispatchMode: domain.DispatchMode{
			Type: domain.DispatchStartImmediately,
		},
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cmd)
		}
	}
	res, err := h.Engine.SendMessage(context.Background(), cmd)
	if err != nil {
		h.T.Fatalf("Send(%q): %v", text, err)
	}
	return res
}

// WaitForRun waits up to 10s for runID on threadID to reach a terminal status.
func (h *ScenarioHarness) WaitForRun(threadID domain.ThreadID, runID domain.RunID) domain.Run {
	h.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run, err := h.Engine.WaitForRun(ctx, threadID, runID)
	if err != nil {
		h.T.Fatalf("WaitForRun(%s, %s): %v", threadID, runID, err)
	}
	return run
}

// WaitFor waits up to 10s for pred(proj) to become true on threadID.
func (h *ScenarioHarness) WaitFor(threadID domain.ThreadID, desc string, pred func(domain.ThreadProjection) bool) domain.ThreadProjection {
	h.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	proj, err := h.Engine.WaitForCondition(ctx, threadID, pred)
	if err != nil {
		h.T.Fatalf("WaitFor(%s, %s): %v", threadID, desc, err)
	}
	return proj
}

// WriteFile writes content to relPath inside h.RepoDir (creating parent directories).
func (h *ScenarioHarness) WriteFile(relPath, content string) {
	h.T.Helper()
	full := filepath.Join(h.RepoDir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		h.T.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		h.T.Fatalf("write %s: %v", full, err)
	}
}

// ReadFile reads relPath inside h.RepoDir.
func (h *ScenarioHarness) ReadFile(relPath string) string {
	h.T.Helper()
	data, err := os.ReadFile(filepath.Join(h.RepoDir, relPath))
	if err != nil {
		h.T.Fatalf("read %s: %v", relPath, err)
	}
	return string(data)
}

// FileExists reports whether relPath exists inside h.RepoDir.
func (h *ScenarioHarness) FileExists(relPath string) bool {
	_, err := os.Stat(filepath.Join(h.RepoDir, relPath))
	return err == nil
}

func initTempGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=xocode-test",
			"GIT_AUTHOR_EMAIL=test@xocode.local",
			"GIT_COMMITTER_NAME=xocode-test",
			"GIT_COMMITTER_EMAIL=test@xocode.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# xocode test repo\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("version 0\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
}
