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

	m = typeText(t, m, "/init")
	m = sendKey(t, m, press(tea.KeyEnter))
	agentsPath := filepath.Join(repoDir, config.AgentsFileName)
	if _, err := os.Stat(agentsPath); err != nil {
		t.Fatalf("expected /init to create AGENTS.md: %v", err)
	}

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

	for _, slash := range []string{"/instructions", "/rules", "/memory"} {
		m = typeText(t, m, slash)
		m = sendKey(t, m, press(tea.KeyEnter))
		view := ansi.Strip(m.View().Content)
		for _, want := range []string{
			"Instructions",
			"Active Instructions",
			"Instruction Sources",
			"config.toml (custom_instructions)",
			"xocode.toml (instructions)",
			"AGENTS.md",
		} {
			if !strings.Contains(view, want) {
				t.Fatalf("%s missing %q in view:\n%s", slash, want, view)
			}
		}
		if slash != "/memory" {
			m = sendKey(t, m, press(tea.KeyEscape))
		}
	}

	if err := os.Remove(agentsPath); err != nil {
		t.Fatal(err)
	}
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 36})
	resizedView := ansi.Strip(m.View().Content)
	if !strings.Contains(resizedView, "AGENTS.md") {
		t.Fatalf("expected open /instructions dialog to reuse cached snapshot on resize instead of re-reading disk:\n%s", resizedView)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	if err := os.WriteFile(agentsPath, []byte(strings.Repeat("rule line\n", 4000)), 0o644); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/instructions")
	m = sendKey(t, m, press(tea.KeyEnter))
	truncView := ansi.Strip(m.View().Content)
	if !strings.Contains(truncView, "Truncated") {
		t.Fatalf("expected /instructions to report truncation when exceeding byte budget, got:\n%s", truncView)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m.activeProj.Thread.ProviderInstanceID = "codex"
	m = typeText(t, m, "/instructions")
	m = sendKey(t, m, press(tea.KeyEnter))
	codexView := ansi.Strip(m.View().Content)
	if strings.Contains(codexView, "Truncated") {
		t.Fatalf("expected /instructions not to report truncation when large AGENTS.md is native to Codex, got:\n%s", codexView)
	}
	if !strings.Contains(codexView, "native") {
		t.Fatalf("expected /instructions to label AGENTS.md as native for Codex, got:\n%s", codexView)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	if err := os.WriteFile(filepath.Join(repoDir, config.ClaudeFileName), []byte("Shadowed rule."), 0o644); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/rules")
	m = sendKey(t, m, press(tea.KeyEnter))
	warnView := ansi.Strip(m.View().Content)
	for _, want := range []string{"Warnings (1)", "CLAUDE.md", "AGENTS.md"} {
		if !strings.Contains(warnView, want) {
			t.Fatalf("expected /rules to display shadowed CLAUDE.md warning (%q), got:\n%s", want, warnView)
		}
	}
}

func TestWorkflowToolsDisplaysWorkflowWebhooks(t *testing.T) {
	t.Parallel()

	m := bootModel(t, newFakeBackend(), 140, 40)
	defer m.Close()

	m = typeText(t, m, "/workflows tools")
	m = sendKey(t, m, press(tea.KeyEnter))
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Workflow tools") || !strings.Contains(view, "Workflow webhooks") {
		t.Fatalf("expected Workflow tools menu to display Workflow webhooks, got:\n%s", view)
	}
	if strings.Contains(view, "Project hooks") {
		t.Fatalf("expected Workflow tools menu not to display Project hooks, got:\n%s", view)
	}
}
