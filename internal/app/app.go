package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/acpregistry"
	"github.com/tyk-swe/xocode/internal/provider/antigravity"
	"github.com/tyk-swe/xocode/internal/provider/claude"
	"github.com/tyk-swe/xocode/internal/provider/codex"
	"github.com/tyk-swe/xocode/internal/provider/fx"
	"github.com/tyk-swe/xocode/internal/provider/grok"
	"github.com/tyk-swe/xocode/internal/provider/kiro"
	"github.com/tyk-swe/xocode/internal/provider/muse"
	"github.com/tyk-swe/xocode/internal/provider/opencode"
	"github.com/tyk-swe/xocode/internal/provider/pi"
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
	sharedRead         bool
	relayClaimTimeout  time.Duration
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

func WithRelayClaimTimeout(d time.Duration) Option {
	return func(c *openConfig) {
		c.relayClaimTimeout = d
	}
}

func WithSharedRead() Option {
	return func(c *openConfig) {
		c.sharedRead = true
	}
}

const providerModelDiscoveryTimeout = 6 * time.Second

// App is the single-process embedded xocode runtime wiring config, SQLite store,
// hidden-ref Git checkpoints, provider registry, Orchestrator V2 engine, and durable workflows.
type App struct {
	cfg         config.Config
	store       *store.Store
	checkpoints *checkpoint.Store
	registry    *provider.Registry
	attachments attachment.Store
	tools       *mcpserver.Server
	engine      *orchestrator.Engine
	workflows   *workflow.Runner
	recovery    orchestrator.RecoverySummary
	lock        *flock.Flock

	inbox             *relayServer
	relayClaimTimeout time.Duration

	probeCacheMu sync.RWMutex
	probeCache   map[domain.ProviderInstanceID]provider.ProbeResult

	closeOnce sync.Once
	closeErr  error
}

type CancelQueuedRunInput struct {
	CommandID domain.CommandID
	ThreadID  domain.ThreadID
	RunID     domain.RunID
}

type EditQueuedRunInput struct {
	CommandID      domain.CommandID
	ThreadID       domain.ThreadID
	RunID          domain.RunID
	Text           string
	ModelSelection *domain.ModelSelection
	Attachments    []domain.ChatAttachment
}

type PromoteQueuedRunToSteerInput struct {
	CommandID   domain.CommandID
	ThreadID    domain.ThreadID
	QueuedRunID domain.RunID
	TargetRunID domain.RunID
}

// Open boots the single-process embedded xocode runtime:
//   - Loads config.Config (honoring --home / XOCODE_HOME / ~/.xocode)
//   - Opens SQLite store (<home>/state.db) in WAL mode with migrations
//   - Registers configured claude, codex, and custom ACP providers (plus any extra adapters)
//   - Initializes orchestrator.Engine, claims the database for this process, runs
//     RecoverOnStartup(ctx), and starts EffectWorker, or fails with ErrHomeInUse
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

	attachments, err := attachment.New(cfg.HomeDir)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("app: %w", err)
	}

	tools, err := newToolServer(cfg.HomeDir)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("app: %w", err)
	}

	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		WorkerCount:        oc.workerCount,
		WorkerPollInterval: oc.workerPollInterval,
		DisableCheckpoints: disableCP,
		MaxHandoffChars:    oc.maxHandoffChars,
		Clock:              oc.clock,
		Attachments:        attachments,
		Tools:              tools,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("app: init orchestrator engine: %w", err)
	}

	var wfOpts []workflow.RunnerOption
	if oc.clock != nil {
		wfOpts = append(wfOpts, workflow.WithClock(oc.clock))
	}
	wfRunner := workflow.NewRunner(st, NewOrchestratorAgentRunner(eng, cfg), wfOpts...)

	a := &App{
		attachments: attachments,
		cfg:         cfg,
		store:       st,
		checkpoints: cpStore,
		registry:    reg,
		tools:       tools,
		engine:      eng,
		workflows:   wfRunner,
		probeCache:  make(map[domain.ProviderInstanceID]provider.ProbeResult),

		relayClaimTimeout: cmp.Or(oc.relayClaimTimeout, defaultRelayClaimTimeout),
	}
	lock, summary, err := startEngine(ctx, eng, st, wfRunner, oc.sharedRead, a.serveTools)
	if err != nil {
		_ = tools.Close()
		_ = eng.Close(context.Background())
		_ = st.Close()
		return nil, fmt.Errorf("app: %w", err)
	}
	a.recovery, a.lock = summary, lock
	if lock != nil {
		if a.inbox, err = startRelayServer(ctx, st, a.applyRelayed); err != nil {
			return nil, fmt.Errorf("app: %w", errors.Join(err, a.Close(context.Background())))
		}
	}
	return a, nil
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
		if a.inbox != nil {
			if err := a.inbox.close(ctx, a.store); err != nil {
				errs = append(errs, err)
			}
		}
		if a.tools != nil {
			if err := a.tools.Close(); err != nil {
				errs = append(errs, err)
			}
		}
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
		if a.lock != nil {
			if err := a.lock.Unlock(); err != nil {
				errs = append(errs, err)
			}
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

// Config returns a copy of the effective configuration loaded by App.
func (a *App) Config() config.Config { return cloneConfig(a.cfg) }

// DefaultConfig returns a copy of the effective configuration loaded by App.
func (a *App) DefaultConfig() config.Config { return cloneConfig(a.cfg) }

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

// ResolveModelSelection resolves provider instance ID, model, and default options using explicit overrides,
// project defaults, config defaults, provider config defaults, and finally registered adapters.
func (a *App) ResolveModelSelection(
	project *domain.Project,
	providerOverride domain.ProviderInstanceID,
	modelOverride string,
) (domain.ModelSelection, error) {
	return resolveModelSelection(a.cfg, a.registry, project, providerOverride, modelOverride)
}

func (a *App) ProbeProviders(ctx context.Context) []provider.ProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	results := a.registry.ProbeAll(ctx)
	a.probeCacheMu.RLock()
	defer a.probeCacheMu.RUnlock()
	for i := range results {
		cached, ok := a.probeCache[results[i].InstanceID]
		if !ok {
			continue
		}
		if len(cached.Models) > 0 {
			results[i].Models = cloneModelInfos(cached.Models)
		}
		if cached.DefaultModel != "" {
			results[i].DefaultModel = cached.DefaultModel
		}
	}
	return results
}

func (a *App) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	adapters := a.registry.List()
	results := make([]provider.ProbeResult, len(adapters))
	var wg sync.WaitGroup
	for i, adapter := range adapters {
		wg.Add(1)
		go func(idx int, ad provider.ProviderAdapter) {
			defer wg.Done()
			res, _ := a.discoverAdapterModels(ctx, ad)
			results[idx] = res
		}(i, adapter)
	}
	wg.Wait()

	out := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(results))
	a.probeCacheMu.Lock()
	for _, res := range results {
		a.probeCache[res.InstanceID] = cloneProbeResult(res)
		out[res.InstanceID] = cloneProbeResult(res)
	}
	a.probeCacheMu.Unlock()
	return out
}

func (a *App) DiscoverProviderModelsFor(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return provider.ProbeResult{}, "", err
	}
	res, source := a.discoverAdapterModels(ctx, adapter)
	a.probeCacheMu.Lock()
	a.probeCache[res.InstanceID] = cloneProbeResult(res)
	a.probeCacheMu.Unlock()
	return cloneProbeResult(res), source, nil
}

func (a *App) discoverAdapterModels(ctx context.Context, adapter provider.ProviderAdapter) (provider.ProbeResult, string) {
	res := adapter.Probe(ctx)
	source := "fallback"

	pcfg, configured := a.cfg.Providers[adapter.InstanceID()]
	if configured && !pcfg.IsEnabled() {
		return res, source
	}

	disc, ok := adapter.(provider.ModelDiscoverer)
	if !ok {
		return res, source
	}

	discCtx, cancel := context.WithTimeout(ctx, providerModelDiscoveryTimeout)
	catalog, err := disc.DiscoverModels(discCtx)
	cancel()
	if err != nil {
		return res, source
	}

	if catalog.Source != "" {
		source = catalog.Source
	}
	if len(catalog.Models) > 0 {
		res.Models = provider.MergeModelCatalog(catalog.Models, nil, pcfg.Models)
	} else if len(pcfg.Models) > 0 {
		res.Models = provider.MergeModelCatalog(nil, res.Models, pcfg.Models)
	}
	if catalog.DefaultModel != "" {
		res.DefaultModel = catalog.DefaultModel
	} else if res.DefaultModel == "" {
		res.DefaultModel = provider.ResolveDefaultModel(res.Models, pcfg.DefaultModel)
	}
	return res, source
}

func (a *App) RenameThread(ctx context.Context, input orchestrator.RenameThreadInput) (domain.ThreadProjection, error) {
	if _, err := a.engine.RenameThread(ctx, input); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) SetThreadPinned(ctx context.Context, input orchestrator.SetThreadPinnedInput) (domain.ThreadProjection, error) {
	if _, err := a.engine.SetThreadPinned(ctx, input); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) SetThreadSettled(ctx context.Context, input orchestrator.SetThreadSettledInput) (domain.ThreadProjection, error) {
	if _, err := a.engine.SetThreadSettled(ctx, input); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) MarkThreadRead(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	if _, err := a.engine.MarkThreadRead(ctx, threadID); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) CancelQueuedRun(ctx context.Context, input CancelQueuedRunInput) (domain.ThreadProjection, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	if _, err := a.engine.CancelQueuedRun(ctx, domain.QueuedRunCancelCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdQueuedRunCancel,
		},
		RunID: input.RunID,
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) EditQueuedRun(ctx context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	if _, err := a.engine.EditQueuedRun(ctx, domain.QueuedRunEditCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdQueuedRunEdit,
		},
		RunID:          input.RunID,
		Text:           input.Text,
		ModelSelection: input.ModelSelection,
		Attachments:    input.Attachments,
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) PromoteQueuedRunToSteer(ctx context.Context, input PromoteQueuedRunToSteerInput) (domain.ThreadProjection, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	if _, err := a.engine.PromoteQueuedRunToSteer(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdQueuedRunPromoteToSteer,
		},
		QueuedRunID: input.QueuedRunID,
		TargetRunID: input.TargetRunID,
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, input.ThreadID)
}

func (a *App) ResumeQueue(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	if _, err := a.engine.ResumeQueue(ctx, domain.QueueResumeCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID},
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) StartQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error) {
	if _, err := a.engine.StartQueuedRun(ctx, domain.QueuedRunStartCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID},
		RunID:       runID,
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) MoveQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, before *domain.RunID) (domain.ThreadProjection, error) {
	if _, err := a.engine.ReorderQueuedRun(ctx, domain.QueuedRunReorderCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID},
		RunID:       runID,
		BeforeRunID: before,
	}); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) InspectWorkspaceGit(ctx context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error) {
	return checkpoint.InspectWorkspaceGit(ctx, workdir)
}

func (a *App) UncommittedDiff(ctx context.Context, workdir string) (checkpoint.DiffResult, error) {
	return checkpoint.UncommittedDiff(ctx, workdir)
}

func (a *App) BranchDiff(ctx context.Context, workdir, baseRef string) (checkpoint.DiffResult, error) {
	return checkpoint.BranchDiff(ctx, workdir, baseRef)
}

func (a *App) RecentCommits(ctx context.Context, workdir string, limit int) ([]checkpoint.GitCommitSummary, error) {
	return checkpoint.RecentCommits(ctx, workdir, limit)
}

func (a *App) CommitDiff(ctx context.Context, workdir, sha string) (checkpoint.DiffResult, error) {
	return checkpoint.CommitDiff(ctx, workdir, sha)
}

func (a *App) ListBranches(ctx context.Context, workdir string) ([]string, error) {
	return checkpoint.ListBranches(ctx, workdir)
}

func (a *App) loadThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	proj, ok, err := a.engine.GetThreadProjection(ctx, threadID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
	}
	return proj, nil
}

func resolveModelSelection(
	cfg config.Config,
	reg *provider.Registry,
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
		instID = cfg.Defaults.Provider
	}
	if instID != "" {
		if _, ok := reg.Get(instID); !ok {
			if providerOverride != "" {
				return domain.ModelSelection{}, fmt.Errorf("provider %q is not registered", providerOverride)
			}
			if adapters := reg.List(); len(adapters) > 0 {
				instID = adapters[0].InstanceID()
			}
		}
	} else {
		if adapters := reg.List(); len(adapters) > 0 {
			instID = adapters[0].InstanceID()
		}
	}
	if instID == "" {
		return domain.ModelSelection{}, fmt.Errorf("no provider adapters are registered")
	}

	if model == "" {
		if pcfg, ok := cfg.Providers[instID]; ok && pcfg.DefaultModel != "" {
			model = pcfg.DefaultModel
		} else if instID == cfg.Defaults.Provider && cfg.Defaults.Model != "" {
			model = cfg.Defaults.Model
		}
	}

	var opts map[string]any
	if project != nil && project.DefaultModelSelection != nil &&
		(providerOverride == "" || providerOverride == project.DefaultModelSelection.InstanceID) &&
		project.DefaultModelSelection.InstanceID == instID &&
		len(project.DefaultModelSelection.Options) > 0 {
		opts = cloneOptionsMap(project.DefaultModelSelection.Options)
	}
	opts = applyDefaultModelOptions(opts, cfg.Defaults)

	return domain.ModelSelection{
		InstanceID: instID,
		Model:      model,
		Options:    opts,
	}, nil
}

func applyDefaultModelOptions(existing map[string]any, defaults config.DefaultsConfig) map[string]any {
	opts := cloneOptionsMap(existing)
	if effort := strings.TrimSpace(defaults.Effort); effort != "" && !hasEffortOption(opts) {
		if opts == nil {
			opts = make(map[string]any, 2)
		}
		opts["effort"] = effort
	}
	if defaults.FastMode && !hasSpeedOption(opts) {
		if opts == nil {
			opts = make(map[string]any, 1)
		}
		opts["fastMode"] = true
	}
	return opts
}

func hasEffortOption(opts map[string]any) bool {
	if len(opts) == 0 {
		return false
	}
	if v, ok := opts["effort"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	if v, ok := opts["reasoningEffort"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	return false
}

func hasSpeedOption(opts map[string]any) bool {
	if len(opts) == 0 {
		return false
	}
	if _, ok := opts["fastMode"]; ok {
		return true
	}
	if v, ok := opts["serviceTier"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	return false
}

func cloneOptionsMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func mergeModelOptions(base, override map[string]any) map[string]any {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

func cloneModelInfos(models []provider.ModelInfo) []provider.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]provider.ModelInfo, len(models))
	for i, m := range models {
		out[i] = provider.CloneModelInfo(m)
	}
	return out
}

func cloneProbeResult(res provider.ProbeResult) provider.ProbeResult {
	cp := res
	cp.Models = cloneModelInfos(res.Models)
	return cp
}

func cloneConfig(cfg config.Config) config.Config {
	out := cfg
	if cfg.Defaults.AutoCheckpoint != nil {
		v := *cfg.Defaults.AutoCheckpoint
		out.Defaults.AutoCheckpoint = &v
	}
	if cfg.Providers != nil {
		providers := make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig, len(cfg.Providers))
		for id, p := range cfg.Providers {
			pCopy := p
			if p.Enabled != nil {
				v := *p.Enabled
				pCopy.Enabled = &v
			}
			if len(p.Args) > 0 {
				pCopy.Args = append([]string(nil), p.Args...)
			}
			if len(p.ExtraArgs) > 0 {
				pCopy.ExtraArgs = append([]string(nil), p.ExtraArgs...)
			}
			if len(p.Models) > 0 {
				pCopy.Models = append([]string(nil), p.Models...)
			}
			if len(p.Env) > 0 {
				envCopy := make(map[string]string, len(p.Env))
				for k, v := range p.Env {
					envCopy[k] = v
				}
				pCopy.Env = envCopy
			}
			if len(p.Options) > 0 {
				pCopy.Options = cloneOptionsMap(p.Options)
			}
			providers[id] = pCopy
		}
		out.Providers = providers
	}
	return out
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
		if p.StateDir == "" && cfg.HomeDir != "" {
			p.StateDir = cfg.HomeDir
		}
		bin := cmp.Or(strings.TrimSpace(p.BinaryPath), strings.TrimSpace(p.Command))
		combinedArgs := make([]string, 0, len(p.Args)+len(p.ExtraArgs))
		combinedArgs = append(combinedArgs, p.Args...)
		combinedArgs = append(combinedArgs, p.ExtraArgs...)

		var adapter provider.ProviderAdapter
		switch p.Driver {
		case domain.DriverClaude:
			adapter = claude.NewAdapter(claude.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       bin,
				ExtraArgs:    combinedArgs,
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
				Models:       append([]string(nil), p.Models...),
			})
		case domain.DriverCodex:
			adapter = codex.NewAdapter(codex.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       bin,
				ExtraArgs:    combinedArgs,
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
				Models:       append([]string(nil), p.Models...),
			})
		case domain.DriverACP:
			adapter = acp.NewAdapterFromConfig(id, p)
		case domain.DriverAntigravity:
			adapter = antigravity.NewAdapterFromConfig(id, p)
		case domain.DriverGrok:
			adapter = grok.NewAdapterFromConfig(id, p)
		case domain.DriverFx:
			adapter = fx.NewAdapterFromConfig(id, p)
		case domain.DriverKiro:
			adapter = kiro.NewAdapterFromConfig(id, p)
		case domain.DriverACPRegistry:
			adapter = acpregistry.NewAdapterFromConfig(id, p)
		case domain.DriverOpenCode:
			adapter = opencode.NewAdapterFromConfig(id, p)
		case domain.DriverPi:
			adapter = pi.NewAdapter(pi.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       bin,
				Args:         combinedArgs,
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
				Models:       append([]string(nil), p.Models...),
				CacheDir:     filepath.Join(p.StateDir, "providers", "pi"),
			})
		case domain.DriverMuse:
			adapter = muse.NewAdapter(muse.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       bin,
				Args:         combinedArgs,
				Env:          envMapToSlice(p.Env),
				DefaultModel: p.DefaultModel,
				Models:       append([]string(nil), p.Models...),
			})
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
