package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestAlignLeftRightKeepsBothSidesWithinTheWidth(t *testing.T) {
	t.Parallel()
	style := lipgloss.NewStyle().Foreground(lipgloss.Color("#fab283")).Bold(true)
	left := style.Render("XOCODE · xocode · Implement T3 UX")
	right := style.Render("⎇ feat/tui ⚡ Fast")

	wide := alignLeftRight(left, right, 80)
	plain := ansi.Strip(wide)
	if ansi.StringWidth(wide) != 80 || !strings.HasPrefix(plain, "XOCODE") || !strings.HasSuffix(plain, "⚡ Fast") {
		t.Fatalf("expected both sides across 80 cells, got %q", plain)
	}
	for _, width := range []int{0, 1, 2, 3, 4, 8, 12, 20, 32, 48} {
		if got := ansi.StringWidth(alignLeftRight(left, right, width)); got > width {
			t.Fatalf("width=%d: overflowed to %d", width, got)
		}
	}
	if only := alignLeftRight("", "◈ 24m", 12); ansi.StringWidth(only) != 12 || !strings.HasSuffix(only, "◈ 24m") {
		t.Fatalf("expected a right aligned suffix, got %q", only)
	}
}
