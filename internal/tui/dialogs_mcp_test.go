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

	// Open /status and verify MCP summary row appears with active count, error count, and /mcp hint.
	m = typeText(t, m, "/status")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Status", "MCP", "1 active · 1 error · /mcp"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	// Open /mcp and verify servers, scope, transport, OAuth status, and error marker render.
	m = typeText(t, m, "/mcp")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP servers", "1 active · 1 error", "docs", "oauth login required", "local-fs", "stdio: npx"}, nil)

	// Press Enter -> Inspect details to verify full resolution error details are shown.
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP: docs", "Inspect details", "Test connection", "Disable globally", "OAuth login"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Resolution errors:", "OAuth login required"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	// Press 't' to test the selected server ("docs").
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
	m = sendKey(t, m, press('t'))
	assertScreen(t, m, []string{"MCP docs OK (18ms, 3 tools)"}, nil)

	// Press Enter on "docs" to open action menu, verify toggle and OAuth login actions exist.
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"MCP: docs", "Inspect details", "Test connection", "Disable globally", "OAuth login"}, nil)

	// Filter to "Disable globally" and execute it.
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

	// Open "docs" actions again and trigger OAuth login -> headless flow menu.
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "OAuth login")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"OAuth login: docs", "https://auth.example.test/authorize", "Wait for browser callback", "Paste authorization code"}, nil)

	// Choose "Wait for browser callback" to complete OAuth flow.
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	completeCount := len(fb.mcpOAuthCompletes)
	fb.mu.Unlock()
	if completeCount != 1 {
		t.Fatalf("expected CompleteMCPOAuth to be called once, got %d", completeCount)
	}
}
