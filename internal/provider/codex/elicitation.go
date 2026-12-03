package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type elicitationParams struct {
	ThreadID        string          `json:"threadId"`
	TurnID          string          `json:"turnId"`
	ServerName      string          `json:"serverName"`
	Mode            string          `json:"mode"`
	Message         string          `json:"message"`
	RequestedSchema json.RawMessage `json:"requestedSchema"`
}

type elicitationResponse struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
}

var (
	elicitationAccepted  = elicitationResponse{Action: "accept", Content: json.RawMessage(`{}`)}
	elicitationDeclined  = elicitationResponse{Action: "decline"}
	elicitationCancelled = elicitationResponse{Action: "cancel"}
)

func (p elicitationParams) asksOnlyForConfirmation() bool {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	return p.Mode != "url" && json.Unmarshal(p.RequestedSchema, &schema) == nil && len(schema.Properties) == 0
}

func (s *Session) onElicitationRequest(ctx context.Context, id RPCID, params json.RawMessage) (any, error) {
	var p elicitationParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	if (p.ServerName == provider.ToolServerName || p.ServerName == provider.ToolDirectServerName) && p.asksOnlyForConfirmation() && s.offersTools(p.ThreadID) {
		return elicitationAccepted, nil
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return elicitationCancelled, nil
	}
	if !p.asksOnlyForConfirmation() {
		s.emit(turn.scope.SystemNoticeEvent(
			turn.nextOrdinal(),
			fmt.Sprintf("MCP server %s asked for input that xocode cannot collect, so the request was cancelled", p.ServerName),
			"warning",
			time.Now().UTC(),
		))
		return elicitationCancelled, nil
	}
	policy := turn.input.RuntimePolicy
	if policy.RuntimeMode == domain.RuntimeModeFullAccess && policy.InteractionMode != domain.InteractionModePlan {
		return elicitationAccepted, nil
	}
	decision, err := s.awaitApproval(ctx, turn, asking, id.Key(), "", domain.RequestKindMCPElicitation,
		fmt.Sprintf("MCP server %s: %s", p.ServerName, p.Message), "",
		[]domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalDecline, Label: "Decline"},
		})
	if err != nil {
		return nil, err
	}
	if provider.IsAcceptedDecision(decision) {
		return elicitationAccepted, nil
	}
	if decision == domain.ApprovalCancel {
		return elicitationCancelled, nil
	}
	return elicitationDeclined, nil
}

func (s *Session) findRequestTurn(nativeThreadID, nativeTurnID string) (*activeTurnState, *agentAsker) {
	if turn := s.findActiveTurn(nativeThreadID, nativeTurnID); turn != nil {
		return turn, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if asking := s.askerLocked(nativeThreadID); asking != nil {
		return asking.turn, asking
	}
	if _, owned := s.ownThreads[nativeThreadID]; owned {
		return nil, nil
	}
	var only *activeTurnState
	for _, turn := range s.activeByAppID {
		if turn.settled.Load() {
			continue
		}
		if only != nil {
			return nil, nil
		}
		only = turn
	}
	return only, nil
}
