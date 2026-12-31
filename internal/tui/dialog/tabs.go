package dialog

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	tabGap  = 3
	tabHint = "tab"
	tabLess = "‹"
	tabMore = "›"

	tabMarkerWidth = 2
)

type Tab struct {
	Key   string
	Label string
}

type tabSlot struct{ from, to, tab int }

func (s Select[I]) WithTabs(tabs []Tab, preferred string) Select[I] {
	selected := s.selectedKey()
	s.tabs = tabs
	s.tab = s.resolveTab(preferred)
	return s.rebuild().reseat(selected)
}

func (s Select[I]) WithTabsAndItems(tabs []Tab, preferred string, items []Item[I]) Select[I] {
	selected, previous := s.selectedKey(), s.cursor
	s.tabs = tabs
	s.base = items
	s.search = buildSearchIndex(items)
	s = s.pruneSelected()
	s.tab = s.resolveTab(preferred)
	s = s.rebuild()
	if selected != "" {
		if s.cursor = s.rowWhere(func(item Item[I]) bool { return item.Key == selected }); s.cursor >= 0 {
			return s
		}
	}
	if s.cursor = s.nextSelectable(max(previous, 0)-1, 1); s.cursor < 0 {
		s.cursor = s.nextSelectable(len(s.rows), -1)
	}
	return s
}

func (s Select[I]) resolveTab(preferred string) string {
	for _, key := range []string{s.tab, preferred} {
		if slices.ContainsFunc(s.tabs, func(t Tab) bool { return t.Key == key }) {
			return key
		}
	}
	if len(s.tabs) == 0 {
		return ""
	}
	return s.tabs[0].Key
}

func (s Select[I]) browsingTabs() bool {
	return len(s.tabs) > 0 && strings.TrimSpace(s.input.Value()) == ""
}

func (s Select[I]) tabLines() int {
	if s.browsingTabs() {
		return 1
	}
	return 0
}

func (s Select[I]) inActiveTab(item Item[I]) bool {
	return len(s.tabs) == 0 || len(item.Tabs) == 0 || slices.Contains(item.Tabs, s.tab)
}

func (s Select[I]) cycleTab(step int) Select[I] {
	at := slices.IndexFunc(s.tabs, func(t Tab) bool { return t.Key == s.tab })
	return s.selectTab(s.tabs[(at+step+len(s.tabs))%len(s.tabs)].Key)
}

func (s Select[I]) selectTab(key string) Select[I] {
	s.tab, s.offset = key, 0
	return s.rebuild().reseat("")
}

func (s Select[I]) tabSlots(width int) []tabSlot {
	room := max(width-2*inset-len(tabHint)-tabGap, 1)
	slots := s.layoutTabs(0, room)
	if len(slots) == len(s.tabs) {
		return slots
	}
	return s.layoutTabs(tabMarkerWidth, room-2*tabMarkerWidth)
}

func (s Select[I]) layoutTabs(offset, room int) []tabSlot {
	active := max(slices.IndexFunc(s.tabs, func(t Tab) bool { return t.Key == s.tab }), 0)
	widths := make([]int, len(s.tabs))
	for i, tab := range s.tabs {
		widths[i] = lipgloss.Width(tab.Label)
	}
	span := func(from, to int) int {
		total := 0
		for i := from; i <= to; i++ {
			total += widths[i] + tabGap
		}
		return total - tabGap
	}
	first := 0
	for first < active && span(first, active) > room {
		first++
	}
	var slots []tabSlot
	used := 0
	for i := first; i < len(s.tabs); i++ {
		size := min(widths[i], room-used)
		if size <= 0 || (i > active && used+widths[i] > room) {
			break
		}
		slots = append(slots, tabSlot{from: offset + used, to: offset + used + size, tab: i})
		used += size + tabGap
	}
	return slots
}

func (s Select[I]) tabRow(width int) string {
	active, inactive := ui.Fg(s.palette.Build).Bold(true), ui.Fg(s.palette.Muted)
	slots := s.tabSlots(width)
	line, used := strings.Repeat(" ", inset), 0
	if len(slots) > 0 && slots[0].tab > 0 {
		line += inactive.Render(tabLess)
		used = lipgloss.Width(tabLess)
	}
	for _, slot := range slots {
		tab := s.tabs[slot.tab]
		style := inactive
		if tab.Key == s.tab {
			style = active
		}
		line += strings.Repeat(" ", slot.from-used) + style.Render(ui.Truncate(tab.Label, slot.to-slot.from))
		used = slot.to
	}
	if len(slots) > 0 && slots[len(slots)-1].tab < len(s.tabs)-1 {
		line += " " + inactive.Render(tabMore)
		used += tabMarkerWidth
	}
	gap := max(width-2*inset-used-len(tabHint), 1)
	return line + strings.Repeat(" ", gap) + inactive.Render(tabHint)
}

func (s Select[I]) tabAt(column, width int) (string, bool) {
	slots := s.tabSlots(width)
	if len(slots) == 0 {
		return "", false
	}
	first, last := slots[0], slots[len(slots)-1]
	switch {
	case first.tab > 0 && column >= 0 && column < first.from:
		return s.tabs[first.tab-1].Key, true
	case last.tab < len(s.tabs)-1 && column >= last.to && column < last.to+tabMarkerWidth:
		return s.tabs[last.tab+1].Key, true
	}
	for _, slot := range slots {
		if column >= slot.from && column < slot.to {
			return s.tabs[slot.tab].Key, true
		}
	}
	return "", false
}
