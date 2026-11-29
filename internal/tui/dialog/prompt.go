package dialog

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const promptLines = headerLines + 4

type Prompt[I any] struct {
	palette ui.Palette
	title   string
	width   int
	input   textinput.Model
	submit  func(string) I
}

func NewPrompt[I any](palette ui.Palette, title, value string, submit func(string) I) (Prompt[I], tea.Cmd) {
	input := newInput(palette, title)
	input.SetValue(value)
	input.CursorEnd()
	cmd := input.Focus()
	return Prompt[I]{palette: palette, title: title, width: Medium, input: input, submit: submit}, cmd
}

func newInput(palette ui.Palette, placeholder string) textinput.Model {
	input := textinput.New()
	input.Placeholder = placeholder
	input.Prompt = ""
	input.CharLimit = 200
	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	state := textinput.StyleState{Text: text, Placeholder: muted, Prompt: text, Suggestion: muted}
	styles := input.Styles()
	styles.Focused, styles.Blurred = state, state
	styles.Cursor.Color = palette.Text
	input.SetStyles(styles)
	return input
}

func (p Prompt[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return p, nil, Result[I]{Close: true}
		case "enter":
			value := strings.TrimSpace(p.input.Value())
			if value == "" {
				return p, nil, Result[I]{Close: true}
			}
			return p, nil, Result[I]{Close: true, Chosen: true, Intent: p.submit(value)}
		}
	case tea.MouseClickMsg:
		return p, nil, Result[I]{Close: clickedOutsideOrClose(msg, p.Panel(screen).Area)}
	}
	input, cmd := p.input.Update(msg)
	p.input = input
	return p, cmd, Result[I]{}
}

func (p Prompt[I]) Panel(screen Size) Panel {
	area := place(screen, p.width, promptLines)
	input := p.input
	input.SetWidth(max(area.Dx()-2*inset-1, 1))
	hint := lipgloss.NewStyle().Foreground(p.palette.Text).Bold(true).Render("submit") + " " +
		lipgloss.NewStyle().Foreground(p.palette.Muted).Render("enter")
	lines := append(header(p.palette, p.title, area.Dx()),
		strings.Repeat(" ", inset)+input.View(), "", strings.Repeat(" ", inset)+hint, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}
