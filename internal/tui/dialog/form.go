package dialog

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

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
	note    string
	width   int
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
		inputs[i] = ui.NewInput(palette, field.Placeholder)
		inputs[i].SetValue(field.Value)
		inputs[i].CursorEnd()
	}
	form := Form[I]{palette: palette, title: title, action: action, width: Medium, labels: labels, inputs: inputs, submit: submit}
	return form.focused(0)
}

func (f Form[I]) WithNote(note string) Form[I] {
	f.note = note
	return f
}

func (f Form[I]) WithWidth(width int) Form[I] {
	if width > 0 {
		f.width = width
	}
	return f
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

func (f Form[I]) noteLines(screen Size) []string {
	if f.note == "" {
		return nil
	}
	width := max(place(screen, f.width, 1).Dx()-2*inset, 1)
	text := ui.Fg(f.palette.Text)
	var lines []string
	for line := range strings.SplitSeq(ansi.Wrap(f.note, width, ""), "\n") {
		lines = append(lines, strings.Repeat(" ", inset)+text.Render(line))
	}
	limit := max(screen.Height/3, 1)
	return append(lines[max(len(lines)-limit, 0):], "")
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
		if index := slices.Index(f.inputRows(len(f.noteLines(screen))), msg.Y-area.Min.Y); msg.Button == tea.MouseLeft && index >= 0 {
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

func (f Form[I]) inputRows(noteCount int) []int {
	rows := make([]int, len(f.inputs))
	row := headerLines + noteCount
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
	note := f.noteLines(screen)
	rows := f.inputRows(len(note))
	area := place(screen, f.width, rows[len(rows)-1]+4)
	indent := strings.Repeat(" ", inset)
	muted := lipgloss.NewStyle().Foreground(f.palette.Muted)
	lines := append(header(f.palette, f.title, area.Dx()), note...)
	for i, input := range f.inputs {
		if label := f.labels[i]; label != "" {
			style := muted
			if i == f.focus {
				style = lipgloss.NewStyle().Foreground(f.palette.Build).Bold(true)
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
