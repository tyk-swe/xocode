package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
)

type rollbackChoice int

const (
	rollbackChoiceKeepFiles rollbackChoice = iota
	rollbackChoiceRevertFiles
	rollbackChoiceCancel
)

type rollbackModalResult struct {
	RestoreFiles  bool
	RestorePrompt string
}

type rollbackModal struct {
	theme              *Theme
	threadID           domain.ThreadID
	checkpoint         domain.Checkpoint
	canRollback        bool
	isIsolatedWorktree bool
	restorePrompt      string
	choice             rollbackChoice
}

func (r *rollbackModal) Update(msg tea.KeyPressMsg) (*rollbackModalResult, bool) {
	if !r.canRollback {
		switch msg.String() {
		case "esc", "q", "enter", "n":
			return nil, true
		}
		return nil, false
	}

	switch msg.String() {
	case "esc", "q", "n":
		return nil, true
	case "left", "h", "up", "k", "shift+tab":
		r.moveChoice(-1)
	case "right", "l", "down", "j", "tab":
		r.moveChoice(1)
	case "1":
		r.choice = rollbackChoiceKeepFiles
	case "2":
		if r.isIsolatedWorktree {
			r.choice = rollbackChoiceRevertFiles
		}
	case "3":
		r.choice = rollbackChoiceCancel
	case "enter", "y":
		if r.choice == rollbackChoiceCancel {
			return nil, true
		}
		if r.choice == rollbackChoiceRevertFiles && !r.isIsolatedWorktree {
			return nil, false
		}
		return &rollbackModalResult{
			RestoreFiles:  r.choice == rollbackChoiceRevertFiles,
			RestorePrompt: r.restorePrompt,
		}, true
	}
	return nil, false
}

func (r *rollbackModal) moveChoice(delta int) {
	order := []rollbackChoice{rollbackChoiceKeepFiles}
	if r.isIsolatedWorktree {
		order = append(order, rollbackChoiceRevertFiles)
	}
	order = append(order, rollbackChoiceCancel)

	idx := 0
	for i, c := range order {
		if c == r.choice {
			idx = i
			break
		}
	}
	r.choice = order[(idx+delta+len(order))%len(order)]
}

func (r rollbackModal) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-4, 36), 68)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 20)
	sha := r.checkpoint.CommitSHA
	if len(sha) > 10 {
		sha = sha[:10]
	}

	lines := []string{
		r.theme.ModalTitle.Render("Edit from here?"),
		r.theme.Subtle.Render(truncateString(fmt.Sprintf("Coordinated Rollback · Checkpoint #%d (%s)", r.checkpoint.OrdinalWithinScope, sha), innerW)),
		"",
		r.theme.Muted.Render(truncateString("Ref: "+string(r.checkpoint.Ref), innerW)),
	}
	if r.checkpoint.FilesTotal != nil {
		lines = append(lines, r.theme.Muted.Render(fmt.Sprintf("Snapshot files: %d (+%d / -%d)",
			r.checkpoint.FilesTotal.Count, r.checkpoint.FilesTotal.Additions, r.checkpoint.FilesTotal.Deletions)))
	}
	if strings.TrimSpace(r.restorePrompt) != "" {
		lines = append(lines, r.theme.Subtle.Render(truncateString("Prompt: "+firstLinePreview(r.restorePrompt, max(innerW-10, 12)), innerW)))
	}
	lines = append(lines, "")

	if !r.canRollback {
		lines = append(lines,
			r.theme.ErrorCard.Width(innerW+r.theme.ErrorCard.GetHorizontalBorderSize()).Render(wrapTextPreserveIndent("Provider does not support conversation rollback. Coordinated rollback is blocked before modifying workspace files.", max(innerW-4, 12))),
			"",
			r.theme.Subtle.Render("Press Esc or Enter to close"),
		)
	} else {
		lines = append(lines,
			r.theme.Muted.Render(wrapTextPreserveIndent("Rewind conversation history to this checkpoint and restore the prompt into the composer.", innerW)),
		)
		if !r.isIsolatedWorktree {
			lines = append(lines, r.theme.Subtle.Render(truncateString("Note: Revert files too is disabled outside isolated worktrees.", innerW)))
		}
		lines = append(lines, "")

		keepBtn := r.theme.OptionNormal.Render("Revert and keep changes")
		if r.choice == rollbackChoiceKeepFiles {
			keepBtn = r.theme.OptionActive.Render("▸ Revert and keep changes")
		}

		var filesBtn string
		if !r.isIsolatedWorktree {
			filesBtn = r.theme.ComposerPillInactive.Render("× Revert files too (worktree only)")
		} else if r.choice == rollbackChoiceRevertFiles {
			filesBtn = r.theme.OptionDanger.Render("▸ Revert files too")
		} else {
			filesBtn = r.theme.OptionNormal.Render("Revert files too")
		}

		cancelBtn := r.theme.OptionNormal.Render("Cancel")
		if r.choice == rollbackChoiceCancel {
			cancelBtn = r.theme.OptionActive.Render("▸ Cancel")
		}

		lines = append(lines,
			truncateString(keepBtn, innerW),
			truncateString(filesBtn, innerW),
			truncateString(cancelBtn, innerW),
			"",
			r.theme.Subtle.Render(truncateString("↑/↓/Tab select · Enter confirm · Esc cancel", innerW)),
		)
	}
	rendered := r.theme.ModalBox.Padding(0, 1).Width(max(boxW, 18)).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

func clampRenderedBox(rendered string, maxWidth, maxHeight int) string {
	clipped := clipLinesToWidth(rendered, maxWidth)
	lines := strings.Split(clipped, "\n")
	if maxHeight > 0 && len(lines) > maxHeight {
		lines = lines[:maxHeight]
	}
	return strings.Join(lines, "\n")
}
