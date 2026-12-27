package tui

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/browser"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type providerAuthModal struct {
	dialog.Select[intent]
	instanceID domain.ProviderInstanceID
}

func (d providerAuthModal) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	d.Select = d.WithPalette(palette)
	return d
}

func (d providerAuthModal) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := d.Select.Update(msg, screen)
	if updated, ok := next.(dialog.Select[intent]); ok {
		d.Select = updated
	}
	return d, cmd, result
}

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
			instanceID := domain.ProviderInstanceID(key)
			label := m.providerDisplayLabel(instanceID)
			return m.confirm(
				"Sign out of provider",
				fmt.Sprintf("Sign out of %s? Stored credentials for this provider will be revoked.", label),
				func(m Model) (Model, tea.Cmd) {
					return m, tea.Batch(
						m.setToast(toastInfo, fmt.Sprintf("Signing out of %s…", instanceID)),
						m.logoutProviderCmd(instanceID),
					)
				},
			)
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
				if envVar := strings.TrimSpace(chosen.EnvVar); envVar != "" {
					envLabel := "Env: " + envVar
					if desc != "" {
						desc = desc + " · " + envLabel
					} else {
						desc = envLabel
					}
				}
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
	if envVar := strings.TrimSpace(method.EnvVar); envVar != "" {
		return m.openProviderSecretForm(instanceID, method, envVar)
	}
	m.login.authenticating = true
	m.login.err = ""
	m.bumpDomain(domainLogin)
	return m, tea.Batch(
		m.setToast(toastInfo, fmt.Sprintf("Authenticating %s via %s…", instanceID, cmp.Or(method.Name, method.ID))),
		m.authenticateProviderCmd(instanceID, method.ID, true),
	)
}

func (m Model) openProviderSecretForm(instanceID domain.ProviderInstanceID, method provider.AuthMethodInfo, envVar string) (Model, tea.Cmd) {
	title := fmt.Sprintf("Set %s for %s", envVar, instanceID)
	note := fmt.Sprintf("Enter a raw secret or secret reference (op://... or sec_...) for %s. Raw secrets are saved in the secret store and never written to config.", envVar)
	form, cmd := dialog.NewForm(m.palette, ui.Sanitize(title), "save", []dialog.Field{
		{
			Label:       envVar,
			Placeholder: "Paste secret value, op://..., or sec_...",
			Required:    true,
			Secret:      true,
		},
	}, func(values []string) intent {
		secretVal := values[0]
		return func(m Model) (Model, tea.Cmd) {
			m.login.authenticating = true
			m.login.err = ""
			m.bumpDomain(domainLogin)
			return m, tea.Batch(
				m.setToast(toastInfo, fmt.Sprintf("Saving %s for %s…", envVar, instanceID)),
				m.setProviderSecretEnvCmd(instanceID, envVar, secretVal, method.ID, true),
			)
		}
	})
	return m.pushDialog(form.WithWidth(dialog.Large).WithNote(ui.SanitizeText(note))), cmd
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
	m.discoveringModels = true
	m.bumpDomain(domainProviders)
	return m, tea.Batch(
		m.loadProvidersCmd(),
		m.discoverModelsCmd(),
		m.setToast(toastSuccess, fmt.Sprintf("Finished sign-in for %s", msg.instanceID)),
	)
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
	m.bumpDomain(domainProviders)
	m.recalculateLayout()

	authURL := strings.TrimSpace(msg.result.URL)
	verifyURI := strings.TrimSpace(msg.result.VerificationURI)
	userCode := strings.TrimSpace(msg.result.UserCode)
	if authURL != "" || verifyURI != "" || userCode != "" {
		m, modalCmd := m.openProviderAuthVerificationModal(msg.instanceID, cmp.Or(providerName(msg.probe), string(msg.instanceID)), msg.result)
		return m.syncTranscript(), modalCmd
	}

	label := cmp.Or(providerName(msg.probe), string(msg.instanceID))
	resultMsg := strings.TrimSpace(msg.result.Message)
	level := toastInfo
	var notice string
	if msg.probe.Available {
		m.discoveringModels = true
		level = toastSuccess
		notice = cmp.Or(resultMsg, fmt.Sprintf("Signed in to %s", label))
	} else {
		notice = cmp.Or(resultMsg, fmt.Sprintf("Updated %s · %s", label, cmp.Or(msg.probe.Error, "check /doctor")))
	}
	toastCmd := m.setToast(level, notice)
	cmds := []tea.Cmd{m.loadProvidersCmd(), toastCmd}
	if msg.probe.Available {
		cmds = append(cmds, m.discoverModelsCmd())
	}
	return m.syncTranscript(), tea.Batch(cmds...)
}

func (m Model) applyProviderSecretSaved(msg providerSecretSavedMsg) (Model, tea.Cmd) {
	m.login.loading = false
	m.login.authenticating = false
	m.bumpDomain(domainLogin)
	if msg.err != nil {
		m.login.err = formatError(msg.err)
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Saving %s failed (%s)", msg.envVar, msg.instanceID), msg.err))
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
	m.bumpDomain(domainProviders)
	m.recalculateLayout()

	label := cmp.Or(providerName(msg.probe), string(msg.instanceID))
	level := toastInfo
	notice := fmt.Sprintf("Saved %s for %s · %s", msg.envVar, label, cmp.Or(msg.probe.Error, "check /doctor"))
	if msg.probe.Available {
		m.discoveringModels = true
		level = toastSuccess
		notice = fmt.Sprintf("Saved %s and signed in to %s", msg.envVar, label)
	}
	toastCmd := m.setToast(level, notice)
	cmds := []tea.Cmd{m.loadProvidersCmd(), toastCmd}
	if msg.probe.Available {
		cmds = append(cmds, m.discoverModelsCmd())
	}
	return m.syncTranscript(), tea.Batch(cmds...)
}

func (m Model) openProviderAuthVerificationModal(instanceID domain.ProviderInstanceID, label string, res provider.AuthResult) (Model, tea.Cmd) {
	m.dialogs = slices.DeleteFunc(slices.Clone(m.dialogs), func(d dialog.Dialog[intent]) bool {
		modal, ok := d.(providerAuthModal)
		return ok && modal.instanceID == instanceID
	})

	authURL := strings.TrimSpace(res.URL)
	verifyURI := strings.TrimSpace(res.VerificationURI)
	userCode := strings.TrimSpace(res.UserCode)
	message := strings.TrimSpace(res.Message)
	primaryURL := cmp.Or(verifyURI, authURL)

	var noteParts []string
	if verifyURI != "" {
		noteParts = append(noteParts, "Verification URL:\n"+verifyURI)
	}
	if authURL != "" && authURL != verifyURI {
		noteParts = append(noteParts, "Sign-in URL:\n"+authURL)
	}
	if userCode != "" {
		noteParts = append(noteParts, "User code: "+userCode)
	}
	if message != "" {
		noteParts = append(noteParts, message)
	}

	items := make([]dialog.Item[intent], 0, 5)
	if primaryURL != "" {
		items = append(items,
			dialog.Item[intent]{
				Key:      "Open in browser",
				Title:    "Open in browser",
				KeepOpen: true,
				Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.openProviderAuthBrowserCmd(instanceID, primaryURL)
				},
			},
			dialog.Item[intent]{
				Key:      "Copy sign-in URL",
				Title:    "Copy sign-in URL",
				KeepOpen: true,
				Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.copyToClipboard("sign-in URL", primaryURL)
				},
			},
		)
	}
	if userCode != "" {
		items = append(items, dialog.Item[intent]{
			Key:      "Copy user code",
			Title:    "Copy user code",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, m.copyToClipboard("user code", userCode)
			},
		})
	}
	items = append(items,
		dialog.Item[intent]{
			Key:      "Check sign-in status",
			Title:    "Check sign-in status",
			KeepOpen: true,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, tea.Batch(
					m.setToast(toastInfo, fmt.Sprintf("Checking sign-in status for %s…", label)),
					m.checkProviderAuthStatusCmd(instanceID),
				)
			},
		},
		dialog.Item[intent]{
			Key:        "Close",
			Title:      "Close",
			Transition: dialog.TransitionPop,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, nil
			},
		},
	)

	list, cmd := dialog.NewSelect(m.palette, ui.Sanitize("Complete sign-in: "+label), dialog.Large, items)
	modal := providerAuthModal{
		Select:     list.WithNote(ui.SanitizeText(strings.Join(noteParts, "\n\n"))),
		instanceID: instanceID,
	}
	return m.pushDialog(modal), cmd
}

func (m Model) openProviderAuthBrowserCmd(instanceID domain.ProviderInstanceID, rawURL string) tea.Cmd {
	opener := m.browserOpener
	if opener == nil {
		opener = browser.OpenURL
	}
	return func() tea.Msg {
		return providerAuthBrowserOpenedMsg{instanceID: instanceID, err: opener(rawURL)}
	}
}

func (m Model) applyProviderAuthBrowserOpened(msg providerAuthBrowserOpenedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Could not open browser", msg.err))
	}
	return m, m.setToast(toastInfo, fmt.Sprintf("Opened browser for %s sign-in", msg.instanceID))
}

func (m Model) applyProviderAuthStatusChecked(msg providerAuthStatusCheckedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Status check failed (%s)", msg.instanceID), msg.err))
	}
	m.providersLoaded = true
	m.providers = msg.providers
	m.bumpDomain(domainProviders)
	m.syncDraftProviderDefaults()
	m.recalculateLayout()

	var matched provider.ProbeResult
	var found bool
	for _, p := range msg.providers {
		if p.InstanceID == msg.instanceID {
			matched = p
			found = true
			break
		}
	}
	label := string(msg.instanceID)
	if found {
		label = cmp.Or(providerName(matched), label)
	}
	if found && matched.Available {
		m.dialogs = slices.DeleteFunc(slices.Clone(m.dialogs), func(d dialog.Dialog[intent]) bool {
			modal, ok := d.(providerAuthModal)
			return ok && modal.instanceID == msg.instanceID
		})
		if m.draftMode || m.activeThreadID == "" {
			if active := m.activeProvider(); active == nil || !active.Available {
				m.draft.ProviderID = matched.InstanceID
				m.draft.Model = matched.DefaultModel
				m.draft.Options = nil
				m.bumpDomain(domainThreadProj)
			}
		}
		m.discoveringModels = true
		toastCmd := m.setToast(toastSuccess, fmt.Sprintf("Signed in to %s", label))
		return m.rebuildTranscript(), tea.Batch(
			m.discoverModelsCmd(),
			toastCmd,
		)
	}
	detail := "still awaiting sign-in"
	if found && strings.TrimSpace(matched.Error) != "" {
		detail = matched.Error
	}
	toastCmd := m.setToast(toastInfo, fmt.Sprintf("%s: %s", label, detail))
	return m.rebuildTranscript(), toastCmd
}

func (m Model) providerDisplayLabel(instanceID domain.ProviderInstanceID) string {
	for _, p := range m.providers {
		if p.InstanceID == instanceID {
			name := providerName(p)
			if name != "" && !strings.EqualFold(name, string(instanceID)) {
				return fmt.Sprintf("%s (%s)", name, instanceID)
			}
			return cmp.Or(name, string(instanceID))
		}
	}
	return string(instanceID)
}

func (m Model) applyProviderLogoutFinished(msg providerLogoutFinishedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext(fmt.Sprintf("Sign out failed (%s)", msg.instanceID), msg.err))
	}
	if msg.probe.InstanceID != "" {
		m.upsertProvider(msg.probe)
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
