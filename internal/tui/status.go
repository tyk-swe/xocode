package tui

import (
	"image/color"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func pill(label string, foreground, background color.Color) string {
	return lipgloss.NewStyle().Padding(0, 1).Bold(true).Foreground(foreground).Background(background).Render(label)
}

func workflowPill(palette ui.Palette, status domain.WorkflowRunStatus) string {
	switch status {
	case domain.WorkflowRunRunning:
		return pill("running", palette.Build, palette.Selected)
	case domain.WorkflowRunWaiting:
		return pill("waiting", palette.Warning, palette.Element)
	case domain.WorkflowRunPaused:
		return pill("paused", palette.Muted, palette.Element)
	case domain.WorkflowRunCompleted:
		return pill("completed", palette.Success, palette.Element)
	case domain.WorkflowRunFailed:
		return pill("failed", palette.Error, palette.Diff.RemovedBg)
	default:
		return pill(string(status), palette.Muted, palette.Panel)
	}
}

func subagentPill(palette ui.Palette, status domain.SubagentStatus) string {
	switch status {
	case domain.SubagentStatusRunning, domain.SubagentStatusPending:
		return pill(string(status), palette.Build, palette.Selected)
	case domain.SubagentStatusWaiting, domain.SubagentStatusCancelled, domain.SubagentStatusInterrupted:
		return pill(string(status), palette.Muted, palette.Element)
	case domain.SubagentStatusCompleted:
		return pill("done", palette.Success, palette.Element)
	case domain.SubagentStatusFailed:
		return pill("failed", palette.Error, palette.Diff.RemovedBg)
	default:
		return pill(string(status), palette.Muted, palette.Panel)
	}
}
