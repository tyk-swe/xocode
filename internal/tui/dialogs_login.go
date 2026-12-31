package tui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

type loginState struct {
	loading        bool
	authenticating bool
	instanceID     domain.ProviderInstanceID
	plan           provider.LoginPlan
	err            string
}

func (m Model) openLogin(rawArg string) (Model, tea.Cmd) {
	if target := strings.TrimSpace(rawArg); target != "" {
		return m.startProviderLogin(domain.ProviderInstanceID(target))
	}
	m.login.err = ""
	m.bumpDomain(domainLogin)
	return m.openList("Sign in to provider", dialog.Medium, listSource{
		login:   true,
		domains: domainLogin | domainProviders | domainTheme,
		items:   Model.loginProviderItems,
		note:    Model.loginNote,
	},
		keyAction(keymap.DialogLogout, "logout", false, func(m Model, key string) (Model, tea.Cmd) {
			if key == "" {
				return m, nil
			}
			message := "Sign out of " + key + "? This may also sign you out of the provider's CLI."
			return m.confirmDestructive("Sign out", message, "Sign out", func(m Model) (Model, tea.Cmd) {
				return m, tea.Batch(
					m.setToast(toastInfo, fmt.Sprintf("Signing out of %s…", key)),
					m.logoutProviderCmd(domain.ProviderInstanceID(key)),
				)
			})
		}),
		modelAction(keymap.DialogConnect, "connect", func(m Model) (Model, tea.Cmd) {
			return m.popDialog().openConnect()
		}),
	)
}

func (m Model) loginNote() string {
	switch {
	case m.login.loading:
		return fmt.Sprintf("Preparing sign-in for %s…", m.login.instanceID)
	case m.login.authenticating:
		return fmt.Sprintf("Authenticating %s…", m.login.instanceID)
	case m.login.err != "":
		return m.login.err
	default:
		return "Select a provider account to sign in"
	}
}

func (m Model) loginProviderItems() []dialog.Item[intent] {
	if len(m.providers) == 0 {
		return []dialog.Item[intent]{{
			Title:       "No configured providers",
			Description: "Use /connect to install an ACP agent or configure a provider in config.toml",
			Disabled:    true,
		}}
	}
	busy := m.login.loading || m.login.authenticating
	items := make([]dialog.Item[intent], 0, len(m.providers))
	for _, p := range m.providers {
		inst := p
		title := providerName(inst)
		if string(inst.InstanceID) != "" && !strings.EqualFold(title, string(inst.InstanceID)) {
			title = fmt.Sprintf("%s (%s)", title, inst.InstanceID)
		}
		var desc string
		var hint string
		marker := ""
		markerColor := m.palette.Muted
		switch {
		case inst.Available:
			hint = string(inst.Driver) + " · signed in"
			marker = "✓"
			markerColor = m.palette.Success
		case inst.AuthRequired || len(inst.AuthMethods) > 0:
			hint = string(inst.Driver) + " · sign in required"
			desc = inst.Error
			marker = "!"
			markerColor = m.palette.Warning
		case inst.Installed:
			hint = string(inst.Driver) + " · sign in"
			desc = inst.Error
		default:
			hint = string(inst.Driver) + " · unavailable"
			desc = inst.Error
		}
		items = append(items, dialog.Item[intent]{
			Key:         string(inst.InstanceID),
			Title:       title,
			Description: desc,
			Keywords:    strings.Join([]string{string(inst.InstanceID), inst.DisplayName, string(inst.Driver)}, " "),
			Hint:        hint,
			Marker:      marker,
			MarkerColor: markerColor,
			Disabled:    busy,
			KeepOpen:    true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.startProviderLogin(inst.InstanceID)
			},
		})
	}
	return items
}

func (m Model) startProviderLogin(instanceID domain.ProviderInstanceID) (Model, tea.Cmd) {
	if instanceID == "" {
		return m, m.setToast(toastError, "Provider ID is required")
	}
	m.login.loading = true
	m.login.authenticating = false
	m.login.instanceID = instanceID
	m.login.err = ""
	m.bumpDomain(domainLogin)
	return m, tea.Batch(
		m.setToast(toastInfo, fmt.Sprintf("Preparing sign-in for %s…", instanceID)),
		m.prepareProviderLoginCmd(instanceID),
	)
}

func (m Model) applyProviderLoginPlan(msg providerLoginPlanMsg) (Model, tea.Cmd) {
	m.login.loading = false
	m.bumpDomain(domainLogin)
	if msg.err != nil {
		m.login.err = formatError(msg.err)
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Sign in failed (%s)", msg.instanceID), msg.err))
	}
	m.login.instanceID = msg.instanceID
	m.login.plan = msg.plan
	m.login.err = ""

	switch msg.plan.Mode {
	case "cli":
		if strings.TrimSpace(msg.plan.Guidance) != "" {
			return m.confirmInteractiveLoginGuidance(msg.instanceID, msg.plan), nil
		}
		return m.runProviderLoginExec(msg.instanceID, msg.plan.Command, msg.plan.Args, msg.plan.Env, msg.plan.Dir)
	case "acp":
		if len(msg.plan.AuthMethods) > 1 {
			return m.openAuthMethodPicker(msg.instanceID, msg.plan)
		}
		if len(msg.plan.AuthMethods) == 1 {
			return m.selectAuthMethod(msg.instanceID, msg.plan.AuthMethods[0])
		}
		m.login.authenticating = true
		return m, tea.Batch(
			m.setToast(toastInfo, fmt.Sprintf("Authenticating %s…", msg.instanceID)),
			m.authenticateProviderCmd(msg.instanceID, "", false),
		)
	default:
		return m, m.setToast(toastError, fmt.Sprintf("Unsupported sign-in mode %q for %s", msg.plan.Mode, msg.instanceID))
	}
}

func (m Model) openAuthMethodPicker(instanceID domain.ProviderInstanceID, plan provider.LoginPlan) (Model, tea.Cmd) {
	m.login.instanceID = instanceID
	m.login.plan = plan
	m.bumpDomain(domainLogin)
	if m.topDialogIsLogin() {
		m = m.popDialog()
	}
	title := fmt.Sprintf("Sign in to %s", instanceID)
	return m.openList(title, dialog.Medium, listSource{
		login:   true,
		domains: domainLogin,
		items: func(m Model) []dialog.Item[intent] {
			items := make([]dialog.Item[intent], 0, len(m.login.plan.AuthMethods))
			for _, method := range m.login.plan.AuthMethods {
				chosen := method
				label := cmp.Or(strings.TrimSpace(chosen.Name), chosen.ID)
				hint := chosen.Type
				if hint == "" {
					hint = chosen.ID
				}
				desc := chosen.Description
				if strings.TrimSpace(chosen.Command) != "" {
					cmdLabel := "Runs: " + formatAuthCommand(chosen.Command, chosen.Args)
					if desc != "" {
						desc = desc + " · " + cmdLabel
					} else {
						desc = cmdLabel
					}
				}
				items = append(items, dialog.Item[intent]{
					Key:         chosen.ID,
					Title:       label,
					Description: desc,
					Hint:        hint,
					Disabled:    m.login.authenticating,
					KeepOpen:    true,
					Intent: func(m Model) (Model, tea.Cmd) {
						return m.selectAuthMethod(m.login.instanceID, chosen)
					},
				})
			}
			return items
		},
		note: func(m Model) string {
			if m.login.authenticating {
				return fmt.Sprintf("Authenticating %s…", m.login.instanceID)
			}
			return "Choose an authentication method"
		},
	})
}

func (m Model) selectAuthMethod(instanceID domain.ProviderInstanceID, method provider.AuthMethodInfo) (Model, tea.Cmd) {
	if strings.TrimSpace(method.Command) != "" {
		return m.confirmTerminalAuth(instanceID, method), nil
	}
	m.login.authenticating = true
	m.login.err = ""
	m.bumpDomain(domainLogin)
	return m, tea.Batch(
		m.setToast(toastInfo, fmt.Sprintf("Authenticating %s via %s…", instanceID, cmp.Or(method.Name, method.ID))),
		m.authenticateProviderCmd(instanceID, method.ID, true),
	)
}

func (m Model) confirmInteractiveLoginGuidance(instanceID domain.ProviderInstanceID, plan provider.LoginPlan) Model {
	title := fmt.Sprintf("Sign in to %s", cmp.Or(strings.TrimSpace(plan.DisplayName), string(instanceID)))
	commandDisplay := formatAuthCommand(plan.Command, plan.Args)
	body := fmt.Sprintf("%s\n\nCommand:\n  %s", strings.TrimSpace(plan.Guidance), commandDisplay)
	confirm := dialog.NewConfirm(m.palette, title, body, dialog.Medium, []dialog.ConfirmOption[intent]{
		{
			Label: "Continue",
			Hint:  "enter",
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.runProviderLoginExec(instanceID, plan.Command, plan.Args, plan.Env, plan.Dir)
			},
		},
		{Label: "Cancel", Hint: "esc", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
	})
	return m.pushDialog(confirm)
}

func (m Model) confirmTerminalAuth(instanceID domain.ProviderInstanceID, method provider.AuthMethodInfo) Model {
	commandDisplay := formatAuthCommand(method.Command, method.Args)
	body := fmt.Sprintf("The %s agent requested running a local command to sign in:\n\n  %s\n\nOnly continue if you trust this agent.", instanceID, commandDisplay)
	confirm := dialog.NewConfirm(m.palette, fmt.Sprintf("Run %s sign-in command?", instanceID), body, dialog.Medium, []dialog.ConfirmOption[intent]{
		{
			Label: "Run command",
			Hint:  "trusted agent",
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.runProviderLoginExec(instanceID, method.Command, method.Args, m.login.plan.Env, m.login.plan.Dir)
			},
		},
		{Label: "Cancel", Hint: "esc", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
	})
	return m.pushDialog(confirm)
}

func formatAuthCommand(command string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, quoteAuthArg(command))
	for _, arg := range args {
		parts = append(parts, quoteAuthArg(arg))
	}
	return strings.Join(parts, " ")
}

func quoteAuthArg(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\n\"'") {
		return strconv.Quote(s)
	}
	return s
}

func (m Model) runProviderLoginExec(instanceID domain.ProviderInstanceID, command string, args []string, extraEnv []string, dir string) (Model, tea.Cmd) {
	if m.topDialogIsLogin() {
		m = m.popDialog()
	}
	cmd := exec.Command(command, args...)
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	if len(extraEnv) > 0 {
		cmd.Env = mergeProcessEnv(os.Environ(), extraEnv)
	}
	return m, m.execRunner()(cmd, func(err error) tea.Msg {
		return providerLoginExecFinishedMsg{instanceID: instanceID, err: err}
	})
}

func mergeProcessEnv(base []string, extra []string) []string {
	merged := slices.Clone(base)
	for _, entry := range extra {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		prefix := k + "="
		replaced := false
		for i, existing := range merged {
			if strings.HasPrefix(existing, prefix) {
				merged[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			merged = append(merged, entry)
		}
	}
	return merged
}

func (m Model) applyProviderLoginExecFinished(msg providerLoginExecFinishedMsg) (Model, tea.Cmd) {
	m.login.loading = false
	m.login.authenticating = false
	m.bumpDomain(domainLogin)
	if msg.err != nil {
		m.login.err = formatError(msg.err)
		return m, tea.Batch(
			m.loadProvidersCmd(),
			m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Sign in exited with error (%s)", msg.instanceID), msg.err)),
		)
	}
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		probe, err := b.ProbeProvider(ctx, msg.instanceID)
		result := provider.AuthResult{}
		if probe.Available {
			result.Message = fmt.Sprintf("Finished sign-in for %s", msg.instanceID)
		}
		return providerAuthFinishedMsg{instanceID: msg.instanceID, result: result, probe: probe, err: err}
	})
}

func (m Model) applyProviderAuthFinished(msg providerAuthFinishedMsg) (Model, tea.Cmd) {
	m.login.loading = false
	m.login.authenticating = false
	m.bumpDomain(domainLogin)
	if msg.err != nil {
		m.login.err = formatError(msg.err)
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Authentication failed (%s)", msg.instanceID), msg.err))
	}
	if m.topDialogIsLogin() {
		m = m.popDialog()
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
	m.discoveringModels = true
	m.bumpDomain(domainProviders)
	m.recalculateLayout()

	level := toastSuccess
	notice := fmt.Sprintf("Signed in to %s", cmp.Or(providerName(msg.probe), string(msg.instanceID)))
	if msg.result.URL != "" {
		level = toastInfo
		if msg.result.UserCode != "" {
			notice = fmt.Sprintf("Open %s and enter code %s", msg.result.URL, msg.result.UserCode)
		} else {
			notice = fmt.Sprintf("Open %s to finish sign-in", msg.result.URL)
		}
	} else if msg.result.Message != "" {
		notice = msg.result.Message
	} else if msg.probe.InstanceID != "" && !msg.probe.Available {
		level = toastInfo
		notice = fmt.Sprintf("Updated %s · %s", cmp.Or(providerName(msg.probe), string(msg.instanceID)), cmp.Or(msg.probe.Error, "check /doctor"))
	}
	toastCmd := m.setToast(level, notice)
	return m.syncTranscript(), tea.Batch(
		m.loadProvidersCmd(),
		m.discoverModelsCmd(),
		toastCmd,
	)
}

func (m Model) applyProviderLogoutFinished(msg providerLogoutFinishedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Sign out failed (%s)", msg.instanceID), msg.err))
	}
	if msg.result.Probe.InstanceID != "" {
		m.upsertProvider(msg.result.Probe)
	}
	if guidance := strings.TrimSpace(msg.result.Guidance); guidance != "" {
		m.login.err = guidance
		m.bumpDomain(domainLogin)
		return m, tea.Batch(
			m.loadProvidersCmd(),
			m.setToast(toastInfo, guidance),
		)
	}
	return m, tea.Batch(
		m.loadProvidersCmd(),
		m.setToast(toastSuccess, fmt.Sprintf("Signed out of %s", msg.instanceID)),
	)
}

func (m Model) topDialogIsLogin() bool {
	if len(m.dialogs) == 0 {
		return false
	}
	top, ok := m.dialogs[len(m.dialogs)-1].(listDialog)
	return ok && top.source.login
}

func (m Model) hasProviderNeedingAuth() bool {
	return slices.ContainsFunc(m.providers, func(p provider.ProbeResult) bool {
		return !p.Available && (p.AuthRequired || len(p.AuthMethods) > 0)
	})
}
