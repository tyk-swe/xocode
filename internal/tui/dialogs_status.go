package tui

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const statusLabelWidth = 20

type statusRow struct{ label, value string }

type statusSection struct {
	title string
	rows  []statusRow
}

type peerLinksState struct {
	loaded bool
	links  []domain.PeerLink
	err    string
}

type peerLinksLoadedMsg struct {
	links []domain.PeerLink
	err   error
}

func (m Model) loadPeerLinksCmd() tea.Cmd {
	if m.backend == nil {
		return nil
	}
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		links, err := backend.ListPeerLinks(ctx, false)
		return peerLinksLoadedMsg{links: links, err: err}
	}
}

func (m Model) applyPeerLinksLoaded(msg peerLinksLoadedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		m.peers.err = formatError(msg.err)
		m.bumpDomain(domainStatus)
		return m, nil
	}
	m.peers = peerLinksState{
		loaded: true,
		links:  msg.links,
	}
	m.bumpDomain(domainStatus)
	return m, nil
}

func (m Model) openStatus() (Model, tea.Cmd) {
	m = m.openTextWithDomains("Status", dialog.Large, domainStatus|domainThreadProj|domainThreads|domainProviders|domainMCP|domainTheme, statusBody)
	var cmds []tea.Cmd
	if m.backend != nil {
		cmds = append(cmds, m.loadMCPServersCmd(), m.loadPeerLinksCmd())
	}
	if dir := m.activeWorkspaceDir(); dir != "" {
		cmds = append(cmds, m.loadGitStatusCmd(dir))
	}
	return m, tea.Batch(cmds...)
}

func statusBody(m Model, width int) []string {
	return renderStatusSections(m, width, []statusSection{
		m.connectionStatusSection(), m.policyStatusSection(), m.threadStatus(), m.peerEnvironmentsSection(), m.mcpStatusSection(), m.compactionStatus(), m.gitStatusSection(), m.capabilityStatus(),
	})
}

func (m Model) peerEnvironmentsSection() statusSection {
	if !m.peers.loaded && m.peers.err == "" {
		return statusSection{}
	}
	if m.peers.err != "" && !m.peers.loaded {
		return statusSection{
			title: "Peer environments",
			rows:  []statusRow{{"Status", "unavailable (" + m.peers.err + ")"}},
		}
	}
	if len(m.peers.links) == 0 {
		return statusSection{
			title: "Peer environments",
			rows:  []statusRow{{"Linked", "none"}},
		}
	}
	rows := make([]statusRow, 0, len(m.peers.links))
	for _, peer := range m.peers.links {
		parts := []string{cmp.Or(string(peer.Status), string(domain.PeerLinkStatusUnverified))}
		if target := peer.DisplayTarget(); target != "" {
			parts = append(parts, target)
		}
		if scope := strings.TrimSpace(peer.GrantedScope); scope != "" {
			parts = append(parts, scope)
		}
		if envID := strings.TrimSpace(string(peer.EnvironmentID)); envID != "" {
			parts = append(parts, envID)
		}
		rows = append(rows, statusRow{
			label: cmp.Or(strings.TrimSpace(peer.Name), "(unnamed)"),
			value: strings.Join(parts, " · "),
		})
	}
	return statusSection{title: "Peer environments", rows: rows}
}

func renderStatusSections(m Model, width int, sections []statusSection) []string {
	heading := ui.Fg(m.palette.Muted).Bold(true)
	label, value := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text)
	var lines []string
	for _, section := range sections {
		var rows []string
		for _, row := range section.rows {
			if row.value == "" {
				continue
			}
			name := fmt.Sprintf("%-*s", statusLabelWidth, row.label)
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

func (m Model) connectionStatusSection() statusSection {
	if !m.connectionDegraded() {
		return statusSection{}
	}
	state := string(m.connState)
	return statusSection{title: "Connection", rows: []statusRow{
		{"Status", state},
		{"Detail", m.connMessage},
	}}
}

func (m Model) policyStatusSection() statusSection {
	policy := m.defaultConfig.ManagedPolicy
	if !policy.Active {
		return statusSection{}
	}
	rows := []statusRow{
		{"Source", policy.Source},
	}
	if policy.MaxRuntimeMode != "" {
		rows = append(rows, statusRow{"Max runtime mode", domain.RuntimeModeInfoFor(policy.MaxRuntimeMode).Label + " (" + string(policy.MaxRuntimeMode) + ")"})
	}
	if len(policy.AllowedDrivers) > 0 {
		drivers := make([]string, len(policy.AllowedDrivers))
		for i, d := range policy.AllowedDrivers {
			drivers[i] = string(d)
		}
		rows = append(rows, statusRow{"Allowed drivers", strings.Join(drivers, ", ")})
	}
	if policy.AllowRemote != nil {
		rows = append(rows, statusRow{"Remote server", yesNo(*policy.AllowRemote)})
	}
	if policy.AllowPairing != nil {
		rows = append(rows, statusRow{"Remote pairing", yesNo(*policy.AllowPairing)})
	}
	if policy.AllowExternalMCP != nil {
		rows = append(rows, statusRow{"External MCP", yesNo(*policy.AllowExternalMCP)})
	}
	if len(policy.LockedFields) > 0 {
		rows = append(rows, statusRow{"Locked fields", strings.Join(policy.LockedFields, ", ")})
	}
	return statusSection{title: "Managed policy (read-only)", rows: rows}
}

func (m Model) threadStatus() statusSection {
	instance, selection, runtime, interaction := m.currentSelectionSnapshot()
	speed := ""
	if isFastModeEnabled(selection.Options) {
		speed = "Fast"
	}
	permissions := domain.RuntimeModeInfoFor(runtime).Label
	if m.defaultConfig.ManagedPolicy.Active && m.defaultConfig.ManagedPolicy.MaxRuntimeMode != "" {
		permissions += fmt.Sprintf(" (max: %s · locked by policy)", domain.RuntimeModeInfoFor(m.defaultConfig.ManagedPolicy.MaxRuntimeMode).Label)
	}
	rows := []statusRow{
		{"Provider", m.providerDisplayName(instance)},
		{"Model", selection.Model},
		{"Effort", extractEffortFromOptions(selection.Options)},
		{"Speed", speed},
		{"Permissions", permissions},
		{"Interaction mode", interactionLabel(interaction)},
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
		statusRow{"Thread ID", string(thread.ID)},
		statusRow{"Branch", thread.Branch},
		statusRow{"Worktree", thread.WorktreePath},
		statusRow{"Forked from", forked},
	)}
}

func interactionLabel(mode domain.InteractionMode) string {
	if mode == domain.InteractionModePlan {
		return "Plan"
	}
	return "Build"
}

func (m Model) compactionStatus() statusSection {
	var rows []statusRow
	if m.activeProj != nil {
		var cacheExpiry string
		if usage := contextUsage(m.activeProj); usage != nil && usage.PromptCacheExpiresAt != nil {
			cacheExpiry = formatCacheExpiry(*usage.PromptCacheExpiresAt, time.Now())
		}
		rows = append(rows, statusRow{"Prompt cache expiry", cmp.Or(cacheExpiry, "not reported")})
	}
	comp := m.defaultConfig.Compaction
	handoffTokenCap := comp.EffectiveHandoffTokenCap()
	if resolved := handoff.ResolveTokenCap(comp.HandoffTokenCap, m.getenv); resolved > 0 {
		handoffTokenCap = resolved
	}
	rows = append(rows,
		statusRow{"Idle compaction", string(comp.EffectiveIdleMode())},
		statusRow{"Auto-compact", humanize.Comma(int64(comp.EffectiveAutoCompactTokens())) + " tokens"},
		statusRow{"Idle lead", fmt.Sprintf("%ds", int(comp.EffectiveIdleLead().Seconds()))},
		statusRow{"Handoff token cap", humanize.Comma(int64(handoffTokenCap)) + " tokens"},
	)
	return statusSection{title: "Compaction", rows: rows}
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
	rows := []statusRow{{"Context", context}}
	if m.activeProj != nil {
		if usage := contextUsage(m.activeProj); usage != nil {
			rows = append(rows,
				statusRow{"Input", tokenCount(usage.InputTokens)},
				statusRow{"Cached input", tokenCount(usage.CachedInputTokens)},
				statusRow{"Output", tokenCount(usage.OutputTokens)},
				statusRow{"Reasoning", tokenCount(usage.ReasoningOutputTokens)},
			)
		}
	}
	rows = append(rows, statusRow{"Cost", cost})
	if m.usage.report24h != nil && m.usage.report24h.Totals.Turns > 0 {
		rows = append(rows, statusRow{"Last 24h (all)", formatAggregateSummary(m.usage.report24h.Totals)})
	}
	if m.usage.report7d != nil && m.usage.report7d.Totals.Turns > 0 {
		rows = append(rows, statusRow{"Last 7d (all)", formatAggregateSummary(m.usage.report7d.Totals)})
	}
	return statusSection{title: "Usage", rows: rows}
}

func tokenCount(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	return humanize.Comma(int64(tokens))
}

func (m Model) gitStatusSection() statusSection {
	var extraRows []statusRow
	if p := m.findProject(m.activeProjectID()); p != nil && !p.Scratch {
		autoPull := "Disabled"
		if p.DefaultAutoPull != nil && *p.DefaultAutoPull {
			autoPull = "Enabled"
		}
		extraRows = append(extraRows, statusRow{"Auto-pull", autoPull})
	}
	if m.git.syncErr != "" {
		extraRows = append(extraRows, statusRow{"Sync error", m.git.syncErr})
	}
	if m.git.err != "" {
		rows := append([]statusRow{{"Unavailable", m.git.err}}, extraRows...)
		return statusSection{title: "Git", rows: rows}
	}
	status := m.git.status
	if status == nil {
		if len(extraRows) == 0 {
			return statusSection{}
		}
		return statusSection{title: "Git", rows: extraRows}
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
	rows := []statusRow{
		{"Branch", cmp.Or(branch, "(none)")},
		{"Base", status.BaseBranch},
		{"Upstream", upstream},
		{"Changes", changes},
		{"Checkout", checkout},
	}
	rows = append(rows, extraRows...)
	return statusSection{title: "Git", rows: rows}
}

func (m Model) capabilityStatus() statusSection {
	caps := m.activeCapabilities()
	if caps == nil {
		return statusSection{}
	}
	var modes []string
	for _, spec := range domain.RuntimeModes() {
		if caps.SupportsRuntimeMode(spec.Mode) {
			modes = append(modes, spec.Label)
		}
	}
	return statusSection{title: "Provider capabilities", rows: []statusRow{
		{"Steer a run", steeringSupport(*caps)},
		{"Interrupt", yesNo(caps.Turns.SupportsInterrupt)},
		{"Native fork", yesNo(caps.Threads.CanForkThread)},
		{"Native compaction", yesNo(caps.Context.CanCompactContext)},
		{"Rollback", yesNo(caps.CanRollbackWithConversation())},
		{"Plan mode", yesNo(caps.SupportsInteractionMode(domain.InteractionModePlan))},
		{"Subagents", yesNo(caps.Subagents.SupportsSubagents)},
		{"Permission modes", strings.Join(modes, ", ")},
	}}
}

func formatCacheExpiry(expiresAt, now time.Time) string {
	formatted := expiresAt.Local().Format("15:04:05")
	delta := expiresAt.Sub(now).Round(time.Second)
	if delta > 0 {
		return fmt.Sprintf("%s (in %s)", formatted, delta)
	}
	return fmt.Sprintf("%s (expired %s ago)", formatted, -delta)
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
