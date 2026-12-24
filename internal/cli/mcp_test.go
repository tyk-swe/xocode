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
