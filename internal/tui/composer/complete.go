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

func (m Model) ForceRefreshFiles() (Model, tea.Cmd) {
	if m.root == "" {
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
		file := m.popup.files[m.popup.cursor]
		m = m.erase(tea.KeyBackspace, utf8.RuneCountInString(m.popup.token))
		m.input.InsertString("@" + file + " ")
		return m.sync()
	default:
		return m
	}
}

func (m Model) sync() Model {
	previous := m.popup
	m.popup = popup{}
	value := m.input.Value()
	if value == m.dismissed && m.dismissed != "" {
		return m
	}
	m.dismissed = ""
	if commands := matchCommands(value); len(commands) > 0 {
		m.popup = popup{kind: popupCommands, commands: commands}
	} else if token, ok := mentionToken(value[:m.cursorOffset()]); ok {
		if files := matchFiles(m.files, token[1:]); len(files) > 0 {
			m.popup = popup{kind: popupFiles, files: files, token: token}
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
	return token, strings.HasPrefix(token, "@")
}

func matchCommands(input string) []keymap.Command {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return nil
	}
	prefix := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	var exact, rest []keymap.Command
	for _, command := range keymap.Commands() {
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
