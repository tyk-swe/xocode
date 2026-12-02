package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"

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
	muted, bold := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text).Bold(true)
	if m.wordmarkRect.h < len(wordmarkBold) {
		return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, muted.Render("xo")+bold.Render("code"))
	}
	lines := make([]string, len(wordmarkBold))
	for i := range lines {
		lines[i] = shaded(wordmarkMuted[i], muted, m.palette) + " " + shaded(wordmarkBold[i], bold, m.palette)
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
	return lipgloss.PlaceHorizontal(width, lipgloss.Right, ui.Fg(m.palette.Muted).Render(version))
}

func (m Model) draftTitle(width int) string {
	line := ui.Fg(m.palette.Muted).Render("New thread ") + ui.Fg(m.palette.Text).Bold(true).Render(oneLine(m.draft.Title))
	return ui.Truncate(line, width)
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
		return ui.Truncate(truncateStart(location, room)+" · "+worktree, width)
	}
	return ui.Truncate(worktree, width)
}
