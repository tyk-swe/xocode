package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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
	modelsDiscoveredMsg struct {
		discovered map[domain.ProviderInstanceID]provider.ProbeResult
	}
	threadLoadedMsg struct {
		threadID   domain.ThreadID
		projection domain.ThreadProjection
		revision   uint64
		err        error
	}
	threadCreatedMsg struct {
		projection domain.ThreadProjection
		revision   uint64
		origin     viewOrigin
		err        error
		lost       restore
	}
	threadDeletedMsg struct {
		threadID domain.ThreadID
		err      error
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
	diffLoadedMsg struct {
		threadID domain.ThreadID
		source   diffSource
		diff     *checkpoint.DiffResult
		err      error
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
	actionResultMsg struct {
		notice string
		err    error
		reload bool
		lost   restore
	}
	subscribedMsg struct {
		ch       <-chan Event
		unsub    func()
		err      error
		snapshot snapshotLoadedMsg
	}
	backendEventMsg struct {
		event Event
		ok    bool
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

func (m Model) loadSnapshotCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		snap, err := b.LoadSnapshot(ctx)
		return snapshotLoadedMsg{snapshot: snap, err: err}
	})
}

func (m Model) addProjectCmd(path string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.AddProject(ctx, path)
		return projectAddedMsg{project: proj, err: err}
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

func (m Model) discoverModelsCmd() tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return modelsDiscoveredMsg{discovered: b.DiscoverProviderModels(ctx)}
	})
}

func (m Model) loadThreadCmd(threadID domain.ThreadID) tea.Cmd {
	revision := m.nextRevision()
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.GetThread(ctx, threadID)
		return threadLoadedMsg{threadID: threadID, projection: proj, revision: revision, err: err}
	})
}

func (m Model) createThreadCmd(input CreateThreadInput, lost restore) tea.Cmd {
	revision, origin := m.nextRevision(), m.origin()
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.CreateThread(ctx, input)
		return threadCreatedMsg{projection: proj, revision: revision, origin: origin, err: err, lost: lost}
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
	return m.mutateCmd("Renamed thread", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.RenameThread(ctx, threadID, title)
	})
}

func (m Model) interruptActiveRunCmd(reason string) tea.Cmd {
	threadID, runID := m.activeThreadID, m.activeRunID()
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		if runID == "" {
			return actionResultMsg{notice: "Thread stopped", err: b.StopThread(ctx, threadID, reason)}
		}
		return actionResultMsg{notice: "Interrupt requested", err: b.InterruptRun(ctx, threadID, runID, reason)}
	})
}

func (m Model) implementPlanCmd(threadID domain.ThreadID, plan, prompt string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		if err := b.SetInteractionMode(ctx, threadID, domain.InteractionModeDefault); err != nil {
			return actionResultMsg{err: err, lost: restore{plan: plan}}
		}
		sendErr := b.SendMessage(ctx, SendMessageInput{
			ThreadID:     threadID,
			Text:         prompt,
			DispatchMode: domain.DispatchStartImmediately,
		})
		if sendErr != nil {
			sendErr = errors.Join(sendErr, b.SetInteractionMode(ctx, threadID, domain.InteractionModePlan))
		}
		return actionResultMsg{err: sendErr, reload: true, lost: restore{plan: plan}}
	})
}

func (m Model) applySelectionCmd(threadID domain.ThreadID, sel domain.ModelSelection, switchProvider bool, mode domain.RuntimeMode, notice string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		if mode != "" {
			if err := b.SetRuntimeMode(ctx, threadID, mode); err != nil {
				return actionResultMsg{err: err, reload: true}
			}
		}
		var err error
		defaultNotice := "Model set to " + sel.Model
		if switchProvider {
			err = b.SwitchProvider(ctx, threadID, sel)
			defaultNotice = fmt.Sprintf("Switched provider to %s", sel.InstanceID)
		} else {
			err = b.SetModelSelection(ctx, threadID, sel)
		}
		if mode != "" {
			defaultNotice = fmt.Sprintf("%s (%s)", defaultNotice, permissionSpecForMode(mode).label)
		}
		if notice != "" && err == nil {
			defaultNotice = notice
		}
		return actionResultMsg{notice: defaultNotice, err: err, reload: true}
	})
}

func (m Model) respondRuntimeRequestCmd(input RespondRuntimeRequestInput) tea.Cmd {
	return m.actionCmd("", true, func(ctx context.Context, b Backend) error {
		return b.RespondRuntimeRequest(ctx, input)
	})
}

func (m Model) loadGitStatusCmd(workdir string) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		status, err := b.InspectWorkspaceGit(ctx, workdir)
		return gitStatusLoadedMsg{workdir: workdir, status: status, err: err}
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

func (m Model) startWorkflowCmd(projectID domain.ProjectID, nameOrPath string, inputs map[string]any) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		overview, err := b.StartWorkflow(ctx, projectID, nameOrPath, inputs)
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

func normalizeRuntimeModeArg(arg string) domain.RuntimeMode {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "supervised", "approval", "approval-required":
		return domain.RuntimeModeApprovalRequired
	case "auto-edit", "auto-edits", "auto-accept-edits":
		return domain.RuntimeModeAutoAcceptEdits
	case "auto":
		return domain.RuntimeModeAuto
	case "full", "full-access":
		return domain.RuntimeModeFullAccess
	default:
		return domain.RuntimeMode(arg)
	}
}

func deriveTitleFromPrompt(prompt string) string {
	clean := strings.TrimSpace(prompt)
	if clean == "" {
		return "New Thread"
	}
	if first, _, ok := strings.Cut(clean, "\n"); ok {
		clean = strings.TrimSpace(first)
	}
	if runes := []rune(clean); len(runes) > 60 {
		return strings.TrimSpace(string(runes[:57])) + "..."
	}
	return clean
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
