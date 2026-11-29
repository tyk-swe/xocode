package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
)

type sidebarRowKind int

const (
	sidebarRowProject sidebarRowKind = iota
	sidebarRowThread
)

type sidebarRow struct {
	kind    sidebarRowKind
	project domain.Project
	thread  domain.ThreadShell
}

// sidebarModel manages the left project/thread tree, filtering, unread markers, and navigation.
type sidebarModel struct {
	theme        Theme
	width        int
	height       int
	focused      bool
	filtering    bool
	showArchived bool
	filterInput  textinput.Model

	projects       []domain.Project
	threads        []domain.ThreadShell
	archived       []domain.ThreadShell
	activeThreadID domain.ThreadID
	unread         map[domain.ThreadID]bool

	rows   []sidebarRow
	cursor int
	offset int
}

func newSidebarModel(theme Theme) sidebarModel {
	fi := textinput.New()
	fi.Placeholder = "Filter threads..."
	fi.Prompt = "/ "
	fi.CharLimit = 80
	return sidebarModel{
		theme:       theme,
		filterInput: fi,
		unread:      make(map[domain.ThreadID]bool),
	}
}

func (s *sidebarModel) SetSize(width, height int) {
	s.width = max(width, 0)
	s.height = max(height, 0)
	inner := max(s.width-6, 4)
	s.filterInput.Width = inner
}

func (s *sidebarModel) SetFocused(focused bool) {
	s.focused = focused
	if !focused && s.filtering {
		s.filtering = false
		s.filterInput.Blur()
	}
}

func (s *sidebarModel) SetData(projects []domain.Project, threads []domain.ThreadShell, archived []domain.ThreadShell) {
	s.projects = append([]domain.Project(nil), projects...)
	s.threads = append([]domain.ThreadShell(nil), threads...)
	s.archived = append([]domain.ThreadShell(nil), archived...)
	s.rebuildRows()
}

func (s *sidebarModel) UpsertThread(shell domain.ThreadShell, markUnread bool) {
	if !domain.IsListedThreadLineage(shell.Lineage) {
		return
	}
	if shell.DeletedAt != nil {
		s.RemoveThread(shell.ID)
		return
	}
	if shell.ArchivedAt != nil {
		s.threads = removeShellByID(s.threads, shell.ID)
		s.archived = upsertShell(s.archived, shell)
	} else {
		s.archived = removeShellByID(s.archived, shell.ID)
		s.threads = upsertShell(s.threads, shell)
	}
	if markUnread && shell.ID != s.activeThreadID {
		s.unread[shell.ID] = true
	}
	s.rebuildRows()
}

func (s *sidebarModel) RemoveThread(threadID domain.ThreadID) {
	s.threads = removeShellByID(s.threads, threadID)
	s.archived = removeShellByID(s.archived, threadID)
	delete(s.unread, threadID)
	s.rebuildRows()
}

func (s *sidebarModel) SetActiveThread(threadID domain.ThreadID) {
	s.activeThreadID = threadID
	delete(s.unread, threadID)
	for i, row := range s.rows {
		if row.kind == sidebarRowThread && row.thread.ID == threadID {
			s.cursor = i
			s.ensureCursorVisible()
			break
		}
	}
}

func (s *sidebarModel) SelectedThread() (domain.ThreadShell, bool) {
	if s.cursor >= 0 && s.cursor < len(s.rows) && s.rows[s.cursor].kind == sidebarRowThread {
		return s.rows[s.cursor].thread, true
	}
	return domain.ThreadShell{}, false
}

func (s *sidebarModel) FirstThread() (domain.ThreadShell, bool) {
	for _, row := range s.rows {
		if row.kind == sidebarRowThread {
			return row.thread, true
		}
	}
	return domain.ThreadShell{}, false
}

func (s *sidebarModel) StartFilter() tea.Cmd {
	s.filtering = true
	return s.filterInput.Focus()
}

func (s *sidebarModel) ClearFilter() {
	s.filtering = false
	s.filterInput.SetValue("")
	s.filterInput.Blur()
	s.rebuildRows()
}

func (s *sidebarModel) rebuildRows() {
	query := strings.ToLower(strings.TrimSpace(s.filterInput.Value()))
	var prevSelectedID domain.ThreadID
	if t, ok := s.SelectedThread(); ok {
		prevSelectedID = t.ID
	}

	sourceThreads := s.threads
	if s.showArchived {
		sourceThreads = append(append([]domain.ThreadShell(nil), s.threads...), s.archived...)
	}

	// Group listed threads by project ID.
	byProject := make(map[domain.ProjectID][]domain.ThreadShell)
	for _, th := range sourceThreads {
		if !domain.IsListedThreadLineage(th.Lineage) {
			continue
		}
		if query != "" && !matchesThreadQuery(th, query) {
			continue
		}
		byProject[th.ProjectID] = append(byProject[th.ProjectID], th)
	}
	for pid := range byProject {
		list := byProject[pid]
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].UpdatedAt.After(list[j].UpdatedAt)
		})
		byProject[pid] = list
	}

	rows := make([]sidebarRow, 0, len(s.projects)+len(sourceThreads))
	seenProjects := make(map[domain.ProjectID]bool, len(s.projects))

	for _, proj := range s.projects {
		seenProjects[proj.ID] = true
		pThreads := byProject[proj.ID]
		if query != "" && len(pThreads) == 0 && !strings.Contains(strings.ToLower(proj.Title), query) {
			continue
		}
		rows = append(rows, sidebarRow{kind: sidebarRowProject, project: proj})
		for _, th := range pThreads {
			rows = append(rows, sidebarRow{kind: sidebarRowThread, project: proj, thread: th})
		}
	}

	// Include orphan threads whose project wasn't in s.projects.
	var orphanPIDs []domain.ProjectID
	for pid := range byProject {
		if !seenProjects[pid] {
			orphanPIDs = append(orphanPIDs, pid)
		}
	}
	sort.Slice(orphanPIDs, func(i, j int) bool { return orphanPIDs[i] < orphanPIDs[j] })
	for _, pid := range orphanPIDs {
		placeholder := domain.Project{ID: pid, Title: string(pid)}
		rows = append(rows, sidebarRow{kind: sidebarRowProject, project: placeholder})
		for _, th := range byProject[pid] {
			rows = append(rows, sidebarRow{kind: sidebarRowThread, project: placeholder, thread: th})
		}
	}

	s.rows = rows

	// Restore cursor to previously selected thread, active thread, or first thread.
	targetID := prevSelectedID
	if targetID == "" {
		targetID = s.activeThreadID
	}
	s.cursor = -1
	if targetID != "" {
		for i, row := range s.rows {
			if row.kind == sidebarRowThread && row.thread.ID == targetID {
				s.cursor = i
				break
			}
		}
	}
	if s.cursor < 0 {
		for i, row := range s.rows {
			if row.kind == sidebarRowThread {
				s.cursor = i
				break
			}
		}
	}
	if s.cursor < 0 && len(s.rows) > 0 {
		s.cursor = 0
	}
	s.ensureCursorVisible()
}

func (s *sidebarModel) Move(delta int) {
	if len(s.rows) == 0 {
		return
	}
	start := s.cursor
	if start < 0 {
		start = 0
	}
	idx := start
	for step := 0; step < len(s.rows); step++ {
		idx += delta
		if idx < 0 {
			idx = 0
			break
		}
		if idx >= len(s.rows) {
			idx = len(s.rows) - 1
			break
		}
		if s.rows[idx].kind == sidebarRowThread {
			s.cursor = idx
			s.ensureCursorVisible()
			return
		}
	}
	// If no thread found in that direction, stay on current valid thread if possible.
	if s.cursor >= 0 && s.cursor < len(s.rows) && s.rows[s.cursor].kind == sidebarRowThread {
		s.ensureCursorVisible()
	}
}

func (s *sidebarModel) UpdateFilter(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	s.filterInput, cmd = s.filterInput.Update(msg)
	s.rebuildRows()
	return cmd
}

func (s *sidebarModel) visibleRowCapacity() int {
	// Account for outer border (2), title line (1), filter line (1), footer hint (1).
	capLines := s.height - 6
	if capLines < 2 {
		capLines = 2
	}
	return capLines
}

func (s *sidebarModel) ensureCursorVisible() {
	if s.cursor < 0 || len(s.rows) == 0 {
		s.offset = 0
		return
	}
	// Each thread takes ~2 lines and each project header takes 1 line.
	// Keep cursor within a conservative row window.
	maxItems := max(s.visibleRowCapacity()/2, 2)
	if s.cursor < s.offset {
		s.offset = s.cursor
	}
	if s.cursor >= s.offset+maxItems {
		s.offset = s.cursor - maxItems + 1
	}
	if s.offset < 0 {
		s.offset = 0
	}
}

func (s sidebarModel) View() string {
	if s.width <= 4 || s.height <= 4 {
		return ""
	}
	innerW := max(s.width-2, 4)
	innerH := max(s.height-2, 2)

	titleStyle := s.theme.PaneTitleDim
	if s.focused {
		titleStyle = s.theme.PaneTitle
	}
	header := titleStyle.Render(fmt.Sprintf("THREADS (%d)", len(s.threads)))
	if s.showArchived {
		header += " " + s.theme.Subtle.Render("[+arch]")
	}

	var lines []string
	lines = append(lines, truncateString(header, innerW))

	if s.filtering || s.filterInput.Value() != "" {
		lines = append(lines, s.filterInput.View())
	} else {
		lines = append(lines, s.theme.Subtle.Render("Press / to filter · n new"))
	}

	availableLines := max(innerH-len(lines)-1, 1)

	if len(s.rows) == 0 {
		lines = append(lines, s.theme.Muted.Render("No threads yet."))
		lines = append(lines, s.theme.Subtle.Render("Press Ctrl+N to start one."))
	} else {
		used := 0
		for i := s.offset; i < len(s.rows) && used < availableLines; i++ {
			row := s.rows[i]
			if row.kind == sidebarRowProject {
				projTitle := "▾ " + row.project.Title
				if projTitle == "▾ " {
					projTitle = "▾ " + string(row.project.ID)
				}
				lines = append(lines, s.theme.ProjectRow.Render(truncateString(projTitle, innerW)))
				used++
				continue
			}

			th := row.thread
			isSelected := i == s.cursor && s.focused
			isActive := th.ID == s.activeThreadID
			isUnread := s.unread[th.ID]

			prefix := "  "
			if isActive {
				prefix = "▸ "
			}
			if isUnread {
				prefix = s.theme.UnreadDot.Render("● ")
			}

			titleText := th.Title
			if strings.TrimSpace(titleText) == "" {
				titleText = string(th.ID)
			}

			titleBudget := max(innerW-4, 6)
			line1 := prefix + truncateString(titleText, titleBudget)

			rowStyle := s.theme.ThreadRow
			if isSelected {
				rowStyle = s.theme.ThreadRowFocused
			} else if isActive {
				rowStyle = s.theme.ThreadRowActive
			}
			lines = append(lines, rowStyle.Width(innerW).Render(line1))
			used++

			if used < availableLines {
				metaParts := []string{s.theme.RenderStatusPill(th)}
				if th.QueuedRunCount > 0 {
					metaParts = append(metaParts, s.theme.PillQueued.Render(fmt.Sprintf("+%dq", th.QueuedRunCount)))
				}
				if th.Branch != "" {
					metaParts = append(metaParts, s.theme.PillWorktree.Render("⎇ "+truncateString(th.Branch, 12)))
				} else if th.ProviderInstanceID != "" {
					metaParts = append(metaParts, s.theme.Subtle.Render(string(th.ProviderInstanceID)))
				}
				meta := "  " + strings.Join(metaParts, " ")
				lines = append(lines, meta)
				used++
			}
		}
	}

	// Pad or trim to innerH so borders align cleanly.
	for len(lines) < innerH {
		lines = append(lines, "")
	}
	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	body := strings.Join(lines, "\n")
	borderStyle := s.theme.Pane
	if s.focused {
		borderStyle = s.theme.PaneFocused
	}
	return borderStyle.Width(innerW).Height(innerH).Render(body)
}

func matchesThreadQuery(th domain.ThreadShell, query string) bool {
	if strings.Contains(strings.ToLower(th.Title), query) {
		return true
	}
	if strings.Contains(strings.ToLower(string(th.ID)), query) {
		return true
	}
	if strings.Contains(strings.ToLower(th.Branch), query) {
		return true
	}
	if strings.Contains(strings.ToLower(string(th.ProviderInstanceID)), query) {
		return true
	}
	if strings.Contains(strings.ToLower(th.ModelSelection.Model), query) {
		return true
	}
	return false
}

func upsertShell(list []domain.ThreadShell, shell domain.ThreadShell) []domain.ThreadShell {
	for i := range list {
		if list[i].ID == shell.ID {
			list[i] = shell
			return list
		}
	}
	return append(list, shell)
}

func removeShellByID(list []domain.ThreadShell, id domain.ThreadID) []domain.ThreadShell {
	out := make([]domain.ThreadShell, 0, len(list))
	for _, s := range list {
		if s.ID != id {
			out = append(out, s)
		}
	}
	return out
}

// Keep lipgloss referenced in case future styles expand.
var _ = lipgloss.NewStyle
