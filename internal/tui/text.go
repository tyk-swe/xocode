package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

func firstLinePreview(s string, maxLen int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return truncateString(line, maxLen)
}

func clampInt(value, low, high int) int {
	return max(low, min(value, high))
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
		pad := width - ansi.StringWidth(r)
		if pad <= 0 {
			return r
		}
		return strings.Repeat(" ", pad) + r
	}
	lw := ansi.StringWidth(left)
	rw := ansi.StringWidth(right)
	if lw+1+rw <= width {
		return left + strings.Repeat(" ", width-lw-rw) + right
	}
	if width < 3 {
		return truncateString(left, width)
	}
	if rw <= width-2 {
		tLeft := truncateString(left, width-rw-1)
		gap := max(width-ansi.StringWidth(tLeft)-rw, 1)
		return tLeft + strings.Repeat(" ", gap) + right
	}
	rightBudget := max(width/2, 1)
	tRight := truncateString(right, rightBudget)
	trw := ansi.StringWidth(tRight)
	leftBudget := width - trw - 1
	if leftBudget <= 0 {
		return truncateString(left, width)
	}
	tLeft := truncateString(left, leftBudget)
	gap := max(width-ansi.StringWidth(tLeft)-trw, 1)
	return tLeft + strings.Repeat(" ", gap) + tRight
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
