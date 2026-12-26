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
	at       int
	label    string
	text     string
	file     string
	storedID string
	redacted bool
}

type RedactedSegment struct {
	Text     string
	Redacted bool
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
		pastes = append(pastes, paste{at: at, label: p.label, file: p.file, storedID: p.storedID, redacted: p.redacted})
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
			at:       len(out),
			label:    p.label,
			text:     p.text,
			file:     p.file,
			storedID: p.storedID,
			redacted: p.redacted,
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

func (m Model) InsertRedacted(segments []RedactedSegment) Model {
	for _, seg := range segments {
		if seg.Text == "" {
			continue
		}
		if seg.Redacted {
			m = m.insertPaste(paste{label: seg.Text, redacted: true})
			continue
		}
		m.input.InsertString(seg.Text)
		m = m.clearRecall()
		m = m.sync()
	}
	return m
}

func (m Model) UndoRedactedPaste(before Draft, at int, raw string) (Model, tea.Cmd) {
	m = m.Restore(before)
	if at >= 0 && at < len(before.value) {
		for range utf8.RuneCountInString(before.value[at:]) {
			m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
		}
		m = m.sync()
	}
	return m.paste(raw)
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
	m.pastes = append(slices.Clip(m.pastes), paste{at: at, label: inserted, text: added.text, file: added.file, redacted: added.redacted})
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
