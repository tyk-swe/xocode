package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const DefaultSignalBufferTTL = 7 * 24 * time.Hour

var ErrNothingWaiting = errors.New("nothing is waiting")

type SignalResult struct {
	Run       domain.WorkflowRun `json:"run,omitempty"`
	StepName  string             `json:"stepName,omitempty"`
	Buffered  bool               `json:"buffered,omitempty"`
	Duplicate bool               `json:"duplicate,omitempty"`
}

type SignalAddress struct {
	RunID    domain.WorkflowRunID
	Wait     string
	Workflow string
	Channel  string
}

type OpenWait struct {
	ResumeOptions
	Run  domain.WorkflowRun
	Step domain.WorkflowStep
}

func (r *Runner) FindOpenWait(ctx context.Context, projectID domain.ProjectID, addr SignalAddress) (OpenWait, error) {
	byRun := addr.RunID != "" || addr.Wait != ""
	byChannel := addr.Workflow != "" || addr.Channel != ""
	switch {
	case byRun == byChannel, byRun && (addr.RunID == "" || addr.Wait == ""), byChannel && (addr.Workflow == "" || addr.Channel == ""):
		return OpenWait{}, errors.New("address a signal by run and wait, or by workflow and channel")
	case byRun:
		return r.findRunWait(ctx, projectID, addr)
	default:
		return r.findChannelWait(ctx, projectID, addr)
	}
}

func waitStepExpired(st domain.WorkflowStep, now time.Time) bool {
	return st.WaitDeadline != nil && !st.WaitDeadline.After(now)
}

func (r *Runner) findRunWait(ctx context.Context, projectID domain.ProjectID, addr SignalAddress) (OpenWait, error) {
	run, ok, err := r.workflows.GetRun(ctx, addr.RunID)
	if err != nil {
		return OpenWait{}, err
	}
	if !ok || (projectID != "" && run.ProjectID != projectID) {
		return OpenWait{}, fmt.Errorf("%w: %s", ErrRunNotFound, addr.RunID)
	}
	steps, err := r.workflows.ListSteps(ctx, run.ID)
	if err != nil {
		return OpenWait{}, err
	}
	now := r.now()
	i := slices.IndexFunc(steps, func(st domain.WorkflowStep) bool {
		return st.Name == addr.Wait && st.Status == domain.WorkflowStepWaiting && !waitStepExpired(st, now)
	})
	if i < 0 {
		return OpenWait{}, fmt.Errorf("%w on run %s wait %q", ErrNothingWaiting, run.ID, addr.Wait)
	}
	return OpenWait{Run: run, Step: steps[i]}, nil
}

func waitStepOpenedAt(step domain.WorkflowStep) time.Time {
	if step.WaitOpenedAt != nil {
		return *step.WaitOpenedAt
	}
	if step.StartedAt != nil {
		return *step.StartedAt
	}
	return step.UpdatedAt
}

func (r *Runner) findChannelWaitTx(ctx context.Context, ws *store.WorkflowStore, projectID domain.ProjectID, addr SignalAddress, now time.Time) (OpenWait, bool, error) {
	runs, err := ws.ListRuns(ctx, store.WorkflowRunFilter{ProjectID: projectID, Status: domain.WorkflowRunWaiting})
	if err != nil {
		return OpenWait{}, false, err
	}
	var candidates []OpenWait
	for _, run := range runs {
		if run.WorkflowName != addr.Workflow {
			continue
		}
		steps, err := ws.ListSteps(ctx, run.ID)
		if err != nil {
			return OpenWait{}, false, err
		}
		for _, st := range steps {
			if st.Kind == domain.WorkflowStepWait && st.Status == domain.WorkflowStepWaiting && !waitStepExpired(st, now) && waitChannel(st) == addr.Channel {
				candidates = append(candidates, OpenWait{Run: run, Step: st})
			}
		}
	}
	if len(candidates) == 0 {
		return OpenWait{}, false, nil
	}
	slices.SortFunc(candidates, func(a, b OpenWait) int {
		if c := waitStepOpenedAt(a.Step).Compare(waitStepOpenedAt(b.Step)); c != 0 {
			return c
		}
		if c := a.Run.StartedAt.Compare(b.Run.StartedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Run.ID, b.Run.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Step.Ordinal, b.Step.Ordinal)
	})
	return candidates[0], true, nil
}

func (r *Runner) findChannelWait(ctx context.Context, projectID domain.ProjectID, addr SignalAddress) (OpenWait, error) {
	wait, ok, err := r.findChannelWaitTx(ctx, r.workflows, projectID, addr, r.now())
	if err != nil {
		return OpenWait{}, err
	}
	if !ok {
		return OpenWait{}, fmt.Errorf("%w on workflow %s channel %q", ErrNothingWaiting, addr.Workflow, addr.Channel)
	}
	return wait, nil
}

func (r *Runner) SendSignal(ctx context.Context, projectID domain.ProjectID, addr SignalAddress, value any, opts ResumeOptions) (SignalResult, error) {
	byRun := addr.RunID != "" || addr.Wait != ""
	byChannel := addr.Workflow != "" || addr.Channel != ""
	if byRun == byChannel || (byRun && (addr.RunID == "" || addr.Wait == "")) || (byChannel && (addr.Workflow == "" || addr.Channel == "")) {
		return SignalResult{}, errors.New("address a signal by run and wait, or by workflow and channel")
	}
	if byRun {
		wait, err := r.findRunWait(ctx, projectID, addr)
		if err != nil {
			return SignalResult{}, err
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(wait.Run); err != nil {
				return SignalResult{}, err
			}
		}
		wait.ResumeOptions = opts
		run, err := r.Signal(ctx, wait, value)
		return SignalResult{Run: run, StepName: wait.Step.Name}, err
	}

	output, err := signalOutput(value)
	if err != nil {
		return SignalResult{}, err
	}

	var (
		matched   *OpenWait
		buffered  bool
		duplicate bool
		dupRun    *domain.WorkflowRun
	)
	err = r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if opts.SignalID != "" {
			if run, found, err := ws.SignaledRun(ctx, projectID, opts.SignalID); err != nil {
				return err
			} else if found {
				if opts.Authorize != nil {
					if err := opts.Authorize(run); err != nil {
						return err
					}
				}
				dupRun = &run
				duplicate = true
				return nil
			}
			if found, err := ws.HasBufferedSignal(ctx, projectID, opts.SignalID); err != nil {
				return err
			} else if found {
				buffered = true
				duplicate = true
				return nil
			}
		}

		now := r.now()
		wait, ok, err := r.findChannelWaitTx(ctx, ws, projectID, addr, now)
		if err != nil {
			return err
		}
		if ok {
			if opts.Authorize != nil {
				if err := opts.Authorize(wait.Run); err != nil {
					return err
				}
			}
			done := wait.Step
			done.Output = output
			done.SignalID = opts.SignalID
			done.Result = map[string]any{"channel": waitChannel(done), "value": value}
			finishStep(&done, domain.WorkflowStepCompleted, "", now)
			if err := ws.UpsertStep(ctx, done); err != nil {
				return err
			}
			wait.Step = done
			wait.ResumeOptions = opts
			matched = &wait
			return nil
		}

		inserted, err := ws.BufferSignal(ctx, store.BufferedSignal{
			BufferID:     uuid.NewString(),
			ProjectID:    projectID,
			WorkflowName: addr.Workflow,
			Channel:      addr.Channel,
			SignalID:     opts.SignalID,
			Value:        value,
			CreatedAt:    now,
			ExpiresAt:    now.Add(DefaultSignalBufferTTL),
		})
		if err != nil {
			return err
		}
		buffered = true
		duplicate = !inserted
		return nil
	})
	if err != nil {
		return SignalResult{}, err
	}
	if dupRun != nil {
		resumed, err := r.ResumeWith(ctx, dupRun.ID, opts)
		return SignalResult{Run: resumed, Duplicate: true}, err
	}
	if buffered {
		return SignalResult{Buffered: true, Duplicate: duplicate}, nil
	}
	run, err := r.resumeDelivered(ctx, *matched)
	return SignalResult{Run: run, StepName: matched.Step.Name}, err
}

func (r *Runner) Signal(ctx context.Context, wait OpenWait, value any) (domain.WorkflowRun, error) {
	if err := r.deliverSignal(ctx, wait, value); err != nil {
		if wait.SignalID != "" && wait.Step.Kind == domain.WorkflowStepWait {
			if run, ok, lookupErr := r.workflows.SignaledRun(ctx, wait.Run.ProjectID, wait.SignalID); lookupErr == nil && ok && run.ID == wait.Run.ID {
				return r.resumeDelivered(ctx, wait)
			}
		}
		return wait.Run, err
	}
	return r.resumeDelivered(ctx, wait)
}

func (r *Runner) resumeDelivered(ctx context.Context, wait OpenWait) (domain.WorkflowRun, error) {
	run, err := r.ResumeWith(ctx, wait.Run.ID, wait.ResumeOptions)
	if errors.Is(err, ErrRunAlreadyActive) {
		return wait.Run, fmt.Errorf("%q was delivered, but run %s could not continue, so resume it later: %w", wait.Step.Name, wait.Run.ID, err)
	}
	return run, err
}

func (r *Runner) deliverSignal(ctx context.Context, wait OpenWait, value any) error {
	step := wait.Step
	if step.Kind != domain.WorkflowStepAsk {
		return r.completeWait(ctx, step, value, wait.SignalID)
	}
	answer, err := askAnswerFromSignal(value)
	if err != nil {
		return err
	}
	_, answerErr := r.AnswerAsk(ctx, step.WorkflowRunID, extractAskID(step.Result), answer)
	return answerErr
}

func (r *Runner) Withdraw(ctx context.Context, wait OpenWait, reason string) (domain.WorkflowRun, error) {
	if wait.Step.Kind != domain.WorkflowStepAsk {
		return wait.Run, fmt.Errorf("step %q is not a question, so there is nothing to withdraw", wait.Step.Name)
	}
	if _, err := r.settleAsk(ctx, wait.Run.ID, extractAskID(wait.Step.Result), domain.WorkflowAskWithdrawn, AskAnswer{Reason: reason}); err != nil {
		return wait.Run, err
	}
	return r.resumeDelivered(ctx, wait)
}

func askAnswerFromSignal(value any) (AskAnswer, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return AskAnswer{}, err
	}
	var answer AskAnswer
	if json.Unmarshal(raw, &answer) != nil || strings.TrimSpace(answer.Choice) == "" {
		return AskAnswer{}, errors.New(`answering a question takes a value like {"choice":"...","reason":"..."}`)
	}
	return answer, nil
}

func sameWaitAttempt(expected, current domain.WorkflowStep) bool {
	if expected.Attempts != 0 && current.Attempts != expected.Attempts {
		return false
	}
	if expected.WaitOpenedAt != nil {
		if current.WaitOpenedAt == nil || !current.WaitOpenedAt.Equal(*expected.WaitOpenedAt) {
			return false
		}
	}
	return true
}

func (r *Runner) completeWait(ctx context.Context, step domain.WorkflowStep, value any, signalID string) error {
	output, err := signalOutput(value)
	if err != nil {
		return err
	}
	return r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		run, ok, err := ws.GetRun(ctx, step.WorkflowRunID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrRunNotFound
		}
		if signalID != "" {
			if _, delivered, err := ws.SignaledRun(ctx, run.ProjectID, signalID); err != nil {
				return err
			} else if delivered {
				return ErrNothingWaiting
			}
		}
		if run.Status == domain.WorkflowRunRunning {
			return fmt.Errorf("%w: %s", ErrRunAlreadyActive, run.ID)
		}
		steps, err := ws.ListSteps(ctx, step.WorkflowRunID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(steps, func(st domain.WorkflowStep) bool {
			return st.ID == step.ID && st.Status == domain.WorkflowStepWaiting
		})
		if i < 0 {
			return fmt.Errorf("%w on run %s wait %q", ErrNothingWaiting, step.WorkflowRunID, step.Name)
		}
		done := steps[i]
		if !sameWaitAttempt(step, done) {
			return fmt.Errorf("%w on run %s wait %q", ErrNothingWaiting, step.WorkflowRunID, step.Name)
		}
		now := r.now()
		if waitStepExpired(done, now) {
			return fmt.Errorf("%w: step %q timed out waiting for %s", ErrNothingWaiting, done.Name, done.Kind)
		}
		done.Output = output
		done.SignalID = signalID
		done.Result = map[string]any{"channel": waitChannel(step), "value": value}
		finishStep(&done, domain.WorkflowStepCompleted, "", now)
		return ws.UpsertStep(ctx, done)
	})
}

func waitChannel(step domain.WorkflowStep) string {
	m, _ := step.Result.(map[string]any)
	channel, _ := m["channel"].(string)
	return channel
}

func signalOutput(value any) (string, error) {
	if s, ok := value.(string); ok {
		return s, nil
	}
	raw, err := json.Marshal(value)
	return string(raw), err
}

func signalTemplateValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		n, err := v.Float64()
		if err != nil || math.Abs(n) >= 1<<53 {
			return v
		}
		rendered := fmt.Sprint(n)
		if rendered == v.String() {
			return n
		}
		exact, ok := new(big.Rat).SetString(v.String())
		rounded, _ := new(big.Rat).SetString(rendered)
		if ok && exact.Cmp(rounded) == 0 {
			return n
		}
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = signalTemplateValue(item)
		}
		return items
	case map[string]any:
		items := make(map[string]any, len(v))
		for key, item := range v {
			items[key] = signalTemplateValue(item)
		}
		return items
	}
	return value
}
