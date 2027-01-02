package dialog

import (
	"fmt"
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

type Transition uint8

const (
	TransitionKeep Transition = iota
	TransitionPop
	TransitionReplace
	TransitionCloseAll
)

type Result[I any] struct {
	Close      bool
	Transition Transition
	Chosen     bool
	Intent     I
}

func (r Result[I]) Effect() Transition {
	if r.Transition != TransitionKeep {
		return r.Transition
	}
	if r.Close {
		return TransitionPop
	}
	return TransitionKeep
}

type Dialog[I any] interface {
	Update(tea.Msg, Size) (Dialog[I], tea.Cmd, Result[I])
	Panel(Size) Panel
	SetPalette(ui.Palette) Dialog[I]
	Title() string
}

func place(screen Size, width, height int) uv.Rectangle {
	w := width
	if screen.Width > 2 {
		w = min(width, screen.Width-2)
	}
	h := min(height, screen.Height)
	return uv.Rect((screen.Width-w)/2, max(min(screen.Height/4, screen.Height-h), 0), w, h)
}

func headerHint(nested bool) string {
	if nested {
		return "esc back"
	}
	return "esc"
}

func Header(p ui.Palette, trail []string, width int) string {
	nested := len(trail) > 1
	closeHint := lipgloss.NewStyle().Foreground(p.Muted).Render(headerHint(nested))
	avail := max(width-2*inset-lipgloss.Width(closeHint)-1, 0)

	var current string
	if len(trail) > 0 {
		current = trail[len(trail)-1]
	}

	prefix := ""
	if nested {
		parents := trail[:len(trail)-1]
		fullPrefix := strings.Join(parents, " › ") + " › "
		shortPrefix := "… › " + parents[len(parents)-1] + " › "
		currentWidth := lipgloss.Width(current)
		switch {
		case lipgloss.Width(fullPrefix)+currentWidth <= avail:
			prefix = fullPrefix
		case len(parents) > 1 && lipgloss.Width(shortPrefix)+currentWidth <= avail:
			prefix = shortPrefix
		default:
			prefixBudget := avail - currentWidth
			if prefixBudget < 4 {
				minCurrent := min(currentWidth, max(avail-4, avail/2))
				prefixBudget = avail - minCurrent
			}
			switch {
			case prefixBudget < 4:
				prefix = ""
			case len(parents) == 1 && prefixBudget >= 5:
				prefix = ansi.Truncate(parents[0], prefixBudget-3, "…") + " › "
			case len(parents) > 1 && prefixBudget >= 8:
				prefix = "… › " + ansi.Truncate(parents[len(parents)-1], prefixBudget-7, "…") + " › "
			default:
				prefix = "… › "
			}
		}
	}

	nameBudget := max(avail-lipgloss.Width(prefix), 0)
	name := ansi.Truncate(current, nameBudget, "…")
	leftWidth := lipgloss.Width(prefix) + lipgloss.Width(name)
	gap := max(width-2*inset-leftWidth-lipgloss.Width(closeHint), 1)
	return strings.Repeat(" ", inset) +
		lipgloss.NewStyle().Foreground(p.Muted).Render(prefix) +
		lipgloss.NewStyle().Foreground(p.Text).Bold(true).Render(name) +
		strings.Repeat(" ", gap) + closeHint
}

func ApplyBreadcrumbs(panel Panel, p ui.Palette, trail []string) Panel {
	if len(trail) <= 1 {
		return panel
	}
	lines := strings.Split(panel.Content, "\n")
	if len(lines) <= 1 {
		return panel
	}
	lines[1] = Header(p, trail, panel.Area.Dx())
	panel.Content = strings.Join(lines, "\n")
	return panel
}

func header(p ui.Palette, title string, width int) []string {
	return []string{"", Header(p, []string{title}, width), ""}
}

func scrollHint(p ui.Palette, width, from, height, total int) string {
	if height >= total {
		return ""
	}
	label := fmt.Sprintf("pgup/pgdn  %d-%d of %d", from+1, from+height, total)
	return strings.Repeat(" ", inset) + ui.Fg(p.Muted).Render(ui.Truncate(label, width-2*inset))
}

func noteLines(p ui.Palette, note string, screen Size, width int) []string {
	if note == "" {
		return nil
	}
	room := max(place(screen, width, 1).Dx()-2*inset, 1)
	text := ui.Fg(p.Text)
	var lines []string
	for line := range strings.SplitSeq(ansi.Wrap(note, room, ""), "\n") {
		lines = append(lines, strings.Repeat(" ", inset)+text.Render(line))
	}
	limit := max(screen.Height/3, 1)
	return append(lines[max(len(lines)-limit, 0):], "")
}

func ClickedHeaderClose(msg tea.MouseClickMsg, area uv.Rectangle, nested bool) bool {
	if msg.Button != tea.MouseLeft {
		return false
	}
	hintWidth := len(headerHint(nested))
	return msg.Y == area.Min.Y+1 && msg.X >= area.Max.X-inset-hintWidth && msg.X < area.Max.X-inset
}

func mouseDismiss(msg tea.MouseClickMsg, area uv.Rectangle) (Transition, bool) {
	if msg.Button != tea.MouseLeft {
		return TransitionKeep, false
	}
	if !uv.Pos(msg.X, msg.Y).In(area) {
		return TransitionCloseAll, true
	}
	if ClickedHeaderClose(msg, area, false) {
		return TransitionPop, true
	}
	return TransitionKeep, false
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
