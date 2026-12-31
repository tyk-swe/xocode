package composer

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	pasteSummaryLines = 3
	pasteSummaryRunes = 150
)

type paste struct {
	at          int
	label       string
	text        string
	file        string
	storedID    string
	terminal    *domain.TerminalReference
	redacted    bool
	redactionID string
	pending     bool
	failed      bool
	tempPath    string
}

func cloneTerminalRef(ref *domain.TerminalReference) *domain.TerminalReference {
	if ref == nil {
		return nil
	}
	cp := *ref
	return &cp
}

type RedactedSegment struct {
	Text        string
	Raw         string
	Redacted    bool
	RedactionID string
	Pending     bool
	TempPath    string
}

func (p paste) moved(delta int) paste {
	p.at += delta
	return p
}

func (p paste) expanded() string {
	if p.file != "" || p.storedID != "" || p.redacted {
		return p.label
	}
	return p.text
}

type Draft struct {
	value  string
	pastes []paste
}

func Plain(value string) Draft {
	return Draft{value: value}
}

func FromMessage(text string, attachments []domain.ChatAttachment) Draft {
	draft := Plain(text)
	for _, file := range attachments {
		base := "[Attached " + file.Name
		at, label := attachmentLabel(text, base, draft.pastes)
		if at < 0 {
			if draft.value != "" {
				draft.value += " "
			}
			at = len(draft.value)
			draft.value += label
		}
		draft.pastes = append(draft.pastes, paste{at: at, label: label, file: file.Path, storedID: file.ID})
	}
	slices.SortFunc(draft.pastes, func(a, b paste) int { return cmp.Compare(a.at, b.at) })
	return draft
}

func overlapsPaste(start, end int, taken []paste) bool {
	return slices.ContainsFunc(taken, func(p paste) bool { return start < p.at+len(p.label) && end > p.at })
}

func attachmentLabel(text, base string, taken []paste) (int, string) {
	if strings.Contains(text, base) {
		pattern := regexp.MustCompile(regexp.QuoteMeta(base) + `( #[0-9]+)?\]`)
		for _, match := range pattern.FindAllStringIndex(text, len(taken)+1) {
			if !overlapsPaste(match[0], match[1], taken) {
				return match[0], text[match[0]:match[1]]
			}
		}
	}
	return -1, uniqueLabel(base, taken)
}

func findLabel(text, label string, taken []paste) int {
	if label == "" {
		return -1
	}
	for offset := 0; offset <= len(text)-len(label); {
		rel := strings.Index(text[offset:], label)
		if rel < 0 {
			return -1
		}
		at := offset + rel
		if !overlapsPaste(at, at+len(label), taken) {
			return at
		}
		offset = at + 1
	}
	return -1
}

func (d Draft) WithEditedText(edited string) Draft {
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(edited)
	value := strings.TrimSuffix(normalized, "\n")
	var pastes []paste
	for _, p := range d.pastes {
		if p.file == "" && p.storedID == "" && !p.redacted {
			continue
		}
		at := findLabel(value, p.label, pastes)
		if at < 0 {
			continue
		}
		pastes = append(pastes, paste{
			at:          at,
			label:       p.label,
			text:        p.text,
			file:        p.file,
			storedID:    p.storedID,
			redacted:    p.redacted,
			redactionID: p.redactionID,
			pending:     p.pending,
			failed:      p.failed,
			tempPath:    p.tempPath,
		})
	}
	slices.SortFunc(pastes, func(a, b paste) int { return cmp.Compare(a.at, b.at) })
	return Draft{value: value, pastes: pastes}
}

func (d Draft) QueueFiles() (order, paths []string) {
	order = make([]string, 0, len(d.pastes))
	for _, p := range d.pastes {
		if p.storedID != "" {
			order = append(order, p.storedID)
		} else if p.file != "" {
			order = append(order, domain.NewAttachmentSlot)
			paths = append(paths, p.file)
		}
	}
	return order, paths
}

func (d Draft) Value() string {
	return d.value
}

func (d Draft) Text() string {
	var text strings.Builder
	end := 0
	for _, p := range d.pastes {
		text.WriteString(d.value[end:p.at])
		text.WriteString(p.expanded())
		end = p.at + len(p.label)
	}
	text.WriteString(d.value[end:])
	return text.String()
}

type PasteSnapshot struct {
	At       int                       `json:"at"`
	Label    string                    `json:"label"`
	Text     string                    `json:"text,omitempty"`
	File     string                    `json:"file,omitempty"`
	StoredID string                    `json:"stored_id,omitempty"`
	Terminal *domain.TerminalReference `json:"terminal,omitempty"`
}

type DraftSnapshot struct {
	Value  string          `json:"value"`
	Pastes []PasteSnapshot `json:"pastes,omitempty"`
}

func (d Draft) WithoutRedacted() Draft {
	if !slices.ContainsFunc(d.pastes, func(p paste) bool { return p.redacted }) {
		return d
	}
	out := make([]byte, 0, len(d.value))
	kept := make([]paste, 0, len(d.pastes))
	pos := 0
	for _, p := range d.pastes {
		end := p.at + len(p.label)
		if p.at < pos || end > len(d.value) {
			continue
		}
		out = append(out, d.value[pos:p.at]...)
		if p.redacted {
			next := end
			switch {
			case len(out) > 0 && out[len(out)-1] == ' ' && next < len(d.value) && d.value[next] == ' ':
				next++
			case (len(out) == 0 || out[len(out)-1] == '\n') && next < len(d.value) && d.value[next] == ' ':
				next++
			case (next == len(d.value) || d.value[next] == '\n') && len(out) > 0 && out[len(out)-1] == ' ':
				out = out[:len(out)-1]
			}
			pos = next
			continue
		}
		kept = append(kept, paste{
			at:       len(out),
			label:    p.label,
			text:     p.text,
			file:     p.file,
			storedID: p.storedID,
			terminal: cloneTerminalRef(p.terminal),
		})
		out = append(out, d.value[p.at:end]...)
		pos = end
	}
	out = append(out, d.value[pos:]...)
	return Draft{value: string(out), pastes: kept}
}

func (d Draft) Snapshot() DraftSnapshot {
	clean := d.WithoutRedacted()
	if len(clean.pastes) == 0 {
		return DraftSnapshot{Value: clean.value}
	}
	pastes := make([]PasteSnapshot, len(clean.pastes))
	for i, p := range clean.pastes {
		pastes[i] = PasteSnapshot{
			At:       p.at,
			Label:    p.label,
			Text:     p.text,
			File:     p.file,
			StoredID: p.storedID,
			Terminal: cloneTerminalRef(p.terminal),
		}
	}
	return DraftSnapshot{Value: clean.value, Pastes: pastes}
}

func FromSnapshot(snap DraftSnapshot) (Draft, error) {
	if len(snap.Pastes) == 0 {
		return Draft{value: snap.Value}, nil
	}
	pastes := make([]paste, 0, len(snap.Pastes))
	for _, ps := range snap.Pastes {
		if ps.At < 0 || ps.Label == "" || ps.At+len(ps.Label) > len(snap.Value) {
			return Draft{}, fmt.Errorf("invalid paste span at %d (len %d) in draft of length %d", ps.At, len(ps.Label), len(snap.Value))
		}
		if snap.Value[ps.At:ps.At+len(ps.Label)] != ps.Label {
			return Draft{}, fmt.Errorf("paste label mismatch at %d", ps.At)
		}
		pastes = append(pastes, paste{
			at:       ps.At,
			label:    ps.Label,
			text:     ps.Text,
			file:     ps.File,
			storedID: ps.StoredID,
			terminal: cloneTerminalRef(ps.Terminal),
		})
	}
	slices.SortFunc(pastes, func(a, b paste) int { return cmp.Compare(a.at, b.at) })
	for i := 1; i < len(pastes); i++ {
		if pastes[i].at < pastes[i-1].at+len(pastes[i-1].label) {
			return Draft{}, fmt.Errorf("overlapping paste spans at %d and %d", pastes[i-1].at, pastes[i].at)
		}
	}
	return Draft{value: snap.Value, pastes: pastes}, nil
}

func (d Draft) RemapFiles(fn func(string) string) Draft {
	if len(d.pastes) == 0 || fn == nil {
		return d
	}
	changed := false
	remapped := make([]paste, len(d.pastes))
	for i, p := range d.pastes {
		if p.file != "" {
			if next := fn(p.file); next != p.file {
				p.file = next
				changed = true
			}
		}
		remapped[i] = p
	}
	if !changed {
		return d
	}
	return Draft{value: d.value, pastes: remapped}
}

func (d Draft) Files() []string {
	var files []string
	for _, p := range d.pastes {
		if p.file != "" {
			files = append(files, p.file)
		}
	}
	return files
}

func (d Draft) WithoutUnreadableFiles() (Draft, []string) {
	if len(d.pastes) == 0 {
		return d, nil
	}
	out := make([]byte, 0, len(d.value))
	kept := make([]paste, 0, len(d.pastes))
	var skipped []string
	pos := 0
	for _, p := range d.pastes {
		end := p.at + len(p.label)
		if p.at < pos || end > len(d.value) {
			continue
		}
		out = append(out, d.value[pos:p.at]...)
		if p.file != "" && !isReadableRegularFile(p.file) {
			skipped = append(skipped, p.file)
			next := end
			switch {
			case len(out) > 0 && out[len(out)-1] == ' ' && next < len(d.value) && d.value[next] == ' ':
				next++
			case (len(out) == 0 || out[len(out)-1] == '\n') && next < len(d.value) && d.value[next] == ' ':
				next++
			case (next == len(d.value) || d.value[next] == '\n') && len(out) > 0 && out[len(out)-1] == ' ':
				out = out[:len(out)-1]
			}
			pos = next
			continue
		}
		kept = append(kept, paste{
			at:          len(out),
			label:       p.label,
			text:        p.text,
			file:        p.file,
			storedID:    p.storedID,
			terminal:    cloneTerminalRef(p.terminal),
			redacted:    p.redacted,
			redactionID: p.redactionID,
			pending:     p.pending,
			failed:      p.failed,
			tempPath:    p.tempPath,
		})
		out = append(out, d.value[p.at:end]...)
		pos = end
	}
	if len(skipped) == 0 {
		return d, nil
	}
	out = append(out, d.value[pos:]...)
	return Draft{value: string(out), pastes: kept}, skipped
}

func isReadableRegularFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}

func (d Draft) trimmed() Draft {
	lead := len(d.value) - len(strings.TrimLeftFunc(d.value, unicode.IsSpace))
	pastes := make([]paste, len(d.pastes))
	for i, p := range d.pastes {
		pastes[i] = p.moved(-lead)
	}
	return Draft{value: strings.TrimSpace(d.value), pastes: pastes}
}

func (d Draft) UnescapePrefix(prefix string) (Draft, bool) {
	trimmed := strings.TrimLeftFunc(d.value, unicode.IsSpace)
	if !strings.HasPrefix(trimmed, `\`+prefix) {
		return d, false
	}
	cut := len(d.value) - len(trimmed)
	value := d.value[:cut] + d.value[cut+1:]
	if len(d.pastes) == 0 {
		return Draft{value: value}, true
	}
	pastes := make([]paste, len(d.pastes))
	for i, p := range d.pastes {
		if p.at > cut {
			p = p.moved(-1)
		}
		pastes[i] = p
	}
	return Draft{value: value, pastes: pastes}, true
}

func (d Draft) Empty() bool {
	return strings.TrimSpace(d.value) == ""
}

func (d Draft) HasPendingRedaction() bool {
	return slices.ContainsFunc(d.pastes, func(p paste) bool { return p.redacted && p.pending })
}

func (d Draft) HasFailedRedaction() bool {
	return slices.ContainsFunc(d.pastes, func(p paste) bool { return p.redacted && p.failed })
}

func (d Draft) HasRedactedPills() bool {
	return slices.ContainsFunc(d.pastes, func(p paste) bool { return p.redacted })
}

func (d Draft) TempSecretPaths() []string {
	var paths []string
	for _, p := range d.pastes {
		if p.redacted && p.tempPath != "" {
			paths = append(paths, p.tempPath)
		}
	}
	return paths
}

func (d Draft) ResolveRedaction(id, label, tempPath string) (Draft, bool) {
	return d.updateRedaction(id, label, false, false, tempPath)
}

func (d Draft) FailRedaction(id, label string) (Draft, bool) {
	return d.updateRedaction(id, label, false, true, "")
}

func (d Draft) updateRedaction(id, label string, pending, failed bool, tempPath string) (Draft, bool) {
	if id == "" {
		return d, false
	}
	idx := slices.IndexFunc(d.pastes, func(p paste) bool { return p.redacted && p.redactionID == id })
	if idx < 0 {
		return d, false
	}
	target := d.pastes[idx]
	end := target.at + len(target.label)
	if target.at < 0 || end > len(d.value) {
		return d, false
	}
	value := d.value[:target.at] + label + d.value[end:]
	delta := len(label) - len(target.label)
	pastes := slices.Clone(d.pastes)
	pastes[idx].label = label
	pastes[idx].pending = pending
	pastes[idx].failed = failed
	pastes[idx].tempPath = tempPath
	for i := range pastes {
		if i != idx && pastes[i].at >= end {
			pastes[i] = pastes[i].moved(delta)
		}
	}
	return Draft{value: value, pastes: pastes}, true
}

func (m Model) Draft() Draft {
	ordered := slices.SortedFunc(slices.Values(m.pastes), func(a, b paste) int { return cmp.Compare(a.at, b.at) })
	return Draft{value: m.input.Value(), pastes: ordered}
}

func (m Model) Restore(draft Draft) Model {
	m = m.clearRecall()
	m.dismissed = ""
	return m.replace(draft)
}

func (m Model) AttachFile(rawPath string) (Model, error) {
	resolved, err := ResolveAttachPath(rawPath, m.root)
	if err != nil {
		return m, err
	}
	label := uniqueLabel("[Attached "+filepath.Base(resolved), m.pastes)
	if val := m.input.Value(); val != "" && !strings.HasSuffix(val, " ") && !strings.HasSuffix(val, "\n") {
		m.input.InsertString(" ")
	}
	m = m.insertPaste(paste{label: label, file: resolved})
	m.input.InsertString(" ")
	return m.sync(), nil
}

func (m Model) paste(content string) (Model, tea.Cmd) {
	content = cleanPaste(content)
	if file, ok := AttachableFile(content, m.root); ok {
		label := uniqueLabel("[Attached "+filepath.Base(file), m.pastes)
		return m.insertPaste(paste{label: label, file: file}), nil
	}
	if strings.Count(content, "\n")+1 < pasteSummaryLines && utf8.RuneCountInString(content) <= pasteSummaryRunes {
		return m.edit(tea.PasteMsg{Content: content})
	}
	return m.insertPaste(paste{label: pasteLabel(content, m.pastes), text: content}), nil
}

func CleanPaste(content string) string {
	return cleanPaste(content)
}

func (m Model) IsAttachablePaste(content string) bool {
	_, ok := AttachableFile(cleanPaste(content), m.root)
	return ok
}

func (m Model) CursorOffset() int {
	return m.cursorOffset()
}

func (m Model) HasPendingRedaction() bool {
	return slices.ContainsFunc(m.pastes, func(p paste) bool { return p.redacted && p.pending })
}

func (m Model) HasFailedRedaction() bool {
	return slices.ContainsFunc(m.pastes, func(p paste) bool { return p.redacted && p.failed })
}

func (m Model) HasRedactedPills() bool {
	return slices.ContainsFunc(m.pastes, func(p paste) bool { return p.redacted })
}

func (m Model) TempSecretPaths() []string {
	var paths []string
	appendPastes := func(pastes []paste) {
		for _, p := range pastes {
			if p.redacted && p.tempPath != "" {
				paths = append(paths, p.tempPath)
			}
		}
	}
	appendPastes(m.pastes)
	appendPastes(m.recallDraft.pastes)
	for _, stashed := range m.stashes {
		appendPastes(stashed.pastes)
	}
	return paths
}

func (m Model) InsertRedacted(segments []RedactedSegment) Model {
	for _, seg := range segments {
		if seg.Text == "" {
			continue
		}
		if seg.Redacted {
			m = m.insertPaste(paste{
				label:       seg.Text,
				text:        seg.Raw,
				redacted:    true,
				redactionID: seg.RedactionID,
				pending:     seg.Pending,
				tempPath:    seg.TempPath,
			})
			continue
		}
		m.input.InsertString(seg.Text)
		m = m.clearRecall()
		m = m.sync()
	}
	return m
}

func (m Model) ResolveRedaction(id, label, tempPath string) (Model, bool) {
	if next, ok := m.updateActiveRedaction(id, label, false, false, tempPath); ok {
		return next, true
	}
	return m.ResolveStashedRedaction(id, label, tempPath)
}

func (m Model) ResolveStashedRedaction(id, label, tempPath string) (Model, bool) {
	if updated, ok := m.recallDraft.ResolveRedaction(id, label, tempPath); ok {
		m.recallDraft = updated
		return m, true
	}
	for i := range m.stashes {
		if updated, ok := m.stashes[i].ResolveRedaction(id, label, tempPath); ok {
			stashes := slices.Clone(m.stashes)
			stashes[i] = updated
			m.stashes = stashes
			return m, true
		}
	}
	return m, false
}

func (m Model) FailRedaction(id, label string) (Model, bool) {
	if next, ok := m.updateActiveRedaction(id, label, false, true, ""); ok {
		return next, true
	}
	return m.FailStashedRedaction(id, label)
}

func (m Model) FailStashedRedaction(id, label string) (Model, bool) {
	if updated, ok := m.recallDraft.FailRedaction(id, label); ok {
		m.recallDraft = updated
		return m, true
	}
	for i := range m.stashes {
		if updated, ok := m.stashes[i].FailRedaction(id, label); ok {
			stashes := slices.Clone(m.stashes)
			stashes[i] = updated
			m.stashes = stashes
			return m, true
		}
	}
	return m, false
}

func (m Model) updateActiveRedaction(id, label string, pending, failed bool, tempPath string) (Model, bool) {
	if id == "" {
		return m, false
	}
	idx := slices.IndexFunc(m.pastes, func(p paste) bool { return p.redacted && p.redactionID == id })
	if idx < 0 {
		return m, false
	}
	target := m.pastes[idx]
	value := m.input.Value()
	end := target.at + len(target.label)
	if target.at < 0 || end > len(value) {
		return m, false
	}
	cursor := m.cursorOffset()
	newValue := value[:target.at] + label + value[end:]
	delta := len(label) - len(target.label)
	newPastes := slices.Clone(m.pastes)
	newPastes[idx].label = label
	newPastes[idx].pending = pending
	newPastes[idx].failed = failed
	newPastes[idx].tempPath = tempPath
	for i := range newPastes {
		if i != idx && newPastes[i].at >= end {
			newPastes[i] = newPastes[i].moved(delta)
		}
	}
	newCursor := adjustCursorForReplacement(cursor, target.at, end, len(label))
	return m.replaceWithCursor(newValue, newPastes, newCursor), true
}

func (m Model) UndoLatestRedacted() (Model, string, bool) {
	idx := -1
	for i, p := range m.pastes {
		if !p.redacted {
			continue
		}
		if idx < 0 || p.redactionID > m.pastes[idx].redactionID || (p.redactionID == m.pastes[idx].redactionID && i > idx) {
			idx = i
		}
	}
	if idx < 0 {
		return m, "", false
	}
	target := m.pastes[idx]
	value := m.input.Value()
	end := target.at + len(target.label)
	if target.at < 0 || end > len(value) {
		return m, "", false
	}
	cursor := m.cursorOffset()
	replacement := target.text
	newValue := value[:target.at] + replacement + value[end:]
	delta := len(replacement) - len(target.label)
	newPastes := make([]paste, 0, len(m.pastes)-1)
	for i, p := range m.pastes {
		if i == idx {
			continue
		}
		if p.at >= end {
			p = p.moved(delta)
		}
		newPastes = append(newPastes, p)
	}
	newCursor := adjustCursorForReplacement(cursor, target.at, end, len(replacement))
	m = m.clearRecall()
	return m.replaceWithCursor(newValue, newPastes, newCursor), target.tempPath, true
}

func adjustCursorForReplacement(cursor, start, oldEnd, newLen int) int {
	switch {
	case cursor <= start:
		return cursor
	case cursor >= oldEnd:
		return cursor + newLen - (oldEnd - start)
	default:
		return start + newLen
	}
}

func (m Model) replaceWithCursor(value string, pastes []paste, cursor int) Model {
	changed := m.synced != value || !slices.Equal(m.pastes, pastes)
	m.input.SetValue(value)
	m.input.MoveToEnd()
	if cursor >= 0 && cursor < len(value) {
		for range utf8.RuneCountInString(value[cursor:]) {
			m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
		}
	}
	m.pastes, m.synced, m.syncedCursor = pastes, value, cursor
	m.nonEmpty = strings.TrimSpace(value) != ""
	if changed {
		m.revision++
	}
	return m.sync()
}

func (m Model) insertPaste(added paste) Model {
	at := m.cursorOffset()
	m.input.InsertString(added.label)
	m = m.clearRecall()
	m = m.sync()
	inserted := m.input.Value()[at:m.cursorOffset()]
	if inserted == "" {
		return m
	}
	m.pastes = append(slices.Clip(m.pastes), paste{
		at:          at,
		label:       inserted,
		text:        added.text,
		file:        added.file,
		terminal:    cloneTerminalRef(added.terminal),
		redacted:    added.redacted,
		redactionID: added.redactionID,
		pending:     added.pending,
		failed:      added.failed,
		tempPath:    added.tempPath,
	})
	m.revision++
	return m
}

func trackPastes(pastes []paste, old, value string, anchor int) []paste {
	if old == value {
		return pastes
	}
	start := min(anchor, commonPrefix(old, value))
	end := len(old) - commonSuffix(old[start:], value[start:])
	var kept []paste
	for _, p := range pastes {
		switch {
		case p.at+len(p.label) <= start:
			kept = append(kept, p)
		case p.at >= end:
			kept = append(kept, p.moved(len(value)-len(old)))
		}
	}
	return kept
}

func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func commonSuffix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] {
		n++
	}
	return n
}

func cleanPaste(content string) string {
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(content)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, normalized)
}

func pasteLabel(content string, taken []paste) string {
	if len(content) >= 32<<10 {
		return uniqueLabel(fmt.Sprintf("[Inline paste, %d bytes", len(content)), taken)
	}
	lines := strings.Count(content, "\n") + 1
	noun := "lines"
	if lines == 1 {
		noun = "line"
	}
	return uniqueLabel(fmt.Sprintf("[Pasted ~%d %s", lines, noun), taken)
}

func uniqueLabel(base string, taken []paste) string {
	label := base + "]"
	for n := 2; slices.ContainsFunc(taken, func(p paste) bool { return p.label == label }); n++ {
		label = fmt.Sprintf("%s #%d]", base, n)
	}
	return label
}

func (m Model) erasePaste(msg tea.KeyPressMsg) (Model, bool) {
	value, at := m.input.Value(), m.cursorOffset()
	before, after := value[:at], value[at:]
	keys := m.input.KeyMap
	head := before
	if key.Matches(msg, keys.DeleteWordBackward) {
		head = strings.TrimRightFunc(before, unicode.IsSpace)
	}
	tail := after
	if key.Matches(msg, keys.DeleteWordForward) {
		tail = strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	for _, p := range m.pastes {
		switch {
		case key.Matches(msg, keys.DeleteCharacterBackward, keys.DeleteWordBackward) && p.at+len(p.label) == len(head):
			return m.erase(tea.KeyBackspace, utf8.RuneCountInString(p.label+before[len(head):])), true
		case key.Matches(msg, keys.DeleteCharacterForward, keys.DeleteWordForward) && p.at == len(value)-len(tail):
			return m.erase(tea.KeyDelete, utf8.RuneCountInString(after[:len(after)-len(tail)]+p.label)), true
		}
	}
	return m, false
}

func (m Model) erase(code rune, count int) Model {
	for range count {
		m.input, _ = m.input.Update(tea.KeyPressMsg{Code: code})
	}
	m = m.clearRecall()
	return m.sync()
}
