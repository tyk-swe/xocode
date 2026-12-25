package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/config"
)

func TestInitAndRulesSlashCommands(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/tui\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("instructions = \"Always verify build.\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fb := newFakeBackend()
	fb.projects[0].WorkspaceRoot = repoDir
	fb.threads["thr_1"].Thread.WorktreePath = ""

	m := bootModel(t, fb, 140, 40)
	defer m.Close()
	m.defaultConfig.CustomInstructions = "Global TUI rule."

	// 1. /init scaffolds AGENTS.md when absent.
	m = typeText(t, m, "/init")
	m = sendKey(t, m, press(tea.KeyEnter))
	agentsPath := filepath.Join(repoDir, config.AgentsFileName)
	if _, err := os.Stat(agentsPath); err != nil {
		t.Fatalf("expected /init to create AGENTS.md: %v", err)
	}

	// 2. Running /init again opens an overwrite confirmation dialog instead of silently overwriting.
	if err := os.WriteFile(agentsPath, []byte("User customized rules."), 0o644); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/init")
	m = sendKey(t, m, press(tea.KeyEnter))
	confirmView := ansi.Strip(m.View().Content)
	if !strings.Contains(confirmView, "Overwrite AGENTS.md?") {
		t.Fatalf("expected overwrite confirmation dialog on second /init, got:\n%s", confirmView)
	}
	data, err := os.ReadFile(agentsPath)
	if err != nil || string(data) != "User customized rules." {
		t.Fatalf("expected existing AGENTS.md untouched before confirmation, got %q (err=%v)", data, err)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	// 3. /rules lists ordered instruction sources with tier and byte sizes.
	m = typeText(t, m, "/rules")
	m = sendKey(t, m, press(tea.KeyEnter))
	rulesView := ansi.Strip(m.View().Content)
	for _, want := range []string{
		"Active Rules",
		"config.toml (custom_instructions)",
		"xocode.toml (instructions)",
		"AGENTS.md",
	} {
		if !strings.Contains(rulesView, want) {
			t.Fatalf("/rules missing %q in view:\n%s", want, rulesView)
		}
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	// 4. /rules reports truncation when total bytes exceed the budget.
	if err := os.WriteFile(agentsPath, []byte(strings.Repeat("rule line\n", 4000)), 0o644); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/rules")
	m = sendKey(t, m, press(tea.KeyEnter))
	truncView := ansi.Strip(m.View().Content)
	if !strings.Contains(truncView, "Truncated") {
		t.Fatalf("expected /rules to report truncation when exceeding byte budget, got:\n%s", truncView)
	}
}
