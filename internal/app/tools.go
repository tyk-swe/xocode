package app

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/provider"
)

const MCPBridgeCommand = "mcp-bridge"

func newToolServer(homeDir string) (*mcpserver.Server, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the xocode executable: %w", err)
	}
	return mcpserver.New(mcpserver.Config{
		RunDir: filepath.Join(homeDir, "run"),
		Bridge: []string{executable, MCPBridgeCommand},
	}), nil
}

func (a *App) serveTools() error {
	adapters := a.registry.List()
	instances := make([]mcpserver.Instance, len(adapters))
	for i, adapter := range adapters {
		instances[i] = mcpserver.Instance{ID: adapter.InstanceID(), Driver: adapter.Driver()}
	}
	return a.tools.Serve(mcpserver.Backend{
		Orchestrator: a.engine,
		Instances:    instances,
		Providers: func(ctx context.Context) []provider.ProbeResult {
			return slices.Collect(maps.Values(a.DiscoverProviderModels(ctx)))
		},
	})
}

func BridgeAgentTools(ctx context.Context, getenv func(string) string, in io.ReadCloser, out io.WriteCloser) error {
	server := provider.ToolServer{
		URL:   getenv(provider.ToolServerURLEnv),
		Token: getenv(provider.ToolServerTokenEnv),
	}
	if server.URL == "" || server.Token == "" {
		return fmt.Errorf("%s is started by xocode for a coding agent and needs %s and %s",
			MCPBridgeCommand, provider.ToolServerURLEnv, provider.ToolServerTokenEnv)
	}
	return mcpserver.Bridge(ctx, server, in, out)
}
