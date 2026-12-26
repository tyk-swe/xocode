package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

type connectState struct {
	loading    bool
	installing string
	agents     []ACPRegistryAgent
	err        string
}

func (m Model) openConnect() (Model, tea.Cmd) {
	m.connect.loading = true
	m.connect.err = ""
	m.bumpDomain(domainConnect)
	m, cmd := m.openList("Connect provider", dialog.Large, listSource{
		connect: true,
		domains: domainConnect | domainProviders | domainTheme,
		items:   Model.connectItems,
		note:    Model.connectNote,
	},
		modelAction(keymap.DialogRefresh, "refresh", func(m Model) (Model, tea.Cmd) {
			if m.connect.installing != "" {
				return m, nil
			}
			m.connect.loading = true
			m.connect.err = ""
			m.bumpDomain(domainConnect)
			return m, m.loadACPRegistryCmd()
		}),
		modelAction(keymap.DialogDoctor, "doctor", func(m Model) (Model, tea.Cmd) {
			return m.popDialog().openDoctor()
		}),
	)
	return m, tea.Batch(cmd, m.loadACPRegistryCmd())
}

func (m Model) connectNote() string {
	switch {
	case m.connect.installing != "":
		return "Installing " + m.connect.installing + "…"
	case m.connect.loading && len(m.connect.agents) > 0:
		return "Refreshing ACP registry…"
	case m.connect.err != "" && len(m.connect.agents) > 0:
		return "Refresh failed: " + m.connect.err
	default:
		return "Select an ACP agent to install and add to config.toml"
	}
}

func (m Model) connectItems() []dialog.Item[intent] {
	if m.connect.loading && len(m.connect.agents) == 0 {
		return []dialog.Item[intent]{{Title: "Loading ACP registry…", Disabled: true}}
	}
	if m.connect.err != "" && len(m.connect.agents) == 0 {
		return []dialog.Item[intent]{{
			Title:       "Failed to load ACP registry",
			Description: m.connect.err,
			Hint:        keymap.DialogRefresh + " to retry",
			Disabled:    true,
		}}
	}
	if len(m.connect.agents) == 0 {
		return []dialog.Item[intent]{{Title: "No ACP registry agents available", Disabled: true}}
	}
	installing := m.connect.installing != ""
	items := make([]dialog.Item[intent], len(m.connect.agents))
	for i, agent := range m.connect.agents {
		title := cmp.Or(strings.TrimSpace(agent.Name), agent.ID)
		desc := strings.Join(slices.DeleteFunc([]string{
			strings.TrimSpace(agent.Version),
			strings.TrimSpace(agent.Description),
		}, func(s string) bool { return s == "" }), " · ")
		hint := string(agent.InstallsAs)
		disabled := installing
		switch {
		case agent.InstallsAs == "":
			hint = "unsupported"
			disabled = true
		case m.connect.installing == agent.ID:
			hint = "installing…"
		case agent.Configured:
			hint += " · configured"
		}
		chosen := agent
		marker := ""
		var markerColor = m.palette.Success
		if agent.Configured {
			marker = "✓"
		}
		items[i] = dialog.Item[intent]{
			Key:         agent.ID,
			Title:       title,
			Description: desc,
			Keywords:    strings.Join([]string{agent.ID, agent.Name, agent.Version, agent.Description, string(agent.InstallsAs)}, " "),
			Hint:        hint,
			Marker:      marker,
			MarkerColor: markerColor,
			Disabled:    disabled,
			KeepOpen:    true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.startInstallACPRegistryAgent(chosen)
			},
		}
	}
	return items
}

func (m Model) startInstallACPRegistryAgent(agent ACPRegistryAgent) (Model, tea.Cmd) {
	if m.connect.installing != "" {
		return m, nil
	}
	m.connect.installing = agent.ID
	m.bumpDomain(domainConnect)
	return m, tea.Batch(
		m.setToast(toastInfo, fmt.Sprintf("Installing %s…", cmp.Or(strings.TrimSpace(agent.Name), agent.ID))),
		m.installACPRegistryAgentCmd(agent.ID),
	)
}

func (m Model) applyACPRegistryLoaded(msg acpRegistryLoadedMsg) (Model, tea.Cmd) {
	m.connect.loading = false
	m.bumpDomain(domainConnect)
	if msg.err != nil {
		m.connect.err = formatError(msg.err)
		return m, m.setToast(toastError, formatErrorWithContext("ACP registry", msg.err))
	}
	m.connect.err = ""
	m.connect.agents = msg.agents
	return m, nil
}

func (m Model) applyACPAgentInstalled(msg acpAgentInstalledMsg) (Model, tea.Cmd) {
	m.connect.installing = ""
	m.bumpDomain(domainConnect)
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Install failed", msg.err))
	}
	for i := range m.connect.agents {
		if m.connect.agents[i].ID == msg.agentID {
			m.connect.agents[i].Configured = true
		}
	}
	if msg.probe.InstanceID != "" {
		m.upsertProvider(msg.probe)
		if (m.draftMode || m.activeThreadID == "") && msg.probe.Available {
			if active := m.activeProvider(); active == nil || !active.Available {
				m.draft.ProviderID = msg.probe.InstanceID
				m.draft.Model = msg.probe.DefaultModel
				m.draft.Options = nil
				m.bumpDomain(domainThreadProj)
			}
		}
	}
	if m.topDialogIsConnect() {
		m = m.popDialog()
	}
	m.discoveringModels = true
	m.bumpDomain(domainProviders)
	m.recalculateLayout()
	if msg.probe.InstanceID != "" && !msg.probe.Available && (msg.probe.AuthRequired || len(msg.probe.AuthMethods) > 0) {
		var loginCmd tea.Cmd
		m, loginCmd = m.startProviderLogin(msg.probe.InstanceID)
		return m.syncTranscript(), tea.Batch(
			m.loadProvidersCmd(),
			m.discoverModelsCmd(),
			loginCmd,
		)
	}
	notice := fmt.Sprintf("Connected %s", cmp.Or(providerName(msg.probe), msg.agentID))
	level := toastSuccess
	if msg.probe.InstanceID != "" && !msg.probe.Available {
		level = toastInfo
		notice = fmt.Sprintf("Installed %s · check /login or /doctor for setup details", cmp.Or(providerName(msg.probe), msg.agentID))
	}
	toastCmd := m.setToast(level, notice)
	return m.syncTranscript(), tea.Batch(
		m.loadProvidersCmd(),
		m.discoverModelsCmd(),
		toastCmd,
	)
}

func (m *Model) upsertProvider(probe provider.ProbeResult) {
	m.bumpDomain(domainProviders)
	if i := slices.IndexFunc(m.providers, func(p provider.ProbeResult) bool { return p.InstanceID == probe.InstanceID }); i >= 0 {
		m.providers[i] = probe
		return
	}
	m.providers = append(m.providers, probe)
	slices.SortFunc(m.providers, func(a, b provider.ProbeResult) int {
		return cmp.Compare(a.InstanceID, b.InstanceID)
	})
}

func (m Model) topDialogIsConnect() bool {
	if len(m.dialogs) == 0 {
		return false
	}
	top, ok := m.dialogs[len(m.dialogs)-1].(listDialog)
	return ok && top.source.connect
}

func (m Model) hasAvailableProvider() bool {
	return slices.ContainsFunc(m.providers, func(p provider.ProbeResult) bool { return p.Available })
}
