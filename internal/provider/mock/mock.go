package mock

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// ToolCallScript describes a deterministic tool call emitted during a mock turn.
type ToolCallScript struct {
	ItemID       domain.TurnItemID
	Type         domain.TurnItemType // defaults to TurnItemCommandExecution
	ToolName     string
	Command      string
	OutputChunks []string
	ExitCode     int
	FileName     string
	DiffStr      string
}

// ApprovalScript pauses the mock turn until RespondToRuntimeRequest is received.
type ApprovalScript struct {
	RequestID  domain.RuntimeRequestID
	ToolItemID *domain.TurnItemID
	Kind       domain.RequestKind
	Prompt     string
	Reason     string
	Options    []domain.ApprovalOption
}

// QuestionScript pauses the mock turn until RespondToRuntimeRequest provides answers.
type QuestionScript struct {
	RequestID domain.RuntimeRequestID
	Questions []domain.UserInputQuestion
}

// TurnScript configures the exact deterministic event sequence for one StartTurn call.
type TurnScript struct {
	StartTurnErr     error
	ReasoningDeltas  []string
	TextDeltas       []string
	ToolCalls        []ToolCallScript
	Approval         *ApprovalScript
	Question         *QuestionScript
	ProposedPlan     string
	TodoSteps        []domain.PlanStep
	TokenUsage       *domain.TokenUsage
	DelayPerStep     time.Duration
	WaitForInterrupt bool
	WaitForSteer     bool
	FailWith         *domain.ProviderFailure
	SimulateExitCode *int
	DropPromptOnFail bool
	DropSession      bool
	BackgroundWork   bool
}

// RecordedResponse captures a runtime-request response received by a mock session.
type RecordedResponse struct {
	RequestID domain.RuntimeRequestID
	Decision  *domain.ApprovalDecision
	Feedback  string
	Answers   domain.UserInputAnswers
}

// Adapter is a deterministic, thread-safe ProviderAdapter for unit & V2 scenario tests.
type Adapter struct {
	mu           sync.Mutex
	instanceID   domain.ProviderInstanceID
	driver       domain.ProviderDriverKind
	displayName  string
	capabilities domain.ProviderCapabilities
	probeResult  *provider.ProbeResult

	scripts       []TurnScript
	defaultScript TurnScript

	sessions   []*Session
	startCalls []provider.StartTurnInput
	steerCalls []provider.SteerTurnInput
	interrupts []provider.InterruptTurnInput
	responses  []RecordedResponse
	forks      []provider.ForkThreadInput
	rollbacks  []provider.RollbackThreadInput

	respondErr    error
	interruptHook func(context.Context) error
	openHook      func(context.Context) error
	rollbackHook  func(context.Context) error
	resumeHook    func(context.Context) error

	livePermissions bool
	permissionErr   error
	appliedPolicies []provider.RuntimePolicy
	toolServers     map[domain.ThreadID]provider.ToolServer
}

func (a *Adapter) ToolServer(threadID domain.ThreadID) (provider.ToolServer, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tools, offered := a.toolServers[threadID]
	return tools, offered
}

func (a *Adapter) offerTools(threadID domain.ThreadID, tools *provider.ToolServer) {
	if tools == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.toolServers == nil {
		a.toolServers = map[domain.ThreadID]provider.ToolServer{}
	}
	a.toolServers[threadID] = *tools
}

// DefaultCapabilities returns full Orchestrator V2 capabilities for the mock adapter.
func DefaultCapabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsMultipleProviderThreadsPerSession: true,
			SupportsModelSwitchInSession:              true,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        true,
			PendingRequestsSurviveRestart:             false,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:      true,
			CanReadThreadSnapshot:     true,
			CanRollbackThread:         true,
			CanForkThread:             true,
			CanForkFromTurn:           true,
			CanForkWhileSourceRunning: true,
			CanForkFromSubagentThread: true,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                true,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               true,
			SupportsActiveSteering:             true,
			ActiveSteeringAcceptsAttachments:   true,
			SupportsSteeringByInterruptRestart: true,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     true,
			StreamsPlanText:       true,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs:           true,
			EmitsToolStarted:             true,
			EmitsToolCompleted:           true,
			EmitsToolOutput:              true,
			SupportsMCPTools:             true,
			SupportsDynamicToolCallbacks: true,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:       true,
			SupportsFileReadApproval:      true,
			SupportsFileChangeApproval:    true,
			SupportsApplyPatchApproval:    true,
			ApprovalsHaveNativeRequestIDs: true,
			ApprovalCallbacksAreLiveOnly:  true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
			EmitsProposedPlan:           true,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       true,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        true,
			ExposesSubagentThreadIDs: true,
			EmitsSubagentLifecycle:   true,
			CanWaitForSubagents:      true,
			CanCloseSubagents:        true,
			CanForkSubagentThread:    true,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        true,
			AcceptsDeveloperContext:     true,
			AcceptsSyntheticUserContext: true,
			CanGenerateSummaries:        true,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			SupportsNestedCheckpointScopes:  true,
			ProviderCanRollbackConversation: true,
			ProviderRollbackReturnsSnapshot: true,
			ProviderCanReadConversationSnap: true,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefStrong,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement: domain.RuntimePolicyNative,
			SupportedRuntimeModes: []domain.RuntimeMode{
				domain.RuntimeModeApprovalRequired,
				domain.RuntimeModeAutoAcceptEdits,
				domain.RuntimeModeAuto,
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
				domain.InteractionModePlan,
			},
		},
	}
}

// Option customizes a MockAdapter at construction time.
type Option func(*Adapter)

func WithInstanceID(id domain.ProviderInstanceID) Option {
	return func(a *Adapter) { a.instanceID = id }
}

func WithDriver(driver domain.ProviderDriverKind) Option {
	return func(a *Adapter) { a.driver = driver }
}

func WithDisplayName(name string) Option {
	return func(a *Adapter) { a.displayName = name }
}

func WithCapabilities(caps domain.ProviderCapabilities) Option {
	return func(a *Adapter) { a.capabilities = caps }
}

func WithDefaultScript(script TurnScript) Option {
	return func(a *Adapter) { a.defaultScript = script }
}

func WithScripts(scripts ...TurnScript) Option {
	return func(a *Adapter) { a.scripts = append(a.scripts, scripts...) }
}

func WithRespondError(err error) Option {
	return func(a *Adapter) { a.respondErr = err }
}

func WithInterruptHook(hook func(context.Context) error) Option {
	return func(a *Adapter) { a.interruptHook = hook }
}

func WithOpenHook(hook func(context.Context) error) Option {
	return func(a *Adapter) { a.openHook = hook }
}

func WithRollbackHook(hook func(context.Context) error) Option {
	return func(a *Adapter) { a.rollbackHook = hook }
}

func WithResumeHook(hook func(context.Context) error) Option {
	return func(a *Adapter) { a.resumeHook = hook }
}

func WithLivePermissions(err error) Option {
	return func(a *Adapter) {
		a.livePermissions, a.permissionErr = true, err
	}
}

func (a *Adapter) AppliedPolicies() []provider.RuntimePolicy {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.appliedPolicies)
}

type liveSession struct{ *Session }

func (s liveSession) ApplyRuntimePolicy(_ context.Context, policy provider.RuntimePolicy) error {
	s.adapter.mu.Lock()
	defer s.adapter.mu.Unlock()
	s.adapter.appliedPolicies = append(s.adapter.appliedPolicies, policy)
	return s.adapter.permissionErr
}

func WithProbeResult(res provider.ProbeResult) Option {
	return func(a *Adapter) { a.probeResult = &res }
}

// New creates a new deterministic MockAdapter.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		instanceID:   domain.DefaultInstanceIDForDriver(domain.DriverMock),
		driver:       domain.DriverMock,
		displayName:  "Mock Provider",
		capabilities: DefaultCapabilities(),
		defaultScript: TurnScript{
			TextDeltas: []string{"Hello ", "from ", "mock."},
		},
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID     { return a.instanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind         { return a.driver }
func (a *Adapter) DisplayName() string                       { return a.displayName }
func (a *Adapter) Capabilities() domain.ProviderCapabilities { return a.capabilities }

// EnqueueScript appends one or more scripted turn behaviors to the FIFO queue.
func (a *Adapter) EnqueueScript(scripts ...TurnScript) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scripts = append(a.scripts, scripts...)
}

func (a *Adapter) nextScript() TurnScript {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.scripts) == 0 {
		return a.defaultScript
	}
	s := a.scripts[0]
	a.scripts = a.scripts[1:]
	return s
}

var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
)

func defaultMockOptions() []provider.ModelOptionDescriptor {
	return []provider.ModelOptionDescriptor{
		{
			ID:    "effort",
			Label: "Reasoning Effort",
			Kind:  provider.ModelOptionSelect,
			Role:  "reasoning",
			Choices: []provider.ModelOptionChoice{
				{ID: "low", Label: "Low"},
				{ID: "medium", Label: "Medium", IsDefault: true},
				{ID: "high", Label: "High"},
				{ID: "xhigh", Label: "Extra High"},
				{ID: "max", Label: "Max"},
			},
		},
		{
			ID:          "fastMode",
			Label:       "Fast Mode",
			Kind:        provider.ModelOptionBoolean,
			Role:        "speed",
			DefaultBool: false,
		},
	}
}

func (a *Adapter) Probe(_ context.Context) provider.ProbeResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.probeResult != nil {
		return *a.probeResult
	}
	return provider.ProbeResult{
		InstanceID:   a.instanceID,
		Driver:       a.driver,
		DisplayName:  a.displayName,
		Installed:    true,
		Available:    true,
		Version:      "mock-1.0.0",
		DefaultModel: "mock-model-1",
		Models: []provider.ModelInfo{
			{
				ID:                "mock-model-1",
				DisplayName:       "Mock Model 1",
				Description:       "Default deterministic mock model",
				ContextWindow:     200000,
				IsDefault:         true,
				SupportsReasoning: true,
				SupportsPlanMode:  true,
				Options:           defaultMockOptions(),
			},
			{
				ID:                "mock-model-2",
				DisplayName:       "Mock Model 2",
				Description:       "Secondary deterministic mock model",
				ContextWindow:     200000,
				SupportsReasoning: true,
				SupportsPlanMode:  true,
				Options:           defaultMockOptions(),
			},
		},
		Capabilities: a.capabilities,
	}
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	res := a.Probe(ctx)
	return provider.ModelCatalog{
		Models:       res.Models,
		DefaultModel: res.DefaultModel,
		Source:       "mock",
	}, nil
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if a.openHook != nil {
		if err := a.openHook(ctx); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	sessID := input.ProviderSessionID
	if sessID == "" {
		sessID = domain.NewProviderSessionID()
	}
	ps := domain.ProviderSession{
		ID:                 sessID,
		Driver:             a.driver,
		ProviderInstanceID: a.instanceID,
		Status:             domain.ProviderSessionReady,
		Cwd:                input.RuntimePolicy.Cwd,
		Model:              input.ModelSelection.Model,
		Capabilities:       a.capabilities,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s := &Session{
		adapter:         a,
		providerSession: ps,
		events:          make(chan provider.ProviderEvent, 256),
		threads:         make(map[domain.ProviderThreadID]*mockThreadState),
		pendingReqs:     make(map[domain.RuntimeRequestID]chan provider.RespondToRequestInput),
		interruptCh:     make(map[domain.ProviderTurnID]chan struct{}),
		latestTurns:     make(map[domain.ProviderThreadID]domain.ProviderTurnID),
		steerCh:         make(map[domain.ProviderTurnID]chan provider.SteerTurnInput),
		done:            make(chan struct{}),
		eventsClosed:    make(chan struct{}),
		threadID:        input.ThreadID,
	}

	a.mu.Lock()
	a.sessions = append(a.sessions, s)
	a.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            a.driver,
		ProviderSessionID: sessID,
		ThreadID:          input.ThreadID,
		Timestamp:         now,
		ProviderSession:   &ps,
	})
	if a.livePermissions {
		return liveSession{s}, nil
	}
	return s, nil
}

// Inspection helpers for assertions in tests.
func (a *Adapter) StartCalls() []provider.StartTurnInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]provider.StartTurnInput(nil), a.startCalls...)
}

func (a *Adapter) SteerCalls() []provider.SteerTurnInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]provider.SteerTurnInput(nil), a.steerCalls...)
}

func (a *Adapter) InterruptCalls() []provider.InterruptTurnInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]provider.InterruptTurnInput(nil), a.interrupts...)
}

func (a *Adapter) Responses() []RecordedResponse {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]RecordedResponse(nil), a.responses...)
}

func (a *Adapter) ForkCalls() []provider.ForkThreadInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]provider.ForkThreadInput(nil), a.forks...)
}

func (a *Adapter) RollbackCalls() []provider.RollbackThreadInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]provider.RollbackThreadInput(nil), a.rollbacks...)
}

type mockThreadState struct {
	thread   domain.ProviderThread
	messages []domain.ConversationMessage
	turns    []domain.ProviderTurn
}

// Session implements provider.SessionHandle for MockAdapter.
type Session struct {
	adapter         *Adapter
	mu              sync.Mutex
	emitMu          sync.RWMutex
	providerSession domain.ProviderSession
	events          chan provider.ProviderEvent
	threads         map[domain.ProviderThreadID]*mockThreadState
	pendingReqs     map[domain.RuntimeRequestID]chan provider.RespondToRequestInput
	interruptCh     map[domain.ProviderTurnID]chan struct{}
	latestTurns     map[domain.ProviderThreadID]domain.ProviderTurnID
	steerCh         map[domain.ProviderTurnID]chan provider.SteerTurnInput
	threadID        domain.ThreadID
	closed          atomic.Bool
	exitReported    atomic.Bool
	closeOnce       sync.Once
	done            chan struct{}
	eventsClosed    chan struct{}
	wg              sync.WaitGroup
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.providerSession.ID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.instanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return s.adapter.driver }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSession
}

func (s *Session) emit(ev provider.ProviderEvent) {
	s.emitMu.RLock()
	defer s.emitMu.RUnlock()
	if s.closed.Load() {
		return
	}
	select {
	case s.events <- ev:
	case <-s.done:
	}
}

func (s *Session) EnsureThread(_ context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.adapter.offerTools(input.ThreadID, input.Tools)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	now := time.Now().UTC()
	ptID := domain.NewProviderThreadID()
	sessID := s.providerSession.ID
	appTID := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 ptID,
		Driver:             s.adapter.driver,
		ProviderInstanceID: s.adapter.instanceID,
		ProviderSessionID:  &sessID,
		AppThreadID:        &appTID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   s.adapter.driver,
			NativeID: "native-" + string(ptID),
			Strength: domain.NativeRefStrong,
		},
		Status:    domain.ProviderThreadIdle,
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.threads[ptID] = &mockThreadState{thread: pt}
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if hook := s.adapter.resumeHook; hook != nil {
		if err := hook(ctx); err != nil {
			return domain.ProviderThread{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	pt := input.ProviderThread
	if pt.AppThreadID != nil {
		s.adapter.offerTools(*pt.AppThreadID, input.Tools)
	}
	sessID := s.providerSession.ID
	pt.ProviderSessionID = &sessID
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	if state, ok := s.threads[pt.ID]; ok {
		state.thread = pt
	} else {
		s.threads[pt.ID] = &mockThreadState{thread: pt}
	}
	return pt, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	s.mu.Unlock()

	s.adapter.mu.Lock()
	s.adapter.startCalls = append(s.adapter.startCalls, input)
	s.adapter.mu.Unlock()

	script := s.adapter.nextScript()
	if script.StartTurnErr != nil {
		return script.StartTurnErr
	}

	turnID := domain.NewProviderTurnID()
	ptID := input.ProviderThread.ID

	intCh := make(chan struct{})
	strCh := make(chan provider.SteerTurnInput, 4)
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	if _, ok := s.threads[ptID]; !ok {
		s.threads[ptID] = &mockThreadState{thread: input.ProviderThread}
	}
	s.interruptCh[turnID] = intCh
	s.latestTurns[ptID] = turnID
	s.steerCh[turnID] = strCh
	s.wg.Add(1)
	s.mu.Unlock()

	go s.runTurn(input, turnID, script, intCh, strCh)
	return nil
}

func (s *Session) runTurn(
	input provider.StartTurnInput,
	turnID domain.ProviderTurnID,
	script TurnScript,
	intCh chan struct{},
	strCh chan provider.SteerTurnInput,
) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.interruptCh, turnID)
		delete(s.steerCh, turnID)
		s.mu.Unlock()
	}()

	now := time.Now().UTC()
	ptID := input.ProviderThread.ID
	runID := input.RunID
	attemptID := input.AttemptID

	pturn := domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: ptID,
		NodeID:           input.RootNodeID,
		RunAttemptID:     &attemptID,
		NativeTurnRef: &domain.ProviderRef{
			Driver:   s.adapter.driver,
			NativeID: "native-" + string(turnID),
			Strength: domain.NativeRefStrong,
		},
		Ordinal:   input.ProviderTurnOrdinal,
		Status:    domain.ProviderTurnRunning,
		Model:     input.ModelSelection.Model,
		StartedAt: &now,
	}

	s.mu.Lock()
	if ts, ok := s.threads[ptID]; ok {
		ts.messages = append(ts.messages, domain.ConversationMessage{
			ID:             input.Message.MessageID,
			ThreadID:       input.ThreadID,
			RunID:          &runID,
			Role:           domain.MessageRoleUser,
			Text:           input.Message.Text,
			CreatedBy:      input.Message.CreatedBy,
			CreationSource: input.Message.CreationSource,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
		ts.turns = append(ts.turns, pturn)
	}
	s.mu.Unlock()

	// Emit turn.started (copy value so later in-place updates to pturn never race with readers)
	ptStart := pturn
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnStarted,
		Driver:            s.adapter.driver,
		ProviderSessionID: s.providerSession.ID,
		ThreadID:          input.ThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		RunOrdinal:        input.RunOrdinal,
		Timestamp:         now,
		ProviderTurn:      &ptStart,
	})

	checkInterrupted := func() bool {
		select {
		case <-intCh:
			return true
		case <-s.done:
			return true
		default:
			return false
		}
	}

	sleepStep := func() bool {
		if script.DelayPerStep <= 0 {
			return !checkInterrupted()
		}
		t := time.NewTimer(script.DelayPerStep)
		defer t.Stop()
		select {
		case <-t.C:
			return true
		case <-intCh:
			return false
		case <-s.done:
			return false
		}
	}

	emitInterrupted := func() {
		doneAt := time.Now().UTC()
		ptInt := pturn
		ptInt.Status = domain.ProviderTurnInterrupted
		ptInt.CompletedAt = &doneAt
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnTerminal,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			RunOrdinal:        input.RunOrdinal,
			TerminalStatus:    domain.RunStatusInterrupted,
			Reason:            "Stopped by user",
			ThreadDisposition: provider.ThreadDispositionReusable,
			Timestamp:         doneAt,
			ProviderTurn:      &ptInt,
		})
	}

	// Optional abrupt process exit simulation (crash / unexpected exit).
	if script.DropSession {
		s.exitReported.Store(true)
		s.closeInternal()
		return
	}
	if script.SimulateExitCode != nil {
		code := *script.SimulateExitCode
		s.exitReported.Store(true)
		s.emit(provider.ProviderEvent{
			Type:              provider.EventSessionExited,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			ExitCode:          &code,
			Reason:            fmt.Sprintf("mock process exited with code %d", code),
			Timestamp:         time.Now().UTC(),
		})
		s.closeInternal()
		return
	}

	// Emit reasoning deltas
	if len(script.ReasoningDeltas) > 0 {
		reasonItemID := domain.NewTurnItemID()
		var full string
		for _, delta := range script.ReasoningDeltas {
			if !sleepStep() {
				emitInterrupted()
				return
			}
			full += delta
			s.emit(provider.ProviderEvent{
				Type:              provider.EventReasoningDelta,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				ItemID:            &reasonItemID,
				Delta:             delta,
				Timestamp:         time.Now().UTC(),
			})
		}
		doneAt := time.Now().UTC()
		item := domain.TurnItem{
			ID:               reasonItemID,
			Type:             domain.TurnItemReasoning,
			ThreadID:         input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Status:           domain.TurnItemStatusCompleted,
			Text:             full,
			StartedAt:        &now,
			CompletedAt:      &doneAt,
			UpdatedAt:        doneAt,
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			TurnItem:          &item,
			Timestamp:         doneAt,
		})
	}

	// Emit approval request if scripted
	if script.Approval != nil {
		reqID := script.Approval.RequestID
		if reqID == "" {
			reqID = domain.NewRuntimeRequestID()
		}
		respCh := make(chan provider.RespondToRequestInput, 1)
		s.mu.Lock()
		s.pendingReqs[reqID] = respCh
		s.mu.Unlock()

		kind := script.Approval.Kind
		if kind == "" {
			kind = domain.RequestKindCommand
		}
		sessID := s.providerSession.ID
		req := domain.RuntimeRequest{
			ID:             reqID,
			ThreadID:       input.ThreadID,
			RunID:          &runID,
			NodeID:         input.RootNodeID,
			ProviderTurnID: &turnID,
			ToolItemID:     script.Approval.ToolItemID,
			Kind:           kind,
			Status:         domain.RuntimeRequestPending,
			Prompt:         script.Approval.Prompt,
			Reason:         script.Approval.Reason,
			Options:        script.Approval.Options,
			ResponseCapability: domain.RuntimeRequestResponseCapability{
				Type:              "live",
				ProviderSessionID: &sessID,
				SupportsFeedback:  true,
			},
			CreatedAt: time.Now().UTC(),
		}
		reqPending := req
		s.emit(provider.ProviderEvent{
			Type:              provider.EventRuntimeRequestUpdate,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			RuntimeRequest:    &reqPending,
			Timestamp:         req.CreatedAt,
		})

		select {
		case resp := <-respCh:
			resolvedAt := time.Now().UTC()
			reqResolved := req
			reqResolved.Status = domain.RuntimeRequestResolved
			reqResolved.Decision = resp.Decision
			reqResolved.Feedback = resp.Feedback
			reqResolved.ResolvedAt = &resolvedAt
			s.emit(provider.ProviderEvent{
				Type:              provider.EventRuntimeRequestUpdate,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				RuntimeRequest:    &reqResolved,
				Timestamp:         resolvedAt,
			})
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}

	// Emit structured question request if scripted
	if script.Question != nil {
		reqID := script.Question.RequestID
		if reqID == "" {
			reqID = domain.NewRuntimeRequestID()
		}
		respCh := make(chan provider.RespondToRequestInput, 1)
		s.mu.Lock()
		s.pendingReqs[reqID] = respCh
		s.mu.Unlock()

		sessID := s.providerSession.ID
		req := domain.RuntimeRequest{
			ID:             reqID,
			ThreadID:       input.ThreadID,
			RunID:          &runID,
			NodeID:         input.RootNodeID,
			ProviderTurnID: &turnID,
			Kind:           domain.RequestKindUserInput,
			Status:         domain.RuntimeRequestPending,
			Questions:      script.Question.Questions,
			ResponseCapability: domain.RuntimeRequestResponseCapability{
				Type:              "live",
				ProviderSessionID: &sessID,
				SupportsFeedback:  true,
			},
			CreatedAt: time.Now().UTC(),
		}
		qPending := req
		s.emit(provider.ProviderEvent{
			Type:              provider.EventRuntimeRequestUpdate,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			RuntimeRequest:    &qPending,
			Timestamp:         req.CreatedAt,
		})

		select {
		case resp := <-respCh:
			resolvedAt := time.Now().UTC()
			qResolved := req
			qResolved.Status = domain.RuntimeRequestResolved
			qResolved.Answers = resp.Answers
			qResolved.ResolvedAt = &resolvedAt
			s.emit(provider.ProviderEvent{
				Type:              provider.EventRuntimeRequestUpdate,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				RuntimeRequest:    &qResolved,
				Timestamp:         resolvedAt,
			})
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}

	// Emit tool calls if scripted
	for _, tc := range script.ToolCalls {
		if !sleepStep() {
			emitInterrupted()
			return
		}
		itemID := cmp.Or(tc.ItemID, domain.NewTurnItemID())
		itemType := tc.Type
		if itemType == "" {
			itemType = domain.TurnItemCommandExecution
		}
		startedAt := time.Now().UTC()
		runningItem := domain.TurnItem{
			ID:               itemID,
			Type:             itemType,
			ThreadID:         input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Status:           domain.TurnItemStatusRunning,
			ToolName:         tc.ToolName,
			Command:          tc.Command,
			FileName:         tc.FileName,
			DiffStr:          tc.DiffStr,
			StartedAt:        &startedAt,
			UpdatedAt:        startedAt,
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			TurnItem:          &runningItem,
			Timestamp:         startedAt,
		})

		var out string
		for _, chunk := range tc.OutputChunks {
			if !sleepStep() {
				emitInterrupted()
				return
			}
			out += chunk
			s.emit(provider.ProviderEvent{
				Type:              provider.EventCommandOutputDelta,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				ItemID:            &itemID,
				Delta:             chunk,
				Timestamp:         time.Now().UTC(),
			})
		}
		doneAt := time.Now().UTC()
		exitCode := tc.ExitCode
		completedItem := runningItem
		completedItem.Status = domain.TurnItemStatusCompleted
		if exitCode != 0 {
			completedItem.Status = domain.TurnItemStatusFailed
		}
		completedItem.Output = out
		completedItem.ExitCode = &exitCode
		completedItem.CompletedAt = &doneAt
		completedItem.UpdatedAt = doneAt
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			TurnItem:          &completedItem,
			Timestamp:         doneAt,
		})
	}

	// Emit plan artifact if scripted
	if script.ProposedPlan != "" {
		plan := domain.PlanArtifact{
			ID:       domain.NewPlanID(),
			ThreadID: input.ThreadID,
			RunID:    &runID,
			NodeID:   input.RootNodeID,
			Kind:     domain.PlanKindProposedPlan,
			Status:   domain.PlanStatusDraft,
			Markdown: script.ProposedPlan,
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventPlanUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Plan:              &plan,
			Timestamp:         time.Now().UTC(),
		})
	}
	if len(script.TodoSteps) > 0 {
		plan := domain.PlanArtifact{
			ID:       domain.NewPlanID(),
			ThreadID: input.ThreadID,
			RunID:    &runID,
			NodeID:   input.RootNodeID,
			Kind:     domain.PlanKindTodoList,
			Status:   domain.PlanStatusActive,
			Steps:    script.TodoSteps,
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventPlanUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Plan:              &plan,
			Timestamp:         time.Now().UTC(),
		})
	}

	// Optional wait for steer
	var steeredText string
	if script.WaitForSteer {
		select {
		case steer := <-strCh:
			steeredText = steer.Message.Text
			msgID := steer.Message.MessageID
			s.emit(provider.ProviderEvent{
				Type:              provider.EventSteerUpdated,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				MessageID:         &msgID,
				SteerStatus:       "completed",
				Timestamp:         time.Now().UTC(),
			})
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}

	// Optional wait for interrupt
	if script.WaitForInterrupt {
		select {
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}

	// Scripted turn failure
	if script.FailWith != nil {
		doneAt := time.Now().UTC()
		ptFail := pturn
		ptFail.Status = domain.ProviderTurnFailed
		ptFail.CompletedAt = &doneAt
		ptFail.PromptDropped = script.DropPromptOnFail
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnTerminal,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			RunOrdinal:        input.RunOrdinal,
			TerminalStatus:    domain.RunStatusFailed,
			Failure:           script.FailWith,
			ThreadDisposition: provider.ThreadDispositionReusable,
			PromptDropped:     script.DropPromptOnFail,
			Timestamp:         doneAt,
			ProviderTurn:      &ptFail,
		})
		return
	}

	// Stream assistant text deltas
	msgID := domain.NewMessageID()
	var fullText string
	deltas := script.TextDeltas
	if steeredText != "" {
		deltas = append(append([]string(nil), deltas...), " [steered: "+steeredText+"]")
	}
	for _, delta := range deltas {
		if !sleepStep() {
			emitInterrupted()
			return
		}
		fullText += delta
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTextDelta,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			MessageID:         &msgID,
			Delta:             delta,
			Timestamp:         time.Now().UTC(),
		})
	}

	doneAt := time.Now().UTC()
	msg := domain.ConversationMessage{
		ID:             msgID,
		ThreadID:       input.ThreadID,
		RunID:          &runID,
		Role:           domain.MessageRoleAssistant,
		Text:           fullText,
		Streaming:      false,
		CreatedBy:      domain.ActorAgent,
		CreationSource: domain.CreationSourceProvider,
		CreatedAt:      now,
		UpdatedAt:      doneAt,
	}

	s.mu.Lock()
	if ts, ok := s.threads[ptID]; ok {
		ts.messages = append(ts.messages, msg)
	}
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:              provider.EventMessageUpdated,
		Driver:            s.adapter.driver,
		ProviderSessionID: s.providerSession.ID,
		ThreadID:          input.ThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		Message:           &msg,
		Timestamp:         doneAt,
	})

	ptDone := pturn
	if script.TokenUsage != nil {
		u := *script.TokenUsage
		u.UpdatedAt = doneAt
		ptDone.TokenUsage = &u
		uEmit := u
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTokenUsageUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			TokenUsage:        &uEmit,
			Timestamp:         doneAt,
		})
	}

	background := domain.Subagent{
		ID:        domain.NewNodeID(),
		RunID:     &runID,
		Title:     "background work",
		Status:    domain.SubagentStatusRunning,
		StartedAt: &doneAt,
	}
	reportBackground := func() {
		reported := background
		s.emit(provider.ProviderEvent{
			Type:              provider.EventSubagentUpdated,
			Driver:            s.adapter.driver,
			ProviderSessionID: s.providerSession.ID,
			ThreadID:          input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			Subagent:          &reported,
			Timestamp:         doneAt,
		})
	}
	if script.BackgroundWork {
		reportBackground()
		defer func() {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventContinuationRequested,
				Driver:            s.adapter.driver,
				ProviderSessionID: s.providerSession.ID,
				ThreadID:          input.ThreadID,
				ProviderThreadID:  &ptID,
				Timestamp:         doneAt,
			})
			background.Status = domain.SubagentStatusCompleted
			background.CompletedAt = &doneAt
			reportBackground()
		}()
	}

	ptDone.Status = domain.ProviderTurnCompleted
	ptDone.CompletedAt = &doneAt
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnTerminal,
		Driver:            s.adapter.driver,
		ProviderSessionID: s.providerSession.ID,
		ThreadID:          input.ThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		RunOrdinal:        input.RunOrdinal,
		TerminalStatus:    domain.RunStatusCompleted,
		ThreadDisposition: provider.ThreadDispositionReusable,
		Timestamp:         doneAt,
		ProviderTurn:      &ptDone,
	})
}

func (s *Session) SteerTurn(_ context.Context, input provider.SteerTurnInput) error {
	if !s.adapter.capabilities.Turns.SupportsActiveSteering {
		return provider.ErrSteerUnsupported
	}
	s.adapter.mu.Lock()
	s.adapter.steerCalls = append(s.adapter.steerCalls, input)
	s.adapter.mu.Unlock()

	s.mu.Lock()
	ch, ok := s.steerCh[input.ProviderTurnID]
	s.mu.Unlock()
	if !ok {
		return provider.ErrSteerDeclined
	}
	select {
	case ch <- input:
		return nil
	default:
		return provider.ErrSteerDeclined
	}
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	if !s.adapter.capabilities.Turns.SupportsInterrupt {
		return provider.ErrUnsupported
	}
	s.adapter.mu.Lock()
	s.adapter.interrupts = append(s.adapter.interrupts, input)
	s.adapter.mu.Unlock()
	if hook := s.adapter.interruptHook; hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}

	s.mu.Lock()
	turnID := input.ProviderTurnID
	if turnID == "" {
		turnID = s.latestTurns[input.ProviderThread.ID]
	}
	ch, ok := s.interruptCh[turnID]
	if ok {
		delete(s.interruptCh, turnID)
	}
	s.mu.Unlock()
	if ok {
		close(ch)
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	s.adapter.mu.Lock()
	s.adapter.responses = append(s.adapter.responses, RecordedResponse{
		RequestID: input.RequestID,
		Decision:  input.Decision,
		Feedback:  input.Feedback,
		Answers:   input.Answers,
	})
	respondErr := s.adapter.respondErr
	s.adapter.mu.Unlock()
	if respondErr != nil {
		return respondErr
	}

	s.mu.Lock()
	ch, ok := s.pendingReqs[input.RequestID]
	if ok {
		delete(s.pendingReqs, input.RequestID)
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("mock: runtime request %s is not pending", input.RequestID)
	}
	ch <- input
	return nil
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	if !s.adapter.capabilities.CanRollbackWithConversation() {
		return provider.ThreadSnapshot{}, provider.ErrRollbackUnsupported
	}
	s.adapter.mu.Lock()
	s.adapter.rollbacks = append(s.adapter.rollbacks, input)
	s.adapter.mu.Unlock()
	if hook := s.adapter.rollbackHook; hook != nil {
		if err := hook(ctx); err != nil {
			return provider.ThreadSnapshot{}, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ts, ok := s.threads[input.ProviderThread.ID]
	if !ok {
		ts = &mockThreadState{thread: input.ProviderThread}
		s.threads[input.ProviderThread.ID] = ts
	}
	if input.Target.Type == "thread_start" || input.Target.AppRunOrdinal == 0 {
		ts.messages = nil
		ts.turns = nil
		ts.thread.NativeConversationHeadRef = nil
	} else if input.Target.AppRunOrdinal > 0 {
		keepMsgs := input.Target.AppRunOrdinal * 2
		if keepMsgs < len(ts.messages) {
			ts.messages = ts.messages[:keepMsgs]
		}
		if input.Target.AppRunOrdinal < len(ts.turns) {
			ts.turns = ts.turns[:input.Target.AppRunOrdinal]
		}
		if input.Target.ProviderTurn != nil {
			ts.thread.NativeConversationHeadRef = input.Target.ProviderTurn.NativeTurnRef
		}
	}
	ts.thread.UpdatedAt = time.Now().UTC()
	return provider.ThreadSnapshot{
		ProviderThread: ts.thread,
		Messages:       append([]domain.ConversationMessage(nil), ts.messages...),
	}, nil
}

func (s *Session) ForkThread(_ context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if !s.adapter.capabilities.Threads.CanForkThread {
		return domain.ProviderThread{}, provider.ErrForkUnsupported
	}
	s.adapter.mu.Lock()
	s.adapter.forks = append(s.adapter.forks, input)
	s.adapter.mu.Unlock()
	s.adapter.offerTools(input.TargetThreadID, input.Tools)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	ptID := domain.NewProviderThreadID()
	sessID := s.providerSession.ID
	targetTID := input.TargetThreadID
	forked := domain.ProviderThread{
		ID:                 ptID,
		Driver:             s.adapter.driver,
		ProviderInstanceID: s.adapter.instanceID,
		ProviderSessionID:  &sessID,
		AppThreadID:        &targetTID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   s.adapter.driver,
			NativeID: "native-fork-" + string(ptID),
			Strength: domain.NativeRefStrong,
		},
		Status: domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	var copiedMsgs []domain.ConversationMessage
	if src, ok := s.threads[input.SourceProviderThread.ID]; ok {
		copiedMsgs = append([]domain.ConversationMessage(nil), src.messages...)
	}
	s.threads[ptID] = &mockThreadState{
		thread:   forked,
		messages: copiedMsgs,
	}
	return forked, nil
}

func (s *Session) ReadThreadSnapshot(_ context.Context, pt domain.ProviderThread) (provider.ThreadSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts, ok := s.threads[pt.ID]; ok {
		return provider.ThreadSnapshot{
			ProviderThread: ts.thread,
			Messages:       append([]domain.ConversationMessage(nil), ts.messages...),
		}, nil
	}
	return provider.ThreadSnapshot{ProviderThread: pt}, nil
}

func (s *Session) beginShutdown() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed.Store(true)
		close(s.done)
		s.providerSession.Status = domain.ProviderSessionStopped
		s.providerSession.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()
		go func() {
			s.wg.Wait()
			s.emitMu.Lock()
			if s.exitReported.CompareAndSwap(false, true) {
				select {
				case s.events <- provider.ProviderEvent{
					Type:              provider.EventSessionExited,
					Driver:            s.adapter.driver,
					ProviderSessionID: s.providerSession.ID,
					ThreadID:          s.threadID,
					Reason:            "mock session closed",
					Timestamp:         time.Now().UTC(),
				}:
				default:
				}
			}
			close(s.events)
			s.emitMu.Unlock()
			close(s.eventsClosed)
		}()
	})
}

func (s *Session) closeInternal() {
	s.beginShutdown()
}

func (s *Session) Close(_ context.Context) error {
	s.beginShutdown()
	<-s.eventsClosed
	return nil
}
