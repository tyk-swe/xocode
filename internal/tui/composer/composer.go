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
	historyLimit = 100
	stashLimit   = 50
	contentRows  = 10_000
)

type Model struct {
	choices      []prompt.Choice
	commands     []keymap.Command
	commandsSet  bool
	palette      ui.Palette
	input        textarea.Model
	root         string
	files        []string
	scannedAt    time.Time
	popup        popup
	dismissed    string
	pastes       []paste
	synced       string
	syncedCursor int
	history      []Draft
	recall       int
	stashes      []Draft
	vim          vimState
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
		if scanned.root != m.root {
			return m, nil
		}
		m.files = scanned.files
		m.scannedAt = time.Now()
		return m.sync(), nil
	}
	switch msg := msg.(type) {
	case tea.PasteMsg:
		return m.paste(msg.Content)
	case tea.KeyPressMsg:
		if m.vim.enabled && m.vim.mode == VimNormal {
			return m.handleVimNormal(msg), nil
		}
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
		m.recall = -1
		if m.vim.enabled && m.vim.mode == VimInsert && m.vim.insertSnapshot != nil {
			m = m.pushVimUndo(*m.vim.insertSnapshot)
			m.vim.insertSnapshot = nil
		}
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
	return strings.TrimSpace(m.input.Value()) == ""
}

func (m Model) SetValue(value string) Model {
	return m.Restore(Plain(value))
}

func (m Model) Reset() Model {
	if m.vim.enabled {
		m.vim.mode = VimInsert
		m.vim.pending = ""
		m.vim.undo = nil
		m.vim.insertSnapshot = nil
	}
	m = m.SetValue("")
	if m.vim.enabled {
		snap := m.vimSnapshotNow()
		m.vim.insertSnapshot = &snap
	}
	return m
}

func (m Model) replace(draft Draft) Model {
	m.input.SetValue(draft.value)
	m.input.MoveToEnd()
	m.pastes, m.synced, m.syncedCursor = draft.pastes, draft.value, len(draft.value)
	return m.sync()
}

func (m Model) Newline() Model {
	m.input.InsertRune('\n')
	m.recall = -1
	return m.sync()
}

func (m Model) Record(draft Draft) Model {
	clean := draft.trimmed()
	m.recall = -1
	if clean.Empty() || strings.HasPrefix(clean.value, "/") || len(m.history) > 0 && m.history[len(m.history)-1].Text() == clean.Text() {
		return m
	}
	m.history = tail(append(slices.Clip(m.history), clean), historyLimit)
	return m
}

func (m Model) SeedHistory(prompts []string) Model {
	m.history = nil
	for _, prompt := range prompts {
		m = m.Record(Plain(prompt))
	}
	return m
}

func (m Model) Recall(delta int) (Model, bool) {
	if len(m.history) == 0 || m.Completing() || !m.Empty() && m.recall < 0 {
		return m, false
	}
	if m.recall >= 0 && m.input.LineCount() > 1 {
		if delta < 0 && m.input.Line() > 0 {
			return m, false
		}
		if delta > 0 && m.input.Line() < m.input.LineCount()-1 {
			return m, false
		}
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
	return m.Restore(last), "Draft restored"
}

func (m Model) StashDraft() Model {
	if m.Empty() {
		return m
	}
	m.stashes = tail(append(slices.Clip(m.stashes), m.Draft()), stashLimit)
	return m.Reset()
}

func tail(values []Draft, limit int) []Draft {
	return values[max(len(values)-limit, 0):]
}
