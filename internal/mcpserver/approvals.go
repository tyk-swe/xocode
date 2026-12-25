package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type sessionApprovalKey struct {
	sessionID domain.ProviderSessionID
	toolName  string
}

type sessionApprovalMeta struct {
	projectID          domain.ProjectID
	providerInstanceID domain.ProviderInstanceID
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
	toolName string,
) {
	if c == nil || sessionID == "" || toolName == "" {
		return
	}
	c.mu.Lock()
	c.entries[sessionApprovalKey{sessionID: sessionID, toolName: toolName}] = sessionApprovalMeta{
		projectID:          projectID,
		providerInstanceID: providerInstanceID,
	}
	c.mu.Unlock()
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

func isReadOnlyMultiActionCall(toolName string, rawArgs json.RawMessage) bool {
	if len(rawArgs) == 0 {
		return false
	}
	var payload struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(rawArgs, &payload); err != nil {
		return false
	}
	action := strings.ToLower(strings.TrimSpace(payload.Action))
	switch toolName {
	case "xo_queue", "xo_pending_request":
		return action == "list" || action == "read"
	case "xo_workflow":
		return action == "list" || action == "read" || action == "questions" || action == "hooks" || action == "store"
	case "xo_thread_transfer":
		return action == "status"
	default:
		return false
	}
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
	if b.approvals.has(b.scope.SessionID, tool.Name) {
		return nil
	}
	projectID := cmp.Or(b.scope.ProjectID, proj.Thread.ProjectID)
	providerInstanceID := cmp.Or(b.scope.ProviderInstanceID, proj.Thread.ProviderInstanceID)
	if b.backend.Store != nil && projectID != "" && providerInstanceID != "" {
		allowed, err := b.backend.Store.ToolApprovals().Has(ctx, projectID, providerInstanceID, tool.Name)
		if err != nil {
			return mapOrchestratorError(err)
		}
		if allowed {
			return nil
		}
	}

	_, resp, err := b.backend.Engine.Runtime.RequestToolApproval(ctx, b.scope.ThreadID, orchestrator.ToolApprovalSpec{
		Prompt: fmt.Sprintf("Allow built-in tool %s?", tool.Name),
		Reason: strings.TrimSpace(tool.Description),
		Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
			{Decision: domain.ApprovalAcceptAlways, Label: "Always allow in this project"},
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
		b.approvals.grant(b.scope.SessionID, projectID, providerInstanceID, tool.Name)
		return nil
	case domain.ApprovalAcceptAlways:
		if b.backend.Store != nil && projectID != "" && providerInstanceID != "" {
			if err := b.backend.Store.ToolApprovals().Grant(ctx, domain.ProjectToolApproval{
				ProjectID:          projectID,
				ProviderInstanceID: providerInstanceID,
				ToolName:           tool.Name,
				ThreadID:           b.scope.ThreadID,
				CreatedAt:          time.Now().UTC(),
			}); err != nil {
				return mapOrchestratorError(err)
			}
		}
		return nil
	default:
		if feedback := strings.TrimSpace(resp.Feedback); feedback != "" {
			return failf(ErrCodeCapabilityDenied, "built-in tool %s was declined: %s", tool.Name, feedback)
		}
		return failf(ErrCodeCapabilityDenied, "built-in tool %s was declined", tool.Name)
	}
}
