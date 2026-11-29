package tui

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Theme struct {
	Palette ui.Palette
	Bg      color.Color
	Muted   lipgloss.Style

	PillWaiting  lipgloss.Style
	PillIdle     lipgloss.Style
	PillApproval lipgloss.Style
	PillWorking  lipgloss.Style
	PillFailed   lipgloss.Style
	PillDone     lipgloss.Style

	ToastInfo    lipgloss.Style
	ToastSuccess lipgloss.Style
	ToastError   lipgloss.Style
}

func DefaultTheme() *Theme {
	p := ui.Dark()
	pill := lipgloss.NewStyle().Padding(0, 1).Bold(true)
	raised := pill.Background(p.Element)
	toast := lipgloss.NewStyle().Padding(0, 1)

	return &Theme{
		Palette: p,
		Bg:      p.Screen,
		Muted:   lipgloss.NewStyle().Foreground(p.Muted),

		PillWaiting:  raised.Foreground(p.Muted),
		PillIdle:     pill.Background(p.Panel).Foreground(p.Muted),
		PillApproval: raised.Foreground(p.Warning),
		PillWorking:  pill.Background(p.Selected).Foreground(p.Build),
		PillFailed:   pill.Background(p.Diff.RemovedBg).Foreground(p.Error),
		PillDone:     raised.Foreground(p.Success),

		ToastInfo:    toast.Background(p.Selected).Foreground(p.Text),
		ToastSuccess: toast.Background(p.Element).Foreground(p.Success),
		ToastError:   toast.Background(p.Diff.RemovedBg).Foreground(p.Error),
	}
}

func (t *Theme) RenderWorkflowStatus(status domain.WorkflowRunStatus) string {
	switch status {
	case domain.WorkflowRunRunning:
		return t.PillWorking.Render("running")
	case domain.WorkflowRunWaiting:
		return t.PillApproval.Render("waiting")
	case domain.WorkflowRunPaused:
		return t.PillWaiting.Render("paused")
	case domain.WorkflowRunCompleted:
		return t.PillDone.Render("completed")
	case domain.WorkflowRunFailed:
		return t.PillFailed.Render("failed")
	case domain.WorkflowRunCancelled, domain.WorkflowRunStopped:
		return t.PillIdle.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

func (t *Theme) RenderSubagentStatus(status domain.SubagentStatus) string {
	switch status {
	case domain.SubagentStatusRunning, domain.SubagentStatusPending:
		return t.PillWorking.Render(string(status))
	case domain.SubagentStatusWaiting:
		return t.PillWaiting.Render("waiting")
	case domain.SubagentStatusCompleted:
		return t.PillDone.Render("done")
	case domain.SubagentStatusFailed:
		return t.PillFailed.Render("failed")
	case domain.SubagentStatusCancelled, domain.SubagentStatusInterrupted:
		return t.PillWaiting.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

func visualWidth(s string) int {
	return ansi.StringWidth(s)
}

func truncateString(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= maxLen {
		return s
	}
	return ansi.Truncate(s, maxLen, "…")
}

func alignLeftRight(left, right string, width int) string {
	if width <= 0 {
		return ""
	}
	if right == "" {
		return truncateString(left, width)
	}
	if left == "" {
		r := truncateString(right, width)
		pad := width - visualWidth(r)
		if pad <= 0 {
			return r
		}
		return strings.Repeat(" ", pad) + r
	}
	lw := visualWidth(left)
	rw := visualWidth(right)
	if lw+1+rw <= width {
		return left + strings.Repeat(" ", width-lw-rw) + right
	}
	if width < 3 {
		return truncateString(left, width)
	}
	if rw <= width-2 {
		tLeft := truncateString(left, width-rw-1)
		gap := max(width-visualWidth(tLeft)-rw, 1)
		return tLeft + strings.Repeat(" ", gap) + right
	}
	rightBudget := max(width/2, 1)
	tRight := truncateString(right, rightBudget)
	trw := visualWidth(tRight)
	leftBudget := width - trw - 1
	if leftBudget <= 0 {
		return truncateString(left, width)
	}
	tLeft := truncateString(left, leftBudget)
	gap := max(width-visualWidth(tLeft)-trw, 1)
	return tLeft + strings.Repeat(" ", gap) + tRight
}

func clipLinesToWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, len(lines))
	for i, line := range lines {
		if visualWidth(line) > width {
			out[i] = truncateString(line, width)
			continue
		}
		out[i] = line
	}
	return strings.Join(out, "\n")
}

func formatCompactNumber(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
