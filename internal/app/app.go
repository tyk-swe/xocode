package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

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
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/store"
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
	sharedRead         bool
	relayClaimTimeout  time.Duration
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

func WithRelayClaimTimeout(d time.Duration) Option {
	return func(c *openConfig) { c.relayClaimTimeout = d }
}

func WithSharedRead() Option {
	return func(c *openConfig) { c.sharedRead = true }
}

const providerModelDiscoveryTimeout = 8 * time.Second

type App struct {
	cfgMu       sync.RWMutex
	moveMu      sync.Mutex
	cfg         config.Config
	store       *store.Store
	checkpoints *checkpoint.Store
	registry    *provider.Registry
	attachments attachment.Store
	secrets     *secrets.Store
	forgeClient forge.Client
	prWatcher   *forge.Watcher
	prGuides    *forge.GuideRunner
	settlement  *settlementSweeper
	scheduler   *scheduler.Scheduler
	tools       *mcpserver.Server
	engine      *orchestrator.Engine
	workflows   *workflow.Runner
	recovery    orchestrator.RecoverySummary
	home        homeAccess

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

	cfg, err := loadOpenConfig(oc)
	if err != nil {
		return nil, err
	}

	st, access, err := openHome(ctx, cfg, oc.sharedRead)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	a := &App{
		cfg:               cfg,
		store:             st,
		home:              access,
		checkpoints:       checkpoint.NewStore(cfg.PrivatePaths()...),
		probeCache:        make(map[domain.ProviderInstanceID]provider.ProbeResult),
		relayClaimTimeout: cmp.Or(oc.relayClaimTimeout, defaultRelayClaimTimeout),
	}
	ready := false
	defer func() {
		if !ready {
			_ = a.Close(context.Background())
		}
	}()

	if a.registry, err = buildRegistry(cfg, oc.extraAdapters); err != nil {
		return nil, err
	}
	if a.attachments, err = attachment.New(cfg.HomeDir); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	if a.secrets, err = secrets.New(cfg.HomeDir); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	a.forgeClient = forge.NewGitHubClient()
	a.prGuides = forge.NewGuideRunner(st, a.forgeClient)
	if a.tools, err = newToolServer(cfg.HomeDir); err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	a.engine, err = orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           a.registry,
		Checkpoints:        a.checkpoints,
		WorkerCount:        oc.workerCount,
		WorkerPollInterval: oc.workerPollInterval,
		DisableCheckpoints: oc.disableCheckpoints || !cfg.Defaults.AutoCheckpointEnabled(),
		Attachments:        a.attachments,
		Tools:              a.tools,
	})
	if err != nil {
		return nil, fmt.Errorf("app: init orchestrator engine: %w", err)
	}

	a.workflows = workflow.NewRunner(st, NewOrchestratorAgentRunner(a.engine, cfg))
	a.scheduler = scheduler.New(st, a.engine, scheduler.WithUsageLimitRetry(cfg.Defaults.UsageLimitRetryEnabled()))
	a.prWatcher = forge.NewWatcher(st, a.engine, a.forgeClient)
	a.settlement = newSettlementSweeper(st, a.engine, cfg.Settlement)

	a.recovery, err = startEngine(ctx, a.engine, st, a.workflows, access, a.serveTools)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	if !a.IsReader() {
		a.settlement.sweepOnce(ctx)
		a.settlement.Start(context.Background())
		a.secrets.StartSweeper(context.Background(), 0)
		a.scheduler.Start(context.Background())
		a.prWatcher.Start(context.Background())
		if a.inbox, err = startRelayServer(ctx, st, a.applyRelayed); err != nil {
			return nil, fmt.Errorf("app: %w", errors.Join(err, a.Close(context.Background())))
		}
	}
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
		if a.settlement != nil {
			a.settlement.Close()
		}
		if a.prWatcher != nil {
			a.prWatcher.Close()
		}
		if a.scheduler != nil {
			a.scheduler.Close()
		}
		if a.secrets != nil {
			a.secrets.Stop()
		}
		if a.inbox != nil {
			errs = append(errs, a.inbox.close(ctx, a.store))
		}
		if a.tools != nil {
			toolsCtx, toolsCancel := context.WithTimeout(ctx, 2*time.Second)
			errs = append(errs, a.tools.Shutdown(toolsCtx))
			toolsCancel()
		}
		if a.engine != nil {
			errs = append(errs, a.engine.Close(ctx))
		}
		if a.store != nil {
			errs = append(errs, a.store.Close())
		}
		if a.home.release != nil {
			errs = append(errs, a.home.release())
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

func (a *App) Config() config.Config { return cloneConfig(a.cfg) }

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

	var roots []string
	if canon, err := canonicalizeWorkspacePath(ctx, q); err == nil {
		roots = append(roots, canon)
	}
	if abs, err := filepath.Abs(q); err == nil {
		roots = append(roots, filepath.Clean(abs))
	}
	for _, root := range roots {
		if p, ok, err := a.store.Projects().FindActiveByWorkspaceRoot(ctx, root); err != nil {
			return domain.Project{}, err
		} else if ok {
			return p, nil
		}
	}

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

type DiscoveredProviderModels struct {
	Probe  provider.ProbeResult
	Source string
}

func (a *App) DiscoverAllProviderModels(ctx context.Context) []DiscoveredProviderModels {
	if ctx == nil {
		ctx = context.Background()
	}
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
		a.probeCache[entry.Probe.InstanceID] = cloneProbeResult(entry.Probe)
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
	res, source := a.discoverAdapterModels(ctx, adapter)
	a.probeCacheMu.Lock()
	a.probeCache[res.InstanceID] = cloneProbeResult(res)
	a.probeCacheMu.Unlock()
	return cloneProbeResult(res), source, nil
}

func (a *App) CachedProviderModels(ctx context.Context) []provider.ProbeResult {
	adapters := a.registry.List()
	a.probeCacheMu.RLock()
	cached := make([]provider.ProbeResult, 0, len(adapters))
	allCached := true
	for _, adapter := range adapters {
		res, ok := a.probeCache[adapter.InstanceID()]
		if !ok {
			allCached = false
			break
		}
		cached = append(cached, cloneProbeResult(res))
	}
	a.probeCacheMu.RUnlock()
	if allCached {
		return cached
	}
	discovered := a.DiscoverAllProviderModels(ctx)
	out := make([]provider.ProbeResult, len(discovered))
	for i, entry := range discovered {
		out[i] = entry.Probe
	}
	return out
}

func (a *App) discoverAdapterModels(ctx context.Context, adapter provider.ProviderAdapter) (provider.ProbeResult, string) {
	res := adapter.Probe(ctx)
	pcfg, configured := a.cfg.Providers[adapter.InstanceID()]
	if (configured && !pcfg.IsEnabled()) || !res.Available {
		return res, "fallback"
	}
	disc, ok := adapter.(provider.ModelDiscoverer)
	if !ok {
		return res, "fallback"
	}

	discCtx, cancel := context.WithTimeout(ctx, providerModelDiscoveryTimeout)
	catalog, err := disc.DiscoverModels(discCtx)
	cancel()
	if err != nil {
		return res, "fallback"
	}

	if len(catalog.Models) > 0 {
		res.Models = provider.MergeModelCatalog(catalog.Models, nil, pcfg.Models)
	} else if len(pcfg.Models) > 0 {
		res.Models = provider.MergeModelCatalog(nil, res.Models, pcfg.Models)
	}
	res.DefaultModel = cmp.Or(catalog.DefaultModel, res.DefaultModel, provider.ResolveDefaultModel(res.Models, pcfg.DefaultModel))
	return res, cmp.Or(catalog.Source, "fallback")
}

func newBaseCommand(cmdID domain.CommandID, threadID domain.ThreadID, cmdType domain.CommandType) domain.BaseCommand {
	return domain.BaseCommand{
		CommandID: cmp.Or(cmdID, domain.NewCommandID()),
		ThreadID:  threadID,
		Type:      cmdType,
	}
}

func (a *App) loadAfter(ctx context.Context, threadID domain.ThreadID, err error) (domain.ThreadProjection, error) {
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) RenameThread(ctx context.Context, input orchestrator.RenameThreadInput) (domain.ThreadProjection, error) {
	_, err := a.engine.RenameThread(ctx, input)
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) SetThreadPinned(ctx context.Context, input orchestrator.SetThreadPinnedInput) (domain.ThreadProjection, error) {
	_, err := a.engine.SetThreadPinned(ctx, input)
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	a.moveMu.Lock()
	defer a.moveMu.Unlock()
	shells, err := a.engine.ListThreadShells(ctx, store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return err
	}
	orders, err := domain.PlanThreadMove(shells, threadID, direction)
	if err != nil {
		return err
	}
	for _, order := range orders {
		command := domain.ThreadOrderSetCommand{BaseCommand: domain.BaseCommand{ThreadID: order.ThreadID}, Order: order.Order}
		if _, err := a.engine.SetThreadOrder(ctx, command); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) SetThreadSettled(ctx context.Context, input orchestrator.SetThreadSettledInput) (domain.ThreadProjection, error) {
	_, err := a.engine.SetThreadSettled(ctx, input)
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) SetThreadAutoSettleDisabled(ctx context.Context, input orchestrator.SetThreadAutoSettleDisabledInput) (domain.ThreadProjection, error) {
	_, err := a.engine.SetThreadAutoSettleDisabled(ctx, input)
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) MarkThreadRead(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	_, err := a.engine.MarkThreadRead(ctx, threadID)
	return a.loadAfter(ctx, threadID, err)
}

func (a *App) CancelQueuedRun(ctx context.Context, input CancelQueuedRunInput) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueuedRunCancelCommand{
		BaseCommand: newBaseCommand(input.CommandID, input.ThreadID, domain.CmdQueuedRunCancel),
		RunID:       input.RunID,
	})
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) EditQueuedRun(ctx context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueuedRunEditCommand{
		BaseCommand:    newBaseCommand(input.CommandID, input.ThreadID, domain.CmdQueuedRunEdit),
		RunID:          input.RunID,
		Text:           input.Text,
		ModelSelection: input.ModelSelection,
		Attachments:    input.Attachments,
	})
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) PromoteQueuedRunToSteer(ctx context.Context, input PromoteQueuedRunToSteerInput) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: newBaseCommand(input.CommandID, input.ThreadID, domain.CmdQueuedRunPromoteToSteer),
		QueuedRunID: input.QueuedRunID,
		TargetRunID: input.TargetRunID,
	})
	return a.loadAfter(ctx, input.ThreadID, err)
}

func (a *App) ResumeQueue(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueueResumeCommand{
		BaseCommand: newBaseCommand("", threadID, domain.CmdQueueResume),
	})
	return a.loadAfter(ctx, threadID, err)
}

func (a *App) StartQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueuedRunStartCommand{
		BaseCommand: newBaseCommand("", threadID, domain.CmdQueuedRunStart),
		RunID:       runID,
	})
	return a.loadAfter(ctx, threadID, err)
}

func (a *App) MoveQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, before *domain.RunID) (domain.ThreadProjection, error) {
	_, err := a.Submit(ctx, domain.QueuedRunReorderCommand{
		BaseCommand: newBaseCommand("", threadID, domain.CmdQueuedRunReorder),
		RunID:       runID,
		BeforeRunID: before,
	})
	return a.loadAfter(ctx, threadID, err)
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
		model = cmp.Or(model, project.DefaultModelSelection.Model)
	}
	instID = cmp.Or(instID, cfg.Defaults.Provider)
	if instID != "" {
		if _, ok := reg.Get(instID); !ok {
			if providerOverride != "" {
				return domain.ModelSelection{}, fmt.Errorf("provider %q is not registered", providerOverride)
			}
			instID = ""
		}
	}
	if instID == "" {
		if adapters := reg.List(); len(adapters) > 0 {
			instID = adapters[0].InstanceID()
		}
	}
	if instID == "" {
		return domain.ModelSelection{}, fmt.Errorf("no provider adapters are registered")
	}

	if model == "" {
		if instID == cfg.Defaults.Provider && cfg.Defaults.Model != "" {
			model = cfg.Defaults.Model
		} else if pcfg, ok := cfg.Providers[instID]; ok {
			model = pcfg.DefaultModel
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
	set := func(k string, v any) {
		if opts == nil {
			opts = make(map[string]any, 2)
		}
		opts[k] = v
	}
	if effort := strings.TrimSpace(defaults.Effort); effort != "" && !hasNonEmptyStringOption(opts, "effort", "reasoningEffort") {
		set("effort", effort)
	}
	if defaults.FastMode && !hasSpeedOption(opts) {
		set("fastMode", true)
	}
	return opts
}

func hasNonEmptyStringOption(opts map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := opts[k].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func hasSpeedOption(opts map[string]any) bool {
	if _, ok := opts["fastMode"]; ok {
		return true
	}
	return hasNonEmptyStringOption(opts, "serviceTier")
}

func cloneOptionsMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}

func mergeModelOptions(base, override map[string]any) map[string]any {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]any, len(base)+len(override))
	maps.Copy(out, base)
	maps.Copy(out, override)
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
	res.Models = cloneModelInfos(res.Models)
	return res
}

func cloneBoolPtr(src *bool) *bool {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func cloneConfig(cfg config.Config) config.Config {
	out := cfg
	out.Defaults.AutoCheckpoint = cloneBoolPtr(cfg.Defaults.AutoCheckpoint)
	if cfg.Settlement.AfterDays != nil {
		days := *cfg.Settlement.AfterDays
		out.Settlement.AfterDays = &days
	}
	out.Settlement.SettleOnPullRequestTerminal = cloneBoolPtr(cfg.Settlement.SettleOnPullRequestTerminal)
	if cfg.Providers != nil {
		providers := make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig, len(cfg.Providers))
		for id, p := range cfg.Providers {
			p.Enabled = cloneBoolPtr(p.Enabled)
			if len(p.Args) > 0 {
				p.Args = slices.Clone(p.Args)
			}
			if len(p.Models) > 0 {
				p.Models = slices.Clone(p.Models)
			}
			if len(p.Env) > 0 {
				p.Env = maps.Clone(p.Env)
			}
			providers[id] = p
		}
		out.Providers = providers
	}
	return out
}

func buildRegistry(cfg config.Config, extra []provider.ProviderAdapter) (*provider.Registry, error) {
	reg := provider.NewRegistry()
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[id]
		if !p.IsEnabled() {
			continue
		}
		var env []string
		if len(p.Env) > 0 {
			env = provider.MergeEnv(nil, p.Env)
		}
		var adapter provider.ProviderAdapter
		switch p.Driver {
		case domain.DriverClaude:
			adapter = claude.NewAdapter(claude.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       p.Command,
				ExtraArgs:    slices.Clone(p.Args),
				Env:          env,
				DefaultModel: p.DefaultModel,
				Models:       slices.Clone(p.Models),
			})
		case domain.DriverCodex:
			adapter = codex.NewAdapter(codex.Config{
				InstanceID:   id,
				DisplayName:  p.DisplayName,
				Binary:       p.Command,
				ExtraArgs:    slices.Clone(p.Args),
				Env:          env,
				DefaultModel: p.DefaultModel,
				Models:       slices.Clone(p.Models),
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
