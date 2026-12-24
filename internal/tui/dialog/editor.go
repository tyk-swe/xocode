package dialog

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Editor[I any] struct {
	palette       ui.Palette
	title, action string
	allowEmpty    bool
	input         textarea.Model
	submit        func(string) I
}

func NewEditor[I any](p ui.Palette, title, action, value string, submit func(string) I) (Editor[I], tea.Cmd) {
	input := textarea.New()
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.MaxContentHeight = 10000
	input.Prompt = "  "
	input.SetValue(value)
	cmd := input.Focus()
	return Editor[I]{palette: p, title: title, action: action, input: input, submit: submit}, cmd
}

func (e Editor[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "esc", "ctrl+c":
			return e, nil, Result[I]{Close: true}
		case "ctrl+s":
			if value := strings.TrimSpace(e.input.Value()); value != "" || e.allowEmpty {
				return e, nil, Result[I]{Close: true, Chosen: true, Intent: e.submit(value)}
			}
			return e, nil, Result[I]{}
		}
	}
	e = e.size(screen)
	input, cmd := e.input.Update(msg)
	e.input = input
	return e, cmd, Result[I]{}
}

func (e Editor[I]) size(screen Size) Editor[I] {
	area := place(screen, Large, 16)
	e.input.SetWidth(max(area.Dx()-4, 1))
	e.input.SetHeight(max(area.Dy()-headerLines-2, 1))
	return e
}

func (e Editor[I]) Panel(screen Size) Panel {
	area := place(screen, Large, 16)
	lines := append(header(e.palette, e.title, area.Dx()), e.size(screen).input.View(), "  ctrl+s "+e.action+"   esc cancel", "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (e Editor[I]) AllowEmpty() Editor[I] { e.allowEmpty = true; return e }

func (e Editor[I]) SetPalette(palette ui.Palette) Dialog[I] {
	e.palette = palette
	return e
}
