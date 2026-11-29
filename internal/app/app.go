package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/claude"
	"github.com/tyk-swe/xocode/internal/provider/codex"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

// Option customizes opening an embedded xocode App runtime.
type Option func(*openConfig)

type openConfig struct {
	homeDir            string
	cfg                *config.Config
	extraAdapters      []provider.ProviderAdapter
	disableCheckpoints bool
	workerCount        int
	workerPollInterval time.Duration
	maxHandoffChars    int
	clock              func() time.Time
}

// WithHomeDir overrides the xocode home directory (taking precedence over XOCODE_HOME and ~/.xocode).
func WithHomeDir(dir string) Option {
	return func(c *openConfig) {
		c.homeDir = strings.TrimSpace(dir)
	}
}

// WithConfig provides a pre-loaded config.Config instead of reading config.toml from disk.
func WithConfig(cfg config.Config) Option {
	return func(c *openConfig) {
		cp := cfg
		c.cfg = &cp
	}
}

// WithExtraAdapters registers additional or override ProviderAdapters (e.g., mock.Adapter in tests).
func WithExtraAdapters(adapters ...provider.ProviderAdapter) Option {
	return func(c *openConfig) {
		for _, a := range adapters {
			if a != nil {
				c.extraAdapters = append(c.extraAdapters, a)
			}
		}
	}
}

// WithDisableCheckpoints disables automatic hidden-ref Git checkpoint capture in the engine.
func WithDisableCheckpoints(disable bool) Option {
	return func(c *openConfig) {
		c.disableCheckpoints = disable
	}
}

// WithWorkerCount configures the number of concurrent outbox EffectWorker goroutines.
func WithWorkerCount(n int) Option {
	return func(c *openConfig) {
		c.workerCount = n
	}
}

// WithWorkerPollInterval configures the outbox EffectWorker polling interval.
func WithWorkerPollInterval(d time.Duration) Option {
	return func(c *openConfig) {
		c.workerPollInterval = d
	}
}

// WithMaxHandoffChars configures the maximum character budget for portable context handoffs.
func WithMaxHandoffChars(n int) Option {
	return func(c *openConfig) {
		c.maxHandoffChars = n
	}
}

// WithClock overrides the clock used by the orchestrator engine and workflow runner.
func WithClock(clock func() time.Time) Option {
	return func(c *openConfig) {
		c.clock = clock
	}
}

// App is the single-process embedded xocode runtime wiring config, SQLite store,
// hidden-ref Git checkpoints, provider registry, Orchestrator V2 engine, and durable workflows.
type App struct {
	cfg         config.Config
	store       *store.Store
	checkpoints *checkpoint.Store
	registry    *provider.Registry
	engine      *orchestrator.Engine
	workflows   *workflow.Runner
	recovery    orchestrator.RecoverySummary

	closeOnce sync.Once
	closeErr  error
}

// Open boots the single-process embedded xocode runtime:
//   - Loads config.Config (honoring --home / XOCODE_HOME / ~/.xocode)
//   - Opens SQLite store (<home>/state.db) in WAL mode with migrations
//   - Registers configured claude, codex, and custom ACP providers (plus any extra adapters)
//   - Initializes orchestrator.Engine, runs RecoverOnStartup(ctx), and starts EffectWorker
//   - Wires durable workflow.Runner with OrchestratorAgentRunner
func Open(ctx context.Context, opts ...Option) (*App, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var oc openConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&oc)
		}
	}

	var cfg config.Config
	var err error
	if oc.cfg != nil {
		cfg = *oc.cfg
		if cfg.HomeDir == "" && oc.homeDir != "" {
			cfg.HomeDir = oc.homeDir
		}
		if cfg.HomeDir == "" {
			if resolved, rerr := config.ResolveHomeDir(); rerr == nil {
				cfg.HomeDir = resolved
			}
		}
	} else {
		homeDir := oc.homeDir
		if homeDir == "" {
			homeDir, err = config.ResolveHomeDir()
			if err != nil {
				return nil, fmt.Errorf("app: resolve home dir: %w", err)
			}
		}
		cfg, err = config.LoadFromDir(homeDir)
		if err != nil {
			return nil, fmt.Errorf("app: load config: %w", err)
		}
	}

	dbPath := cfg.EffectiveDBPath()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("app: open store: %w", err)
	}

	reg, err := buildRegistry(cfg, oc.extraAdapters)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	cpStore := checkpoint.NewStore()
	disableCP := oc.disableCheckpoints || !cfg.Defaults.AutoCheckpointEnabled()

	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		WorkerCount:        oc.workerCount,
		WorkerPollInterval: oc.workerPollInterval,
		DisableCheckpoints: disableCP,
		MaxHandoffChars:    oc.maxHandoffChars,
		Clock:              oc.clock,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("app: init orchestrator engine: %w", err)
	}

	summary, err := eng.Start(ctx)
	if err != nil {
		_ = eng.Close(context.Background())
		_ = st.Close()
		return nil, fmt.Errorf("app: start orchestrator engine: %w", err)
	}

	agentRunner := NewOrchestratorAgentRunner(eng, cfg)
	var wfOpts []workflow.RunnerOption
	if oc.clock != nil {
		wfOpts = append(wfOpts, workflow.WithClock(oc.clock))
	}
	wfRunner := workflow.NewRunner(st, agentRunner, wfOpts...)

	return &App{
		cfg:         cfg,
		store:       st,
		checkpoints: cpStore,
		registry:    reg,
		engine:      eng,
		workflows:   wfRunner,
		recovery:    summary,
	}, nil
}

// Close gracefully stops EffectWorker lanes, closes active provider sessions,
// closes event subscriptions, and closes the SQLite database. Safe to call multiple times.
func (a *App) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		if ctx == nil || ctx.Err() != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		var errs []error
		if a.engine != nil {
			if err := a.engine.Close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		if a.store != nil {
			if err := a.store.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

// Config returns the effective configuration loaded by App.
func (a *App) Config() config.Config { return a.cfg }

// Store returns the backing SQLite store.
func (a *App) Store() *store.Store { return a.store }

// Checkpoints returns the hidden-ref Git checkpoint store.
func (a *App) Checkpoints() *checkpoint.Store { return a.checkpoints }

// Registry returns the configured provider adapter registry.
func (a *App) Registry() *provider.Registry { return a.registry }

// Engine returns the embedded Orchestrator V2 engine.
func (a *App) Engine() *orchestrator.Engine { return a.engine }

// Workflows returns the durable workflow runner.
func (a *App) Workflows() *workflow.Runner { return a.workflows }

// RecoverySummary returns the crash/exit recovery summary recorded during boot.
func (a *App) RecoverySummary() orchestrator.RecoverySummary { return a.recovery }

// TUIBackend returns a tui.Backend bridged to this App runtime.
func (a *App) TUIBackend() tui.Backend {
	return NewTUIBackend(a)
}

// EnsureProject canonicalizes path (resolving to Git repository root when inside a Git repo),
// looks up an existing active project, or registers a new project if not yet tracked.
func (a *App) EnsureProject(ctx context.Context, dir string) (domain.Project, bool, error) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return domain.Project{}, false, fmt.Errorf("resolve working directory: %w", err)
		}
	}
	canon, err := canonicalizeWorkspacePath(ctx, dir)
	if err != nil {
		return domain.Project{}, false, err
	}
	if existing, ok, err := a.store.Projects().FindActiveByWorkspaceRoot(ctx, canon); err != nil {
		return domain.Project{}, false, err
	} else if ok {
		return existing, false, nil
	}
	proj, err := a.engine.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         filepath.Base(canon),
		WorkspaceRoot: canon,
	})
	if err != nil {
		return domain.Project{}, false, err
	}
	return proj, true, nil
}

// ResolveProject finds a registered project by ProjectID, workspace path, or unique title.
func (a *App) ResolveProject(ctx context.Context, idOrPath string) (domain.Project, error) {
	q := strings.TrimSpace(idOrPath)
	if q == "" {
		return domain.Project{}, fmt.Errorf("project identifier or path is required")
	}

	// 1. Direct ProjectID lookup.
	if p, ok, err := a.store.Projects().Get(ctx, domain.ProjectID(q), false); err != nil {
		return domain.Project{}, err
	} else if ok {
		return p, nil
	}

	// 2. Canonicalized path / Git repo root lookup.
	if canon, err := canonicalizeWorkspacePath(ctx, q); err == nil {
		if p, ok, err := a.store.Projects().FindActiveByWorkspaceRoot(ctx, canon); err != nil {
			return domain.Project{}, err
		} else if ok {
			return p, nil
		}
	}
	if abs, err := filepath.Abs(q); err == nil {
		clean := filepath.Clean(abs)
		if p, ok, err := a.store.Projects().FindActiveByWorkspaceRoot(ctx, clean); err != nil {
			return domain.Project{}, err
		} else if ok {
			return p, nil
		}
	}

	// 3. Fallback match by title (case-insensitive) or prefix of ID.
	all, err := a.engine.ListProjects(ctx)
	if err != nil {
		return domain.Project{}, err
	}
	var matches []domain.Project
	for _, p := range all {
		if strings.EqualFold(p.Title, q) || strings.HasPrefix(string(p.ID), q) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return domain.Project{}, fmt.Errorf("ambiguous project %q matches %d projects", q, len(matches))
	}
	return domain.Project{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, q)
}

// ResolveModelSelection resolves provider instance ID and model using explicit overrides,
// project defaults, config defaults, provider config defaults, and finally registered adapters.
func (a *App) ResolveModelSelection(
	project *domain.Project,
	providerOverride domain.ProviderInstanceID,
	modelOverride string,
) (domain.ModelSelection, error) {
	instID := providerOverride
	model := strings.TrimSpace(modelOverride)

	if instID == "" && project != nil && project.DefaultModelSelection != nil && project.DefaultModelSelection.InstanceID != "" {
		instID = project.DefaultModelSelection.InstanceID
		if model == "" {
			model = project.DefaultModelSelection.Model
		}
	}
	if instID == "" {
		instID = a.cfg.Defaults.Provider
	}
	if instID != "" {
		if _, ok := a.registry.Get(instID); !ok {
			if providerOverride != "" {
				return domain.ModelSelection{}, fmt.Errorf("provider %q is not registered", providerOverride)
			}
			// Fallback to first registered adapter if default is disabled or unavailable.
			if adapters := a.registry.List(); len(adapters) > 0 {
				instID = adapters[0].InstanceID()
			}
		}
	} else {
		if adapters := a.registry.List(); len(adapters) > 0 {
			instID = adapters[0].InstanceID()
		}
	}
	if instID == "" {
		return domain.ModelSelection{}, fmt.Errorf("no provider adapters are registered")
	}

	if model == "" {
		if pcfg, ok := a.cfg.Providers[instID]; ok && pcfg.DefaultModel != "" {
			model = pcfg.DefaultModel
		} else if instID == a.cfg.Defaults.Provider && a.cfg.Defaults.Model != "" {
			model = a.cfg.Defaults.Model
		}
	}

	return domain.ModelSelection{
		InstanceID: instID,
		Model:      model,
	}, nil
}

func buildRegistry(cfg config.Config, extra []provider.ProviderAdapter) (*provider.Registry, error) {
	reg := provider.NewRegistry()

	ids := make([]domain.ProviderInstanceID, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	for _, id := range ids {
		p := cfg.Providers[id]
		if !p.IsEnabled() {
			continue
		}
		var adapter provider.ProviderAdapter
		switch p.Driver {
		case domain.DriverClaude:
			adapter = claude.NewAdapter(claude.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       p.Command,
				ExtraArgs:    append([]string(nil), p.Args...),
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
			})
		case domain.DriverCodex:
			adapter = codex.NewAdapter(codex.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       p.Command,
				ExtraArgs:    append([]string(nil), p.Args...),
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
			})
		case domain.DriverACP:
			adapter = acp.NewAdapterFromConfig(id, p)
		default:
			return nil, fmt.Errorf("app: provider %q has unsupported driver %q", id, p.Driver)
		}
		if err := reg.Register(adapter); err != nil {
			return nil, fmt.Errorf("app: register provider %q: %w", id, err)
		}
	}

	for _, a := range extra {
		if err := reg.Register(a); err != nil {
			return nil, fmt.Errorf("app: register extra adapter %q: %w", a.InstanceID(), err)
		}
	}

	return reg, nil
}

func envMapToSlice(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func canonicalizeWorkspacePath(ctx context.Context, raw string) (string, error) {
	info, err := os.Stat(raw)
	if err != nil {
		return "", fmt.Errorf("workspace path %q: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path %q is not a directory", raw)
	}
	if root, err := checkpoint.RepoRoot(ctx, raw); err == nil && root != "" {
		return root, nil
	}
	return checkpoint.CanonicalizePath(raw)
}
