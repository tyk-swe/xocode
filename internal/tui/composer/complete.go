package composer

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/sahilm/fuzzy"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const (
	fileLimit              = 5000
	additionalDirFileLimit = 1000
	fileRefreshTTL         = 5 * time.Second
	gitFilesTimeout        = 2 * time.Second
	PopupRows              = 10
)

type popupKind uint8

const (
	popupNone popupKind = iota
	popupCommands
	popupFiles
)

type popup struct {
	choices     []prompt.Choice
	kind        popupKind
	commands    []keymap.Command
	files       []string
	token       string
	lineRange   *prompt.LineRange
	rangeSuffix string
	err         error
	cursor      int
}

func (p popup) size() int {
	return len(p.commands) + len(p.files)
}

type FilesMsg struct {
	root           string
	additionalDirs []string
	files          []string
	filePaths      map[string]string
}

func (m Model) SetRoot(root string) (Model, tea.Cmd) {
	return m.SetRoots(root, nil)
}

func (m Model) SetRoots(root string, additionalDirs []string) (Model, tea.Cmd) {
	root = strings.TrimSpace(root)
	cleaned := cleanAdditionalDirs(root, additionalDirs)
	if root == m.root && slices.Equal(cleaned, m.additionalDirs) {
		return m, nil
	}
	m.root, m.additionalDirs, m.files, m.filePaths, m.scannedAt = root, cleaned, nil, nil, time.Time{}
	if root == "" && len(cleaned) == 0 {
		return m.sync(), nil
	}
	m.scannedAt = time.Now()
	dirsCopy := slices.Clone(cleaned)
	return m.sync(), func() tea.Msg {
		files, paths := scanWorkspaceFiles(root, dirsCopy, fileLimit)
		return FilesMsg{root: root, additionalDirs: dirsCopy, files: files, filePaths: paths}
	}
}

func (m Model) RefreshFiles() (Model, tea.Cmd) {
	if (m.root == "" && len(m.additionalDirs) == 0) || (!m.scannedAt.IsZero() && time.Since(m.scannedAt) < fileRefreshTTL) {
		return m, nil
	}
	root := m.root
	dirsCopy := slices.Clone(m.additionalDirs)
	m.scannedAt = time.Now()
	return m, func() tea.Msg {
		files, paths := scanWorkspaceFiles(root, dirsCopy, fileLimit)
		return FilesMsg{root: root, additionalDirs: dirsCopy, files: files, filePaths: paths}
	}
}

func (m Model) Completing() bool {
	return m.popup.kind != popupNone
}

func (m Model) Move(delta int) Model {
	if size := m.popup.size(); size > 0 {
		m.popup.err = nil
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
			if typed := strings.TrimPrefix(strings.TrimSpace(m.input.Value()), "/"); slices.Contains(command.Aliases, typed) {
				return m.Reset(), "/" + typed
			}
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
		absPath, ok := m.filePaths[file]
		if !ok {
			absPath = filepath.Join(m.root, filepath.FromSlash(file))
		}
		var err error
		text := "File " + absPath
		switch {
		case strings.HasSuffix(file, "/"):
			text, err = prompt.FormatDirectoryRef(absPath)
		case m.popup.lineRange != nil:
			text, err = prompt.FormatFileLineRange(absPath, *m.popup.lineRange)
		}
		if err != nil {
			m.popup.err = err
			return m
		}
		label := "@" + file + m.popup.rangeSuffix
		m = m.erase(tea.KeyBackspace, utf8.RuneCountInString(m.popup.token))
		m = m.insertPaste(paste{label: label, text: text})
		m.input.InsertString(" ")
		return m.sync()
	default:
		return m
	}
}

func (m Model) sync() Model {
	value, cursor := m.input.Value(), m.cursorOffset()
	if value != m.synced {
		m.revision++
		m.nonEmpty = strings.TrimSpace(value) != ""
	} else if cursor != m.syncedCursor {
		for _, p := range m.pastes {
			end := p.at + len(p.label)
			if cursor <= p.at || cursor >= end {
				continue
			}
			if cursor < m.syncedCursor {
				m.input.SetCursorColumn(m.input.Column() - utf8.RuneCountInString(value[p.at:cursor]))
			} else {
				m.input.SetCursorColumn(m.input.Column() + utf8.RuneCountInString(value[cursor:end]))
			}
			cursor = m.cursorOffset()
			break
		}
	}
	m.pastes = trackPastes(m.pastes, m.synced, value, min(m.syncedCursor, cursor))
	m.synced, m.syncedCursor = value, cursor
	previous := m.popup
	m.popup = popup{}
	if value == m.dismissed && m.dismissed != "" {
		return m
	}
	m.dismissed = ""
	if commands := matchCommands(value, m.commandCatalog()); len(commands) > 0 {
		m.popup = popup{kind: popupCommands, commands: commands, token: value}
	} else if token, ok := mentionToken(value[:cursor]); ok {
		var names []string
		var choices []prompt.Choice
		for _, choice := range m.choices {
			if strings.HasPrefix(choice.Label, token[:1]) && strings.Contains(strings.ToLower(choice.Label[1:]), strings.ToLower(token[1:])) {
				names = append(names, choice.Label)
				choices = append(choices, choice)
			}
		}
		var lineRange *prompt.LineRange
		var rangeSuffix string
		if token[0] == '@' {
			query := token[1:]
			base, parsedRange, err := prompt.ParseFileLineRange(query)
			if err == nil && (parsedRange == nil || !strings.HasSuffix(base, "/")) {
				lineRange = parsedRange
				if lineRange != nil {
					rangeSuffix = query[len(base):]
				}
				names = append(names, matchFiles(m.files, base, lineRange != nil)...)
			}
		}
		if len(names) > 0 {
			m.popup = popup{
				kind:        popupFiles,
				files:       names,
				choices:     choices,
				token:       token,
				lineRange:   lineRange,
				rangeSuffix: rangeSuffix,
			}
		}
	}
	if m.popup.kind == previous.kind && m.popup.token == previous.token && previous.cursor < m.popup.size() {
		m.popup.cursor = previous.cursor
		if previous.err != nil && previous.files[previous.cursor] == m.popup.files[m.popup.cursor] {
			m.popup.err = previous.err
		}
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
			x.NeedsArgs == y.NeedsArgs && x.Category == y.Category && slices.Equal(x.Aliases, y.Aliases) &&
			x.Suggested == y.Suggested && x.SearchOnly == y.SearchOnly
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
	var first, matches, more []keymap.Command
	for _, command := range catalog {
		if command.Slash == "" {
			continue
		}
		switch {
		case prefix == "" && command.SearchOnly:
			more = append(more, command)
		case prefix == "" && command.Suggested, command.Slash == prefix, slices.Contains(command.Aliases, prefix):
			first = append(first, command)
		case strings.HasPrefix(command.Slash, prefix) || slices.ContainsFunc(command.Aliases, func(alias string) bool {
			return strings.HasPrefix(alias, prefix)
		}):
			matches = append(matches, command)
		}
	}
	return append(append(first, matches...), more...)
}

func matchFiles(files []string, query string, excludeDirs bool) []string {
	candidates := files
	if excludeDirs {
		filtered := make([]string, 0, len(files))
		for _, f := range files {
			if !strings.HasSuffix(f, "/") {
				filtered = append(filtered, f)
			}
		}
		candidates = filtered
	}
	if query == "" {
		return candidates[:min(len(candidates), PopupRows)]
	}
	matches := fuzzy.Find(query, candidates)
	found := make([]string, min(len(matches), PopupRows))
	for i := range found {
		found[i] = matches[i].Str
	}
	return found
}

func ScanFiles(root string) []string {
	return scanFiles(root, fileLimit)
}

func cleanAdditionalDirs(root string, dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}
	cleanRoot := ""
	if strings.TrimSpace(root) != "" {
		cleanRoot = filepath.Clean(root)
	}
	seen := make(map[string]struct{}, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		candidate := trimmed
		if !filepath.IsAbs(candidate) && cleanRoot != "" {
			candidate = filepath.Join(cleanRoot, candidate)
		}
		cleaned := filepath.Clean(candidate)
		if cleanRoot != "" && cleaned == cleanRoot {
			continue
		}
		if _, exists := seen[cleaned]; exists {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

func primaryDirNames(root string, primaryDirs []string) map[string]struct{} {
	reserved := make(map[string]struct{}, len(primaryDirs))
	for _, dir := range primaryDirs {
		trimmed := strings.TrimSuffix(dir, "/")
		if trimmed == "" {
			continue
		}
		reserved[trimmed] = struct{}{}
		top, _, _ := strings.Cut(trimmed, "/")
		if top != "" {
			reserved[top] = struct{}{}
		}
	}
	if root != "" {
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					reserved[entry.Name()] = struct{}{}
				}
			}
		}
	}
	return reserved
}

func additionalDirPrefixes(dirs []string, reserved map[string]struct{}) []string {
	baseCount := make(map[string]int, len(dirs))
	for _, dir := range dirs {
		baseCount[filepath.Base(dir)]++
	}
	used := make(map[string]struct{}, len(reserved)+len(dirs))
	for name := range reserved {
		used[name] = struct{}{}
	}
	prefixes := make([]string, len(dirs))
	for i, dir := range dirs {
		base := filepath.Base(dir)
		candidate := base
		_, collidesPrimary := reserved[base]
		if baseCount[base] > 1 || collidesPrimary {
			parent := filepath.Base(filepath.Dir(dir))
			if parent != "" && parent != "." && parent != string(filepath.Separator) {
				candidate = parent + "/" + base
			}
		}
		unique := candidate
		for n := 2; ; n++ {
			if _, exists := used[unique]; !exists {
				break
			}
			unique = candidate + "-" + strconv.Itoa(n)
		}
		used[unique] = struct{}{}
		prefixes[i] = unique
	}
	return prefixes
}

func parentDirs(files []string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	for _, rel := range files {
		for dir := path.Dir(rel); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			entry := dir + "/"
			if _, ok := seen[entry]; ok {
				break
			}
			seen[entry] = struct{}{}
			dirs = append(dirs, entry)
		}
	}
	slices.Sort(dirs)
	return dirs
}

func scanWorkspaceFiles(root string, additionalDirs []string, limit int) ([]string, map[string]string) {
	if root == "" && len(additionalDirs) == 0 {
		return nil, nil
	}
	var entries []string
	paths := make(map[string]string)
	var primaryDirs []string
	if root != "" {
		primary := scanFiles(root, limit)
		primaryDirs = parentDirs(primary)
		group := make([]string, 0, len(primary)+len(primaryDirs))
		for _, rel := range primary {
			if _, exists := paths[rel]; exists {
				continue
			}
			group = append(group, rel)
			paths[rel] = filepath.Join(root, filepath.FromSlash(rel))
		}
		for _, dir := range primaryDirs {
			if _, exists := paths[dir]; exists {
				continue
			}
			group = append(group, dir)
			paths[dir] = filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(dir, "/")))
		}
		slices.Sort(group)
		entries = append(entries, group...)
	}
	reserved := primaryDirNames(root, primaryDirs)
	prefixes := additionalDirPrefixes(additionalDirs, reserved)
	extraLimit := min(limit, additionalDirFileLimit)
	for i, dir := range additionalDirs {
		var extra []string
		if extraLimit > 0 {
			extra = scanFiles(dir, extraLimit)
		}
		prefix := prefixes[i]
		extraDirs := parentDirs(extra)
		group := make([]string, 0, len(extra)+len(extraDirs)+1)
		add := func(key, absPath string) {
			if _, exists := paths[key]; exists {
				return
			}
			paths[key] = absPath
			group = append(group, key)
		}
		add(prefix+"/", dir)
		for _, rel := range extra {
			add(prefix+"/"+rel, filepath.Join(dir, filepath.FromSlash(rel)))
		}
		for _, relDir := range extraDirs {
			add(prefix+"/"+relDir, filepath.Join(dir, filepath.FromSlash(strings.TrimSuffix(relDir, "/"))))
		}
		slices.Sort(group)
		entries = append(entries, group...)
	}
	return entries, paths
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
			if path != root && prompt.SkipDirectory(entry.Name()) {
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
	return m.insertReference(label, text, nil)
}

func (m Model) TerminalReference(ref domain.TerminalReference, label, text string) (Model, bool) {
	if slices.ContainsFunc(m.pastes, func(p paste) bool {
		return p.terminal != nil && *p.terminal == ref
	}) {
		return m, false
	}
	return m.insertReference(label, text, &ref), true
}

func (m Model) insertReference(label, text string, termRef *domain.TerminalReference) Model {
	if offset := m.cursorOffset(); offset > 0 && !strings.HasSuffix(m.input.Value()[:offset], " ") {
		m.input.InsertString(" ")
		m = m.sync()
	}
	m = m.insertPaste(paste{label: uniqueLabel("["+label, m.pastes), text: text, terminal: cloneTerminalRef(termRef)})
	m.input.InsertString(" ")
	return m.sync()
}
