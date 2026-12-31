package domain

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

type ThreadProjection struct {
	Thread           AppThread             `json:"thread"`
	Runs             []Run                 `json:"runs,omitempty"`
	Attempts         []RunAttempt          `json:"attempts,omitempty"`
	Nodes            []ExecutionNode       `json:"nodes,omitempty"`
	Subagents        []Subagent            `json:"subagents,omitempty"`
	ProviderSessions []ProviderSession     `json:"providerSessions,omitempty"`
	ProviderThreads  []ProviderThread      `json:"providerThreads,omitempty"`
	ProviderTurns    []ProviderTurn        `json:"providerTurns,omitempty"`
	RuntimeRequests  []RuntimeRequest      `json:"runtimeRequests,omitempty"`
	Messages         []ConversationMessage `json:"messages,omitempty"`
	Plans            []PlanArtifact        `json:"plans,omitempty"`
	TurnItems        []TurnItem            `json:"turnItems,omitempty"`
	CheckpointScopes []CheckpointScope     `json:"checkpointScopes,omitempty"`
	Checkpoints      []Checkpoint          `json:"checkpoints,omitempty"`
	ContextHandoffs  []ContextHandoff      `json:"contextHandoffs,omitempty"`
	ContextTransfers []ContextTransfer     `json:"contextTransfers,omitempty"`
	UpdatedAt        time.Time             `json:"updatedAt"`
}

type ShellThreadStatus string

const (
	ShellStatusIdle        ShellThreadStatus = "idle"
	ShellStatusPreparing   ShellThreadStatus = ShellThreadStatus(RunStatusPreparing)
	ShellStatusQueued      ShellThreadStatus = ShellThreadStatus(RunStatusQueued)
	ShellStatusStarting    ShellThreadStatus = ShellThreadStatus(RunStatusStarting)
	ShellStatusRunning     ShellThreadStatus = ShellThreadStatus(RunStatusRunning)
	ShellStatusWaiting     ShellThreadStatus = ShellThreadStatus(RunStatusWaiting)
	ShellStatusCompleted   ShellThreadStatus = ShellThreadStatus(RunStatusCompleted)
	ShellStatusInterrupted ShellThreadStatus = ShellThreadStatus(RunStatusInterrupted)
	ShellStatusFailed      ShellThreadStatus = ShellThreadStatus(RunStatusFailed)
	ShellStatusCancelled   ShellThreadStatus = ShellThreadStatus(RunStatusCancelled)
	ShellStatusRolledBack  ShellThreadStatus = ShellThreadStatus(RunStatusRolledBack)
)

type PendingRuntimeRequestSummary struct {
	ID        RuntimeRequestID `json:"id"`
	Kind      RequestKind      `json:"kind"`
	Prompt    string           `json:"prompt,omitempty"`
	CreatedAt time.Time        `json:"createdAt"`
}

type LatestVisibleMessageSummary struct {
	ID        MessageID   `json:"id"`
	Role      MessageRole `json:"role"`
	Text      string      `json:"text"`
	UpdatedAt time.Time   `json:"updatedAt"`
}

type ThreadStatusPill string

const (
	StatusPillNone      ThreadStatusPill = ""
	StatusPillApproval  ThreadStatusPill = "Approval"
	StatusPillInput     ThreadStatusPill = "Input"
	StatusPillWorking   ThreadStatusPill = "Working"
	StatusPillFailed    ThreadStatusPill = "Failed"
	StatusPillPlanReady ThreadStatusPill = "Plan Ready"
	StatusPillDone      ThreadStatusPill = "Done"
)

type ThreadShell struct {
	ID                        ThreadID                      `json:"id"`
	ProjectID                 ProjectID                     `json:"projectId"`
	Title                     string                        `json:"title"`
	Tags                      []string                      `json:"tags,omitempty"`
	ProviderInstanceID        ProviderInstanceID            `json:"providerInstanceId"`
	ModelSelection            ModelSelection                `json:"modelSelection"`
	RuntimeMode               RuntimeMode                   `json:"runtimeMode"`
	InteractionMode           InteractionMode               `json:"interactionMode"`
	Branch                    string                        `json:"branch,omitempty"`
	WorktreePath              string                        `json:"worktreePath,omitempty"`
	WorktreeOwned             bool                          `json:"worktreeOwned,omitempty"`
	RepoWorktrees             []ThreadRepoWorktree          `json:"repoWorktrees,omitempty"`
	WorktreeCleanedAt         *time.Time                    `json:"worktreeCleanedAt,omitempty"`
	UsesIsolatedWorktree      bool                          `json:"usesIsolatedWorktree,omitempty"`
	Lineage                   ThreadLineage                 `json:"lineage"`
	Group                     *ThreadGroup                  `json:"group,omitempty"`
	ForkedFrom                *ThreadForkOrigin             `json:"forkedFrom,omitempty"`
	WorkflowOrigin            *ThreadWorkflowOrigin         `json:"workflowOrigin,omitempty"`
	ActiveProviderThreadID    *ProviderThreadID             `json:"activeProviderThreadId,omitempty"`
	LatestRunID               *RunID                        `json:"latestRunId,omitempty"`
	ActiveRunID               *RunID                        `json:"activeRunId,omitempty"`
	QueuedRunCount            int                           `json:"queuedRunCount"`
	HeldQueuedRunCount        int                           `json:"heldQueuedRunCount,omitempty"`
	Status                    ShellThreadStatus             `json:"status"`
	LastError                 string                        `json:"lastError,omitempty"`
	LastErrorClass            ProviderFailureClass          `json:"lastErrorClass,omitempty"`
	PendingRuntimeRequest     *PendingRuntimeRequestSummary `json:"pendingRuntimeRequest,omitempty"`
	LatestVisibleMessage      *LatestVisibleMessageSummary  `json:"latestVisibleMessage,omitempty"`
	HasActionablePlan         bool                          `json:"hasActionablePlan"`
	HasUnseenCompletion       bool                          `json:"hasUnseenCompletion,omitempty"`
	HasUnseenFailure          bool                          `json:"hasUnseenFailure,omitempty"`
	Pinned                    bool                          `json:"pinned,omitempty"`
	PinnedAt                  *time.Time                    `json:"pinnedAt,omitempty"`
	ManualOrder               int64                         `json:"manualOrder,omitempty"`
	Settled                   bool                          `json:"settled,omitempty"`
	SettledAt                 *time.Time                    `json:"settledAt,omitempty"`
	AutoSettleDisabled        bool                          `json:"autoSettleDisabled,omitempty"`
	AutoSettleDisabledAt      *time.Time                    `json:"autoSettleDisabledAt,omitempty"`
	SnoozedUntil              *time.Time                    `json:"snoozedUntil,omitempty"`
	AdditionalDirs            []string                      `json:"additionalDirs,omitempty"`
	Goal                      *ThreadGoal                   `json:"goal,omitempty"`
	ExplicitUnread            bool                          `json:"explicitUnread,omitempty"`
	LastReadAt                *time.Time                    `json:"lastReadAt,omitempty"`
	ItemCount                 int                           `json:"itemCount"`
	CheckpointCount           int                           `json:"checkpointCount"`
	SubagentCount             int                           `json:"subagentCount"`
	RunningTaskCount          int                           `json:"runningTaskCount,omitempty"`
	RunningNativeCount        int                           `json:"runningNativeCount,omitempty"`
	ActiveBackgroundWaitCount int                           `json:"activeBackgroundWaitCount,omitempty"`
	PromptCacheExpiresAt      *time.Time                    `json:"promptCacheExpiresAt,omitempty"`
	ActivityAt                time.Time                     `json:"activityAt"`
	CreatedAt                 time.Time                     `json:"createdAt"`
	UpdatedAt                 time.Time                     `json:"updatedAt"`
	ArchivedAt                *time.Time                    `json:"archivedAt,omitempty"`
	DeletedAt                 *time.Time                    `json:"deletedAt,omitempty"`
}

func (s ThreadShell) IsIsolatedWorktree() bool {
	return s.UsesIsolatedWorktree || strings.TrimSpace(s.WorktreePath) != "" || len(s.RepoWorktrees) > 0
}

func (s *ThreadShell) UnmarshalJSON(data []byte) error {
	type alias ThreadShell
	var raw struct {
		*alias
		Tags json.RawMessage `json:"tags,omitempty"`
	}
	raw.alias = (*alias)(s)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.Tags = DecodeStoredThreadTags(raw.Tags)
	return nil
}

func (s ThreadShell) StatusPill() ThreadStatusPill {
	if s.PendingRuntimeRequest != nil {
		if s.PendingRuntimeRequest.Kind == RequestKindUserInput {
			return StatusPillInput
		}
		return StatusPillApproval
	}
	if s.ActiveRunID != nil || s.ActiveBackgroundWaitCount > 0 || IsRunActive(RunStatus(s.Status)) {
		return StatusPillWorking
	}
	if s.HasUnseenFailure {
		return StatusPillFailed
	}
	if s.InteractionMode == InteractionModePlan && s.HasActionablePlan {
		return StatusPillPlanReady
	}
	if s.HasUnseenCompletion {
		return StatusPillDone
	}
	return StatusPillNone
}

func runFinishedAt(r *Run, fallback time.Time) time.Time {
	if r.CompletedAt != nil && !r.CompletedAt.IsZero() {
		return *r.CompletedAt
	}
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		return *r.StartedAt
	}
	if !r.RequestedAt.IsZero() {
		return r.RequestedAt
	}
	return fallback
}

func (p ThreadProjection) RunningSubagents() []Subagent {
	return slices.DeleteFunc(slices.Clone(p.Subagents), func(sub Subagent) bool { return !sub.IsRunning() })
}

func (p ThreadProjection) RunningTasks() []Subagent {
	return slices.DeleteFunc(slices.Clone(p.Subagents), func(sub Subagent) bool { return !sub.IsRunningTask() })
}

func (p ThreadProjection) VisibleTurnItems() []ProjectedTurnItem {
	hidden := HiddenRuns(p.Runs)
	visible := make([]ProjectedTurnItem, 0, len(p.TurnItems))
	for _, item := range p.TurnItems {
		if hidden(item.RunID) {
			continue
		}
		visible = append(visible, ProjectedTurnItem{
			Position:       len(visible),
			Visibility:     "local",
			SourceThreadID: p.Thread.ID,
			SourceItemID:   item.ID,
			Item:           item,
		})
	}
	return visible
}

func (p ThreadProjection) StopRequest(runID RunID) (TurnItem, bool) {
	i := slices.IndexFunc(p.TurnItems, func(item TurnItem) bool {
		return item.Type == TurnItemRunInterruptRequest && item.RunID != nil && *item.RunID == runID && item.Status != TurnItemStatusCancelled
	})
	if i < 0 {
		return TurnItem{}, false
	}
	return p.TurnItems[i], true
}

var slashCommand = regexp.MustCompile(`^/[^\s/]+(\s|$)`)

func IsSlashCommand(text string) bool {
	return slashCommand.MatchString(strings.TrimSpace(text))
}

func (m ConversationMessage) IsSlashCommand() bool {
	return len(m.Attachments) == 0 && IsSlashCommand(m.Text)
}

const CompactCommand = "/compact"

func (m ConversationMessage) IsCompactCommand() bool {
	return m.Role == MessageRoleUser && len(m.Attachments) == 0 && strings.EqualFold(strings.TrimSpace(m.Text), CompactCommand)
}

func (p ThreadProjection) RunPrompt(run Run) (ConversationMessage, bool) {
	i := slices.IndexFunc(p.Messages, func(m ConversationMessage) bool { return m.ID == run.UserMessageID })
	if i < 0 {
		return ConversationMessage{}, false
	}
	return p.Messages[i], true
}

func (p ThreadProjection) CompactsContext(run Run) bool {
	prompt, ok := p.RunPrompt(run)
	return ok && prompt.IsCompactCommand()
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (p ThreadProjection) UserActivityAt() time.Time {
	latest := later(p.Thread.CreatedAt, p.Thread.UpdatedAt)
	for _, message := range p.Messages {
		if message.Role == MessageRoleUser && message.CreationSource != CreationSourceSystem {
			latest = later(latest, later(message.CreatedAt, message.UpdatedAt))
		}
	}
	return latest
}

func (p ThreadProjection) ActivityAt() time.Time {
	latest := p.UserActivityAt()
	if p.Thread.SnoozedUntil != nil {
		latest = later(latest, *p.Thread.SnoozedUntil)
	}
	systemCompactions := make(map[MessageID]bool)
	for _, message := range p.Messages {
		if message.CreationSource == CreationSourceSystem && message.IsCompactCommand() {
			systemCompactions[message.ID] = true
		}
	}
	for _, run := range p.Runs {
		if systemCompactions[run.UserMessageID] {
			continue
		}
		latest = later(latest, run.RequestedAt)
		if run.CompletedAt != nil {
			latest = later(latest, *run.CompletedAt)
		}
	}
	return latest
}

func (p ThreadProjection) ActiveContextUsage() TokenUsage {
	i := slices.IndexFunc(p.ProviderThreads, func(pt ProviderThread) bool {
		return p.Thread.ActiveProviderThreadID != nil && pt.ID == *p.Thread.ActiveProviderThreadID && pt.ContextUsage != nil
	})
	if i < 0 {
		return TokenUsage{}
	}
	return *p.ProviderThreads[i].ContextUsage
}

func (p ThreadProjection) LatestStartedRun() (Run, bool) {
	var latest Run
	found := false
	for _, run := range p.Runs {
		if run.Started() && (!found || run.Ordinal > latest.Ordinal) {
			latest, found = run, true
		}
	}
	return latest, found
}

const usageLimitMaxOverdue = 24 * time.Hour

func (p ThreadProjection) AutoResume(now time.Time) (Run, time.Time, bool) {
	if p.Thread.ArchivedAt != nil || p.Thread.SettledAt != nil || !IsListedThreadLineage(p.Thread.Lineage) ||
		slices.ContainsFunc(p.RuntimeRequests, func(req RuntimeRequest) bool { return req.Status == RuntimeRequestPending }) {
		return Run{}, time.Time{}, false
	}
	run, resetAt, ok := p.UsageLimitRetry()
	if !ok || now.Sub(resetAt) > usageLimitMaxOverdue {
		return Run{}, time.Time{}, false
	}
	return run, resetAt, true
}

func (p ThreadProjection) UsageLimitRetry() (Run, time.Time, bool) {
	run, resetAt, ok := p.UsageLimitReset()
	if !ok || run.UsageLimitRetryCancelled || run.IsScheduledSession() || p.CompactsContext(run) {
		return Run{}, time.Time{}, false
	}
	return run, resetAt, true
}

func (p ThreadProjection) UsageLimitReset() (Run, time.Time, bool) {
	run, ok := p.LatestStartedRun()
	if !ok || run.Status != RunStatusFailed || run.CompletedAt == nil {
		return Run{}, time.Time{}, false
	}
	for _, item := range slices.Backward(p.TurnItems) {
		if item.Type != TurnItemError || item.RunID == nil || *item.RunID != run.ID || item.Failure == nil {
			continue
		}
		failure := item.Failure
		if failure.Class != FailureClassUsageLimit || failure.ResetAt == nil || !failure.ResetAt.After(*run.CompletedAt) {
			break
		}
		return run, *failure.ResetAt, true
	}
	return Run{}, time.Time{}, false
}

func (p ThreadProjection) PreparationToRetry() (Run, bool) {
	run, started := p.LatestStartedRun()
	retriable := started && run.WorkspacePreparation != nil &&
		(run.Status == RunStatusFailed || run.Status == RunStatusInterrupted) &&
		run.WorkspacePreparation.WorktreePath == p.Thread.WorktreePath
	return run, retriable
}

func (p ThreadProjection) AwaitsWorktree() bool {
	run, retriable := p.PreparationToRetry()
	return retriable && run.WorkspacePreparation.Phase == PreparationPhaseWorktree
}

func (p ThreadProjection) QueuedPrompts() []Run {
	var completions, notices, messages []Run
	for _, run := range p.Runs {
		if run.Status != RunStatusQueued || run.IsContinuation() {
			continue
		}
		switch {
		case run.Notification:
			notices = append(notices, run)
		case run.DelegatedTaskID != nil:
			completions = append(completions, run)
		default:
			messages = append(messages, run)
		}
	}
	slices.SortFunc(completions, CompareQueueOrder)
	slices.SortFunc(notices, CompareQueueOrder)
	slices.SortFunc(messages, CompareQueueOrder)
	return mergeQueued(mergeQueued(completions, notices), messages)
}

func mergeQueued(left, right []Run) []Run {
	if len(left) == 0 {
		return right
	}
	if len(right) == 0 {
		return left
	}
	ordered := make([]Run, 0, len(left)+len(right))
	i, j := 0, 0
	for i < len(left) && j < len(right) {
		if right[j].RequestedAt.UnixMilli() < left[i].RequestedAt.UnixMilli() {
			ordered = append(ordered, right[j])
			j++
		} else {
			ordered = append(ordered, left[i])
			i++
		}
	}
	return append(append(ordered, left[i:]...), right[j:]...)
}

func (p ThreadProjection) FollowUpRuns(attempt Run) []Run {
	later := slices.DeleteFunc(slices.Clone(p.Runs), func(run Run) bool { return run.Ordinal <= attempt.Ordinal })
	slices.SortFunc(later, func(a, b Run) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return p.linkedRuns(later, []RunID{attempt.ID}, false)
}

func (p ThreadProjection) linkedRuns(runs []Run, chain []RunID, interleaved bool) []Run {
	if len(runs) == 0 {
		return nil
	}
	run, rest := runs[0], runs[1:]
	if !p.followsUp(run, chain, interleaved) {
		return p.linkedRuns(rest, chain, interleaved || run.Started())
	}
	return slices.Concat([]Run{run}, p.linkedRuns(rest, slices.Concat(chain, []RunID{run.ID}), interleaved))
}

func (p ThreadProjection) followsUp(run Run, chain []RunID, interleaved bool) bool {
	if run.IsContinuation() {
		return !interleaved
	}
	spawner, ok := p.taskSpawnerOfReport(run)
	return ok && slices.Contains(chain, spawner)
}

func (p ThreadProjection) taskSpawnerOfReport(run Run) (RunID, bool) {
	if run.DelegatedTaskID != nil {
		for _, task := range p.Subagents {
			if task.ID == *run.DelegatedTaskID && task.RunID != nil {
				return *task.RunID, true
			}
		}
		return "", false
	}
	report := slices.IndexFunc(p.Messages, func(message ConversationMessage) bool {
		return message.ID == run.UserMessageID && message.CreatedBy == ActorAgent && message.SenderThreadID != nil
	})
	if report < 0 {
		return "", false
	}
	sender := *p.Messages[report].SenderThreadID
	task := slices.IndexFunc(p.Subagents, func(sub Subagent) bool {
		return sub.RunID != nil && sub.ChildThreadID != nil && *sub.ChildThreadID == sender
	})
	if task < 0 {
		return "", false
	}
	return *p.Subagents[task].RunID, true
}

func (p ThreadProjection) TaskResultRunsAfter(sent Run) []Run {
	return slices.DeleteFunc(p.FollowUpRuns(sent), func(run Run) bool { return !run.Started() || !IsRunTerminal(run.Status) })
}

func (p ThreadProjection) AwaitsDelegatedWork(sent Run) bool {
	if slices.ContainsFunc(p.Thread.BackgroundWaits, func(wait BackgroundWaitTask) bool { return wait.Awaited && wait.RunID == sent.ID }) {
		return true
	}
	followUps := p.FollowUpRuns(sent)
	if slices.ContainsFunc(followUps, func(run Run) bool { return IsRunActive(run.Status) || run.Status == RunStatusQueued && !run.QueueHeld }) {
		return true
	}
	return slices.ContainsFunc(p.Subagents, func(sub Subagent) bool {
		if !sub.IsRunning() || sub.RunID == nil {
			return false
		}
		return *sub.RunID == sent.ID || slices.ContainsFunc(followUps, func(run Run) bool { return run.ID == *sub.RunID })
	})
}

func BuildThreadShell(p ThreadProjection) ThreadShell {
	runningTasks := 0
	runningNative := 0
	for i := range p.Subagents {
		sub := &p.Subagents[i]
		if !sub.IsRunning() {
			continue
		}
		if sub.IsRunningTask() {
			runningTasks++
		} else {
			runningNative++
		}
	}

	activeWaits := 0
	for _, w := range p.Thread.BackgroundWaits {
		if w.Awaited {
			activeWaits++
		}
	}

	var goalCopy *ThreadGoal
	if p.Thread.Goal != nil {
		g := *p.Thread.Goal
		goalCopy = &g
	}

	var groupCopy *ThreadGroup
	if p.Thread.Group != nil {
		g := *p.Thread.Group
		groupCopy = &g
	}

	shell := ThreadShell{
		ID:                        p.Thread.ID,
		ProjectID:                 p.Thread.ProjectID,
		Title:                     p.Thread.Title,
		Tags:                      SanitizeStoredThreadTags(p.Thread.Tags),
		ProviderInstanceID:        p.Thread.ProviderInstanceID,
		ModelSelection:            p.Thread.ModelSelection,
		RuntimeMode:               p.Thread.RuntimeMode,
		InteractionMode:           p.Thread.InteractionMode,
		Branch:                    p.Thread.Branch,
		WorktreePath:              p.Thread.WorktreePath,
		WorktreeOwned:             p.Thread.WorktreeOwned,
		RepoWorktrees:             slices.Clone(p.Thread.RepoWorktrees),
		WorktreeCleanedAt:         p.Thread.WorktreeCleanedAt,
		UsesIsolatedWorktree:      p.Thread.IsIsolatedWorktree(),
		Lineage:                   p.Thread.Lineage,
		Group:                     groupCopy,
		ForkedFrom:                p.Thread.ForkedFrom,
		WorkflowOrigin:            p.Thread.WorkflowOrigin,
		ActiveProviderThreadID:    p.Thread.ActiveProviderThreadID,
		Status:                    ShellStatusIdle,
		Pinned:                    p.Thread.PinnedAt != nil,
		PinnedAt:                  p.Thread.PinnedAt,
		ManualOrder:               p.Thread.ManualOrder,
		Settled:                   p.Thread.SettledAt != nil,
		SettledAt:                 p.Thread.SettledAt,
		AutoSettleDisabled:        p.Thread.AutoSettleDisabledAt != nil,
		AutoSettleDisabledAt:      p.Thread.AutoSettleDisabledAt,
		SnoozedUntil:              p.Thread.SnoozedUntil,
		AdditionalDirs:            slices.Clone(p.Thread.AdditionalDirs),
		Goal:                      goalCopy,
		LastReadAt:                p.Thread.LastReadAt,
		ExplicitUnread:            p.Thread.ExplicitUnread,
		ItemCount:                 len(p.TurnItems),
		CheckpointCount:           len(p.Checkpoints),
		SubagentCount:             len(p.Subagents),
		RunningTaskCount:          runningTasks,
		RunningNativeCount:        runningNative,
		ActiveBackgroundWaitCount: activeWaits,
		PromptCacheExpiresAt:      p.ActiveContextUsage().PromptCacheExpiresAt,
		ActivityAt:                p.ActivityAt(),
		CreatedAt:                 p.Thread.CreatedAt,
		UpdatedAt:                 p.UpdatedAt,
		ArchivedAt:                p.Thread.ArchivedAt,
		DeletedAt:                 p.Thread.DeletedAt,
	}

	var latestRun *Run
	var latestFinishedRun *Run
	hidden := HiddenRuns(p.Runs)
	runOrdinalByID := make(map[RunID]int, len(p.Runs))
	for i := range p.Runs {
		r := &p.Runs[i]
		runOrdinalByID[r.ID] = r.Ordinal
		if !r.Hidden() && (latestRun == nil || r.Ordinal > latestRun.Ordinal) {
			latestRun = r
		}
		if r.Status == RunStatusCompleted || r.Status == RunStatusFailed {
			if latestFinishedRun == nil || r.Ordinal > latestFinishedRun.Ordinal {
				latestFinishedRun = r
			}
		}
		if IsRunActive(r.Status) {
			shell.ActiveRunID = new(r.ID)
			shell.Status = ShellThreadStatus(r.Status)
		}
		if r.Status == RunStatusQueued {
			shell.QueuedRunCount++
			if r.QueueHeld {
				shell.HeldQueuedRunCount++
			}
		}
	}
	if latestRun != nil {
		shell.LatestRunID = new(latestRun.ID)
		if shell.ActiveRunID == nil {
			shell.Status = ShellThreadStatus(latestRun.Status)
		}
	}
	if shell.ActiveRunID == nil && shell.ActiveBackgroundWaitCount > 0 {
		shell.Status = ShellThreadStatus(RunStatusWaiting)
	}
	if latestFinishedRun != nil {
		finishedAt := runFinishedAt(latestFinishedRun, p.UpdatedAt)
		if p.Thread.LastReadAt == nil || finishedAt.After(*p.Thread.LastReadAt) {
			shell.HasUnseenFailure = latestFinishedRun.Status == RunStatusFailed
			shell.HasUnseenCompletion = latestFinishedRun.Status == RunStatusCompleted && shell.ActiveRunID == nil && shell.ActiveBackgroundWaitCount == 0
		}
	}

	for i := range p.RuntimeRequests {
		req := &p.RuntimeRequests[i]
		if req.Status != RuntimeRequestPending {
			continue
		}
		if shell.PendingRuntimeRequest == nil || (shell.PendingRuntimeRequest.Kind == RequestKindUserInput && req.Kind != RequestKindUserInput) {
			shell.PendingRuntimeRequest = &PendingRuntimeRequestSummary{
				ID:        req.ID,
				Kind:      req.Kind,
				Prompt:    req.Prompt,
				CreatedAt: req.CreatedAt,
			}
			if req.Kind != RequestKindUserInput {
				break
			}
		}
	}

	for i := len(p.Messages) - 1; i >= 0; i-- {
		m := p.Messages[i]
		if hidden(m.RunID) {
			continue
		}
		if m.Role == MessageRoleUser || m.Role == MessageRoleAssistant {
			shell.LatestVisibleMessage = &LatestVisibleMessageSummary{
				ID:        m.ID,
				Role:      m.Role,
				Text:      m.Text,
				UpdatedAt: m.UpdatedAt,
			}
			break
		}
	}

	clearedByCompletion := latestFinishedRun != nil && latestFinishedRun.Status == RunStatusCompleted
	for i := len(p.TurnItems) - 1; i >= 0; i-- {
		item := &p.TurnItems[i]
		if item.Type != TurnItemError || item.Failure == nil {
			continue
		}
		if hidden(item.RunID) {
			continue
		}
		if item.RunID != nil {
			if clearedByCompletion && runOrdinalByID[*item.RunID] <= latestFinishedRun.Ordinal {
				continue
			}
		} else if clearedByCompletion && !item.UpdatedAt.After(runFinishedAt(latestFinishedRun, p.UpdatedAt)) {
			continue
		}
		shell.LastError = item.Failure.Message
		shell.LastErrorClass = item.Failure.Class
		break
	}

	shell.HasActionablePlan = slices.ContainsFunc(p.Plans, func(plan PlanArtifact) bool {
		return !hidden(plan.RunID) && plan.Kind == PlanKindProposedPlan && (plan.Status == PlanStatusDraft || plan.Status == PlanStatusActive)
	})

	return shell
}

type ShellSnapshot struct {
	SnapshotSequence int64         `json:"snapshotSequence"`
	Projects         []Project     `json:"projects"`
	Threads          []ThreadShell `json:"threads"`
	ArchivedThreads  []ThreadShell `json:"archivedThreads,omitempty"`
}

func (s ThreadShell) IsSnoozed(now time.Time) bool {
	return s.SnoozedUntil != nil && s.SnoozedUntil.After(now)
}

func (p ThreadProjection) TranscriptItems() []*TurnItem {
	items := make([]*TurnItem, len(p.TurnItems))
	for i := range p.TurnItems {
		items[i] = &p.TurnItems[i]
	}
	mirrored := make(map[MessageID]bool)
	for _, item := range items {
		if item.Type == TurnItemAssistantMessage && item.MessageID != nil && *item.MessageID != "" && item.ID != AssistantMessageItemID(*item.MessageID) {
			mirrored[*item.MessageID] = true
		}
	}
	hidden := HiddenRuns(p.Runs)
	return slices.DeleteFunc(items, func(item *TurnItem) bool {
		duplicate := item.Type == TurnItemAssistantMessage && item.MessageID != nil &&
			mirrored[*item.MessageID] && item.ID == AssistantMessageItemID(*item.MessageID)
		return duplicate || hidden(item.RunID)
	})
}

func ProjectionNeedsRecovery(p ThreadProjection) bool {
	if p.Thread.DeletedAt != nil {
		return false
	}
	if len(p.Thread.BackgroundWaits) > 0 || p.Thread.RollbackRequestID != nil || p.Thread.Goal.IsActive() {
		return true
	}
	for _, ps := range p.ProviderSessions {
		if ps.Status != ProviderSessionStopped && ps.Status != ProviderSessionError {
			return true
		}
	}
	for _, pt := range p.ProviderThreads {
		if pt.Status == ProviderThreadActive {
			return true
		}
	}
	for _, run := range p.Runs {
		if IsRunActive(run.Status) {
			return true
		}
		if run.Status == RunStatusQueued && (!run.QueueHeld || run.IsContinuation() || run.GoalContinuation) {
			return true
		}
	}
	for _, att := range p.Attempts {
		if att.Status == RunAttemptStatusPending || att.Status == RunAttemptStatusRunning {
			return true
		}
	}
	for _, turn := range p.ProviderTurns {
		if turn.Status == ProviderTurnPending || turn.Status == ProviderTurnRunning {
			return true
		}
	}
	for _, msg := range p.Messages {
		if msg.Streaming {
			return true
		}
	}

	var appOwnedSubagents map[NodeID]bool
	for _, sub := range p.Subagents {
		if sub.Origin == SubagentOriginAppOwned {
			if appOwnedSubagents == nil {
				appOwnedSubagents = make(map[NodeID]bool)
			}
			appOwnedSubagents[sub.ID] = true
			continue
		}
		if sub.IsRunning() {
			return true
		}
	}
	for _, req := range p.RuntimeRequests {
		if req.Status != RuntimeRequestPending {
			continue
		}
		if req.SubagentID != nil && appOwnedSubagents[*req.SubagentID] {
			continue
		}
		return true
	}
	for _, node := range p.Nodes {
		if IsWorkActive(node.Status) && !appOwnedSubagents[node.ID] {
			return true
		}
	}
	for _, item := range p.TurnItems {
		open := item.Status == TurnItemStatusPending ||
			item.Status == TurnItemStatusRunning ||
			item.Status == TurnItemStatusWaiting
		if !open && !item.Streaming {
			continue
		}
		if item.Type == TurnItemUserMessage && item.InputIntent == InputIntentQueuedTurn {
			continue
		}
		if item.SubagentID != nil && appOwnedSubagents[*item.SubagentID] {
			continue
		}
		if item.RequestID != nil && item.NodeID != nil && appOwnedSubagents[*item.NodeID] {
			continue
		}
		return true
	}
	return false
}
