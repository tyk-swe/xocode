package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/browser"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type mcpState struct {
	loading     bool
	loaded      bool
	servers     []domain.MCPServerView
	activeCount int
	errorCount  int
	err         string
	health      map[string]domain.MCPHealthStatus
	testing     map[string]bool
	oauthBusy   string
}

type mcpServersLoadedMsg struct {
	result domain.MCPServerListResult
	err    error
}

type mcpServerToggledMsg struct {
	name  string
	scope domain.MCPScope
	view  domain.MCPServerView
	err   error
}

type mcpServerTestedMsg struct {
	name   string
	status domain.MCPHealthStatus
	err    error
}

type mcpOAuthStartedMsg struct {
	name   string
	result domain.MCPOAuthStartResult
	err    error
}

type mcpOAuthCompletedMsg struct {
	name   string
	flowID string
	status domain.MCPOAuthStatus
	err    error
}

type mcpOAuthCanceledMsg struct {
	name     string
	flowID   string
	canceled bool
	err      error
}

type mcpOAuthBrowserOpenedMsg struct {
	name string
	err  error
}

type mcpOAuthLoggedOutMsg struct {
	name   string
	status domain.MCPOAuthStatus
	err    error
}

func (m Model) mcpTarget() domain.MCPServerTarget {
	return domain.MCPServerTarget{
		ProjectID: m.activeProjectID(),
		ThreadID:  m.activeThreadID,
	}
}

func (m Model) loadMCPServersCmd() tea.Cmd {
	if m.backend == nil {
		return nil
	}
	target := m.mcpTarget()
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		res, err := backend.ListMCPServers(ctx, target)
		return mcpServersLoadedMsg{result: res, err: err}
	}
}

func (m Model) toggleMCPServerCmd(name string, target domain.MCPServerTarget, enabled bool) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		view, err := backend.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
			Name:    name,
			Target:  target,
			Enabled: enabled,
		})
		return mcpServerToggledMsg{name: name, scope: target.Scope(), view: view, err: err}
	}
}

func (m Model) testMCPServerCmd(name string) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	target := m.mcpTarget()
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		status, err := backend.TestMCPServer(ctx, domain.MCPServerTestInput{
			Name:   name,
			Target: target,
		})
		return mcpServerTestedMsg{name: name, status: status, err: err}
	}
}

func (m Model) startMCPOAuthCmd(name string) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	target := m.mcpTarget()
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		res, err := backend.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{
			Name:      name,
			Target:    target,
			NoBrowser: true,
		})
		return mcpOAuthStartedMsg{name: name, result: res, err: err}
	}
}

func (m Model) completeMCPOAuthCmd(name, flowID, code, state string) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		status, err := backend.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
			FlowID: flowID,
			Code:   code,
			State:  state,
		})
		return mcpOAuthCompletedMsg{name: name, flowID: flowID, status: status, err: err}
	}
}

func (m Model) cancelMCPOAuthCmd(name, flowID string) tea.Cmd {
	if m.backend == nil || strings.TrimSpace(flowID) == "" {
		return nil
	}
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		canceled, err := backend.CancelMCPOAuth(ctx, domain.MCPOAuthCancelInput{
			FlowID: flowID,
		})
		return mcpOAuthCanceledMsg{name: name, flowID: flowID, canceled: canceled, err: err}
	}
}

func (m Model) openOAuthBrowserCmd(name, rawURL string) tea.Cmd {
	opener := m.browserOpener
	if opener == nil {
		opener = browser.OpenURL
	}
	return func() tea.Msg {
		return mcpOAuthBrowserOpenedMsg{name: name, err: opener(rawURL)}
	}
}

func (m Model) logoutMCPOAuthCmd(name string) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	target := m.mcpTarget()
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		status, err := backend.LogoutMCPOAuth(ctx, domain.MCPOAuthLogoutInput{
			Name:   name,
			Target: target,
		})
		return mcpOAuthLoggedOutMsg{name: name, status: status, err: err}
	}
}

func (m Model) openMCP() (Model, tea.Cmd) {
	if m.backend == nil {
		m.mcp.loading = false
		m.mcp.err = "backend unavailable"
	} else {
		m.mcp.loading = true
		m.mcp.err = ""
	}
	m.bumpDomain(domainMCP)
	m, cmd := m.openList("MCP servers", dialog.Large, listSource{
		domains: domainMCP | domainTheme,
		items:   Model.mcpItems,
		note:    Model.mcpNote,
	},
		keyAction(keymap.DialogTest, "test", false, func(m Model, selected string) (Model, tea.Cmd) {
			if selected == "" {
				return m, nil
			}
			return m.startMCPTest(selected)
		}),
		modelAction(keymap.DialogRefresh, "refresh", func(m Model) (Model, tea.Cmd) {
			if m.backend == nil {
				m.mcp.loading = false
				m.mcp.err = "backend unavailable"
				m.bumpDomain(domainMCP)
				return m, nil
			}
			m.mcp.loading = true
			m.mcp.err = ""
			m.bumpDomain(domainMCP)
			return m, m.loadMCPServersCmd()
		}),
	)
	return m, tea.Batch(cmd, m.loadMCPServersCmd())
}

func (m Model) mcpNote() string {
	switch {
	case m.mcp.oauthBusy != "":
		return "Authenticating " + m.mcp.oauthBusy + "…"
	case m.mcp.loading && len(m.mcp.servers) > 0:
		return "Refreshing MCP servers…"
	case m.mcp.err != "" && len(m.mcp.servers) > 0:
		return "Refresh failed: " + m.mcp.err
	case len(m.mcp.servers) == 0:
		return "Add client MCP servers with 'xocode mcp add <name> ...'"
	default:
		summary := fmt.Sprintf("%d active", m.mcp.activeCount)
		if m.mcp.errorCount > 0 {
			summary += " · " + pluralize(m.mcp.errorCount, "error")
		}
		return summary + " · Enter for actions · " + keymap.DialogTest + " to test"
	}
}

func (m Model) mcpItems() []dialog.Item[intent] {
	if m.mcp.loading && !m.mcp.loaded && len(m.mcp.servers) == 0 {
		return []dialog.Item[intent]{{Title: "Loading MCP servers…", Disabled: true}}
	}
	if m.mcp.err != "" && len(m.mcp.servers) == 0 {
		return []dialog.Item[intent]{{
			Title:       "Failed to load MCP servers",
			Description: m.mcp.err,
			Hint:        keymap.DialogRefresh + " to retry",
			Disabled:    true,
		}}
	}
	if len(m.mcp.servers) == 0 {
		return []dialog.Item[intent]{{
			Title:       "No client MCP servers configured",
			Description: "Run 'xocode mcp add <name> --command ...' or '--url ...' to add one",
			Disabled:    true,
		}}
	}
	items := make([]dialog.Item[intent], 0, len(m.mcp.servers))
	for _, srv := range m.mcp.servers {
		chosen := srv
		marker := "○"
		markerColor := m.palette.Muted
		if srv.Enabled {
			marker = "✓"
			markerColor = m.palette.Success
		}
		if len(srv.ResolutionErrors) > 0 {
			marker = "✗"
			markerColor = m.palette.Error
		}
		if health, ok := m.mcp.health[srv.Name]; ok && !health.OK {
			marker = "✗"
			markerColor = m.palette.Error
		}

		var descParts []string
		if srv.Transport.Type == "stdio" {
			descParts = append(descParts, "stdio: "+srv.Transport.Command)
		} else {
			descParts = append(descParts, "http: "+srv.Transport.URL)
		}
		if srv.OAuth.Configured {
			switch {
			case srv.OAuth.Error != "":
				descParts = append(descParts, "oauth error")
			case !srv.OAuth.Authenticated:
				descParts = append(descParts, "oauth login required")
			case srv.OAuth.Expired:
				descParts = append(descParts, "oauth expired")
			default:
				descParts = append(descParts, "oauth ok")
			}
		}
		if m.mcp.testing[srv.Name] {
			descParts = append(descParts, "testing…")
		} else if health, ok := m.mcp.health[srv.Name]; ok {
			if health.OK {
				descParts = append(descParts, fmt.Sprintf("ok %dms (%d tools)", health.LatencyMs, health.ToolCount))
			} else {
				descParts = append(descParts, "probe failed: "+health.Error)
			}
		}
		if len(srv.ResolutionErrors) > 0 {
			descParts = append(descParts, srv.ResolutionErrors[0].Message)
		}

		hint := formatTUIWarningScope(srv)
		if !srv.Enabled {
			hint += " · disabled"
		}

		items = append(items, dialog.Item[intent]{
			Key:         srv.Name,
			Title:       srv.Name,
			Description: strings.Join(descParts, " · "),
			Keywords:    strings.Join([]string{srv.Name, srv.Transport.Type, srv.Transport.Command, srv.Transport.URL, string(srv.DefinedIn)}, " "),
			Hint:        hint,
			Marker:      marker,
			MarkerColor: markerColor,
			KeepOpen:    true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.openMCPServerActions(chosen)
			},
		})
	}
	return items
}

func formatTUIWarningScope(srv domain.MCPServerView) string {
	if len(srv.OverriddenIn) == 0 {
		return string(srv.DefinedIn)
	}
	parts := make([]string, 0, len(srv.OverriddenIn))
	for _, sc := range srv.OverriddenIn {
		parts = append(parts, string(sc))
	}
	return fmt.Sprintf("%s (%s)", srv.DefinedIn, strings.Join(parts, "+"))
}

func mcpScopeToggleAction(srv domain.MCPServerView, scope domain.MCPScope, suffix string, target domain.MCPServerTarget) dialog.Item[intent] {
	currentEnabled := srv.Enabled
	if scoped, ok := srv.ScopeEnabled[scope]; ok {
		currentEnabled = scoped
	}
	nextEnabled := !currentEnabled
	toggleWord := "Enable"
	if currentEnabled {
		toggleWord = "Disable"
	}
	item := option(toggleWord+" "+suffix, func(m Model) (Model, tea.Cmd) {
		return m, m.toggleMCPServerCmd(srv.Name, target, nextEnabled)
	})
	item.Transition = dialog.TransitionPop
	return item
}

func (m Model) openMCPServerActions(srv domain.MCPServerView) (Model, tea.Cmd) {
	testAction := option("Test connection", func(m Model) (Model, tea.Cmd) {
		return m.startMCPTest(srv.Name)
	})
	testAction.Transition = dialog.TransitionPop
	items := []dialog.Item[intent]{
		option("Inspect details", func(m Model) (Model, tea.Cmd) {
			return m.details("MCP: "+srv.Name, formatTUIMCPDetails(srv, m.mcp.health[srv.Name])), nil
		}),
		testAction,
	}
	if m.activeThreadID != "" {
		tid := m.activeThreadID
		pid := m.activeProjectID()
		items = append(items, mcpScopeToggleAction(srv, domain.MCPScopeThread, "for this thread", domain.MCPServerTarget{ProjectID: pid, ThreadID: tid}))
	}
	if pid := m.activeProjectID(); pid != "" {
		items = append(items, mcpScopeToggleAction(srv, domain.MCPScopeProject, "for this project", domain.MCPServerTarget{ProjectID: pid}))
	}
	if srv.DefinedIn == domain.MCPScopeGlobal {
		items = append(items, mcpScopeToggleAction(srv, domain.MCPScopeGlobal, "globally", domain.MCPServerTarget{}))
	}

	if srv.OAuth.Configured {
		loginAction := option("OAuth login", func(m Model) (Model, tea.Cmd) {
			if m.backend == nil {
				return m, m.setToast(toastError, "Backend unavailable")
			}
			m.mcp.oauthBusy = srv.Name
			m.bumpDomain(domainMCP)
			return m, tea.Batch(
				m.setToast(toastInfo, "Starting OAuth login for "+srv.Name+"…"),
				m.startMCPOAuthCmd(srv.Name),
			)
		})
		loginAction.Transition = dialog.TransitionPop
		items = append(items, loginAction)
		if srv.OAuth.Authenticated {
			logoutAction := option("OAuth logout", func(m Model) (Model, tea.Cmd) {
				if m.backend == nil {
					return m, m.setToast(toastError, "Backend unavailable")
				}
				m.mcp.oauthBusy = srv.Name
				m.bumpDomain(domainMCP)
				return m, tea.Batch(
					m.setToast(toastInfo, "Removing OAuth credentials for "+srv.Name+"…"),
					m.logoutMCPOAuthCmd(srv.Name),
				)
			})
			logoutAction.Transition = dialog.TransitionPop
			items = append(items, logoutAction)
		}
	}

	subtitle := srv.Transport.Type
	if srv.Transport.Type == "stdio" {
		subtitle += " · " + srv.Transport.Command
	} else {
		subtitle += " · " + srv.Transport.URL
	}
	return m.menu("MCP: "+srv.Name, subtitle, items)
}

func (m Model) startMCPTest(name string) (Model, tea.Cmd) {
	if m.backend == nil {
		return m, m.setToast(toastError, "Backend unavailable")
	}
	nextTesting := maps.Clone(m.mcp.testing)
	if nextTesting == nil {
		nextTesting = make(map[string]bool)
	}
	nextTesting[name] = true
	m.mcp.testing = nextTesting
	m.bumpDomain(domainMCP)
	return m, tea.Batch(
		m.setToast(toastInfo, "Testing MCP server "+name+"…"),
		m.testMCPServerCmd(name),
	)
}

func (m Model) applyMCPServersLoaded(msg mcpServersLoadedMsg) (Model, tea.Cmd) {
	m.mcp.loading = false
	if msg.err != nil {
		m.mcp.err = formatError(msg.err)
		m.bumpDomain(domainMCP)
		return m, nil
	}
	m.mcp.loaded = true
	m.mcp.err = ""
	m.mcp.servers = msg.result.Servers
	m.mcp.activeCount = msg.result.ActiveCount
	m.mcp.errorCount = msg.result.ErrorCount
	m.bumpDomain(domainMCP)
	return m, nil
}

func (m Model) applyMCPServerToggled(msg mcpServerToggledMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("MCP toggle failed", msg.err))
	}
	state := "disabled"
	if msg.view.Enabled {
		state = "enabled"
	}
	return m, tea.Batch(
		m.setToast(toastSuccess, fmt.Sprintf("MCP %s %s (%s)", msg.name, state, msg.scope)),
		m.loadMCPServersCmd(),
	)
}

func (m Model) applyMCPServerTested(msg mcpServerTestedMsg) (Model, tea.Cmd) {
	nextTesting := maps.Clone(m.mcp.testing)
	delete(nextTesting, msg.name)
	m.mcp.testing = nextTesting
	if msg.err != nil {
		m.bumpDomain(domainMCP)
		return m, m.setToast(toastError, formatErrorWithContext("MCP test failed", msg.err))
	}
	nextHealth := maps.Clone(m.mcp.health)
	if nextHealth == nil {
		nextHealth = make(map[string]domain.MCPHealthStatus)
	}
	nextHealth[msg.name] = msg.status
	m.mcp.health = nextHealth
	m.bumpDomain(domainMCP)
	if msg.status.OK {
		return m, m.setToast(toastSuccess, fmt.Sprintf("MCP %s OK (%dms, %d tools)", msg.name, msg.status.LatencyMs, msg.status.ToolCount))
	}
	return m, m.setToast(toastError, fmt.Sprintf("MCP %s failed: %s", msg.name, msg.status.Error))
}

type oauthMenuDialog struct {
	dialog.Select[intent]
	flowID    string
	onDismiss func(Model) (Model, tea.Cmd)
}

func (d oauthMenuDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	d.Select = d.WithPalette(palette)
	return d
}

func (d oauthMenuDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := d.Select.Update(msg, screen)
	if updated, ok := next.(dialog.Select[intent]); ok {
		d.Select = updated
	}
	return d, cmd, result
}

func (m Model) applyMCPOAuthStarted(msg mcpOAuthStartedMsg) (Model, tea.Cmd) {
	m.mcp.oauthBusy = ""
	m.bumpDomain(domainMCP)
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("OAuth start failed", msg.err))
	}
	started := msg.result
	waitAction := option("Wait for browser callback", func(m Model) (Model, tea.Cmd) {
		if m.backend == nil {
			return m, m.setToast(toastError, "Backend unavailable")
		}
		m.mcp.oauthBusy = started.ServerName
		m.bumpDomain(domainMCP)
		return m, tea.Batch(
			m.setToast(toastInfo, "Waiting for OAuth callback for "+started.ServerName+"…"),
			m.completeMCPOAuthCmd(started.ServerName, started.FlowID, "", ""),
		)
	})
	waitAction.Transition = dialog.TransitionPop
	cancelAction := option("Cancel login", func(m Model) (Model, tea.Cmd) {
		return m, m.cancelMCPOAuthCmd(started.ServerName, started.FlowID)
	})
	cancelAction.Transition = dialog.TransitionPop
	items := []dialog.Item[intent]{
		{
			Key:      "Open in browser",
			Title:    "Open in browser",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, m.openOAuthBrowserCmd(started.ServerName, started.AuthorizationURL)
			},
		},
		{
			Key:      "Copy authorization URL",
			Title:    "Copy authorization URL",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, m.copyToClipboard("authorization URL", started.AuthorizationURL)
			},
		},
		{
			Key:      "View authorization URL and instructions",
			Title:    "View authorization URL and instructions",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				body := fmt.Sprintf("Authorization URL:\n%s\n\nCallback URL:\n%s\n\nInstructions:\n%s",
					started.AuthorizationURL, cmp.Or(started.CallbackURL, "(custom)"), started.Instructions)
				return m.openTextWithDomains(
					ui.Sanitize("OAuth: "+started.ServerName),
					dialog.Large,
					domainTheme,
					func(_ Model, width int) []string {
						return strings.Split(ansi.Wrap(ui.SanitizeText(body), width, ""), "\n")
					},
					modelAction("c", "copy URL", func(m Model) (Model, tea.Cmd) {
						return m, m.copyToClipboard("authorization URL", started.AuthorizationURL)
					}),
				), nil
			},
		},
		waitAction,
		{
			Key:      "Paste callback URL or code + state",
			Title:    "Paste callback URL or code + state",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.form("Complete OAuth: "+started.ServerName, []dialog.Field{
					{Label: "Code or callback URL", Placeholder: "Paste full callback URL, code=...&state=..., or code", Required: true},
					{Label: "State (optional if in URL)", Placeholder: "OAuth state value (required for bare code)", Required: false},
				}, func(v []string) intent {
					return func(m Model) (Model, tea.Cmd) {
						if m.backend == nil {
							return m, m.setToast(toastError, "Backend unavailable")
						}
						m.mcp.oauthBusy = started.ServerName
						m.bumpDomain(domainMCP)
						return m, tea.Batch(
							m.setToast(toastInfo, "Completing OAuth for "+started.ServerName+"…"),
							m.completeMCPOAuthCmd(started.ServerName, started.FlowID, v[0], v[1]),
						)
					}
				})
			},
		},
		cancelAction,
	}
	list, cmd := dialog.NewSelect(m.palette, ui.Sanitize("OAuth login: "+started.ServerName), dialog.Large, items)
	menu := oauthMenuDialog{
		Select: list.WithNote(ui.SanitizeText(started.AuthorizationURL)),
		flowID: started.FlowID,
		onDismiss: func(m Model) (Model, tea.Cmd) {
			return m, m.cancelMCPOAuthCmd(started.ServerName, started.FlowID)
		},
	}
	return m.pushDialog(menu), cmd
}

func (m Model) applyMCPOAuthCompleted(msg mcpOAuthCompletedMsg) (Model, tea.Cmd) {
	m.mcp.oauthBusy = ""
	m.bumpDomain(domainMCP)
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("OAuth failed", msg.err))
	}
	if msg.flowID != "" {
		m.dialogs = slices.DeleteFunc(slices.Clone(m.dialogs), func(d dialog.Dialog[intent]) bool {
			menu, ok := d.(oauthMenuDialog)
			return ok && menu.flowID == msg.flowID
		})
	}
	return m, tea.Batch(
		m.setToast(toastSuccess, "OAuth authenticated for "+msg.name),
		m.loadMCPServersCmd(),
	)
}

func (m Model) applyMCPOAuthCanceled(msg mcpOAuthCanceledMsg) (Model, tea.Cmd) {
	if m.mcp.oauthBusy == msg.name {
		m.mcp.oauthBusy = ""
		m.bumpDomain(domainMCP)
	}
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("OAuth cancel failed", msg.err))
	}
	if msg.canceled {
		return m, m.setToast(toastInfo, "Canceled OAuth login for "+msg.name)
	}
	return m, nil
}

func (m Model) applyMCPOAuthBrowserOpened(msg mcpOAuthBrowserOpenedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Could not open browser", msg.err))
	}
	return m, m.setToast(toastInfo, "Opened browser for "+msg.name+" OAuth login")
}

func (m Model) applyMCPOAuthLoggedOut(msg mcpOAuthLoggedOutMsg) (Model, tea.Cmd) {
	m.mcp.oauthBusy = ""
	m.bumpDomain(domainMCP)
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("OAuth logout failed", msg.err))
	}
	return m, tea.Batch(
		m.setToast(toastSuccess, "Removed OAuth credentials for "+msg.name),
		m.loadMCPServersCmd(),
	)
}

func (m Model) mcpStatusSection() statusSection {
	if !m.mcp.loaded && m.mcp.err == "" {
		return statusSection{}
	}
	if m.mcp.err != "" && !m.mcp.loaded {
		return statusSection{
			title: "MCP",
			rows:  []statusRow{{"Servers", "unavailable (" + m.mcp.err + ") · /mcp"}},
		}
	}
	summary := "none configured · /mcp"
	if len(m.mcp.servers) > 0 {
		parts := []string{fmt.Sprintf("%d active", m.mcp.activeCount)}
		if m.mcp.errorCount > 0 {
			parts = append(parts, pluralize(m.mcp.errorCount, "error"))
		}
		parts = append(parts, "/mcp")
		summary = strings.Join(parts, " · ")
	}
	return statusSection{
		title: "MCP",
		rows:  []statusRow{{"Servers", summary}},
	}
}

func formatTUIMCPDetails(srv domain.MCPServerView, health domain.MCPHealthStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Name:      %s\n", srv.Name)
	fmt.Fprintf(&b, "Enabled:   %s\n", yesNo(srv.Enabled))
	fmt.Fprintf(&b, "Scope:     %s\n", formatTUIWarningScope(srv))
	fmt.Fprintf(&b, "Transport: %s\n", srv.Transport.Type)
	if srv.Transport.Type == "stdio" {
		fmt.Fprintf(&b, "Command:   %s\n", srv.Transport.Command)
		if len(srv.Transport.Args) > 0 {
			fmt.Fprintf(&b, "Args:      %s\n", strings.Join(srv.Transport.Args, " "))
		}
		if len(srv.Transport.Env) > 0 {
			b.WriteString("\nEnvironment:\n")
			for _, v := range srv.Transport.Env {
				fmt.Fprintf(&b, "  %s = %s\n", v.Name, formatTUIMCPVar(v))
			}
		}
	} else {
		fmt.Fprintf(&b, "URL:       %s\n", srv.Transport.URL)
		if len(srv.Transport.Headers) > 0 {
			b.WriteString("\nHeaders:\n")
			for _, v := range srv.Transport.Headers {
				fmt.Fprintf(&b, "  %s: %s\n", v.Name, formatTUIMCPVar(v))
			}
		}
		if srv.OAuth.Configured {
			b.WriteString("\nOAuth:\n")
			fmt.Fprintf(&b, "  Authenticated: %s\n", yesNo(srv.OAuth.Authenticated))
			if srv.OAuth.ClientID != "" {
				fmt.Fprintf(&b, "  Client ID:     %s\n", srv.OAuth.ClientID)
			}
			if srv.OAuth.ExpiresAt != nil {
				fmt.Fprintf(&b, "  Expires At:    %s\n", srv.OAuth.ExpiresAt.UTC().Format(time.RFC3339))
			}
			if srv.OAuth.HasRefreshToken {
				b.WriteString("  Refreshable:   yes\n")
			}
			if srv.OAuth.Error != "" {
				fmt.Fprintf(&b, "  Error:         %s\n", srv.OAuth.Error)
			}
		}
	}
	if !health.CheckedAt.IsZero() {
		b.WriteString("\nLast health check:\n")
		if health.OK {
			fmt.Fprintf(&b, "  Status: OK (%dms, %d tools)\n", health.LatencyMs, health.ToolCount)
		} else {
			fmt.Fprintf(&b, "  Status: FAILED (%dms)\n  Error:  %s\n", health.LatencyMs, health.Error)
		}
	}
	if len(srv.ResolutionErrors) > 0 {
		b.WriteString("\nResolution errors:\n")
		for _, resErr := range srv.ResolutionErrors {
			fmt.Fprintf(&b, "  - %s\n", resErr.Message)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatTUIMCPVar(v domain.MCPServerVariable) string {
	if domain.IsSensitiveMCPVariable(v) {
		if v.SecretRef != "" {
			if v.Prefix != "" {
				return fmt.Sprintf("%s<secret:%s>", v.Prefix, v.SecretRef)
			}
			return fmt.Sprintf("<secret:%s>", v.SecretRef)
		}
		return "<redacted>"
	}
	return v.Value
}
