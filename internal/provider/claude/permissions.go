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

func grantedPermissions(toolName string, suggestions json.RawMessage, decision domain.ApprovalDecision) json.RawMessage {
	if decision != domain.ApprovalAcceptAlways && decision != domain.ApprovalAcceptForSession {
		return nil
	}
	var updates []map[string]json.RawMessage
	if len(suggestions) > 0 && json.Unmarshal(suggestions, &updates) != nil {
		return nil
	}
	granted := make([]map[string]json.RawMessage, 0, len(updates))
	for _, update := range updates {
		if jsonString(update["type"]) == "setMode" {
			continue
		}
		if decision == domain.ApprovalAcceptAlways {
			granted = append(granted, update)
			continue
		}
		sessionOnly := maps.Clone(update)
		sessionOnly["destination"] = json.RawMessage(`"session"`)
		granted = append(granted, sessionOnly)
	}
	if len(granted) == 0 && decision == domain.ApprovalAcceptForSession && canSynthesizeSessionRule(toolName) {
		rule, err := json.Marshal([]map[string]any{{
			"type":        "addRules",
			"rules":       []map[string]string{{"toolName": toolName}},
			"behavior":    "allow",
			"destination": "session",
		}})
		if err != nil {
			return nil
		}
		return rule
	}
	if len(granted) == 0 {
		return nil
	}
	encoded, err := json.Marshal(granted)
	if err != nil {
		return nil
	}
	return encoded
}

func canSynthesizeSessionRule(toolName string) bool {
	return toolName != "" && toolName != "ExitPlanMode" && toolName != "EnterPlanMode"
}

func jsonString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}
