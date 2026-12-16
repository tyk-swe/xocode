package tui

import (
	"strings"

	"github.com/tyk-swe/xocode/internal/tui/composer"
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
	if strings.Contains(fields[0], "/") {
		return SlashCommand{}, false
	}
	return SlashCommand{
		Name: strings.ToLower(fields[0]),
		Args: fields[1:],
		Raw:  strings.TrimSpace(strings.TrimPrefix(body, fields[0])),
	}, true
}
