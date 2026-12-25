package cli_test

import (
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestMCPCLICommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := config.DefaultConfig(homeDir)
	cfg.MCP = config.ExternalMCPConfig{
		BindAddress: "127.0.0.1",
		Port:        port,
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	adapters := []provider.ProviderAdapter{mock.New()}

	urlOut := mustRunCLI(t, homeDir, adapters, "mcp", "url", "--json")
	var urlPayload struct {
		Enabled bool   `json:"enabled"`
		URL     string `json:"url"`
	}
	if err := json.Unmarshal([]byte(urlOut), &urlPayload); err != nil {
		t.Fatalf("unmarshal mcp url: %v\n%s", err, urlOut)
	}
	if !urlPayload.Enabled || !strings.HasSuffix(urlPayload.URL, "/mcp") {
		t.Fatalf("unexpected mcp url payload: %+v", urlPayload)
	}

	createOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "create", "--scope", "workspace-write", "--label", "codex-cli", "--json")
	var created domain.ExternalMCPTokenCreateResult
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatalf("unmarshal token create: %v\n%s", err, createOut)
	}
	if created.Token.ID == "" || created.Token.Scope != domain.ExternalMCPScopeWorkspaceWrite || created.Token.Label != "codex-cli" || created.Secret == "" {
		t.Fatalf("unexpected created token: %+v", created)
	}

	listOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "list", "--json")
	var listed []domain.ExternalMCPToken
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal token list: %v\n%s", err, listOut)
	}
	if len(listed) != 1 || listed[0].ID != created.Token.ID {
		t.Fatalf("unexpected token list: %+v", listed)
	}

	revokeOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "revoke", string(created.Token.ID), "--json")
	var revoked struct {
		ID      domain.ExternalMCPTokenID `json:"id"`
		Revoked bool                      `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(revokeOut), &revoked); err != nil {
		t.Fatalf("unmarshal token revoke: %v\n%s", err, revokeOut)
	}
	if !revoked.Revoked || revoked.ID != created.Token.ID {
		t.Fatalf("unexpected revoke payload: %+v", revoked)
	}

	listAfterOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "list", "--json")
	var listedAfter []domain.ExternalMCPToken
	if err := json.Unmarshal([]byte(listAfterOut), &listedAfter); err != nil {
		t.Fatalf("unmarshal token list after revoke: %v\n%s", err, listAfterOut)
	}
	if len(listedAfter) != 0 {
		t.Fatalf("expected 0 active tokens after revoke, got %+v", listedAfter)
	}

	// Verify hidden internal MCP bridge commands remain registered and hidden.
	root := cli.NewRootCommand()
	for _, hiddenName := range []string{app.MCPBridgeCommand, app.ACPMCPCallCommand} {
		cmd, _, err := root.Find([]string{hiddenName})
		if err != nil || cmd == nil || cmd.Name() != hiddenName || !cmd.Hidden {
			t.Fatalf("expected hidden command %q to remain registered, got cmd=%v err=%v", hiddenName, cmd, err)
		}
	}
}

func TestClientMCPCLICommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}

	addOut := mustRunCLI(t, homeDir, adapters,
		"mcp", "add", "my-stdio",
		"--command", "echo",
		"--arg", "hello",
		"--env", "PUBLIC_VAR=visible",
		"--env-secret", "API_TOKEN=super-secret-cli-value",
		"--json",
	)
	if strings.Contains(addOut, "super-secret-cli-value") {
		t.Fatalf("raw secret value leaked in mcp add --json output: %s", addOut)
	}
	var added domain.MCPServerView
	if err := json.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal mcp add: %v\n%s", err, addOut)
	}
	if added.Name != "my-stdio" || !added.Enabled || added.Transport.Type != "stdio" || added.Transport.Command != "echo" {
		t.Fatalf("unexpected added server: %+v", added)
	}

	listOut := mustRunCLI(t, homeDir, adapters, "mcp", "list", "--json")
	var listed domain.MCPServerListResult
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal mcp list: %v\n%s", err, listOut)
	}
	if len(listed.Servers) != 1 || listed.ActiveCount != 1 {
		t.Fatalf("unexpected mcp list: %+v", listed)
	}

	getOut := mustRunCLI(t, homeDir, adapters, "mcp", "get", "my-stdio")
	if strings.Contains(getOut, "super-secret-cli-value") {
		t.Fatalf("raw secret value leaked in mcp get output: %s", getOut)
	}
	if !strings.Contains(getOut, "my-stdio") || !strings.Contains(getOut, "PUBLIC_VAR = visible") || !strings.Contains(getOut, "<secret:") {
		t.Fatalf("expected visible PUBLIC_VAR and redacted secret ref in mcp get output:\n%s", getOut)
	}

	disableOut := mustRunCLI(t, homeDir, adapters, "mcp", "disable", "my-stdio", "--json")
	var disabled domain.MCPServerView
	if err := json.Unmarshal([]byte(disableOut), &disabled); err != nil {
		t.Fatalf("unmarshal mcp disable: %v\n%s", err, disableOut)
	}
	if disabled.Enabled {
		t.Fatalf("expected my-stdio disabled, got %+v", disabled)
	}

	enableOut := mustRunCLI(t, homeDir, adapters, "mcp", "enable", "my-stdio", "--json")
	var enabled domain.MCPServerView
	if err := json.Unmarshal([]byte(enableOut), &enabled); err != nil {
		t.Fatalf("unmarshal mcp enable: %v\n%s", err, enableOut)
	}
	if !enabled.Enabled {
		t.Fatalf("expected my-stdio enabled, got %+v", enabled)
	}

	mustRunCLI(t, homeDir, adapters,
		"mcp", "add", "remote-docs",
		"--url", "https://docs.example.test/mcp",
		"--oauth",
		"--oauth-client-id", "cli-client",
		"--json",
	)
	authStatusOut := mustRunCLI(t, homeDir, adapters, "mcp", "auth", "status", "remote-docs", "--json")
	var oauthStatus domain.MCPOAuthStatus
	if err := json.Unmarshal([]byte(authStatusOut), &oauthStatus); err != nil {
		t.Fatalf("unmarshal auth status: %v\n%s", err, authStatusOut)
	}
	if !oauthStatus.Configured || oauthStatus.Authenticated || oauthStatus.ClientID != "cli-client" {
		t.Fatalf("unexpected oauth status: %+v", oauthStatus)
	}

	rmOut := mustRunCLI(t, homeDir, adapters, "mcp", "remove", "my-stdio", "--json")
	if !strings.Contains(rmOut, `"removed": true`) {
		t.Fatalf("unexpected mcp remove output: %s", rmOut)
	}
}

func TestOpenBrowserURLValidation(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"https://auth.example.com/authorize?state=123",
		"http://127.0.0.1:43210/callback",
		"http://localhost:8080/login",
	} {
		if _, err := cli.ValidateBrowserURLForTest(valid); err != nil {
			t.Fatalf("ValidateBrowserURLForTest(%q) unexpected error: %v", valid, err)
		}
	}

	for _, invalid := range []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"https://user:pass@example.com/auth",
		"https://example.com/auth\nmalicious",
	} {
		if err := cli.OpenBrowserURLForTest(invalid); err == nil {
			t.Fatalf("OpenBrowserURLForTest(%q) succeeded, want error", invalid)
		}
	}
}
