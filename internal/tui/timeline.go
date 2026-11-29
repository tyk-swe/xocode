package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/aymanbagabas/go-udiff"

	"github.com/tyk-swe/xocode/internal/domain"
)

type timelineEntryKind int

const (
	timelineEntryWorkGroup timelineEntryKind = iota
	timelineEntryTurnDiff
	timelineEntryPlan
)

type timelineEntry struct {
	kind         timelineEntryKind
	itemID       domain.TurnItemID
	checkpointID domain.CheckpointID
	planKey      string
	lineOffset   int
	lines        int
}

type timelineModel struct {
	theme  *Theme
	width  int
	height int

	viewport       viewport.Model
	spinner        spinner.Model
	projection     *domain.ThreadProjection
	expandAllTools bool
	expandedTools  map[domain.TurnItemID]bool
	expandedPlans  map[string]bool
	entries        []timelineEntry
}

func newTimelineModel(theme *Theme) timelineModel {
	vp := viewport.New(viewport.WithWidth(60), viewport.WithHeight(20))
	vp.MouseWheelEnabled = true

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = lipgloss.NewStyle().Foreground(theme.Accent)

	return timelineModel{
		theme:         theme,
		viewport:      vp,
		spinner:       sp,
		expandedTools: make(map[domain.TurnItemID]bool),
		expandedPlans: make(map[string]bool),
	}
}

func (t *timelineModel) SetSize(width, height int) {
	w, h := max(width, 10), max(height, 1)
	if t.width == w && t.height == h {
		return
	}
	atBottom := t.viewport.AtBottom()
	t.width, t.height = w, h
	t.resizeViewport()
	t.refreshContent(atBottom)
}

func (t *timelineModel) SetProjection(p *domain.ThreadProjection) {
	wasAtBottom := t.viewport.AtBottom() || t.projection == nil || (p != nil && t.projection.Thread.ID != p.Thread.ID)
	t.projection = p
	t.refreshContent(wasAtBottom)
}

func (t *timelineModel) HasActiveRun() bool {
	if t.projection == nil {
		return false
	}
	sh := domain.BuildThreadShell(*t.projection)
	return sh.ActiveRunID != nil || sh.Status == domain.ShellStatusRunning || sh.Status == domain.ShellStatusStarting || sh.Status == domain.ShellStatusPreparing
}

func (t *timelineModel) SpinnerTick() tea.Cmd {
	return t.spinner.Tick
}

func (t *timelineModel) UpdateSpinner(msg spinner.TickMsg) tea.Cmd {
	var cmd tea.Cmd
	t.spinner, cmd = t.spinner.Update(msg)
	if t.HasActiveRun() {
		wasBottom := t.viewport.AtBottom()
		t.refreshContent(wasBottom)
		return cmd
	}
	return nil
}

func (t *timelineModel) ToggleExpandTools() bool {
	t.expandAllTools = !t.expandAllTools
	t.expandedTools = make(map[domain.TurnItemID]bool)
	t.expandedPlans = make(map[string]bool)
	t.refreshContent(false)
	return t.expandAllTools
}

func (t *timelineModel) ToggleToolItem(id domain.TurnItemID) {
	cur := t.isToolExpanded(id)
	t.expandedTools[id] = !cur
	t.refreshContent(false)
}

func (t *timelineModel) isToolExpanded(id domain.TurnItemID) bool {
	if v, ok := t.expandedTools[id]; ok {
		return v
	}
	return t.expandAllTools
}

func (t *timelineModel) isPlanExpanded(key string) bool {
	if v, ok := t.expandedPlans[key]; ok {
		return v
	}
	return t.expandAllTools
}

func (t *timelineModel) Click(row int) (diffSource, bool) {
	line := t.viewport.YOffset() + row
	i := slices.IndexFunc(t.entries, func(e timelineEntry) bool { return line >= e.lineOffset && line < e.lineOffset+e.lines })
	if i < 0 {
		return diffSource{}, false
	}
	entry := t.entries[i]
	switch entry.kind {
	case timelineEntryWorkGroup:
		if line == entry.lineOffset {
			t.ToggleToolItem(entry.itemID)
		}
	case timelineEntryPlan:
		t.expandedPlans[entry.planKey] = !t.isPlanExpanded(entry.planKey)
		t.refreshContent(false)
	case timelineEntryTurnDiff:
		if entry.checkpointID == "" {
			return diffSource{kind: diffAllTurns}, true
		}
		return diffSource{kind: diffTurn, checkpoint: entry.checkpointID}, true
	}
	return diffSource{}, false
}

func (t *timelineModel) UpdateViewport(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.viewport, cmd = t.viewport.Update(msg)
	return cmd
}

func (t *timelineModel) PageUp() { t.viewport.PageUp() }

func (t *timelineModel) PageDown() { t.viewport.PageDown() }

func (t *timelineModel) ScrollToTop() { t.viewport.GotoTop() }

func (t *timelineModel) ScrollToBottom() { t.viewport.GotoBottom() }

func (t *timelineModel) resizeViewport() {
	t.viewport.SetWidth(t.width)
	t.viewport.SetHeight(t.height)
}

func (t *timelineModel) refreshContent(scrollToBottom bool) {
	content, entries := t.buildTimelineBody(max(t.viewport.Width(), 1))
	t.entries = entries
	t.viewport.SetContent(content)
	if scrollToBottom {
		t.viewport.GotoBottom()
	}
}

func isWorkGroupItem(typ domain.TurnItemType) bool {
	switch typ {
	case domain.TurnItemReasoning,
		domain.TurnItemCommandExecution,
		domain.TurnItemFileChange,
		domain.TurnItemFileRead,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool:
		return true
	default:
		return false
	}
}

func transcriptTurnItems(p *domain.ThreadProjection) []domain.TurnItem {
	var items []domain.TurnItem
	if len(p.VisibleTurnItems) > 0 {
		items = make([]domain.TurnItem, 0, len(p.VisibleTurnItems))
		for _, v := range p.VisibleTurnItems {
			items = append(items, v.Item)
		}
	} else {
		items = slices.Clone(p.TurnItems)
	}

	native := make(map[domain.MessageID]bool)
	for _, item := range items {
		if item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil && *item.MessageID != "" && item.ID != domain.AssistantMessageItemID(*item.MessageID) {
			native[*item.MessageID] = true
		}
	}
	return slices.DeleteFunc(items, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil &&
			native[*item.MessageID] && item.ID == domain.AssistantMessageItemID(*item.MessageID)
	})
}

func (t timelineModel) buildTimelineBody(contentW int) (string, []timelineEntry) {
	if t.projection == nil {
		return "", nil
	}

	p := t.projection
	items := transcriptTurnItems(p)

	runsByID := make(map[domain.RunID]domain.Run, len(p.Runs))
	for _, r := range p.Runs {
		runsByID[r.ID] = r
	}
	cpByID := make(map[domain.CheckpointID]domain.Checkpoint, len(p.Checkpoints))
	for _, cp := range p.Checkpoints {
		cpByID[cp.ID] = cp
	}

	var blocks []string
	var entries []timelineEntry
	lineCursor := 0
	appendBlock := func(block string, entry *timelineEntry) {
		if block == "" {
			return
		}
		if len(blocks) > 0 {
			lineCursor += 2
		}
		if entry != nil {
			entry.lineOffset = lineCursor
			entry.lines = strings.Count(block, "\n") + 1
			entries = append(entries, *entry)
		}
		blocks = append(blocks, block)
		lineCursor += strings.Count(block, "\n")
	}

	renderedSubagents := make(map[domain.NodeID]bool)
	renderedCheckpoints := make(map[domain.CheckpointID]bool)
	renderedPlan := false
	lastRunProv := domain.ProviderInstanceID("")
	lastRunModel := ""
	lastSeenRunID := domain.RunID("")

	if len(items) == 0 && len(p.Messages) > 0 {
		for _, m := range p.Messages {
			appendBlock(t.renderFallbackMessage(m, contentW), nil)
		}
	} else {
		for i := 0; i < len(items); {
			item := items[i]
			if item.RunID != nil && *item.RunID != lastSeenRunID {
				if run, ok := runsByID[*item.RunID]; ok {
					curProv := run.ProviderInstanceID
					curModel := run.ModelSelection.Model
					if lastRunProv != "" && (curProv != lastRunProv || (curModel != "" && lastRunModel != "" && curModel != lastRunModel)) {
						label := string(curProv)
						if curModel != "" {
							label += " · " + curModel
						}
						appendBlock(t.renderLifecycleDivider("Switched to "+label, contentW), nil)
					}
					if curProv != "" {
						lastRunProv = curProv
					}
					if curModel != "" {
						lastRunModel = curModel
					}
				}
				lastSeenRunID = *item.RunID
			}

			if isWorkGroupItem(item.Type) {
				start := i
				for i < len(items) && isWorkGroupItem(items[i].Type) {
					i++
				}
				group := items[start:i]
				groupID := group[0].ID
				rendered := t.renderWorkGroup(group, contentW)
				appendBlock(rendered, &timelineEntry{
					kind:   timelineEntryWorkGroup,
					itemID: groupID,
				})
				continue
			}

			i++
			if item.SubagentID != nil {
				renderedSubagents[*item.SubagentID] = true
			}
			if item.Type == domain.TurnItemCheckpoint {
				var cpID domain.CheckpointID
				var totals *domain.CheckpointFileTotals
				if item.CheckpointID != nil {
					cpID = *item.CheckpointID
					renderedCheckpoints[cpID] = true
					if cp, ok := cpByID[cpID]; ok && cp.FilesTotal != nil {
						totals = cp.FilesTotal
					}
				}
				if item.FilesTotal != nil {
					totals = item.FilesTotal
				}
				appendBlock(t.renderTurnDiffCard(cpID, totals, contentW), &timelineEntry{
					kind:         timelineEntryTurnDiff,
					checkpointID: cpID,
				})
				continue
			}

			if item.Type == domain.TurnItemProposedPlan {
				planKey := string(item.ID)
				renderedPlan = renderedPlan || item.Status != domain.TurnItemStatusCancelled && extractPlanMarkdown(item.Markdown, item.Steps, item.Explanation) != ""
				title := item.Title
				if title == "" {
					title = "Proposed Plan"
				}
				appendBlock(t.renderProposedPlanCard(planKey, title, string(item.Status), item.Markdown, item.Steps, item.Explanation, contentW), &timelineEntry{
					kind:    timelineEntryPlan,
					planKey: planKey,
				})
				continue
			}

			rendered := t.renderTurnItem(item, contentW)
			appendBlock(rendered, nil)
		}
	}

	if !renderedPlan {
		for _, plan := range p.Plans {
			planKey := string(plan.ID)
			if plan.Kind != domain.PlanKindProposedPlan {
				appendBlock(t.renderTodoCard("TODO LIST", string(plan.Status), plan.Steps, plan.Explanation, contentW), nil)
				continue
			}
			appendBlock(t.renderProposedPlanCard(planKey, "Proposed Plan", string(plan.Status), plan.Markdown, plan.Steps, plan.Explanation, contentW), &timelineEntry{
				kind:    timelineEntryPlan,
				planKey: planKey,
			})
		}
	}

	// Inline Turn Diff Summary Card for the latest checkpoint if not already emitted inline.
	if len(p.Checkpoints) > 0 {
		latestCP := p.Checkpoints[len(p.Checkpoints)-1]
		if !renderedCheckpoints[latestCP.ID] && latestCP.FilesTotal != nil && latestCP.FilesTotal.Count > 0 {
			appendBlock(t.renderTurnDiffCard(latestCP.ID, latestCP.FilesTotal, contentW), &timelineEntry{
				kind:         timelineEntryTurnDiff,
				checkpointID: latestCP.ID,
			})
		}
	}

	for _, sub := range p.Subagents {
		if renderedSubagents[sub.ID] {
			continue
		}
		appendBlock(t.renderSubagentStruct(sub, contentW), nil)
	}

	if liveRow := t.renderLiveActivityRow(p, items, contentW); liveRow != "" {
		appendBlock(liveRow, nil)
	}

	if len(blocks) == 0 {
		return t.renderCenteredHint("Send a message to start the conversation.", "Thread ready · ctrl+x m model · shift+tab plan · ctrl+x d diff", contentW), entries
	}
	return strings.Join(blocks, "\n\n"), entries
}

func (t timelineModel) renderCenteredHint(headline, subtitle string, contentW int) string {
	vpH := max(t.viewport.Height(), 6)
	wrapW := max(contentW-2, 1)
	headlineLines := strings.Split(wrapTextPreserveIndent(headline, wrapW), "\n")
	var subLines []string
	if subtitle != "" {
		subLines = strings.Split(wrapTextPreserveIndent(subtitle, wrapW), "\n")
	}

	totalLines := len(headlineLines) + 1 + len(subLines)
	padTop := max((vpH-totalLines)/2, 1)
	lines := make([]string, 0, padTop+totalLines)
	for range padTop {
		lines = append(lines, "")
	}
	center := func(s string) string {
		w := visualWidth(s)
		if w >= contentW {
			return truncateString(s, contentW)
		}
		return strings.Repeat(" ", (contentW-w)/2) + s
	}
	for _, hl := range headlineLines {
		lines = append(lines, center(t.theme.ModalTitle.Render(hl)))
	}
	lines = append(lines, "")
	for _, sl := range subLines {
		lines = append(lines, center(t.theme.Subtle.Render(sl)))
	}
	return strings.Join(lines, "\n")
}

func (t timelineModel) renderLiveActivityRow(p *domain.ThreadProjection, items []domain.TurnItem, width int) string {
	if p == nil {
		return ""
	}
	var activeRun *domain.Run
	for i := range p.Runs {
		if domain.IsRunActive(p.Runs[i].Status) {
			r := p.Runs[i]
			activeRun = &r
			break
		}
	}
	if activeRun == nil {
		return ""
	}
	started := activeRun.RequestedAt
	if activeRun.StartedAt != nil && !activeRun.StartedAt.IsZero() {
		started = *activeRun.StartedAt
	}
	elapsedStr := formatElapsedShort(time.Since(started))
	header := fmt.Sprintf("%s %s", t.spinner.View(), t.theme.WorkGroupRowActive.Render("Working "+elapsedStr))

	preview := ""
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Status == domain.TurnItemStatusRunning || it.Streaming {
			if it.Type == domain.TurnItemReasoning && strings.TrimSpace(it.Text) != "" {
				preview = firstLinePreview(it.Text, max(width-6, 12))
				break
			}
			if it.Command != "" {
				preview = "$ " + firstLinePreview(it.Command, max(width-8, 12))
				break
			}
			if it.ToolName != "" {
				preview = it.ToolName
				break
			}
		}
	}
	if preview == "" {
		return truncateString(header, width)
	}
	return truncateString(header, width) + "\n" + t.theme.Subtle.Render("  "+truncateString(preview, max(width-2, 8)))
}

func (t timelineModel) renderWorkGroup(group []domain.TurnItem, width int) string {
	groupID := group[0].ID
	expanded := t.isToolExpanded(groupID)
	caret := "▸"
	if expanded {
		caret = "▾"
	}

	hasError := false
	isRunning := false
	var earliest time.Time
	var latest time.Time
	for _, it := range group {
		if it.Status == domain.TurnItemStatusFailed || (it.ExitCode != nil && *it.ExitCode != 0) {
			hasError = true
		}
		if it.Status == domain.TurnItemStatusRunning {
			isRunning = true
		}
		if it.StartedAt != nil && !it.StartedAt.IsZero() {
			if earliest.IsZero() || it.StartedAt.Before(earliest) {
				earliest = *it.StartedAt
			}
		}
		if it.CompletedAt != nil && !it.CompletedAt.IsZero() {
			if latest.IsZero() || it.CompletedAt.After(latest) {
				latest = *it.CompletedAt
			}
		} else if !it.UpdatedAt.IsZero() {
			if latest.IsZero() || it.UpdatedAt.After(latest) {
				latest = it.UpdatedAt
			}
		}
	}

	stepWord := "steps"
	if len(group) == 1 {
		stepWord = "step"
	}
	var label string
	if isRunning {
		label = fmt.Sprintf("%s Working (%d %s)", caret, len(group), stepWord)
	} else if !earliest.IsZero() && !latest.IsZero() && latest.After(earliest) {
		label = fmt.Sprintf("%s Worked for %s (%d %s)", caret, formatElapsedShort(latest.Sub(earliest)), len(group), stepWord)
	} else {
		label = fmt.Sprintf("%s Worked (%d %s)", caret, len(group), stepWord)
	}

	rowStyle := t.theme.WorkGroupRow
	if isRunning {
		rowStyle = t.theme.WorkGroupRowActive
	}
	if hasError {
		label += " · failed"
		rowStyle = t.theme.DiffDel.Bold(true)
	}

	header := alignLeftRight(rowStyle.Render(label), t.theme.Subtle.Render("ctrl+x e"), width)
	if !expanded {
		return truncateString(header, width)
	}

	lines := []string{truncateString(header, width)}
	innerW := max(width-2, 10)
	for _, it := range group {
		if it.Type == domain.TurnItemReasoning {
			lines = append(lines, renderTimelineCard(t.theme.ReasoningCard, innerW, renderMarkdownWithTheme(it.Text, max(innerW-4, 8), t.theme)))
		} else {
			lines = append(lines, t.renderExpandedToolItem(it, innerW))
		}
	}
	return strings.Join(lines, "\n")
}

func renderTimelineCard(style lipgloss.Style, width int, body string) string {
	return clipLinesToWidth(style.Width(width).Render(body), width)
}

func (t timelineModel) renderExpandedToolItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	label := item.ToolName
	if label == "" {
		label = item.Title
	}
	if label == "" {
		switch item.Type {
		case domain.TurnItemCommandExecution:
			label = "shell"
		case domain.TurnItemFileChange:
			label = "file_change"
		case domain.TurnItemFileRead:
			label = "file_read"
		case domain.TurnItemFileSearch:
			label = "file_search"
		case domain.TurnItemWebSearch:
			label = "web_search"
		default:
			label = "tool"
		}
	}

	summary := ""
	switch item.Type {
	case domain.TurnItemCommandExecution:
		summary = item.Command
	case domain.TurnItemFileChange:
		if item.FileName != "" {
			summary = fmt.Sprintf("%s (+%d -%d)", item.FileName, item.Additions, item.Deletions)
		} else if len(item.FileChanges) > 0 {
			summary = fmt.Sprintf("%d file(s) changed", len(item.FileChanges))
		}
	case domain.TurnItemFileRead:
		summary = cmp.Or(item.FileName, item.Command)
	case domain.TurnItemFileSearch, domain.TurnItemWebSearch:
		summary = cmp.Or(item.Pattern, item.Command)
	}

	statusBadge := t.theme.Subtle.Render(string(item.Status))
	if item.Status == domain.TurnItemStatusRunning {
		statusBadge = t.theme.PillWorking.Render("running")
	} else if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		statusBadge = t.theme.PillFailed.Render("failed")
	} else if item.Status == domain.TurnItemStatusCompleted {
		statusBadge = t.theme.PillDone.Render("ok")
	}

	header := fmt.Sprintf("▾ %s %s", t.theme.Bold.Render(label), statusBadge)
	if summary != "" {
		header += " " + t.theme.Muted.Render(truncateString(summary, max(bodyW-22, 10)))
	}
	if item.ExitCode != nil {
		header += " " + t.theme.Subtle.Render(fmt.Sprintf("(exit %d)", *item.ExitCode))
	}

	lines := []string{truncateString(header, bodyW)}
	if item.Command != "" {
		lines = append(lines, t.theme.Muted.Render(truncateString("$ "+item.Command, bodyW)))
	}
	if len(item.FileChanges) > 0 {
		for _, fc := range item.FileChanges {
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  %s %s", fc.Operation, fc.Path), bodyW)))
		}
	}
	if patch := itemPatch(item); patch != "" {
		lines = append(lines, t.theme.RenderUnifiedDiff(patch, bodyW))
	}
	if item.Output != "" {
		lines = append(lines, wrapTextPreserveIndent(strings.TrimRight(item.Output, "\n"), bodyW))
	}
	if len(item.FileResults) > 0 {
		limit := min(len(item.FileResults), 8)
		for i := 0; i < limit; i++ {
			fr := item.FileResults[i]
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  %s:%d %s", fr.FileName, fr.Line, fr.Preview), bodyW)))
		}
	}
	if len(item.WebResults) > 0 {
		limit := min(len(item.WebResults), 5)
		for i := 0; i < limit; i++ {
			wr := item.WebResults[i]
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  • %s (%s)", wr.Title, wr.URL), bodyW)))
		}
	}

	cardStyle := t.theme.ToolCard
	if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		cardStyle = t.theme.ToolCardErr
	}
	return renderTimelineCard(cardStyle, width, strings.Join(lines, "\n"))
}

func (t timelineModel) renderTurnDiffCard(cpID domain.CheckpointID, totals *domain.CheckpointFileTotals, width int) string {
	left := "◈ Turn changes"
	if totals != nil {
		fileWord := "files"
		if totals.Count == 1 {
			fileWord = "file"
		}
		left = fmt.Sprintf("◈ %d changed %s  %s %s",
			totals.Count,
			fileWord,
			t.theme.DiffAdd.Render(fmt.Sprintf("+%d", totals.Additions)),
			t.theme.DiffDel.Render(fmt.Sprintf("-%d", totals.Deletions)),
		)
	} else if cpID != "" {
		left = fmt.Sprintf("◈ Checkpoint %s", truncateString(string(cpID), 16))
	}
	right := t.theme.Subtle.Render("click to open diff")
	return renderTimelineCard(t.theme.TurnDiffCard, width, alignLeftRight(left, right, width-2))
}

func (t timelineModel) renderProposedPlanCard(planKey, title, status, markdown string, steps []domain.PlanStep, explanation string, width int) string {
	bodyW := max(width-4, 10)
	badge := t.theme.PillPlan.Render("PLAN")
	headerLeft := badge + " " + t.theme.Bold.Render(truncateString(title, max(bodyW-22, 10)))
	headerRight := t.theme.Subtle.Render(status)
	lines := []string{alignLeftRight(headerLeft, headerRight, bodyW)}

	if explanation != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(explanation, bodyW)))
	}
	if markdown != "" {
		renderedMD := renderMarkdownWithTheme(markdown, bodyW, t.theme)
		mdLines := strings.Split(renderedMD, "\n")
		const previewLimit = 14
		if len(mdLines) > previewLimit && !t.isPlanExpanded(planKey) {
			lines = append(lines, strings.Join(mdLines[:previewLimit], "\n"))
			lines = append(lines, t.theme.Subtle.Render(fmt.Sprintf("▸ %d more lines (click to expand)", len(mdLines)-previewLimit)))
		} else {
			lines = append(lines, renderedMD)
		}
	}
	for _, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = t.theme.DiffAdd.Render("[✓]")
		case "running":
			icon = t.theme.PillWorking.Render("[·]")
		}
		lines = append(lines, fmt.Sprintf("%s %s", icon, wrapTextPreserveIndent(st.Text, max(bodyW-5, 10))))
	}
	return renderTimelineCard(t.theme.PlanCard, width, strings.Join(lines, "\n"))
}

func (t timelineModel) renderTodoCard(title, status string, steps []domain.PlanStep, explanation string, width int) string {
	bodyW := max(width-4, 10)
	lines := []string{
		t.theme.PillPlan.Render(strings.ToUpper(title)) + " " + t.theme.Subtle.Render(status),
	}
	if explanation != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(explanation, bodyW)))
	}
	for _, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = t.theme.DiffAdd.Render("[✓]")
		case "running":
			icon = t.theme.PillWorking.Render("[·]")
		}
		lines = append(lines, fmt.Sprintf("%s %s", icon, wrapTextPreserveIndent(st.Text, max(bodyW-5, 10))))
	}
	return renderTimelineCard(t.theme.PlanCard, width, strings.Join(lines, "\n"))
}

func (t timelineModel) renderLifecycleDivider(label string, width int) string {
	text := " " + label + " "
	tw := visualWidth(text)
	if tw+4 >= width {
		return t.theme.Subtle.Render(truncateString(label, width))
	}
	side := (width - tw) / 2
	rightSide := width - tw - side
	return t.theme.Subtle.Render(strings.Repeat("─", side) + text + strings.Repeat("─", rightSide))
}

func (t timelineModel) renderFallbackMessage(m domain.ConversationMessage, width int) string {
	bodyW := max(width-4, 10)
	switch m.Role {
	case domain.MessageRoleUser:
		return renderTimelineCard(t.theme.UserCard, width, wrapTextPreserveIndent(m.Text, bodyW))
	case domain.MessageRoleAssistant:
		var lines []string
		if m.Streaming {
			lines = append(lines, t.theme.PillWorking.Render("streaming"))
		}
		md := renderMarkdownWithTheme(m.Text, max(width-2, 10), t.theme)
		if m.Streaming {
			md += t.theme.PaneTitle.Render(" ▍")
		}
		lines = append(lines, md)
		return renderTimelineCard(t.theme.AssistantCard, width, strings.Join(lines, "\n"))
	default:
		return renderTimelineCard(t.theme.NoticeCard, width, wrapTextPreserveIndent(m.Text, bodyW))
	}
}

func (t timelineModel) renderTurnItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	switch item.Type {
	case domain.TurnItemUserMessage:
		header := ""
		switch item.InputIntent {
		case domain.InputIntentSteer, domain.InputIntentPromotedQueuedToSteer:
			header = t.theme.PillWaiting.Render("steer") + "\n"
		case domain.InputIntentQueuedTurn:
			header = t.theme.PillQueued.Render("queued") + "\n"
		}
		return renderTimelineCard(t.theme.UserCard, width, header+wrapTextPreserveIndent(item.Text, bodyW))

	case domain.TurnItemAssistantMessage:
		var lines []string
		if item.Streaming || item.Status == domain.TurnItemStatusRunning {
			lines = append(lines, t.theme.PillWorking.Render("streaming"))
		}
		body := renderMarkdownWithTheme(item.Text, max(width-2, 10), t.theme)
		if item.Streaming {
			body += t.theme.PaneTitle.Render(" ▍")
		}
		if body != "" {
			lines = append(lines, body)
		}
		return renderTimelineCard(t.theme.AssistantCard, width, strings.Join(lines, "\n"))

	case domain.TurnItemTodoList:
		title := item.Title
		if title == "" {
			title = "TODO LIST"
		}
		return t.renderTodoCard(title, string(item.Status), item.Steps, item.Explanation, width)

	case domain.TurnItemSubagent:
		return t.renderSubagentItem(item, width)

	case domain.TurnItemApprovalRequest, domain.TurnItemUserInputRequest:
		label := "APPROVAL"
		if item.Type == domain.TurnItemUserInputRequest {
			label = "QUESTION"
		}
		status := string(item.Status)
		text := item.Prompt
		if text == "" {
			text = item.Title
		}
		return renderTimelineCard(t.theme.NoticeCard, width,
			fmt.Sprintf("%s [%s]: %s", t.theme.Bold.Render(label), status, wrapTextPreserveIndent(text, max(bodyW-12, 10))),
		)

	case domain.TurnItemHandoff:
		msg := item.Summary
		if msg == "" {
			msg = item.Text
		}
		if msg == "" {
			msg = "Context handoff"
		}
		return t.renderLifecycleDivider(msg, width)

	case domain.TurnItemFork, domain.TurnItemCompaction,
		domain.TurnItemSystemNotice, domain.TurnItemRunInterruptRequest, domain.TurnItemRunInterruptResult:
		msg := item.Text
		if msg == "" {
			msg = item.Summary
		}
		if msg == "" {
			msg = item.Title
		}
		if msg == "" {
			msg = string(item.Type)
		}
		return renderTimelineCard(t.theme.NoticeCard, width, "• "+wrapTextPreserveIndent(msg, bodyW))

	case domain.TurnItemError:
		msg := item.Text
		if item.Failure != nil && item.Failure.Message != "" {
			msg = item.Failure.Message
			if item.Failure.Class != "" {
				msg = fmt.Sprintf("[%s] %s", item.Failure.Class, msg)
			}
		}
		if msg == "" {
			msg = "Unknown provider error"
		}
		return renderTimelineCard(t.theme.ErrorCard, width, "✖ ERROR\n"+wrapTextPreserveIndent(msg, bodyW))

	default:
		if item.Text != "" {
			return renderTimelineCard(t.theme.NoticeCard, width, wrapTextPreserveIndent(item.Text, bodyW))
		}
		return ""
	}
}

func (t timelineModel) renderSubagentItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	title := item.Title
	if title == "" {
		title = "Subagent"
	}
	header := fmt.Sprintf("↳ SUBAGENT %s %s", t.theme.Bold.Render(title), t.theme.RenderSubagentStatus(domain.SubagentStatus(item.Status)))
	if item.ProviderInstanceID != "" {
		header += " " + t.theme.Subtle.Render("("+string(item.ProviderInstanceID)+")")
	}
	lines := []string{truncateString(header, bodyW)}
	if item.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(item.Prompt, bodyW)))
	}
	if item.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapTextPreserveIndent(item.Progress, max(bodyW-10, 10))))
	}
	if item.Result != "" {
		lines = append(lines, wrapTextPreserveIndent(item.Result, bodyW))
	}
	return renderTimelineCard(t.theme.SubagentCard, width, strings.Join(lines, "\n"))
}

func (t timelineModel) renderSubagentStruct(sub domain.Subagent, width int) string {
	bodyW := max(width-4, 10)
	title := sub.Title
	if title == "" {
		title = string(sub.ID)
	}
	header := fmt.Sprintf("↳ SUBAGENT %s %s", t.theme.Bold.Render(title), t.theme.RenderSubagentStatus(sub.Status))
	if sub.Model != "" {
		header += " " + t.theme.Subtle.Render("["+sub.Model+"]")
	}
	lines := []string{truncateString(header, bodyW)}
	if sub.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(sub.Prompt, bodyW)))
	}
	if sub.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapTextPreserveIndent(sub.Progress, max(bodyW-10, 10))))
	}
	if sub.Result != "" {
		lines = append(lines, wrapTextPreserveIndent(sub.Result, bodyW))
	}
	return renderTimelineCard(t.theme.SubagentCard, width, strings.Join(lines, "\n"))
}

func (t timelineModel) View() string {
	return t.viewport.View()
}

func extractPlanMarkdown(markdown string, steps []domain.PlanStep, explanation string) string {
	if strings.TrimSpace(markdown) != "" {
		return strings.TrimSpace(markdown)
	}
	var parts []string
	if strings.TrimSpace(explanation) != "" {
		parts = append(parts, strings.TrimSpace(explanation))
	}
	for i, st := range steps {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, st.Text))
	}
	return strings.Join(parts, "\n")
}

func formatElapsedShort(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	return fmt.Sprintf("%dm %ds", mins, rem)
}

func firstLinePreview(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return truncateString(s, maxLen)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func itemPatch(item domain.TurnItem) string {
	if item.DiffStr != "" {
		return item.DiffStr
	}
	var patch strings.Builder
	for _, e := range item.Edits {
		patch.WriteString(udiff.Unified(e.Path, e.Path, e.Old, e.New))
	}
	return patch.String()
}
