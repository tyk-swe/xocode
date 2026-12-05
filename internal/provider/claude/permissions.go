package claude

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/tyk-swe/xocode/internal/provider"
)

func (s *Session) ApplyRuntimePolicy(ctx context.Context, policy provider.RuntimePolicy) error {
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client == nil {
		return provider.ErrSessionStopped
	}
	if err := client.SetPermissionMode(ctx, PermissionModeForPolicy(policy)); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtimePolicy = policy
	return nil
}

func sessionScopedPermissions(suggestions json.RawMessage) json.RawMessage {
	var updates []map[string]json.RawMessage
	if json.Unmarshal(suggestions, &updates) != nil {
		return nil
	}
	scoped := make([]map[string]json.RawMessage, 0, len(updates))
	for _, update := range updates {
		if jsonString(update["type"]) == "setMode" {
			continue
		}
		sessionOnly := maps.Clone(update)
		sessionOnly["destination"] = json.RawMessage(`"session"`)
		scoped = append(scoped, sessionOnly)
	}
	if len(scoped) == 0 {
		return nil
	}
	encoded, err := json.Marshal(scoped)
	if err != nil {
		return nil
	}
	return encoded
}

func jsonString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}
