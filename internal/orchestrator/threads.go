package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

type Threads struct {
	*commandExecutor
	health   context.Context
	registry *provider.Registry
	sessions *SessionManager
	pacer    *delegationPacer
	textGen  TitleTextGenerator
}

type CreateThreadInput struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	ProjectID       domain.ProjectID
	Title           string
	GenerateTitle   bool
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Branch          string
	WorktreePath    string
	RepoWorktrees   []domain.ThreadRepoWorktree
	AdditionalDirs  []string
	CreateWorktree  bool
	BaseBranch      string
	StartFromOrigin bool
	RunSetupScripts bool
	Lineage         *domain.ThreadLineage
	ForkedFrom      *domain.ThreadForkOrigin
	WorkflowOrigin  *domain.ThreadWorkflowOrigin
	CreatedBy       domain.Actor
	CreationSource  domain.CreationSource
	InitialMessage  *domain.InitialMessageInput
}

func (e *Threads) WaitForCondition(
	ctx context.Context,
	threadID domain.ThreadID,
	pred func(domain.ThreadProjection) bool,
) (domain.ThreadProjection, error) {
	sub := e.sink.subscribe(threadID, committedProjections)
	defer sub.Close()

	checkPersisted := func() (domain.ThreadProjection, bool, error) {
		proj, found, err := e.GetThreadProjection(ctx, threadID)
		switch {
		case err != nil || !found:
			return domain.ThreadProjection{}, false, err
		case pred(proj):
			return proj, true, nil
		case proj.Thread.DeletedAt != nil:
			return proj, true, ErrThreadDeleted
		}
		return domain.ThreadProjection{}, false, nil
	}
	if proj, done, err := checkPersisted(); done || err != nil {
		return proj, err
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return domain.ThreadProjection{}, ctx.Err()
		case <-e.health.Done():
			return domain.ThreadProjection{}, context.Cause(e.health)
		case live, ok := <-sub.Events():
			if !ok {
				return domain.ThreadProjection{}, ErrEngineClosed
			}
			if live.Projection != nil {
				if pred(*live.Projection) {
					return *live.Projection, nil
				}
				continue
			}
			if proj, done, err := checkPersisted(); done {
				return proj, err
			}
		case <-ticker.C:
			if proj, done, err := checkPersisted(); done {
				return proj, err
			}
		}
	}
}

func (e *Threads) ListThreadShells(ctx context.Context, filter store.ThreadListFilter) ([]domain.ThreadShell, error) {
	return e.store.Projections().ListShells(ctx, filter)
}

func (e *Threads) GetThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return e.store.Projections().Get(ctx, threadID)
}

func (e *Threads) GetThreadProjections(ctx context.Context, threadIDs []domain.ThreadID) (map[domain.ThreadID]domain.ThreadProjection, error) {
	return e.store.Projections().GetMany(ctx, threadIDs)
}

func (e *Threads) RebuildThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	events, err := e.store.Events().Read(ctx, store.EventQuery{ThreadID: threadID})
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	if len(events) == 0 {
		return domain.ThreadProjection{}, false, nil
	}
	proj, err := RebuildProjectionFromEvents(events)
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	return proj, true, nil
}

func (e *Threads) CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error) {
	res, err := e.createThread(ctx, input)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if res.duplicate {
		return e.requireThread(ctx, domain.ThreadID(res.receipt.AggregateID))
	}
	return res.value, nil
}

func (e *Threads) createThread(ctx context.Context, input CreateThreadInput) (execution[domain.ThreadProjection], error) {
	cmdID := cmp.Or(input.CommandID, domain.NewCommandID())
	threadID := cmp.Or(input.ThreadID, domain.ThreadID(deterministicPrefixedID("thr", cmdID, "", "create")))
	scope := commandScope{BaseCommand: domain.BaseCommand{CommandID: cmdID, ThreadID: threadID, Type: domain.CmdThreadCreate}, create: threadID, generated: input.ThreadID == ""}
	return execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.ThreadProjection, error) {
		if input.InitialMessage != nil {
			if err := domain.CheckAttachmentLimits(input.InitialMessage.Attachments); err != nil {
				return domain.ThreadProjection{}, policyErr(ErrCommandRejected, cmdID, input.ThreadID, "", "", err.Error())
			}
		}

		project, found, err := e.store.Projects().Get(ctx, input.ProjectID, false)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		if !found {
			return domain.ThreadProjection{}, fmt.Errorf("%w: %s", ErrProjectNotFound, input.ProjectID)
		}

		modelSel := input.ModelSelection
		if modelSel.InstanceID == "" && project.DefaultModelSelection != nil {
			modelSel = *project.DefaultModelSelection
		}
		adapter, err := e.registry.MustGet(modelSel.InstanceID)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		modes := domain.StartedModes{
			RuntimeMode:     cmp.Or(input.RuntimeMode, domain.DefaultRuntimeMode),
			InteractionMode: cmp.Or(input.InteractionMode, domain.DefaultInteractionMode),
		}
		if err := e.policy.ValidateModes(modes.RuntimeMode, modes.InteractionMode, modelSel.InstanceID, adapter.Capabilities()); err != nil {
			return domain.ThreadProjection{}, err
		}
		if input.InitialMessage != nil {
			if err := ValidateOutputRequest(input.InitialMessage.Text, input.InitialMessage.OutputSchema, adapter.Capabilities()); err != nil {
				return domain.ThreadProjection{}, err
			}
		}
		normalizedAdditionalDirs, err := NormalizeAdditionalDirs(input.AdditionalDirs, project.WorkspaceRoot)
		if err != nil {
			return domain.ThreadProjection{}, policyErr(ErrCommandRejected, cmdID, input.ThreadID, "", "", err.Error())
		}
		workspace, preparation, err := launchWorkspace(ctx, e.worktreeCache, project, threadID, input)
		if err != nil {
			return domain.ThreadProjection{}, err
		}

		state.workspace = workspace
		createIn := input
		createIn.AdditionalDirs = normalizedAdditionalDirs
		return e.policy.DecideThreadCreate(state.target, createIn, modelSel, modes, workspace, preparation)
	})
}

func (p CommandPolicy) DecideThreadCreate(change *threadChange, input CreateThreadInput, modelSel domain.ModelSelection, modes domain.StartedModes, workspace threadWorkspace, preparation *domain.RunPreparation) (domain.ThreadProjection, error) {
	threadID, cmdID, now := change.proj.Thread.ID, change.cmdID, change.now
	initial := input.InitialMessage
	lineage := domain.ThreadLineage{RootThreadID: threadID}
	if input.Lineage != nil {
		lineage = *input.Lineage
		lineage.RootThreadID = cmp.Or(lineage.RootThreadID, threadID)
	}

	thread := domain.AppThread{
		ID:                 threadID,
		ProjectID:          input.ProjectID,
		Title:              cmp.Or(strings.TrimSpace(input.Title), "New Thread"),
		GenerateTitle:      input.GenerateTitle,
		ProviderInstanceID: modelSel.InstanceID,
		ModelSelection:     modelSel,
		RuntimeMode:        modes.RuntimeMode,
		InteractionMode:    modes.InteractionMode,
		Branch:             workspace.branch,
		WorktreePath:       workspace.worktreePath,
		WorktreeOwned:      workspace.owned,
		RepoWorktrees:      slices.Clone(workspace.repoWorktrees),
		AdditionalDirs:     slices.Clone(input.AdditionalDirs),
		Lineage:            lineage,
		ForkedFrom:         input.ForkedFrom,
		WorkflowOrigin:     input.WorkflowOrigin,
		CreatedBy:          cmp.Or(input.CreatedBy, domain.ActorUser),
		CreationSource:     cmp.Or(input.CreationSource, domain.CreationSourceCLI),
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	change.proj.Thread.ProviderInstanceID = modelSel.InstanceID
	if err := change.emit(domain.EventThreadCreated, thread, nil, nil); err != nil {
		return domain.ThreadProjection{}, err
	}

	switch {
	case startsRun(initial):
		if _, err := p.startRun(change, cmdID, queuedMessage{
			message: domain.ConversationMessage{
				ID:             cmp.Or(initial.MessageID, domain.MessageID(change.id("msg"))),
				Text:           initial.Text,
				Attachments:    initial.Attachments,
				CreatedBy:      thread.CreatedBy,
				CreationSource: thread.CreationSource,
			},
			model:        thread.ModelSelection,
			outputSchema: initial.OutputSchema,
			preparation:  preparation,
		}); err != nil {
			return domain.ThreadProjection{}, err
		}
	case preparation != nil && preparation.RunSetup:
		change.addEffect(cmdID, domain.OutboxEffectRequest{Type: domain.EffectWorkspacePrepare})
	}

	return *change.proj, nil
}

func (e *Threads) updateThreadMetadata(ctx context.Context, cmd domain.ThreadMetadataUpdateCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadMetadataUpdate, func(change *threadChange) error {
		if cmd.Branch != nil {
			nextBranch := strings.TrimSpace(*cmd.Branch)
			if nextBranch != "" && nextBranch != change.proj.Thread.Branch {
				cwd := strings.TrimSpace(change.proj.Thread.WorktreePath)
				if cwd == "" && change.proj.Thread.ProjectID != "" {
					if project, found, err := e.store.Projects().Get(ctx, change.proj.Thread.ProjectID, true); err != nil {
						return err
					} else if found {
						cwd = strings.TrimSpace(project.WorkspaceRoot)
					}
				}
				if err := assertCheckoutIdle(ctx, e.store, cwd, cmd.ThreadID); err != nil {
					return err
				}
			}
		}
		return e.policy.DecideThreadMetadataUpdate(change, cmd)
	})
}

func (e *Threads) updateThreadTags(ctx context.Context, cmd domain.ThreadTagsUpdateCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadTagsUpdate, func(change *threadChange) error {
		return e.policy.DecideThreadTagsUpdate(change, cmd)
	})
}

func (p CommandPolicy) DecideThreadTagsUpdate(change *threadChange, cmd domain.ThreadTagsUpdateCommand) error {
	normalized, err := domain.NormalizeThreadTags(cmd.Tags)
	if err != nil {
		return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", err.Error())
	}
	return change.emit(domain.EventThreadTagsUpdated, ThreadTagsUpdatedPayload{Tags: normalized}, nil, nil)
}

func (e *Threads) setAdditionalDirs(ctx context.Context, cmd domain.ThreadAdditionalDirsSetCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadAdditionalDirsSet, func(change *threadChange) error {
		baseDir := change.proj.Thread.WorktreePath
		if baseDir == "" {
			if project, found, err := e.store.Projects().Get(ctx, change.proj.Thread.ProjectID, false); err == nil && found {
				baseDir = project.WorkspaceRoot
			}
		}
		normalized, err := NormalizeAdditionalDirs(cmd.AdditionalDirs, baseDir)
		if err != nil {
			return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", err.Error())
		}
		return e.policy.DecideThreadAdditionalDirsSet(change, normalized)
	})
}

func (p CommandPolicy) DecideThreadAdditionalDirsSet(change *threadChange, dirs []string) error {
	return change.emit(domain.EventThreadAdditionalDirsUpdated, ThreadAdditionalDirsUpdatedPayload{
		AdditionalDirs: slices.Clone(dirs),
	}, nil, nil)
}

func (p CommandPolicy) DecideThreadMetadataUpdate(change *threadChange, cmd domain.ThreadMetadataUpdateCommand) error {
	var title *string
	if cmd.Title != nil {
		trimmed := strings.TrimSpace(*cmd.Title)
		if trimmed == "" {
			return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", "thread title must not be empty")
		}
		title = &trimmed
	}

	if cmd.Tags != nil {
		normalized, err := domain.NormalizeThreadTags(cmd.Tags)
		if err != nil {
			return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", err.Error())
		}
		if err := change.emit(domain.EventThreadTagsUpdated, ThreadTagsUpdatedPayload{Tags: normalized}, nil, nil); err != nil {
			return err
		}
		if title == nil && cmd.Branch == nil && cmd.WorktreePath == nil {
			return nil
		}
	}
	if err := change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
		Title:        title,
		Branch:       cmd.Branch,
		WorktreePath: cmd.WorktreePath,
	}, nil, nil); err != nil {
		return err
	}
	if cmd.WorktreePath != nil {
		return p.maybeStartGoalContinuation(change)
	}
	return nil
}

func (e *Threads) archiveThread(ctx context.Context, cmd domain.ThreadArchiveCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadArchive, func(change *threadChange) error {

		return e.policy.DecideThreadArchive(change, cmd)
	})
}

func (p CommandPolicy) DecideThreadArchive(change *threadChange, cmd domain.ThreadArchiveCommand) error {
	if busy := busyReason(change.proj); busy != "" {
		return policyErr(ErrActiveRunInProgress, change.cmdID, cmd.ThreadID, "", "", "cannot archive the thread while "+busy)
	}
	if err := p.pauseGoalOnDisruption(change, "Thread archived.", "Goal paused because the thread was archived."); err != nil {
		return err
	}
	if err := cancelQueuedRuns(change, change.cmdID, everyRun); err != nil {
		return err
	}
	for _, req := range slices.Clone(change.proj.RuntimeRequests) {
		if req.Status != domain.RuntimeRequestPending {
			continue
		}
		if err := cancelRequest(change, req, "Thread archived"); err != nil {
			return err
		}
	}
	if err := change.emit(domain.EventThreadArchived, ThreadArchivedPayload{ArchivedAt: change.now}, nil, nil); err != nil {
		return err
	}
	change.invalidateCompaction = true
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach})
	return nil
}

func (e *Threads) restartThreadSession(ctx context.Context, cmd domain.ThreadSessionRestartCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadSessionRestart, func(change *threadChange) error {
		_, live := e.sessions.GetByThread(cmd.ThreadID)
		if err := e.policy.DecideThreadSessionRestart(change, cmd, live); err != nil {
			return err
		}
		e.sessions.InvalidateTools(cmd.ThreadID)
		return nil
	})
}

func (p CommandPolicy) DecideThreadSessionRestart(change *threadChange, cmd domain.ThreadSessionRestartCommand, live bool) error {
	if change.proj.Thread.ArchivedAt != nil {
		return ErrThreadArchived
	}
	busy := busyReason(change.proj)
	if busy == "" && slices.ContainsFunc(change.proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) {
		busy = "a request is waiting for a response"
	}
	if busy != "" {
		return policyErr(ErrActiveRunInProgress, change.cmdID, cmd.ThreadID, "", "", "cannot restart the agent session while "+busy)
	}
	if live {
		change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Restarted by user"})
	}
	return nil
}

func (e *Threads) unarchiveThread(ctx context.Context, cmd domain.ThreadUnarchiveCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadUnarchive, func(change *threadChange) error {

		return e.policy.DecideThreadUnarchive(change, cmd)
	})
}

func (p CommandPolicy) DecideThreadUnarchive(change *threadChange, cmd domain.ThreadUnarchiveCommand) error {
	return change.emit(domain.EventThreadUnarchived, map[string]any{}, nil, nil)
}

func (e *Threads) deleteThread(ctx context.Context, cmd domain.ThreadDeleteCommand) (domain.CommandReceipt, error) {
	receipt, err := e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadDelete, func(change *threadChange) error {
		return e.policy.DecideThreadDelete(change, cmd)
	})
	if err == nil {
		e.pacer.ReleaseThread(cmd.ThreadID)
	}
	return receipt, err
}

func (p CommandPolicy) DecideThreadDelete(change *threadChange, cmd domain.ThreadDeleteCommand) error {
	if cmd.OnlyIfUnused && len(change.proj.Runs) > 0 {
		return fmt.Errorf("%w: thread has runs", ErrCommandRejected)
	}
	if err := cancelQueuedRuns(change, change.cmdID, everyRun); err != nil {
		return err
	}
	for _, run := range slices.Clone(change.proj.Runs) {
		if !domain.IsRunActive(run.Status) {
			continue
		}
		if err := settleRun(change, run.ID, runOutcome{status: domain.RunStatusInterrupted, reason: "Thread deleted"}); err != nil {
			return err
		}
	}
	if err := endNativeSubagents(change, func(domain.Subagent) bool { return true }, domain.SubagentStatusCancelled); err != nil {
		return err
	}
	if _, err := settleWork(change, workSettlement{
		status: domain.RunStatusInterrupted,
		reason: "Thread deleted",
		covers: func(*domain.RunID) bool { return true },
	}); err != nil {
		return err
	}
	if change.proj.Thread.RollbackRequestID != nil {
		if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
			RequestID: *change.proj.Thread.RollbackRequestID,
			Message:   "Thread deleted",
		}, nil, nil); err != nil {
			return err
		}
	}
	if err := change.emit(domain.EventThreadDeleted, ThreadDeletedPayload{DeletedAt: change.now}, nil, nil); err != nil {
		return err
	}
	change.invalidateCompaction = true
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectDelegatedTasksStop, Reason: "Parent thread deleted"})
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Thread deleted"})
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectThreadContentPurge})
	if change.proj.Thread.WorktreeOwned && (strings.TrimSpace(change.proj.Thread.WorktreePath) != "" || len(change.proj.Thread.RepoWorktrees) > 0) {
		change.addEffect(change.cmdID, domain.OutboxEffectRequest{
			Type:          domain.EffectWorktreeCleanup,
			WorktreePath:  change.proj.Thread.WorktreePath,
			RepoWorktrees: slices.Clone(change.proj.Thread.RepoWorktrees),
		})
	}
	all := domain.RunID("")
	change.cancelStart = &all
	return nil
}

func (e *Threads) SetThreadPendingSettle(ctx context.Context, threadID domain.ThreadID, pending bool) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadPendingSettleSet, func(change *threadChange) error {
		return change.emit(domain.EventThreadPendingSettleUpdated, ThreadPendingSettleUpdatedPayload{
			PendingSettle: pending,
		}, nil, nil)
	})
}

func (e *Threads) SnoozeThread(ctx context.Context, threadID domain.ThreadID, until *time.Time) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadSnoozeSet, func(change *threadChange) error {
		return change.emit(domain.EventThreadSnoozedUpdated, ThreadSnoozedUpdatedPayload{
			SnoozedUntil: until,
		}, nil, nil)
	})
}

func (e *Threads) MarkThreadUnread(ctx context.Context, threadID domain.ThreadID) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadMarkUnread, func(change *threadChange) error {
		return change.emit(domain.EventThreadUnreadMarked, struct{}{}, nil, nil)
	})
}

func (e *Threads) SetThreadToolOverrides(ctx context.Context, threadID domain.ThreadID, overrides *domain.ThreadToolOverrides) (domain.CommandReceipt, error) {
	receipt, err := e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadToolOverridesSet, func(change *threadChange) error {
		return change.emit(domain.EventThreadToolOverridesUpdated, ThreadToolOverridesUpdatedPayload{
			ToolOverrides: overrides,
		}, nil, nil)
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if e.sessions != nil {
		e.sessions.InvalidateTools(threadID)
	}
	return receipt, nil
}

func (e *Threads) SyncThreadBranch(ctx context.Context, threadID domain.ThreadID, worktreePath, from, to string) error {
	_, err := e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadBranchSync, func(change *threadChange) error {
		thread := change.proj.Thread
		if thread.DeletedAt != nil || thread.WorktreePath != worktreePath || thread.Branch != from {
			return nil
		}
		return change.emit(domain.EventThreadBranchSynced, ThreadBranchSyncedPayload{Branch: to}, nil, nil)
	})
	return err
}

type ThreadWaitOptions struct {
	ThreadID                  domain.ThreadID
	RunID                     domain.RunID
	Timeout                   time.Duration
	UntilDelegatedWorkSettled bool
	UntilOutput               bool
}

type ThreadWaitResult struct {
	ThreadID        domain.ThreadID
	RunID           *domain.RunID
	Status          string
	TimedOut        bool
	ResultRun       *domain.Run
	Output          *domain.RunOutput
	OutputRequested bool
}

func waitTarget(proj domain.ThreadProjection, id domain.RunID) *domain.Run {
	if id == "" {
		for _, run := range slices.Backward(proj.Runs) {
			if run.Started() || isQueued(run) && !run.QueueHeld {
				return &run
			}
		}
		return nil
	}
	run := findRun(&proj, id)
	if run != nil && run.Status == domain.RunStatusCancelled && !run.Started() {
		if owner, found := runOfMessage(proj, run.UserMessageID); found {
			return &owner
		}
	}
	return run
}

func (e *Threads) WaitForThread(ctx context.Context, opts ThreadWaitOptions) (ThreadWaitResult, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 45*time.Second {
		timeout = 45 * time.Second
	}
	sub := e.sink.subscribe(opts.ThreadID, wakeOnly)
	defer sub.Close()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	check := func() (ThreadWaitResult, bool, error) {
		proj, ok, err := e.GetThreadProjection(ctx, opts.ThreadID)
		if err != nil {
			return ThreadWaitResult{}, false, err
		}
		if !ok || proj.Thread.DeletedAt != nil {
			return ThreadWaitResult{}, false, ErrThreadNotFound
		}
		target := waitTarget(proj, opts.RunID)
		if target == nil && opts.RunID != "" {
			return ThreadWaitResult{}, false, fmt.Errorf("%w: run %s not found", ErrCommandRejected, opts.RunID)
		}
		if target == nil {
			return ThreadWaitResult{ThreadID: opts.ThreadID, Status: "idle"}, true, nil
		}
		id := target.ID
		res := ThreadWaitResult{
			ThreadID: opts.ThreadID, RunID: &id, Status: string(target.Status),
			Output: target.Output, OutputRequested: target.OutputSchema != nil,
		}
		if !domain.IsRunTerminal(target.Status) {
			return res, opts.UntilOutput && target.Output != nil && !opts.UntilDelegatedWorkSettled, nil
		}
		if opts.UntilDelegatedWorkSettled {
			if proj.AwaitsDelegatedWork(*target) || len(proj.Thread.BackgroundWaits) > 0 {
				return res, false, nil
			}
			res.ResultRun = target
			if completed := proj.TaskResultRunsAfter(*target); len(completed) > 0 {
				res.ResultRun = &completed[len(completed)-1]
			}
		}
		return res, true, nil
	}

	for {
		res, done, err := check()
		if err != nil {
			return ThreadWaitResult{}, err
		}
		if done {
			return res, nil
		}
		select {
		case <-e.health.Done():
			return ThreadWaitResult{}, context.Cause(e.health)
		case <-ctx.Done():
			return ThreadWaitResult{}, ctx.Err()
		case <-timer.C:
			res.TimedOut = true
			return res, nil
		case _, ok := <-sub.Events():
			if !ok {
				res.TimedOut = true
				return res, nil
			}
		}
	}
}
