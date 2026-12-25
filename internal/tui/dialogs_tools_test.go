package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestToolsDialogTabsToggleImportAndSkills(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.mcpServers = []domain.MCPServerSummary{
		{
			Name:    "github",
			Scope:   "global",
			Enabled: true,
			Type:    "http",
			URL:     "https://mcp.github.example/mcp",
			OAuth: domain.MCPOAuthStatus{
				Configured: true,
				State:      domain.MCPOAuthStateConnected,
			},
		},
	}
	fb.discoveredMCP = []domain.DiscoveredMCPServer{
		{
			Source:     "claude",
			SourcePath: "/home/user/.claude.json",
			RawName:    "linear",
			Name:       "linear",
			NameValid:  true,
			Transport: domain.MCPServerTransport{
				Type: "http",
				URL:  "https://mcp.linear.example/mcp",
			},
		},
	}
	fb.skills = []domain.SkillStatus{
		{
			Name:     "review-pr",
			Path:     "/home/user/.xocode/skills/review-pr/SKILL.md",
			Disabled: false,
		},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/tools")
	m = sendKey(t, m, press(tea.KeyEnter))

	view := screen(m)
	if !strings.Contains(view, "Tools") || !strings.Contains(view, "Servers (1)") || !strings.Contains(view, "Import (1)") || !strings.Contains(view, "Skills (1)") {
		t.Fatalf("tools dialog did not render expected tabs:\n%s", view)
	}
	if !strings.Contains(view, "github") {
		t.Fatalf("servers tab did not render github server:\n%s", view)
	}

	// Pressing Enter toggles the selected MCP server's enabled state.
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	enabledAfterToggle := fb.mcpServers[0].Enabled
	fb.mu.Unlock()
	if enabledAfterToggle {
		t.Fatalf("expected Enter on server to disable github")
	}

	// Tab switches to Import tab, and Enter imports the discovered server.
	m = sendKey(t, m, press(tea.KeyTab))
	view = screen(m)
	if !strings.Contains(view, "linear") {
		t.Fatalf("import tab did not render discovered linear server:\n%s", view)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	serverCount := len(fb.mcpServers)
	fb.mu.Unlock()
	if serverCount != 2 {
		t.Fatalf("expected Import Enter to add linear server, got %d servers", serverCount)
	}

	// Tab switches to Skills tab, and Enter toggles the selected skill.
	m = sendKey(t, m, press(tea.KeyTab))
	view = screen(m)
	if !strings.Contains(view, "review-pr") {
		t.Fatalf("skills tab did not render review-pr:\n%s", view)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	skillDisabled := fb.skills[0].Disabled
	fb.mu.Unlock()
	if !skillDisabled {
		t.Fatalf("expected Enter on skill to disable review-pr")
	}
}
