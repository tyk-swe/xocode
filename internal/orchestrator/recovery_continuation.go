package orchestrator

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	maxCancelledBackgroundWorkNoteItems  = 10
	maxCancelledBackgroundWorkLabelRunes = 160
	maxContinuationChain                 = 3
	continuationLoopWindow               = 5 * time.Minute
	cancelledBackgroundWorkNoteKey       = "cancelled_background_work"
	restartContinuePrompt                = "The previous session was interrupted before your turn finished. Review any cancelled background work notes and continue where you left off."
)

func collectCancelledBackgroundWaits(
	waits []domain.BackgroundWaitTask,
	covers func(domain.BackgroundWaitTask) bool,
	now time.Time,
) []domain.CancelledBackgroundWork {
	if len(waits) == 0 {
		return nil
	}
	var out []domain.CancelledBackgroundWork
	for _, w := range waits {
		if covers != nil && !covers(w) {
			continue
		}
		kind := cmp.Or(strings.TrimSpace(w.Kind), "background_task")
		label := cmp.Or(strings.TrimSpace(w.Description), strings.TrimSpace(w.TaskID), "background task")
		out = append(out, domain.CancelledBackgroundWork{
			Kind:        kind,
			TaskID:      strings.TrimSpace(w.TaskID),
			Label:       label,
			CancelledAt: now,
		})
	}
	return out
}

func collectCancelledNativeSubagents(
	proj *domain.ThreadProjection,
	covers func(domain.Subagent) bool,
	now time.Time,
) []domain.CancelledBackgroundWork {
	running := runningNativeSubagents(proj)
	if len(running) == 0 {
		return nil
	}
	var out []domain.CancelledBackgroundWork
	for _, sub := range running {
		if covers != nil && !covers(sub) {
			continue
		}
		label := cmp.Or(strings.TrimSpace(sub.Title), strings.TrimSpace(sub.Prompt), string(sub.ID), "subagent")
		out = append(out, domain.CancelledBackgroundWork{
			Kind:        "subagent",
			TaskID:      string(sub.ID),
			Label:       label,
			CancelledAt: now,
		})
	}
	return out
}

func cancelledBackgroundWorkKey(item domain.CancelledBackgroundWork) string {
	if item.TaskID != "" {
		return item.Kind + "\x00id\x00" + item.TaskID
	}
	return item.Kind + "\x00label\x00" + item.Label
}

func mergeCancelledBackgroundWork(change *threadChange, items []domain.CancelledBackgroundWork) error {
	if len(items) == 0 {
		return nil
	}
	existing := change.proj.Thread.CancelledBackgroundWork
	merged := make([]domain.CancelledBackgroundWork, 0, len(existing)+len(items))
	seen := make(map[string]int, len(existing)+len(items))
	for _, item := range existing {
		seen[cancelledBackgroundWorkKey(item)] = len(merged)
		merged = append(merged, item)
	}
	for _, item := range items {
		key := cancelledBackgroundWorkKey(item)
		if idx, ok := seen[key]; ok {
			merged[idx] = item
			continue
		}
		seen[key] = len(merged)
		merged = append(merged, item)
	}
	if slices.Equal(merged, existing) {
		return nil
	}
	return change.emit(
		domain.EventThreadCancelledBackgroundWorkUpdated,
		ThreadCancelledBackgroundWorkUpdatedPayload{Items: merged},
		nil,
		nil,
	)
}

func clearCancelledBackgroundWork(change *threadChange) error {
	if len(change.proj.Thread.CancelledBackgroundWork) == 0 {
		return nil
	}
	return change.emit(
		domain.EventThreadCancelledBackgroundWorkUpdated,
		ThreadCancelledBackgroundWorkUpdatedPayload{},
		nil,
		nil,
	)
}

func sanitizeRecoveryLabel(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return "background work"
	}
	if utf8.RuneCountInString(collapsed) <= maxCancelledBackgroundWorkLabelRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return string(runes[:maxCancelledBackgroundWorkLabelRunes-3]) + "..."
}

func formatCancelledBackgroundWorkNote(items []domain.CancelledBackgroundWork) (provider.AppContextNote, bool) {
	if len(items) == 0 {
		return provider.AppContextNote{}, false
	}
	limit := min(len(items), maxCancelledBackgroundWorkNoteItems)
	var b strings.Builder
	b.WriteString("The previous session or daemon process ended while the following background work was still running. These tasks were cancelled and will not report results unless you restart or re-check them:\n")
	for _, item := range items[:limit] {
		kind := cmp.Or(strings.TrimSpace(item.Kind), "background_task")
		fmt.Fprintf(&b, "- [%s] %s\n", kind, sanitizeRecoveryLabel(item.Label))
	}
	if overflow := len(items) - limit; overflow > 0 {
		if overflow == 1 {
			b.WriteString("...and 1 more cancelled background item.")
		} else {
			fmt.Fprintf(&b, "...and %d more cancelled background items.", overflow)
		}
	}
	return provider.AppContextNote{
		Key:  cancelledBackgroundWorkNoteKey,
		Text: strings.TrimRight(b.String(), "\n"),
	}, true
}

func hasPendingPermissionOrRuntimeRequest(proj *domain.ThreadProjection, runID *domain.RunID) bool {
	appOwned := make(map[domain.NodeID]bool)
	for _, sub := range proj.Subagents {
		if sub.Origin == domain.SubagentOriginAppOwned {
			appOwned[sub.ID] = true
		}
	}
	for _, req := range proj.RuntimeRequests {
		if req.Status != domain.RuntimeRequestPending {
			continue
		}
		if req.SubagentID != nil && appOwned[*req.SubagentID] {
			continue
		}
		if runID != nil && req.RunID != nil && *req.RunID != *runID {
			continue
		}
		return true
	}
	return false
}

func effectiveContinuationModel(proj *domain.ThreadProjection, run domain.Run) domain.ModelSelection {
	if run.ModelSelection.InstanceID != "" {
		return run.ModelSelection
	}
	return proj.Thread.ModelSelection
}

func eligibleForRestartContinuation(proj *domain.ThreadProjection, run domain.Run, hadPendingRequest bool) bool {
	if proj == nil || proj.Thread.DeletedAt != nil || proj.Thread.ArchivedAt != nil {
		return false
	}
	if proj.Thread.Lineage.IsDelegatedTask() || proj.Thread.RollbackRequestID != nil || proj.AwaitsWorktree() {
		return false
	}
	if run.IsScheduledSession() || run.GoalContinuation || hadPendingRequest || interruptRequested(proj, run.ID) {
		return false
	}
	return effectiveContinuationModel(proj, run).InstanceID != ""
}

func pruneContinuationTimestamps(chain *domain.ContinuationChain, now time.Time) []time.Time {
	if chain == nil || len(chain.Timestamps) == 0 {
		return nil
	}
	cutoff := now.Add(-continuationLoopWindow)
	var recent []time.Time
	for _, ts := range chain.Timestamps {
		if !ts.Before(cutoff) {
			recent = append(recent, ts)
		}
	}
	return recent
}

func (p CommandPolicy) maybeScheduleRestartContinuation(
	change *threadChange,
	interruptedRun domain.Run,
	hadPendingRequest bool,
) (bool, error) {
	if !eligibleForRestartContinuation(change.proj, interruptedRun, hadPendingRequest) {
		return false, nil
	}
	if p.ActiveRun(change.proj) != nil || p.HasPendingCheckpoint(change.proj) {
		return false, nil
	}

	now := change.now
	recent := pruneContinuationTimestamps(change.proj.Thread.ContinuationChain, now)
	if len(recent) >= maxContinuationChain {
		updated := &domain.ContinuationChain{
			Count:      len(recent),
			Timestamps: recent,
		}
		if err := change.emit(
			domain.EventThreadContinuationChainUpdated,
			ThreadContinuationChainUpdatedPayload{Chain: updated},
			&interruptedRun.ID,
			nil,
		); err != nil {
			return false, err
		}
		if err := holdQueue(change); err != nil {
			return false, err
		}
		notice := domain.TurnItem{
			ID:          domain.TurnItemID(change.id("itm")),
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    change.proj.Thread.ID,
			RunID:       &interruptedRun.ID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        fmt.Sprintf("Auto-continuation paused after %d interruptions within %d minutes. Resume manually when ready.", maxContinuationChain, int(continuationLoopWindow/time.Minute)),
			NoticeLevel: "warning",
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &now,
			UpdatedAt:   now,
		}
		if err := change.emitItem(notice); err != nil {
			return false, err
		}
		return false, nil
	}

	nextTimestamps := append(slices.Clone(recent), now)
	updated := &domain.ContinuationChain{
		Count:      len(nextTimestamps),
		Timestamps: nextTimestamps,
	}
	if err := change.emit(
		domain.EventThreadContinuationChainUpdated,
		ThreadContinuationChainUpdatedPayload{Chain: updated},
		&interruptedRun.ID,
		nil,
	); err != nil {
		return false, err
	}

	sourceRunID := interruptedRun.ID
	msgID := domain.MessageID(change.id("msg"))
	queued := queuedMessage{
		restartContinuationOfRunID: &sourceRunID,
		model:                      effectiveContinuationModel(change.proj, interruptedRun),
		runtimeMode:                interruptedRun.RuntimeMode,
		interactionMode:            interruptedRun.InteractionMode,
		ceiling:                    interruptedRun.PermissionCeiling,
		message: domain.ConversationMessage{
			ID:             msgID,
			Text:           restartContinuePrompt,
			CreatedBy:      domain.ActorSystem,
			CreationSource: domain.CreationSourceSystem,
		},
	}
	if _, err := p.startRun(change, change.cmdID, queued); err != nil {
		return false, err
	}
	return true, nil
}

func clearContinuationChain(change *threadChange) error {
	if change.proj.Thread.ContinuationChain == nil {
		return nil
	}
	return change.emit(
		domain.EventThreadContinuationChainUpdated,
		ThreadContinuationChainUpdatedPayload{Chain: nil},
		nil,
		nil,
	)
}
