package acp

import "github.com/tyk-swe/xocode/internal/provider"

func mcpServers(tools *provider.ToolServer) []MCPServer {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	return []MCPServer{{
		Name:    provider.ToolServerName,
		Command: tools.Bridge[0],
		Args:    tools.Bridge[1:],
		Env: []EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
		},
	}}
}
