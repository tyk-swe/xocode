package dialog

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Text[I any] struct {
	palette ui.Palette
	title   string
	width   int
	body    func(width int) []string
	actions []Action[I]
	offset  int
}

func NewText[I any](palette ui.Palette, title string, width int, body func(width int) []string, actions ...Action[I]) Text[I] {
	return Text[I]{palette: palette, title: title, width: width, body: body, actions: actions}
}

func (t Text[I]) WithPalette(palette ui.Palette) Text[I] {
	t.palette = palette
	return t
}

func (t Text[I]) SetPalette(palette ui.Palette) Dialog[I] {
	return t.WithPalette(palette)
}

func (t Text[I]) Title() string {
	return t.title
}

func (t Text[I]) WithBody(body func(width int) []string) Text[I] {
	t.body = body
	return t
}

func (t Text[I]) footerHeight(screen Size) int {
	return actionFooterHeight(t.actions, place(screen, t.width, 1).Dx(), nil)
}

func (t Text[I]) layout(screen Size) (lines []string, height int) {
	width := place(screen, t.width, 1).Dx()
	lines = t.body(max(width-2*inset, 1))
	return lines, max(min(len(lines), screen.Height-headerLines-t.footerHeight(screen)-3), 1)
}

func (t Text[I]) scrolledBy(delta int, screen Size) Text[I] {
	lines, height := t.layout(screen)
	t.offset = max(min(t.offset+delta, len(lines)-height), 0)
	return t
}

func (t Text[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if i := slices.IndexFunc(t.actions, func(a Action[I]) bool { return a.Key == msg.String() }); i >= 0 {
			return t, nil, Result[I]{Chosen: true, Intent: t.actions[i].Intent("")}
		}
		lines, height := t.layout(screen)
		switch msg.String() {
		case "esc", "enter", "q", "?":
			return t, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return t, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
		case "up", "k":
			return t.scrolledBy(-1, screen), nil, Result[I]{}
		case "down", "j":
			return t.scrolledBy(1, screen), nil, Result[I]{}
		case "pgup":
			return t.scrolledBy(-height, screen), nil, Result[I]{}
		case "pgdown", "space":
			return t.scrolledBy(height, screen), nil, Result[I]{}
		case "g", "home":
			return t.scrolledBy(-len(lines), screen), nil, Result[I]{}
		case "G", "end":
			return t.scrolledBy(len(lines), screen), nil, Result[I]{}
		}
	case tea.MouseWheelMsg:
		return t.scrolledBy(scrollStep(msg), screen), nil, Result[I]{}
	case tea.MouseClickMsg:
		area := t.Panel(screen).Area
		if transition, ok := mouseDismiss(msg, area); ok {
			return t, nil, Result[I]{Close: true, Transition: transition}
		}
		if msg.Button == tea.MouseLeft && len(t.actions) > 0 {
			_, height := t.layout(screen)
			line := msg.Y - area.Min.Y - headerLines - height - 1
			column := msg.X - area.Min.X - inset
			for _, slot := range actionFooterSlots(t.actions, area.Dx(), nil) {
				if slot.line == line && column >= slot.from && column < slot.to {
					return t, nil, Result[I]{Chosen: true, Intent: t.actions[slot.action].Intent("")}
				}
			}
		}
	}
	return t, nil, Result[I]{}
}

func (t Text[I]) Panel(screen Size) Panel {
	lines, height := t.layout(screen)
	area := place(screen, t.width, headerLines+height+t.footerHeight(screen)+1)
	from := max(min(t.offset, len(lines)-height), 0)
	out := header(t.palette, t.title, area.Dx())
	for _, line := range lines[from:min(from+height, len(lines))] {
		out = append(out, strings.Repeat(" ", inset)+line)
	}
	if footer := actionFooterLines(t.palette, t.actions, area.Dx(), nil); len(footer) > 0 {
		out = append(append(out, ""), footer...)
	}
	return Panel{Content: strings.Join(out, "\n"), Area: area}
}
