package composer

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

const (
	pasteSummaryLines = 3
	pasteSummaryRunes = 150
)

type paste struct {
	label string
	text  string
}

type Draft struct {
	value  string
	pastes []paste
}

func Plain(value string) Draft {
	return Draft{value: value}
}

func (d Draft) Value() string {
	return d.value
}

func (d Draft) Text() string {
	pairs := make([]string, 0, 2*len(d.pastes))
	for _, p := range d.pastes {
		pairs = append(pairs, p.label, p.text)
	}
	return strings.NewReplacer(pairs...).Replace(d.value)
}

func (d Draft) Empty() bool {
	return strings.TrimSpace(d.value) == ""
}

func (m Model) Draft() Draft {
	return Draft{value: m.input.Value(), pastes: m.pastes}
}

func (m Model) Restore(draft Draft) Model {
	m.recall, m.dismissed = -1, ""
	return m.replace(draft)
}

func (m Model) paste(content string) (Model, tea.Cmd) {
	content = cleanPaste(content)
	if strings.Count(content, "\n")+1 < pasteSummaryLines && utf8.RuneCountInString(content) <= pasteSummaryRunes {
		return m.edit(tea.PasteMsg{Content: content})
	}
	m.pastes = slices.DeleteFunc(slices.Clone(m.pastes), func(p paste) bool { return !strings.Contains(m.input.Value(), p.label) })
	label := pasteLabel(content, m.pastes)
	m.pastes = append(m.pastes, paste{label: label, text: content})
	m.input.InsertString(label)
	m.recall = -1
	return m.sync(), nil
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
	lines := strings.Count(content, "\n") + 1
	noun := "lines"
	if lines == 1 {
		noun = "line"
	}
	base := fmt.Sprintf("[Pasted ~%d %s", lines, noun)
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
		case key.Matches(msg, keys.DeleteCharacterBackward, keys.DeleteWordBackward) && strings.HasSuffix(head, p.label):
			return m.erase(tea.KeyBackspace, utf8.RuneCountInString(p.label+before[len(head):])), true
		case key.Matches(msg, keys.DeleteCharacterForward, keys.DeleteWordForward) && strings.HasPrefix(tail, p.label):
			return m.erase(tea.KeyDelete, utf8.RuneCountInString(after[:len(after)-len(tail)]+p.label)), true
		}
	}
	return m, false
}

func (m Model) erase(code rune, count int) Model {
	for range count {
		m.input, _ = m.input.Update(tea.KeyPressMsg{Code: code})
	}
	m.recall = -1
	return m.sync()
}
