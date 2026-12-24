package composer

import (
	"bytes"
	"context"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/sahilm/fuzzy"

	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const (
	fileLimit       = 5000
	fileRefreshTTL  = 5 * time.Second
	gitFilesTimeout = 2 * time.Second
	PopupRows       = 10
)

var skippedDirs = []string{".git", "node_modules", "vendor", ".xocode", "dist", "build"}

type popupKind uint8

const (
	popupNone popupKind = iota
	popupCommands
	popupFiles
)

type popup struct {
	choices  []prompt.Choice
	kind     popupKind
	commands []keymap.Command
	files    []string
	token    string
	cursor   int
}

func (p popup) size() int {
	return len(p.commands) + len(p.files)
}

type FilesMsg struct {
	root  string
	files []string
}

func (m Model) SetRoot(root string) (Model, tea.Cmd) {
	root = strings.TrimSpace(root)
	if root == m.root {
		return m, nil
	}
	m.root, m.files, m.scannedAt = root, nil, time.Time{}
	if root == "" {
		return m.sync(), nil
	}
	m.scannedAt = time.Now()
	return m.sync(), func() tea.Msg { return FilesMsg{root: root, files: scanFiles(root, fileLimit)} }
}

func (m Model) RefreshFiles() (Model, tea.Cmd) {
	if m.root == "" || (!m.scannedAt.IsZero() && time.Since(m.scannedAt) < fileRefreshTTL) {
		return m, nil
	}
	root := m.root
	m.scannedAt = time.Now()
	return m, func() tea.Msg { return FilesMsg{root: root, files: scanFiles(root, fileLimit)} }
}

func (m Model) Completing() bool {
	return m.popup.kind != popupNone
}

func (m Model) Move(delta int) Model {
	if size := m.popup.size(); size > 0 {
		m.popup.cursor = (m.popup.cursor + delta + size) % size
	}
	return m
}

func (m Model) DismissCommands() Model {
	if m.popup.kind == popupCommands {
		return m.Dismiss()
	}
	return m
}

func (m Model) Dismiss() Model {
	m.dismissed, m.popup = m.input.Value(), popup{}
	return m
}

func (m Model) Accept() (Model, string) {
	switch m.popup.kind {
	case popupCommands:
		command := m.popup.commands[m.popup.cursor]
		if !command.NeedsArgs {
			return m.Reset(), "/" + command.Slash
		}
		return m.Complete(), ""
	default:
		return m.Complete(), ""
	}
}

func (m Model) Complete() Model {
	switch m.popup.kind {
	case popupCommands:
		command := m.popup.commands[m.popup.cursor]
		value := "/" + command.Slash
		if command.NeedsArgs {
			value += " "
		}
		return m.SetValue(value)
	case popupFiles:
		index := m.popup.cursor
		if index < len(m.popup.choices) {
			choice := m.popup.choices[index]
			m = m.erase(tea.KeyBackspace, utf8.RuneCountInString(m.popup.token))
			if choice.Editable {
				m.input.InsertString(choice.Text + " ")
				return m.sync()
			}
			return m.Reference(choice.Label, choice.Text)
		}
		file := m.popup.files[index]
		m = m.erase(tea.KeyBackspace, utf8.RuneCountInString(m.popup.token))
		m = m.insertPaste(paste{label: "@" + file, text: "File " + filepath.Join(m.root, file)})
		m.input.InsertString(" ")
		return m.sync()
	default:
		return m
	}
}

func (m Model) sync() Model {
	value, cursor := m.input.Value(), m.cursorOffset()
	m.pastes = trackPastes(m.pastes, m.synced, value, min(m.syncedCursor, cursor))
	m.synced, m.syncedCursor = value, cursor
	previous := m.popup
	m.popup = popup{}
	if value == m.dismissed && m.dismissed != "" {
		return m
	}
	m.dismissed = ""
	if commands := matchCommands(value, m.commandCatalog()); len(commands) > 0 {
		m.popup = popup{kind: popupCommands, commands: commands}
	} else if token, ok := mentionToken(value[:cursor]); ok {
		var names []string
		var choices []prompt.Choice
		for _, choice := range m.choices {
			if strings.HasPrefix(choice.Label, token[:1]) && strings.Contains(strings.ToLower(choice.Label[1:]), strings.ToLower(token[1:])) {
				names = append(names, choice.Label)
				choices = append(choices, choice)
			}
		}
		if token[0] == '@' {
			names = append(names, matchFiles(m.files, token[1:])...)
		}
		if len(names) > 0 {
			m.popup = popup{kind: popupFiles, files: names, choices: choices, token: token}
		}
	}
	if m.popup.kind == previous.kind && previous.cursor < m.popup.size() {
		m.popup.cursor = previous.cursor
	}
	return m
}

func (m Model) cursorOffset() int {
	lines := strings.Split(m.input.Value(), "\n")
	row := min(m.input.Line(), len(lines)-1)
	offset := 0
	for _, line := range lines[:row] {
		offset += len(line) + 1
	}
	runes := []rune(lines[row])
	return offset + len(string(runes[:min(m.input.Column(), len(runes))]))
}

func mentionToken(before string) (string, bool) {
	start := 0
	if i := strings.LastIndexFunc(before, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(before[i:])
		start = i + size
	}
	token := before[start:]
	return token, len(token) > 0 && strings.ContainsAny(token[:1], "@#$:")
}

func (m Model) commandCatalog() []keymap.Command {
	if m.commandsSet {
		return m.commands
	}
	return keymap.Commands()
}

func commandsEqual(a, b []keymap.Command) bool {
	return slices.EqualFunc(a, b, func(x, y keymap.Command) bool {
		return x.ID == y.ID && x.Slash == y.Slash && x.Title == y.Title && x.Args == y.Args &&
			x.NeedsArgs == y.NeedsArgs && x.Category == y.Category && slices.Equal(x.Aliases, y.Aliases)
	})
}

func (m Model) WithCommands(commands []keymap.Command) Model {
	if m.commandsSet && commandsEqual(m.commands, commands) {
		return m
	}
	m.commands, m.commandsSet = slices.Clone(commands), true
	return m.sync()
}

func matchCommands(input string, catalog []keymap.Command) []keymap.Command {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return nil
	}
	prefix := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	var exact, rest []keymap.Command
	for _, command := range catalog {
		if command.Slash == "" {
			continue
		}
		switch {
		case command.Slash == prefix || slices.Contains(command.Aliases, prefix):
			exact = append(exact, command)
		case strings.HasPrefix(command.Slash, prefix) || slices.ContainsFunc(command.Aliases, func(alias string) bool {
			return strings.HasPrefix(alias, prefix)
		}):
			rest = append(rest, command)
		}
	}
	return append(exact, rest...)
}

func matchFiles(files []string, query string) []string {
	if query == "" {
		return files[:min(len(files), PopupRows)]
	}
	matches := fuzzy.Find(query, files)
	found := make([]string, min(len(matches), PopupRows))
	for i := range found {
		found[i] = matches[i].Str
	}
	return found
}

func ScanFiles(root string) []string {
	return scanFiles(root, fileLimit)
}

func scanFiles(root string, limit int) []string {
	if gitFiles, ok := scanGitFiles(root, limit); ok {
		return gitFiles
	}
	var files []string
	walk := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != root && slices.Contains(skippedDirs, entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(relative))
		if len(files) >= limit {
			return fs.SkipAll
		}
		return nil
	}
	if err := filepath.WalkDir(root, walk); err != nil {
		return nil
	}
	slices.Sort(files)
	return files
}

func scanGitFiles(root string, limit int) ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), gitFilesTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "--cached", "--others", "--exclude-standard", "-z").Output()
	if err != nil {
		return nil, false
	}
	var files []string
	for raw := range bytes.SplitSeq(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		files = append(files, filepath.ToSlash(string(raw)))
		if len(files) >= limit {
			break
		}
	}
	slices.Sort(files)
	return files, true
}

func (m Model) Token() string {
	if token, ok := mentionToken(m.input.Value()[:m.cursorOffset()]); ok {
		if token[0] == '#' {
			return token
		}
		return token[:1]
	}
	return ""
}
func (m Model) WithChoices(choices []prompt.Choice) Model { m.choices = choices; return m.sync() }

func (m Model) Reference(label, text string) Model {
	if offset := m.cursorOffset(); offset > 0 && !strings.HasSuffix(m.input.Value()[:offset], " ") {
		m.input.InsertString(" ")
		m = m.sync()
	}
	m = m.insertPaste(paste{label: uniqueLabel("["+label, m.pastes), text: text})
	m.input.InsertString(" ")
	return m.sync()
}
