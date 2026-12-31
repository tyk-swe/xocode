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
	Choices     []string
	Label       string
	Value       string
	Placeholder string
	Required    bool
	Secret      bool
}

type Form[I any] struct {
	palette         ui.Palette
	title           string
	action          string
	note            string
	width           int
	fields          []Field
	validationError string
	inputs          []textinput.Model
	focus           int
	submit          func([]string) I
}

func NewForm[I any](palette ui.Palette, title, action string, fields []Field, submit func([]string) I) (Form[I], tea.Cmd) {
	inputs := make([]textinput.Model, len(fields))
	for i, field := range fields {
		inputs[i] = ui.NewInput(palette, field.Placeholder)
		if field.Secret {
			inputs[i].EchoMode = textinput.EchoPassword
		}
		value := field.Value
		if len(field.Choices) > 0 && field.Required && !slices.Contains(field.Choices, value) {
			value = field.Choices[0]
		}
		inputs[i].SetValue(value)
		inputs[i].CursorEnd()
	}
	form := Form[I]{palette: palette, title: title, action: action, width: Medium, fields: fields, inputs: inputs, submit: submit}
	return form.focused(0)
}

func (f Form[I]) WithNote(note string) Form[I] {
	f.note = note
	return f
}

func (f Form[I]) SetPalette(palette ui.Palette) Dialog[I] {
	f.palette = palette
	inputs := slices.Clone(f.inputs)
	for i := range inputs {
		inputs[i] = ui.StyleInput(inputs[i], palette)
	}
	f.inputs = inputs
	return f
}

func (f Form[I]) Title() string {
	return f.title
}

func (f Form[I]) WithWidth(width int) Form[I] {
	if width > 0 {
		f.width = width
	}
	return f
}

func (f Form[I]) isChoiceField(index int) bool {
	return index >= 0 && index < len(f.fields) && len(f.fields[index].Choices) > 0
}

func (f Form[I]) choiceOptions(index int) []string {
	field := f.fields[index]
	if field.Required {
		return field.Choices
	}
	return append([]string{""}, field.Choices...)
}

func (f Form[I]) cycleChoice(index, step int) Form[I] {
	if !f.isChoiceField(index) {
		return f
	}
	options := f.choiceOptions(index)
	current := strings.TrimSpace(f.inputs[index].Value())
	at := slices.Index(options, current)
	if at < 0 {
		at = 0
	} else {
		at = (at + step + len(options)) % len(options)
	}
	f.inputs = slices.Clone(f.inputs)
	f.inputs[index].SetValue(options[at])
	f.inputs[index].CursorEnd()
	f.validationError = ""
	return f
}

func (f Form[I]) pickChoiceByPrefix(index int, typed string) (Form[I], bool) {
	if !f.isChoiceField(index) || len(typed) != 1 {
		return f, false
	}
	prefix := strings.ToLower(typed)
	options := f.choiceOptions(index)
	current := strings.TrimSpace(f.inputs[index].Value())
	start := slices.Index(options, current)
	for offset := 1; offset <= len(options); offset++ {
		candidate := options[(start+offset+len(options))%len(options)]
		if candidate != "" && strings.HasPrefix(strings.ToLower(candidate), prefix) {
			f.inputs = slices.Clone(f.inputs)
			f.inputs[index].SetValue(candidate)
			f.inputs[index].CursorEnd()
			f.validationError = ""
			return f, true
		}
	}
	return f, false
}

func (f Form[I]) focused(index int) (Form[I], tea.Cmd) {
	f.inputs = slices.Clone(f.inputs)
	f.focus = (index + len(f.inputs)) % len(f.inputs)
	for i := range f.inputs {
		f.inputs[i].Blur()
	}
	if f.isChoiceField(f.focus) {
		return f, nil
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
		case "esc":
			return f, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return f, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
		case "enter":
			values := f.values()
			for i, field := range f.fields {
				if len(field.Choices) > 0 && values[i] != "" && !slices.Contains(field.Choices, values[i]) {
					next, cmd := f.focused(i)
					next.validationError = field.Label + " must be " + strings.Join(field.Choices, " or ")
					return next, cmd, Result[I]{}
				}
				if field.Required && values[i] == "" {
					next, cmd := f.focused(i)
					next.validationError = field.Label + " is required"
					return next, cmd, Result[I]{}
				}
			}
			return f, nil, Result[I]{Close: true, Transition: TransitionReplace, Chosen: true, Intent: f.submit(values)}
		case "tab", "down":
			next, cmd := f.focused(f.focus + 1)
			return next, cmd, Result[I]{}
		case "shift+tab", "up":
			next, cmd := f.focused(f.focus - 1)
			return next, cmd, Result[I]{}
		}
		if f.isChoiceField(f.focus) {
			switch msg.String() {
			case "left", "h":
				return f.cycleChoice(f.focus, -1), nil, Result[I]{}
			case "right", "l", "space", " ":
				return f.cycleChoice(f.focus, 1), nil, Result[I]{}
			case "backspace", "delete":
				if !f.fields[f.focus].Required {
					f.inputs = slices.Clone(f.inputs)
					f.inputs[f.focus].SetValue("")
					f.validationError = ""
				}
				return f, nil, Result[I]{}
			default:
				if next, ok := f.pickChoiceByPrefix(f.focus, msg.String()); ok {
					return next, nil, Result[I]{}
				}
				return f, nil, Result[I]{}
			}
		}
	case tea.MouseClickMsg:
		area := f.Panel(screen).Area
		if transition, ok := mouseDismiss(msg, area); ok {
			return f, nil, Result[I]{Close: true, Transition: transition}
		}
		first, rows := f.inputRows(screen, len(f.noteLines(screen)))
		if index := slices.Index(rows, msg.Y-area.Min.Y); msg.Button == tea.MouseLeft && index >= 0 {
			target := first + index
			next, cmd := f.focused(target)
			if next.isChoiceField(target) {
				next = next.cycleChoice(target, 1)
			}
			return next, cmd, Result[I]{}
		}
		return f, nil, Result[I]{}
	}
	if f.isChoiceField(f.focus) {
		return f, nil, Result[I]{}
	}
	f.inputs = slices.Clone(f.inputs)
	input, cmd := f.inputs[f.focus].Update(msg)
	if input.Value() != f.inputs[f.focus].Value() {
		f.validationError = ""
	}
	f.inputs[f.focus] = input
	return f, cmd, Result[I]{}
}

func (f Form[I]) inputRows(screen Size, noteCount int) (int, []int) {
	const fieldHeight, footerHeight = 3, 2
	row := headerLines + noteCount
	count := min(len(f.fields), max(1, (screen.Height-row-footerHeight)/fieldHeight))
	first := max(0, min(f.focus-count/2, len(f.fields)-count))
	rows := make([]int, count)
	for i, field := range f.fields[first : first+count] {
		if field.Label != "" {
			row++
		}
		rows[i] = row
		row += 2
	}
	return first, rows
}

func (f Form[I]) Panel(screen Size) Panel {
	note := f.noteLines(screen)
	first, rows := f.inputRows(screen, len(note))
	area := place(screen, f.width, rows[len(rows)-1]+4)
	indent := strings.Repeat(" ", inset)
	muted := lipgloss.NewStyle().Foreground(f.palette.Muted)
	lines := append(header(f.palette, f.title, area.Dx()), note...)
	for offset, input := range f.inputs[first : first+len(rows)] {
		i := first + offset
		field := f.fields[i]
		if label := field.Label; label != "" {
			if field.Required {
				label += " *"
			}
			style := muted
			if i == f.focus {
				style = lipgloss.NewStyle().Foreground(f.palette.Build).Bold(true)
			}
			lines = append(lines, indent+style.Render(ui.Truncate(label, area.Dx()-2*inset)))
		}
		if f.isChoiceField(i) {
			lines = append(lines, indent+f.renderChoiceRow(i, i == f.focus, max(area.Dx()-2*inset, 1)), "")
			continue
		}
		input.SetWidth(max(area.Dx()-2*inset-1, 1))
		lines = append(lines, indent+input.View(), "")
	}
	hint := lipgloss.NewStyle().Foreground(f.palette.Text).Bold(true).Render(f.action) + " " + muted.Render("enter")
	if f.isChoiceField(f.focus) {
		hint = muted.Render("←/→ or space select   ") + hint
	}
	if f.validationError != "" {
		hint = ui.Fg(f.palette.Error).Render(ui.Truncate(f.validationError, area.Dx()-2*inset))
	}
	lines = append(lines, indent+hint, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (f Form[I]) renderChoiceRow(index int, focused bool, width int) string {
	options := f.choiceOptions(index)
	current := strings.TrimSpace(f.inputs[index].Value())
	parts := make([]string, 0, len(options))
	for _, opt := range options {
		label := opt
		if label == "" {
			label = "unchanged"
		}
		if opt == current {
			style := ui.Fg(f.palette.Text).Bold(true)
			if focused {
				style = lipgloss.NewStyle().Foreground(f.palette.Build).Background(f.palette.Selected).Bold(true).Padding(0, 1)
			} else {
				style = style.Padding(0, 1)
			}
			parts = append(parts, style.Render(label))
			continue
		}
		parts = append(parts, ui.Fg(f.palette.Muted).Padding(0, 1).Render(label))
	}
	row := strings.Join(parts, " ")
	if lipgloss.Width(row) <= width {
		return row
	}
	display := current
	if display == "" {
		display = "unchanged"
	}
	style := ui.Fg(f.palette.Text).Bold(true)
	if focused {
		style = lipgloss.NewStyle().Foreground(f.palette.Build).Background(f.palette.Selected).Bold(true)
	}
	return ui.Truncate(ui.Fg(f.palette.Muted).Render("◂ ")+style.Render(" "+display+" ")+ui.Fg(f.palette.Muted).Render(" ▸"), width)
}
