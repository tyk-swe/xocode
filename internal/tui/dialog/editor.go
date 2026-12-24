package dialog

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Editor[I any] struct {
	palette         ui.Palette
	title, action   string
	allowEmpty      bool
	validate        func(string) string
	validationError string
	input           textarea.Model
	submit          func(string) I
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
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return e, nil, Result[I]{Close: true}
		case "ctrl+s":
			value := strings.TrimSpace(e.input.Value())
			if value == "" && !e.allowEmpty {
				e.validationError = "Value is required"
				return e, nil, Result[I]{}
			}
			if e.validate != nil {
				if errMsg := e.validate(value); errMsg != "" {
					e.validationError = errMsg
					return e, nil, Result[I]{}
				}
			}
			e.validationError = ""
			return e, nil, Result[I]{Close: true, Chosen: true, Intent: e.submit(value)}
		}
	case tea.MouseClickMsg:
		if clickedOutsideOrClose(msg, e.Panel(screen).Area) {
			return e, nil, Result[I]{Close: true}
		}
		return e, nil, Result[I]{}
	}
	before := e.input.Value()
	e = e.size(screen)
	input, cmd := e.input.Update(msg)
	if input.Value() != before {
		e.validationError = ""
	}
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
	footer := "  ctrl+s " + e.action + "   esc cancel"
	if e.validationError != "" {
		footer = "  " + ui.Fg(e.palette.Error).Render(ui.Truncate(e.validationError, max(area.Dx()-4, 1)))
	}
	lines := append(header(e.palette, e.title, area.Dx()), e.size(screen).input.View(), footer, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (e Editor[I]) AllowEmpty() Editor[I] { e.allowEmpty = true; return e }

func (e Editor[I]) SetPalette(palette ui.Palette) Dialog[I] {
	e.palette = palette
	return e
}

func (e Editor[I]) WithValidator(fn func(string) string) Editor[I] { e.validate = fn; return e }
