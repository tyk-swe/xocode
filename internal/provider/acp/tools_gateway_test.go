package acp

import (
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/providertest"
)

func TestACPGatewayRoutingHTTPAndStdioBridgeFallback(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"echo_http", "echo_mcp"} {
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		id := domain.NewThreadID()
		sess := providertest.OpenSession(t, t.Context(), newTestACPAdapter(t, scenario), provider.OpenSessionInput{ThreadID: id, RuntimePolicy: policy})
		tools := &provider.ToolServer{
			URL:    "http://127.0.0.1:4300/mcp",
			Token:  "grant-token-3",
			Bridge: []string{"xocode", "mcp-bridge"},
			UserServers: []domain.ResolvedMCPServer{
				{
					Name:       "saas",
					Type:       "http",
					GatewayURL: "http://127.0.0.1:4300/mcp/gateway/saas",
				},
			},
		}
		thread, err := sess.EnsureThread(t.Context(), provider.EnsureThreadInput{ThreadID: id, RuntimePolicy: policy, Tools: tools})
		if err != nil {
			t.Fatalf("%s EnsureThread: %v", scenario, err)
		}
		providertest.StartTurn(t, t.Context(), sess, startInput(id, thread, "list tools"))
		got := streamedReply(turnEvents(t, sess))
		if !strings.Contains(got, "http://127.0.0.1:4300/mcp/gateway/saas") {
			t.Fatalf("%s expected gateway URL in ACP MCP server config, got %s", scenario, got)
		}
		if scenario == "echo_mcp" && !strings.Contains(got, "mcp-bridge") {
			t.Fatalf("echo_mcp expected stdio bridge fallback, got %s", got)
		}
		if scenario == "echo_http" && !strings.Contains(got, "Bearer grant-token-3") {
			t.Fatalf("echo_http expected bearer auth header, got %s", got)
		}
	}
}
