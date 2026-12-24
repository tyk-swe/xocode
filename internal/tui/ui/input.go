package ui

import (
	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
)

const inputCharLimit = 200

func NewInput(palette Palette, placeholder string) textinput.Model {
	input := textinput.New()
	input.Placeholder = placeholder
	input.Prompt = ""
	input.CharLimit = inputCharLimit
	return StyleInput(input, palette)
}

func StyleInput(input textinput.Model, palette Palette) textinput.Model {
	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	state := textinput.StyleState{Text: text, Placeholder: muted, Prompt: text, Suggestion: muted}
	styles := input.Styles()
	styles.Focused, styles.Blurred = state, state
	styles.Cursor.Color = palette.Text
	input.SetStyles(styles)
	return input
}
