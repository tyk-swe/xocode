package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

type doctorState struct {
	loading bool
	fixing  bool
	report  *DoctorReport
	err     string
}

func (m Model) openDoctor() (Model, tea.Cmd) {
	m.doctor.loading = true
	m.doctor.fixing = false
	m.doctor.err = ""
	m.bumpDomain(domainDoctor)
	m = m.openTextWithDomains("Doctor", dialog.Large, domainDoctor|domainTheme, doctorBody,
		modelAction("r", "refresh", func(m Model) (Model, tea.Cmd) {
			if m.doctor.loading {
				return m, nil
			}
			m.doctor.loading = true
			m.doctor.fixing = false
			m.doctor.err = ""
			m.bumpDomain(domainDoctor)
			return m, m.loadDoctorCmd(false)
		}),
		modelAction("f", "fix", func(m Model) (Model, tea.Cmd) {
			if m.doctor.loading {
				return m, nil
			}
			m.doctor.loading = true
			m.doctor.fixing = true
			m.doctor.err = ""
			m.bumpDomain(domainDoctor)
			return m, m.loadDoctorCmd(true)
		}),
		modelAction("c", "connect", func(m Model) (Model, tea.Cmd) {
			return m.popDialog().openConnect()
		}),
	)
	return m, m.loadDoctorCmd(false)
}

func (m Model) applyDoctorLoaded(msg doctorLoadedMsg) (Model, tea.Cmd) {
	m.doctor.loading = false
	m.doctor.fixing = false
	m.bumpDomain(domainDoctor)
	if msg.err != nil {
		m.doctor.err = formatError(msg.err)
		return m, m.setToast(toastError, formatErrorWithContext("Doctor failed", msg.err))
	}
	report := msg.report
	m.doctor.err = ""
	m.doctor.report = &report
	if msg.fix {
		if !report.Healthy {
			return m, m.setToast(toastWarn, "Maintenance finished, but health issues remain")
		}
		return m, m.setToast(toastSuccess, "Maintenance fixes applied")
	}
	return m, nil
}

func doctorBody(m Model, width int) []string {
	heading := ui.Fg(m.palette.Muted).Bold(true)
	label, value := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text)
	if m.doctor.report == nil {
		if m.doctor.loading {
			if m.doctor.fixing {
				return []string{label.Render("Running maintenance fixes…")}
			}
			return []string{label.Render("Running diagnostics…")}
		}
		if m.doctor.err != "" {
			return []string{
				ui.Fg(m.palette.Error).Render(ui.Truncate("Doctor failed: "+m.doctor.err, width)),
				label.Render("Press r to retry"),
			}
		}
		return []string{label.Render("No diagnostics loaded")}
	}

	var lines []string
	if m.doctor.loading {
		notice := "Refreshing diagnostics…"
		if m.doctor.fixing {
			notice = "Running maintenance fixes…"
		}
		lines = append(lines, label.Render(notice))
	} else if m.doctor.err != "" {
		lines = append(lines, ui.Fg(m.palette.Error).Render(ui.Truncate("Error: "+m.doctor.err, width)))
	}

	report := *m.doctor.report
	sections := []statusSection{
		doctorEnvironmentSection(report),
		doctorProvidersSection(report),
		doctorStateSection(report),
	}
	if report.Fix.Applied {
		sections = append(sections, doctorFixSection(report.Fix))
	}

	for _, section := range sections {
		var rows []string
		for _, row := range section.rows {
			if row.value == "" {
				continue
			}
			name := fmt.Sprintf("%-*s", statusLabelWidth, ui.Truncate(row.label, statusLabelWidth-1))
			for part := range strings.SplitSeq(ansi.Wrap(oneLine(row.value), max(width-statusLabelWidth, 1), ""), "\n") {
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

func doctorEnvironmentSection(report DoctorReport) statusSection {
	health := "Issues detected"
	if report.Healthy {
		health = "Healthy"
	}
	gitVal := "unavailable"
	if report.Git.Available {
		gitVal = strings.TrimSpace(fmt.Sprintf("available (%s)", strings.Join(slicesNonEmpty(report.Git.Version, report.Git.Path), ", ")))
	} else if report.Git.Error != "" {
		gitVal = "unavailable (" + report.Git.Error + ")"
	}
	sqliteVal := cmp.Or(strings.TrimSpace(report.IntegrityCheck), "unknown")
	if report.DBSizeBytes > 0 {
		sqliteVal = fmt.Sprintf("%s (%s)", sqliteVal, humanize.Bytes(uint64(report.DBSizeBytes)))
	}
	rows := []statusRow{
		{"Status", health},
	}
	if !report.Healthy {
		issues := doctorReportIssues(report)
		if len(issues) > 0 {
			rows = append(rows, statusRow{"Issues", strings.Join(issues, "; ")})
		}
	}
	rows = append(rows,
		statusRow{"Git", gitVal},
		statusRow{"SQLite", sqliteVal},
		statusRow{"Config", report.ConfigPath},
		statusRow{"Database", report.DBPath},
	)
	for _, w := range report.Host.Warnings {
		label := "Host warning"
		if r := strings.TrimSpace(w.Resource); r != "" {
			rows = append(rows, statusRow{label, fmt.Sprintf("[%s] %s", r, w.Message)})
		} else {
			rows = append(rows, statusRow{label, w.Message})
		}
	}
	return statusSection{
		title: "Environment",
		rows:  rows,
	}
}

func doctorReportIssues(report DoctorReport) []string {
	if len(report.HealthIssues) > 0 {
		return report.HealthIssues
	}
	hasAvailableProvider := slices.ContainsFunc(report.Providers, func(p DoctorProviderSummary) bool {
		return p.Enabled && p.Available
	})
	return usererr.DoctorHealthIssues(report.IntegrityCheck, report.Git.Available, hasAvailableProvider)
}

func doctorProvidersSection(report DoctorReport) statusSection {
	if len(report.Providers) == 0 {
		return statusSection{
			title: "Providers",
			rows:  []statusRow{{"Configured", "None · press c or run /connect"}},
		}
	}
	rows := make([]statusRow, 0, len(report.Providers)+1)
	hasAvailableProvider := false
	for _, p := range report.Providers {
		if p.Enabled && p.Available {
			hasAvailableProvider = true
		}
		status := doctorProviderStatus(p)
		parts := []string{fmt.Sprintf("[%s] %s", p.Driver, status)}
		if p.Version != "" {
			parts = append(parts, p.Version)
		}
		if p.ExecutablePath != "" {
			parts = append(parts, p.ExecutablePath)
		}
		if p.Error != "" {
			parts = append(parts, p.Error)
		}
		rows = append(rows, statusRow{
			label: cmp.Or(strings.TrimSpace(p.DisplayName), string(p.InstanceID)),
			value: strings.Join(parts, " · "),
		})
	}
	if !hasAvailableProvider {
		rows = append(rows, statusRow{
			label: "Next step",
			value: "No available provider · press c or run /connect",
		})
	}
	return statusSection{title: "Providers", rows: rows}
}

func doctorProviderStatus(p DoctorProviderSummary) string {
	switch {
	case !p.Enabled:
		return "disabled"
	case p.Available:
		return "available"
	case p.Installed:
		return "installed (unavailable)"
	default:
		return "not installed"
	}
}

func doctorStateSection(report DoctorReport) statusSection {
	threads := fmt.Sprintf("%d active, %d archived, %d deleted", report.ThreadCount, report.ArchivedThreadCount, report.DeletedThreadCount)
	workflows := fmt.Sprintf("%d runs, %d pending asks", report.WorkflowRunCount, report.PendingWorkflowAsks)
	rows := []statusRow{
		{"Projects", fmt.Sprintf("%d", report.ProjectCount)},
		{"Threads", threads},
		{"Background queue", usererr.FormatDoctorQueueHealth(usererr.TUI, report.OutboxCounts)},
		{"Unused checkpoints", fmt.Sprintf("%d", len(report.OrphanCheckpointRefs))},
		{"Workflows", workflows},
	}
	if len(report.OrphanAttachments) > 0 {
		rows = append(rows, statusRow{"Unused files", fmt.Sprintf("%d", len(report.OrphanAttachments))})
	}
	if report.LastPrune != nil {
		rows = append(rows, statusRow{
			"Last cleanup",
			usererr.FormatDoctorLastPrune(
				report.LastPrune.RanAt,
				report.LastPrune.PrunedOutboxRows,
				report.LastPrune.PrunedToolItems,
				report.LastPrune.BytesSaved,
			),
		})
	}
	return statusSection{title: "State", rows: rows}
}

func doctorFixSection(fix DoctorFixSummary) statusSection {
	rows := []statusRow{
		{"Database compacted", yesNo(fix.Vacuumed)},
		{"Cleaned queue items", fmt.Sprintf("%d", fix.PrunedOutboxRows)},
		{"Cleaned checkpoints", fmt.Sprintf("%d", fix.PrunedCheckpointRefs)},
		{"Cleaned worktrees", fmt.Sprintf("%d", fix.PrunedWorktreeRepos)},
	}
	if fix.PrunedAttachments > 0 {
		rows = append(rows, statusRow{"Cleaned files", fmt.Sprintf("%d", fix.PrunedAttachments)})
	}
	return statusSection{title: "Maintenance", rows: rows}
}

func slicesNonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
