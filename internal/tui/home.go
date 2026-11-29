package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	wordmarkMinHeight = 12
	footerMinHeight   = 14
	footerMinWidth    = 44
	shadowStrength    = 0.25
	minLocationWidth  = 12
)

var (
	wordmarkMuted = []string{"         ", "▀▄▄▀ █▀▀█", "▄▀▀▄ █__█", "▀  ▀ ▀▀▀▀"}
	wordmarkBold  = []string{"             ▄     ", "█▀▀▀ █▀▀█ █▀▀█ █▀▀█", "█___ █__█ █__█ █^^^", "▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀"}
	wordmarkWidth = lipgloss.Width(wordmarkMuted[1]) + 1 + lipgloss.Width(wordmarkBold[1])
)

func wordmarkRows(width, height int) int {
	switch {
	case height < wordmarkMinHeight:
		return 0
	case width < wordmarkWidth+2:
		return 1
	default:
		return len(wordmarkBold)
	}
}

func (m Model) wordmark() string {
	palette := m.theme.Palette
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	bold := lipgloss.NewStyle().Foreground(palette.Text).Bold(true)
	if m.wordmarkRect.h < len(wordmarkBold) {
		return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, muted.Render("xo")+bold.Render("code"))
	}
	lines := make([]string, len(wordmarkBold))
	for i := range lines {
		lines[i] = shaded(wordmarkMuted[i], muted, palette) + " " + shaded(wordmarkBold[i], bold, palette)
	}
	return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, strings.Join(lines, "\n"))
}

func shaded(art string, letter lipgloss.Style, palette ui.Palette) string {
	var shadow color.Color = ui.Blend(letter.GetForeground(), palette.Screen, shadowStrength)
	var out strings.Builder
	for _, cell := range art {
		switch cell {
		case '_':
			out.WriteString(lipgloss.NewStyle().Background(shadow).Render(" "))
		case '^':
			out.WriteString(letter.Background(shadow).Render("▀"))
		default:
			out.WriteString(letter.Render(string(cell)))
		}
	}
	return out.String()
}

func (m Model) homeFooterVisible() bool {
	return m.activeThreadID == "" && m.height >= footerMinHeight && m.width >= footerMinWidth &&
		m.statusRect.y < m.height-1
}

func (m Model) homeFooter(width int) string {
	version := strings.TrimSpace("xocode " + m.version)
	return lipgloss.PlaceHorizontal(width, lipgloss.Right, lipgloss.NewStyle().Foreground(m.theme.Palette.Muted).Render(version))
}

func (m Model) draftTitle(width int) string {
	palette := m.theme.Palette
	line := lipgloss.NewStyle().Foreground(palette.Muted).Render("New thread ") +
		lipgloss.NewStyle().Foreground(palette.Text).Bold(true).Render(oneLine(m.draft.Title))
	return ansi.Truncate(line, width, "…")
}

func (m Model) draftLocation(width int) string {
	if !m.draft.UseWorktree {
		return truncateStart(m.location(), width)
	}
	worktree := "new worktree"
	if m.draft.Branch != "" {
		worktree += " " + oneLine(m.draft.Branch)
	}
	if m.draft.BaseRef != "" {
		worktree += " from " + oneLine(m.draft.BaseRef)
	}
	if location := m.location(); location != "" {
		room := max(width-lipgloss.Width(worktree)-lipgloss.Width(" · "), minLocationWidth)
		return ansi.Truncate(truncateStart(location, room)+" · "+worktree, width, "…")
	}
	return ansi.Truncate(worktree, width, "…")
}
