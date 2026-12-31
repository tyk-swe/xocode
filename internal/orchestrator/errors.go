package orchestrator

import (
	"errors"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

var (
	ErrBackgroundTaskNotFound  = errors.New("orchestrator: background task not found")
	ErrThreadNotFound          = errors.New("orchestrator: thread not found")
	ErrProjectNotFound         = errors.New("orchestrator: project not found")
	ErrRunNotFound             = errors.New("orchestrator: run not found")
	ErrCheckpointNotFound      = errors.New("orchestrator: checkpoint not found")
	ErrRuntimeRequestNotFound  = errors.New("orchestrator: runtime request not found")
	ErrCommandRejected         = errors.New("orchestrator: command rejected")
	ErrCapabilityUnsupported   = errors.New("orchestrator: provider capability unsupported")
	ErrActiveRunInProgress     = errors.New("orchestrator: active run already in progress")
	ErrInvalidMode             = errors.New("orchestrator: invalid runtime or interaction mode")
	ErrRollbackNotAllowed      = errors.New("orchestrator: rollback not allowed")
	ErrThreadDeleted           = errors.New("orchestrator: thread is deleted")
	ErrThreadArchived          = errors.New("orchestrator: thread is archived, unarchive it to continue")
	ErrEngineClosed            = errors.New("orchestrator: engine is closed")
	ErrPersistence             = errors.New("orchestrator: could not persist engine state")
	ErrStalled                 = errors.New("orchestrator: nothing can finish the remaining work")
	ErrWorkspaceMissing        = errors.New("orchestrator: workspace folder is unreachable")
	ErrInvalidRelocateTarget   = errors.New("orchestrator: invalid relocation target")
	ErrProjectRelocateConflict = errors.New("orchestrator: project relocation conflict")
	ErrSharedCheckoutBusy      = errors.New("orchestrator: shared checkout has an active run")
)

type WorkspaceTargetKind string

const (
	WorkspaceTargetProjectRoot WorkspaceTargetKind = "project_root"
	WorkspaceTargetWorktree    WorkspaceTargetKind = "worktree"
)

type WorkspaceMissingError struct {
	Path      string
	ProjectID domain.ProjectID
	Kind      WorkspaceTargetKind
	Err       error
}

func (e *WorkspaceMissingError) Error() string {
	return fmt.Sprintf("%s: %s", ErrWorkspaceMissing.Error(), e.Detail())
}

func (e *WorkspaceMissingError) Detail() string {
	if e.Kind == WorkspaceTargetWorktree {
		if e.Path != "" {
			return fmt.Sprintf("thread worktree %q is missing or unreachable; restore the worktree or start a new thread", e.Path)
		}
		return "thread worktree is missing or unreachable; restore the worktree or start a new thread"
	}
	relocateHint := "relocate the project with `xocode project relocate`"
	if e.ProjectID != "" {
		relocateHint = fmt.Sprintf("run `xocode project relocate %s <new-path>`", e.ProjectID)
	}
	if e.Path != "" {
		return fmt.Sprintf("%q is missing or unreachable; reconnect the drive or %s", e.Path, relocateHint)
	}
	return fmt.Sprintf("workspace folder is missing or unreachable; reconnect the drive or %s", relocateHint)
}

func (e *WorkspaceMissingError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrWorkspaceMissing}
	}
	return []error{ErrWorkspaceMissing, e.Err}
}

type InvalidRelocateTargetError struct {
	Path   string
	NotDir bool
	Err    error
}

func (e *InvalidRelocateTargetError) Error() string {
	return fmt.Sprintf("%s: %s", ErrInvalidRelocateTarget.Error(), e.Detail())
}

func (e *InvalidRelocateTargetError) Detail() string {
	if e.NotDir {
		return fmt.Sprintf("target path %q is not a directory; provide an existing directory", e.Path)
	}
	if e.Path != "" {
		return fmt.Sprintf("target directory %q does not exist or is unreachable; provide an existing directory", e.Path)
	}
	return "target directory does not exist; provide an existing directory"
}

func (e *InvalidRelocateTargetError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrInvalidRelocateTarget}
	}
	return []error{ErrInvalidRelocateTarget, e.Err}
}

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
