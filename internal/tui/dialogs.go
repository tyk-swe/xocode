package tui

import (
	"math/bits"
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

func (m *Model) bumpDomain(domains dialogDomain) {
	for d := domains; d != 0; d &= d - 1 {
		m.dialogVer[bits.TrailingZeros32(uint32(d))]++
	}
}

func (m Model) domainSnapshot(domains dialogDomain) [32]uint64 {
	var snap [32]uint64
	for d := domains; d != 0; d &= d - 1 {
		bit := bits.TrailingZeros32(uint32(d))
		snap[bit] = m.dialogVer[bit]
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

	typed   func(Model, string) []dialog.Item[intent]
	note    func(Model) string
	empty   string
	tabs    func(Model) ([]dialog.Tab, string)
	actions func(Model) []dialog.Action[intent]
}

func evalDialogKey(key func(Model) any, m Model) any {
	if key == nil {
		return nil
	}
	return key(m)
}

func dialogNeedsSync(m Model, domains dialogDomain, key func(Model) any, synced bool, lastDomains [32]uint64, lastKey any) bool {
	if (domains == domainNone && key == nil) || !synced {
		return true
	}
	return m.domainSnapshot(domains) != lastDomains || evalDialogKey(key, m) != lastKey
}

type listDialog struct {
	dialog.Select[intent]
	source      listSource
	synced      bool
	lastDomains [32]uint64
	lastKey     any
}

func (l listDialog) needsSync(m Model) bool {
	return dialogNeedsSync(m, l.source.domains, l.source.key, l.synced, l.lastDomains, l.lastKey)
}

func (l listDialog) sync(m Model) listDialog {
	domains := m.domainSnapshot(l.source.domains)
	key := evalDialogKey(l.source.key, m)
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
	key := evalDialogKey(source.key, m)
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
	lastDomains [32]uint64
	lastKey     any
}

func (t textDialog) needsSync(m Model) bool {
	return dialogNeedsSync(m, t.domains, t.key, t.synced, t.lastDomains, t.lastKey)
}

func (t textDialog) sync(m Model) textDialog {
	domains := m.domainSnapshot(t.domains)
	key := evalDialogKey(t.key, m)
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
	return m.openTextFull(title, width, domainTheme, nil, body, nil, actions...)
}

func (m Model) openTextWithDomains(title string, width int, domains dialogDomain, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domains, nil, body, nil, actions...)
}

func (m Model) openTextWithKey(title string, width int, domains dialogDomain, key func(Model) any, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextFull(title, width, domains, key, body, nil, actions...)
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
