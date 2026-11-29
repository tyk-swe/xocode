package tui

import (
	"fmt"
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

func (m Model) openRollback(cp domain.Checkpoint) (Model, tea.Cmd) {
	if caps := m.activeCapabilities(); caps != nil && !caps.CanRollbackWithConversation() {
		return m.openText("Revert unavailable", dialog.Medium, func(_ Model, width int) []string {
			return strings.Split(ansi.Wrap(rollbackBlockedMsg, width, ""), "\n")
		}), nil
	}
	threadID, prompt := m.activeThreadID, findPromptForCheckpoint(m.activeProj, cp)
	apply := func(restoreFiles bool) intent {
		return func(m Model) (Model, tea.Cmd) {
			return m.rollbackTo(RollbackCheckpointInput{
				ThreadID:     threadID,
				ScopeID:      cp.ScopeID,
				CheckpointID: cp.ID,
				RestoreFiles: restoreFiles,
			}, prompt)
		}
	}
	return m.openList("Revert to this checkpoint?", dialog.Medium, listSource{
		note: func(Model) string { return rollbackNote(cp, prompt) },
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
	if !input.RestoreFiles && strings.TrimSpace(prompt) != "" {
		m = m.withComposer(m.composer.SetValue(prompt))
	}
	return m, m.rollbackCheckpointCmd(input)
}

func rollbackNote(cp domain.Checkpoint, prompt string) string {
	sha := cp.CommitSHA
	if len(sha) > rollbackShaLength {
		sha = sha[:rollbackShaLength]
	}
	lines := []string{
		"Rewinds the conversation to this checkpoint and puts its prompt back in the composer.",
		fmt.Sprintf("Checkpoint #%d %s", cp.OrdinalWithinScope, sha),
	}
	if total := cp.FilesTotal; total != nil {
		lines = append(lines, fmt.Sprintf("%s, +%d -%d", pluralize(total.Count, "file"), total.Additions, total.Deletions))
	}
	if strings.TrimSpace(prompt) != "" {
		lines = append(lines, "Prompt: "+firstLinePreview(prompt, dialog.Medium))
	}
	return strings.Join(lines, "\n")
}
