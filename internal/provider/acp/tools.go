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

func (s *Session) mcpServers(tools *provider.ToolServer) []MCPServer {
	if tools == nil || len(tools.Bridge) == 0 {
		return nil
	}
	servers := []MCPServer{{
		Name:    provider.ToolServerName,
		Command: tools.Bridge[0],
		Args:    tools.Bridge[1:],
		Env: []EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
			{Name: provider.ToolExposureEnv, Value: cmp.Or(tools.ExposureMode, "deferred-proxy")},
			{Name: provider.ACPMCPBinEnv, Value: tools.Bridge[0]},
		},
	}}
	http := s.acceptsHTTP()
	for _, srv := range tools.UserServers {
		switch {
		case srv.Type == "stdio":
			servers = append(servers, MCPServer{Name: srv.Name, Command: srv.Command, Args: srv.Args, Env: variables(srv.Env)})
		case srv.Type == "http" && http:
			headers := variables(srv.Headers)
			servers = append(servers, MCPServer{Name: srv.Name, Type: "http", URL: srv.URL, Headers: &headers})
		}
	}
	return servers
}
