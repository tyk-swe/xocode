package orchestrator

import (
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

func findRun(proj *domain.ThreadProjection, runID domain.RunID) *domain.Run {
	return findByID(proj.Runs, runID, func(r domain.Run) domain.RunID { return r.ID })
}

func findMessage(proj *domain.ThreadProjection, msgID domain.MessageID) *domain.ConversationMessage {
	return findByID(proj.Messages, msgID, func(m domain.ConversationMessage) domain.MessageID { return m.ID })
}

func findProviderThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) *domain.ProviderThread {
	return findByID(proj.ProviderThreads, ptID, func(pt domain.ProviderThread) domain.ProviderThreadID { return pt.ID })
}

func findCheckpoint(proj *domain.ThreadProjection, cpID domain.CheckpointID) *domain.Checkpoint {
	return findByID(proj.Checkpoints, cpID, func(cp domain.Checkpoint) domain.CheckpointID { return cp.ID })
}

func activeProviderThread(proj *domain.ThreadProjection, instanceID domain.ProviderInstanceID) *domain.ProviderThread {
	return activeProviderThreadForDriver(proj, instanceID, "")
}

func activeProviderThreadForDriver(proj *domain.ThreadProjection, instanceID domain.ProviderInstanceID, driver domain.ProviderDriverKind) *domain.ProviderThread {
	if proj.Thread.ActiveProviderThreadID != nil {
		if pt := findProviderThread(proj, *proj.Thread.ActiveProviderThreadID); pt != nil && !pt.ScheduledSession && !isRetired(*pt) {
			if pt.ProviderInstanceID == instanceID {
				return pt
			}
			if driver != "" && pt.Driver == driver && pt.NativeThreadRef != nil && pt.NativeThreadRef.Strength == domain.NativeRefStrong && pt.NativeThreadRef.NativeID != "" {
				return pt
			}
		}
	}
	for _, pt := range slices.Backward(proj.ProviderThreads) {
		if pt.ProviderInstanceID != instanceID || pt.ScheduledSession {
			continue
		}
		if isRetired(pt) {
			return nil
		}
		return &pt
	}
	return nil
}

func isRetired(thread domain.ProviderThread) bool {
	return thread.Status == domain.ProviderThreadClosed || thread.Status == domain.ProviderThreadArchived
}

func heldTurns(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) []domain.ProviderTurn {
	return slices.DeleteFunc(providerTurnsForThread(proj, ptID), func(turn domain.ProviderTurn) bool {
		return slices.ContainsFunc(proj.Attempts, func(attempt domain.RunAttempt) bool {
			run := findRun(proj, attempt.RunID)
			return turn.RunAttemptID != nil && *turn.RunAttemptID == attempt.ID && run != nil && run.Status == domain.RunStatusRolledBack
		})
	})
}

func providerTurnsForThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) []domain.ProviderTurn {
	var out []domain.ProviderTurn
	for _, t := range proj.ProviderTurns {
		if t.ProviderThreadID == ptID {
			out = append(out, t)
		}
	}
	return out
}

func nativeTurnOfRun(proj *domain.ThreadProjection, runID domain.RunID, ptID domain.ProviderThreadID) *domain.ProviderTurnID {
	run := findRun(proj, runID)
	if run == nil || run.ActiveAttemptID == nil {
		return nil
	}
	for _, turn := range providerTurnsForThread(proj, ptID) {
		if turn.RunAttemptID != nil && *turn.RunAttemptID == *run.ActiveAttemptID &&
			turn.NativeTurnRef != nil && turn.NativeTurnRef.NativeID != "" {
			return &turn.ID
		}
	}
	return nil
}

func countProviderTurnsForThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) int {
	n := 0
	for _, t := range proj.ProviderTurns {
		if t.ProviderThreadID == ptID {
			n++
		}
	}
	return n
}

func findActiveProviderTurnID(proj *domain.ThreadProjection, run *domain.Run) domain.ProviderTurnID {
	if run == nil {
		return ""
	}
	if run.ActiveAttemptID != nil {
		for _, t := range slices.Backward(proj.ProviderTurns) {
			if t.RunAttemptID != nil && *t.RunAttemptID == *run.ActiveAttemptID {
				return t.ID
			}
		}
	}
	for _, t := range slices.Backward(proj.ProviderTurns) {
		if t.Status == domain.ProviderTurnRunning {
			return t.ID
		}
	}
	return ""
}
