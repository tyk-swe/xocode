package claude

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/tyk-swe/xocode/internal/domain"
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

func (s *Session) isPlanning(turn *activeTurnState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return turn.input.RuntimePolicy.InteractionMode == domain.InteractionModePlan ||
		s.runtimePolicy.InteractionMode == domain.InteractionModePlan
}

func sessionScopedPermissions(suggestions json.RawMessage, planning bool, toolName string) json.RawMessage {
	var updates []map[string]json.RawMessage
	if len(suggestions) > 0 && json.Unmarshal(suggestions, &updates) == nil {
		scoped := make([]map[string]json.RawMessage, 0, len(updates))
		for _, update := range updates {
			if jsonString(update["type"]) == "setMode" && (planning || jsonString(update["mode"]) == "bypassPermissions") {
				continue
			}
			sessionOnly := maps.Clone(update)
			sessionOnly["destination"] = json.RawMessage(`"session"`)
			scoped = append(scoped, sessionOnly)
		}
		if len(scoped) > 0 {
			if encoded, err := json.Marshal(scoped); err == nil {
				return encoded
			}
		}
	}
	if toolName == "" {
		return nil
	}
	fallback := []map[string]any{
		{
			"type":        "addRules",
			"rules":       []map[string]string{{"toolName": toolName}},
			"behavior":    "allow",
			"destination": "session",
		},
	}
	encoded, err := json.Marshal(fallback)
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
