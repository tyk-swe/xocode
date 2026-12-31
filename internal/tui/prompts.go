package tui

import (
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dock"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
)

const (
	promptGuard           = 500 * time.Millisecond
	minTranscriptRows     = 3
	planImplementPreamble = "Implement the following proposed plan:\n\n"
	planRefinePrefix      = "Refine plan: "
)

func pendingRequest(projection *domain.ThreadProjection) (domain.RuntimeRequest, bool) {
	i := slices.IndexFunc(projection.RuntimeRequests, func(r domain.RuntimeRequest) bool {
		return r.Status == domain.RuntimeRequestPending && !r.AnswerByMessage()
	})
	if i < 0 {
		i = slices.IndexFunc(projection.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.Status == domain.RuntimeRequestPending })
	}
	if i < 0 {
		return domain.RuntimeRequest{}, false
	}
	return projection.RuntimeRequests[i], true
}

func requestItem(projection *domain.ThreadProjection, id *domain.TurnItemID) *domain.TurnItem {
	if id == nil {
		return nil
	}
	items := transcript.Items(*projection)
	i := slices.IndexFunc(items, func(item *domain.TurnItem) bool { return item.ID == *id })
	if i < 0 {
		return nil
	}
	return items[i]
}

func (m Model) readyPlan() (string, string, bool) {
	p := m.activeProj
	if m.draftMode || p == nil || p.Thread.InteractionMode != domain.InteractionModePlan {
		return "", "", false
	}
	shell := m.activeShell()
	if shell == nil || shell.ActiveRunID != nil || shell.QueuedRunCount > 0 || shell.LatestRunID == nil {
		return "", "", false
	}
	latest := func(run *domain.RunID) bool { return run != nil && *run == *shell.LatestRunID }
	for _, plan := range slices.Backward(p.Plans) {
		open := plan.Status == domain.PlanStatusDraft || plan.Status == domain.PlanStatusActive
		markdown := transcript.PlanMarkdown(plan.Markdown, plan.Steps, plan.Explanation)
		if plan.Kind == domain.PlanKindProposedPlan && open && latest(plan.RunID) && markdown != "" {
			return string(plan.ID), markdown, true
		}
	}
	if slices.ContainsFunc(p.Plans, func(plan domain.PlanArtifact) bool {
		return latest(plan.RunID) && plan.Kind == domain.PlanKindProposedPlan
	}) {
		return "", "", false
	}
	for _, item := range slices.Backward(transcript.Items(*p)) {
		markdown := transcript.PlanMarkdown(item.Markdown, item.Steps, item.Explanation)
		if item.Type == domain.TurnItemProposedPlan && item.Status != domain.TurnItemStatusCancelled && latest(item.RunID) && markdown != "" {
			return string(item.ID), markdown, true
		}
	}
	return "", "", false
}

func (m Model) currentPrompt() (dock.Prompt, tea.Cmd) {
	if m.draftMode || m.activeProj == nil {
		return nil, nil
	}
	if request, ok := pendingRequest(m.activeProj); ok {
		key := string(request.ID)
		if request.Kind == domain.RequestKindUserInput {
			if shown, ok := m.prompt.(dock.Question); ok && shown.Key() == key {
				return shown.Refresh(request), nil
			}
			if saved, ok := m.questionDrafts[request.ID]; ok {
				return saved.Refresh(request), nil
			}
			if snap, ok := m.savedQuestionDrafts[request.ID]; ok {
				return dock.RestoreQuestion(m.palette, request, m.activeWorkspaceDir(), snap)
			}
			return dock.NewQuestion(m.palette, request, m.activeWorkspaceDir())
		}
		if request.Kind == domain.RequestKindSecret {
			if shown, ok := m.prompt.(dock.Secret); ok && shown.Key() == key {
				return shown, nil
			}
			return dock.NewSecret(m.palette, request)
		}
		item := requestItem(m.activeProj, request.ToolItemID)
		if shown, ok := m.prompt.(dock.Permission); ok && shown.Key() == key {
			return shown.Refresh(request, item), nil
		}
		return dock.NewPermission(m.palette, request, item, m.activeWorkspaceDir()), nil
	}
	key, _, ok := m.readyPlan()
	if !ok || m.hiddenPlans[key] || !m.composer.Empty() {
		return nil, nil
	}
	if shown, ok := m.prompt.(dock.Plan); ok && shown.Key() == key {
		return shown, nil
	}
	return dock.NewPlan(m.palette, key), nil
}

func (m Model) syncPrompt() (Model, tea.Cmd) {
	hadPrompt := m.prompt != nil
	var prevKey string
	var prevFull bool
	if hadPrompt {
		prevKey = m.prompt.Key()
		prevFull = m.prompt.Fullscreen()
	}
	next, cmd := m.currentPrompt()
	appeared := next != nil && (!hadPrompt || prevKey != next.Key())
	if q, ok := m.prompt.(dock.Question); ok && (next == nil || appeared) {
		m = m.saveQuestion(q)
	}
	if q, ok := next.(dock.Question); ok && appeared {
		id := domain.RuntimeRequestID(q.Key())
		if len(m.questionDrafts) > 0 {
			m.questionDrafts = maps.Clone(m.questionDrafts)
			delete(m.questionDrafts, id)
		}
		if len(m.savedQuestionDrafts) > 0 {
			m.savedQuestionDrafts = maps.Clone(m.savedQuestionDrafts)
			delete(m.savedQuestionDrafts, id)
		}
	}
	m.prompt = next
	var notifyCmd tea.Cmd
	if appeared {
		m.promptShownAt = m.now()
		var hidden map[domain.ThreadID]struct{}
		if m.activeProj != nil {
			hidden = m.hiddenThreadIDs(domain.BuildThreadShell(*m.activeProj))
		} else {
			hidden = m.hiddenThreadIDs()
		}
		m.notifications, notifyCmd = m.notifications.observePrompt(m.activeProj, next, hidden, m.defaultConfig.Notifications, m.focused, m.getenv)
	}
	needsLayout := appeared || hadPrompt != (next != nil) || (next != nil && next.Fullscreen() != prevFull)
	if !needsLayout && next != nil {
		nextHeight := min(len(next.View(m.promptSize(m.composerRect.w))), max(m.height-statusRows, 1))
		needsLayout = nextHeight != m.composerRect.h
	}
	if needsLayout {
		m.recalculateLayout()
	}
	return m, tea.Batch(cmd, notifyCmd)
}

func (m Model) promptArmed() bool {
	return !m.now().Before(m.promptShownAt.Add(promptGuard))
}

func (m Model) promptSize(width int) dock.Size {
	height := m.height - statusRows
	if m.prompt == nil || !m.prompt.Fullscreen() {
		height -= minTranscriptRows + min(len(m.queuedRuns()), 1)
	}
	return dock.Size{Width: width, Height: max(height, 1)}
}

func (m Model) hidePlan(key string, hidden bool) Model {
	plans := maps.Clone(m.hiddenPlans)
	if plans == nil {
		plans = map[string]bool{}
	}
	plans[key] = hidden
	m.hiddenPlans = plans
	return m
}

func (m Model) handlePromptKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if p, ok := m.prompt.(dock.Permission); ok && !p.Editing() && msg.Text != "" && !m.promptArmed() {
		m.promptShownAt = m.now()
		return m, nil
	}
	if m.prompt.Editing() && msg.Text == "" {
		if id, ok := m.binding(keymap.Global, msg.String()); ok {
			return m.run(id, SlashCommand{})
		}
	}
	if q, ok := m.prompt.(dock.Question); ok && q.Editing() {
		if id, ok := m.binding(keymap.Composer, msg.String()); ok && id == keymap.InputPasteImage {
			reqID := domain.RuntimeRequestID(q.Key())
			if msg.String() == "ctrl+v" {
				fallback := msg
				return m, m.pasteClipboardImageCmd(&fallback, reqID)
			}
			return m, m.pasteClipboardImageCmd(nil, reqID)
		}
	}
	m, cmd, handled := m.updatePrompt(msg)
	if handled {
		return m, cmd
	}
	if id, ok := m.binding(keymap.Global, msg.String()); ok {
		m, run := m.run(id, SlashCommand{})
		return m, tea.Batch(cmd, run)
	}
	if m.prompt != nil {
		if id, ok := m.binding(keymap.Composer, msg.String()); ok && !editsDraft(id) {
			m, run := m.run(id, SlashCommand{})
			return m, tea.Batch(cmd, run)
		}
		return m, cmd
	}
	m, typed := m.handleEditorKey(msg)
	return m, tea.Batch(cmd, typed)
}

func (m Model) updatePrompt(msg tea.Msg) (Model, tea.Cmd, bool) {
	next, result := m.prompt.Update(msg, m.promptSize(m.composerRect.w), m.promptArmed())
	m.prompt = next
	if m.prompt != nil && m.composerRect.w > 0 {
		nextHeight := min(len(m.prompt.View(m.promptSize(m.composerRect.w))), max(m.height-statusRows, 1))
		if nextHeight != m.composerRect.h {
			m.recalculateLayout()
		}
	}
	m, cmd := m.applyPromptResult(result)
	return m, cmd, result.Handled
}

func (m Model) clickPrompt(x, y int) (Model, tea.Cmd) {
	_, hidden := m.promptLines(m.composerRect.w, m.composerRect.h)
	next, result := m.prompt.Click(x-m.composerRect.x, y-m.composerRect.y+hidden, m.promptSize(m.composerRect.w), m.promptArmed())
	m.prompt = next
	return m.applyPromptResult(result)
}

func (m Model) promptLines(width, height int) ([]string, int) {
	lines := m.prompt.View(m.promptSize(width))
	hidden := max(len(lines)-height, 0)
	return lines[hidden:], hidden
}

func editsDraft(id keymap.ID) bool {
	return id == keymap.InputStash || id == keymap.InputNewline || id == keymap.InputAlternate || id == keymap.InputBackground || id == keymap.InputPasteImage
}

func (m Model) applyPromptResult(result dock.Result) (Model, tea.Cmd) {
	switch outcome := result.Outcome.(type) {
	case dock.Decided:
		m.promptShownAt = m.now()
		return m, tea.Batch(result.Cmd, m.respondRuntimeRequestCmd(domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.NewBaseCommand(outcome.ThreadID, domain.CmdRuntimeRequestRespond),
			RequestID:   outcome.RequestID,
			Decision:    &outcome.Decision,
			Feedback:    outcome.Feedback,
		}))
	case dock.Answered:
		m.promptShownAt = m.now()
		m = m.withoutQuestionDraft(outcome.RequestID)
		return m, tea.Batch(result.Cmd, m.respondQuestionCmd(RespondRuntimeRequestInput{
			ThreadID:              outcome.ThreadID,
			RequestID:             outcome.RequestID,
			Answers:               outcome.Answers,
			AnswerAttachmentPaths: outcome.AnswerAttachmentPaths,
		}))
	case dock.Dismissed:
		m.promptShownAt = m.now()
		m = m.withoutQuestionDraft(outcome.RequestID)
		cancel := domain.ApprovalCancel
		return m, tea.Batch(result.Cmd, m.respondRuntimeRequestCmd(domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.NewBaseCommand(outcome.ThreadID, domain.CmdRuntimeRequestRespond),
			RequestID:   outcome.RequestID,
			Decision:    &cancel,
			Feedback:    "Dismissed by user",
		}))
	case dock.PlanChosen:
		key, markdown, ok := m.readyPlan()
		if !ok || key != outcome.Plan {
			return m, result.Cmd
		}
		m, cmd := m.hidePlan(key, true).implementPlan(outcome.Action, key, markdown)
		m, sync := m.syncPrompt()
		return m, tea.Batch(result.Cmd, cmd, sync)
	case dock.PlanClosed:
		m, sync := m.hidePlan(outcome.Plan, true).syncPrompt()
		return m, tea.Batch(result.Cmd, sync)
	}
	return m, result.Cmd
}

func (m Model) implementPlan(action dock.PlanAction, key, markdown string) (Model, tea.Cmd) {
	prompt := planImplementPreamble + markdown
	thread := m.activeProj.Thread
	switch action {
	case dock.PlanImplement:
		return m, m.implementPlanCmd(thread.ID, key, prompt)
	case dock.PlanImplementInWorktree:
		return m, m.createThreadCmd(CreateThreadInput{
			ProjectID:       m.activeProjectID(),
			Title:           choices.Title("Implement plan: "+firstLinePreview(markdown, 40), nil),
			GenerateTitle:   true,
			ModelSelection:  thread.ModelSelection,
			RuntimeMode:     thread.RuntimeMode,
			InteractionMode: domain.InteractionModeDefault,
			UseWorktree:     true,
			InitialMessage:  prompt,
		}, restore{plan: key}, false)
	default:
		return m.withComposer(m.composer.SetValue(planRefinePrefix)), nil
	}
}

type restore struct {
	freshContext         bool
	draft                composer.Draft
	plan                 string
	origin               viewOrigin
	hasOrigin            bool
	label                string
	editingRun           domain.RunID
	editingAttachmentIDs []string
}

func (m Model) saveQuestion(q dock.Question) Model {
	id := domain.RuntimeRequestID(q.Key())
	if m.activeProj == nil || !slices.ContainsFunc(m.activeProj.RuntimeRequests, func(req domain.RuntimeRequest) bool {
		return req.ID == id && req.Status == domain.RuntimeRequestPending
	}) {
		if q.HasDraft() {
			m = m.markQuestionDraftDirty(id)
		}
		return m
	}
	if len(m.savedQuestionDrafts) > 0 {
		if _, ok := m.savedQuestionDrafts[id]; ok {
			m.savedQuestionDrafts = maps.Clone(m.savedQuestionDrafts)
			delete(m.savedQuestionDrafts, id)
		}
	}
	drafts := map[domain.RuntimeRequestID]dock.Question{id: q}
	maps.Copy(drafts, m.questionDrafts)
	m.questionDrafts = drafts
	return m
}

func (m Model) withoutQuestionDraft(id domain.RuntimeRequestID) Model {
	if _, ok := m.questionDrafts[id]; ok {
		m.questionDrafts = maps.Clone(m.questionDrafts)
		delete(m.questionDrafts, id)
	}
	if _, ok := m.savedQuestionDrafts[id]; ok {
		m.savedQuestionDrafts = maps.Clone(m.savedQuestionDrafts)
		delete(m.savedQuestionDrafts, id)
	}
	return m.markQuestionDraftDirty(id)
}

func (m Model) currentDraft() restore {
	return restore{draft: m.composer.Draft(), freshContext: m.freshContext, editingRun: m.editingQueuedRunID, editingAttachmentIDs: m.editingAttachmentIDs}
}

func (m Model) leaveThread() Model {
	if m.activeThreadID == "" {
		if m.draftMode {
			m.savedNewThreadDraft = m.currentNewThreadDraft()
		}
		return m.withComposer(m.composer.StashDraft())
	}
	saved := m.currentDraft()
	if q, ok := m.prompt.(dock.Question); ok {
		m = m.saveQuestion(q)
	}
	if !saved.draft.Empty() || saved.freshContext || saved.editingRun != "" {
		m = m.setThreadDraft(m.activeThreadID, saved)
	} else if m.activeProj != nil {
		m = m.withoutThreadDraft(m.activeThreadID)
	}
	m.prompt = nil
	m.editingQueuedRunID, m.editingAttachmentIDs = "", nil
	m.composer = m.composer.Reset()
	m.recalculateLayout()
	return m
}

func (m Model) discardThreadDraft(threadID domain.ThreadID) (Model, tea.Cmd) {
	saved, ok := m.threadDrafts[threadID]
	if !ok {
		return m, nil
	}
	m = m.withoutThreadDraft(threadID).markThreadDraftDirty(threadID)
	return m, m.deleteTempSecretsCmd(saved.draft.TempSecretPaths())
}

func (m Model) setThreadDraft(threadID domain.ThreadID, draft restore) Model {
	next := make(map[domain.ThreadID]restore, len(m.threadDrafts)+1)
	for k, v := range m.threadDrafts {
		next[k] = v
	}
	next[threadID] = draft
	m.threadDrafts = next
	return m
}

func (m Model) withThreadDraft(threadID domain.ThreadID, draft restore) Model {
	return m.setThreadDraft(threadID, draft).markThreadDraftDirty(threadID)
}

func (m Model) withoutThreadDraft(threadID domain.ThreadID) Model {
	if _, ok := m.threadDrafts[threadID]; !ok {
		return m
	}
	next := make(map[domain.ThreadID]restore, len(m.threadDrafts))
	for k, v := range m.threadDrafts {
		if k != threadID {
			next[k] = v
		}
	}
	m.threadDrafts = next
	return m
}

func (m Model) canRestoreQueuedEdit(lost restore, err error) bool {
	if lost.editingRun == "" {
		return false
	}
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "not queued") || strings.Contains(lower, "no longer queued") || strings.Contains(lower, "not found") {
			return false
		}
	}
	if m.activeProj == nil || (lost.hasOrigin && lost.origin.thread != "" && m.activeProj.Thread.ID != lost.origin.thread) {
		return false
	}
	return slices.ContainsFunc(m.activeProj.Runs, func(r domain.Run) bool {
		return r.ID == lost.editingRun && r.Status == domain.RunStatusQueued
	})
}

func (m Model) recover(lost restore, err error) (Model, recoveryOutcome) {
	if lost.plan != "" {
		m = m.hidePlan(lost.plan, false)
	}
	if lost.draft.Empty() {
		return m, recoveryNone
	}
	if lost.editingRun != "" && !m.canRestoreQueuedEdit(lost, err) {
		draft := restore{draft: lost.draft, origin: lost.origin, hasOrigin: lost.hasOrigin}
		return m.enqueueDraftRecovery(draft, err), recoveryQueued
	}
	if lost.hasOrigin && lost.origin != m.origin() {
		if lost.origin.thread != "" && lost.editingRun == "" {
			if _, exists := m.threadDrafts[lost.origin.thread]; !exists {
				return m.withThreadDraft(lost.origin.thread, lost), recoveryStashed
			}
		}
		return m.enqueueDraftRecovery(lost, err), recoveryQueued
	}
	if lost.freshContext {
		m.freshContext = true
	}
	if m.composer.Empty() {
		m = m.withComposer(m.composer.Restore(lost.draft))
		if lost.editingRun != "" {
			m.editingQueuedRunID = lost.editingRun
			m.editingAttachmentIDs = lost.editingAttachmentIDs
		}
		return m, recoveryRestored
	}
	return m.enqueueDraftRecovery(lost, err), recoveryQueued
}
