package tui

import (
	"encoding/json"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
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

func (m Model) exactProviderCommand() bool {
	sc, ok := ParseSlashCommand(m.composer.Value())
	if !ok || sc.Name == "" || sc.Raw != "" || sc.Name == "clear" {
		return false
	}
	_, local := keymap.ForSlash(sc.Name)
	return !local && m.supportsCommand(sc.Name)
}

func (m Model) supportsCommand(name string) bool {
	if caps := m.activeCapabilities(); name == "compact" && caps != nil && caps.Context.CanCompactContext {
		return true
	}
	p := m.activeProj
	if p == nil || p.Thread.ActiveProviderThreadID == nil {
		return false
	}
	for _, pt := range p.ProviderThreads {
		if pt.ID != *p.Thread.ActiveProviderThreadID || pt.ProviderInstanceID != p.Thread.ProviderInstanceID {
			continue
		}
		raw, err := json.Marshal(pt.Metadata["availableCommands"])
		var commands []struct{ Name string }
		if err != nil || json.Unmarshal(raw, &commands) != nil {
			return false
		}
		for _, cmd := range commands {
			if strings.EqualFold(strings.TrimPrefix(cmd.Name, "/"), name) {
				return true
			}
		}
	}
	return false
}
