package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) screenSize() dialog.Size {
	return dialog.Size{Width: m.width, Height: m.height}
}

func (m Model) pushDialog(d dialog.Dialog[intent]) Model {
	m.dialogs = append(slices.Clip(m.dialogs), d)
	return m
}

func (m Model) popDialog() Model {
	if len(m.dialogs) > 0 {
		m.dialogs = slices.Clip(m.dialogs[:len(m.dialogs)-1])
	}
	return m
}

func (m Model) closeDialogs() Model {
	for i := len(m.dialogs) - 1; i >= 0; i-- {
		if td, ok := m.dialogs[i].(textDialog); ok && td.onClose != nil {
			m = td.onClose(m)
		}
	}
	m.dialogs = nil
	return m
}

func (m Model) dialogTrail() []string {
	trail := make([]string, len(m.dialogs))
	for i, d := range m.dialogs {
		trail[i] = d.Title()
	}
	return trail
}

func keyAction(key, label string, confirm bool, act func(Model, string) (Model, tea.Cmd)) dialog.Action[intent] {
	return dialog.Action[intent]{
		Key: key, Label: label, Confirm: confirm,
		Intent: func(selected string) intent {
			return func(m Model) (Model, tea.Cmd) { return act(m, selected) }
		},
	}
}

func modelAction(key, label string, act func(Model) (Model, tea.Cmd)) dialog.Action[intent] {
	return keyAction(key, label, false, func(m Model, _ string) (Model, tea.Cmd) { return act(m) })
}

func toggleAction(key, label string, active bool, act func(Model) (Model, tea.Cmd)) dialog.Action[intent] {
	action := modelAction(key, label, act)
	action.Toggle, action.Active = true, active
	return action
}

type dialogDomain uint32

const (
	domainNone   dialogDomain = 0
	domainStatic dialogDomain = 1 << iota
	domainThreadProj
	domainThreads
	domainProviders
	domainWorkflows
	domainSearch
	domainWorkspaceFiles
	domainTheme
	domainDiff
	domainConnect
	domainDoctor
	domainUsage
	domainStatus
	domainErrors
	domainExec
	domainMCP
	domainPermissions
	domainLogin
	domainHistory
	domainRecovery
	domainTerminals
)

type dialogVersions struct {
	threadProj     uint64
	threads        uint64
	providers      uint64
	workflows      uint64
	search         uint64
	workspaceFiles uint64
	theme          uint64
	diff           uint64
	connect        uint64
	doctor         uint64
	usage          uint64
	status         uint64
	errors         uint64
	exec           uint64
	mcp            uint64
	permissions    uint64
	login          uint64
	history        uint64
	recovery       uint64
	terminals      uint64
}

func (m *Model) bumpDomain(domains dialogDomain) {
	if domains&domainThreadProj != 0 {
		m.dialogVer.threadProj++
	}
	if domains&domainThreads != 0 {
		m.dialogVer.threads++
	}
	if domains&domainProviders != 0 {
		m.dialogVer.providers++
	}
	if domains&domainWorkflows != 0 {
		m.dialogVer.workflows++
	}
	if domains&domainSearch != 0 {
		m.dialogVer.search++
	}
	if domains&domainWorkspaceFiles != 0 {
		m.dialogVer.workspaceFiles++
	}
	if domains&domainTheme != 0 {
		m.dialogVer.theme++
	}
	if domains&domainDiff != 0 {
		m.dialogVer.diff++
	}
	if domains&domainConnect != 0 {
		m.dialogVer.connect++
	}
	if domains&domainDoctor != 0 {
		m.dialogVer.doctor++
	}
	if domains&domainUsage != 0 {
		m.dialogVer.usage++
	}
	if domains&domainStatus != 0 {
		m.dialogVer.status++
	}
	if domains&domainErrors != 0 {
		m.dialogVer.errors++
	}
	if domains&domainExec != 0 {
		m.dialogVer.exec++
	}
	if domains&domainMCP != 0 {
		m.dialogVer.mcp++
	}
	if domains&domainPermissions != 0 {
		m.dialogVer.permissions++
	}
	if domains&domainLogin != 0 {
		m.dialogVer.login++
	}
	if domains&domainHistory != 0 {
		m.dialogVer.history++
	}
	if domains&domainRecovery != 0 {
		m.dialogVer.recovery++
	}
	if domains&domainTerminals != 0 {
		m.dialogVer.terminals++
	}
}

func (m Model) domainSnapshot(domains dialogDomain) dialogVersions {
	var snap dialogVersions
	if domains&domainThreadProj != 0 {
		snap.threadProj = m.dialogVer.threadProj
	}
	if domains&domainThreads != 0 {
		snap.threads = m.dialogVer.threads
	}
	if domains&domainProviders != 0 {
		snap.providers = m.dialogVer.providers
	}
	if domains&domainWorkflows != 0 {
		snap.workflows = m.dialogVer.workflows
	}
	if domains&domainSearch != 0 {
		snap.search = m.dialogVer.search
	}
	if domains&domainWorkspaceFiles != 0 {
		snap.workspaceFiles = m.dialogVer.workspaceFiles
	}
	if domains&domainTheme != 0 {
		snap.theme = m.dialogVer.theme
	}
	if domains&domainDiff != 0 {
		snap.diff = m.dialogVer.diff
	}
	if domains&domainConnect != 0 {
		snap.connect = m.dialogVer.connect
	}
	if domains&domainDoctor != 0 {
		snap.doctor = m.dialogVer.doctor
	}
	if domains&domainUsage != 0 {
		snap.usage = m.dialogVer.usage
	}
	if domains&domainStatus != 0 {
		snap.status = m.dialogVer.status
	}
	if domains&domainErrors != 0 {
		snap.errors = m.dialogVer.errors
	}
	if domains&domainExec != 0 {
		snap.exec = m.dialogVer.exec
	}
	if domains&domainMCP != 0 {
		snap.mcp = m.dialogVer.mcp
	}
	if domains&domainPermissions != 0 {
		snap.permissions = m.dialogVer.permissions
	}
	if domains&domainLogin != 0 {
		snap.login = m.dialogVer.login
	}
	if domains&domainHistory != 0 {
		snap.history = m.dialogVer.history
	}
	if domains&domainRecovery != 0 {
		snap.recovery = m.dialogVer.recovery
	}
	if domains&domainTerminals != 0 {
		snap.terminals = m.dialogVer.terminals
	}
	return snap
}

type listSource struct {
	search          bool
	connect         bool
	login           bool
	multiSelect     bool
	multiSelectTabs []string
	matches         domain.ThreadID
	domains         dialogDomain
	key             func(Model) any
	items           func(Model) []dialog.Item[intent]
	typed           func(Model, string) []dialog.Item[intent]
	note            func(Model) string
	empty           string
	tabs            func(Model) ([]dialog.Tab, string)
	actions         func(Model) []dialog.Action[intent]
}

func (s listSource) gated() bool {
	return s.domains != domainNone || s.key != nil
}

func (s listSource) evalKey(m Model) any {
	if s.key == nil {
		return nil
	}
	return s.key(m)
}

type listDialog struct {
	dialog.Select[intent]
	source      listSource
	synced      bool
	lastDomains dialogVersions
	lastKey     any
}

func (l listDialog) needsSync(m Model) bool {
	if !l.source.gated() || !l.synced {
		return true
	}
	return m.domainSnapshot(l.source.domains) != l.lastDomains || l.source.evalKey(m) != l.lastKey
}

func (l listDialog) sync(m Model) listDialog {
	domains := m.domainSnapshot(l.source.domains)
	key := l.source.evalKey(m)
	snap := m
	snap.dialogs = nil
	if typed := l.source.typed; typed != nil {
		l.Select = l.WithQueryItems(func(query string) []dialog.Item[intent] { return typed(snap, query) })
	}
	if note := l.source.note; note != nil {
		l.Select = l.WithNote(note(snap))
	}
	items := l.source.items(snap)
	if tabs := l.source.tabs; tabs != nil {
		tabList, preferred := tabs(snap)
		l.Select = l.WithTabsAndItems(tabList, preferred, items)
	} else {
		l.Select = l.WithItems(items)
	}
	if actions := l.source.actions; actions != nil {
		l.Select = l.WithActions(actions(snap))
	}
	l.synced = true
	l.lastDomains = domains
	l.lastKey = key
	return l
}

func (l listDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	l.Select = l.WithPalette(palette)
	return l
}

func (l listDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := l.Select.Update(msg, screen)
	if updated, ok := next.(dialog.Select[intent]); ok {
		l.Select = updated
	}
	return l, cmd, result
}

func (m Model) openList(title string, width int, source listSource, actions ...dialog.Action[intent]) (Model, tea.Cmd) {
	return m.openListWithItems(title, width, source, source.items(m), actions...)
}

func (m Model) openListWithItems(title string, width int, source listSource, items []dialog.Item[intent], actions ...dialog.Action[intent]) (Model, tea.Cmd) {
	domains := m.domainSnapshot(source.domains)
	key := source.evalKey(m)
	snap := m
	snap.dialogs = nil
	cfg := dialog.SelectConfig[intent]{
		Palette:         m.palette,
		Title:           title,
		Width:           width,
		Items:           items,
		Empty:           source.empty,
		Actions:         actions,
		MultiSelect:     source.multiSelect,
		MultiSelectTabs: source.multiSelectTabs,
	}
	if source.typed != nil {
		typed := source.typed
		cfg.Query = func(query string) []dialog.Item[intent] { return typed(snap, query) }
	}
	if source.note != nil {
		cfg.Note = source.note(snap)
	}
	if source.tabs != nil {
		cfg.Tabs, cfg.Tab = source.tabs(snap)
	}
	if source.actions != nil {
		cfg.Actions = source.actions(snap)
	}
	list, cmd := dialog.NewSelectWithConfig(cfg)
	return m.pushDialog(listDialog{
		Select:      list,
		source:      source,
		synced:      true,
		lastDomains: domains,
		lastKey:     key,
	}), cmd
}

type textDialog struct {
	dialog.Text[intent]
	domains     dialogDomain
	key         func(Model) any
	body        func(Model, int) []string
	onClose     func(Model) Model
	synced      bool
	lastDomains dialogVersions
	lastKey     any
}

func (t textDialog) gated() bool {
	return t.domains != domainNone || t.key != nil
}

func (t textDialog) evalKey(m Model) any {
	if t.key == nil {
		return nil
	}
	return t.key(m)
}

func (t textDialog) needsSync(m Model) bool {
	if !t.gated() || !t.synced {
		return true
	}
	return m.domainSnapshot(t.domains) != t.lastDomains || t.evalKey(m) != t.lastKey
}

func (t textDialog) sync(m Model) textDialog {
	domains := m.domainSnapshot(t.domains)
	key := t.evalKey(m)
	snap := m
	snap.dialogs = nil
	body := t.body
	t.Text = t.WithBody(func(width int) []string { return body(snap, width) })
	t.synced = true
	t.lastDomains = domains
	t.lastKey = key
	return t
}

func (t textDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	t.Text = t.WithPalette(palette)
	return t
}

func (t textDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := t.Text.Update(msg, screen)
	if updated, ok := next.(dialog.Text[intent]); ok {
		t.Text = updated
	}
	return t, cmd, result
}

func (m Model) openText(title string, width int, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextWithClose(title, width, body, nil, actions...)
}

func (m Model) openTextWithDomains(title string, width int, domains dialogDomain, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domains, nil, body, nil, actions...)
}

func (m Model) openTextWithKey(title string, width int, domains dialogDomain, key func(Model) any, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domains, key, body, nil, actions...)
}

func (m Model) openTextWithClose(title string, width int, body func(Model, int) []string, onClose func(Model) Model, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domainTheme, nil, body, onClose, actions...)
}

func (m Model) openTextWithCloseDomains(title string, width int, domains dialogDomain, body func(Model, int) []string, onClose func(Model) Model, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domains, nil, body, onClose, actions...)
}

func (m Model) openTextFull(title string, width int, domains dialogDomain, key func(Model) any, body func(Model, int) []string, onClose func(Model) Model, actions ...dialog.Action[intent]) Model {
	text := dialog.NewText[intent](m.palette, title, width, nil, actions...)
	return m.pushDialog(textDialog{Text: text, domains: domains, key: key, body: body, onClose: onClose}.sync(m))
}

func (m Model) refreshDialogs() Model {
	if len(m.dialogs) == 0 {
		return m
	}
	var dialogs []dialog.Dialog[intent]
	for i, d := range m.dialogs {
		var updated dialog.Dialog[intent]
		switch d := d.(type) {
		case listDialog:
			if !d.needsSync(m) {
				continue
			}
			updated = d.sync(m)
		case textDialog:
			if !d.needsSync(m) {
				continue
			}
			updated = d.sync(m)
		default:
			continue
		}
		if dialogs == nil {
			dialogs = slices.Clone(m.dialogs)
		}
		dialogs[i] = updated
	}
	if dialogs != nil {
		m.dialogs = dialogs
	}
	return m
}

func (m Model) closeDialog(d dialog.Dialog[intent], chosen bool) (Model, tea.Cmd) {
	switch closed := d.(type) {
	case textDialog:
		if closed.onClose != nil {
			m = closed.onClose(m)
		}
	case oauthMenuDialog:
		if !chosen && closed.onDismiss != nil {
			return closed.onDismiss(m)
		}
	}
	return m, nil
}

func (m Model) updateDialog(msg tea.Msg) (Model, tea.Cmd) {
	top := len(m.dialogs) - 1
	screen := m.screenSize()
	if click, ok := msg.(tea.MouseClickMsg); ok && top > 0 && dialog.ClickedHeaderClose(click, m.dialogs[top].Panel(screen).Area, true) {
		msg = tea.KeyPressMsg{Code: tea.KeyEscape}
	}
	next, cmd, result := m.dialogs[top].Update(msg, screen)
	m.dialogs = slices.Clip(m.dialogs[:top])
	var dismissCmd tea.Cmd
	switch result.Effect() {
	case dialog.TransitionKeep:
		m = m.pushDialog(next)
	case dialog.TransitionPop, dialog.TransitionReplace:
		m, dismissCmd = m.closeDialog(next, result.Chosen)
	case dialog.TransitionCloseAll:
		var cmds []tea.Cmd
		m, dismissCmd = m.closeDialog(next, result.Chosen)
		if dismissCmd != nil {
			cmds = append(cmds, dismissCmd)
		}
		for i := len(m.dialogs) - 1; i >= 0; i-- {
			var c tea.Cmd
			m, c = m.closeDialog(m.dialogs[i], false)
			if c != nil {
				cmds = append(cmds, c)
			}
		}
		m.dialogs = nil
		dismissCmd = tea.Batch(cmds...)
	}
	if !result.Chosen || result.Intent == nil {
		return m, tea.Batch(cmd, dismissCmd)
	}
	m, chosen := result.Intent(m)
	return m, tea.Batch(cmd, dismissCmd, chosen)
}
