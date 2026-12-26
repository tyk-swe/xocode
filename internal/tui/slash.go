package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const (
	categoryCustom   = "Custom"
	categoryProvider = "Provider"
)

type SlashCommand struct {
	draft composer.Draft
	Name  string
	Args  []string
	Raw   string
}

func ParseSlashCommand(input string) (SlashCommand, bool) {
	trimmed := strings.TrimSpace(input)
	body, found := strings.CutPrefix(trimmed, "/")
	if !found {
		return SlashCommand{}, false
	}
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return SlashCommand{Raw: trimmed}, true
	}
	if !domain.IsSlashCommand(trimmed) {
		return SlashCommand{}, false
	}
	return SlashCommand{
		Name: strings.ToLower(fields[0]),
		Args: fields[1:],
		Raw:  strings.TrimSpace(strings.TrimPrefix(body, fields[0])),
	}, true
}

func ParseShellCommand(input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	body, found := strings.CutPrefix(trimmed, "!")
	if !found {
		return "", false
	}
	return strings.TrimSpace(body), true
}

func (m Model) exactProviderCommand() bool {
	sc, ok := ParseSlashCommand(m.composer.Value())
	if !ok || sc.Name == "" || sc.Raw != "" || sc.Name == "clear" {
		return false
	}
	_, local := m.registry().ForSlash(sc.Name)
	return !local && m.supportsCommand(sc.Name)
}

func (m Model) supportsCommand(name string) bool {
	if caps := m.activeCapabilities(); name == "compact" && caps != nil && caps.Context.CanCompactContext {
		return true
	}
	return slices.ContainsFunc(m.activeProviderCommands(), func(cmd keymap.Command) bool {
		return strings.EqualFold(cmd.Slash, name)
	})
}

type providerCommandCache struct {
	proj               *domain.ThreadProjection
	hasActive          bool
	providerThreadID   domain.ProviderThreadID
	providerInstanceID domain.ProviderInstanceID
	updatedAt          time.Time
	commands           []keymap.Command
	version            uint64
}

func activeProviderThread(p *domain.ThreadProjection) (domain.ProviderThread, bool) {
	if p == nil || p.Thread.ActiveProviderThreadID == nil {
		return domain.ProviderThread{}, false
	}
	for _, pt := range p.ProviderThreads {
		if pt.ID == *p.Thread.ActiveProviderThreadID && pt.ProviderInstanceID == p.Thread.ProviderInstanceID {
			return pt, true
		}
	}
	return domain.ProviderThread{}, false
}

func (c providerCommandCache) matches(p *domain.ThreadProjection, pt domain.ProviderThread, hasActive bool) bool {
	if c.proj != p || c.hasActive != hasActive {
		return false
	}
	if !hasActive {
		return true
	}
	return c.providerThreadID == pt.ID && c.providerInstanceID == pt.ProviderInstanceID && c.updatedAt.Equal(pt.UpdatedAt)
}

func providerCommandsEqual(a, b []keymap.Command) bool {
	return slices.EqualFunc(a, b, func(x, y keymap.Command) bool {
		return x.Category == y.Category && x.Title == y.Title && x.Slash == y.Slash
	})
}

func parseProviderCommands(pt domain.ProviderThread) []keymap.Command {
	rawVal := pt.Metadata["availableCommands"]
	if rawVal == nil {
		return nil
	}
	raw, err := json.Marshal(rawVal)
	var advertised []struct {
		Name        string
		Description string
	}
	if err != nil || json.Unmarshal(raw, &advertised) != nil {
		return nil
	}
	var commands []keymap.Command
	for _, entry := range advertised {
		name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(entry.Name), "/"))
		if name == "" || slices.ContainsFunc(commands, func(c keymap.Command) bool { return c.Slash == name }) {
			continue
		}
		commands = append(commands, keymap.Command{
			Category: categoryProvider,
			Title:    cmp.Or(strings.TrimSpace(entry.Description), "Run provider command /"+name),
			Slash:    name,
		})
	}
	return commands
}

func (m Model) syncProviderCommands() Model {
	pt, ok := activeProviderThread(m.activeProj)
	if m.providerCommands.matches(m.activeProj, pt, ok) {
		return m
	}
	var commands []keymap.Command
	if ok {
		commands = parseProviderCommands(pt)
	}
	version := m.providerCommands.version
	if !providerCommandsEqual(m.providerCommands.commands, commands) {
		version++
	}
	m.providerCommands = providerCommandCache{
		proj:               m.activeProj,
		hasActive:          ok,
		providerThreadID:   pt.ID,
		providerInstanceID: pt.ProviderInstanceID,
		updatedAt:          pt.UpdatedAt,
		commands:           commands,
		version:            version,
	}
	return m
}

func (m Model) activeProviderCommands() []keymap.Command {
	pt, ok := activeProviderThread(m.activeProj)
	if m.providerCommands.matches(m.activeProj, pt, ok) {
		return m.providerCommands.commands
	}
	if !ok {
		return nil
	}
	return parseProviderCommands(pt)
}

type customCommandKey struct {
	target       domain.WorkspaceTarget
	worktreePath string
	refreshGen   uint64
}

type customCommandCache struct {
	key         customCommandKey
	requested   bool
	rev         uint64
	cancel      context.CancelFunc
	commands    []keymap.Command
	diagnostics []prompt.SlashCommandDiagnostic
	version     uint64
	warnedSig   string
}

type customCommandsMsg struct {
	rev     uint64
	catalog prompt.SlashCommandCatalog
	err     error
}

func (m Model) customCommandKey() customCommandKey {
	worktree := ""
	if m.activeProj != nil {
		worktree = m.activeProj.Thread.WorktreePath
	}
	return customCommandKey{
		target:       m.target(),
		worktreePath: worktree,
		refreshGen:   m.customCommands.key.refreshGen,
	}
}

func (m Model) syncCustomCommands() (Model, tea.Cmd) {
	if m.backend == nil {
		return m, nil
	}
	key := m.customCommandKey()
	if m.customCommands.requested && m.customCommands.key == key {
		return m, nil
	}
	return m.fetchCustomCommands(key)
}

func (m Model) refreshCustomCommands() (Model, tea.Cmd) {
	if m.backend == nil {
		return m, nil
	}
	key := m.customCommandKey()
	key.refreshGen++
	return m.fetchCustomCommands(key)
}

func (m Model) fetchCustomCommands(key customCommandKey) (Model, tea.Cmd) {
	if m.customCommands.cancel != nil {
		m.customCommands.cancel()
	}
	m.customCommands.key = key
	m.customCommands.requested = true
	m.customCommands.rev++
	rev := m.customCommands.rev
	ctx, cancel := context.WithCancel(m.ctx)
	m.customCommands.cancel = cancel
	b := m.backend
	target := key.target
	return m, func() tea.Msg {
		defer cancel()
		catalog, err := b.SlashCommands(ctx, target)
		return customCommandsMsg{rev: rev, catalog: catalog, err: err}
	}
}

func (m Model) applyCustomCommands(msg customCommandsMsg) (Model, tea.Cmd) {
	if msg.rev != m.customCommands.rev || msg.err != nil {
		return m, nil
	}
	commands := make([]keymap.Command, 0, len(msg.catalog.Commands))
	for _, entry := range msg.catalog.Commands {
		if entry.Name == "" {
			continue
		}
		commands = append(commands, keymap.Command{
			Category:  categoryCustom,
			Title:     cmp.Or(entry.Description, "Run custom command /"+entry.Name),
			Slash:     entry.Name,
			Args:      entry.ArgumentHint,
			NeedsArgs: entry.ExpectsArgs,
		})
	}
	if !customCommandsEqual(m.customCommands.commands, commands) {
		m.customCommands.commands = commands
		m.customCommands.version++
	}
	m.customCommands.diagnostics = msg.catalog.Diagnostics
	if len(msg.catalog.Diagnostics) > 0 {
		sig := customDiagnosticsSignature(msg.catalog.Diagnostics)
		if sig != m.customCommands.warnedSig {
			m.customCommands.warnedSig = sig
			return m, m.setToast(toastWarn, formatCustomCommandDiagnostics(msg.catalog.Diagnostics))
		}
	} else {
		m.customCommands.warnedSig = ""
	}
	return m, nil
}

func customCommandsEqual(a, b []keymap.Command) bool {
	return slices.EqualFunc(a, b, func(x, y keymap.Command) bool {
		return x.Category == y.Category && x.Title == y.Title && x.Slash == y.Slash &&
			x.Args == y.Args && x.NeedsArgs == y.NeedsArgs
	})
}

func customDiagnosticsSignature(diags []prompt.SlashCommandDiagnostic) string {
	var b strings.Builder
	for _, d := range diags {
		b.WriteString(d.Path)
		b.WriteByte('|')
		b.WriteString(d.Message)
		b.WriteByte('\n')
	}
	return b.String()
}

func formatCustomCommandDiagnostics(diags []prompt.SlashCommandDiagnostic) string {
	if len(diags) == 1 {
		return "Custom command warning: " + diags[0].Message
	}
	return fmt.Sprintf("Custom command warnings (%d): %s", len(diags), diags[0].Message)
}

func (m Model) activeCustomCommands() []keymap.Command {
	return m.customCommands.commands
}

func (m Model) supportsCustomCommand(name string) bool {
	return slices.ContainsFunc(m.customCommands.commands, func(cmd keymap.Command) bool {
		return strings.EqualFold(cmd.Slash, name)
	})
}
