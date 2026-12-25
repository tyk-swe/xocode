package tui

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const categoryProvider = "Provider"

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

func (m Model) activeProviderCommands() []keymap.Command {
	p := m.activeProj
	if p == nil || p.Thread.ActiveProviderThreadID == nil {
		return nil
	}
	for _, pt := range p.ProviderThreads {
		if pt.ID != *p.Thread.ActiveProviderThreadID || pt.ProviderInstanceID != p.Thread.ProviderInstanceID {
			continue
		}
		raw, err := json.Marshal(pt.Metadata["availableCommands"])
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
	return nil
}
