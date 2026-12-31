package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	sidebarWidth        = 42
	sidebarDockAbove    = 120
	sidebarInset        = 2
	sidebarChromeLines  = 5
	sidebarWorkflowRows = 5
	sidebarWheelLines   = 3
)

type sidebarState int

const (
	sidebarAuto sidebarState = iota
	sidebarHidden
	sidebarShown
)

type sidebarSection struct {
	title string
	lines []string
}

type gitState struct {
	status  *checkpoint.WorkspaceGitStatus
	err     string
	syncErr string
}

func newGitState(status checkpoint.WorkspaceGitStatus, err error) gitState {
	if err != nil {
		return gitState{err: formatError(err)}
	}
	return gitState{status: &status}
}

type modifiedFiles struct {
	revision string
	files    []checkpoint.FileDiffStat
}

func (m Model) sidebarVisible() bool {
	if m.activeThreadID == "" || m.diff != nil {
		return false
	}
	return m.sidebar == sidebarShown || m.sidebar == sidebarAuto && m.width > sidebarDockAbove
}

func (m Model) sidebarOverlaid() bool {
	return m.sidebarVisible() && m.width <= sidebarDockAbove
}

func (m Model) toggleSidebar() Model {
	wide := m.width > sidebarDockAbove
	switch {
	case m.sidebarVisible() && wide:
		m.sidebar = sidebarHidden
	case m.sidebarVisible() || wide:
		m.sidebar = sidebarAuto
	default:
		m.sidebar = sidebarShown
	}
	m.sidebarScroll = 0
	m.recalculateLayout()
	return m
}

func (m Model) closeSidebarOverlay() Model {
	m.sidebar, m.sidebarScroll = sidebarAuto, 0
	m.recalculateLayout()
	return m
}

func (m Model) sidebarContentWidth() int {
	return max(m.sidebarRect.w-2*sidebarInset, 1)
}

func (m Model) sidebarMaxScroll() int {
	body := len(m.sidebarBody(m.sidebarContentWidth()))
	return max(body-max(m.sidebarRect.h-sidebarChromeLines, 1), 0)
}

func (m Model) scrollSidebar(delta int) Model {
	return m.scrollSidebarTo(m.sidebarScroll + delta)
}

func (m Model) scrollSidebarTo(offset int) Model {
	m.sidebarScroll = min(max(offset, 0), m.sidebarMaxScroll())
	return m
}

func (m Model) sidebarView() string {
	width := m.sidebarContentWidth()
	body := m.sidebarBody(width)
	height := max(m.sidebarRect.h-sidebarChromeLines, 1)
	maxScroll := max(len(body)-height, 0)
	from := min(max(m.sidebarScroll, 0), maxScroll)
	visible := make([]string, height)
	copy(visible, body[from:])
	overflow := len(body) > height
	thumbStart, thumbEnd := 0, 0
	if overflow {
		thumbH := max(height*height/len(body), 1)
		if maxScroll > 0 && height > thumbH {
			thumbStart = from * (height - thumbH) / maxScroll
		}
		thumbEnd = thumbStart + thumbH
	}
	thumb := ui.Fg(m.palette.Muted).Render("┃")
	track := ui.Fg(m.palette.Border).Render("│")
	for i, line := range visible {
		clamped := ui.Truncate(line, width)
		if !overflow {
			visible[i] = clamped
			continue
		}
		pad := strings.Repeat(" ", max(width-ansi.StringWidth(clamped), 0))
		glyph := track
		if i >= thumbStart && i < thumbEnd {
			glyph = thumb
		}
		visible[i] = clamped + pad + " " + glyph
	}
	header := ""
	if m.sidebarOverlaid() {
		header = keyHint(m.palette, "esc", "close")
	}
	lines := slices.Concat([]string{header}, visible, []string{""}, m.sidebarFooter(width), []string{""})
	indent := strings.Repeat(" ", sidebarInset)
	return indent + strings.Join(lines, "\n"+indent)
}

func (m Model) sidebarBody(width int) []string {
	heading := ui.Fg(m.palette.Text).Bold(true)
	title := ui.SpinnerFrame(m.scanFrame/2) + " Loading thread…"
	hasShellTitle := false
	if m.activeProj != nil {
		title = m.activeProj.Thread.Title
	} else if shell, ok := m.findThread(m.activeThreadID); ok {
		title = shell.Title
		hasShellTitle = true
	} else if m.threadLoadErr != "" {
		title = "Failed to load thread"
	}
	lines := styledLines(heading, wrapPlain(title, width))
	if m.activeProj == nil {
		if m.threadLoadErr != "" {
			lines = append(lines, "")
			lines = append(lines, styledLines(ui.Fg(m.palette.Error), wrapPlain(m.threadLoadErr, width))...)
			lines = append(lines, "", keyHint(m.palette, "r", "retry"))
		} else if hasShellTitle {
			lines = append(lines, "", ui.Fg(m.palette.Build).Render(ui.SpinnerFrame(m.scanFrame/2))+" "+ui.Fg(m.palette.Muted).Render("Loading thread…"))
		}
		return lines
	}
	for _, section := range []sidebarSection{
		m.goalSection(width),
		m.contextSection(),
		m.todoSection(width),
		m.filesSection(width),
		m.subagentSection(width),
		m.workflowSection(width),
	} {
		if len(section.lines) > 0 {
			lines = append(append(lines, "", heading.Render(section.title)), section.lines...)
		}
	}
	return lines
}

func (m Model) goalSection(width int) sidebarSection {
	goal := m.activeGoal()
	if goal == nil {
		return sidebarSection{}
	}
	lines := []string{goalPill(m.palette, goal)}
	lines = append(lines, styledLines(ui.Fg(m.palette.Text), wrapPlain(goal.Criteria, width))...)
	if strings.TrimSpace(goal.Summary) != "" {
		lines = append(lines, styledLines(ui.Fg(m.palette.Muted), wrapPlain(goal.Summary, width))...)
	}
	return sidebarSection{title: "Goal", lines: lines}
}

func (m Model) contextSection() sidebarSection {
	summary := m.usageSummary()
	var lines []string
	if summary.tokens > 0 {
		lines = append(lines, humanize.Comma(int64(summary.tokens))+" tokens")
	}
	if summary.percent != nil {
		lines = append(lines, fmt.Sprintf("%d%% used", *summary.percent))
	}
	if summary.cost != nil {
		lines = append(lines, fmt.Sprintf("$%.2f spent", *summary.cost))
	}
	return sidebarSection{title: "Context", lines: styledLines(ui.Fg(m.palette.Muted), lines)}
}

func (m Model) todoSection(width int) sidebarSection {
	steps := latestTodoSteps(*m.activeProj)
	if !slices.ContainsFunc(steps, func(step domain.PlanStep) bool { return step.Status != "completed" }) {
		return sidebarSection{}
	}
	var lines []string
	for _, step := range steps {
		marker, color := "[ ] ", m.palette.Muted
		switch step.Status {
		case "completed":
			marker = "[✓] "
		case "running":
			marker, color = "[•] ", m.palette.Warning
		}
		style := ui.Fg(color)
		for i, line := range wrapPlain(step.Text, width-len("[ ] ")) {
			if i > 0 {
				marker = "    "
			}
			lines = append(lines, style.Render(marker+line))
		}
	}
	return sidebarSection{title: "Todo", lines: lines}
}

func latestTodoSteps(p domain.ThreadProjection) []domain.PlanStep {
	hidden := domain.HiddenRuns(p.Runs)
	for _, plan := range slices.Backward(p.Plans) {
		if plan.Kind == domain.PlanKindTodoList && !hidden(plan.RunID) {
			return plan.Steps
		}
	}
	return nil
}

func (m Model) filesSection(width int) sidebarSection {
	palette := m.palette
	added, removed, muted := ui.Fg(palette.Diff.Added), ui.Fg(palette.Diff.Removed), ui.Fg(palette.Muted)
	lines := make([]string, len(m.modified.files))
	for i, file := range m.modified.files {
		stats := added.Render(fmt.Sprintf("+%d", file.Insertions)) + " " + removed.Render(fmt.Sprintf("-%d", file.Deletions))
		path := truncateStart(oneLine(file.Path), max(width-lipgloss.Width(stats)-1, 1))
		gap := strings.Repeat(" ", max(width-lipgloss.Width(path)-lipgloss.Width(stats), 1))
		lines[i] = ui.Truncate(muted.Render(path)+gap+stats, width)
	}
	return sidebarSection{title: "Modified Files", lines: lines}
}

func (m Model) subagentSection(width int) sidebarSection {
	muted := ui.Fg(m.palette.Muted)
	agents := m.visibleSubagents()
	lines := make([]string, len(agents))
	for i, agent := range agents {
		lines[i] = alignLeftRight(muted.Render(oneLine(subagentName(agent))), subagentPill(m.palette, agent.Status), width)
	}
	return sidebarSection{title: "Subagents", lines: lines}
}

func (m Model) workflowSection(width int) sidebarSection {
	muted := ui.Fg(m.palette.Muted)
	shown := m.workflows[:min(len(m.workflows), sidebarWorkflowRows)]
	lines := make([]string, 0, len(shown)+1)
	for _, workflow := range shown {
		status := workflowPill(m.palette, workflow.Run.Status)
		if pendingAsk(workflow) != nil {
			status = ui.Fg(m.palette.Warning).Render("needs answer")
		}
		lines = append(lines, alignLeftRight(muted.Render(oneLine(workflowName(workflow))), status, width))
	}
	if hidden := len(m.workflows) - sidebarWorkflowRows; hidden > 0 {
		lines = append(lines, muted.Render(fmt.Sprintf("%d more in /workflows", hidden)))
	}
	return sidebarSection{title: "Workflows", lines: lines}
}

func (m Model) sidebarFooter(width int) []string {
	muted, text := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text)
	location := truncateStart(m.location(), width)
	pathPart, branchPart, hasBranch := strings.Cut(location, ":")
	cut := strings.LastIndex(pathPart, "/") + 1
	rendered := muted.Render(pathPart[:cut]) + text.Render(pathPart[cut:])
	if hasBranch {
		rendered += muted.Render(":") + text.Render(branchPart)
	}
	indicator, statusSuffix := m.connectionIndicator()
	version := indicator + text.Bold(true).Render("xocode")
	if statusSuffix != "" {
		version += " " + statusSuffix
	} else if suffix := strings.TrimRight(" "+m.version, " "); suffix != "" {
		version += muted.Render(suffix)
	}
	return []string{
		ui.Truncate(rendered, width),
		ui.Truncate(version, width),
	}
}

func (m Model) connectionIndicator() (string, string) {
	switch m.connState {
	case ConnectionReconnecting:
		return ui.Fg(m.palette.Warning).Render(ui.SpinnerFrame(m.scanFrame/2) + " "), ui.Fg(m.palette.Warning).Render("reconnecting")
	case ConnectionDisconnected:
		return ui.Fg(m.palette.Error).Render("• "), ui.Fg(m.palette.Error).Render("disconnected")
	case ConnectionIncompatible:
		return ui.Fg(m.palette.Error).Render("× "), ui.Fg(m.palette.Error).Render("incompatible")
	default:
		return ui.Fg(m.palette.Success).Render("• "), ""
	}
}

func (m Model) location() string {
	dir := m.activeWorkspaceDir()
	if rest, ok := strings.CutPrefix(dir, m.homeDir); ok && m.homeDir != "" && (rest == "" || strings.HasPrefix(rest, "/")) {
		dir = "~" + rest
	}
	var branch string
	if m.activeProj != nil {
		branch = m.activeProj.Thread.Branch
	}
	if m.git.status != nil {
		branch = cmp.Or(m.git.status.Branch, branch)
	}
	if dir == "" || branch == "" {
		return oneLine(dir)
	}
	return oneLine(dir + ":" + branch)
}

func (m Model) refreshModifiedFiles() (Model, tea.Cmd) {
	var revision strings.Builder
	for _, cp := range m.turnCheckpoints() {
		fmt.Fprintf(&revision, "%s:%s;", cp.ID, cp.Status)
	}
	if revision.String() == m.modified.revision {
		return m, nil
	}
	m.modified.revision = revision.String()
	if m.modified.revision == "" {
		m.modified.files = nil
		return m, nil
	}
	threadID, rev := m.activeThreadID, m.modified.revision
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		diff, err := b.DiffThread(ctx, threadID, false)
		msg := modifiedFilesMsg{threadID: threadID, revision: rev, err: err}
		if diff != nil {
			msg.files = diff.Files
		}
		return msg
	})
}

func oneLine(value string) string {
	return ui.Sanitize(strings.Join(strings.Fields(value), " "))
}

func wrapPlain(value string, width int) []string {
	return strings.Split(ansi.Wrap(oneLine(value), max(width, 1), ""), "\n")
}

func truncateStart(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if overflow := ansi.StringWidth(value) - width; overflow > 0 {
		if width == 1 {
			return "…"
		}
		return ansi.TruncateLeft(value, overflow+1, "…")
	}
	return value
}

func styledLines(style lipgloss.Style, lines []string) []string {
	styled := make([]string, len(lines))
	for i, line := range lines {
		styled[i] = style.Render(line)
	}
	return styled
}
