package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func writeToolConfig(tools provider.ToolServer) (string, error) {
	servers := map[string]any{
		provider.ToolServerName: map[string]any{
			"type":    "http",
			"url":     tools.URL,
			"headers": map[string]string{"Authorization": tools.Authorization()},
		},
	}
	for _, srv := range tools.UserServers {
		if srv.GatewayURL != "" {
			servers[srv.Name] = map[string]any{
				"type":    "http",
				"url":     srv.GatewayURL,
				"headers": map[string]string{"Authorization": tools.Authorization()},
			}
			continue
		}
		if srv.Type == "stdio" {
			entry := map[string]any{
				"type":    "stdio",
				"command": srv.Command,
			}
			if len(srv.Args) > 0 {
				entry["args"] = srv.Args
			}
			if len(srv.Env) > 0 {
				entry["env"] = srv.Env
			}
			servers[srv.Name] = entry
		} else {
			entry := map[string]any{
				"type": "http",
				"url":  srv.URL,
			}
			if len(srv.Headers) > 0 {
				entry["headers"] = srv.Headers
			}
			servers[srv.Name] = entry
		}
	}
	encoded, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return "", fmt.Errorf("encode Claude tool server config: %w", err)
	}
	file, err := os.CreateTemp(tools.ConfigDir, provider.ToolConfigPattern)
	if err != nil {
		return "", fmt.Errorf("create Claude tool server config: %w", err)
	}
	_, writeErr := file.Write(encoded)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		removeToolConfig(file.Name())
		return "", fmt.Errorf("write Claude tool server config: %w", err)
	}
	return file.Name(), nil
}

func removeToolConfig(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

func buildClaudeSystemPromptAppend(tools *provider.ToolServer) string {
	var projectInstructions, customInstructions string
	if tools != nil {
		projectInstructions = tools.ProjectInstructions.RenderForDriver(domain.DriverClaude)
		customInstructions = tools.CustomInstructions
	}
	base := provider.BuildRuntimeInstructions(provider.RuntimeInstructionInfo{
		Harness:             "Claude Code",
		PullRequestLinking:  tools != nil && tools.ForgeAvailable,
		ProjectInstructions: projectInstructions,
		CustomInstructions:  customInstructions,
	})
	if tools == nil {
		return base
	}
	return base +
		"\n\n" + strings.Join(provider.AgentInstructions(true, tools.IsSubagent), "\n\n") + "\n" +
		provider.ClaudeBackgroundWaitInstructions +
		provider.ClaudeSendToUserInstructions
}
