package dialog

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Field struct {
	Label       string
	Value       string
	Placeholder string
}

type Form[I any] struct {
	palette ui.Palette
	title   string
	action  string
	labels  []string
	inputs  []textinput.Model
	focus   int
	submit  func([]string) I
}

func NewForm[I any](palette ui.Palette, title, action string, fields []Field, submit func([]string) I) (Form[I], tea.Cmd) {
	labels := make([]string, len(fields))
	inputs := make([]textinput.Model, len(fields))
	for i, field := range fields {
		labels[i] = field.Label
		inputs[i] = newInput(palette, field.Placeholder)
		inputs[i].SetValue(field.Value)
		inputs[i].CursorEnd()
	}
	form := Form[I]{palette: palette, title: title, action: action, labels: labels, inputs: inputs, submit: submit}
	return form.focused(0)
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

func (f Form[I]) focused(index int) (Form[I], tea.Cmd) {
	f.inputs = slices.Clone(f.inputs)
	f.focus = (index + len(f.inputs)) % len(f.inputs)
	for i := range f.inputs {
		f.inputs[i].Blur()
	}
	cmd := f.inputs[f.focus].Focus()
	return f, cmd
}

func (f Form[I]) values() []string {
	values := make([]string, len(f.inputs))
	for i, input := range f.inputs {
		values[i] = strings.TrimSpace(input.Value())
	}
	return values
}

func (f Form[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return f, nil, Result[I]{Close: true}
		case "enter":
			return f, nil, Result[I]{Close: true, Chosen: true, Intent: f.submit(f.values())}
		case "tab", "down":
			next, cmd := f.focused(f.focus + 1)
			return next, cmd, Result[I]{}
		case "shift+tab", "up":
			next, cmd := f.focused(f.focus - 1)
			return next, cmd, Result[I]{}
		}
	case tea.MouseClickMsg:
		area := f.Panel(screen).Area
		if clickedOutsideOrClose(msg, area) {
			return f, nil, Result[I]{Close: true}
		}
		if index := slices.Index(f.inputRows(), msg.Y-area.Min.Y); msg.Button == tea.MouseLeft && index >= 0 {
			next, cmd := f.focused(index)
			return next, cmd, Result[I]{}
		}
		return f, nil, Result[I]{}
	}
	f.inputs = slices.Clone(f.inputs)
	input, cmd := f.inputs[f.focus].Update(msg)
	f.inputs[f.focus] = input
	return f, cmd, Result[I]{}
}

func (f Form[I]) inputRows() []int {
	rows := make([]int, len(f.inputs))
	row := headerLines
	for i, label := range f.labels {
		if label != "" {
			row++
		}
		rows[i] = row
		row += 2
	}
	return rows
}

func (f Form[I]) Panel(screen Size) Panel {
	rows := f.inputRows()
	area := place(screen, Medium, rows[len(rows)-1]+4)
	indent := strings.Repeat(" ", inset)
	muted := lipgloss.NewStyle().Foreground(f.palette.Muted)
	lines := header(f.palette, f.title, area.Dx())
	for i, input := range f.inputs {
		if label := f.labels[i]; label != "" {
			style := muted
			if i == f.focus {
				style = lipgloss.NewStyle().Foreground(f.palette.Selected)
			}
			lines = append(lines, indent+style.Render(label))
		}
		input.SetWidth(max(area.Dx()-2*inset-1, 1))
		lines = append(lines, indent+input.View(), "")
	}
	hint := lipgloss.NewStyle().Foreground(f.palette.Text).Bold(true).Render(f.action) + " " + muted.Render("enter")
	lines = append(lines, indent+hint, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}
