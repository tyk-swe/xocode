package tui

import (
	"bytes"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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

type oneFrameModel struct{}

func (oneFrameModel) Init() tea.Cmd { return tea.Quit }

func (m oneFrameModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return m, nil }

func (oneFrameModel) View() tea.View {
	return tea.NewView(lipgloss.NewStyle().Foreground(lipgloss.Color("#123456")).Render("frame"))
}

func TestProgramHonorsAdvertisedTrueColor(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want bool
	}{
		{name: "tmux", env: []string{"TERM=tmux-256color", "TERM_PROGRAM=tmux", "COLORTERM=truecolor"}, want: true},
		{name: "no COLORTERM", env: []string{"TERM=tmux-256color", "TERM_PROGRAM=tmux"}},
		{name: "GNU screen", env: []string{"TERM=screen-256color", "COLORTERM=truecolor"}},
		{name: "NO_COLOR", env: []string{"TERM=tmux-256color", "COLORTERM=truecolor", "NO_COLOR=1"}},
	} {
		var out bytes.Buffer
		opts := append(programOptions(t.Context(), append(tc.env, "TTY_FORCE=1")),
			tea.WithInput(nil), tea.WithOutput(&out), tea.WithWindowSize(20, 3), tea.WithoutSignals())
		if _, err := tea.NewProgram(oneFrameModel{}, opts...).Run(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := strings.Contains(out.String(), "38;2;18;52;86"); got != tc.want {
			t.Errorf("%s: true color output = %v, want %v: %q", tc.name, got, tc.want, out.String())
		}
	}
}
