package app

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

// TUIBackend implements internal/tui.Backend on top of the embedded App runtime.
type TUIBackend struct {
	app *App
}

var _ tui.Backend = (*TUIBackend)(nil)

// NewTUIBackend creates a tui.Backend bridged to app.
func NewTUIBackend(app *App) *TUIBackend {
	return &TUIBackend{app: app}
}

func (b *TUIBackend) LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error) {
	seq, err := b.app.store.Events().LatestSequence(ctx, "")
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	projects, err := b.app.engine.ListProjects(ctx)
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	allShells, err := b.app.engine.ListThreadShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return domain.ShellSnapshot{}, err
	}

	var active, archived []domain.ThreadShell
	for _, s := range allShells {
		if s.ArchivedAt != nil {
			archived = append(archived, s)
		} else {
			active = append(active, s)
		}
	}

	return domain.ShellSnapshot{
		SnapshotSequence: seq,
		Projects:         projects,
		Threads:          active,
		ArchivedThreads:  archived,
	}, nil
}

func (b *TUIBackend) GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	proj, ok, err := b.app.engine.GetThreadProjection(ctx, threadID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
	}
	return proj, nil
}

func (b *TUIBackend) CreateThread(ctx context.Context, input tui.CreateThreadInput) (domain.ThreadProjection, error) {
	var projRef *domain.Project
	if input.ProjectID != "" {
		if p, ok, err := b.app.engine.GetProject(ctx, input.ProjectID); err == nil && ok {
			projRef = &p
		}
	}

	modelSel := input.ModelSelection
	if modelSel.InstanceID == "" {
		resolved, err := b.app.ResolveModelSelection(projRef, "", modelSel.Model)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		resolved.Options = mergeModelOptions(resolved.Options, modelSel.Options)
		modelSel = resolved
	} else if modelSel.Model == "" {
		resolved, err := b.app.ResolveModelSelection(projRef, modelSel.InstanceID, "")
		if err == nil {
			resolved.Options = mergeModelOptions(resolved.Options, modelSel.Options)
			modelSel = resolved
		}
	} else {
		modelSel.Options = applyDefaultModelOptions(modelSel.Options, b.app.cfg.Defaults)
	}

	runtimeMode := input.RuntimeMode
	if runtimeMode == "" {
		runtimeMode = b.app.cfg.Defaults.RuntimeMode
	}
	interactionMode := input.InteractionMode
	if interactionMode == "" {
		interactionMode = b.app.cfg.Defaults.InteractionMode
	}

	var initMsg *domain.InitialMessageInput
	if strings.TrimSpace(input.InitialMessage) != "" || len(input.AttachmentPaths) > 0 {
		initMsg = &domain.InitialMessageInput{
			MessageID: domain.NewMessageID(),
			Text:      input.InitialMessage,
		}
	}

	commandID := domain.NewCommandID()
	return Attaching(ctx, b.app, commandID, input.AttachmentPaths, func(attachments []domain.ChatAttachment) (domain.ThreadProjection, error) {
		if initMsg != nil {
			initMsg.Attachments = attachments
		}
		return b.app.engine.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID:       commandID,
			ProjectID:       input.ProjectID,
			Title:           input.Title,
			ModelSelection:  modelSel,
			RuntimeMode:     runtimeMode,
			InteractionMode: interactionMode,
			Branch:          input.Branch,
			BaseBranch:      input.BaseRef,
			CreateWorktree:  input.UseWorktree,
			CreatedBy:       domain.ActorUser,
			CreationSource:  domain.CreationSourceTUI,
			InitialMessage:  initMsg,
		})
	})
}

func (b *TUIBackend) RenameThread(ctx context.Context, threadID domain.ThreadID, title string) (domain.ThreadProjection, error) {
	return b.app.RenameThread(ctx, orchestrator.RenameThreadInput{
		CommandID: domain.NewCommandID(),
		ThreadID:  threadID,
		Title:     title,
	})
}

func (b *TUIBackend) SetThreadPinned(ctx context.Context, threadID domain.ThreadID, pinned bool) (domain.ThreadProjection, error) {
	return b.app.SetThreadPinned(ctx, orchestrator.SetThreadPinnedInput{
		CommandID: domain.NewCommandID(),
		ThreadID:  threadID,
		Pinned:    pinned,
	})
}

func (b *TUIBackend) SetThreadSettled(ctx context.Context, threadID domain.ThreadID, settled bool) (domain.ThreadProjection, error) {
	return b.app.SetThreadSettled(ctx, orchestrator.SetThreadSettledInput{
		CommandID: domain.NewCommandID(),
		ThreadID:  threadID,
		Settled:   settled,
	})
}

func (b *TUIBackend) MarkThreadRead(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return b.app.MarkThreadRead(ctx, threadID)
}

func (b *TUIBackend) ArchiveThread(ctx context.Context, threadID domain.ThreadID) error {
	_, err := b.app.engine.ArchiveThread(ctx, domain.ThreadArchiveCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadArchive,
		},
	})
	return err
}

func (b *TUIBackend) UnarchiveThread(ctx context.Context, threadID domain.ThreadID) error {
	_, err := b.app.engine.UnarchiveThread(ctx, domain.ThreadUnarchiveCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadUnarchive,
		},
	})
	return err
}

func (b *TUIBackend) DeleteThread(ctx context.Context, threadID domain.ThreadID) error {
	_, err := b.app.engine.DeleteThread(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadDelete,
		},
	})
	return err
}

func (b *TUIBackend) ForkThread(ctx context.Context, input tui.ForkThreadInput) (domain.ThreadProjection, error) {
	sourcePoint := input.SourcePoint
	if sourcePoint.Type == "" {
		sourcePoint.Type = "latest_stable"
	}
	res, err := b.app.engine.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  input.SourceThreadID,
			Type:      domain.CmdThreadFork,
		},
		SourceThreadID: input.SourceThreadID,
		TargetThreadID: domain.NewThreadID(),
		SourcePoint:    sourcePoint,
		Title:          input.Title,
		ModelSelection: input.ModelSelection,
		CreatedBy:      domain.ActorUser,
		CreationSource: domain.CreationSourceTUI,
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	return res.Projection, nil
}

func (b *TUIBackend) MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error) {
	res, err := b.app.engine.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  forkID,
			Type:      domain.CmdThreadMergeBack,
		},
	})
	return res.Projection, err
}

func (b *TUIBackend) SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	if selection.Model == "" && selection.InstanceID != "" {
		if resolved, err := b.app.ResolveModelSelection(nil, selection.InstanceID, ""); err == nil {
			resolved.Options = mergeModelOptions(resolved.Options, selection.Options)
			selection = resolved
		}
	}
	_, err := b.app.engine.SwitchProvider(ctx, domain.ProviderSwitchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdProviderSwitch,
		},
		ModelSelection: selection,
	})
	return err
}

func (b *TUIBackend) SetModelSelection(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	ms := selection
	_, err := b.app.engine.UpdateRuntimePolicy(ctx, orchestrator.UpdateRuntimePolicyInput{
		CommandID:      domain.NewCommandID(),
		ThreadID:       threadID,
		ModelSelection: &ms,
	})
	return err
}

func (b *TUIBackend) SetRuntimeMode(ctx context.Context, threadID domain.ThreadID, mode domain.RuntimeMode) error {
	m := mode
	_, err := b.app.engine.UpdateRuntimePolicy(ctx, orchestrator.UpdateRuntimePolicyInput{
		CommandID:   domain.NewCommandID(),
		ThreadID:    threadID,
		RuntimeMode: &m,
	})
	return err
}

func (b *TUIBackend) SetInteractionMode(ctx context.Context, threadID domain.ThreadID, mode domain.InteractionMode) error {
	m := mode
	_, err := b.app.engine.UpdateRuntimePolicy(ctx, orchestrator.UpdateRuntimePolicyInput{
		CommandID:       domain.NewCommandID(),
		ThreadID:        threadID,
		InteractionMode: &m,
	})
	return err
}

func (b *TUIBackend) SendMessage(ctx context.Context, input tui.SendMessageInput) error {
	modeType := input.DispatchMode
	if modeType == "" {
		modeType = domain.DispatchStartImmediately
	}
	explicitQueue := modeType == domain.DispatchQueueAfterActive
	deliveryIntent := "auto"
	if modeType == domain.DispatchSteerActive {
		deliveryIntent = "steer"
	}
	commandID := domain.NewCommandID()
	_, err := Attaching(ctx, b.app, commandID, input.AttachmentPaths, func(attachments []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
		return b.app.engine.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: commandID,
				ThreadID:  input.ThreadID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:      domain.NewMessageID(),
			Text:           input.Text,
			Attachments:    attachments,
			DispatchMode:   domain.DispatchMode{Type: modeType},
			DeliveryIntent: deliveryIntent,
			ExplicitQueue:  explicitQueue,
			CreatedBy:      domain.ActorUser,
			CreationSource: domain.CreationSourceTUI,
		})
	})
	return err
}

func (b *TUIBackend) CancelQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error) {
	return b.app.CancelQueuedRun(ctx, CancelQueuedRunInput{
		CommandID: domain.NewCommandID(),
		ThreadID:  threadID,
		RunID:     runID,
	})
}

func (b *TUIBackend) EditQueuedRun(ctx context.Context, input tui.EditQueuedRunInput) (domain.ThreadProjection, error) {
	commandID := domain.NewCommandID()
	return Attaching(ctx, b.app, commandID, input.AttachmentPaths, func(added []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var attachments []domain.ChatAttachment
		if len(added) > 0 {
			existing, err := b.app.queuedAttachments(ctx, input.ThreadID, input.RunID)
			if err != nil {
				return domain.ThreadProjection{}, err
			}
			attachments = append(existing, added...)
		}
		return b.app.EditQueuedRun(ctx, EditQueuedRunInput{
			CommandID:      commandID,
			ThreadID:       input.ThreadID,
			RunID:          input.RunID,
			Text:           input.Text,
			ModelSelection: input.ModelSelection,
			Attachments:    attachments,
		})
	})
}

func (b *TUIBackend) PromoteQueuedRunToSteer(ctx context.Context, threadID domain.ThreadID, queuedRunID domain.RunID, targetRunID domain.RunID) (domain.ThreadProjection, error) {
	return b.app.PromoteQueuedRunToSteer(ctx, PromoteQueuedRunToSteerInput{
		CommandID:   domain.NewCommandID(),
		ThreadID:    threadID,
		QueuedRunID: queuedRunID,
		TargetRunID: targetRunID,
	})
}

func (b *TUIBackend) ResumeQueue(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return b.app.ResumeQueue(ctx, threadID)
}

func (b *TUIBackend) StartQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error) {
	return b.app.StartQueuedRun(ctx, threadID, runID)
}

func (b *TUIBackend) MoveQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, before *domain.RunID) (domain.ThreadProjection, error) {
	return b.app.MoveQueuedRun(ctx, threadID, runID, before)
}

func (b *TUIBackend) InterruptRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, reason string) error {
	_, err := b.app.engine.InterruptTurn(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdRunInterrupt,
		},
		RunID:  runID,
		Reason: reason,
	})
	return err
}

func (b *TUIBackend) StopThread(ctx context.Context, threadID domain.ThreadID, reason string) error {
	_, err := b.app.engine.StopThread(ctx, domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadStop,
		},
		Reason:             reason,
		StopDelegatedTasks: true,
	})
	return err
}

func (b *TUIBackend) RespondRuntimeRequest(ctx context.Context, input tui.RespondRuntimeRequestInput) error {
	_, err := b.app.engine.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  input.ThreadID,
			Type:      domain.CmdRuntimeRequestRespond,
		},
		RequestID: input.RequestID,
		Decision:  input.Decision,
		Feedback:  input.Feedback,
		Answers:   input.Answers,
	})
	return err
}

func (b *TUIBackend) DismissRuntimeRequest(ctx context.Context, threadID domain.ThreadID, requestID domain.RuntimeRequestID) error {
	cancelDecision := domain.ApprovalCancel
	_, err := b.app.engine.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdRuntimeRequestRespond,
		},
		RequestID: requestID,
		Decision:  &cancelDecision,
		Feedback:  "Dismissed by user",
	})
	return err
}

func (b *TUIBackend) ListCheckpoints(ctx context.Context, threadID domain.ThreadID) ([]domain.Checkpoint, error) {
	proj, err := b.GetThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return append([]domain.Checkpoint(nil), proj.Checkpoints...), nil
}

func (b *TUIBackend) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID) (*checkpoint.DiffResult, error) {
	proj, err := b.GetThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	var target *domain.Checkpoint
	for i := range proj.Checkpoints {
		if proj.Checkpoints[i].ID == checkpointID {
			cp := proj.Checkpoints[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: %s", orchestrator.ErrCheckpointNotFound, checkpointID)
	}
	fromOrd := target.OrdinalWithinScope - 1
	if fromOrd < 0 {
		fromOrd = 0
	}
	return b.app.engine.DiffCheckpoint(ctx, threadID, fromOrd, target.OrdinalWithinScope)
}

func (b *TUIBackend) DiffThread(ctx context.Context, threadID domain.ThreadID) (*checkpoint.DiffResult, error) {
	return b.app.engine.DiffThread(ctx, threadID)
}

func (b *TUIBackend) RollbackCheckpoint(ctx context.Context, input tui.RollbackCheckpointInput) error {
	_, err := b.app.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  input.ThreadID,
			Type:      domain.CmdCheckpointRollback,
		},
		ScopeID:      input.ScopeID,
		CheckpointID: input.CheckpointID,
		RestoreFiles: input.RestoreFiles,
	})
	return err
}

func (b *TUIBackend) InspectWorkspaceGit(ctx context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error) {
	return b.app.InspectWorkspaceGit(ctx, workdir)
}

func (b *TUIBackend) UncommittedDiff(ctx context.Context, workdir string) (checkpoint.DiffResult, error) {
	return b.app.UncommittedDiff(ctx, workdir)
}

func (b *TUIBackend) BranchDiff(ctx context.Context, workdir, baseRef string) (checkpoint.DiffResult, error) {
	return b.app.BranchDiff(ctx, workdir, baseRef)
}

func (b *TUIBackend) RecentCommits(ctx context.Context, workdir string, limit int) ([]checkpoint.GitCommitSummary, error) {
	return b.app.RecentCommits(ctx, workdir, limit)
}

func (b *TUIBackend) CommitDiff(ctx context.Context, workdir, sha string) (checkpoint.DiffResult, error) {
	return b.app.CommitDiff(ctx, workdir, sha)
}

func (b *TUIBackend) ListBranches(ctx context.Context, workdir string) ([]string, error) {
	return b.app.ListBranches(ctx, workdir)
}

func (b *TUIBackend) ListProviders(ctx context.Context) ([]provider.ProbeResult, error) {
	return b.app.ProbeProviders(ctx), nil
}

func (b *TUIBackend) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	return b.app.DiscoverProviderModels(ctx)
}

func (b *TUIBackend) DefaultConfig() config.Config {
	return b.app.DefaultConfig()
}

func (b *TUIBackend) ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowOverview, error) {
	runs, err := b.app.workflows.ListRuns(ctx, store.WorkflowRunFilter{
		ProjectID: projectID,
	})
	if err != nil {
		return nil, err
	}
	overviews := make([]tui.WorkflowOverview, 0, len(runs))
	for _, run := range runs {
		detail, ok, err := b.app.workflows.GetRun(ctx, run.ID)
		if err != nil || !ok {
			overviews = append(overviews, tui.WorkflowOverview{Run: run})
			continue
		}
		overviews = append(overviews, tui.WorkflowOverview{
			Run:   detail.Run,
			Steps: detail.Steps,
			Asks:  detail.Asks,
		})
	}
	return overviews, nil
}

func (b *TUIBackend) AnswerWorkflowAsk(ctx context.Context, input tui.AnswerWorkflowAskInput) error {
	_, err := b.app.workflows.AnswerAsk(ctx, input.RunID, input.AskID, workflow.AskAnswer{
		Choice: input.Choice,
		Reason: input.Reason,
	})
	return err
}

func (b *TUIBackend) ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error {
	_, err := b.app.workflows.Resume(ctx, runID)
	return err
}

func (b *TUIBackend) Subscribe(ctx context.Context) (<-chan tui.Event, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	subCtx, cancel := context.WithCancel(ctx)
	orchSub := b.app.engine.SubscribeAll()
	wfCh, wfUnsub := b.app.workflows.Subscribe(64)
	out := make(chan tui.Event, 128)

	var once sync.Once
	done := make(chan struct{})
	unsub := func() {
		once.Do(func() {
			cancel()
			orchSub.Close()
			wfUnsub()
			<-done
		})
	}

	go func() {
		defer close(done)
		defer close(out)

		orchCh := orchSub.Events()
		for orchCh != nil || wfCh != nil {
			select {
			case <-subCtx.Done():
				return
			case live, ok := <-orchCh:
				if !ok {
					orchCh = nil
					continue
				}
				ev := b.convertLiveEvent(live)
				select {
				case out <- ev:
				case <-subCtx.Done():
					return
				default:
					// Drop if UI consumer is momentarily saturated.
				}
			case wfEv, ok := <-wfCh:
				if !ok {
					wfCh = nil
					continue
				}
				overview := tui.WorkflowOverview{Run: wfEv.Run}
				if detail, found, err := b.app.workflows.GetRun(subCtx, wfEv.Run.ID); err == nil && found {
					overview.Run = detail.Run
					overview.Steps = detail.Steps
					overview.Asks = detail.Asks
				}
				ev := tui.Event{
					Type:     tui.EventWorkflowUpdated,
					Workflow: &overview,
				}
				select {
				case out <- ev:
				case <-subCtx.Done():
					return
				default:
				}
			}
		}
	}()

	return out, unsub, nil
}

func (b *TUIBackend) convertLiveEvent(live orchestrator.LiveEvent) tui.Event {
	if live.Event.Event.Type == domain.EventThreadDeleted {
		return tui.Event{
			Type:     tui.EventThreadDeleted,
			ThreadID: live.ThreadID,
		}
	}
	ev := tui.Event{
		Type:     tui.EventThreadUpdated,
		ThreadID: live.ThreadID,
	}
	if live.Projection != nil {
		cp := orchestrator.CloneProjection(*live.Projection)
		shell := domain.BuildThreadShell(cp)
		ev.Projection = &cp
		ev.Shell = &shell
	}
	return ev
}
