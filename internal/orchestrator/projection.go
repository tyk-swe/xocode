package orchestrator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// Event payload structs committed to EventStore and applied purely by ApplyEvent.

type ThreadArchivedPayload struct {
	ArchivedAt time.Time `json:"archivedAt"`
}

type ThreadDeletedPayload struct {
	DeletedAt time.Time `json:"deletedAt"`
}

type ThreadMetadataUpdatedPayload struct {
	Title        *string `json:"title,omitempty"`
	Branch       *string `json:"branch,omitempty"`
	WorktreePath *string `json:"worktreePath,omitempty"`
}

type ThreadPinnedUpdatedPayload struct {
	Pinned   bool       `json:"pinned"`
	PinnedAt *time.Time `json:"pinnedAt,omitempty"`
}

type ThreadSettledUpdatedPayload struct {
	Settled   bool       `json:"settled"`
	SettledAt *time.Time `json:"settledAt,omitempty"`
}

type ThreadReadMarkedPayload struct {
	ReadAt time.Time `json:"readAt"`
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
	RequestID    domain.CommandID         `json:"requestId"`
	ScopeID      domain.CheckpointScopeID `json:"scopeId"`
	CheckpointID domain.CheckpointID      `json:"checkpointId"`
	RestoreFiles bool                     `json:"restoreFiles"`
	RequestedAt  time.Time                `json:"requestedAt"`
}

type CheckpointRollbackCompletedPayload struct {
	RequestID          domain.CommandID         `json:"requestId"`
	ScopeID            domain.CheckpointScopeID `json:"scopeId"`
	CheckpointID       domain.CheckpointID      `json:"checkpointId"`
	RestoredRef        domain.CheckpointRef     `json:"restoredRef,omitempty"`
	RolledBackRunIDs   []domain.RunID           `json:"rolledBackRunIds,omitempty"`
	StaleCheckpointIDs []domain.CheckpointID    `json:"staleCheckpointIds,omitempty"`
}

type CheckpointRollbackFailedPayload struct {
	RequestID domain.CommandID `json:"requestId"`
	Message   string           `json:"message"`
}

// ApplyEvent purely and deterministically applies ev onto proj (zero I/O).
func ApplyEvent(proj *domain.ThreadProjection, ev domain.DomainEvent) error {
	if proj == nil {
		return fmt.Errorf("apply event: nil projection")
	}

	switch ev.Type {
	case domain.EventThreadCreated:
		var thread domain.AppThread
		if err := json.Unmarshal(ev.Payload, &thread); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if thread.Lineage.RootThreadID == "" {
			thread.Lineage.RootThreadID = thread.ID
		}
		proj.Thread = thread

	case domain.EventThreadArchived:
		var p ThreadArchivedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		ts := p.ArchivedAt
		if ts.IsZero() {
			ts = ev.OccurredAt
		}
		proj.Thread.ArchivedAt = &ts
		proj.Thread.UpdatedAt = ts

	case domain.EventThreadUnarchived:
		proj.Thread.ArchivedAt = nil
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadDeleted:
		var p ThreadDeletedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		ts := p.DeletedAt
		if ts.IsZero() {
			ts = ev.OccurredAt
		}
		proj.Thread.DeletedAt = &ts
		proj.Thread.UpdatedAt = ts

	case domain.EventThreadMetadataUpdated:
		var p ThreadMetadataUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if p.Title != nil {
			proj.Thread.Title = *p.Title
		}
		if p.Branch != nil {
			proj.Thread.Branch = *p.Branch
		}
		if p.WorktreePath != nil {
			proj.Thread.WorktreePath = *p.WorktreePath
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadPinnedUpdated:
		var p ThreadPinnedUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if p.Pinned {
			ts := ev.OccurredAt
			if p.PinnedAt != nil && !p.PinnedAt.IsZero() {
				ts = *p.PinnedAt
			}
			proj.Thread.PinnedAt = &ts
		} else {
			proj.Thread.PinnedAt = nil
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadSettledUpdated:
		var p ThreadSettledUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if p.Settled {
			ts := ev.OccurredAt
			if p.SettledAt != nil && !p.SettledAt.IsZero() {
				ts = *p.SettledAt
			}
			proj.Thread.SettledAt = &ts
		} else {
			proj.Thread.SettledAt = nil
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadReadMarked:
		var p ThreadReadMarkedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		ts := p.ReadAt
		if ts.IsZero() {
			ts = ev.OccurredAt
		}
		proj.Thread.LastReadAt = &ts

	case domain.EventThreadRuntimeModeUpdated:
		var p ThreadRuntimeModeUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.RuntimeMode = p.RuntimeMode
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadInteractionModeUpdated:
		var p ThreadInteractionModeUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.InteractionMode = p.InteractionMode
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadModelSelectionUpdated:
		var p ThreadModelSelectionUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.ModelSelection = p.ModelSelection
		if p.ModelSelection.InstanceID != "" {
			proj.Thread.ProviderInstanceID = p.ModelSelection.InstanceID
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventThreadProviderSwitched:
		var p ThreadProviderSwitchedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.ProviderInstanceID = p.ProviderInstanceID
		proj.Thread.ModelSelection = p.ModelSelection
		if p.ClearActiveThread {
			proj.Thread.ActiveProviderThreadID = nil
		} else if p.ActiveProviderThreadID != nil {
			id := *p.ActiveProviderThreadID
			proj.Thread.ActiveProviderThreadID = &id
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventRunCreated, domain.EventRunUpdated:
		var run domain.Run
		if err := json.Unmarshal(ev.Payload, &run); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertRun(proj, run)
		if ev.Type == domain.EventRunCreated || run.Status == domain.RunStatusFailed {
			proj.Thread.SettledAt = nil
		}

	case domain.EventRunOutputSubmitted:
		var p RunOutputSubmittedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		for i := range proj.Runs {
			if proj.Runs[i].ID == p.RunID {
				out := p.Output
				proj.Runs[i].Output = &out
				break
			}
		}

	case domain.EventRunAttemptCreated, domain.EventRunAttemptUpdated:
		var att domain.RunAttempt
		if err := json.Unmarshal(ev.Payload, &att); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertAttempt(proj, att)

	case domain.EventNodeUpdated:
		var node domain.ExecutionNode
		if err := json.Unmarshal(ev.Payload, &node); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertNode(proj, node)

	case domain.EventSubagentUpdated:
		var sub domain.Subagent
		if err := json.Unmarshal(ev.Payload, &sub); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertSubagent(proj, sub)

	case domain.EventProviderSessionAttached, domain.EventProviderSessionUpdated:
		var ps domain.ProviderSession
		if err := json.Unmarshal(ev.Payload, &ps); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertProviderSession(proj, ps)

	case domain.EventProviderSessionDetached:
		var det domain.ProviderSessionDetached
		if err := json.Unmarshal(ev.Payload, &det); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		for i := range proj.ProviderSessions {
			if proj.ProviderSessions[i].ID == det.ProviderSessionID {
				proj.ProviderSessions[i].Status = domain.ProviderSessionStopped
				proj.ProviderSessions[i].UpdatedAt = det.DetachedAt
				if det.Reason != "" {
					proj.ProviderSessions[i].LastError = det.Reason
				}
				break
			}
		}

	case domain.EventProviderThreadUpdated:
		var pt domain.ProviderThread
		if err := json.Unmarshal(ev.Payload, &pt); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if known := findProviderThread(proj, pt.ID); known != nil && known.Status == domain.ProviderThreadClosed {
			pt.Status = domain.ProviderThreadClosed
		}
		upsertProviderThread(proj, pt)
		if pt.Status == domain.ProviderThreadClosed && proj.Thread.ActiveProviderThreadID != nil && *proj.Thread.ActiveProviderThreadID == pt.ID {
			proj.Thread.ActiveProviderThreadID = nil
		}
		if pt.AppThreadID != nil && *pt.AppThreadID == proj.Thread.ID &&
			pt.Status != domain.ProviderThreadClosed && pt.Status != domain.ProviderThreadArchived {
			if pt.ProviderInstanceID == "" || pt.ProviderInstanceID == proj.Thread.ProviderInstanceID {
				id := pt.ID
				proj.Thread.ActiveProviderThreadID = &id
			}
		}

	case domain.EventProviderTurnUpdated:
		var turn domain.ProviderTurn
		if err := json.Unmarshal(ev.Payload, &turn); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertProviderTurn(proj, turn)

	case domain.EventRuntimeRequestUpdated:
		var req domain.RuntimeRequest
		if err := json.Unmarshal(ev.Payload, &req); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertRuntimeRequest(proj, req)
		if req.Status == domain.RuntimeRequestPending {
			proj.Thread.SettledAt = nil
		}

	case domain.EventMessageUpdated:
		var p MessageUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		// Backward-compatible direct ConversationMessage payload fallback.
		if p.Message.ID == "" {
			var direct domain.ConversationMessage
			if err := json.Unmarshal(ev.Payload, &direct); err == nil && direct.ID != "" {
				p.Message = direct
			}
		}
		upsertMessage(proj, p.Message, p.AppendDelta)
		if p.Message.Role == domain.MessageRoleUser {
			proj.Thread.SettledAt = nil
		}

	case domain.EventTurnItemUpdated:
		var p TurnItemUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		if p.Item.ID == "" {
			var direct domain.TurnItem
			if err := json.Unmarshal(ev.Payload, &direct); err == nil && direct.ID != "" {
				p.Item = direct
			}
		}
		upsertTurnItem(proj, p.Item, p.AppendTextDelta, p.AppendOutputDelta, ev.OccurredAt)
		if p.Item.Type == domain.TurnItemError {
			proj.Thread.SettledAt = nil
		}

	case domain.EventPlanUpdated:
		var plan domain.PlanArtifact
		if err := json.Unmarshal(ev.Payload, &plan); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertPlan(proj, plan)

	case domain.EventCheckpointScopeCreated:
		var scope domain.CheckpointScope
		if err := json.Unmarshal(ev.Payload, &scope); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertCheckpointScope(proj, scope)

	case domain.EventCheckpointCaptured:
		var cp domain.Checkpoint
		if err := json.Unmarshal(ev.Payload, &cp); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertCheckpoint(proj, cp)
		if cp.RunID != nil && *cp.RunID != "" {
			for i := range proj.Runs {
				if proj.Runs[i].ID == *cp.RunID {
					id := cp.ID
					proj.Runs[i].CheckpointID = &id
					break
				}
			}
		}

	case domain.EventCheckpointRollbackRequested:
		var p CheckpointRollbackRequestedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		reqID := p.RequestID
		proj.Thread.RollbackRequestID = &reqID
		proj.Thread.RollbackFailure = nil
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventCheckpointRollbackCompleted:
		var p CheckpointRollbackCompletedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.RollbackRequestID = nil
		proj.Thread.RollbackFailure = nil
		proj.Thread.UpdatedAt = ev.OccurredAt
		rolledBack := make(map[domain.RunID]struct{}, len(p.RolledBackRunIDs))
		for _, id := range p.RolledBackRunIDs {
			rolledBack[id] = struct{}{}
		}
		for i := range proj.Runs {
			if _, ok := rolledBack[proj.Runs[i].ID]; ok {
				proj.Runs[i].Status = domain.RunStatusRolledBack
			}
		}
		staleCPs := make(map[domain.CheckpointID]struct{}, len(p.StaleCheckpointIDs))
		for _, id := range p.StaleCheckpointIDs {
			staleCPs[id] = struct{}{}
		}
		for i := range proj.Checkpoints {
			if _, ok := staleCPs[proj.Checkpoints[i].ID]; ok {
				proj.Checkpoints[i].Status = domain.CheckpointStatusStale
			}
		}

	case domain.EventCheckpointRollbackFailed:
		var p CheckpointRollbackFailedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		proj.Thread.RollbackRequestID = nil
		proj.Thread.RollbackFailure = &domain.RollbackFailure{
			RequestID: p.RequestID,
			Message:   p.Message,
		}
		proj.Thread.UpdatedAt = ev.OccurredAt

	case domain.EventContextHandoffUpdated:
		var h domain.ContextHandoff
		if err := json.Unmarshal(ev.Payload, &h); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertContextHandoff(proj, h)

	case domain.EventContextTransferCreated, domain.EventContextTransferUpdated:
		var xfr domain.ContextTransfer
		if err := json.Unmarshal(ev.Payload, &xfr); err != nil {
			return fmt.Errorf("apply %s: %w", ev.Type, err)
		}
		upsertContextTransfer(proj, xfr)

	default:
		return fmt.Errorf("apply event: unknown event type %q", ev.Type)
	}

	if ev.Type != domain.EventThreadReadMarked && !ev.OccurredAt.IsZero() && ev.OccurredAt.After(proj.UpdatedAt) {
		proj.UpdatedAt = ev.OccurredAt
	}
	RebuildVisibleTurnItems(proj)
	return nil
}

// RebuildVisibleTurnItems deterministically recomputes proj.VisibleTurnItems excluding
// rolled-back runs and cancelled unstarted queued turns.
func RebuildVisibleTurnItems(proj *domain.ThreadProjection) {
	if proj == nil {
		return
	}
	hiddenRuns := make(map[domain.RunID]struct{})
	for _, r := range proj.Runs {
		if r.Status == domain.RunStatusRolledBack {
			hiddenRuns[r.ID] = struct{}{}
		} else if r.Status == domain.RunStatusCancelled && r.StartedAt == nil {
			hiddenRuns[r.ID] = struct{}{}
		}
	}

	visible := make([]domain.ProjectedTurnItem, 0, len(proj.TurnItems))
	pos := 0
	for _, item := range proj.TurnItems {
		if item.RunID != nil {
			if _, hidden := hiddenRuns[*item.RunID]; hidden {
				continue
			}
		}
		visible = append(visible, domain.ProjectedTurnItem{
			Position:       pos,
			Visibility:     "local",
			SourceThreadID: proj.Thread.ID,
			SourceItemID:   item.ID,
			Item:           item,
		})
		pos++
	}
	proj.VisibleTurnItems = visible
}

// CloneProjection produces a deep copy of a ThreadProjection safe for sharing across goroutines.
func CloneProjection(p domain.ThreadProjection) domain.ThreadProjection {
	raw, err := json.Marshal(p)
	if err != nil {
		return p
	}
	var out domain.ThreadProjection
	if err := json.Unmarshal(raw, &out); err != nil {
		return p
	}
	return out
}

func upsertRun(proj *domain.ThreadProjection, run domain.Run) {
	if i := slices.IndexFunc(proj.Runs, func(existing domain.Run) bool { return existing.ID == run.ID }); i >= 0 {
		proj.Runs[i] = run
	} else {
		proj.Runs = append(proj.Runs, run)
	}
	sort.SliceStable(proj.Runs, func(i, j int) bool {
		return proj.Runs[i].Ordinal < proj.Runs[j].Ordinal
	})
}

func upsertAttempt(proj *domain.ThreadProjection, att domain.RunAttempt) {
	for i := range proj.Attempts {
		if proj.Attempts[i].ID == att.ID {
			proj.Attempts[i] = att
			return
		}
	}
	proj.Attempts = append(proj.Attempts, att)
}

func upsertNode(proj *domain.ThreadProjection, node domain.ExecutionNode) {
	for i := range proj.Nodes {
		if proj.Nodes[i].ID == node.ID {
			proj.Nodes[i] = node
			return
		}
	}
	proj.Nodes = append(proj.Nodes, node)
}

func upsertSubagent(proj *domain.ThreadProjection, sub domain.Subagent) {
	for i := range proj.Subagents {
		if proj.Subagents[i].ID == sub.ID {
			proj.Subagents[i] = sub
			return
		}
	}
	proj.Subagents = append(proj.Subagents, sub)
}

func upsertProviderSession(proj *domain.ThreadProjection, ps domain.ProviderSession) {
	for i := range proj.ProviderSessions {
		if proj.ProviderSessions[i].ID == ps.ID {
			proj.ProviderSessions[i] = ps
			return
		}
	}
	proj.ProviderSessions = append(proj.ProviderSessions, ps)
}

func upsertProviderThread(proj *domain.ThreadProjection, pt domain.ProviderThread) {
	for i := range proj.ProviderThreads {
		if proj.ProviderThreads[i].ID == pt.ID {
			pt.ContextUsage = carryTokenUsage(proj.ProviderThreads[i].ContextUsage, pt.ContextUsage)
			proj.ProviderThreads[i] = pt
			return
		}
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

func upsertProviderTurn(proj *domain.ThreadProjection, turn domain.ProviderTurn) {
	for i := range proj.ProviderTurns {
		if proj.ProviderTurns[i].ID == turn.ID {
			proj.ProviderTurns[i] = turn
			return
		}
	}
	proj.ProviderTurns = append(proj.ProviderTurns, turn)
}

func upsertRuntimeRequest(proj *domain.ThreadProjection, req domain.RuntimeRequest) {
	for i := range proj.RuntimeRequests {
		if proj.RuntimeRequests[i].ID == req.ID {
			proj.RuntimeRequests[i] = req
			return
		}
	}
	proj.RuntimeRequests = append(proj.RuntimeRequests, req)
}

func upsertMessage(proj *domain.ThreadProjection, msg domain.ConversationMessage, appendDelta bool) {
	for i := range proj.Messages {
		if proj.Messages[i].ID == msg.ID {
			if appendDelta {
				proj.Messages[i].Text += msg.Text
				proj.Messages[i].Streaming = msg.Streaming
				proj.Messages[i].UpdatedAt = msg.UpdatedAt
				if msg.RunID != nil {
					proj.Messages[i].RunID = msg.RunID
				}
			} else {
				proj.Messages[i] = msg
			}
			return
		}
	}
	proj.Messages = append(proj.Messages, msg)
}

func upsertTurnItem(proj *domain.ThreadProjection, item domain.TurnItem, appendText, appendOutput bool, occurredAt time.Time) {
	for i := range proj.TurnItems {
		if proj.TurnItems[i].ID == item.ID {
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
				if item.Status != "" {
					existing.Status = item.Status
				}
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
			return
		}
	}
	added := item
	added.Ordinal = cmp.Or(item.Ordinal, nextItemOrdinal(proj))
	added.StartedAt = cmp.Or(item.StartedAt, &occurredAt)
	proj.TurnItems = append(proj.TurnItems, added)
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

func upsertPlan(proj *domain.ThreadProjection, plan domain.PlanArtifact) {
	for i := range proj.Plans {
		if proj.Plans[i].ID == plan.ID {
			proj.Plans[i] = plan
			return
		}
	}
	proj.Plans = append(proj.Plans, plan)
}

func upsertCheckpointScope(proj *domain.ThreadProjection, scope domain.CheckpointScope) {
	for i := range proj.CheckpointScopes {
		if proj.CheckpointScopes[i].ID == scope.ID {
			proj.CheckpointScopes[i] = scope
			return
		}
	}
	proj.CheckpointScopes = append(proj.CheckpointScopes, scope)
}

func upsertCheckpoint(proj *domain.ThreadProjection, cp domain.Checkpoint) {
	for i := range proj.Checkpoints {
		if proj.Checkpoints[i].ID == cp.ID {
			proj.Checkpoints[i] = cp
			return
		}
	}
	proj.Checkpoints = append(proj.Checkpoints, cp)
}

func upsertContextHandoff(proj *domain.ThreadProjection, h domain.ContextHandoff) {
	for i := range proj.ContextHandoffs {
		if proj.ContextHandoffs[i].ID == h.ID {
			proj.ContextHandoffs[i] = h
			return
		}
	}
	proj.ContextHandoffs = append(proj.ContextHandoffs, h)
}

func upsertContextTransfer(proj *domain.ThreadProjection, xfr domain.ContextTransfer) {
	for i := range proj.ContextTransfers {
		if proj.ContextTransfers[i].ID == xfr.ID {
			proj.ContextTransfers[i] = xfr
			return
		}
	}
	proj.ContextTransfers = append(proj.ContextTransfers, xfr)
}
