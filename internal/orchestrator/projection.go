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

	needsVisibleRebuild := false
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
		needsVisibleRebuild = true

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
		needsVisibleRebuild = true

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
		if updated, inPlace := upsertTurnItem(proj, p.Item, p.AppendTextDelta, p.AppendOutputDelta, ev.OccurredAt); inPlace {
			if !syncVisibleTurnItemInPlace(proj, updated) {
				needsVisibleRebuild = true
			}
		} else {
			needsVisibleRebuild = true
		}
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
		needsVisibleRebuild = true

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
	if needsVisibleRebuild {
		RebuildVisibleTurnItems(proj)
	}
	return nil
}

func syncVisibleTurnItemInPlace(proj *domain.ThreadProjection, updated domain.TurnItem) bool {
	for i := len(proj.VisibleTurnItems) - 1; i >= 0; i-- {
		if proj.VisibleTurnItems[i].SourceItemID == updated.ID {
			if !sameRunIDPtr(proj.VisibleTurnItems[i].Item.RunID, updated.RunID) {
				return false
			}
			proj.VisibleTurnItems[i].Item = updated
			return true
		}
	}
	return false
}

func sameRunIDPtr(a, b *domain.RunID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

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

func CloneProjection(p domain.ThreadProjection) domain.ThreadProjection {
	out := p
	out.Thread = cloneAppThread(p.Thread)

	if p.Runs != nil {
		out.Runs = make([]domain.Run, len(p.Runs))
		for i, r := range p.Runs {
			out.Runs[i] = cloneRun(r)
		}
	}
	if p.Attempts != nil {
		out.Attempts = make([]domain.RunAttempt, len(p.Attempts))
		for i, a := range p.Attempts {
			out.Attempts[i] = cloneRunAttempt(a)
		}
	}
	if p.Nodes != nil {
		out.Nodes = make([]domain.ExecutionNode, len(p.Nodes))
		for i, n := range p.Nodes {
			out.Nodes[i] = cloneExecutionNode(n)
		}
	}
	if p.Subagents != nil {
		out.Subagents = make([]domain.Subagent, len(p.Subagents))
		for i, s := range p.Subagents {
			out.Subagents[i] = cloneSubagent(s)
		}
	}
	if p.ProviderSessions != nil {
		out.ProviderSessions = make([]domain.ProviderSession, len(p.ProviderSessions))
		for i, ps := range p.ProviderSessions {
			out.ProviderSessions[i] = cloneProviderSession(ps)
		}
	}
	if p.ProviderThreads != nil {
		out.ProviderThreads = make([]domain.ProviderThread, len(p.ProviderThreads))
		for i, pt := range p.ProviderThreads {
			out.ProviderThreads[i] = cloneProviderThread(pt)
		}
	}
	if p.ProviderTurns != nil {
		out.ProviderTurns = make([]domain.ProviderTurn, len(p.ProviderTurns))
		for i, t := range p.ProviderTurns {
			out.ProviderTurns[i] = cloneProviderTurn(t)
		}
	}
	if p.RuntimeRequests != nil {
		out.RuntimeRequests = make([]domain.RuntimeRequest, len(p.RuntimeRequests))
		for i, req := range p.RuntimeRequests {
			out.RuntimeRequests[i] = cloneRuntimeRequest(req)
		}
	}
	if p.Messages != nil {
		out.Messages = make([]domain.ConversationMessage, len(p.Messages))
		for i, m := range p.Messages {
			out.Messages[i] = cloneConversationMessage(m)
		}
	}
	if p.Plans != nil {
		out.Plans = make([]domain.PlanArtifact, len(p.Plans))
		for i, pl := range p.Plans {
			out.Plans[i] = clonePlanArtifact(pl)
		}
	}
	if p.TurnItems != nil {
		out.TurnItems = make([]domain.TurnItem, len(p.TurnItems))
		for i, it := range p.TurnItems {
			out.TurnItems[i] = cloneTurnItem(it)
		}
	}
	if p.CheckpointScopes != nil {
		out.CheckpointScopes = make([]domain.CheckpointScope, len(p.CheckpointScopes))
		for i, sc := range p.CheckpointScopes {
			out.CheckpointScopes[i] = cloneCheckpointScope(sc)
		}
	}
	if p.Checkpoints != nil {
		out.Checkpoints = make([]domain.Checkpoint, len(p.Checkpoints))
		for i, cp := range p.Checkpoints {
			out.Checkpoints[i] = cloneCheckpoint(cp)
		}
	}
	if p.ContextHandoffs != nil {
		out.ContextHandoffs = make([]domain.ContextHandoff, len(p.ContextHandoffs))
		for i, h := range p.ContextHandoffs {
			out.ContextHandoffs[i] = cloneContextHandoff(h)
		}
	}
	if p.ContextTransfers != nil {
		out.ContextTransfers = make([]domain.ContextTransfer, len(p.ContextTransfers))
		for i, x := range p.ContextTransfers {
			out.ContextTransfers[i] = cloneContextTransfer(x)
		}
	}
	if p.VisibleTurnItems != nil {
		out.VisibleTurnItems = make([]domain.ProjectedTurnItem, len(p.VisibleTurnItems))
		for i, v := range p.VisibleTurnItems {
			v.Item = cloneTurnItem(v.Item)
			out.VisibleTurnItems[i] = v
		}
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return nil
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneAny(val)
		}
		return out
	case []any:
		if x == nil {
			return nil
		}
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneAny(val)
		}
		return out
	case []string:
		return slices.Clone(x)
	default:
		return v
	}
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneModelSelection(ms domain.ModelSelection) domain.ModelSelection {
	ms.Options = cloneAnyMap(ms.Options)
	return ms
}

func cloneProviderRef(ref *domain.ProviderRef) *domain.ProviderRef {
	if ref == nil {
		return nil
	}
	cp := *ref
	cp.Ordinal = clonePtr(ref.Ordinal)
	return &cp
}

func cloneTokenUsage(u *domain.TokenUsage) *domain.TokenUsage {
	if u == nil {
		return nil
	}
	cp := *u
	cp.MaxTokens = clonePtr(u.MaxTokens)
	cp.TotalCostUSD = clonePtr(u.TotalCostUSD)
	return &cp
}

func cloneAppThread(t domain.AppThread) domain.AppThread {
	t.ModelSelection = cloneModelSelection(t.ModelSelection)
	t.ActiveProviderThreadID = clonePtr(t.ActiveProviderThreadID)
	t.Lineage.ParentThreadID = clonePtr(t.Lineage.ParentThreadID)
	t.Lineage.RelationshipToParent = clonePtr(t.Lineage.RelationshipToParent)
	t.ForkedFrom = clonePtr(t.ForkedFrom)
	t.WorkflowOrigin = clonePtr(t.WorkflowOrigin)
	t.RollbackRequestID = clonePtr(t.RollbackRequestID)
	t.RollbackFailure = clonePtr(t.RollbackFailure)
	t.PinnedAt = clonePtr(t.PinnedAt)
	t.SettledAt = clonePtr(t.SettledAt)
	t.LastReadAt = clonePtr(t.LastReadAt)
	t.ArchivedAt = clonePtr(t.ArchivedAt)
	t.DeletedAt = clonePtr(t.DeletedAt)
	return t
}

func cloneRun(r domain.Run) domain.Run {
	r.ModelSelection = cloneModelSelection(r.ModelSelection)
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
	r.ContinuesSessionID = clonePtr(r.ContinuesSessionID)
	r.WorkspacePreparation = clonePtr(r.WorkspacePreparation)
	if r.Output != nil {
		out := *r.Output
		out.Value = cloneAny(out.Value)
		r.Output = &out
	}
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
	if s.ModelSelection != nil {
		ms := cloneModelSelection(*s.ModelSelection)
		s.ModelSelection = &ms
	}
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
	if pt.ForkedFrom != nil {
		ff := *pt.ForkedFrom
		ff.ProviderTurnID = clonePtr(ff.ProviderTurnID)
		ff.CheckpointID = clonePtr(ff.CheckpointID)
		pt.ForkedFrom = &ff
	}
	pt.ContextUsage = cloneTokenUsage(pt.ContextUsage)
	pt.Metadata = cloneAnyMap(pt.Metadata)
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
	if qs == nil {
		return nil
	}
	out := make([]domain.UserInputQuestion, len(qs))
	for i, q := range qs {
		q.Options = slices.Clone(q.Options)
		out[i] = q
	}
	return out
}

func cloneAnswers(a domain.UserInputAnswers) domain.UserInputAnswers {
	if a == nil {
		return nil
	}
	out := make(domain.UserInputAnswers, len(a))
	for k, v := range a {
		out[k] = cloneAny(v)
	}
	return out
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
	r.Answers = cloneAnswers(r.Answers)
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
	it.Answers = cloneAnswers(it.Answers)
	it.CheckpointID = clonePtr(it.CheckpointID)
	it.ScopeID = clonePtr(it.ScopeID)
	it.Files = slices.Clone(it.Files)
	it.FilesTotal = clonePtr(it.FilesTotal)
	if it.Failure != nil {
		f := *it.Failure
		f.Retryable = clonePtr(f.Retryable)
		f.ResetAt = clonePtr(f.ResetAt)
		it.Failure = &f
	}
	if it.Retry != nil {
		rt := *it.Retry
		rt.MaxAttempts = clonePtr(rt.MaxAttempts)
		rt.RetryDelayMs = clonePtr(rt.RetryDelayMs)
		it.Retry = &rt
	}
	it.ContextHandoffID = clonePtr(it.ContextHandoffID)
	it.TargetThreadID = clonePtr(it.TargetThreadID)
	it.ForkSource = clonePtr(it.ForkSource)
	it.SubagentID = clonePtr(it.SubagentID)
	it.ChildThreadID = clonePtr(it.ChildThreadID)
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
	cp.Files = slices.Clone(cp.Files)
	cp.FilesTotal = clonePtr(cp.FilesTotal)
	return cp
}

func cloneContextHandoff(h domain.ContextHandoff) domain.ContextHandoff {
	h.TransferID = clonePtr(h.TransferID)
	h.FromProviderThreadIDs = slices.Clone(h.FromProviderThreadIDs)
	h.SummaryMessageID = clonePtr(h.SummaryMessageID)
	if h.History != nil {
		hist := *h.History
		if hist.Messages != nil {
			hist.Messages = make([]domain.HistoricalMessage, len(h.History.Messages))
			for i, m := range h.History.Messages {
				m.RunID = clonePtr(m.RunID)
				m.ProviderThreadID = clonePtr(m.ProviderThreadID)
				hist.Messages[i] = m
			}
		}
		hist.OmittedItemIDs = slices.Clone(hist.OmittedItemIDs)
		h.History = &hist
	}
	h.Attachments = slices.Clone(h.Attachments)
	if h.Delivery != nil {
		d := *h.Delivery
		d.ItemIDs = slices.Clone(d.ItemIDs)
		d.OmittedItemIDs = slices.Clone(d.OmittedItemIDs)
		h.Delivery = &d
	}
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
	if x.BasePoint != nil {
		bp := cloneContextSourcePoint(*x.BasePoint)
		x.BasePoint = &bp
	}
	x.SourceProviderInstanceID = clonePtr(x.SourceProviderInstanceID)
	x.TargetProviderInstanceID = clonePtr(x.TargetProviderInstanceID)
	x.TargetRunID = clonePtr(x.TargetRunID)
	if x.Resolution != nil {
		res := *x.Resolution
		res.ProviderThreadRef = cloneProviderRef(res.ProviderThreadRef)
		res.ContextHandoffID = clonePtr(res.ContextHandoffID)
		x.Resolution = &res
	}
	x.ConsumedAt = clonePtr(x.ConsumedAt)
	return x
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

func upsertTurnItem(proj *domain.ThreadProjection, item domain.TurnItem, appendText, appendOutput bool, occurredAt time.Time) (domain.TurnItem, bool) {
	for i := range proj.TurnItems {
		if proj.TurnItems[i].ID == item.ID {
			existing := &proj.TurnItems[i]
			if appendText {
				existing.Text += item.Text
				existing.Streaming = item.Streaming
				existing.Status = item.Status
				existing.UpdatedAt = item.UpdatedAt
				return *existing, true
			}
			if appendOutput {
				existing.Output += item.Output
				existing.UpdatedAt = item.UpdatedAt
				if item.Status != "" {
					existing.Status = item.Status
				}
				return *existing, true
			}
			replaced := item
			replaced.Ordinal = cmp.Or(item.Ordinal, existing.Ordinal)
			replaced.StartedAt = cmp.Or(item.StartedAt, existing.StartedAt)
			if waitsInQueue(*existing) && !waitsInQueue(replaced) {
				replaced.Ordinal = nextItemOrdinal(proj)
				proj.TurnItems = append(slices.Delete(proj.TurnItems, i, i+1), replaced)
				return replaced, false
			}
			proj.TurnItems[i] = replaced
			return replaced, true
		}
	}
	added := item
	added.Ordinal = cmp.Or(item.Ordinal, nextItemOrdinal(proj))
	added.StartedAt = cmp.Or(item.StartedAt, &occurredAt)
	proj.TurnItems = append(proj.TurnItems, added)
	return added, false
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
