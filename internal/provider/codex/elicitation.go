package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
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
	Meta            json.RawMessage `json:"_meta"`
}

type elicitationFormSchema struct {
	Properties map[string]elicitationFormField `json:"properties"`
	Required   []string                        `json:"required"`
}

type elicitationFormField struct {
	Type        string                   `json:"type"`
	Title       string                   `json:"title"`
	Description string                   `json:"description"`
	Default     json.RawMessage          `json:"default"`
	Enum        []string                 `json:"enum"`
	EnumNames   []string                 `json:"enumNames"`
	OneOf       []elicitationOneOfOption `json:"oneOf"`
}

type elicitationOneOfOption struct {
	Const string `json:"const"`
	Title string `json:"title"`
}

type elicitationFieldOption struct {
	value string
	label string
}

type elicitationMeta struct {
	AllowPersistentApproval *bool           `json:"allowPersistentApproval"`
	Persist                 json.RawMessage `json:"persist"`
}

type elicitationResponse struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
	Meta    map[string]any  `json:"_meta,omitempty"`
}

var (
	elicitationAccepted    = elicitationResponse{Action: "accept", Content: json.RawMessage(`{}`)}
	elicitationDeclined    = elicitationResponse{Action: "decline"}
	elicitationCancelled   = elicitationResponse{Action: "cancel"}
	elicitationOncePattern = regexp.MustCompile(`^(?i)(?:(?:once|accept|approve|allow)(?:[_\s-]*(?:once(?:[_\s-]*only)?|this[_\s-]*time))?|this[_\s-]*time(?:[_\s-]*only)?)$`)
)

func (p elicitationParams) formSchema() (elicitationFormSchema, bool) {
	if p.Mode == "url" {
		return elicitationFormSchema{}, false
	}
	if len(p.RequestedSchema) == 0 || string(p.RequestedSchema) == "null" {
		return elicitationFormSchema{}, true
	}
	var schema elicitationFormSchema
	if err := json.Unmarshal(p.RequestedSchema, &schema); err != nil {
		return elicitationFormSchema{}, false
	}
	return schema, true
}

func (p elicitationParams) asksOnlyForConfirmation() bool {
	schema, ok := p.formSchema()
	return ok && len(schema.Properties) == 0 && len(schema.Required) == 0
}

func elicitationPersistenceDecision(value string) domain.ApprovalDecision {
	tokens := identifierTokens(value)
	if len(tokens) == 0 {
		return ""
	}
	var decision domain.ApprovalDecision
	for _, tok := range tokens {
		switch tok {
		case "allow", "approve", "accept", "yes", "persist", "for", "this", "current", "the", "in":
		case "session":
			decision = domain.ApprovalAcceptForSession
		case "always", "permanent", "permanently", "forever", "persistent":
			if decision == "" {
				decision = domain.ApprovalAcceptAlways
			}
		default:
			return ""
		}
	}
	return decision
}

func elicitationFieldOptions(field elicitationFormField) []elicitationFieldOption {
	if len(field.OneOf) > 0 {
		out := make([]elicitationFieldOption, 0, len(field.OneOf))
		for _, opt := range field.OneOf {
			out = append(out, elicitationFieldOption{value: opt.Const, label: opt.Title})
		}
		return out
	}
	out := make([]elicitationFieldOption, 0, len(field.Enum))
	for i, val := range field.Enum {
		label := ""
		if i < len(field.EnumNames) {
			label = field.EnumNames[i]
		}
		out = append(out, elicitationFieldOption{value: val, label: label})
	}
	return out
}

func identifierTokens(value string) []string {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(value, "'", ""), "\u2019", "")
	var tokens []string
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i := 0; i < len(cleaned); i++ {
		b := cleaned[i]
		isUpper := b >= 'A' && b <= 'Z'
		isLower := b >= 'a' && b <= 'z'
		isDigit := b >= '0' && b <= '9'
		if !isUpper && !isLower && !isDigit {
			flush()
			continue
		}
		if isUpper && len(cur) > 0 {
			prev := cur[len(cur)-1]
			prevLowerOrDigit := (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')
			nextLower := i+1 < len(cleaned) && cleaned[i+1] >= 'a' && cleaned[i+1] <= 'z'
			if prevLowerOrDigit || nextLower {
				flush()
			}
		}
		cur = append(cur, b)
	}
	flush()
	return tokens
}

func hasPersistenceKeyword(value string) bool {
	tokens := identifierTokens(value)
	for i, tok := range tokens {
		switch tok {
		case "persist", "persistent", "persistence", "remember", "save", "store", "trust", "autoapprove", "keep", "always", "permanent", "permanently", "forever", "session":
			return true
		case "auto":
			if i+1 < len(tokens) && tokens[i+1] == "approve" {
				return true
			}
		}
	}
	return false
}

func isElicitationPersistenceField(key string, field elicitationFormField) bool {
	return hasPersistenceKeyword(key) ||
		hasPersistenceKeyword(field.Title) ||
		hasPersistenceKeyword(field.Description)
}

func hasNonNullDefault(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func isSafeScalarDefault(raw json.RawMessage) bool {
	if !hasNonNullDefault(raw) {
		return false
	}
	var val any
	if err := domain.UnmarshalWithNumbers(raw, &val); err != nil {
		return false
	}
	switch v := val.(type) {
	case string:
		return !hasFutureOrPersistenceHint(v)
	case bool, json.Number:
		return true
	default:
		return false
	}
}

func hasNegativeToken(value string) bool {
	for _, tok := range identifierTokens(value) {
		switch tok {
		case "deny", "denied", "decline", "declined", "reject", "rejected", "block", "blocked",
			"forbid", "forbidden", "never", "no", "not", "dont", "wont", "cant", "cannot",
			"shouldnt", "wouldnt", "without", "skip", "disable", "disabled", "forget", "avoid",
			"cancel", "cancelled", "canceled", "refuse", "refused", "disallow", "disallowed", "off", "false":
			return true
		}
	}
	return false
}

func hasExplicitOnceToken(value string) bool {
	tokens := identifierTokens(value)
	for i, tok := range tokens {
		if tok == "once" {
			return true
		}
		if tok == "this" && i+1 < len(tokens) && tokens[i+1] == "time" {
			return true
		}
	}
	return false
}

func hasFutureOrPersistenceHint(value string) bool {
	if hasPersistenceKeyword(value) {
		return true
	}
	for _, tok := range identifierTokens(value) {
		if tok == "future" || tok == "all" {
			return true
		}
	}
	return false
}

func isSimpleConfirmationKey(key string) bool {
	tokens := identifierTokens(key)
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		switch tok {
		case "allow", "approve", "approval", "accept", "confirm", "confirmation", "decision", "action", "permission", "consent", "choice":
		default:
			return false
		}
	}
	return true
}

func elicitationOptionIsOnce(key string, field elicitationFormField, opt elicitationFieldOption) bool {
	val := strings.TrimSpace(opt.value)
	if !elicitationOncePattern.MatchString(val) || elicitationPersistenceDecision(val) != "" || hasPersistenceKeyword(val) {
		return false
	}
	label := strings.TrimSpace(opt.label)
	if label != "" && !elicitationOncePattern.MatchString(label) {
		return false
	}
	explicitOnce := hasExplicitOnceToken(val) || hasExplicitOnceToken(label)
	if explicitOnce {
		return true
	}
	if !isSimpleConfirmationKey(key) ||
		hasFutureOrPersistenceHint(key) ||
		hasFutureOrPersistenceHint(field.Title) ||
		hasFutureOrPersistenceHint(field.Description) {
		return false
	}
	return true
}

func elicitationOptionPersistenceDecision(opt elicitationFieldOption) domain.ApprovalDecision {
	dec := elicitationPersistenceDecision(opt.value)
	if dec == "" {
		return ""
	}
	if label := strings.TrimSpace(opt.label); label != "" && elicitationPersistenceDecision(label) != dec {
		return ""
	}
	return dec
}

func isSafeBooleanPersistenceField(key string, field elicitationFormField) bool {
	if hasNegativeToken(key) || hasNegativeToken(field.Title) || hasNegativeToken(field.Description) {
		return false
	}
	tokens := identifierTokens(key)
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		switch tok {
		case "persist", "persistent", "persistence", "remember", "save", "store", "trust",
			"autoapprove", "auto", "approve", "approval", "allow", "keep", "always",
			"permanent", "permanently", "forever", "decision", "choice", "this", "the",
			"for", "tool", "server", "future", "calls", "requests", "me", "it", "yes":
		default:
			return false
		}
	}
	return true
}

func booleanPersistenceSupportsAlways(key string, field elicitationFormField) bool {
	if !isSafeBooleanPersistenceField(key, field) {
		return false
	}
	if title := strings.TrimSpace(field.Title); title != "" && elicitationPersistenceDecision(title) != domain.ApprovalAcceptAlways {
		return false
	}
	if desc := strings.TrimSpace(field.Description); desc != "" && elicitationPersistenceDecision(desc) != domain.ApprovalAcceptAlways {
		return false
	}
	return true
}

func (p elicitationParams) buildResponse(decision domain.ApprovalDecision) elicitationResponse {
	if decision == domain.ApprovalDecline {
		return elicitationDeclined
	}
	if decision == domain.ApprovalCancel {
		return elicitationCancelled
	}
	schema, ok := p.formSchema()
	if !ok {
		return elicitationCancelled
	}
	var persist string
	switch decision {
	case domain.ApprovalAcceptForSession:
		persist = "session"
	case domain.ApprovalAcceptAlways:
		persist = "always"
	}

	content := make(map[string]json.RawMessage, len(schema.Properties))
	for key, field := range schema.Properties {
		options := elicitationFieldOptions(field)
		switch {
		case field.Type == "boolean" && isElicitationPersistenceField(key, field):
			if !isSafeBooleanPersistenceField(key, field) {
				return elicitationCancelled
			}
			if decision == domain.ApprovalAcceptAlways {
				if !booleanPersistenceSupportsAlways(key, field) {
					return elicitationCancelled
				}
				content[key] = json.RawMessage("true")
			} else {
				content[key] = json.RawMessage("false")
			}
		case len(options) > 0:
			var chosen *elicitationFieldOption
			for i := range options {
				opt := options[i]
				if persist != "" {
					if elicitationOptionPersistenceDecision(opt) == decision {
						chosen = &opt
						break
					}
				} else if elicitationOptionIsOnce(key, field, opt) {
					chosen = &opt
					break
				}
			}
			if chosen == nil {
				return elicitationCancelled
			}
			encoded, err := json.Marshal(chosen.value)
			if err != nil {
				return elicitationCancelled
			}
			content[key] = encoded
		case isElicitationPersistenceField(key, field) || hasFutureOrPersistenceHint(key) || hasFutureOrPersistenceHint(field.Title) || hasFutureOrPersistenceHint(field.Description):
			return elicitationCancelled
		case field.Type != "array" && field.Type != "object" && isSafeScalarDefault(field.Default):
			content[key] = field.Default
		}
	}

	if len(content) != len(schema.Properties) {
		return elicitationCancelled
	}
	for _, reqKey := range schema.Required {
		if _, present := content[reqKey]; !present {
			return elicitationCancelled
		}
	}

	encodedContent, err := json.Marshal(content)
	if err != nil {
		return elicitationCancelled
	}
	resp := elicitationResponse{
		Action:  "accept",
		Content: encodedContent,
	}
	if persist != "" {
		resp.Meta = map[string]any{"persist": persist}
	}
	return resp
}

func (p elicitationParams) approvalOptions() []domain.ApprovalOption {
	persistLabels := make(map[domain.ApprovalDecision]string)
	if len(p.Meta) > 0 {
		var meta elicitationMeta
		if json.Unmarshal(p.Meta, &meta) == nil {
			if len(meta.Persist) > 0 {
				var single string
				var many []string
				if json.Unmarshal(meta.Persist, &single) == nil && single != "" {
					many = []string{single}
				} else {
					_ = json.Unmarshal(meta.Persist, &many)
				}
				for _, val := range many {
					if dec := elicitationPersistenceDecision(val); dec != "" {
						persistLabels[dec] = ""
					}
				}
			}
			if meta.AllowPersistentApproval != nil && *meta.AllowPersistentApproval {
				persistLabels[domain.ApprovalAcceptAlways] = ""
			}
		}
	}
	if schema, ok := p.formSchema(); ok {
		keys := make([]string, 0, len(schema.Properties))
		for k := range schema.Properties {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, key := range keys {
			field := schema.Properties[key]
			for _, opt := range elicitationFieldOptions(field) {
				if dec := elicitationOptionPersistenceDecision(opt); dec != "" {
					persistLabels[dec] = opt.label
				}
			}
			if field.Type == "boolean" && isElicitationPersistenceField(key, field) && booleanPersistenceSupportsAlways(key, field) {
				persistLabels[domain.ApprovalAcceptAlways] = strings.TrimSpace(field.Title)
			}
		}
	}

	var options []domain.ApprovalOption
	if p.buildResponse(domain.ApprovalAccept).Action == "accept" {
		options = append(options, domain.ApprovalOption{Decision: domain.ApprovalAccept, Label: "Allow once"})
	}
	if label, ok := persistLabels[domain.ApprovalAcceptForSession]; ok && p.buildResponse(domain.ApprovalAcceptForSession).Action == "accept" {
		options = append(options, domain.ApprovalOption{
			Decision: domain.ApprovalAcceptForSession,
			Label:    cmp.Or(strings.TrimSpace(label), "Always allow this session"),
		})
	}
	if label, ok := persistLabels[domain.ApprovalAcceptAlways]; ok && p.buildResponse(domain.ApprovalAcceptAlways).Action == "accept" {
		options = append(options, domain.ApprovalOption{
			Decision: domain.ApprovalAcceptAlways,
			Label:    cmp.Or(strings.TrimSpace(label), "Always allow"),
		})
	}
	if len(options) == 0 {
		return nil
	}
	options = append(options,
		domain.ApprovalOption{Decision: domain.ApprovalDecline, Label: "Decline"},
		domain.ApprovalOption{Decision: domain.ApprovalCancel, Label: "Cancel"},
	)
	return options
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
	options := p.approvalOptions()
	if len(options) == 0 {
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
		if acceptResp := p.buildResponse(domain.ApprovalAccept); acceptResp.Action == "accept" {
			return acceptResp, nil
		}
	}
	decision, err := s.awaitApproval(ctx, turn, asking, id.Key(), "", domain.RequestKindMCPElicitation,
		fmt.Sprintf("MCP server %s: %s", p.ServerName, p.Message), "",
		options)
	if err != nil {
		return nil, err
	}
	return p.buildResponse(decision), nil
}

func (s *Session) findRequestTurn(nativeThreadID, nativeTurnID string) (*activeTurnState, *provider.RequestAgent) {
	if turn := s.findActiveTurn(nativeThreadID, nativeTurnID); turn != nil {
		return turn, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn, asking := s.askingAgentLocked(nativeThreadID); asking != nil {
		return turn, asking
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
