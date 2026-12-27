package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

var (
	ErrRunNotFound      = errors.New("workflow run not found")
	ErrRunTerminal      = errors.New("workflow run is already in a terminal state")
	ErrRunAlreadyActive = errors.New("workflow run is already active")
	ErrRunCancelled     = errors.New("workflow run cancelled")
	ErrStepFailed       = errors.New("workflow step failed")
	ErrAskNotFound      = errors.New("workflow ask not found")
	ErrAskNotPending    = errors.New("workflow ask is not pending")
	ErrConcurrencyLimit = errors.New("workflow concurrency limit reached")
	ErrInvalidInput     = errors.New("invalid workflow input")
	ErrNoAgentRunner    = errors.New("workflow agent runner is not configured")
)

type AgentStepRequest struct {
	RunID           domain.WorkflowRunID
	ThreadID        domain.ThreadID
	WorkflowName    string
	StepID          string
	StepName        string
	ProjectID       domain.ProjectID
	WorkDir         string
	Prompt          string
	Provider        domain.ProviderInstanceID
	Model           string
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	UseWorktree     bool
	OutputSchema    map[string]any
	Quiet           time.Duration
}

type AgentStepResult struct {
	ThreadID domain.ThreadID
	Output   string
	Result   any
}

type AgentRunner interface {
	AdoptAgentStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, bool, error)
	RunAgentStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, error)
}

type AskAnswer struct {
	Choice string `json:"choice"`
	Reason string `json:"reason,omitempty"`
}

type EventType string

const (
	EventRunQueued     EventType = "run.queued"
	EventRunStarted    EventType = "run.started"
	EventRunPaused     EventType = "run.paused"
	EventRunResumed    EventType = "run.resumed"
	EventRunCompleted  EventType = "run.completed"
	EventRunCancelled  EventType = "run.cancelled"
	EventRunStopped    EventType = "run.stopped"
	EventStepStarted   EventType = "step.started"
	EventStepCompleted EventType = "step.completed"
	EventStepSkipped   EventType = "step.skipped"
	EventStepFailed    EventType = "step.failed"
	EventAskCreated    EventType = "ask.created"
	EventAskAnswered   EventType = "ask.answered"
	EventAskWithdrawn  EventType = "ask.withdrawn"
	EventAskCancelled  EventType = "ask.cancelled"
)

type Event struct {
	Type      EventType            `json:"type"`
	Run       domain.WorkflowRun   `json:"run"`
	Step      *domain.WorkflowStep `json:"step,omitempty"`
	Ask       *domain.WorkflowAsk  `json:"ask,omitempty"`
	Timestamp time.Time            `json:"timestamp"`
}

type RunDetail struct {
	Run   domain.WorkflowRun    `json:"run"`
	Steps []domain.WorkflowStep `json:"steps"`
	Asks  []domain.WorkflowAsk  `json:"asks"`
}

type RunnerOption func(*Runner)

func WithOnEvent(fn func(Event)) RunnerOption {
	return func(r *Runner) { r.onEvent = fn }
}

func WithRetryDelay(d time.Duration) RunnerOption {
	return func(r *Runner) {
		if d >= 0 {
			r.retryDelay = d
		}
	}
}

func WithClock(clock func() time.Time) RunnerOption {
	return func(r *Runner) {
		if clock != nil {
			r.now = clock
		}
	}
}

type activeRun struct {
	workflowName string
	cancel       context.CancelFunc
	done         chan struct{}

	mu           sync.Mutex
	cancelled    bool
	cancelReason string
}

func (a *activeRun) markCancelled(reason string) {
	a.mu.Lock()
	a.cancelled = true
	if reason != "" {
		a.cancelReason = reason
	}
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *activeRun) isCancelled() (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelled, a.cancelReason
}

type persistedMetadata struct {
	Definition Definition `json:"definition"`
	WorkDir    string     `json:"workDir,omitempty"`
	DedupeKey  string     `json:"dedupeKey,omitempty"`
}

type Runner struct {
	store       *store.Store
	workflows   *store.WorkflowStore
	agentRunner AgentRunner
	onEvent     func(Event)
	retryDelay  time.Duration
	now         func() time.Time

	startMu sync.Mutex

	poolMu   sync.Mutex
	poolWake map[string]chan struct{}

	mu        sync.Mutex
	closed    bool
	active    map[domain.WorkflowRunID]*activeRun
	sweepStop chan struct{}
	sweepDone chan struct{}

	subMu    sync.Mutex
	nextID   int
	subs     map[int]*WorkflowSubscription
	eventSeq atomic.Int64
}

type WorkflowSubscription struct {
	ch      chan Event
	dropped atomic.Uint64
	close   func()
}

func (s *WorkflowSubscription) Events() <-chan Event { return s.ch }

func (s *WorkflowSubscription) Dropped() uint64 { return s.dropped.Load() }

func (s *WorkflowSubscription) Close() {
	if s.close != nil {
		s.close()
	}
}

func NewRunner(st *store.Store, agentRunner AgentRunner, opts ...RunnerOption) *Runner {
	r := &Runner{
		store:       st,
		workflows:   st.Workflows(),
		agentRunner: agentRunner,
		now:         func() time.Time { return time.Now().UTC() },
		poolWake:    make(map[string]chan struct{}),
		active:      make(map[domain.WorkflowRunID]*activeRun),
		subs:        make(map[int]*WorkflowSubscription),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func (r *Runner) Subscribe(buffer int) (<-chan Event, func()) {
	sub := r.SubscribeTracked(buffer)
	return sub.Events(), sub.Close
}

func (r *Runner) SubscribeTracked(buffer int) *WorkflowSubscription {
	if buffer <= 0 {
		buffer = 32
	}
	sub := &WorkflowSubscription{ch: make(chan Event, buffer)}
	r.subMu.Lock()
	id := r.nextID
	r.nextID++
	r.subs[id] = sub
	r.subMu.Unlock()

	var once sync.Once
	sub.close = func() {
		once.Do(func() {
			r.subMu.Lock()
			if s, ok := r.subs[id]; ok {
				delete(r.subs, id)
				close(s.ch)
			}
			r.subMu.Unlock()
		})
	}
	return sub
}

func (r *Runner) EventVersion() int64 { return r.eventSeq.Load() }

func (r *Runner) emit(typ EventType, run domain.WorkflowRun, step *domain.WorkflowStep, ask *domain.WorkflowAsk) {
	r.eventSeq.Add(1)
	ev := Event{Type: typ, Run: run, Timestamp: r.now()}
	if step != nil {
		cp := *step
		ev.Step = &cp
	}
	if ask != nil {
		cp := *ask
		ev.Ask = &cp
	}
	if r.onEvent != nil {
		r.onEvent(ev)
	}
	r.subMu.Lock()
	for _, sub := range r.subs {
		select {
		case sub.ch <- ev:
		default:
			sub.dropped.Add(1)
		}
	}
	r.subMu.Unlock()
}

type preparedRun struct {
	ctx     context.Context
	act     *activeRun
	run     domain.WorkflowRun
	def     Definition
	workDir string
	inputs  map[string]any
}

func (r *Runner) Start(
	ctx context.Context,
	def Definition,
	projectID domain.ProjectID,
	workDir string,
	inputs map[string]any,
	dedupeKey string,
) (domain.WorkflowRun, error) {
	prep, run, err := r.begin(ctx, def, projectID, workDir, inputs, dedupeKey)
	if err != nil || prep == nil {
		return run, err
	}
	return r.executeRun(prep)
}

func (r *Runner) StartInBackground(
	ctx context.Context,
	def Definition,
	projectID domain.ProjectID,
	workDir string,
	inputs map[string]any,
	dedupeKey string,
) (domain.WorkflowRun, error) {
	prep, run, err := r.begin(context.WithoutCancel(ctx), def, projectID, workDir, inputs, dedupeKey)
	if err != nil || prep == nil {
		return run, err
	}
	go func() { _, _ = r.executeRun(prep) }()
	return run, nil
}

func (r *Runner) begin(
	ctx context.Context,
	def Definition,
	projectID domain.ProjectID,
	workDir string,
	inputs map[string]any,
	dedupeKey string,
) (*preparedRun, domain.WorkflowRun, error) {
	normalizeDefinition(&def)
	if err := Validate(def); err != nil {
		return nil, domain.WorkflowRun{}, err
	}
	resolvedInputs, err := ResolveInputs(def, inputs)
	if err != nil {
		return nil, domain.WorkflowRun{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	prep, existing, queued, err := r.prepareStart(ctx, def, projectID, workDir, resolvedInputs, dedupeKey)
	if err != nil {
		return nil, domain.WorkflowRun{}, err
	}
	if queued != nil {
		r.emit(EventRunQueued, *queued, nil, nil)
		r.drainPending(def.Name)
		return nil, *queued, nil
	}
	if existing != nil {
		return nil, *existing, nil
	}
	r.emit(EventRunStarted, prep.run, nil, nil)
	return prep, prep.run, nil
}

func (r *Runner) prepareStart(
	ctx context.Context,
	def Definition,
	projectID domain.ProjectID,
	workDir string,
	resolvedInputs map[string]any,
	dedupeKey string,
) (*preparedRun, *domain.WorkflowRun, *domain.WorkflowRun, error) {
	r.startMu.Lock()
	defer r.startMu.Unlock()

	now := r.now()
	runID := domain.NewWorkflowRunID()
	title := def.Name
	if def.Title != "" {
		rendered, err := RenderTemplate("title", def.Title, TemplateContext{
			RunID:        string(runID),
			WorkflowName: def.Name,
			WorkDir:      workDir,
			Inputs:       resolvedInputs,
			Steps:        map[string]StepTemplateData{},
		})
		if err != nil {
			return nil, nil, nil, err
		}
		if strings.TrimSpace(rendered) != "" {
			title = rendered
		}
	}

	metaRaw, err := encodePersistedMetadata(def, workDir, dedupeKey)
	if err != nil {
		return nil, nil, nil, err
	}

	var (
		existing *domain.WorkflowRun
		queued   *domain.WorkflowRun
		runCtx   context.Context
		act      *activeRun
		run      domain.WorkflowRun
	)

	err = r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if dedupeKey != "" {
			foundRun, found, err := findByDedupeKeyTx(ctx, ws, projectID, def.Name, dedupeKey)
			if err != nil {
				return err
			}
			if found {
				existing = &foundRun
				return nil
			}
		}
		full, err := r.isConcurrencyFullTx(ctx, ws, def, "")
		if err != nil {
			return err
		}
		if full {
			run = domain.WorkflowRun{
				ID:             runID,
				ProjectID:      projectID,
				WorkflowName:   def.Name,
				Tags:           slices.Clone(def.Tags),
				Subject:        def.Subject,
				Version:        def.Version,
				Title:          title,
				Status:         domain.WorkflowRunPending,
				Detail:         fmt.Sprintf("queued behind concurrency limit (%d)", def.Concurrency),
				SourcePath:     def.SourcePath,
				DefinitionRaw:  metaRaw,
				IdempotencyKey: dedupeKey,
				Inputs:         resolvedInputs,
				StartedAt:      now,
				UpdatedAt:      now,
			}
			if err := ws.UpsertRun(ctx, run); err != nil {
				return err
			}
			queued = &run
			return nil
		}
		var regErr error
		runCtx, act, regErr = r.registerActive(ctx, runID, def)
		if regErr != nil {
			return regErr
		}
		run = domain.WorkflowRun{
			ID:             runID,
			ProjectID:      projectID,
			WorkflowName:   def.Name,
			Tags:           slices.Clone(def.Tags),
			Subject:        def.Subject,
			Version:        def.Version,
			Title:          title,
			Status:         domain.WorkflowRunRunning,
			SourcePath:     def.SourcePath,
			DefinitionRaw:  metaRaw,
			IdempotencyKey: dedupeKey,
			Inputs:         resolvedInputs,
			StartedAt:      now,
			UpdatedAt:      now,
		}
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		if act != nil {
			r.releaseActive(runID, act)
			act.cancel()
		}
		return nil, nil, nil, err
	}
	if queued != nil {
		return nil, nil, queued, nil
	}
	if existing != nil {
		return nil, existing, nil, nil
	}
	return &preparedRun{ctx: runCtx, act: act, run: run, def: def, workDir: workDir, inputs: resolvedInputs}, nil, nil, nil
}

func (r *Runner) Resume(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, error) {
	return r.ResumeWith(ctx, runID, ResumeOptions{})
}

type ResumeOptions struct {
	AgentDefaults domain.StartedModes
	SignalID      string
	Authorize     func(domain.WorkflowRun) error `json:"-"`
}

func (r *Runner) ResumeWith(ctx context.Context, runID domain.WorkflowRunID, opts ResumeOptions) (domain.WorkflowRun, error) {
	prep, partialRun, queued, err := r.prepareResume(ctx, runID, opts)
	if err != nil {
		return partialRun, err
	}
	if queued {
		r.emit(EventRunQueued, partialRun, nil, nil)
		r.drainPending(partialRun.WorkflowName)
		return partialRun, nil
	}
	if prep == nil {
		return partialRun, nil
	}
	r.emit(EventRunResumed, prep.run, nil, nil)
	return r.executeRun(prep)
}

func (r *Runner) prepareResume(ctx context.Context, runID domain.WorkflowRunID, opts ResumeOptions) (*preparedRun, domain.WorkflowRun, bool, error) {
	r.startMu.Lock()
	defer r.startMu.Unlock()

	var (
		run            domain.WorkflowRun
		def            Definition
		workDir        string
		resolvedInputs map[string]any
		runCtx         context.Context
		act            *activeRun
		queued         bool
	)

	err := r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		loaded, ok, err := ws.GetRun(ctx, runID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
		}
		run = loaded
		if opts.SignalID != "" {
			if run.Status != domain.WorkflowRunWaiting {
				return nil
			}
			steps, err := ws.ListSteps(ctx, runID)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(steps, func(s domain.WorkflowStep) bool {
				return s.Ordinal == run.CurrentStep && s.SignalID == opts.SignalID && s.Status == domain.WorkflowStepCompleted
			}) {
				return nil
			}
		}
		if run.Status == domain.WorkflowRunRunning {
			return fmt.Errorf("%w: %s", ErrRunAlreadyActive, runID)
		}
		if !domain.CanResumeWorkflowRun(run.Status) {
			return fmt.Errorf("%w: status=%s", ErrRunTerminal, run.Status)
		}

		meta, err := decodePersistedMetadata(run)
		if err != nil {
			return err
		}
		def = meta.Definition
		if opts.AgentDefaults != (domain.StartedModes{}) {
			def = def.WithAgentDefaults(opts.AgentDefaults)
			run.DefinitionRaw, err = encodePersistedMetadata(def, meta.WorkDir, meta.DedupeKey)
			if err != nil {
				return err
			}
		}
		workDir = meta.WorkDir
		normalizeDefinition(&def)
		if err := Validate(def); err != nil {
			return err
		}
		resolvedInputs, err = ResolveInputs(def, run.Inputs)
		if err != nil {
			return err
		}
		full, err := r.isConcurrencyFullTx(ctx, ws, def, runID)
		if err != nil {
			return err
		}
		if full {
			run.Status = domain.WorkflowRunPending
			run.Detail = fmt.Sprintf("queued behind concurrency limit (%d)", def.Concurrency)
			run.UpdatedAt = r.now()
			queued = true
			return ws.UpsertRun(ctx, run)
		}
		runCtx, act, err = r.registerActive(ctx, runID, def)
		if err != nil {
			return err
		}

		run.Status = domain.WorkflowRunRunning
		run.Detail = ""
		run.UpdatedAt = r.now()
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		if act != nil {
			r.releaseActive(runID, act)
			act.cancel()
		}
		return nil, run, false, err
	}
	if queued {
		return nil, run, true, nil
	}
	if act == nil {
		return nil, run, false, nil
	}
	return &preparedRun{ctx: runCtx, act: act, run: run, def: def, workDir: workDir, inputs: resolvedInputs}, run, false, nil
}

func (r *Runner) registerActive(ctx context.Context, runID domain.WorkflowRunID, def Definition) (context.Context, *activeRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, context.Canceled
	}
	if _, already := r.active[runID]; already {
		return nil, nil, fmt.Errorf("%w: %s", ErrRunAlreadyActive, runID)
	}
	if def.Concurrency > 0 && r.activeCountLocked(def.Name) >= def.Concurrency {
		return nil, nil, fmt.Errorf("%w: %s (limit %d)", ErrConcurrencyLimit, def.Name, def.Concurrency)
	}
	runCtx, cancel := context.WithCancel(ctx)
	act := &activeRun{workflowName: def.Name, cancel: cancel, done: make(chan struct{})}
	r.active[runID] = act
	return runCtx, act, nil
}

func (r *Runner) AnswerAsk(
	ctx context.Context,
	runID domain.WorkflowRunID,
	askID domain.WorkflowAskID,
	answer AskAnswer,
) (domain.WorkflowAsk, error) {
	return r.settleAsk(ctx, runID, askID, domain.WorkflowAskAnswered, answer)
}

func (r *Runner) settleAsk(
	ctx context.Context,
	runID domain.WorkflowRunID,
	askID domain.WorkflowAskID,
	status domain.WorkflowAskStatus,
	answer AskAnswer,
) (domain.WorkflowAsk, error) {
	var updatedRun domain.WorkflowRun
	var updatedAsk domain.WorkflowAsk
	var updatedStep *domain.WorkflowStep

	err := r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		ask, ok, err := ws.GetAsk(ctx, askID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrAskNotFound, askID)
		}
		if runID != "" && ask.WorkflowRunID != runID {
			return fmt.Errorf("ask %s does not belong to run %s", askID, runID)
		}
		if ask.Status != domain.WorkflowAskPending {
			updatedAsk = ask
			return fmt.Errorf("%w: status=%s", ErrAskNotPending, ask.Status)
		}

		run, ok, err := ws.GetRun(ctx, ask.WorkflowRunID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrRunNotFound, ask.WorkflowRunID)
		}
		if domain.IsWorkflowRunTerminal(run.Status) {
			updatedAsk = ask
			return fmt.Errorf("%w: status=%s", ErrRunTerminal, run.Status)
		}
		if status == domain.WorkflowAskAnswered {
			if err := validateAskAnswer(run, ask.StepName, answer); err != nil {
				return err
			}
		}

		steps, err := ws.ListSteps(ctx, ask.WorkflowRunID)
		if err != nil {
			return err
		}
		stepIdx := -1
		for i := range steps {
			if steps[i].ID == ask.StepID || steps[i].Name == ask.StepName {
				stepIdx = i
				break
			}
		}
		now := r.now().UTC()
		if stepIdx >= 0 && waitStepExpired(steps[stepIdx], now) {
			return fmt.Errorf("%w: ask %q timed out", ErrAskNotPending, ask.ID)
		}

		answeredAt := now
		ask.Status = status
		ask.Choice = answer.Choice
		ask.Reason = answer.Reason
		ask.AnsweredAt = &answeredAt
		if err := ws.UpsertAsk(ctx, ask); err != nil {
			return err
		}
		updatedAsk = ask

		if stepIdx >= 0 {
			st := steps[stepIdx]
			completeAskStep(&st, ask.ID, answer.Choice, answer.Reason, now)
			if err := ws.UpsertStep(ctx, st); err != nil {
				return err
			}
			cp := st
			updatedStep = &cp
		}

		_, run.Detail = settledAskOutcome(ask)
		run.UpdatedAt = now
		if err := ws.UpsertRun(ctx, run); err != nil {
			return err
		}
		updatedRun = run
		return nil
	})
	if err != nil {
		return updatedAsk, err
	}

	event, _ := settledAskOutcome(updatedAsk)
	r.emit(event, updatedRun, updatedStep, &updatedAsk)
	if updatedStep != nil {
		r.emit(EventStepCompleted, updatedRun, updatedStep, &updatedAsk)
	}
	return updatedAsk, nil
}

func settledAskOutcome(ask domain.WorkflowAsk) (EventType, string) {
	if ask.Status == domain.WorkflowAskWithdrawn {
		return EventAskWithdrawn, fmt.Sprintf("ask %q withdrawn", ask.StepName)
	}
	return EventAskAnswered, fmt.Sprintf("ask %q answered: %s", ask.StepName, ask.Choice)
}

func validateAskAnswer(run domain.WorkflowRun, stepName string, answer AskAnswer) error {
	meta, err := decodePersistedMetadata(run)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(meta.Definition.Steps, func(s StepSpec) bool { return s.ID == stepName })
	if idx < 0 || len(meta.Definition.Steps[idx].Choices) == 0 {
		return nil
	}
	for _, ch := range meta.Definition.Steps[idx].Choices {
		if ch.Value != answer.Choice {
			continue
		}
		if ch.RequireReason && strings.TrimSpace(answer.Reason) == "" {
			return fmt.Errorf("reason is required for choice %q on ask %q", answer.Choice, stepName)
		}
		return nil
	}
	return fmt.Errorf("invalid choice %q for ask %q", answer.Choice, stepName)
}

func (r *Runner) Cancel(ctx context.Context, runID domain.WorkflowRunID, reason string) (domain.WorkflowRun, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled"
	}

	var updatedRun domain.WorkflowRun
	var cancelledAsks []domain.WorkflowAsk
	alreadyCancelled := false

	for {
		r.startMu.Lock()
		r.mu.Lock()
		act := r.active[runID]
		if act != nil {
			act.markCancelled(reason)
		}
		r.mu.Unlock()

		if act != nil {
			r.startMu.Unlock()
			select {
			case <-act.done:
			case <-ctx.Done():
				return domain.WorkflowRun{}, ctx.Err()
			}
			continue
		}

		now := r.now()
		err := r.store.WithTx(ctx, func(tx *store.Tx) error {
			ws := tx.Workflows()
			run, ok, err := ws.GetRun(ctx, runID)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
			}
			if run.Status == domain.WorkflowRunCompleted || run.Status == domain.WorkflowRunStopped {
				return fmt.Errorf("%w: status=%s", ErrRunTerminal, run.Status)
			}
			alreadyCancelled = run.Status == domain.WorkflowRunCancelled

			cancelledAsks, err = cancelPendingAsksTx(ctx, ws, runID, reason, now)
			if err != nil {
				return err
			}
			steps, err := ws.ListSteps(ctx, runID)
			if err != nil {
				return err
			}
			changedStep := false
			for _, st := range steps {
				if st.Status == domain.WorkflowStepRunning || st.Status == domain.WorkflowStepWaiting || st.Status == domain.WorkflowStepPending {
					finishStep(&st, domain.WorkflowStepCancelled, reason, now)
					if err := ws.UpsertStep(ctx, st); err != nil {
						return err
					}
					changedStep = true
				}
			}

			if err := ws.ReleaseRunPoolLeases(ctx, runID); err != nil {
				return err
			}
			if !alreadyCancelled || len(cancelledAsks) > 0 || changedStep {
				finishRun(&run, domain.WorkflowRunCancelled, reason, now, false)
				if err := ws.UpsertRun(ctx, run); err != nil {
					return err
				}
			}
			updatedRun = run
			return nil
		})
		r.startMu.Unlock()
		if err != nil {
			return domain.WorkflowRun{}, err
		}
		break
	}

	r.broadcastAllPoolWakes()
	for i := range cancelledAsks {
		r.emit(EventAskCancelled, updatedRun, nil, &cancelledAsks[i])
	}
	if !alreadyCancelled {
		r.emit(EventRunCancelled, updatedRun, nil, nil)
	}
	r.drainPending(updatedRun.WorkflowName)
	return updatedRun, nil
}

func (r *Runner) ListRuns(ctx context.Context, filter store.WorkflowRunFilter) ([]domain.WorkflowRun, error) {
	return r.workflows.ListRuns(ctx, filter)
}

func (r *Runner) GetRun(ctx context.Context, runID domain.WorkflowRunID) (RunDetail, bool, error) {
	var detail RunDetail
	var found bool
	err := r.store.ReadTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		run, ok, err := ws.GetRun(ctx, runID)
		if err != nil || !ok {
			return err
		}
		steps, err := ws.ListSteps(ctx, runID)
		if err != nil {
			return err
		}
		asks, err := ws.ListAsks(ctx, runID)
		if err != nil {
			return err
		}
		found = true
		detail = RunDetail{Run: run, Steps: steps, Asks: asks}
		return nil
	})
	if err != nil || !found {
		return RunDetail{}, found, err
	}
	return detail, true, nil
}

func (r *Runner) ListOpenAsks(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	return r.workflows.ListPendingAsks(ctx, runID)
}

func (r *Runner) releaseActive(runID domain.WorkflowRunID, act *activeRun) {
	r.mu.Lock()
	if cur, ok := r.active[runID]; ok && cur == act {
		delete(r.active, runID)
	}
	r.mu.Unlock()
	close(act.done)
}

func (r *Runner) activeCountLocked(name string) int {
	count := 0
	for _, a := range r.active {
		if a.workflowName == name {
			count++
		}
	}
	return count
}

func (r *Runner) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *Runner) isConcurrencyFullTx(ctx context.Context, ws *store.WorkflowStore, def Definition, excludeRunID domain.WorkflowRunID) (bool, error) {
	if def.Concurrency <= 0 {
		return false, nil
	}
	r.mu.Lock()
	inMem := r.activeCountLocked(def.Name)
	r.mu.Unlock()
	if inMem >= def.Concurrency {
		return true, nil
	}
	running, err := ws.ListRuns(ctx, store.WorkflowRunFilter{Status: domain.WorkflowRunRunning})
	if err != nil {
		return false, err
	}
	count := 0
	for _, run := range running {
		if run.WorkflowName == def.Name && run.ID != excludeRunID {
			count++
		}
	}
	return count >= def.Concurrency, nil
}

func (r *Runner) drainPending(workflowName string) {
	for {
		if r.isClosed() {
			return
		}
		prep, resumed, ok := r.claimNextPending(workflowName)
		if !ok {
			return
		}
		if resumed {
			r.emit(EventRunResumed, prep.run, nil, nil)
		} else {
			r.emit(EventRunStarted, prep.run, nil, nil)
		}
		go func(p *preparedRun) { _, _ = r.executeRun(p) }(prep)
	}
}

func (r *Runner) claimNextPending(workflowName string) (*preparedRun, bool, bool) {
	r.startMu.Lock()
	defer r.startMu.Unlock()

	if r.isClosed() {
		return nil, false, false
	}
	ctx := context.Background()
	var (
		prep    *preparedRun
		resumed bool
		act     *activeRun
		runID   domain.WorkflowRunID
	)
	err := r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		pending, err := ws.ListPendingRuns(ctx, workflowName)
		if err != nil {
			return err
		}
		for _, run := range pending {
			meta, err := decodePersistedMetadata(run)
			if err != nil {
				continue
			}
			def := meta.Definition
			normalizeDefinition(&def)
			if err := Validate(def); err != nil {
				continue
			}
			resolvedInputs, err := ResolveInputs(def, run.Inputs)
			if err != nil {
				continue
			}
			full, err := r.isConcurrencyFullTx(ctx, ws, def, run.ID)
			if err != nil {
				return err
			}
			if full {
				continue
			}
			runCtx, registered, regErr := r.registerActive(ctx, run.ID, def)
			if regErr != nil {
				continue
			}
			runID = run.ID
			act = registered
			resumed = run.CurrentStep > 0
			run.Status = domain.WorkflowRunRunning
			run.Detail = ""
			run.UpdatedAt = r.now()
			if err := ws.UpsertRun(ctx, run); err != nil {
				return err
			}
			prep = &preparedRun{ctx: runCtx, act: registered, run: run, def: def, workDir: meta.WorkDir, inputs: resolvedInputs}
			return nil
		}
		return nil
	})
	if err != nil || prep == nil {
		if act != nil {
			r.releaseActive(runID, act)
			act.cancel()
		}
		return nil, false, false
	}
	return prep, resumed, true
}

func (r *Runner) poolNotify(poolName string) <-chan struct{} {
	r.poolMu.Lock()
	defer r.poolMu.Unlock()
	if r.poolWake == nil {
		r.poolWake = make(map[string]chan struct{})
	}
	ch := r.poolWake[poolName]
	if ch == nil {
		ch = make(chan struct{})
		r.poolWake[poolName] = ch
	}
	return ch
}

func (r *Runner) broadcastPoolWake(poolName string) {
	r.poolMu.Lock()
	ch := r.poolWake[poolName]
	delete(r.poolWake, poolName)
	r.poolMu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (r *Runner) broadcastAllPoolWakes() {
	r.poolMu.Lock()
	wakes := r.poolWake
	r.poolWake = make(map[string]chan struct{})
	r.poolMu.Unlock()
	for _, ch := range wakes {
		close(ch)
	}
}

func (r *Runner) acquirePoolLease(
	ctx context.Context,
	poolName string,
	limit int,
	runID domain.WorkflowRunID,
	stepID domain.WorkflowStepID,
) (string, error) {
	leaseID := uuid.NewString()
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		notify := r.poolNotify(poolName)
		var acquired bool
		err := r.store.WithTx(ctx, func(tx *store.Tx) error {
			var txErr error
			acquired, txErr = tx.Workflows().AcquirePoolLease(ctx, leaseID, poolName, limit, runID, stepID, r.now())
			return txErr
		})
		if err != nil {
			return "", err
		}
		if acquired {
			return leaseID, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-notify:
		}
	}
}

func (r *Runner) releasePoolLease(ctx context.Context, poolName, leaseID string) {
	if leaseID == "" {
		return
	}
	_ = r.workflows.ReleasePoolLease(ctx, leaseID)
	r.broadcastPoolWake(poolName)
}

func findByDedupeKeyTx(
	ctx context.Context,
	ws *store.WorkflowStore,
	projectID domain.ProjectID,
	workflowName string,
	dedupeKey string,
) (domain.WorkflowRun, bool, error) {
	if dedupeKey == "" {
		return domain.WorkflowRun{}, false, nil
	}
	return ws.GetRunByIdempotencyKey(ctx, projectID, workflowName, dedupeKey)
}

func (r *Runner) StartTimeoutSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	r.mu.Lock()
	if r.closed || r.sweepStop != nil {
		r.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	r.sweepStop = stopCh
	r.sweepDone = doneCh
	r.mu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-ticker.C:
				_ = r.SweepTimeouts(ctx)
			}
		}
	}()
}

func (r *Runner) SweepTimeouts(ctx context.Context) error {
	now := r.now()
	if _, err := r.workflows.PurgeExpiredBufferedSignals(ctx, now); err != nil {
		return fmt.Errorf("workflow: purge expired buffered signals: %w", err)
	}
	runIDs, err := r.workflows.ListExpiredWaitRunIDs(ctx, now)
	if err != nil {
		return fmt.Errorf("workflow: list expired wait runs for timeout sweep: %w", err)
	}
	for _, runID := range runIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.expireRunWaitingSteps(ctx, runID, now); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) expireRunWaitingSteps(ctx context.Context, runID domain.WorkflowRunID, now time.Time) error {
	steps, err := r.workflows.ListSteps(ctx, runID)
	if err != nil {
		return err
	}
	hasExpired := slices.ContainsFunc(steps, func(st domain.WorkflowStep) bool {
		return st.Status == domain.WorkflowStepWaiting && st.WaitDeadline != nil && !st.WaitDeadline.After(now)
	})
	if !hasExpired {
		return nil
	}

	r.startMu.Lock()
	r.mu.Lock()
	_, isActive := r.active[runID]
	r.mu.Unlock()
	if isActive {
		r.startMu.Unlock()
		return nil
	}

	var updatedRun domain.WorkflowRun
	var expiredSteps []domain.WorkflowStep
	var cancelledAsks []domain.WorkflowAsk
	err = r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		run, ok, err := ws.GetRun(ctx, runID)
		if err != nil || !ok || domain.IsWorkflowRunTerminal(run.Status) || run.Status == domain.WorkflowRunRunning {
			return err
		}
		curSteps, err := ws.ListSteps(ctx, runID)
		if err != nil {
			return err
		}
		for _, st := range curSteps {
			if st.Status != domain.WorkflowStepWaiting || st.WaitDeadline == nil || st.WaitDeadline.After(now) {
				continue
			}
			detail := fmt.Sprintf("step %q timed out waiting for %s", st.Name, st.Kind)
			if st.Kind == domain.WorkflowStepAsk {
				ask, found, err := lookupStepAskTx(ctx, ws, runID, st.Name, st)
				if err != nil {
					return err
				}
				if found && ask.Status != domain.WorkflowAskPending {
					continue
				}
				asks, err := ws.ListPendingAsks(ctx, runID)
				if err != nil {
					return err
				}
				for _, ask := range asks {
					if ask.StepID != st.ID {
						continue
					}
					ask.Status = domain.WorkflowAskCancelled
					ask.Reason = detail
					ask.AnsweredAt = &now
					if err := ws.UpsertAsk(ctx, ask); err != nil {
						return err
					}
					cancelledAsks = append(cancelledAsks, ask)
				}
			}
			finishStep(&st, domain.WorkflowStepFailed, detail, now)
			if err := ws.UpsertStep(ctx, st); err != nil {
				return err
			}
			expiredSteps = append(expiredSteps, st)
		}
		if len(expiredSteps) == 0 {
			return nil
		}
		last := expiredSteps[len(expiredSteps)-1]
		run.Status = domain.WorkflowRunPaused
		run.Detail = fmt.Sprintf("step %q failed: %s", last.Name, last.Detail)
		run.UpdatedAt = now
		if err := ws.UpsertRun(ctx, run); err != nil {
			return err
		}
		updatedRun = run
		return nil
	})
	r.startMu.Unlock()
	if err != nil || len(expiredSteps) == 0 {
		return err
	}
	for i := range cancelledAsks {
		r.emit(EventAskCancelled, updatedRun, nil, &cancelledAsks[i])
	}
	for i := range expiredSteps {
		r.emit(EventStepFailed, updatedRun, &expiredSteps[i], nil)
	}
	r.emit(EventRunPaused, updatedRun, &expiredSteps[len(expiredSteps)-1], nil)
	return nil
}

func (r *Runner) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	sweepStop := r.sweepStop
	sweepDone := r.sweepDone
	r.sweepStop = nil
	r.sweepDone = nil
	pending := make([]<-chan struct{}, 0, len(r.active))
	for _, act := range r.active {
		act.cancel()
		pending = append(pending, act.done)
	}
	r.mu.Unlock()
	if sweepStop != nil {
		close(sweepStop)
	}
	if sweepDone != nil {
		select {
		case <-sweepDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
