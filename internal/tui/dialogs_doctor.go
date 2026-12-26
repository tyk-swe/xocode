package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/service"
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
		modelAction("s", "signal", func(m Model) (Model, tea.Cmd) {
			return m.openDoctorProcessPicker()
		}),
		modelAction("c", "connect", func(m Model) (Model, tea.Cmd) {
			return m.popDialog().openConnect()
		}),
		modelAction("t", "triage", func(m Model) (Model, tea.Cmd) {
			return m.popDialog().startTriage()
		}),
	)
	return m, m.loadDoctorCmd(false)
}

func (m Model) applyProcessSignaled(msg processSignaledMsg) (Model, tea.Cmd) {
	m.doctor.loading = false
	m.bumpDomain(domainDoctor)
	if msg.err != nil {
		m.doctor.err = formatError(msg.err)
		m = m.refreshDialogs()
		return m, m.setToast(toastError, formatErrorWithContext("Signal failed", msg.err))
	}
	m.doctor.err = ""
	if m.doctor.report != nil {
		m.doctor.report.Processes = msg.result.Snapshot
	}
	m = m.refreshDialogs()
	return m, m.setToast(toastSuccess, fmt.Sprintf("Sent %s to pid %d", msg.result.Signal, msg.result.PID))
}

func (m Model) openDoctorProcessPicker() (Model, tea.Cmd) {
	if m.doctor.report == nil || len(m.doctor.report.Processes.Processes) == 0 {
		return m, m.setToast(toastInfo, "No active child processes to signal")
	}
	source := listSource{
		domains: domainDoctor,
		items: func(m Model) []dialog.Item[intent] {
			if m.doctor.report == nil {
				return nil
			}
			procs := m.doctor.report.Processes.Processes
			items := make([]dialog.Item[intent], 0, len(procs))
			for _, p := range procs {
				procCopy := p
				items = append(items, dialog.Item[intent]{
					Key:      strconv.Itoa(p.PID),
					Category: string(p.Category),
					Title:    fmt.Sprintf("pid %d  %s", p.PID, cmp.Or(p.Command, "(unknown)")),
					Description: fmt.Sprintf("depth %d · %.1f%% CPU · %s · %s",
						p.Depth, p.CPUPercent, humanize.Bytes(p.RSSBytes), formatDoctorElapsed(p.ElapsedMs)),
					Keywords: fmt.Sprintf("%d %s %s", p.PID, p.Category, p.Command),
					Intent: func(m Model) (Model, tea.Cmd) {
						return m.openDoctorSignalConfirm(procCopy), nil
					},
				})
			}
			return items
		},
	}
	return m.openList("Signal child process", dialog.Large, source)
}

func (m Model) openDoctorSignalConfirm(p service.ProcessInfo) Model {
	msg := fmt.Sprintf(
		"PID %d (%s, depth %d)\nCPU: %.1f%% · RSS: %s · Elapsed: %s\nStart: %d\nCommand: %s",
		p.PID,
		p.Category,
		p.Depth,
		p.CPUPercent,
		humanize.Bytes(p.RSSBytes),
		formatDoctorElapsed(p.ElapsedMs),
		p.StartTimeMs,
		cmp.Or(p.Command, "(unknown)"),
	)
	options := []dialog.ConfirmOption[intent]{
		{
			Label:       "Send SIGTERM",
			Hint:        "graceful stop",
			Destructive: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				m.doctor.loading = true
				m.doctor.err = ""
				m.bumpDomain(domainDoctor)
				return m, m.signalProcessCmd(p.PID, p.StartTimeMs, proc.SignalTerm)
			},
		},
		{
			Label:       "Send SIGKILL",
			Hint:        "force kill",
			Destructive: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				m.doctor.loading = true
				m.doctor.err = ""
				m.bumpDomain(domainDoctor)
				return m, m.signalProcessCmd(p.PID, p.StartTimeMs, proc.SignalKill)
			},
		},
		{
			Label: "Cancel",
		},
	}
	return m.pushDialog(dialog.NewConfirm(m.palette, fmt.Sprintf("Signal process %d?", p.PID), msg, dialog.Medium, options))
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

func (m Model) startTriage() (Model, tea.Cmd) {
	if m.backend == nil {
		return m, m.setToast(toastError, "Triage unavailable without a connected backend")
	}
	return m, tea.Batch(
		m.prepareTriageCmd(),
		m.setToast(toastInfo, "Preparing redacted diagnostic bundle…"),
	)
}

func (m Model) applyTriagePrepared(msg triagePreparedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Triage failed", msg.err))
	}
	next, cmd := m.scratchDraft("Triage diagnostics")
	next = next.withComposer(next.composer.SetValue(msg.bundle.Prompt))
	toast := "Triage bundle ready · review and send"
	if strings.TrimSpace(msg.bundle.Dir) != "" {
		toast = fmt.Sprintf("Triage bundle ready (%s) · review and send", msg.bundle.Dir)
	}
	return next, tea.Batch(cmd, next.setToast(toastSuccess, toast))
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
		doctorHostSection(report.Host),
		doctorProcessesSection(report.Processes),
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

func doctorHostSection(host DoctorHostHealth) statusSection {
	var rows []statusRow
	if host.CPUCores > 0 {
		cpuVal := fmt.Sprintf("%d cores", host.CPUCores)
		if host.CPULoad1m > 0 {
			cpuVal = fmt.Sprintf("%d cores · load %.2f", host.CPUCores, host.CPULoad1m)
		}
		rows = append(rows, statusRow{"CPU", cpuVal})
	}
	if host.MemoryTotalBytes > 0 {
		rows = append(rows, statusRow{
			"Memory",
			fmt.Sprintf("%.1f%% used (%s avail / %s)", host.MemoryUsedPercent, humanize.Bytes(host.MemoryAvailableBytes), humanize.Bytes(host.MemoryTotalBytes)),
		})
	}
	if host.DiskTotalBytes > 0 {
		rows = append(rows, statusRow{
			"Disk",
			fmt.Sprintf("%.1f%% used (%s avail / %s)", host.DiskUsedPercent, humanize.Bytes(host.DiskAvailableBytes), humanize.Bytes(host.DiskTotalBytes)),
		})
	}
	for _, w := range host.Warnings {
		val := w.Message
		if r := strings.TrimSpace(w.Resource); r != "" {
			val = fmt.Sprintf("[%s] %s", r, w.Message)
		}
		rows = append(rows, statusRow{
			label: "Warning",
			value: val,
		})
	}
	return statusSection{title: "Host", rows: rows}
}

func doctorProcessesSection(diag service.ProcessDiagnostics) statusSection {
	if !diag.Supported {
		if diag.RootPID == 0 && diag.Error == "" && len(diag.Processes) == 0 {
			return statusSection{title: "Child Processes"}
		}
		return statusSection{
			title: "Child Processes",
			rows:  []statusRow{{"Status", "Unsupported on this platform"}},
		}
	}
	if diag.Error != "" {
		return statusSection{
			title: "Child Processes",
			rows:  []statusRow{{"Error", diag.Error}},
		}
	}
	if len(diag.Processes) == 0 {
		return statusSection{
			title: "Child Processes",
			rows:  []statusRow{{"Active", fmt.Sprintf("None (root pid %d)", diag.RootPID)}},
		}
	}
	rows := make([]statusRow, 0, len(diag.Processes)+1)
	rows = append(rows, statusRow{"Active", fmt.Sprintf("%d (root pid %d · press s to signal)", len(diag.Processes), diag.RootPID)})
	for _, p := range diag.Processes {
		rows = append(rows, statusRow{
			label: fmt.Sprintf("pid %d", p.PID),
			value: fmt.Sprintf("[%s] d=%d · %.1f%% CPU · %s · %s · %s",
				p.Category,
				p.Depth,
				p.CPUPercent,
				humanize.Bytes(p.RSSBytes),
				formatDoctorElapsed(p.ElapsedMs),
				cmp.Or(p.Command, "(unknown)"),
			),
		})
	}
	return statusSection{title: "Child Processes", rows: rows}
}

func formatDoctorElapsed(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	d := (time.Duration(ms) * time.Millisecond).Truncate(time.Second)
	if d < time.Second {
		return "<1s"
	}
	return d.String()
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
