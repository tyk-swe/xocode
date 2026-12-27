package mcpserver

import (
	"context"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

type InvocationScope struct {
	scratch                     *singleflight.Group
	secrets                     *secretRequests
	outputs                     *provider.ToolOutputCache
	SessionID                   domain.ProviderSessionID
	ThreadID                    domain.ThreadID
	ProjectID                   domain.ProjectID
	ProviderInstanceID          domain.ProviderInstanceID
	Driver                      domain.ProviderDriverKind
	IsSubagent                  bool
	BackgroundWait              bool
	ForgeAvailable              bool
	IssueTracker                bool
	ExposureMode                string
	GrantedServers              []string
	ServerErrors                map[string]string
	ExternalScope               domain.ExternalMCPScope
	ExternalTokenID             domain.ExternalMCPTokenID
	PeerForwarded               bool
	ForwardedRuntimeCeiling     domain.RuntimeMode
	ForwardedInteractionCeiling domain.InteractionMode
}

func (s InvocationScope) isExternal() bool {
	return s.ExternalScope != ""
}

func (s InvocationScope) externalRuntimeCeiling() domain.RuntimeMode {
	var base domain.RuntimeMode
	switch s.ExternalScope {
	case domain.ExternalMCPScopeFullAccess:
		base = domain.RuntimeModeFullAccess
	case domain.ExternalMCPScopeWorkspaceWrite:
		base = domain.RuntimeModeAuto
	default:
		base = domain.RuntimeModeApprovalRequired
	}
	if s.ForwardedRuntimeCeiling != "" && domain.IsRuntimeModeAbove(base, s.ForwardedRuntimeCeiling) {
		return s.ForwardedRuntimeCeiling
	}
	return base
}

func (s InvocationScope) externalInteractionCeiling() domain.InteractionMode {
	if s.ExternalScope == domain.ExternalMCPScopeReadOnly || s.ForwardedInteractionCeiling == domain.InteractionModePlan {
		return domain.InteractionModePlan
	}
	return domain.InteractionModeDefault
}

func (s InvocationScope) externalHasHostAccess() bool {
	return s.ExternalScope == domain.ExternalMCPScopeFullAccess &&
		s.externalRuntimeCeiling() == domain.RuntimeModeFullAccess &&
		s.externalInteractionCeiling() != domain.InteractionModePlan
}

func (s InvocationScope) externalCallerThread() domain.AppThread {
	return domain.AppThread{
		RuntimeMode:     s.externalRuntimeCeiling(),
		InteractionMode: s.externalInteractionCeiling(),
	}
}

func (b *toolkitBuilder) resolveCallerThread(ctx context.Context) (domain.AppThread, error) {
	if b.scope.ThreadID != "" {
		caller, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return domain.AppThread{}, err
		}
		return caller.Thread, nil
	}
	return b.scope.externalCallerThread(), nil
}

func (s InvocationScope) allowsTool(t registeredTool) error {
	if !s.isExternal() {
		return nil
	}
	if t.threadOnly {
		return requireThreadScope(s, t.Name)
	}
	isReadOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
	switch s.ExternalScope {
	case domain.ExternalMCPScopeReadOnly:
		if !isReadOnly {
			return failf(ErrCodeCapabilityDenied, "%s requires at least workspace-write scope (current scope: read-only)", t.Name)
		}
	case domain.ExternalMCPScopeWorkspaceWrite:
		if t.hostOnly {
			return failf(ErrCodeCapabilityDenied, "%s requires full-access scope (current scope: workspace-write)", t.Name)
		}
	}
	return nil
}

func clampPositiveInt(value, defaultVal, maxVal int) int {
	if value <= 0 {
		return defaultVal
	}
	if value > maxVal {
		return maxVal
	}
	return value
}

func pageBounds(total, cursor, limit int) (int, int, *int) {
	start := min(max(cursor, 0), total)
	end := min(start+clampPositiveInt(limit, 50, 100), total)
	if end < total {
		return start, end, &end
	}
	return start, end, nil
}

func requireThreadScope(scope InvocationScope, op string) error {
	if scope.ThreadID == "" {
		return failf(ErrCodeThreadCredentialRequired, "%s acts as the calling xocode thread and needs an agent running inside xocode", op)
	}
	return nil
}

func forbidSubagent(scope InvocationScope, op string) error {
	if scope.IsSubagent {
		return failf(ErrCodeCapabilityDenied, "%s is not available to delegated child tasks", op)
	}
	return nil
}

func assertModeCeiling(caller domain.AppThread, requestedRuntime domain.RuntimeMode, requestedInteraction domain.InteractionMode) error {
	if requestedRuntime != "" && domain.IsRuntimeModeAbove(requestedRuntime, caller.RuntimeMode) {
		return failf(ErrCodeRuntimeModeEscalation, "requested runtimeMode %q exceeds caller mode %q", requestedRuntime, caller.RuntimeMode)
	}
	if requestedInteraction != "" && caller.InteractionMode == domain.InteractionModePlan && requestedInteraction != domain.InteractionModePlan {
		return failf(ErrCodeInteractionModeEscalation, "requested interactionMode %q exceeds caller plan mode", requestedInteraction)
	}
	return nil
}

func (b *toolkitBuilder) callerCeiling(ctx context.Context, target domain.ThreadID) (*domain.PermissionCeiling, error) {
	if b.scope.isExternal() {
		if b.scope.ExternalScope == domain.ExternalMCPScopeReadOnly {
			return nil, fail(ErrCodeCapabilityDenied, "write operations require at least workspace-write scope (current scope: read-only)")
		}
		targetProj, err := b.projection(ctx, target)
		if err != nil {
			return nil, err
		}
		caller := b.scope.externalCallerThread()
		if err := assertModeCeiling(caller, targetProj.Thread.RuntimeMode, targetProj.Thread.InteractionMode); err != nil {
			return nil, err
		}
		return &domain.PermissionCeiling{RuntimeMode: caller.RuntimeMode, InteractionMode: caller.InteractionMode}, nil
	}
	if b.scope.ThreadID == "" || b.scope.ThreadID == target {
		return nil, nil
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	targetProj, err := b.projection(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := assertModeCeiling(caller.Thread, targetProj.Thread.RuntimeMode, targetProj.Thread.InteractionMode); err != nil {
		return nil, err
	}
	return &domain.PermissionCeiling{RuntimeMode: caller.Thread.RuntimeMode, InteractionMode: caller.Thread.InteractionMode}, nil
}

func requireFullOrDefaultCaller(ctx context.Context, backend Backend, scope InvocationScope, op string) (domain.ThreadProjection, error) {
	if scope.isExternal() {
		if scope.ExternalScope == domain.ExternalMCPScopeReadOnly {
			return domain.ThreadProjection{}, failf(ErrCodeCapabilityDenied, "%s requires at least workspace-write scope (current scope: read-only)", op)
		}
		return domain.ThreadProjection{Thread: scope.externalCallerThread()}, nil
	}
	if err := requireThreadScope(scope, op); err != nil {
		return domain.ThreadProjection{}, err
	}
	proj, found, err := backend.Engine.Threads.GetThreadProjection(ctx, scope.ThreadID)
	if err != nil {
		return domain.ThreadProjection{}, mapOrchestratorError(err)
	}
	if !found || proj.Thread.DeletedAt != nil {
		return domain.ThreadProjection{}, failf(ErrCodeThreadNotFound, "thread %s was not found", scope.ThreadID)
	}
	if proj.Thread.InteractionMode == domain.InteractionModePlan {
		return domain.ThreadProjection{}, failf(ErrCodeCapabilityDenied, "%s requires a default-mode caller thread", op)
	}
	return proj, nil
}

func hasHostAccess(caller domain.AppThread) bool {
	return caller.RuntimeMode == domain.RuntimeModeFullAccess && caller.InteractionMode != domain.InteractionModePlan
}

func assertHostAccess(caller domain.AppThread, op string) error {
	if hasHostAccess(caller) {
		return nil
	}
	return failf(ErrCodeRuntimeModeEscalation, "%s acts as the user outside the sandbox without an approval prompt, so it needs a full-access thread outside plan mode. Ask the user for full access, or use your own tools so the user can approve it", op)
}

func (b *toolkitBuilder) checkModelOptions(ctx context.Context, caller domain.AppThread, model domain.ModelSelection, requested map[string]any) error {
	if len(requested) == 0 || b.backend.Providers == nil {
		return nil
	}
	for _, probe := range b.backend.Providers(ctx) {
		if probe.InstanceID != model.InstanceID {
			continue
		}
		for _, candidate := range probe.Models {
			matches := candidate.ID == model.Model || slices.Contains(candidate.Aliases, model.Model) || provider.NormalizeModelSlug(model.Model) == "" && (candidate.IsDefault || candidate.ID == probe.DefaultModel)
			for _, option := range candidate.Options {
				value, set := requested[option.ID]
				if !set {
					continue
				}
				if option.Role == provider.ModelOptionRoleMode && !hasHostAccess(caller) {
					return failf(ErrCodeRuntimeModeEscalation, "option %q sets the permission mode of %s, which needs a full-access thread outside plan mode. Ask the user to choose it", option.ID, model.InstanceID)
				}
				if matches && !allowedOptionValue(option, value) {
					return failf(ErrCodeInvalidRequest, "invalid value for option %q on %s. Check orchestrator_capabilities for the available values", option.ID, candidate.ID)
				}
			}
		}
	}
	return nil
}

func allowedOptionValue(option provider.ModelOptionDescriptor, value any) bool {
	switch option.Kind {
	case provider.ModelOptionBoolean:
		_, ok := value.(bool)
		return ok
	case provider.ModelOptionSelect:
		return len(option.Choices) == 0 || slices.ContainsFunc(option.Choices, func(choice provider.ModelOptionChoice) bool { return choice.ID == value })
	default:
		return true
	}
}

func (b *toolkitBuilder) checkNewThread(caller domain.AppThread, model domain.ModelSelection, runtime domain.RuntimeMode, interaction domain.InteractionMode) (domain.ProviderCapabilities, error) {
	if err := assertModeCeiling(caller, runtime, interaction); err != nil {
		return domain.ProviderCapabilities{}, err
	}
	caps, err := b.backend.Registry.Capabilities(model.InstanceID)
	if err != nil {
		return domain.ProviderCapabilities{}, fail(ErrCodeProviderUnavailable, err.Error())
	}
	if err := (orchestrator.CommandPolicy{}).ValidateModes(runtime, interaction, model.InstanceID, caps); err != nil {
		return domain.ProviderCapabilities{}, mapOrchestratorError(err)
	}
	return caps, nil
}

func requireHostAccessCaller(ctx context.Context, backend Backend, scope InvocationScope, op string) error {
	if scope.isExternal() {
		if scope.externalHasHostAccess() {
			return nil
		}
		return failf(ErrCodeCapabilityDenied, "%s requires full-access scope (current scope: %s)", op, scope.ExternalScope)
	}
	caller, err := requireFullOrDefaultCaller(ctx, backend, scope, op)
	if err != nil {
		return err
	}
	return assertHostAccess(caller.Thread, op)
}

func addHostTool[In, Out any](b *toolkitBuilder, name string, fn func(*toolkitBuilder, context.Context, In) (Out, error), enabled toolEnableFunc, annotations *mcp.ToolAnnotations, description string) {
	addTypedToolWithApproval(b, &mcp.Tool{Name: name, Description: description + " Full-access caller outside plan mode only.", Annotations: annotations}, enabled, true, func(b *toolkitBuilder, ctx context.Context, input In) (Out, error) {
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, name); err != nil {
			var zero Out
			return zero, err
		}
		return fn(b, ctx, input)
	})
	b.tools[len(b.tools)-1].hostOnly = true
}

func addThreadTool[In, Out any](b *toolkitBuilder, name string, fn func(*toolkitBuilder, context.Context, In) (Out, error), enabled toolEnableFunc, annotations *mcp.ToolAnnotations, description string) {
	pred := func(scope InvocationScope, backend Backend) bool {
		return scope.ThreadID != "" && (enabled == nil || enabled(scope, backend))
	}
	addTool(b, name, func(b *toolkitBuilder, ctx context.Context, input In) (Out, error) {
		if err := requireThreadScope(b.scope, name); err != nil {
			var zero Out
			return zero, err
		}
		return fn(b, ctx, input)
	}, pred, annotations, description)
	b.tools[len(b.tools)-1].threadOnly = true
}
