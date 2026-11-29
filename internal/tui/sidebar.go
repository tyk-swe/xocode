package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/domain"
)

type sidebarRowKind int

const (
	sidebarRowSection sidebarRowKind = iota
	sidebarRowProject
	sidebarRowThread
	sidebarRowSettledShelf
)

type sidebarRow struct {
	kind         sidebarRowKind
	sectionTitle string
	settledCount int
	project      domain.Project
	thread       domain.ThreadShell
}

type sidebarRowHit struct {
	rowIdx    int
	startLine int
	endLine   int
}

type sidebarModel struct {
	theme          Theme
	width          int
	height         int
	focused        bool
	filtering      bool
	showArchived   bool
	showSettled    bool
	groupByProject bool
	filterInput    textinput.Model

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
	s.filterInput.Width = max(s.width-6, 4)
	s.ensureCursorVisible()
}

func (s *sidebarModel) SetFocused(focused bool) {
	s.focused = focused
	if !focused && s.filtering {
		s.filtering = false
		s.filterInput.Blur()
	}
}

func (s *sidebarModel) ToggleGrouping() bool {
	s.groupByProject = !s.groupByProject
	s.rebuildRows()
	return s.groupByProject
}

func (s *sidebarModel) ToggleSettledShelf() bool {
	s.showSettled = !s.showSettled
	s.rebuildRows()
	return s.showSettled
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

func (s *sidebarModel) SelectedRow() (sidebarRow, bool) {
	if s.cursor >= 0 && s.cursor < len(s.rows) {
		return s.rows[s.cursor], true
	}
	return sidebarRow{}, false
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

func (s *sidebarModel) projectLookup() map[domain.ProjectID]domain.Project {
	out := make(map[domain.ProjectID]domain.Project, len(s.projects))
	for _, p := range s.projects {
		out[p.ID] = p
	}
	return out
}

func (s *sidebarModel) projectFor(id domain.ProjectID, lookup map[domain.ProjectID]domain.Project) domain.Project {
	if p, ok := lookup[id]; ok {
		return p
	}
	return domain.Project{ID: id, Title: string(id)}
}

func isWorkingInboxThread(th domain.ThreadShell) bool {
	if th.PendingRuntimeRequest != nil {
		return false
	}
	if th.ActiveRunID != nil {
		return true
	}
	switch th.Status {
	case domain.ShellStatusRunning, domain.ShellStatusStarting, domain.ShellStatusPreparing, domain.ShellStatusWaiting:
		return true
	default:
		return false
	}
}

func isSelectableSidebarRow(kind sidebarRowKind) bool {
	return kind == sidebarRowThread || kind == sidebarRowSettledShelf
}

func (s *sidebarModel) rebuildRows() {
	query := strings.ToLower(strings.TrimSpace(s.filterInput.Value()))
	var prevSelectedID domain.ThreadID
	wasOnSettledShelf := false
	if row, ok := s.SelectedRow(); ok {
		if row.kind == sidebarRowThread {
			prevSelectedID = row.thread.ID
		} else if row.kind == sidebarRowSettledShelf {
			wasOnSettledShelf = true
		}
	}

	lookup := s.projectLookup()
	if s.groupByProject {
		s.rows = s.buildProjectRows(query, lookup)
	} else {
		s.rows = s.buildInboxRows(query, lookup)
	}

	s.cursor = -1
	if wasOnSettledShelf {
		for i, row := range s.rows {
			if row.kind == sidebarRowSettledShelf {
				s.cursor = i
				break
			}
		}
	}
	targetID := prevSelectedID
	if targetID == "" {
		targetID = s.activeThreadID
	}
	if s.cursor < 0 && targetID != "" {
		for i, row := range s.rows {
			if row.kind == sidebarRowThread && row.thread.ID == targetID {
				s.cursor = i
				break
			}
		}
	}
	if s.cursor < 0 {
		for i, row := range s.rows {
			if isSelectableSidebarRow(row.kind) {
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

func (s *sidebarModel) buildInboxRows(query string, lookup map[domain.ProjectID]domain.Project) []sidebarRow {
	var pinned, active, working, settled, archived []domain.ThreadShell

	for _, th := range s.threads {
		if !domain.IsListedThreadLineage(th.Lineage) {
			continue
		}
		proj := s.projectFor(th.ProjectID, lookup)
		if query != "" && !matchesThreadQuery(th, proj.Title, query) {
			continue
		}
		switch {
		case th.Settled:
			settled = append(settled, th)
		case th.Pinned:
			pinned = append(pinned, th)
		case isWorkingInboxThread(th):
			working = append(working, th)
		default:
			active = append(active, th)
		}
	}

	if s.showArchived {
		for _, th := range s.archived {
			if !domain.IsListedThreadLineage(th.Lineage) {
				continue
			}
			proj := s.projectFor(th.ProjectID, lookup)
			if query != "" && !matchesThreadQuery(th, proj.Title, query) {
				continue
			}
			archived = append(archived, th)
		}
	}

	sortByPinned := func(list []domain.ThreadShell) {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].PinnedAt != nil && list[j].PinnedAt != nil && !list[i].PinnedAt.Equal(*list[j].PinnedAt) {
				return list[i].PinnedAt.After(*list[j].PinnedAt)
			}
			return list[i].UpdatedAt.After(list[j].UpdatedAt)
		})
	}
	sortByUpdated := func(list []domain.ThreadShell) {
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].UpdatedAt.After(list[j].UpdatedAt)
		})
	}

	sortByPinned(pinned)
	sortByUpdated(active)
	sortByUpdated(working)
	sortByUpdated(settled)
	sortByUpdated(archived)

	rows := make([]sidebarRow, 0, len(pinned)+len(active)+len(working)+len(settled)+len(archived)+6)
	appendSection := func(title string, list []domain.ThreadShell) {
		if len(list) == 0 {
			return
		}
		rows = append(rows, sidebarRow{kind: sidebarRowSection, sectionTitle: title})
		for _, th := range list {
			rows = append(rows, sidebarRow{
				kind:    sidebarRowThread,
				project: s.projectFor(th.ProjectID, lookup),
				thread:  th,
			})
		}
	}

	appendSection("PINNED", pinned)
	appendSection("ACTIVE", active)
	appendSection("WORKING", working)

	if len(settled) > 0 {
		rows = append(rows, sidebarRow{
			kind:         sidebarRowSettledShelf,
			settledCount: len(settled),
		})
		if s.showSettled || query != "" {
			for _, th := range settled {
				rows = append(rows, sidebarRow{
					kind:    sidebarRowThread,
					project: s.projectFor(th.ProjectID, lookup),
					thread:  th,
				})
			}
		}
	}

	if len(archived) > 0 {
		appendSection("ARCHIVED", archived)
	}
	return rows
}

func (s *sidebarModel) buildProjectRows(query string, lookup map[domain.ProjectID]domain.Project) []sidebarRow {
	sourceThreads := append([]domain.ThreadShell(nil), s.threads...)
	if s.showArchived {
		sourceThreads = append(sourceThreads, s.archived...)
	}

	byProject := make(map[domain.ProjectID][]domain.ThreadShell)
	for _, th := range sourceThreads {
		if !domain.IsListedThreadLineage(th.Lineage) {
			continue
		}
		proj := s.projectFor(th.ProjectID, lookup)
		if query != "" && !matchesThreadQuery(th, proj.Title, query) {
			continue
		}
		byProject[th.ProjectID] = append(byProject[th.ProjectID], th)
	}
	for pid := range byProject {
		list := byProject[pid]
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].Pinned != list[j].Pinned {
				return list[i].Pinned
			}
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
	return rows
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
		if isSelectableSidebarRow(s.rows[idx].kind) {
			s.cursor = idx
			s.ensureCursorVisible()
			return
		}
	}
	if s.cursor >= 0 && s.cursor < len(s.rows) && isSelectableSidebarRow(s.rows[s.cursor].kind) {
		s.ensureCursorVisible()
	}
}

func (s *sidebarModel) Scroll(delta int) {
	if len(s.rows) == 0 {
		return
	}
	s.offset = clampInt(s.offset+delta, 0, max(len(s.rows)-1, 0))
}

func (s *sidebarModel) UpdateFilter(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	s.filterInput, cmd = s.filterInput.Update(msg)
	s.rebuildRows()
	return cmd
}

func (s *sidebarModel) cardHeight() int {
	if s.height < 22 {
		return 2
	}
	return 3
}

func (s *sidebarModel) rowHeight(row sidebarRow) int {
	if row.kind == sidebarRowThread {
		return s.cardHeight()
	}
	return 1
}

func (s *sidebarModel) visibleLineBudget() int {
	// Outer border (2) + header line (1) + filter/action line (1).
	return max(s.height-4, 2)
}

func (s *sidebarModel) ensureCursorVisible() {
	if s.cursor < 0 || len(s.rows) == 0 {
		s.offset = 0
		return
	}
	if s.cursor < s.offset {
		s.offset = s.cursor
	}
	budget := s.visibleLineBudget()
	for s.offset < s.cursor {
		used := 0
		for i := s.offset; i <= s.cursor && i < len(s.rows); i++ {
			used += s.rowHeight(s.rows[i])
		}
		if used <= budget {
			break
		}
		s.offset++
	}
	if s.offset < 0 {
		s.offset = 0
	}
}

func (s sidebarModel) RowAtRelativeY(relY int) (sidebarRow, int, bool) {
	_, hits := s.renderLinesWithHits()
	// Account for top border (1 line).
	contentY := relY - 1
	for _, h := range hits {
		if contentY >= h.startLine && contentY <= h.endLine && h.rowIdx >= 0 && h.rowIdx < len(s.rows) {
			return s.rows[h.rowIdx], h.rowIdx, true
		}
	}
	return sidebarRow{}, -1, false
}

func (s sidebarModel) View() string {
	if s.width <= 4 || s.height <= 4 {
		return ""
	}
	innerW := max(s.width-2, 4)
	innerH := max(s.height-2, 2)

	lines, _ := s.renderLinesWithHits()
	for len(lines) < innerH {
		lines = append(lines, "")
	}
	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	clipped := make([]string, len(lines))
	for i, l := range lines {
		clipped[i] = truncateString(l, innerW)
	}

	borderStyle := s.theme.Pane
	if s.focused {
		borderStyle = s.theme.PaneFocused
	}
	rendered := borderStyle.Width(innerW).Height(innerH).Render(strings.Join(clipped, "\n"))
	return clipLinesToWidth(rendered, s.width)
}

func (s sidebarModel) renderLinesWithHits() ([]string, []sidebarRowHit) {
	if s.width <= 4 || s.height <= 4 {
		return nil, nil
	}
	innerW := max(s.width-2, 4)
	innerH := max(s.height-2, 2)

	titleStyle := s.theme.PaneTitleDim
	if s.focused {
		titleStyle = s.theme.PaneTitle
	}
	modeTag := "INBOX"
	if s.groupByProject {
		modeTag = "PROJECTS"
	}
	leftHeader := titleStyle.Render(fmt.Sprintf("%s (%d)", modeTag, len(s.threads)))
	var rightParts []string
	if s.showArchived {
		rightParts = append(rightParts, s.theme.Subtle.Render("+arch"))
	}
	rightHeader := strings.Join(rightParts, " ")

	lines := make([]string, 0, innerH)
	lines = append(lines, alignLeftRight(leftHeader, rightHeader, innerW))

	if s.filtering || s.filterInput.Value() != "" {
		lines = append(lines, truncateString(s.filterInput.View(), innerW))
	} else {
		lines = append(lines, s.theme.Subtle.Render(truncateString("/ filter · n new · g view", innerW)))
	}

	availableLines := max(innerH-len(lines), 1)
	var hits []sidebarRowHit

	if len(s.rows) == 0 {
		lines = append(lines, s.theme.Muted.Render(truncateString("No threads yet.", innerW)))
		if len(lines) < innerH {
			lines = append(lines, s.theme.Subtle.Render(truncateString("Type below or press n.", innerW)))
		}
		return lines, hits
	}

	used := 0
	cardLinesCount := s.cardHeight()
	for i := s.offset; i < len(s.rows) && used < availableLines; i++ {
		row := s.rows[i]
		startLine := len(lines)
		switch row.kind {
		case sidebarRowSection:
			lines = append(lines, s.theme.InboxSectionHeader.Render(truncateString(row.sectionTitle, innerW)))
			used++
		case sidebarRowProject:
			projTitle := "▾ " + row.project.Title
			if projTitle == "▾ " {
				projTitle = "▾ " + string(row.project.ID)
			}
			lines = append(lines, s.theme.ProjectRow.Render(truncateString(projTitle, innerW)))
			used++
		case sidebarRowSettledShelf:
			caret := "▸"
			if s.showSettled || strings.TrimSpace(s.filterInput.Value()) != "" {
				caret = "▾"
			}
			label := fmt.Sprintf("%s Settled (%d)", caret, row.settledCount)
			isSelected := i == s.cursor && s.focused
			if isSelected {
				lines = append(lines, s.theme.ThreadRowFocused.Width(innerW).Render(truncateString(label, max(innerW-2, 4))))
			} else {
				lines = append(lines, s.theme.InboxSectionHeader.Render(truncateString(label, innerW)))
			}
			used++
			hits = append(hits, sidebarRowHit{rowIdx: i, startLine: startLine, endLine: len(lines) - 1})
		case sidebarRowThread:
			remaining := availableLines - used
			if remaining <= 0 {
				break
			}
			take := min(cardLinesCount, remaining)
			card := s.renderThreadCard(row, i == s.cursor && s.focused, innerW, take)
			lines = append(lines, card...)
			used += len(card)
			hits = append(hits, sidebarRowHit{rowIdx: i, startLine: startLine, endLine: len(lines) - 1})
		}
	}

	return lines, hits
}

func (s sidebarModel) renderThreadCard(row sidebarRow, isSelected bool, innerW int, maxLines int) []string {
	th := row.thread
	isActive := th.ID == s.activeThreadID
	isUnread := s.unread[th.ID] || th.HasUnseenCompletion || th.HasUnseenFailure

	cardStyle := s.theme.InboxCard
	contentW := max(innerW-2, 4)
	if isSelected {
		cardStyle = s.theme.InboxCardSelected
		contentW = max(innerW-3, 4)
	} else if isActive {
		cardStyle = s.theme.InboxCardActive
		contentW = max(innerW-3, 4)
	}

	projName := strings.TrimSpace(row.project.Title)
	if projName == "" {
		projName = string(row.project.ID)
	}
	if projName == "" {
		projName = "workspace"
	}
	left1 := s.theme.Muted.Render(truncateString(projName, max(contentW/2, 6)))
	if th.Pinned {
		left1 = s.theme.Bold.Foreground(s.theme.Warning).Render("★ ") + left1
	} else if isUnread {
		left1 = s.theme.UnreadDot.Render("● ") + left1
	}

	right1 := s.renderInboxCardRight(th)
	line1 := alignLeftRight(left1, right1, contentW)

	titleText := strings.TrimSpace(th.Title)
	if titleText == "" {
		titleText = string(th.ID)
	}
	titleStyle := s.theme.Muted
	if isSelected || isActive || isUnread {
		titleStyle = s.theme.Bold
	}
	line2 := titleStyle.Render(truncateString(titleText, contentW))

	cardLines := []string{line1}
	if maxLines >= 2 {
		cardLines = append(cardLines, line2)
	}
	if maxLines >= 3 {
		left3 := s.theme.InboxMetaLine.Render("local")
		if th.Branch != "" {
			left3 = s.theme.InboxMetaLine.Foreground(s.theme.Accent).Render("⎇ " + truncateString(th.Branch, max(contentW/2, 8)))
		}
		var right3Parts []string
		if th.QueuedRunCount > 0 {
			right3Parts = append(right3Parts, s.theme.PillQueued.Padding(0, 0).Render(fmt.Sprintf("+%dq", th.QueuedRunCount)))
		}
		if th.ProviderInstanceID != "" {
			right3Parts = append(right3Parts, s.theme.InboxMetaLine.Render(string(th.ProviderInstanceID)))
		}
		line3 := alignLeftRight(left3, strings.Join(right3Parts, " "), contentW)
		cardLines = append(cardLines, line3)
	}

	rendered := cardStyle.Width(innerW).Render(strings.Join(cardLines, "\n"))
	out := strings.Split(rendered, "\n")
	if len(out) > maxLines {
		out = out[:maxLines]
	}
	for i := range out {
		out[i] = truncateString(out[i], innerW)
	}
	return out
}

func (s sidebarModel) renderInboxCardRight(th domain.ThreadShell) string {
	switch th.StatusPill() {
	case domain.StatusPillApproval:
		return s.theme.PillApproval.Render("Approval")
	case domain.StatusPillInput:
		return s.theme.PillInput.Render("Input")
	case domain.StatusPillWorking:
		return s.theme.PillWorking.Render("Working")
	case domain.StatusPillFailed:
		return s.theme.PillFailed.Render("Failed")
	case domain.StatusPillPlanReady:
		return s.theme.PillPlanReady.Render("Plan Ready")
	case domain.StatusPillDone:
		return s.theme.PillDone.Render("Done")
	}
	if th.ArchivedAt != nil {
		return s.theme.PillSettled.Render("Arch")
	}
	if th.Settled {
		return s.theme.PillSettled.Render("Settled")
	}
	return s.theme.InboxTimestamp.Render(formatRelativeTime(th.UpdatedAt))
}

func formatRelativeTime(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	d := time.Since(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func matchesThreadQuery(th domain.ThreadShell, projectTitle string, query string) bool {
	if strings.Contains(strings.ToLower(th.Title), query) {
		return true
	}
	if strings.Contains(strings.ToLower(projectTitle), query) {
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
