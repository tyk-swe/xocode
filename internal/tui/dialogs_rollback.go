package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

const (
	rollbackShaLength  = 10
	rollbackBlockedMsg = "Provider does not support conversation rollback. Coordinated rollback is blocked before modifying workspace files."
)

func (m Model) revertTurn(ordinal int) (Model, tea.Cmd) {
	target, ok := checkpointBefore(m.activeProj, ordinal)
	if !ok {
		return m, m.setToast(toastError, "No checkpoint from before this turn")
	}
	return m.openRollback(target)
}

func (m Model) openRollback(target domain.Checkpoint) (Model, tea.Cmd) {
	if caps := m.activeCapabilities(); caps != nil && !caps.CanRollbackWithConversation() {
		return m.openText("Revert unavailable", dialog.Medium, func(_ Model, width int) []string {
			return strings.Split(ansi.Wrap(rollbackBlockedMsg, width, ""), "\n")
		}), nil
	}
	discarded := runsAfter(m.activeProj, checkpointOrdinal(target))
	if len(discarded) == 0 {
		return m, m.setToast(toastError, fmt.Sprintf("Nothing after checkpoint #%d to revert", checkpointOrdinal(target)))
	}
	threadID, prompt := m.activeThreadID, promptOfRun(m.activeProj, discarded[0].ID)
	apply := func(restoreFiles bool) intent {
		return func(m Model) (Model, tea.Cmd) {
			return m.rollbackTo(RollbackCheckpointInput{
				ThreadID:     threadID,
				ScopeID:      target.ScopeID,
				CheckpointID: target.ID,
				RestoreFiles: restoreFiles,
			}, prompt)
		}
	}
	return m.openList("Revert to this checkpoint?", dialog.Medium, listSource{
		note: func(Model) string { return rollbackNote(target, len(discarded), prompt) },
		items: func(m Model) []dialog.Item[intent] {
			isolated := false
			if shell := m.activeShell(); shell != nil {
				isolated = shell.IsIsolatedWorktree()
			}
			files := dialog.Item[intent]{Key: "files", Title: "Revert files too", Disabled: !isolated, Intent: apply(true)}
			if !isolated {
				files.Hint = "worktree only"
			}
			return []dialog.Item[intent]{
				{Key: "keep", Title: "Revert and keep changes", Intent: apply(false)},
				files,
			}
		},
	})
}

func (m Model) rollbackTo(input RollbackCheckpointInput, prompt string) (Model, tea.Cmd) {
	m = m.closeDiff()
	if strings.TrimSpace(prompt) != "" {
		m.composer = m.composer.StashDraft()
		m = m.withComposer(m.composer.SetValue(prompt))
	}
	return m, m.actionCmd("", true, func(ctx context.Context, b Backend) error {
		return b.RollbackCheckpoint(ctx, input)
	})
}

func rollbackNote(target domain.Checkpoint, turns int, prompt string) string {
	sha := target.CommitSHA
	if len(sha) > rollbackShaLength {
		sha = sha[:rollbackShaLength]
	}
	lines := []string{
		fmt.Sprintf("Removes %s from the conversation and puts the first prompt back in the composer.", pluralize(turns, "turn")),
		fmt.Sprintf("Back to checkpoint #%d %s", checkpointOrdinal(target), sha),
	}
	if strings.TrimSpace(prompt) != "" {
		lines = append(lines, "Prompt: "+firstLinePreview(prompt, dialog.Medium))
	}
	return strings.Join(lines, "\n")
}

func checkpointOrdinal(cp domain.Checkpoint) int {
	if cp.AppRunOrdinal != nil {
		return *cp.AppRunOrdinal
	}
	return cp.OrdinalWithinScope
}

func checkpointBefore(p *domain.ThreadProjection, ordinal int) (domain.Checkpoint, bool) {
	var found domain.Checkpoint
	ok := false
	for _, cp := range p.Checkpoints {
		at := checkpointOrdinal(cp)
		if cp.Status != domain.CheckpointStatusStale && at < ordinal && (!ok || at >= checkpointOrdinal(found)) {
			found, ok = cp, true
		}
	}
	return found, ok
}

func keptRuns(p *domain.ThreadProjection) []domain.Run {
	runs := slices.DeleteFunc(slices.Clone(p.Runs), func(r domain.Run) bool {
		return r.Status == domain.RunStatusRolledBack || r.Status == domain.RunStatusCancelled && r.StartedAt == nil
	})
	slices.SortFunc(runs, func(a, b domain.Run) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return runs
}

func runsAfter(p *domain.ThreadProjection, ordinal int) []domain.Run {
	return slices.DeleteFunc(keptRuns(p), func(r domain.Run) bool { return r.Ordinal <= ordinal })
}

func promptOfRun(p *domain.ThreadProjection, id domain.RunID) string {
	for _, item := range p.TurnItems {
		if item.Type == domain.TurnItemUserMessage && item.RunID != nil && *item.RunID == id && strings.TrimSpace(item.Text) != "" {
			return item.Text
		}
	}
	for _, run := range p.Runs {
		if run.ID != id {
			continue
		}
		for _, message := range p.Messages {
			if message.ID == run.UserMessageID {
				return message.Text
			}
		}
	}
	return ""
}
