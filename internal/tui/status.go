package tui

import (
	"fmt"
	"image/color"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func pill(label string, foreground, background color.Color) string {
	return lipgloss.NewStyle().Padding(0, 1).Bold(true).Foreground(foreground).Background(background).Render(label)
}

func toolCallVisibilityLabel(mode string) string {
	switch mode {
	case config.ToolCallVisibilityHideSuccessful:
		return "Failures only"
	case config.ToolCallVisibilityHideAll:
		return "Tools hidden"
	case config.ToolCallVisibilityZen:
		return "Zen"
	default:
		return "All tools"
	}
}

func visibilityBadge(palette ui.Palette, mode, shortcut string) string {
	if mode == "" || mode == config.ToolCallVisibilityShowAll {
		return ""
	}
	badge := pill(toolCallVisibilityLabel(mode), palette.Warning, palette.Element)
	if shortcut != "" {
		badge += " " + ui.Fg(palette.Muted).Render(shortcut)
	}
	return badge
}

func goalPill(palette ui.Palette, goal *domain.ThreadGoal) string {
	if goal == nil {
		return ""
	}
	maxTurns := goal.EffectiveMaxTurns()
	switch goal.Status {
	case domain.ThreadGoalActive:
		return pill(fmt.Sprintf("goal %d/%d", goal.CompletedTurns, maxTurns), palette.Build, palette.Selected)
	case domain.ThreadGoalPaused:
		return pill(fmt.Sprintf("goal paused %d/%d", goal.CompletedTurns, maxTurns), palette.Warning, palette.Element)
	case domain.ThreadGoalCompleted:
		return pill(fmt.Sprintf("goal done %d/%d", goal.CompletedTurns, maxTurns), palette.Success, palette.Element)
	case domain.ThreadGoalStopped:
		return pill(fmt.Sprintf("goal stopped %d/%d", goal.CompletedTurns, maxTurns), palette.Error, palette.Diff.RemovedBg)
	default:
		return pill(fmt.Sprintf("goal %s %d/%d", goal.Status, goal.CompletedTurns, maxTurns), palette.Muted, palette.Panel)
	}
}

func goalStatusPill(palette ui.Palette, status domain.ThreadGoalStatus) string {
	switch status {
	case domain.ThreadGoalActive:
		return pill("active", palette.Build, palette.Selected)
	case domain.ThreadGoalPaused:
		return pill("paused", palette.Warning, palette.Element)
	case domain.ThreadGoalCompleted:
		return pill("done", palette.Success, palette.Element)
	case domain.ThreadGoalStopped:
		return pill("stopped", palette.Error, palette.Diff.RemovedBg)
	default:
		return pill(string(status), palette.Muted, palette.Panel)
	}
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

func terminalPill(palette ui.Palette, sessions []domain.TerminalSession) string {
	if len(sessions) == 0 {
		return ""
	}
	running := 0
	for _, s := range sessions {
		if s.Status == domain.TerminalStatusRunning {
			running++
		}
	}
	switch {
	case running > 0 && running == len(sessions):
		return pill(fmt.Sprintf("term %d running", running), palette.Success, palette.Element)
	case running > 0:
		return pill(fmt.Sprintf("term %d (%d live)", len(sessions), running), palette.Success, palette.Element)
	default:
		return pill(fmt.Sprintf("term %d exited", len(sessions)), palette.Muted, palette.Element)
	}
}
