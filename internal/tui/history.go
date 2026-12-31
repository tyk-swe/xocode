package tui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const promptHistoryLimit = 1000

type historyEntry struct {
	Text      string `json:"text"`
	Timestamp int64  `json:"ts,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
}

type promptHistoryLoadedMsg struct {
	entries []historyEntry
	err     error
}

type promptHistorySavedMsg struct {
	err error
}

type historyStore struct {
	mu       sync.Mutex
	path     string
	limit    int
	lines    int
	lastText string
}

func newHistoryStore(path string, limit int) *historyStore {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if limit <= 0 {
		limit = promptHistoryLimit
	}
	return &historyStore{path: path, limit: limit}
}

func defaultHistoryPath() string {
	homeDir, err := config.ResolveHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return ""
	}
	return config.HistoryPath(homeDir)
}

func (s *historyStore) Load() ([]historyEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, totalLines, err := readHistoryFile(s.path, s.limit)
	s.lines = totalLines
	if len(entries) > 0 {
		s.lastText = entries[len(entries)-1].Text
	} else {
		s.lastText = ""
	}
	return entries, err
}

func (s *historyStore) Append(entry historyEntry) error {
	entry.Text = strings.TrimSpace(entry.Text)
	if entry.Text == "" || strings.HasPrefix(entry.Text, "/") {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastText == entry.Text {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(payload)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	s.lastText = entry.Text
	s.lines++
	if s.lines > s.limit {
		return s.compactLocked()
	}
	return nil
}

func (s *historyStore) compactLocked() error {
	entries, _, err := readHistoryFile(s.path, s.limit)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, "history.jsonl.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	var buf bytes.Buffer
	for _, entry := range entries {
		line, marshalErr := json.Marshal(entry)
		if marshalErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return marshalErr
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	s.lines = len(entries)
	if len(entries) > 0 {
		s.lastText = entries[len(entries)-1].Text
	} else {
		s.lastText = ""
	}
	return nil
}

func readHistoryFile(path string, limit int) ([]historyEntry, int, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	var entries []historyEntry
	totalLines := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			totalLines++
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var rec historyEntry
				if json.Unmarshal(trimmed, &rec) == nil {
					rec.Text = strings.TrimSpace(rec.Text)
					if rec.Text != "" && !strings.HasPrefix(rec.Text, "/") {
						if len(entries) == 0 || entries[len(entries)-1].Text != rec.Text {
							entries = append(entries, rec)
						}
					}
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return trimHistoryEntries(entries, limit), totalLines, readErr
		}
	}
	return trimHistoryEntries(entries, limit), totalLines, nil
}

func trimHistoryEntries(entries []historyEntry, limit int) []historyEntry {
	if limit <= 0 || len(entries) <= limit {
		return entries
	}
	return slices.Clone(entries[len(entries)-limit:])
}

func mergeHistoryEntries(base, extra []historyEntry, limit int) []historyEntry {
	merged := make([]historyEntry, 0, len(base)+len(extra))
	for _, group := range [][]historyEntry{base, extra} {
		for _, entry := range group {
			text := strings.TrimSpace(entry.Text)
			if text == "" || strings.HasPrefix(text, "/") {
				continue
			}
			entry.Text = text
			if len(merged) > 0 && merged[len(merged)-1].Text == text {
				continue
			}
			merged = append(merged, entry)
		}
	}
	return trimHistoryEntries(merged, limit)
}

func (m Model) loadPromptHistoryCmd() tea.Cmd {
	if m.historyStore == nil {
		return nil
	}
	store := m.historyStore
	return func() tea.Msg {
		entries, err := store.Load()
		return promptHistoryLoadedMsg{entries: entries, err: err}
	}
}

func (m Model) appendPromptHistoryCmd(entry historyEntry) tea.Cmd {
	if m.historyStore == nil {
		return nil
	}
	store := m.historyStore
	return func() tea.Msg {
		return promptHistorySavedMsg{err: store.Append(entry)}
	}
}

func (m Model) recordPromptHistory(draft composer.Draft) (Model, tea.Cmd) {
	m.composer = m.composer.Record(draft)
	m.bumpDomain(domainHistory)
	text := strings.TrimSpace(draft.Text())
	if text == "" || strings.HasPrefix(text, "/") {
		return m, nil
	}
	if len(m.promptHistory) > 0 && m.promptHistory[len(m.promptHistory)-1].Text == text {
		return m, nil
	}
	entry := historyEntry{
		Text:      text,
		Timestamp: m.now().UTC().Unix(),
		ThreadID:  string(m.activeThreadID),
	}
	m.promptHistory = trimHistoryEntries(append(slices.Clip(m.promptHistory), entry), promptHistoryLimit)
	return m, m.appendPromptHistoryCmd(entry)
}

func (m Model) applyPromptHistoryLoaded(entries []historyEntry) Model {
	m.promptHistory = mergeHistoryEntries(entries, m.promptHistory, promptHistoryLimit)
	return m.syncComposerHistory(extractUserPrompts(m.activeProj))
}

func (m Model) syncComposerHistory(threadPrompts []string) Model {
	inThread := make(map[string]struct{}, len(threadPrompts))
	for _, prompt := range threadPrompts {
		trimmed := strings.TrimSpace(prompt)
		if trimmed != "" && !strings.HasPrefix(trimmed, "/") {
			inThread[trimmed] = struct{}{}
		}
	}
	merged := make([]string, 0, len(m.promptHistory)+len(threadPrompts))
	for _, entry := range m.promptHistory {
		if _, dup := inThread[entry.Text]; dup {
			continue
		}
		merged = append(merged, entry.Text)
	}
	merged = append(merged, threadPrompts...)
	m.composer = m.composer.SeedHistory(merged)
	m.bumpDomain(domainHistory)
	return m
}

func (m Model) openStash(drafts []composer.Draft) (Model, tea.Cmd) {
	items := make([]dialog.Item[intent], 0, len(drafts))
	for i, draft := range slices.Backward(drafts) {
		items = append(items, dialog.Item[intent]{
			Key:   strconv.Itoa(i),
			Title: historyItemTitle(draft.Value()),
			Intent: func(m Model) (Model, tea.Cmd) {
				m = m.withComposer(m.composer.RestoreStash(i))
				return m, m.setToast(toastInfo, "Draft restored")
			},
		})
	}
	m.clearToast()
	return m.menu("Stashed prompts", "Select a prompt to restore in this session", items)
}

func (m Model) toggleStash() (Model, tea.Cmd) {
	if m.editingQueuedRunID != "" {
		return m.queuedEditNotice()
	}
	if m.composer.Empty() {
		if drafts := m.composer.Stashes(); len(drafts) > 1 {
			return m.openStash(drafts)
		}
	}
	next, notice := m.composer.Stash()
	if key := m.registry().ShortcutFor(keymap.InputStash); key != "" && !m.composer.Empty() {
		notice += " · restore with " + key + " on an empty prompt"
	}
	m = m.withComposer(next)
	return m, m.setToast(toastInfo, notice)
}

func (m Model) replacePrompt(draft composer.Draft) (Model, tea.Cmd) {
	if m.editingQueuedRunID != "" {
		return m.queuedEditNotice()
	}
	var notice tea.Cmd
	if !m.composer.Empty() {
		m, notice = m.toggleStash()
	}
	return m.withComposer(m.composer.Restore(draft)), notice
}

func (m Model) openHistory(query string) (Model, tea.Cmd) {
	source := listSource{domains: domainHistory, items: Model.historyDialogItems}
	domains := m.domainSnapshot(source.domains)
	list, cmd := dialog.NewSelect(m.palette, "Prompt history", dialog.Large, source.items(m))
	if trimmed := strings.TrimSpace(query); trimmed != "" {
		list = list.WithQuery(trimmed)
	}
	return m.pushDialog(listDialog{
		Select:      list,
		source:      source,
		synced:      true,
		lastDomains: domains,
	}), cmd
}

func (m Model) historyDialogItems() []dialog.Item[intent] {
	entries := m.composer.History()
	items := make([]dialog.Item[intent], 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		draft := entries[i]
		text := strings.TrimSpace(draft.Text())
		if text == "" {
			continue
		}
		if _, dup := seen[text]; dup {
			continue
		}
		seen[text] = struct{}{}
		hint := ""
		if lines := strings.Count(text, "\n") + 1; lines > 1 {
			hint = fmt.Sprintf("%d lines", lines)
		}
		selected := draft
		items = append(items, dialog.Item[intent]{
			Key:      strconv.Itoa(i),
			Title:    historyItemTitle(text),
			Keywords: text,
			Hint:     hint,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.replacePrompt(selected)
			},
		})
	}
	return items
}

func historyItemTitle(text string) string {
	lines := strings.Split(text, "\n")
	parts := make([]string, 0, len(lines))
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, " ↵ ")
}
