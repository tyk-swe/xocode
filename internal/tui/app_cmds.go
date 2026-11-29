package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type paneRect struct {
	x int
	y int
	w int
	h int
}

func (r paneRect) contains(px, py int) bool {
	return r.w > 0 && r.h > 0 && px >= r.x && px < r.x+r.w && py >= r.y && py < r.y+r.h
}

type draftState struct {
	ProjectID       domain.ProjectID
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	UseWorktree     bool
	Branch          string
	BaseRef         string
}

type sessionModelSelection struct {
	ProviderID  domain.ProviderInstanceID
	Model       string
	Options     map[string]any
	RuntimeMode domain.RuntimeMode
}

type sidebarUndoAction struct {
	kind      string
	threadID  domain.ThreadID
	prevValue bool
	expiresAt time.Time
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
	modelsDiscoveredMsg struct {
		discovered map[domain.ProviderInstanceID]provider.ProbeResult
	}
	threadLoadedMsg struct {
		threadID   domain.ThreadID
		projection domain.ThreadProjection
		err        error
	}
	threadCreatedMsg struct {
		projection domain.ThreadProjection
		err        error
	}
	threadForkedMsg struct {
		projection domain.ThreadProjection
		err        error
	}
	threadMutatedMsg struct {
		projection domain.ThreadProjection
		notice     string
		err        error
	}
	workflowsLoadedMsg struct {
		workflows []WorkflowOverview
		err       error
	}
	diffLoadedMsg struct {
		threadID domain.ThreadID
		source   diffSourceMode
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
	}
	toastDismissMsg struct {
		id int
	}
	subscribedMsg struct {
		ch    <-chan Event
		unsub func()
		err   error
	}
	backendEventMsg struct {
		event Event
		ok    bool
	}
)

func (m Model) loadSnapshotCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		snap, err := backend.LoadSnapshot(ctx)
		return snapshotLoadedMsg{snapshot: snap, err: err}
	}
}

func (m Model) loadProvidersCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		provs, err := backend.ListProviders(ctx)
		return providersLoadedMsg{providers: provs, err: err}
	}
}

func (m Model) discoverModelsCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		return modelsDiscoveredMsg{discovered: backend.DiscoverProviderModels(ctx)}
	}
}

func (m Model) loadThreadCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.GetThread(ctx, threadID)
		return threadLoadedMsg{threadID: threadID, projection: proj, err: err}
	}
}

func (m Model) markThreadReadCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.MarkThreadRead(ctx, threadID)
		return threadMutatedMsg{projection: proj, err: err}
	}
}

func (m Model) createThreadCmd(input CreateThreadInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.CreateThread(ctx, input)
		return threadCreatedMsg{projection: proj, err: err}
	}
}

func (m Model) forkThreadCmd(input ForkThreadInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.ForkThread(ctx, input)
		return threadForkedMsg{projection: proj, err: err}
	}
}

func (m Model) renameThreadCmd(threadID domain.ThreadID, title string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.RenameThread(ctx, threadID, title)
		return threadMutatedMsg{projection: proj, notice: "Renamed thread", err: err}
	}
}

func (m Model) setThreadPinnedCmd(threadID domain.ThreadID, pinned bool, notice string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.SetThreadPinned(ctx, threadID, pinned)
		return threadMutatedMsg{projection: proj, notice: notice, err: err}
	}
}

func (m Model) setThreadSettledCmd(threadID domain.ThreadID, settled bool, notice string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.SetThreadSettled(ctx, threadID, settled)
		return threadMutatedMsg{projection: proj, notice: notice, err: err}
	}
}

func (m Model) archiveThreadCmd(threadID domain.ThreadID, archive bool, notice string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		var err error
		if archive {
			err = backend.ArchiveThread(ctx, threadID)
		} else {
			err = backend.UnarchiveThread(ctx, threadID)
		}
		return actionResultMsg{notice: notice, err: err, reload: true}
	}
}

func (m Model) deleteThreadCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.DeleteThread(ctx, threadID)
		return actionResultMsg{notice: "Thread deleted", err: err, reload: true}
	}
}

func (m Model) sendMessageCmd(input SendMessageInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SendMessage(ctx, input)
		notice := ""
		if err == nil {
			switch input.DispatchMode {
			case domain.DispatchQueueAfterActive:
				notice = "Message queued"
			case domain.DispatchSteerActive:
				notice = "Steer sent to active run"
			}
		}
		return actionResultMsg{notice: notice, err: err, reload: false}
	}
}

func (m Model) cancelQueuedRunCmd(threadID domain.ThreadID, runID domain.RunID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.CancelQueuedRun(ctx, threadID, runID)
		return threadMutatedMsg{projection: proj, notice: "Cancelled queued message", err: err}
	}
}

func (m Model) editQueuedRunCmd(input EditQueuedRunInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.EditQueuedRun(ctx, input)
		return threadMutatedMsg{projection: proj, notice: "Updated queued message", err: err}
	}
}

func (m Model) promoteQueuedRunCmd(threadID domain.ThreadID, queuedRunID domain.RunID, targetRunID domain.RunID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.PromoteQueuedRunToSteer(ctx, threadID, queuedRunID, targetRunID)
		return threadMutatedMsg{projection: proj, notice: "Promoted queued message to steer", err: err}
	}
}

func (m Model) interruptActiveRunCmd(reason string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	threadID := m.activeThreadID
	var runID domain.RunID
	if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
		runID = *shell.ActiveRunID
	}
	return func() tea.Msg {
		if runID == "" {
			err := backend.StopThread(ctx, threadID, reason)
			return actionResultMsg{notice: "Thread stopped", err: err}
		}
		err := backend.InterruptRun(ctx, threadID, runID, reason)
		return actionResultMsg{notice: "Interrupt requested", err: err}
	}
}

func (m Model) stopThreadCmd(threadID domain.ThreadID, reason string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.StopThread(ctx, threadID, reason)
		return actionResultMsg{notice: "Thread stopped", err: err}
	}
}

func (m Model) setRuntimeModeCmd(threadID domain.ThreadID, mode domain.RuntimeMode) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetRuntimeMode(ctx, threadID, mode)
		return actionResultMsg{notice: fmt.Sprintf("Permissions set to %s", permissionSpecForMode(mode).label), err: err, reload: true}
	}
}

func (m Model) setInteractionModeCmd(threadID domain.ThreadID, mode domain.InteractionMode) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetInteractionMode(ctx, threadID, mode)
		return actionResultMsg{notice: fmt.Sprintf("Interaction mode set to %s", mode), err: err, reload: true}
	}
}

func (m Model) implementPlanCmd(threadID domain.ThreadID, leavePlanMode bool, prompt string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		if leavePlanMode {
			if err := backend.SetInteractionMode(ctx, threadID, domain.InteractionModeDefault); err != nil {
				return actionResultMsg{err: err, reload: true}
			}
		}
		err := backend.SendMessage(ctx, SendMessageInput{
			ThreadID:     threadID,
			Text:         prompt,
			DispatchMode: domain.DispatchStartImmediately,
		})
		return actionResultMsg{err: err, reload: true}
	}
}

func applyEffortSlashOption(opts map[string]any, eff string) {
	delete(opts, "reasoningEffort")
	if eff == "default" {
		delete(opts, "effort")
		return
	}
	opts["effort"] = eff
}

func applyFastSlashOption(opts map[string]any, fast bool) {
	delete(opts, "serviceTier")
	opts["fastMode"] = fast
}

func (m Model) setModelSelectionCmd(threadID domain.ThreadID, sel domain.ModelSelection) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetModelSelection(ctx, threadID, sel)
		return actionResultMsg{notice: fmt.Sprintf("Model set to %s", sel.Model), err: err, reload: true}
	}
}

func (m Model) switchProviderCmd(threadID domain.ThreadID, sel domain.ModelSelection) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SwitchProvider(ctx, threadID, sel)
		return actionResultMsg{notice: fmt.Sprintf("Switched provider to %s", sel.InstanceID), err: err, reload: true}
	}
}

func (m Model) applyModelPickerCmd(
	threadID domain.ThreadID,
	sel domain.ModelSelection,
	switchProvider bool,
	changeRuntimeMode bool,
	runtimeMode domain.RuntimeMode,
	runtimeModeBeforeSwitch bool,
) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		if switchProvider && changeRuntimeMode {
			if runtimeModeBeforeSwitch {
				if err := backend.SetRuntimeMode(ctx, threadID, runtimeMode); err != nil {
					return actionResultMsg{err: err, reload: true}
				}
				if err := backend.SwitchProvider(ctx, threadID, sel); err != nil {
					return actionResultMsg{err: err, reload: true}
				}
			} else {
				if err := backend.SwitchProvider(ctx, threadID, sel); err != nil {
					return actionResultMsg{err: err, reload: true}
				}
				if err := backend.SetRuntimeMode(ctx, threadID, runtimeMode); err != nil {
					return actionResultMsg{err: err, reload: true}
				}
			}
			return actionResultMsg{
				notice: fmt.Sprintf("Switched provider to %s (%s)", sel.InstanceID, permissionSpecForMode(runtimeMode).label),
				reload: true,
			}
		}
		if switchProvider {
			err := backend.SwitchProvider(ctx, threadID, sel)
			return actionResultMsg{notice: fmt.Sprintf("Switched provider to %s", sel.InstanceID), err: err, reload: true}
		}
		if err := backend.SetModelSelection(ctx, threadID, sel); err != nil {
			return actionResultMsg{err: err, reload: true}
		}
		if changeRuntimeMode {
			if err := backend.SetRuntimeMode(ctx, threadID, runtimeMode); err != nil {
				return actionResultMsg{err: err, reload: true}
			}
			return actionResultMsg{
				notice: fmt.Sprintf("Model set to %s (%s)", sel.Model, permissionSpecForMode(runtimeMode).label),
				reload: true,
			}
		}
		return actionResultMsg{notice: fmt.Sprintf("Model set to %s", sel.Model), reload: true}
	}
}

func (m Model) respondRuntimeRequestCmd(input RespondRuntimeRequestInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.RespondRuntimeRequest(ctx, input)
		return actionResultMsg{notice: "Response submitted", err: err, reload: true}
	}
}

func (m Model) dismissRuntimeRequestCmd(threadID domain.ThreadID, reqID domain.RuntimeRequestID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.DismissRuntimeRequest(ctx, threadID, reqID)
		return actionResultMsg{notice: "Request dismissed", err: err, reload: true}
	}
}

func (m Model) loadCheckpointDiffCmd(threadID domain.ThreadID, cpID domain.CheckpointID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.DiffCheckpoint(ctx, threadID, cpID)
		return diffLoadedMsg{threadID: threadID, source: diffSourceTurn, diff: diff, err: err}
	}
}

func (m Model) loadThreadDiffCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.DiffThread(ctx, threadID)
		return diffLoadedMsg{threadID: threadID, source: diffSourceTurn, diff: diff, err: err}
	}
}

func (m Model) loadUncommittedDiffCmd(threadID domain.ThreadID, workdir string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.UncommittedDiff(ctx, workdir)
		return diffLoadedMsg{threadID: threadID, source: diffSourceUncommitted, diff: &diff, err: err}
	}
}

func (m Model) loadBranchDiffCmd(threadID domain.ThreadID, workdir, baseRef string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.BranchDiff(ctx, workdir, baseRef)
		return diffLoadedMsg{threadID: threadID, source: diffSourceBranch, diff: &diff, err: err}
	}
}

func (m Model) loadRecentCommitsCmd(threadID domain.ThreadID, workdir string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		commits, err := backend.RecentCommits(ctx, workdir, 50)
		return commitsLoadedMsg{threadID: threadID, commits: commits, err: err}
	}
}

func (m Model) loadCommitDiffCmd(threadID domain.ThreadID, workdir, sha string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.CommitDiff(ctx, workdir, sha)
		return diffLoadedMsg{threadID: threadID, source: diffSourceCommits, diff: &diff, err: err}
	}
}

func (m Model) loadGitStatusCmd(workdir string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		status, err := backend.InspectWorkspaceGit(ctx, workdir)
		return gitStatusLoadedMsg{workdir: workdir, status: status, err: err}
	}
}

func (m Model) rollbackCheckpointCmd(input RollbackCheckpointInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.RollbackCheckpoint(ctx, input)
		notice := "Reverted conversation (files kept)"
		if input.RestoreFiles {
			notice = "Coordinated rollback (conversation + files) requested"
		}
		return actionResultMsg{notice: notice, err: err, reload: true}
	}
}

func (m Model) loadWorkflowsCmd(projectID domain.ProjectID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		wfs, err := backend.ListWorkflows(ctx, projectID)
		return workflowsLoadedMsg{workflows: wfs, err: err}
	}
}

func (m Model) answerWorkflowAskCmd(input AnswerWorkflowAskInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.AnswerWorkflowAsk(ctx, input)
		return actionResultMsg{notice: fmt.Sprintf("Answered workflow ask: %s", input.Choice), err: err, reload: true}
	}
}

func (m Model) resumeWorkflowCmd(runID domain.WorkflowRunID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.ResumeWorkflow(ctx, runID)
		return actionResultMsg{notice: "Workflow resumed", err: err, reload: true}
	}
}

func (m Model) subscribeCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		ch, unsub, err := backend.Subscribe(ctx)
		return subscribedMsg{ch: ch, unsub: unsub, err: err}
	}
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
	if idx := strings.IndexByte(clean, '\n'); idx >= 0 {
		clean = strings.TrimSpace(clean[:idx])
	}
	runes := []rune(clean)
	if len(runes) > 60 {
		return strings.TrimSpace(string(runes[:57])) + "..."
	}
	return clean
}

func mergeDiscoveredProviders(existing []provider.ProbeResult, discovered map[domain.ProviderInstanceID]provider.ProbeResult) []provider.ProbeResult {
	if len(discovered) == 0 {
		return existing
	}
	out := make([]provider.ProbeResult, len(existing))
	seen := make(map[domain.ProviderInstanceID]bool, len(existing))
	for i, p := range existing {
		seen[p.InstanceID] = true
		if disc, ok := discovered[p.InstanceID]; ok {
			merged := p
			if len(disc.Models) > 0 {
				merged.Models = append([]provider.ModelInfo(nil), disc.Models...)
			}
			if disc.DefaultModel != "" {
				merged.DefaultModel = disc.DefaultModel
			}
			if disc.Version != "" {
				merged.Version = disc.Version
			}
			if disc.DisplayName != "" {
				merged.DisplayName = disc.DisplayName
			}
			merged.Available = disc.Available
			merged.Installed = disc.Installed
			if len(disc.Capabilities.RuntimePolicy.SupportedRuntimeModes) > 0 {
				merged.Capabilities = disc.Capabilities
			}
			out[i] = merged
		} else {
			out[i] = p
		}
	}
	for id, disc := range discovered {
		if !seen[id] {
			out = append(out, disc)
		}
	}
	return out
}
