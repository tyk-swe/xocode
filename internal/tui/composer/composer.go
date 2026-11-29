package composer

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	historyLimit = 100
	stashLimit   = 50
	contentRows  = 10_000
)

type Model struct {
	palette   ui.Palette
	input     textarea.Model
	root      string
	files     []string
	popup     popup
	dismissed string
	history   []string
	recall    int
	stashes   []string
}

func New(palette ui.Palette) Model {
	input := textarea.New()
	input.ShowLineNumbers = false
	input.Prompt = ""
	input.CharLimit = 0
	input.DynamicHeight = true
	input.MinHeight = 1
	input.MaxHeight = 1
	input.MaxContentHeight = contentRows

	input.KeyMap.LinePrevious = key.NewBinding(key.WithKeys("up"))
	input.KeyMap.LineNext = key.NewBinding(key.WithKeys("down"))
	input.KeyMap.TransposeCharacterBackward = key.NewBinding()
	input.KeyMap.SelectAll = key.NewBinding()
	input.KeyMap.PageUp = key.NewBinding()
	input.KeyMap.PageDown = key.NewBinding()

	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	styles := input.Styles()
	for _, state := range []*textarea.StyleState{&styles.Focused, &styles.Blurred} {
		*state = textarea.StyleState{Text: text, Placeholder: muted, Prompt: text, EndOfBuffer: text}
	}
	styles.Cursor.Color = palette.Text
	input.SetStyles(styles)
	input.Focus()

	return Model{palette: palette, input: input, recall: -1}
}

func (m Model) Resize(width, maxRows int) Model {
	m.input.MaxHeight = max(maxRows, 1)
	m.input.SetWidth(max(width-frameWidth, 1))
	return m
}

func (m Model) SetPlaceholder(placeholder string) Model {
	m.input.Placeholder = placeholder
	return m
}

func (m Model) Focus() (Model, tea.Cmd) {
	cmd := m.input.Focus()
	return m, cmd
}

func (m Model) Blur() Model {
	m.input.Blur()
	return m
}

func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	if scanned, ok := msg.(FilesMsg); ok {
		if scanned.root != m.root {
			return m, nil
		}
		m.files = scanned.files
		return m.sync(), nil
	}
	before := m.input.Value()
	input, cmd := m.input.Update(msg)
	m.input = input
	if m.input.Value() != before {
		m.recall = -1
	}
	return m.sync(), cmd
}

func (m Model) Value() string {
	return m.input.Value()
}

func (m Model) Empty() bool {
	return strings.TrimSpace(m.input.Value()) == ""
}

func (m Model) SetValue(value string) Model {
	m.recall, m.dismissed = -1, ""
	return m.replace(value)
}

func (m Model) Reset() Model {
	return m.SetValue("")
}

func (m Model) replace(value string) Model {
	m.input.SetValue(value)
	m.input.MoveToEnd()
	return m.sync()
}

func (m Model) Newline() Model {
	m.input.InsertRune('\n')
	m.recall = -1
	return m.sync()
}

func (m Model) Record(prompt string) Model {
	clean := strings.TrimSpace(prompt)
	m.recall = -1
	if clean == "" || strings.HasPrefix(clean, "/") || len(m.history) > 0 && m.history[len(m.history)-1] == clean {
		return m
	}
	m.history = tail(append(slices.Clip(m.history), clean), historyLimit)
	return m
}

func (m Model) SeedHistory(prompts []string) Model {
	m.history = nil
	for _, prompt := range prompts {
		m = m.Record(prompt)
	}
	return m
}

func (m Model) Recall(delta int) (Model, bool) {
	if len(m.history) == 0 || m.Completing() || !m.Empty() && m.recall < 0 {
		return m, false
	}
	if m.recall < 0 && delta >= 0 {
		return m, false
	}
	next := m.recall + delta
	if m.recall < 0 {
		next = len(m.history) - 1
	}
	if next >= len(m.history) {
		return m.Reset(), true
	}
	m.recall = max(next, 0)
	return m.replace(m.history[m.recall]), true
}

func (m Model) Stash() (Model, string) {
	if !m.Empty() {
		return m.StashDraft(), "Draft stashed (ctrl+s to restore)"
	}
	if len(m.stashes) == 0 {
		return m, "No stashed drafts"
	}
	last := m.stashes[len(m.stashes)-1]
	m.stashes = m.stashes[:len(m.stashes)-1]
	return m.SetValue(last), "Draft restored"
}

func (m Model) StashDraft() Model {
	if m.Empty() {
		return m
	}
	m.stashes = tail(append(slices.Clip(m.stashes), m.input.Value()), stashLimit)
	return m.Reset()
}

func tail(values []string, limit int) []string {
	return values[max(len(values)-limit, 0):]
}
