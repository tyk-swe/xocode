package tui

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const rollbackShaLength = 10

func (m Model) revertTurn(ordinal int) (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread")
	}
	target, ok := checkpointBefore(m.activeProj, ordinal)
	if !ok {
		return m, m.setToast(toastError, "No checkpoint from before this turn")
	}
	return m.openRollbackWithTitle(target, fmt.Sprintf("Revert Turn %d?", ordinal))
}

func (m Model) openRollback(target domain.Checkpoint) (Model, tea.Cmd) {
	return m.openRollbackWithTitle(target, "Revert to this checkpoint?")
}

func (m Model) openRollbackWithTitle(target domain.Checkpoint, title string) (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread")
	}
	canRollbackConv := true
	if caps := m.activeCapabilities(); caps != nil {
		canRollbackConv = caps.CanRollbackWithConversation()
	}
	canRestoreFiles := target.Status == domain.CheckpointStatusReady
	discarded := runsAfter(m.activeProj, checkpointOrdinal(target))
	if !canRollbackConv && !canRestoreFiles {
		return m, m.setToast(toastError, fmt.Sprintf("Checkpoint #%d has no restorable file snapshot", checkpointOrdinal(target)))
	}
	if len(discarded) == 0 && !canRestoreFiles {
		return m, m.setToast(toastError, fmt.Sprintf("Nothing after checkpoint #%d to revert", checkpointOrdinal(target)))
	}
	threadID := m.activeThreadID
	var draft composer.Draft
	var missing []string
	if len(discarded) > 0 {
		message, ok := m.activeProj.RunPrompt(discarded[0])
		if !ok {
			message.Text = promptOfRun(m.activeProj, discarded[0].ID)
		}
		draft = composer.FromMessage(message.Text, message.Attachments)
		_, missing = draft.WithoutUnreadableFiles()
	}
	noop := func(m Model) (Model, tea.Cmd) { return m, nil }
	apply := func(restoreFiles, restoreConversation, force bool) intent {
		return func(m Model) (Model, tea.Cmd) {
			rc := restoreConversation
			restoreDraft := composer.Draft{}
			if restoreConversation {
				restoreDraft = draft
			}
			return m.rollbackTo(RollbackCheckpointInput{
				ThreadID:            threadID,
				ScopeID:             target.ScopeID,
				CheckpointID:        target.ID,
				RestoreFiles:        restoreFiles,
				RestoreConversation: &rc,
				Force:               force,
			}, restoreDraft)
		}
	}
	confirmLocal := func(restoreConversation bool) intent {
		return func(m Model) (Model, tea.Cmd) {
			var options []dialog.ConfirmOption[intent]
			if restoreConversation {
				options = []dialog.ConfirmOption[intent]{
					{Label: "Revert conversation only", Intent: apply(false, true, false)},
					{Label: "Revert local files", Hint: "local checkout", Destructive: true, Intent: apply(true, true, true)},
				}
			} else {
				options = []dialog.ConfirmOption[intent]{
					{Label: "Cancel", Intent: noop},
					{Label: "Restore local files", Hint: "local checkout", Destructive: true, Intent: apply(true, false, true)},
				}
			}
			confirm := dialog.NewConfirm(m.palette, "Local checkout warning", "This thread runs in the main working tree without an isolated worktree. Reverting files will overwrite uncommitted changes in your local checkout.", dialog.Medium, options)
			return m.pushDialog(confirm), nil
		}
	}
	confirmShared := func(restoreConversation bool) intent {
		return func(m Model) (Model, tea.Cmd) {
			var options []dialog.ConfirmOption[intent]
			if restoreConversation {
				options = []dialog.ConfirmOption[intent]{
					{Label: "Revert conversation only", Intent: apply(false, true, false)},
					{Label: "Force revert files", Hint: "shared checkout", Destructive: true, Intent: apply(true, true, true)},
				}
			} else {
				options = []dialog.ConfirmOption[intent]{
					{Label: "Cancel", Intent: noop},
					{Label: "Force restore files", Hint: "shared checkout", Destructive: true, Intent: apply(true, false, true)},
				}
			}
			confirm := dialog.NewConfirm(m.palette, "Shared workspace warning", "Another active thread shares this local checkout. Reverting files may overwrite its uncommitted work.", dialog.Medium, options)
			return m.pushDialog(confirm), nil
		}
	}
	isolated := false
	if shell := m.activeShell(); shell != nil {
		isolated = shell.IsIsolatedWorktree()
	}
	fileOption := func(label string, restoreConversation bool) dialog.ConfirmOption[intent] {
		switch {
		case isolated:
			return dialog.ConfirmOption[intent]{Label: label, Intent: apply(true, restoreConversation, false)}
		case m.hasSharedWorkspaceConflict():
			return dialog.ConfirmOption[intent]{Label: label, Hint: "shared checkout", Intent: confirmShared(restoreConversation)}
		default:
			return dialog.ConfirmOption[intent]{Label: label, Hint: "local checkout", Intent: confirmLocal(restoreConversation)}
		}
	}

	var note string
	var options []dialog.ConfirmOption[intent]
	if canRollbackConv && len(discarded) > 0 {
		note = rollbackNote(target, len(discarded), draft.Value())
		if len(missing) > 0 {
			note += "\n" + missingAttachmentsNote(missing)
		}
		options = append(options, dialog.ConfirmOption[intent]{Label: "Revert conversation only", Intent: apply(false, true, false)})
		if canRestoreFiles {
			options = append(options,
				fileOption("Restore files only", false),
				fileOption("Revert files and conversation", true),
			)
		}
	} else {
		note = fileOnlyRollbackNote(target, !canRollbackConv)
		options = []dialog.ConfirmOption[intent]{
			fileOption("Restore files only", false),
			{Label: "Cancel", Intent: noop},
		}
	}
	return m.pushDialog(dialog.NewConfirm(m.palette, title, note, dialog.Medium, options)), nil
}

func (m Model) openRedo() (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread")
	}
	redo := m.activeProj.Thread.RollbackRedo
	if redo == nil {
		return m, m.setToast(toastError, "Nothing to redo")
	}
	threadID := m.activeThreadID
	if !redo.RestoredFiles {
		return m.redoRollback(RedoCheckpointInput{ThreadID: threadID})
	}
	isolated := false
	if shell := m.activeShell(); shell != nil {
		isolated = shell.IsIsolatedWorktree()
	}
	if isolated {
		return m.redoRollback(RedoCheckpointInput{ThreadID: threadID})
	}
	noop := func(m Model) (Model, tea.Cmd) { return m, nil }
	applyForce := func(m Model) (Model, tea.Cmd) {
		return m.redoRollback(RedoCheckpointInput{ThreadID: threadID, Force: true})
	}
	if m.hasSharedWorkspaceConflict() {
		confirm := dialog.NewConfirm(m.palette, "Shared workspace warning", "Another active thread shares this local checkout. Redoing this rollback will overwrite uncommitted work in your local checkout.", dialog.Medium, []dialog.ConfirmOption[intent]{
			{Label: "Cancel", Intent: noop},
			{Label: "Force redo files", Hint: "shared checkout", Destructive: true, Intent: applyForce},
		})
		return m.pushDialog(confirm), nil
	}
	confirm := dialog.NewConfirm(m.palette, "Local checkout warning", "This thread runs in the main working tree without an isolated worktree. Redoing this rollback will overwrite uncommitted changes in your local checkout.", dialog.Medium, []dialog.ConfirmOption[intent]{
		{Label: "Cancel", Intent: noop},
		{Label: "Redo local files", Hint: "local checkout", Destructive: true, Intent: applyForce},
	})
	return m.pushDialog(confirm), nil
}

func (m Model) redoRollback(input RedoCheckpointInput) (Model, tea.Cmd) {
	threadLabel := m.threadTitle(input.ThreadID)
	return startOperationWithSpec(m.closeDiff(), operationSpec[struct{}]{
		title:      "Redoing rollback",
		submitting: true,
		run: func(ctx context.Context, b Backend) (struct{}, error) {
			return struct{}{}, b.RedoCheckpoint(ctx, input)
		},
		onSuccessState: func(m Model, _ struct{}, _ bool) (Model, tea.Cmd) {
			return m, m.loadSnapshotCmd()
		},
		onSuccessUI: func(m Model, _ struct{}) (Model, tea.Cmd) {
			return m, m.setToast(toastInfo, "Restored pre-rollback state")
		},
		onFailureUI: func(m Model, _ struct{}, err error) (Model, tea.Cmd) {
			formatted := formatError(err)
			m.recordError(formatted)
			return m.details("Redo failed", formatted), nil
		},
		onFailureRecover: func(m Model, _ struct{}, err error) *recoveryItem {
			formatted := formatError(err)
			target := cmp.Or(m.threadTitle(input.ThreadID), threadLabel)
			detail := formatted
			if target != "" {
				detail = "Thread: " + target + "\n\n" + formatted
			}
			return &recoveryItem{
				kind:        recoveryKindRollback,
				title:       "Redoing rollback",
				target:      target,
				errText:     formatted,
				detail:      detail,
				actionLabel: "inspect",
				restore:     func(m Model) (Model, tea.Cmd) { return m.details("Redo failed", detail), nil },
				retry:       func(m Model) (Model, tea.Cmd) { return m.redoRollback(input) },
			}
		},
	})
}

func (m Model) hasSharedWorkspaceConflict() bool {
	if m.activeProj == nil {
		return false
	}
	projectID := m.activeProj.Thread.ProjectID
	for _, thread := range m.threads {
		if thread.ID == m.activeThreadID || thread.ProjectID != projectID || thread.DeletedAt != nil || thread.ArchivedAt != nil || thread.IsIsolatedWorktree() {
			continue
		}
		if thread.Lineage.IsDelegatedTask() && thread.ActiveRunID == nil && !isWorkingThread(thread) && thread.PendingRuntimeRequest == nil {
			continue
		}
		return true
	}
	return false
}

func (m Model) openCheckpoints() (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil || len(m.activeProj.Checkpoints) == 0 {
		return m, m.setToast(toastError, "No checkpoints available for this thread")
	}
	onCheckpoint := func(key, label string, act func(Model, domain.Checkpoint) (Model, tea.Cmd)) dialog.Action[intent] {
		return keyAction(key, label, false, func(m Model, selected string) (Model, tea.Cmd) {
			if m.activeProj == nil || selected == "" {
				return m, nil
			}
			i := slices.IndexFunc(m.activeProj.Checkpoints, func(cp domain.Checkpoint) bool { return string(cp.ID) == selected })
			if i < 0 {
				return m, nil
			}
			return act(m, m.activeProj.Checkpoints[i])
		})
	}
	return m.openList("Checkpoints", dialog.Large, listSource{domains: domainThreadProj, items: Model.checkpointItems},
		onCheckpoint(keymap.DialogRevert, "revert", func(m Model, cp domain.Checkpoint) (Model, tea.Cmd) {
			return m.openRollback(cp)
		}),
		onCheckpoint(keymap.DialogFork, "fork", func(m Model, cp domain.Checkpoint) (Model, tea.Cmd) {
			return m, m.forkThreadCmd(ForkThreadInput{
				SourceThreadID: m.activeThreadID,
				SourcePoint:    domain.ThreadForkSourcePoint{Type: "checkpoint", CheckpointID: cp.ID},
			}, "")
		}),
	)
}

func (m Model) checkpointItems() []dialog.Item[intent] {
	if m.activeProj == nil {
		return nil
	}
	var items []dialog.Item[intent]
	for _, cp := range slices.Backward(m.activeProj.Checkpoints) {
		if cp.Status == domain.CheckpointStatusStale {
			continue
		}
		ord := checkpointOrdinal(cp)
		sha := cp.CommitSHA
		if len(sha) > rollbackShaLength {
			sha = sha[:rollbackShaLength]
		}
		title := fmt.Sprintf("#%d", ord)
		if ord == 0 {
			title = "#0 Baseline"
		} else if cp.RunID != nil {
			if prompt := firstLinePreview(promptOfRun(m.activeProj, *cp.RunID), 48); prompt != "" {
				title = fmt.Sprintf("#%d %s", ord, prompt)
			}
		}
		var hintParts []string
		if cp.FilesTotal != nil && cp.FilesTotal.Count > 0 {
			hintParts = append(hintParts, fmt.Sprintf("+%d -%d", cp.FilesTotal.Additions, cp.FilesTotal.Deletions))
		}
		if sha != "" {
			hintParts = append(hintParts, sha)
		}
		checkpoint := cp
		item := dialog.Item[intent]{
			Key:         string(cp.ID),
			Title:       title,
			Description: string(cp.Status),
			Keywords:    strings.Join([]string{string(cp.ID), cp.CommitSHA, fmt.Sprintf("#%d", ord)}, " "),
			Hint:        strings.Join(hintParts, " · "),
			Intent: func(m Model) (Model, tea.Cmd) {
				if checkpoint.OrdinalWithinScope < 1 {
					return m.openRollback(checkpoint)
				}
				return m.showDiff(diffSource{kind: diffTurn, checkpoint: checkpoint.ID})
			},
		}
		items = append(items, item)
	}
	return items
}

type rollbackOutcome struct {
	draft   composer.Draft
	skipped []string
}

func (m Model) rollbackTo(input RollbackCheckpointInput, draft composer.Draft) (Model, tea.Cmd) {
	origin := m.origin()
	origin.thread = input.ThreadID
	threadLabel := m.threadTitle(input.ThreadID)
	return startOperationWithSpec(m.closeDiff(), operationSpec[rollbackOutcome]{
		title:      "Reverting turn",
		submitting: true,
		run: func(ctx context.Context, b Backend) (rollbackOutcome, error) {
			if err := b.RollbackCheckpoint(ctx, input); err != nil {
				return rollbackOutcome{}, err
			}
			filtered, skipped := draft.WithoutUnreadableFiles()
			return rollbackOutcome{draft: filtered, skipped: skipped}, nil
		},
		onSuccessState: func(m Model, outcome rollbackOutcome, background bool) (Model, tea.Cmd) {
			if !outcome.draft.Empty() {
				if !background && m.activeThreadID == input.ThreadID {
					m.editingQueuedRunID = ""
					m = m.withComposer(m.composer.StashDraft().Restore(outcome.draft))
				} else {
					m, _ = m.recover(restore{
						draft:     outcome.draft,
						origin:    origin,
						hasOrigin: true,
						label:     threadLabel,
					}, nil)
				}
			}
			cmds := []tea.Cmd{m.loadSnapshotCmd()}
			if len(outcome.skipped) > 0 && m.activeThreadID == input.ThreadID {
				cmds = append(cmds, m.setToast(toastWarn, skippedAttachmentsToast(outcome.skipped)))
			}
			return m, tea.Batch(cmds...)
		},
		onFailureUI: func(m Model, _ rollbackOutcome, err error) (Model, tea.Cmd) {
			formatted := formatError(err)
			m.recordError(formatted)
			return m.details("Revert failed", formatted), nil
		},
		onFailureRecover: func(m Model, _ rollbackOutcome, err error) *recoveryItem {
			formatted := formatError(err)
			target := cmp.Or(m.threadTitle(input.ThreadID), threadLabel)
			detail := formatted
			if target != "" {
				detail = "Thread: " + target + "\n\n" + formatted
			}
			return &recoveryItem{
				kind:        recoveryKindRollback,
				title:       "Reverting turn",
				target:      target,
				errText:     formatted,
				detail:      detail,
				actionLabel: "inspect",
				restore:     func(m Model) (Model, tea.Cmd) { return m.details("Revert failed", detail), nil },
				retry:       func(m Model) (Model, tea.Cmd) { return m.rollbackTo(input, draft) },
			}
		},
	})
}

func attachmentBasenames(paths []string) string {
	names := make([]string, len(paths))
	for i, path := range paths {
		names[i] = filepath.Base(path)
	}
	return strings.Join(names, ", ")
}

func missingAttachmentsNote(paths []string) string {
	noun := "Missing attachment"
	if len(paths) != 1 {
		noun = "Missing attachments"
	}
	return fmt.Sprintf("%s will be omitted from the restored draft: %s", noun, attachmentBasenames(paths))
}

func skippedAttachmentsToast(paths []string) string {
	noun := "Skipped missing attachment"
	if len(paths) != 1 {
		noun = "Skipped missing attachments"
	}
	return fmt.Sprintf("%s: %s", noun, attachmentBasenames(paths))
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

func fileOnlyRollbackNote(target domain.Checkpoint, convUnavailable bool) string {
	sha := target.CommitSHA
	if len(sha) > rollbackShaLength {
		sha = sha[:rollbackShaLength]
	}
	var lines []string
	if convUnavailable {
		lines = append(lines, "Conversation rollback is unavailable for this provider. Workspace files will be restored while keeping the conversation intact.")
	} else {
		lines = append(lines, "Restores workspace files without modifying the conversation.")
	}
	lines = append(lines, fmt.Sprintf("Checkpoint #%d %s", checkpointOrdinal(target), sha))
	return strings.Join(lines, "\n")
}

func checkpointOrdinal(cp domain.Checkpoint) int {
	if cp.AppRunOrdinal != nil {
		return *cp.AppRunOrdinal
	}
	return cp.OrdinalWithinScope
}

func checkpointBefore(p *domain.ThreadProjection, ordinal int) (domain.Checkpoint, bool) {
	if p == nil {
		return domain.Checkpoint{}, false
	}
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
	if p == nil {
		return nil
	}
	runs := slices.DeleteFunc(slices.Clone(p.Runs), func(run domain.Run) bool { return run.Hidden() || run.Status == domain.RunStatusQueued })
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
