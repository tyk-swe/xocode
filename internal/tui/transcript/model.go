package transcript

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/markdown"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const jumpLabel = " Jump to latest ↓ "

type Action interface{ action() }

type OpenDiff struct{ Checkpoint domain.CheckpointID }

type OpenMessage struct {
	Turn int
	Text string
}

type OpenBlock struct{ Entry Entry }

func (OpenDiff) action()    {}
func (OpenMessage) action() {}
func (OpenBlock) action()   {}

type span struct {
	start, end int
	entry      Entry
	open       bool
	focused    bool
	drawing
	shellCache *shellWrapCache
}

type Model struct {
	renderer renderer
	viewport viewport.Model
	thread   domain.ThreadID
	entries  []Entry
	cache    map[string]int
	toggled  map[string]bool
	focused  string
	openAll  bool
	spans    []span
	rows     int
	offset   int
	width    int
	sync     syncState
	find     findState
}

func New(palette ui.Palette) Model {
	view := viewport.New()
	view.MouseWheelEnabled = true
	return Model{renderer: renderer{palette: palette, md: markdown.New(palette)}, viewport: view}
}

func (m Model) SetPalette(palette ui.Palette) Model {
	m.renderer = renderer{palette: palette, md: markdown.New(palette)}
	if m.find.open {
		editing := m.find.editing
		q := m.find.query
		input := ui.NewInput(palette, "Find in thread…")
		input.SetValue(q)
		input.CursorEnd()
		if editing {
			input.Focus()
		}
		m.find.input = input
	}
	m.cache = nil
	if len(m.entries) == 0 {
		return m
	}
	return m.layout(m.atBottom())
}

func (m Model) SetSize(width, height int) Model {
	width, height = max(width, 1), max(height, 0)
	if width == m.width && height == m.viewport.Height() {
		return m
	}
	stick := m.atBottom()
	resized := width != m.width
	m.width = width
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(height)
	if resized {
		m.cache = nil
		return m.layout(stick)
	}
	if stick {
		return m.Bottom()
	}
	return m.scrollTo(m.offset)
}

func (m Model) Show(thread domain.ThreadID, entries []Entry) Model {
	switched := thread != m.thread
	stick := switched || m.atBottom()
	if switched {
		m.cache, m.toggled, m.focused = nil, nil, ""
		m.find = findState{}
	}
	m.thread, m.entries = thread, entries
	m.sync = syncState{}
	return m.layout(stick)
}

func (m Model) UpdateTail(thread domain.ThreadID, replaceLast bool, entry *Entry) (Model, bool) {
	if thread == "" || thread != m.thread || m.cache == nil || len(m.spans) != len(m.entries) {
		return m, false
	}
	if len(m.entries) == 1 && m.entries[0].Key == "empty" {
		return m, false
	}
	if replaceLast && len(m.entries) == 0 {
		return m, false
	}
	if replaceLast && entry == nil {
		if len(m.entries) <= 1 {
			return m, false
		}
		stick := m.atBottom()
		last := len(m.entries) - 1
		oldKey := m.entries[last].Key
		if idx, ok := m.cache[oldKey]; ok && idx == last {
			delete(m.cache, oldKey)
		}
		m.entries = m.entries[:last]
		m.spans = m.spans[:last]
		m.rows = m.spans[last-1].end
		if m.find.open {
			m = m.recomputeFindMatches("", 0, false)
		}
		if stick {
			return m.Bottom(), true
		}
		return m.scrollTo(m.offset), true
	}
	if !replaceLast && entry == nil {
		return m, true
	}
	if !replaceLast {
		if _, exists := m.cache[entry.Key]; exists {
			return m, false
		}
		stick := m.atBottom()
		open := m.open(entry.Key)
		focused := m.focused != "" && m.focused == entry.Key
		drawn, shellCache := m.drawBlock(entry.Block, open, focused, nil, false)
		idx := len(m.entries)
		start := 0
		if idx > 0 {
			before := m.spans[idx-1]
			start = before.end
			if !(compact(before.entry.Block, before.drawing.lines) && compact(entry.Block, drawn.lines)) {
				start++
			}
		}
		m.entries = append(m.entries, *entry)
		m.spans = append(m.spans, span{start: start, end: start + len(drawn.lines), entry: *entry, open: open, focused: focused, drawing: drawn, shellCache: shellCache})
		m.cache[entry.Key] = idx
		m.rows = m.spans[idx].end
		if m.find.open {
			m = m.recomputeFindMatches("", 0, false)
		}
		if stick {
			return m.Bottom(), true
		}
		return m.scrollTo(m.offset), true
	}

	last := len(m.entries) - 1
	prev := m.spans[last]
	if entry.Key != prev.entry.Key {
		if _, exists := m.cache[entry.Key]; exists {
			return m, false
		}
	}
	open := m.open(entry.Key)
	focused := m.focused != "" && m.focused == entry.Key
	if prev.entry.Key == entry.Key && prev.open == open && prev.focused == focused && blocksEqual(prev.entry.Block, entry.Block) {
		m.entries[last].MessageID = entry.MessageID
		m.spans[last].entry.MessageID = entry.MessageID
		return m, true
	}
	stick := m.atBottom()
	var prevForDraw *span
	if prev.entry.Key == entry.Key {
		prevForDraw = &prev
	}
	drawn, shellCache := m.drawBlock(entry.Block, open, focused, prevForDraw, true)
	start := 0
	if last > 0 {
		before := m.spans[last-1]
		start = before.end
		if !(compact(before.entry.Block, before.drawing.lines) && compact(entry.Block, drawn.lines)) {
			start++
		}
	}
	if prev.entry.Key != entry.Key {
		if idx, ok := m.cache[prev.entry.Key]; ok && idx == last {
			delete(m.cache, prev.entry.Key)
		}
		m.cache[entry.Key] = last
	}
	m.entries[last] = *entry
	m.spans[last] = span{start: start, end: start + len(drawn.lines), entry: *entry, open: open, focused: focused, drawing: drawn, shellCache: shellCache}
	m.rows = m.spans[last].end
	if m.find.open {
		m = m.recomputeFindMatches("", 0, false)
	}
	if stick {
		return m.Bottom(), true
	}
	return m.scrollTo(m.offset), true
}

func (m Model) Clear() Model { return m.Show("", nil) }

func (m Model) ToggleAll() Model {
	m.openAll, m.toggled = !m.openAll, nil
	return m.layout(m.atBottom())
}

func (m Model) visibleExpandableKeys() []string {
	ch := m.contentHeight()
	if ch <= 0 || len(m.spans) == 0 {
		return nil
	}
	end := m.offset + ch
	var keys []string
	for _, s := range m.spans[m.firstSpan(m.offset):] {
		if s.start >= end {
			break
		}
		if s.expandable {
			keys = append(keys, s.entry.Key)
		}
	}
	return keys
}

func (m Model) expandableKeys() []string {
	var keys []string
	for _, s := range m.spans {
		if s.expandable {
			keys = append(keys, s.entry.Key)
		}
	}
	return keys
}

func (m Model) FocusedEntry() (Entry, bool) {
	if m.focused != "" {
		if idx, ok := m.cache[m.focused]; ok && idx < len(m.spans) {
			return m.spans[idx].entry, true
		}
	}
	keys := m.visibleExpandableKeys()
	if len(keys) == 0 {
		keys = m.expandableKeys()
	}
	if len(keys) == 0 {
		return Entry{}, false
	}
	target := keys[len(keys)-1]
	if idx, ok := m.cache[target]; ok && idx < len(m.spans) {
		return m.spans[idx].entry, true
	}
	return Entry{}, false
}

func (m Model) FocusExpandable(delta int) Model {
	keys := m.expandableKeys()
	if len(keys) == 0 {
		if m.focused == "" {
			return m
		}
		m.focused = ""
		return m.layout(m.atBottom())
	}
	idx := slices.Index(keys, m.focused)
	switch {
	case idx >= 0:
		next := (idx + delta) % len(keys)
		if next < 0 {
			next += len(keys)
		}
		m.focused = keys[next]
	case delta < 0:
		m.focused = keys[len(keys)-1]
	default:
		m.focused = keys[0]
	}
	m = m.layout(false)
	return m.scrollSpanIntoView(m.focused, false)
}

func (m Model) ToggleFocused() Model {
	if m.focused != "" {
		if idx, ok := m.cache[m.focused]; ok && idx < len(m.spans) && m.spans[idx].expandable {
			return m.toggleKey(m.focused)
		}
	}
	keys := m.visibleExpandableKeys()
	if len(keys) == 0 {
		keys = m.expandableKeys()
	}
	if len(keys) == 0 {
		return m
	}
	target := keys[len(keys)-1]
	m.focused = target
	return m.toggleKey(target)
}

func (m Model) toggleKey(key string) Model {
	toggled := maps.Clone(m.toggled)
	if toggled == nil {
		toggled = make(map[string]bool, 1)
	}
	opening := !m.open(key)
	toggled[key] = opening
	m.toggled = toggled
	m = m.layout(false)
	if opening {
		return m.scrollSpanIntoView(key, true)
	}
	return m
}

func (m Model) scrollSpanIntoView(key string, revealBody bool) Model {
	idx, ok := m.cache[key]
	if !ok || idx >= len(m.spans) {
		return m
	}
	h := m.viewport.Height()
	if h <= 0 {
		return m
	}
	s := m.spans[idx]
	if s.start < m.offset {
		return m.scrollTo(s.start)
	}
	if !revealBody {
		if s.start >= m.offset+m.contentHeight() {
			return m.scrollTo(s.start - max(h-2, 0))
		}
		return m
	}
	if s.end <= m.offset+m.contentHeight() {
		return m
	}
	visibleRows := h
	if s.end < m.rows {
		visibleRows = max(h-1, 1)
	}
	target := min(s.start, s.end-visibleRows)
	if target > m.offset {
		return m.scrollTo(target)
	}
	return m
}

func BlockText(block Block) (title, label, text string, ok bool) {
	switch block := block.(type) {
	case Reply:
		return "Reply", "Reply", ui.SanitizeText(block.Text), true
	case Tool:
		return cmp.Or(ui.Sanitize(block.Call.Label), "Tool output"), "Tool", ui.SanitizeText(block.Call.Output), true
	case Shell:
		var parts []string
		if cmd := strings.TrimSpace(ui.SanitizeText(block.Command)); cmd != "" {
			parts = append(parts, "$ "+cmd)
		}
		if out := ui.SanitizeText(block.Output); out != "" {
			parts = append(parts, out)
		}
		if block.ExitCode != 0 {
			parts = append(parts, fmt.Sprintf("exit %d", block.ExitCode))
		}
		title := "Shell output"
		if cmd := strings.TrimSpace(ui.Sanitize(block.Command)); cmd != "" {
			title = "$ " + cmd
		}
		return title, "Shell", strings.Join(parts, "\n"), true
	case Edit:
		subject := "files"
		switch {
		case len(block.Paths) == 1:
			subject = block.Paths[0]
		case len(block.Paths) > 1:
			subject = fmt.Sprintf("%d files", len(block.Paths))
		}
		title := strings.TrimSpace(ui.Sanitize(cmp.Or(block.Verb, "Edit") + " " + subject))
		return title, "Edit", editBlockText(block), true
	case Thought:
		return cmp.Or(ui.Sanitize(block.Title), "Thought"), "Thought", ui.SanitizeText(block.Text), true
	case Subagent:
		title := ui.Sanitize(block.Title)
		if block.Status != "" {
			title = cmp.Or(title, "Subagent") + " · " + ui.Sanitize(block.Status)
		}
		return cmp.Or(title, "Subagent"), "Subagent", ui.SanitizeText(block.Body), true
	case Plan:
		return cmp.Or(ui.Sanitize(block.Title), "Plan"), "Plan", ui.SanitizeText(block.Markdown), true
	case Notice:
		return cmp.Or(ui.Sanitize(block.Text), "Notice"), "Notice", cmp.Or(ui.SanitizeText(block.Body), ui.SanitizeText(block.Text)), true
	case Explored:
		return "Explored", "Explored", exploredBlockText(block), true
	case Failure:
		return "Error", "Error", strings.TrimSpace(ui.SanitizeText(block.Message) + "\n" + block.ResetLine()), true
	default:
		return "", "", "", false
	}
}

func editBlockText(edit Edit) string {
	var parts []string
	if patch := strings.TrimRight(ui.SanitizeText(edit.Patch), "\n"); patch != "" {
		parts = append(parts, patch)
	} else if len(edit.Edits) > 0 {
		for _, e := range edit.Edits {
			var b strings.Builder
			if len(edit.Edits) > 1 && e.Path != "" {
				b.WriteString(ui.Sanitize(e.Path))
				b.WriteByte('\n')
			}
			if oldText := strings.TrimRight(ui.SanitizeText(e.Old), "\n"); oldText != "" {
				for _, line := range strings.Split(oldText, "\n") {
					b.WriteString("- ")
					b.WriteString(line)
					b.WriteByte('\n')
				}
			}
			if newText := strings.TrimRight(ui.SanitizeText(e.New), "\n"); newText != "" {
				for _, line := range strings.Split(newText, "\n") {
					b.WriteString("+ ")
					b.WriteString(line)
					b.WriteByte('\n')
				}
			}
			if s := strings.TrimRight(b.String(), "\n"); s != "" {
				parts = append(parts, s)
			}
		}
	} else if len(edit.Paths) > 0 {
		parts = append(parts, ui.SanitizeText(strings.Join(edit.Paths, "\n")))
	}
	if problem := ui.SanitizeText(edit.Problem); problem != "" {
		parts = append(parts, "Error: "+problem)
	}
	return strings.Join(parts, "\n\n")
}

func exploredBlockText(group Explored) string {
	var parts []string
	for _, call := range group.Calls {
		label := ui.Sanitize(call.Label)
		out := ui.SanitizeText(call.Output)
		switch {
		case label != "" && out != "":
			parts = append(parts, label+"\n"+out)
		case label != "":
			parts = append(parts, label)
		case out != "":
			parts = append(parts, out)
		}
	}
	return strings.Join(parts, "\n\n")
}

func (m Model) open(key string) bool {
	if open, ok := m.toggled[key]; ok {
		return open
	}
	return m.openAll
}

func compact(block Block, lines []string) bool {
	switch block.(type) {
	case Thought, Tool, Explored, Subagent:
		return len(lines) == 1
	default:
		return false
	}
}

func (m Model) drawBlock(block Block, open, focused bool, prev *span, allowIncremental bool) (drawing, *shellWrapCache) {
	shell, ok := block.(Shell)
	if !ok {
		return m.renderer.draw(block, m.width, open, focused), nil
	}
	if prev != nil && prev.shellCache != nil && prev.shellCache.width == m.width {
		if prevShell, okPrev := prev.entry.Block.(Shell); okPrev {
			switch {
			case prevShell.Output == shell.Output:
				return m.renderer.shellWithCache(shell, m.width, open, focused, prev.shellCache), prev.shellCache
			case allowIncremental:
				cache := updateShellWrapCache(prev.shellCache, prevShell.Output, shell.Output, m.width)
				return m.renderer.shellWithCache(shell, m.width, open, focused, &cache), &cache
			}
		}
	}
	cache := buildShellWrapCache(shell.Output, m.width)
	return m.renderer.shellWithCache(shell, m.width, open, focused, &cache), &cache
}

func (m Model) layout(stick bool) Model {
	m = m.layoutSpans(stick)
	if m.find.open {
		m = m.recomputeFindMatches("", 0, false)
	}
	if stick {
		return m.Bottom()
	}
	return m.scrollTo(m.offset)
}

func (m Model) layoutSpans(stick bool) Model {
	_ = stick
	cache := make(map[string]int, len(m.entries))
	spans := make([]span, len(m.entries))
	rows := 0
	previousCompact := false
	for i, entry := range m.entries {
		open := m.open(entry.Key)
		focused := m.focused != "" && m.focused == entry.Key
		var drawn drawing
		var shellCache *shellWrapCache
		if prev, ok := m.cache[entry.Key]; ok {
			prevSpan := &m.spans[prev]
			if prevSpan.open == open && prevSpan.focused == focused && blocksEqual(prevSpan.entry.Block, entry.Block) {
				drawn = prevSpan.drawing
				shellCache = prevSpan.shellCache
			} else {
				drawn, shellCache = m.drawBlock(entry.Block, open, focused, prevSpan, false)
			}
		} else {
			drawn, shellCache = m.drawBlock(entry.Block, open, focused, nil, false)
		}
		cache[entry.Key] = i
		isCompact := compact(entry.Block, drawn.lines)
		if i > 0 && !(previousCompact && isCompact) {
			rows++
		}
		spans[i] = span{start: rows, end: rows + len(drawn.lines), entry: entry, open: open, focused: focused, drawing: drawn, shellCache: shellCache}
		rows += len(drawn.lines)
		previousCompact = isCompact
	}
	m.cache, m.spans, m.rows = cache, spans, rows
	return m
}

func (m Model) firstSpan(line int) int {
	return sort.Search(len(m.spans), func(i int) bool { return m.spans[i].end > line })
}

func (m Model) Click(row int) (Model, Action) {
	return m.ClickAt(-1, row)
}

func (m Model) ClickAt(col, row int) (Model, Action) {
	if m.findBarHeight() > 0 && row == 0 {
		if col >= 0 {
			return m.handleFindBarClick(col), nil
		}
		return m, nil
	}
	if row == m.viewport.Height()-1 && !m.atBottom() {
		return m.Bottom(), nil
	}
	bodyRow := row - m.findBarHeight()
	if bodyRow < 0 {
		return m, nil
	}
	line := m.offset + bodyRow
	i := m.firstSpan(line)
	if i == len(m.spans) || line < m.spans[i].start {
		return m, nil
	}
	target := m.spans[i]
	if slices.Contains(target.truncatedRows, line-target.start) {
		return m, OpenBlock{Entry: target.entry}
	}
	switch block := target.entry.Block.(type) {
	case User:
		if block.Turn == 0 {
			return m, nil
		}
		return m, OpenMessage{Turn: block.Turn, Text: block.Text}
	case TurnEnd:
		if block.Checkpoint == "" {
			return m, nil
		}
		return m, OpenDiff{Checkpoint: block.Checkpoint}
	}
	if !target.expandable {
		return m, nil
	}
	return m.toggleKey(target.entry.Key), nil
}

func (m Model) Scroll(msg tea.Msg) (Model, tea.Cmd) {
	if wheel, ok := msg.(tea.MouseWheelMsg); ok && !wheel.Mod.Contains(tea.ModShift) {
		switch wheel.Button {
		case tea.MouseWheelDown:
			return m.LineDown(m.viewport.MouseWheelDelta), nil
		case tea.MouseWheelUp:
			return m.LineUp(m.viewport.MouseWheelDelta), nil
		}
	}
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m Model) bodyHeight() int {
	return max(m.viewport.Height()-m.findBarHeight(), 0)
}

func (m Model) contentHeight() int {
	height := m.bodyHeight()
	if !m.atBottom() {
		return max(height-1, 0)
	}
	return height
}

func (m Model) scrollTo(offset int) Model {
	bodyH := m.bodyHeight()
	m.offset = max(0, min(offset, m.rows-bodyH))
	visible := m.contentHeight()
	lines := make([]string, min(max(m.rows-m.offset, 0), visible))
	first := m.firstSpan(m.offset)
	for i := first; i < len(m.spans); i++ {
		block := m.spans[i]
		if block.start >= m.offset+visible {
			break
		}
		start := max(block.start, m.offset)
		end := min(block.end, m.offset+visible)
		for r := start; r < end; r++ {
			lineInSpan := r - block.start
			line := block.lines[lineInSpan]
			if m.find.open && len(m.find.matches) > 0 {
				if ranges := m.lineMatchesFor(i, lineInSpan); len(ranges) > 0 {
					line = highlightANSILine(line, ranges, m.renderer.palette)
				}
			}
			lines[r-m.offset] = line
		}
	}
	if m.findBarHeight() > 0 {
		lines = append([]string{""}, lines...)
	}
	m.viewport.SetContentLines(lines)
	return m
}

func (m Model) atBottom() bool       { return m.offset+m.bodyHeight() >= m.rows }
func (m Model) PageUp() Model        { return m.LineUp(max(m.bodyHeight()-1, 1)) }
func (m Model) PageDown() Model      { return m.LineDown(max(m.bodyHeight()-1, 1)) }
func (m Model) HalfPageUp() Model    { return m.LineUp(m.bodyHeight() / 2) }
func (m Model) HalfPageDown() Model  { return m.LineDown(m.bodyHeight() / 2) }
func (m Model) LineUp(n int) Model   { return m.scrollTo(m.offset - n) }
func (m Model) LineDown(n int) Model { return m.scrollTo(m.offset + n) }
func (m Model) Top() Model           { return m.scrollTo(0) }
func (m Model) Bottom() Model        { return m.scrollTo(m.rows) }

func (m Model) View(frame int) string {
	if m.viewport.Height() == 0 {
		return ""
	}
	view := strings.ReplaceAll(m.viewport.View(), ui.SpinnerSlot, ui.SpinnerFrame(frame))
	if !m.find.open && m.atBottom() {
		return view
	}
	rows := strings.Split(view, "\n")
	if m.find.open && len(rows) > 0 {
		rows[0] = m.renderFindBar()
	}
	if !m.atBottom() && len(rows) > m.findBarHeight() {
		label := lipgloss.NewStyle().Foreground(m.renderer.palette.Text).Background(m.renderer.palette.Element).Render(ansi.Truncate(jumpLabel, m.width, ""))
		rows[len(rows)-1] = strings.Repeat(" ", max(m.width-ansi.StringWidth(label), 0)/2) + label
	}
	return strings.Join(rows, "\n")
}

func (m Model) StepTurn(delta int) Model {
	if delta < 0 {
		for i := len(m.spans) - 1; i >= 0; i-- {
			if _, ok := m.spans[i].entry.Block.(User); ok && m.spans[i].start < m.offset {
				return m.scrollTo(m.spans[i].start)
			}
		}
		return m
	}
	for _, s := range m.spans {
		if _, ok := s.entry.Block.(User); ok && s.start > m.offset {
			return m.scrollTo(s.start)
		}
	}
	return m
}

func (m Model) Jump(id domain.MessageID) Model {
	for _, s := range m.spans {
		if s.entry.MessageID != nil && *s.entry.MessageID == id {
			return m.scrollTo(s.start)
		}
	}
	return m
}
