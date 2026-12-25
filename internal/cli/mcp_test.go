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

func TestMCPServersAndSkillsCLICommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	projectDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}

	// Add a global stdio MCP server with a secret env var.
	addOut := mustRunCLI(t, homeDir, adapters, "mcp", "servers", "add", "local_tools",
		"--command", "npx", "--arg", "-y", "--arg", "@demo/mcp",
		"--secret-env", "API_TOKEN=secret-123", "--json")
	var added domain.MCPServerSummary
	if err := json.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal add: %v\n%s", err, addOut)
	}
	if added.Name != "local_tools" || added.Type != "stdio" || !added.Enabled || added.StartEager {
		t.Fatalf("unexpected added server: %+v", added)
	}
	if strings.Contains(addOut, "secret-123") {
		t.Fatalf("add output leaked secret: %s", addOut)
	}

	// Toggle eager-start on and verify via list.
	toggleOut := mustRunCLI(t, homeDir, adapters, "mcp", "servers", "toggle", "local_tools", "--eager", "--json")
	var toggled domain.MCPServerSummary
	if err := json.Unmarshal([]byte(toggleOut), &toggled); err != nil {
		t.Fatalf("unmarshal toggle: %v\n%s", err, toggleOut)
	}
	if !toggled.StartEager || !toggled.Enabled {
		t.Fatalf("expected eager=true enabled=true, got %+v", toggled)
	}

	// Add an OAuth HTTP server.
	addHTTPOut := mustRunCLI(t, homeDir, adapters, "mcp", "servers", "add", "linear",
		"--url", "https://mcp.linear.app/mcp", "--oauth", "--json")
	var addedHTTP domain.MCPServerSummary
	if err := json.Unmarshal([]byte(addHTTPOut), &addedHTTP); err != nil {
		t.Fatalf("unmarshal add http: %v\n%s", err, addHTTPOut)
	}
	if addedHTTP.Type != "http" || !addedHTTP.OAuth.Configured || addedHTTP.OAuth.State != domain.MCPOAuthStateRequired {
		t.Fatalf("unexpected oauth server: %+v", addedHTTP)
	}

	// Register a project and override server enabled state for that project.
	_ = mustRunCLI(t, homeDir, adapters, "project", "add", projectDir, "--json")
	projToggleOut := mustRunCLI(t, homeDir, adapters, "mcp", "servers", "toggle", "local_tools", "--disable", "--project", projectDir, "--json")
	var projToggled domain.MCPServerSummary
	if err := json.Unmarshal([]byte(projToggleOut), &projToggled); err != nil {
		t.Fatalf("unmarshal project toggle: %v\n%s", err, projToggleOut)
	}
	if projToggled.Enabled || projToggled.Scope != "project" {
		t.Fatalf("expected project override disabled, got %+v", projToggled)
	}

	// Manage disabledSkills globally and per project.
	disOut := mustRunCLI(t, homeDir, adapters, "skills", "disable", "noisy-skill", "--json")
	var disSkill domain.SkillStatus
	if err := json.Unmarshal([]byte(disOut), &disSkill); err != nil {
		t.Fatalf("unmarshal skill disable: %v\n%s", err, disOut)
	}
	if !disSkill.Disabled {
		t.Fatalf("expected noisy-skill disabled, got %+v", disSkill)
	}

	enProjOut := mustRunCLI(t, homeDir, adapters, "skills", "enable", "noisy-skill", "--project", projectDir, "--json")
	var enProjSkill domain.SkillStatus
	if err := json.Unmarshal([]byte(enProjOut), &enProjSkill); err != nil {
		t.Fatalf("unmarshal project skill enable: %v\n%s", err, enProjOut)
	}
	if enProjSkill.Disabled || enProjSkill.ProjectOverride == nil || *enProjSkill.ProjectOverride {
		t.Fatalf("expected project skill override enabled, got %+v", enProjSkill)
	}

	skillsListOut := mustRunCLI(t, homeDir, adapters, "skills", "list", "--project", projectDir, "--json")
	var skillsList []domain.SkillStatus
	if err := json.Unmarshal([]byte(skillsListOut), &skillsList); err != nil {
		t.Fatalf("unmarshal skills list: %v\n%s", err, skillsListOut)
	}
	if len(skillsList) == 0 {
		t.Fatalf("expected at least one skill in list")
	}

	// Remove global server.
	remOut := mustRunCLI(t, homeDir, adapters, "mcp", "servers", "remove", "linear", "--json")
	if !strings.Contains(remOut, `"removed": true`) {
		t.Fatalf("unexpected remove output: %s", remOut)
	}
}
