package orchestrator

import (
	"errors"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

// Sentinel errors returned by the Orchestrator V2 engine and pure CommandPolicy.
var (
	ErrThreadNotFound         = errors.New("orchestrator: thread not found")
	ErrProjectNotFound        = errors.New("orchestrator: project not found")
	ErrRunNotFound            = errors.New("orchestrator: run not found")
	ErrCheckpointNotFound     = errors.New("orchestrator: checkpoint not found")
	ErrRuntimeRequestNotFound = errors.New("orchestrator: runtime request not found")
	ErrCommandRejected        = errors.New("orchestrator: command rejected")
	ErrCapabilityUnsupported  = errors.New("orchestrator: provider capability unsupported")
	ErrActiveRunInProgress    = errors.New("orchestrator: active run already in progress")
	ErrInvalidMode            = errors.New("orchestrator: invalid runtime or interaction mode")
	ErrRollbackNotAllowed     = errors.New("orchestrator: rollback not allowed")
	ErrThreadDeleted          = errors.New("orchestrator: thread is deleted")
	ErrThreadArchived         = errors.New("orchestrator: thread is archived, unarchive it to continue")
	ErrEngineClosed           = errors.New("orchestrator: engine is closed")
	ErrPersistence            = errors.New("orchestrator: could not persist engine state")
	ErrStalled                = errors.New("orchestrator: nothing can finish the remaining work")
)

// PolicyError describes a pure CommandPolicy rejection with capability diagnostic context.
type PolicyError struct {
	Err        error
	CommandID  domain.CommandID
	ThreadID   domain.ThreadID
	InstanceID domain.ProviderInstanceID
	Capability string
	Detail     string
}

func (e *PolicyError) Error() string {
	if e.Capability != "" {
		return fmt.Sprintf("%s (%s): %s", e.Err.Error(), e.Capability, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Err.Error(), e.Detail)
	}
	return e.Err.Error()
}

func (e *PolicyError) Unwrap() error { return e.Err }
