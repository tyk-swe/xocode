package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	MCPBridgeCommand  = "mcp-bridge"
	ACPMCPCallCommand = "acp-mcp-call"
)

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
		Engine:    a.engine,
		Instances: instances,
		Providers: func(ctx context.Context) []provider.ProbeResult {
			return a.CachedProviderModels(ctx)
		},
		Workflows:   a.workflows,
		Attachments: &a.attachments,
		Secrets:     a.secrets,
		Scheduler:   a.scheduler,
		Forge:       a.forgeClient,
		PRGuides:    a.prGuides,
		Config:      func() config.Config { return a.cfg },
		SaveConfig: func(cfg config.Config) error {
			if err := config.Save(cfg); err != nil {
				return err
			}
			a.cfg = cfg
			return nil
		},
	})
}

func BridgeAgentTools(ctx context.Context, getenv func(string) string, in io.ReadCloser, out io.WriteCloser) error {
	server := provider.ToolServer{
		URL:          getenv(provider.ToolServerURLEnv),
		Token:        getenv(provider.ToolServerTokenEnv),
		ExposureMode: getenv(provider.ToolExposureEnv),
	}
	if server.URL == "" || server.Token == "" {
		return fmt.Errorf("%s is started by xocode for a coding agent and needs %s and %s",
			MCPBridgeCommand, provider.ToolServerURLEnv, provider.ToolServerTokenEnv)
	}
	return mcpserver.Bridge(ctx, server, in, out)
}

func CallAgentTool(ctx context.Context, getenv func(string) string, toolName, argsJSON string) (string, error) {
	server := provider.ToolServer{
		URL:          getenv(provider.ToolServerURLEnv),
		Token:        getenv(provider.ToolServerTokenEnv),
		ExposureMode: getenv(provider.ToolExposureEnv),
	}
	if server.URL == "" || server.Token == "" {
		return "", fmt.Errorf("%s is started by xocode for a coding agent and needs %s and %s",
			ACPMCPCallCommand, provider.ToolServerURLEnv, provider.ToolServerTokenEnv)
	}
	return mcpserver.CallOnce(ctx, server, toolName, argsJSON)
}
