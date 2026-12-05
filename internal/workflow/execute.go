package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/store"
)

const maxShellOutputBytes = 1 << 20

type runState struct {
	runner        *Runner
	persistCtx    context.Context
	runCtx        context.Context
	act           *activeRun
	run           domain.WorkflowRun
	def           Definition
	workDir       string
	stepsByName   map[string]domain.WorkflowStep
	stepIndexByID map[string]int
	tmplCtx       TemplateContext
	lastOutput    string
}

func (r *Runner) executeRun(prep *preparedRun) (domain.WorkflowRun, error) {
	defer func() {
		prep.act.cancel()
		r.releaseActive(prep.run.ID, prep.act)
	}()

	// Use an uncancellable persistence context so cancellations/timeouts still record cleanly to SQLite.
	persistCtx := context.Background()
	persistedSteps, err := r.workflows.ListSteps(persistCtx, prep.run.ID)
	if err != nil {
		return prep.run, err
	}
	stepsByName := make(map[string]domain.WorkflowStep, len(persistedSteps))
	for _, st := range persistedSteps {
		stepsByName[st.Name] = st
	}
	stepIndexByID := make(map[string]int, len(prep.def.Steps))
	for idx, sp := range prep.def.Steps {
		stepIndexByID[sp.ID] = idx
	}

	state := &runState{
		runner:        r,
		persistCtx:    persistCtx,
		runCtx:        prep.ctx,
		act:           prep.act,
		run:           prep.run,
		def:           prep.def,
		workDir:       prep.workDir,
		stepsByName:   stepsByName,
		stepIndexByID: stepIndexByID,
		tmplCtx: TemplateContext{
			RunID:        string(prep.run.ID),
			WorkflowName: prep.def.Name,
			WorkDir:      prep.workDir,
			Inputs:       prep.inputs,
			Steps:        make(map[string]StepTemplateData, len(prep.def.Steps)),
		},
	}
	return state.runAllSteps()
}

func (s *runState) runAllSteps() (domain.WorkflowRun, error) {
	for i := 0; i < len(s.def.Steps); i++ {
		if done, err := s.cancelIfRequested(nil); done {
			return s.run, err
		}

		spec := s.def.Steps[i]
		existing, hasExisting := s.stepsByName[spec.ID]

		if hasExisting && (existing.Status == domain.WorkflowStepCompleted || existing.Status == domain.WorkflowStepSkipped) {
			data := stepToTemplateData(existing)
			s.tmplCtx.Steps[spec.ID] = data
			if existing.Status == domain.WorkflowStepCompleted {
				s.lastOutput = existing.Output
			}
			if spec.Type == StepTypeAsk && existing.Status == domain.WorkflowStepCompleted && i == s.run.CurrentStep {
				nextIdx, done, err := s.applyAskRouting(spec, i, data.Choice)
				if done || err != nil {
					return s.run, err
				}
				i = nextIdx - 1
			}
			continue
		}

		if hasExisting && spec.Type == StepTypeAsk && existing.Status == domain.WorkflowStepWaiting {
			handled, nextIdx, done, err := s.resumeWaitingAsk(spec, i, existing)
			if done || err != nil {
				return s.run, err
			}
			if handled {
				i = nextIdx - 1
				continue
			}
		}

		if spec.When != "" {
			shouldRun, whenErr := EvalWhen(spec.When, s.tmplCtx)
			if whenErr != nil {
				return s.pauseOnStepFailure(s.prepareStepRecord(i, spec, existing, hasExisting), i, whenErr)
			}
			if !shouldRun {
				now := s.runner.now()
				step := s.prepareStepRecord(i, spec, existing, hasExisting)
				finishStep(&step, domain.WorkflowStepSkipped, "skipped by when condition", now)
				if err := s.saveStepAndAdvance(spec.ID, i+1, step, EventStepSkipped, now); err != nil {
					return s.run, err
				}
				continue
			}
		}

		step := s.prepareStepRecord(i, spec, existing, hasExisting)
		s.run.CurrentStep = i
		s.run.UpdatedAt = s.runner.now()
		if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
			return s.run, err
		}

		if spec.Type == StepTypeAsk {
			return s.pauseForAsk(step, spec, i)
		}
		if spec.Type == StepTypeWait {
			return s.pauseForWait(step, spec, i)
		}
		if done, err := s.executeStepWithRetries(spec, i, step); done || err != nil {
			return s.run, err
		}
	}

	return s.completeRun()
}

func (s *runState) cancelIfRequested(step *domain.WorkflowStep) (bool, error) {
	if cancelled, reason := s.act.isCancelled(); cancelled {
		if err := s.markRunCancelled(step, cmp.Or(reason, "cancelled")); err != nil {
			return true, err
		}
		return true, ErrRunCancelled
	}
	if ctxErr := s.runCtx.Err(); ctxErr != nil {
		if err := s.markRunInterrupted(step); err != nil {
			return true, err
		}
		return true, ctxErr
	}
	return false, nil
}

func (s *runState) resumeWaitingAsk(spec StepSpec, idx int, existing domain.WorkflowStep) (bool, int, bool, error) {
	ask, found, err := s.lookupStepAsk(spec.ID, existing)
	if err != nil || !found {
		return false, idx + 1, false, err
	}
	switch ask.Status {
	case domain.WorkflowAskPending:
		s.run.Status = domain.WorkflowRunPaused
		s.run.CurrentStep = idx
		s.run.Detail = fmt.Sprintf("waiting for ask %q", spec.ID)
		s.run.UpdatedAt = s.runner.now()
		if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
			return true, 0, true, err
		}
		s.runner.emit(EventRunPaused, s.run, &existing, &ask)
		return true, 0, true, nil

	case domain.WorkflowAskCancelled:
		if err := s.markRunCancelled(&existing, ask.Reason); err != nil {
			return true, 0, true, err
		}
		return true, 0, true, ErrRunCancelled

	case domain.WorkflowAskAnswered:
		completeAskStep(&existing, ask.ID, ask.Choice, ask.Reason, s.runner.now())
		if err := s.persistStep(spec.ID, existing); err != nil {
			return true, 0, true, err
		}
		s.lastOutput = existing.Output
		s.runner.emit(EventStepCompleted, s.run, &existing, &ask)
		nextIdx, done, routeErr := s.applyAskRouting(spec, idx, ask.Choice)
		return true, nextIdx, done, routeErr
	}
	return false, idx + 1, false, nil
}

func (s *runState) lookupStepAsk(stepID string, existing domain.WorkflowStep) (domain.WorkflowAsk, bool, error) {
	if askID := extractAskID(existing.Result); askID != "" {
		return s.runner.workflows.GetAsk(s.persistCtx, askID)
	}
	pending, err := s.runner.workflows.ListPendingAsks(s.persistCtx, s.run.ID)
	if err != nil {
		return domain.WorkflowAsk{}, false, err
	}
	for _, p := range pending {
		if p.StepID == existing.ID || p.StepName == stepID {
			return p, true, nil
		}
	}
	return domain.WorkflowAsk{}, false, nil
}

func (s *runState) persistStep(stepID string, step domain.WorkflowStep) error {
	if err := s.runner.workflows.UpsertStep(s.persistCtx, step); err != nil {
		return err
	}
	s.stepsByName[stepID] = step
	s.tmplCtx.Steps[stepID] = stepToTemplateData(step)
	return nil
}

func (s *runState) saveStepAndAdvance(stepID string, nextStep int, step domain.WorkflowStep, ev EventType, now time.Time) error {
	if err := s.persistStep(stepID, step); err != nil {
		return err
	}
	s.run.CurrentStep = nextStep
	s.run.UpdatedAt = now
	if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
		return err
	}
	s.runner.emit(ev, s.run, &step, nil)
	return nil
}

func (s *runState) executeStepWithRetries(spec StepSpec, idx int, step domain.WorkflowStep) (bool, error) {
	var lastErr error
	for attempt := 1; attempt <= 1+spec.Retries; attempt++ {
		if attempt > 1 {
			if done, err := s.cancelIfRequested(&step); done {
				return true, err
			}
			if s.runner.retryDelay > 0 {
				timer := time.NewTimer(s.runner.retryDelay)
				select {
				case <-timer.C:
				case <-s.runCtx.Done():
					timer.Stop()
					return s.cancelIfRequested(&step)
				}
			}
		}

		startNow := s.runner.now()
		step.Attempts++
		step.Status = domain.WorkflowStepRunning
		step.Detail = ""
		step.StartedAt = &startNow
		step.EndedAt = nil
		step.UpdatedAt = startNow
		if err := s.runner.workflows.UpsertStep(s.persistCtx, step); err != nil {
			return true, err
		}
		s.runner.emit(EventStepStarted, s.run, &step, nil)

		execErr := s.runStepOnce(spec, &step)
		if execErr == nil {
			endNow := s.runner.now()
			finishStep(&step, domain.WorkflowStepCompleted, "", endNow)
			s.lastOutput = step.Output
			if err := s.saveStepAndAdvance(spec.ID, idx+1, step, EventStepCompleted, endNow); err != nil {
				return true, err
			}
			return false, nil
		}

		if done, err := s.cancelIfRequested(&step); done {
			return true, err
		}
		lastErr = execErr
	}

	_, err := s.pauseOnStepFailure(step, idx, lastErr)
	return true, err
}

func (s *runState) runStepOnce(spec StepSpec, step *domain.WorkflowStep) error {
	stepCtx := s.runCtx
	if spec.Timeout != "" {
		if dur, err := time.ParseDuration(spec.Timeout); err == nil && dur > 0 {
			var cancel context.CancelFunc
			stepCtx, cancel = context.WithTimeout(s.runCtx, dur)
			defer cancel()
		}
	}
	switch spec.Type {
	case StepTypeShell:
		return s.runner.runShellStep(stepCtx, step, spec, s.workDir, s.tmplCtx)
	case StepTypeAgent:
		return s.runner.runAgentStep(stepCtx, step, s.run, spec, s.workDir, s.tmplCtx)
	default:
		return fmt.Errorf("unsupported step type %q", spec.Type)
	}
}

func (s *runState) completeRun() (domain.WorkflowRun, error) {
	stepOutputs := make(map[string]string, len(s.tmplCtx.Steps))
	for id, st := range s.tmplCtx.Steps {
		stepOutputs[id] = st.Output
	}
	s.run.CurrentStep = len(s.def.Steps)
	s.run.Result = map[string]any{"steps": stepOutputs, "lastOutput": s.lastOutput}
	finishRun(&s.run, domain.WorkflowRunCompleted, "", s.runner.now(), true)
	if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
		return s.run, err
	}
	s.runner.emit(EventRunCompleted, s.run, nil, nil)
	return s.run, nil
}

func (s *runState) applyAskRouting(spec StepSpec, stepIdx int, choice string) (int, bool, error) {
	action := spec.OnChoice[choice]
	switch action {
	case "", "continue":
		return stepIdx + 1, false, nil

	case "stop", "cancel":
		status, verb, evType := domain.WorkflowRunStopped, "stopped", EventRunStopped
		if action == "cancel" {
			status, verb, evType = domain.WorkflowRunCancelled, "cancelled", EventRunCancelled
		}
		finishRun(&s.run, status, fmt.Sprintf("%s by choice %q on step %q", verb, choice, spec.ID), s.runner.now(), true)
		if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
			return 0, false, err
		}
		s.runner.emit(evType, s.run, nil, nil)
		return 0, true, nil

	default:
		targetIdx, ok := s.stepIndexByID[action]
		if !ok || targetIdx <= stepIdx {
			return stepIdx + 1, false, nil
		}
		now := s.runner.now()
		detail := fmt.Sprintf("skipped by choice %q on step %q", choice, spec.ID)
		for k := stepIdx + 1; k < targetIdx; k++ {
			skipSpec := s.def.Steps[k]
			existing, hasExisting := s.stepsByName[skipSpec.ID]
			st := s.prepareStepRecord(k, skipSpec, existing, hasExisting)
			finishStep(&st, domain.WorkflowStepSkipped, detail, now)
			if err := s.persistStep(skipSpec.ID, st); err != nil {
				return 0, false, err
			}
			s.runner.emit(EventStepSkipped, s.run, &st, nil)
		}
		s.run.CurrentStep = targetIdx
		s.run.UpdatedAt = now
		if err := s.runner.workflows.UpsertRun(s.persistCtx, s.run); err != nil {
			return 0, false, err
		}
		return targetIdx, false, nil
	}
}

func (s *runState) pauseForAsk(step domain.WorkflowStep, spec StepSpec, stepIdx int) (domain.WorkflowRun, error) {
	renderedTitle, err := RenderTemplate(spec.ID+".title", spec.Title, s.tmplCtx)
	if err != nil {
		return s.pauseOnStepFailure(step, stepIdx, err)
	}
	renderedPrompt, err := RenderTemplate(spec.ID+".prompt", spec.Prompt, s.tmplCtx)
	if err != nil {
		return s.pauseOnStepFailure(step, stepIdx, err)
	}

	question := cmp.Or(renderedPrompt, renderedTitle)
	if renderedTitle != "" && renderedPrompt != "" {
		question = renderedTitle + "\n\n" + renderedPrompt
	}
	options := make([]domain.WorkflowAskOption, len(spec.Choices))
	for i, ch := range spec.Choices {
		options[i] = ch.ToDomainOption()
	}

	now := s.runner.now()
	ask := domain.WorkflowAsk{
		ID:            domain.NewWorkflowAskID(),
		WorkflowRunID: s.run.ID,
		StepID:        step.ID,
		StepName:      spec.ID,
		Status:        domain.WorkflowAskPending,
		Question:      question,
		Choices:       options,
		AskedAt:       now,
	}

	step.Attempts++
	step.Status = domain.WorkflowStepWaiting
	step.Detail = cmp.Or(renderedTitle, renderedPrompt)
	step.StartedAt = &now
	step.UpdatedAt = now
	step.Result = map[string]any{"askId": string(ask.ID), "title": renderedTitle, "prompt": renderedPrompt}

	s.run.Status = domain.WorkflowRunPaused
	s.run.CurrentStep = stepIdx
	s.run.Detail = fmt.Sprintf("waiting for ask %q", spec.ID)
	s.run.UpdatedAt = now

	err = s.runner.store.WithTx(s.persistCtx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if err := ws.UpsertStep(s.persistCtx, step); err != nil {
			return err
		}
		if err := ws.UpsertAsk(s.persistCtx, ask); err != nil {
			return err
		}
		return ws.UpsertRun(s.persistCtx, s.run)
	})
	if err != nil {
		return s.run, err
	}

	s.runner.emit(EventAskCreated, s.run, &step, &ask)
	s.runner.emit(EventRunPaused, s.run, &step, &ask)
	return s.run, nil
}

func (s *runState) pauseForWait(step domain.WorkflowStep, spec StepSpec, stepIdx int) (domain.WorkflowRun, error) {
	channel, err := RenderTemplate(spec.ID+".channel", spec.Channel, s.tmplCtx)
	if err != nil {
		return s.pauseOnStepFailure(step, stepIdx, err)
	}

	now := s.runner.now()
	step.Attempts++
	step.Status = domain.WorkflowStepWaiting
	step.Detail = "waiting for a signal"
	step.StartedAt = &now
	step.UpdatedAt = now
	step.Result = map[string]any{"channel": channel}

	s.run.Status = domain.WorkflowRunWaiting
	s.run.CurrentStep = stepIdx
	s.run.Detail = fmt.Sprintf("waiting for a signal on %q", spec.ID)
	s.run.UpdatedAt = now

	err = s.runner.store.WithTx(s.persistCtx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if err := ws.UpsertStep(s.persistCtx, step); err != nil {
			return err
		}
		return ws.UpsertRun(s.persistCtx, s.run)
	})
	if err != nil {
		return s.run, err
	}

	s.runner.emit(EventRunPaused, s.run, &step, nil)
	return s.run, nil
}

func (s *runState) pauseOnStepFailure(step domain.WorkflowStep, stepIdx int, stepErr error) (domain.WorkflowRun, error) {
	now := s.runner.now()
	finishStep(&step, domain.WorkflowStepFailed, stepErr.Error(), now)
	s.run.Status = domain.WorkflowRunPaused
	s.run.CurrentStep = stepIdx
	s.run.Detail = fmt.Sprintf("step %q failed: %v", step.Name, stepErr)
	s.run.UpdatedAt = now

	err := s.runner.store.WithTx(s.persistCtx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if err := ws.UpsertStep(s.persistCtx, step); err != nil {
			return err
		}
		return ws.UpsertRun(s.persistCtx, s.run)
	})
	if err != nil {
		return s.run, err
	}

	s.runner.emit(EventStepFailed, s.run, &step, nil)
	s.runner.emit(EventRunPaused, s.run, &step, nil)
	return s.run, fmt.Errorf("%w: step %q: %v", ErrStepFailed, step.Name, stepErr)
}

func (s *runState) markRunInterrupted(step *domain.WorkflowStep) error {
	now := s.runner.now()
	s.run.Status = domain.WorkflowRunPaused
	s.run.Detail = interruptedDetail + ", resume the run to continue"
	s.run.UpdatedAt = now

	err := s.runner.store.WithTx(s.persistCtx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if step != nil {
			finishStep(step, domain.WorkflowStepFailed, interruptedDetail, now)
			if err := ws.UpsertStep(s.persistCtx, *step); err != nil {
				return err
			}
		}
		return ws.UpsertRun(s.persistCtx, s.run)
	})
	if err != nil {
		return err
	}
	if step != nil {
		s.runner.emit(EventStepFailed, s.run, step, nil)
	}
	s.runner.emit(EventRunPaused, s.run, step, nil)
	return nil
}

func (s *runState) markRunCancelled(step *domain.WorkflowStep, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled"
	}
	now := s.runner.now()
	var cancelledAsks []domain.WorkflowAsk

	err := s.runner.store.WithTx(s.persistCtx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		if step != nil {
			finishStep(step, domain.WorkflowStepCancelled, reason, now)
			if err := ws.UpsertStep(s.persistCtx, *step); err != nil {
				return err
			}
		}
		var err error
		cancelledAsks, err = cancelPendingAsksTx(s.persistCtx, ws, s.run.ID, reason, now)
		if err != nil {
			return err
		}
		finishRun(&s.run, domain.WorkflowRunCancelled, reason, now, true)
		return ws.UpsertRun(s.persistCtx, s.run)
	})
	if err != nil {
		return err
	}

	for i := range cancelledAsks {
		s.runner.emit(EventAskCancelled, s.run, step, &cancelledAsks[i])
	}
	s.runner.emit(EventRunCancelled, s.run, step, nil)
	return nil
}

func (s *runState) prepareStepRecord(ordinal int, spec StepSpec, existing domain.WorkflowStep, hasExisting bool) domain.WorkflowStep {
	if hasExisting {
		existing.Ordinal = ordinal
		existing.Name = spec.ID
		existing.Kind = domain.WorkflowStepKind(spec.Type)
		return existing
	}
	return domain.WorkflowStep{
		ID:            domain.NewWorkflowStepID(),
		WorkflowRunID: s.run.ID,
		Ordinal:       ordinal,
		Name:          spec.ID,
		Kind:          domain.WorkflowStepKind(spec.Type),
		Status:        domain.WorkflowStepPending,
		UpdatedAt:     s.runner.now(),
	}
}

func finishRun(run *domain.WorkflowRun, status domain.WorkflowRunStatus, detail string, now time.Time, overwriteEndedAt bool) {
	run.Status = status
	run.Detail = detail
	if overwriteEndedAt || run.EndedAt == nil {
		end := now
		run.EndedAt = &end
	}
	run.UpdatedAt = now
}

func finishStep(st *domain.WorkflowStep, status domain.WorkflowStepStatus, detail string, now time.Time) {
	end := now
	st.Status = status
	st.Detail = detail
	st.EndedAt = &end
	st.UpdatedAt = now
}

func completeAskStep(st *domain.WorkflowStep, askID domain.WorkflowAskID, choice, reason string, now time.Time) {
	st.Output = choice
	st.Result = map[string]any{"askId": string(askID), "choice": choice, "reason": reason}
	finishStep(st, domain.WorkflowStepCompleted, reason, now)
}

func cancelPendingAsksTx(
	ctx context.Context,
	ws *store.WorkflowStore,
	runID domain.WorkflowRunID,
	reason string,
	now time.Time,
) ([]domain.WorkflowAsk, error) {
	pending, err := ws.ListPendingAsks(ctx, runID)
	if err != nil {
		return nil, err
	}
	cancelled := make([]domain.WorkflowAsk, 0, len(pending))
	for _, ask := range pending {
		end := now
		ask.Status = domain.WorkflowAskCancelled
		ask.Reason = reason
		ask.AnsweredAt = &end
		if err := ws.UpsertAsk(ctx, ask); err != nil {
			return nil, err
		}
		cancelled = append(cancelled, ask)
	}
	return cancelled, nil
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

	env, err := buildShellEnv(spec, tmplCtx)
	if err != nil {
		return err
	}

	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/C"
	}
	cmd := exec.CommandContext(ctx, shell, flag, renderedCmd)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = env

	stdoutBuf := &cappedBuffer{limit: maxShellOutputBytes}
	stderrBuf := &cappedBuffer{limit: maxShellOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := proc.RunTiedToOwner(cmd)
	exitCode := 0
	if runErr != nil {
		exitCode = -1
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}

	stdoutStr, stderrStr := stdoutBuf.String(), stderrBuf.String()
	output := strings.TrimRight(stdoutStr, "\r\n")
	if output == "" && stderrStr != "" {
		output = strings.TrimRight(stderrStr, "\r\n")
	}

	step.ExitCode = &exitCode
	step.Output = output
	step.Result = map[string]any{"stdout": stdoutStr, "stderr": stderrStr, "exitCode": exitCode}

	if runErr != nil {
		if stderrTrim := strings.TrimSpace(stderrStr); stderrTrim != "" {
			return fmt.Errorf("shell command exited with code %d: %s", exitCode, stderrTrim)
		}
		return fmt.Errorf("shell command failed (exit %d): %w", exitCode, runErr)
	}
	return nil
}

func buildShellEnv(spec StepSpec, tmplCtx TemplateContext) ([]string, error) {
	overrides := map[string]string{
		"XOCODE_WORKFLOW_RUN_ID":  tmplCtx.RunID,
		"XOCODE_WORKFLOW_NAME":    tmplCtx.WorkflowName,
		"XOCODE_WORKFLOW_STEP_ID": spec.ID,
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		val, err := RenderTemplate(spec.ID+".env."+k, spec.Env[k], tmplCtx)
		if err != nil {
			return nil, err
		}
		overrides[k] = val
	}
	baseEnv := os.Environ()
	env := make([]string, 0, len(baseEnv)+len(overrides))
	for _, kv := range baseEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, overridden := overrides[k]; overridden {
				continue
			}
		}
		env = append(env, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(overrides)) {
		env = append(env, k+"="+overrides[k])
	}
	return env, nil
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
	raw, err := json.Marshal(persistedMetadata{Definition: def, WorkDir: workDir, DedupeKey: dedupeKey})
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
	def, err := Parse([]byte(run.DefinitionRaw), run.SourcePath)
	if err != nil {
		return persistedMetadata{}, fmt.Errorf("decode persisted definition for run %s: %w", run.ID, err)
	}
	return persistedMetadata{Definition: def}, nil
}

func extractAskID(result any) domain.WorkflowAskID {
	m, ok := result.(map[string]any)
	if !ok {
		return ""
	}
	v, _ := m["askId"].(string)
	return domain.WorkflowAskID(v)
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
		d.Value = m["value"]
		d.Stdout, _ = m["stdout"].(string)
		d.Stderr, _ = m["stderr"].(string)
		d.Choice, _ = m["choice"].(string)
		d.Reason, _ = m["reason"].(string)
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
	if remaining := c.limit - c.buf.Len(); remaining > 0 {
		_, _ = c.buf.Write(p[:min(len(p), remaining)])
	}
	return origLen, nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
