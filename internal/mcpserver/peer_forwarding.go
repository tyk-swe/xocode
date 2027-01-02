package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type PeerLinkService interface {
	ListPeerLinks(ctx context.Context, probe bool) ([]domain.PeerLink, error)
	AddPeerLink(ctx context.Context, in domain.PeerLinkAddInput) (domain.PeerLink, error)
	RemovePeerLink(ctx context.Context, identifier string) (domain.PeerLinkRemoveResult, error)
	ResolvePeerLink(ctx context.Context, identifier string) (domain.PeerLink, bool, error)
	ForwardMCPTool(ctx context.Context, req domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error)
}

func isPeerLinkManagementTool(name string) bool {
	switch name {
	case "xo_peer_links_list", "xo_peer_link_add", "xo_peer_link_remove":
		return true
	default:
		return false
	}
}

func toolSupportsPeerForwarding(name string, threadOnly bool) bool {
	return !threadOnly && !isPeerLinkManagementTool(name)
}

func requiredPairingScopeForTool(t registeredTool) string {
	if t.Annotations != nil && t.Annotations.ReadOnlyHint {
		return config.PairingScopeReadOnly
	}
	if t.hostOnly {
		return config.PairingScopeFullAccess
	}
	return config.PairingScopeOperate
}

func pairingScopeToExternalMCPScope(scope string) domain.ExternalMCPScope {
	switch scope {
	case config.PairingScopeFullAccess:
		return domain.ExternalMCPScopeFullAccess
	case config.PairingScopeOperate:
		return domain.ExternalMCPScopeWorkspaceWrite
	default:
		return domain.ExternalMCPScopeReadOnly
	}
}

func clampRuntimeMode(requested, ceiling domain.RuntimeMode) domain.RuntimeMode {
	if ceiling == "" {
		return requested
	}
	if requested == "" {
		return ceiling
	}
	if domain.IsRuntimeModeAbove(requested, ceiling) {
		return ceiling
	}
	return requested
}

func clampInteractionMode(requested, ceiling domain.InteractionMode) domain.InteractionMode {
	if ceiling == domain.InteractionModePlan {
		return domain.InteractionModePlan
	}
	if requested == "" {
		return ceiling
	}
	return requested
}

func namespacePeerRequestID(sourceEnvID domain.EnvironmentID, callerKey, original string) string {
	trimmed := strings.TrimSpace(original)
	if trimmed == "" {
		return ""
	}
	src := cmp.Or(strings.TrimSpace(string(sourceEnvID)), "local")
	caller := cmp.Or(strings.TrimSpace(callerKey), "default")
	return fmt.Sprintf("peer:%s:%s:%s", src, caller, trimmed)
}

func extractEnvironmentID(raw json.RawMessage) (string, json.RawMessage, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", raw, false, nil
	}
	args, err := domain.DecodeJSONWithNumbers[map[string]any](raw)
	if err != nil {
		return "", raw, false, err
	}
	val, present := args["environmentId"]
	if !present || val == nil {
		return "", raw, false, nil
	}
	envID, ok := val.(string)
	if !ok {
		return "", raw, true, fmt.Errorf("environmentId must be a string")
	}
	delete(args, "environmentId")
	stripped, err := json.Marshal(args)
	if err != nil {
		return "", raw, true, err
	}
	return strings.TrimSpace(envID), stripped, true, nil
}

func (b *toolkitBuilder) localEnvironmentID() domain.EnvironmentID {
	if b.backend.Config == nil {
		return ""
	}
	return b.backend.Config().EnvironmentID
}

func forwardedEnvironment(raw json.RawMessage, local domain.EnvironmentID) (json.RawMessage, string, error) {
	target, stripped, hasEnvID, err := extractEnvironmentID(raw)
	if err != nil || !hasEnvID || target == "" {
		return raw, "", err
	}
	if target == string(local) {
		return stripped, "", nil
	}
	return stripped, target, nil
}

func (b *toolkitBuilder) callerScopeKey() string {
	return cmp.Or(
		string(b.scope.ThreadID),
		string(b.scope.ExternalTokenID),
		string(b.scope.SessionID),
		"local",
	)
}

func prepareForwardedArguments(
	raw json.RawMessage,
	sourceEnvID domain.EnvironmentID,
	callerKey string,
	runtimeCeiling domain.RuntimeMode,
	interactionCeiling domain.InteractionMode,
) (json.RawMessage, error) {
	input := raw
	if len(input) == 0 || string(input) == "null" {
		input = json.RawMessage("{}")
	}
	args, err := domain.DecodeJSONWithNumbers[map[string]any](input)
	if err != nil {
		return nil, err
	}
	delete(args, "environmentId")

	clampModeFields(args, runtimeCeiling, interactionCeiling)
	if items, ok := args["threads"].([]any); ok {
		for _, item := range items {
			if entry, ok := item.(map[string]any); ok {
				clampModeFields(entry, runtimeCeiling, interactionCeiling)
			}
		}
	}

	if reqID, ok := args["clientRequestId"].(string); ok && strings.TrimSpace(reqID) != "" {
		args["clientRequestId"] = namespacePeerRequestID(sourceEnvID, callerKey, reqID)
	}
	if idemKey, ok := args["idempotencyKey"].(string); ok && strings.TrimSpace(idemKey) != "" {
		args["idempotencyKey"] = namespacePeerRequestID(sourceEnvID, callerKey, idemKey)
	}
	return json.Marshal(args)
}

func clampModeFields(fields map[string]any, runtimeCeiling domain.RuntimeMode, interactionCeiling domain.InteractionMode) {
	if rawRuntime, ok := fields["runtimeMode"].(string); ok && strings.TrimSpace(rawRuntime) != "" {
		clamped := clampRuntimeMode(domain.RuntimeMode(strings.TrimSpace(rawRuntime)), runtimeCeiling)
		fields["runtimeMode"] = string(clamped)
	}
	if rawInteraction, ok := fields["interactionMode"].(string); ok && strings.TrimSpace(rawInteraction) != "" {
		clamped := clampInteractionMode(domain.InteractionMode(strings.TrimSpace(rawInteraction)), interactionCeiling)
		fields["interactionMode"] = string(clamped)
	}
}

func (b *toolkitBuilder) forwardToolCall(
	ctx context.Context,
	tool registeredTool,
	targetEnvID string,
	strippedArgs json.RawMessage,
) *mcp.CallToolResult {
	if b.scope.PeerForwarded {
		return errorToolResult(fail(ErrCodeCapabilityDenied, "chained peer forwarding is not allowed: forwarded requests cannot hop to another peer environment"))
	}
	if !toolSupportsPeerForwarding(tool.Name, tool.threadOnly) {
		return errorToolResult(failf(ErrCodeCapabilityDenied, "tool %q cannot be forwarded to a peer environment", tool.Name))
	}
	if b.backend.PeerLinks == nil {
		return errorToolResult(fail(ErrCodeOrchestrationError, "peer links are unavailable"))
	}

	link, found, err := b.backend.PeerLinks.ResolvePeerLink(ctx, targetEnvID)
	if err != nil {
		return errorToolResult(mapOrchestratorError(err))
	}
	if !found {
		return errorToolResult(failf(ErrCodeInvalidRequest, "peer environment %q is not linked", targetEnvID))
	}

	requiredScope := requiredPairingScopeForTool(tool)
	if !config.PairingScopeAllows(link.GrantedScope, requiredScope) {
		return errorToolResult(failf(
			ErrCodeCapabilityDenied,
			"tool %q requires %q scope on peer %q (granted: %q)",
			tool.Name, requiredScope, link.Name, link.GrantedScope,
		))
	}

	caller, err := b.resolveCallerThread(ctx)
	if err != nil {
		return errorToolResult(err)
	}
	linkRuntime, linkInteraction := config.PairingScopeModeCeiling(link.GrantedScope)
	clampedRuntime := clampRuntimeMode(caller.RuntimeMode, linkRuntime)
	clampedInteraction := clampInteractionMode(caller.InteractionMode, linkInteraction)

	localEnvID := b.localEnvironmentID()
	rewrittenArgs, err := prepareForwardedArguments(
		strippedArgs,
		localEnvID,
		b.callerScopeKey(),
		clampedRuntime,
		clampedInteraction,
	)
	if err != nil {
		return errorToolResult(failf(ErrCodeInvalidRequest, "%s: %v", tool.Name, err))
	}

	target := link.EnvironmentID
	if target == "" {
		target = domain.EnvironmentID(link.Name)
	}
	forwarded, err := b.backend.PeerLinks.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
		EnvironmentID:         target,
		ToolName:              tool.Name,
		Arguments:             rewrittenArgs,
		SourceEnvironmentID:   localEnvID,
		CallerRuntimeMode:     clampedRuntime,
		CallerInteractionMode: clampedInteraction,
		HopCount:              1,
	})
	if err != nil {
		return errorToolResult(fail(ErrCodeOrchestrationError, err.Error()))
	}
	res := &mcp.CallToolResult{
		IsError: forwarded.IsError,
	}
	if forwarded.Content != "" {
		res.Content = []mcp.Content{&mcp.TextContent{Text: forwarded.Content}}
	}
	if len(forwarded.StructuredContent) > 0 {
		res.StructuredContent = forwarded.StructuredContent
	}
	return res
}

func (s *Server) CallPeerForwarded(ctx context.Context, grantedScope string, in domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error) {
	if in.HopCount > 1 {
		return peerErrorResult(fail(ErrCodeCapabilityDenied, "chained peer forwarding is not allowed: single-hop limit exceeded")), nil
	}
	toolName := strings.TrimSpace(in.ToolName)
	if toolName == "" {
		return peerErrorResult(fail(ErrCodeInvalidRequest, "toolName is required")), nil
	}
	if isPeerLinkManagementTool(toolName) {
		return peerErrorResult(failf(ErrCodeCapabilityDenied, "tool %q cannot be invoked over peer forwarding", toolName)), nil
	}

	catalog, err := s.sharedCatalog()
	if err != nil {
		return domain.PeerMCPCallResult{}, err
	}
	s.mu.Lock()
	backend := s.backend
	s.mu.Unlock()

	var localEnvID domain.EnvironmentID
	if backend.Config != nil {
		localEnvID = backend.Config().EnvironmentID
	}
	_, targetEnvID, parseErr := forwardedEnvironment(in.Arguments, localEnvID)
	if parseErr != nil {
		return peerErrorResult(failf(ErrCodeInvalidRequest, "%s: %v", toolName, parseErr)), nil
	}
	if targetEnvID != "" {
		return peerErrorResult(fail(ErrCodeCapabilityDenied, "chained peer forwarding is not allowed: forwarded requests cannot hop to another peer environment")), nil
	}

	scopeRuntime, scopeInteraction := config.PairingScopeModeCeiling(grantedScope)
	clampedRuntime := clampRuntimeMode(in.CallerRuntimeMode, scopeRuntime)
	clampedInteraction := clampInteractionMode(in.CallerInteractionMode, scopeInteraction)

	forgeAvailable := backend.Forge != nil && backend.Forge.Available(ctx, "")
	scope := InvocationScope{
		scratch:                     &s.scratch,
		ExternalScope:               pairingScopeToExternalMCPScope(grantedScope),
		ForgeAvailable:              forgeAvailable,
		PeerForwarded:               true,
		ForwardedRuntimeCeiling:     clampedRuntime,
		ForwardedInteractionCeiling: clampedInteraction,
	}

	tool, ok := catalog.byName[toolName]
	if !ok || !tool.isEnabled(scope, backend) {
		return peerErrorResult(failf(ErrCodeCapabilityDenied, "tool %q is not available", toolName)), nil
	}
	requiredScope := requiredPairingScopeForTool(tool)
	if !config.PairingScopeAllows(grantedScope, requiredScope) {
		return peerErrorResult(failf(
			ErrCodeCapabilityDenied,
			"tool %q requires %q scope (granted: %q)",
			toolName, requiredScope, grantedScope,
		)), nil
	}
	if denyErr := scope.allowsTool(tool); denyErr != nil {
		return peerErrorResult(denyErr), nil
	}

	b := &toolkitBuilder{
		backend:   backend,
		scope:     scope,
		uploads:   s.uploads,
		hooks:     s.hooks,
		approvals: s.approvals,
	}
	res, callErr := tool.call(b, ctx, &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Name:      toolName,
			Arguments: in.Arguments,
		},
	})
	if callErr != nil {
		return peerErrorResult(callErr), nil
	}
	return callToolResultToPeerResult(res), nil
}

func peerErrorResult(err error) domain.PeerMCPCallResult {
	return callToolResultToPeerResult(errorToolResult(err))
}

func callToolResultToPeerResult(res *mcp.CallToolResult) domain.PeerMCPCallResult {
	if res == nil {
		return domain.PeerMCPCallResult{}
	}
	var text strings.Builder
	for _, content := range res.Content {
		if tc, ok := content.(*mcp.TextContent); ok && tc.Text != "" {
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(tc.Text)
		}
	}
	var structured json.RawMessage
	if res.StructuredContent != nil {
		switch v := res.StructuredContent.(type) {
		case json.RawMessage:
			structured = v
		default:
			if encoded, err := json.Marshal(v); err == nil {
				structured = encoded
			}
		}
	}
	return domain.PeerMCPCallResult{
		Content:           text.String(),
		StructuredContent: structured,
		IsError:           res.IsError,
	}
}
