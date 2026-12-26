package tui

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestMCPDialogListToggleTestOAuthAndStatusSummary(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.mcpListResult = domain.MCPServerListResult{
		Scope: domain.MCPScopeGlobal,
		Servers: []domain.MCPServerView{
			{
				Name:      "docs",
				Enabled:   true,
				DefinedIn: domain.MCPScopeGlobal,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://docs.example.test/mcp",
					OAuth: &domain.MCPOAuthConfig{
						ClientID: "cid-1",
					},
				},
				OAuth: domain.MCPOAuthStatus{
					Configured:    true,
					Authenticated: false,
					ClientID:      "cid-1",
				},
				ResolutionErrors: []domain.MCPServerResolutionErrorView{
					{Server: "docs", Variable: "OAuth", Message: `MCP server "docs" variable "OAuth": OAuth login required`},
				},
			},
			{
				Name:      "local-fs",
				Enabled:   true,
				DefinedIn: domain.MCPScopeProject,
				Transport: domain.MCPServerTransport{
					Type:    "stdio",
					Command: "npx",
					Args:    []string{"-y", "@modelcontextprotocol/server-filesystem"},
				},
			},
		},
		ActiveCount: 1,
		ErrorCount:  1,
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/status")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Status", "MCP", "1 active · 1 error · /mcp"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/mcp")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP servers", "1 active · 1 error", "docs", "oauth login required", "local-fs", "stdio: npx"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP: docs", "Inspect details", "Test connection", "Disable globally", "OAuth login"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Resolution errors:", "OAuth login required"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"MCP servers › MCP: docs", "esc back"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	fb.mu.Lock()
	fb.mcpTestFn = func(in domain.MCPServerTestInput) (domain.MCPHealthStatus, error) {
		return domain.MCPHealthStatus{
			OK:        true,
			CheckedAt: time.Now().UTC(),
			LatencyMs: 18,
			ToolCount: 3,
		}, nil
	}
	fb.mu.Unlock()
	m = typeText(t, m, "http")
	fb.mu.Lock()
	testsWhileSearching := len(fb.mcpTests)
	fb.mu.Unlock()
	if testsWhileSearching != 0 {
		t.Fatalf("expected typing 't' in MCP search not to trigger test probe, got %d tests", testsWhileSearching)
	}
	assertScreen(t, m, []string{"docs"}, []string{"local-fs"})
	for range 4 {
		m = sendKey(t, m, press(tea.KeyBackspace))
	}

	m = sendKey(t, m, press('t', tea.ModCtrl))
	assertScreen(t, m, []string{"MCP docs OK (18ms, 3 tools)"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP: docs", "Inspect details", "Test connection", "Disable globally", "OAuth login"}, nil)

	m = typeText(t, m, "Disable globally")
	m = sendKey(t, m, press(tea.KeyEnter))

	fb.mu.Lock()
	toggleCount := len(fb.mcpToggles)
	var lastToggle domain.MCPServerToggleInput
	if toggleCount > 0 {
		lastToggle = fb.mcpToggles[toggleCount-1]
	}
	fb.mu.Unlock()
	if toggleCount != 1 || lastToggle.Name != "docs" || lastToggle.Enabled {
		t.Fatalf("expected docs disabled toggle, got count=%d last=%+v", toggleCount, lastToggle)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "OAuth login")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"OAuth login: docs", "https://auth.example.test/authorize", "Wait for browser callback", "Paste authorization code"}, nil)

	m = typeText(t, m, "View authorization URL")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"OAuth: docs", "Authorization URL:", "https://auth.example.test/authorize"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))
	assertScreen(t, m, []string{"OAuth login: docs"}, nil)
	for range len("View authorization URL") {
		m = sendKey(t, m, press(tea.KeyBackspace))
	}
	assertScreen(t, m, []string{"OAuth login: docs", "Wait for browser callback"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	completeCount := len(fb.mcpOAuthCompletes)
	fb.mu.Unlock()
	if completeCount != 1 {
		t.Fatalf("expected CompleteMCPOAuth to be called once, got %d", completeCount)
	}
}

func TestMCPDialogNilBackendAndScopeActions(t *testing.T) {
	t.Parallel()

	nilModel := NewModel(nil)
	defer nilModel.Close()
	if cmd := nilModel.loadMCPServersCmd(); cmd != nil {
		t.Fatalf("expected nil loadMCPServersCmd with nil backend")
	}
	if cmd := nilModel.toggleMCPServerCmd("docs", domain.MCPServerTarget{}, true); cmd != nil {
		t.Fatalf("expected nil toggleMCPServerCmd with nil backend")
	}
	if cmd := nilModel.testMCPServerCmd("docs"); cmd != nil {
		t.Fatalf("expected nil testMCPServerCmd with nil backend")
	}
	if cmd := nilModel.startMCPOAuthCmd("docs"); cmd != nil {
		t.Fatalf("expected nil startMCPOAuthCmd with nil backend")
	}
	if cmd := nilModel.completeMCPOAuthCmd("docs", "flow", "code"); cmd != nil {
		t.Fatalf("expected nil completeMCPOAuthCmd with nil backend")
	}
	if cmd := nilModel.logoutMCPOAuthCmd("docs"); cmd != nil {
		t.Fatalf("expected nil logoutMCPOAuthCmd with nil backend")
	}
	_, _ = nilModel.openStatus()
	_, _ = nilModel.openMCP()

	fb := newFakeBackend()
	fb.mcpListResult = domain.MCPServerListResult{
		Scope: domain.MCPScopeThread,
		Servers: []domain.MCPServerView{
			{
				Name:      "docs",
				Enabled:   false,
				DefinedIn: domain.MCPScopeGlobal,
				ScopeEnabled: map[domain.MCPScope]bool{
					domain.MCPScopeGlobal:  true,
					domain.MCPScopeProject: false,
					domain.MCPScopeThread:  false,
				},
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://docs.example.test/mcp",
				},
			},
			{
				Name:      "local-fs",
				Enabled:   false,
				DefinedIn: domain.MCPScopeProject,
				ScopeEnabled: map[domain.MCPScope]bool{
					domain.MCPScopeProject: true,
					domain.MCPScopeThread:  false,
				},
				Transport: domain.MCPServerTransport{
					Type:    "stdio",
					Command: "npx",
				},
			},
		},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	if m.activeProjectID() == "" || m.activeThreadID == "" {
		t.Fatalf("expected active project and thread in test model, got project=%q thread=%q", m.activeProjectID(), m.activeThreadID)
	}

	m = typeText(t, m, "/mcp")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"MCP: docs",
		"Enable for this thread",
		"Enable for this project",
		"Disable globally",
	}, nil)

	m = typeText(t, m, "Disable globally")
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	if len(fb.mcpToggles) != 1 || fb.mcpToggles[0].Name != "docs" || fb.mcpToggles[0].Target.Scope() != domain.MCPScopeGlobal || fb.mcpToggles[0].Enabled {
		t.Fatalf("expected global disable toggle for docs, got %+v", fb.mcpToggles)
	}
	fb.mu.Unlock()

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"MCP: local-fs",
		"Enable for this thread",
		"Disable for this project",
	}, []string{"Disable globally", "Enable globally"})
}
