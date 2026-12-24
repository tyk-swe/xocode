package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

func (a *App) RegisterProject(ctx context.Context, path, title string) (domain.Project, bool, error) {
	project, created, err := a.EnsureProject(ctx, path)
	trimmed := strings.TrimSpace(title)
	if err != nil || trimmed == "" || trimmed == project.Title {
		return project, created, err
	}
	updated, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		p.Title = trimmed
		return nil
	})
	if err != nil {
		return domain.Project{}, false, err
	}
	return updated, created, nil
}

func (a *App) ListProjects(ctx context.Context) ([]domain.Project, error) {
	projects, err := a.engine.Projects.ListProjects(ctx)
	return slices.DeleteFunc(projects, func(p domain.Project) bool { return p.Scratch }), err
}

type ThreadFilter struct {
	ProjectID        domain.ProjectID
	ThreadID         domain.ThreadID
	IncludeArchived  bool
	IncludeSubagents bool
}

func (a *App) ListThreads(ctx context.Context, filter ThreadFilter) ([]domain.ThreadShell, error) {
	return a.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{
		ProjectID: filter.ProjectID, ThreadID: filter.ThreadID,
		IncludeArchived: filter.IncludeArchived, IncludeSubagents: filter.IncludeSubagents,
	})
}

func (a *App) GetThread(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return a.engine.Threads.GetThreadProjection(ctx, id)
}

func (a *App) SubscribeAll() *orchestrator.Subscription { return a.engine.SubscribeAll() }

func (a *App) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	return a.registry.Probe(ctx, id)
}

type CreateThreadInput struct {
	References      prompt.References
	Scratch         bool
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

func (a *App) creationProject(ctx context.Context, in CreateThreadInput) (domain.Project, bool, error) {
	if !in.Scratch {
		return a.engine.Projects.GetProject(ctx, in.ProjectID)
	}
	if in.ProjectID != "" || in.Branch != "" || in.BaseRef != "" || in.Worktree != nil && *in.Worktree {
		return domain.Project{}, false, fmt.Errorf("scratch threads cannot specify a project or worktree")
	}
	p, err := a.engine.Projects.Scratch(ctx, a.Config().HomeDir, in.Title)
	return p, err == nil, err
}

func (a *App) CreateThread(ctx context.Context, in CreateThreadInput) (domain.ThreadProjection, error) {
	project, ok, err := a.creationProject(ctx, in)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, in.ProjectID)
	}
	message, err := a.expand(ctx, domain.WorkspaceTarget{ProjectID: project.ID}, in.InitialMessage, in.References)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	resolved, err := a.ResolveProjectSettings(project)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	selection, err := a.resolveSelection(ctx, &project, in.ModelSelection)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	defaults := a.Config().Defaults
	var worktree bool
	if !project.Scratch {
		switch {
		case in.Worktree != nil:
			worktree = *in.Worktree
		case in.Branch != "" || in.BaseRef != "":
			worktree = true
		default:
			worktree = resolved.DefaultUseWorktree.Value
		}
	}
	startFromOrigin := worktree && resolved.DefaultStartFromOrigin.Value
	title := strings.TrimSpace(in.Title)
	id := domain.NewCommandID()
	return Attaching(ctx, a, id, in.AttachmentPaths, func(files []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var initial *domain.InitialMessageInput
		if strings.TrimSpace(message) != "" || len(files) > 0 {
			initial = &domain.InitialMessageInput{Text: message, Attachments: files}
		}
		return a.engine.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID: id, ProjectID: project.ID, Title: cmp.Or(title, choices.Title(in.InitialMessage, in.AttachmentPaths)), GenerateTitle: title == "" || in.GenerateTitle,
			ModelSelection: selection, RuntimeMode: cmp.Or(in.RuntimeMode, defaults.RuntimeMode), InteractionMode: cmp.Or(in.InteractionMode, defaults.InteractionMode),
			Branch: in.Branch, BaseBranch: in.BaseRef, CreateWorktree: worktree, StartFromOrigin: startFromOrigin, RunSetupScripts: true, InitialMessage: initial, CreatedBy: domain.ActorUser, CreationSource: in.Source,
		})
	})
}

type MessageInput struct {
	FreshContext    bool
	References      prompt.References
	ThreadID        domain.ThreadID
	Text            string
	AttachmentPaths []string
	DispatchMode    domain.DispatchModeType
	ModelSelection  *domain.ModelSelection
	Source          domain.CreationSource
}

func (a *App) SendPrompt(ctx context.Context, in MessageInput) (orchestrator.SendMessageResult, error) {
	text, err := a.expand(ctx, domain.WorkspaceTarget{ThreadID: in.ThreadID}, in.Text, in.References)
	if err != nil {
		return orchestrator.SendMessageResult{}, err
	}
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
			BaseCommand: base, FreshContext: in.FreshContext, MessageID: domain.NewMessageID(), Text: text, Attachments: files, ModelSelection: in.ModelSelection,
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
	return a.engine.Checkpoints.RollbackToCheckpoint(
		ctx,
		domain.CheckpointRollbackCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdCheckpointRollback), ScopeID: scope, CheckpointID: cp, RestoreFiles: restore},
		orchestrator.WithRequireWorktree(true),
		orchestrator.WithForceRollback(force),
	)
}

type QueueEdit struct {
	AttachmentEdit  *domain.QueueAttachmentEdit
	ThreadID        domain.ThreadID
	RunID           domain.RunID
	Text            string
	ModelSelection  *domain.ModelSelection
	AttachmentPaths []string
}

func (a *App) EditQueuedRun(ctx context.Context, input QueueEdit) (domain.ThreadProjection, error) {
	base := domain.NewBaseCommand(input.ThreadID, domain.CmdQueuedRunEdit)
	return Attaching(ctx, a, base.CommandID, input.AttachmentPaths, func(added []domain.ChatAttachment) (domain.ThreadProjection, error) {
		return a.Apply(ctx, domain.QueuedRunEditCommand{
			BaseCommand:    base,
			RunID:          input.RunID,
			Text:           input.Text,
			ModelSelection: input.ModelSelection,
			AttachmentEdit: input.AttachmentEdit,
			Attachments:    added,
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
	projects, err := a.engine.Projects.ListProjects(ctx)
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

func (a *App) ChangeInbox(ctx context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error) {
	switch in.Action {
	case domain.CmdThreadReadMark:
		return a.Submit(ctx, domain.ThreadReadMarkCommand{BaseCommand: domain.NewBaseCommand(in.ThreadID, in.Action)})
	case domain.CmdThreadMarkUnread:
		return a.engine.Threads.MarkThreadUnread(ctx, in.ThreadID)
	case domain.CmdThreadSnoozeSet:
		if in.Until == "" {
			return a.engine.Threads.SnoozeThread(ctx, in.ThreadID, nil)
		}
		now := time.Now()
		until, err := time.Parse(time.RFC3339, in.Until)
		if d, e := time.ParseDuration(in.Until); e == nil {
			until, err = now.Add(d).UTC(), nil
		}
		if err != nil || !until.After(now) {
			return domain.CommandReceipt{}, fmt.Errorf("use a future RFC3339 timestamp or positive duration such as 30m")
		}
		return a.engine.Threads.SnoozeThread(ctx, in.ThreadID, &until)
	default:
		return domain.CommandReceipt{}, fmt.Errorf("unknown inbox action %q", in.Action)
	}
}

func (a *App) Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error) {
	return a.engine.Threads.Search(ctx, in)
}
