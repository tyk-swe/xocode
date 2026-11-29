package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/tyk-swe/xocode/internal/provider"
)

func writeToolConfig(tools provider.ToolServer) (string, error) {
	encoded, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		provider.ToolServerName: map[string]any{
			"type":    "http",
			"url":     tools.URL,
			"headers": map[string]string{"Authorization": tools.Authorization()},
		},
	}})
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
