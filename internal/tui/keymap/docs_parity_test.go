package keymap_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func extractSlashCommandsSection(doc string) string {
	const header = "## Composer slash commands"
	idx := strings.Index(doc, header)
	if idx == -1 {
		return ""
	}
	rest := doc[idx+len(header):]
	if next := strings.Index(rest, "\n## "); next != -1 {
		return rest[:next]
	}
	return rest
}

func checkSlashCommandDocsParity(cmds []keymap.Command, doc string) []string {
	section := extractSlashCommandsSection(doc)
	if section == "" {
		return []string{"docs/user/tui.md is missing the '## Composer slash commands' section"}
	}

	var errs []string
	for _, cmd := range cmds {
		if cmd.Hidden || cmd.Slash == "" {
			continue
		}
		pattern := "`/" + regexp.QuoteMeta(cmd.Slash) + `(?:[\s` + "`" + `])`
		if !regexp.MustCompile(pattern).MatchString(section) {
			errs = append(errs, fmt.Sprintf("slash command /%s (%s) is not documented in docs/user/tui.md", cmd.Slash, cmd.ID))
		}
	}
	return errs
}

func TestSlashCommandDocsParity(t *testing.T) {
	t.Parallel()

	docPath := filepath.Join("..", "..", "..", "docs", "user", "tui.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(data)

	if errs := checkSlashCommandDocsParity(keymap.Commands(), doc); len(errs) > 0 {
		t.Fatalf("TUI slash command documentation parity errors:\n%s", strings.Join(errs, "\n"))
	}

	t.Run("fails cleanly on simulated undocumented slash command", func(t *testing.T) {
		t.Parallel()
		cmds := append(keymap.Commands(), keymap.Command{
			ID:    keymap.ID("test.undocumented"),
			Title: "Undocumented slash command",
			Slash: "undocumented-slash",
		})
		errs := checkSlashCommandDocsParity(cmds, doc)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "/undocumented-slash") {
			t.Fatalf("expected undocumented slash command error for /undocumented-slash, got: %v", errs)
		}
	})
}
