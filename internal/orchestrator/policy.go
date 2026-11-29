package orchestrator

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

// CommandPolicy encapsulates pure, zero-I/O decision and capability validation rules
// ported from T3 Code's Orchestrator V2 CommandPolicy.
type CommandPolicy struct{}

// ActiveRun returns the latest run on proj that still owns the thread's execution lane
// (preparing, starting, running, or waiting for decoupled post-turn checkpoint capture).
func (CommandPolicy) ActiveRun(proj *domain.ThreadProjection) *domain.Run {
	if proj == nil {
		return nil
	}
	for i := len(proj.Runs) - 1; i >= 0; i-- {
		if domain.IsRunActive(proj.Runs[i].Status) {
			r := proj.Runs[i]
			return &r
		}
	}
	return nil
}

// HasPendingCheckpoint reports whether the thread has a run in RunStatusWaiting (provider turn
// ended, awaiting decoupled post-turn checkpoint capture) or an active rollback request.
func (CommandPolicy) HasPendingCheckpoint(proj *domain.ThreadProjection) bool {
	if proj == nil {
		return false
	}
	if proj.Thread.RollbackRequestID != nil {
		return true
	}
	for i := range proj.Runs {
		if proj.Runs[i].Status == domain.RunStatusWaiting {
			return true
		}
	}
	return false
}

// HasRunningProviderTurn reports whether the run's active attempt has an in-flight ProviderTurn.
func (CommandPolicy) HasRunningProviderTurn(proj *domain.ThreadProjection, run *domain.Run) bool {
	if proj == nil || run == nil || run.ActiveAttemptID == nil {
		return false
	}
	for i := range proj.ProviderTurns {
		pt := &proj.ProviderTurns[i]
		if pt.RunAttemptID != nil && *pt.RunAttemptID == *run.ActiveAttemptID && pt.Status == domain.ProviderTurnRunning {
			return true
		}
	}
	return false
}

// NextQueuedRun returns the earliest unheld queued run ready to be drained next.
func (CommandPolicy) NextQueuedRun(proj *domain.ThreadProjection) *domain.Run {
	if proj == nil {
		return nil
	}
	var best *domain.Run
	for i := range proj.Runs {
		r := &proj.Runs[i]
		if r.Status != domain.RunStatusQueued || r.QueueHeld {
			continue
		}
		if best == nil || domain.CompareQueueOrder(*r, *best) < 0 {
			cp := *r
			best = &cp
		}
	}
	return best
}

// ResolveMessageDispatch purely determines whether an incoming message should start immediately,
// queue behind an active run or pending checkpoint capture, or live-steer the active turn.
func (p CommandPolicy) ResolveMessageDispatch(
	proj *domain.ThreadProjection,
	cmd domain.MessageDispatchCommand,
	caps domain.ProviderCapabilities,
) (domain.DispatchMode, error) {
	if proj == nil {
		return domain.DispatchMode{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.DispatchMode{}, ErrThreadDeleted
	}

	active := p.ActiveRun(proj)
	pendingCheckpoint := p.HasPendingCheckpoint(proj)

	// If rollback is pending, queue follow-up messages behind it.
	if proj.Thread.RollbackRequestID != nil {
		return p.ensureQueuedMode(proj, cmd, caps)
	}

	mustWait := slices.ContainsFunc(proj.Runs, isQueued) ||
		cmd.CreatedBy != domain.ActorUser && queueIsHeld(proj)
	if active == nil && !pendingCheckpoint && (!mustWait || !caps.Turns.SupportsQueuedMessages) {
		if cmd.DispatchMode.Type == domain.DispatchDeferStart {
			return domain.DispatchMode{Type: domain.DispatchDeferStart}, nil
		}
		return domain.DispatchMode{
			Type:              domain.DispatchStartImmediately,
			WorkspaceStrategy: cmd.DispatchMode.WorkspaceStrategy,
		}, nil
	}

	// Explicit queue requested.
	if cmd.ExplicitQueue || cmd.DispatchMode.Type == domain.DispatchQueueAfterActive {
		return p.ensureQueuedMode(proj, cmd, caps)
	}

	wantsRestart := cmd.DispatchMode.Type == domain.DispatchRestartActive || cmd.DeliveryIntent == "restart"
	if wantsRestart || cmd.DispatchMode.Type == domain.DispatchSteerActive || cmd.DeliveryIntent == "steer" {
		if active == nil {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		// Never steer a run whose provider turn already ended and is only waiting on checkpoint capture.
		if active.Status == domain.RunStatusWaiting {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		// Slash maintenance commands cannot be steered mid-turn; queue them.
		if isSlashMaintenanceText(cmd.Text) && len(cmd.Attachments) == 0 {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		if caps.Turns.SupportsActiveSteering && !wantsRestart {
			targetID := active.ID
			if cmd.DispatchMode.TargetRunID != nil && *cmd.DispatchMode.TargetRunID != "" {
				targetID = *cmd.DispatchMode.TargetRunID
			}
			return domain.DispatchMode{
				Type:        domain.DispatchSteerActive,
				TargetRunID: &targetID,
			}, nil
		}
		if !caps.Turns.SteersByRestart() {
			return domain.DispatchMode{}, &PolicyError{
				Err:        ErrCapabilityUnsupported,
				CommandID:  cmd.CommandID,
				ThreadID:   cmd.ThreadID,
				InstanceID: proj.Thread.ProviderInstanceID,
				Capability: "active_steering",
				Detail:     fmt.Sprintf("provider %s cannot steer an active run", proj.Thread.ProviderInstanceID),
			}
		}
		if !p.HasRunningProviderTurn(proj, active) {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		targetID := active.ID
		return domain.DispatchMode{
			Type:        domain.DispatchRestartActive,
			TargetRunID: &targetID,
		}, nil
	}

	// Auto delivery intent while a run is active.
	if cmd.DeliveryIntent == "auto" && active != nil {
		// In preparing/starting/waiting gaps or before turn.started, queue safely.
		if active.Status == domain.RunStatusPreparing ||
			active.Status == domain.RunStatusStarting ||
			active.Status == domain.RunStatusWaiting ||
			!p.HasRunningProviderTurn(proj, active) {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		if caps.Turns.SupportsActiveSteering && !isSlashMaintenanceText(cmd.Text) {
			targetID := active.ID
			return domain.DispatchMode{
				Type:        domain.DispatchSteerActive,
				TargetRunID: &targetID,
			}, nil
		}
		return p.ensureQueuedMode(proj, cmd, caps)
	}

	// Default when a run is active or checkpoint is pending: queue after active.
	return p.ensureQueuedMode(proj, cmd, caps)
}

func (CommandPolicy) ensureQueuedMode(
	proj *domain.ThreadProjection,
	cmd domain.MessageDispatchCommand,
	caps domain.ProviderCapabilities,
) (domain.DispatchMode, error) {
	if !caps.Turns.SupportsQueuedMessages {
		return domain.DispatchMode{}, &PolicyError{
			Err:        ErrCapabilityUnsupported,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Capability: "queued_messages",
			Detail:     fmt.Sprintf("provider %s does not support queued follow-up messages", proj.Thread.ProviderInstanceID),
		}
	}
	return domain.DispatchMode{Type: domain.DispatchQueueAfterActive}, nil
}

// ValidateRuntimeMode ensures mode is recognized AND natively supported by caps.
// V2 Invariant #6: Never emulate missing permission modes by auto-approving requests.
func (CommandPolicy) ValidateRuntimeMode(
	mode domain.RuntimeMode,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !domain.ValidRuntimeMode(mode) {
		return &PolicyError{
			Err:        ErrInvalidMode,
			InstanceID: instanceID,
			Capability: "runtime_mode",
			Detail:     fmt.Sprintf("unknown runtime mode %q", mode),
		}
	}
	if !caps.SupportsRuntimeMode(mode) {
		return &PolicyError{
			Err:        ErrCapabilityUnsupported,
			InstanceID: instanceID,
			Capability: "runtime_mode",
			Detail:     fmt.Sprintf("provider %s does not natively support runtime mode %q", instanceID, mode),
		}
	}
	return nil
}

// ValidateInteractionMode ensures mode is recognized AND supported by caps.
func (CommandPolicy) ValidateInteractionMode(
	mode domain.InteractionMode,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !domain.ValidInteractionMode(mode) {
		return &PolicyError{
			Err:        ErrInvalidMode,
			InstanceID: instanceID,
			Capability: "interaction_mode",
			Detail:     fmt.Sprintf("unknown interaction mode %q", mode),
		}
	}
	if !caps.SupportsInteractionMode(mode) {
		return &PolicyError{
			Err:        ErrCapabilityUnsupported,
			InstanceID: instanceID,
			Capability: "interaction_mode",
			Detail:     fmt.Sprintf("provider %s does not support interaction mode %q", instanceID, mode),
		}
	}
	return nil
}

// ValidateInterrupt checks whether the provider supports interrupting active turns.
func (CommandPolicy) ValidateInterrupt(
	cmd domain.RunInterruptCommand,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !caps.Turns.SupportsInterrupt {
		return &PolicyError{
			Err:        ErrCapabilityUnsupported,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: instanceID,
			Capability: "interrupt",
			Detail:     fmt.Sprintf("provider %s does not support interrupting turns", instanceID),
		}
	}
	return nil
}

// ValidateRollbackEligibility purely validates whether a checkpoint rollback may proceed.
// V2 Invariant #6: Reject BEFORE touching workspace files if provider cannot roll back its conversation.
func (p CommandPolicy) ValidateRollbackEligibility(
	proj *domain.ThreadProjection,
	cmd domain.CheckpointRollbackCommand,
	caps domain.ProviderCapabilities,
) (domain.Checkpoint, error) {
	if proj == nil {
		return domain.Checkpoint{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.Checkpoint{}, ErrThreadDeleted
	}
	if !caps.CanRollbackWithConversation() {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrCapabilityUnsupported,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Capability: "rollback",
			Detail:     fmt.Sprintf("provider %s does not support conversation rollback", proj.Thread.ProviderInstanceID),
		}
	}
	if active := p.ActiveRun(proj); active != nil {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrActiveRunInProgress,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("cannot roll back while run %s is %s", active.ID, active.Status),
		}
	}
	if len(proj.RunningTasks()) > 0 {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrActiveRunInProgress,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     "cannot roll back while a delegated task is running",
		}
	}
	if proj.Thread.RollbackRequestID != nil {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrRollbackNotAllowed,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     "another rollback is already in progress",
		}
	}

	var target *domain.Checkpoint
	for i := range proj.Checkpoints {
		if proj.Checkpoints[i].ID == cmd.CheckpointID {
			cp := proj.Checkpoints[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return domain.Checkpoint{}, fmt.Errorf("%w: %s", ErrCheckpointNotFound, cmd.CheckpointID)
	}
	if cmd.ScopeID != "" && target.ScopeID != "" && target.ScopeID != cmd.ScopeID {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrRollbackNotAllowed,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("checkpoint %s does not belong to scope %s", cmd.CheckpointID, cmd.ScopeID),
		}
	}
	if target.Status == domain.CheckpointStatusStale {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrRollbackNotAllowed,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("checkpoint %s is stale", cmd.CheckpointID),
		}
	}
	if cmd.RestoreFiles && target.Status != domain.CheckpointStatusReady {
		return domain.Checkpoint{}, &PolicyError{
			Err:        ErrRollbackNotAllowed,
			CommandID:  cmd.CommandID,
			ThreadID:   cmd.ThreadID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("checkpoint %s has status %s and cannot restore files", cmd.CheckpointID, target.Status),
		}
	}

	return *target, nil
}

func isSlashMaintenanceText(text string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(text))
	return trimmed == "/compact" || trimmed == "/logout" || trimmed == "/clear"
}
