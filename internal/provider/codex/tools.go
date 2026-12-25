package codex

import (
	"fmt"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const toolTimeoutSeconds = 3900

var directOnlyTools = []string{"xo_thread_wait", "delegate_task"}

func toolConfig(tools *provider.ToolServer) map[string]any {
	if tools == nil {
		return nil
	}
	mainServer := map[string]any{
		"url":              tools.URL,
		"http_headers":     map[string]string{"Authorization": tools.Authorization()},
		"tool_timeout_sec": toolTimeoutSeconds,
		"disabled_tools":   directOnlyTools,
	}
	directServer := map[string]any{
		"url":              tools.URL,
		"http_headers":     map[string]string{"Authorization": tools.Authorization()},
		"tool_timeout_sec": toolTimeoutSeconds,
		"enabled_tools":    directOnlyTools,
		"omit_tools_from":  []string{"code_mode", "deferred"},
	}
	cfg := map[string]any{
		"tools.update_plan.enabled":                    true,
		"mcp_optional_startup_grace_ms":                10000,
		"mcp_servers." + provider.ToolServerName:       mainServer,
		"mcp_servers." + provider.ToolDirectServerName: directServer,
	}
	for _, srv := range tools.UserServers {
		if srv.GatewayURL != "" {
			cfg["mcp_servers."+srv.Name] = map[string]any{
				"url":          srv.GatewayURL,
				"http_headers": map[string]string{"Authorization": tools.Authorization()},
			}
			continue
		}
		if srv.Type == "stdio" {
			cfg["mcp_servers."+srv.Name] = map[string]any{
				"command": srv.Command,
				"args":    srv.Args,
				"env":     srv.Env,
			}
		} else {
			cfg["mcp_servers."+srv.Name] = map[string]any{
				"url":          srv.URL,
				"http_headers": srv.Headers,
			}
		}
	}
	if len(tools.DisabledSkills) > 0 {
		rules := make([]map[string]any, 0, len(tools.DisabledSkills))
		for _, skill := range tools.DisabledSkills {
			rules = append(rules, map[string]any{"name": skill, "enabled": false})
		}
		cfg["skills"] = map[string]any{"config": rules}
	}
	return cfg
}

func buildCodexAdditionalContext(model, effort string, tools *provider.ToolServer) map[string]AdditionalContextEntry {
	if tools == nil {
		return nil
	}
	ctx := make(map[string]AdditionalContextEntry)
	for i, section := range provider.AgentInstructions(true, tools.IsSubagent) {
		ctx[fmt.Sprintf("xo_code_orchestration_%02d", i+1)] = AdditionalContextEntry{
			Kind:  "application",
			Value: section,
		}
	}
	runtime := provider.BuildRuntimeInstructions(provider.RuntimeInstructionInfo{
		Harness:             "Codex",
		Model:               model,
		ReasoningEffort:     effort,
		PullRequestLinking:  tools.ForgeAvailable,
		ProjectInstructions: tools.ProjectInstructions.RenderForDriver(domain.DriverCodex),
		CustomInstructions:  tools.CustomInstructions,
	})
	for start, index := 0, 0; start < len(runtime); index++ {
		end := min(start+provider.CodexAdditionalContextValueMaxBytes, len(runtime))
		for end < len(runtime) && !utf8.RuneStart(runtime[end]) {
			end--
		}
		key := "xo_code_runtime"
		if index > 0 {
			key = fmt.Sprintf("xo_code_runtime_%04d", index)
		}
		ctx[key] = AdditionalContextEntry{Kind: "application", Value: runtime[start:end]}
		start = end
	}
	return ctx
}

func (s *Session) rememberToolThread(nativeThreadID string, tools *provider.ToolServer) {
	if tools == nil {
		return
	}
	cp := *tools
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolThreads[nativeThreadID] = &cp
}

func (s *Session) offersTools(nativeThreadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toolThreads[nativeThreadID] != nil
}

func (s *Session) toolsForThread(nativeThreadID string) *provider.ToolServer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toolThreads[nativeThreadID]
}
