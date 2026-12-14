package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type FailureCode string

const (
	ErrCodeCapabilityDenied          FailureCode = "capability_denied"
	ErrCodeParentNotActive           FailureCode = "parent_not_active"
	ErrCodeProviderUnavailable       FailureCode = "provider_unavailable"
	ErrCodeModelUnavailable          FailureCode = "model_unavailable"
	ErrCodeRuntimeModeEscalation     FailureCode = "runtime_mode_escalation_denied"
	ErrCodeInteractionModeEscalation FailureCode = "interaction_mode_escalation_denied"
	ErrCodeTaskNotFound              FailureCode = "task_not_found"
	ErrCodeTaskNotCancellable        FailureCode = "task_not_cancellable"
	ErrCodeThreadNotFound            FailureCode = "thread_not_found"
	ErrCodeRunNotFound               FailureCode = "run_not_found"
	ErrCodeThreadNotSendable         FailureCode = "thread_not_sendable"
	ErrCodeThreadNotInterruptible    FailureCode = "thread_not_interruptible"
	ErrCodeInvalidRequest            FailureCode = "invalid_request"
	ErrCodeOrchestrationError        FailureCode = "orchestration_error"
	ErrCodeThreadCredentialRequired  FailureCode = "thread_credential_required"
	ErrCodeTargetRequired            FailureCode = "target_required"
	ErrCodeAlreadyInWorktree         FailureCode = "already_in_worktree"
	ErrCodeHandoffInProgress         FailureCode = "handoff_in_progress"
)

type Failure struct {
	Code    FailureCode `json:"code"`
	Message string      `json:"message"`
}

func (f Failure) Error() string {
	return fmt.Sprintf("[%s] %s", f.Code, f.Message)
}

func fail(code FailureCode, msg string) error {
	return Failure{Code: code, Message: msg}
}

func failf(code FailureCode, format string, args ...any) error {
	return Failure{Code: code, Message: fmt.Sprintf(format, args...)}
}

func hostPage[T any](cursor, limit int, fetch func(int) ([]T, error)) ([]T, *int, bool, error) {
	const maximum = 100
	size := clampPositiveInt(limit, 30, maximum)
	if cursor >= maximum {
		return nil, nil, false, fail(ErrCodeInvalidRequest, "narrow the query after 100 results")
	}
	items, err := fetch(min(maximum, cursor+size+1))
	if err != nil {
		return nil, nil, false, forgeFailure(err)
	}
	start, end, next := pageBounds(len(items), cursor, size)
	return items[start:end], next, next != nil || len(items) >= maximum, nil
}

func forgeResult[T any](result T, err error) (T, error) {
	if err != nil {
		var zero T
		return zero, forgeFailure(err)
	}
	return result, nil
}

func forgeFailure(err error) error {
	if errors.Is(err, forge.ErrUnsupported) {
		return fail(ErrCodeCapabilityDenied, err.Error())
	}
	return fail(ErrCodeOrchestrationError, err.Error())
}

func mapOrchestratorError(err error) error {
	if err == nil {
		return nil
	}
	var f Failure
	if errors.As(err, &f) {
		return f
	}
	switch {
	case errors.Is(err, orchestrator.ErrThreadNotFound), errors.Is(err, orchestrator.ErrThreadDeleted):
		return fail(ErrCodeThreadNotFound, err.Error())
	case errors.Is(err, orchestrator.ErrThreadArchived):
		return fail(ErrCodeThreadNotSendable, err.Error())
	case errors.Is(err, orchestrator.ErrRunNotFound):
		return fail(ErrCodeRunNotFound, err.Error())
	case errors.Is(err, orchestrator.ErrBackgroundTaskNotFound):
		return fail(ErrCodeTaskNotFound, err.Error())
	case errors.Is(err, orchestrator.ErrCapabilityUnsupported):
		return fail(ErrCodeCapabilityDenied, err.Error())
	case errors.Is(err, orchestrator.ErrCommandRejected):
		return fail(ErrCodeInvalidRequest, err.Error())
	default:
		return fail(ErrCodeOrchestrationError, err.Error())
	}
}

func errorToolResult(err error) *mcp.CallToolResult {
	mapped := mapOrchestratorError(err)
	var f Failure
	if errors.As(mapped, &f) {
		raw, _ := json.Marshal(f)
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}
