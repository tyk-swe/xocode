package mcpserver

import (
	"context"

	"github.com/tyk-swe/xocode/internal/domain"
)

type InvocationScope struct {
	SessionID          domain.ProviderSessionID
	ThreadID           domain.ThreadID
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
	Driver             domain.ProviderDriverKind
	IsSubagent         bool
	ForgeAvailable     bool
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

func requireFullOrDefaultCaller(ctx context.Context, backend Backend, scope InvocationScope, op string) (domain.ThreadProjection, error) {
	if err := requireThreadScope(scope, op); err != nil {
		return domain.ThreadProjection{}, err
	}
	proj, found, err := backend.Engine.GetThreadProjection(ctx, scope.ThreadID)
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
