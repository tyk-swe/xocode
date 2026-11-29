package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

// EngineConfig configures an embedded Orchestrator V2 Engine.
type EngineConfig struct {
	Store              *store.Store
	Registry           *provider.Registry
	Checkpoints        *checkpoint.Store
	WorkerCount        int
	WorkerPollInterval time.Duration
	DisableCheckpoints bool
	MaxHandoffChars    int
	Clock              func() time.Time
}

// AddProjectInput configures registering a local project workspace.
type AddProjectInput struct {
	ID                    domain.ProjectID
	Title                 string
	WorkspaceRoot         string
	DefaultModelSelection *domain.ModelSelection
	DefaultRuntimeMode    domain.RuntimeMode
	DefaultUseWorktree    bool
}

// CreateThreadInput configures creating a new thread (with optional Git worktree creation).
type CreateThreadInput struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	ProjectID       domain.ProjectID
	Title           string
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Branch          string
	WorktreePath    string
	CreateWorktree  bool
	BaseBranch      string
	Lineage         *domain.ThreadLineage
	ForkedFrom      *domain.ThreadForkOrigin
	WorkflowOrigin  *domain.ThreadWorkflowOrigin
	CreatedBy       domain.Actor
	CreationSource  domain.CreationSource
	InitialMessage  *domain.InitialMessageInput
}

// UpdateRuntimePolicyInput updates a thread's runtime mode, interaction mode, and/or model selection.
type UpdateRuntimePolicyInput struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	RuntimeMode     *domain.RuntimeMode
	InteractionMode *domain.InteractionMode
	ModelSelection  *domain.ModelSelection
}

// SendMessageResult returns the receipt, resolved dispatch mode, and created run (if any).
type SendMessageResult struct {
	Receipt      domain.CommandReceipt
	DispatchMode domain.DispatchMode
	RunID        *domain.RunID
	MessageID    domain.MessageID
	Duplicate    bool
}

// ForkThreadResult returns the forked child thread and the chosen context transfer strategy.
type ForkThreadResult struct {
	Receipt        domain.CommandReceipt
	TargetThreadID domain.ThreadID
	Projection     domain.ThreadProjection
	Strategy       handoff.ResolutionStrategy
	Transfer       domain.ContextTransfer
	Handoff        *domain.ContextHandoff
	Duplicate      bool
}

// SwitchProviderResult returns the receipt and strategy resolved for a mid-thread provider switch.
type SwitchProviderResult struct {
	Receipt   domain.CommandReceipt
	Strategy  handoff.ResolutionStrategy
	Transfer  domain.ContextTransfer
	Handoff   *domain.ContextHandoff
	Duplicate bool
}

// SpawnSubagentResult returns the receipt, subagent ID, and child thread ID.
type SpawnSubagentResult struct {
	Receipt       domain.CommandReceipt
	SubagentID    domain.NodeID
	ChildThreadID domain.ThreadID
	ChildRunID    domain.RunID
	Duplicate     bool
}

// RollbackOption customizes RollbackToCheckpoint.
type RollbackOption func(*rollbackOptions)

type rollbackOptions struct {
	force           bool
	requireWorktree bool
}

// WithForceRollback bypasses the shared-workspace isolation guard (still enforces provider rollback capability!).
func WithForceRollback(force bool) RollbackOption {
	return func(o *rollbackOptions) { o.force = force }
}

// WithRequireWorktree enforces that file rollback only proceeds on a dedicated worktree.
func WithRequireWorktree(req bool) RollbackOption {
	return func(o *rollbackOptions) { o.requireWorktree = req }
}

// Engine is the embedded Orchestrator V2 engine coordinating commands, EventSink commits,
// per-thread outbox EffectWorker lanes, live provider sessions, and startup recovery.
type Engine struct {
	store              *store.Store
	registry           *provider.Registry
	checkpoints        *checkpoint.Store
	disableCheckpoints bool
	maxHandoffChars    int
	policy             CommandPolicy
	sink               *EventSink
	sessions           *SessionManager
	worker             *EffectWorker
	clock              func() time.Time

	locksMu     sync.Mutex
	threadLocks map[domain.ThreadID]*sync.Mutex

	lifecycleMu sync.RWMutex
	ctx         context.Context
	cancel      context.CancelFunc
	started     bool
	closed      bool
	bgWG        sync.WaitGroup
}

// NewEngine constructs an Orchestrator V2 Engine. Call Start(ctx) to run startup recovery
// and launch background EffectWorker lanes.
func NewEngine(cfg EngineConfig) (*Engine, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("orchestrator: store is required")
	}
	if cfg.Registry == nil {
		return nil, fmt.Errorf("orchestrator: provider registry is required")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	cpStore := cfg.Checkpoints
	if cpStore == nil && !cfg.DisableCheckpoints {
		cpStore = checkpoint.NewStore()
	}
	maxHandoff := cfg.MaxHandoffChars
	if maxHandoff <= 0 {
		maxHandoff = handoff.DefaultMaxHandoffChars
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		store:              cfg.Store,
		registry:           cfg.Registry,
		checkpoints:        cpStore,
		disableCheckpoints: cfg.DisableCheckpoints,
		maxHandoffChars:    maxHandoff,
		sink:               NewEventSink(cfg.Store),
		clock:              clock,
		threadLocks:        make(map[domain.ThreadID]*sync.Mutex),
		ctx:                ctx,
		cancel:             cancel,
	}
	e.sessions = newSessionManager(e)
	e.worker = newEffectWorker(e, cfg.WorkerCount, cfg.WorkerPollInterval)
	e.sink.SetWakeCallback(e.worker.Wake)
	return e, nil
}

func (e *Engine) now() time.Time {
	return e.clock().UTC()
}

func (e *Engine) engineContext() context.Context {
	e.lifecycleMu.RLock()
	defer e.lifecycleMu.RUnlock()
	return e.ctx
}

// Start runs RecoverOnStartup and launches the outbox EffectWorker lanes.
func (e *Engine) Start(ctx context.Context) (RecoverySummary, error) {
	e.lifecycleMu.Lock()
	if e.closed {
		e.lifecycleMu.Unlock()
		return RecoverySummary{}, ErrEngineClosed
	}
	if e.started {
		e.lifecycleMu.Unlock()
		return RecoverySummary{}, nil
	}
	e.started = true
	engineCtx := e.ctx
	e.lifecycleMu.Unlock()

	summary, err := e.RecoverOnStartup(ctx)
	if err != nil {
		return summary, err
	}
	e.worker.Start(engineCtx)
	return summary, nil
}

// Close gracefully stops EffectWorker lanes, closes live provider sessions, and closes subscriptions.
func (e *Engine) Close(ctx context.Context) error {
	e.lifecycleMu.Lock()
	if e.closed {
		e.lifecycleMu.Unlock()
		return nil
	}
	e.closed = true
	cancel := e.cancel
	e.lifecycleMu.Unlock()

	e.worker.Stop()
	e.sessions.CloseAll(ctx)
	if cancel != nil {
		cancel()
	}
	e.bgWG.Wait()
	e.sink.Close()
	return nil
}

// Store returns the backing SQLite Store.
func (e *Engine) Store() *store.Store { return e.store }

// Registry returns the provider adapter Registry.
func (e *Engine) Registry() *provider.Registry { return e.registry }

// Checkpoints returns the hidden-ref Git checkpoint Store (may be nil if disabled).
func (e *Engine) Checkpoints() *checkpoint.Store { return e.checkpoints }

// Subscribe opens a live event stream for threadID. Caller must call Close() when done.
func (e *Engine) Subscribe(threadID domain.ThreadID) *Subscription {
	return e.sink.Subscribe(threadID)
}

// SubscribeAll opens a live event stream across all threads. Caller must call Close() when done.
func (e *Engine) SubscribeAll() *Subscription {
	return e.sink.SubscribeAll()
}

// WaitForRun blocks until runID on threadID reaches a terminal status (including waiting for
// decoupled post-turn checkpoint capture to complete) or ctx is cancelled.
func (e *Engine) WaitForRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.Run, error) {
	sub := e.Subscribe(threadID)
	defer sub.Close()

	// Check current persisted state AFTER subscribing so we never miss a transition.
	if proj, ok, err := e.GetThreadProjection(ctx, threadID); err != nil {
		return domain.Run{}, err
	} else if ok {
		if r := findRun(&proj, runID); r != nil && domain.IsRunTerminal(r.Status) {
			return *r, nil
		}
	}

	for {
		select {
		case <-ctx.Done():
			return domain.Run{}, ctx.Err()
		case live, ok := <-sub.Events():
			if !ok {
				return domain.Run{}, ErrEngineClosed
			}
			if live.Projection != nil {
				if r := findRun(live.Projection, runID); r != nil && domain.IsRunTerminal(r.Status) {
					return *r, nil
				}
			}
			// Fallback read when projection was not attached or events coalesced.
			if proj, found, err := e.GetThreadProjection(ctx, threadID); err == nil && found {
				if r := findRun(&proj, runID); r != nil && domain.IsRunTerminal(r.Status) {
					return *r, nil
				}
			}
		}
	}
}

// WaitForCondition blocks until pred(proj) returns true on threadID or ctx expires.
func (e *Engine) WaitForCondition(
	ctx context.Context,
	threadID domain.ThreadID,
	pred func(domain.ThreadProjection) bool,
) (domain.ThreadProjection, error) {
	sub := e.Subscribe(threadID)
	defer sub.Close()

	if proj, ok, err := e.GetThreadProjection(ctx, threadID); err != nil {
		return domain.ThreadProjection{}, err
	} else if ok && pred(proj) {
		return proj, nil
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return domain.ThreadProjection{}, ctx.Err()
		case live, ok := <-sub.Events():
			if !ok {
				return domain.ThreadProjection{}, ErrEngineClosed
			}
			if live.Projection != nil && pred(*live.Projection) {
				return *live.Projection, nil
			}
			if proj, found, err := e.GetThreadProjection(ctx, threadID); err == nil && found && pred(proj) {
				return proj, nil
			}
		case <-ticker.C:
			if proj, found, err := e.GetThreadProjection(ctx, threadID); err == nil && found && pred(proj) {
				return proj, nil
			}
		}
	}
}

func (e *Engine) lockThread(threadID domain.ThreadID) func() {
	e.locksMu.Lock()
	mu, ok := e.threadLocks[threadID]
	if !ok {
		mu = &sync.Mutex{}
		e.threadLocks[threadID] = mu
	}
	e.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (e *Engine) lockThreads(ids ...domain.ThreadID) func() {
	uniq := make([]domain.ThreadID, 0, len(ids))
	seen := make(map[domain.ThreadID]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i] < uniq[j] })

	unlocks := make([]func(), 0, len(uniq))
	for _, id := range uniq {
		unlocks = append(unlocks, e.lockThread(id))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

// ============================================================================
// Project CRUD
// ============================================================================

// AddProject registers or updates a local workspace project.
func (e *Engine) AddProject(ctx context.Context, input AddProjectInput) (domain.Project, error) {
	root := strings.TrimSpace(input.WorkspaceRoot)
	if root == "" {
		return domain.Project{}, fmt.Errorf("orchestrator: workspaceRoot is required")
	}
	absRoot, err := filepath.Abs(root)
	if err == nil {
		root = absRoot
	}
	if canon, cerr := checkpoint.CanonicalizePath(root); cerr == nil {
		root = canon
	}

	if existing, found, err := e.store.Projects().FindActiveByWorkspaceRoot(ctx, root); err != nil {
		return domain.Project{}, err
	} else if found {
		return existing, nil
	}

	now := e.now()
	id := input.ID
	if id == "" {
		id = domain.NewProjectID()
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = filepath.Base(root)
	}
	runtimeMode := input.DefaultRuntimeMode
	if runtimeMode == "" {
		runtimeMode = domain.DefaultRuntimeMode
	}

	proj := domain.Project{
		ID:                    id,
		Title:                 title,
		WorkspaceRoot:         root,
		DefaultModelSelection: input.DefaultModelSelection,
		DefaultRuntimeMode:    runtimeMode,
		DefaultUseWorktree:    input.DefaultUseWorktree,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := e.store.Projects().Upsert(ctx, proj); err != nil {
		return domain.Project{}, err
	}
	return proj, nil
}

// RemoveProject soft-deletes a project by ID.
func (e *Engine) RemoveProject(ctx context.Context, projectID domain.ProjectID) error {
	_, found, err := e.store.Projects().Get(ctx, projectID, false)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
	}
	return e.store.Projects().SoftDelete(ctx, projectID, e.now())
}

// GetProject fetches a project by ID.
func (e *Engine) GetProject(ctx context.Context, projectID domain.ProjectID) (domain.Project, bool, error) {
	return e.store.Projects().Get(ctx, projectID, false)
}

// ListProjects lists all non-deleted projects.
func (e *Engine) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return e.store.Projects().List(ctx, false)
}

// ============================================================================
// Read Queries
// ============================================================================

// ListThreadShells returns thread shell summaries matching filter.
func (e *Engine) ListThreadShells(ctx context.Context, filter store.ThreadListFilter) ([]domain.ThreadShell, error) {
	return e.store.Projections().ListShells(ctx, filter)
}

// GetThreadProjection returns the materialized ThreadProjection for threadID.
func (e *Engine) GetThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return e.store.Projections().Get(ctx, threadID)
}

// DiffCheckpoint computes the diff between two checkpoint ordinals on threadID.
func (e *Engine) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, fromOrdinal, toOrdinal int, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	if e.checkpoints == nil {
		return nil, fmt.Errorf("orchestrator: checkpoints disabled")
	}
	proj, ok, err := e.GetThreadProjection(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrThreadNotFound
	}
	cwd, err := e.worker.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil, err
	}
	fromRef, err := checkpoint.RefName(string(threadID), fromOrdinal)
	if err != nil {
		return nil, err
	}
	toRef, err := checkpoint.RefName(string(threadID), toOrdinal)
	if err != nil {
		return nil, err
	}
	return e.checkpoints.DiffRefs(ctx, cwd, fromRef, toRef, opts...)
}

// DiffThread computes the full-thread diff from baseline to latest checkpoint on threadID.
func (e *Engine) DiffThread(ctx context.Context, threadID domain.ThreadID, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	if e.checkpoints == nil {
		return nil, fmt.Errorf("orchestrator: checkpoints disabled")
	}
	proj, ok, err := e.GetThreadProjection(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrThreadNotFound
	}
	cwd, err := e.worker.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil, err
	}
	return e.checkpoints.DiffThread(ctx, cwd, string(threadID), opts...)
}

// CheckRollbackIsolation evaluates checkpoint.CheckRestoreIsolation for threadID against
// all other non-deleted threads sharing the same workspace.
func (e *Engine) CheckRollbackIsolation(ctx context.Context, threadID domain.ThreadID, requireWorktree ...bool) (checkpoint.RestoreIsolationResult, error) {
	targetProj, ok, err := e.GetThreadProjection(ctx, threadID)
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}
	if !ok {
		return checkpoint.RestoreIsolationResult{}, ErrThreadNotFound
	}
	targetCwd, err := e.worker.resolveThreadCwd(ctx, targetProj)
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}

	allProjs, err := e.store.Projections().ListAllProjections(ctx)
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}

	toWorkspace := func(p domain.ThreadProjection, cwd string) checkpoint.ThreadWorkspace {
		active := e.policy.ActiveRun(&p) != nil
		completed := !active && len(p.Runs) > 0 && p.Runs[len(p.Runs)-1].Status == domain.RunStatusCompleted
		isSub := p.Thread.Lineage.RelationshipToParent != nil && *p.Thread.Lineage.RelationshipToParent == domain.ThreadRelationshipSubagent
		var parentID string
		if p.Thread.Lineage.ParentThreadID != nil {
			parentID = string(*p.Thread.Lineage.ParentThreadID)
		}
		return checkpoint.ThreadWorkspace{
			ThreadID:       string(p.Thread.ID),
			WorkspaceDir:   cwd,
			WorktreePath:   p.Thread.WorktreePath,
			Deleted:        p.Thread.DeletedAt != nil,
			Active:         active,
			Completed:      completed,
			IsSubagent:     isSub,
			ParentThreadID: parentID,
		}
	}

	others := make([]checkpoint.ThreadWorkspace, 0, len(allProjs))
	for _, p := range allProjs {
		if p.Thread.ID == threadID {
			continue
		}
		c, err := e.worker.resolveThreadCwd(ctx, p)
		if err != nil {
			continue
		}
		others = append(others, toWorkspace(p, c))
	}

	reqWT := len(requireWorktree) > 0 && requireWorktree[0]
	return checkpoint.CheckRestoreIsolation(checkpoint.RestoreIsolationRequest{
		Target:          toWorkspace(targetProj, targetCwd),
		OtherThreads:    others,
		RequireWorktree: reqWT,
	})
}

// ============================================================================
// Generic Command Dispatch
// ============================================================================

// Dispatch routes any domain.Command to its serialized, idempotent V2 handler.
func (e *Engine) Dispatch(ctx context.Context, cmd domain.Command) (domain.CommandReceipt, error) {
	switch c := cmd.(type) {
	case domain.ThreadCreateCommand:
		_, err := e.CreateThread(ctx, CreateThreadInput{
			CommandID:       c.CommandID,
			ThreadID:        c.ThreadID,
			ProjectID:       c.ProjectID,
			Title:           c.Title,
			ModelSelection:  c.ModelSelection,
			RuntimeMode:     c.RuntimeMode,
			InteractionMode: c.InteractionMode,
			Branch:          c.Branch,
			WorktreePath:    c.WorktreePath,
			Lineage:         c.Lineage,
			ForkedFrom:      c.ForkedFrom,
			WorkflowOrigin:  c.WorkflowOrigin,
			CreatedBy:       c.CreatedBy,
			CreationSource:  c.CreationSource,
			InitialMessage:  c.InitialMessage,
		})
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if r, ok, _ := e.store.Receipts().GetByCommandID(ctx, c.CommandID); ok {
			return r, nil
		}
		return domain.CommandReceipt{CommandID: c.CommandID, CommandType: c.Type, Status: domain.ReceiptAccepted}, nil
	case domain.ThreadMetadataUpdateCommand:
		return e.UpdateThread(ctx, c)
	case domain.ThreadPinSetCommand:
		return e.SetThreadPinned(ctx, SetThreadPinnedInput{CommandID: c.CommandID, ThreadID: c.ThreadID, Pinned: c.Pinned})
	case domain.ThreadSettleSetCommand:
		return e.SetThreadSettled(ctx, SetThreadSettledInput{CommandID: c.CommandID, ThreadID: c.ThreadID, Settled: c.Settled})
	case domain.ThreadReadMarkCommand:
		return e.markThreadReadCmd(ctx, c)
	case domain.ThreadArchiveCommand:
		return e.ArchiveThread(ctx, c)
	case domain.ThreadUnarchiveCommand:
		return e.UnarchiveThread(ctx, c)
	case domain.ThreadDeleteCommand:
		return e.DeleteThread(ctx, c)
	case domain.ThreadRuntimeModeSetCommand:
		m := c.RuntimeMode
		return e.UpdateRuntimePolicy(ctx, UpdateRuntimePolicyInput{CommandID: c.CommandID, ThreadID: c.ThreadID, RuntimeMode: &m})
	case domain.ThreadInteractionModeSetCommand:
		m := c.InteractionMode
		return e.UpdateRuntimePolicy(ctx, UpdateRuntimePolicyInput{CommandID: c.CommandID, ThreadID: c.ThreadID, InteractionMode: &m})
	case domain.ThreadModelSelectionSetCommand:
		ms := c.ModelSelection
		return e.UpdateRuntimePolicy(ctx, UpdateRuntimePolicyInput{CommandID: c.CommandID, ThreadID: c.ThreadID, ModelSelection: &ms})
	case domain.ThreadStopCommand:
		return e.StopThread(ctx, c)
	case domain.ThreadForkCommand:
		res, err := e.ForkThread(ctx, c)
		return res.Receipt, err
	case domain.ProviderSwitchCommand:
		res, err := e.SwitchProvider(ctx, c)
		return res.Receipt, err
	case domain.MessageDispatchCommand:
		res, err := e.SendMessage(ctx, c)
		return res.Receipt, err
	case domain.RunInterruptCommand:
		return e.InterruptTurn(ctx, c)
	case domain.QueuedRunCancelCommand:
		return e.CancelQueuedRun(ctx, c)
	case domain.QueuedRunEditCommand:
		return e.EditQueuedRun(ctx, c)
	case domain.QueuedRunPromoteToSteerCommand:
		return e.PromoteQueuedRunToSteer(ctx, c)
	case domain.RuntimeRequestRespondCommand:
		return e.RespondRuntimeRequest(ctx, c)
	case domain.CheckpointRollbackCommand:
		return e.RollbackToCheckpoint(ctx, c)
	case domain.CheckpointCaptureCompleteCommand:
		return e.handleCheckpointCaptureComplete(ctx, c)
	case domain.CheckpointRollbackCompleteCommand:
		return e.handleCheckpointRollbackComplete(ctx, c)
	case domain.CheckpointRollbackFailCommand:
		return e.handleCheckpointRollbackFail(ctx, c)
	case domain.DelegatedTaskRequestCommand:
		res, err := e.SpawnSubagent(ctx, c)
		return res.Receipt, err
	case domain.DelegatedTaskCompleteCommand:
		return e.handleDelegatedTaskComplete(ctx, c)
	case domain.SubagentStopCommand:
		return e.StopSubagent(ctx, c)
	case domain.ProviderSessionDetachCommand:
		return e.handleProviderSessionDetachCmd(ctx, c)
	case domain.ProviderTurnFailedCommand:
		return e.handleProviderTurnFailedCmd(ctx, c)
	case domain.RunOutputSubmitCommand:
		return e.handleRunOutputSubmit(ctx, c)
	default:
		return domain.CommandReceipt{}, fmt.Errorf("%w: unsupported command type %q", ErrCommandRejected, cmd.GetType())
	}
}

// ============================================================================
// Thread Lifecycle Commands
// ============================================================================

// CreateThread creates a new AppThread (optionally provisioning a Git worktree beforehand so
// the pure command decision and SQLite TX remain strictly zero-I/O).
func (e *Engine) CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}

	// Fast idempotency check before any optional worktree I/O.
	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.ThreadProjection{}, err
	} else if found {
		if proj, ok, err := e.store.Projections().Get(ctx, domain.ThreadID(existing.AggregateID)); err == nil && ok {
			return proj, nil
		}
		return domain.ThreadProjection{}, nil
	}

	project, found, err := e.store.Projects().Get(ctx, input.ProjectID, false)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !found {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", ErrProjectNotFound, input.ProjectID)
	}

	modelSel := input.ModelSelection
	if modelSel.InstanceID == "" && project.DefaultModelSelection != nil {
		modelSel = *project.DefaultModelSelection
	}
	adapter, err := e.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	caps := adapter.Capabilities()

	runtimeMode := input.RuntimeMode
	if runtimeMode == "" {
		if project.DefaultRuntimeMode != "" {
			runtimeMode = project.DefaultRuntimeMode
		} else {
			runtimeMode = domain.DefaultRuntimeMode
		}
	}
	if err := e.policy.ValidateRuntimeMode(runtimeMode, modelSel.InstanceID, caps); err != nil {
		return domain.ThreadProjection{}, err
	}

	interactionMode := input.InteractionMode
	if interactionMode == "" {
		interactionMode = domain.DefaultInteractionMode
	}
	if err := e.policy.ValidateInteractionMode(interactionMode, modelSel.InstanceID, caps); err != nil {
		return domain.ThreadProjection{}, err
	}

	threadID := input.ThreadID
	if threadID == "" {
		threadID = domain.NewThreadID()
	}

	// Provision Git worktree outside the command lock and DB TX (V2 Invariant #1).
	workspace, err := provisionThreadWorkspace(ctx, project, threadID, input)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	now := e.now()
	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = "New Thread"
	}
	createdBy := input.CreatedBy
	if createdBy == "" {
		createdBy = domain.ActorUser
	}
	creationSource := input.CreationSource
	if creationSource == "" {
		creationSource = domain.CreationSourceCLI
	}
	lineage := domain.ThreadLineage{RootThreadID: threadID}
	if input.Lineage != nil {
		lineage = *input.Lineage
		if lineage.RootThreadID == "" {
			lineage.RootThreadID = threadID
		}
	}

	thread := domain.AppThread{
		ID:                 threadID,
		ProjectID:          project.ID,
		Title:              title,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             workspace.branch,
		WorktreePath:       workspace.worktreePath,
		Lineage:            lineage,
		ForkedFrom:         input.ForkedFrom,
		WorkflowOrigin:     input.WorkflowOrigin,
		CreatedBy:          createdBy,
		CreationSource:     creationSource,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	proj, duplicate, err := e.commitThreadCreation(ctx, cmdID, thread, input.InitialMessage)
	if err != nil || duplicate {
		return proj, errors.Join(err, workspace.discard(ctx))
	}
	return proj, nil
}

func (e *Engine) commitThreadCreation(
	ctx context.Context,
	cmdID domain.CommandID,
	thread domain.AppThread,
	initial *domain.InitialMessageInput,
) (domain.ThreadProjection, bool, error) {
	unlock := e.lockThread(thread.ID)
	defer unlock()

	// Re-check receipt under lock.
	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.ThreadProjection{}, false, err
	} else if found {
		if proj, ok, err := e.store.Projections().Get(ctx, domain.ThreadID(existing.AggregateID)); err == nil && ok {
			return proj, true, nil
		}
	}

	now := thread.CreatedAt
	var proj domain.ThreadProjection
	var events []domain.DomainEvent
	var effects []domain.PendingOutboxEffect

	ev, err := domain.NewDomainEvent(domain.EventThreadCreated, thread.ID, thread, now)
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.ThreadProjection{}, false, err
	}
	events = append(events, ev)

	// Optional initial message starts Run 1 immediately via outbox.
	if initial != nil && strings.TrimSpace(initial.Text) != "" {
		msgID := initial.MessageID
		if msgID == "" {
			msgID = domain.NewMessageID()
		}
		initEvents, initEffects, _, err := e.buildStartRunEvents(
			&proj,
			cmdID,
			msgID,
			initial.Text,
			initial.Attachments,
			thread.ModelSelection,
			thread.CreatedBy,
			thread.CreationSource,
			nil,
			false,
			now,
		)
		if err != nil {
			return domain.ThreadProjection{}, false, err
		}
		events = append(events, initEvents...)
		effects = append(effects, initEffects...)
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(thread.ID),
		CommandType:   domain.CmdThreadCreate,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}

	_, err = e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	return proj, false, nil
}

// UpdateThread updates thread metadata (title, branch, worktreePath).
func (e *Engine) UpdateThread(ctx context.Context, cmd domain.ThreadMetadataUpdateCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.CommandReceipt{}, ErrThreadDeleted
	}

	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventThreadMetadataUpdated, cmd.ThreadID, ThreadMetadataUpdatedPayload{
		Title:        cmd.Title,
		Branch:       cmd.Branch,
		WorktreePath: cmd.WorktreePath,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadMetadataUpdate,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// ArchiveThread marks a thread archived.
func (e *Engine) ArchiveThread(ctx context.Context, cmd domain.ThreadArchiveCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.CommandReceipt{}, ErrThreadDeleted
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventThreadArchived, cmd.ThreadID, ThreadArchivedPayload{ArchivedAt: now}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadArchive,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// UnarchiveThread restores an archived thread to active status.
func (e *Engine) UnarchiveThread(ctx context.Context, cmd domain.ThreadUnarchiveCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.CommandReceipt{}, ErrThreadDeleted
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventThreadUnarchived, cmd.ThreadID, map[string]any{}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadUnarchive,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// DeleteThread soft-deletes a thread and enqueues session detach, subagent stop,
// hidden checkpoint ref purge, and worktree cleanup on the thread's outbox lane.
func (e *Engine) DeleteThread(ctx context.Context, cmd domain.ThreadDeleteCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.CommandReceipt{}, ErrThreadDeleted
	}
	if cmd.OnlyIfUnused && len(proj.Runs) > 0 {
		return domain.CommandReceipt{}, fmt.Errorf("%w: thread has runs", ErrCommandRejected)
	}

	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventThreadDeleted, cmd.ThreadID, ThreadDeletedPayload{DeletedAt: now}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}

	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectDelegatedTasksStop,
				Reason: "Parent thread deleted",
			},
		},
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectProviderSessionDetach,
				Reason: "Thread deleted",
			},
		},
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type: domain.EffectThreadContentPurge,
			},
		},
	}
	if strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:         domain.EffectWorktreeCleanup,
				WorktreePath: proj.Thread.WorktreePath,
			},
		})
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadDelete,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// ForkThread forks sourceThreadID into targetThreadID using native_fork when supported on the
// same driver/instance, or gracefully degrading to a bounded portable_context handoff.
func (e *Engine) ForkThread(ctx context.Context, cmd domain.ThreadForkCommand) (ForkThreadResult, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	if cmd.SourceThreadID == "" {
		cmd.SourceThreadID = cmd.ThreadID
	}
	if cmd.TargetThreadID == "" {
		cmd.TargetThreadID = domain.NewThreadID()
	}

	unlock := e.lockThreads(cmd.SourceThreadID, cmd.TargetThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return ForkThreadResult{}, err
	} else if found {
		targetID := domain.ThreadID(existing.AggregateID)
		proj, _, _ := e.store.Projections().Get(ctx, targetID)
		return ForkThreadResult{
			Receipt:        existing,
			TargetThreadID: targetID,
			Projection:     proj,
			Duplicate:      true,
		}, nil
	}

	srcProj, ok, err := e.store.Projections().Get(ctx, cmd.SourceThreadID)
	if err != nil {
		return ForkThreadResult{}, err
	}
	if !ok {
		return ForkThreadResult{}, ErrThreadNotFound
	}
	if srcProj.Thread.DeletedAt != nil {
		return ForkThreadResult{}, ErrThreadDeleted
	}

	// Resolve source run / point.
	var sourceRun *domain.Run
	var fromSpecificTurn bool
	switch cmd.SourcePoint.Type {
	case "run":
		sourceRun = findRun(&srcProj, cmd.SourcePoint.RunID)
		if sourceRun == nil {
			return ForkThreadResult{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.SourcePoint.RunID)
		}
		fromSpecificTurn = true
	case "checkpoint":
		cp := findCheckpoint(&srcProj, cmd.SourcePoint.CheckpointID)
		if cp == nil {
			return ForkThreadResult{}, fmt.Errorf("%w: %s", ErrCheckpointNotFound, cmd.SourcePoint.CheckpointID)
		}
		if cp.RunID != nil {
			sourceRun = findRun(&srcProj, *cp.RunID)
		}
		fromSpecificTurn = true
	default:
		// latest_stable: latest completed or waiting run.
		for i := len(srcProj.Runs) - 1; i >= 0; i-- {
			r := srcProj.Runs[i]
			if r.Status == domain.RunStatusCompleted || r.Status == domain.RunStatusWaiting ||
				r.Status == domain.RunStatusInterrupted || r.Status == domain.RunStatusFailed {
				cp := r
				sourceRun = &cp
				break
			}
		}
	}

	targetModelSel := srcProj.Thread.ModelSelection
	if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
		targetModelSel = *cmd.ModelSelection
	}
	targetAdapter, err := e.registry.MustGet(targetModelSel.InstanceID)
	if err != nil {
		return ForkThreadResult{}, err
	}
	sourceAdapter, err := e.registry.MustGet(srcProj.Thread.ProviderInstanceID)
	if err != nil {
		return ForkThreadResult{}, err
	}

	srcPT := activeProviderThread(&srcProj, srcProj.Thread.ProviderInstanceID)
	sourceBusy := e.policy.ActiveRun(&srcProj) != nil
	hasNativeTurnBoundary := sourceRun != nil && srcPT != nil &&
		nativeTurnOfRun(&srcProj, sourceRun.ID, srcPT.ID) != nil

	resolution := handoff.ResolveForkStrategy(handoff.ForkStrategyInput{
		SourceProjection:      &srcProj,
		SourceDriver:          sourceAdapter.Driver(),
		SourceInstanceID:      sourceAdapter.InstanceID(),
		TargetDriver:          targetAdapter.Driver(),
		TargetInstanceID:      targetAdapter.InstanceID(),
		TargetCapabilities:    targetAdapter.Capabilities(),
		SourceRun:             sourceRun,
		SourceProviderThread:  srcPT,
		FromSpecificTurn:      fromSpecificTurn,
		HasNativeTurnBoundary: hasNativeTurnBoundary,
		SourceBusy:            sourceBusy,
		MaxChars:              e.maxHandoffChars,
	})

	now := e.now()
	rel := domain.ThreadRelationshipFork
	srcID := srcProj.Thread.ID
	rootID := srcProj.Thread.Lineage.RootThreadID
	if rootID == "" {
		rootID = srcID
	}
	title := strings.TrimSpace(cmd.Title)
	if title == "" {
		title = srcProj.Thread.Title + " (fork)"
	}
	createdBy := cmd.CreatedBy
	if createdBy == "" {
		createdBy = domain.ActorUser
	}
	creationSource := cmd.CreationSource
	if creationSource == "" {
		creationSource = domain.CreationSourceCLI
	}

	// Ensure target thread runtime/interaction modes are valid for target adapter.
	runtimeMode := srcProj.Thread.RuntimeMode
	if !targetAdapter.Capabilities().SupportsRuntimeMode(runtimeMode) {
		runtimeMode = domain.DefaultRuntimeMode
	}
	interactionMode := srcProj.Thread.InteractionMode
	if !targetAdapter.Capabilities().SupportsInteractionMode(interactionMode) {
		interactionMode = domain.DefaultInteractionMode
	}

	forkOrigin := &domain.ThreadForkOrigin{
		Type:     "run",
		ThreadID: srcID,
	}
	if sourceRun != nil {
		forkOrigin.RunID = sourceRun.ID
	}
	if cmd.SourcePoint.Type == "checkpoint" {
		forkOrigin.Type = "checkpoint"
		forkOrigin.CheckpointID = cmd.SourcePoint.CheckpointID
	}

	targetThread := domain.AppThread{
		ID:                 cmd.TargetThreadID,
		ProjectID:          srcProj.Thread.ProjectID,
		Title:              title,
		ProviderInstanceID: targetModelSel.InstanceID,
		ModelSelection:     targetModelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             srcProj.Thread.Branch,
		WorktreePath:       srcProj.Thread.WorktreePath,
		Lineage: domain.ThreadLineage{
			ParentThreadID:       &srcID,
			RelationshipToParent: &rel,
			RootThreadID:         rootID,
		},
		ForkedFrom:     forkOrigin,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	srcPoint := domain.ContextSourcePoint{
		ThreadID: srcID,
	}
	if sourceRun != nil {
		rid := sourceRun.ID
		srcPoint.RunID = &rid
	}
	if srcPT != nil && srcPT.NativeThreadRef != nil {
		ref := *srcPT.NativeThreadRef
		srcPoint.ProviderThreadRef = &ref
	}

	srcInst := srcProj.Thread.ProviderInstanceID
	tgtInst := targetModelSel.InstanceID
	transfer := domain.ContextTransfer{
		ID:                       domain.NewContextTransferID(),
		Type:                     domain.ContextTransferFork,
		SourceThreadID:           srcID,
		TargetThreadID:           cmd.TargetThreadID,
		SourcePoint:              srcPoint,
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		CreatedBy:                createdBy,
		CreatedAt:                now,
		UpdatedAt:                now,
	}

	var targetProj domain.ThreadProjection
	var events []domain.DomainEvent

	evCreated, err := domain.NewDomainEvent(domain.EventThreadCreated, cmd.TargetThreadID, targetThread, now)
	if err != nil {
		return ForkThreadResult{}, err
	}
	if err := ApplyEvent(&targetProj, evCreated); err != nil {
		return ForkThreadResult{}, err
	}
	events = append(events, evCreated)

	if resolution.Strategy == handoff.StrategyNativeFork {
		transfer.Status = domain.ContextTransferResolvedNative
		transfer.Resolution = &domain.ContextTransferResolution{
			Strategy:          string(handoff.StrategyNativeFork),
			ProviderThreadRef: srcPoint.ProviderThreadRef,
		}
	} else {
		transfer.Status = domain.ContextTransferResolvedPortable
		if resolution.Handoff != nil {
			h := *resolution.Handoff
			h.ThreadID = cmd.TargetThreadID
			xid := transfer.ID
			h.TransferID = &xid
			hid := h.ID
			transfer.Resolution = &domain.ContextTransferResolution{
				Strategy:         string(handoff.StrategyPortableContext),
				ContextHandoffID: &hid,
			}
			resolution.Handoff = &h

			evHandoff, err := domain.NewDomainEvent(domain.EventContextHandoffUpdated, cmd.TargetThreadID, h, now)
			if err != nil {
				return ForkThreadResult{}, err
			}
			if err := ApplyEvent(&targetProj, evHandoff); err != nil {
				return ForkThreadResult{}, err
			}
			events = append(events, evHandoff)

			handoffItem := domain.TurnItem{
				ID:               domain.NewTurnItemID(),
				Type:             domain.TurnItemHandoff,
				ThreadID:         cmd.TargetThreadID,
				Status:           domain.TurnItemStatusCompleted,
				ContextHandoffID: &hid,
				HandoffStrategy:  h.Strategy,
				Summary:          h.SummaryText,
				ForkSource:       forkOrigin,
				UpdatedAt:        now,
			}
			evItem, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.TargetThreadID, TurnItemUpdatedPayload{Item: handoffItem}, now)
			if err != nil {
				return ForkThreadResult{}, err
			}
			if err := ApplyEvent(&targetProj, evItem); err != nil {
				return ForkThreadResult{}, err
			}
			events = append(events, evItem)
		} else {
			transfer.Resolution = &domain.ContextTransferResolution{
				Strategy: string(handoff.StrategyPortableContext),
			}
		}
	}

	evXfr, err := domain.NewDomainEvent(domain.EventContextTransferCreated, cmd.TargetThreadID, transfer, now)
	if err != nil {
		return ForkThreadResult{}, err
	}
	if err := ApplyEvent(&targetProj, evXfr); err != nil {
		return ForkThreadResult{}, err
	}
	events = append(events, evXfr)

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.TargetThreadID),
		CommandType:   domain.CmdThreadFork,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}

	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{targetProj},
	})
	if err != nil {
		return ForkThreadResult{}, err
	}

	return ForkThreadResult{
		Receipt:        *res.Receipt,
		TargetThreadID: cmd.TargetThreadID,
		Projection:     targetProj,
		Strategy:       resolution.Strategy,
		Transfer:       transfer,
		Handoff:        resolution.Handoff,
	}, nil
}

// SwitchProvider switches an existing thread to a different provider/model mid-thread,
// detaching the old provider session and creating a portable context handoff for the next turn.
func (e *Engine) SwitchProvider(ctx context.Context, cmd domain.ProviderSwitchCommand) (SwitchProviderResult, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return SwitchProviderResult{}, err
	} else if found {
		return SwitchProviderResult{Receipt: existing, Duplicate: true}, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return SwitchProviderResult{}, err
	}
	if !ok {
		return SwitchProviderResult{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return SwitchProviderResult{}, ErrThreadDeleted
	}
	if active := e.policy.ActiveRun(&proj); active != nil {
		return SwitchProviderResult{}, fmt.Errorf("%w: cannot switch provider while run %s is %s", ErrActiveRunInProgress, active.ID, active.Status)
	}

	targetAdapter, err := e.registry.MustGet(cmd.ModelSelection.InstanceID)
	if err != nil {
		return SwitchProviderResult{}, err
	}
	sourceAdapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return SwitchProviderResult{}, err
	}

	// Verify target provider supports current runtime mode (never silently emulate unsupported modes).
	if err := e.policy.ValidateRuntimeMode(proj.Thread.RuntimeMode, targetAdapter.InstanceID(), targetAdapter.Capabilities()); err != nil {
		return SwitchProviderResult{}, err
	}

	srcPT := activeProviderThread(&proj, proj.Thread.ProviderInstanceID)
	resolution := handoff.ResolveProviderSwitchStrategy(handoff.ProviderSwitchStrategyInput{
		SourceProjection:     &proj,
		SourceDriver:         sourceAdapter.Driver(),
		SourceInstanceID:     sourceAdapter.InstanceID(),
		TargetDriver:         targetAdapter.Driver(),
		TargetInstanceID:     targetAdapter.InstanceID(),
		TargetCapabilities:   targetAdapter.Capabilities(),
		SourceProviderThread: srcPT,
		MaxChars:             e.maxHandoffChars,
	})

	now := e.now()
	var events []domain.DomainEvent
	var effects []domain.PendingOutboxEffect

	evSwitch, err := domain.NewDomainEvent(domain.EventThreadProviderSwitched, cmd.ThreadID, ThreadProviderSwitchedPayload{
		ProviderInstanceID: cmd.ModelSelection.InstanceID,
		ModelSelection:     cmd.ModelSelection,
		ClearActiveThread:  resolution.Strategy == handoff.StrategyPortableContext,
	}, now)
	if err != nil {
		return SwitchProviderResult{}, err
	}
	if err := ApplyEvent(&proj, evSwitch); err != nil {
		return SwitchProviderResult{}, err
	}
	events = append(events, evSwitch)

	srcInst := sourceAdapter.InstanceID()
	tgtInst := targetAdapter.InstanceID()
	transfer := domain.ContextTransfer{
		ID:                       domain.NewContextTransferID(),
		Type:                     domain.ContextTransferProviderHandoff,
		SourceThreadID:           cmd.ThreadID,
		TargetThreadID:           cmd.ThreadID,
		SourcePoint:              domain.ContextSourcePoint{ThreadID: cmd.ThreadID},
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		CreatedBy:                domain.ActorUser,
		CreatedAt:                now,
		UpdatedAt:                now,
	}

	if resolution.Strategy == handoff.StrategyNativeFork {
		transfer.Status = domain.ContextTransferResolvedNative
		transfer.Resolution = &domain.ContextTransferResolution{Strategy: string(handoff.StrategyNativeFork)}
	} else {
		transfer.Status = domain.ContextTransferResolvedPortable
		if resolution.Handoff != nil {
			h := *resolution.Handoff
			h.ThreadID = cmd.ThreadID
			xid := transfer.ID
			h.TransferID = &xid
			hid := h.ID
			transfer.Resolution = &domain.ContextTransferResolution{
				Strategy:         string(handoff.StrategyPortableContext),
				ContextHandoffID: &hid,
			}
			resolution.Handoff = &h

			evHandoff, err := domain.NewDomainEvent(domain.EventContextHandoffUpdated, cmd.ThreadID, h, now)
			if err != nil {
				return SwitchProviderResult{}, err
			}
			if err := ApplyEvent(&proj, evHandoff); err != nil {
				return SwitchProviderResult{}, err
			}
			events = append(events, evHandoff)

			handoffItem := domain.TurnItem{
				ID:               domain.NewTurnItemID(),
				Type:             domain.TurnItemHandoff,
				ThreadID:         cmd.ThreadID,
				Status:           domain.TurnItemStatusCompleted,
				ContextHandoffID: &hid,
				HandoffStrategy:  h.Strategy,
				Summary:          h.SummaryText,
				UpdatedAt:        now,
			}
			evItem, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: handoffItem}, now)
			if err != nil {
				return SwitchProviderResult{}, err
			}
			if err := ApplyEvent(&proj, evItem); err != nil {
				return SwitchProviderResult{}, err
			}
			events = append(events, evItem)
		}
	}

	evXfr, err := domain.NewDomainEvent(domain.EventContextTransferCreated, cmd.ThreadID, transfer, now)
	if err != nil {
		return SwitchProviderResult{}, err
	}
	if err := ApplyEvent(&proj, evXfr); err != nil {
		return SwitchProviderResult{}, err
	}
	events = append(events, evXfr)

	if srcInst != tgtInst {
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectProviderSessionDetach,
				Reason: fmt.Sprintf("Switched provider from %s to %s", srcInst, tgtInst),
			},
		})
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdProviderSwitch,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return SwitchProviderResult{}, err
	}
	return SwitchProviderResult{
		Receipt:  *res.Receipt,
		Strategy: resolution.Strategy,
		Transfer: transfer,
		Handoff:  resolution.Handoff,
	}, nil
}

// ============================================================================
// Turn Lifecycle Commands
// ============================================================================

// SendMessage dispatches a user/agent message using pure CommandPolicy resolution:
// immediate turn start, queuing behind active run/checkpoint, or live steering.
func (e *Engine) SendMessage(ctx context.Context, cmd domain.MessageDispatchCommand) (SendMessageResult, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	if cmd.MessageID == "" {
		cmd.MessageID = domain.NewMessageID()
	}
	if cmd.CreatedBy == "" {
		cmd.CreatedBy = domain.ActorUser
	}
	if cmd.CreationSource == "" {
		cmd.CreationSource = domain.CreationSourceCLI
	}

	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return SendMessageResult{}, err
	} else if found {
		return SendMessageResult{
			Receipt:   existing,
			MessageID: cmd.MessageID,
			Duplicate: true,
		}, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return SendMessageResult{}, err
	}
	if !ok {
		return SendMessageResult{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return SendMessageResult{}, ErrThreadDeleted
	}

	modelSel := proj.Thread.ModelSelection
	if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
		modelSel = *cmd.ModelSelection
	}
	adapter, err := e.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return SendMessageResult{}, err
	}
	caps := adapter.Capabilities()

	resolvedMode, err := e.policy.ResolveMessageDispatch(&proj, cmd, caps)
	if err != nil {
		return SendMessageResult{}, err
	}

	now := e.now()
	var (
		events  []domain.DomainEvent
		effects []domain.PendingOutboxEffect
		runID   *domain.RunID
	)

	switch resolvedMode.Type {
	case domain.DispatchStartImmediately:
		evs, effs, createdRunID, err := e.buildStartRunEvents(
			&proj,
			cmd.CommandID,
			cmd.MessageID,
			cmd.Text,
			cmd.Attachments,
			modelSel,
			cmd.CreatedBy,
			cmd.CreationSource,
			cmd.SenderThreadID,
			cmd.FreshContext,
			now,
		)
		if err != nil {
			return SendMessageResult{}, err
		}
		events = append(events, evs...)
		effects = append(effects, effs...)
		runID = &createdRunID

	case domain.DispatchQueueAfterActive:
		evs, createdRunID, err := e.buildQueuedRunEvents(
			&proj,
			cmd.MessageID,
			cmd.Text,
			cmd.Attachments,
			modelSel,
			cmd.CreatedBy,
			cmd.CreationSource,
			cmd.SenderThreadID,
			cmd.ExplicitQueue,
			cmd.FreshContext,
			now,
		)
		if err != nil {
			return SendMessageResult{}, err
		}
		events = append(events, evs...)
		runID = &createdRunID

	case domain.DispatchSteerActive:
		targetRunID := resolvedMode.TargetRunID
		if targetRunID == nil {
			if active := e.policy.ActiveRun(&proj); active != nil {
				id := active.ID
				targetRunID = &id
			}
		}
		if targetRunID == nil {
			return SendMessageResult{}, fmt.Errorf("%w: no active run to steer", ErrCommandRejected)
		}
		msg := domain.ConversationMessage{
			ID:             cmd.MessageID,
			ThreadID:       cmd.ThreadID,
			RunID:          targetRunID,
			Role:           domain.MessageRoleUser,
			Text:           cmd.Text,
			Attachments:    cmd.Attachments,
			CreatedBy:      cmd.CreatedBy,
			CreationSource: cmd.CreationSource,
			SenderThreadID: cmd.SenderThreadID,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		evMsg, err := domain.NewDomainEvent(domain.EventMessageUpdated, cmd.ThreadID, MessageUpdatedPayload{Message: msg}, now)
		if err != nil {
			return SendMessageResult{}, err
		}
		evMsg.RunID = targetRunID
		if err := ApplyEvent(&proj, evMsg); err != nil {
			return SendMessageResult{}, err
		}
		events = append(events, evMsg)

		mid := msg.ID
		item := domain.TurnItem{
			ID:             domain.NewTurnItemID(),
			Type:           domain.TurnItemUserMessage,
			ThreadID:       cmd.ThreadID,
			RunID:          targetRunID,
			Status:         domain.TurnItemStatusPending,
			MessageID:      &mid,
			Text:           cmd.Text,
			Attachments:    cmd.Attachments,
			InputIntent:    domain.InputIntentSteer,
			CreatedBy:      cmd.CreatedBy,
			CreationSource: cmd.CreationSource,
			UpdatedAt:      now,
		}
		evItem, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: item}, now)
		if err != nil {
			return SendMessageResult{}, err
		}
		evItem.RunID = targetRunID
		if err := ApplyEvent(&proj, evItem); err != nil {
			return SendMessageResult{}, err
		}
		events = append(events, evItem)

		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:           domain.EffectProviderTurnSteer,
				RunID:          targetRunID,
				MessageID:      &mid,
				ModelSelection: cmd.ModelSelection,
			},
		})
		runID = targetRunID

	default:
		return SendMessageResult{}, fmt.Errorf("%w: unsupported dispatch mode %q", ErrCommandRejected, resolvedMode.Type)
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdMessageDispatch,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}

	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return SendMessageResult{}, err
	}

	return SendMessageResult{
		Receipt:      *res.Receipt,
		DispatchMode: resolvedMode,
		RunID:        runID,
		MessageID:    cmd.MessageID,
		Duplicate:    res.DuplicateReceipt,
	}, nil
}

func (e *Engine) buildStartRunEvents(
	proj *domain.ThreadProjection,
	cmdID domain.CommandID,
	msgID domain.MessageID,
	text string,
	attachments []domain.ChatAttachment,
	modelSel domain.ModelSelection,
	createdBy domain.Actor,
	creationSource domain.CreationSource,
	senderThreadID *domain.ThreadID,
	freshContext bool,
	now time.Time,
) ([]domain.DomainEvent, []domain.PendingOutboxEffect, domain.RunID, error) {
	runID := domain.NewRunID()
	attemptID := domain.NewRunAttemptID()
	rootNodeID := domain.NewNodeID()
	ordinal := nextRunOrdinal(proj)

	run := domain.Run{
		ID:                 runID,
		ThreadID:           proj.Thread.ID,
		Ordinal:            ordinal,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		ProviderThreadID:   proj.Thread.ActiveProviderThreadID,
		UserMessageID:      msgID,
		RootNodeID:         &rootNodeID,
		ActiveAttemptID:    &attemptID,
		Status:             domain.RunStatusStarting,
		FreshContext:       freshContext,
		RequestedAt:        now,
		StartedAt:          &now,
	}

	var ptID domain.ProviderThreadID
	if proj.Thread.ActiveProviderThreadID != nil {
		ptID = *proj.Thread.ActiveProviderThreadID
	}
	attempt := domain.RunAttempt{
		ID:                 attemptID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: modelSel.InstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
		},
		StartedAt: &now,
	}

	node := domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     proj.Thread.ID,
		RunID:        &runID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}

	msg := domain.ConversationMessage{
		ID:             msgID,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		NodeID:         &rootNodeID,
		Role:           domain.MessageRoleUser,
		Text:           text,
		Attachments:    attachments,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		SenderThreadID: senderThreadID,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	mid := msgID
	itemID := findUserTurnItemIDForMessage(proj, msgID)
	if itemID == "" {
		itemID = domain.NewTurnItemID()
	}
	item := domain.TurnItem{
		ID:             itemID,
		Type:           domain.TurnItemUserMessage,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		NodeID:         &rootNodeID,
		Status:         domain.TurnItemStatusCompleted,
		MessageID:      &mid,
		Text:           text,
		Attachments:    attachments,
		InputIntent:    domain.InputIntentTurnStart,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		StartedAt:      &now,
		CompletedAt:    &now,
		UpdatedAt:      now,
	}

	var events []domain.DomainEvent
	add := func(t domain.EventType, payload any) error {
		ev, err := domain.NewDomainEvent(t, proj.Thread.ID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = &runID
		ev.NodeID = &rootNodeID
		if err := ApplyEvent(proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	if err := add(domain.EventRunCreated, run); err != nil {
		return nil, nil, "", err
	}
	if err := add(domain.EventRunAttemptCreated, attempt); err != nil {
		return nil, nil, "", err
	}
	if err := add(domain.EventNodeUpdated, node); err != nil {
		return nil, nil, "", err
	}
	if err := add(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}); err != nil {
		return nil, nil, "", err
	}
	if err := add(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}); err != nil {
		return nil, nil, "", err
	}

	rid := runID
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmdID,
			ThreadID:  proj.Thread.ID,
			Request: domain.OutboxEffectRequest{
				Type:      domain.EffectProviderTurnStart,
				RunID:     &rid,
				MessageID: &mid,
			},
		},
	}
	return events, effects, runID, nil
}

func (e *Engine) buildQueuedRunEvents(
	proj *domain.ThreadProjection,
	msgID domain.MessageID,
	text string,
	attachments []domain.ChatAttachment,
	modelSel domain.ModelSelection,
	createdBy domain.Actor,
	creationSource domain.CreationSource,
	senderThreadID *domain.ThreadID,
	explicitQueue bool,
	freshContext bool,
	now time.Time,
) ([]domain.DomainEvent, domain.RunID, error) {
	runID := domain.NewRunID()
	ordinal := nextRunOrdinal(proj)
	queuePos := nextQueuePosition(proj)

	run := domain.Run{
		ID:                 runID,
		ThreadID:           proj.Thread.ID,
		Ordinal:            ordinal,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		UserMessageID:      msgID,
		Status:             domain.RunStatusQueued,
		QueuePosition:      &queuePos,
		ExplicitQueue:      explicitQueue,
		FreshContext:       freshContext,
		RequestedAt:        now,
	}

	msg := domain.ConversationMessage{
		ID:             msgID,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		Role:           domain.MessageRoleUser,
		Text:           text,
		Attachments:    attachments,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		SenderThreadID: senderThreadID,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	mid := msgID
	itemID := findUserTurnItemIDForMessage(proj, msgID)
	if itemID == "" {
		itemID = domain.NewTurnItemID()
	}
	item := domain.TurnItem{
		ID:             itemID,
		Type:           domain.TurnItemUserMessage,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		Status:         domain.TurnItemStatusPending,
		MessageID:      &mid,
		Text:           text,
		Attachments:    attachments,
		InputIntent:    domain.InputIntentQueuedTurn,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		UpdatedAt:      now,
	}

	var events []domain.DomainEvent
	add := func(t domain.EventType, payload any) error {
		ev, err := domain.NewDomainEvent(t, proj.Thread.ID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = &runID
		if err := ApplyEvent(proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	if err := add(domain.EventRunCreated, run); err != nil {
		return nil, "", err
	}
	if err := add(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}); err != nil {
		return nil, "", err
	}
	if err := add(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}); err != nil {
		return nil, "", err
	}
	return events, runID, nil
}

// buildPromoteQueuedRunEvents promotes the next unheld queued run on proj to RunStatusStarting
// and produces its provider-turn.start outbox effect.
func (e *Engine) buildPromoteQueuedRunEvents(
	proj *domain.ThreadProjection,
	cmdID domain.CommandID,
	now time.Time,
) ([]domain.DomainEvent, []domain.PendingOutboxEffect, error) {
	if e.policy.ActiveRun(proj) != nil || e.policy.HasPendingCheckpoint(proj) {
		return nil, nil, nil
	}
	nextRun := e.policy.NextQueuedRun(proj)
	if nextRun == nil {
		return nil, nil, nil
	}

	attemptID := domain.NewRunAttemptID()
	rootNodeID := domain.NewNodeID()
	run := *nextRun
	run.Status = domain.RunStatusStarting
	run.QueuePosition = nil
	run.RootNodeID = &rootNodeID
	run.ActiveAttemptID = &attemptID
	run.StartedAt = &now
	run.ProviderThreadID = proj.Thread.ActiveProviderThreadID

	var ptID domain.ProviderThreadID
	if proj.Thread.ActiveProviderThreadID != nil {
		ptID = *proj.Thread.ActiveProviderThreadID
	}
	attempt := domain.RunAttempt{
		ID:                 attemptID,
		RunID:              run.ID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: run.ProviderInstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
		},
		StartedAt: &now,
	}
	node := domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     proj.Thread.ID,
		RunID:        &run.ID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}

	var events []domain.DomainEvent
	add := func(t domain.EventType, payload any) error {
		ev, err := domain.NewDomainEvent(t, proj.Thread.ID, payload, now)
		if err != nil {
			return err
		}
		rid := run.ID
		ev.RunID = &rid
		ev.NodeID = &rootNodeID
		if err := ApplyEvent(proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	if err := add(domain.EventRunUpdated, run); err != nil {
		return nil, nil, err
	}
	if err := add(domain.EventRunAttemptCreated, attempt); err != nil {
		return nil, nil, err
	}
	if err := add(domain.EventNodeUpdated, node); err != nil {
		return nil, nil, err
	}

	// Mark the queued user message TurnItem as completed/dispatched.
	for _, it := range proj.TurnItems {
		if it.RunID != nil && *it.RunID == run.ID && it.Type == domain.TurnItemUserMessage {
			updated := it
			updated.Status = domain.TurnItemStatusCompleted
			updated.UpdatedAt = now
			if err := add(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: updated}); err != nil {
				return nil, nil, err
			}
			break
		}
	}

	rid := run.ID
	mid := run.UserMessageID
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmdID,
			ThreadID:  proj.Thread.ID,
			Request: domain.OutboxEffectRequest{
				Type:      domain.EffectProviderTurnStart,
				RunID:     &rid,
				MessageID: &mid,
			},
		},
	}
	return events, effects, nil
}

// InterruptTurn interrupts an active turn on a thread.
func (e *Engine) InterruptTurn(ctx context.Context, cmd domain.RunInterruptCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := e.policy.ValidateInterrupt(cmd, proj.Thread.ProviderInstanceID, adapter.Capabilities()); err != nil {
		return domain.CommandReceipt{}, err
	}

	var targetRun *domain.Run
	if cmd.RunID != "" {
		targetRun = findRun(&proj, cmd.RunID)
	}
	if targetRun == nil {
		targetRun = e.policy.ActiveRun(&proj)
	}
	if targetRun == nil || domain.IsRunTerminal(targetRun.Status) {
		now := e.now()
		receipt := domain.CommandReceipt{
			CommandID:     cmd.CommandID,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(cmd.ThreadID),
			CommandType:   domain.CmdRunInterrupt,
			AcceptedAt:    now,
			Status:        domain.ReceiptAccepted,
		}
		res, err := e.sink.Commit(ctx, CommitInput{CommandID: &cmd.CommandID, Receipt: &receipt})
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		return *res.Receipt, nil
	}

	now := e.now()
	var events []domain.DomainEvent

	if cmd.HoldQueue {
		for _, r := range proj.Runs {
			if r.Status == domain.RunStatusQueued && !r.QueueHeld {
				held := r
				held.QueueHeld = true
				ev, err := domain.NewDomainEvent(domain.EventRunUpdated, cmd.ThreadID, held, now)
				if err != nil {
					return domain.CommandReceipt{}, err
				}
				if err := ApplyEvent(&proj, ev); err != nil {
					return domain.CommandReceipt{}, err
				}
				events = append(events, ev)
			}
		}
	}

	rid := targetRun.ID
	reqItem := domain.TurnItem{
		ID:        domain.NewTurnItemID(),
		Type:      domain.TurnItemRunInterruptRequest,
		ThreadID:  cmd.ThreadID,
		RunID:     &rid,
		Status:    domain.TurnItemStatusPending,
		Reason:    cmd.Reason,
		UpdatedAt: now,
	}
	evItem, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: reqItem}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	evItem.RunID = &rid
	if err := ApplyEvent(&proj, evItem); err != nil {
		return domain.CommandReceipt{}, err
	}
	events = append(events, evItem)

	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectProviderTurnInterrupt,
				RunID:  &rid,
				Reason: cmd.Reason,
			},
		},
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdRunInterrupt,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// StopThread interrupts any active run on threadID and optionally propagates cancellation
// to all delegated child subagents via EffectDelegatedTasksStop.
func (e *Engine) StopThread(ctx context.Context, cmd domain.ThreadStopCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	var events []domain.DomainEvent
	var effects []domain.PendingOutboxEffect

	if active := e.policy.ActiveRun(&proj); active != nil {
		rid := active.ID
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectProviderTurnInterrupt,
				RunID:  &rid,
				Reason: cmd.Reason,
			},
		})
	}

	if cmd.StopDelegatedTasks {
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:   domain.EffectDelegatedTasksStop,
				Reason: cmd.Reason,
			},
		})
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadStop,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// RespondRuntimeRequest submits a user decision (approval) or structured answers (question)
// for a pending RuntimeRequest and enqueues EffectRuntimeRequestRespond.
func (e *Engine) RespondRuntimeRequest(ctx context.Context, cmd domain.RuntimeRequestRespondCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	var target *domain.RuntimeRequest
	for i := range proj.RuntimeRequests {
		if proj.RuntimeRequests[i].ID == cmd.RequestID {
			r := proj.RuntimeRequests[i]
			target = &r
			break
		}
	}
	if target == nil {
		return domain.CommandReceipt{}, fmt.Errorf("%w: %s", ErrRuntimeRequestNotFound, cmd.RequestID)
	}
	if target.Status != domain.RuntimeRequestPending {
		return domain.CommandReceipt{}, fmt.Errorf("%w: runtime request %s is %s", ErrCommandRejected, cmd.RequestID, target.Status)
	}

	now := e.now()
	updated := *target
	updated.Status = domain.RuntimeRequestResolved
	updated.Decision = cmd.Decision
	updated.Feedback = cmd.Feedback
	updated.Answers = cmd.Answers
	updated.ResolvedAt = &now

	evReq, err := domain.NewDomainEvent(domain.EventRuntimeRequestUpdated, cmd.ThreadID, updated, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	evReq.RunID = updated.RunID
	if err := ApplyEvent(&proj, evReq); err != nil {
		return domain.CommandReceipt{}, err
	}
	events := []domain.DomainEvent{evReq}

	// Update corresponding TurnItem if present.
	for _, it := range proj.TurnItems {
		if it.RequestID != nil && *it.RequestID == cmd.RequestID {
			updItem := it
			updItem.Status = domain.TurnItemStatusCompleted
			updItem.Answers = cmd.Answers
			updItem.CompletedAt = &now
			updItem.UpdatedAt = now
			evIt, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: updItem}, now)
			if err != nil {
				return domain.CommandReceipt{}, err
			}
			if err := ApplyEvent(&proj, evIt); err != nil {
				return domain.CommandReceipt{}, err
			}
			events = append(events, evIt)
			break
		}
	}

	reqID := cmd.RequestID
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:      domain.EffectRuntimeRequestRespond,
				RequestID: &reqID,
				Decision:  cmd.Decision,
				Feedback:  cmd.Feedback,
				Answers:   cmd.Answers,
			},
		},
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdRuntimeRequestRespond,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// UpdateRuntimePolicy updates runtime mode, interaction mode, and/or model selection after
// strictly validating against the provider's declared ProviderCapabilities.
func (e *Engine) UpdateRuntimePolicy(ctx context.Context, input UpdateRuntimePolicyInput) (domain.CommandReceipt, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(input.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, input.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.CommandReceipt{}, ErrThreadDeleted
	}

	targetInstanceID := proj.Thread.ProviderInstanceID
	if input.ModelSelection != nil && input.ModelSelection.InstanceID != "" {
		targetInstanceID = input.ModelSelection.InstanceID
	}
	adapter, err := e.registry.MustGet(targetInstanceID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	caps := adapter.Capabilities()

	now := e.now()
	var events []domain.DomainEvent
	var effects []domain.PendingOutboxEffect

	if input.RuntimeMode != nil {
		if err := e.policy.ValidateRuntimeMode(*input.RuntimeMode, targetInstanceID, caps); err != nil {
			return domain.CommandReceipt{}, err
		}
		ev, err := domain.NewDomainEvent(domain.EventThreadRuntimeModeUpdated, input.ThreadID, ThreadRuntimeModeUpdatedPayload{
			RuntimeMode: *input.RuntimeMode,
		}, now)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if err := ApplyEvent(&proj, ev); err != nil {
			return domain.CommandReceipt{}, err
		}
		events = append(events, ev)
	}

	if input.InteractionMode != nil {
		if err := e.policy.ValidateInteractionMode(*input.InteractionMode, targetInstanceID, caps); err != nil {
			return domain.CommandReceipt{}, err
		}
		ev, err := domain.NewDomainEvent(domain.EventThreadInteractionModeUpdated, input.ThreadID, ThreadInteractionModeUpdatedPayload{
			InteractionMode: *input.InteractionMode,
		}, now)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if err := ApplyEvent(&proj, ev); err != nil {
			return domain.CommandReceipt{}, err
		}
		events = append(events, ev)
	}

	if input.ModelSelection != nil {
		ms := *input.ModelSelection
		if ms.InstanceID == "" {
			ms.InstanceID = proj.Thread.ProviderInstanceID
		}
		ev, err := domain.NewDomainEvent(domain.EventThreadModelSelectionUpdated, input.ThreadID, ThreadModelSelectionUpdatedPayload{
			ModelSelection: ms,
		}, now)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if err := ApplyEvent(&proj, ev); err != nil {
			return domain.CommandReceipt{}, err
		}
		events = append(events, ev)
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:           domain.EffectProviderApplyModelSelection,
				ModelSelection: &ms,
			},
		})
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(input.ThreadID),
		CommandType:   domain.CmdThreadRuntimeModeSet,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// ============================================================================
// Checkpoints & Coordinated Rollback
// ============================================================================

// CaptureCheckpoint enqueues a manual or baseline/turn checkpoint capture on the thread's FIFO lane.
func (e *Engine) CaptureCheckpoint(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID) (domain.CommandReceipt, error) {
	cmdID := domain.NewCommandID()
	unlock := e.lockThread(threadID)
	defer unlock()

	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	now := e.now()
	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(threadID),
		CommandType:   domain.CmdCheckpointCaptureComplete,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmdID,
			ThreadID:  threadID,
			Request: domain.OutboxEffectRequest{
				Type:  domain.EffectCheckpointCapture,
				RunID: runID,
			},
		},
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// RollbackToCheckpoint validates rollback capability & workspace isolation BEFORE touching
// any workspace files, then enqueues coordinated provider conversation + workspace rollback.
func (e *Engine) RollbackToCheckpoint(ctx context.Context, cmd domain.CheckpointRollbackCommand, opts ...RollbackOption) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	var cfg rollbackOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Pre-flight workspace isolation check outside thread lock & DB TX when restoring files.
	if cmd.RestoreFiles && !cfg.force {
		isoRes, err := e.CheckRollbackIsolation(ctx, cmd.ThreadID, cfg.requireWorktree)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if !isoRes.Isolated {
			return domain.CommandReceipt{}, isoRes.Err()
		}
	}

	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	// Pure V2 capability & eligibility check: rejects BEFORE touching workspace files if provider cannot roll back!
	targetCP, err := e.policy.ValidateRollbackEligibility(&proj, cmd, adapter.Capabilities())
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	now := e.now()
	scopeID := targetCP.ScopeID
	if cmd.ScopeID != "" {
		scopeID = cmd.ScopeID
	}

	evReq, err := domain.NewDomainEvent(domain.EventCheckpointRollbackRequested, cmd.ThreadID, CheckpointRollbackRequestedPayload{
		RequestID:    cmd.CommandID,
		ScopeID:      scopeID,
		CheckpointID: targetCP.ID,
		RestoreFiles: cmd.RestoreFiles,
		RequestedAt:  now,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, evReq); err != nil {
		return domain.CommandReceipt{}, err
	}

	cpID := targetCP.ID
	scID := scopeID
	detail := ""
	if cfg.force {
		detail = "force"
	}
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:         domain.EffectProviderThreadRollback,
				CheckpointID: &cpID,
				ScopeID:      &scID,
				RestoreFiles: cmd.RestoreFiles,
				Detail:       detail,
			},
		},
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdCheckpointRollback,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{evReq},
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// ============================================================================
// Subagents
// ============================================================================

// SpawnSubagent creates a child thread with RelationshipToParent = "subagent", registers
// the Subagent entity & TurnItem on the parent thread, and starts the child's initial run.
func (e *Engine) SpawnSubagent(ctx context.Context, cmd domain.DelegatedTaskRequestCommand) (SpawnSubagentResult, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	if cmd.ParentThreadID == "" {
		cmd.ParentThreadID = cmd.ThreadID
	}
	if cmd.ChildThreadID == "" {
		cmd.ChildThreadID = domain.NewThreadID()
	}

	unlock := e.lockThreads(cmd.ParentThreadID, cmd.ChildThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return SpawnSubagentResult{}, err
	} else if found {
		return SpawnSubagentResult{
			Receipt:       existing,
			ChildThreadID: cmd.ChildThreadID,
			Duplicate:     true,
		}, nil
	}

	parentProj, ok, err := e.store.Projections().Get(ctx, cmd.ParentThreadID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	if !ok {
		return SpawnSubagentResult{}, ErrThreadNotFound
	}
	if parentProj.Thread.DeletedAt != nil {
		return SpawnSubagentResult{}, ErrThreadDeleted
	}

	modelSel := cmd.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel = parentProj.Thread.ModelSelection
	}
	adapter, err := e.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	caps := adapter.Capabilities()

	runtimeMode := cmd.RuntimeMode
	if runtimeMode == "" {
		runtimeMode = parentProj.Thread.RuntimeMode
	}
	if err := e.policy.ValidateRuntimeMode(runtimeMode, modelSel.InstanceID, caps); err != nil {
		return SpawnSubagentResult{}, err
	}
	interactionMode := cmd.InteractionMode
	if interactionMode == "" {
		interactionMode = domain.InteractionModeDefault
	}
	if err := e.policy.ValidateInteractionMode(interactionMode, modelSel.InstanceID, caps); err != nil {
		return SpawnSubagentResult{}, err
	}

	now := e.now()
	rel := domain.ThreadRelationshipSubagent
	parentID := parentProj.Thread.ID
	rootID := parentProj.Thread.Lineage.RootThreadID
	if rootID == "" {
		rootID = parentID
	}
	title := strings.TrimSpace(cmd.Title)
	if title == "" {
		title = "Subagent Task"
	}
	createdBy := cmd.CreatedBy
	if createdBy == "" {
		createdBy = domain.ActorAgent
	}
	creationSource := cmd.CreationSource
	if creationSource == "" {
		creationSource = domain.CreationSourceSystem
	}

	childThread := domain.AppThread{
		ID:                 cmd.ChildThreadID,
		ProjectID:          parentProj.Thread.ProjectID,
		Title:              title,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             parentProj.Thread.Branch,
		WorktreePath:       parentProj.Thread.WorktreePath,
		Lineage: domain.ThreadLineage{
			ParentThreadID:       &parentID,
			RelationshipToParent: &rel,
			RootThreadID:         rootID,
		},
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	var childProj domain.ThreadProjection
	var events []domain.DomainEvent
	var effects []domain.PendingOutboxEffect

	evChildCreated, err := domain.NewDomainEvent(domain.EventThreadCreated, cmd.ChildThreadID, childThread, now)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	if err := ApplyEvent(&childProj, evChildCreated); err != nil {
		return SpawnSubagentResult{}, err
	}
	events = append(events, evChildCreated)

	// Start child thread's initial run for cmd.Task.
	childMsgID := domain.NewMessageID()
	childEvents, childEffects, childRunID, err := e.buildStartRunEvents(
		&childProj,
		cmd.CommandID,
		childMsgID,
		cmd.Task,
		nil,
		modelSel,
		createdBy,
		creationSource,
		&parentID,
		false,
		now,
	)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	events = append(events, childEvents...)
	effects = append(effects, childEffects...)

	// Register subagent node, entity, and timeline item on parent thread.
	subagentID := domain.NewNodeID()
	parentNodeID := cmd.ParentNodeID
	if parentNodeID == "" {
		parentNodeID = subagentID
	}
	var parentRunID *domain.RunID
	if cmd.ParentRunID != "" {
		r := cmd.ParentRunID
		parentRunID = &r
	}
	childTID := cmd.ChildThreadID

	subNode := domain.ExecutionNode{
		ID:           subagentID,
		ThreadID:     parentID,
		RunID:        parentRunID,
		ParentNodeID: &parentNodeID,
		RootNodeID:   parentNodeID,
		Kind:         domain.NodeKindSubagent,
		Status:       domain.NodeStatusRunning,
		StartedAt:    &now,
	}
	evSubNode, err := domain.NewDomainEvent(domain.EventNodeUpdated, parentID, subNode, now)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	evSubNode.RunID = parentRunID
	evSubNode.NodeID = &subagentID
	if err := ApplyEvent(&parentProj, evSubNode); err != nil {
		return SpawnSubagentResult{}, err
	}
	events = append(events, evSubNode)

	msCopy := modelSel
	sub := domain.Subagent{
		ID:                 subagentID,
		ThreadID:           parentID,
		RunID:              parentRunID,
		ParentNodeID:       parentNodeID,
		Origin:             domain.SubagentOriginAppOwned,
		CreatedBy:          createdBy,
		Driver:             adapter.Driver(),
		ProviderInstanceID: modelSel.InstanceID,
		ChildThreadID:      &childTID,
		Prompt:             cmd.Task,
		Title:              title,
		Model:              modelSel.Model,
		ModelSelection:     &msCopy,
		Status:             domain.SubagentStatusRunning,
		StartedAt:          &now,
		UpdatedAt:          now,
	}
	evSub, err := domain.NewDomainEvent(domain.EventSubagentUpdated, parentID, sub, now)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	evSub.RunID = parentRunID
	evSub.NodeID = &subagentID
	if err := ApplyEvent(&parentProj, evSub); err != nil {
		return SpawnSubagentResult{}, err
	}
	events = append(events, evSub)

	subItem := domain.TurnItem{
		ID:                 domain.NewTurnItemID(),
		Type:               domain.TurnItemSubagent,
		ThreadID:           parentID,
		RunID:              parentRunID,
		NodeID:             &subagentID,
		Status:             domain.TurnItemStatusRunning,
		Title:              title,
		Prompt:             cmd.Task,
		SubagentID:         &subagentID,
		SubagentOrigin:     domain.SubagentOriginAppOwned,
		Driver:             adapter.Driver(),
		ProviderInstanceID: modelSel.InstanceID,
		ChildThreadID:      &childTID,
		StartedAt:          &now,
		UpdatedAt:          now,
	}
	evSubItem, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, parentID, TurnItemUpdatedPayload{Item: subItem}, now)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	evSubItem.RunID = parentRunID
	evSubItem.NodeID = &subagentID
	if err := ApplyEvent(&parentProj, evSubItem); err != nil {
		return SpawnSubagentResult{}, err
	}
	events = append(events, evSubItem)

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(parentID),
		CommandType:   domain.CmdDelegatedTaskRequest,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{parentProj, childProj},
		Effects:     effects,
	})
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	return SpawnSubagentResult{
		Receipt:       *res.Receipt,
		SubagentID:    subagentID,
		ChildThreadID: childTID,
		ChildRunID:    childRunID,
	}, nil
}

// StopSubagent stops a single delegated subagent on threadID.
func (e *Engine) StopSubagent(ctx context.Context, cmd domain.SubagentStopCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	subID := cmd.SubagentID
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.NewEffectID(),
			CommandID: cmd.CommandID,
			ThreadID:  cmd.ThreadID,
			Request: domain.OutboxEffectRequest{
				Type:       domain.EffectDelegatedTasksStop,
				SubagentID: &subID,
				Reason:     "Subagent stopped by parent",
			},
		},
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdSubagentStop,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

// ============================================================================
// Internal Ingestion & Effect Feedback Commands
// ============================================================================

// IngestProviderEvent translates a normalized provider.ProviderEvent into domain events
// and follow-up outbox effects (including decoupled post-turn checkpoint capture & queue drain).
func (e *Engine) IngestProviderEvent(ctx context.Context, ev provider.ProviderEvent) error {
	if ev.ThreadID == "" {
		return nil
	}

	var subagentNotify *subagentCompletionNotice

	unlock := e.lockThread(ev.ThreadID)
	err := func() error {
		defer unlock()

		proj, ok, err := e.store.Projections().Get(ctx, ev.ThreadID)
		if err != nil || !ok {
			return err
		}

		now := ev.Timestamp
		if now.IsZero() {
			now = e.now()
		}

		var events []domain.DomainEvent
		var effects []domain.PendingOutboxEffect
		addEv := func(evType domain.EventType, payload any, runID *domain.RunID, nodeID *domain.NodeID) error {
			de, err := domain.NewDomainEvent(evType, ev.ThreadID, payload, now)
			if err != nil {
				return err
			}
			de.RunID = runID
			de.NodeID = nodeID
			de.Driver = ev.Driver
			de.ProviderInstanceID = proj.Thread.ProviderInstanceID
			if err := ApplyEvent(&proj, de); err != nil {
				return err
			}
			events = append(events, de)
			return nil
		}

		switch ev.Type {
		case provider.EventSessionUpdated:
			if ev.ProviderSession != nil {
				if err := addEv(domain.EventProviderSessionUpdated, *ev.ProviderSession, ev.RunID, nil); err != nil {
					return err
				}
			}

		case provider.EventThreadUpdated:
			if ev.ProviderThread != nil {
				if err := addEv(domain.EventProviderThreadUpdated, *ev.ProviderThread, ev.RunID, nil); err != nil {
					return err
				}
			}

		case provider.EventTurnStarted:
			if ev.ProviderTurn != nil {
				if err := addEv(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID); err != nil {
					return err
				}
			}
			if ev.RunID != nil {
				if run := findRun(&proj, *ev.RunID); run != nil && !domain.IsRunTerminal(run.Status) {
					updated := *run
					updated.Status = domain.RunStatusRunning
					if updated.StartedAt == nil {
						updated.StartedAt = &now
					}
					if ev.ProviderThreadID != nil {
						updated.ProviderThreadID = ev.ProviderThreadID
					}
					if err := addEv(domain.EventRunUpdated, updated, &updated.ID, updated.RootNodeID); err != nil {
						return err
					}
					if updated.ActiveAttemptID != nil {
						for _, att := range proj.Attempts {
							if att.ID == *updated.ActiveAttemptID {
								uAtt := att
								uAtt.Status = domain.RunAttemptStatusRunning
								if ev.ProviderTurnID != nil {
									uAtt.ProviderTurnID = ev.ProviderTurnID
								}
								if err := addEv(domain.EventRunAttemptUpdated, uAtt, &updated.ID, &uAtt.RootNodeID); err != nil {
									return err
								}
								break
							}
						}
					}
					if updated.RootNodeID != nil {
						for _, n := range proj.Nodes {
							if n.ID == *updated.RootNodeID {
								un := n
								un.Status = domain.NodeStatusRunning
								un.ProviderTurnID = ev.ProviderTurnID
								if err := addEv(domain.EventNodeUpdated, un, &updated.ID, &un.ID); err != nil {
									return err
								}
								break
							}
						}
					}
				}
			}
			if ev.ProviderThreadID != nil {
				if pt := findProviderThread(&proj, *ev.ProviderThreadID); pt != nil {
					upt := *pt
					upt.Status = domain.ProviderThreadActive
					upt.UpdatedAt = now
					if err := addEv(domain.EventProviderThreadUpdated, upt, ev.RunID, nil); err != nil {
						return err
					}
				}
			}

		case provider.EventTurnUpdated:
			if ev.ProviderTurn != nil {
				if err := addEv(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID); err != nil {
					return err
				}
			}

		case provider.EventTextDelta:
			msgID := domain.NewMessageID()
			if ev.MessageID != nil && *ev.MessageID != "" {
				msgID = *ev.MessageID
			}
			msg := domain.ConversationMessage{
				ID:             msgID,
				ThreadID:       ev.ThreadID,
				RunID:          ev.RunID,
				Role:           domain.MessageRoleAssistant,
				Text:           ev.Delta,
				Streaming:      true,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := addEv(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg, AppendDelta: true}, ev.RunID, nil); err != nil {
				return err
			}
			itemID := domain.AssistantMessageItemID(msgID)
			if ev.ItemID != nil && *ev.ItemID != "" {
				itemID = *ev.ItemID
			}
			mid := msgID
			item := domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemAssistantMessage,
				ThreadID:         ev.ThreadID,
				RunID:            ev.RunID,
				ProviderThreadID: ev.ProviderThreadID,
				ProviderTurnID:   ev.ProviderTurnID,
				Status:           domain.TurnItemStatusRunning,
				MessageID:        &mid,
				Text:             ev.Delta,
				Streaming:        true,
				CreatedBy:        domain.ActorAgent,
				CreationSource:   domain.CreationSourceProvider,
				UpdatedAt:        now,
			}
			if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item, AppendTextDelta: true}, ev.RunID, nil); err != nil {
				return err
			}

		case provider.EventReasoningDelta:
			itemID := domain.NewTurnItemID()
			if ev.ItemID != nil && *ev.ItemID != "" {
				itemID = *ev.ItemID
			}
			item := domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         ev.ThreadID,
				RunID:            ev.RunID,
				ProviderThreadID: ev.ProviderThreadID,
				ProviderTurnID:   ev.ProviderTurnID,
				Status:           domain.TurnItemStatusRunning,
				Text:             ev.Delta,
				Streaming:        true,
				UpdatedAt:        now,
			}
			if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item, AppendTextDelta: true}, ev.RunID, nil); err != nil {
				return err
			}

		case provider.EventCommandOutputDelta:
			if ev.ItemID != nil && *ev.ItemID != "" {
				item := domain.TurnItem{
					ID:               *ev.ItemID,
					Type:             domain.TurnItemCommandExecution,
					ThreadID:         ev.ThreadID,
					RunID:            ev.RunID,
					ProviderThreadID: ev.ProviderThreadID,
					ProviderTurnID:   ev.ProviderTurnID,
					Status:           domain.TurnItemStatusRunning,
					Output:           ev.Delta,
					UpdatedAt:        now,
				}
				if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item, AppendOutputDelta: true}, ev.RunID, nil); err != nil {
					return err
				}
			}

		case provider.EventMessageUpdated:
			if ev.Message != nil {
				msg := *ev.Message
				if msg.ThreadID == "" {
					msg.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}, ev.RunID, msg.NodeID); err != nil {
					return err
				}
				if msg.Role == domain.MessageRoleAssistant {
					mid := msg.ID
					status := domain.TurnItemStatusCompleted
					if msg.Streaming {
						status = domain.TurnItemStatusRunning
					}
					item := domain.TurnItem{
						ID:               domain.AssistantMessageItemID(msg.ID),
						Type:             domain.TurnItemAssistantMessage,
						ThreadID:         ev.ThreadID,
						RunID:            ev.RunID,
						ProviderThreadID: ev.ProviderThreadID,
						ProviderTurnID:   ev.ProviderTurnID,
						Status:           status,
						MessageID:        &mid,
						Text:             msg.Text,
						Streaming:        msg.Streaming,
						CreatedBy:        msg.CreatedBy,
						CreationSource:   msg.CreationSource,
						UpdatedAt:        now,
					}
					if !msg.Streaming {
						item.CompletedAt = &now
					}
					if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, ev.RunID, msg.NodeID); err != nil {
						return err
					}
				}
			}

		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil {
				item := *ev.TurnItem
				if item.ThreadID == "" {
					item.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, ev.RunID, item.NodeID); err != nil {
					return err
				}
			}

		case provider.EventRuntimeRequestUpdate:
			if ev.RuntimeRequest != nil {
				req := *ev.RuntimeRequest
				if req.ThreadID == "" {
					req.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventRuntimeRequestUpdated, req, req.RunID, &req.NodeID); err != nil {
					return err
				}
				itemType := domain.TurnItemApprovalRequest
				if req.Kind == domain.RequestKindUserInput {
					itemType = domain.TurnItemUserInputRequest
				}
				status := domain.TurnItemStatusWaiting
				if req.Status == domain.RuntimeRequestResolved {
					status = domain.TurnItemStatusCompleted
				} else if req.Status == domain.RuntimeRequestCancelled || req.Status == domain.RuntimeRequestExpired {
					status = domain.TurnItemStatusCancelled
				}
				rid := req.ID
				item := domain.TurnItem{
					ID:               domain.TurnItemID("reqitem_" + string(req.ID)),
					Type:             itemType,
					ThreadID:         ev.ThreadID,
					RunID:            req.RunID,
					NodeID:           &req.NodeID,
					ProviderThreadID: ev.ProviderThreadID,
					ProviderTurnID:   req.ProviderTurnID,
					Status:           status,
					RequestID:        &rid,
					RequestKind:      req.Kind,
					Prompt:           req.Prompt,
					Reason:           req.Reason,
					Options:          req.Options,
					Questions:        req.Questions,
					Answers:          req.Answers,
					UpdatedAt:        now,
				}
				if req.ResolvedAt != nil {
					item.CompletedAt = req.ResolvedAt
				}
				if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, req.RunID, &req.NodeID); err != nil {
					return err
				}
			}

		case provider.EventPlanUpdated:
			if ev.Plan != nil {
				plan := *ev.Plan
				if plan.ThreadID == "" {
					plan.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventPlanUpdated, plan, plan.RunID, &plan.NodeID); err != nil {
					return err
				}
				pid := plan.ID
				itemType := domain.TurnItemProposedPlan
				if plan.Kind == domain.PlanKindTodoList {
					itemType = domain.TurnItemTodoList
				}
				item := domain.TurnItem{
					ID:               domain.TurnItemID("planitem_" + string(plan.ID)),
					Type:             itemType,
					ThreadID:         ev.ThreadID,
					RunID:            plan.RunID,
					NodeID:           &plan.NodeID,
					ProviderThreadID: ev.ProviderThreadID,
					ProviderTurnID:   ev.ProviderTurnID,
					Status:           domain.TurnItemStatusCompleted,
					PlanID:           &pid,
					Markdown:         plan.Markdown,
					Steps:            plan.Steps,
					Explanation:      plan.Explanation,
					UpdatedAt:        now,
				}
				if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, plan.RunID, &plan.NodeID); err != nil {
					return err
				}
			}

		case provider.EventSubagentUpdated:
			if ev.Subagent != nil {
				sub := *ev.Subagent
				if sub.ThreadID == "" {
					sub.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventSubagentUpdated, sub, sub.RunID, &sub.ID); err != nil {
					return err
				}
			}

		case provider.EventNodeUpdated:
			if ev.Node != nil {
				node := *ev.Node
				if node.ThreadID == "" {
					node.ThreadID = ev.ThreadID
				}
				if err := addEv(domain.EventNodeUpdated, node, node.RunID, &node.ID); err != nil {
					return err
				}
			}

		case provider.EventSteerUpdated:
			if ev.MessageID != nil {
				for _, it := range proj.TurnItems {
					if it.MessageID != nil && *it.MessageID == *ev.MessageID {
						upd := it
						switch ev.SteerStatus {
						case "completed":
							upd.Status = domain.TurnItemStatusCompleted
							upd.CompletedAt = &now
						case "cancelled":
							upd.Status = domain.TurnItemStatusCancelled
							upd.CompletedAt = &now
						default:
							upd.Status = domain.TurnItemStatusPending
						}
						upd.UpdatedAt = now
						if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: upd}, upd.RunID, upd.NodeID); err != nil {
							return err
						}
						break
					}
				}
			}

		case provider.EventTokenUsageUpdated:
			if ev.TokenUsage != nil {
				u := *ev.TokenUsage
				if ev.ProviderTurnID != nil {
					for _, pt := range proj.ProviderTurns {
						if pt.ID == *ev.ProviderTurnID {
							upt := pt
							upt.TokenUsage = &u
							if err := addEv(domain.EventProviderTurnUpdated, upt, ev.RunID, &upt.NodeID); err != nil {
								return err
							}
							break
						}
					}
				}
				if ev.ProviderThreadID != nil {
					if pth := findProviderThread(&proj, *ev.ProviderThreadID); pth != nil {
						upth := *pth
						upth.ContextUsage = &u
						upth.UpdatedAt = now
						if err := addEv(domain.EventProviderThreadUpdated, upth, ev.RunID, nil); err != nil {
							return err
						}
					}
				}
			}

		case provider.EventTurnTerminal:
			if ev.ProviderTurn != nil {
				if err := addEv(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID); err != nil {
					return err
				}
			}
			if ev.ProviderThreadID != nil {
				if pth := findProviderThread(&proj, *ev.ProviderThreadID); pth != nil {
					upth := *pth
					if ev.ThreadDisposition == provider.ThreadDispositionBroken {
						upth.Status = domain.ProviderThreadError
					} else {
						upth.Status = domain.ProviderThreadIdle
					}
					upth.UpdatedAt = now
					if err := addEv(domain.EventProviderThreadUpdated, upth, ev.RunID, nil); err != nil {
						return err
					}
				}
			}

			var targetRun *domain.Run
			if ev.RunID != nil {
				targetRun = findRun(&proj, *ev.RunID)
			}
			if targetRun == nil {
				targetRun = e.policy.ActiveRun(&proj)
			}

			if targetRun != nil && !domain.IsRunTerminal(targetRun.Status) {
				termStatus := ev.TerminalStatus
				if termStatus == "" {
					termStatus = domain.RunStatusCompleted
				}

				// Update attempt & root node to terminal status immediately when provider turn ends.
				if targetRun.ActiveAttemptID != nil {
					for _, att := range proj.Attempts {
						if att.ID == *targetRun.ActiveAttemptID {
							uAtt := att
							uAtt.Status = mapRunToAttemptStatus(termStatus)
							uAtt.CompletedAt = &now
							if err := addEv(domain.EventRunAttemptUpdated, uAtt, &targetRun.ID, &uAtt.RootNodeID); err != nil {
								return err
							}
							break
						}
					}
				}
				if targetRun.RootNodeID != nil {
					for _, n := range proj.Nodes {
						if n.ID == *targetRun.RootNodeID {
							un := n
							un.Status = mapRunToNodeStatus(termStatus)
							un.CompletedAt = &now
							if err := addEv(domain.EventNodeUpdated, un, &targetRun.ID, &un.ID); err != nil {
								return err
							}
							break
						}
					}
				}

				// Emit error turn item on failure so ThreadShell.LastError is populated.
				if ev.Failure != nil {
					errItem := domain.TurnItem{
						ID:          domain.NewTurnItemID(),
						Type:        domain.TurnItemError,
						ThreadID:    ev.ThreadID,
						RunID:       &targetRun.ID,
						Status:      domain.TurnItemStatusFailed,
						Failure:     ev.Failure,
						CompletedAt: &now,
						UpdatedAt:   now,
					}
					if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: errItem}, &targetRun.ID, targetRun.RootNodeID); err != nil {
						return err
					}
				}

				// If interrupted, emit run_interrupt_result item.
				if termStatus == domain.RunStatusInterrupted {
					intItem := domain.TurnItem{
						ID:          domain.NewTurnItemID(),
						Type:        domain.TurnItemRunInterruptResult,
						ThreadID:    ev.ThreadID,
						RunID:       &targetRun.ID,
						Status:      domain.TurnItemStatusInterrupted,
						Reason:      ev.Reason,
						CompletedAt: &now,
						UpdatedAt:   now,
					}
					if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: intItem}, &targetRun.ID, targetRun.RootNodeID); err != nil {
						return err
					}
				}

				// V2 Invariant #7: Decoupled Turn Completion & Post-Turn Checkpoint Capture.
				// When a turn completes and checkpoints are enabled, transition Run to RunStatusWaiting
				// and enqueue checkpoint.capture on the thread's FIFO outbox lane.
				// Queued follow-up turns drain once checkpoint.capture finishes!
				if termStatus == domain.RunStatusCompleted && !e.disableCheckpoints && e.checkpoints != nil {
					updRun := *targetRun
					updRun.Status = domain.RunStatusWaiting
					if err := addEv(domain.EventRunUpdated, updRun, &updRun.ID, updRun.RootNodeID); err != nil {
						return err
					}
					rid := updRun.ID
					effects = append(effects, domain.PendingOutboxEffect{
						ID:        domain.NewEffectID(),
						CommandID: domain.CommandID(fmt.Sprintf("cmd_cp_after_%s", rid)),
						ThreadID:  ev.ThreadID,
						Request: domain.OutboxEffectRequest{
							Type:  domain.EffectCheckpointCapture,
							RunID: &rid,
						},
					})
				} else {
					updRun := *targetRun
					updRun.Status = termStatus
					updRun.CompletedAt = &now
					if err := addEv(domain.EventRunUpdated, updRun, &updRun.ID, updRun.RootNodeID); err != nil {
						return err
					}

					// Prepare subagent completion delivery if this thread is a child subagent.
					subagentNotify = e.buildSubagentNotice(&proj, termStatus)

					// Drain next unheld queued run if any.
					if termStatus == domain.RunStatusCompleted || termStatus == domain.RunStatusInterrupted {
						qEvs, qEffs, qerr := e.buildPromoteQueuedRunEvents(&proj, domain.NewCommandID(), now)
						if qerr != nil {
							return qerr
						}
						events = append(events, qEvs...)
						effects = append(effects, qEffs...)
					}
				}
			}

		case provider.EventSessionExited:
			det := domain.ProviderSessionDetached{
				ProviderSessionID: ev.ProviderSessionID,
				DetachedAt:        now,
				Reason:            ev.Reason,
			}
			if err := addEv(domain.EventProviderSessionDetached, det, ev.RunID, nil); err != nil {
				return err
			}
			// Settle any still-active run and pending live requests on this thread.
			if active := e.policy.ActiveRun(&proj); active != nil && active.Status != domain.RunStatusWaiting {
				updRun := *active
				updRun.Status = domain.RunStatusFailed
				updRun.CompletedAt = &now
				updRun.RecoveryNote = ev.Reason
				if err := addEv(domain.EventRunUpdated, updRun, &updRun.ID, updRun.RootNodeID); err != nil {
					return err
				}
				retryable := false
				errItem := domain.TurnItem{
					ID:       domain.NewTurnItemID(),
					Type:     domain.TurnItemError,
					ThreadID: ev.ThreadID,
					RunID:    &updRun.ID,
					Status:   domain.TurnItemStatusFailed,
					Failure: &domain.ProviderFailure{
						Class:     domain.FailureClassTransportError,
						Message:   ev.Reason,
						Retryable: &retryable,
					},
					CompletedAt: &now,
					UpdatedAt:   now,
				}
				if err := addEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: errItem}, &updRun.ID, updRun.RootNodeID); err != nil {
					return err
				}
				subagentNotify = e.buildSubagentNotice(&proj, domain.RunStatusFailed)
			}
			for _, req := range proj.RuntimeRequests {
				if req.Status == domain.RuntimeRequestPending {
					updReq := req
					updReq.Status = domain.RuntimeRequestCancelled
					updReq.ResolvedAt = &now
					updReq.Reason = ev.Reason
					if err := addEv(domain.EventRuntimeRequestUpdated, updReq, updReq.RunID, &updReq.NodeID); err != nil {
						return err
					}
				}
			}
		}

		if len(events) == 0 && len(effects) == 0 {
			return nil
		}
		_, err = e.sink.Commit(ctx, CommitInput{
			Events:      events,
			Projections: []domain.ThreadProjection{proj},
			Effects:     effects,
		})
		return err
	}()
	if err != nil {
		return err
	}

	if subagentNotify != nil {
		e.deliverSubagentCompletion(ctx, *subagentNotify)
	}
	return nil
}

// RecordEffectOutcome handles terminal effect execution failures reported by EffectWorker.
func (e *Engine) RecordEffectOutcome(ctx context.Context, outcome EffectOutcome) error {
	if outcome.Succeeded {
		return nil
	}
	if outcome.Type == domain.EffectProviderTurnStart && outcome.RunID != nil {
		failure := domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: outcome.Error,
		}
		if outcome.Failure != nil {
			failure = *outcome.Failure
		}
		_, err := e.handleProviderTurnFailedCmd(ctx, domain.ProviderTurnFailedCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_eff_fail_%s", outcome.EffectID)),
				ThreadID:  outcome.ThreadID,
				Type:      domain.CmdProviderTurnFailed,
			},
			RunID:     *outcome.RunID,
			AttemptID: outcome.AttemptID,
			Failure:   failure,
		})
		return err
	}
	if outcome.Type == domain.EffectProviderTurnSteer && outcome.SteerDeclined && outcome.MessageID != nil {
		return e.requeueDeclinedSteer(ctx, outcome)
	}
	return nil
}

func findUserTurnItemIDForMessage(proj *domain.ThreadProjection, msgID domain.MessageID) domain.TurnItemID {
	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemUserMessage && it.MessageID != nil && *it.MessageID == msgID {
			return it.ID
		}
	}
	return ""
}

func (e *Engine) requeueDeclinedSteer(ctx context.Context, outcome EffectOutcome) error {
	unlock := e.lockThread(outcome.ThreadID)
	defer unlock()

	cmdID := domain.CommandID(fmt.Sprintf("cmd_steer_requeue_%s", outcome.EffectID))
	if _, dup, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil || dup {
		return err
	}

	proj, ok, err := e.store.Projections().Get(ctx, outcome.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	msg := findMessage(&proj, *outcome.MessageID)
	if msg == nil {
		return nil
	}

	modelSel := proj.Thread.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel.InstanceID = proj.Thread.ProviderInstanceID
	}
	now := e.now()

	var (
		events  []domain.DomainEvent
		effects []domain.PendingOutboxEffect
	)
	if e.policy.ActiveRun(&proj) == nil && !e.policy.HasPendingCheckpoint(&proj) {
		evs, effs, _, err := e.buildStartRunEvents(
			&proj,
			cmdID,
			msg.ID,
			msg.Text,
			msg.Attachments,
			modelSel,
			msg.CreatedBy,
			msg.CreationSource,
			msg.SenderThreadID,
			false,
			now,
		)
		if err != nil {
			return err
		}
		events = evs
		effects = effs
	} else {
		evs, _, err := e.buildQueuedRunEvents(
			&proj,
			msg.ID,
			msg.Text,
			msg.Attachments,
			modelSel,
			msg.CreatedBy,
			msg.CreationSource,
			msg.SenderThreadID,
			false,
			false,
			now,
		)
		if err != nil {
			return err
		}
		events = evs
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(outcome.ThreadID),
		CommandType:   domain.CmdMessageDispatch,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	_, err = e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     effects,
	})
	return err
}

func (e *Engine) recordProviderSessionAttached(ctx context.Context, threadID domain.ThreadID, ps domain.ProviderSession) error {
	unlock := e.lockThread(threadID)
	defer unlock()
	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok {
		return err
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventProviderSessionAttached, threadID, ps, now)
	if err != nil {
		return err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return err
	}
	_, err = e.sink.Commit(ctx, CommitInput{
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	return err
}

func (e *Engine) bindRunProviderThread(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	attemptID domain.RunAttemptID,
	pt domain.ProviderThread,
	consumedXfrID *domain.ContextTransferID,
	consumedHndID *domain.ContextHandoffID,
) error {
	unlock := e.lockThread(threadID)
	defer unlock()

	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok {
		return err
	}
	now := e.now()
	var events []domain.DomainEvent
	add := func(t domain.EventType, payload any) error {
		ev, err := domain.NewDomainEvent(t, threadID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = &runID
		if err := ApplyEvent(&proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	if pt.AppThreadID == nil {
		tid := threadID
		pt.AppThreadID = &tid
	}
	if err := add(domain.EventProviderThreadUpdated, pt); err != nil {
		return err
	}
	if run := findRun(&proj, runID); run != nil {
		uRun := *run
		ptid := pt.ID
		uRun.ProviderThreadID = &ptid
		if err := add(domain.EventRunUpdated, uRun); err != nil {
			return err
		}
	}
	for _, att := range proj.Attempts {
		if att.ID == attemptID {
			uAtt := att
			uAtt.ProviderThreadID = pt.ID
			if pt.NativeThreadRef != nil {
				uAtt.NativeThreadID = pt.NativeThreadRef.NativeID
			}
			if err := add(domain.EventRunAttemptUpdated, uAtt); err != nil {
				return err
			}
			break
		}
	}
	if consumedXfrID != nil {
		for _, xfr := range proj.ContextTransfers {
			if xfr.ID == *consumedXfrID {
				uXfr := xfr
				uXfr.Status = domain.ContextTransferConsumed
				uXfr.TargetRunID = &runID
				uXfr.ConsumedAt = &now
				uXfr.UpdatedAt = now
				if err := add(domain.EventContextTransferUpdated, uXfr); err != nil {
					return err
				}
				break
			}
		}
	}
	if consumedHndID != nil {
		for _, h := range proj.ContextHandoffs {
			if h.ID == *consumedHndID {
				uH := h
				uH.TargetRunID = runID
				uH.ToProviderThreadID = pt.ID
				uH.UpdatedAt = now
				nativeID := ""
				if pt.NativeThreadRef != nil {
					nativeID = pt.NativeThreadRef.NativeID
				}
				uH.Delivery = &domain.ContextHandoffDelivery{
					NativeThreadID: nativeID,
					Status:         "injected",
				}
				if err := add(domain.EventContextHandoffUpdated, uH); err != nil {
					return err
				}
				break
			}
		}
	}

	_, err = e.sink.Commit(ctx, CommitInput{
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
	})
	return err
}

func (e *Engine) handleCheckpointCaptureComplete(ctx context.Context, cmd domain.CheckpointCaptureCompleteCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}

	var subagentNotify *subagentCompletionNotice
	var receipt domain.CommandReceipt

	unlock := e.lockThread(cmd.ThreadID)
	err := func() error {
		defer unlock()

		if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
			return err
		} else if found {
			receipt = existing
			return nil
		}

		proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrThreadNotFound
		}

		now := e.now()
		var events []domain.DomainEvent
		var effects []domain.PendingOutboxEffect

		if cmd.Scope != nil {
			exists := false
			for _, sc := range proj.CheckpointScopes {
				if sc.ID == cmd.Scope.ID {
					exists = true
					break
				}
			}
			if !exists {
				evSc, err := domain.NewDomainEvent(domain.EventCheckpointScopeCreated, cmd.ThreadID, *cmd.Scope, now)
				if err != nil {
					return err
				}
				if err := ApplyEvent(&proj, evSc); err != nil {
					return err
				}
				events = append(events, evSc)
			}
		}

		evCP, err := domain.NewDomainEvent(domain.EventCheckpointCaptured, cmd.ThreadID, cmd.Checkpoint, now)
		if err != nil {
			return err
		}
		evCP.RunID = cmd.Checkpoint.RunID
		if err := ApplyEvent(&proj, evCP); err != nil {
			return err
		}
		events = append(events, evCP)

		if cmd.Checkpoint.Status == domain.CheckpointStatusReady && cmd.Checkpoint.OrdinalWithinScope > 0 {
			cpID := cmd.Checkpoint.ID
			scID := cmd.Checkpoint.ScopeID
			cpItem := domain.TurnItem{
				ID:           domain.TurnItemID("cpitem_" + string(cpID)),
				Type:         domain.TurnItemCheckpoint,
				ThreadID:     cmd.ThreadID,
				RunID:        cmd.Checkpoint.RunID,
				Status:       domain.TurnItemStatusCompleted,
				CheckpointID: &cpID,
				ScopeID:      &scID,
				Files:        cmd.Checkpoint.Files,
				FilesTotal:   cmd.Checkpoint.FilesTotal,
				CompletedAt:  &now,
				UpdatedAt:    now,
			}
			evIt, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: cpItem}, now)
			if err != nil {
				return err
			}
			evIt.RunID = cmd.Checkpoint.RunID
			if err := ApplyEvent(&proj, evIt); err != nil {
				return err
			}
			events = append(events, evIt)
		}

		// Transition the waiting run to completed once its post-turn checkpoint finishes.
		if cmd.Checkpoint.RunID != nil {
			if run := findRun(&proj, *cmd.Checkpoint.RunID); run != nil && run.Status == domain.RunStatusWaiting {
				updRun := *run
				updRun.Status = domain.RunStatusCompleted
				updRun.CompletedAt = &now
				cpID := cmd.Checkpoint.ID
				updRun.CheckpointID = &cpID
				evRun, err := domain.NewDomainEvent(domain.EventRunUpdated, cmd.ThreadID, updRun, now)
				if err != nil {
					return err
				}
				evRun.RunID = &updRun.ID
				if err := ApplyEvent(&proj, evRun); err != nil {
					return err
				}
				events = append(events, evRun)

				// Notify parent if this thread is a child subagent.
				subagentNotify = e.buildSubagentNotice(&proj, domain.RunStatusCompleted)

				// Now that BOTH the turn AND post-turn checkpoint have settled, drain next queued run!
				qEvs, qEffs, qerr := e.buildPromoteQueuedRunEvents(&proj, domain.NewCommandID(), now)
				if qerr != nil {
					return qerr
				}
				events = append(events, qEvs...)
				effects = append(effects, qEffs...)
			}
		}

		r := domain.CommandReceipt{
			CommandID:     cmd.CommandID,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(cmd.ThreadID),
			CommandType:   domain.CmdCheckpointCaptureComplete,
			AcceptedAt:    now,
			Status:        domain.ReceiptAccepted,
		}
		res, err := e.sink.Commit(ctx, CommitInput{
			CommandID:   &cmd.CommandID,
			Receipt:     &r,
			Events:      events,
			Projections: []domain.ThreadProjection{proj},
			Effects:     effects,
		})
		if err != nil {
			return err
		}
		receipt = *res.Receipt
		return nil
	}()
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	if subagentNotify != nil {
		e.deliverSubagentCompletion(ctx, *subagentNotify)
	}
	return receipt, nil
}

func (e *Engine) handleCheckpointRollbackComplete(ctx context.Context, cmd domain.CheckpointRollbackCompleteCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	targetCP := findCheckpoint(&proj, cmd.CheckpointID)
	targetOrd := 0
	if targetCP != nil {
		targetOrd = targetCP.OrdinalWithinScope
		if targetCP.AppRunOrdinal != nil {
			targetOrd = *targetCP.AppRunOrdinal
		}
	}

	var rolledBackRuns []domain.RunID
	for _, r := range proj.Runs {
		if r.Ordinal > targetOrd && r.Status != domain.RunStatusRolledBack {
			rolledBackRuns = append(rolledBackRuns, r.ID)
		}
	}
	var staleCPs []domain.CheckpointID
	for _, cp := range proj.Checkpoints {
		if targetCP != nil && cp.OrdinalWithinScope > targetCP.OrdinalWithinScope && cp.Status != domain.CheckpointStatusStale {
			staleCPs = append(staleCPs, cp.ID)
		}
	}

	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventCheckpointRollbackCompleted, cmd.ThreadID, CheckpointRollbackCompletedPayload{
		RequestID:          cmd.RequestID,
		ScopeID:            cmd.ScopeID,
		CheckpointID:       cmd.CheckpointID,
		RestoredRef:        cmd.RestoredRef,
		RolledBackRunIDs:   rolledBackRuns,
		StaleCheckpointIDs: staleCPs,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	events := []domain.DomainEvent{ev}

	// Drain any queued run that waited behind the rollback.
	qEvs, qEffs, err := e.buildPromoteQueuedRunEvents(&proj, domain.NewCommandID(), now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	events = append(events, qEvs...)

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdCheckpointRollbackComplete,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     qEffs,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) handleCheckpointRollbackFail(ctx context.Context, cmd domain.CheckpointRollbackFailCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventCheckpointRollbackFailed, cmd.ThreadID, CheckpointRollbackFailedPayload{
		RequestID: cmd.RequestID,
		Message:   cmd.Message,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdCheckpointRollbackFail,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) handleDelegatedTaskComplete(ctx context.Context, cmd domain.DelegatedTaskCompleteCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	parentID := cmd.ParentThreadID
	if parentID == "" {
		parentID = cmd.ThreadID
	}
	unlock := e.lockThread(parentID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, parentID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	var events []domain.DomainEvent

	for _, sub := range proj.Subagents {
		if sub.ID == cmd.SubagentID {
			upd := sub
			upd.Status = cmd.Status
			upd.Result = cmd.Result
			upd.CompletedAt = &now
			upd.UpdatedAt = now
			ev, err := domain.NewDomainEvent(domain.EventSubagentUpdated, parentID, upd, now)
			if err != nil {
				return domain.CommandReceipt{}, err
			}
			ev.RunID = upd.RunID
			nid := upd.ID
			ev.NodeID = &nid
			if err := ApplyEvent(&proj, ev); err != nil {
				return domain.CommandReceipt{}, err
			}
			events = append(events, ev)
			break
		}
	}

	for _, n := range proj.Nodes {
		if n.ID == cmd.SubagentID {
			upd := n
			upd.Status = mapSubagentToNodeStatus(cmd.Status)
			upd.CompletedAt = &now
			ev, err := domain.NewDomainEvent(domain.EventNodeUpdated, parentID, upd, now)
			if err != nil {
				return domain.CommandReceipt{}, err
			}
			if err := ApplyEvent(&proj, ev); err != nil {
				return domain.CommandReceipt{}, err
			}
			events = append(events, ev)
			break
		}
	}

	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemSubagent && it.SubagentID != nil && *it.SubagentID == cmd.SubagentID {
			upd := it
			upd.Status = mapSubagentToTurnItemStatus(cmd.Status)
			upd.Result = cmd.Result
			upd.CompletedAt = &now
			upd.UpdatedAt = now
			ev, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, parentID, TurnItemUpdatedPayload{Item: upd}, now)
			if err != nil {
				return domain.CommandReceipt{}, err
			}
			if err := ApplyEvent(&proj, ev); err != nil {
				return domain.CommandReceipt{}, err
			}
			events = append(events, ev)
			break
		}
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(parentID),
		CommandType:   domain.CmdDelegatedTaskComplete,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) handleProviderSessionDetachCmd(ctx context.Context, cmd domain.ProviderSessionDetachCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventProviderSessionDetached, cmd.ThreadID, domain.ProviderSessionDetached{
		ProviderSessionID: cmd.ProviderSessionID,
		DetachedAt:        now,
		Reason:            cmd.Reason,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdProviderSessionDetach,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) handleProviderTurnFailedCmd(ctx context.Context, cmd domain.ProviderTurnFailedCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}

	var subagentNotify *subagentCompletionNotice
	var receipt domain.CommandReceipt

	unlock := e.lockThread(cmd.ThreadID)
	err := func() error {
		defer unlock()

		if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
			return err
		} else if found {
			receipt = existing
			return nil
		}

		proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrThreadNotFound
		}

		now := e.now()
		var events []domain.DomainEvent
		if run := findRun(&proj, cmd.RunID); run != nil && !domain.IsRunTerminal(run.Status) {
			upd := *run
			upd.Status = domain.RunStatusFailed
			upd.CompletedAt = &now
			evRun, err := domain.NewDomainEvent(domain.EventRunUpdated, cmd.ThreadID, upd, now)
			if err != nil {
				return err
			}
			evRun.RunID = &upd.ID
			if err := ApplyEvent(&proj, evRun); err != nil {
				return err
			}
			events = append(events, evRun)

			failCopy := cmd.Failure
			errItem := domain.TurnItem{
				ID:          domain.NewTurnItemID(),
				Type:        domain.TurnItemError,
				ThreadID:    cmd.ThreadID,
				RunID:       &upd.ID,
				Status:      domain.TurnItemStatusFailed,
				Failure:     &failCopy,
				CompletedAt: &now,
				UpdatedAt:   now,
			}
			evErr, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, cmd.ThreadID, TurnItemUpdatedPayload{Item: errItem}, now)
			if err != nil {
				return err
			}
			evErr.RunID = &upd.ID
			if err := ApplyEvent(&proj, evErr); err != nil {
				return err
			}
			events = append(events, evErr)

			subagentNotify = e.buildSubagentNotice(&proj, domain.RunStatusFailed)
		}

		r := domain.CommandReceipt{
			CommandID:     cmd.CommandID,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(cmd.ThreadID),
			CommandType:   domain.CmdProviderTurnFailed,
			AcceptedAt:    now,
			Status:        domain.ReceiptAccepted,
		}
		res, err := e.sink.Commit(ctx, CommitInput{
			CommandID:   &cmd.CommandID,
			Receipt:     &r,
			Events:      events,
			Projections: []domain.ThreadProjection{proj},
		})
		if err != nil {
			return err
		}
		receipt = *res.Receipt
		return nil
	}()
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	if subagentNotify != nil {
		e.deliverSubagentCompletion(ctx, *subagentNotify)
	}
	return receipt, nil
}

func (e *Engine) handleRunOutputSubmit(ctx context.Context, cmd domain.RunOutputSubmitCommand) (domain.CommandReceipt, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	now := e.now()
	ev, err := domain.NewDomainEvent(domain.EventRunOutputSubmitted, cmd.ThreadID, RunOutputSubmittedPayload{
		RunID: cmd.RunID,
		Output: domain.RunOutput{
			Value:       cmd.Value,
			SubmittedAt: now,
		},
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if err := ApplyEvent(&proj, ev); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdRunOutputSubmit,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      []domain.DomainEvent{ev},
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

type subagentCompletionNotice struct {
	parentThreadID domain.ThreadID
	childThreadID  domain.ThreadID
	status         domain.SubagentStatus
	result         string
}

func (e *Engine) buildSubagentNotice(childProj *domain.ThreadProjection, runStatus domain.RunStatus) *subagentCompletionNotice {
	if childProj.Thread.Lineage.ParentThreadID == nil ||
		childProj.Thread.Lineage.RelationshipToParent == nil ||
		*childProj.Thread.Lineage.RelationshipToParent != domain.ThreadRelationshipSubagent {
		return nil
	}
	var resultText string
	for i := len(childProj.Messages) - 1; i >= 0; i-- {
		if childProj.Messages[i].Role == domain.MessageRoleAssistant && strings.TrimSpace(childProj.Messages[i].Text) != "" {
			resultText = childProj.Messages[i].Text
			break
		}
	}
	if resultText == "" {
		for i := len(childProj.TurnItems) - 1; i >= 0; i-- {
			if childProj.TurnItems[i].Type == domain.TurnItemError && childProj.TurnItems[i].Failure != nil {
				resultText = childProj.TurnItems[i].Failure.Message
				break
			}
		}
	}
	return &subagentCompletionNotice{
		parentThreadID: *childProj.Thread.Lineage.ParentThreadID,
		childThreadID:  childProj.Thread.ID,
		status:         mapRunToSubagentStatus(runStatus),
		result:         resultText,
	}
}

func (e *Engine) deliverSubagentCompletion(ctx context.Context, notice subagentCompletionNotice) {
	parentProj, ok, err := e.GetThreadProjection(ctx, notice.parentThreadID)
	if err != nil || !ok {
		return
	}
	var subID domain.NodeID
	for _, sub := range parentProj.Subagents {
		if sub.ChildThreadID != nil && *sub.ChildThreadID == notice.childThreadID {
			subID = sub.ID
			break
		}
	}
	if subID == "" {
		return
	}
	_, _ = e.handleDelegatedTaskComplete(ctx, domain.DelegatedTaskCompleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID(fmt.Sprintf("cmd_sub_done_%s_%s", notice.childThreadID, notice.status)),
			ThreadID:  notice.parentThreadID,
			Type:      domain.CmdDelegatedTaskComplete,
		},
		ParentThreadID: notice.parentThreadID,
		SubagentID:     subID,
		Status:         notice.status,
		Result:         notice.result,
	})
}

func nextRunOrdinal(proj *domain.ThreadProjection) int {
	maxOrd := 0
	for _, r := range proj.Runs {
		if r.Ordinal > maxOrd {
			maxOrd = r.Ordinal
		}
	}
	return maxOrd + 1
}

func nextQueuePosition(proj *domain.ThreadProjection) int {
	maxPos := 0
	for _, r := range proj.Runs {
		if r.Status == domain.RunStatusQueued && r.QueuePosition != nil && *r.QueuePosition > maxPos {
			maxPos = *r.QueuePosition
		}
	}
	return maxPos + 1
}

func mapRunToAttemptStatus(s domain.RunStatus) domain.RunAttemptStatus {
	switch s {
	case domain.RunStatusCompleted:
		return domain.RunAttemptStatusCompleted
	case domain.RunStatusInterrupted:
		return domain.RunAttemptStatusInterrupted
	case domain.RunStatusFailed:
		return domain.RunAttemptStatusFailed
	case domain.RunStatusCancelled:
		return domain.RunAttemptStatusCancelled
	default:
		return domain.RunAttemptStatusCompleted
	}
}

func mapRunToNodeStatus(s domain.RunStatus) domain.ExecutionNodeStatus {
	switch s {
	case domain.RunStatusCompleted:
		return domain.NodeStatusCompleted
	case domain.RunStatusInterrupted:
		return domain.NodeStatusInterrupted
	case domain.RunStatusFailed:
		return domain.NodeStatusFailed
	case domain.RunStatusCancelled:
		return domain.NodeStatusCancelled
	default:
		return domain.NodeStatusCompleted
	}
}

func mapRunToSubagentStatus(s domain.RunStatus) domain.SubagentStatus {
	switch s {
	case domain.RunStatusCompleted:
		return domain.SubagentStatusCompleted
	case domain.RunStatusInterrupted:
		return domain.SubagentStatusInterrupted
	case domain.RunStatusFailed:
		return domain.SubagentStatusFailed
	case domain.RunStatusCancelled:
		return domain.SubagentStatusCancelled
	default:
		return domain.SubagentStatusCompleted
	}
}

func mapSubagentToNodeStatus(s domain.SubagentStatus) domain.ExecutionNodeStatus {
	switch s {
	case domain.SubagentStatusCompleted:
		return domain.NodeStatusCompleted
	case domain.SubagentStatusFailed:
		return domain.NodeStatusFailed
	case domain.SubagentStatusInterrupted:
		return domain.NodeStatusInterrupted
	case domain.SubagentStatusCancelled:
		return domain.NodeStatusCancelled
	default:
		return domain.NodeStatusRunning
	}
}

func mapSubagentToTurnItemStatus(s domain.SubagentStatus) domain.TurnItemStatus {
	switch s {
	case domain.SubagentStatusCompleted:
		return domain.TurnItemStatusCompleted
	case domain.SubagentStatusFailed:
		return domain.TurnItemStatusFailed
	case domain.SubagentStatusInterrupted:
		return domain.TurnItemStatusInterrupted
	case domain.SubagentStatusCancelled:
		return domain.TurnItemStatusCancelled
	default:
		return domain.TurnItemStatusRunning
	}
}

// Compile-time guard against unused errors import.
var _ = errors.Is
