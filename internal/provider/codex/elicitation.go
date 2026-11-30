package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type elicitationMetadata struct {
	App                     string          `json:"app,omitempty"`
	AppName                 string          `json:"appName,omitempty"`
	AppNameSnake            string          `json:"app_name,omitempty"`
	ConnectorName           string          `json:"connectorName,omitempty"`
	ConnectorNameSnake      string          `json:"connector_name,omitempty"`
	AllowPersistentApproval *bool           `json:"allowPersistentApproval,omitempty"`
	Persist                 json.RawMessage `json:"persist,omitempty"`
}

type elicitationOneOfOption struct {
	Const string `json:"const"`
	Title string `json:"title,omitempty"`
}

type elicitationFormField struct {
	Type        string                   `json:"type,omitempty"`
	Title       string                   `json:"title,omitempty"`
	Description string                   `json:"description,omitempty"`
	Default     json.RawMessage          `json:"default,omitempty"`
	Enum        []string                 `json:"enum,omitempty"`
	EnumNames   []string                 `json:"enumNames,omitempty"`
	OneOf       []elicitationOneOfOption `json:"oneOf,omitempty"`
}

type elicitationFormSchema struct {
	Properties map[string]elicitationFormField `json:"properties,omitempty"`
	Required   []string                        `json:"required,omitempty"`
}

type elicitationParams struct {
	ThreadID        string               `json:"threadId"`
	TurnID          string               `json:"turnId"`
	ServerName      string               `json:"serverName"`
	Mode            string               `json:"mode"`
	Message         string               `json:"message"`
	RequestedSchema json.RawMessage      `json:"requestedSchema"`
	Meta            *elicitationMetadata `json:"_meta,omitempty"`
}

type elicitationResponse struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
	Meta    map[string]any  `json:"_meta,omitempty"`
}

var (
	elicitationDeclined  = elicitationResponse{Action: "decline"}
	elicitationCancelled = elicitationResponse{Action: "cancel"}
	elicitationOnceRegex = regexp.MustCompile(`(?i)^(?:once|accept|approve|allow)(?:[_\s-]*(?:once(?:[_\s-]*only)?|this[_\s-]*time))?$`)
)

func elicitationPersistenceDecision(value string) domain.ApprovalDecision {
	lower := strings.ToLower(value)
	if strings.Contains(lower, "session") {
		return domain.ApprovalAcceptForSession
	}
	if strings.Contains(lower, "always") ||
		strings.Contains(lower, "permanent") ||
		strings.Contains(lower, "forever") ||
		strings.Contains(lower, "persistent") {
		return domain.ApprovalAcceptAlways
	}
	return ""
}

func isElicitationPersistenceField(key string, field elicitationFormField) bool {
	return elicitationPersistenceDecision(key) != "" ||
		strings.EqualFold(key, "persist") ||
		elicitationPersistenceDecision(field.Title) != "" ||
		elicitationPersistenceDecision(field.Description) != ""
}

type fieldOption struct {
	value string
	label string
}

func elicitationFieldOptions(field elicitationFormField) []fieldOption {
	if len(field.OneOf) > 0 {
		out := make([]fieldOption, 0, len(field.OneOf))
		for _, opt := range field.OneOf {
			out = append(out, fieldOption{value: opt.Const, label: opt.Title})
		}
		return out
	}
	out := make([]fieldOption, 0, len(field.Enum))
	for i, v := range field.Enum {
		label := ""
		if i < len(field.EnumNames) {
			label = field.EnumNames[i]
		}
		out = append(out, fieldOption{value: v, label: label})
	}
	return out
}

func (p elicitationParams) parseForm() (elicitationFormSchema, bool) {
	if p.Mode == "url" || len(p.RequestedSchema) == 0 {
		return elicitationFormSchema{}, false
	}
	var schema elicitationFormSchema
	if err := json.Unmarshal(p.RequestedSchema, &schema); err != nil {
		return elicitationFormSchema{}, false
	}
	return schema, true
}

func (p elicitationParams) asksOnlyForConfirmation() bool {
	if p.Mode == "url" {
		return false
	}
	if len(p.RequestedSchema) == 0 {
		return true
	}
	form, ok := p.parseForm()
	return ok && len(form.Properties) == 0
}

func (p elicitationParams) toResponse(decision domain.ApprovalDecision) elicitationResponse {
	if decision == domain.ApprovalDecline {
		return elicitationDeclined
	}
	if decision == domain.ApprovalCancel || p.Mode == "url" {
		return elicitationCancelled
	}

	var persist string
	switch decision {
	case domain.ApprovalAcceptForSession:
		persist = "session"
	case domain.ApprovalAcceptAlways:
		persist = "always"
	}

	form, hasForm := p.parseForm()
	if !hasForm && len(p.RequestedSchema) > 0 {
		return elicitationCancelled
	}

	content := make(map[string]any, len(form.Properties))
	for key, field := range form.Properties {
		opts := elicitationFieldOptions(field)
		var matched *fieldOption
		for i := range opts {
			opt := &opts[i]
			if persist != "" {
				if elicitationPersistenceDecision(opt.value) == decision {
					matched = opt
					break
				}
			} else if elicitationOnceRegex.MatchString(strings.TrimSpace(opt.value)) &&
				elicitationPersistenceDecision(opt.value) == "" {
				matched = opt
				break
			}
		}
		switch {
		case matched != nil:
			content[key] = matched.value
		case field.Type == "boolean" && isElicitationPersistenceField(key, field):
			content[key] = decision == domain.ApprovalAcceptAlways
		case len(field.Default) > 0 && string(field.Default) != "null":
			content[key] = field.Default
		default:
			return elicitationCancelled
		}
	}
	for _, reqKey := range form.Required {
		if _, ok := content[reqKey]; !ok {
			return elicitationCancelled
		}
	}

	resp := elicitationResponse{Action: "accept"}
	if persist != "" {
		resp.Meta = map[string]any{"persist": persist}
	}
	if hasForm {
		encoded, err := json.Marshal(content)
		if err != nil {
			return elicitationCancelled
		}
		resp.Content = encoded
	}
	return resp
}

func (p elicitationParams) approvalOptions() []domain.ApprovalOption {
	persistLabels := make(map[domain.ApprovalDecision]string)
	if p.Meta != nil {
		if len(p.Meta.Persist) > 0 {
			var single string
			var multi []string
			if json.Unmarshal(p.Meta.Persist, &single) == nil {
				if d := elicitationPersistenceDecision(single); d != "" {
					persistLabels[d] = ""
				}
			} else if json.Unmarshal(p.Meta.Persist, &multi) == nil {
				for _, v := range multi {
					if d := elicitationPersistenceDecision(v); d != "" {
						persistLabels[d] = ""
					}
				}
			}
		}
		if p.Meta.AllowPersistentApproval != nil && *p.Meta.AllowPersistentApproval {
			persistLabels[domain.ApprovalAcceptAlways] = ""
		}
	}
	if form, ok := p.parseForm(); ok {
		for key, field := range form.Properties {
			for _, opt := range elicitationFieldOptions(field) {
				if d := elicitationPersistenceDecision(opt.value); d != "" {
					persistLabels[d] = opt.label
				}
			}
			if field.Type == "boolean" && isElicitationPersistenceField(key, field) {
				persistLabels[domain.ApprovalAcceptAlways] = field.Title
			}
		}
	}

	opts := []domain.ApprovalOption{
		{Decision: domain.ApprovalAccept, Label: "Allow once"},
	}
	if label, ok := persistLabels[domain.ApprovalAcceptForSession]; ok &&
		p.toResponse(domain.ApprovalAcceptForSession).Action == "accept" {
		if label == "" {
			label = "Always allow this session"
		}
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAcceptForSession, Label: label})
	}
	if label, ok := persistLabels[domain.ApprovalAcceptAlways]; ok &&
		p.toResponse(domain.ApprovalAcceptAlways).Action == "accept" {
		if label == "" {
			label = "Always allow"
		}
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAcceptAlways, Label: label})
	}
	opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalDecline, Label: "Decline"})
	return opts
}

func (s *Session) onElicitationRequest(ctx context.Context, id RPCID, params json.RawMessage) (any, error) {
	var p elicitationParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	acceptance := p.toResponse(domain.ApprovalAccept)
	if p.ServerName == provider.ToolServerName && p.asksOnlyForConfirmation() && s.offersTools(p.ThreadID) {
		return acceptance, nil
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return elicitationCancelled, nil
	}
	if acceptance.Action != "accept" {
		s.emitNotice(turn, fmt.Sprintf("MCP server %s asked for input that xocode cannot collect, so the request was cancelled", p.ServerName))
		return elicitationCancelled, nil
	}
	policy := turn.input.RuntimePolicy
	if policy.RuntimeMode == domain.RuntimeModeFullAccess && policy.InteractionMode != domain.InteractionModePlan {
		return acceptance, nil
	}
	decision, err := s.awaitApproval(ctx, turn, asking, id.Key(), "", domain.RequestKindMCPElicitation,
		fmt.Sprintf("MCP server %s: %s", p.ServerName, p.Message), "",
		p.approvalOptions())
	if err != nil {
		return nil, err
	}
	return p.toResponse(decision), nil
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

func (s *Session) emitNotice(turn *activeTurnState, text string) {
	now := time.Now().UTC()
	runID := turn.input.RunID
	providerThreadID := turn.input.ProviderThread.ID
	providerTurnID := turn.providerTurnID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &providerThreadID,
		ProviderTurnID:   &providerTurnID,
		TurnItem: &domain.TurnItem{
			ID:               domain.NewTurnItemID(),
			Type:             domain.TurnItemSystemNotice,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &providerThreadID,
			ProviderTurnID:   &providerTurnID,
			Ordinal:          turn.nextOrdinal(),
			Status:           domain.TurnItemStatusCompleted,
			Text:             text,
			NoticeLevel:      "warning",
			CreatedBy:        domain.ActorSystem,
			CompletedAt:      &now,
			UpdatedAt:        now,
		},
	})
}
