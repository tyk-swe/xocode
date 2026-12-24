package dock

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	secretRequested   = "Secret requested"
	secretPlaceholder = "Type or paste the secret, or an op://vault/item/field reference"
	secretCharLimit   = 8192
)

type Secret struct {
	palette ui.Palette
	request domain.RuntimeRequest
	fields  []domain.SecretRequestField
	inputs  []textinput.Model
	focus   int
	warning string
}

func NewSecret(palette ui.Palette, request domain.RuntimeRequest) (Secret, tea.Cmd) {
	fields := secretFields(request.SecretRequest)
	inputs := make([]textinput.Model, len(fields))
	for i, field := range fields {
		inputs[i] = ui.NewInput(palette, field.Placeholder)
		inputs[i].CharLimit = secretCharLimit
		if field.IsSecret() {
			inputs[i].EchoMode = textinput.EchoPassword
		}
	}
	return Secret{palette: palette, request: request, fields: fields, inputs: inputs}.focusOn(0)
}

func secretFields(spec *domain.SecretRequestSpec) []domain.SecretRequestField {
	if spec != nil && len(spec.Fields) > 0 {
		return spec.Fields
	}
	placeholder := secretPlaceholder
	if spec != nil && spec.Placeholder != "" {
		placeholder = spec.Placeholder
	}
	return []domain.SecretRequestField{{Name: "value", Placeholder: placeholder}}
}

func (s Secret) Key() string      { return string(s.request.ID) }
func (s Secret) Editing() bool    { return true }
func (s Secret) Fullscreen() bool { return false }

func (s Secret) SetPalette(palette ui.Palette) Prompt {
	s.palette = palette
	inputs := slices.Clone(s.inputs)
	for i := range inputs {
		inputs[i] = ui.StyleInput(inputs[i], palette)
	}
	s.inputs = inputs
	return s
}

func (s Secret) focusOn(index int) (Secret, tea.Cmd) {
	inputs := slices.Clone(s.inputs)
	for i := range inputs {
		inputs[i].Blur()
	}
	s.inputs, s.focus = inputs, index
	return s, inputs[index].Focus()
}

func (s Secret) Update(msg tea.Msg, _ Size, armed bool) (Prompt, Result) {
	key, _ := msg.(tea.KeyPressMsg)
	switch key.String() {
	case "esc":
		if !armed {
			return s, Result{Handled: true}
		}
		return s, Result{Handled: true, Outcome: Dismissed{ThreadID: s.request.ThreadID, RequestID: s.request.ID}}
	case "enter":
		if !armed {
			return s, Result{Handled: true}
		}
		if s.focus+1 < len(s.inputs) {
			return handled(s.focusOn(s.focus + 1))
		}
		return s.submit()
	case "tab", "down":
		return handled(s.focusOn(cycle(s.focus, 1, len(s.inputs))))
	case "shift+tab", "up":
		return handled(s.focusOn(cycle(s.focus, -1, len(s.inputs))))
	}
	inputs := slices.Clone(s.inputs)
	var cmd tea.Cmd
	inputs[s.focus], cmd = inputs[s.focus].Update(msg)
	s.inputs, s.warning = inputs, ""
	return handled(s, cmd)
}

func (s Secret) submit() (Prompt, Result) {
	if empty := slices.IndexFunc(s.inputs, func(input textinput.Model) bool {
		return strings.TrimSpace(input.Value()) == ""
	}); empty >= 0 {
		next, cmd := s.focusOn(empty)
		next.warning = "A value is required"
		return handled(next, cmd)
	}
	answers := make(domain.UserInputAnswers, len(s.fields))
	for i, field := range s.fields {
		answers[field.Name] = s.inputs[i].Value()
	}
	return s, Result{Handled: true, Outcome: Answered{ThreadID: s.request.ThreadID, RequestID: s.request.ID, Answers: answers}}
}

func (s Secret) Click(x, y int, size Size, _ bool) (Prompt, Result) {
	if id, ok := s.layout(size).targetAt(x, y); ok {
		return handled(s.focusOn(id))
	}
	return s, Result{Handled: true}
}

func (s Secret) Scroll(int, Size) Prompt { return s }

func (s Secret) View(size Size) []string { return s.layout(size).rows }

func (s Secret) layout(size Size) sheet {
	sh := newSheet(s.palette, s.palette.Warning, size.Width).add("").
		add(ui.Fg(s.palette.Text).Bold(true).Render(secretRequested)).
		text(s.request.Prompt, s.palette.Text).
		text(s.request.Reason, s.palette.Muted)
	if s.request.SecretRequest != nil {
		sh = sh.text(s.request.SecretRequest.URL, s.palette.Secondary)
	}
	sh = sh.add("")
	for i, field := range s.fields {
		input := s.inputs[i]
		input.SetWidth(max(sh.inner()-2, 1))
		rows := []string{input.View()}
		if field.Label != "" {
			rows = append([]string{ui.Fg(s.palette.Muted).Render(ui.Sanitize(field.Label))}, rows...)
		}
		sh = sh.clickable(i, rows...)
	}
	keys := []string{"enter", "submit"}
	if s.focus+1 < len(s.inputs) {
		keys = []string{"enter", "next"}
	}
	if len(s.inputs) > 1 {
		keys = append(keys, "⇆", "field")
	}
	return sh.text(s.warning, s.palette.Error).add("").footer(hint(s.palette, append(keys, "esc", "cancel")...))
}
