package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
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

const tuiSubscribeBuffer = 128

type TUIBackend struct {
	app           *App
	subscribeSize int
}

var _ tui.Backend = (*TUIBackend)(nil)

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

func (b *TUIBackend) AddProject(ctx context.Context, path string) (domain.Project, error) {
	proj, _, err := b.app.EnsureProject(ctx, path)
	return proj, err
}

func (b *TUIBackend) GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return b.app.loadThreadProjection(ctx, threadID)
}

func (b *TUIBackend) CreateThread(ctx context.Context, input tui.CreateThreadInput) (domain.ThreadProjection, error) {
	var projRef *domain.Project
	if input.ProjectID != "" {
		if p, ok, err := b.app.engine.GetProject(ctx, input.ProjectID); err == nil && ok {
			projRef = &p
		}
	}

	defaults := b.app.Config().Defaults
	modelSel := input.ModelSelection
	switch {
	case modelSel.InstanceID == "":
		resolved, err := b.app.ResolveModelSelection(projRef, "", modelSel.Model)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		resolved.Options = mergeModelOptions(resolved.Options, modelSel.Options)
		modelSel = resolved
	case modelSel.Model == "":
		if resolved, err := b.app.ResolveModelSelection(projRef, modelSel.InstanceID, ""); err == nil {
			resolved.Options = mergeModelOptions(resolved.Options, modelSel.Options)
			modelSel = resolved
		}
	default:
		modelSel.Options = applyDefaultModelOptions(modelSel.Options, defaults)
	}

	runtimeMode := cmp.Or(input.RuntimeMode, defaults.RuntimeMode)
	interactionMode := cmp.Or(input.InteractionMode, defaults.InteractionMode)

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
			GenerateTitle:   input.GenerateTitle,
			ModelSelection:  modelSel,
			RuntimeMode:     runtimeMode,
			InteractionMode: interactionMode,
			Branch:          input.Branch,
			BaseBranch:      input.BaseRef,
			CreateWorktree:  input.UseWorktree,
			RunSetupScripts: true,
			CreatedBy:       domain.ActorUser,
			CreationSource:  domain.CreationSourceTUI,
			InitialMessage:  initMsg,
		})
	})
}

func (b *TUIBackend) MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	return b.app.MoveThread(ctx, threadID, direction)
}

func (b *TUIBackend) Dispatch(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	if _, err := b.app.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if _, deleted := cmd.(domain.ThreadDeleteCommand); deleted {
		return domain.ThreadProjection{}, nil
	}
	return b.app.loadThreadProjection(ctx, cmd.GetThreadID())
}

func (b *TUIBackend) RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	cmd := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadTitleRegenerate)}
	if _, err := b.app.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if err := b.app.engine.WaitForCommandEffects(ctx, cmd.CommandID); err != nil {
		return domain.ThreadProjection{}, err
	}
	return b.app.loadThreadProjection(ctx, threadID)
}

func (b *TUIBackend) ForkThread(ctx context.Context, input tui.ForkThreadInput) (domain.ThreadProjection, error) {
	sourcePoint := input.SourcePoint
	sourcePoint.Type = cmp.Or(sourcePoint.Type, "latest_stable")
	res, err := b.app.engine.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(input.SourceThreadID, domain.CmdThreadFork),
		SourceThreadID: input.SourceThreadID,
		TargetThreadID: domain.NewThreadID(),
		SourcePoint:    sourcePoint,
		Title:          input.Title,
		ModelSelection: input.ModelSelection,
		CreatedBy:      domain.ActorUser,
		CreationSource: domain.CreationSourceTUI,
	})
	return res.Projection, err
}

func (b *TUIBackend) MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error) {
	res, err := b.app.engine.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
		BaseCommand: domain.NewBaseCommand(forkID, domain.CmdThreadMergeBack),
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
		BaseCommand:    domain.NewBaseCommand(threadID, domain.CmdProviderSwitch),
		ModelSelection: selection,
	})
	return err
}

func (b *TUIBackend) SendMessage(ctx context.Context, input tui.SendMessageInput) error {
	delivery := domain.DeliveryFor(cmp.Or(input.DispatchMode, domain.DispatchStartImmediately))
	base := domain.NewBaseCommand(input.ThreadID, domain.CmdMessageDispatch)
	_, err := Attaching(ctx, b.app, base.CommandID, input.AttachmentPaths, func(attachments []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
		return b.app.engine.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:    base,
			MessageID:      domain.NewMessageID(),
			Text:           input.Text,
			Attachments:    attachments,
			DispatchMode:   delivery.DispatchMode,
			DeliveryIntent: delivery.DeliveryIntent,
			ExplicitQueue:  delivery.ExplicitQueue,
			CreatedBy:      domain.ActorUser,
			CreationSource: domain.CreationSourceTUI,
		})
	})
	return err
}

func (b *TUIBackend) EditQueuedRun(ctx context.Context, input tui.EditQueuedRunInput) (domain.ThreadProjection, error) {
	base := domain.NewBaseCommand(input.ThreadID, domain.CmdQueuedRunEdit)
	return Attaching(ctx, b.app, base.CommandID, input.AttachmentPaths, func(added []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var attachments []domain.ChatAttachment
		if len(added) > 0 {
			existing, err := b.app.queuedAttachments(ctx, input.ThreadID, input.RunID)
			if err != nil {
				return domain.ThreadProjection{}, err
			}
			attachments = append(existing, added...)
		}
		return b.Dispatch(ctx, domain.QueuedRunEditCommand{
			BaseCommand:    base,
			RunID:          input.RunID,
			Text:           input.Text,
			ModelSelection: input.ModelSelection,
			Attachments:    attachments,
		})
	})
}

func (b *TUIBackend) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID) (*checkpoint.DiffResult, error) {
	return b.app.engine.DiffCheckpoint(ctx, threadID, checkpointID, false)
}

func (b *TUIBackend) DiffThread(ctx context.Context, threadID domain.ThreadID) (*checkpoint.DiffResult, error) {
	return b.app.engine.DiffThread(ctx, threadID)
}

func (b *TUIBackend) RollbackCheckpoint(ctx context.Context, input tui.RollbackCheckpointInput) error {
	_, err := b.app.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.NewBaseCommand(input.ThreadID, domain.CmdCheckpointRollback),
		ScopeID:      input.ScopeID,
		CheckpointID: input.CheckpointID,
		RestoreFiles: input.RestoreFiles,
	}, orchestrator.WithForceRollback(input.Force))
	return err
}

func (b *TUIBackend) ListProviders(ctx context.Context) ([]provider.ProbeResult, error) {
	return b.app.ProbeProviders(ctx), nil
}

func (b *TUIBackend) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	return b.app.DiscoverProviderModels(ctx)
}

func (b *TUIBackend) DefaultConfig() config.Config {
	return b.app.Config()
}

func (b *TUIBackend) ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error) {
	return b.app.store.Favorites().List(ctx)
}

func (b *TUIBackend) SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	if err := b.app.store.Favorites().Set(ctx, ref, favorite); err != nil {
		return nil, err
	}
	return b.app.store.Favorites().List(ctx)
}

func (b *TUIBackend) ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowOverview, error) {
	runs, err := b.app.workflows.ListRuns(ctx, store.WorkflowRunFilter{
		ProjectID: projectID,
	})
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return []tui.WorkflowOverview{}, nil
	}
	pendingAsks, err := b.app.workflows.ListOpenAsks(ctx, "")
	if err != nil {
		return nil, err
	}
	asksByRun := make(map[domain.WorkflowRunID][]domain.WorkflowAsk, len(pendingAsks))
	for _, ask := range pendingAsks {
		asksByRun[ask.WorkflowRunID] = append(asksByRun[ask.WorkflowRunID], ask)
	}
	wfStore := b.app.store.Workflows()
	overviews := make([]tui.WorkflowOverview, 0, len(runs))
	for _, run := range runs {
		steps, err := wfStore.ListSteps(ctx, run.ID)
		if err != nil {
			steps = nil
		}
		overviews = append(overviews, tui.WorkflowOverview{
			Run:   run,
			Steps: steps,
			Asks:  asksByRun[run.ID],
		})
	}
	return overviews, nil
}

func (b *TUIBackend) ListWorkflowDefs(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowDefinition, error) {
	projectDir := ""
	if projectID != "" {
		if proj, ok, err := b.app.engine.GetProject(ctx, projectID); err == nil && ok {
			projectDir = proj.WorkspaceRoot
		}
	}
	defs, err := workflow.Discover(b.app.Config().HomeDir, projectDir)
	if err != nil {
		return nil, err
	}
	out := make([]tui.WorkflowDefinition, len(defs))
	for i, def := range defs {
		inputs := make([]tui.WorkflowInputSpec, 0, len(def.Inputs))
		for _, name := range slices.Sorted(maps.Keys(def.Inputs)) {
			spec := def.Inputs[name]
			defaultVal := ""
			if spec.Default != nil {
				defaultVal = fmt.Sprint(spec.Default)
			}
			inputs = append(inputs, tui.WorkflowInputSpec{
				Name:        name,
				Description: spec.Description,
				Required:    spec.Required,
				Default:     defaultVal,
			})
		}
		out[i] = tui.WorkflowDefinition{
			Name:        def.Name,
			Version:     def.Version,
			Description: def.Description,
			SourcePath:  def.SourcePath,
			StepCount:   len(def.Steps),
			Inputs:      inputs,
		}
	}
	return out, nil
}

func (b *TUIBackend) StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any) (tui.WorkflowOverview, error) {
	proj, ok, err := b.app.engine.GetProject(ctx, projectID)
	if err != nil {
		return tui.WorkflowOverview{}, err
	}
	if !ok {
		return tui.WorkflowOverview{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, projectID)
	}
	def, found, err := workflow.FindByName(b.app.Config().HomeDir, proj.WorkspaceRoot, name)
	if err != nil {
		return tui.WorkflowOverview{}, err
	}
	if !found {
		return tui.WorkflowOverview{}, fmt.Errorf("workflow definition %q not found", name)
	}
	run, err := b.app.workflows.Start(ctx, def, proj.ID, proj.WorkspaceRoot, inputs, "")
	overview := tui.WorkflowOverview{Run: run}
	if run.ID != "" {
		if detail, ok, derr := b.app.workflows.GetRun(context.WithoutCancel(ctx), run.ID); derr == nil && ok {
			overview = tui.WorkflowOverview{Run: detail.Run, Steps: detail.Steps, Asks: detail.Asks}
		}
	}
	return overview, err
}

func (b *TUIBackend) CancelWorkflow(ctx context.Context, runID domain.WorkflowRunID, reason string) error {
	_, err := b.app.CancelWorkflow(ctx, runID, reason)
	return err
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
	bufSize := b.subscribeSize
	if bufSize <= 0 {
		bufSize = tuiSubscribeBuffer
	}
	out := make(chan tui.Event, bufSize)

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

	var resyncPending bool
	enqueue := func(ev tui.Event) {
		if resyncPending {
			return
		}
		select {
		case out <- ev:
		default:
			resyncPending = true
		}
	}

	go func() {
		defer close(done)
		defer close(out)

		orchCh := orchSub.Events()
		for orchCh != nil || wfCh != nil || resyncPending {
			var resyncCh chan<- tui.Event
			if resyncPending {
				resyncCh = out
			}
			select {
			case <-subCtx.Done():
				return
			case resyncCh <- tui.Event{Type: tui.EventResync}:
				resyncPending = false
			case live, ok := <-orchCh:
				if !ok {
					orchCh = nil
					continue
				}
				enqueue(b.convertLiveEvent(live))
			case wfEv, ok := <-wfCh:
				if !ok {
					wfCh = nil
					continue
				}
				overview := tui.WorkflowOverview{Run: wfEv.Run}
				if detail, found, err := b.app.workflows.GetRun(subCtx, wfEv.Run.ID); err == nil && found {
					overview = tui.WorkflowOverview{Run: detail.Run, Steps: detail.Steps, Asks: detail.Asks}
				}
				enqueue(tui.Event{Type: tui.EventWorkflowUpdated, Workflow: &overview})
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
		shell := domain.BuildThreadShell(*live.Projection)
		ev.Projection = live.Projection
		ev.Shell = &shell
	}
	return ev
}
