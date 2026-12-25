package acp

import (
	"cmp"
	"maps"
	"slices"

	"github.com/tyk-swe/xocode/internal/provider"
)

func (s *Session) rememberTools(tools *provider.ToolServer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = tools
	s.instructionState = nil
	s.skippedHTTP = false
	if tools == nil || s.acceptsHTTP() {
		return
	}
	for _, server := range tools.UserServers {
		if server.GatewayURL != "" {
			continue
		}
		if server.Type == "http" {
			s.skippedHTTP = true
			return
		}
	}
}

func (s *Session) acceptsHTTP() bool {
	caps := s.client.AgentCapabilities().MCPCapabilities
	return caps != nil && caps.HTTP
}

func variables(values map[string]string) []EnvVariable {
	result := make([]EnvVariable, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		result = append(result, EnvVariable{Name: name, Value: values[name]})
	}
	return result
}

func toolBridgeEnv(tools *provider.ToolServer) []EnvVariable {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	return []EnvVariable{
		{Name: provider.ToolServerURLEnv, Value: tools.URL},
		{Name: provider.ToolServerTokenEnv, Value: tools.Token},
		{Name: provider.ToolExposureEnv, Value: cmp.Or(tools.ExposureMode, "deferred-proxy")},
		{Name: provider.ACPMCPBinEnv, Value: tools.Bridge[0]},
	}
}

func mergeToolEnv(base map[string]string, tools *provider.ToolServer) map[string]string {
	vars := toolBridgeEnv(tools)
	if len(vars) == 0 {
		return base
	}
	env := maps.Clone(base)
	if env == nil {
		env = make(map[string]string, len(vars))
	}
	for _, v := range vars {
		env[v.Name] = v.Value
	}
	return env
}

func gatewayBridgeEnv(tools *provider.ToolServer, gatewayURL string) []EnvVariable {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	return []EnvVariable{
		{Name: provider.ToolServerURLEnv, Value: gatewayURL},
		{Name: provider.ToolServerTokenEnv, Value: tools.Token},
		{Name: provider.ACPMCPBinEnv, Value: tools.Bridge[0]},
	}
}

func (s *Session) mcpServers(tools *provider.ToolServer) []MCPServer {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	servers := []MCPServer{{
		Name:    provider.ToolServerName,
		Command: tools.Bridge[0],
		Args:    tools.Bridge[1:],
		Env:     toolBridgeEnv(tools),
	}}
	httpSupported := s.acceptsHTTP()
	for _, srv := range tools.UserServers {
		switch {
		case srv.GatewayURL != "" && httpSupported:
			headers := []EnvVariable{{Name: "Authorization", Value: tools.Authorization()}}
			servers = append(servers, MCPServer{Name: srv.Name, Type: "http", URL: srv.GatewayURL, Headers: &headers})
		case srv.GatewayURL != "":
			servers = append(servers, MCPServer{
				Name:    srv.Name,
				Command: tools.Bridge[0],
				Args:    tools.Bridge[1:],
				Env:     gatewayBridgeEnv(tools, srv.GatewayURL),
			})
		case srv.Type == "stdio":
			servers = append(servers, MCPServer{Name: srv.Name, Command: srv.Command, Args: srv.Args, Env: variables(srv.Env)})
		case srv.Type == "http" && httpSupported:
			headers := variables(srv.Headers)
			servers = append(servers, MCPServer{Name: srv.Name, Type: "http", URL: srv.URL, Headers: &headers})
		}
	}
	return servers
}
