package dialog

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	Medium = 60
	Large  = 88

	inset       = 4
	headerLines = 3
)

type Size struct{ Width, Height int }

type Panel struct {
	Content string
	Area    uv.Rectangle
}

type Result[I any] struct {
	Close  bool
	Chosen bool
	Intent I
}

type Dialog[I any] interface {
	Update(tea.Msg, Size) (Dialog[I], tea.Cmd, Result[I])
	Panel(Size) Panel
	SetPalette(ui.Palette) Dialog[I]
}

func place(screen Size, width, height int) uv.Rectangle {
	w := width
	if screen.Width > 2 {
		w = min(width, screen.Width-2)
	}
	h := min(height, screen.Height)
	return uv.Rect((screen.Width-w)/2, max(min(screen.Height/4, screen.Height-h), 0), w, h)
}

func header(p ui.Palette, title string, width int) []string {
	closeHint := lipgloss.NewStyle().Foreground(p.Muted).Render("esc")
	name := ansi.Truncate(title, max(width-2*inset-lipgloss.Width(closeHint)-1, 0), "…")
	gap := max(width-2*inset-lipgloss.Width(name)-lipgloss.Width(closeHint), 1)
	line := strings.Repeat(" ", inset) + lipgloss.NewStyle().Foreground(p.Text).Bold(true).Render(name) +
		strings.Repeat(" ", gap) + closeHint
	return []string{"", line, ""}
}

func clickedOutsideOrClose(msg tea.MouseClickMsg, area uv.Rectangle) bool {
	if msg.Button != tea.MouseLeft {
		return false
	}
	if !uv.Pos(msg.X, msg.Y).In(area) {
		return true
	}
	return msg.Y == area.Min.Y+1 && msg.X >= area.Max.X-inset-len("esc") && msg.X < area.Max.X-inset
}

func scrollStep(msg tea.MouseWheelMsg) int {
	switch msg.Button {
	case tea.MouseWheelUp:
		return -1
	case tea.MouseWheelDown:
		return 1
	default:
		return 0
	}
}
