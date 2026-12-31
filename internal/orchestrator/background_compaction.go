package orchestrator

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	defaultMaxBackgroundCompactions   = 2
	defaultBackgroundCompactionWindow = 2 * time.Minute
)

type compactionRevision struct {
	providerInstanceID   domain.ProviderInstanceID
	providerThreadID     domain.ProviderThreadID
	nativeThreadID       string
	sourceRunID          domain.RunID
	rolledBackRunCount   int
	compactionRunCount   int
	freshContextRunCount int
	contextTransferCount int
}

type backgroundCompactionCandidate struct {
	proj           domain.ThreadProjection
	sourceThread   domain.ProviderThread
	modelSelection domain.ModelSelection
	runtimeMode    domain.RuntimeMode
	interaction    domain.InteractionMode
	revision       compactionRevision
	adapter        provider.PreparedCompactionAdapter
}

type bgCompactionJob struct {
	providerThreadID domain.ProviderThreadID
	runID            domain.RunID
	generation       uint64
	cancel           context.CancelFunc
}

type readyCompactionEntry struct {
	revision   compactionRevision
	prepared   provider.PreparedCompaction
	preparedAt time.Time
}

type threadCompactionState struct {
	generation      uint64
	inFlight        *bgCompactionJob
	ready           *readyCompactionEntry
	lastFailedPTID  domain.ProviderThreadID
	lastFailedRunID domain.RunID
}

type backgroundCompactionCoordinator struct {
	registry         *provider.Registry
	resolveCwd       func(context.Context, domain.ThreadProjection) (string, error)
	sessionEnv       SessionEnvResolver
	compactionConfig func() config.CompactionConfig
	engineContext    func() context.Context
	clock            func() time.Time
	timeout          time.Duration
	sem              chan struct{}

	mu     sync.Mutex
	closed bool
	states map[domain.ThreadID]*threadCompactionState
	wg     sync.WaitGroup
}

func newBackgroundCompactionCoordinator(
	registry *provider.Registry,
	resolveCwd func(context.Context, domain.ThreadProjection) (string, error),
	sessionEnv SessionEnvResolver,
	compactionConfig func() config.CompactionConfig,
	engineContext func() context.Context,
	clock func() time.Time,
	maxConcurrent int,
	timeout time.Duration,
) *backgroundCompactionCoordinator {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxBackgroundCompactions
	}
	if timeout <= 0 {
		timeout = defaultBackgroundCompactionWindow
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &backgroundCompactionCoordinator{
		registry:         registry,
		resolveCwd:       resolveCwd,
		sessionEnv:       sessionEnv,
		compactionConfig: compactionConfig,
		engineContext:    engineContext,
		clock:            clock,
		timeout:          timeout,
		sem:              make(chan struct{}, maxConcurrent),
		states:           make(map[domain.ThreadID]*threadCompactionState),
	}
}

func (c *backgroundCompactionCoordinator) effectiveConfig() config.CompactionConfig {
	if c.compactionConfig != nil {
		return c.compactionConfig()
	}
	return config.CompactionConfig{
		AutoCompactTokens:      config.DefaultAutoCompactTokens,
		BackgroundCompactRatio: new(config.DefaultBackgroundCompactRatio),
	}
}

func (c *backgroundCompactionCoordinator) candidateForUsage(
	proj *domain.ThreadProjection,
	usedTokens int,
	eventPTID *domain.ProviderThreadID,
) (backgroundCompactionCandidate, bool) {
	if c == nil || proj == nil || usedTokens <= 0 {
		return backgroundCompactionCandidate{}, false
	}
	if proj.Thread.DeletedAt != nil || proj.Thread.ArchivedAt != nil || proj.Thread.SettledAt != nil {
		return backgroundCompactionCandidate{}, false
	}
	threshold := c.effectiveConfig().EffectiveBackgroundCompactTokens()
	if threshold <= 0 || usedTokens < threshold {
		return backgroundCompactionCandidate{}, false
	}

	activeRun := activeRunForProjection(proj)
	if activeRun == nil || !domain.IsRunActive(activeRun.Status) {
		return backgroundCompactionCandidate{}, false
	}
	if activeRun.IsScheduledSession() || activeRun.FreshContext || proj.CompactsContext(*activeRun) {
		return backgroundCompactionCandidate{}, false
	}

	modelSel := activeRun.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel = proj.Thread.ModelSelection
	}
	if modelSel.InstanceID == "" || modelSel.InstanceID != proj.Thread.ProviderInstanceID {
		return backgroundCompactionCandidate{}, false
	}
	adapter, err := c.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return backgroundCompactionCandidate{}, false
	}
	caps := adapter.Capabilities()
	if !caps.Context.CanCompactContext || !caps.Threads.CanForkThread {
		return backgroundCompactionCandidate{}, false
	}
	prepAdapter, ok := adapter.(provider.PreparedCompactionAdapter)
	if !ok {
		return backgroundCompactionCandidate{}, false
	}

	var pt *domain.ProviderThread
	if eventPTID != nil && *eventPTID != "" {
		pt = findProviderThread(proj, *eventPTID)
	}
	if pt == nil && activeRun.ProviderThreadID != nil && *activeRun.ProviderThreadID != "" {
		pt = findProviderThread(proj, *activeRun.ProviderThreadID)
	}
	if pt == nil {
		pt = activeProviderThread(proj, modelSel.InstanceID)
	}
	if pt == nil || pt.ScheduledSession || isRetired(*pt) || pt.ProviderInstanceID != modelSel.InstanceID {
		return backgroundCompactionCandidate{}, false
	}
	if pt.NativeThreadRef == nil || strings.TrimSpace(pt.NativeThreadRef.NativeID) == "" {
		return backgroundCompactionCandidate{}, false
	}

	rev := buildCompactionRevision(proj, *pt, activeRun.ID, "")
	return backgroundCompactionCandidate{
		proj:           CloneProjection(*proj),
		sourceThread:   *pt,
		modelSelection: modelSel,
		runtimeMode:    effectiveRunRuntimeMode(proj.Thread.RuntimeMode, activeRun.RuntimeMode),
		interaction:    effectiveRunInteractionMode(proj.Thread.InteractionMode, activeRun.InteractionMode),
		revision:       rev,
		adapter:        prepAdapter,
	}, true
}

func (c *backgroundCompactionCoordinator) MaybeStart(candidate backgroundCompactionCandidate) bool {
	if c == nil || candidate.adapter == nil {
		return false
	}
	threadID := candidate.proj.Thread.ID
	ptID := candidate.sourceThread.ID

	baseCtx := context.Background()
	if c.engineContext != nil {
		if ectx := c.engineContext(); ectx != nil {
			baseCtx = ectx
		}
	}
	if baseCtx.Err() != nil {
		return false
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	st := c.states[threadID]
	if st == nil {
		st = &threadCompactionState{}
		c.states[threadID] = st
	}
	if st.inFlight != nil && st.inFlight.providerThreadID == ptID {
		c.mu.Unlock()
		return false
	}
	if st.ready != nil && st.ready.revision == candidate.revision {
		c.mu.Unlock()
		return false
	}
	if st.lastFailedPTID == ptID && st.lastFailedRunID == candidate.revision.sourceRunID {
		c.mu.Unlock()
		return false
	}
	if st.inFlight != nil {
		st.inFlight.cancel()
		st.inFlight = nil
	}
	st.ready = nil

	jobCtx, cancel := context.WithTimeout(baseCtx, c.timeout)
	job := &bgCompactionJob{
		providerThreadID: ptID,
		runID:            candidate.revision.sourceRunID,
		generation:       st.generation,
		cancel:           cancel,
	}
	st.inFlight = job
	c.wg.Add(1)
	c.mu.Unlock()

	go c.runJob(jobCtx, threadID, job, candidate)
	return true
}

func (c *backgroundCompactionCoordinator) runJob(
	jobCtx context.Context,
	threadID domain.ThreadID,
	job *bgCompactionJob,
	candidate backgroundCompactionCandidate,
) {
	defer c.wg.Done()
	defer job.cancel()

	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-jobCtx.Done():
		c.finishFailure(jobCtx, threadID, job, jobCtx.Err())
		return
	}

	var cwd string
	if c.resolveCwd != nil {
		resolved, err := c.resolveCwd(jobCtx, candidate.proj)
		if err != nil {
			c.finishFailure(jobCtx, threadID, job, err)
			return
		}
		cwd = resolved
	}

	var env map[string]string
	if c.sessionEnv != nil && cwd != "" {
		resolvedEnv, err := c.sessionEnv(jobCtx, candidate.modelSelection.InstanceID, cwd)
		if err != nil {
			c.finishFailure(jobCtx, threadID, job, err)
			return
		}
		env = resolvedEnv
	}

	input := provider.PrepareCompactionInput{
		ThreadID:             threadID,
		AppThread:            candidate.proj.Thread,
		SourceProviderThread: candidate.sourceThread,
		ModelSelection:       candidate.modelSelection,
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     candidate.runtimeMode,
			InteractionMode: candidate.interaction,
			Cwd:             cwd,
			AdditionalDirs:  slices.Clone(candidate.proj.Thread.AdditionalDirs),
		},
		Env: env,
	}

	prepared, err := candidate.adapter.PrepareCompaction(jobCtx, input)
	if err != nil {
		c.finishFailure(jobCtx, threadID, job, err)
		return
	}
	if prepared.ProviderThread.NativeThreadRef == nil ||
		strings.TrimSpace(prepared.ProviderThread.NativeThreadRef.NativeID) == "" ||
		strings.TrimSpace(prepared.ProviderThread.NativeThreadRef.NativeID) == candidate.revision.nativeThreadID {
		c.finishFailure(jobCtx, threadID, job, provider.ErrProtocol)
		return
	}
	if prepared.ProviderThread.ID == "" {
		prepared.ProviderThread.ID = domain.NewProviderThreadID()
	}
	if prepared.ProviderThread.AppThreadID == nil {
		tid := threadID
		prepared.ProviderThread.AppThreadID = &tid
	}
	prepared.ProviderThread.ProviderInstanceID = cmp.Or(prepared.ProviderThread.ProviderInstanceID, candidate.modelSelection.InstanceID)
	prepared.ProviderThread.Driver = cmp.Or(prepared.ProviderThread.Driver, candidate.sourceThread.Driver)
	prepared.ProviderThread.Status = domain.ProviderThreadIdle

	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[threadID]
	if c.closed || st == nil || st.inFlight != job || st.generation != job.generation {
		return
	}
	st.inFlight = nil
	st.lastFailedPTID = ""
	st.lastFailedRunID = ""
	st.ready = &readyCompactionEntry{
		revision:   candidate.revision,
		prepared:   prepared,
		preparedAt: c.clock(),
	}
}

func (c *backgroundCompactionCoordinator) finishFailure(
	ctx context.Context,
	threadID domain.ThreadID,
	job *bgCompactionJob,
	err error,
) {
	c.mu.Lock()
	st := c.states[threadID]
	active := !c.closed && st != nil && st.inFlight == job && st.generation == job.generation
	if active {
		st.inFlight = nil
		st.lastFailedPTID = job.providerThreadID
		st.lastFailedRunID = job.runID
	}
	c.mu.Unlock()

	if active && err != nil {
		slog.WarnContext(ctx, "background compaction failed; falling back to live session",
			"thread_id", threadID,
			"provider_thread_id", job.providerThreadID,
			"run_id", job.runID,
			"error", err,
		)
	}
}

func (c *backgroundCompactionCoordinator) Invalidate(threadID domain.ThreadID) {
	if c == nil || threadID == "" {
		return
	}
	c.mu.Lock()
	st := c.states[threadID]
	if st == nil {
		st = &threadCompactionState{}
		c.states[threadID] = st
	}
	st.generation++
	var cancel context.CancelFunc
	if st.inFlight != nil {
		cancel = st.inFlight.cancel
		st.inFlight = nil
	}
	st.ready = nil
	st.lastFailedPTID = ""
	st.lastFailedRunID = ""
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (c *backgroundCompactionCoordinator) TakeReady(
	threadID domain.ThreadID,
	expected compactionRevision,
) (provider.PreparedCompaction, bool) {
	if c == nil || threadID == "" {
		return provider.PreparedCompaction{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[threadID]
	if st == nil || st.ready == nil {
		return provider.PreparedCompaction{}, false
	}
	entry := st.ready
	st.ready = nil
	if entry.revision != expected {
		return provider.PreparedCompaction{}, false
	}
	return entry.prepared, true
}

func (c *backgroundCompactionCoordinator) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	var cancels []context.CancelFunc
	for _, st := range c.states {
		st.generation++
		if st.inFlight != nil {
			cancels = append(cancels, st.inFlight.cancel)
			st.inFlight = nil
		}
		st.ready = nil
	}
	c.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	c.wg.Wait()
}

func activeRunForProjection(proj *domain.ThreadProjection) *domain.Run {
	if proj == nil {
		return nil
	}
	for i := len(proj.Runs) - 1; i >= 0; i-- {
		if domain.IsRunActive(proj.Runs[i].Status) {
			return &proj.Runs[i]
		}
	}
	return nil
}

func previousStartedNonScheduledRunID(proj *domain.ThreadProjection, excludeRunID domain.RunID) domain.RunID {
	if proj == nil {
		return ""
	}
	excludeOrdinal := 0
	if excludeRunID != "" {
		if r := findRun(proj, excludeRunID); r != nil {
			excludeOrdinal = r.Ordinal
		}
	}
	var best domain.Run
	found := false
	for _, r := range proj.Runs {
		if r.ID == excludeRunID || r.IsScheduledSession() {
			continue
		}
		if excludeOrdinal > 0 && r.Ordinal >= excludeOrdinal {
			continue
		}
		if r.Status == domain.RunStatusQueued || r.Status == domain.RunStatusCancelled {
			continue
		}
		if !found || r.Ordinal > best.Ordinal {
			best = r
			found = true
		}
	}
	if !found {
		return ""
	}
	return best.ID
}

func buildCompactionRevision(
	proj *domain.ThreadProjection,
	pt domain.ProviderThread,
	sourceRunID domain.RunID,
	excludeRunID domain.RunID,
) compactionRevision {
	nativeID := ""
	if pt.NativeThreadRef != nil {
		nativeID = strings.TrimSpace(pt.NativeThreadRef.NativeID)
	}
	var rolledBack, compactions, freshRuns int
	for _, r := range proj.Runs {
		if r.ID == excludeRunID {
			continue
		}
		if r.Status == domain.RunStatusRolledBack {
			rolledBack++
		}
		if proj.CompactsContext(r) {
			compactions++
		}
		if r.FreshContext && !r.IsScheduledSession() {
			freshRuns++
		}
	}
	return compactionRevision{
		providerInstanceID:   pt.ProviderInstanceID,
		providerThreadID:     pt.ID,
		nativeThreadID:       nativeID,
		sourceRunID:          sourceRunID,
		rolledBackRunCount:   rolledBack,
		compactionRunCount:   compactions,
		freshContextRunCount: freshRuns,
		contextTransferCount: len(proj.ContextTransfers),
	}
}
