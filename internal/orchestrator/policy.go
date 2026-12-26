package orchestrator

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type CommandPolicy struct {
	MaxRuntimeMode domain.RuntimeMode
}

func (p CommandPolicy) AllowsRuntimeMode(mode domain.RuntimeMode) bool {
	return p.MaxRuntimeMode == "" || !domain.IsRuntimeModeAbove(mode, p.MaxRuntimeMode)
}

func policyErr(
	err error,
	cmdID domain.CommandID,
	threadID domain.ThreadID,
	instanceID domain.ProviderInstanceID,
	capability string,
	detail string,
) error {
	return &PolicyError{
		Err:        err,
		CommandID:  cmdID,
		ThreadID:   threadID,
		InstanceID: instanceID,
		Capability: capability,
		Detail:     detail,
	}
}

func (CommandPolicy) ActiveRun(proj *domain.ThreadProjection) *domain.Run {
	if proj == nil {
		return nil
	}
	for _, r := range slices.Backward(proj.Runs) {
		if domain.IsRunActive(r.Status) {
			return &r
		}
	}
	return nil
}

func (CommandPolicy) HasPendingCheckpoint(proj *domain.ThreadProjection) bool {
	if proj == nil {
		return false
	}
	return proj.Thread.RollbackRequestID != nil || slices.ContainsFunc(proj.Runs, func(r domain.Run) bool {
		return r.Status == domain.RunStatusWaiting
	})
}

func (CommandPolicy) HasRunningProviderTurn(proj *domain.ThreadProjection, run *domain.Run) bool {
	if proj == nil || run == nil || run.ActiveAttemptID == nil {
		return false
	}
	return slices.ContainsFunc(proj.ProviderTurns, func(pt domain.ProviderTurn) bool {
		return pt.RunAttemptID != nil && *pt.RunAttemptID == *run.ActiveAttemptID && pt.Status == domain.ProviderTurnRunning
	})
}

func (CommandPolicy) NextQueuedRun(proj *domain.ThreadProjection) *domain.Run {
	if proj == nil {
		return nil
	}
	for _, run := range proj.Runs {
		if isQueuedContinuation(run) && !run.QueueHeld {
			return &run
		}
	}
	queued := proj.QueuedPrompts()
	for _, run := range queued {
		if !run.QueueHeld && !run.GoalContinuation {
			return &run
		}
	}
	for _, run := range queued {
		if !run.QueueHeld {
			return &run
		}
	}
	return nil
}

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
	if proj.Thread.RollbackRequestID != nil {
		return p.ensureQueuedMode(proj, cmd, caps)
	}

	active := p.ActiveRun(proj)
	if active == nil && proj.AwaitsWorktree() {
		return p.ensureQueuedMode(proj, cmd, caps)
	}
	pendingCheckpoint := p.HasPendingCheckpoint(proj)
	hasUnheldQueued := slices.ContainsFunc(proj.Runs, func(run domain.Run) bool { return isQueued(run) && !isHeld(run) })
	mustWait := hasUnheldQueued ||
		(cmd.UsageLimitRetryOf == "" && slices.ContainsFunc(proj.Runs, isQueued)) ||
		cmd.CreatedBy != domain.ActorUser && cmd.UsageLimitRetryOf == "" && queueIsHeld(proj)
	if active == nil && !pendingCheckpoint && (!mustWait || !caps.Turns.SupportsQueuedMessages) {
		if cmd.DispatchMode.Type == domain.DispatchDeferStart {
			return domain.DispatchMode{Type: domain.DispatchDeferStart}, nil
		}
		return domain.DispatchMode{
			Type:              domain.DispatchStartImmediately,
			WorkspaceStrategy: cmd.DispatchMode.WorkspaceStrategy,
		}, nil
	}

	command := len(cmd.Attachments) == 0 && domain.IsSlashCommand(cmd.Text)
	compacting := active != nil && proj.CompactsContext(*active)
	if command || compacting ||
		cmd.ExplicitQueue || cmd.DispatchMode.Type == domain.DispatchQueueAfterActive || cmd.OutputSchema != nil || cmd.FreshContext {
		return p.ensureQueuedMode(proj, cmd, caps)
	}

	wantsRestart := cmd.DispatchMode.Type == domain.DispatchRestartActive || cmd.DeliveryIntent == "restart"
	if wantsRestart || cmd.DispatchMode.Type == domain.DispatchSteerActive || cmd.DeliveryIntent == "steer" {
		if active == nil || active.Status == domain.RunStatusWaiting || active.Status == domain.RunStatusPreparing || interruptRequested(proj, active.ID) {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		if caps.Turns.SupportsActiveSteering && !wantsRestart {
			targetID := active.ID
			if cmd.DispatchMode.TargetRunID != nil && *cmd.DispatchMode.TargetRunID != "" {
				targetID = *cmd.DispatchMode.TargetRunID
			}
			return domain.DispatchMode{Type: domain.DispatchSteerActive, TargetRunID: &targetID}, nil
		}
		if !caps.Turns.SteersByRestart() {
			return domain.DispatchMode{}, policyErr(
				ErrCapabilityUnsupported, cmd.CommandID, cmd.ThreadID, proj.Thread.ProviderInstanceID,
				"active_steering", fmt.Sprintf("provider %s cannot steer an active run", proj.Thread.ProviderInstanceID),
			)
		}
		if !p.HasRunningProviderTurn(proj, active) {
			return p.ensureQueuedMode(proj, cmd, caps)
		}
		targetID := active.ID
		return domain.DispatchMode{Type: domain.DispatchRestartActive, TargetRunID: &targetID}, nil
	}

	if cmd.DeliveryIntent == "auto" && active != nil &&
		active.Status != domain.RunStatusPreparing &&
		active.Status != domain.RunStatusStarting &&
		active.Status != domain.RunStatusWaiting &&
		!interruptRequested(proj, active.ID) &&
		!hasImplicitQueuedFromSameSender(proj, cmd) &&
		p.HasRunningProviderTurn(proj, active) &&
		caps.Turns.SupportsActiveSteering {
		targetID := active.ID
		return domain.DispatchMode{Type: domain.DispatchSteerActive, TargetRunID: &targetID}, nil
	}

	return p.ensureQueuedMode(proj, cmd, caps)
}

func hasImplicitQueuedFromSameSender(proj *domain.ThreadProjection, cmd domain.MessageDispatchCommand) bool {
	if proj == nil {
		return false
	}
	sender := cmp.Or(cmd.CreatedBy, domain.ActorUser)
	for _, run := range proj.Runs {
		if !isQueued(run) || run.QueueHeld || run.ExplicitQueue || run.IsContinuation() {
			continue
		}
		msg := findMessage(proj, run.UserMessageID)
		if msg == nil {
			continue
		}
		if cmp.Or(msg.CreatedBy, domain.ActorUser) != sender {
			continue
		}
		if sameThreadPtr(msg.SenderThreadID, cmd.SenderThreadID) {
			return true
		}
	}
	return false
}

func sameThreadPtr(a, b *domain.ThreadID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (CommandPolicy) ensureQueuedMode(
	proj *domain.ThreadProjection,
	cmd domain.MessageDispatchCommand,
	caps domain.ProviderCapabilities,
) (domain.DispatchMode, error) {
	if !caps.Turns.SupportsQueuedMessages {
		return domain.DispatchMode{}, policyErr(
			ErrCapabilityUnsupported, cmd.CommandID, cmd.ThreadID, proj.Thread.ProviderInstanceID,
			"queued_messages", fmt.Sprintf("provider %s does not support queued follow-up messages", proj.Thread.ProviderInstanceID),
		)
	}
	return domain.DispatchMode{Type: domain.DispatchQueueAfterActive}, nil
}

func (p CommandPolicy) ValidateRuntimeMode(
	mode domain.RuntimeMode,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !domain.ValidRuntimeMode(mode) {
		return policyErr(ErrInvalidMode, "", "", instanceID, "runtime_mode", fmt.Sprintf("unknown runtime mode %q", mode))
	}
	if !p.AllowsRuntimeMode(mode) {
		return policyErr(
			config.ErrPolicyViolation, "", "", instanceID, "runtime_mode",
			fmt.Sprintf("runtime mode %q exceeds managed policy ceiling %q (max_runtime_mode)", domain.RuntimeModeInfoFor(mode).Label, domain.RuntimeModeInfoFor(p.MaxRuntimeMode).Label),
		)
	}
	if !caps.SupportsRuntimeMode(mode) {
		return policyErr(ErrCapabilityUnsupported, "", "", instanceID, "runtime_mode", fmt.Sprintf("provider %s does not natively support runtime mode %q, choose a supported permission mode first", instanceID, domain.RuntimeModeInfoFor(mode).Label))
	}
	return nil
}

func (CommandPolicy) ValidateInteractionMode(
	mode domain.InteractionMode,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !domain.ValidInteractionMode(mode) {
		return policyErr(ErrInvalidMode, "", "", instanceID, "interaction_mode", fmt.Sprintf("unknown interaction mode %q", mode))
	}
	if !caps.SupportsInteractionMode(mode) {
		return policyErr(ErrCapabilityUnsupported, "", "", instanceID, "interaction_mode", fmt.Sprintf("provider %s does not support interaction mode %q, choose a supported interaction mode first", instanceID, domain.InteractionModeInfoFor(mode).Label))
	}
	return nil
}

func (p CommandPolicy) ValidateModes(
	runtimeMode domain.RuntimeMode,
	interactionMode domain.InteractionMode,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if err := p.ValidateRuntimeMode(runtimeMode, instanceID, caps); err != nil {
		return err
	}
	return p.ValidateInteractionMode(interactionMode, instanceID, caps)
}

func (CommandPolicy) ValidateInterrupt(
	cmd domain.RunInterruptCommand,
	instanceID domain.ProviderInstanceID,
	caps domain.ProviderCapabilities,
) error {
	if !caps.Turns.SupportsInterrupt {
		return policyErr(ErrCapabilityUnsupported, cmd.CommandID, cmd.ThreadID, instanceID, "interrupt", fmt.Sprintf("provider %s does not support interrupting turns", instanceID))
	}
	return nil
}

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
	inst := proj.Thread.ProviderInstanceID
	fail := func(err error, cap, detail string) (domain.Checkpoint, error) {
		return domain.Checkpoint{}, policyErr(err, cmd.CommandID, cmd.ThreadID, inst, cap, detail)
	}
	if !cmd.RestoreFiles && !cmd.ShouldRestoreConversation() {
		return fail(ErrRollbackNotAllowed, "", "rollback must restore files, conversation, or both")
	}
	if cmd.ShouldRestoreConversation() && !caps.CanRollbackWithConversation() {
		return fail(ErrCapabilityUnsupported, "rollback", fmt.Sprintf("provider %s does not support conversation rollback", inst))
	}
	if active := p.ActiveRun(proj); active != nil {
		return fail(ErrActiveRunInProgress, "", fmt.Sprintf("cannot roll back while run %s is %s", active.ID, active.Status))
	}
	if len(proj.RunningSubagents()) > 0 {
		return fail(ErrActiveRunInProgress, "", "cannot roll back while a subagent is running")
	}
	if proj.Thread.RollbackRequestID != nil {
		return fail(ErrRollbackNotAllowed, "", "another rollback is already in progress")
	}

	target := findCheckpoint(proj, cmd.CheckpointID)
	if target == nil {
		return domain.Checkpoint{}, fmt.Errorf("%w: %s", ErrCheckpointNotFound, cmd.CheckpointID)
	}
	if cmd.ScopeID != "" && target.ScopeID != "" && target.ScopeID != cmd.ScopeID {
		return fail(ErrRollbackNotAllowed, "", fmt.Sprintf("checkpoint %s does not belong to scope %s", cmd.CheckpointID, cmd.ScopeID))
	}
	if target.Status == domain.CheckpointStatusStale {
		return fail(ErrRollbackNotAllowed, "", fmt.Sprintf("checkpoint %s is stale", cmd.CheckpointID))
	}
	if cmd.RestoreFiles && target.Status != domain.CheckpointStatusReady {
		return fail(ErrRollbackNotAllowed, "", fmt.Sprintf("checkpoint %s has status %s and cannot restore files", cmd.CheckpointID, target.Status))
	}
	return *target, nil
}

func (p CommandPolicy) ValidateRedoEligibility(
	proj *domain.ThreadProjection,
	cmd domain.CheckpointRedoCommand,
) (domain.RollbackRedoSnapshot, error) {
	if proj == nil {
		return domain.RollbackRedoSnapshot{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return domain.RollbackRedoSnapshot{}, ErrThreadDeleted
	}
	inst := proj.Thread.ProviderInstanceID
	fail := func(err error, detail string) (domain.RollbackRedoSnapshot, error) {
		return domain.RollbackRedoSnapshot{}, policyErr(err, cmd.CommandID, cmd.ThreadID, inst, "", detail)
	}
	if active := p.ActiveRun(proj); active != nil {
		return fail(ErrActiveRunInProgress, fmt.Sprintf("cannot redo while run %s is %s", active.ID, active.Status))
	}
	if len(proj.RunningSubagents()) > 0 {
		return fail(ErrActiveRunInProgress, "cannot redo while a subagent is running")
	}
	if proj.Thread.RollbackRequestID != nil {
		return fail(ErrRollbackNotAllowed, "another rollback or redo is already in progress")
	}
	if proj.Thread.RollbackRedo == nil {
		return fail(ErrRollbackNotAllowed, "no rollback available to redo")
	}
	if proj.Thread.RollbackRedo.RestoredFiles && proj.Thread.RollbackRedo.RedoRef == "" {
		return fail(ErrRollbackNotAllowed, "redo snapshot has no file ref to restore")
	}
	return *proj.Thread.RollbackRedo, nil
}
