package acp

import "github.com/tyk-swe/xocode/internal/provider"

func mcpServers(tools *provider.ToolServer) []MCPServer {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	exposure := tools.ExposureMode
	if exposure == "" {
		exposure = "deferred-proxy"
	}
	servers := []MCPServer{{
		Name:    provider.ToolServerName,
		Command: tools.Bridge[0],
		Args:    tools.Bridge[1:],
		Env: []EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
			{Name: provider.ToolExposureEnv, Value: exposure},
			{Name: provider.ACPMCPBinEnv, Value: tools.Bridge[0]},
		},
	}}
	for _, srv := range tools.UserServers {
		if srv.Type != "stdio" {
			continue
		}
		env := make([]EnvVariable, 0, len(srv.Env))
		for k, v := range srv.Env {
			env = append(env, EnvVariable{Name: k, Value: v})
		}
		servers = append(servers, MCPServer{
			Name:    srv.Name,
			Command: srv.Command,
			Args:    srv.Args,
			Env:     env,
		})
	}
	return servers
}
