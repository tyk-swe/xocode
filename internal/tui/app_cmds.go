package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/usage"
)

type paneRect struct {
	x, y, w, h int
}

func (r paneRect) contains(px, py int) bool {
	return r.w > 0 && r.h > 0 && px >= r.x && px < r.x+r.w && py >= r.y && py < r.y+r.h
}

type (
	snapshotLoadedMsg struct {
		snapshot domain.ShellSnapshot
		err      error
	}
	providersLoadedMsg struct {
		providers []provider.ProbeResult
		err       error
	}
	favoritesLoadedMsg struct {
		favorites []domain.ModelRef
		err       error
	}
	permissionRulesLoadedMsg struct {
		rules  []domain.ResolvedPermissionRule
		notice string
		err    error
	}
	themeSavedMsg struct {
		theme string
		err   error
	}
	toolCallVisibilitySavedMsg struct {
		visibility string
		err        error
	}
	hiddenTagsSavedMsg struct {
		seq      uint64
		tags     []string
		previous []string
		err      error
	}
	modelsDiscoveredMsg struct {
		discovered map[domain.ProviderInstanceID]provider.ProbeResult
	}
	acpRegistryLoadedMsg struct {
		agents []ACPRegistryAgent
		err    error
	}
	acpAgentInstalledMsg struct {
		agentID string
		probe   provider.ProbeResult
		err     error
	}
	providerLoginPlanMsg struct {
		instanceID domain.ProviderInstanceID
		plan       provider.LoginPlan
		err        error
	}
	providerLoginExecFinishedMsg struct {
		instanceID domain.ProviderInstanceID
		err        error
	}
	providerAuthFinishedMsg struct {
		instanceID domain.ProviderInstanceID
		result     provider.AuthResult
		probe      provider.ProbeResult
		err        error
	}
	providerSecretSavedMsg struct {
		instanceID domain.ProviderInstanceID
		envVar     string
		probe      provider.ProbeResult
		err        error
	}
	providerAuthBrowserOpenedMsg struct {
		instanceID domain.ProviderInstanceID
		err        error
	}
	providerAuthStatusCheckedMsg struct {
		instanceID domain.ProviderInstanceID
		probe      provider.ProbeResult
		err        error
	}
	providerLogoutFinishedMsg struct {
		instanceID domain.ProviderInstanceID
		result     provider.LogoutResult
		err        error
	}
	doctorLoadedMsg struct {
		report DoctorReport
		fix    bool
		err    error
	}
	processSignaledMsg struct {
		result service.SignalProcessResult
		err    error
	}
	triagePreparedMsg struct {
		bundle  TriageBundle
		offline bool
		err     error
	}
	threadLoadedMsg struct {
		threadID   domain.ThreadID
		projection domain.ThreadProjection
		revision   uint64
		err        error
	}
	threadCreatedMsg struct {
		projection domain.ThreadProjection
		probe      *provider.ProbeResult
		revision   uint64
		origin     viewOrigin
		background bool
		err        error
		lost       restore
	}
	threadDeletedMsg struct {
		threadID domain.ThreadID
		err      error
	}
	bulkThreadFailure struct {
		threadID domain.ThreadID
		err      error
	}
	bulkThreadActionMsg struct {
		verb      string
		deleted   bool
		succeeded []domain.ThreadID
		failed    []bulkThreadFailure
	}
	threadForkedMsg struct {
		prompt     string
		projection domain.ThreadProjection
		revision   uint64
		origin     viewOrigin
		err        error
	}
	threadMergedMsg struct {
		parent domain.ThreadProjection
		origin viewOrigin
		err    error
	}
	threadMutatedMsg struct {
		projection domain.ThreadProjection
		revision   uint64
		notice     string
		err        error
		lost       restore
	}
	modifiedFilesMsg struct {
		threadID domain.ThreadID
		revision string
		files    []checkpoint.FileDiffStat
		err      error
	}
	workflowsLoadedMsg struct {
		projectID domain.ProjectID
		workflows []WorkflowOverview
		err       error
	}
	workflowDefsLoadedMsg struct {
		projectID domain.ProjectID
		defs      []WorkflowDefinition
		err       error
	}
	workflowStartedMsg struct {
		projectID domain.ProjectID
		workflow  WorkflowOverview
		err       error
	}
	projectAddedMsg struct {
		project domain.Project
		err     error
	}
	projectHealthLoadedMsg struct {
		projectID domain.ProjectID
		result    ProjectShowResult
		err       error
	}
	projectsHealthLoadedMsg struct {
		results []ProjectShowResult
	}
	projectRelocatedMsg struct {
		oldRoot          string
		hadRepoTrust     bool
		hadWorkflowTrust bool
		result           ProjectShowResult
		err              error
	}
	diffLoadedMsg struct {
		threadID  domain.ThreadID
		source    diffSource
		requestID uint64
		diff      *checkpoint.DiffResult
		err       error
	}
	diffFileContentsMsg struct {
		threadID   domain.ThreadID
		source     diffSource
		expandID   uint64
		filePath   string
		contentRef string
		hunkIdx    int
		dir        diffview.ExpandDirection
		count      int
		background bool
		contents   checkpoint.DiffFileContents
		err        error
	}
	commitsLoadedMsg struct {
		threadID domain.ThreadID
		commits  []checkpoint.GitCommitSummary
		err      error
	}
	gitStatusLoadedMsg struct {
		workdir string
		status  checkpoint.WorkspaceGitStatus
		err     error
	}
	usageLoadedMsg struct {
		limits    []domain.RateLimitSnapshot
		report24h *usage.Report
		report7d  *usage.Report
		err       error
	}
	actionResultMsg struct {
		notice      string
		undo        func(Model) tea.Cmd
		err         error
		reload      bool
		lost        restore
		pinnedFiles []string
	}
	subscribedMsg struct {
		ch           <-chan Event
		unsub        func()
		err          error
		withSnapshot bool
		snapshot     snapshotLoadedMsg
	}
	reconnectTickMsg struct {
		id int
	}
	backendEventMsg struct {
		event Event
		ok    bool
	}
	clipboardImageMsg struct {
		path              string
		err               error
		fallback          *tea.KeyPressMsg
		questionRequestID domain.RuntimeRequestID
	}
)

type viewOrigin struct {
	thread domain.ThreadID
	draft  int
}

func (m Model) origin() viewOrigin { return viewOrigin{thread: m.activeThreadID, draft: m.drafts} }

func (m Model) backendCmd(fn func(context.Context, Backend) tea.Msg) tea.Cmd {
	backend, ctx := m.backend, m.ctx
	return func() tea.Msg { return fn(ctx, backend) }
}

func (m Model) mutateCmd(notice string, fn func(context.Context, Backend) (domain.ThreadProjection, error)) tea.Cmd {
	revision := m.nextRevision()
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := fn(ctx, b)
		return threadMutatedMsg{projection: proj, revision: revision, notice: notice, err: err}
	})
}

func (m Model) actionCmd(notice string, reload bool, fn func(context.Context, Backend) error) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return actionResultMsg{notice: notice, err: fn(ctx, b), reload: reload}
	})
}

func (m Model) dispatchCmd(notice string, cmd domain.Command) tea.Cmd {
	return m.mutateCmd(notice, func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.Dispatch(ctx, cmd)
	})
}

func (m Model) dispatchActionCmd(notice string, reload bool, cmd domain.Command) tea.Cmd {
	return m.actionCmd(notice, reload, func(ctx context.Context, b Backend) error {
		_, err := b.Dispatch(ctx, cmd)
		return err
	})
}

func (m Model) loadSnapshotCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		snap, err := b.LoadSnapshot(ctx)
		return snapshotLoadedMsg{snapshot: snap, err: err}
	})
}

func (m Model) pasteClipboardImageCmd(fallback *tea.KeyPressMsg, questionRequestID domain.RuntimeRequestID) tea.Cmd {
	store, ctx := m.clipboard, m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		if store == nil {
			return clipboardImageMsg{err: ErrNoClipboardTool, fallback: fallback, questionRequestID: questionRequestID}
		}
		path, err := store.stageImage(ctx)
		return clipboardImageMsg{path: path, err: err, fallback: fallback, questionRequestID: questionRequestID}
	}
}

func (m Model) addProjectCmd(path string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.AddProject(ctx, path)
		return projectAddedMsg{project: proj, err: err}
	})
}

func (m Model) loadProjectHealthCmd(projectID domain.ProjectID) tea.Cmd {
	if projectID == "" {
		return nil
	}
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, err := b.ShowProject(ctx, projectID)
		return projectHealthLoadedMsg{projectID: projectID, result: res, err: err}
	})
}

func (m Model) loadAllProjectsHealthCmd(projects []domain.Project) tea.Cmd {
	ids := make([]domain.ProjectID, 0, len(projects))
	for _, p := range projects {
		if p.Scratch || p.ArchivedAt != nil || p.DeletedAt != nil || p.ID == "" {
			continue
		}
		ids = append(ids, p.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		results := make([]ProjectShowResult, 0, len(ids))
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			res, err := b.ShowProject(ctx, id)
			if err != nil {
				continue
			}
			results = append(results, res)
		}
		return projectsHealthLoadedMsg{results: results}
	})
}

func (m Model) relocateProjectToPathCmd(projectID domain.ProjectID, newPath string) tea.Cmd {
	project := m.findProject(projectID)
	if project == nil {
		return m.setToast(toastError, "No active project to relocate")
	}
	expectedMissing := ""
	if m.isProjectWorkspaceMissing(*project) {
		expectedMissing = project.WorkspaceRoot
	}
	return m.relocateProjectCmd(
		project.ID,
		project.WorkspaceRoot,
		newPath,
		expectedMissing,
		project.TrustedRepoScripts != nil,
		len(project.TrustedWorkflowTriggers) > 0,
	)
}

func (m Model) relocateProjectCmd(
	projectID domain.ProjectID,
	oldRoot string,
	newPath string,
	expectedMissing string,
	hadRepoTrust bool,
	hadWorkflowTrust bool,
) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, err := b.RelocateProject(ctx, orchestrator.RelocateProjectInput{
			ProjectID:                    projectID,
			NewWorkspaceRoot:             newPath,
			ExpectedMissingWorkspaceRoot: expectedMissing,
		})
		return projectRelocatedMsg{
			oldRoot:          oldRoot,
			hadRepoTrust:     hadRepoTrust,
			hadWorkflowTrust: hadWorkflowTrust,
			result:           res,
			err:              err,
		}
	})
}

func (m Model) loadProvidersCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		provs, err := b.ListProviders(ctx)
		return providersLoadedMsg{providers: provs, err: err}
	})
}

func (m Model) loadFavoritesCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		favorites, err := b.ListFavoriteModels(ctx)
		return favoritesLoadedMsg{favorites: favorites, err: err}
	})
}

func (m Model) setFavoriteCmd(ref domain.ModelRef, favorite bool) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		favorites, err := b.SetFavoriteModel(ctx, ref, favorite)
		return favoritesLoadedMsg{favorites: favorites, err: err}
	})
}

func (m Model) loadPermissionRulesCmd(projectID domain.ProjectID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		rules, err := b.ListPermissionRules(ctx, projectID)
		return permissionRulesLoadedMsg{rules: rules, err: err}
	})
}

func (m Model) addPermissionRuleCmd(projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		rules, err := b.AddPermissionRule(ctx, projectID, tier, rule)
		return permissionRulesLoadedMsg{
			rules:  rules,
			notice: "Added " + string(rule.Action) + " rule: " + rule.DisplayName(),
			err:    err,
		}
	})
}

func (m Model) removePermissionRuleCmd(projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		rules, err := b.RemovePermissionRule(ctx, projectID, tier, rule)
		return permissionRulesLoadedMsg{
			rules:  rules,
			notice: "Removed rule: " + rule.DisplayName(),
			err:    err,
		}
	})
}

func (m Model) saveThemeCmd(theme string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return themeSavedMsg{theme: theme, err: b.SetTheme(ctx, theme)}
	})
}

func (m Model) saveToolCallVisibilityCmd(visibility string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return toolCallVisibilitySavedMsg{visibility: visibility, err: b.SetToolCallVisibility(ctx, visibility)}
	})
}

func (m Model) saveHiddenTagsCmd(seq uint64, tags, previous []string) tea.Cmd {
	cloned := slices.Clone(tags)
	prev := slices.Clone(previous)
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return hiddenTagsSavedMsg{seq: seq, tags: cloned, previous: prev, err: b.SetHiddenTags(ctx, cloned)}
	})
}

func (m Model) discoverModelsCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return modelsDiscoveredMsg{discovered: b.DiscoverProviderModels(ctx)}
	})
}

func (m Model) loadACPRegistryCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		agents, err := b.ListACPRegistryAgents(ctx)
		return acpRegistryLoadedMsg{agents: agents, err: err}
	})
}

func (m Model) installACPRegistryAgentCmd(agentID string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		probe, err := b.InstallACPRegistryAgent(ctx, agentID)
		return acpAgentInstalledMsg{agentID: agentID, probe: probe, err: err}
	})
}

func (m Model) prepareProviderLoginCmd(instanceID domain.ProviderInstanceID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		plan, err := b.PrepareProviderLogin(ctx, instanceID)
		return providerLoginPlanMsg{instanceID: instanceID, plan: plan, err: err}
	})
}

func (m Model) authenticateProviderCmd(instanceID domain.ProviderInstanceID, methodID string, saveMethod bool) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, probe, err := b.AuthenticateProvider(ctx, instanceID, methodID, saveMethod)
		return providerAuthFinishedMsg{instanceID: instanceID, result: res, probe: probe, err: err}
	})
}

func (m Model) setProviderSecretEnvCmd(instanceID domain.ProviderInstanceID, envVar, value, methodID string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		probe, err := b.SetProviderSecretEnv(ctx, instanceID, envVar, value, methodID, true)
		return providerSecretSavedMsg{instanceID: instanceID, envVar: envVar, probe: probe, err: err}
	})
}

func (m Model) checkProviderAuthStatusCmd(instanceID domain.ProviderInstanceID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		probe, err := b.ProbeProvider(ctx, instanceID)
		return providerAuthStatusCheckedMsg{instanceID: instanceID, probe: probe, err: err}
	})
}

func (m Model) logoutProviderCmd(instanceID domain.ProviderInstanceID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		result, err := b.LogoutProvider(ctx, instanceID)
		return providerLogoutFinishedMsg{instanceID: instanceID, result: result, err: err}
	})
}

func (m Model) loadDoctorCmd(fix bool) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		report, err := b.Doctor(ctx, fix)
		return doctorLoadedMsg{report: report, fix: fix, err: err}
	})
}

func (m Model) signalProcessCmd(pid int, startTimeMs int64, sig proc.SignalKind) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, err := b.SignalProcess(ctx, service.SignalProcessInput{
			PID:         pid,
			StartTimeMs: startTimeMs,
			Signal:      sig,
		})
		return processSignaledMsg{result: res, err: err}
	})
}

func (m Model) prepareTriageCmd() tea.Cmd {
	backend, ctx := m.backend, m.ctx
	offlineBuilder := m.offlineTriage
	homeDir := m.defaultConfig.HomeDir
	connected := backend != nil && m.connState == ConnectionConnected
	return func() tea.Msg {
		var backendErr error
		if connected {
			bundle, err := backend.PrepareTriage(ctx)
			if err == nil {
				return triagePreparedMsg{bundle: bundle, offline: bundle.Offline}
			}
			backendErr = err
		} else {
			backendErr = errors.New("triage unavailable without a connected backend")
		}
		if offlineBuilder != nil {
			bundle, offlineErr := offlineBuilder(ctx, homeDir, backendErr)
			if offlineErr == nil {
				bundle.Offline = true
				return triagePreparedMsg{bundle: bundle, offline: true}
			}
			return triagePreparedMsg{err: offlineErr}
		}
		return triagePreparedMsg{err: backendErr}
	}
}

func (m Model) loadThreadCmd(threadID domain.ThreadID) tea.Cmd {
	return m.loadThreadRevisionCmd(threadID, m.nextRevision())
}

func (m Model) loadThreadRevisionCmd(threadID domain.ThreadID, revision uint64) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.GetThread(ctx, threadID)
		return threadLoadedMsg{threadID: threadID, projection: proj, revision: revision, err: err}
	})
}

func (m Model) subscribeCmd(withSnapshot bool) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		ch, unsub, err := b.Subscribe(ctx)
		msg := subscribedMsg{ch: ch, unsub: unsub, err: err, withSnapshot: withSnapshot}
		if withSnapshot {
			snap, snapErr := b.LoadSnapshot(ctx)
			msg.snapshot = snapshotLoadedMsg{snapshot: snap, err: snapErr}
		}
		return msg
	})
}

func (m Model) createThreadCmd(input CreateThreadInput, lost restore, background bool) tea.Cmd {
	revision, origin := m.nextRevision(), m.origin()
	if !lost.hasOrigin {
		lost.origin, lost.hasOrigin = origin, true
	}
	m.draftStore.Pin(input.AttachmentPaths)
	id := input.ModelSelection.InstanceID
	current := m.findProvider(id)
	recheck := current != nil && !current.Available && (!current.Installed || current.AuthRequired)
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		result := threadCreatedMsg{revision: revision, origin: origin, background: background, lost: lost}
		if recheck {
			probe, err := b.ProbeProvider(ctx, id)
			if err != nil {
				result.err = err
				return result
			}
			result.probe = &probe
			if !probe.Available {
				result.err = fmt.Errorf("%s is unavailable. Choose another provider with /models or run /doctor", providerName(probe))
				if probe.AuthRequired {
					result.err = fmt.Errorf("sign in with /login %s before sending", id)
				}
				return result
			}
		}
		result.projection, result.err = b.CreateThread(ctx, input)
		return result
	})
}

func (m Model) forkThreadCmd(input ForkThreadInput, prompt string) tea.Cmd {
	revision, origin := m.nextRevision(), m.origin()
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.ForkThread(ctx, input)
		return threadForkedMsg{projection: proj, prompt: prompt, revision: revision, origin: origin, err: err}
	})
}

func (m Model) renameThreadCmd(threadID domain.ThreadID, title string) tea.Cmd {
	return m.dispatchCmd("Renamed thread", choices.RenameThread(threadID, title))
}

func (m Model) updateThreadTagsCmd(threadID domain.ThreadID, tags []string) tea.Cmd {
	return m.dispatchCmd("Updated tags", choices.UpdateTags(threadID, tags))
}

func (m Model) interruptActiveRunCmd(reason string) tea.Cmd {
	shell := domain.ThreadShell{ID: m.activeThreadID}
	if id := m.activeRunID(); id != "" {
		shell.ActiveRunID = &id
	}
	cmd, action, err := choices.StopCommand(shell, reason, m.stopUnresponsive())
	if err != nil {
		return m.setToast(toastError, formatError(err))
	}
	notice := map[string]string{"force stopped": "Force stopped", "interrupted": "Interrupt requested", "stopped": "Thread stopped"}
	return m.dispatchActionCmd(notice[action], false, cmd)
}

func (m Model) implementPlanCmd(threadID domain.ThreadID, plan, prompt string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		if _, err := b.Dispatch(ctx, choices.InteractionMode(threadID, domain.InteractionModeDefault)); err != nil {
			return actionResultMsg{err: err, lost: restore{plan: plan}}
		}
		sendErr := b.SendMessage(ctx, SendMessageInput{
			ThreadID:     threadID,
			Text:         prompt,
			DispatchMode: domain.DispatchStartImmediately,
		})
		if sendErr != nil {
			_, revertErr := b.Dispatch(ctx, choices.InteractionMode(threadID, domain.InteractionModePlan))
			sendErr = errors.Join(sendErr, revertErr)
		}
		return actionResultMsg{err: sendErr, reload: true, lost: restore{plan: plan}}
	})
}

func (m Model) applySelectionCmd(threadID domain.ThreadID, sel domain.ModelSelection, switchProvider bool, notice string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		var err error
		defaultNotice := "Model set to " + cmp.Or(sel.Model, "provider default")
		if switchProvider {
			err = b.SwitchProvider(ctx, threadID, sel)
			defaultNotice = fmt.Sprintf("Switched provider to %s", sel.InstanceID)
		} else {
			_, err = b.Dispatch(ctx, choices.SelectModel(threadID, sel))
		}
		if notice != "" && err == nil {
			defaultNotice = notice
		}
		return actionResultMsg{notice: defaultNotice, err: err, reload: true}
	})
}

func (m Model) switchProviderWithModesCmd(
	threadID domain.ThreadID,
	sel domain.ModelSelection,
	runtimeMode *domain.RuntimeMode,
	interactionMode *domain.InteractionMode,
	notice string,
) tea.Cmd {
	cmd := domain.ProviderSwitchCommand{
		BaseCommand:     domain.NewBaseCommand(threadID, domain.CmdProviderSwitch),
		ModelSelection:  sel,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
	}
	return m.dispatchActionCmd(notice, true, cmd)
}

func (m Model) respondRuntimeRequestCmd(cmd domain.RuntimeRequestRespondCommand) tea.Cmd {
	return m.dispatchActionCmd("", true, cmd)
}

func (m Model) respondQuestionCmd(input RespondRuntimeRequestInput) tea.Cmd {
	pinned := flattenAttachmentMap(input.AnswerAttachmentPaths)
	m.draftStore.Pin(pinned)
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return actionResultMsg{err: b.RespondRuntimeRequest(ctx, input), reload: true, pinnedFiles: pinned}
	})
}

func (m Model) loadGitStatusCmd(workdir string) tea.Cmd {
	git, ctx := m.workspaceGit, m.ctx
	return func() tea.Msg {
		status, err := git.InspectWorkspaceGit(ctx, workdir)
		return gitStatusLoadedMsg{workdir: workdir, status: status, err: err}
	}
}

func (m Model) loadUsageCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		limits, err := b.UsageLimits(ctx, "")
		if err != nil {
			return usageLoadedMsg{err: err}
		}
		r24, err := b.UsageReport(ctx, usage.Query{Window: usage.Window24h})
		if err != nil {
			return usageLoadedMsg{limits: limits, err: err}
		}
		r7, err := b.UsageReport(ctx, usage.Query{Window: usage.Window7d})
		if err != nil {
			return usageLoadedMsg{limits: limits, report24h: &r24, err: err}
		}
		return usageLoadedMsg{limits: limits, report24h: &r24, report7d: &r7}
	})
}

func (m Model) loadWorkflowsCmd(projectID domain.ProjectID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		wfs, err := b.ListWorkflows(ctx, projectID)
		return workflowsLoadedMsg{projectID: projectID, workflows: wfs, err: err}
	})
}

func (m Model) loadWorkflowDefsCmd(projectID domain.ProjectID) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		defs, err := b.ListWorkflowDefs(ctx, projectID)
		return workflowDefsLoadedMsg{projectID: projectID, defs: defs, err: err}
	})
}

func (m Model) startWorkflowCmd(projectID domain.ProjectID, name string, inputs map[string]any) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		overview, err := b.StartWorkflow(ctx, projectID, name, inputs)
		return workflowStartedMsg{projectID: projectID, workflow: overview, err: err}
	})
}

func (m Model) cancelWorkflowCmd(runID domain.WorkflowRunID, reason string) tea.Cmd {
	return m.actionCmd("Workflow cancelled", true, func(ctx context.Context, b Backend) error {
		return b.CancelWorkflow(ctx, runID, reason)
	})
}

func (m Model) answerWorkflowAskCmd(input AnswerWorkflowAskInput) tea.Cmd {
	return m.actionCmd(fmt.Sprintf("Answered workflow ask: %s", input.Choice), true, func(ctx context.Context, b Backend) error {
		return b.AnswerWorkflowAsk(ctx, input)
	})
}

func (m Model) resumeWorkflowCmd(runID domain.WorkflowRunID) tea.Cmd {
	return m.actionCmd("Workflow resumed", true, func(ctx context.Context, b Backend) error {
		return b.ResumeWorkflow(ctx, runID)
	})
}

func waitForEventCmd(ch <-chan Event) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		return backendEventMsg{event: ev, ok: ok}
	}
}

func mergeDiscoveredProviders(existing []provider.ProbeResult, discovered map[domain.ProviderInstanceID]provider.ProbeResult) []provider.ProbeResult {
	if len(discovered) == 0 {
		return existing
	}
	out := slices.Clone(existing)
	seen := make(map[domain.ProviderInstanceID]bool, len(existing))
	for i, p := range out {
		seen[p.InstanceID] = true
		disc, ok := discovered[p.InstanceID]
		if !ok {
			continue
		}
		if len(disc.Models) > 0 {
			p.Models = slices.Clone(disc.Models)
		}
		p.DefaultModel = cmp.Or(disc.DefaultModel, p.DefaultModel)
		p.Version = cmp.Or(disc.Version, p.Version)
		p.DisplayName = cmp.Or(disc.DisplayName, p.DisplayName)
		p.Available, p.Installed = disc.Available, disc.Installed
		if len(disc.Capabilities.RuntimePolicy.SupportedRuntimeModes) > 0 {
			p.Capabilities = disc.Capabilities
		}
		out[i] = p
	}
	for id, disc := range discovered {
		if !seen[id] {
			out = append(out, disc)
		}
	}
	return out
}
