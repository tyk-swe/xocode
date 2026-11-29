package tui

import (
	"cmp"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

const statusLabelWidth = 20

type statusRow struct{ label, value string }

type statusSection struct {
	title string
	rows  []statusRow
}

func (m Model) openStatus() (Model, tea.Cmd) {
	m = m.openText("Status", dialog.Large, statusBody)
	if dir := m.activeWorkspaceDir(); dir != "" {
		return m, m.loadGitStatusCmd(dir)
	}
	return m, nil
}

func statusBody(m Model, width int) []string {
	palette := m.palette
	heading := lipgloss.NewStyle().Foreground(palette.Muted).Bold(true)
	label := lipgloss.NewStyle().Foreground(palette.Muted)
	value := lipgloss.NewStyle().Foreground(palette.Text)
	var lines []string
	for _, section := range []statusSection{
		m.threadStatus(),
		m.usageStatus(),
		m.gitStatusSection(),
		m.capabilityStatus(),
	} {
		var rows []string
		for _, row := range section.rows {
			if row.value == "" {
				continue
			}
			name := fmt.Sprintf("%-*s", statusLabelWidth, row.label)
			wrapped := ansi.Wrap(oneLine(row.value), max(width-statusLabelWidth, 1), "")
			for _, part := range strings.Split(wrapped, "\n") {
				rows = append(rows, label.Render(name)+value.Render(part))
				name = strings.Repeat(" ", statusLabelWidth)
			}
		}
		if len(rows) == 0 {
			continue
		}
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(append(lines, heading.Render(section.title)), rows...)
	}
	return lines
}

func (m Model) threadStatus() statusSection {
	instance, selection, runtime, interaction := m.currentSelectionSnapshot()
	providerLabel := string(instance)
	if probe := m.findProvider(instance); probe != nil {
		providerLabel = providerName(*probe)
	}
	speed := ""
	if isFastModeEnabled(selection.Options) {
		speed = "Fast"
	}
	rows := []statusRow{
		{label: "Provider", value: providerLabel},
		{label: "Model", value: selection.Model},
		{label: "Effort", value: extractEffortFromOptions(selection.Options)},
		{label: "Speed", value: speed},
		{label: "Permissions", value: permissionSpecForMode(runtime).label},
		{label: "Mode", value: interactionLabel(interaction)},
	}
	if m.activeProj == nil {
		return statusSection{title: "New thread", rows: rows}
	}
	thread := m.activeProj.Thread
	forked := ""
	if thread.ForkedFrom != nil {
		forked = string(thread.ForkedFrom.ThreadID)
		if source, ok := m.findThread(thread.ForkedFrom.ThreadID); ok {
			forked = source.Title
		}
	}
	return statusSection{title: "Thread", rows: append(rows,
		statusRow{label: "Thread ID", value: string(thread.ID)},
		statusRow{label: "Branch", value: thread.Branch},
		statusRow{label: "Worktree", value: thread.WorktreePath},
		statusRow{label: "Forked from", value: forked},
	)}
}

func interactionLabel(mode domain.InteractionMode) string {
	if mode == domain.InteractionModePlan {
		return "Plan"
	}
	return "Build"
}

func (m Model) usageStatus() statusSection {
	summary := m.usageSummary()
	var context, cost string
	if summary.tokens > 0 {
		context = humanize.Comma(int64(summary.tokens)) + " tokens"
	}
	if summary.percent != nil {
		context += fmt.Sprintf(" (%d%%)", *summary.percent)
	}
	if summary.cost != nil {
		cost = fmt.Sprintf("$%.4f", *summary.cost)
	}
	rows := []statusRow{{label: "Context", value: context}}
	if m.activeProj != nil {
		if usage := contextUsage(m.activeProj); usage != nil {
			rows = append(rows,
				statusRow{label: "Input", value: tokenCount(usage.InputTokens)},
				statusRow{label: "Cached input", value: tokenCount(usage.CachedInputTokens)},
				statusRow{label: "Output", value: tokenCount(usage.OutputTokens)},
				statusRow{label: "Reasoning", value: tokenCount(usage.ReasoningOutputTokens)},
			)
		}
	}
	return statusSection{title: "Usage", rows: append(rows, statusRow{label: "Cost", value: cost})}
}

func tokenCount(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	return humanize.Comma(int64(tokens))
}

func (m Model) gitStatusSection() statusSection {
	section := func(rows ...statusRow) statusSection { return statusSection{title: "Git", rows: rows} }
	if m.git.err != "" {
		return section(statusRow{label: "Unavailable", value: m.git.err})
	}
	status := m.git.status
	if status == nil {
		return statusSection{}
	}
	branch := status.Branch
	if status.DetachedHEAD {
		branch = "detached at " + status.HeadCommit[:min(len(status.HeadCommit), 7)]
	}
	upstream := ""
	if status.Upstream != "" {
		upstream = fmt.Sprintf("%s (↑%d ↓%d)", status.Upstream, status.Ahead, status.Behind)
	}
	changes := "Clean"
	if status.UncommittedFiles > 0 {
		changes = fmt.Sprintf("%s +%d -%d", pluralize(status.UncommittedFiles, "file"), status.Additions, status.Deletions)
	}
	checkout := "Local checkout"
	if status.IsWorktree {
		checkout = "Isolated worktree"
	}
	return section(
		statusRow{label: "Branch", value: cmp.Or(branch, "(none)")},
		statusRow{label: "Base", value: status.BaseBranch},
		statusRow{label: "Upstream", value: upstream},
		statusRow{label: "Changes", value: changes},
		statusRow{label: "Checkout", value: checkout},
	)
}

func (m Model) capabilityStatus() statusSection {
	caps := m.activeCapabilities()
	if caps == nil {
		return statusSection{}
	}
	var modes []string
	for _, spec := range permissionModeSpecs {
		if caps.SupportsRuntimeMode(spec.mode) {
			modes = append(modes, spec.label)
		}
	}
	return statusSection{title: "Provider capabilities", rows: []statusRow{
		{label: "Steer a run", value: steeringSupport(*caps)},
		{label: "Interrupt", value: yesNo(caps.Turns.SupportsInterrupt)},
		{label: "Native fork", value: yesNo(caps.Threads.CanForkThread)},
		{label: "Rollback", value: yesNo(caps.CanRollbackWithConversation())},
		{label: "Plan mode", value: yesNo(caps.SupportsInteractionMode(domain.InteractionModePlan))},
		{label: "Subagents", value: yesNo(caps.Subagents.SupportsSubagents)},
		{label: "Permission modes", value: strings.Join(modes, ", ")},
	}}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func steeringSupport(caps domain.ProviderCapabilities) string {
	if !caps.Turns.SupportsActiveSteering && caps.Turns.SteersByRestart() {
		return "by restarting the turn"
	}
	return yesNo(caps.Turns.SupportsActiveSteering)
}
