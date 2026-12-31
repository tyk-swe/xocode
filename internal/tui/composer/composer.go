package composer

import (
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	historyLimit = 1000
	stashLimit   = 50
	contentRows  = 10_000
)

type Model struct {
	choices        []prompt.Choice
	commands       []keymap.Command
	commandsSet    bool
	palette        ui.Palette
	input          textarea.Model
	root           string
	additionalDirs []string
	files          []string
	filePaths      map[string]string
	scannedAt      time.Time
	popup          popup
	dismissed      string
	pastes         []paste
	synced         string
	syncedCursor   int
	history        []Draft
	recall         int
	recallDraft    Draft
	recallQuery    string
	stashes        []Draft
	revision       uint64
	nonEmpty       bool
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

	input.Focus()

	return Model{palette: palette, input: input, recall: -1}.SetPalette(palette)
}

func (m Model) SetPalette(palette ui.Palette) Model {
	m.palette = palette
	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	styles := m.input.Styles()
	for _, state := range []*textarea.StyleState{&styles.Focused, &styles.Blurred} {
		*state = textarea.StyleState{Text: text, Placeholder: muted, Prompt: text, EndOfBuffer: text}
	}
	styles.Cursor.Color = palette.Text
	m.input.SetStyles(styles)
	return m
}

func (m Model) Resize(width, maxRows int) Model {
	m.input.MaxHeight = max(maxRows, 1)
	m.input.SetWidth(max(width-frameWidth, 1))
	return m
}

func (m Model) InputHeight() int { return m.input.Height() }

func (m Model) SetPlaceholder(placeholder string) Model {
	m.input.Placeholder = placeholder
	return m
}

func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	if scanned, ok := msg.(FilesMsg); ok {
		if scanned.root != m.root || !slices.Equal(scanned.additionalDirs, m.additionalDirs) {
			return m, nil
		}
		m.files = scanned.files
		m.filePaths = scanned.filePaths
		m.scannedAt = time.Now()
		return m.sync(), nil
	}
	switch msg := msg.(type) {
	case tea.PasteMsg:
		return m.paste(msg.Content)
	case tea.KeyPressMsg:
		if erased, ok := m.erasePaste(msg); ok {
			return erased, nil
		}
	}
	return m.edit(msg)
}

func (m Model) edit(msg tea.Msg) (Model, tea.Cmd) {
	before := m.input.Value()
	input, cmd := m.input.Update(msg)
	m.input = input
	if m.input.Value() != before {
		m = m.clearRecall()
	}
	m = m.sync()
	if keyMsg, ok := msg.(tea.KeyPressMsg); ok && keyMsg.Text == "@" {
		var refresh tea.Cmd
		m, refresh = m.RefreshFiles()
		return m, tea.Batch(cmd, refresh)
	}
	return m, cmd
}

func (m Model) Value() string {
	return m.input.Value()
}

func (m Model) Empty() bool {
	return !m.nonEmpty
}

func (m Model) Revision() uint64 {
	return m.revision
}

func (m Model) FileCount() int {
	count := 0
	for _, p := range m.pastes {
		if p.file != "" {
			count++
		}
	}
	return count
}

func (m Model) SetValue(value string) Model {
	return m.Restore(Plain(value))
}

func (m Model) Reset() Model {
	return m.SetValue("")
}

func (m Model) replace(draft Draft) Model {
	changed := m.synced != draft.value || !slices.Equal(m.pastes, draft.pastes)
	m.input.SetValue(draft.value)
	m.input.MoveToEnd()
	m.pastes, m.synced, m.syncedCursor = draft.pastes, draft.value, len(draft.value)
	m.nonEmpty = strings.TrimSpace(draft.value) != ""
	if changed {
		m.revision++
	}
	return m.sync()
}

func (m Model) Newline() Model {
	m.input.InsertRune('\n')
	m = m.clearRecall()
	return m.sync()
}

func (m Model) clearRecall() Model {
	m.recall = -1
	m.recallDraft = Draft{}
	m.recallQuery = ""
	return m
}

func (m Model) History() []Draft {
	return slices.Clone(m.history)
}

func (m Model) Record(draft Draft) Model {
	clean := draft.trimmed()
	m = m.clearRecall()
	if clean.Empty() || strings.HasPrefix(clean.value, "/") || len(m.history) > 0 && m.history[len(m.history)-1].Text() == clean.Text() {
		return m
	}
	m.history = tail(append(slices.Clip(m.history), clean), historyLimit)
	return m
}

func (m Model) SeedHistory(prompts []string) Model {
	m.history = nil
	m = m.clearRecall()
	for _, prompt := range prompts {
		m = m.Record(Plain(prompt))
	}
	return m
}

func (m Model) Recall(delta int) (Model, bool) {
	if len(m.history) == 0 || m.Completing() {
		return m, false
	}
	if m.input.LineCount() > 1 {
		if delta < 0 && m.input.Line() > 0 {
			return m, false
		}
		if delta > 0 && m.input.Line() < m.input.LineCount()-1 {
			return m, false
		}
	}
	if m.recall < 0 {
		if delta >= 0 {
			return m, false
		}
		draft := m.Draft()
		query := ""
		if !m.Empty() {
			query = draft.Value()
		}
		next := m.findHistoryMatch(len(m.history)-1, -1, query)
		if next < 0 {
			return m, false
		}
		m.recall = next
		m.recallDraft = draft
		m.recallQuery = query
		return m.replace(m.history[next]), true
	}
	if delta == 0 {
		return m, false
	}
	if delta < 0 {
		next := m.findHistoryMatch(m.recall-1, -1, m.recallQuery)
		if next < 0 {
			return m, true
		}
		m.recall = next
		return m.replace(m.history[next]), true
	}
	next := m.findHistoryMatch(m.recall+1, 1, m.recallQuery)
	if next < 0 {
		return m.Restore(m.recallDraft), true
	}
	m.recall = next
	return m.replace(m.history[next]), true
}

func (m Model) findHistoryMatch(start, step int, query string) int {
	for i := start; i >= 0 && i < len(m.history); i += step {
		if matchesRecallPrefix(m.history[i], query) {
			return i
		}
	}
	return -1
}

func matchesRecallPrefix(entry Draft, query string) bool {
	if query == "" {
		return true
	}
	lowerQuery := strings.ToLower(query)
	return strings.HasPrefix(strings.ToLower(entry.value), lowerQuery) ||
		strings.HasPrefix(strings.ToLower(entry.Text()), lowerQuery)
}

func (m Model) Stash() (Model, string) {
	if !m.Empty() {
		return m.StashDraft(), "Draft stashed"
	}
	if len(m.stashes) == 0 {
		return m, "No stashed drafts"
	}
	return m.RestoreStash(len(m.stashes) - 1), "Draft restored"
}

func (m Model) Stashes() []Draft {
	return slices.Clone(m.stashes)
}

func (m Model) RestoreStash(index int) Model {
	draft := m.stashes[index]
	m.stashes = slices.Delete(slices.Clone(m.stashes), index, index+1)
	return m.Restore(draft)
}

func (m Model) StashDraft() Model {
	if m.Empty() {
		return m
	}
	return m.WithStashed(m.Draft()).Reset()
}

func (m Model) WithStashed(draft Draft) Model {
	m.stashes = tail(append(slices.Clip(m.stashes), draft), stashLimit)
	return m
}

func tail(values []Draft, limit int) []Draft {
	return values[max(len(values)-limit, 0):]
}
