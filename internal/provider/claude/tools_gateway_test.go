package claude

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestWriteToolConfigRoutesGatewayServersWithoutRawCredentials(t *testing.T) {
	t.Parallel()

	path, err := writeToolConfig(provider.ToolServer{
		URL:       "http://127.0.0.1:4100/mcp",
		Token:     "grant-token-1",
		ConfigDir: t.TempDir(),
		UserServers: []domain.ResolvedMCPServer{
			{
				Name:       "linear",
				Type:       "http",
				GatewayURL: "http://127.0.0.1:4100/mcp/gateway/linear",
			},
			{
				Name:       "local_db",
				Type:       "stdio",
				GatewayURL: "http://127.0.0.1:4100/mcp/gateway/local_db",
			},
		},
	})
	if err != nil {
		t.Fatalf("writeToolConfig: %v", err)
	}
	defer removeToolConfig(path)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tool config: %v", err)
	}
	var parsed struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal tool config: %v", err)
	}
	for _, name := range []string{"linear", "local_db"} {
		entry, ok := parsed.MCPServers[name]
		if !ok {
			t.Fatalf("missing server %q in claude tool config", name)
		}
		if entry["type"] != "http" {
			t.Fatalf("%s type = %v, want http", name, entry["type"])
		}
		if entry["url"] != "http://127.0.0.1:4100/mcp/gateway/"+name {
			t.Fatalf("%s url = %v", name, entry["url"])
		}
		headers, _ := entry["headers"].(map[string]any)
		if headers["Authorization"] != "Bearer grant-token-1" {
			t.Fatalf("%s auth header = %v", name, headers["Authorization"])
		}
		if _, hasCmd := entry["command"]; hasCmd {
			t.Fatalf("%s should not contain raw command", name)
		}
	}
}
