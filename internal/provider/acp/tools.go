package acp

import "github.com/tyk-swe/xocode/internal/provider"

type MCPTransportOptions struct {
	PreferHTTP   bool
	EnableACPMCP bool
}

func mcpServers(tools *provider.ToolServer) []MCPServer {
	return SelectMCPServers(tools, AgentCapabilities{}, MCPTransportOptions{})
}

// SelectMCPServers picks the highest-priority MCP transport supported by the agent:
// acp (when enabled & advertised) -> http (when preferred or advertised) -> stdio bridge.
func SelectMCPServers(tools *provider.ToolServer, agentCaps AgentCapabilities, opts MCPTransportOptions) []MCPServer {
	if tools == nil {
		return nil
	}
	mcpCaps := agentCaps.MCPCapabilities

	if opts.EnableACPMCP && mcpCaps != nil && mcpCaps.ACP {
		return []MCPServer{{
			Type: "acp",
			Name: provider.ToolServerName,
		}}
	}

	if tools.URL != "" && (opts.PreferHTTP || (mcpCaps != nil && mcpCaps.HTTP)) {
		srv := MCPServer{
			Type: "http",
			Name: provider.ToolServerName,
			URL:  tools.URL,
		}
		if tools.Token != "" {
			srv.Headers = []HTTPHeader{{
				Name:  "Authorization",
				Value: "Bearer " + tools.Token,
			}}
		}
		return []MCPServer{srv}
	}

	if len(tools.Bridge) == 0 {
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
