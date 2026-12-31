package orchestrator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

var eventsWithoutActivity = []domain.EventType{
	domain.EventThreadReadMarked,
	domain.EventThreadOrderUpdated,
	domain.EventThreadTitleGenerated,
	domain.EventThreadBranchSynced,
}

type ThreadArchivedPayload struct {
	ArchivedAt time.Time `json:"archivedAt"`
}

type ThreadDeletedPayload struct {
	DeletedAt time.Time `json:"deletedAt"`
}

type ThreadMetadataUpdatedPayload struct {
	ProjectID         *domain.ProjectID            `json:"projectId,omitempty"`
	Title             *string                      `json:"title,omitempty"`
	Branch            *string                      `json:"branch,omitempty"`
	WorktreePath      *string                      `json:"worktreePath,omitempty"`
	WorktreeOwned     bool                         `json:"worktreeOwned,omitempty"`
	RepoWorktrees     *[]domain.ThreadRepoWorktree `json:"repoWorktrees,omitempty"`
	WorktreeCleanedAt *time.Time                   `json:"worktreeCleanedAt,omitempty"`
	ClearWorktree     bool                         `json:"clearWorktree,omitempty"`

	StaleCheckpointIDs []domain.CheckpointID `json:"staleCheckpointIds,omitempty"`
}

type ThreadGroupUpdatedPayload struct {
	Group *domain.ThreadGroup `json:"group,omitempty"`
}

type ThreadTitleGeneratedPayload struct {
	Title string `json:"title"`
}

type ThreadBranchSyncedPayload struct {
	Branch string `json:"branch"`
}

type ThreadPinnedUpdatedPayload struct {
	Pinned   bool       `json:"pinned"`
	PinnedAt *time.Time `json:"pinnedAt,omitempty"`
}

type ThreadOrderUpdatedPayload struct {
	Order int64 `json:"order"`
}

type ThreadSettledUpdatedPayload struct {
	Settled   bool       `json:"settled"`
	SettledAt *time.Time `json:"settledAt,omitempty"`
}

type ThreadAutoSettleUpdatedPayload struct {
	Disabled   bool       `json:"disabled"`
	DisabledAt *time.Time `json:"disabledAt,omitempty"`
}

type ThreadReadMarkedPayload struct {
	ReadAt time.Time `json:"readAt"`
}

type ThreadPendingSettleUpdatedPayload struct {
	PendingSettle bool `json:"pendingSettle"`
}

type ThreadSnoozedUpdatedPayload struct {
	SnoozedUntil *time.Time `json:"snoozedUntil,omitempty"`
}

type ThreadTagsUpdatedPayload struct {
	Tags []string `json:"tags,omitempty"`
}

func (p *ThreadTagsUpdatedPayload) UnmarshalJSON(data []byte) error {
	var raw struct {
		Tags json.RawMessage `json:"tags,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Tags = domain.DecodeStoredThreadTags(raw.Tags)
	return nil
}

type ThreadToolOverridesUpdatedPayload struct {
	ToolOverrides *domain.ThreadToolOverrides `json:"toolOverrides,omitempty"`
}

type ThreadGoalUpdatedPayload struct {
	Goal *domain.ThreadGoal `json:"goal,omitempty"`
}

type ThreadBackgroundWaitsUpdatedPayload struct {
	BackgroundWaits []domain.BackgroundWaitTask `json:"backgroundWaits,omitempty"`
}

type ThreadCancelledBackgroundWorkUpdatedPayload struct {
	Items []domain.CancelledBackgroundWork `json:"items,omitempty"`
}

type ThreadContinuationChainUpdatedPayload struct {
	Chain *domain.ContinuationChain `json:"chain,omitempty"`
}

type ThreadPullRequestsUpdatedPayload struct {
	PullRequests []domain.ThreadLinkedPullRequest `json:"pullRequests,omitempty"`
}

type ThreadIssuesUpdatedPayload struct {
	Issues []domain.ThreadLinkedIssue `json:"issues,omitempty"`
}

type ThreadAdditionalDirsUpdatedPayload struct {
	AdditionalDirs []string `json:"additionalDirs,omitempty"`
}

type ThreadRuntimeModeUpdatedPayload struct {
	RuntimeMode domain.RuntimeMode `json:"runtimeMode"`
}

type ThreadInteractionModeUpdatedPayload struct {
	InteractionMode domain.InteractionMode `json:"interactionMode"`
}

type ThreadModelSelectionUpdatedPayload struct {
	ModelSelection domain.ModelSelection `json:"modelSelection"`
}

type ThreadProviderSwitchedPayload struct {
	ProviderInstanceID     domain.ProviderInstanceID `json:"providerInstanceId"`
	ModelSelection         domain.ModelSelection     `json:"modelSelection"`
	ActiveProviderThreadID *domain.ProviderThreadID  `json:"activeProviderThreadId,omitempty"`
	ClearActiveThread      bool                      `json:"clearActiveThread,omitempty"`
}

type RunOutputSubmittedPayload struct {
	RunID  domain.RunID     `json:"runId"`
	Output domain.RunOutput `json:"output"`
}

type MessageUpdatedPayload struct {
	Message     domain.ConversationMessage `json:"message"`
	AppendDelta bool                       `json:"appendDelta,omitempty"`
}

type TurnItemUpdatedPayload struct {
	Item              domain.TurnItem `json:"item"`
	AppendTextDelta   bool            `json:"appendTextDelta,omitempty"`
	AppendOutputDelta bool            `json:"appendOutputDelta,omitempty"`
}

type CheckpointRollbackRequestedPayload struct {
	RequestID           domain.CommandID         `json:"requestId"`
	ScopeID             domain.CheckpointScopeID `json:"scopeId"`
	CheckpointID        domain.CheckpointID      `json:"checkpointId"`
	RestoreFiles        bool                     `json:"restoreFiles"`
	RestoreConversation *bool                    `json:"restoreConversation,omitempty"`
	RequestedAt         time.Time                `json:"requestedAt"`
}

type CheckpointRollbackCompletedPayload struct {
	RequestID          domain.CommandID             `json:"requestId"`
	ScopeID            domain.CheckpointScopeID     `json:"scopeId"`
	CheckpointID       domain.CheckpointID          `json:"checkpointId"`
	RestoredRef        domain.CheckpointRef         `json:"restoredRef,omitempty"`
	RolledBackRunIDs   []domain.RunID               `json:"rolledBackRunIds,omitempty"`
	StaleCheckpointIDs []domain.CheckpointID        `json:"staleCheckpointIds,omitempty"`
	RedoSnapshot       *domain.RollbackRedoSnapshot `json:"redoSnapshot,omitempty"`
}

type CheckpointRollbackFailedPayload struct {
	RequestID domain.CommandID `json:"requestId"`
	Message   string           `json:"message"`
}

type CheckpointRedoRequestedPayload struct {
	RequestID   domain.CommandID `json:"requestId"`
	RequestedAt time.Time        `json:"requestedAt"`
}

type CheckpointRedoCompletedPayload struct {
	RequestID           domain.CommandID             `json:"requestId"`
	RestoredRuns        []domain.RedoRunState        `json:"restoredRuns,omitempty"`
	RestoredPlans       []domain.RedoPlanState       `json:"restoredPlans,omitempty"`
	RestoredCheckpoints []domain.RedoCheckpointState `json:"restoredCheckpoints,omitempty"`
}

type CheckpointRedoFailedPayload struct {
	RequestID domain.CommandID `json:"requestId"`
	Message   string           `json:"message"`
}

type CheckpointRedoClearedPayload struct {
	Reason string `json:"reason,omitempty"`
}

func decodePayload[T any](ev domain.DomainEvent) (T, error) {
	var out T
	if err := json.Unmarshal(ev.Payload, &out); err != nil {
		return out, fmt.Errorf("apply %s: %w", ev.Type, err)
	}
	return out, nil
}

func resolvePayload[T any](ev domain.DomainEvent, payload any) (T, error) {
	if payload != nil {
		switch v := payload.(type) {
		case T:
			return v, nil
		case *T:
			if v != nil {
				return *v, nil
			}
		}
	}
	return decodePayload[T](ev)
}

func applyAndUpsert[T any, ID comparable](ev domain.DomainEvent, payload any, items *[]T, id func(T) ID) error {
	return applyEventPayload(ev, payload, func(item T) { upsertByID(items, item, id) })
}

func resolveMessageUpdatedPayload(ev domain.DomainEvent, payload any) (MessageUpdatedPayload, error) {
	if payload != nil {
		switch v := payload.(type) {
		case MessageUpdatedPayload:
			return v, nil
		case *MessageUpdatedPayload:
			if v != nil {
				return *v, nil
			}
		case domain.ConversationMessage:
			return MessageUpdatedPayload{Message: v}, nil
		case *domain.ConversationMessage:
			if v != nil {
				return MessageUpdatedPayload{Message: *v}, nil
			}
		}
	}
	p, err := decodePayload[MessageUpdatedPayload](ev)
	if err != nil {
		return MessageUpdatedPayload{}, err
	}
	if p.Message.ID == "" {
		if direct, derr := decodePayload[domain.ConversationMessage](ev); derr == nil && direct.ID != "" {
			p.Message = direct
		}
	}
	return p, nil
}

func resolveTurnItemUpdatedPayload(ev domain.DomainEvent, payload any) (TurnItemUpdatedPayload, error) {
	if payload != nil {
		switch v := payload.(type) {
		case TurnItemUpdatedPayload:
			return v, nil
		case *TurnItemUpdatedPayload:
			if v != nil {
				return *v, nil
			}
		case domain.TurnItem:
			return TurnItemUpdatedPayload{Item: v}, nil
		case *domain.TurnItem:
			if v != nil {
				return TurnItemUpdatedPayload{Item: *v}, nil
			}
		}
	}
	p, err := decodePayload[TurnItemUpdatedPayload](ev)
	if err != nil {
		return TurnItemUpdatedPayload{}, err
	}
	if p.Item.ID == "" {
		if direct, derr := decodePayload[domain.TurnItem](ev); derr == nil && direct.ID != "" {
			p.Item = direct
		}
	}
	return p, nil
}

func resolveEventTime(ts, fallback time.Time) time.Time {
	if ts.IsZero() {
		return fallback
	}
	return ts
}

func optionalEventTime(enabled bool, ts *time.Time, fallback time.Time) *time.Time {
	if !enabled {
		return nil
	}
	t := fallback
	if ts != nil && !ts.IsZero() {
		t = *ts
	}
	return &t
}

func toSet[T comparable](items []T) map[T]struct{} {
	out := make(map[T]struct{}, len(items))
	for _, item := range items {
		out[item] = struct{}{}
	}
	return out
}

func applyEventPayload[T any](ev domain.DomainEvent, payload any, apply func(T)) error {
	resolved, err := resolvePayload[T](ev, payload)
	if err == nil {
		apply(resolved)
	}
	return err
}

func ApplyEvent(proj *domain.ThreadProjection, ev domain.DomainEvent) error {
	return applyEvent(proj, ev, nil)
}

func applyEvent(proj *domain.ThreadProjection, ev domain.DomainEvent, payload any) error {
	if proj == nil {
		return fmt.Errorf("apply event: nil projection")
	}

	var err error
	switch ev.Type {
	case domain.EventThreadCreated:
		err = applyEventPayload(ev, payload, func(thread domain.AppThread) {
			thread.Lineage.RootThreadID = cmp.Or(thread.Lineage.RootThreadID, thread.ID)
			proj.Thread = thread
		})

	case domain.EventThreadArchived:
		err = applyEventPayload(ev, payload, func(p ThreadArchivedPayload) {
			ts := resolveEventTime(p.ArchivedAt, ev.OccurredAt)
			proj.Thread.ArchivedAt = &ts
			proj.Thread.ManualOrder = 0
			proj.Thread.UpdatedAt = ts
		})

	case domain.EventThreadUnarchived:
		proj.Thread.ArchivedAt = nil
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadDeleted:
		err = applyEventPayload(ev, payload, func(p ThreadDeletedPayload) {
			ts := resolveEventTime(p.DeletedAt, ev.OccurredAt)
			proj.Thread.DeletedAt = &ts
			proj.Thread.UpdatedAt = ts
		})

	case domain.EventThreadMetadataUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadMetadataUpdatedPayload) {
			staleCPs := toSet(p.StaleCheckpointIDs)
			for i := range proj.Checkpoints {
				if _, ok := staleCPs[proj.Checkpoints[i].ID]; ok {
					proj.Checkpoints[i].Status = domain.CheckpointStatusStale
				}
			}
			if p.ProjectID != nil {
				proj.Thread.ProjectID = *p.ProjectID
			}
			if p.Title != nil {
				proj.Thread.Title = *p.Title
				proj.Thread.GenerateTitle = false
			}
			if p.Branch != nil {
				proj.Thread.Branch = *p.Branch
			}
			if p.ClearWorktree {
				proj.Thread.WorktreePath = ""
				proj.Thread.WorktreeOwned = false
				proj.Thread.RepoWorktrees = nil
			} else {
				if p.WorktreePath != nil {
					proj.Thread.WorktreePath = *p.WorktreePath
					proj.Thread.WorktreeOwned = p.WorktreeOwned
				}
				if p.RepoWorktrees != nil {
					proj.Thread.RepoWorktrees = slices.Clone(*p.RepoWorktrees)
				}
			}
			if p.WorktreeCleanedAt != nil {
				ts := *p.WorktreeCleanedAt
				proj.Thread.WorktreeCleanedAt = &ts
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadGroupUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadGroupUpdatedPayload) {
			if p.Group == nil {
				proj.Thread.Group = nil
			} else {
				g := *p.Group
				proj.Thread.Group = &g
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadTitleGenerated:
		err = applyEventPayload(ev, payload, func(p ThreadTitleGeneratedPayload) {
			proj.Thread.Title = p.Title
			proj.Thread.GenerateTitle = false
		})

	case domain.EventThreadBranchSynced:
		err = applyEventPayload(ev, payload, func(p ThreadBranchSyncedPayload) {
			proj.Thread.Branch = p.Branch
		})

	case domain.EventThreadPinnedUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadPinnedUpdatedPayload) {
			proj.Thread.PinnedAt = optionalEventTime(p.Pinned, p.PinnedAt, ev.OccurredAt)
			if p.Pinned {
				proj.Thread.SettledAt = nil
				proj.Thread.SnoozedUntil = nil
				proj.Thread.PendingSettle = false
			}
			proj.Thread.ManualOrder = 0
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadOrderUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadOrderUpdatedPayload) {
			proj.Thread.ManualOrder = p.Order
		})

	case domain.EventThreadSettledUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadSettledUpdatedPayload) {
			proj.Thread.SettledAt = optionalEventTime(p.Settled, p.SettledAt, ev.OccurredAt)
			if p.Settled {
				proj.Thread.PinnedAt = nil
				proj.Thread.SnoozedUntil = nil
			}
			proj.Thread.ManualOrder = 0
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadAutoSettleUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadAutoSettleUpdatedPayload) {
			proj.Thread.AutoSettleDisabledAt = optionalEventTime(p.Disabled, p.DisabledAt, ev.OccurredAt)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadReadMarked:
		err = applyEventPayload(ev, payload, func(p ThreadReadMarkedPayload) {
			ts := resolveEventTime(p.ReadAt, ev.OccurredAt)
			proj.Thread.LastReadAt = &ts
			proj.Thread.ExplicitUnread = false
		})

	case domain.EventThreadUnreadMarked:
		proj.Thread.LastReadAt = nil
		proj.Thread.ExplicitUnread = true
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadPendingSettleUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadPendingSettleUpdatedPayload) {
			proj.Thread.PendingSettle = p.PendingSettle
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadSnoozedUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadSnoozedUpdatedPayload) {
			proj.Thread.SnoozedUntil = p.SnoozedUntil
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadTagsUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadTagsUpdatedPayload) {
			proj.Thread.Tags = domain.SanitizeStoredThreadTags(p.Tags)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadToolOverridesUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadToolOverridesUpdatedPayload) {
			proj.Thread.ToolOverrides = p.ToolOverrides
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadGoalUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadGoalUpdatedPayload) {
			proj.Thread.Goal = clonePtr(p.Goal)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadAdditionalDirsUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadAdditionalDirsUpdatedPayload) {
			proj.Thread.AdditionalDirs = slices.Clone(p.AdditionalDirs)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadBackgroundWaitsUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadBackgroundWaitsUpdatedPayload) {
			proj.Thread.BackgroundWaits = slices.Clone(p.BackgroundWaits)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadCancelledBackgroundWorkUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadCancelledBackgroundWorkUpdatedPayload) {
			proj.Thread.CancelledBackgroundWork = slices.Clone(p.Items)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadContinuationChainUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadContinuationChainUpdatedPayload) {
			proj.Thread.ContinuationChain = cloneContinuationChain(p.Chain)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadPullRequestsUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadPullRequestsUpdatedPayload) {
			proj.Thread.LinkedPullRequests = slices.Clone(p.PullRequests)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadIssuesUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadIssuesUpdatedPayload) {
			proj.Thread.LinkedIssues = slices.Clone(p.Issues)
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadRuntimeModeUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadRuntimeModeUpdatedPayload) {
			proj.Thread.RuntimeMode = p.RuntimeMode
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadInteractionModeUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadInteractionModeUpdatedPayload) {
			proj.Thread.InteractionMode = p.InteractionMode
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadModelSelectionUpdated:
		err = applyEventPayload(ev, payload, func(p ThreadModelSelectionUpdatedPayload) {
			proj.Thread.ModelSelection = p.ModelSelection
			if p.ModelSelection.InstanceID != "" {
				proj.Thread.ProviderInstanceID = p.ModelSelection.InstanceID
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventThreadProviderSwitched:
		err = applyEventPayload(ev, payload, func(p ThreadProviderSwitchedPayload) {
			proj.Thread.ProviderInstanceID = p.ProviderInstanceID
			proj.Thread.ModelSelection = p.ModelSelection
			if p.ClearActiveThread {
				proj.Thread.ActiveProviderThreadID = nil
			} else if p.ActiveProviderThreadID != nil {
				proj.Thread.ActiveProviderThreadID = clonePtr(p.ActiveProviderThreadID)
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventRunCreated, domain.EventRunUpdated:
		err = applyEventPayload(ev, payload, func(run domain.Run) {
			if proj.Thread.SnoozedUntil != nil && run.Status == domain.RunStatusFailed {
				if prev := findRun(proj, run.ID); prev == nil || prev.Status != domain.RunStatusFailed {
					proj.Thread.SnoozedUntil = nil
				}
			}
			upsertByID(&proj.Runs, run, func(r domain.Run) domain.RunID { return r.ID })
			slices.SortStableFunc(proj.Runs, func(a, b domain.Run) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
			if ev.Type == domain.EventRunCreated || run.Status == domain.RunStatusFailed {
				proj.Thread.SettledAt = nil
			}
		})

	case domain.EventRunOutputSubmitted:
		err = applyEventPayload(ev, payload, func(p RunOutputSubmittedPayload) {
			if i := slices.IndexFunc(proj.Runs, func(r domain.Run) bool { return r.ID == p.RunID }); i >= 0 {
				out := p.Output
				proj.Runs[i].Output = &out
			}
		})

	case domain.EventRunAttemptCreated, domain.EventRunAttemptUpdated:
		err = applyAndUpsert(ev, payload, &proj.Attempts, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID })

	case domain.EventNodeUpdated:
		err = applyAndUpsert(ev, payload, &proj.Nodes, func(n domain.ExecutionNode) domain.NodeID { return n.ID })

	case domain.EventSubagentUpdated:
		err = applyAndUpsert(ev, payload, &proj.Subagents, func(s domain.Subagent) domain.NodeID { return s.ID })

	case domain.EventProviderSessionAttached, domain.EventProviderSessionUpdated:
		err = applyAndUpsert(ev, payload, &proj.ProviderSessions, func(s domain.ProviderSession) domain.ProviderSessionID { return s.ID })

	case domain.EventProviderSessionDetached:
		err = applyEventPayload(ev, payload, func(det domain.ProviderSessionDetached) {
			if i := slices.IndexFunc(proj.ProviderSessions, func(s domain.ProviderSession) bool { return s.ID == det.ProviderSessionID }); i >= 0 {
				proj.ProviderSessions[i].Status = domain.ProviderSessionStopped
				proj.ProviderSessions[i].UpdatedAt = det.DetachedAt
				proj.ProviderSessions[i].LastError = cmp.Or(det.Reason, proj.ProviderSessions[i].LastError)
			}
		})

	case domain.EventProviderThreadUpdated:
		err = applyEventPayload(ev, payload, func(pt domain.ProviderThread) {
			if known := findProviderThread(proj, pt.ID); known != nil {
				pt.ScheduledSession = known.ScheduledSession
				if known.Status == domain.ProviderThreadClosed {
					pt.Status = domain.ProviderThreadClosed
				}
			}
			if ev.RunID != nil {
				if run := findRun(proj, *ev.RunID); run != nil && run.IsScheduledSession() {
					pt.ScheduledSession = true
				}
			}
			upsertProviderThread(proj, pt)
			if pt.Status == domain.ProviderThreadClosed && proj.Thread.ActiveProviderThreadID != nil && *proj.Thread.ActiveProviderThreadID == pt.ID {
				proj.Thread.ActiveProviderThreadID = nil
			}
			if pt.AppThreadID != nil && *pt.AppThreadID == proj.Thread.ID && !isRetired(pt) &&
				(pt.ProviderInstanceID == "" || pt.ProviderInstanceID == proj.Thread.ProviderInstanceID) {
				id := pt.ID
				proj.Thread.ActiveProviderThreadID = &id
			}
		})

	case domain.EventProviderTurnUpdated:
		err = applyAndUpsert(ev, payload, &proj.ProviderTurns, func(t domain.ProviderTurn) domain.ProviderTurnID { return t.ID })

	case domain.EventRuntimeRequestUpdated:
		err = applyEventPayload(ev, payload, func(req domain.RuntimeRequest) {
			if proj.Thread.SnoozedUntil != nil && req.Status == domain.RuntimeRequestPending && !slices.ContainsFunc(proj.RuntimeRequests, func(prev domain.RuntimeRequest) bool {
				return prev.ID == req.ID && prev.Status == domain.RuntimeRequestPending
			}) {
				proj.Thread.SnoozedUntil = nil
			}
			upsertByID(&proj.RuntimeRequests, req, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
			if req.Status == domain.RuntimeRequestPending {
				proj.Thread.SettledAt = nil
			}
		})

	case domain.EventMessageUpdated:
		var p MessageUpdatedPayload
		p, err = resolveMessageUpdatedPayload(ev, payload)
		if err == nil {
			upsertMessage(proj, p.Message, p.AppendDelta)
			if p.Message.Role == domain.MessageRoleUser {
				proj.Thread.SettledAt = nil
			}
		}

	case domain.EventTurnItemUpdated:
		var p TurnItemUpdatedPayload
		p, err = resolveTurnItemUpdatedPayload(ev, payload)
		if err == nil {
			upsertTurnItem(proj, p.Item, p.AppendTextDelta, p.AppendOutputDelta, ev.OccurredAt)
			if p.Item.Type == domain.TurnItemError {
				proj.Thread.SettledAt = nil
			}
		}

	case domain.EventPlanUpdated:
		err = applyAndUpsert(ev, payload, &proj.Plans, func(p domain.PlanArtifact) domain.PlanID { return p.ID })

	case domain.EventCheckpointScopeCreated:
		err = applyAndUpsert(ev, payload, &proj.CheckpointScopes, func(s domain.CheckpointScope) domain.CheckpointScopeID { return s.ID })

	case domain.EventCheckpointCaptured:
		err = applyEventPayload(ev, payload, func(cp domain.Checkpoint) {
			upsertByID(&proj.Checkpoints, cp, func(c domain.Checkpoint) domain.CheckpointID { return c.ID })
			if cp.RunID != nil && *cp.RunID != "" {
				if i := slices.IndexFunc(proj.Runs, func(r domain.Run) bool { return r.ID == *cp.RunID }); i >= 0 {
					id := cp.ID
					proj.Runs[i].CheckpointID = &id
				}
			}
		})

	case domain.EventCheckpointRollbackRequested:
		err = applyEventPayload(ev, payload, func(p CheckpointRollbackRequestedPayload) {
			reqID := p.RequestID
			proj.Thread.RollbackRequestID = &reqID
			proj.Thread.RollbackFailure = nil
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventCheckpointRollbackCompleted:
		err = applyEventPayload(ev, payload, func(p CheckpointRollbackCompletedPayload) {
			proj.Thread.RollbackRequestID = nil
			proj.Thread.RollbackFailure = nil
			proj.Thread.RollbackRedo = cloneRedoSnapshot(p.RedoSnapshot)
			proj.Thread.UpdatedAt = ev.OccurredAt
			rolledBack := toSet(p.RolledBackRunIDs)
			for i := range proj.Runs {
				if _, ok := rolledBack[proj.Runs[i].ID]; ok {
					proj.Runs[i].Status = domain.RunStatusRolledBack
				}
			}
			for i := range proj.Plans {
				if proj.Plans[i].RunID != nil {
					if _, ok := rolledBack[*proj.Plans[i].RunID]; ok && proj.Plans[i].Status != domain.PlanStatusSuperseded {
						proj.Plans[i].Status = domain.PlanStatusSuperseded
					}
				}
			}
			for i := range proj.RuntimeRequests {
				req := &proj.RuntimeRequests[i]
				if req.Status != domain.RuntimeRequestPending || req.RunID == nil {
					continue
				}
				if _, ok := rolledBack[*req.RunID]; ok {
					ts := ev.OccurredAt
					req.Status = domain.RuntimeRequestCancelled
					req.ResolvedAt = &ts
					req.Reason = "Rolled back"
					req.ResponseCapability = domain.RuntimeRequestResponseCapability{
						Type:   "not_resumable",
						Reason: "Rolled back",
					}
				}
			}
			staleCPs := toSet(p.StaleCheckpointIDs)
			for i := range proj.Checkpoints {
				if _, ok := staleCPs[proj.Checkpoints[i].ID]; ok {
					proj.Checkpoints[i].Status = domain.CheckpointStatusStale
				}
			}
		})

	case domain.EventCheckpointRollbackFailed:
		err = applyEventPayload(ev, payload, func(p CheckpointRollbackFailedPayload) {
			proj.Thread.RollbackRequestID = nil
			proj.Thread.RollbackFailure = &domain.RollbackFailure{
				RequestID: p.RequestID,
				Message:   p.Message,
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventCheckpointRedoRequested:
		err = applyEventPayload(ev, payload, func(p CheckpointRedoRequestedPayload) {
			reqID := p.RequestID
			proj.Thread.RollbackRequestID = &reqID
			proj.Thread.RollbackFailure = nil
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventCheckpointRedoCompleted:
		err = applyEventPayload(ev, payload, func(p CheckpointRedoCompletedPayload) {
			proj.Thread.RollbackRequestID = nil
			proj.Thread.RollbackFailure = nil
			proj.Thread.RollbackRedo = nil
			proj.Thread.UpdatedAt = ev.OccurredAt
			if len(p.RestoredRuns) > 0 {
				byRun := make(map[domain.RunID]domain.RunStatus, len(p.RestoredRuns))
				for _, r := range p.RestoredRuns {
					byRun[r.RunID] = r.PreviousStatus
				}
				for i := range proj.Runs {
					if status, ok := byRun[proj.Runs[i].ID]; ok {
						proj.Runs[i].Status = status
					}
				}
			}
			if len(p.RestoredPlans) > 0 {
				byPlan := make(map[domain.PlanID]domain.PlanArtifactStatus, len(p.RestoredPlans))
				for _, pl := range p.RestoredPlans {
					byPlan[pl.PlanID] = pl.PreviousStatus
				}
				for i := range proj.Plans {
					if status, ok := byPlan[proj.Plans[i].ID]; ok {
						proj.Plans[i].Status = status
					}
				}
			}
			if len(p.RestoredCheckpoints) > 0 {
				byCP := make(map[domain.CheckpointID]domain.CheckpointStatus, len(p.RestoredCheckpoints))
				for _, cp := range p.RestoredCheckpoints {
					byCP[cp.CheckpointID] = cp.PreviousStatus
				}
				for i := range proj.Checkpoints {
					if status, ok := byCP[proj.Checkpoints[i].ID]; ok {
						proj.Checkpoints[i].Status = status
					}
				}
			}
		})

	case domain.EventCheckpointRedoFailed:
		err = applyEventPayload(ev, payload, func(p CheckpointRedoFailedPayload) {
			proj.Thread.RollbackRequestID = nil
			proj.Thread.RollbackFailure = &domain.RollbackFailure{
				RequestID: p.RequestID,
				Message:   p.Message,
			}
			proj.Thread.UpdatedAt = ev.OccurredAt
		})

	case domain.EventCheckpointRedoCleared:
		proj.Thread.RollbackRedo = nil
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventContextHandoffUpdated:
		err = applyAndUpsert(ev, payload, &proj.ContextHandoffs, func(c domain.ContextHandoff) domain.ContextHandoffID { return c.ID })

	case domain.EventContextTransferCreated, domain.EventContextTransferUpdated:
		err = applyAndUpsert(ev, payload, &proj.ContextTransfers, func(c domain.ContextTransfer) domain.ContextTransferID { return c.ID })

	default:
		return fmt.Errorf("apply event: unknown event type %q", ev.Type)
	}

	if err != nil {
		return err
	}
	if !slices.Contains(eventsWithoutActivity, ev.Type) && !ev.OccurredAt.IsZero() && ev.OccurredAt.After(proj.UpdatedAt) {
		proj.UpdatedAt = ev.OccurredAt
	}
	return nil
}

func RebuildProjectionFromEvents(events []domain.StoredEvent) (domain.ThreadProjection, error) {
	var proj domain.ThreadProjection
	for _, se := range events {
		if err := ApplyEvent(&proj, se.Event); err != nil {
			return domain.ThreadProjection{}, fmt.Errorf("rebuild projection at seq %d (%s): %w", se.Sequence, se.Event.Type, err)
		}
	}
	return proj, nil
}

func CloneProjection(p domain.ThreadProjection) domain.ThreadProjection {
	out := p
	out.Thread = cloneAppThread(p.Thread)
	out.Runs = cloneSlice(p.Runs, cloneRun)
	out.Attempts = cloneSlice(p.Attempts, cloneRunAttempt)
	out.Nodes = cloneSlice(p.Nodes, cloneExecutionNode)
	out.Subagents = cloneSlice(p.Subagents, cloneSubagent)
	out.ProviderSessions = cloneSlice(p.ProviderSessions, cloneProviderSession)
	out.ProviderThreads = cloneSlice(p.ProviderThreads, cloneProviderThread)
	out.ProviderTurns = cloneSlice(p.ProviderTurns, cloneProviderTurn)
	out.RuntimeRequests = cloneSlice(p.RuntimeRequests, cloneRuntimeRequest)
	out.Messages = cloneSlice(p.Messages, cloneConversationMessage)
	out.Plans = cloneSlice(p.Plans, clonePlanArtifact)
	out.TurnItems = cloneSlice(p.TurnItems, cloneTurnItem)
	out.CheckpointScopes = cloneSlice(p.CheckpointScopes, cloneCheckpointScope)
	out.Checkpoints = cloneSlice(p.Checkpoints, cloneCheckpoint)
	out.ContextHandoffs = cloneSlice(p.ContextHandoffs, cloneContextHandoff)
	out.ContextTransfers = cloneSlice(p.ContextTransfers, cloneContextTransfer)
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func clonePtrWith[T any](p *T, fn func(T) T) *T {
	if p == nil {
		return nil
	}
	v := fn(*p)
	return &v
}

func cloneSlice[T any](in []T, fn func(T) T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func cloneMap[K comparable, V any](m map[K]V, fn func(V) V) map[K]V {
	if m == nil {
		return nil
	}
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = fn(v)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x, cloneAny)
	case []any:
		return cloneSlice(x, cloneAny)
	case []string:
		return slices.Clone(x)
	default:
		return v
	}
}

func cloneModelSelection(ms domain.ModelSelection) domain.ModelSelection {
	ms.Options = cloneMap(ms.Options, cloneAny)
	return ms
}

func cloneProviderRef(ref *domain.ProviderRef) *domain.ProviderRef {
	return clonePtrWith(ref, func(r domain.ProviderRef) domain.ProviderRef {
		r.Ordinal = clonePtr(r.Ordinal)
		return r
	})
}

func cloneTokenUsage(u *domain.TokenUsage) *domain.TokenUsage {
	return clonePtrWith(u, func(v domain.TokenUsage) domain.TokenUsage {
		v.MaxTokens = clonePtr(v.MaxTokens)
		v.TotalCostUSD = clonePtr(v.TotalCostUSD)
		return v
	})
}

func cloneRedoSnapshot(in *domain.RollbackRedoSnapshot) *domain.RollbackRedoSnapshot {
	if in == nil {
		return nil
	}
	out := *in
	out.RolledBackRuns = slices.Clone(in.RolledBackRuns)
	out.SupersededPlans = slices.Clone(in.SupersededPlans)
	out.StaleCheckpoints = slices.Clone(in.StaleCheckpoints)
	return &out
}

func cloneContinuationChain(in *domain.ContinuationChain) *domain.ContinuationChain {
	if in == nil {
		return nil
	}
	out := *in
	out.Timestamps = slices.Clone(in.Timestamps)
	return &out
}

func cloneAppThread(t domain.AppThread) domain.AppThread {
	t.ModelSelection = cloneModelSelection(t.ModelSelection)
	t.RepoWorktrees = slices.Clone(t.RepoWorktrees)
	t.AdditionalDirs = slices.Clone(t.AdditionalDirs)
	t.WorktreeCleanedAt = clonePtr(t.WorktreeCleanedAt)
	t.ActiveProviderThreadID = clonePtr(t.ActiveProviderThreadID)
	t.Lineage.ParentThreadID = clonePtr(t.Lineage.ParentThreadID)
	t.Lineage.RelationshipToParent = clonePtr(t.Lineage.RelationshipToParent)
	t.ForkedFrom = clonePtr(t.ForkedFrom)
	t.WorkflowOrigin = clonePtr(t.WorkflowOrigin)
	t.RollbackRequestID = clonePtr(t.RollbackRequestID)
	t.RollbackFailure = clonePtr(t.RollbackFailure)
	t.RollbackRedo = cloneRedoSnapshot(t.RollbackRedo)
	t.Goal = clonePtr(t.Goal)
	t.BackgroundWaits = slices.Clone(t.BackgroundWaits)
	t.CancelledBackgroundWork = slices.Clone(t.CancelledBackgroundWork)
	t.ContinuationChain = cloneContinuationChain(t.ContinuationChain)
	t.PinnedAt = clonePtr(t.PinnedAt)
	t.SettledAt = clonePtr(t.SettledAt)
	t.LastReadAt = clonePtr(t.LastReadAt)
	t.ArchivedAt = clonePtr(t.ArchivedAt)
	t.DeletedAt = clonePtr(t.DeletedAt)
	return t
}

func cloneRun(r domain.Run) domain.Run {
	r.ModelSelection = cloneModelSelection(r.ModelSelection)
	r.RuntimeMode = clonePtr(r.RuntimeMode)
	r.InteractionMode = clonePtr(r.InteractionMode)
	r.ProviderThreadID = clonePtr(r.ProviderThreadID)
	r.RootNodeID = clonePtr(r.RootNodeID)
	r.ActiveAttemptID = clonePtr(r.ActiveAttemptID)
	r.QueuePosition = clonePtr(r.QueuePosition)
	r.SteerWhenReadyRunID = clonePtr(r.SteerWhenReadyRunID)
	r.CheckpointID = clonePtr(r.CheckpointID)
	r.ContextHandoffID = clonePtr(r.ContextHandoffID)
	r.RestartContinuationOfRunID = clonePtr(r.RestartContinuationOfRunID)
	r.ManualContinuationOfRunID = clonePtr(r.ManualContinuationOfRunID)
	r.DelegatedTaskID = clonePtr(r.DelegatedTaskID)
	r.CompletionTaskIDs = slices.Clone(r.CompletionTaskIDs)
	r.ContinuesSessionID = clonePtr(r.ContinuesSessionID)
	r.WorkspacePreparation = clonePtr(r.WorkspacePreparation)
	r.PermissionCeiling = clonePtr(r.PermissionCeiling)
	r.Output = clonePtrWith(r.Output, func(out domain.RunOutput) domain.RunOutput {
		out.Value = cloneAny(out.Value)
		return out
	})
	r.StartedAt = clonePtr(r.StartedAt)
	r.CompletedAt = clonePtr(r.CompletedAt)
	return r
}

func cloneRunAttempt(a domain.RunAttempt) domain.RunAttempt {
	a.ProviderSessionID = clonePtr(a.ProviderSessionID)
	a.ProviderTurnID = clonePtr(a.ProviderTurnID)
	a.StartedModes = clonePtr(a.StartedModes)
	a.StartedAt = clonePtr(a.StartedAt)
	a.CompletedAt = clonePtr(a.CompletedAt)
	return a
}

func cloneExecutionNode(n domain.ExecutionNode) domain.ExecutionNode {
	n.RunID = clonePtr(n.RunID)
	n.ParentNodeID = clonePtr(n.ParentNodeID)
	n.ProviderThreadID = clonePtr(n.ProviderThreadID)
	n.ProviderTurnID = clonePtr(n.ProviderTurnID)
	n.NativeItemRef = cloneProviderRef(n.NativeItemRef)
	n.RuntimeRequestID = clonePtr(n.RuntimeRequestID)
	n.CheckpointScopeID = clonePtr(n.CheckpointScopeID)
	n.StartedAt = clonePtr(n.StartedAt)
	n.CompletedAt = clonePtr(n.CompletedAt)
	return n
}

func cloneSubagent(s domain.Subagent) domain.Subagent {
	s.RunID = clonePtr(s.RunID)
	s.ProviderThreadID = clonePtr(s.ProviderThreadID)
	s.ChildThreadID = clonePtr(s.ChildThreadID)
	s.NativeTaskRef = cloneProviderRef(s.NativeTaskRef)
	s.ModelSelection = clonePtrWith(s.ModelSelection, cloneModelSelection)
	s.StartedAt = clonePtr(s.StartedAt)
	s.CompletedAt = clonePtr(s.CompletedAt)
	return s
}

func cloneProviderSession(ps domain.ProviderSession) domain.ProviderSession {
	ps.Capabilities.Context.MaxRecommendedHandoffChars = clonePtr(ps.Capabilities.Context.MaxRecommendedHandoffChars)
	ps.Capabilities.RuntimePolicy.SupportedRuntimeModes = slices.Clone(ps.Capabilities.RuntimePolicy.SupportedRuntimeModes)
	ps.Capabilities.RuntimePolicy.SupportedInteractionModes = slices.Clone(ps.Capabilities.RuntimePolicy.SupportedInteractionModes)
	return ps
}

func cloneProviderThread(pt domain.ProviderThread) domain.ProviderThread {
	pt.ProviderSessionID = clonePtr(pt.ProviderSessionID)
	pt.AppThreadID = clonePtr(pt.AppThreadID)
	pt.OwnerNodeID = clonePtr(pt.OwnerNodeID)
	pt.NativeThreadRef = cloneProviderRef(pt.NativeThreadRef)
	pt.NativeConversationHeadRef = cloneProviderRef(pt.NativeConversationHeadRef)
	pt.FirstRunOrdinal = clonePtr(pt.FirstRunOrdinal)
	pt.LastRunOrdinal = clonePtr(pt.LastRunOrdinal)
	pt.HandoffIDs = slices.Clone(pt.HandoffIDs)
	pt.ForkedFrom = clonePtrWith(pt.ForkedFrom, func(ff domain.ProviderThreadForkOrigin) domain.ProviderThreadForkOrigin {
		ff.ProviderTurnID = clonePtr(ff.ProviderTurnID)
		ff.CheckpointID = clonePtr(ff.CheckpointID)
		return ff
	})
	pt.ContextUsage = cloneTokenUsage(pt.ContextUsage)
	pt.Metadata = cloneMap(pt.Metadata, cloneAny)
	return pt
}

func cloneProviderTurn(t domain.ProviderTurn) domain.ProviderTurn {
	t.RunAttemptID = clonePtr(t.RunAttemptID)
	t.NativeTurnRef = cloneProviderRef(t.NativeTurnRef)
	t.NativeThreadRef = cloneProviderRef(t.NativeThreadRef)
	t.TokenUsage = cloneTokenUsage(t.TokenUsage)
	t.StartedAt = clonePtr(t.StartedAt)
	t.CompletedAt = clonePtr(t.CompletedAt)
	return t
}

func cloneQuestions(qs []domain.UserInputQuestion) []domain.UserInputQuestion {
	return cloneSlice(qs, func(q domain.UserInputQuestion) domain.UserInputQuestion {
		q.Options = slices.Clone(q.Options)
		return q
	})
}

func cloneRuntimeRequest(r domain.RuntimeRequest) domain.RuntimeRequest {
	r.RunID = clonePtr(r.RunID)
	r.SubagentID = clonePtr(r.SubagentID)
	r.ProviderTurnID = clonePtr(r.ProviderTurnID)
	r.NativeRequestRef = cloneProviderRef(r.NativeRequestRef)
	r.ToolItemID = clonePtr(r.ToolItemID)
	r.Options = slices.Clone(r.Options)
	r.Questions = cloneQuestions(r.Questions)
	r.ResponseCapability.ProviderSessionID = clonePtr(r.ResponseCapability.ProviderSessionID)
	r.Decision = clonePtr(r.Decision)
	r.Answers = cloneMap(r.Answers, cloneAny)
	r.ResolvedAt = clonePtr(r.ResolvedAt)
	return r
}

func cloneConversationMessage(m domain.ConversationMessage) domain.ConversationMessage {
	m.RunID = clonePtr(m.RunID)
	m.NodeID = clonePtr(m.NodeID)
	m.Attachments = slices.Clone(m.Attachments)
	m.SenderThreadID = clonePtr(m.SenderThreadID)
	return m
}

func clonePlanArtifact(p domain.PlanArtifact) domain.PlanArtifact {
	p.RunID = clonePtr(p.RunID)
	p.Steps = slices.Clone(p.Steps)
	return p
}

func cloneTurnItem(it domain.TurnItem) domain.TurnItem {
	it.RunID = clonePtr(it.RunID)
	it.NodeID = clonePtr(it.NodeID)
	it.ProviderThreadID = clonePtr(it.ProviderThreadID)
	it.ProviderTurnID = clonePtr(it.ProviderTurnID)
	it.NativeItemRef = cloneProviderRef(it.NativeItemRef)
	it.ParentItemID = clonePtr(it.ParentItemID)
	it.MessageID = clonePtr(it.MessageID)
	it.Attachments = slices.Clone(it.Attachments)
	it.PlanID = clonePtr(it.PlanID)
	it.Steps = slices.Clone(it.Steps)
	it.Input = cloneAny(it.Input)
	it.ExitCode = clonePtr(it.ExitCode)
	it.Edits = slices.Clone(it.Edits)
	it.FileChanges = slices.Clone(it.FileChanges)
	it.FileResults = slices.Clone(it.FileResults)
	it.WebResults = slices.Clone(it.WebResults)
	it.RequestID = clonePtr(it.RequestID)
	it.Options = slices.Clone(it.Options)
	it.Questions = cloneQuestions(it.Questions)
	it.Answers = cloneMap(it.Answers, cloneAny)
	it.CheckpointID = clonePtr(it.CheckpointID)
	it.ScopeID = clonePtr(it.ScopeID)
	it.Files = slices.Clone(it.Files)
	it.FilesTotal = clonePtr(it.FilesTotal)
	it.Failure = clonePtrWith(it.Failure, func(f domain.ProviderFailure) domain.ProviderFailure {
		f.Retryable = clonePtr(f.Retryable)
		f.ResetAt = clonePtr(f.ResetAt)
		return f
	})
	it.Retry = clonePtrWith(it.Retry, func(rt domain.ProviderRetry) domain.ProviderRetry {
		rt.MaxAttempts = clonePtr(rt.MaxAttempts)
		rt.RetryDelayMs = clonePtr(rt.RetryDelayMs)
		return rt
	})
	it.ContextHandoffID = clonePtr(it.ContextHandoffID)
	it.TargetThreadID = clonePtr(it.TargetThreadID)
	it.ForkSource = clonePtr(it.ForkSource)
	it.SubagentID = clonePtr(it.SubagentID)
	it.ChildThreadID = clonePtr(it.ChildThreadID)
	it.UnresponsiveAt = clonePtr(it.UnresponsiveAt)
	it.StartedAt = clonePtr(it.StartedAt)
	it.CompletedAt = clonePtr(it.CompletedAt)
	return it
}

func cloneCheckpointScope(sc domain.CheckpointScope) domain.CheckpointScope {
	sc.RunID = clonePtr(sc.RunID)
	sc.ParentScopeID = clonePtr(sc.ParentScopeID)
	sc.ProviderThreadID = clonePtr(sc.ProviderThreadID)
	return sc
}

func cloneCheckpoint(cp domain.Checkpoint) domain.Checkpoint {
	cp.RunID = clonePtr(cp.RunID)
	cp.ParentCheckpointID = clonePtr(cp.ParentCheckpointID)
	cp.AppRunOrdinal = clonePtr(cp.AppRunOrdinal)
	cp.RepoCommits = maps.Clone(cp.RepoCommits)
	cp.Files = slices.Clone(cp.Files)
	cp.FilesTotal = clonePtr(cp.FilesTotal)
	return cp
}

func cloneContextHandoff(h domain.ContextHandoff) domain.ContextHandoff {
	h.TransferID = clonePtr(h.TransferID)
	h.FromProviderThreadIDs = slices.Clone(h.FromProviderThreadIDs)
	h.SummaryMessageID = clonePtr(h.SummaryMessageID)
	h.History = clonePtrWith(h.History, func(hist domain.ContextHandoffHistory) domain.ContextHandoffHistory {
		hist.Messages = cloneSlice(hist.Messages, func(m domain.HistoricalMessage) domain.HistoricalMessage {
			m.RunID = clonePtr(m.RunID)
			m.ProviderThreadID = clonePtr(m.ProviderThreadID)
			return m
		})
		hist.OmittedItemIDs = slices.Clone(hist.OmittedItemIDs)
		return hist
	})
	h.Attachments = slices.Clone(h.Attachments)
	h.Delivery = clonePtrWith(h.Delivery, func(d domain.ContextHandoffDelivery) domain.ContextHandoffDelivery {
		d.ItemIDs = slices.Clone(d.ItemIDs)
		d.OmittedItemIDs = slices.Clone(d.OmittedItemIDs)
		return d
	})
	h.CreatedByProviderInstanceID = clonePtr(h.CreatedByProviderInstanceID)
	return h
}

func cloneContextSourcePoint(sp domain.ContextSourcePoint) domain.ContextSourcePoint {
	sp.RunID = clonePtr(sp.RunID)
	sp.CheckpointID = clonePtr(sp.CheckpointID)
	sp.TurnItemID = clonePtr(sp.TurnItemID)
	sp.ProviderThreadRef = cloneProviderRef(sp.ProviderThreadRef)
	sp.ProviderTurnRef = cloneProviderRef(sp.ProviderTurnRef)
	return sp
}

func cloneContextTransfer(x domain.ContextTransfer) domain.ContextTransfer {
	x.SourcePoint = cloneContextSourcePoint(x.SourcePoint)
	x.BasePoint = clonePtrWith(x.BasePoint, cloneContextSourcePoint)
	x.SourceProviderInstanceID = clonePtr(x.SourceProviderInstanceID)
	x.TargetProviderInstanceID = clonePtr(x.TargetProviderInstanceID)
	x.TargetRunID = clonePtr(x.TargetRunID)
	x.Resolution = clonePtrWith(x.Resolution, func(res domain.ContextTransferResolution) domain.ContextTransferResolution {
		res.ProviderThreadRef = cloneProviderRef(res.ProviderThreadRef)
		res.ContextHandoffID = clonePtr(res.ContextHandoffID)
		return res
	})
	x.ConsumedAt = clonePtr(x.ConsumedAt)
	return x
}

func upsertByID[T any, ID comparable](items *[]T, item T, id func(T) ID) {
	target := id(item)
	if i := slices.IndexFunc(*items, func(existing T) bool { return id(existing) == target }); i >= 0 {
		(*items)[i] = item
		return
	}
	*items = append(*items, item)
}

func findByID[T any, ID comparable](items []T, target ID, id func(T) ID) *T {
	i := slices.IndexFunc(items, func(existing T) bool { return id(existing) == target })
	if i < 0 {
		return nil
	}
	found := items[i]
	return &found
}

func upsertProviderThread(proj *domain.ThreadProjection, pt domain.ProviderThread) {
	if i := slices.IndexFunc(proj.ProviderThreads, func(existing domain.ProviderThread) bool { return existing.ID == pt.ID }); i >= 0 {
		pt.ContextUsage = carryTokenUsage(proj.ProviderThreads[i].ContextUsage, pt.ContextUsage)
		proj.ProviderThreads[i] = pt
		return
	}
	proj.ProviderThreads = append(proj.ProviderThreads, pt)
}

func carryTokenUsage(prev, next *domain.TokenUsage) *domain.TokenUsage {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	merged := *next
	merged.MaxTokens = cmp.Or(next.MaxTokens, prev.MaxTokens)
	merged.TotalCostUSD = cmp.Or(next.TotalCostUSD, prev.TotalCostUSD)
	return &merged
}

func upsertMessage(proj *domain.ThreadProjection, msg domain.ConversationMessage, appendDelta bool) {
	i := len(proj.Messages) - 1
	for i >= 0 && proj.Messages[i].ID != msg.ID {
		i--
	}
	if i < 0 {
		proj.Messages = append(proj.Messages, msg)
		return
	}
	if !appendDelta {
		proj.Messages[i] = msg
		return
	}
	proj.Messages[i].Text += msg.Text
	proj.Messages[i].Streaming = msg.Streaming
	proj.Messages[i].UpdatedAt = msg.UpdatedAt
	if msg.RunID != nil {
		proj.Messages[i].RunID = msg.RunID
	}
}

func upsertTurnItem(proj *domain.ThreadProjection, item domain.TurnItem, appendText, appendOutput bool, occurredAt time.Time) {
	i := len(proj.TurnItems) - 1
	for i >= 0 && proj.TurnItems[i].ID != item.ID {
		i--
	}
	if i < 0 {
		added := item
		added.Ordinal = cmp.Or(item.Ordinal, nextItemOrdinal(proj))
		added.StartedAt = cmp.Or(item.StartedAt, &occurredAt)
		proj.TurnItems = append(proj.TurnItems, added)
		return
	}
	existing := &proj.TurnItems[i]
	if appendText {
		existing.Text += item.Text
		existing.Streaming = item.Streaming
		existing.Status = item.Status
		existing.UpdatedAt = item.UpdatedAt
		return
	}
	if appendOutput {
		existing.Output += item.Output
		existing.UpdatedAt = item.UpdatedAt
		existing.Status = cmp.Or(item.Status, existing.Status)
		return
	}
	replaced := item
	replaced.Ordinal = cmp.Or(item.Ordinal, existing.Ordinal)
	replaced.StartedAt = cmp.Or(item.StartedAt, existing.StartedAt)
	if waitsInQueue(*existing) && !waitsInQueue(replaced) {
		replaced.Ordinal = nextItemOrdinal(proj)
		proj.TurnItems = append(slices.Delete(proj.TurnItems, i, i+1), replaced)
		return
	}
	proj.TurnItems[i] = replaced
}

func waitsInQueue(item domain.TurnItem) bool {
	return item.InputIntent == domain.InputIntentQueuedTurn && item.Status == domain.TurnItemStatusPending
}

func nextItemOrdinal(proj *domain.ThreadProjection) int {
	if len(proj.TurnItems) == 0 {
		return 0
	}
	return proj.TurnItems[len(proj.TurnItems)-1].Ordinal + 1
}
