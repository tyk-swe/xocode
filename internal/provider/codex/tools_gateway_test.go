package codex

import (
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestToolConfigRoutesGatewayServersWithoutRawCredentials(t *testing.T) {
	t.Parallel()

	cfg := toolConfig(&provider.ToolServer{
		URL:   "http://127.0.0.1:4200/mcp",
		Token: "grant-token-2",
		UserServers: []domain.ResolvedMCPServer{
			{
				Name:       "github",
				Type:       "stdio",
				GatewayURL: "http://127.0.0.1:4200/mcp/gateway/github",
			},
			{
				Name:       "notion",
				Type:       "http",
				GatewayURL: "http://127.0.0.1:4200/mcp/gateway/notion",
			},
		},
	})
	for _, name := range []string{"github", "notion"} {
		entry, ok := cfg["mcp_servers."+name].(map[string]any)
		if !ok {
			t.Fatalf("missing mcp_servers.%s in codex config", name)
		}
		if entry["url"] != "http://127.0.0.1:4200/mcp/gateway/"+name {
			t.Fatalf("%s url = %v", name, entry["url"])
		}
		headers, _ := entry["http_headers"].(map[string]string)
		if headers["Authorization"] != "Bearer grant-token-2" {
			t.Fatalf("%s auth header = %v", name, headers["Authorization"])
		}
		if _, hasCmd := entry["command"]; hasCmd {
			t.Fatalf("%s should not contain raw command", name)
		}
	}
}
