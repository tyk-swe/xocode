package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

// Sentinel errors returned by Runner operations.
var (
	ErrRunNotFound      = errors.New("workflow run not found")
	ErrRunTerminal      = errors.New("workflow run is already in a terminal state")
	ErrRunAlreadyActive = errors.New("workflow run is already active")
	ErrRunCancelled     = errors.New("workflow run cancelled")
	ErrStepFailed       = errors.New("workflow step failed")
	ErrAskNotFound      = errors.New("workflow ask not found")
	ErrAskNotPending    = errors.New("workflow ask is not pending")
	ErrConcurrencyLimit = errors.New("workflow concurrency limit reached")
	ErrNoAgentRunner    = errors.New("workflow agent runner is not configured")
)

const maxShellOutputBytes = 1 << 20 // 1 MiB cap per stream

// AgentStepRequest describes an agent step execution delegated to the host runtime
// (e.g., internal/app wired to orchestrator.Engine) without introducing circular imports.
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
}

// AgentStepResult holds the outcome of an executed agent step.
type AgentStepResult struct {
	ThreadID domain.ThreadID
	Output   string
	Result   any
}

// AgentRunner executes `type: agent` workflow steps.
type AgentRunner interface {
	AdoptAgentStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, bool, error)
	RunAgentStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, error)
}

// AskAnswer captures a human response to an open WorkflowAsk gate.
type AskAnswer struct {
	Choice string `json:"choice"`
	Reason string `json:"reason,omitempty"`
}

// EventType identifies live lifecycle updates emitted by Runner for CLI/TUI consumers.
type EventType string

const (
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
	EventAskCancelled  EventType = "ask.cancelled"
)

// Event represents a live state transition emitted by Runner.
type Event struct {
	Type      EventType            `json:"type"`
	Run       domain.WorkflowRun   `json:"run"`
	Step      *domain.WorkflowStep `json:"step,omitempty"`
	Ask       *domain.WorkflowAsk  `json:"ask,omitempty"`
	Timestamp time.Time            `json:"timestamp"`
}

// RunDetail aggregates a persisted workflow run with its checkpointed steps and asks.
type RunDetail struct {
	Run   domain.WorkflowRun    `json:"run"`
	Steps []domain.WorkflowStep `json:"steps"`
	Asks  []domain.WorkflowAsk  `json:"asks"`
}

// RunnerOption configures optional Runner behavior.
type RunnerOption func(*Runner)

// WithOnEvent registers a synchronous callback invoked on workflow lifecycle events.
func WithOnEvent(fn func(Event)) RunnerOption {
	return func(r *Runner) {
		r.onEvent = fn
	}
}

// WithRetryDelay configures the pause duration between retries of a failed step.
func WithRetryDelay(d time.Duration) RunnerOption {
	return func(r *Runner) {
		if d >= 0 {
			r.retryDelay = d
		}
	}
}

// WithClock overrides the clock used for timestamps (useful in deterministic tests).
func WithClock(now func() time.Time) RunnerOption {
	return func(r *Runner) {
		if now != nil {
			r.now = now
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

// Runner executes declarative workflows with durable SQLite step checkpoints and human ask gates.
type Runner struct {
	store       *store.Store
	workflows   *store.WorkflowStore
	agentRunner AgentRunner
	onEvent     func(Event)
	retryDelay  time.Duration
	now         func() time.Time

	startMu sync.Mutex

	mu     sync.Mutex
	active map[domain.WorkflowRunID]*activeRun

	subMu  sync.Mutex
	nextID int
	subs   map[int]chan Event
}

// NewRunner constructs a durable workflow Runner backed by SQLite store st.
func NewRunner(st *store.Store, agentRunner AgentRunner, opts ...RunnerOption) *Runner {
	r := &Runner{
		store:       st,
		workflows:   st.Workflows(),
		agentRunner: agentRunner,
		now:         func() time.Time { return time.Now().UTC() },
		active:      make(map[domain.WorkflowRunID]*activeRun),
		subs:        make(map[int]chan Event),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Subscribe registers a live event stream for TUI/CLI consumers.
// Call the returned unsubscribe function when finished to release resources.
func (r *Runner) Subscribe(buffer int) (<-chan Event, func()) {
	if buffer <= 0 {
		buffer = 32
	}
	ch := make(chan Event, buffer)
	r.subMu.Lock()
	id := r.nextID
	r.nextID++
	r.subs[id] = ch
	r.subMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			r.subMu.Lock()
			if c, ok := r.subs[id]; ok {
				delete(r.subs, id)
				close(c)
			}
			r.subMu.Unlock()
		})
	}
	return ch, unsub
}

func (r *Runner) emit(typ EventType, run domain.WorkflowRun, step *domain.WorkflowStep, ask *domain.WorkflowAsk) {
	ev := Event{
		Type:      typ,
		Run:       run,
		Timestamp: r.now(),
	}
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
	for _, ch := range r.subs {
		select {
		case ch <- ev:
		default:
			// Drop when subscriber is saturated so slow UI never blocks workflow progress.
		}
	}
	r.subMu.Unlock()
}

// Start creates a durable WorkflowRun (deduplicating on dedupeKey when non-empty)
// and executes steps sequentially until completion, pause (ask/failure), or cancellation.
func (r *Runner) Start(
	ctx context.Context,
	def Definition,
	projectID domain.ProjectID,
	workDir string,
	inputs map[string]any,
	dedupeKey string,
) (domain.WorkflowRun, error) {
	normalizeDefinition(&def)
	if err := Validate(def); err != nil {
		return domain.WorkflowRun{}, err
	}
	resolvedInputs, err := ResolveInputs(def, inputs)
	if err != nil {
		return domain.WorkflowRun{}, err
	}

	r.startMu.Lock()
	if dedupeKey != "" {
		existing, found, err := r.findByDedupeKey(ctx, projectID, def.Name, dedupeKey)
		if err != nil {
			r.startMu.Unlock()
			return domain.WorkflowRun{}, err
		}
		if found {
			r.startMu.Unlock()
			return existing, nil
		}
	}

	if def.Concurrency > 0 && r.activeCountForWorkflow(def.Name) >= def.Concurrency {
		r.startMu.Unlock()
		return domain.WorkflowRun{}, fmt.Errorf("%w: %s (limit %d)", ErrConcurrencyLimit, def.Name, def.Concurrency)
	}

	now := r.now()
	runID := domain.NewWorkflowRunID()
	title := def.Name
	if def.Title != "" {
		initCtx := TemplateContext{
			RunID:        string(runID),
			WorkflowName: def.Name,
			WorkDir:      workDir,
			Inputs:       resolvedInputs,
			Steps:        map[string]StepTemplateData{},
		}
		rendered, err := RenderTemplate("title", def.Title, initCtx)
		if err != nil {
			r.startMu.Unlock()
			return domain.WorkflowRun{}, err
		}
		if strings.TrimSpace(rendered) != "" {
			title = rendered
		}
	}

	metaRaw, err := encodePersistedMetadata(def, workDir, dedupeKey)
	if err != nil {
		r.startMu.Unlock()
		return domain.WorkflowRun{}, err
	}

	run := domain.WorkflowRun{
		ID:            runID,
		ProjectID:     projectID,
		WorkflowName:  def.Name,
		Version:       def.Version,
		Title:         title,
		Status:        domain.WorkflowRunRunning,
		CurrentStep:   0,
		SourcePath:    def.SourcePath,
		DefinitionRaw: metaRaw,
		Inputs:        resolvedInputs,
		StartedAt:     now,
		UpdatedAt:     now,
	}
	if err := r.workflows.UpsertRun(ctx, run); err != nil {
		r.startMu.Unlock()
		return domain.WorkflowRun{}, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	act := &activeRun{
		workflowName: def.Name,
		cancel:       cancel,
		done:         make(chan struct{}),
	}
	r.mu.Lock()
	r.active[run.ID] = act
	r.mu.Unlock()
	r.startMu.Unlock()

	r.emit(EventRunStarted, run, nil, nil)
	return r.executeRun(runCtx, act, run, def, workDir, resolvedInputs)
}

// Resume loads persisted state for runID, skips already-completed/skipped steps
// (rehydrating their outputs into the template context), and continues execution
// from the paused, failed, or interrupted step.
func (r *Runner) Resume(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, error) {
	run, ok, err := r.workflows.GetRun(ctx, runID)
	if err != nil {
		return domain.WorkflowRun{}, err
	}
	if !ok {
		return domain.WorkflowRun{}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if !domain.CanResumeWorkflowRun(run.Status) {
		return run, fmt.Errorf("%w: status=%s", ErrRunTerminal, run.Status)
	}

	meta, err := decodePersistedMetadata(run)
	if err != nil {
		return run, err
	}
	def := meta.Definition
	normalizeDefinition(&def)
	if err := Validate(def); err != nil {
		return run, err
	}
	resolvedInputs, err := ResolveInputs(def, run.Inputs)
	if err != nil {
		return run, err
	}

	r.startMu.Lock()
	r.mu.Lock()
	if _, already := r.active[runID]; already {
		r.mu.Unlock()
		r.startMu.Unlock()
		return run, fmt.Errorf("%w: %s", ErrRunAlreadyActive, runID)
	}
	if def.Concurrency > 0 && r.activeCountLocked(def.Name) >= def.Concurrency {
		r.mu.Unlock()
		r.startMu.Unlock()
		return run, fmt.Errorf("%w: %s (limit %d)", ErrConcurrencyLimit, def.Name, def.Concurrency)
	}

	runCtx, cancel := context.WithCancel(ctx)
	act := &activeRun{
		workflowName: def.Name,
		cancel:       cancel,
		done:         make(chan struct{}),
	}
	r.active[runID] = act
	r.mu.Unlock()
	r.startMu.Unlock()

	run.Status = domain.WorkflowRunRunning
	run.Detail = ""
	run.UpdatedAt = r.now()
	if err := r.workflows.UpsertRun(ctx, run); err != nil {
		r.releaseActive(runID, act)
		cancel()
		return run, err
	}

	r.emit(EventRunResumed, run, nil, nil)
	return r.executeRun(runCtx, act, run, def, meta.WorkDir, resolvedInputs)
}

// AnswerAsk records a human answer to a pending WorkflowAsk in SQLite and unblocks its step.
func (r *Runner) AnswerAsk(
	ctx context.Context,
	runID domain.WorkflowRunID,
	askID domain.WorkflowAskID,
	answer AskAnswer,
) (domain.WorkflowAsk, error) {
	ask, ok, err := r.workflows.GetAsk(ctx, askID)
	if err != nil {
		return domain.WorkflowAsk{}, err
	}
	if !ok {
		return domain.WorkflowAsk{}, fmt.Errorf("%w: %s", ErrAskNotFound, askID)
	}
	if runID != "" && ask.WorkflowRunID != runID {
		return domain.WorkflowAsk{}, fmt.Errorf("ask %s does not belong to run %s", askID, runID)
	}
	if ask.Status != domain.WorkflowAskPending {
		return ask, fmt.Errorf("%w: status=%s", ErrAskNotPending, ask.Status)
	}

	run, ok, err := r.workflows.GetRun(ctx, ask.WorkflowRunID)
	if err != nil {
		return domain.WorkflowAsk{}, err
	}
	if !ok {
		return domain.WorkflowAsk{}, fmt.Errorf("%w: %s", ErrRunNotFound, ask.WorkflowRunID)
	}
	if domain.IsWorkflowRunTerminal(run.Status) {
		return ask, fmt.Errorf("%w: status=%s", ErrRunTerminal, run.Status)
	}

	meta, err := decodePersistedMetadata(run)
	if err == nil {
		if spec, found := findStepSpec(meta.Definition, ask.StepName); found && len(spec.Choices) > 0 {
			var matched *AskChoiceSpec
			for i := range spec.Choices {
				if spec.Choices[i].Value == answer.Choice {
					matched = &spec.Choices[i]
					break
				}
			}
			if matched == nil {
				return domain.WorkflowAsk{}, fmt.Errorf("invalid choice %q for ask %q", answer.Choice, ask.StepName)
			}
			if matched.RequireReason && strings.TrimSpace(answer.Reason) == "" {
				return domain.WorkflowAsk{}, fmt.Errorf("reason is required for choice %q on ask %q", answer.Choice, ask.StepName)
			}
		}
	}

	now := r.now()
	var updatedAsk domain.WorkflowAsk
	var updatedStep *domain.WorkflowStep

	err = r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		changed, err := ws.AnswerAsk(ctx, askID, answer.Choice, answer.Reason, now)
		if err != nil {
			return err
		}
		if !changed {
			return ErrAskNotPending
		}
		var found bool
		updatedAsk, found, err = ws.GetAsk(ctx, askID)
		if err != nil {
			return err
		}
		if !found {
			return ErrAskNotFound
		}

		steps, err := ws.ListSteps(ctx, ask.WorkflowRunID)
		if err != nil {
			return err
		}
		for _, st := range steps {
			if st.ID == ask.StepID || st.Name == ask.StepName {
				st.Status = domain.WorkflowStepCompleted
				st.Output = answer.Choice
				st.Detail = answer.Reason
				st.Result = map[string]any{
					"askId":  string(ask.ID),
					"choice": answer.Choice,
					"reason": answer.Reason,
				}
				end := now
				st.EndedAt = &end
				st.UpdatedAt = now
				if err := ws.UpsertStep(ctx, st); err != nil {
					return err
				}
				cp := st
				updatedStep = &cp
				break
			}
		}

		run.Detail = fmt.Sprintf("ask %q answered: %s", ask.StepName, answer.Choice)
		run.UpdatedAt = now
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		return domain.WorkflowAsk{}, err
	}

	r.emit(EventAskAnswered, run, updatedStep, &updatedAsk)
	if updatedStep != nil {
		r.emit(EventStepCompleted, run, updatedStep, &updatedAsk)
	}
	return updatedAsk, nil
}

// Cancel stops any in-flight execution of runID and durably marks the run, active steps,
// and any open asks as cancelled.
func (r *Runner) Cancel(ctx context.Context, runID domain.WorkflowRunID, reason string) (domain.WorkflowRun, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled"
	}

	r.mu.Lock()
	act := r.active[runID]
	if act != nil {
		act.markCancelled(reason)
	}
	r.mu.Unlock()

	if act != nil {
		select {
		case <-act.done:
		case <-ctx.Done():
			return domain.WorkflowRun{}, ctx.Err()
		}
	}

	now := r.now()
	var updatedRun domain.WorkflowRun
	var cancelledAsks []domain.WorkflowAsk
	alreadyCancelled := false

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

		pendingAsks, err := ws.ListPendingAsks(ctx, runID)
		if err != nil {
			return err
		}
		for _, ask := range pendingAsks {
			ask.Status = domain.WorkflowAskCancelled
			ask.Reason = reason
			end := now
			ask.AnsweredAt = &end
			if err := ws.UpsertAsk(ctx, ask); err != nil {
				return err
			}
			cancelledAsks = append(cancelledAsks, ask)
		}

		steps, err := ws.ListSteps(ctx, runID)
		if err != nil {
			return err
		}
		for _, st := range steps {
			if st.Status == domain.WorkflowStepRunning || st.Status == domain.WorkflowStepWaiting || st.Status == domain.WorkflowStepPending {
				st.Status = domain.WorkflowStepCancelled
				st.Detail = reason
				end := now
				st.EndedAt = &end
				st.UpdatedAt = now
				if err := ws.UpsertStep(ctx, st); err != nil {
					return err
				}
			}
		}

		run.Status = domain.WorkflowRunCancelled
		run.Detail = reason
		if run.EndedAt == nil {
			end := now
			run.EndedAt = &end
		}
		run.UpdatedAt = now
		if err := ws.UpsertRun(ctx, run); err != nil {
			return err
		}
		updatedRun = run
		return nil
	})
	if err != nil {
		return domain.WorkflowRun{}, err
	}

	for i := range cancelledAsks {
		r.emit(EventAskCancelled, updatedRun, nil, &cancelledAsks[i])
	}
	if !alreadyCancelled {
		r.emit(EventRunCancelled, updatedRun, nil, nil)
	}
	return updatedRun, nil
}

// ListRuns returns persisted workflow runs matching filter (newest first).
func (r *Runner) ListRuns(ctx context.Context, filter store.WorkflowRunFilter) ([]domain.WorkflowRun, error) {
	return r.workflows.ListRuns(ctx, filter)
}

// GetRun loads a WorkflowRun along with its persisted steps and asks.
func (r *Runner) GetRun(ctx context.Context, runID domain.WorkflowRunID) (RunDetail, bool, error) {
	run, ok, err := r.workflows.GetRun(ctx, runID)
	if err != nil || !ok {
		return RunDetail{}, ok, err
	}
	steps, err := r.workflows.ListSteps(ctx, runID)
	if err != nil {
		return RunDetail{}, false, err
	}

	asksByID := make(map[domain.WorkflowAskID]domain.WorkflowAsk)
	pending, err := r.workflows.ListPendingAsks(ctx, runID)
	if err != nil {
		return RunDetail{}, false, err
	}
	for _, a := range pending {
		asksByID[a.ID] = a
	}
	for _, st := range steps {
		if askID := extractAskID(st.Result); askID != "" {
			if _, exists := asksByID[askID]; !exists {
				if a, found, err := r.workflows.GetAsk(ctx, askID); err == nil && found {
					asksByID[a.ID] = a
				}
			}
		}
	}
	asks := make([]domain.WorkflowAsk, 0, len(asksByID))
	for _, a := range asksByID {
		asks = append(asks, a)
	}
	sort.Slice(asks, func(i, j int) bool {
		if !asks[i].AskedAt.Equal(asks[j].AskedAt) {
			return asks[i].AskedAt.Before(asks[j].AskedAt)
		}
		return asks[i].ID < asks[j].ID
	})

	return RunDetail{
		Run:   run,
		Steps: steps,
		Asks:  asks,
	}, true, nil
}

// ListOpenAsks returns pending human asks (all runs if runID is empty).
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

func (r *Runner) activeCountForWorkflow(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeCountLocked(name)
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

func (r *Runner) findByDedupeKey(
	ctx context.Context,
	projectID domain.ProjectID,
	workflowName string,
	dedupeKey string,
) (domain.WorkflowRun, bool, error) {
	runs, err := r.workflows.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID})
	if err != nil {
		return domain.WorkflowRun{}, false, err
	}
	for _, run := range runs {
		if run.WorkflowName != workflowName {
			continue
		}
		meta, err := decodePersistedMetadata(run)
		if err != nil {
			continue
		}
		if meta.DedupeKey == dedupeKey {
			return run, true, nil
		}
	}
	return domain.WorkflowRun{}, false, nil
}

func (r *Runner) executeRun(
	runCtx context.Context,
	act *activeRun,
	run domain.WorkflowRun,
	def Definition,
	workDir string,
	inputs map[string]any,
) (domain.WorkflowRun, error) {
	defer func() {
		act.cancel()
		r.releaseActive(run.ID, act)
	}()

	// Use an uncancellable persistence context for durable state transitions so
	// cancellations/timeouts still record cleanly to SQLite.
	persistCtx := context.Background()

	persistedSteps, err := r.workflows.ListSteps(persistCtx, run.ID)
	if err != nil {
		return run, err
	}
	stepsByName := make(map[string]domain.WorkflowStep, len(persistedSteps))
	for _, st := range persistedSteps {
		stepsByName[st.Name] = st
	}

	stepIndexByID := make(map[string]int, len(def.Steps))
	for idx, sp := range def.Steps {
		stepIndexByID[sp.ID] = idx
	}

	tmplCtx := TemplateContext{
		RunID:        string(run.ID),
		WorkflowName: def.Name,
		WorkDir:      workDir,
		Inputs:       inputs,
		Steps:        make(map[string]StepTemplateData, len(def.Steps)),
	}

	var lastOutput string

	for i := 0; i < len(def.Steps); i++ {
		if cancelled, reason := r.checkCancelled(runCtx, act); cancelled {
			run, err = r.markRunCancelled(persistCtx, run, nil, reason)
			if err != nil {
				return run, err
			}
			return run, ErrRunCancelled
		}

		spec := def.Steps[i]
		existing, hasExisting := stepsByName[spec.ID]

		// 1. Skip steps that already finished cleanly, rehydrating their outputs.
		if hasExisting && (existing.Status == domain.WorkflowStepCompleted || existing.Status == domain.WorkflowStepSkipped) {
			data := stepToTemplateData(existing)
			tmplCtx.Steps[spec.ID] = data
			if existing.Status == domain.WorkflowStepCompleted {
				lastOutput = existing.Output
			}

			// If this was an ask step answered while paused at CurrentStep, apply on_choice routing.
			if spec.Type == StepTypeAsk && existing.Status == domain.WorkflowStepCompleted && i == run.CurrentStep {
				nextIdx, termRun, done, routeErr := r.applyAskRouting(persistCtx, run, def, spec, i, data.Choice, stepIndexByID, stepsByName, &tmplCtx)
				if routeErr != nil {
					return run, routeErr
				}
				run = termRun
				if done {
					return run, nil
				}
				if nextIdx > i+1 {
					i = nextIdx - 1
				}
			}
			continue
		}

		// 2. If resuming an ask step still marked waiting, inspect the persisted WorkflowAsk.
		if hasExisting && spec.Type == StepTypeAsk && existing.Status == domain.WorkflowStepWaiting {
			askID := extractAskID(existing.Result)
			var ask domain.WorkflowAsk
			var found bool
			if askID != "" {
				ask, found, err = r.workflows.GetAsk(persistCtx, askID)
				if err != nil {
					return run, err
				}
			} else {
				pending, listErr := r.workflows.ListPendingAsks(persistCtx, run.ID)
				if listErr != nil {
					return run, listErr
				}
				for _, p := range pending {
					if p.StepID == existing.ID || p.StepName == spec.ID {
						ask = p
						found = true
						break
					}
				}
			}
			if found {
				switch ask.Status {
				case domain.WorkflowAskPending:
					now := r.now()
					run.Status = domain.WorkflowRunPaused
					run.CurrentStep = i
					run.Detail = fmt.Sprintf("waiting for ask %q", spec.ID)
					run.UpdatedAt = now
					if err := r.workflows.UpsertRun(persistCtx, run); err != nil {
						return run, err
					}
					r.emit(EventRunPaused, run, &existing, &ask)
					return run, nil

				case domain.WorkflowAskCancelled:
					run, err = r.markRunCancelled(persistCtx, run, &existing, ask.Reason)
					if err != nil {
						return run, err
					}
					return run, ErrRunCancelled

				case domain.WorkflowAskAnswered:
					now := r.now()
					existing.Status = domain.WorkflowStepCompleted
					existing.Output = ask.Choice
					existing.Detail = ask.Reason
					existing.Result = map[string]any{
						"askId":  string(ask.ID),
						"choice": ask.Choice,
						"reason": ask.Reason,
					}
					end := now
					existing.EndedAt = &end
					existing.UpdatedAt = now
					if err := r.workflows.UpsertStep(persistCtx, existing); err != nil {
						return run, err
					}
					stepsByName[spec.ID] = existing
					data := stepToTemplateData(existing)
					tmplCtx.Steps[spec.ID] = data
					lastOutput = existing.Output
					r.emit(EventStepCompleted, run, &existing, &ask)

					nextIdx, termRun, done, routeErr := r.applyAskRouting(persistCtx, run, def, spec, i, ask.Choice, stepIndexByID, stepsByName, &tmplCtx)
					if routeErr != nil {
						return run, routeErr
					}
					run = termRun
					if done {
						return run, nil
					}
					if nextIdx > i+1 {
						i = nextIdx - 1
					}
					continue
				}
			}
		}

		// 3. Evaluate optional `when` condition before running the step.
		if spec.When != "" {
			shouldRun, whenErr := EvalWhen(spec.When, tmplCtx)
			if whenErr != nil {
				step := r.prepareStepRecord(run.ID, i, spec, existing, hasExisting)
				return r.pauseOnStepFailure(persistCtx, run, step, i, whenErr)
			}
			if !shouldRun {
				now := r.now()
				step := r.prepareStepRecord(run.ID, i, spec, existing, hasExisting)
				step.Status = domain.WorkflowStepSkipped
				step.Detail = "skipped by when condition"
				end := now
				step.EndedAt = &end
				step.UpdatedAt = now
				if err := r.workflows.UpsertStep(persistCtx, step); err != nil {
					return run, err
				}
				stepsByName[spec.ID] = step
				tmplCtx.Steps[spec.ID] = stepToTemplateData(step)
				run.CurrentStep = i + 1
				run.UpdatedAt = now
				if err := r.workflows.UpsertRun(persistCtx, run); err != nil {
					return run, err
				}
				r.emit(EventStepSkipped, run, &step, nil)
				continue
			}
		}

		step := r.prepareStepRecord(run.ID, i, spec, existing, hasExisting)
		run.CurrentStep = i
		run.UpdatedAt = r.now()
		if err := r.workflows.UpsertRun(persistCtx, run); err != nil {
			return run, err
		}

		// 4. Ask step pauses durably until answered.
		if spec.Type == StepTypeAsk {
			return r.pauseForAsk(persistCtx, run, step, spec, i, tmplCtx)
		}

		// 5. Execute shell or agent step with retries and checkpointing.
		maxAttempts := 1 + spec.Retries
		var lastErr error
		succeeded := false

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if attempt > 1 {
				if cancelled, reason := r.checkCancelled(runCtx, act); cancelled {
					run, err = r.markRunCancelled(persistCtx, run, &step, reason)
					if err != nil {
						return run, err
					}
					return run, ErrRunCancelled
				}
				if r.retryDelay > 0 {
					timer := time.NewTimer(r.retryDelay)
					select {
					case <-timer.C:
					case <-runCtx.Done():
						timer.Stop()
						_, reason := r.checkCancelled(runCtx, act)
						run, err = r.markRunCancelled(persistCtx, run, &step, reason)
						if err != nil {
							return run, err
						}
						return run, ErrRunCancelled
					}
				}
			}

			startNow := r.now()
			step.Attempts++
			step.Status = domain.WorkflowStepRunning
			step.Detail = ""
			step.StartedAt = &startNow
			step.EndedAt = nil
			step.UpdatedAt = startNow
			if err := r.workflows.UpsertStep(persistCtx, step); err != nil {
				return run, err
			}
			r.emit(EventStepStarted, run, &step, nil)

			stepCtx := runCtx
			var stepCancel context.CancelFunc
			if spec.Timeout != "" {
				if dur, parseErr := time.ParseDuration(spec.Timeout); parseErr == nil && dur > 0 {
					stepCtx, stepCancel = context.WithTimeout(runCtx, dur)
				}
			}

			var execErr error
			switch spec.Type {
			case StepTypeShell:
				execErr = r.runShellStep(stepCtx, &step, spec, workDir, tmplCtx)
			case StepTypeAgent:
				execErr = r.runAgentStep(stepCtx, &step, run, spec, workDir, tmplCtx)
			default:
				execErr = fmt.Errorf("unsupported step type %q", spec.Type)
			}

			if stepCancel != nil {
				stepCancel()
			}

			if execErr == nil {
				endNow := r.now()
				step.Status = domain.WorkflowStepCompleted
				step.Detail = ""
				step.EndedAt = &endNow
				step.UpdatedAt = endNow
				if err := r.workflows.UpsertStep(persistCtx, step); err != nil {
					return run, err
				}
				stepsByName[spec.ID] = step
				tmplCtx.Steps[spec.ID] = stepToTemplateData(step)
				lastOutput = step.Output

				run.CurrentStep = i + 1
				run.UpdatedAt = endNow
				if err := r.workflows.UpsertRun(persistCtx, run); err != nil {
					return run, err
				}
				r.emit(EventStepCompleted, run, &step, nil)
				succeeded = true
				break
			}

			// Distinguish run cancellation from step-local errors/timeouts.
			if cancelled, reason := r.checkCancelled(runCtx, act); cancelled {
				run, err = r.markRunCancelled(persistCtx, run, &step, reason)
				if err != nil {
					return run, err
				}
				return run, ErrRunCancelled
			}

			lastErr = execErr
		}

		if !succeeded {
			return r.pauseOnStepFailure(persistCtx, run, step, i, lastErr)
		}
	}

	// All steps finished cleanly!
	endNow := r.now()
	stepOutputs := make(map[string]string, len(tmplCtx.Steps))
	for id, st := range tmplCtx.Steps {
		stepOutputs[id] = st.Output
	}
	run.Status = domain.WorkflowRunCompleted
	run.CurrentStep = len(def.Steps)
	run.Detail = ""
	run.Result = map[string]any{
		"steps":      stepOutputs,
		"lastOutput": lastOutput,
	}
	run.EndedAt = &endNow
	run.UpdatedAt = endNow
	if err := r.workflows.UpsertRun(persistCtx, run); err != nil {
		return run, err
	}
	r.emit(EventRunCompleted, run, nil, nil)
	return run, nil
}

func (r *Runner) applyAskRouting(
	ctx context.Context,
	run domain.WorkflowRun,
	def Definition,
	spec StepSpec,
	stepIdx int,
	choice string,
	stepIndexByID map[string]int,
	stepsByName map[string]domain.WorkflowStep,
	tmplCtx *TemplateContext,
) (int, domain.WorkflowRun, bool, error) {
	action := spec.OnChoice[choice]
	switch action {
	case "", "continue":
		return stepIdx + 1, run, false, nil

	case "stop":
		now := r.now()
		run.Status = domain.WorkflowRunStopped
		run.Detail = fmt.Sprintf("stopped by choice %q on step %q", choice, spec.ID)
		run.EndedAt = &now
		run.UpdatedAt = now
		if err := r.workflows.UpsertRun(ctx, run); err != nil {
			return 0, run, false, err
		}
		r.emit(EventRunStopped, run, nil, nil)
		return 0, run, true, nil

	case "cancel":
		now := r.now()
		run.Status = domain.WorkflowRunCancelled
		run.Detail = fmt.Sprintf("cancelled by choice %q on step %q", choice, spec.ID)
		run.EndedAt = &now
		run.UpdatedAt = now
		if err := r.workflows.UpsertRun(ctx, run); err != nil {
			return 0, run, false, err
		}
		r.emit(EventRunCancelled, run, nil, nil)
		return 0, run, true, nil

	default:
		targetIdx, ok := stepIndexByID[action]
		if !ok || targetIdx <= stepIdx {
			return stepIdx + 1, run, false, nil
		}
		now := r.now()
		for k := stepIdx + 1; k < targetIdx; k++ {
			skipSpec := def.Steps[k]
			existing, hasExisting := stepsByName[skipSpec.ID]
			st := r.prepareStepRecord(run.ID, k, skipSpec, existing, hasExisting)
			st.Status = domain.WorkflowStepSkipped
			st.Detail = fmt.Sprintf("skipped by choice %q on step %q", choice, spec.ID)
			end := now
			st.EndedAt = &end
			st.UpdatedAt = now
			if err := r.workflows.UpsertStep(ctx, st); err != nil {
				return 0, run, false, err
			}
			stepsByName[skipSpec.ID] = st
			tmplCtx.Steps[skipSpec.ID] = stepToTemplateData(st)
			r.emit(EventStepSkipped, run, &st, nil)
		}
		run.CurrentStep = targetIdx
		run.UpdatedAt = now
		if err := r.workflows.UpsertRun(ctx, run); err != nil {
			return 0, run, false, err
		}
		return targetIdx, run, false, nil
	}
}

func (r *Runner) pauseForAsk(
	ctx context.Context,
	run domain.WorkflowRun,
	step domain.WorkflowStep,
	spec StepSpec,
	stepIdx int,
	tmplCtx TemplateContext,
) (domain.WorkflowRun, error) {
	renderedTitle, err := RenderTemplate(spec.ID+".title", spec.Title, tmplCtx)
	if err != nil {
		return r.pauseOnStepFailure(ctx, run, step, stepIdx, err)
	}
	renderedPrompt, err := RenderTemplate(spec.ID+".prompt", spec.Prompt, tmplCtx)
	if err != nil {
		return r.pauseOnStepFailure(ctx, run, step, stepIdx, err)
	}

	question := renderedPrompt
	if renderedTitle != "" && renderedPrompt != "" {
		question = renderedTitle + "\n\n" + renderedPrompt
	} else if renderedTitle != "" {
		question = renderedTitle
	}

	options := make([]domain.WorkflowAskOption, 0, len(spec.Choices))
	for _, ch := range spec.Choices {
		options = append(options, ch.ToDomainOption())
	}

	now := r.now()
	ask := domain.WorkflowAsk{
		ID:            domain.NewWorkflowAskID(),
		WorkflowRunID: run.ID,
		StepID:        step.ID,
		StepName:      spec.ID,
		Status:        domain.WorkflowAskPending,
		Question:      question,
		Choices:       options,
		AskedAt:       now,
	}

	step.Attempts++
	step.Status = domain.WorkflowStepWaiting
	step.Detail = renderedTitle
	if step.Detail == "" {
		step.Detail = renderedPrompt
	}
	step.StartedAt = &now
	step.UpdatedAt = now
	step.Result = map[string]any{
		"askId":  string(ask.ID),
		"title":  renderedTitle,
		"prompt": renderedPrompt,
	}

	run.Status = domain.WorkflowRunPaused
	run.CurrentStep = stepIdx
	run.Detail = fmt.Sprintf("waiting for ask %q", spec.ID)
	run.UpdatedAt = now

	err = r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if err := ws.UpsertStep(ctx, step); err != nil {
			return err
		}
		if err := ws.UpsertAsk(ctx, ask); err != nil {
			return err
		}
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		return run, err
	}

	r.emit(EventAskCreated, run, &step, &ask)
	r.emit(EventRunPaused, run, &step, &ask)
	return run, nil
}

func (r *Runner) pauseOnStepFailure(
	ctx context.Context,
	run domain.WorkflowRun,
	step domain.WorkflowStep,
	stepIdx int,
	stepErr error,
) (domain.WorkflowRun, error) {
	now := r.now()
	step.Status = domain.WorkflowStepFailed
	step.Detail = stepErr.Error()
	end := now
	step.EndedAt = &end
	step.UpdatedAt = now

	run.Status = domain.WorkflowRunPaused
	run.CurrentStep = stepIdx
	run.Detail = fmt.Sprintf("step %q failed: %v", step.Name, stepErr)
	run.UpdatedAt = now

	err := r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if err := ws.UpsertStep(ctx, step); err != nil {
			return err
		}
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		return run, err
	}

	r.emit(EventStepFailed, run, &step, nil)
	r.emit(EventRunPaused, run, &step, nil)
	return run, fmt.Errorf("%w: step %q: %v", ErrStepFailed, step.Name, stepErr)
}

func (r *Runner) markRunCancelled(
	ctx context.Context,
	run domain.WorkflowRun,
	step *domain.WorkflowStep,
	reason string,
) (domain.WorkflowRun, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled"
	}
	now := r.now()
	var cancelledAsks []domain.WorkflowAsk

	err := r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if step != nil {
			step.Status = domain.WorkflowStepCancelled
			step.Detail = reason
			end := now
			step.EndedAt = &end
			step.UpdatedAt = now
			if err := ws.UpsertStep(ctx, *step); err != nil {
				return err
			}
		}

		pending, err := ws.ListPendingAsks(ctx, run.ID)
		if err != nil {
			return err
		}
		for _, ask := range pending {
			ask.Status = domain.WorkflowAskCancelled
			ask.Reason = reason
			end := now
			ask.AnsweredAt = &end
			if err := ws.UpsertAsk(ctx, ask); err != nil {
				return err
			}
			cancelledAsks = append(cancelledAsks, ask)
		}

		run.Status = domain.WorkflowRunCancelled
		run.Detail = reason
		end := now
		run.EndedAt = &end
		run.UpdatedAt = now
		return ws.UpsertRun(ctx, run)
	})
	if err != nil {
		return run, err
	}

	for i := range cancelledAsks {
		r.emit(EventAskCancelled, run, step, &cancelledAsks[i])
	}
	r.emit(EventRunCancelled, run, step, nil)
	return run, nil
}

func (r *Runner) checkCancelled(runCtx context.Context, act *activeRun) (bool, string) {
	if cancelled, reason := act.isCancelled(); cancelled {
		if reason == "" {
			reason = "cancelled"
		}
		return true, reason
	}
	if err := runCtx.Err(); err != nil {
		return true, err.Error()
	}
	return false, ""
}

func (r *Runner) prepareStepRecord(
	runID domain.WorkflowRunID,
	ordinal int,
	spec StepSpec,
	existing domain.WorkflowStep,
	hasExisting bool,
) domain.WorkflowStep {
	if hasExisting {
		existing.Ordinal = ordinal
		existing.Name = spec.ID
		existing.Kind = domain.WorkflowStepKind(spec.Type)
		return existing
	}
	return domain.WorkflowStep{
		ID:            domain.NewWorkflowStepID(),
		WorkflowRunID: runID,
		Ordinal:       ordinal,
		Name:          spec.ID,
		Kind:          domain.WorkflowStepKind(spec.Type),
		Status:        domain.WorkflowStepPending,
		UpdatedAt:     r.now(),
	}
}

func (r *Runner) runShellStep(
	ctx context.Context,
	step *domain.WorkflowStep,
	spec StepSpec,
	workDir string,
	tmplCtx TemplateContext,
) error {
	renderedCmd, err := RenderTemplate(spec.ID+".cmd", spec.EffectiveCmd(), tmplCtx)
	if err != nil {
		return err
	}

	cwd := workDir
	if spec.Cwd != "" {
		renderedCwd, err := RenderTemplate(spec.ID+".cwd", spec.Cwd, tmplCtx)
		if err != nil {
			return err
		}
		if filepath.IsAbs(renderedCwd) || workDir == "" {
			cwd = renderedCwd
		} else {
			cwd = filepath.Join(workDir, renderedCwd)
		}
	}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", renderedCmd)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", renderedCmd)
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	configureShellCommand(cmd)

	env := append([]string{}, os.Environ()...)
	env = append(env,
		"XOCODE_WORKFLOW_RUN_ID="+tmplCtx.RunID,
		"XOCODE_WORKFLOW_NAME="+tmplCtx.WorkflowName,
		"XOCODE_WORKFLOW_STEP_ID="+spec.ID,
	)
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val, err := RenderTemplate(spec.ID+".env."+k, spec.Env[k], tmplCtx)
			if err != nil {
				return err
			}
			env = append(env, k+"="+val)
		}
	}
	cmd.Env = env

	stdoutBuf := &cappedBuffer{limit: maxShellOutputBytes}
	stderrBuf := &cappedBuffer{limit: maxShellOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()

	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	stdoutStr := stdoutBuf.String()
	stderrStr := stderrBuf.String()
	output := strings.TrimRight(stdoutStr, "\r\n")
	if output == "" && stderrStr != "" {
		output = strings.TrimRight(stderrStr, "\r\n")
	}

	step.ExitCode = &exitCode
	step.Output = output
	step.Result = map[string]any{
		"stdout":   stdoutStr,
		"stderr":   stderrStr,
		"exitCode": exitCode,
	}

	if runErr != nil {
		if stderrTrim := strings.TrimSpace(stderrStr); stderrTrim != "" {
			return fmt.Errorf("shell command exited with code %d: %s", exitCode, stderrTrim)
		}
		return fmt.Errorf("shell command failed (exit %d): %w", exitCode, runErr)
	}
	return nil
}

func (r *Runner) runAgentStep(
	ctx context.Context,
	step *domain.WorkflowStep,
	run domain.WorkflowRun,
	spec StepSpec,
	workDir string,
	tmplCtx TemplateContext,
) error {
	if r.agentRunner == nil {
		return ErrNoAgentRunner
	}
	renderedPrompt, err := RenderTemplate(spec.ID+".prompt", spec.Prompt, tmplCtx)
	if err != nil {
		return err
	}

	req := AgentStepRequest{
		RunID:           run.ID,
		WorkflowName:    run.WorkflowName,
		StepID:          spec.ID,
		StepName:        spec.DisplayName(),
		ProjectID:       run.ProjectID,
		WorkDir:         workDir,
		Prompt:          renderedPrompt,
		Provider:        spec.Provider,
		Model:           spec.Model,
		RuntimeMode:     spec.RuntimeMode,
		InteractionMode: spec.InteractionMode,
		UseWorktree:     spec.Worktree,
	}

	previous := step.ThreadID
	if previous != nil {
		req.ThreadID = *previous
		res, adopted, err := r.agentRunner.AdoptAgentStep(ctx, req)
		if err != nil {
			return err
		}
		if adopted {
			recordAgentResult(step, res)
			return nil
		}
	}

	req.ThreadID = domain.NewThreadID()
	step.ThreadID = &req.ThreadID
	if err := r.workflows.UpsertStep(context.WithoutCancel(ctx), *step); err != nil {
		return err
	}

	res, err := r.agentRunner.RunAgentStep(ctx, req)
	if err != nil && res.ThreadID == "" {
		step.ThreadID = previous
	}
	recordAgentResult(step, res)
	return err
}

func recordAgentResult(step *domain.WorkflowStep, res AgentStepResult) {
	if res.ThreadID != "" {
		tid := res.ThreadID
		step.ThreadID = &tid
	}
	if res.Output != "" {
		step.Output = res.Output
	}
	if res.Result != nil {
		step.Result = res.Result
	}
}

func encodePersistedMetadata(def Definition, workDir, dedupeKey string) (string, error) {
	meta := persistedMetadata{
		Definition: def,
		WorkDir:    workDir,
		DedupeKey:  dedupeKey,
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("marshal workflow definition metadata: %w", err)
	}
	return string(raw), nil
}

func decodePersistedMetadata(run domain.WorkflowRun) (persistedMetadata, error) {
	if strings.TrimSpace(run.DefinitionRaw) == "" {
		return persistedMetadata{}, fmt.Errorf("workflow run %s has no persisted definition", run.ID)
	}
	var meta persistedMetadata
	decoder := json.NewDecoder(strings.NewReader(run.DefinitionRaw))
	decoder.UseNumber()
	if err := decoder.Decode(&meta); err == nil && meta.Definition.Name != "" {
		return meta, nil
	}
	// Fallback: raw YAML definition stored directly.
	def, err := Parse([]byte(run.DefinitionRaw), run.SourcePath)
	if err != nil {
		return persistedMetadata{}, fmt.Errorf("decode persisted definition for run %s: %w", run.ID, err)
	}
	return persistedMetadata{Definition: def}, nil
}

func findStepSpec(def Definition, stepID string) (StepSpec, bool) {
	for _, s := range def.Steps {
		if s.ID == stepID {
			return s, true
		}
	}
	return StepSpec{}, false
}

func extractAskID(result any) domain.WorkflowAskID {
	m, ok := result.(map[string]any)
	if !ok {
		return ""
	}
	if v, ok := m["askId"].(string); ok {
		return domain.WorkflowAskID(v)
	}
	return ""
}

func stepToTemplateData(st domain.WorkflowStep) StepTemplateData {
	d := StepTemplateData{
		ID:     st.Name,
		Status: string(st.Status),
		Output: st.Output,
		Error:  st.Detail,
	}
	if st.ExitCode != nil {
		d.ExitCode = *st.ExitCode
	}
	if st.ThreadID != nil {
		d.ThreadID = string(*st.ThreadID)
	}
	if m, ok := st.Result.(map[string]any); ok {
		if v, ok := m["stdout"].(string); ok {
			d.Stdout = v
		}
		if v, ok := m["stderr"].(string); ok {
			d.Stderr = v
		}
		if v, ok := m["choice"].(string); ok {
			d.Choice = v
		}
		if v, ok := m["reason"].(string); ok {
			d.Reason = v
		}
	}
	return d
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if c.limit <= 0 {
		return origLen, nil
	}
	remaining := c.limit - c.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = c.buf.Write(p)
	}
	return origLen, nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}
