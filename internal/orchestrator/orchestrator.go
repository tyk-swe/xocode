package orchestrator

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

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

type EngineConfig struct {
	Store                *store.Store
	Registry             *provider.Registry
	Checkpoints          *checkpoint.Store
	WorkerCount          int
	WorkerPollInterval   time.Duration
	DisableCheckpoints   bool
	MaxHandoffChars      int
	Clock                func() time.Time
	StallTimeout         time.Duration
	ProviderSetupTimeout time.Duration
	InterruptTimeout     time.Duration
	Attachments          AttachmentRemover
	Tools                ToolGateway
}

type AddProjectInput struct {
	ID                    domain.ProjectID
	Title                 string
	WorkspaceRoot         string
	DefaultModelSelection *domain.ModelSelection
	DefaultUseWorktree    bool
}

type CreateThreadInput struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	ProjectID       domain.ProjectID
	Title           string
	GenerateTitle   bool
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Branch          string
	WorktreePath    string
	CreateWorktree  bool
	BaseBranch      string
	RunSetupScripts bool
	Lineage         *domain.ThreadLineage
	ForkedFrom      *domain.ThreadForkOrigin
	WorkflowOrigin  *domain.ThreadWorkflowOrigin
	CreatedBy       domain.Actor
	CreationSource  domain.CreationSource
	InitialMessage  *domain.InitialMessageInput
}

type runtimePolicyUpdate struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	RuntimeMode     *domain.RuntimeMode
	InteractionMode *domain.InteractionMode
	ModelSelection  *domain.ModelSelection
}

type SendMessageResult struct {
	Receipt      domain.CommandReceipt
	DispatchMode domain.DispatchMode
	RunID        *domain.RunID
	MessageID    domain.MessageID
	Duplicate    bool
}

type ForkThreadResult struct {
	Receipt        domain.CommandReceipt
	TargetThreadID domain.ThreadID
	Projection     domain.ThreadProjection
	Strategy       handoff.ResolutionStrategy
	Transfer       domain.ContextTransfer
	Handoff        *domain.ContextHandoff
	Duplicate      bool
}

type SwitchProviderResult struct {
	Receipt   domain.CommandReceipt
	Strategy  handoff.ResolutionStrategy
	Transfer  domain.ContextTransfer
	Handoff   *domain.ContextHandoff
	Duplicate bool
}

type RollbackOption func(*rollbackOptions)

type rollbackOptions struct {
	force           bool
	requireWorktree bool
}

func WithForceRollback(force bool) RollbackOption {
	return func(o *rollbackOptions) { o.force = force }
}

func WithRequireWorktree(req bool) RollbackOption {
	return func(o *rollbackOptions) { o.requireWorktree = req }
}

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
	stallTimeout       time.Duration
	setupTimeout       time.Duration
	interruptTimeout   time.Duration
	attachments        AttachmentRemover
	tools              ToolGateway

	health context.Context
	fail   context.CancelCauseFunc

	locksMu     sync.Mutex
	threadLocks map[domain.ThreadID]*sync.Mutex

	handoffMu     sync.Mutex
	handoffActive map[domain.ThreadID]bool

	secretMu      sync.Mutex
	secretWaiters map[domain.RuntimeRequestID]chan SecretResponse

	lifecycleMu sync.RWMutex
	ctx         context.Context
	cancel      context.CancelFunc
	recoveredAt time.Time
	started     bool
	closed      bool
}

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
	health, fail := context.WithCancelCause(context.Background())
	e := &Engine{
		health:             health,
		fail:               fail,
		store:              cfg.Store,
		registry:           cfg.Registry,
		checkpoints:        cpStore,
		disableCheckpoints: cfg.DisableCheckpoints,
		maxHandoffChars:    maxHandoff,
		sink:               NewEventSink(cfg.Store),
		clock:              clock,
		stallTimeout:       cmp.Or(cfg.StallTimeout, defaultStallTimeout),
		setupTimeout:       cmp.Or(cfg.ProviderSetupTimeout, defaultProviderSetupTimeout),
		interruptTimeout:   cmp.Or(cfg.InterruptTimeout, defaultInterruptTimeout),
		attachments:        cfg.Attachments,
		tools:              cfg.Tools,
		threadLocks:        make(map[domain.ThreadID]*sync.Mutex),
		handoffActive:      make(map[domain.ThreadID]bool),
		secretWaiters:      make(map[domain.RuntimeRequestID]chan SecretResponse),
		ctx:                ctx,
		cancel:             cancel,
	}
	e.sessions = newSessionManager(e)
	e.worker = newEffectWorker(e, cfg.WorkerCount, cfg.WorkerPollInterval)
	e.sink.SetWakeCallback(e.worker.Wake)
	return e, nil
}

func (e *Engine) now() time.Time { return e.clock().UTC() }

func (e *Engine) engineContext() context.Context {
	e.lifecycleMu.RLock()
	defer e.lifecycleMu.RUnlock()
	return e.ctx
}

func (e *Engine) recoveredAtTime() time.Time {
	e.lifecycleMu.RLock()
	defer e.lifecycleMu.RUnlock()
	return e.recoveredAt
}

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
		e.lifecycleMu.Lock()
		e.started = false
		e.lifecycleMu.Unlock()
		return summary, err
	}
	e.lifecycleMu.Lock()
	e.recoveredAt = e.now()
	e.lifecycleMu.Unlock()
	e.worker.Start(engineCtx)
	return summary, nil
}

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
	e.sink.Close()
	return nil
}

func (e *Engine) Store() *store.Store          { return e.store }
func (e *Engine) Registry() *provider.Registry { return e.registry }
func (e *Engine) Checkpoints() *checkpoint.Store {
	return e.checkpoints
}
func (e *Engine) Subscribe(threadID domain.ThreadID) *Subscription { return e.sink.Subscribe(threadID) }
func (e *Engine) SubscribeAll() *Subscription                      { return e.sink.SubscribeAll() }

func (e *Engine) recordPersistenceFailure(err error) {
	e.fail(fmt.Errorf("%w: %w", ErrPersistence, err))
}

func (e *Engine) WaitForRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.Run, error) {
	var finished domain.Run
	_, err := e.WaitForCondition(ctx, threadID, func(proj domain.ThreadProjection) bool {
		if r := findRun(&proj, runID); r != nil && domain.IsRunTerminal(r.Status) {
			finished = *r
			return true
		}
		return false
	})
	return finished, err
}

func (e *Engine) WaitForCondition(
	ctx context.Context,
	threadID domain.ThreadID,
	pred func(domain.ThreadProjection) bool,
) (domain.ThreadProjection, error) {
	sub := e.Subscribe(threadID)
	defer sub.Close()

	checkPersisted := func() (domain.ThreadProjection, bool, error) {
		proj, found, err := e.GetThreadProjection(ctx, threadID)
		switch {
		case err != nil || !found:
			return domain.ThreadProjection{}, false, err
		case pred(proj):
			return proj, true, nil
		case proj.Thread.DeletedAt != nil:
			return proj, true, ErrThreadDeleted
		}
		return domain.ThreadProjection{}, false, nil
	}
	if proj, done, err := checkPersisted(); done || err != nil {
		return proj, err
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return domain.ThreadProjection{}, ctx.Err()
		case <-e.health.Done():
			return domain.ThreadProjection{}, context.Cause(e.health)
		case live, ok := <-sub.Events():
			if !ok {
				return domain.ThreadProjection{}, ErrEngineClosed
			}
			if live.Projection != nil {
				if pred(*live.Projection) {
					return *live.Projection, nil
				}
				continue
			}
			if proj, done, err := checkPersisted(); done {
				return proj, err
			}
		case <-ticker.C:
			if proj, done, err := checkPersisted(); done {
				return proj, err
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
	uniq := slices.DeleteFunc(slices.Clone(ids), func(id domain.ThreadID) bool { return id == "" })
	slices.Sort(uniq)
	uniq = slices.Compact(uniq)

	unlocks := make([]func(), len(uniq))
	for i, id := range uniq {
		unlocks[i] = e.lockThread(id)
	}
	return func() {
		for _, unlock := range slices.Backward(unlocks) {
			unlock()
		}
	}
}

func (e *Engine) AddProject(ctx context.Context, input AddProjectInput) (domain.Project, error) {
	root := strings.TrimSpace(input.WorkspaceRoot)
	if root == "" {
		return domain.Project{}, fmt.Errorf("orchestrator: workspaceRoot is required")
	}
	if absRoot, err := filepath.Abs(root); err == nil {
		root = absRoot
	}
	if canon, cerr := checkpoint.CanonicalizePath(root); cerr == nil {
		root = canon
	}

	if existing, found, err := e.store.Projects().FindActiveByWorkspaceRoot(ctx, root); err != nil || found {
		return existing, err
	}

	now := e.now()
	proj := domain.Project{
		ID:                    cmp.Or(input.ID, domain.NewProjectID()),
		Title:                 cmp.Or(strings.TrimSpace(input.Title), filepath.Base(root)),
		WorkspaceRoot:         root,
		DefaultModelSelection: input.DefaultModelSelection,
		DefaultUseWorktree:    input.DefaultUseWorktree,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := e.store.Projects().Upsert(ctx, proj); err != nil {
		return domain.Project{}, err
	}
	return proj, nil
}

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

func (e *Engine) GetProject(ctx context.Context, projectID domain.ProjectID) (domain.Project, bool, error) {
	return e.store.Projects().Get(ctx, projectID, false)
}

func (e *Engine) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return e.store.Projects().List(ctx, false)
}

func (e *Engine) ListThreadShells(ctx context.Context, filter store.ThreadListFilter) ([]domain.ThreadShell, error) {
	return e.store.Projections().ListShells(ctx, filter)
}

func (e *Engine) GetThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return e.store.Projections().Get(ctx, threadID)
}

func (e *Engine) RebuildThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	events, err := e.store.Events().Read(ctx, store.EventQuery{ThreadID: threadID})
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	if len(events) == 0 {
		return domain.ThreadProjection{}, false, nil
	}
	proj, err := RebuildProjectionFromEvents(events)
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	return proj, true, nil
}

func (e *Engine) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID, full bool, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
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
	target := findCheckpoint(&proj, checkpointID)
	if target == nil || target.Ref == "" {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, checkpointID)
	}
	base := checkpointDiffBase(&proj, target, full)
	if base == nil {
		return nil, fmt.Errorf("%w: no diff base for %s", ErrCheckpointNotFound, checkpointID)
	}
	cwd, err := e.worker.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil, err
	}
	return e.checkpoints.DiffRefs(ctx, cwd, string(base.Ref), string(target.Ref), opts...)
}

func checkpointDiffBase(proj *domain.ThreadProjection, target *domain.Checkpoint, full bool) *domain.Checkpoint {
	if target.OrdinalWithinScope == 0 {
		return target
	}
	if !full && target.ParentCheckpointID != nil {
		parent := findCheckpoint(proj, *target.ParentCheckpointID)
		if parent != nil && parent.ScopeID == target.ScopeID && parent.Ref != "" &&
			(parent.Status == domain.CheckpointStatusReady || target.Status == domain.CheckpointStatusStale) {
			return parent
		}
	}
	baseOrdinal := func(candidate domain.Checkpoint) int {
		if candidate.ScopeID != target.ScopeID || candidate.Status != domain.CheckpointStatusReady || candidate.Ref == "" ||
			candidate.OrdinalWithinScope >= target.OrdinalWithinScope || (full && candidate.OrdinalWithinScope != 0) {
			return -1
		}
		return candidate.OrdinalWithinScope
	}
	base := slices.MaxFunc(proj.Checkpoints, func(a, b domain.Checkpoint) int {
		return cmp.Compare(baseOrdinal(a), baseOrdinal(b))
	})
	if baseOrdinal(base) < 0 {
		return nil
	}
	return &base
}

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

func (e *Engine) CheckRollbackIsolation(ctx context.Context, threadID domain.ThreadID, requireWorktree ...bool) (checkpoint.RestoreIsolationResult, error) {
	allShells, err := e.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}

	targetShell := findByID(allShells, threadID, func(s domain.ThreadShell) domain.ThreadID { return s.ID })
	if targetShell == nil {
		if _, ok, err := e.GetThreadProjection(ctx, threadID); err != nil {
			return checkpoint.RestoreIsolationResult{}, err
		} else if !ok {
			return checkpoint.RestoreIsolationResult{}, ErrThreadNotFound
		}
		return checkpoint.RestoreIsolationResult{}, ErrThreadDeleted
	}

	projectRoots := make(map[domain.ProjectID]string)
	resolveShellCwd := func(s domain.ThreadShell) (string, error) {
		if strings.TrimSpace(s.WorktreePath) != "" {
			return s.WorktreePath, nil
		}
		if s.ProjectID == "" {
			return ".", nil
		}
		root, cached := projectRoots[s.ProjectID]
		if !cached {
			p, ok, err := e.store.Projects().Get(ctx, s.ProjectID, true)
			if err != nil {
				return "", err
			}
			if ok {
				root = strings.TrimSpace(p.WorkspaceRoot)
			}
			projectRoots[s.ProjectID] = root
		}
		return cmp.Or(root, "."), nil
	}

	repoRoots := make(map[string]string)
	resolveRepoRoot := func(cwd string) (string, error) {
		if root, cached := repoRoots[cwd]; cached {
			return root, nil
		}
		root, err := gitWorktreeRoot(ctx, cwd)
		if err != nil {
			return "", err
		}
		repoRoots[cwd] = root
		return root, nil
	}

	toWorkspace := func(s domain.ThreadShell, repoRootOf func(string) (string, error)) (checkpoint.ThreadWorkspace, error) {
		cwd, err := resolveShellCwd(s)
		if err != nil {
			return checkpoint.ThreadWorkspace{}, err
		}
		repoRoot, err := repoRootOf(cwd)
		if err != nil {
			return checkpoint.ThreadWorkspace{}, err
		}
		active := s.ActiveRunID != nil
		var parentID string
		if s.Lineage.ParentThreadID != nil {
			parentID = string(*s.Lineage.ParentThreadID)
		}
		return checkpoint.ThreadWorkspace{
			ThreadID:       string(s.ID),
			WorkspaceDir:   cwd,
			WorktreePath:   s.WorktreePath,
			RepoRoot:       repoRoot,
			Deleted:        s.DeletedAt != nil,
			Active:         active,
			Completed:      !active && (domain.IsRunTerminal(domain.RunStatus(s.Status)) || s.Status == domain.ShellStatusIdle),
			IsSubagent:     s.Lineage.IsDelegatedTask(),
			ParentThreadID: parentID,
		}, nil
	}

	target, err := toWorkspace(*targetShell, resolveRepoRoot)
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}
	sharedRepoRoot := func(cwd string) (string, error) {
		canonical, err := checkpoint.CanonicalizePath(cwd)
		if target.RepoRoot == "" || err == nil && !checkpoint.PathContains(target.RepoRoot, canonical) {
			return "", nil
		}
		return resolveRepoRoot(cwd)
	}
	others := make([]checkpoint.ThreadWorkspace, 0, len(allShells))
	for _, s := range allShells {
		if s.ID == threadID {
			continue
		}
		other, err := toWorkspace(s, sharedRepoRoot)
		if err != nil {
			return checkpoint.RestoreIsolationResult{}, err
		}
		others = append(others, other)
	}

	return checkpoint.CheckRestoreIsolation(checkpoint.RestoreIsolationRequest{
		Target:          target,
		OtherThreads:    others,
		RequireWorktree: len(requireWorktree) > 0 && requireWorktree[0],
	})
}

func gitWorktreeRoot(ctx context.Context, dir string) (string, error) {
	root, err := checkpoint.RepoRoot(ctx, dir)
	if errors.Is(err, checkpoint.ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return root, err
}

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
		return e.updateThreadMetadata(ctx, c)
	case domain.ThreadTitleRegenerateCommand:
		return e.regenerateThreadTitle(ctx, c)
	case domain.ThreadWorkspaceMoveCommand:
		return e.moveThreadWorkspace(ctx, c)
	case domain.ThreadPinSetCommand:
		return e.setThreadPinned(ctx, c)
	case domain.ThreadOrderSetCommand:
		return e.setThreadOrder(ctx, c)
	case domain.ThreadSettleSetCommand:
		return e.setThreadSettled(ctx, c)
	case domain.ThreadAutoSettleSetCommand:
		return e.setThreadAutoSettleDisabled(ctx, c)
	case domain.ThreadAutoSettleCommand:
		return e.autoSettleThread(ctx, c)
	case domain.ThreadReadMarkCommand:
		return e.markThreadRead(ctx, c)
	case domain.ThreadArchiveCommand:
		return e.archiveThread(ctx, c)
	case domain.ThreadUnarchiveCommand:
		return e.unarchiveThread(ctx, c)
	case domain.ThreadDeleteCommand:
		return e.deleteThread(ctx, c)
	case domain.ThreadRuntimeModeSetCommand:
		return e.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, RuntimeMode: &c.RuntimeMode})
	case domain.ThreadInteractionModeSetCommand:
		return e.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, InteractionMode: &c.InteractionMode})
	case domain.ThreadModelSelectionSetCommand:
		return e.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, ModelSelection: &c.ModelSelection})
	case domain.ThreadStopCommand:
		return e.stopThread(ctx, c)
	case domain.ThreadMergeBackCommand:
		res, err := e.MergeBackThread(ctx, c)
		return res.Receipt, err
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
		return e.interruptTurn(ctx, c)
	case domain.RunForceStopCommand:
		return e.forceStopRun(ctx, c)
	case domain.QueuedRunCancelCommand:
		return e.cancelQueuedRun(ctx, c)
	case domain.QueuedRunEditCommand:
		return e.editQueuedRun(ctx, c)
	case domain.QueuedRunPromoteToSteerCommand:
		return e.promoteQueuedRunToSteer(ctx, c)
	case domain.QueueResumeCommand:
		return e.resumeQueue(ctx, c)
	case domain.PreparedRunRetryCommand:
		return e.retryPreparedRun(ctx, c)
	case domain.QueuedRunStartCommand:
		return e.startQueuedRun(ctx, c)
	case domain.QueuedRunReorderCommand:
		return e.reorderQueuedRun(ctx, c)
	case domain.RuntimeRequestRespondCommand:
		return e.respondRuntimeRequest(ctx, c)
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
		return e.completeDelegatedTask(ctx, c)
	case domain.DelegatedTaskWakePolicyCommand:
		return e.setTaskCompletionWake(ctx, c)
	case domain.DelegatedTaskAcknowledgeCommand:
		return e.acknowledgeTaskCompletion(ctx, c)
	case domain.DelegatedTaskDisposeCommand:
		return e.disposeTaskCompletion(ctx, c)
	case domain.SubagentStopCommand:
		return e.stopSubagent(ctx, c)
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

func (e *Engine) CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error) {
	cmdID := cmp.Or(input.CommandID, domain.NewCommandID())

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.ThreadProjection{}, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdThreadCreate, string(input.ThreadID)); err != nil {
			return domain.ThreadProjection{}, err
		}
		proj, _, _ := e.store.Projections().Get(ctx, domain.ThreadID(existing.AggregateID))
		return proj, nil
	}
	if input.InitialMessage != nil {
		if err := domain.CheckAttachmentLimits(input.InitialMessage.Attachments); err != nil {
			return domain.ThreadProjection{}, policyErr(ErrCommandRejected, cmdID, input.ThreadID, "", "", err.Error())
		}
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
	runtimeMode := cmp.Or(input.RuntimeMode, domain.DefaultRuntimeMode)
	interactionMode := cmp.Or(input.InteractionMode, domain.DefaultInteractionMode)
	if err := e.policy.validateModes(runtimeMode, interactionMode, modelSel.InstanceID, adapter.Capabilities()); err != nil {
		return domain.ThreadProjection{}, err
	}

	threadID := cmp.Or(input.ThreadID, domain.NewThreadID())
	workspace, preparation, err := launchWorkspace(ctx, project, threadID, input)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	now := e.now()
	lineage := domain.ThreadLineage{RootThreadID: threadID}
	if input.Lineage != nil {
		lineage = *input.Lineage
		lineage.RootThreadID = cmp.Or(lineage.RootThreadID, threadID)
	}

	thread := domain.AppThread{
		ID:                 threadID,
		ProjectID:          project.ID,
		Title:              cmp.Or(strings.TrimSpace(input.Title), "New Thread"),
		GenerateTitle:      input.GenerateTitle,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             workspace.branch,
		WorktreePath:       workspace.worktreePath,
		WorktreeOwned:      workspace.owned,
		Lineage:            lineage,
		ForkedFrom:         input.ForkedFrom,
		WorkflowOrigin:     input.WorkflowOrigin,
		CreatedBy:          cmp.Or(input.CreatedBy, domain.ActorUser),
		CreationSource:     cmp.Or(input.CreationSource, domain.CreationSourceCLI),
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	proj, duplicate, err := e.commitThreadCreation(ctx, cmdID, thread, input.InitialMessage, preparation)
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
	preparation *domain.RunPreparation,
) (domain.ThreadProjection, bool, error) {
	unlock := e.lockThread(thread.ID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.ThreadProjection{}, false, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdThreadCreate, ""); err != nil {
			return domain.ThreadProjection{}, false, err
		}
		if proj, ok, err := e.store.Projections().Get(ctx, domain.ThreadID(existing.AggregateID)); err == nil && ok {
			return proj, true, nil
		}
	}

	now := thread.CreatedAt
	proj := domain.ThreadProjection{Thread: domain.AppThread{ID: thread.ID, ProviderInstanceID: thread.ProviderInstanceID}}
	change := &threadChange{proj: &proj, now: now}
	if err := change.emit(domain.EventThreadCreated, thread, nil, nil); err != nil {
		return domain.ThreadProjection{}, false, err
	}

	switch {
	case startsRun(initial):
		if _, err := e.startRun(change, cmdID, queuedMessage{
			message: domain.ConversationMessage{
				ID:             cmp.Or(initial.MessageID, domain.NewMessageID()),
				Text:           initial.Text,
				Attachments:    initial.Attachments,
				CreatedBy:      thread.CreatedBy,
				CreationSource: thread.CreationSource,
			},
			model:        thread.ModelSelection,
			outputSchema: initial.OutputSchema,
			preparation:  preparation,
		}); err != nil {
			return domain.ThreadProjection{}, false, err
		}
	case preparation != nil && preparation.RunSetup:
		change.addEffect(cmdID, domain.OutboxEffectRequest{Type: domain.EffectWorkspacePrepare})
	}

	receipt := newThreadReceipt(cmdID, thread.ID, domain.CmdThreadCreate, now)
	_, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     change.effects,
	})
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	return proj, false, nil
}

func (e *Engine) updateThreadMetadata(ctx context.Context, cmd domain.ThreadMetadataUpdateCommand) (domain.CommandReceipt, error) {
	var title *string
	if cmd.Title != nil {
		trimmed := strings.TrimSpace(*cmd.Title)
		if trimmed == "" {
			return domain.CommandReceipt{}, policyErr(ErrCommandRejected, cmd.CommandID, cmd.ThreadID, "", "", "thread title must not be empty")
		}
		title = &trimmed
	}
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadMetadataUpdate, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
			Title:        title,
			Branch:       cmd.Branch,
			WorktreePath: cmd.WorktreePath,
		}, nil, nil)
	})
}

func (e *Engine) archiveThread(ctx context.Context, cmd domain.ThreadArchiveCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadArchive, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		if busy := busyReason(change.proj); busy != "" {
			return policyErr(ErrActiveRunInProgress, cmd.CommandID, cmd.ThreadID, "", "", "cannot archive the thread while "+busy)
		}
		if err := cancelQueuedRuns(change, cmd.CommandID, everyRun); err != nil {
			return err
		}
		if err := change.emit(domain.EventThreadArchived, ThreadArchivedPayload{ArchivedAt: change.now}, nil, nil); err != nil {
			return err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach})
		return nil
	})
}

func (e *Engine) unarchiveThread(ctx context.Context, cmd domain.ThreadUnarchiveCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadUnarchive, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadUnarchived, map[string]any{}, nil, nil)
	})
}

func (e *Engine) deleteThread(ctx context.Context, cmd domain.ThreadDeleteCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	deleted := false
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadDelete, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		if cmd.OnlyIfUnused && len(change.proj.Runs) > 0 {
			return fmt.Errorf("%w: thread has runs", ErrCommandRejected)
		}
		if err := cancelQueuedRuns(change, cmd.CommandID, everyRun); err != nil {
			return err
		}
		for _, run := range slices.Clone(change.proj.Runs) {
			if !domain.IsRunActive(run.Status) {
				continue
			}
			if err := settleRun(change, run.ID, runOutcome{status: domain.RunStatusInterrupted, reason: "Thread deleted"}); err != nil {
				return err
			}
		}
		if err := endNativeSubagents(change, func(domain.Subagent) bool { return true }, domain.SubagentStatusCancelled); err != nil {
			return err
		}
		if _, err := settleWork(change, workSettlement{
			status: domain.RunStatusInterrupted,
			reason: "Thread deleted",
			covers: func(*domain.RunID) bool { return true },
		}); err != nil {
			return err
		}
		if change.proj.Thread.RollbackRequestID != nil {
			if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
				RequestID: *change.proj.Thread.RollbackRequestID,
				Message:   "Thread deleted",
			}, nil, nil); err != nil {
				return err
			}
		}
		if err := change.emit(domain.EventThreadDeleted, ThreadDeletedPayload{DeletedAt: change.now}, nil, nil); err != nil {
			return err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectDelegatedTasksStop, Reason: "Parent thread deleted"})
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Thread deleted"})
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectThreadContentPurge})
		if change.proj.Thread.WorktreeOwned && strings.TrimSpace(change.proj.Thread.WorktreePath) != "" {
			change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
				Type:         domain.EffectWorktreeCleanup,
				WorktreePath: change.proj.Thread.WorktreePath,
			})
		}
		deleted = true
		return nil
	})
	if err == nil && deleted {
		e.worker.CancelInFlightStart(cmd.ThreadID, "")
	}
	return receipt, err
}

func (e *Engine) ForkThread(ctx context.Context, cmd domain.ThreadForkCommand) (ForkThreadResult, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	cmd.SourceThreadID = cmp.Or(cmd.SourceThreadID, cmd.ThreadID)
	requestedTargetID := cmd.TargetThreadID
	cmd.TargetThreadID = cmp.Or(cmd.TargetThreadID, domain.NewThreadID())

	unlock := e.lockThreads(cmd.SourceThreadID, cmd.TargetThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return ForkThreadResult{}, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdThreadFork, string(requestedTargetID)); err != nil {
			return ForkThreadResult{}, err
		}
		targetID := domain.ThreadID(existing.AggregateID)
		proj, _, _ := e.store.Projections().Get(ctx, targetID)
		return duplicateForkThreadResult(existing, targetID, proj), nil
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

	sourceRun, fromSpecificTurn, baselineCheckpoint, err := resolveForkSourcePoint(&srcProj, cmd.SourcePoint)
	if err != nil {
		return ForkThreadResult{}, err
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

	runtimeMode := srcProj.Thread.RuntimeMode
	if !targetAdapter.Capabilities().SupportsRuntimeMode(runtimeMode) {
		runtimeMode = domain.DefaultRuntimeMode
	}
	interactionMode := cmp.Or(srcProj.Thread.InteractionMode, domain.DefaultInteractionMode)
	if err := e.policy.validateModes(runtimeMode, interactionMode, targetAdapter.InstanceID(), targetAdapter.Capabilities()); err != nil {
		return ForkThreadResult{}, err
	}

	workspace, err := e.resolveForkWorkspace(ctx, srcProj, cmd.TargetThreadID, cmd.Workspace)
	if err != nil {
		return ForkThreadResult{}, err
	}

	srcPT := activeProviderThread(&srcProj, srcProj.Thread.ProviderInstanceID)
	hasNativeTurnBoundary := sourceRun != nil && srcPT != nil && nativeTurnOfRun(&srcProj, sourceRun.ID, srcPT.ID) != nil
	handoffSource, strategyPT := &srcProj, srcPT
	if baselineCheckpoint {
		emptyHistory := domain.ThreadProjection{Thread: srcProj.Thread}
		handoffSource, strategyPT, hasNativeTurnBoundary = &emptyHistory, nil, false
	}

	now := e.now()
	resolution := handoff.ResolveForkStrategy(handoff.ForkStrategyInput{
		SourceProjection:      handoffSource,
		SourceDriver:          sourceAdapter.Driver(),
		SourceInstanceID:      sourceAdapter.InstanceID(),
		TargetDriver:          targetAdapter.Driver(),
		TargetInstanceID:      targetAdapter.InstanceID(),
		TargetCapabilities:    targetAdapter.Capabilities(),
		SourceRun:             sourceRun,
		SourceProviderThread:  strategyPT,
		FromSpecificTurn:      fromSpecificTurn,
		HasNativeTurnBoundary: hasNativeTurnBoundary,
		SourceBusy:            e.policy.ActiveRun(&srcProj) != nil,
		MaxChars:              e.maxHandoffChars,
		Now:                   now,
	})

	rel := domain.ThreadRelationshipFork
	srcID := srcProj.Thread.ID
	createdBy := cmp.Or(cmd.CreatedBy, domain.ActorUser)
	creationSource := cmp.Or(cmd.CreationSource, domain.CreationSourceCLI)

	forkOrigin := &domain.ThreadForkOrigin{Type: "run", ThreadID: srcID}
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
		Title:              cmp.Or(strings.TrimSpace(cmd.Title), srcProj.Thread.Title+" (fork)"),
		ProviderInstanceID: targetModelSel.InstanceID,
		ModelSelection:     targetModelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             workspace.branch,
		WorktreePath:       workspace.worktreePath,
		WorktreeOwned:      workspace.owned,
		Lineage: domain.ThreadLineage{
			ParentThreadID:       &srcID,
			RelationshipToParent: &rel,
			RootThreadID:         cmp.Or(srcProj.Thread.Lineage.RootThreadID, srcID),
		},
		ForkedFrom:     forkOrigin,
		CreatedBy:      createdBy,
		CreationSource: creationSource,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	srcPoint := domain.ContextSourcePoint{ThreadID: srcID}
	if sourceRun != nil {
		rid := sourceRun.ID
		srcPoint.RunID = &rid
	}
	if srcPT != nil && srcPT.NativeThreadRef != nil {
		srcPoint.ProviderThreadRef = cloneProviderRef(srcPT.NativeThreadRef)
	}

	srcInst, tgtInst := srcProj.Thread.ProviderInstanceID, targetModelSel.InstanceID
	transfer := domain.ContextTransfer{
		ID:                       domain.NewContextTransferID(),
		Type:                     domain.ContextTransferFork,
		SourceThreadID:           srcID,
		TargetThreadID:           cmd.TargetThreadID,
		SourcePoint:              srcPoint,
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		Status:                   domain.ContextTransferResolvedPortable,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(resolution.Strategy)},
		CreatedBy:                createdBy,
		CreatedAt:                now,
		UpdatedAt:                now,
	}

	targetProj := domain.ThreadProjection{Thread: domain.AppThread{ID: cmd.TargetThreadID, ProviderInstanceID: tgtInst}}
	change := &threadChange{proj: &targetProj, now: now}
	if err := change.emit(domain.EventThreadCreated, targetThread, nil, nil); err != nil {
		return ForkThreadResult{}, errors.Join(err, workspace.discard(ctx))
	}

	history := resolution.Handoff
	if resolution.Strategy == handoff.StrategyNativeFork {
		transfer.Status = domain.ContextTransferResolvedNative
		transfer.Resolution.ProviderThreadRef = srcPoint.ProviderThreadRef
		history = handoff.BuildHandoffAt(&srcProj, srcPoint.RunID, handoff.EffectiveBudget(e.maxHandoffChars, targetAdapter.Capabilities()), now)
	}
	appended, stored, err := appendTransfer(change, transfer, *history, forkOrigin)
	if err != nil {
		return ForkThreadResult{}, errors.Join(err, workspace.discard(ctx))
	}
	if resolution.Handoff != nil {
		resolution.Handoff = &stored
	}

	receipt := newThreadReceipt(cmd.CommandID, cmd.TargetThreadID, domain.CmdThreadFork, now)
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{targetProj},
	})
	if err != nil {
		return ForkThreadResult{}, errors.Join(err, workspace.discard(ctx))
	}
	return ForkThreadResult{
		Receipt:        *res.Receipt,
		TargetThreadID: cmd.TargetThreadID,
		Projection:     targetProj,
		Strategy:       resolution.Strategy,
		Transfer:       appended,
		Handoff:        resolution.Handoff,
	}, nil
}

func (e *Engine) resolveForkWorkspace(
	ctx context.Context,
	srcProj domain.ThreadProjection,
	targetThreadID domain.ThreadID,
	strategy *domain.WorkspaceStrategy,
) (threadWorkspace, error) {
	if strategy == nil || strategy.Type == "" || strategy.Type == "existing_worktree" {
		wtPath := srcProj.Thread.WorktreePath
		branch := srcProj.Thread.Branch
		if strategy != nil {
			wtPath = cmp.Or(strings.TrimSpace(strategy.WorktreePath), wtPath)
			branch = cmp.Or(strings.TrimSpace(strategy.Branch), branch)
		}
		return threadWorkspace{branch: branch, worktreePath: wtPath, owned: srcProj.Thread.WorktreeOwned && wtPath == srcProj.Thread.WorktreePath}, nil
	}
	switch strategy.Type {
	case "root":
		return threadWorkspace{}, nil
	case domain.WorkspaceStrategyWorktree:
		project, ok, err := e.store.Projects().Get(ctx, srcProj.Thread.ProjectID, false)
		if err != nil {
			return threadWorkspace{}, err
		}
		if !ok {
			return threadWorkspace{}, ErrProjectNotFound
		}
		baseRef := strings.TrimSpace(strategy.BaseRef)
		if baseRef == "" {
			cwd, err := e.worker.resolveThreadCwd(ctx, srcProj)
			if err != nil {
				return threadWorkspace{}, err
			}
			head, err := checkpoint.HeadCommit(ctx, cwd)
			if err != nil {
				return threadWorkspace{}, err
			}
			baseRef = head
		}
		return provisionThreadWorkspace(ctx, project, targetThreadID, CreateThreadInput{
			CreateWorktree: true,
			Branch:         strategy.Branch,
			BaseBranch:     baseRef,
			WorktreePath:   strategy.WorktreePath,
		})
	default:
		return threadWorkspace{}, fmt.Errorf("%w: unsupported fork workspace strategy %q", ErrCommandRejected, strategy.Type)
	}
}

func duplicateForkThreadResult(receipt domain.CommandReceipt, targetID domain.ThreadID, proj domain.ThreadProjection) ForkThreadResult {
	res := ForkThreadResult{
		Receipt:        receipt,
		TargetThreadID: targetID,
		Projection:     proj,
		Duplicate:      true,
	}
	for _, transfer := range proj.ContextTransfers {
		if transfer.Type != domain.ContextTransferFork || transfer.TargetThreadID != targetID {
			continue
		}
		res.Transfer = transfer
		if transfer.Resolution != nil {
			res.Strategy = handoff.ResolutionStrategy(transfer.Resolution.Strategy)
			if res.Strategy == handoff.StrategyPortableContext {
				res.Handoff = transferHandoff(&proj, transfer)
			}
		}
		break
	}
	return res
}

func resolveForkSourcePoint(srcProj *domain.ThreadProjection, sp domain.ThreadForkSourcePoint) (*domain.Run, bool, bool, error) {
	switch sp.Type {
	case "run":
		run := findRun(srcProj, sp.RunID)
		if run == nil {
			return nil, false, false, fmt.Errorf("%w: %s", ErrRunNotFound, sp.RunID)
		}
		return run, true, false, nil
	case "checkpoint":
		cp := findCheckpoint(srcProj, sp.CheckpointID)
		if cp == nil {
			return nil, false, false, fmt.Errorf("%w: %s", ErrCheckpointNotFound, sp.CheckpointID)
		}
		if cp.RunID != nil {
			return findRun(srcProj, *cp.RunID), true, false, nil
		}
		return nil, true, cp.OrdinalWithinScope == 0, nil
	default:
		for _, r := range slices.Backward(srcProj.Runs) {
			if r.Status == domain.RunStatusCompleted || r.Status == domain.RunStatusWaiting ||
				r.Status == domain.RunStatusInterrupted || r.Status == domain.RunStatusFailed {
				return &r, false, false, nil
			}
		}
		return nil, false, false, nil
	}
}

func (e *Engine) SwitchProvider(ctx context.Context, cmd domain.ProviderSwitchCommand) (SwitchProviderResult, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return SwitchProviderResult{}, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdProviderSwitch, string(cmd.ThreadID)); err != nil {
			return SwitchProviderResult{}, err
		}
		return e.duplicateSwitchProviderResult(ctx, existing), nil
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
	if err := e.policy.validateModes(proj.Thread.RuntimeMode, proj.Thread.InteractionMode, targetAdapter.InstanceID(), targetAdapter.Capabilities()); err != nil {
		return SwitchProviderResult{}, err
	}

	now := e.now()
	srcInst, tgtInst := sourceAdapter.InstanceID(), targetAdapter.InstanceID()
	resolution := handoff.ResolveProviderSwitchStrategy(handoff.ProviderSwitchStrategyInput{
		SourceProjection:   &proj,
		SourceInstanceID:   srcInst,
		TargetInstanceID:   tgtInst,
		TargetCapabilities: targetAdapter.Capabilities(),
		MaxChars:           e.maxHandoffChars,
		Now:                now,
	})

	change := &threadChange{proj: &proj, now: now}
	if err := change.emit(domain.EventThreadProviderSwitched, ThreadProviderSwitchedPayload{
		ProviderInstanceID: tgtInst,
		ModelSelection:     cmd.ModelSelection,
		ClearActiveThread:  resolution.Strategy == handoff.StrategyPortableContext,
	}, nil, nil); err != nil {
		return SwitchProviderResult{}, err
	}

	transfer := domain.ContextTransfer{
		ID:                       domain.NewContextTransferID(),
		Type:                     domain.ContextTransferProviderHandoff,
		SourceThreadID:           cmd.ThreadID,
		TargetThreadID:           cmd.ThreadID,
		SourcePoint:              domain.ContextSourcePoint{ThreadID: cmd.ThreadID},
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(resolution.Strategy)},
		CreatedBy:                domain.ActorUser,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if resolution.Handoff == nil {
		transfer.Status = domain.ContextTransferConsumed
		transfer.ConsumedAt = &now
		if err := change.emit(domain.EventContextTransferCreated, transfer, nil, nil); err != nil {
			return SwitchProviderResult{}, err
		}
	} else {
		transfer.Status = domain.ContextTransferResolvedPortable
		if err := supersedeContext(change); err != nil {
			return SwitchProviderResult{}, err
		}
		appended, history, err := appendTransfer(change, transfer, *resolution.Handoff, nil)
		if err != nil {
			return SwitchProviderResult{}, err
		}
		transfer, resolution.Handoff = appended, &history
		if err := retargetQueued(change, cmd.ModelSelection); err != nil {
			return SwitchProviderResult{}, err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:   domain.EffectProviderSessionDetach,
			Reason: fmt.Sprintf("Switched provider from %s to %s", srcInst, tgtInst),
		})
	}

	receipt := newThreadReceipt(cmd.CommandID, cmd.ThreadID, domain.CmdProviderSwitch, now)
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     change.effects,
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

func (e *Engine) duplicateSwitchProviderResult(ctx context.Context, receipt domain.CommandReceipt) SwitchProviderResult {
	res := SwitchProviderResult{Receipt: receipt, Duplicate: true}
	events, err := e.store.Events().Read(ctx, store.EventQuery{CommandID: receipt.CommandID})
	if err != nil {
		return res
	}
	for _, se := range events {
		switch se.Event.Type {
		case domain.EventContextTransferCreated:
			if transfer, err := decodePayload[domain.ContextTransfer](se.Event); err == nil {
				res.Transfer = transfer
				if transfer.Resolution != nil {
					res.Strategy = handoff.ResolutionStrategy(transfer.Resolution.Strategy)
				}
			}
		case domain.EventContextHandoffUpdated:
			if h, err := decodePayload[domain.ContextHandoff](se.Event); err == nil {
				res.Handoff = &h
			}
		}
	}
	return res
}

func (e *Engine) duplicateSendMessageResult(ctx context.Context, receipt domain.CommandReceipt, fallbackMsgID domain.MessageID) SendMessageResult {
	res := SendMessageResult{
		Receipt:   receipt,
		MessageID: fallbackMsgID,
		Duplicate: true,
	}
	events, err := e.store.Events().Read(ctx, store.EventQuery{CommandID: receipt.CommandID})
	if err != nil {
		return res
	}
	for _, se := range events {
		switch se.Event.Type {
		case domain.EventRunCreated:
			if run, err := decodePayload[domain.Run](se.Event); err == nil {
				rid := run.ID
				res.RunID = &rid
				res.MessageID = run.UserMessageID
				switch {
				case run.Status == domain.RunStatusQueued && run.QueueHeld:
					res.DispatchMode = domain.DispatchMode{Type: domain.DispatchDeferStart}
				case run.Status == domain.RunStatusQueued:
					res.DispatchMode = domain.DispatchMode{Type: domain.DispatchQueueAfterActive}
				default:
					res.DispatchMode = domain.DispatchMode{Type: domain.DispatchStartImmediately}
				}
			}
		case domain.EventMessageUpdated:
			if payload, err := decodePayload[MessageUpdatedPayload](se.Event); err == nil && payload.Message.ID != "" {
				res.MessageID = payload.Message.ID
				if res.RunID == nil && payload.Message.RunID != nil {
					rid := *payload.Message.RunID
					res.RunID = &rid
				}
			}
		case domain.EventRunAttemptCreated:
			if att, err := decodePayload[domain.RunAttempt](se.Event); err == nil && att.Reason == domain.RunAttemptSteeringRestart {
				rid := att.RunID
				res.RunID = &rid
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchRestartActive, TargetRunID: &rid}
			}
		case domain.EventTurnItemUpdated:
			if payload, err := decodePayload[TurnItemUpdatedPayload](se.Event); err == nil &&
				payload.Item.InputIntent == domain.InputIntentSteer && res.DispatchMode.Type == "" {
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchSteerActive, TargetRunID: payload.Item.RunID}
			}
		}
	}
	return res
}

func (e *Engine) SendMessage(ctx context.Context, cmd domain.MessageDispatchCommand) (SendMessageResult, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	requestedMsgID := cmd.MessageID
	cmd.MessageID = cmp.Or(cmd.MessageID, domain.NewMessageID())
	cmd.CreatedBy = cmp.Or(cmd.CreatedBy, domain.ActorUser)
	cmd.CreationSource = cmp.Or(cmd.CreationSource, domain.CreationSourceCLI)

	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return SendMessageResult{}, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdMessageDispatch, string(cmd.ThreadID)); err != nil {
			return SendMessageResult{}, err
		}
		return e.duplicateSendMessageResult(ctx, existing, requestedMsgID), nil
	}

	if strings.TrimSpace(cmd.Text) == "" && len(cmd.Attachments) == 0 {
		return SendMessageResult{}, policyErr(ErrCommandRejected, cmd.CommandID, cmd.ThreadID, "", "", "message requires non-empty text or attachments")
	}
	if err := domain.CheckAttachmentLimits(cmd.Attachments); err != nil {
		return SendMessageResult{}, policyErr(ErrCommandRejected, cmd.CommandID, cmd.ThreadID, "", "", err.Error())
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return SendMessageResult{}, err
	}
	if !ok {
		return SendMessageResult{}, ErrThreadNotFound
	}
	if err := queueableThread(proj); err != nil {
		return SendMessageResult{}, err
	}
	if err := withinPermissionCeiling(proj.Thread, cmd.PermissionCeiling); err != nil {
		return SendMessageResult{}, err
	}

	modelSel := proj.Thread.ModelSelection
	if cmd.ModelSelection != nil {
		if cmd.ModelSelection.InstanceID != "" && cmd.ModelSelection.InstanceID != proj.Thread.ProviderInstanceID {
			return SendMessageResult{}, policyErr(
				ErrCommandRejected, cmd.CommandID, cmd.ThreadID, cmd.ModelSelection.InstanceID, "",
				fmt.Sprintf("moving from provider %s to %s needs a provider switch", proj.Thread.ProviderInstanceID, cmd.ModelSelection.InstanceID),
			)
		}
		override := *cmd.ModelSelection
		override.InstanceID = proj.Thread.ProviderInstanceID
		if override.Model == "" {
			override.Model = modelSel.Model
		}
		if len(override.Options) == 0 {
			override.Options = modelSel.Options
		}
		modelSel = override
		cmd.ModelSelection = &override
	}
	adapter, err := e.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return SendMessageResult{}, err
	}
	resolvedMode, err := e.policy.ResolveMessageDispatch(&proj, cmd, adapter.Capabilities())
	if err != nil {
		return SendMessageResult{}, err
	}

	now := e.now()
	change := &threadChange{proj: &proj, now: now}
	incoming := queuedMessage{
		message: domain.ConversationMessage{
			ID:             cmd.MessageID,
			Text:           cmd.Text,
			Attachments:    cmd.Attachments,
			CreatedBy:      cmd.CreatedBy,
			CreationSource: cmd.CreationSource,
			SenderThreadID: cmd.SenderThreadID,
		},
		model:             modelSel,
		explicitQueue:     cmd.ExplicitQueue,
		freshContext:      cmd.FreshContext,
		outputSchema:      cmd.OutputSchema,
		ceiling:           cmd.PermissionCeiling,
		resumesUsageLimit: cmd.ResumesUsageLimit,
	}

	var runID *domain.RunID
	switch resolvedMode.Type {
	case domain.DispatchStartImmediately:
		createdRunID, err := e.startRun(change, cmd.CommandID, incoming)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchDeferStart:
		createdRunID, err := appendQueuedRun(change, incoming, true)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchQueueAfterActive:
		createdRunID, err := e.enqueueMessage(change, incoming)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchSteerActive, domain.DispatchRestartActive:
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
		msg := incoming.message
		msg.ThreadID = cmd.ThreadID
		msg.RunID = targetRunID
		msg.Role = domain.MessageRoleUser
		msg.CreatedAt = now
		msg.UpdatedAt = now
		if err := change.emitMessage(msg, false); err != nil {
			return SendMessageResult{}, err
		}
		mid := msg.ID
		if err := change.emitItem(domain.TurnItem{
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
		}); err != nil {
			return SendMessageResult{}, err
		}
		if resolvedMode.Type == domain.DispatchRestartActive {
			restartEvents, restart, err := decideRestartAttempt(&proj, cmd.CommandID, *targetRunID, mid, cmd.ModelSelection, now)
			if err != nil {
				return SendMessageResult{}, err
			}
			change.events = append(change.events, restartEvents...)
			change.effects = append(change.effects, restart)
		} else {
			change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
				Type:           domain.EffectProviderTurnSteer,
				RunID:          targetRunID,
				MessageID:      &mid,
				ModelSelection: cmd.ModelSelection,
			})
		}
		runID = targetRunID

	default:
		return SendMessageResult{}, fmt.Errorf("%w: unsupported dispatch mode %q", ErrCommandRejected, resolvedMode.Type)
	}

	receipt := newThreadReceipt(cmd.CommandID, cmd.ThreadID, domain.CmdMessageDispatch, now)
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     change.effects,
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

func (e *Engine) startRun(change *threadChange, cmdID domain.CommandID, input queuedMessage) (domain.RunID, error) {
	proj, now := change.proj, change.now
	runID := domain.NewRunID()
	attemptID := domain.NewRunAttemptID()
	rootNodeID := domain.NewNodeID()

	var ptID domain.ProviderThreadID
	if proj.Thread.ActiveProviderThreadID != nil {
		ptID = *proj.Thread.ActiveProviderThreadID
	}

	msg := input.message
	msg.ThreadID = proj.Thread.ID
	msg.RunID = &runID
	msg.NodeID = &rootNodeID
	msg.Role = domain.MessageRoleUser
	msg.CreatedAt = now
	msg.UpdatedAt = now

	mid := msg.ID
	itemID := cmp.Or(findUserTurnItemIDForMessage(proj, mid), domain.NewTurnItemID())
	status, launch := runLaunch(input.preparation)

	if err := change.emit(domain.EventRunCreated, domain.Run{
		ID:                   runID,
		ThreadID:             proj.Thread.ID,
		Ordinal:              nextRunOrdinal(proj),
		ProviderInstanceID:   input.model.InstanceID,
		ModelSelection:       input.model,
		ProviderThreadID:     proj.Thread.ActiveProviderThreadID,
		UserMessageID:        mid,
		RootNodeID:           &rootNodeID,
		ActiveAttemptID:      &attemptID,
		Status:               status,
		FreshContext:         input.freshContext,
		WorkspacePreparation: input.preparation,
		OutputSchema:         input.outputSchema,
		PermissionCeiling:    input.ceiling,
		RequestedAt:          now,
		StartedAt:            &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventRunAttemptCreated, domain.RunAttempt{
		ID:                 attemptID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: input.model.InstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
		},
		StartedAt: &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     proj.Thread.ID,
		RunID:        &runID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emitMessage(msg, false); err != nil {
		return "", err
	}
	if err := change.emitItem(domain.TurnItem{
		ID:             itemID,
		Type:           domain.TurnItemUserMessage,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		NodeID:         &rootNodeID,
		Status:         domain.TurnItemStatusCompleted,
		MessageID:      &mid,
		Text:           msg.Text,
		Attachments:    msg.Attachments,
		InputIntent:    domain.InputIntentTurnStart,
		CreatedBy:      msg.CreatedBy,
		CreationSource: msg.CreationSource,
		StartedAt:      &now,
		CompletedAt:    &now,
		UpdatedAt:      now,
	}); err != nil {
		return "", err
	}
	change.addEffect(cmdID, domain.OutboxEffectRequest{
		Type:      launch,
		RunID:     &runID,
		MessageID: &mid,
	})
	return runID, nil
}

func runLaunch(preparation *domain.RunPreparation) (domain.RunStatus, domain.OutboxEffectType) {
	if preparation != nil {
		return domain.RunStatusPreparing, domain.EffectWorkspacePrepare
	}
	return domain.RunStatusStarting, domain.EffectProviderTurnStart
}

func (e *Engine) interruptTurn(ctx context.Context, cmd domain.RunInterruptCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	var interruptedRunID domain.RunID
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunInterrupt, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		adapter, err := e.registry.MustGet(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}
		if err := e.policy.ValidateInterrupt(cmd, change.proj.Thread.ProviderInstanceID, adapter.Capabilities()); err != nil {
			return err
		}
		var targetRun *domain.Run
		if cmd.RunID != "" {
			targetRun = findRun(change.proj, cmd.RunID)
		}
		if targetRun == nil {
			targetRun = e.policy.ActiveRun(change.proj)
		}
		if targetRun == nil || domain.IsRunTerminal(targetRun.Status) {
			return nil
		}
		if err := requestInterrupt(change, *targetRun, cmd.Reason); err != nil {
			return err
		}
		rid := targetRun.ID
		interruptedRunID = rid
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:   domain.EffectProviderTurnInterrupt,
			RunID:  &rid,
			Reason: cmd.Reason,
		})
		return requestTaskStops(change, cmd.CommandID, "", cmd.Reason)
	})
	if err == nil && interruptedRunID != "" {
		e.worker.CancelInFlightStart(cmd.ThreadID, interruptedRunID)
	}
	return receipt, err
}

func (e *Engine) stopThread(ctx context.Context, cmd domain.ThreadStopCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	var interruptedRunID domain.RunID
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadStop, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		if active := e.policy.ActiveRun(change.proj); active != nil {
			if err := requestInterrupt(change, *active, cmd.Reason); err != nil {
				return err
			}
			rid := active.ID
			interruptedRunID = rid
			change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
				Type:   domain.EffectProviderTurnInterrupt,
				RunID:  &rid,
				Reason: cmd.Reason,
			})
		}
		if err := holdQueue(change); err != nil {
			return err
		}
		if err := cancelQueuedRuns(change, cmd.CommandID, domain.Run.IsContinuation); err != nil {
			return err
		}
		change.effects = append(change.effects, e.subagentStopEffects(cmd, change.proj)...)
		if cmd.StopDelegatedTasks {
			return requestTaskStops(change, cmd.CommandID, "", cmd.Reason)
		}
		return nil
	})
	if err == nil && interruptedRunID != "" {
		e.worker.CancelInFlightStart(cmd.ThreadID, interruptedRunID)
	}
	return receipt, err
}

func (e *Engine) respondRuntimeRequest(ctx context.Context, cmd domain.RuntimeRequestRespondCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	isSecret := false
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		target := findByID(change.proj.RuntimeRequests, cmd.RequestID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if target == nil {
			return fmt.Errorf("%w: %s", ErrRuntimeRequestNotFound, cmd.RequestID)
		}
		if target.Status != domain.RuntimeRequestPending {
			return fmt.Errorf("%w: runtime request %s is %s", ErrCommandRejected, cmd.RequestID, target.Status)
		}

		isSecret = target.Kind == domain.RequestKindSecret
		updated := *target
		updated.Status = domain.RuntimeRequestResolved
		updated.Decision = cmd.Decision
		updated.Feedback = cmd.Feedback
		if !isSecret {
			updated.Answers = cmd.Answers
		}
		updated.ResolvedAt = &change.now
		if err := change.emit(domain.EventRuntimeRequestUpdated, updated, updated.RunID, nil); err != nil {
			return err
		}

		if i := slices.IndexFunc(change.proj.TurnItems, func(it domain.TurnItem) bool {
			return it.RequestID != nil && *it.RequestID == cmd.RequestID
		}); i >= 0 {
			updItem := change.proj.TurnItems[i]
			updItem.Status = domain.TurnItemStatusCompleted
			if !isSecret {
				updItem.Answers = cmd.Answers
			}
			updItem.CompletedAt = &change.now
			updItem.UpdatedAt = change.now
			if err := change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: updItem}, nil, nil); err != nil {
				return err
			}
		}

		if isSecret {
			return nil
		}

		reqID := cmd.RequestID
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:      domain.EffectRuntimeRequestRespond,
			RequestID: &reqID,
			Decision:  cmd.Decision,
			Feedback:  cmd.Feedback,
			Answers:   cmd.Answers,
		})
		return nil
	})
	if err == nil && isSecret {
		e.RespondSecretRequest(cmd.RequestID, secretResponseFromCommand(cmd))
	}
	return receipt, err
}

func secretResponseFromCommand(cmd domain.RuntimeRequestRespondCommand) SecretResponse {
	if cmd.Decision != nil {
		switch strings.ToLower(strings.TrimSpace(string(*cmd.Decision))) {
		case "decline", "declined", "deny", "denied":
			return SecretResponse{Status: SecretStatusDeclined}
		case "cancel", "cancelled", "canceled":
			return SecretResponse{Status: SecretStatusCancelled}
		}
	}
	values := maps.Collect(func(yield func(string, string) bool) {
		for name, raw := range cmd.Answers {
			text, ok := raw.(string)
			if v := strings.TrimSpace(text); ok && v != "" && !yield(name, v) {
				return
			}
		}
	})
	if len(values) == 0 {
		return SecretResponse{Status: SecretStatusCancelled}
	}
	if value, ok := values["value"]; ok && len(values) == 1 {
		return SecretResponse{Status: SecretStatusSaved, Value: value}
	}
	return SecretResponse{Status: SecretStatusSaved, Values: values}
}

func (e *Engine) updateRuntimePolicy(ctx context.Context, input runtimePolicyUpdate) (domain.CommandReceipt, error) {
	cmdID := cmp.Or(input.CommandID, domain.NewCommandID())
	cmdType := domain.CmdThreadRuntimeModeSet
	switch {
	case input.RuntimeMode != nil:
		cmdType = domain.CmdThreadRuntimeModeSet
	case input.InteractionMode != nil:
		cmdType = domain.CmdThreadInteractionModeSet
	case input.ModelSelection != nil:
		cmdType = domain.CmdThreadModelSelectionSet
	}

	return e.amendThread(ctx, input.ThreadID, cmdID, cmdType, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		targetInstanceID := change.proj.Thread.ProviderInstanceID
		if sel := input.ModelSelection; sel != nil && sel.InstanceID != "" && sel.InstanceID != targetInstanceID {
			return fmt.Errorf("%w: moving from provider %s to %s needs a provider switch", ErrCommandRejected, targetInstanceID, sel.InstanceID)
		}
		adapter, err := e.registry.MustGet(targetInstanceID)
		if err != nil {
			return err
		}
		caps := adapter.Capabilities()
		before := change.proj.Thread

		if input.RuntimeMode != nil {
			if err := e.policy.ValidateRuntimeMode(*input.RuntimeMode, targetInstanceID, caps); err != nil {
				return err
			}
			if err := change.emit(domain.EventThreadRuntimeModeUpdated, ThreadRuntimeModeUpdatedPayload{RuntimeMode: *input.RuntimeMode}, nil, nil); err != nil {
				return err
			}
		}
		if input.InteractionMode != nil {
			if err := e.policy.ValidateInteractionMode(*input.InteractionMode, targetInstanceID, caps); err != nil {
				return err
			}
			if err := change.emit(domain.EventThreadInteractionModeUpdated, ThreadInteractionModeUpdatedPayload{InteractionMode: *input.InteractionMode}, nil, nil); err != nil {
				return err
			}
		}
		if input.ModelSelection != nil {
			ms := *input.ModelSelection
			ms.InstanceID = cmp.Or(ms.InstanceID, change.proj.Thread.ProviderInstanceID)
			if err := change.emit(domain.EventThreadModelSelectionUpdated, ThreadModelSelectionUpdatedPayload{ModelSelection: ms}, nil, nil); err != nil {
				return err
			}
			change.addEffect(cmdID, domain.OutboxEffectRequest{
				Type:           domain.EffectProviderApplyModelSelection,
				ModelSelection: &ms,
			})
		}

		change.effects = append(change.effects, e.tighteningEffects(cmdID, before, change.proj)...)
		change.effects = append(change.effects, taskTighteningEffects(cmdID, before, change.proj)...)
		return nil
	})
}

func (e *Engine) validateRollbackTarget(proj *domain.ThreadProjection, cmd domain.CheckpointRollbackCommand) (domain.Checkpoint, error) {
	if proj.Thread.ArchivedAt != nil {
		return domain.Checkpoint{}, ErrThreadArchived
	}
	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	return e.policy.ValidateRollbackEligibility(proj, cmd, adapter.Capabilities())
}

func (e *Engine) RollbackToCheckpoint(ctx context.Context, cmd domain.CheckpointRollbackCommand, opts ...RollbackOption) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	var cfg rollbackOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		if err := validateReceiptMatch(existing, domain.CmdCheckpointRollback, string(cmd.ThreadID)); err != nil {
			return domain.CommandReceipt{}, err
		}
		return existing, nil
	}

	preProj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}
	if _, err := e.validateRollbackTarget(&preProj, cmd); err != nil {
		return domain.CommandReceipt{}, err
	}
	if cmd.RestoreFiles && !cfg.force {
		isoRes, err := e.CheckRollbackIsolation(ctx, cmd.ThreadID, cfg.requireWorktree)
		if err != nil {
			return domain.CommandReceipt{}, err
		}
		if !isoRes.Isolated {
			return domain.CommandReceipt{}, isoRes.Err()
		}
	}

	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollback, func(change *threadChange) error {
		targetCP, err := e.validateRollbackTarget(change.proj, cmd)
		if err != nil {
			return err
		}
		scopeID := cmp.Or(cmd.ScopeID, targetCP.ScopeID)
		if err := change.emit(domain.EventCheckpointRollbackRequested, CheckpointRollbackRequestedPayload{
			RequestID:    cmd.CommandID,
			ScopeID:      scopeID,
			CheckpointID: targetCP.ID,
			RestoreFiles: cmd.RestoreFiles,
			RequestedAt:  change.now,
		}, nil, nil); err != nil {
			return err
		}
		if err := holdQueue(change); err != nil {
			return err
		}
		detail := ""
		if cfg.force {
			detail = "force"
		}
		cpID := targetCP.ID
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:         domain.EffectProviderThreadRollback,
			CheckpointID: &cpID,
			ScopeID:      &scopeID,
			RestoreFiles: cmd.RestoreFiles,
			Detail:       detail,
		})
		return nil
	})
}

func (e *Engine) resolveTargetRun(proj *domain.ThreadProjection, runID *domain.RunID) *domain.Run {
	if runID != nil {
		if run := findRun(proj, *runID); run != nil {
			return run
		}
	}
	return e.policy.ActiveRun(proj)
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
	if outcome.ModelSelection != nil {
		modelSel = *outcome.ModelSelection
	}
	modelSel.InstanceID = cmp.Or(modelSel.InstanceID, proj.Thread.ProviderInstanceID)
	change := &threadChange{proj: &proj, now: e.now()}
	if err := e.buildFollowUp(change, cmdID, queuedMessage{message: *msg, model: modelSel}); err != nil {
		return err
	}
	receipt := newThreadReceipt(cmdID, outcome.ThreadID, domain.CmdMessageDispatch, change.now)
	_, err = e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{proj},
		Effects:     change.effects,
	})
	return err
}

func (e *Engine) recordProviderSessionAttached(ctx context.Context, threadID domain.ThreadID, ps domain.ProviderSession) error {
	return e.updateThread(ctx, threadID, func(change *threadChange) error {
		return change.emit(domain.EventProviderSessionAttached, ps, nil, nil)
	})
}

func (e *Engine) bindRunProviderThread(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	attemptID domain.RunAttemptID,
	sessionID domain.ProviderSessionID,
	pt domain.ProviderThread,
) error {
	if pt.AppThreadID == nil {
		pt.AppThreadID = &threadID
	}
	return e.updateThread(ctx, threadID, func(change *threadChange) error {
		if err := change.emit(domain.EventProviderThreadUpdated, pt, &runID, nil); err != nil {
			return err
		}
		if run := findRun(change.proj, runID); run != nil {
			run.ProviderThreadID = &pt.ID
			if err := change.emit(domain.EventRunUpdated, *run, &runID, nil); err != nil {
				return err
			}
		}
		if attempt := findByID(change.proj.Attempts, attemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID }); attempt != nil {
			attempt.ProviderThreadID = pt.ID
			attempt.ProviderSessionID = &sessionID
			if pt.NativeThreadRef != nil {
				attempt.NativeThreadID = pt.NativeThreadRef.NativeID
			}
			return change.emit(domain.EventRunAttemptUpdated, *attempt, &runID, nil)
		}
		return nil
	})
}

func (e *Engine) handleCheckpointCaptureComplete(ctx context.Context, cmd domain.CheckpointCaptureCompleteCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointCaptureComplete, func(change *threadChange) error {
		if cmd.Scope != nil && !slices.ContainsFunc(change.proj.CheckpointScopes, func(sc domain.CheckpointScope) bool {
			return sc.ID == cmd.Scope.ID
		}) {
			if err := change.emit(domain.EventCheckpointScopeCreated, *cmd.Scope, nil, nil); err != nil {
				return err
			}
		}
		if err := change.emit(domain.EventCheckpointCaptured, cmd.Checkpoint, cmd.Checkpoint.RunID, nil); err != nil {
			return err
		}
		if cmd.Checkpoint.Status == domain.CheckpointStatusReady && cmd.Checkpoint.OrdinalWithinScope > 0 {
			cpID, scID := cmd.Checkpoint.ID, cmd.Checkpoint.ScopeID
			if err := change.emitItem(domain.TurnItem{
				ID:           domain.TurnItemID("cpitem_" + string(cpID)),
				Type:         domain.TurnItemCheckpoint,
				ThreadID:     cmd.ThreadID,
				RunID:        cmd.Checkpoint.RunID,
				Status:       domain.TurnItemStatusCompleted,
				CheckpointID: &cpID,
				ScopeID:      &scID,
				Files:        cmd.Checkpoint.Files,
				FilesTotal:   cmd.Checkpoint.FilesTotal,
				CompletedAt:  &change.now,
				UpdatedAt:    change.now,
			}); err != nil {
				return err
			}
		}
		if cmd.Checkpoint.RunID != nil {
			if run := findRun(change.proj, *cmd.Checkpoint.RunID); run != nil && run.Status == domain.RunStatusWaiting {
				cpID := cmd.Checkpoint.ID
				run.Status = domain.RunStatusCompleted
				run.CompletedAt = &change.now
				run.CheckpointID = &cpID
				if err := change.emit(domain.EventRunUpdated, *run, &run.ID, nil); err != nil {
					return err
				}
				queueFirstTitle(change)
				return e.promoteQueue(change)
			}
		}
		return nil
	})
}

func (e *Engine) handleCheckpointRollbackComplete(ctx context.Context, cmd domain.CheckpointRollbackCompleteCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollbackComplete, func(change *threadChange) error {
		targetCP := findCheckpoint(change.proj, cmd.CheckpointID)
		targetOrd := 0
		if targetCP != nil {
			targetOrd = targetCP.OrdinalWithinScope
			if targetCP.AppRunOrdinal != nil {
				targetOrd = *targetCP.AppRunOrdinal
			}
		}

		var rolledBackRuns []domain.RunID
		for _, r := range change.proj.Runs {
			if r.Ordinal > targetOrd && r.Status != domain.RunStatusRolledBack && !isQueued(r) {
				rolledBackRuns = append(rolledBackRuns, r.ID)
			}
		}
		var staleCPs []domain.CheckpointID
		for _, cp := range change.proj.Checkpoints {
			if targetCP != nil && cp.OrdinalWithinScope > targetCP.OrdinalWithinScope && cp.Status != domain.CheckpointStatusStale {
				staleCPs = append(staleCPs, cp.ID)
			}
		}

		if err := change.emit(domain.EventCheckpointRollbackCompleted, CheckpointRollbackCompletedPayload{
			RequestID:          cmd.RequestID,
			ScopeID:            cmd.ScopeID,
			CheckpointID:       cmd.CheckpointID,
			RestoredRef:        cmd.RestoredRef,
			RolledBackRunIDs:   rolledBackRuns,
			StaleCheckpointIDs: staleCPs,
		}, nil, nil); err != nil {
			return err
		}
		if err := restoreMergeBacks(change, rolledBackRuns); err != nil {
			return err
		}
		if err := retireConversationsHolding(change, rolledBackRuns, cmd.RewoundProviderThreadID); err != nil {
			return err
		}
		instanceID := change.proj.Thread.ProviderInstanceID
		switch {
		case cmd.RewoundProviderThreadID == nil:
			if err := e.rebuildConversation(change, instanceID, *change.proj); err != nil {
				return err
			}
		case pendingContext(change.proj) != nil:
			if err := e.rebuildPendingContext(change, instanceID, *change.proj); err != nil {
				return err
			}
		}
		return e.promoteQueue(change)
	})
}

func (e *Engine) handleCheckpointRollbackFail(ctx context.Context, cmd domain.CheckpointRollbackFailCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
		if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
			RequestID: cmd.RequestID,
			Message:   cmd.Message,
		}, nil, nil); err != nil {
			return err
		}
		return holdQueue(change)
	})
}

func (e *Engine) abandonRollback(change *threadChange, message string) error {
	requestID := change.proj.Thread.RollbackRequestID
	if requestID == nil {
		return nil
	}
	if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
		RequestID: *requestID,
		Message:   message,
	}, nil, nil); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	instanceID := change.proj.Thread.ProviderInstanceID
	if _, err := e.registry.MustGet(instanceID); err != nil {
		return retireConversation(change, instanceID)
	}
	return e.rebuildConversation(change, instanceID, *change.proj)
}

func (e *Engine) handleProviderSessionDetachCmd(ctx context.Context, cmd domain.ProviderSessionDetachCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdProviderSessionDetach, func(change *threadChange) error {
		return change.emit(domain.EventProviderSessionDetached, domain.ProviderSessionDetached{
			ProviderSessionID: cmd.ProviderSessionID,
			DetachedAt:        change.now,
			Reason:            cmd.Reason,
		}, nil, nil)
	})
}

func (e *Engine) handleRunOutputSubmit(ctx context.Context, cmd domain.RunOutputSubmitCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunOutputSubmit, func(change *threadChange) error {
		return change.emit(domain.EventRunOutputSubmitted, RunOutputSubmittedPayload{
			RunID: cmd.RunID,
			Output: domain.RunOutput{
				Value:       cmd.Value,
				SubmittedAt: change.now,
			},
		}, nil, nil)
	})
}

func nextRunOrdinal(proj *domain.ThreadProjection) int {
	maxOrd := 0
	for _, r := range proj.Runs {
		maxOrd = max(maxOrd, r.Ordinal)
	}
	return maxOrd + 1
}
