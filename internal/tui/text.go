package tui

import "strings"

func firstLinePreview(s string, maxLen int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return truncateString(line, maxLen)
}

func clampInt(value, low, high int) int {
	return max(low, min(value, high))
}
