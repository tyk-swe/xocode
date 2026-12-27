package mcpserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

const (
	approvalArgValueMaxRunes   = 60
	approvalPromptArgsMaxRunes = 140
	approvalReasonArgsMaxRunes = 280
	approvalMaxShownArgs       = 6
)

var approvalPriorityArgKeys = []string{
	"action",
	"threadId",
	"targetThreadId",
	"runId",
	"queuedRunId",
	"targetRunId",
	"beforeRunId",
	"requestId",
	"workflow",
	"channel",
	"wait",
	"key",
	"title",
	"head",
	"base",
	"task",
	"summary",
	"snoozedUntil",
	"modelSelection",
}

type sessionApprovalKey struct {
	sessionID domain.ProviderSessionID
	toolName  string
}

type sessionApprovalMeta struct {
	projectID          domain.ProjectID
	providerInstanceID domain.ProviderInstanceID
	threadID           domain.ThreadID
	createdAt          time.Time
}

type sessionApprovalCache struct {
	mu      sync.Mutex
	entries map[sessionApprovalKey]sessionApprovalMeta
}

func newSessionApprovalCache() *sessionApprovalCache {
	return &sessionApprovalCache{
		entries: make(map[sessionApprovalKey]sessionApprovalMeta),
	}
}

func (c *sessionApprovalCache) has(sessionID domain.ProviderSessionID, toolName string) bool {
	if c == nil || sessionID == "" || toolName == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[sessionApprovalKey{sessionID: sessionID, toolName: toolName}]
	return ok
}

func (c *sessionApprovalCache) grant(
	sessionID domain.ProviderSessionID,
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
	threadID domain.ThreadID,
	toolName string,
) {
	if c == nil || sessionID == "" || toolName == "" {
		return
	}
	c.mu.Lock()
	c.entries[sessionApprovalKey{sessionID: sessionID, toolName: toolName}] = sessionApprovalMeta{
		projectID:          projectID,
		providerInstanceID: providerInstanceID,
		threadID:           threadID,
		createdAt:          time.Now().UTC(),
	}
	c.mu.Unlock()
}

func (c *sessionApprovalCache) list(
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
) []domain.SessionToolApproval {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	out := make([]domain.SessionToolApproval, 0, len(c.entries))
	for k, meta := range c.entries {
		if projectID != "" && meta.projectID != projectID {
			continue
		}
		if providerInstanceID != "" && meta.providerInstanceID != providerInstanceID {
			continue
		}
		out = append(out, domain.SessionToolApproval{
			SessionID:          k.sessionID,
			ProjectID:          meta.projectID,
			ProviderInstanceID: meta.providerInstanceID,
			ToolName:           k.toolName,
			ThreadID:           meta.threadID,
			CreatedAt:          meta.createdAt,
		})
	}
	c.mu.Unlock()

	slices.SortFunc(out, func(a, b domain.SessionToolApproval) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.After(b.CreatedAt) {
				return -1
			}
			return 1
		}
		if d := cmp.Compare(a.ProjectID, b.ProjectID); d != 0 {
			return d
		}
		if d := cmp.Compare(a.ProviderInstanceID, b.ProviderInstanceID); d != 0 {
			return d
		}
		if d := cmp.Compare(a.ToolName, b.ToolName); d != 0 {
			return d
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	return out
}

func (c *sessionApprovalCache) revokeSessionTool(sessionID domain.ProviderSessionID, toolName string) bool {
	if c == nil || sessionID == "" {
		return false
	}
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return false
	}
	key := sessionApprovalKey{sessionID: sessionID, toolName: toolName}
	c.mu.Lock()
	_, existed := c.entries[key]
	if existed {
		delete(c.entries, key)
	}
	c.mu.Unlock()
	return existed
}

func (c *sessionApprovalCache) revokeSession(sessionID domain.ProviderSessionID) {
	if c == nil || sessionID == "" {
		return
	}
	c.mu.Lock()
	for k := range c.entries {
		if k.sessionID == sessionID {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

func (c *sessionApprovalCache) revokeProjectTool(
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
	toolName string,
) {
	if c == nil {
		return
	}
	toolName = strings.TrimSpace(toolName)
	c.mu.Lock()
	for k, meta := range c.entries {
		if k.toolName != toolName {
			continue
		}
		if projectID != "" && meta.projectID != projectID {
			continue
		}
		if providerInstanceID != "" && meta.providerInstanceID != providerInstanceID {
			continue
		}
		delete(c.entries, k)
	}
	c.mu.Unlock()
}

func (c *sessionApprovalCache) resetProjectTools(
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for k, meta := range c.entries {
		if projectID != "" && meta.projectID != projectID {
			continue
		}
		if providerInstanceID != "" && meta.providerInstanceID != providerInstanceID {
			continue
		}
		delete(c.entries, k)
	}
	c.mu.Unlock()
}

func (c *sessionApprovalCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func isMultiActionApprovalTool(toolName string) bool {
	switch toolName {
	case "xo_thread_organize",
		"xo_workflow",
		"xo_queue",
		"xo_pending_request",
		"xo_thread_transfer",
		"xo_goal",
		"xo_thread_configure":
		return true
	default:
		return false
	}
}

func extractJSONAction(rawArgs json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", true
	}
	var payload struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(payload.Action)), true
}

func threadConfigureIsReadOnly(rawArgs json.RawMessage) bool {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	var payload struct {
		ModelSelection json.RawMessage `json:"modelSelection"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return false
	}
	ms := bytes.TrimSpace(payload.ModelSelection)
	return len(ms) == 0 || bytes.Equal(ms, []byte("null"))
}

func approvalScopeKey(toolName string, rawArgs json.RawMessage) string {
	if !isMultiActionApprovalTool(toolName) {
		return toolName
	}
	if toolName == "xo_thread_configure" {
		if threadConfigureIsReadOnly(rawArgs) {
			return toolName + ":read"
		}
		return toolName + ":set"
	}
	action, ok := extractJSONAction(rawArgs)
	if toolName == "xo_goal" && ok && action == "" {
		action = "read"
	}
	if !ok || action == "" {
		return toolName + ":unknown"
	}
	return toolName + ":" + action
}

func isReadOnlyMultiActionCall(toolName string, rawArgs json.RawMessage) bool {
	switch toolName {
	case "xo_goal":
		action, ok := extractJSONAction(rawArgs)
		return ok && (action == "" || action == "read")
	case "xo_thread_configure":
		return threadConfigureIsReadOnly(rawArgs)
	case "xo_queue", "xo_pending_request":
		action, ok := extractJSONAction(rawArgs)
		return ok && (action == "list" || action == "read")
	case "xo_workflow":
		action, ok := extractJSONAction(rawArgs)
		return ok && (action == "list" || action == "read" || action == "questions" || action == "hooks" || action == "store")
	case "xo_thread_transfer":
		action, ok := extractJSONAction(rawArgs)
		return ok && action == "status"
	default:
		return false
	}
}

func isSensitiveArgKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "auth" || strings.HasPrefix(lower, "auth_") || strings.HasPrefix(lower, "auth-") {
		return true
	}
	normalized := strings.NewReplacer("_", "", "-", "", " ", "").Replace(lower)
	for _, pattern := range []string{
		"secret",
		"token",
		"password",
		"passwd",
		"apikey",
		"authorization",
		"authheader",
		"credential",
		"privatekey",
		"accesskey",
		"signingkey",
		"sessionkey",
		"cookie",
		"bearer",
	} {
		if strings.Contains(normalized, pattern) {
			return true
		}
	}
	return false
}

func sanitizeApprovalValue(val any) any {
	switch v := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if isSensitiveArgKey(k) {
				out[k] = "<redacted>"
			} else {
				out[k] = sanitizeApprovalValue(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeApprovalValue(item)
		}
		return out
	default:
		return val
	}
}

func collapseAndTruncate(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatApprovalArgValue(val any) string {
	switch v := val.(type) {
	case nil:
		return "null"
	case string:
		return collapseAndTruncate(v, approvalArgValueMaxRunes)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case json.Number:
		return v.String()
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return collapseAndTruncate(fmt.Sprint(v), approvalArgValueMaxRunes)
		}
		return collapseAndTruncate(strings.TrimSpace(buf.String()), approvalArgValueMaxRunes)
	}
}

func formatApprovalArgsSummary(rawArgs json.RawMessage, omitAction bool, maxRunes int) string {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil || len(parsed) == 0 {
		return ""
	}

	keys := make([]string, 0, len(parsed))
	for k := range parsed {
		if omitAction && strings.EqualFold(k, "action") {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}

	priorityIndex := make(map[string]int, len(approvalPriorityArgKeys))
	for i, k := range approvalPriorityArgKeys {
		priorityIndex[k] = i
	}
	sort.Slice(keys, func(i, j int) bool {
		pi, oki := priorityIndex[keys[i]]
		pj, okj := priorityIndex[keys[j]]
		switch {
		case oki && okj:
			return pi < pj
		case oki:
			return true
		case okj:
			return false
		default:
			return keys[i] < keys[j]
		}
	})

	parts := make([]string, 0, min(len(keys), approvalMaxShownArgs)+1)
	for i, k := range keys {
		if i >= approvalMaxShownArgs {
			parts = append(parts, fmt.Sprintf("+%d more", len(keys)-i))
			break
		}
		var formatted string
		if isSensitiveArgKey(k) {
			formatted = "<redacted>"
		} else {
			formatted = formatApprovalArgValue(sanitizeApprovalValue(parsed[k]))
		}
		if formatted == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", k, formatted))
	}
	if len(parts) == 0 {
		return ""
	}
	return collapseAndTruncate(strings.Join(parts, ", "), maxRunes)
}

func formatBuiltInToolApprovalPrompt(scopeKey string, tool *mcp.Tool, rawArgs json.RawMessage) (prompt, reason string) {
	omitActionInPrompt := strings.Contains(scopeKey, ":")
	promptArgs := formatApprovalArgsSummary(rawArgs, omitActionInPrompt, approvalPromptArgsMaxRunes)
	if promptArgs != "" {
		prompt = fmt.Sprintf("Allow built-in tool %s (%s)?", scopeKey, promptArgs)
	} else {
		prompt = fmt.Sprintf("Allow built-in tool %s?", scopeKey)
	}

	reasonArgs := formatApprovalArgsSummary(rawArgs, false, approvalReasonArgsMaxRunes)
	desc := strings.TrimSpace(tool.Description)
	switch {
	case reasonArgs != "" && desc != "":
		reason = fmt.Sprintf("Arguments: %s\n%s", reasonArgs, desc)
	case reasonArgs != "":
		reason = fmt.Sprintf("Arguments: %s", reasonArgs)
	default:
		reason = desc
	}
	return prompt, reason
}

func (b *toolkitBuilder) requireToolApproval(ctx context.Context, tool *mcp.Tool, rawArgs json.RawMessage) error {
	if b.scope.isExternal() || b.scope.ThreadID == "" || b.backend.Engine == nil || tool == nil {
		return nil
	}
	if tool.Annotations != nil && tool.Annotations.ReadOnlyHint {
		return nil
	}
	if tool.Name == "request_secret" || isReadOnlyMultiActionCall(tool.Name, rawArgs) {
		return nil
	}
	proj, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return err
	}
	if hasHostAccess(proj.Thread) {
		return nil
	}
	scopeKey := approvalScopeKey(tool.Name, rawArgs)
	if b.approvals.has(b.scope.SessionID, scopeKey) {
		return nil
	}
	projectID := cmp.Or(b.scope.ProjectID, proj.Thread.ProjectID)
	providerInstanceID := cmp.Or(b.scope.ProviderInstanceID, proj.Thread.ProviderInstanceID)
	if b.backend.Store != nil && projectID != "" && providerInstanceID != "" {
		allowed, err := b.backend.Store.ToolApprovals().Has(ctx, projectID, providerInstanceID, scopeKey)
		if err != nil {
			return mapOrchestratorError(err)
		}
		if allowed {
			return nil
		}
	}

	prompt, reason := formatBuiltInToolApprovalPrompt(scopeKey, tool, rawArgs)
	_, resp, err := b.backend.Engine.Runtime.RequestToolApproval(ctx, b.scope.ThreadID, orchestrator.ToolApprovalSpec{
		Prompt: prompt,
		Reason: reason,
		Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalAcceptForSession, Label: fmt.Sprintf("Allow %s for session", scopeKey)},
			{Decision: domain.ApprovalAcceptAlways, Label: fmt.Sprintf("Always allow %s in this project", scopeKey)},
			{Decision: domain.ApprovalDecline, Label: "Decline"},
		},
		Kind:             domain.RequestKindPermission,
		SupportsFeedback: true,
	}, 0)
	if err != nil {
		return mapOrchestratorError(err)
	}
	switch resp.Decision {
	case domain.ApprovalAccept:
		return nil
	case domain.ApprovalAcceptForSession:
		b.approvals.grant(b.scope.SessionID, projectID, providerInstanceID, b.scope.ThreadID, scopeKey)
		return nil
	case domain.ApprovalAcceptAlways:
		if b.backend.Store != nil && projectID != "" && providerInstanceID != "" {
			if err := b.backend.Store.ToolApprovals().Grant(ctx, domain.ProjectToolApproval{
				ProjectID:          projectID,
				ProviderInstanceID: providerInstanceID,
				ToolName:           scopeKey,
				ThreadID:           b.scope.ThreadID,
				CreatedAt:          time.Now().UTC(),
			}); err != nil {
				return mapOrchestratorError(err)
			}
		}
		return nil
	default:
		if feedback := strings.TrimSpace(resp.Feedback); feedback != "" {
			return failf(ErrCodeCapabilityDenied, "built-in tool %s was declined: %s", scopeKey, feedback)
		}
		return failf(ErrCodeCapabilityDenied, "built-in tool %s was declined", scopeKey)
	}
}
