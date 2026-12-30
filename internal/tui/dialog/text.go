package dialog

import (
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type textBodyCache struct {
	mu    sync.Mutex
	width int
	lines []string
}

type Text[I any] struct {
	palette   ui.Palette
	title     string
	width     int
	body      func(width int) []string
	bodyCache *textBodyCache
	actions   []Action[I]
	offset    int
}

func NewText[I any](palette ui.Palette, title string, width int, body func(width int) []string, actions ...Action[I]) Text[I] {
	return Text[I]{palette: palette, title: title, width: width, body: body, bodyCache: &textBodyCache{}, actions: actions}
}

func (t Text[I]) WithPalette(palette ui.Palette) Text[I] {
	t.palette = palette
	t.bodyCache = &textBodyCache{}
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
	t.bodyCache = &textBodyCache{}
	return t
}

func (t Text[I]) lines(bodyWidth int) []string {
	if t.bodyCache != nil {
		t.bodyCache.mu.Lock()
		cachedWidth, cachedLines := t.bodyCache.width, t.bodyCache.lines
		t.bodyCache.mu.Unlock()
		if cachedWidth == bodyWidth {
			return cachedLines
		}
	}
	lines := t.body(bodyWidth)
	if t.bodyCache != nil {
		t.bodyCache.mu.Lock()
		t.bodyCache.width, t.bodyCache.lines = bodyWidth, lines
		t.bodyCache.mu.Unlock()
	}
	return lines
}

func (t Text[I]) layout(screen Size) (lines []string, height int, area uv.Rectangle) {
	width := place(screen, t.width, 1).Dx()
	footer := actionFooterHeight(t.actions, width, nil)
	lines = t.lines(max(width-2*inset, 1))
	height = max(min(len(lines), screen.Height-headerLines-footer-3), 1)
	area = place(screen, t.width, headerLines+height+footer+1)
	return lines, height, area
}

func (t Text[I]) scroll(delta, total, height int) Text[I] {
	t.offset = max(min(t.offset+delta, total-height), 0)
	return t
}

func (t Text[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if i := slices.IndexFunc(t.actions, func(a Action[I]) bool { return a.Key == msg.String() }); i >= 0 {
			return t, nil, Result[I]{Chosen: true, Intent: t.actions[i].Intent("")}
		}
		switch msg.String() {
		case "esc", "enter", "q", "?":
			return t, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return t, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
		case "up", "k":
			lines, height, _ := t.layout(screen)
			return t.scroll(-1, len(lines), height), nil, Result[I]{}
		case "down", "j":
			lines, height, _ := t.layout(screen)
			return t.scroll(1, len(lines), height), nil, Result[I]{}
		case "pgup":
			lines, height, _ := t.layout(screen)
			return t.scroll(-height, len(lines), height), nil, Result[I]{}
		case "pgdown", "space":
			lines, height, _ := t.layout(screen)
			return t.scroll(height, len(lines), height), nil, Result[I]{}
		case "g", "home":
			lines, height, _ := t.layout(screen)
			return t.scroll(-len(lines), len(lines), height), nil, Result[I]{}
		case "G", "end":
			lines, height, _ := t.layout(screen)
			return t.scroll(len(lines), len(lines), height), nil, Result[I]{}
		}
	case tea.MouseWheelMsg:
		lines, height, _ := t.layout(screen)
		return t.scroll(scrollStep(msg), len(lines), height), nil, Result[I]{}
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			return t, nil, Result[I]{}
		}
		_, height, area := t.layout(screen)
		if transition, ok := mouseDismiss(msg, area); ok {
			return t, nil, Result[I]{Close: true, Transition: transition}
		}
		if len(t.actions) > 0 {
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
	lines, height, area := t.layout(screen)
	from := max(min(t.offset, len(lines)-height), 0)
	out := header(t.palette, t.title, area.Dx())
	out[headerLines-1] = scrollHint(t.palette, area.Dx(), from, height, len(lines))
	for _, line := range lines[from:min(from+height, len(lines))] {
		out = append(out, strings.Repeat(" ", inset)+line)
	}
	if footer := actionFooterLines(t.palette, t.actions, area.Dx(), nil); len(footer) > 0 {
		out = append(append(out, ""), footer...)
	}
	return Panel{Content: strings.Join(out, "\n"), Area: area}
}
