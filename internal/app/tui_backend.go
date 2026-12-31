package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usage"
	"github.com/tyk-swe/xocode/internal/vcs"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const tuiSubscribeBuffer = 128

type TUIBackend struct {
	app           *App
	subscribeSize int
	workflowSub   *workflow.WorkflowSubscription
}

var _ tui.Backend = (*TUIBackend)(nil)

func NewTUIBackend(app *App) *TUIBackend {
	return &TUIBackend{app: app}
}

func (b *TUIBackend) LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error) {
	return b.app.LoadSnapshot(ctx)
}

func (b *TUIBackend) AddProject(ctx context.Context, path string) (domain.Project, error) {
	proj, _, err := b.app.RegisterProject(ctx, path, "")
	return proj, err
}

func (b *TUIBackend) ShowProject(ctx context.Context, projectID domain.ProjectID) (tui.ProjectShowResult, error) {
	res, err := b.app.ShowProject(ctx, projectID)
	if err != nil {
		return tui.ProjectShowResult{}, err
	}
	return tuiProjectShowResult(res), nil
}

func (b *TUIBackend) RelocateProject(ctx context.Context, input orchestrator.RelocateProjectInput) (tui.ProjectShowResult, error) {
	res, err := b.app.RelocateProject(ctx, input)
	if err != nil {
		return tui.ProjectShowResult{}, err
	}
	return tuiProjectShowResult(res), nil
}

func tuiProjectShowResult(res ProjectShowResult) tui.ProjectShowResult {
	return tui.ProjectShowResult{
		Project:              res.Project,
		Settings:             res.Settings,
		WorkspaceHealth:      tui.WorkspaceHealthStatus(res.WorkspaceHealth),
		MissingWorkspacePath: res.MissingWorkspacePath,
		WorkspaceHealthError: res.WorkspaceHealthError,
	}
}

func (b *TUIBackend) GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return b.app.loadThreadProjection(ctx, threadID)
}

func (b *TUIBackend) CreateThread(ctx context.Context, input tui.CreateThreadInput) (domain.ThreadProjection, error) {
	var worktree *bool
	if input.WorktreeSet || input.UseWorktree {
		worktree = &input.UseWorktree
	}
	return b.app.CreateThread(ctx, CreateThreadInput{
		Scratch:   input.Scratch,
		ProjectID: input.ProjectID, Title: input.Title, GenerateTitle: input.GenerateTitle, ModelSelection: input.ModelSelection,
		RuntimeMode: input.RuntimeMode, InteractionMode: input.InteractionMode, Worktree: worktree, Branch: input.Branch, BaseRef: input.BaseRef,
		AdditionalDirs: input.AdditionalDirs, InitialMessage: input.InitialMessage, AttachmentPaths: input.AttachmentPaths, Source: domain.CreationSourceTUI,
	})
}

func (b *TUIBackend) MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error {
	return b.app.MoveThread(ctx, threadID, direction)
}

func (b *TUIBackend) Dispatch(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	return b.app.Apply(ctx, cmd)
}

func (b *TUIBackend) RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	return b.app.RegenerateThreadTitle(ctx, threadID)
}

func (b *TUIBackend) ForkThread(ctx context.Context, input tui.ForkThreadInput) (domain.ThreadProjection, error) {
	res, err := b.app.ForkThread(ctx, ForkInput{
		SourceThreadID: input.SourceThreadID,
		SourcePoint:    input.SourcePoint,
		Title:          input.Title,
		SideChat:       input.SideChat,
		Group:          input.Group,
		ModelSelection: input.ModelSelection,
		Source:         domain.CreationSourceTUI,
	})
	return res.Projection, err
}

func (b *TUIBackend) ImportPortableSession(ctx context.Context, input tui.ImportPortableSessionInput) (domain.ThreadProjection, error) {
	return b.app.ImportPortableSession(ctx, ImportPortableSessionInput{
		Project:        input.Project,
		SourceFormat:   input.SourceFormat,
		Payload:        input.Payload,
		Force:          input.Force,
		CreationSource: domain.CreationSourceTUI,
	})
}

func (b *TUIBackend) MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error) {
	res, err := b.app.MergeBackThread(ctx, forkID, nil)
	return res.Projection, err
}

func (b *TUIBackend) SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error {
	_, _, err := b.app.SwitchProvider(ctx, threadID, selection)
	return err
}

func (b *TUIBackend) SendMessage(ctx context.Context, input tui.SendMessageInput) error {
	_, err := b.app.SendPrompt(ctx, MessageInput{
		ThreadID: input.ThreadID, Text: input.Text, AttachmentPaths: input.AttachmentPaths,
		DispatchMode: input.DispatchMode, FreshContext: input.FreshContext, Source: domain.CreationSourceTUI,
	})
	return err
}

func (b *TUIBackend) RespondRuntimeRequest(ctx context.Context, input tui.RespondRuntimeRequestInput) error {
	_, err := b.app.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(input.ThreadID, domain.CmdRuntimeRequestRespond),
		RequestID:   input.RequestID,
		Decision:    input.Decision,
		Feedback:    input.Feedback,
		Answers:     input.Answers,
	}, input.AnswerAttachmentPaths)
	return err
}

func (b *TUIBackend) EditQueuedRun(ctx context.Context, input tui.EditQueuedRunInput) (domain.ThreadProjection, error) {
	return b.app.EditQueuedRun(ctx, QueueEdit(input))
}

func (b *TUIBackend) WriteTempSecret(ctx context.Context, value string) (string, error) {
	return b.app.WriteTempSecret(ctx, value)
}

func (b *TUIBackend) DeleteTempSecret(ctx context.Context, path string) error {
	return b.app.DeleteTempSecret(ctx, path)
}

func (b *TUIBackend) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	return b.app.DiffCheckpoint(ctx, threadID, checkpointID, false, checkpoint.WithIgnoreWhitespace(ignoreWhitespace))
}

func (b *TUIBackend) DiffThread(ctx context.Context, threadID domain.ThreadID, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	return b.app.DiffThread(ctx, threadID, checkpoint.WithIgnoreWhitespace(ignoreWhitespace))
}

func (b *TUIBackend) RollbackCheckpoint(ctx context.Context, input tui.RollbackCheckpointInput) error {
	receipt, err := b.app.RollbackCheckpoint(ctx, input.ThreadID, input.ScopeID, input.CheckpointID, input.RestoreFiles, input.ShouldRestoreConversation(), input.Force)
	if err != nil {
		return err
	}
	if err := b.app.WaitEffects(ctx, receipt.CommandID); err != nil {
		return err
	}
	proj, err := b.GetThread(ctx, input.ThreadID)
	if err != nil {
		return err
	}
	if failed := proj.Thread.RollbackFailure; failed != nil && failed.RequestID == receipt.CommandID {
		return fmt.Errorf("revert failed: %s", failed.Message)
	}
	return nil
}

func (b *TUIBackend) RedoCheckpoint(ctx context.Context, input tui.RedoCheckpointInput) error {
	receipt, err := b.app.RedoCheckpoint(ctx, input.ThreadID, input.Force)
	if err != nil {
		return err
	}
	if err := b.app.WaitEffects(ctx, receipt.CommandID); err != nil {
		return err
	}
	proj, err := b.GetThread(ctx, input.ThreadID)
	if err != nil {
		return err
	}
	if failed := proj.Thread.RollbackFailure; failed != nil && failed.RequestID == receipt.CommandID {
		return fmt.Errorf("redo failed: %s", failed.Message)
	}
	return nil
}

func (b *TUIBackend) ListProviders(ctx context.Context) ([]provider.ProbeResult, error) {
	return b.app.ProbeProviders(ctx), nil
}

func (b *TUIBackend) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	return b.app.ProbeProvider(ctx, id)
}

func (b *TUIBackend) DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult {
	return b.app.DiscoverProviderModels(ctx)
}

func (b *TUIBackend) DefaultConfig() config.Config {
	return b.app.Config()
}

func (b *TUIBackend) SetTheme(_ context.Context, theme string) error {
	normalized := strings.ToLower(strings.TrimSpace(theme))
	if !config.ValidTheme(normalized) {
		return fmt.Errorf("invalid theme %q (expected auto, dark, or light)", theme)
	}
	for range 16 {
		cfg, hash, err := b.app.StoredConfigForEdit()
		if err != nil {
			return err
		}
		cfg.Defaults.Theme = normalized
		_, _, err = b.app.SaveConfigChecked(cfg, hash, false)
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		return err
	}
	return config.ErrConfigConflict
}

func (b *TUIBackend) SetToolCallVisibility(_ context.Context, visibility string) error {
	normalized := strings.ToLower(strings.TrimSpace(visibility))
	if !config.ValidToolCallVisibility(normalized) {
		return fmt.Errorf("invalid tui.tool_call_visibility %q (expected show_all, hide_successful, hide_all, or zen)", visibility)
	}
	for range 16 {
		cfg, hash, err := b.app.StoredConfigForEdit()
		if err != nil {
			return err
		}
		cfg.TUI.ToolCallVisibility = normalized
		_, _, err = b.app.SaveConfigChecked(cfg, hash, false)
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		return err
	}
	return config.ErrConfigConflict
}

func (b *TUIBackend) SetHiddenTags(_ context.Context, tags []string) error {
	normalized, err := domain.NormalizeThreadTags(tags)
	if err != nil {
		return err
	}
	for range 16 {
		cfg, hash, err := b.app.StoredConfigForEdit()
		if err != nil {
			return err
		}
		cfg.TUI.HiddenTags = normalized
		_, _, err = b.app.SaveConfigChecked(cfg, hash, false)
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		return err
	}
	return config.ErrConfigConflict
}

func (b *TUIBackend) ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error) {
	return b.app.ListFavoriteModels(ctx)
}

func (b *TUIBackend) SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	return b.app.SetFavoriteModel(ctx, ref, favorite)
}

func (b *TUIBackend) ListPermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, error) {
	return b.app.ListPermissionRules(ctx, projectID)
}

func (b *TUIBackend) AddPermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	return b.app.AddPermissionRule(ctx, projectID, tier, rule)
}

func (b *TUIBackend) RemovePermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	return b.app.RemovePermissionRule(ctx, projectID, tier, rule)
}

func (b *TUIBackend) Doctor(ctx context.Context, fix bool) (tui.DoctorReport, error) {
	report, err := b.app.Doctor(ctx, fix)
	if err != nil {
		return tui.DoctorReport{}, err
	}
	return DoctorReportForTUI(report), nil
}

func (b *TUIBackend) SignalProcess(ctx context.Context, in service.SignalProcessInput) (service.SignalProcessResult, error) {
	return b.app.SignalProcess(ctx, in)
}

func (b *TUIBackend) PrepareTriage(ctx context.Context) (tui.TriageBundle, error) {
	bundle, err := b.app.PrepareTriage(ctx, TriageBundleInput{})
	if err != nil {
		return tui.TriageBundle{}, err
	}
	return TriageBundleForTUI(bundle), nil
}

func (b *TUIBackend) ListACPRegistryAgents(ctx context.Context) ([]tui.ACPRegistryAgent, error) {
	return b.app.ListACPRegistryAgents(ctx)
}

func (b *TUIBackend) InstallACPRegistryAgent(ctx context.Context, agentID string) (provider.ProbeResult, error) {
	return b.app.InstallACPRegistryAgent(ctx, agentID)
}

func (b *TUIBackend) PrepareProviderLogin(ctx context.Context, id domain.ProviderInstanceID) (provider.LoginPlan, error) {
	return b.app.PrepareProviderLogin(ctx, id)
}

func (b *TUIBackend) AuthenticateProvider(ctx context.Context, id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
	res, err := b.app.AuthenticateProvider(ctx, AuthenticateProviderInput{
		InstanceID: id,
		MethodID:   methodID,
		SaveMethod: saveMethod,
	})
	return res.Auth, res.Probe, err
}

func (b *TUIBackend) SetProviderSecretEnv(ctx context.Context, id domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error) {
	return b.app.SetProviderSecretEnv(ctx, SetProviderSecretEnvInput{
		InstanceID: id,
		EnvVar:     envVar,
		Value:      value,
		MethodID:   methodID,
		SaveMethod: saveMethod,
	})
}

func (b *TUIBackend) LogoutProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.LogoutResult, error) {
	return b.app.LogoutProvider(ctx, id)
}

func (b *TUIBackend) ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowOverview, error) {
	details, err := b.app.WorkflowDetails(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]tui.WorkflowOverview, len(details))
	for i, d := range details {
		out[i] = tui.WorkflowOverview{Run: d.Run, Steps: d.Steps, Asks: d.Asks}
	}
	return out, nil
}

func (b *TUIBackend) ListWorkflowDefs(ctx context.Context, projectID domain.ProjectID) ([]tui.WorkflowDefinition, error) {
	defs, err := b.app.WorkflowDefinitions(ctx, projectID)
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
	run, err := b.app.StartWorkflow(ctx, projectID, name, inputs, "")
	overview := tui.WorkflowOverview{Run: run}
	if run.ID != "" {
		if detail, ok, derr := b.app.WorkflowRun(context.WithoutCancel(ctx), run.ID); derr == nil && ok {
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
	_, err := b.app.AnswerWorkflowAsk(ctx, input.RunID, input.AskID, workflow.AskAnswer{
		Choice: input.Choice,
		Reason: input.Reason,
	})
	return err
}

func (b *TUIBackend) ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error {
	_, err := b.app.ResumeWorkflow(ctx, runID)
	return err
}

func (b *TUIBackend) Subscribe(ctx context.Context) (<-chan tui.Event, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	subCtx, cancel := context.WithCancel(ctx)
	orchSub := b.app.engine.SubscribeDeltas()
	wfSub := b.workflowSub
	if wfSub == nil {
		wfSub = b.app.SubscribeWorkflowsTracked(64)
	}
	wfCh := wfSub.Events()
	var noticeCh <-chan string
	var unsubNotice func()
	if b.app.notices != nil {
		noticeCh, unsubNotice = b.app.notices.Subscribe()
	}
	var vcsCh <-chan vcs.Update
	var unsubVCS func()
	var vcsHealthCh <-chan vcsHealthEvent
	var unsubVCSHealth func()
	if b.app.vcs != nil {
		vcsCh, unsubVCS = b.app.SubscribeVCS()
		vcsHealthCh, unsubVCSHealth = b.app.subscribeVCSHealth()
	}
	termCh, unsubTerm := b.app.SubscribeTerminals()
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
			wfSub.Close()
			if unsubNotice != nil {
				unsubNotice()
			}
			if unsubVCS != nil {
				unsubVCS()
			}
			if unsubTerm != nil {
				unsubTerm()
			}
			if unsubVCSHealth != nil {
				unsubVCSHealth()
			}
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
		var dropped uint64
		var wfDropped uint64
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
				if total := orchSub.Dropped(); total != dropped {
					dropped = total
					resyncPending = true
				}
				enqueue(b.convertLiveEvent(live))
			case wfEv, ok := <-wfCh:
				if !ok {
					wfCh = nil
					continue
				}
				if total := wfSub.Dropped(); total != wfDropped {
					wfDropped = total
					resyncPending = true
					continue
				}
				if resyncPending {
					continue
				}
				overview := tui.WorkflowOverview{Run: wfEv.Run}
				if detail, found, err := b.app.WorkflowRun(subCtx, wfEv.Run.ID); err == nil && found {
					overview = tui.WorkflowOverview{Run: detail.Run, Steps: detail.Steps, Asks: detail.Asks}
				}
				enqueue(tui.Event{Type: tui.EventWorkflowUpdated, Workflow: &overview})
			case msg, ok := <-noticeCh:
				if !ok {
					noticeCh = nil
					continue
				}
				enqueue(tui.Event{Type: tui.EventNotice, Message: msg})
			case upd, ok := <-vcsCh:
				if !ok {
					vcsCh = nil
					continue
				}
				status := upd.Status
				enqueue(tui.Event{
					Type:         tui.EventVCSUpdated,
					Workdir:      upd.Workdir,
					GitStatus:    &status,
					VCSSyncError: b.app.vcsSyncError(upd.Workdir),
				})
			case termEv, ok := <-termCh:
				if !ok {
					termCh = nil
					continue
				}
				evCopy := termEv
				enqueue(tui.Event{
					Type:     tui.EventTerminalUpdated,
					ThreadID: termEv.ThreadID,
					Terminal: &evCopy,
				})
			case hev, ok := <-vcsHealthCh:
				if !ok {
					vcsHealthCh = nil
					continue
				}
				for _, wd := range hev.workdirs {
					enqueue(tui.Event{
						Type:         tui.EventVCSUpdated,
						Workdir:      wd,
						VCSSyncError: hev.syncError,
					})
				}
			}
		}
	}()

	return out, unsub, nil
}

func (b *TUIBackend) convertLiveEvent(live orchestrator.LiveEvent) tui.Event {
	if live.ProjectsChanged {
		return tui.Event{Type: tui.EventResync, DurableSequence: live.Event.Sequence}
	}
	if live.Event.Event.Type == domain.EventThreadDeleted {
		return tui.Event{
			Type:            tui.EventThreadDeleted,
			DurableSequence: live.Event.Sequence,
			ThreadID:        live.ThreadID,
		}
	}
	ev := tui.Event{
		DurableSequence: live.Event.Sequence,
		Type:            tui.EventThreadUpdated,
		ThreadID:        live.ThreadID,
	}
	if len(live.Events) > 0 {
		domainEvents := make([]domain.DomainEvent, len(live.Events))
		for i, se := range live.Events {
			domainEvents[i] = se.Event
		}
		ev.DomainEvents = domainEvents
	}
	if live.Shell != nil {
		if live.SingleEvent && live.Event.Event.Type == domain.EventThreadMetadataUpdated {
			var update orchestrator.ThreadMetadataUpdatedPayload
			if json.Unmarshal(live.Event.Event.Payload, &update) == nil && update.Title != nil && len(update.StaleCheckpointIDs) == 0 {
				shell := *live.Shell
				shell.LatestVisibleMessage = nil
				ev.Shell = &shell
				return ev
			}
		}
		ev.Shell = live.Shell
		return ev
	}
	if live.Projection != nil {
		shell := domain.BuildThreadShell(*live.Projection)
		ev.Shell = &shell
		if live.SingleEvent && live.Event.Event.Type == domain.EventThreadMetadataUpdated {
			var update orchestrator.ThreadMetadataUpdatedPayload
			if json.Unmarshal(live.Event.Event.Payload, &update) == nil && update.Title != nil && len(update.StaleCheckpointIDs) == 0 {
				shell.LatestVisibleMessage = nil
				ev.Metadata = &live.Projection.Thread
				return ev
			}
		}
		ev.Projection = live.Projection
	}
	return ev
}

func (b *TUIBackend) ChangeInbox(ctx context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error) {
	return b.app.ChangeInbox(ctx, in)
}

func (b *TUIBackend) Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error) {
	return b.app.Search(ctx, in)
}

func (b *TUIBackend) Suggest(ctx context.Context, in prompt.Suggestions) ([]prompt.Choice, error) {
	return b.app.Suggest(ctx, in)
}

func (b *TUIBackend) SlashCommands(ctx context.Context, target domain.WorkspaceTarget) (prompt.SlashCommandCatalog, error) {
	return b.app.SlashCommands(ctx, target)
}

func (b *TUIBackend) PullRequest(ctx context.Context, in forge.PRRequest) (forge.PRResult, error) {
	return b.app.PullRequest(ctx, in)
}

func (b *TUIBackend) RunStackedGitAction(ctx context.Context, in forge.StackedGitRequest) (forge.StackedGitResult, error) {
	return b.app.RunStackedGitAction(ctx, in)
}

func (b *TUIBackend) CheckoutPullRequest(ctx context.Context, in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
	if in.Source == "" {
		in.Source = domain.CreationSourceTUI
	}
	return b.app.CheckoutPullRequest(ctx, in)
}

func (b *TUIBackend) Issue(ctx context.Context, in forge.IssueRequest) (forge.IssueResult, error) {
	return b.app.Issue(ctx, in)
}

func (b *TUIBackend) Schedule(ctx context.Context, in scheduler.Request) (scheduler.Result, error) {
	return b.app.Schedule(ctx, in)
}

func (b *TUIBackend) WorkflowStore(ctx context.Context, in workflow.StoreRequest) ([]workflow.Entry, error) {
	return b.app.WorkflowStore(ctx, in)
}

func (b *TUIBackend) WorkflowHooks(ctx context.Context, in workflow.HookRequest) ([]workflow.Hook, error) {
	return b.app.WorkflowHooks(ctx, in)
}

func (b *TUIBackend) FindWorkflowWait(ctx context.Context, id domain.ProjectID, address workflow.SignalAddress) (workflow.OpenWait, error) {
	return b.app.FindWorkflowWait(ctx, id, address)
}

func (b *TUIBackend) SignalWorkflow(ctx context.Context, wait workflow.OpenWait, value json.RawMessage) (domain.WorkflowRun, error) {
	return b.app.SignalWorkflow(ctx, wait, value)
}

func (b *TUIBackend) WithdrawWorkflowAsk(ctx context.Context, wait workflow.OpenWait, reason string) (domain.WorkflowRun, error) {
	return b.app.WithdrawWorkflowAsk(ctx, wait, reason)
}

func (b *TUIBackend) UsageLimits(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error) {
	return b.app.UsageLimits(ctx, providerInstanceID)
}

func (b *TUIBackend) UsageReport(ctx context.Context, query usage.Query) (usage.Report, error) {
	return b.app.UsageReport(ctx, query)
}
func (b *TUIBackend) ListMCPServers(ctx context.Context, target domain.MCPServerTarget) (domain.MCPServerListResult, error) {
	return b.app.ListMCPServers(ctx, target)
}

func (b *TUIBackend) GetMCPServer(ctx context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error) {
	return b.app.GetMCPServer(ctx, in)
}

func (b *TUIBackend) ToggleMCPServer(ctx context.Context, in domain.MCPServerToggleInput) (domain.MCPServerView, error) {
	return b.app.ToggleMCPServer(ctx, in)
}

func (b *TUIBackend) TestMCPServer(ctx context.Context, in domain.MCPServerTestInput) (domain.MCPHealthStatus, error) {
	return b.app.TestMCPServer(ctx, in)
}

func (b *TUIBackend) StartMCPOAuth(ctx context.Context, in domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error) {
	return b.app.StartMCPOAuth(ctx, in)
}

func (b *TUIBackend) CompleteMCPOAuth(ctx context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error) {
	return b.app.CompleteMCPOAuth(ctx, in)
}

func (b *TUIBackend) CancelMCPOAuth(ctx context.Context, in domain.MCPOAuthCancelInput) (bool, error) {
	return b.app.CancelMCPOAuth(ctx, in)
}

func (b *TUIBackend) LogoutMCPOAuth(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error) {
	return b.app.LogoutMCPOAuth(ctx, in)
}

func (b *TUIBackend) GetMCPOAuthStatus(ctx context.Context, in domain.MCPOAuthStatusInput) (domain.MCPOAuthStatus, error) {
	return b.app.GetMCPOAuthStatus(ctx, in)
}

func (b *TUIBackend) ListProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.ProjectToolApproval, error) {
	return b.app.ListProjectToolApprovals(ctx, projectID, providerID)
}

func (b *TUIBackend) ListSessionToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.SessionToolApproval, error) {
	return b.app.ListSessionToolApprovals(ctx, projectID, providerID)
}

func (b *TUIBackend) RevokeProjectToolApproval(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID, toolName string) (bool, error) {
	return b.app.RevokeProjectToolApproval(ctx, projectID, providerID, toolName)
}

func (b *TUIBackend) RevokeSessionToolApproval(ctx context.Context, sessionID domain.ProviderSessionID, toolName string) (bool, error) {
	return b.app.RevokeSessionToolApproval(ctx, sessionID, toolName)
}

func (b *TUIBackend) ResetProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) (int64, error) {
	return b.app.ResetProjectToolApprovals(ctx, projectID, providerID)
}

func (b *TUIBackend) ListPeerLinks(ctx context.Context, probe bool) ([]domain.PeerLink, error) {
	return b.app.ListPeerLinks(ctx, probe)
}

func (b *TUIBackend) ListTerminals(ctx context.Context, threadID domain.ThreadID) ([]domain.TerminalSession, error) {
	return b.app.ListTerminals(ctx, threadID)
}

func (b *TUIBackend) OpenTerminal(ctx context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error) {
	return b.app.OpenTerminal(ctx, in)
}

func (b *TUIBackend) WriteTerminal(ctx context.Context, in domain.TerminalWriteInput) error {
	return b.app.WriteTerminal(ctx, in)
}

func (b *TUIBackend) ResizeTerminal(ctx context.Context, in domain.TerminalResizeInput) error {
	return b.app.ResizeTerminal(ctx, in)
}

func (b *TUIBackend) CloseTerminal(ctx context.Context, in domain.TerminalCloseInput) error {
	return b.app.CloseTerminal(ctx, in)
}
