package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func firstLinePreview(s string, maxLen int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return ui.Truncate(line, maxLen)
}

func alignLeftRight(left, right string, width int) string {
	if width <= 0 {
		return ""
	}
	if right == "" {
		return ui.Truncate(left, width)
	}
	if left == "" {
		r := ui.Truncate(right, width)
		return strings.Repeat(" ", max(width-ansi.StringWidth(r), 0)) + r
	}
	lw, rw := ansi.StringWidth(left), ansi.StringWidth(right)
	if lw+1+rw <= width {
		return left + strings.Repeat(" ", width-lw-rw) + right
	}
	if width < 3 {
		return ui.Truncate(left, width)
	}
	if rw > width-2 {
		right = ui.Truncate(right, max(width/2, 1))
		rw = ansi.StringWidth(right)
	}
	leftBudget := width - rw - 1
	if leftBudget <= 0 {
		return ui.Truncate(left, width)
	}
	tLeft := ui.Truncate(left, leftBudget)
	return tLeft + strings.Repeat(" ", max(width-ansi.StringWidth(tLeft)-rw, 1)) + right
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
