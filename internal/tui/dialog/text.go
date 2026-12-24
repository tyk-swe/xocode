package dialog

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Text[I any] struct {
	palette ui.Palette
	title   string
	width   int
	body    func(width int) []string
	offset  int
}

func NewText[I any](palette ui.Palette, title string, width int, body func(width int) []string) Text[I] {
	return Text[I]{palette: palette, title: title, width: width, body: body}
}

func (t Text[I]) WithPalette(palette ui.Palette) Text[I] {
	t.palette = palette
	return t
}

func (t Text[I]) SetPalette(palette ui.Palette) Dialog[I] {
	return t.WithPalette(palette)
}

func (t Text[I]) WithBody(body func(width int) []string) Text[I] {
	t.body = body
	return t
}

func (t Text[I]) layout(screen Size) (lines []string, height int) {
	width := place(screen, t.width, 1).Dx()
	lines = t.body(max(width-2*inset, 1))
	return lines, max(min(len(lines), screen.Height-headerLines-3), 1)
}

func (t Text[I]) scrolledBy(delta int, screen Size) Text[I] {
	lines, height := t.layout(screen)
	t.offset = max(min(t.offset+delta, len(lines)-height), 0)
	return t
}

func (t Text[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		lines, height := t.layout(screen)
		switch msg.String() {
		case "esc", "ctrl+c", "enter", "q", "?":
			return t, nil, Result[I]{Close: true}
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
		return t, nil, Result[I]{Close: clickedOutsideOrClose(msg, t.Panel(screen).Area)}
	}
	return t, nil, Result[I]{}
}

func (t Text[I]) Panel(screen Size) Panel {
	lines, height := t.layout(screen)
	area := place(screen, t.width, headerLines+height+1)
	from := max(min(t.offset, len(lines)-height), 0)
	out := header(t.palette, t.title, area.Dx())
	for _, line := range lines[from:min(from+height, len(lines))] {
		out = append(out, strings.Repeat(" ", inset)+line)
	}
	return Panel{Content: strings.Join(out, "\n"), Area: area}
}
