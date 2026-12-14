package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type InvocationScope struct {
	SessionID          domain.ProviderSessionID
	ThreadID           domain.ThreadID
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
	Driver             domain.ProviderDriverKind
	IsSubagent         bool
	BackgroundWait     bool
	ForgeAvailable     bool
	IssueTracker       bool
	ExposureMode       string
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

func (b *toolkitBuilder) assertNoModeOptions(ctx context.Context, caller domain.AppThread, instance domain.ProviderInstanceID, options map[string]any) error {
	if len(options) == 0 || b.backend.Providers == nil || hasHostAccess(caller) {
		return nil
	}
	for _, probe := range b.backend.Providers(ctx) {
		if probe.InstanceID != instance {
			continue
		}
		for _, model := range probe.Models {
			for _, option := range model.Options {
				if _, set := options[option.ID]; set && option.Role == provider.ModelOptionRoleMode {
					return failf(ErrCodeRuntimeModeEscalation, "option %q sets the permission mode of %s, which needs a full-access thread outside plan mode. Ask the user to choose it", option.ID, instance)
				}
			}
		}
	}
	return nil
}

func requireHostAccessCaller(ctx context.Context, backend Backend, scope InvocationScope, op string) error {
	caller, err := requireFullOrDefaultCaller(ctx, backend, scope, op)
	if err != nil {
		return err
	}
	return assertHostAccess(caller.Thread, op)
}

func addHostTool[In, Out any](b *toolkitBuilder, name string, fn func(context.Context, In) (Out, error), enabled bool, annotations *mcp.ToolAnnotations, description string) {
	addTool(b, name, func(ctx context.Context, input In) (Out, error) {
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, name); err != nil {
			var zero Out
			return zero, err
		}
		return fn(ctx, input)
	}, enabled, annotations, description+" Full-access caller outside plan mode only.")
}
