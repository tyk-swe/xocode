package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

const (
	toolsTabServers = "servers"
	toolsTabImport  = "import"
	toolsTabSkills  = "skills"
)

type toolsDialogState struct {
	loading      bool
	projectScope bool
	servers      []domain.MCPServerSummary
	discovered   []domain.DiscoveredMCPServer
	skills       []domain.SkillStatus
	err          string
}

type toolsLoadedMsg struct {
	servers    []domain.MCPServerSummary
	discovered []domain.DiscoveredMCPServer
	skills     []domain.SkillStatus
	err        error
}

type toolsMutatedMsg struct {
	notice string
	err    error
}

func (m Model) toolsProjectID() domain.ProjectID {
	if m.tools.projectScope {
		return m.activeProjectID()
	}
	return ""
}

func (m Model) loadToolsCmd() tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		servers, err := b.ListMCPServers(ctx, projectID)
		if err != nil {
			return toolsLoadedMsg{err: err}
		}
		discovered, discErr := b.DiscoverExternalMCPServers(ctx, projectID)
		if discErr != nil {
			discovered = nil
		}
		skills, skillErr := b.ListSkills(ctx, projectID)
		if skillErr != nil {
			skills = nil
		}
		return toolsLoadedMsg{
			servers:    servers,
			discovered: discovered,
			skills:     skills,
		}
	}
}

func (m Model) openTools() (Model, tea.Cmd) {
	m.tools.loading = true
	m.tools.err = ""
	if m.activeProjectID() == "" {
		m.tools.projectScope = false
	}
	m, cmd := m.openList("Tools", dialog.Large, listSource{
		items:   Model.toolsItems,
		note:    Model.toolsNote,
		tabs:    Model.toolsTabs,
		actions: Model.toolsActions,
	})
	return m, tea.Batch(cmd, m.loadToolsCmd())
}

func (m Model) toolsTabs() ([]dialog.Tab, string) {
	return []dialog.Tab{
		{Key: toolsTabServers, Label: fmt.Sprintf("Servers (%d)", len(m.tools.servers))},
		{Key: toolsTabImport, Label: fmt.Sprintf("Import (%d)", len(m.tools.discovered))},
		{Key: toolsTabSkills, Label: fmt.Sprintf("Skills (%d)", len(m.tools.skills))},
	}, toolsTabServers
}

func (m Model) toolsNote() string {
	scope := "Global"
	if m.tools.projectScope && m.activeProjectID() != "" {
		scope = "Project"
	}
	if m.tools.loading {
		return scope + " scope · loading MCP servers and skills…"
	}
	if m.tools.err != "" {
		return scope + " scope · error: " + m.tools.err
	}
	return scope + " scope · enter toggles/imports · tab switches tabs · changes apply on next session grant"
}

func (m Model) toolsActions() []dialog.Action[intent] {
	actions := []dialog.Action[intent]{
		modelAction("ctrl+a", "add", Model.openAddMCPServerForm),
		keyAction("alt+e", "eager", false, func(m Model, selected string) (Model, tea.Cmd) {
			name, ok := strings.CutPrefix(selected, "srv:")
			if !ok || name == "" {
				return m, nil
			}
			for _, srv := range m.tools.servers {
				if srv.Name == name {
					next := !srv.StartEager
					return m, m.toggleMCPServerCmd(domain.MCPServerToggleInput{
						ProjectID:  m.toolsProjectID(),
						Name:       name,
						StartEager: &next,
					})
				}
			}
			return m, nil
		}),
		keyAction("alt+l", "oauth login", false, func(m Model, selected string) (Model, tea.Cmd) {
			name, ok := strings.CutPrefix(selected, "srv:")
			if !ok || name == "" {
				return m, nil
			}
			return m, m.oauthLoginMCPServerCmd(name)
		}),
		keyAction("alt+o", "oauth logout", false, func(m Model, selected string) (Model, tea.Cmd) {
			name, ok := strings.CutPrefix(selected, "srv:")
			if !ok || name == "" {
				return m, nil
			}
			return m, m.oauthLogoutMCPServerCmd(name)
		}),
		keyAction("alt+d", "remove", true, func(m Model, selected string) (Model, tea.Cmd) {
			name, ok := strings.CutPrefix(selected, "srv:")
			if !ok || name == "" {
				return m, nil
			}
			return m, m.removeMCPServerCmd(name)
		}),
		modelAction("ctrl+r", "refresh", func(m Model) (Model, tea.Cmd) {
			m.tools.loading = true
			return m, m.loadToolsCmd()
		}),
	}
	if m.activeProjectID() != "" {
		actions = append(actions, toggleAction("alt+s", "project scope", m.tools.projectScope, func(m Model) (Model, tea.Cmd) {
			m.tools.projectScope = !m.tools.projectScope
			m.tools.loading = true
			return m, m.loadToolsCmd()
		}))
	}
	return actions
}

func (m Model) toolsItems() []dialog.Item[intent] {
	var items []dialog.Item[intent]

	if m.tools.loading && len(m.tools.servers) == 0 && len(m.tools.discovered) == 0 && len(m.tools.skills) == 0 {
		return []dialog.Item[intent]{
			{Title: "Loading tools…", Disabled: true, Tabs: []string{toolsTabServers, toolsTabImport, toolsTabSkills}},
		}
	}

	if len(m.tools.servers) == 0 {
		items = append(items, dialog.Item[intent]{
			Key:         "srv-empty",
			Title:       "No MCP servers configured",
			Description: "Press ctrl+a to add a server or switch to the Import tab",
			Disabled:    true,
			Tabs:        []string{toolsTabServers},
		})
	} else {
		for _, srv := range m.tools.servers {
			chosen := srv
			marker, color := "○", m.palette.Muted
			if srv.Enabled {
				marker, color = "✓", m.palette.Success
			}
			endpoint := srv.URL
			if srv.Type == "stdio" {
				endpoint = srv.Command
				if len(srv.Args) > 0 {
					endpoint += " " + strings.Join(srv.Args, " ")
				}
			}
			var hints []string
			hints = append(hints, srv.Type)
			if srv.Type == "stdio" {
				if srv.StartEager {
					hints = append(hints, "eager")
				} else {
					hints = append(hints, "lazy")
				}
			}
			if srv.OAuth.Configured {
				hints = append(hints, "oauth:"+string(srv.OAuth.State))
			}
			if srv.Gateway.Running {
				hints = append(hints, "running")
			}
			if srv.Scope == "project" {
				hints = append(hints, "project")
			}
			items = append(items, dialog.Item[intent]{
				Key:         "srv:" + srv.Name,
				Title:       srv.Name,
				Description: endpoint,
				Keywords:    strings.Join([]string{srv.Name, srv.Type, endpoint, srv.Scope, string(srv.OAuth.State)}, " "),
				Hint:        strings.Join(hints, " · "),
				Marker:      marker,
				MarkerColor: color,
				KeepOpen:    true,
				Tabs:        []string{toolsTabServers},
				Intent: func(m Model) (Model, tea.Cmd) {
					next := !chosen.Enabled
					return m, m.toggleMCPServerCmd(domain.MCPServerToggleInput{
						ProjectID: m.toolsProjectID(),
						Name:      chosen.Name,
						Enabled:   &next,
					})
				},
			})
		}
	}

	if len(m.tools.discovered) == 0 {
		items = append(items, dialog.Item[intent]{
			Key:         "imp-empty",
			Title:       "No external MCP servers discovered",
			Description: "Scans ~/.claude.json, .mcp.json, and ~/.codex/config.toml",
			Disabled:    true,
			Tabs:        []string{toolsTabImport},
		})
	} else {
		for _, disc := range m.tools.discovered {
			chosen := disc
			endpoint := disc.Transport.URL
			if disc.Transport.Type == "stdio" {
				endpoint = disc.Transport.Command
			}
			marker, color := "+", m.palette.Build
			hint := disc.Source + " · " + disc.Transport.Type
			if disc.AlreadyExists {
				marker, color = "✓", m.palette.Success
				hint += " · imported"
			}
			if len(disc.RedactedFields) > 0 {
				hint += " · secrets redacted"
			}
			items = append(items, dialog.Item[intent]{
				Key:         "imp:" + disc.Source + ":" + disc.RawName,
				Title:       disc.Name,
				Description: fmt.Sprintf("%s (%s)", endpoint, disc.SourcePath),
				Keywords:    strings.Join([]string{disc.Name, disc.RawName, disc.Source, disc.Transport.Type, endpoint}, " "),
				Hint:        hint,
				Marker:      marker,
				MarkerColor: color,
				Disabled:    !disc.NameValid,
				KeepOpen:    true,
				Tabs:        []string{toolsTabImport},
				Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.importMCPServerCmd(chosen)
				},
			})
		}
	}

	if len(m.tools.skills) == 0 {
		items = append(items, dialog.Item[intent]{
			Key:         "skill-empty",
			Title:       "No skills discovered",
			Description: "Skills are discovered from .agents/skills, .claude/skills, and .codex/skills",
			Disabled:    true,
			Tabs:        []string{toolsTabSkills},
		})
	} else {
		for _, sk := range m.tools.skills {
			chosen := sk
			marker, color := "✓", m.palette.Success
			hint := "enabled"
			if sk.Disabled {
				marker, color = "×", m.palette.Warning
				hint = "disabled"
			}
			if sk.ProjectOverride != nil {
				hint += " · project override"
			}
			items = append(items, dialog.Item[intent]{
				Key:         "skill:" + sk.Name,
				Title:       sk.Name,
				Description: sk.Path,
				Keywords:    strings.Join([]string{sk.Name, sk.Path, hint}, " "),
				Hint:        hint,
				Marker:      marker,
				MarkerColor: color,
				KeepOpen:    true,
				Tabs:        []string{toolsTabSkills},
				Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.setSkillDisabledCmd(chosen.Name, !chosen.Disabled)
				},
			})
		}
	}

	return items
}

func (m Model) openAddMCPServerForm() (Model, tea.Cmd) {
	fields := []dialog.Field{
		{Label: "Name", Placeholder: "e.g. github or linear", Required: true},
		{Label: "Transport", Choices: []string{"http", "stdio"}, Value: "http", Required: true},
		{Label: "URL or Command", Placeholder: "https://mcp.example.com/mcp or npx", Required: true},
		{Label: "Args (stdio, space-separated)", Placeholder: "-y @modelcontextprotocol/server-github"},
		{Label: "OAuth (http: yes/no)", Choices: []string{"no", "yes"}, Value: "no"},
	}
	form, cmd := dialog.NewForm(m.palette, "Add MCP server", "add", fields, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			name := strings.TrimSpace(values[0])
			transport := strings.TrimSpace(values[1])
			endpoint := strings.TrimSpace(values[2])
			rawArgs := strings.TrimSpace(values[3])
			useOAuth := strings.EqualFold(strings.TrimSpace(values[4]), "yes")

			enabled := true
			in := domain.MCPServerUpsertInput{
				ProjectID: m.toolsProjectID(),
				Name:      name,
				Enabled:   &enabled,
			}
			if transport == "stdio" {
				in.Command = endpoint
				if rawArgs != "" {
					in.Args = strings.Fields(rawArgs)
					in.ArgsSet = true
				}
			} else {
				in.URL = endpoint
				if useOAuth {
					oauthOn := true
					in.OAuthEnabled = &oauthOn
				}
			}
			return m, m.upsertMCPServerCmd(in)
		}
	})
	return m.pushDialog(form.WithNote("Secrets can be added via `xocode mcp servers edit` or OAuth login (alt+l)")), cmd
}

func (m Model) upsertMCPServerCmd(in domain.MCPServerUpsertInput) tea.Cmd {
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.UpsertMCPServer(ctx, in)
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("Saved MCP server %s", res.Name)}
	}
}

func (m Model) toggleMCPServerCmd(in domain.MCPServerToggleInput) tea.Cmd {
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.ToggleMCPServer(ctx, in)
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		startup := "lazy"
		if res.StartEager {
			startup = "eager"
		}
		state := "disabled"
		if res.Enabled {
			state = "enabled"
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("%s: %s (%s)", res.Name, state, startup)}
	}
}

func (m Model) removeMCPServerCmd(name string) tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		removed, err := b.RemoveMCPServer(ctx, domain.MCPServerRemoveInput{ProjectID: projectID, Name: name})
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		if !removed {
			return toolsMutatedMsg{err: fmt.Errorf("MCP server %q not found", name)}
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("Removed MCP server %s", name)}
	}
}

func (m Model) oauthLoginMCPServerCmd(name string) tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.MCPOAuthLogin(ctx, domain.MCPOAuthLoginInput{
			ProjectID: projectID,
			Name:      name,
			NoBrowser: false,
			Wait:      false,
		})
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("OAuth sign-in started for %s · %s", res.Name, res.AuthURL)}
	}
}

func (m Model) oauthLogoutMCPServerCmd(name string) tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.MCPOAuthLogout(ctx, domain.MCPOAuthLogoutInput{ProjectID: projectID, Name: name})
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("Signed out of %s", res.Name)}
	}
}

func (m Model) importMCPServerCmd(disc domain.DiscoveredMCPServer) tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.ImportExternalMCPServers(ctx, domain.ImportExternalMCPInput{
			ProjectID: projectID,
			Selections: []domain.MCPImportSelection{{
				Source:     disc.Source,
				SourcePath: disc.SourcePath,
				RawName:    disc.RawName,
				TargetName: disc.Name,
			}},
		})
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		if len(res.Imported) == 0 {
			return toolsMutatedMsg{err: fmt.Errorf("failed to import %s", disc.Name)}
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("Imported %s from %s", disc.Name, disc.Source)}
	}
}

func (m Model) setSkillDisabledCmd(name string, disabled bool) tea.Cmd {
	projectID := m.toolsProjectID()
	b, ctx := m.backend, m.ctx
	return func() tea.Msg {
		res, err := b.SetSkillDisabled(ctx, domain.SetSkillDisabledInput{
			ProjectID: projectID,
			Name:      name,
			Disabled:  disabled,
		})
		if err != nil {
			return toolsMutatedMsg{err: err}
		}
		verb := "Enabled"
		if res.Disabled {
			verb = "Disabled"
		}
		return toolsMutatedMsg{notice: fmt.Sprintf("%s skill %s", verb, res.Name)}
	}
}

func (m Model) applyToolsLoaded(msg toolsLoadedMsg) (Model, tea.Cmd) {
	m.tools.loading = false
	if msg.err != nil {
		m.tools.err = msg.err.Error()
		return m.refreshDialogs(), m.setToast(toastError, "Tools: "+msg.err.Error())
	}
	m.tools.err = ""
	m.tools.servers = msg.servers
	m.tools.discovered = msg.discovered
	m.tools.skills = msg.skills
	return m.refreshDialogs(), nil
}

func (m Model) applyToolsMutated(msg toolsMutatedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, msg.err.Error())
	}
	m.tools.loading = true
	return m, tea.Batch(m.setToast(toastSuccess, msg.notice), m.loadToolsCmd())
}
