package orchestrator

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func isGoalContinuationRun(run domain.Run) bool {
	return run.GoalContinuation
}

func (p CommandPolicy) stopGoalTurns(change *threadChange, reason string) error {
	if err := cancelQueuedRuns(change, change.cmdID, isGoalContinuationRun); err != nil {
		return err
	}
	run := p.ActiveRun(change.proj)
	if run == nil || !run.GoalContinuation || run.Status == domain.RunStatusWaiting || interruptRequested(change.proj, run.ID) {
		return nil
	}
	return interruptProviderTurn(change, *run, reason, true)
}

func (p CommandPolicy) DecideThreadGoalUpdate(
	proj domain.ThreadProjection,
	cmd domain.ThreadGoalUpdateCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)

	switch cmd.Action {
	case domain.ThreadGoalActionSet:
		criteria := strings.TrimSpace(cmd.Criteria)
		if criteria == "" {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "goal criteria cannot be empty")
		}
		maxTurns := cmd.MaxTurns
		if maxTurns <= 0 {
			maxTurns = domain.DefaultGoalMaxTurns
		}
		if b.proj.Thread.SettledAt != nil {
			if err := b.emit(domain.EventThreadSettledUpdated, ThreadSettledUpdatedPayload{Settled: false}, nil, nil); err != nil {
				return CommandDecision{}, err
			}
		}
		if err := cancelQueuedRuns(b, cmd.CommandID, isGoalContinuationRun); err != nil {
			return CommandDecision{}, err
		}
		goal := &domain.ThreadGoal{
			Criteria:       criteria,
			Status:         domain.ThreadGoalActive,
			CompletedTurns: 0,
			MaxTurns:       maxTurns,
			UpdatedAt:      now,
		}
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: goal}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "info", fmt.Sprintf("Goal started (0/%d turns): %s", maxTurns, criteria)); err != nil {
			return CommandDecision{}, err
		}
		if err := p.startGoalContinuation(b, true); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	case domain.ThreadGoalActionPause:
		if b.proj.Thread.Goal == nil {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "no goal is set for this thread")
		}
		if b.proj.Thread.Goal.Status == domain.ThreadGoalPaused {
			return b.result(), nil
		}
		if b.proj.Thread.Goal.Status != domain.ThreadGoalActive {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("cannot pause a %s goal", b.proj.Thread.Goal.Status))
		}
		if err := p.stopGoalTurns(b, "Goal paused by user."); err != nil {
			return CommandDecision{}, err
		}
		updated := *b.proj.Thread.Goal
		updated.Status = domain.ThreadGoalPaused
		updated.Summary = cmp.Or(strings.TrimSpace(cmd.Summary), "Paused by user.")
		updated.UpdatedAt = now
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "info", fmt.Sprintf("Goal paused (%d/%d turns).", updated.CompletedTurns, updated.EffectiveMaxTurns())); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	case domain.ThreadGoalActionResume:
		if b.proj.Thread.Goal == nil {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "no goal is set for this thread")
		}
		if b.proj.Thread.Goal.Status == domain.ThreadGoalActive {
			if err := p.startGoalContinuation(b, true); err != nil {
				return CommandDecision{}, err
			}
			return b.result(), nil
		}
		if b.proj.Thread.Goal.Status != domain.ThreadGoalPaused && b.proj.Thread.Goal.Status != domain.ThreadGoalStopped {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("cannot resume a %s goal", b.proj.Thread.Goal.Status))
		}
		if b.proj.Thread.SettledAt != nil {
			if err := b.emit(domain.EventThreadSettledUpdated, ThreadSettledUpdatedPayload{Settled: false}, nil, nil); err != nil {
				return CommandDecision{}, err
			}
		}
		updated := *b.proj.Thread.Goal
		updated.Status = domain.ThreadGoalActive
		if updated.MaxTurns <= 0 {
			updated.MaxTurns = domain.DefaultGoalMaxTurns
		}
		if updated.CompletedTurns >= updated.MaxTurns {
			if cmd.MaxTurns > updated.CompletedTurns {
				updated.MaxTurns = cmd.MaxTurns
			} else {
				updated.MaxTurns = updated.CompletedTurns + domain.DefaultGoalMaxTurns
			}
		}
		updated.Summary = ""
		updated.UpdatedAt = now
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "info", fmt.Sprintf("Goal resumed (%d/%d turns): %s", updated.CompletedTurns, updated.MaxTurns, updated.Criteria)); err != nil {
			return CommandDecision{}, err
		}
		if err := p.startGoalContinuation(b, true); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	case domain.ThreadGoalActionClear:
		if b.proj.Thread.Goal == nil {
			return b.result(), nil
		}
		if err := p.stopGoalTurns(b, "Goal cleared by user."); err != nil {
			return CommandDecision{}, err
		}
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: nil}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "info", "Goal cleared."); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	case domain.ThreadGoalActionComplete:
		if b.proj.Thread.Goal == nil {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "no goal is set for this thread")
		}
		if b.proj.Thread.Goal.Status == domain.ThreadGoalCompleted {
			return b.result(), nil
		}
		if b.proj.Thread.Goal.Status != domain.ThreadGoalActive {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("cannot complete a %s goal", b.proj.Thread.Goal.Status))
		}
		summary := strings.TrimSpace(cmd.Summary)
		if summary == "" {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "goal completion requires a verification summary")
		}
		if err := cancelQueuedRuns(b, cmd.CommandID, isGoalContinuationRun); err != nil {
			return CommandDecision{}, err
		}
		updated := *b.proj.Thread.Goal
		if p.ActiveRun(b.proj) != nil {
			updated.CompletedTurns++
		}
		updated.Status = domain.ThreadGoalCompleted
		updated.Summary = summary
		updated.UpdatedAt = now
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "info", fmt.Sprintf("Goal completed (%d/%d turns): %s", updated.CompletedTurns, updated.EffectiveMaxTurns(), summary)); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	case domain.ThreadGoalActionBlock:
		if b.proj.Thread.Goal == nil {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "no goal is set for this thread")
		}
		if b.proj.Thread.Goal.Status == domain.ThreadGoalStopped {
			return b.result(), nil
		}
		if b.proj.Thread.Goal.Status != domain.ThreadGoalActive {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("cannot mark a %s goal as blocked", b.proj.Thread.Goal.Status))
		}
		summary := strings.TrimSpace(cmd.Summary)
		if summary == "" {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "reporting a blocked goal requires a summary")
		}
		if err := cancelQueuedRuns(b, cmd.CommandID, isGoalContinuationRun); err != nil {
			return CommandDecision{}, err
		}
		updated := *b.proj.Thread.Goal
		updated.Status = domain.ThreadGoalStopped
		updated.Summary = summary
		updated.UpdatedAt = now
		if err := b.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
		if err := emitGoalNotice(b, "warning", fmt.Sprintf("Goal stopped (%d/%d turns): %s", updated.CompletedTurns, updated.EffectiveMaxTurns(), summary)); err != nil {
			return CommandDecision{}, err
		}
		return b.result(), nil

	default:
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("unknown goal action %q", cmd.Action))
	}
}

func (p CommandPolicy) afterRunCompleted(change *threadChange) error {
	queueFirstTitle(change)
	if err := clearContinuationChain(change); err != nil {
		return err
	}
	if err := p.advanceActiveGoal(change); err != nil {
		return err
	}
	if err := p.promoteQueue(change); err != nil {
		return err
	}
	if err := p.maybeStartGoalContinuation(change); err != nil {
		return err
	}
	return p.applyPendingSettle(change, domain.RunStatusCompleted)
}

func (p CommandPolicy) advanceActiveGoal(change *threadChange) error {
	goal := change.proj.Thread.Goal
	if !goal.IsActive() {
		return nil
	}
	updated := *goal
	if updated.MaxTurns <= 0 {
		updated.MaxTurns = domain.DefaultGoalMaxTurns
	}
	updated.CompletedTurns++
	updated.UpdatedAt = change.now
	if updated.CompletedTurns >= updated.MaxTurns {
		updated.Status = domain.ThreadGoalPaused
		updated.Summary = fmt.Sprintf("Reached the %d-turn cap.", updated.MaxTurns)
		if err := cancelQueuedRuns(change, change.cmdID, isGoalContinuationRun); err != nil {
			return err
		}
		if err := change.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
			return err
		}
		return emitGoalNotice(change, "warning", fmt.Sprintf("Goal paused: reached turn cap (%d/%d). Use /goal resume to continue or /goal clear to remove.", updated.CompletedTurns, updated.MaxTurns))
	}
	return change.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil)
}

func (p CommandPolicy) pauseGoalOnDisruption(change *threadChange, summary, notice string) error {
	goal := change.proj.Thread.Goal
	if !goal.IsActive() {
		return nil
	}
	if err := cancelQueuedRuns(change, change.cmdID, isGoalContinuationRun); err != nil {
		return err
	}
	updated := *goal
	updated.Status = domain.ThreadGoalPaused
	updated.Summary = summary
	updated.UpdatedAt = change.now
	if err := change.emit(domain.EventThreadGoalUpdated, ThreadGoalUpdatedPayload{Goal: &updated}, nil, nil); err != nil {
		return err
	}
	return emitGoalNotice(change, "warning", notice)
}

func hasPendingInterruptRequest(proj *domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
		return it.Type == domain.TurnItemRunInterruptRequest && it.Status == domain.TurnItemStatusPending
	})
}

func goalHeldByPriorFailure(proj *domain.ThreadProjection, goal *domain.ThreadGoal) bool {
	if !queueIsHeld(proj) {
		return false
	}
	if slices.ContainsFunc(proj.Runs, isHeld) || hasPendingInterruptRequest(proj) {
		return true
	}
	for _, run := range slices.Backward(proj.Runs) {
		if run.IsContinuation() && run.Status != domain.RunStatusInterrupted {
			continue
		}
		switch run.Status {
		case domain.RunStatusQueued, domain.RunStatusCancelled, domain.RunStatusRolledBack:
			continue
		}
		if run.Status != domain.RunStatusInterrupted && run.Status != domain.RunStatusFailed {
			return false
		}
		return run.CompletedAt == nil || !goal.UpdatedAt.After(*run.CompletedAt)
	}
	return false
}

func (p CommandPolicy) maybeStartGoalContinuation(change *threadChange) error {
	return p.startGoalContinuation(change, false)
}

func (p CommandPolicy) startGoalContinuation(change *threadChange, ignoreHistoricalHold bool) error {
	proj := change.proj
	goal := proj.Thread.Goal
	if !goal.IsActive() {
		return nil
	}
	if proj.Thread.DeletedAt != nil || proj.Thread.ArchivedAt != nil || proj.Thread.SettledAt != nil {
		return nil
	}
	if busyReason(proj) != "" || p.HasPendingCheckpoint(proj) || proj.AwaitsWorktree() {
		return nil
	}
	if slices.ContainsFunc(proj.Runs, isQueued) {
		return nil
	}
	if slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) {
		return nil
	}
	if slices.ContainsFunc(proj.Thread.BackgroundWaits, func(w domain.BackgroundWaitTask) bool { return w.Awaited }) {
		return nil
	}
	if hasPendingInterruptRequest(proj) {
		return nil
	}
	if !ignoreHistoricalHold && goalHeldByPriorFailure(proj, goal) {
		return nil
	}
	maxTurns := goal.EffectiveMaxTurns()
	if goal.CompletedTurns >= maxTurns {
		return nil
	}

	nextTurn := goal.CompletedTurns + 1
	msgID := domain.MessageID(change.id("msg"))
	queued := queuedMessage{
		goalContinuation: true,
		model:            proj.Thread.ModelSelection,
		message: domain.ConversationMessage{
			ID:             msgID,
			Text:           goalContinuationPrompt(*goal, nextTurn, maxTurns),
			CreatedBy:      domain.ActorSystem,
			CreationSource: domain.CreationSourceSystem,
		},
	}
	_, err := p.startRun(change, change.cmdID, queued)
	return err
}

func goalContinuationPrompt(goal domain.ThreadGoal, turn, maxTurns int) string {
	return fmt.Sprintf(
		"Continue working toward the active thread goal (turn %d of %d).\nGoal criteria: %s\n\nVerify progress against the criteria and take the next step. When all criteria are verified and satisfied, call xo_goal with action=\"complete\" and a concise verification summary. If you are blocked and need user intervention, call xo_goal with action=\"blocked\" and explain what is blocking progress.",
		turn,
		maxTurns,
		goal.Criteria,
	)
}

func goalContextNote(proj *domain.ThreadProjection, run domain.Run) (provider.AppContextNote, bool) {
	if proj == nil || run.GoalContinuation || !proj.Thread.Goal.IsActive() {
		return provider.AppContextNote{}, false
	}
	goal := proj.Thread.Goal
	maxTurns := goal.EffectiveMaxTurns()
	return provider.AppContextNote{
		Key: "thread_goal",
		Text: fmt.Sprintf(
			"This thread has an active goal (%d/%d turns completed): %s\nUse the xo_goal tool with action=\"complete\" and a verification summary once all criteria are satisfied, or action=\"blocked\" if user intervention is required.",
			goal.CompletedTurns,
			maxTurns,
			goal.Criteria,
		),
	}, true
}

func emitGoalNotice(change *threadChange, level, text string) error {
	now := change.now
	return change.emitItem(domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    change.proj.Thread.ID,
		Status:      domain.TurnItemStatusCompleted,
		Text:        text,
		NoticeLevel: level,
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &now,
		UpdatedAt:   now,
	})
}
