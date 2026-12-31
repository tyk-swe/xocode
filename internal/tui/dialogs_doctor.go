package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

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
						p.Depth, p.CPUPercent, humanize.Bytes(p.RSSBytes), usererr.FormatDoctorProcessElapsed(p.ElapsedMs)),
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
		"PID %d (%s, depth %d)\nCPU: %.1f%% · RSS: %s · Elapsed: %s\nStart: %s\nCommand: %s",
		p.PID,
		p.Category,
		p.Depth,
		p.CPUPercent,
		humanize.Bytes(p.RSSBytes),
		usererr.FormatDoctorProcessElapsed(p.ElapsedMs),
		usererr.FormatDoctorProcessStart(p.StartTimeMs),
		cmp.Or(p.Command, "(unknown)"),
	)
	options := []dialog.ConfirmOption[intent]{
		{
			Label: "Cancel",
		},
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
	if m.backend == nil && m.offlineTriage == nil {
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
	if msg.offline || msg.bundle.Offline {
		return m.showOfflineTriageBundle(msg.bundle)
	}
	hadDraft := !m.composer.Empty()
	if hadDraft {
		m = m.withComposer(m.composer.StashDraft())
	}
	next, cmd := m.scratchDraft("Triage diagnostics")
	var syncCmd tea.Cmd
	if dir := strings.TrimSpace(msg.bundle.Dir); dir != "" {
		next.draft.AdditionalDirs = []string{dir}
		syncCmd = next.syncWorkspaceRoot()
	}
	next = next.stashAndSetComposer(msg.bundle.Prompt)
	toast := "Triage bundle ready · review and send"
	if dir := strings.TrimSpace(msg.bundle.Dir); dir != "" {
		toast = fmt.Sprintf("Triage bundle ready (%s) · review and send", dir)
	}
	if hadDraft {
		toast += " · previous draft stashed"
	}
	return next, tea.Batch(cmd, syncCmd, next.setToast(toastSuccess, toast))
}

func (m Model) showOfflineTriageBundle(bundle TriageBundle) (Model, tea.Cmd) {
	next := m.openText("Offline triage bundle", dialog.Large, func(m Model, width int) []string {
		label, value := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text)
		heading := ui.Fg(m.palette.Muted).Bold(true)
		lines := []string{
			value.Render("Backend unavailable. Generated a redacted diagnostic bundle locally."),
			"",
			heading.Render("Bundle files"),
		}
		addRow := func(name, path string) {
			if strings.TrimSpace(path) == "" {
				return
			}
			prefix := fmt.Sprintf("%-*s", statusLabelWidth, ui.Truncate(name, statusLabelWidth-1))
			for part := range strings.SplitSeq(ansi.Wrap(oneLine(path), max(width-statusLabelWidth, 1), ""), "\n") {
				lines = append(lines, label.Render(prefix)+value.Render(part))
				prefix = strings.Repeat(" ", statusLabelWidth)
			}
		}
		addRow("Directory", bundle.Dir)
		addRow("Context", bundle.ContextPath)
		addRow("Summary JSON", bundle.SummaryPath)
		addRow("Playbook", bundle.PlaybookPath)
		addRow("Prompt", bundle.PromptPath)
		lines = append(lines,
			"",
			heading.Render("Next steps"),
			value.Render("1. Review diagnostic-context.md and confirm no sensitive data is present."),
			value.Render("2. Run `xocode triage` in a terminal to launch a local agent CLI."),
			value.Render("3. Or open a GitHub issue at https://github.com/tyk-swe/xocode/issues/new and attach diagnostic-context.md."),
		)
		return lines
	})
	toast := "Offline triage bundle ready · run `xocode triage` to continue"
	if dir := strings.TrimSpace(bundle.Dir); dir != "" {
		toast = fmt.Sprintf("Offline triage bundle ready (%s) · run `xocode triage` to continue", dir)
	}
	return next, next.setToast(toastWarn, toast)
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
		doctorTailscaleServeSection(report.TailscaleServe),
		doctorHostSection(report.Host),
		doctorProcessesSection(report.Processes),
		doctorProvidersSection(report),
		doctorVCSSection(report.VCS),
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
	if report.AutoVacuum != "" {
		storageVal := fmt.Sprintf("auto_vacuum=%s · freelist %s · wal %s",
			report.AutoVacuum,
			humanize.Bytes(uint64(max(int64(0), report.FreelistBytes))),
			humanize.Bytes(uint64(max(int64(0), report.WALSizeBytes))),
		)
		if report.OfflineCompactionNeeded {
			storageVal += " · run `xocode doctor compact` offline"
		}
		rows = append(rows, statusRow{"Storage", storageVal})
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
	var tsHealth usererr.TailscaleServeHealth
	if report.TailscaleServe != nil {
		tsHealth = usererr.TailscaleServeHealth{
			Enabled:   report.TailscaleServe.Enabled,
			Degraded:  strings.EqualFold(report.TailscaleServe.Status, "degraded"),
			LastError: report.TailscaleServe.LastError,
		}
	}
	return usererr.DoctorHealthIssues(report.IntegrityCheck, report.Git.Available, hasAvailableProvider, tsHealth)
}

func doctorTailscaleServeSection(ts *DoctorTailscaleServeStatus) statusSection {
	if ts == nil || !ts.Enabled {
		return statusSection{title: "Tailscale Serve"}
	}
	rows := []statusRow{
		{"Status", cmp.Or(strings.TrimSpace(ts.Status), "unknown")},
		{"URL", ts.PublicURL},
	}
	if ts.ServePort > 0 {
		rows = append(rows, statusRow{"HTTPS port", strconv.Itoa(ts.ServePort)})
	}
	if ts.RouteHolder != "" {
		rows = append(rows, statusRow{"Route holder", ts.RouteHolder})
	}
	if !ts.LastCheckAt.IsZero() {
		rows = append(rows, statusRow{"Last check", ts.LastCheckAt.UTC().Format("2006-01-02T15:04:05Z")})
	}
	if !ts.LastHealthyAt.IsZero() {
		rows = append(rows, statusRow{"Last healthy", ts.LastHealthyAt.UTC().Format("2006-01-02T15:04:05Z")})
	}
	if ts.LastError != "" {
		rows = append(rows, statusRow{"Last error", ts.LastError})
	}
	return statusSection{title: "Tailscale Serve", rows: rows}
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
		if p.Compatibility != "" {
			parts = append(parts, string(p.Compatibility))
		}
		if p.ExecutablePath != "" {
			parts = append(parts, p.ExecutablePath)
		}
		if p.PolicyDetail != "" && p.Compatibility != "" && p.Compatibility != "supported" {
			parts = append(parts, p.PolicyDetail)
		}
		if p.Remediation != "" {
			parts = append(parts, p.Remediation)
		} else if p.PackageManagerHint != "" {
			parts = append(parts, p.PackageManagerHint)
		}
		if p.Error != "" && p.Remediation == "" {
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

func doctorVCSSection(vcs DoctorVCSStatus) statusSection {
	if !vcs.Enabled && vcs.TrackedRepos == 0 && len(vcs.Repos) == 0 {
		return statusSection{}
	}
	mode := "disabled"
	if vcs.Enabled {
		mode = fmt.Sprintf("enabled (%ds interval)", vcs.FetchIntervalSeconds)
	}
	rows := []statusRow{
		{"Background fetch", mode},
		{"Tracked repos", fmt.Sprintf("%d (%d failing)", vcs.TrackedRepos, vcs.FailingRepos)},
	}
	for _, r := range vcs.Repos {
		var parts []string
		switch {
		case r.LastFetchError != "":
			parts = append(parts, fmt.Sprintf("fetch failing (streak %d): %s", r.FailureStreak, r.LastFetchError))
		case !r.LastFetchSuccessAt.IsZero():
			parts = append(parts, "fetch ok")
		case vcs.Enabled:
			parts = append(parts, "fetch pending")
		default:
			parts = append(parts, "fetch disabled")
		}
		if r.LastAutoPullError != "" {
			parts = append(parts, "auto-pull error: "+r.LastAutoPullError)
		} else if r.LastAutoPullSkip != "" {
			parts = append(parts, "auto-pull skipped: "+r.LastAutoPullSkip)
		}
		label := r.RepoRoot
		if idx := strings.LastIndex(label, "/"); idx >= 0 && idx+1 < len(label) {
			label = label[idx+1:]
		}
		rows = append(rows, statusRow{
			label: cmp.Or(label, r.RepoRoot),
			value: strings.Join(parts, " · "),
		})
	}
	return statusSection{title: "VCS sync", rows: rows}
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
	if report.LastWorktreeCleanup != nil {
		var skipped []DoctorOrphanWorktree
		for _, o := range report.LastWorktreeCleanup.Orphans {
			if !o.Cleaned {
				skipped = append(skipped, o)
			}
		}
		rows = append(rows, statusRow{
			"Worktree cleanup",
			usererr.FormatDoctorLastWorktreeCleanup(
				report.LastWorktreeCleanup.RanAt,
				report.LastWorktreeCleanup.Evaluated,
				report.LastWorktreeCleanup.Enqueued,
				report.LastWorktreeCleanup.OrphansCleaned,
				len(skipped),
			),
		})
		if len(skipped) > 0 {
			rows = append(rows, statusRow{
				"Skipped orphans",
				fmt.Sprintf("%d · inspect paths manually or press f to retry", len(skipped)),
			})
			for _, o := range skipped {
				rows = append(rows, statusRow{
					"Skipped orphan",
					fmt.Sprintf("%s (%s)", o.Path, cmp.Or(strings.TrimSpace(o.Reason), "skipped")),
				})
			}
		}
	}
	return statusSection{title: "State", rows: rows}
}

func doctorFixSection(fix DoctorFixSummary) statusSection {
	rows := []statusRow{
		{"Database compacted", yesNo(fix.Vacuumed)},
		{"Cleaned queue items", fmt.Sprintf("%d", fix.PrunedOutboxRows)},
		{"Cleaned checkpoints", fmt.Sprintf("%d", fix.PrunedCheckpointRefs)},
		{"Cleaned worktrees", fmt.Sprintf("%d", fix.PrunedWorktreeRepos)},
		{"Cleaned orphans", fmt.Sprintf("%d", fix.CleanedOrphanWorktrees)},
		{"Skipped orphans", fmt.Sprintf("%d", fix.SkippedOrphanWorktrees)},
	}
	if fix.PagesReclaimed > 0 {
		rows = append(rows, statusRow{"Pages reclaimed", fmt.Sprintf("%d", fix.PagesReclaimed)})
	}
	if fix.DeferredByWAL {
		rows = append(rows, statusRow{"Incremental vacuum", "paused (WAL limit reached)"})
	}
	if fix.OfflineCompactionNeeded {
		rows = append(rows, statusRow{"Offline compaction", "needed (stop server, run `xocode doctor compact`)"})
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
			value: fmt.Sprintf("[%s] depth %d · %.1f%% CPU · %s · %s · %s",
				p.Category,
				p.Depth,
				p.CPUPercent,
				humanize.Bytes(p.RSSBytes),
				usererr.FormatDoctorProcessElapsed(p.ElapsedMs),
				cmp.Or(p.Command, "(unknown)"),
			),
		})
	}
	return statusSection{title: "Child Processes", rows: rows}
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
