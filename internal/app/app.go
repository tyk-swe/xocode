package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/claude"
	"github.com/tyk-swe/xocode/internal/provider/codex"
	"github.com/tyk-swe/xocode/internal/provider/pi"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/terminal"
	"github.com/tyk-swe/xocode/internal/textgen"
	"github.com/tyk-swe/xocode/internal/trace"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type Option func(*openConfig)

type openConfig struct {
	homeDir            string
	cfg                *config.Config
	extraAdapters      []provider.ProviderAdapter
	disableCheckpoints bool
	workerCount        int
	workerPollInterval time.Duration
	httpClient         *http.Client
	forgeClient        forge.Client
	acpRegistry        *acpregistry.Client
	vendorUpgrader     *provider.UpgradeCoordinator
	onePassword        secrets.OnePassword
	sshTunnelOpener    SSHTunnelOpener
}

func WithHomeDir(dir string) Option {
	return func(c *openConfig) { c.homeDir = strings.TrimSpace(dir) }
}

func WithConfig(cfg config.Config) Option {
	return func(c *openConfig) {
		cp := cfg
		c.cfg = &cp
	}
}

func WithExtraAdapters(adapters ...provider.ProviderAdapter) Option {
	return func(c *openConfig) {
		for _, a := range adapters {
			if a != nil {
				c.extraAdapters = append(c.extraAdapters, a)
			}
		}
	}
}

func WithDisableCheckpoints(disable bool) Option {
	return func(c *openConfig) { c.disableCheckpoints = disable }
}

func WithWorkerCount(n int) Option {
	return func(c *openConfig) { c.workerCount = n }
}

func WithWorkerPollInterval(d time.Duration) Option {
	return func(c *openConfig) { c.workerPollInterval = d }
}

func WithHTTPClient(client *http.Client) Option {
	return func(c *openConfig) { c.httpClient = client }
}

func WithForgeClient(client forge.Client) Option {
	return func(c *openConfig) { c.forgeClient = client }
}

func WithACPRegistryClient(client acpregistry.Client) Option {
	return func(c *openConfig) {
		cp := client
		c.acpRegistry = &cp
	}
}

func WithOnePassword(op secrets.OnePassword) Option {
	return func(c *openConfig) { c.onePassword = op }
}

func WithSSHTunnelOpener(opener SSHTunnelOpener) Option {
	return func(c *openConfig) { c.sshTunnelOpener = opener }
}

const providerModelDiscoveryTimeout = 8 * time.Second

type cachedProbeEntry struct {
	probe            provider.ProbeResult
	modelsDiscovered bool
}

type preparedProviderReload struct {
	locals   config.LocalProviders
	adapters []provider.ProviderAdapter
}

type adapterProber interface {
	cachedProbe(ctx context.Context, adapter provider.ProviderAdapter) provider.ProbeResult
	cachedProbeAll(ctx context.Context, adapters []provider.ProviderAdapter) []provider.ProbeResult
}

type App struct {
	cfgMu           sync.RWMutex
	cfgWriteMu      sync.Mutex
	moveMu          sync.Mutex
	discovered      config.LocalProviders
	extraAdapters   []provider.ProviderAdapter
	cfg             config.Config
	store           *store.Store
	checkpoints     *checkpoint.Store
	worktreeCache   *checkpoint.WorktreeCheckoutCache
	registry        *provider.Registry
	attachments     attachment.Store
	secrets         *secrets.Store
	mcpOAuth        *mcpOAuthManager
	http            *http.Client
	mcpHTTP         *http.Client
	traceHTTP       *http.Client
	traceSink       *trace.Sink
	githubAccounts  *forge.GitHubAccountResolver
	forgeClient     forge.Client
	prWatcher       *forge.Watcher
	vcs             *vcsCoordinator
	prGuides        *forge.GuideRunner
	textGen         *textgen.Service
	settlement      *settlementSweeper
	worktreeCleanup *worktreeCleanupSweeper
	scheduler       *scheduler.Scheduler
	tools           *mcpserver.Server
	engine          *orchestrator.Engine
	workflows       *workflow.Runner
	recovery        orchestrator.RecoverySummary
	home            homeAccess
	pruner          *dbPruner
	notices         *noticeHub
	keepAwake       *service.KeepAwake
	monitor         *hostMonitor
	acpRegistry     acpregistry.Client
	autoUpdater     *providerAutoUpdater
	sshTunnels      *sshTunnelPool
	peerHTTPClients *peerHTTPClientPool
	terminals       *terminal.Manager
	stopTermCleanup func()

	probeCacheMu      sync.RWMutex
	probeCache        map[domain.ProviderInstanceID]cachedProbeEntry
	probeCacheGen     uint64
	workflowCacheOnce sync.Once
	workflowCache     *workflowDirCache
	scheduleSlots     scheduleSlotCache

	tsStatusMu       sync.RWMutex
	tsStatusProvider TailscaleServeStatusProvider

	closeOnce sync.Once
	closeErr  error
}

func loadOpenConfig(oc openConfig) (config.Config, error) {
	if oc.cfg != nil {
		cfg := *oc.cfg
		cfg.HomeDir = cmp.Or(cfg.HomeDir, oc.homeDir)
		if cfg.HomeDir == "" {
			if resolved, err := config.ResolveHomeDir(); err == nil {
				cfg.HomeDir = resolved
			}
		}
		return cfg, nil
	}
	homeDir := oc.homeDir
	if homeDir == "" {
		var err error
		if homeDir, err = config.ResolveHomeDir(); err != nil {
			return config.Config{}, fmt.Errorf("app: resolve home dir: %w", err)
		}
	}
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		return config.Config{}, fmt.Errorf("app: load config: %w", err)
	}
	return cfg, nil
}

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

	saved, err := loadOpenConfig(oc)
	if err != nil {
		return nil, err
	}
	locals := saved.DiscoverLocalProviders()
	cfg := saved.WithLocalProviders(locals)

	st, access, err := openHome(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	acpHTTP := cmp.Or(oc.httpClient, http.DefaultClient)
	acpReg := acpregistry.Client{HTTP: acpHTTP, IndexURL: acpregistry.DefaultIndexURL}
	if oc.acpRegistry != nil {
		acpReg = *oc.acpRegistry
		acpReg.HTTP = cmp.Or(acpReg.HTTP, acpHTTP)
		acpReg.IndexURL = cmp.Or(acpReg.IndexURL, acpregistry.DefaultIndexURL)
	}
	a := &App{
		discovered:      locals,
		extraAdapters:   slices.Clone(oc.extraAdapters),
		cfg:             saved,
		store:           st,
		home:            access,
		checkpoints:     checkpoint.NewStore(cfg.PrivatePaths()...),
		worktreeCache:   checkpoint.NewWorktreeCheckoutCache(filepath.Join(cfg.HomeDir, "cache", "worktrees")),
		probeCache:      make(map[domain.ProviderInstanceID]cachedProbeEntry),
		workflowCache:   newWorkflowDirCache(),
		traceHTTP:       cmp.Or(oc.httpClient, &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}),
		http:            cmp.Or(oc.httpClient, forge.NewHTTPClient(forge.ConfiguredForgeOrigins(os.Getenv)...)),
		mcpHTTP:         cmp.Or(oc.httpClient, newMCPHTTPClient()),
		acpRegistry:     acpReg,
		sshTunnels:      newSSHTunnelPool(oc.sshTunnelOpener, defaultSSHTunnelIdleTTL, defaultSSHTunnelReapInterval),
		peerHTTPClients: newPeerHTTPClientPool(defaultPeerHTTPClientPoolMaxEntries),
	}
	ready := false
	defer func() {
		if !ready {
			_ = a.Close(context.Background())
		}
	}()

	onePassword := oc.onePassword
	if onePassword == nil {
		onePassword = secrets.NewOnePassword(os.Getenv)
	}
	if a.secrets, err = secrets.New(cfg.HomeDir, onePassword); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	if cfg.Diagnostics.TraceSinkEnabled() && strings.TrimSpace(cfg.HomeDir) != "" {
		if sink, sinkErr := trace.NewSink(trace.SinkConfig{
			Dir:         trace.TracesDir(cfg.HomeDir),
			HomeDir:     cfg.HomeDir,
			MaxBytes:    cfg.Diagnostics.EffectiveTraceMaxBytes(),
			MaxFiles:    cfg.Diagnostics.EffectiveTraceMaxFiles(),
			BatchWindow: cfg.Diagnostics.EffectiveTraceBatchWindow(),
			RedactLiterals: func() []string {
				return collectConfigSecretLiterals(a.Config())
			},
		}); sinkErr == nil {
			a.traceSink = sink
			st.SetTraceRecorder(sink)
		}
	}
	if a.registry, err = buildRegistry(cfg, a.secrets, oc.extraAdapters); err != nil {
		return nil, err
	}
	if a.attachments, err = attachment.New(cfg.HomeDir); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	a.githubAccounts = forge.NewGitHubAccountResolver("gh", func() config.GitHubAccountsConfig {
		return a.Config().GitHub.Accounts
	})
	a.githubAccounts.RepoTrusted = a.isRepoConfigTrusted
	if oc.forgeClient != nil {
		a.forgeClient = oc.forgeClient
	} else {
		gh := forge.NewGitHubClient()
		gh.Accounts = a.githubAccounts
		a.forgeClient = forge.NewRouter(gh, a.http, forge.HostCredentials(os.Getenv))
	}
	if a.secrets != nil && a.mcpHTTP != nil {
		a.secrets.SetHTTPClient(a.mcpHTTP)
	}
	a.mcpOAuth = newMCPOAuthManager()
	a.prGuides = forge.NewGuideRunner(st, a.forgeClient)
	a.textGen = textgen.New(a.Config, a.registry, oc.httpClient, os.Getenv, a.secrets.Get)
	mcpCfg := cfg.MCP
	if !cfg.ManagedPolicy.AllowsExternalMCP() {
		mcpCfg = config.ExternalMCPConfig{}
	}
	if a.tools, err = newToolServer(cfg.HomeDir, mcpCfg); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	_ = a.worktreeCache.Prune(ctx)
	a.engine, err = orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           a.registry,
		Checkpoints:        a.checkpoints,
		WorktreeCache:      a.worktreeCache,
		WorkerCount:        oc.workerCount,
		WorkerPollInterval: oc.workerPollInterval,
		DisableCheckpoints: oc.disableCheckpoints || !cfg.Defaults.AutoCheckpointEnabled(),
		HandoffTokenCap:    func() int { return a.Config().Compaction.HandoffTokenCap },
		CompactionConfig:   func() config.CompactionConfig { return a.Config().Compaction },
		Attachments:        a.attachments,
		Tools:              a.tools,
		TextGen:            a.textGen,
		GlobalHooks:        func() []config.HookConfig { return a.Config().Hooks },
		SessionEnv:         a.resolveSessionEnv,
		PermissionRules:    a,
		MaxRuntimeMode:     cfg.ManagedPolicy.MaxRuntimeMode,
		TraceRecorder:      a.TraceRecorder(),
	})
	if err != nil {
		return nil, fmt.Errorf("app: init orchestrator engine: %w", err)
	}

	agentRunner := NewOrchestratorAgentRunner(a.engine, a.registry, a.Config)
	agentRunner.prober = a
	agentRunner.quotas = st.Usage()
	a.workflows = workflow.NewRunner(st, agentRunner)
	a.scheduler = scheduler.New(st, &a.engine.Threads, &a.engine.Runs,
		scheduler.WithUsageLimitRetry(cfg.Defaults.UsageLimitRetryEnabled()),
		scheduler.WithModelResolver(a.resolveScheduledModelSelection),
		scheduler.WithUsageLimitFailover(a.resolveUsageLimitFailover),
		scheduler.WithIdleCompaction(a.registry.Capabilities),
		scheduler.WithIdleCompactionConfig(func() config.CompactionConfig { return a.Config().Compaction }),
		scheduler.WithSecretStore(a.secrets),
		scheduler.WithTickHook(a.PollWorkflowScheduleTriggers),
	)
	a.prWatcher = forge.NewWatcher(st, &a.engine.Threads, &a.engine.Runs, a.forgeClient,
		forge.WithPollHook(a.pollWorkflowForgeTriggers),
	)
	a.notices = newNoticeHub()
	a.vcs = newVCSCoordinator(
		st,
		a.engine,
		withVCSFetchInterval(cfg.VCS.EffectiveFetchInterval()),
		withVCSNotices(a.notices),
	)
	a.checkpoints.SetRepoMutationHook(a.vcs.Pause)
	a.settlement = newSettlementSweeper(st, a.engine, cfg.Settlement)
	a.worktreeCleanup = newWorktreeCleanupSweeper(st, a.engine, a.worktreeCache, cfg.WorktreeCleanup)
	a.pruner = newDBPruner(st, func() config.DiagnosticsConfig { return a.Config().Diagnostics })
	a.keepAwake = service.NewKeepAwake(cfg.Diagnostics.KeepAwakeEnabled(), nil)
	a.monitor = newHostMonitor(cfg.HomeDir, st, a.keepAwake, a.notices)
	a.terminals = terminal.NewManager(config.TerminalsDir(cfg.HomeDir))
	a.autoUpdater = newProviderAutoUpdater(a, oc.vendorUpgrader)

	a.recovery, err = startEngine(ctx, a.engine, st, a.workflows, a.serveTools)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	if err := a.migrateLegacySSHPeers(ctx); err != nil {
		return nil, fmt.Errorf("app: migrate legacy ssh peers: %w", err)
	}
	a.sshTunnels.Start(context.Background())
	a.settlement.sweepOnce(ctx)
	a.settlement.Start(context.Background())
	a.worktreeCleanup.sweepOnce(ctx)
	a.worktreeCleanup.Start(context.Background())
	if cfg.Diagnostics.PruneIntervalHours > 0 {
		a.pruner.Start(context.Background())
	}
	if cfg.ProviderUpdates.AutoUpdate {
		a.autoUpdater.Start(context.Background())
	}
	a.monitor.Start(context.Background())
	a.secrets.StartSweeper(context.Background(), 0)
	a.workflows.StartTimeoutSweeper(context.Background(), 0)
	a.scheduler.Start(context.Background())
	a.prWatcher.Start(context.Background())
	a.vcs.Start(context.Background())
	a.stopTermCleanup = startTerminalThreadCleanup(a.engine, a.terminals)
	ready = true
	return a, nil
}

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
		if a.worktreeCleanup != nil {
			a.worktreeCleanup.Close()
		}
		if a.settlement != nil {
			a.settlement.Close()
		}
		if a.pruner != nil {
			a.pruner.Close()
		}
		if a.autoUpdater != nil {
			a.autoUpdater.Close()
		}
		if a.monitor != nil {
			a.monitor.Close()
		}
		if a.prWatcher != nil {
			a.prWatcher.Close()
		}
		if a.vcs != nil {
			a.vcs.Close()
		}
		if a.stopTermCleanup != nil {
			a.stopTermCleanup()
		}
		if a.terminals != nil {
			errs = append(errs, a.terminals.Close())
		}
		if a.scheduler != nil {
			a.scheduler.Close()
		}
		if a.secrets != nil {
			a.secrets.Stop()
		}
		if a.mcpOAuth != nil {
			a.mcpOAuth.Close()
		}
		if a.sshTunnels != nil {
			a.sshTunnels.Close()
		}
		if a.peerHTTPClients != nil {
			a.peerHTTPClients.Close()
		}
		if a.tools != nil {
			toolsCtx, toolsCancel := context.WithTimeout(ctx, 2*time.Second)
			errs = append(errs, a.tools.Shutdown(toolsCtx))
			toolsCancel()
		}
		if a.prGuides != nil {
			a.prGuides.Close()
		}
		if a.workflows != nil {
			errs = append(errs, a.workflows.Shutdown(ctx))
		}
		if a.engine != nil {
			errs = append(errs, a.engine.Close(ctx))
		}
		if a.worktreeCache != nil {
			errs = append(errs, a.worktreeCache.Close())
		}
		if a.store != nil {
			errs = append(errs, a.store.Close())
		}
		if a.traceSink != nil {
			errs = append(errs, a.traceSink.Close(ctx))
		}
		if a.home.release != nil {
			errs = append(errs, a.home.release())
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

func (a *App) TraceRecorder() trace.Recorder {
	if a == nil || a.traceSink == nil {
		return nil
	}
	return a.traceSink
}

func (a *App) FlushTraces(ctx context.Context) error {
	if a == nil || a.traceSink == nil {
		return nil
	}
	return a.traceSink.Flush(ctx)
}

func (a *App) Config() config.Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg.WithLocalProviders(a.discovered).Clone()
}

func (a *App) StoredConfigForEdit() (config.Config, string, error) {
	a.cfgMu.RLock()
	fallback := a.cfg.Clone()
	a.cfgMu.RUnlock()

	var current config.Config
	var hash string
	err := config.WithLock(fallback.HomeDir, func(dir string) error {
		cfg, h, err := config.LoadEditable(dir, fallback)
		if err != nil {
			return err
		}
		current = cfg
		hash = h
		return nil
	})
	return current, hash, err
}

func (a *App) SaveConfigChecked(cfg config.Config, expectedHash string, createOnly bool) (config.Config, bool, error) {
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()

	a.cfgMu.RLock()
	prev := a.cfg.Clone()
	a.cfgMu.RUnlock()

	var saved config.Config
	var prepared *preparedProviderReload
	if err := config.WithLock(prev.HomeDir, func(dir string) error {
		path := config.ConfigPath(dir)
		if createOnly {
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("%w: config file %s already exists (use --force to overwrite)", os.ErrExist, path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if expectedHash != "" {
			_, currentHash, err := config.LoadEditable(dir, prev)
			if err != nil {
				return err
			}
			if currentHash != expectedHash {
				return config.ErrConfigConflict
			}
		}
		cfg.HomeDir = dir
		loaded, prep, err := a.prepareAndSaveConfig(prev, cfg)
		if err != nil {
			return err
		}
		saved = loaded
		prepared = prep
		return nil
	}); err != nil {
		return config.Config{}, false, err
	}

	a.cfgMu.Lock()
	if prepared != nil {
		a.applyProviderReloadLocked(*prepared)
	}
	a.cfg = saved.Clone()
	effective := a.cfg.WithLocalProviders(a.discovered).Clone()
	a.cfgMu.Unlock()
	a.invalidateUsageLimitFailoverCache()
	if a.vcs != nil && prev.VCS.EffectiveFetchInterval() != saved.VCS.EffectiveFetchInterval() {
		a.vcs.SetFetchInterval(saved.VCS.EffectiveFetchInterval())
	}

	restartRequired := configChangeRequiresRestart(prev, saved)
	return effective, restartRequired, nil
}

func (a *App) SubscribeWorkflowsTracked(buffer int) *workflow.WorkflowSubscription {
	return a.workflows.SubscribeTracked(buffer)
}

func (a *App) StateVersion() int64 {
	return 1 + a.engine.ProjectVersion() + a.workflows.EventVersion()
}

func (a *App) UpdateConfig(fn func(*config.Config) error) (config.Config, error) {
	a.cfgWriteMu.Lock()
	defer a.cfgWriteMu.Unlock()

	a.cfgMu.RLock()
	prev := a.cfg.Clone()
	a.cfgMu.RUnlock()

	var saved config.Config
	var prepared *preparedProviderReload
	if err := config.WithLock(prev.HomeDir, func(dir string) error {
		next, _, err := config.LoadEditable(dir, prev)
		if err != nil {
			return err
		}
		prevProvider := next.Defaults.Provider
		prevModel := next.Defaults.Model
		prevUseWorktree := next.Defaults.UseWorktree
		prevStartFromOrigin := next.NewWorktreesStartFromOrigin
		if err := fn(&next); err != nil {
			return err
		}
		if next.Defaults.Provider != prevProvider {
			next.Explicit.Provider = next.Defaults.Provider != ""
		}
		if next.Defaults.Model != prevModel {
			next.Explicit.Model = next.Defaults.Model != ""
		}
		if next.Defaults.UseWorktree != prevUseWorktree {
			next.Explicit.UseWorktree = true
		}
		if next.NewWorktreesStartFromOrigin != prevStartFromOrigin {
			next.Explicit.StartFromOrigin = true
		}
		next.HomeDir = dir
		loaded, prep, err := a.prepareAndSaveConfig(prev, next)
		if err != nil {
			return err
		}
		saved = loaded
		prepared = prep
		return nil
	}); err != nil {
		return config.Config{}, err
	}

	a.cfgMu.Lock()
	if prepared != nil {
		a.applyProviderReloadLocked(*prepared)
	}
	a.cfg = saved.Clone()
	effective := a.cfg.WithLocalProviders(a.discovered).Clone()
	a.cfgMu.Unlock()
	a.invalidateUsageLimitFailoverCache()
	if a.vcs != nil && prev.VCS.EffectiveFetchInterval() != saved.VCS.EffectiveFetchInterval() {
		a.vcs.SetFetchInterval(saved.VCS.EffectiveFetchInterval())
	}

	return effective, nil
}

func (a *App) invalidateUsageLimitFailoverCache() {
	if a != nil && a.scheduler != nil {
		a.scheduler.InvalidateUsageLimitFailoverCache()
	}
}

func (a *App) prepareAndSaveConfig(prev, next config.Config) (config.Config, *preparedProviderReload, error) {
	sysPolicy, err := config.LoadManagedPolicy()
	if err != nil {
		return config.Config{}, nil, err
	}
	activePolicy := sysPolicy
	if !activePolicy.Active && prev.ManagedPolicy.Active {
		activePolicy = prev.ManagedPolicy
	}
	if err := activePolicy.ValidateConfigWrite(next); err != nil {
		return config.Config{}, nil, err
	}
	if activePolicy.Active && !next.ManagedPolicy.Active {
		next.ManagedPolicy = activePolicy.Clone()
	}
	if err := config.Validate(next); err != nil {
		return config.Config{}, nil, err
	}
	raw, err := config.Encode(next)
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("encode config: %w", err)
	}
	loaded, err := config.Parse(next.HomeDir, raw)
	if err != nil {
		return config.Config{}, nil, err
	}
	if !loaded.ManagedPolicy.Active && activePolicy.Active {
		loaded = activePolicy.Apply(loaded)
	}
	var prepared *preparedProviderReload
	if !reflect.DeepEqual(prev.Providers, loaded.Providers) {
		p, err := a.prepareProviderReload(loaded)
		if err != nil {
			return config.Config{}, nil, err
		}
		prepared = &p
	}
	if err := config.Save(next); err != nil {
		return config.Config{}, nil, err
	}
	return loaded, prepared, nil
}

func (a *App) prepareProviderReload(next config.Config) (preparedProviderReload, error) {
	locals := next.DiscoverLocalProviders()
	effective := next.WithLocalProviders(locals)
	adapters, err := buildAdapters(effective, a.secrets, a.extraAdapters)
	if err != nil {
		return preparedProviderReload{}, err
	}
	for _, adapter := range adapters {
		if adapter == nil {
			return preparedProviderReload{}, fmt.Errorf("cannot register nil provider adapter")
		}
		if adapter.InstanceID() == "" {
			return preparedProviderReload{}, fmt.Errorf("provider adapter must declare a non-empty instance id")
		}
	}
	return preparedProviderReload{locals: locals, adapters: adapters}, nil
}

func (a *App) applyProviderReloadLocked(prepared preparedProviderReload) {
	_ = a.registry.ReplaceAll(prepared.adapters)
	a.discovered = prepared.locals
	a.probeCacheMu.Lock()
	clear(a.probeCache)
	a.probeCacheGen++
	a.probeCacheMu.Unlock()
}

func configChangeRequiresRestart(prev, next config.Config) bool {
	if prev.EffectiveDBPath() != next.EffectiveDBPath() {
		return true
	}
	if !reflect.DeepEqual(prev.Server, next.Server) {
		return true
	}
	if prev.MCP != next.MCP {
		return true
	}
	if !reflect.DeepEqual(prev.Settlement, next.Settlement) {
		return true
	}
	if !reflect.DeepEqual(prev.WorktreeCleanup, next.WorktreeCleanup) {
		return true
	}
	if !reflect.DeepEqual(prev.Diagnostics, next.Diagnostics) {
		return true
	}
	if prev.Defaults.AutoCheckpointEnabled() != next.Defaults.AutoCheckpointEnabled() {
		return true
	}
	if prev.Defaults.UsageLimitRetryEnabled() != next.Defaults.UsageLimitRetryEnabled() {
		return true
	}
	return false
}

func (a *App) Store() *store.Store { return a.store }

func (a *App) Checkpoints() *checkpoint.Store { return a.checkpoints }

func (a *App) Registry() *provider.Registry { return a.registry }

func (a *App) Engine() *orchestrator.Engine { return a.engine }

func (a *App) Workflows() *workflow.Runner { return a.workflows }

func (a *App) RecoverySummary() orchestrator.RecoverySummary { return a.recovery }

func (a *App) TUIBackend() tui.Backend {
	return NewTUIBackend(a)
}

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
	id := domain.NewProjectID()
	project, err := a.engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{ID: id, WorkspaceRoot: canon})
	return project, project.ID == id, err
}

func isExplicitWorkspacePath(raw string) bool {
	return filepath.IsAbs(strings.TrimSpace(raw))
}

func (a *App) ResolveProject(ctx context.Context, idOrPath string) (domain.Project, error) {
	q := strings.TrimSpace(idOrPath)
	if q == "" {
		return domain.Project{}, fmt.Errorf("project identifier or path is required")
	}

	if p, ok, err := a.store.Projects().Get(ctx, domain.ProjectID(q), false); err != nil {
		return domain.Project{}, err
	} else if ok {
		return p, nil
	}

	if isExplicitWorkspacePath(q) {
		var roots []string
		if canon, err := canonicalizeWorkspacePath(ctx, q); err == nil {
			roots = append(roots, canon)
		} else if canon, cerr := checkpoint.CanonicalizePath(q); cerr == nil {
			roots = append(roots, canon)
		}
		if abs, err := filepath.Abs(q); err == nil {
			roots = append(roots, filepath.Clean(abs))
		}
		for _, root := range roots {
			if p, ok, err := a.engine.Projects.FindActiveByWorkspaceRoot(ctx, root); err != nil {
				return domain.Project{}, err
			} else if ok {
				return p, nil
			}
		}
	}

	all, err := a.ListProjects(ctx)
	if err != nil {
		return domain.Project{}, err
	}
	var matches []domain.Project
	for _, p := range all {
		if strings.EqualFold(p.Title, q) || strings.HasPrefix(string(p.ID), q) {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return domain.Project{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, q)
	default:
		return domain.Project{}, fmt.Errorf("ambiguous project %q matches %d projects", q, len(matches))
	}
}

func (a *App) ResolveModelSelection(
	project *domain.Project,
	providerOverride domain.ProviderInstanceID,
	modelOverride string,
) (domain.ModelSelection, error) {
	selection, _, err := a.resolveSelectionWithFallback(context.Background(), project, domain.ModelSelection{InstanceID: providerOverride, Model: modelOverride})
	return selection, err
}

func (a *App) probeCacheGeneration() uint64 {
	a.probeCacheMu.RLock()
	gen := a.probeCacheGen
	a.probeCacheMu.RUnlock()
	return gen
}

func (a *App) ProviderCatalog() []provider.ProbeResult {
	adapters := a.registry.List()
	catalog := make([]provider.ProbeResult, 0, len(adapters))
	a.probeCacheMu.RLock()
	defer a.probeCacheMu.RUnlock()
	for _, adapter := range adapters {
		id := adapter.InstanceID()
		cached := a.probeCache[id].probe
		catalog = append(catalog, provider.ProbeResult{
			InstanceID: id, DisplayName: adapter.DisplayName(), Driver: adapter.Driver(),
			Models: cloneModelInfos(cached.Models), DefaultModel: cached.DefaultModel,
		})
	}
	return catalog
}

func (a *App) ProbeProviders(ctx context.Context) []provider.ProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := a.probeCacheGeneration()
	cfg := a.Config()
	results := a.registry.ProbeAll(ctx)
	for i := range results {
		results[i] = applyConfigAndPolicyToProbe(results[i], cfg)
	}
	a.probeCacheMu.Lock()
	defer a.probeCacheMu.Unlock()
	for i := range results {
		id := results[i].InstanceID
		entry, ok := a.probeCache[id]
		if ok && entry.modelsDiscovered {
			if len(entry.probe.Models) > 0 {
				results[i].Models = cloneModelInfos(entry.probe.Models)
			}
			if entry.probe.DefaultModel != "" {
				results[i].DefaultModel = entry.probe.DefaultModel
			}
		}
		if ctx.Err() == nil && a.probeCacheGen == gen {
			a.probeCache[id] = cachedProbeEntry{
				probe:            cloneProbeResult(results[i]),
				modelsDiscovered: ok && entry.modelsDiscovered,
			}
		}
	}
	return results
}

type DiscoveredProviderModels struct {
	Probe  provider.ProbeResult
	Source string
}

func (a *App) DiscoverAllProviderModels(ctx context.Context) []DiscoveredProviderModels {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := a.probeCacheGeneration()
	adapters := a.registry.List()
	results := make([]DiscoveredProviderModels, len(adapters))
	var wg sync.WaitGroup
	for i, adapter := range adapters {
		wg.Go(func() {
			res, source := a.discoverAdapterModels(ctx, adapter)
			results[i] = DiscoveredProviderModels{Probe: res, Source: source}
		})
	}
	wg.Wait()

	out := make([]DiscoveredProviderModels, len(results))
	a.probeCacheMu.Lock()
	for i, entry := range results {
		if ctx.Err() == nil && a.probeCacheGen == gen {
			a.probeCache[entry.Probe.InstanceID] = cachedProbeEntry{
				probe:            cloneProbeResult(entry.Probe),
				modelsDiscovered: true,
			}
		}
		out[i] = DiscoveredProviderModels{Probe: cloneProbeResult(entry.Probe), Source: entry.Source}
	}
	a.probeCacheMu.Unlock()
	return out
}

func (a *App) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	discovered := a.DiscoverAllProviderModels(ctx)
	out := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(discovered))
	for _, entry := range discovered {
		out[entry.Probe.InstanceID] = entry.Probe
	}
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
	gen := a.probeCacheGeneration()
	res, source := a.discoverAdapterModels(ctx, adapter)
	if ctx.Err() == nil {
		a.probeCacheMu.Lock()
		if a.probeCacheGen == gen {
			a.probeCache[res.InstanceID] = cachedProbeEntry{
				probe:            cloneProbeResult(res),
				modelsDiscovered: true,
			}
		}
		a.probeCacheMu.Unlock()
	}
	return cloneProbeResult(res), source, nil
}

func (a *App) CachedProviderModels(ctx context.Context) []provider.ProbeResult {
	adapters := a.registry.List()
	a.probeCacheMu.RLock()
	cached := make([]provider.ProbeResult, 0, len(adapters))
	allCached := true
	for _, adapter := range adapters {
		entry, ok := a.probeCache[adapter.InstanceID()]
		if !ok || !entry.modelsDiscovered {
			allCached = false
			break
		}
		cached = append(cached, cloneProbeResult(entry.probe))
	}
	a.probeCacheMu.RUnlock()
	if allCached {
		return cached
	}
	return a.refreshProviderModels(ctx)
}

func (a *App) cachedProbe(ctx context.Context, adapter provider.ProviderAdapter) provider.ProbeResult {
	id := adapter.InstanceID()
	a.probeCacheMu.RLock()
	entry, ok := a.probeCache[id]
	gen := a.probeCacheGen
	a.probeCacheMu.RUnlock()
	if ok {
		return cloneProbeResult(entry.probe)
	}
	res := applyConfigAndPolicyToProbe(adapter.Probe(ctx), a.Config())
	if ctx.Err() != nil {
		return cloneProbeResult(res)
	}
	a.probeCacheMu.Lock()
	defer a.probeCacheMu.Unlock()
	if existing, exists := a.probeCache[id]; exists && existing.modelsDiscovered {
		return cloneProbeResult(existing.probe)
	}
	if a.probeCacheGen == gen {
		a.probeCache[id] = cachedProbeEntry{probe: cloneProbeResult(res)}
	}
	return cloneProbeResult(res)
}

func (a *App) cachedProbeAll(ctx context.Context, adapters []provider.ProviderAdapter) []provider.ProbeResult {
	results := make([]provider.ProbeResult, len(adapters))
	var missingIdx []int
	a.probeCacheMu.RLock()
	gen := a.probeCacheGen
	for i, adapter := range adapters {
		if entry, ok := a.probeCache[adapter.InstanceID()]; ok {
			results[i] = cloneProbeResult(entry.probe)
		} else {
			missingIdx = append(missingIdx, i)
		}
	}
	a.probeCacheMu.RUnlock()
	if len(missingIdx) == 0 {
		return results
	}
	cfg := a.Config()
	probed := make([]provider.ProbeResult, len(missingIdx))
	var wg sync.WaitGroup
	for j, idx := range missingIdx {
		wg.Go(func() {
			probed[j] = applyConfigAndPolicyToProbe(adapters[idx].Probe(ctx), cfg)
		})
	}
	wg.Wait()
	a.probeCacheMu.Lock()
	for j, idx := range missingIdx {
		id := adapters[idx].InstanceID()
		if existing, exists := a.probeCache[id]; exists && existing.modelsDiscovered {
			results[idx] = cloneProbeResult(existing.probe)
			continue
		}
		if ctx.Err() == nil && a.probeCacheGen == gen {
			a.probeCache[id] = cachedProbeEntry{probe: cloneProbeResult(probed[j])}
		}
		results[idx] = cloneProbeResult(probed[j])
	}
	a.probeCacheMu.Unlock()
	return results
}

func (a *App) refreshProviderModels(ctx context.Context) []provider.ProbeResult {
	discovered := a.DiscoverAllProviderModels(ctx)
	out := make([]provider.ProbeResult, len(discovered))
	for i, entry := range discovered {
		out[i] = entry.Probe
	}
	return out
}

func (a *App) discoverAdapterModels(ctx context.Context, adapter provider.ProviderAdapter) (provider.ProbeResult, string) {
	cfg := a.Config()
	res := applyConfigAndPolicyToProbe(adapter.Probe(ctx), cfg)
	pcfg, configured := cfg.Providers[adapter.InstanceID()]
	if (configured && !pcfg.IsEnabled()) || !res.Available {
		return res, "fallback"
	}

	discCtx, cancel := context.WithTimeout(ctx, providerModelDiscoveryTimeout)
	catalog, err := adapter.DiscoverModels(discCtx)
	cancel()
	if err != nil {
		return res, "fallback"
	}

	if len(catalog.Models) > 0 {
		res.Models = provider.MergeModelCatalog(catalog.Models, nil, pcfg.Models)
	} else if len(pcfg.Models) > 0 {
		res.Models = provider.MergeModelCatalog(nil, res.Models, pcfg.Models)
	}
	candidateDefault := cmp.Or(catalog.DefaultModel, res.DefaultModel, provider.ResolveDefaultModel(res.Models, pcfg.DefaultModel))
	res.Models, res.DefaultModel = provider.ApplyModelVisibility(res.Models, candidateDefault, pcfg.HiddenModels, pcfg.ModelOrder)
	return res, cmp.Or(catalog.Source, "fallback")
}

func (a *App) MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	a.moveMu.Lock()
	defer a.moveMu.Unlock()
	shells, err := a.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return err
	}
	orders, err := domain.PlanThreadMove(shells, threadID, direction)
	if err != nil {
		return err
	}
	for _, order := range orders {
		command := domain.ThreadOrderSetCommand{
			BaseCommand: domain.NewBaseCommand(order.ThreadID, domain.CmdThreadOrderSet),
			Order:       order.Order,
		}
		if _, err := a.engine.Dispatch(ctx, command); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) loadThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	proj, ok, err := a.engine.Threads.GetThreadProjection(ctx, threadID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
	}
	return proj, nil
}

type quotaLookup interface {
	ListProviderQuotas(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error)
}

type modelResolveOptions struct {
	allowQuotaFailover    bool
	replaceHidden         bool
	forcePrimaryExhausted bool
	now                   time.Time
}

func (a *App) usageQuotas() quotaLookup {
	if a == nil || a.store == nil {
		return nil
	}
	return a.store.Usage()
}

func (a *App) resolveSelectionWithFallback(ctx context.Context, project *domain.Project, explicit domain.ModelSelection) (domain.ModelSelection, *choices.ProviderFallback, error) {
	effectiveProject := project
	if project != nil && project.DefaultModelSelection == nil {
		if resolved, err := a.ResolveProjectSettings(*project); err == nil && resolved.DefaultModelSelection.Source == config.TierRepo {
			cp := *project
			sel := resolved.DefaultModelSelection.Value
			cp.DefaultModelSelection = &sel
			effectiveProject = &cp
		}
	}
	opts := modelResolveOptions{
		allowQuotaFailover: explicit.InstanceID == "" && strings.TrimSpace(explicit.Model) == "",
		replaceHidden:      strings.TrimSpace(explicit.Model) == "",
	}
	return resolveModelSelectionWithOptions(ctx, a.Config(), a.registry, a, a.usageQuotas(), effectiveProject, explicit, opts)
}

func (a *App) resolveScheduledModelSelection(ctx context.Context, projectID domain.ProjectID, requested domain.ModelSelection) (domain.ModelSelection, string, error) {
	var project *domain.Project
	if projectID != "" {
		if p, ok, err := a.engine.Projects.GetProject(ctx, projectID); err == nil && ok {
			project = &p
		}
	}
	opts := modelResolveOptions{
		allowQuotaFailover: true,
		replaceHidden:      true,
	}
	selection, fallback, err := resolveModelSelectionWithOptions(ctx, a.Config(), a.registry, a, a.usageQuotas(), project, requested, opts)
	if err != nil {
		return domain.ModelSelection{}, "", err
	}
	return selection, fallback.Notice(), nil
}

func (a *App) resolveUsageLimitFailover(ctx context.Context, projectID domain.ProjectID, primary domain.ModelSelection, now time.Time) (domain.ModelSelection, string, bool) {
	var project *domain.Project
	if projectID != "" {
		if p, ok, err := a.engine.Projects.GetProject(ctx, projectID); err == nil && ok {
			project = &p
		}
	}
	opts := modelResolveOptions{
		allowQuotaFailover:    true,
		replaceHidden:         true,
		forcePrimaryExhausted: true,
		now:                   now,
	}
	selection, fallback, err := resolveModelSelectionWithOptions(ctx, a.Config(), a.registry, a, a.usageQuotas(), project, primary, opts)
	if err != nil || fallback == nil {
		return domain.ModelSelection{}, "", false
	}
	if selection.InstanceID == primary.InstanceID && selection.Model == primary.Model {
		return domain.ModelSelection{}, "", false
	}
	return selection, fallback.Notice(), true
}

const noAvailableProvidersErrMsg = "no enabled coding-agent providers are available; install one with `xocode provider install <agent-id>`, add a custom agent with `xocode provider add-acp <id> --command <cmd>`, or run `xocode doctor` to inspect provider status"

func resolveModelSelection(ctx context.Context, cfg config.Config, reg *provider.Registry, prober adapterProber, project *domain.Project, explicit domain.ModelSelection) (domain.ModelSelection, *choices.ProviderFallback, error) {
	return resolveModelSelectionWithOptions(ctx, cfg, reg, prober, nil, project, explicit, modelResolveOptions{
		allowQuotaFailover: explicit.InstanceID == "" && strings.TrimSpace(explicit.Model) == "",
		replaceHidden:      strings.TrimSpace(explicit.Model) == "",
	})
}

func resolveModelSelectionWithOptions(
	ctx context.Context,
	cfg config.Config,
	reg *provider.Registry,
	prober adapterProber,
	quotas quotaLookup,
	project *domain.Project,
	explicit domain.ModelSelection,
	opts modelResolveOptions,
) (domain.ModelSelection, *choices.ProviderFallback, error) {
	adapters := reg.List()
	if len(adapters) == 0 {
		return domain.ModelSelection{}, nil, errors.New(noAvailableProvidersErrMsg)
	}
	ids := make([]domain.ProviderInstanceID, len(adapters))
	for i, ad := range adapters {
		ids[i] = ad.InstanceID()
	}

	probeOne := func(adapter provider.ProviderAdapter) provider.ProbeResult {
		if prober != nil {
			return prober.cachedProbe(ctx, adapter)
		}
		return applyConfigAndPolicyToProbe(adapter.Probe(ctx), cfg)
	}
	probeAll := func(list []provider.ProviderAdapter) []provider.ProbeResult {
		if prober != nil {
			return prober.cachedProbeAll(ctx, list)
		}
		all := reg.ProbeAll(ctx)
		for i := range all {
			all[i] = applyConfigAndPolicyToProbe(all[i], cfg)
		}
		return all
	}

	hasProjectDefault := project != nil && project.DefaultModelSelection != nil && project.DefaultModelSelection.InstanceID != ""
	var available []domain.ProviderInstanceID
	var defaultUnavailableReason string
	if explicit.InstanceID == "" && !hasProjectDefault && !cfg.HasExplicitDefaultProvider() && !cfg.HasExplicitDefaultModel() {
		if cfg.Defaults.Provider != "" {
			if defAdapter, ok := reg.Get(cfg.Defaults.Provider); ok {
				defProbe := probeOne(defAdapter)
				if defProbe.Available {
					available = []domain.ProviderInstanceID{cfg.Defaults.Provider}
				} else {
					defaultUnavailableReason = cmp.Or(strings.TrimSpace(defProbe.Error), strings.TrimSpace(defProbe.Detail), "unavailable")
				}
			} else {
				defaultUnavailableReason = "not registered"
			}
		}
		if len(available) == 0 {
			for _, probe := range probeAll(adapters) {
				if probe.Available {
					available = append(available, probe.InstanceID)
				}
			}
			if len(available) == 0 {
				return domain.ModelSelection{}, nil, errors.New(noAvailableProvidersErrMsg)
			}
		}
	}

	selection, fallback := choices.ModelWithAvailabilityResult(cfg, project, explicit, ids, available)
	if fallback != nil && defaultUnavailableReason != "" && fallback.Requested == cfg.Defaults.Provider {
		fallback.Reason = defaultUnavailableReason
	}
	adapter, err := reg.MustGet(selection.InstanceID)
	if err != nil {
		return domain.ModelSelection{}, nil, fmt.Errorf("provider %q is not registered", selection.InstanceID)
	}
	var primaryProbe *provider.ProbeResult
	getPrimaryProbe := func() provider.ProbeResult {
		if primaryProbe == nil {
			p := probeOne(adapter)
			primaryProbe = &p
		}
		return *primaryProbe
	}
	if selection.Model == "" && !adapter.Driver().SpeaksACP() {
		probe := getPrimaryProbe()
		selection.Model = provider.ResolveDefaultModel(probe.Models, probe.DefaultModel)
	}
	if opts.replaceHidden {
		pcfg := cfg.Providers[selection.InstanceID]
		if provider.IsModelHidden(selection.Model, pcfg.HiddenModels) {
			requestedModel := selection.Model
			probe := getPrimaryProbe()
			replaced := provider.ReplaceHiddenModel(requestedModel, probe.Models, pcfg.HiddenModels)
			if replaced == "" && !adapter.Driver().SpeaksACP() {
				return domain.ModelSelection{}, nil, fmt.Errorf(
					"all models for provider %q are hidden by providers.%s.hidden_models; unhide a model or specify one explicitly",
					selection.InstanceID, selection.InstanceID,
				)
			}
			selection.Model = replaced
			if fallback == nil {
				fallback = &choices.ProviderFallback{
					Requested:      selection.InstanceID,
					RequestedModel: requestedModel,
					Selected:       selection.InstanceID,
					SelectedModel:  replaced,
					Reason:         "hidden by provider configuration",
				}
			} else {
				fallback.SelectedModel = replaced
			}
		}
	}

	if opts.allowQuotaFailover {
		now := opts.now
		if now.IsZero() {
			now = time.Now().UTC()
		}
		exhausted := opts.forcePrimaryExhausted
		if !exhausted && quotas != nil {
			if snaps, qErr := quotas.ListProviderQuotas(ctx, selection.InstanceID); qErr == nil {
				_, exhausted = exhaustedUsageWindow(snaps, now)
			}
		}
		if exhausted {
			if fbSel, fbNotice, ok := resolveQuotaFallback(ctx, cfg, reg, probeOne, quotas, selection, now); ok {
				return fbSel, fbNotice, nil
			}
		}
	}
	return selection, fallback, nil
}

func exhaustedUsageWindow(snapshots []domain.RateLimitSnapshot, now time.Time) (*domain.QuotaWindow, bool) {
	var picked *domain.QuotaWindow
	for _, snap := range snapshots {
		for _, w := range snap.Windows {
			if w.UsedPercent < 100 {
				continue
			}
			if w.ResetsAt != nil && !w.ResetsAt.After(now) {
				continue
			}
			candidate := w
			if picked == nil {
				picked = &candidate
				continue
			}
			if candidate.ResetsAt != nil && (picked.ResetsAt == nil || candidate.ResetsAt.After(*picked.ResetsAt)) {
				picked = &candidate
			}
		}
	}
	return picked, picked != nil
}

func resolveQuotaFallback(
	ctx context.Context,
	cfg config.Config,
	reg *provider.Registry,
	probeOne func(provider.ProviderAdapter) provider.ProbeResult,
	quotas quotaLookup,
	primary domain.ModelSelection,
	now time.Time,
) (domain.ModelSelection, *choices.ProviderFallback, bool) {
	fbID := domain.ProviderInstanceID(strings.TrimSpace(string(cfg.Defaults.FallbackProvider)))
	if fbID == "" {
		return domain.ModelSelection{}, nil, false
	}
	pcfg, configured := cfg.Providers[fbID]
	if !configured || !pcfg.IsEnabled() {
		return domain.ModelSelection{}, nil, false
	}
	fbAdapter, ok := reg.Get(fbID)
	if !ok || !cfg.ManagedPolicy.AllowsDriver(fbAdapter.Driver()) {
		return domain.ModelSelection{}, nil, false
	}
	fbProbe := probeOne(fbAdapter)
	if !fbProbe.Available || fbProbe.AuthRequired {
		return domain.ModelSelection{}, nil, false
	}
	if quotas != nil {
		if snaps, err := quotas.ListProviderQuotas(ctx, fbID); err == nil {
			if _, exhausted := exhaustedUsageWindow(snaps, now); exhausted {
				return domain.ModelSelection{}, nil, false
			}
		}
	}
	visibleModels, visibleDefault := provider.ApplyModelVisibility(
		fbProbe.Models,
		cmp.Or(fbProbe.DefaultModel, pcfg.DefaultModel),
		pcfg.HiddenModels,
		pcfg.ModelOrder,
	)
	fbModel := cmp.Or(strings.TrimSpace(cfg.Defaults.FallbackModel), visibleDefault, provider.ResolveDefaultModel(visibleModels, pcfg.DefaultModel))
	fbModel = provider.ReplaceHiddenModel(fbModel, visibleModels, pcfg.HiddenModels)
	if fbModel == "" && !fbAdapter.Driver().SpeaksACP() {
		fbModel = provider.FirstListedModel(visibleModels)
	}
	if fbID == primary.InstanceID && fbModel == primary.Model {
		return domain.ModelSelection{}, nil, false
	}
	options := map[string]any{}
	if cfg.Defaults.Effort != "" {
		options["effort"] = cfg.Defaults.Effort
	}
	if cfg.Defaults.FastMode {
		options["fastMode"] = true
	}
	if len(options) == 0 {
		options = nil
	}
	return domain.ModelSelection{
			InstanceID: fbID,
			Model:      fbModel,
			Options:    options,
		}, &choices.ProviderFallback{
			Requested:      primary.InstanceID,
			RequestedModel: primary.Model,
			Selected:       fbID,
			SelectedModel:  fbModel,
			Reason:         "usage limit reached",
		}, true
}

func applyConfigAndPolicyToProbe(res provider.ProbeResult, cfg config.Config) provider.ProbeResult {
	res = applyPolicyToProbe(res, cfg.ManagedPolicy)
	pcfg, ok := cfg.Providers[res.InstanceID]
	if !ok || (len(pcfg.HiddenModels) == 0 && len(pcfg.ModelOrder) == 0) {
		return res
	}
	res.Models, res.DefaultModel = provider.ApplyModelVisibility(res.Models, res.DefaultModel, pcfg.HiddenModels, pcfg.ModelOrder)
	return res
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
	res.Models = cloneModelInfos(res.Models)
	res.AuthMethods = slices.Clone(res.AuthMethods)
	res.Capabilities.RuntimePolicy.SupportedRuntimeModes = slices.Clone(res.Capabilities.RuntimePolicy.SupportedRuntimeModes)
	return res
}

func applyPolicyToProbe(res provider.ProbeResult, policy config.ManagedPolicyState) provider.ProbeResult {
	if !policy.Active || policy.MaxRuntimeMode == "" {
		return res
	}
	modes := res.Capabilities.RuntimePolicy.SupportedRuntimeModes
	if len(modes) == 0 {
		return res
	}
	filtered := make([]domain.RuntimeMode, 0, len(modes))
	for _, m := range modes {
		if policy.AllowsRuntimeMode(m) {
			filtered = append(filtered, m)
		}
	}
	res.Capabilities.RuntimePolicy.SupportedRuntimeModes = filtered
	return res
}

func (a *App) WriteTempSecret(_ context.Context, value string) (string, error) {
	if a.secrets == nil {
		return "", errors.New("secret store is unavailable")
	}
	return a.secrets.WriteLiteralTempFile(value)
}

func (a *App) DeleteTempSecret(_ context.Context, path string) error {
	if a.secrets == nil {
		return errors.New("secret store is unavailable")
	}
	return a.secrets.DeleteTempFile(path)
}

func buildRegistry(cfg config.Config, secretStore *secrets.Store, extra []provider.ProviderAdapter) (*provider.Registry, error) {
	adapters, err := buildAdapters(cfg, secretStore, extra)
	if err != nil {
		return nil, err
	}
	reg := provider.NewRegistry()
	if err := reg.ReplaceAll(adapters); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	return reg, nil
}

func (a *App) isRepoConfigTrusted(ctx context.Context, repoRoot, trustHash string) bool {
	if a == nil || a.store == nil || strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(trustHash) == "" {
		return false
	}
	candidates := make([]string, 0, 2)
	if canon, err := checkpoint.CanonicalizePath(repoRoot); err == nil && canon != "" {
		candidates = append(candidates, canon)
	}
	if mainRoot, err := checkpoint.MainRepoRoot(ctx, repoRoot); err == nil && mainRoot != "" && !slices.Contains(candidates, mainRoot) {
		candidates = append(candidates, mainRoot)
	}
	for _, root := range candidates {
		project, ok, err := a.store.Projects().FindActiveByWorkspaceRoot(ctx, root)
		if err != nil || !ok {
			continue
		}
		if project.TrustedRepoScripts != nil && project.TrustedRepoScripts.ScriptsHash == trustHash {
			return true
		}
	}
	return false
}

func hasExplicitGitHubTokenSecretEnv(secretEnv map[string]domain.SecretRef) bool {
	for k, ref := range secretEnv {
		if strings.TrimSpace(string(ref)) == "" {
			continue
		}
		switch k {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			return true
		}
	}
	return false
}

func (a *App) resolveSessionEnv(ctx context.Context, instanceID domain.ProviderInstanceID, cwd string) (map[string]string, error) {
	if a == nil || a.githubAccounts == nil || strings.TrimSpace(cwd) == "" {
		return nil, nil
	}
	if prov, ok := a.Config().Providers[instanceID]; ok && (provider.HasExplicitGitHubTokenMap(prov.Env) || hasExplicitGitHubTokenSecretEnv(prov.SecretEnv)) {
		return nil, nil
	}
	return a.githubAccounts.ResolveEnv(ctx, cwd, forge.Remote{})
}

func buildAdapters(cfg config.Config, secretStore *secrets.Store, extra []provider.ProviderAdapter) ([]provider.ProviderAdapter, error) {
	var reveal provider.SecretRevealer
	if secretStore != nil {
		reveal = secretStore.Reveal
	}
	adapters := make([]provider.ProviderAdapter, 0, len(cfg.Providers)+len(extra))
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[id]
		if !p.IsEnabled() || !cfg.ManagedPolicy.AllowsDriver(p.Driver) {
			continue
		}
		envMap, sessionStoreKey := resolveProviderStaticEnv(p)
		env := FormatEnvOverrides(envMap)
		var cliEnvResolver func(context.Context) ([]string, error)
		var acpEnvResolver func(context.Context) (map[string]string, error)
		if len(p.SecretEnv) > 0 {
			pCopy := p
			cliEnvResolver = func(ctx context.Context) ([]string, error) {
				resolved, _, err := ResolveProviderEnv(ctx, pCopy, secretStore)
				if err != nil {
					return nil, err
				}
				return FormatEnvOverrides(resolved), nil
			}
			acpEnvResolver = func(ctx context.Context) (map[string]string, error) {
				resolved, _, err := ResolveProviderEnv(ctx, pCopy, secretStore)
				if err != nil {
					return nil, err
				}
				return resolved, nil
			}
		}
		var adapter provider.ProviderAdapter
		switch p.Driver {
		case domain.DriverClaude:
			adapter = claude.NewAdapter(claude.Config{
				InstanceID:      id,
				DisplayName:     p.DisplayName,
				Binary:          p.Command,
				ExtraArgs:       slices.Clone(p.Args),
				Env:             env,
				RevealSecret:    reveal,
				EnvResolver:     cliEnvResolver,
				SessionStoreKey: sessionStoreKey,
				DefaultModel:    p.DefaultModel,
				Models:          slices.Clone(p.Models),
			})
		case domain.DriverCodex:
			adapter = codex.NewAdapter(codex.Config{
				InstanceID:      id,
				DisplayName:     p.DisplayName,
				Binary:          p.Command,
				ExtraArgs:       slices.Clone(p.Args),
				Env:             env,
				RevealSecret:    reveal,
				EnvResolver:     cliEnvResolver,
				SessionStoreKey: sessionStoreKey,
				DefaultModel:    p.DefaultModel,
				Models:          slices.Clone(p.Models),
				MaxRuntimeMode:  cfg.ManagedPolicy.MaxRuntimeMode,
			})
		case domain.DriverPi:
			adapter = pi.NewAdapter(pi.Config{
				InstanceID:      id,
				DisplayName:     p.DisplayName,
				Binary:          p.Command,
				ExtraArgs:       slices.Clone(p.Args),
				Env:             env,
				RevealSecret:    reveal,
				EnvResolver:     cliEnvResolver,
				SessionStoreKey: sessionStoreKey,
				DefaultModel:    p.DefaultModel,
				Models:          slices.Clone(p.Models),
			})
		default:
			if !p.Driver.SpeaksACP() {
				return nil, fmt.Errorf("app: provider %q has unsupported driver %q", id, p.Driver)
			}
			adapter = acp.NewAdapter(acp.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Command:      p.Command,
				Args:         slices.Clone(p.Args),
				Env:          maps.Clone(envMap),
				RevealSecret: reveal,
				EnvResolver:  acpEnvResolver,
				DefaultModel: p.DefaultModel,
				Models:       slices.Clone(p.Models),
				Workdir:      p.Workdir,
				Driver:       p.Driver,
				AuthMethod:   p.AuthMethod,
			})
		}
		adapters = append(adapters, adapter)
	}
	adapters = append(adapters, extra...)
	return adapters, nil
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
