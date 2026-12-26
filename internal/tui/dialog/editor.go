package dialog

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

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

func styleTextarea(input textarea.Model, palette ui.Palette) textarea.Model {
	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	styles := input.Styles()
	for _, state := range []*textarea.StyleState{&styles.Focused, &styles.Blurred} {
		*state = textarea.StyleState{Text: text, Placeholder: muted, Prompt: text, EndOfBuffer: text}
	}
	styles.Cursor.Color = palette.Text
	input.SetStyles(styles)
	return input
}

func NewEditor[I any](p ui.Palette, title, action, value string, submit func(string) I) (Editor[I], tea.Cmd) {
	input := textarea.New()
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.MaxContentHeight = 10000
	input.Prompt = "  "
	input = styleTextarea(input, p)
	input.SetValue(value)
	cmd := input.Focus()
	return Editor[I]{palette: p, title: title, action: action, input: input, submit: submit}, cmd
}

func (e Editor[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			return e, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return e, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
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
			return e, nil, Result[I]{Close: true, Transition: TransitionReplace, Chosen: true, Intent: e.submit(value)}
		}
	case tea.MouseClickMsg:
		if transition, ok := mouseDismiss(msg, e.Panel(screen).Area); ok {
			return e, nil, Result[I]{Close: true, Transition: transition}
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
	indent := strings.Repeat(" ", inset)
	label := lipgloss.NewStyle().Foreground(e.palette.Text).Bold(true)
	muted := lipgloss.NewStyle().Foreground(e.palette.Muted)
	footer := label.Render(e.action) + " " + muted.Render("ctrl+s") + "   " + label.Render("cancel") + " " + muted.Render("esc")
	if e.validationError != "" {
		footer = ui.Fg(e.palette.Error).Render(ui.Truncate(e.validationError, max(area.Dx()-2*inset, 1)))
	}
	lines := append(header(e.palette, e.title, area.Dx()), e.size(screen).input.View(), indent+footer, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (e Editor[I]) AllowEmpty() Editor[I] { e.allowEmpty = true; return e }

func (e Editor[I]) SetPalette(palette ui.Palette) Dialog[I] {
	e.palette = palette
	e.input = styleTextarea(e.input, palette)
	return e
}

func (e Editor[I]) Title() string { return e.title }

func (e Editor[I]) WithValidator(fn func(string) string) Editor[I] { e.validate = fn; return e }
