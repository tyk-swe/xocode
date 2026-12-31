package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/trace"
)

type EngineConfig struct {
	Store                       *store.Store
	Registry                    *provider.Registry
	Checkpoints                 *checkpoint.Store
	WorktreeCache               *checkpoint.WorktreeCheckoutCache
	WorkerCount                 int
	WorkerPollInterval          time.Duration
	DisableCheckpoints          bool
	MaxHandoffChars             int
	HandoffTokenCap             func() int
	CompactionConfig            func() config.CompactionConfig
	MaxBackgroundCompactions    int
	BackgroundCompactionTimeout time.Duration
	Clock                       func() time.Time
	StallTimeout                time.Duration
	ProviderSetupTimeout        time.Duration
	InterruptTimeout            time.Duration
	Attachments                 AttachmentRemover
	Tools                       ToolGateway
	TextGen                     TitleTextGenerator
	GlobalHooks                 func() []config.HookConfig
	SessionEnv                  SessionEnvResolver
	PermissionRules             PermissionRuleManager
	MaxRuntimeMode              domain.RuntimeMode
	TraceRecorder               trace.Recorder
}

type Engine struct {
	Projects    Projects
	Threads     Threads
	Runs        Runs
	Transfers   Transfers
	Workspaces  Workspaces
	Checkpoints Checkpoints
	Delegation  Delegation
	Runtime     Runtime

	*commandExecutor

	sessions     *SessionManager
	worker       *EffectWorker
	pacer        *delegationPacer
	bgCompaction *backgroundCompactionCoordinator
	stallTimeout time.Duration

	health context.Context
	fail   context.CancelCauseFunc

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
	setupTimeout := cmp.Or(cfg.ProviderSetupTimeout, defaultProviderSetupTimeout)
	interruptTimeout := cmp.Or(cfg.InterruptTimeout, defaultInterruptTimeout)
	e := &Engine{
		commandExecutor: &commandExecutor{
			store:         cfg.Store,
			sink:          NewEventSink(cfg.Store),
			clock:         clock,
			policy:        CommandPolicy{MaxRuntimeMode: cfg.MaxRuntimeMode},
			worktreeCache: cfg.WorktreeCache,
			threadLocks:   make(map[domain.ThreadID]*sync.Mutex),
			streamCache:   make(map[domain.ThreadID]domain.ThreadProjection),
		},
		health:       health,
		fail:         fail,
		stallTimeout: cmp.Or(cfg.StallTimeout, defaultStallTimeout),
		ctx:          ctx,
		cancel:       cancel,
	}
	e.sessions = newSessionManager(e, cfg.Tools, cfg.SessionEnv)
	e.worker = newEffectWorker(e, cfg.WorkerCount, cfg.WorkerPollInterval, cfg.TraceRecorder)
	e.pacer = newDelegationPacer(cfg.Registry, defaultPacerConfig(), e.worker.ExpediteThread)
	e.worker.pacer = e.pacer
	e.bgCompaction = newBackgroundCompactionCoordinator(
		cfg.Registry,
		func(ctx context.Context, proj domain.ThreadProjection) (string, error) {
			return e.Workspaces.resolveThreadCwd(ctx, proj)
		},
		cfg.SessionEnv,
		cfg.CompactionConfig,
		e.engineContext,
		clock,
		cfg.MaxBackgroundCompactions,
		cfg.BackgroundCompactionTimeout,
	)
	leases := newWorkspaceLeases(e.worker.Wake)
	e.Projects = Projects{
		commandExecutor: e.commandExecutor,
	}
	e.Threads = Threads{
		commandExecutor: e.commandExecutor,
		health:          e.health,
		registry:        cfg.Registry,
		sessions:        e.sessions,
		pacer:           e.pacer,
		textGen:         cfg.TextGen,
	}
	e.Runs = Runs{
		commandExecutor:          e.commandExecutor,
		checkpointsService:       &e.Checkpoints,
		dispatch:                 e.Dispatch,
		runtimeService:           &e.Runtime,
		threadsService:           &e.Threads,
		transfersService:         &e.Transfers,
		workspacesService:        &e.Workspaces,
		interruptTimeout:         interruptTimeout,
		leases:                   leases,
		pacer:                    e.pacer,
		recordPersistenceFailure: e.recordPersistenceFailure,
		registry:                 cfg.Registry,
		sessions:                 e.sessions,
		bgCompaction:             e.bgCompaction,
		setupTimeout:             setupTimeout,
		worker:                   e.worker,
	}
	e.Transfers = Transfers{
		commandExecutor:   e.commandExecutor,
		threadsService:    &e.Threads,
		workspacesService: &e.Workspaces,
		maxHandoffChars:   maxHandoff,
		handoffTokenCap:   cfg.HandoffTokenCap,
		registry:          cfg.Registry,
		sessions:          e.sessions,
	}
	e.Workspaces = Workspaces{
		commandExecutor: e.commandExecutor,
		runsService:     &e.Runs,
		threadsService:  &e.Threads,
		attachments:     cfg.Attachments,
		checkpoints:     cpStore,
		handoffActive:   make(map[domain.ThreadID]bool),
		bgProcesses:     make(map[domain.ThreadID][]*trackedScriptProcess),
		worker:          e.worker,
	}
	e.Checkpoints = Checkpoints{
		commandExecutor:    e.commandExecutor,
		dispatch:           e.Dispatch,
		runtimeService:     &e.Runtime,
		threadsService:     &e.Threads,
		transfersService:   &e.Transfers,
		workspacesService:  &e.Workspaces,
		checkpoints:        cpStore,
		disableCheckpoints: cfg.DisableCheckpoints,
		leases:             leases,
		maxHandoffChars:    maxHandoff,
		handoffTokenCap:    cfg.HandoffTokenCap,
		registry:           cfg.Registry,
		sessions:           e.sessions,
		setupTimeout:       setupTimeout,
	}
	e.Delegation = Delegation{
		commandExecutor:   e.commandExecutor,
		runsService:       &e.Runs,
		runtimeService:    &e.Runtime,
		threadsService:    &e.Threads,
		workspacesService: &e.Workspaces,
		recoveredAtTime:   e.recoveredAtTime,
		registry:          cfg.Registry,
		sessions:          e.sessions,
	}
	e.Runtime = Runtime{
		commandExecutor:    e.commandExecutor,
		dispatch:           e.Dispatch,
		runsService:        &e.Runs,
		threadsService:     &e.Threads,
		transfersService:   &e.Transfers,
		workspacesService:  &e.Workspaces,
		checkpoints:        cpStore,
		disableCheckpoints: cfg.DisableCheckpoints,
		globalHooks:        cfg.GlobalHooks,
		repoHookCache:      make(map[domain.ProjectID]repoHookCacheEntry),
		interruptTimeout:   interruptTimeout,
		registry:           cfg.Registry,
		secretWaiters:      make(map[domain.RuntimeRequestID]chan SecretResponse),
		approvalWaiters:    make(map[domain.RuntimeRequestID]chan ToolApprovalResponse),
		sessions:           e.sessions,
		pacer:              e.pacer,
		bgCompaction:       e.bgCompaction,
		setupTimeout:       setupTimeout,
		permissionRules:    cfg.PermissionRules,
	}
	e.commandExecutor.cancelStart = e.worker.CancelInFlightStart
	e.commandExecutor.respondSecret = e.Runtime.RespondSecretRequest
	e.commandExecutor.respondApproval = e.Runtime.RespondToolApproval
	e.commandExecutor.invalidateCompaction = e.bgCompaction.Invalidate
	e.sink.SetWakeCallback(e.worker.Wake)
	return e, nil
}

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

func (e *Engine) HasActiveProvider(id domain.ProviderInstanceID, driver domain.ProviderDriverKind) bool {
	if e == nil || e.sessions == nil {
		return false
	}
	return e.sessions.HasActiveProvider(id, driver)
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
	e.bgCompaction.Close()
	e.Workspaces.stopAllBackgroundProcesses()
	e.sessions.CloseAll(ctx)
	if cancel != nil {
		cancel()
	}
	e.sink.Close()
	e.clearCachedProjections()
	return nil
}

func (e *Engine) Subscribe(threadID domain.ThreadID) *Subscription { return e.sink.Subscribe(threadID) }
func (e *Engine) SubscribeAll() *Subscription                      { return e.sink.SubscribeAll() }
func (e *Engine) SubscribeProjections() *Subscription {
	return e.sink.subscribe("", committedProjections)
}
func (e *Engine) SubscribeDeltas() *Subscription {
	return e.sink.subscribe("", committedDeltas)
}

func (e *Engine) ProjectVersion() int64 { return e.sink.ProjectVersion() }

func (e *Engine) recordPersistenceFailure(err error) {
	e.fail(fmt.Errorf("%w: %w", ErrPersistence, err))
}

func (e *Engine) Dispatch(ctx context.Context, cmd domain.Command) (domain.CommandReceipt, error) {
	switch c := cmd.(type) {
	case domain.ThreadCreateCommand:
		result, err := e.Threads.createThread(ctx, CreateThreadInput{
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
		return result.receipt, err
	case domain.ThreadMetadataUpdateCommand:
		return e.Threads.updateThreadMetadata(ctx, c)
	case domain.ThreadTagsUpdateCommand:
		return e.Threads.updateThreadTags(ctx, c)
	case domain.ThreadTitleRegenerateCommand:
		return e.Threads.regenerateThreadTitle(ctx, c)
	case domain.ThreadWorkspaceMoveCommand:
		return e.Workspaces.moveThreadWorkspace(ctx, c)
	case domain.ThreadPinSetCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadPinSet)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadPinSet)
	case domain.ThreadOrderSetCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadOrderSet)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadOrderSet)
	case domain.ThreadSettleSetCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadSettleSet)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadSettleSet)
	case domain.ThreadAutoSettleSetCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadAutoSettleSet)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadAutoSettleSet)
	case domain.ThreadAutoSettleCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadAutoSettle)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadAutoSettle)
	case domain.ThreadGoalUpdateCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadGoalUpdate)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadGoalUpdate)
	case domain.ThreadAdditionalDirsSetCommand:
		return e.Threads.setAdditionalDirs(ctx, c)
	case domain.ThreadReadMarkCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdThreadReadMark)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideThreadReadMark)
	case domain.ThreadArchiveCommand:
		return e.Threads.archiveThread(ctx, c)
	case domain.ThreadUnarchiveCommand:
		return e.Threads.unarchiveThread(ctx, c)
	case domain.ThreadDeleteCommand:
		return e.Threads.deleteThread(ctx, c)
	case domain.ThreadModesSetCommand:
		return e.Runtime.updateRuntimePolicy(ctx, runtimePolicyUpdate{
			CommandID:       c.CommandID,
			ThreadID:        c.ThreadID,
			RuntimeMode:     &c.RuntimeMode,
			InteractionMode: &c.InteractionMode,
		})
	case domain.ThreadRuntimeModeSetCommand:
		return e.Runtime.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, RuntimeMode: &c.RuntimeMode})
	case domain.ThreadInteractionModeSetCommand:
		return e.Runtime.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, InteractionMode: &c.InteractionMode})
	case domain.ThreadModelSelectionSetCommand:
		return e.Runtime.updateRuntimePolicy(ctx, runtimePolicyUpdate{CommandID: c.CommandID, ThreadID: c.ThreadID, ModelSelection: &c.ModelSelection})
	case domain.ThreadStopCommand:
		return e.Runs.stopThread(ctx, c)
	case domain.ThreadSessionRestartCommand:
		return e.Threads.restartThreadSession(ctx, c)
	case domain.ThreadResumeCancelCommand:
		return e.Runs.cancelResume(ctx, c)
	case domain.ThreadMergeBackCommand:
		res, err := e.Transfers.MergeBackThread(ctx, c)
		return res.Receipt, err
	case domain.ThreadForkCommand:
		res, err := e.Transfers.ForkThread(ctx, c)
		return res.Receipt, err
	case domain.ProviderSwitchCommand:
		res, err := e.Transfers.SwitchProvider(ctx, c)
		return res.Receipt, err
	case domain.MessageDispatchCommand:
		res, err := e.Runs.SendMessage(ctx, c)
		return res.Receipt, err
	case domain.RunInterruptCommand:
		return e.Runs.interruptTurn(ctx, c)
	case domain.RunForceStopCommand:
		return e.Runs.forceStopRun(ctx, c)
	case domain.QueuedRunCancelCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdQueuedRunCancel)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideQueuedRunCancel)
	case domain.QueuedRunEditCommand:
		return e.Runs.editQueuedRun(ctx, c)
	case domain.QueuedRunPromoteToSteerCommand:
		return e.Runs.promoteQueuedRunToSteer(ctx, c)
	case domain.QueueResumeCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdQueueResume)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideQueueResume)
	case domain.PreparedRunRetryCommand:
		return e.Workspaces.retryPreparedRun(ctx, c)
	case domain.QueuedRunStartCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdQueuedRunStart)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideQueuedRunStart)
	case domain.QueuedRunReorderCommand:
		c.BaseCommand = normalizedBase(c.BaseCommand, domain.CmdQueuedRunReorder)
		return applyDecision(ctx, e.commandExecutor, c, e.policy.DecideQueuedRunReorder)
	case domain.RuntimeRequestRespondCommand:
		return e.Runtime.respondRuntimeRequest(ctx, c)
	case domain.CheckpointRollbackCommand:
		return e.Checkpoints.RollbackToCheckpoint(ctx, c)
	case domain.CheckpointCaptureCompleteCommand:
		return e.Checkpoints.handleCheckpointCaptureComplete(ctx, c)
	case domain.CheckpointRollbackCompleteCommand:
		return e.Checkpoints.handleCheckpointRollbackComplete(ctx, c)
	case domain.CheckpointRollbackFailCommand:
		return e.Checkpoints.handleCheckpointRollbackFail(ctx, c)
	case domain.CheckpointRedoCommand:
		return e.Checkpoints.RedoRollback(ctx, c)
	case domain.CheckpointRedoCompleteCommand:
		return e.Checkpoints.handleCheckpointRedoComplete(ctx, c)
	case domain.CheckpointRedoFailCommand:
		return e.Checkpoints.handleCheckpointRedoFail(ctx, c)
	case domain.DelegatedTaskRequestCommand:
		res, err := e.Delegation.SpawnSubagent(ctx, c)
		return res.Receipt, err
	case domain.DelegatedTaskCompleteCommand:
		return e.Delegation.completeDelegatedTask(ctx, c)
	case domain.DelegatedTaskWakePolicyCommand:
		return e.Delegation.setTaskCompletionWake(ctx, c)
	case domain.DelegatedTaskAcknowledgeCommand:
		return e.Delegation.acknowledgeTaskCompletion(ctx, c)
	case domain.DelegatedTaskDisposeCommand:
		return e.Delegation.disposeTaskCompletion(ctx, c)
	case domain.SubagentStopCommand:
		return e.Delegation.stopSubagent(ctx, c)
	case domain.ProviderSessionDetachCommand:
		return e.Runtime.handleProviderSessionDetachCmd(ctx, c)
	case domain.ProviderTurnFailedCommand:
		return e.Runs.handleProviderTurnFailedCmd(ctx, c)
	case domain.RunOutputSubmitCommand:
		return e.Runs.handleRunOutputSubmit(ctx, c)
	default:
		return domain.CommandReceipt{}, fmt.Errorf("%w: unsupported command type %q", ErrCommandRejected, cmd.GetType())
	}
}
