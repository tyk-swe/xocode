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

type footerSlot struct{ line, from, to, action int }

func actionFooterSlots[I any](actions []Action[I], width int, available func(Action[I]) bool) []footerSlot {
	room := max(width-2*inset, 1)
	slots := make([]footerSlot, 0, len(actions))
	line, from := 0, 0
	for i, action := range actions {
		if available != nil && !available(action) {
			continue
		}
		size := actionWidth(action)
		if from > 0 && from+size > room {
			line, from = line+1, 0
		}
		slots = append(slots, footerSlot{line: line, from: from, to: from + size, action: i})
		from += size + actionGap
	}
	return slots
}

func actionFooterHeight[I any](actions []Action[I], width int, available func(Action[I]) bool) int {
	slots := actionFooterSlots(actions, width, available)
	if len(slots) == 0 {
		return 0
	}
	return slots[len(slots)-1].line + 2
}

func actionFooterLines[I any](palette ui.Palette, actions []Action[I], width int, available func(Action[I]) bool) []string {
	label, key := ui.Fg(palette.Text).Bold(true), ui.Fg(palette.Muted)
	active := ui.Fg(palette.Build).Bold(true)
	var lines []string
	for _, slot := range actionFooterSlots(actions, width, available) {
		action := actions[slot.action]
		if slot.line == len(lines) {
			lines = append(lines, strings.Repeat(" ", inset))
		} else {
			lines[slot.line] += strings.Repeat(" ", actionGap)
		}
		renderedKey := key.Render(displayActionKey(action.Key))
		switch {
		case action.Toggle && action.Active:
			lines[slot.line] += label.Render(action.Label+":") + active.Render("ON") + " " + renderedKey
		case action.Toggle:
			lines[slot.line] += label.Render(action.Label+":") + key.Render("OFF") + " " + renderedKey
		case action.Label == "":
			lines[slot.line] += renderedKey
		default:
			lines[slot.line] += label.Render(action.Label) + " " + renderedKey
		}
	}
	return lines
}
