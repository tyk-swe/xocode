package mcpdiscover

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverClaudeAndCodexConfigsWithRedactionAndReadOnlyGuarantee(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	workspaceDir := t.TempDir()

	claudePath := filepath.Join(homeDir, ".claude.json")
	claudeContent := `{
  "mcpServers": {
    "GitHub Server": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": {
        "GITHUB_TOKEN": "ghp_super_secret_token",
        "LOG_LEVEL": "info"
      }
    },
    "linear": {
      "type": "http",
      "url": "https://mcp.linear.app/mcp",
      "headers": {
        "Authorization": "Bearer lin_secret_123",
        "X-Team": "eng"
      }
    }
  }
}`
	if err := os.WriteFile(claudePath, []byte(claudeContent), 0o600); err != nil {
		t.Fatalf("write .claude.json: %v", err)
	}

	codexDir := filepath.Join(homeDir, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	codexPath := filepath.Join(codexDir, "config.toml")
	codexContent := `[mcp_servers.docs]
url = "https://docs.example.com/mcp"

[mcp_servers.docs.http_headers]
X-API-Key = "docs_secret_key"

[mcp_servers.local_db]
command = "uvx"
args = ["mcp-server-sqlite", "--db-path", "test.db"]
`
	if err := os.WriteFile(codexPath, []byte(codexContent), 0o600); err != nil {
		t.Fatalf("write codex config.toml: %v", err)
	}

	discovered := Discover(Options{
		UserHomeDir:   homeDir,
		WorkspaceRoot: workspaceDir,
		ExistingNames: map[string]bool{"linear": true},
	})
	if len(discovered) != 4 {
		t.Fatalf("discovered %d servers, want 4: %+v", len(discovered), discovered)
	}

	// Verify secrets never appear in JSON serialization.
	encoded, err := json.Marshal(discovered)
	if err != nil {
		t.Fatalf("marshal discovered: %v", err)
	}
	jsonText := string(encoded)
	for _, secret := range []string{"ghp_super_secret_token", "lin_secret_123", "docs_secret_key"} {
		if strings.Contains(jsonText, secret) {
			t.Fatalf("discovered JSON leaked secret %q: %s", secret, jsonText)
		}
	}

	found := map[string]int{}
	for i, d := range discovered {
		found[d.Source+":"+d.Name] = i
	}
	ghIdx, ok := found["claude:github-server"]
	if !ok {
		t.Fatalf("expected normalized name github-server, got %+v", discovered)
	}
	if !discovered[ghIdx].NameValid {
		t.Fatalf("expected normalized github-server to be valid")
	}
	if discovered[ghIdx].SecretValues["env:GITHUB_TOKEN"] != "ghp_super_secret_token" {
		t.Fatalf("expected GITHUB_TOKEN in SecretValues")
	}

	linIdx, ok := found["claude:linear"]
	if !ok || !discovered[linIdx].AlreadyExists {
		t.Fatalf("expected linear to be marked AlreadyExists")
	}

	if _, ok := found["codex:docs"]; !ok {
		t.Fatalf("expected codex:docs to be discovered")
	}
	if _, ok := found["codex:local_db"]; !ok {
		t.Fatalf("expected codex:local_db to be discovered")
	}

	// Verify source files were never modified.
	afterClaude, _ := os.ReadFile(claudePath)
	afterCodex, _ := os.ReadFile(codexPath)
	if string(afterClaude) != claudeContent || string(afterCodex) != codexContent {
		t.Fatal("discovery mutated source config files")
	}
}
