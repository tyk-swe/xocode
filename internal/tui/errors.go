package tui

import (
	"context"
	"errors"
	"strings"

	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type sentinelMapping struct {
	sentinel error
	message  string
}

var orchestratorErrorMessages = []sentinelMapping{
	{orchestrator.ErrActiveRunInProgress, "A run is already in progress. Wait for it to finish or stop it with /stop."},
	{orchestrator.ErrThreadArchived, "This thread is archived. Unarchive it with /archive to continue."},
	{orchestrator.ErrThreadDeleted, "This thread was deleted. Switch to another thread or start a new one."},
	{orchestrator.ErrThreadNotFound, "Thread not found. Reload threads or switch to another thread."},
	{orchestrator.ErrProjectNotFound, "Project not found. Register a project directory with /project add."},
	{orchestrator.ErrRunNotFound, "That run is no longer available. Reload the thread to see the latest state."},
	{orchestrator.ErrCheckpointNotFound, "Checkpoint not found. Open /checkpoints to pick an available checkpoint."},
	{orchestrator.ErrRuntimeRequestNotFound, "That request was already handled or expired."},
	{orchestrator.ErrBackgroundTaskNotFound, "Background task not found. It may have already finished."},
	{orchestrator.ErrCapabilityUnsupported, "The current provider does not support this action. Switch providers with /models."},
	{orchestrator.ErrRollbackNotAllowed, "Cannot revert this thread right now. Stop any active run and check workspace status."},
	{orchestrator.ErrInvalidMode, "That mode is not supported here. Check /mode or /permissions for valid options."},
	{orchestrator.ErrCommandRejected, "Action could not be applied right now."},
	{orchestrator.ErrEngineClosed, "The xocode server stopped. Restart xocode to reconnect."},
	{orchestrator.ErrPersistence, "Could not save state to disk. Check disk space and permissions, then retry."},
	{orchestrator.ErrStalled, "The run stalled with no remaining progress. Stop the run or try again."},
}

func formatError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "Request cancelled."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Request timed out. Check your connection and try again."
	}
	var policyErr *orchestrator.PolicyError
	if errors.As(err, &policyErr) {
		base := mapOrchestratorSentinel(policyErr.Err)
		if detail := strings.TrimSpace(policyErr.Detail); detail != "" {
			return base + " " + detail
		}
		return base
	}
	for _, entry := range orchestratorErrorMessages {
		if errors.Is(err, entry.sentinel) {
			return entry.message
		}
	}
	raw := strings.TrimSpace(err.Error())
	for _, entry := range orchestratorErrorMessages {
		if strings.Contains(raw, entry.sentinel.Error()) {
			return entry.message
		}
	}
	if msg, ok := formatClientError(raw); ok {
		return msg
	}
	if strings.HasPrefix(raw, "orchestrator: ") {
		return strings.TrimPrefix(raw, "orchestrator: ")
	}
	return raw
}

func mapOrchestratorSentinel(err error) string {
	for _, entry := range orchestratorErrorMessages {
		if errors.Is(err, entry.sentinel) {
			return entry.message
		}
	}
	if err == nil {
		return "Action could not be applied right now."
	}
	return strings.TrimPrefix(strings.TrimSpace(err.Error()), "orchestrator: ")
}

func formatClientError(raw string) (string, bool) {
	switch {
	case strings.Contains(raw, "xocode server is not running"):
		return "The xocode server is not running. Restart xocode to reconnect.", true
	case strings.Contains(raw, "lost connection to xocode server"):
		return "Lost connection to the xocode server. Check that the server is running and try again.", true
	case strings.Contains(raw, "incompatible xocode server protocol"):
		return "The running xocode server uses a different version. Restart the server with this version of xocode.", true
	case strings.HasPrefix(raw, "xocode server "):
		_, status, ok := strings.Cut(raw, ": ")
		if !ok {
			return "The xocode server returned an error. Try again or check server status.", true
		}
		switch {
		case strings.HasPrefix(status, "401"), strings.HasPrefix(status, "403"):
			return "Authentication with the xocode server failed. Restart xocode to reconnect.", true
		case strings.HasPrefix(status, "404"):
			return "The requested resource was not found on the xocode server.", true
		case strings.HasPrefix(status, "502"), strings.HasPrefix(status, "503"), strings.HasPrefix(status, "504"):
			return "The xocode server is temporarily unavailable. Wait a moment and try again.", true
		case strings.HasPrefix(status, "5"):
			return "The xocode server encountered an internal error. Try again or inspect server logs.", true
		default:
			return "The xocode server rejected the request (" + status + ").", true
		}
	default:
		return "", false
	}
}

func formatErrorWithContext(prefix string, err error) string {
	formatted := formatError(err)
	if prefix == "" || formatted == "" {
		return formatted
	}
	return prefix + ": " + formatted
}
