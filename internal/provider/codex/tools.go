package codex

import "github.com/tyk-swe/xocode/internal/provider"

const toolTimeoutSeconds = 600

func toolConfig(tools *provider.ToolServer) map[string]any {
	if tools == nil {
		return nil
	}
	return map[string]any{"mcp_servers." + provider.ToolServerName: map[string]any{
		"url":              tools.URL,
		"http_headers":     map[string]string{"Authorization": tools.Authorization()},
		"tool_timeout_sec": toolTimeoutSeconds,
	}}
}

func (s *Session) rememberToolThread(nativeThreadID string, tools *provider.ToolServer) {
	if tools == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolThreads[nativeThreadID] = struct{}{}
}

func (s *Session) offersTools(nativeThreadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, offered := s.toolThreads[nativeThreadID]
	return offered
}
