package domain

import (
	"slices"
	"strings"
	"time"
)

// ThreadProjection is the materialized read-model of an AppThread and all its associated records.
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
	VisibleTurnItems []ProjectedTurnItem   `json:"visibleTurnItems,omitempty"`
	UpdatedAt        time.Time             `json:"updatedAt"`
}

// ShellThreadStatus summarizes a thread's run status for sidebar/list views.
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

// ThreadShell is the lightweight projection summary rendered in sidebars and CLI list output.
type ThreadShell struct {
	ID                     ThreadID                      `json:"id"`
	ProjectID              ProjectID                     `json:"projectId"`
	Title                  string                        `json:"title"`
	ProviderInstanceID     ProviderInstanceID            `json:"providerInstanceId"`
	ModelSelection         ModelSelection                `json:"modelSelection"`
	RuntimeMode            RuntimeMode                   `json:"runtimeMode"`
	InteractionMode        InteractionMode               `json:"interactionMode"`
	Branch                 string                        `json:"branch,omitempty"`
	WorktreePath           string                        `json:"worktreePath,omitempty"`
	UsesIsolatedWorktree   bool                          `json:"usesIsolatedWorktree,omitempty"`
	Lineage                ThreadLineage                 `json:"lineage"`
	ForkedFrom             *ThreadForkOrigin             `json:"forkedFrom,omitempty"`
	WorkflowOrigin         *ThreadWorkflowOrigin         `json:"workflowOrigin,omitempty"`
	ActiveProviderThreadID *ProviderThreadID             `json:"activeProviderThreadId,omitempty"`
	LatestRunID            *RunID                        `json:"latestRunId,omitempty"`
	ActiveRunID            *RunID                        `json:"activeRunId,omitempty"`
	QueuedRunCount         int                           `json:"queuedRunCount"`
	HeldQueuedRunCount     int                           `json:"heldQueuedRunCount,omitempty"`
	Status                 ShellThreadStatus             `json:"status"`
	LastError              string                        `json:"lastError,omitempty"`
	LastErrorClass         ProviderFailureClass          `json:"lastErrorClass,omitempty"`
	PendingRuntimeRequest  *PendingRuntimeRequestSummary `json:"pendingRuntimeRequest,omitempty"`
	LatestVisibleMessage   *LatestVisibleMessageSummary  `json:"latestVisibleMessage,omitempty"`
	HasActionablePlan      bool                          `json:"hasActionablePlan"`
	HasUnseenCompletion    bool                          `json:"hasUnseenCompletion,omitempty"`
	HasUnseenFailure       bool                          `json:"hasUnseenFailure,omitempty"`
	Pinned                 bool                          `json:"pinned,omitempty"`
	PinnedAt               *time.Time                    `json:"pinnedAt,omitempty"`
	Settled                bool                          `json:"settled,omitempty"`
	SettledAt              *time.Time                    `json:"settledAt,omitempty"`
	LastReadAt             *time.Time                    `json:"lastReadAt,omitempty"`
	ItemCount              int                           `json:"itemCount"`
	CheckpointCount        int                           `json:"checkpointCount"`
	SubagentCount          int                           `json:"subagentCount"`
	RunningTaskCount       int                           `json:"runningTaskCount,omitempty"`
	RunningNativeCount     int                           `json:"runningNativeCount,omitempty"`
	CreatedAt              time.Time                     `json:"createdAt"`
	UpdatedAt              time.Time                     `json:"updatedAt"`
	ArchivedAt             *time.Time                    `json:"archivedAt,omitempty"`
	DeletedAt              *time.Time                    `json:"deletedAt,omitempty"`
}

func (s ThreadShell) IsIsolatedWorktree() bool {
	return s.UsesIsolatedWorktree || strings.TrimSpace(s.WorktreePath) != ""
}

func (s ThreadShell) StatusPill() ThreadStatusPill {
	if s.PendingRuntimeRequest != nil {
		if s.PendingRuntimeRequest.Kind == RequestKindUserInput {
			return StatusPillInput
		}
		return StatusPillApproval
	}
	if s.ActiveRunID != nil ||
		s.Status == ShellStatusPreparing ||
		s.Status == ShellStatusStarting ||
		s.Status == ShellStatusRunning ||
		s.Status == ShellStatusWaiting {
		return StatusPillWorking
	}
	if s.HasUnseenFailure {
		return StatusPillFailed
	}
	if s.InteractionMode == InteractionModePlan && s.ActiveRunID == nil && s.HasActionablePlan {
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

func (p ThreadProjection) LatestStartedRun() (Run, bool) {
	var latest Run
	found := false
	for _, run := range p.Runs {
		started := run.Status != RunStatusQueued && run.Status != RunStatusRolledBack &&
			(run.Status != RunStatusCancelled || run.StartedAt != nil)
		if started && (!found || run.Ordinal > latest.Ordinal) {
			latest, found = run, true
		}
	}
	return latest, found
}

func (p ThreadProjection) QueuedPrompts() []Run {
	queued := slices.DeleteFunc(slices.Clone(p.Runs), func(run Run) bool {
		return run.Status != RunStatusQueued || run.IsContinuation()
	})
	slices.SortFunc(queued, CompareQueueOrder)
	return queued
}

func (p ThreadProjection) reportsTaskResult(run Run) bool {
	return run.IsContinuation() || slices.ContainsFunc(p.Messages, func(message ConversationMessage) bool {
		return message.ID == run.UserMessageID && message.CreatedBy == ActorAgent && message.SenderThreadID != nil
	})
}

func (p ThreadProjection) TaskResultRunsAfter(sent Run) []Run {
	return slices.DeleteFunc(slices.Clone(p.Runs), func(run Run) bool {
		return run.Ordinal <= sent.Ordinal || !IsRunTerminal(run.Status) || !p.reportsTaskResult(run)
	})
}

func (p ThreadProjection) AwaitsDelegatedWork() bool {
	return slices.ContainsFunc(p.Subagents, Subagent.IsRunning) || slices.ContainsFunc(p.Runs, func(run Run) bool {
		pending := IsRunActive(run.Status) || run.Status == RunStatusQueued && !run.QueueHeld
		return pending && p.reportsTaskResult(run)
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

	shell := ThreadShell{
		ID:                     p.Thread.ID,
		ProjectID:              p.Thread.ProjectID,
		Title:                  p.Thread.Title,
		ProviderInstanceID:     p.Thread.ProviderInstanceID,
		ModelSelection:         p.Thread.ModelSelection,
		RuntimeMode:            p.Thread.RuntimeMode,
		InteractionMode:        p.Thread.InteractionMode,
		Branch:                 p.Thread.Branch,
		WorktreePath:           p.Thread.WorktreePath,
		UsesIsolatedWorktree:   p.Thread.IsIsolatedWorktree(),
		Lineage:                p.Thread.Lineage,
		ForkedFrom:             p.Thread.ForkedFrom,
		WorkflowOrigin:         p.Thread.WorkflowOrigin,
		ActiveProviderThreadID: p.Thread.ActiveProviderThreadID,
		Status:                 ShellStatusIdle,
		Pinned:                 p.Thread.PinnedAt != nil,
		PinnedAt:               p.Thread.PinnedAt,
		Settled:                p.Thread.SettledAt != nil,
		SettledAt:              p.Thread.SettledAt,
		LastReadAt:             p.Thread.LastReadAt,
		ItemCount:              len(p.TurnItems),
		CheckpointCount:        len(p.Checkpoints),
		SubagentCount:          len(p.Subagents),
		RunningTaskCount:       runningTasks,
		RunningNativeCount:     runningNative,
		CreatedAt:              p.Thread.CreatedAt,
		UpdatedAt:              p.UpdatedAt,
		ArchivedAt:             p.Thread.ArchivedAt,
		DeletedAt:              p.Thread.DeletedAt,
	}

	var latestRun *Run
	var latestFinishedRun *Run
	for i := range p.Runs {
		r := &p.Runs[i]
		if latestRun == nil || r.Ordinal > latestRun.Ordinal {
			latestRun = r
		}
		if r.Status == RunStatusCompleted || r.Status == RunStatusFailed {
			if latestFinishedRun == nil || r.Ordinal > latestFinishedRun.Ordinal {
				latestFinishedRun = r
			}
		}
		if IsRunActive(r.Status) {
			id := r.ID
			shell.ActiveRunID = &id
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
		id := latestRun.ID
		shell.LatestRunID = &id
		if shell.ActiveRunID == nil {
			shell.Status = ShellThreadStatus(latestRun.Status)
		}
	}
	if latestFinishedRun != nil {
		finishedAt := runFinishedAt(latestFinishedRun, p.UpdatedAt)
		unseen := p.Thread.LastReadAt == nil || finishedAt.After(*p.Thread.LastReadAt)
		if unseen {
			if latestFinishedRun.Status == RunStatusFailed {
				shell.HasUnseenFailure = true
			} else if latestFinishedRun.Status == RunStatusCompleted && shell.ActiveRunID == nil {
				shell.HasUnseenCompletion = true
			}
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

	for i := len(p.TurnItems) - 1; i >= 0; i-- {
		item := p.TurnItems[i]
		if item.Type == TurnItemError && item.Failure != nil {
			shell.LastError = item.Failure.Message
			shell.LastErrorClass = item.Failure.Class
			break
		}
	}

	for _, plan := range p.Plans {
		if plan.Kind == PlanKindProposedPlan && (plan.Status == PlanStatusDraft || plan.Status == PlanStatusActive) {
			shell.HasActionablePlan = true
			break
		}
	}

	return shell
}

// ShellSnapshot captures projects and active/archived thread shells at a sequence cursor.
type ShellSnapshot struct {
	SnapshotSequence int64         `json:"snapshotSequence"`
	Projects         []Project     `json:"projects"`
	Threads          []ThreadShell `json:"threads"`
	ArchivedThreads  []ThreadShell `json:"archivedThreads,omitempty"`
}
