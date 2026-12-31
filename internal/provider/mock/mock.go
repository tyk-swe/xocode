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

type ToolCallScript struct {
	ItemID       domain.TurnItemID
	Type         domain.TurnItemType
	ToolName     string
	Command      string
	OutputChunks []string
	ExitCode     int
	FileName     string
	DiffStr      string
}

type ApprovalScript struct {
	RequestID  domain.RuntimeRequestID
	ToolItemID *domain.TurnItemID
	Kind       domain.RequestKind
	Prompt     string
	Reason     string
	Options    []domain.ApprovalOption
}

type QuestionScript struct {
	RequestID domain.RuntimeRequestID
	Questions []domain.UserInputQuestion
}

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
	IgnoreInterrupt  bool
	WaitForSteer     bool
	FailWith         *domain.ProviderFailure
	SimulateExitCode *int
	DropPromptOnFail bool
	DropSession      bool
	BackgroundWork   bool
}

type RecordedResponse struct {
	RequestID domain.RuntimeRequestID
	Decision  *domain.ApprovalDecision
	Feedback  string
	Answers   domain.UserInputAnswers
}

type Adapter struct {
	mu              sync.Mutex
	instanceID      domain.ProviderInstanceID
	driver          domain.ProviderDriverKind
	displayName     string
	capabilities    domain.ProviderCapabilities
	sessionStoreKey string

	scripts       []TurnScript
	defaultScript TurnScript

	sessions           []*Session
	startCalls         []provider.StartTurnInput
	steerCalls         []provider.SteerTurnInput
	interrupts         []provider.InterruptTurnInput
	responses          []RecordedResponse
	forks              []provider.ForkThreadInput
	rollbacks          []provider.RollbackThreadInput
	prepareCompactions []provider.PrepareCompactionInput

	respondErr            error
	interruptHook         func(context.Context) error
	openHook              func(context.Context) error
	rollbackHook          func(context.Context) error
	resumeHook            func(context.Context) error
	prepareCompactionHook func(context.Context, provider.PrepareCompactionInput) (provider.PreparedCompaction, error)

	livePermissions bool
	permissionErr   error
	appliedPolicies []provider.RuntimePolicy
	toolServers     map[domain.ThreadID]provider.ToolServer
	generateText    func(context.Context, provider.TextRequest) (string, error)
}

func (a *Adapter) SetSessionStoreKey(key string) {
	a.mu.Lock()
	a.sessionStoreKey = key
	a.mu.Unlock()
}

func (a *Adapter) NativeSessionStoreKey() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionStoreKey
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

func DefaultCapabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsMultipleProviderThreadsPerSession: true,
			SupportsModelSwitchInSession:              true,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        true,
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

type Option func(*Adapter)

func WithInstanceID(id domain.ProviderInstanceID) Option {
	return func(a *Adapter) { a.instanceID = id }
}
func WithDriver(driver domain.ProviderDriverKind) Option {
	return func(a *Adapter) { a.driver = driver }
}
func WithDisplayName(name string) Option { return func(a *Adapter) { a.displayName = name } }
func WithCapabilities(caps domain.ProviderCapabilities) Option {
	return func(a *Adapter) { a.capabilities = caps }
}
func WithDefaultScript(script TurnScript) Option {
	return func(a *Adapter) { a.defaultScript = script }
}
func WithScripts(scripts ...TurnScript) Option {
	return func(a *Adapter) { a.scripts = append(a.scripts, scripts...) }
}
func WithRespondError(err error) Option { return func(a *Adapter) { a.respondErr = err } }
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
func WithPrepareCompactionHook(hook func(context.Context, provider.PrepareCompactionInput) (provider.PreparedCompaction, error)) Option {
	return func(a *Adapter) { a.prepareCompactionHook = hook }
}
func (a *Adapter) SetPrepareCompactionHook(hook func(context.Context, provider.PrepareCompactionInput) (provider.PreparedCompaction, error)) {
	a.mu.Lock()
	a.prepareCompactionHook = hook
	a.mu.Unlock()
}
func WithLivePermissions(err error) Option {
	return func(a *Adapter) { a.livePermissions, a.permissionErr = true, err }
}

func lockedClone[T any](mu *sync.Mutex, src *[]T) []T {
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(*src)
}

func (a *Adapter) AppliedPolicies() []provider.RuntimePolicy {
	return lockedClone(&a.mu, &a.appliedPolicies)
}
func (a *Adapter) StartCalls() []provider.StartTurnInput { return lockedClone(&a.mu, &a.startCalls) }
func (a *Adapter) SteerCalls() []provider.SteerTurnInput { return lockedClone(&a.mu, &a.steerCalls) }
func (a *Adapter) InterruptCalls() []provider.InterruptTurnInput {
	return lockedClone(&a.mu, &a.interrupts)
}
func (a *Adapter) Responses() []RecordedResponse         { return lockedClone(&a.mu, &a.responses) }
func (a *Adapter) ForkCalls() []provider.ForkThreadInput { return lockedClone(&a.mu, &a.forks) }
func (a *Adapter) RollbackCalls() []provider.RollbackThreadInput {
	return lockedClone(&a.mu, &a.rollbacks)
}
func (a *Adapter) PrepareCompactionCalls() []provider.PrepareCompactionInput {
	return lockedClone(&a.mu, &a.prepareCompactions)
}

func (a *Adapter) PrepareCompaction(ctx context.Context, input provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
	if !a.capabilities.Context.CanCompactContext {
		return provider.PreparedCompaction{}, provider.ErrUnsupported
	}
	if !a.capabilities.Threads.CanForkThread {
		return provider.PreparedCompaction{}, provider.ErrForkUnsupported
	}
	a.mu.Lock()
	a.prepareCompactions = append(a.prepareCompactions, input)
	hook := a.prepareCompactionHook
	a.mu.Unlock()

	if hook != nil {
		return hook(ctx, input)
	}
	if err := ctx.Err(); err != nil {
		return provider.PreparedCompaction{}, err
	}
	now := time.Now().UTC()
	ptID := domain.NewProviderThreadID()
	tid := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 ptID,
		Driver:             a.driver,
		ProviderInstanceID: a.instanceID,
		AppThreadID:        &tid,
		Status:             domain.ProviderThreadIdle,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   a.driver,
			NativeID: "native-compacted-" + string(ptID),
			Strength: domain.NativeRefStrong,
		},
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	return provider.PreparedCompaction{
		ProviderThread: pt,
		Summary:        "mock background compaction",
	}, nil
}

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

var _ provider.ProviderAdapter = (*Adapter)(nil)

func (a *Adapter) SetTextGenerator(generate func(context.Context, provider.TextRequest) (string, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.generateText = generate
}

func (a *Adapter) GenerateText(ctx context.Context, req provider.TextRequest) (string, error) {
	a.mu.Lock()
	generate := a.generateText
	a.mu.Unlock()
	if generate == nil {
		return "Mock thread title", nil
	}
	return generate(ctx, req)
}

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
		{ID: "fastMode", Label: "Fast Mode", Kind: provider.ModelOptionBoolean, Role: "speed"},
	}
}

func (a *Adapter) Probe(_ context.Context) provider.ProbeResult {
	a.mu.Lock()
	defer a.mu.Unlock()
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
				ID: "mock-model-1", DisplayName: "Mock Model 1", Description: "Default deterministic mock model",
				ContextWindow: 200000, IsDefault: true, SupportsReasoning: true, SupportsPlanMode: true, Options: defaultMockOptions(),
			},
			{
				ID: "mock-model-2", DisplayName: "Mock Model 2", Description: "Secondary deterministic mock model",
				ContextWindow: 200000, SupportsReasoning: true, SupportsPlanMode: true, Options: defaultMockOptions(),
			},
		},
		Capabilities: a.capabilities,
	}
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	res := a.Probe(ctx)
	return provider.ModelCatalog{Models: res.Models, DefaultModel: res.DefaultModel, Source: "mock"}, nil
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if a.openHook != nil {
		if err := a.openHook(ctx); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	sessID := cmp.Or(input.ProviderSessionID, domain.NewProviderSessionID())
	ps := provider.NewProviderSession(sessID, a.driver, a.instanceID, domain.ProviderSessionReady, input.RuntimePolicy.Cwd, input.ModelSelection.Model, a.capabilities, now)
	s := &Session{
		adapter:         a,
		providerSession: ps,
		emitter:         provider.NewEventEmitter(a.driver, sessID, 256),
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
		Type:            provider.EventSessionUpdated,
		ThreadID:        input.ThreadID,
		Timestamp:       now,
		ProviderSession: &ps,
	})
	return s, nil
}

type mockThreadState struct {
	thread   domain.ProviderThread
	messages []domain.ConversationMessage
	turns    []domain.ProviderTurn
}

type Session struct {
	adapter         *Adapter
	mu              sync.Mutex
	providerSession domain.ProviderSession
	emitter         *provider.EventEmitter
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
func (s *Session) Events() <-chan provider.ProviderEvent { return s.emitter.Channel() }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSession
}

func (s *Session) emit(ev provider.ProviderEvent) {
	if s.closed.Load() {
		return
	}
	s.emitter.Emit(ev)
}

func (s *Session) newThread(appTID domain.ThreadID, nativePrefix string, fork *domain.ProviderThreadForkOrigin) domain.ProviderThread {
	pt := provider.NewProviderThread(s.adapter.driver, s.adapter.instanceID, s.providerSession.ID, appTID, "", fork, nil)
	pt.NativeThreadRef = &domain.ProviderRef{
		Driver:   s.adapter.driver,
		NativeID: nativePrefix + string(pt.ID),
		Strength: domain.NativeRefStrong,
	}
	return pt
}

func (s *Session) EnsureThread(_ context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.adapter.offerTools(input.ThreadID, input.Tools)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	pt := s.newThread(input.ThreadID, "native-", nil)
	s.threads[pt.ID] = &mockThreadState{thread: pt}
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
	pt.ProviderInstanceID = s.adapter.instanceID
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

func (s *Session) StartTurn(_ context.Context, input provider.StartTurnInput) error {
	if s.closed.Load() {
		return provider.ErrSessionStopped
	}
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

func (s *Session) awaitScriptedRequest(
	scope provider.TurnScope,
	req domain.RuntimeRequest,
	intCh <-chan struct{},
	onResolve func(*domain.RuntimeRequest, provider.RespondToRequestInput),
) (interrupted, stopped bool) {
	respCh := make(chan provider.RespondToRequestInput, 1)
	s.mu.Lock()
	s.pendingReqs[req.ID] = respCh
	s.mu.Unlock()

	reqPending := req
	ev := scope.Event(provider.EventRuntimeRequestUpdate)
	ev.RuntimeRequest = &reqPending
	ev.Timestamp = req.CreatedAt
	s.emit(ev)

	select {
	case resp := <-respCh:
		resolvedAt := time.Now().UTC()
		reqResolved := req
		reqResolved.Status = domain.RuntimeRequestResolved
		reqResolved.ResolvedAt = &resolvedAt
		onResolve(&reqResolved, resp)
		evDone := scope.Event(provider.EventRuntimeRequestUpdate)
		evDone.RuntimeRequest = &reqResolved
		evDone.Timestamp = resolvedAt
		s.emit(evDone)
		return false, false
	case <-intCh:
		return true, false
	case <-s.done:
		return false, true
	}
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
	ptID, runID := input.ProviderThread.ID, input.RunID
	scope := provider.NewTurnScope(s.adapter.driver, input, turnID, now)
	pturn := *scope.ProviderTurn(domain.ProviderTurnRunning, input.ModelSelection.Model, nil, "native-"+string(turnID))
	pturn.NativeThreadRef = nil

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

	ptStart := pturn
	evStart := scope.Event(provider.EventTurnStarted)
	evStart.RunOrdinal = input.RunOrdinal
	evStart.Timestamp = now
	evStart.ProviderTurn = &ptStart
	s.emit(evStart)

	sleepStep := func() bool {
		if script.DelayPerStep <= 0 {
			select {
			case <-intCh:
				return false
			case <-s.done:
				return false
			default:
				return true
			}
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
		ptInt.Status, ptInt.CompletedAt = domain.ProviderTurnInterrupted, &doneAt
		ev := scope.TerminalEvent(&ptInt, domain.RunStatusInterrupted, provider.ThreadDispositionReusable, nil)
		ev.Reason = "Stopped by user"
		ev.Timestamp = doneAt
		s.emit(ev)
	}

	if script.DropSession {
		s.exitReported.Store(true)
		s.beginShutdown()
		return
	}
	if script.SimulateExitCode != nil {
		code := *script.SimulateExitCode
		s.exitReported.Store(true)
		ev := scope.Event(provider.EventSessionExited)
		ev.ExitCode = &code
		ev.Reason = fmt.Sprintf("mock process exited with code %d", code)
		s.emit(ev)
		s.beginShutdown()
		return
	}

	if len(script.ReasoningDeltas) > 0 {
		reasonItemID := domain.NewTurnItemID()
		var full string
		for _, delta := range script.ReasoningDeltas {
			if !sleepStep() {
				emitInterrupted()
				return
			}
			full += delta
			ev := scope.Event(provider.EventReasoningDelta)
			ev.ItemID, ev.Delta = &reasonItemID, delta
			s.emit(ev)
		}
		doneAt := time.Now().UTC()
		item := scope.TurnItem(reasonItemID, domain.TurnItemReasoning, nil, 0, domain.TurnItemStatusCompleted, doneAt)
		item.Text, item.StartedAt, item.CompletedAt = full, &now, &doneAt
		ev := scope.Event(provider.EventTurnItemUpdated)
		ev.TurnItem, ev.Timestamp = &item, doneAt
		s.emit(ev)
	}

	sessID := s.providerSession.ID
	if script.Approval != nil {
		req := domain.RuntimeRequest{
			ID:             cmp.Or(script.Approval.RequestID, domain.NewRuntimeRequestID()),
			ThreadID:       input.ThreadID,
			RunID:          &runID,
			NodeID:         input.RootNodeID,
			ProviderTurnID: &turnID,
			ToolItemID:     script.Approval.ToolItemID,
			Kind:           cmp.Or(script.Approval.Kind, domain.RequestKindCommand),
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
		interrupted, stopped := s.awaitScriptedRequest(scope, req, intCh, func(r *domain.RuntimeRequest, resp provider.RespondToRequestInput) {
			r.Decision, r.Feedback = resp.Decision, resp.Feedback
		})
		if interrupted {
			emitInterrupted()
			return
		}
		if stopped {
			return
		}
	}

	if script.Question != nil {
		req := domain.RuntimeRequest{
			ID:             cmp.Or(script.Question.RequestID, domain.NewRuntimeRequestID()),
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
		interrupted, stopped := s.awaitScriptedRequest(scope, req, intCh, func(r *domain.RuntimeRequest, resp provider.RespondToRequestInput) {
			r.Answers = resp.Answers
		})
		if interrupted {
			emitInterrupted()
			return
		}
		if stopped {
			return
		}
	}

	for _, tc := range script.ToolCalls {
		if !sleepStep() {
			emitInterrupted()
			return
		}
		itemID := cmp.Or(tc.ItemID, domain.NewTurnItemID())
		startedAt := time.Now().UTC()
		runningItem := scope.TurnItem(itemID, cmp.Or(tc.Type, domain.TurnItemCommandExecution), nil, 0, domain.TurnItemStatusRunning, startedAt)
		runningItem.ToolName, runningItem.Command, runningItem.FileName, runningItem.DiffStr = tc.ToolName, tc.Command, tc.FileName, tc.DiffStr
		runningItem.StartedAt = &startedAt
		evRun := scope.Event(provider.EventTurnItemUpdated)
		evRun.TurnItem, evRun.Timestamp = &runningItem, startedAt
		s.emit(evRun)

		var out string
		for _, chunk := range tc.OutputChunks {
			if !sleepStep() {
				emitInterrupted()
				return
			}
			out += chunk
			evOut := scope.Event(provider.EventCommandOutputDelta)
			evOut.ItemID, evOut.Delta = &itemID, chunk
			s.emit(evOut)
		}
		doneAt := time.Now().UTC()
		exitCode := tc.ExitCode
		completedItem := runningItem
		completedItem.Status = domain.TurnItemStatusCompleted
		if exitCode != 0 {
			completedItem.Status = domain.TurnItemStatusFailed
		}
		completedItem.Output, completedItem.ExitCode = out, &exitCode
		completedItem.CompletedAt, completedItem.UpdatedAt = &doneAt, doneAt
		evDone := scope.Event(provider.EventTurnItemUpdated)
		evDone.TurnItem, evDone.Timestamp = &completedItem, doneAt
		s.emit(evDone)
	}

	if script.ProposedPlan != "" {
		ev := scope.Event(provider.EventPlanUpdated)
		ev.Plan = &domain.PlanArtifact{
			ID: domain.NewPlanID(), ThreadID: input.ThreadID, RunID: &runID, NodeID: input.RootNodeID,
			Kind: domain.PlanKindProposedPlan, Status: domain.PlanStatusDraft, Markdown: script.ProposedPlan,
		}
		s.emit(ev)
	}
	if len(script.TodoSteps) > 0 {
		ev := scope.Event(provider.EventPlanUpdated)
		ev.Plan = &domain.PlanArtifact{
			ID: domain.NewPlanID(), ThreadID: input.ThreadID, RunID: &runID, NodeID: input.RootNodeID,
			Kind: domain.PlanKindTodoList, Status: domain.PlanStatusActive, Steps: script.TodoSteps,
		}
		s.emit(ev)
	}

	var steeredText string
	if script.WaitForSteer {
		select {
		case steer := <-strCh:
			steeredText = steer.Message.Text
			s.emit(scope.SteerCompleted(steer.Message.MessageID))
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}

	if script.WaitForInterrupt {
		select {
		case <-intCh:
			emitInterrupted()
			return
		case <-s.done:
			return
		}
	}
	if script.IgnoreInterrupt {
		<-s.done
		return
	}

	if script.FailWith != nil {
		doneAt := time.Now().UTC()
		ptFail := pturn
		ptFail.Status, ptFail.CompletedAt, ptFail.PromptDropped = domain.ProviderTurnFailed, &doneAt, script.DropPromptOnFail
		ev := scope.TerminalEvent(&ptFail, domain.RunStatusFailed, provider.ThreadDispositionReusable, script.FailWith)
		ev.PromptDropped = script.DropPromptOnFail
		ev.Timestamp = doneAt
		s.emit(ev)
		return
	}

	msgID := domain.NewMessageID()
	var fullText string
	deltas := script.TextDeltas
	if steeredText != "" {
		deltas = append(slices.Clone(deltas), " [steered: "+steeredText+"]")
	}
	for _, delta := range deltas {
		if !sleepStep() {
			emitInterrupted()
			return
		}
		fullText += delta
		ev := scope.Event(provider.EventTextDelta)
		ev.MessageID, ev.Delta = &msgID, delta
		s.emit(ev)
	}

	doneAt := time.Now().UTC()
	msg := *scope.AssistantMessage(msgID, nil, fullText, now, doneAt)
	s.mu.Lock()
	if ts, ok := s.threads[ptID]; ok {
		ts.messages = append(ts.messages, msg)
	}
	s.mu.Unlock()

	evMsg := scope.Event(provider.EventMessageUpdated)
	evMsg.Message, evMsg.Timestamp = &msg, doneAt
	s.emit(evMsg)

	ptDone := pturn
	if script.TokenUsage != nil {
		u := *script.TokenUsage
		u.UpdatedAt = doneAt
		ptDone.TokenUsage = &u
		uEmit := u
		evTok := scope.Event(provider.EventTokenUsageUpdated)
		evTok.TokenUsage, evTok.Timestamp = &uEmit, doneAt
		s.emit(evTok)
	}

	if script.BackgroundWork {
		background := domain.Subagent{
			ID: domain.NewNodeID(), RunID: &runID, Title: "background work",
			Status: domain.SubagentStatusRunning, StartedAt: &doneAt,
		}
		reportBackground := func() {
			reported := background
			s.emit(provider.ProviderEvent{
				Type: provider.EventSubagentUpdated, ThreadID: input.ThreadID, RunID: &runID,
				ProviderThreadID: &ptID, Subagent: &reported, Timestamp: doneAt,
			})
		}
		reportBackground()
		defer func() {
			s.emit(provider.ProviderEvent{
				Type: provider.EventContinuationRequested, ThreadID: input.ThreadID,
				ProviderThreadID: &ptID, Timestamp: doneAt,
			})
			background.Status, background.CompletedAt = domain.SubagentStatusCompleted, &doneAt
			reportBackground()
		}()
	}

	ptDone.Status, ptDone.CompletedAt = domain.ProviderTurnCompleted, &doneAt
	evTerm := scope.TerminalEvent(&ptDone, domain.RunStatusCompleted, provider.ThreadDispositionReusable, nil)
	evTerm.Timestamp = doneAt
	s.emit(evTerm)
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
	turnID := cmp.Or(input.ProviderTurnID, s.latestTurns[input.ProviderThread.ID])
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

func (s *Session) ApplyRuntimePolicy(_ context.Context, policy provider.RuntimePolicy) error {
	if !s.adapter.livePermissions {
		return provider.ErrUnsupported
	}
	s.adapter.mu.Lock()
	defer s.adapter.mu.Unlock()
	s.adapter.appliedPolicies = append(s.adapter.appliedPolicies, policy)
	return s.adapter.permissionErr
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) error {
	if !s.adapter.capabilities.CanRollbackWithConversation() {
		return provider.ErrRollbackUnsupported
	}
	s.adapter.mu.Lock()
	s.adapter.rollbacks = append(s.adapter.rollbacks, input)
	s.adapter.mu.Unlock()
	if hook := s.adapter.rollbackHook; hook != nil {
		if err := hook(ctx); err != nil {
			return err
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
		ts.messages, ts.turns = nil, nil
	} else if input.Target.AppRunOrdinal > 0 {
		if keepMsgs := input.Target.AppRunOrdinal * 2; keepMsgs < len(ts.messages) {
			ts.messages = ts.messages[:keepMsgs]
		}
		if input.Target.AppRunOrdinal < len(ts.turns) {
			ts.turns = ts.turns[:input.Target.AppRunOrdinal]
		}
	}
	ts.thread.UpdatedAt = time.Now().UTC()
	return nil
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
	forked := s.newThread(input.TargetThreadID, "native-fork-", &domain.ProviderThreadForkOrigin{
		ProviderThreadID: input.SourceProviderThread.ID,
		ProviderTurnID:   input.ProviderTurnID,
	})
	var copiedMsgs []domain.ConversationMessage
	if src, ok := s.threads[input.SourceProviderThread.ID]; ok {
		copiedMsgs = slices.Clone(src.messages)
	}
	s.threads[forked.ID] = &mockThreadState{thread: forked, messages: copiedMsgs}
	return forked, nil
}

func (s *Session) beginShutdown() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed.Store(true)
		close(s.done)
		s.emitter.Stop()
		s.providerSession.Status = domain.ProviderSessionStopped
		s.providerSession.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()
		go func() {
			s.wg.Wait()
			if s.exitReported.CompareAndSwap(false, true) {
				s.emitter.Emit(provider.ProviderEvent{
					Type:     provider.EventSessionExited,
					ThreadID: s.threadID,
					Reason:   "mock session closed",
				})
			}
			s.emitter.Close()
			close(s.eventsClosed)
		}()
	})
}

func (s *Session) Close(_ context.Context) error {
	s.beginShutdown()
	<-s.eventsClosed
	return nil
}
