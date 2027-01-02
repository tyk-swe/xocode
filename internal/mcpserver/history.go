package mcpserver

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
)

type threadReadInput struct {
	ThreadID        string `json:"threadId,omitempty"`
	ItemID          string `json:"itemId,omitempty"`
	TextOffset      int    `json:"textOffset,omitempty" jsonschema:"Character offset in the requested item, from nextTextOffset."`
	View            string `json:"view,omitempty" jsonschema:"Defaults to messages. Use activity to see tool results and plans."`
	AfterPosition   *int   `json:"afterPosition,omitempty"`
	BeforePosition  *int   `json:"beforePosition,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	RunLimit        int    `json:"runLimit,omitempty"`
	MaxCharsPerItem int    `json:"maxCharsPerItem,omitempty"`
}

type threadReadTimelineItem struct {
	Position       int                      `json:"position"`
	ItemID         domain.TurnItemID        `json:"itemId"`
	RunID          *domain.RunID            `json:"runId"`
	Type           string                   `json:"type"`
	Status         domain.TurnItemStatus    `json:"status"`
	SourceThreadID domain.ThreadID          `json:"sourceThreadId"`
	MessageID      *domain.MessageID        `json:"messageId,omitempty"`
	CreatedBy      domain.Actor             `json:"createdBy,omitempty"`
	ToolName       string                   `json:"toolName,omitempty"`
	Command        string                   `json:"command,omitempty"`
	ExitCode       *int                     `json:"exitCode,omitempty"`
	FileName       string                   `json:"fileName,omitempty"`
	RequestID      *domain.RuntimeRequestID `json:"requestId,omitempty"`
	Title          string                   `json:"title,omitempty"`
	Text           string                   `json:"text,omitempty"`
	TextTruncated  bool                     `json:"textTruncated"`
	NextTextOffset *int                     `json:"nextTextOffset,omitempty"`
	UpdatedAt      time.Time                `json:"updatedAt"`
}

type threadReadOutput struct {
	Thread             domain.AppThread          `json:"thread"`
	Link               string                    `json:"link"`
	RecentRuns         []domain.Run              `json:"recentRuns"`
	Items              []threadReadTimelineItem  `json:"items"`
	EarlierPosition    *int                      `json:"earlierPosition"`
	PendingQuestionIDs []domain.RuntimeRequestID `json:"pendingQuestionRequestIds,omitempty"`
	Note               string                    `json:"note,omitempty"`
	NextPosition       *int                      `json:"nextPosition"`
	HasMore            bool                      `json:"hasMore"`
}

func (b *toolkitBuilder) handleThreadRead(ctx context.Context, in threadReadInput) (threadReadOutput, error) {
	proj, err := b.targetProjection(ctx, in.ThreadID)
	if err != nil {
		return threadReadOutput{}, err
	}
	if in.TextOffset != 0 && in.ItemID == "" {
		return threadReadOutput{}, fail(ErrCodeInvalidRequest, "textOffset needs itemId")
	}
	if in.BeforePosition != nil && in.AfterPosition != nil {
		return threadReadOutput{}, fail(ErrCodeInvalidRequest, "choose beforePosition or afterPosition")
	}
	page := threadReadOutput{Thread: proj.Thread, Link: formatThreadLink(proj.Thread.ID), RecentRuns: []domain.Run{}, Items: []threadReadTimelineItem{}}
	for _, req := range proj.RuntimeRequests {
		if req.Kind == domain.RequestKindUserInput && req.Status == domain.RuntimeRequestPending {
			page.PendingQuestionIDs = append(page.PendingQuestionIDs, req.ID)
		}
	}
	if in.RunLimit > 0 || in.ItemID == "" && in.AfterPosition == nil && in.BeforePosition == nil {
		limit := clampPositiveInt(in.RunLimit, 10, 50)
		for _, r := range slices.Backward(proj.Runs) {
			if !r.Hidden() {
				page.RecentRuns = append(page.RecentRuns, r)
			}
			if len(page.RecentRuns) == limit {
				break
			}
		}
	}
	limit := clampPositiveInt(in.Limit, 50, 100)
	maxChars := clampPositiveInt(in.MaxCharsPerItem, 4000, 20000)
	remaining := 32000
	forward := in.AfterPosition != nil
	visibleItems := proj.VisibleTurnItems()
	for i := range len(visibleItems) {
		idx := i
		if !forward {
			idx = len(visibleItems) - 1 - i
		}
		row := visibleItems[idx]
		if !in.matches(row) {
			continue
		}
		if len(page.Items) >= limit || remaining == 0 {
			if forward {
				page.HasMore = true
			} else {
				page.EarlierPosition = new(page.Items[len(page.Items)-1].Position)
			}
			break
		}
		entry := timelineItem(row, in.TextOffset, min(maxChars, remaining))
		if entry.TextTruncated {
			page.Note = "Continue a cut item with itemId and textOffset=nextTextOffset."
		}
		remaining -= utf8.RuneCountInString(entry.Text)
		page.Items = append(page.Items, entry)
	}
	if messageID, ok := strings.CutPrefix(in.ItemID, "msgitem_"); ok && len(page.Items) == 0 {
		hidden := domain.HiddenRuns(proj.Runs)
		for _, m := range proj.Messages {
			if string(m.ID) != messageID || hidden(m.RunID) {
				continue
			}
			kind := domain.TurnItemUserMessage
			if m.Role == domain.MessageRoleAssistant {
				kind = domain.TurnItemAssistantMessage
			}
			item := domain.TurnItem{ID: domain.TurnItemID(in.ItemID), Type: kind, RunID: m.RunID, MessageID: &m.ID, Text: m.Text, CreatedBy: m.CreatedBy, UpdatedAt: m.UpdatedAt, Status: domain.TurnItemStatusCompleted}
			row := domain.ProjectedTurnItem{SourceThreadID: proj.Thread.ID, Item: item}
			page.Items = append(page.Items, timelineItem(row, in.TextOffset, maxChars))
			break
		}
	}
	if !forward {
		slices.Reverse(page.Items)
	}
	if len(page.Items) > 0 {
		page.NextPosition = new(page.Items[len(page.Items)-1].Position)
	}
	readPastEnd := in.TextOffset > 0 && !slices.ContainsFunc(page.Items, func(item threadReadTimelineItem) bool { return item.Text != "" })
	if !readPastEnd && len(page.Items) > 0 && b.scope.ThreadID != "" && proj.Thread.ID != b.scope.ThreadID {
		if err := b.acknowledgeReadChildTasks(ctx, proj, page.Items); err != nil {
			return threadReadOutput{}, err
		}
	}
	return page, nil
}

func (b *toolkitBuilder) acknowledgeReadChildTasks(ctx context.Context, child domain.ThreadProjection, items []threadReadTimelineItem) error {
	parent, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return err
	}
	for _, task := range parent.Subagents {
		if task.Origin != domain.SubagentOriginAppOwned || task.ChildThreadID == nil || *task.ChildThreadID != child.Thread.ID {
			continue
		}
		if task.IsRunningTask() || task.DeliveryState != "" {
			continue
		}
		if !pageCoversTerminalTaskResult(task, child, items) {
			continue
		}
		if _, err := b.backend.Engine.Dispatch(ctx, domain.DelegatedTaskAcknowledgeCommand{
			BaseCommand: domain.NewBaseCommand(b.scope.ThreadID, domain.CmdDelegatedTaskAcknowledge),
			SubagentID:  task.ID,
		}); err != nil {
			return mapOrchestratorError(err)
		}
	}
	return nil
}

func pageCoversTerminalTaskResult(task domain.Subagent, child domain.ThreadProjection, items []threadReadTimelineItem) bool {
	run, ok := taskRun(task, child)
	if !ok || !domain.IsRunTerminal(run.Status) {
		return false
	}
	var targetItem *domain.TurnItem
	var targetMsgID *domain.MessageID
	visibleItems := child.VisibleTurnItems()
	targetItem = lastRunItem(visibleItems, run.ID, func(it domain.TurnItem) bool {
		return it.Type == domain.TurnItemAssistantMessage && strings.TrimSpace(it.Text) != ""
	})
	if targetItem == nil {
		for i := len(child.Messages) - 1; i >= 0; i-- {
			msg := child.Messages[i]
			if msg.Role == domain.MessageRoleAssistant && msg.RunID != nil && *msg.RunID == run.ID && strings.TrimSpace(msg.Text) != "" {
				id := msg.ID
				targetMsgID = &id
				break
			}
		}
	}
	if targetItem == nil && targetMsgID == nil {
		targetItem = lastRunItem(visibleItems, run.ID, func(it domain.TurnItem) bool {
			return it.Type == domain.TurnItemError && (it.Failure != nil || strings.TrimSpace(it.Text) != "")
		})
	}
	if targetItem == nil && targetMsgID == nil {
		return false
	}
	for _, shown := range items {
		if targetItem != nil {
			if shown.ItemID == targetItem.ID {
				return true
			}
			if targetItem.MessageID != nil && shown.MessageID != nil && *shown.MessageID == *targetItem.MessageID {
				return true
			}
			continue
		}
		if shown.MessageID != nil && *shown.MessageID == *targetMsgID {
			return true
		}
	}
	return false
}

func lastRunItem(items []domain.ProjectedTurnItem, runID domain.RunID, match func(domain.TurnItem) bool) *domain.TurnItem {
	for i := len(items) - 1; i >= 0; i-- {
		if item := items[i].Item; item.RunID != nil && *item.RunID == runID && match(item) {
			return &item
		}
	}
	return nil
}

func (in threadReadInput) matches(row domain.ProjectedTurnItem) bool {
	item := row.Item
	if item.RequestKind == domain.RequestKindSecret || item.Type == domain.TurnItemReasoning {
		return false
	}
	if in.ItemID != "" {
		return string(item.ID) == in.ItemID
	}
	if in.View != "activity" && item.Type != domain.TurnItemUserMessage && item.Type != domain.TurnItemAssistantMessage && item.Type != domain.TurnItemSendToUser {
		return false
	}
	return (in.AfterPosition == nil || row.Position > *in.AfterPosition) && (in.BeforePosition == nil || row.Position < *in.BeforePosition)
}

func timelineItem(row domain.ProjectedTurnItem, offset, limit int) threadReadTimelineItem {
	item := row.Item
	text := cmp.Or(item.Text, item.Output, item.Markdown, item.DiffStr, item.Result, item.Summary, item.Prompt, item.Explanation)
	if text == "" && item.Failure != nil {
		text = item.Failure.Message
	}
	chunk, next := textWindow(text, offset, limit)
	return threadReadTimelineItem{
		Position: row.Position, ItemID: item.ID, RunID: item.RunID, Type: string(item.Type), Status: item.Status,
		SourceThreadID: row.SourceThreadID, MessageID: item.MessageID, CreatedBy: item.CreatedBy, ToolName: item.ToolName,
		Command: item.Command, ExitCode: item.ExitCode, FileName: item.FileName, RequestID: item.RequestID,
		Title: item.Title, Text: chunk, TextTruncated: next != nil, NextTextOffset: next, UpdatedAt: item.UpdatedAt,
	}
}

func textWindow(text string, offset, limit int) (string, *int) {
	start := len(text)
	pos := 0
	for i := range text {
		if pos == offset {
			start = i
		}
		if pos-offset == limit {
			return text[start:i], &pos
		}
		pos++
	}
	return text[start:], nil
}
