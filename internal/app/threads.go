package app

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

func (a *App) RegisterProject(ctx context.Context, path, title string) (domain.Project, bool, error) {
	if a.IsReader() {
		return domain.Project{}, false, ErrHomeInUse
	}
	project, created, err := a.EnsureProject(ctx, path)
	trimmed := strings.TrimSpace(title)
	if err != nil || trimmed == "" || trimmed == project.Title {
		return project, created, err
	}
	project.Title = trimmed
	if err := a.engine.Projects.UpdateProject(ctx, project); err != nil {
		return domain.Project{}, false, err
	}
	updated, found, err := a.engine.Projects.GetProject(ctx, project.ID)
	if err == nil && !found {
		return domain.Project{}, false, orchestrator.ErrProjectNotFound
	}
	return updated, created, err
}

func (a *App) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return a.engine.Projects.ListProjects(ctx)
}

type ThreadFilter struct {
	ProjectID        domain.ProjectID
	IncludeArchived  bool
	IncludeSubagents bool
}

func (a *App) ListThreads(ctx context.Context, filter ThreadFilter) ([]domain.ThreadShell, error) {
	return a.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: filter.ProjectID, IncludeArchived: filter.IncludeArchived, IncludeSubagents: filter.IncludeSubagents})
}

func (a *App) GetThread(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return a.engine.Threads.GetThreadProjection(ctx, id)
}

func (a *App) SubscribeAll() *orchestrator.Subscription { return a.engine.SubscribeAll() }
func (a *App) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	return a.registry.Probe(ctx, id)
}

type CreateThreadInput struct {
	ProjectID       domain.ProjectID
	Title           string
	GenerateTitle   bool
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Worktree        *bool
	Branch, BaseRef string
	InitialMessage  string
	AttachmentPaths []string
	Source          domain.CreationSource
}

func (a *App) CreateThread(ctx context.Context, in CreateThreadInput) (domain.ThreadProjection, error) {
	if a.IsReader() {
		return domain.ThreadProjection{}, ErrHomeInUse
	}
	project, ok, err := a.engine.Projects.GetProject(ctx, in.ProjectID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, in.ProjectID)
	}
	selection, err := a.resolveSelection(ctx, &project, in.ModelSelection)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	defaults := a.Config().Defaults
	worktree := choices.Worktree(defaults.UseWorktree, project.DefaultUseWorktree || in.Branch != "" || in.BaseRef != "", in.Worktree)
	title := strings.TrimSpace(in.Title)
	id := domain.NewCommandID()
	return Attaching(ctx, a, id, in.AttachmentPaths, func(files []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var initial *domain.InitialMessageInput
		if strings.TrimSpace(in.InitialMessage) != "" || len(files) > 0 {
			initial = &domain.InitialMessageInput{Text: in.InitialMessage, Attachments: files}
		}
		return a.engine.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID: id, ProjectID: project.ID, Title: cmp.Or(title, choices.Title(in.InitialMessage, in.AttachmentPaths)), GenerateTitle: title == "" || in.GenerateTitle,
			ModelSelection: selection, RuntimeMode: cmp.Or(in.RuntimeMode, defaults.RuntimeMode), InteractionMode: cmp.Or(in.InteractionMode, defaults.InteractionMode),
			Branch: in.Branch, BaseBranch: in.BaseRef, CreateWorktree: worktree, RunSetupScripts: true, InitialMessage: initial, CreatedBy: domain.ActorUser, CreationSource: in.Source,
		})
	})
}

type MessageInput struct {
	ThreadID        domain.ThreadID
	Text            string
	AttachmentPaths []string
	DispatchMode    domain.DispatchModeType
	ModelSelection  *domain.ModelSelection
	Source          domain.CreationSource
}

func (a *App) SendPrompt(ctx context.Context, in MessageInput) (orchestrator.SendMessageResult, error) {
	mode := in.DispatchMode
	if mode == "" && a.Config().Defaults.FollowUpBehavior == config.FollowUpBehaviorQueue {
		mode = domain.DispatchQueueAfterActive
	}
	delivery := domain.DeliveryFor(mode)
	base := domain.NewBaseCommand(in.ThreadID, domain.CmdMessageDispatch)
	return Attaching(ctx, a, base.CommandID, in.AttachmentPaths, func(files []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
		if in.ModelSelection != nil {
			if _, err := a.Submit(ctx, choices.SelectModel(in.ThreadID, *in.ModelSelection)); err != nil {
				return orchestrator.SendMessageResult{}, err
			}
		}
		return a.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: base, MessageID: domain.NewMessageID(), Text: in.Text, Attachments: files, ModelSelection: in.ModelSelection,
			DispatchMode: delivery.DispatchMode, DeliveryIntent: delivery.DeliveryIntent, ExplicitQueue: delivery.ExplicitQueue,
			CreatedBy: domain.ActorUser, CreationSource: in.Source,
		})
	})
}

func (a *App) threadSelection(ctx context.Context, id domain.ThreadID, explicit domain.ModelSelection) (domain.ModelSelection, error) {
	proj, err := a.loadThreadProjection(ctx, id)
	if err != nil {
		return domain.ModelSelection{}, err
	}
	project, _, err := a.engine.Projects.GetProject(ctx, proj.Thread.ProjectID)
	if err != nil {
		return domain.ModelSelection{}, err
	}
	explicit.InstanceID = cmp.Or(explicit.InstanceID, proj.Thread.ProviderInstanceID)
	return a.resolveSelection(ctx, &project, explicit)
}

func (a *App) SwitchProvider(ctx context.Context, id domain.ThreadID, explicit domain.ModelSelection) (orchestrator.SwitchProviderResult, domain.ModelSelection, error) {
	if a.IsReader() {
		return orchestrator.SwitchProviderResult{}, domain.ModelSelection{}, ErrHomeInUse
	}
	selection, err := a.threadSelection(ctx, id, explicit)
	if err != nil {
		return orchestrator.SwitchProviderResult{}, domain.ModelSelection{}, err
	}
	res, err := a.engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdProviderSwitch), ModelSelection: selection})
	return res, selection, err
}

type ForkInput struct {
	SourceThreadID domain.ThreadID
	SourcePoint    domain.ThreadForkSourcePoint
	Title          string
	ModelSelection *domain.ModelSelection
	Source         domain.CreationSource
}

func (a *App) ForkThread(ctx context.Context, input ForkInput) (orchestrator.ForkThreadResult, error) {
	if a.IsReader() {
		return orchestrator.ForkThreadResult{}, ErrHomeInUse
	}
	point := input.SourcePoint
	point.Type = cmp.Or(point.Type, "latest_stable")
	cmd := domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(input.SourceThreadID, domain.CmdThreadFork),
		SourceThreadID: input.SourceThreadID,
		SourcePoint:    point,
		Title:          strings.TrimSpace(input.Title),
		CreatedBy:      domain.ActorUser,
		CreationSource: input.Source,
	}
	if input.ModelSelection != nil {
		selected, err := a.threadSelection(ctx, input.SourceThreadID, *input.ModelSelection)
		if err != nil {
			return orchestrator.ForkThreadResult{}, err
		}
		cmd.ModelSelection = &selected
	}
	return a.engine.Transfers.ForkThread(ctx, cmd)
}

func (a *App) MergeBackThread(ctx context.Context, id domain.ThreadID, runID *domain.RunID) (orchestrator.MergeBackResult, error) {
	if a.IsReader() {
		return orchestrator.MergeBackResult{}, ErrHomeInUse
	}
	return a.engine.Transfers.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
		BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadMergeBack),
		SourceRunID: runID,
	})
}

func (a *App) DiffCheckpoint(ctx context.Context, id domain.ThreadID, cp domain.CheckpointID, full bool, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	return a.engine.Checkpoints.DiffCheckpoint(ctx, id, cp, full, opts...)
}

func (a *App) DiffThread(ctx context.Context, id domain.ThreadID, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	return a.engine.Checkpoints.DiffThread(ctx, id, opts...)
}

func (a *App) RollbackCheckpoint(ctx context.Context, id domain.ThreadID, scope domain.CheckpointScopeID, cp domain.CheckpointID, restore, force bool) (domain.CommandReceipt, error) {
	if a.IsReader() {
		return domain.CommandReceipt{}, ErrHomeInUse
	}
	return a.engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdCheckpointRollback), ScopeID: scope, CheckpointID: cp, RestoreFiles: restore}, orchestrator.WithForceRollback(force))
}

type QueueEdit struct {
	ThreadID        domain.ThreadID
	RunID           domain.RunID
	Text            string
	ModelSelection  *domain.ModelSelection
	AttachmentPaths []string
}

func (a *App) EditQueuedRun(ctx context.Context, input QueueEdit) (domain.ThreadProjection, error) {
	base := domain.NewBaseCommand(input.ThreadID, domain.CmdQueuedRunEdit)
	return Attaching(ctx, a, base.CommandID, input.AttachmentPaths, func(added []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var attachments []domain.ChatAttachment
		if len(added) > 0 {
			existing, err := a.queuedAttachments(ctx, input.ThreadID, input.RunID)
			if err != nil {
				return domain.ThreadProjection{}, err
			}
			attachments = append(existing, added...)
		}
		return a.Apply(ctx, domain.QueuedRunEditCommand{
			BaseCommand:    base,
			RunID:          input.RunID,
			Text:           input.Text,
			ModelSelection: input.ModelSelection,
			Attachments:    attachments,
		})
	})
}

func (a *App) Apply(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	if _, err := a.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if _, deleted := cmd.(domain.ThreadDeleteCommand); deleted {
		return domain.ThreadProjection{}, nil
	}
	return a.loadThreadProjection(ctx, cmd.GetThreadID())
}

func (a *App) DeleteThread(ctx context.Context, id domain.ThreadID, force bool) (domain.CommandReceipt, error) {
	if a.IsReader() {
		return domain.CommandReceipt{}, ErrHomeInUse
	}
	if force {
		if _, err := a.Submit(ctx, domain.ThreadStopCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadStop), StopDelegatedTasks: true, Reason: "deleted with --force"}); err != nil {
			return domain.CommandReceipt{}, err
		}
	}
	return a.Submit(ctx, choices.DeleteThread(id))
}

func (a *App) LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error) {
	seq, err := a.store.Events().LatestSequence(ctx, "")
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	projects, err := a.ListProjects(ctx)
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	allShells, err := a.ListThreads(ctx, ThreadFilter{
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

func (a *App) RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	cmd := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadTitleRegenerate)}
	if _, err := a.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if err := a.engine.WaitForCommandEffects(ctx, cmd.CommandID); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error) {
	return a.store.Favorites().List(ctx)
}

func (a *App) SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	if err := a.store.Favorites().Set(ctx, ref, favorite); err != nil {
		return nil, err
	}
	return a.store.Favorites().List(ctx)
}
