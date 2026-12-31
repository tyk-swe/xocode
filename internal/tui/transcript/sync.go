package transcript

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

var syncHashSeed = maphash.MakeSeed()

type SyncHint uint8

const (
	SyncHintFull SyncHint = iota
	SyncHintTailMutate
	SyncHintTailAppend
)

type syncState struct {
	valid                  bool
	threadID               domain.ThreadID
	root                   string
	forked                 bool
	toolCallVisibility     string
	autoResume             domain.RunID
	usedMessages           bool
	hasUnlisted            bool
	hasEmptyNotice         bool
	runsHash               uint64
	attemptsHash           uint64
	checkpointsHash        uint64
	plansHash              uint64
	subagentsHash          uint64
	requestsHash           uint64
	messagesHash           uint64
	itemCount              int
	prefixItemsHash        uint64
	allItemsHash           uint64
	lastSyncHashedItems    int
	lastItemID             domain.TurnItemID
	lastItemType           domain.TurnItemType
	lastItemHasMsgID       bool
	lastItemMsgID          domain.MessageID
	lastItemHasRunID       bool
	lastItemRunID          domain.RunID
	lastItemPlanOrSubagent bool
	lastItemDropped        bool
	lastItemHasEntry       bool
	lastItemEntryKey       string
	lastVisibleHasRun      bool
	lastVisibleRunID       domain.RunID
}

func (m Model) CanSkipMetadata(thread domain.ThreadID, root string, forked bool) bool {
	return m.sync.valid && m.thread == thread && m.sync.threadID == thread && m.sync.root == root && m.sync.forked == forked
}

func (m Model) LastSyncHashedItems() int {
	return m.sync.lastSyncHashedItems
}

func (m Model) Rebuild(source Source) Model {
	return m.rebuildFull(source)
}

func (m Model) Sync(source Source) Model {
	p := source.Projection
	if !m.sync.valid || m.thread != p.Thread.ID || m.sync.threadID != p.Thread.ID || m.cache == nil {
		return m.rebuildFull(source)
	}
	if m.sync.root != source.Root || m.sync.forked != (p.Thread.ForkedFrom != nil) || m.sync.toolCallVisibility != effectiveVisibility(source.ToolCallVisibility) || m.sync.autoResume != source.autoResumeRun() {
		return m.rebuildFull(source)
	}
	usedMessages := len(p.TurnItems) == 0
	if m.sync.usedMessages != usedMessages {
		return m.rebuildFull(source)
	}
	rawCount := len(p.TurnItems)
	if !usedMessages && rawCount > 0 {
		switch source.Hint {
		case SyncHintTailMutate:
			if rawCount == m.sync.itemCount {
				lastItem := &p.TurnItems[rawCount-1]
				prefixHash := m.sync.prefixItemsHash
				allHash := combineItemHash(prefixHash, hashSingleTurnItem(lastItem))
				if allHash == m.sync.allItemsHash {
					m.sync.lastSyncHashedItems = 1
					return m
				}
				if updated, ok := m.trySyncTailMutate(source, lastItem, prefixHash, allHash); ok {
					updated.sync.lastSyncHashedItems = 1
					return updated
				}
				return m.rebuildFull(source)
			}
		case SyncHintTailAppend:
			if rawCount == m.sync.itemCount+1 {
				lastItem := &p.TurnItems[rawCount-1]
				prefixHash := m.sync.allItemsHash
				allHash := combineItemHash(prefixHash, hashSingleTurnItem(lastItem))
				if updated, ok := m.trySyncTailAppend(source, lastItem, prefixHash, allHash); ok {
					updated.sync.lastSyncHashedItems = 1
					return updated
				}
				return m.rebuildFull(source)
			}
		}
	}
	if hashRuns(p.Runs) != m.sync.runsHash ||
		hashAttempts(p.Attempts) != m.sync.attemptsHash ||
		hashCheckpoints(p.Checkpoints) != m.sync.checkpointsHash ||
		hashPlans(p.Plans) != m.sync.plansHash ||
		hashSubagents(p.Subagents) != m.sync.subagentsHash ||
		hashRequests(p.RuntimeRequests) != m.sync.requestsHash {
		return m.rebuildFull(source)
	}
	metadataHashed := metadataHashCount(p)
	if usedMessages {
		if hashMessages(p.Messages) == m.sync.messagesHash {
			m.sync.lastSyncHashedItems = metadataHashed + len(p.Messages)
			return m
		}
		return m.rebuildFull(source)
	}

	if rawCount == 0 {
		if m.sync.itemCount == 0 {
			m.sync.lastSyncHashedItems = metadataHashed
			return m
		}
		return m.rebuildFull(source)
	}

	if rawCount == m.sync.itemCount {
		prefixHash := hashRawItemsRange(0, p, 0, rawCount-1)
		if prefixHash != m.sync.prefixItemsHash {
			return m.rebuildFull(source)
		}
		lastItem := &p.TurnItems[rawCount-1]
		allHash := combineItemHash(prefixHash, hashSingleTurnItem(lastItem))
		if allHash == m.sync.allItemsHash {
			m.sync.lastSyncHashedItems = metadataHashed + rawCount
			return m
		}
		if updated, ok := m.trySyncTailMutate(source, lastItem, prefixHash, allHash); ok {
			updated.sync.lastSyncHashedItems = metadataHashed + rawCount
			return updated
		}
		return m.rebuildFull(source)
	}

	if rawCount == m.sync.itemCount+1 {
		prefixHash := hashRawItemsRange(0, p, 0, m.sync.itemCount)
		if prefixHash != m.sync.allItemsHash {
			return m.rebuildFull(source)
		}
		lastItem := &p.TurnItems[rawCount-1]
		allHash := combineItemHash(prefixHash, hashSingleTurnItem(lastItem))
		if updated, ok := m.trySyncTailAppend(source, lastItem, prefixHash, allHash); ok {
			updated.sync.lastSyncHashedItems = metadataHashed + rawCount
			return updated
		}
		return m.rebuildFull(source)
	}

	return m.rebuildFull(source)
}

func (m Model) trySyncTailMutate(source Source, item *domain.TurnItem, prefixHash, allHash uint64) (Model, bool) {
	if m.sync.hasUnlisted || m.sync.hasEmptyNotice || m.sync.lastItemDropped {
		return m, false
	}
	if !isTailSafeType(m.sync.lastItemType) || !isTailSafeType(item.Type) {
		return m, false
	}
	if m.sync.lastItemPlanOrSubagent || item.PlanID != nil || item.SubagentID != nil {
		return m, false
	}
	if item.ID != m.sync.lastItemID || item.Type != m.sync.lastItemType {
		return m, false
	}
	if !equalMessageID(m.sync.lastItemHasMsgID, m.sync.lastItemMsgID, item.MessageID) {
		return m, false
	}
	if !equalRunID(m.sync.lastItemHasRunID, m.sync.lastItemRunID, item.RunID) {
		return m, false
	}
	run := findRun(source.Projection.Runs, item.RunID)
	if run != nil && (run.Hidden() || runProducesTurnEnd(run)) {
		return m, false
	}
	entry, hasEntry := buildSingleTailEntry(source, item, run)
	var entryPtr *Entry
	if hasEntry {
		entryPtr = &entry
	}
	updated, ok := m.UpdateTail(source.Projection.Thread.ID, m.sync.lastItemHasEntry, entryPtr)
	if !ok {
		return m, false
	}
	updated.sync = m.sync
	updated.sync.prefixItemsHash = prefixHash
	updated.sync.allItemsHash = allHash
	updated.sync.lastItemHasEntry = hasEntry
	if hasEntry {
		updated.sync.lastItemEntryKey = entry.Key
	} else {
		updated.sync.lastItemEntryKey = ""
	}
	return updated, true
}

func (m Model) trySyncTailAppend(source Source, item *domain.TurnItem, prefixHash, allHash uint64) (Model, bool) {
	if m.sync.hasUnlisted || m.sync.hasEmptyNotice {
		return m, false
	}
	if !isTailSafeType(item.Type) || item.PlanID != nil || item.SubagentID != nil {
		return m, false
	}
	if item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil && *item.MessageID != "" {
		return m, false
	}
	run := findRun(source.Projection.Runs, item.RunID)
	if run != nil {
		if run.Hidden() || runProducesTurnEnd(run) {
			return m, false
		}
		if !m.sync.lastVisibleHasRun || m.sync.lastVisibleRunID != run.ID {
			return m, false
		}
	}
	entry, hasEntry := buildSingleTailEntry(source, item, run)
	var entryPtr *Entry
	if hasEntry {
		entryPtr = &entry
	}
	updated, ok := m.UpdateTail(source.Projection.Thread.ID, false, entryPtr)
	if !ok {
		return m, false
	}
	updated.sync = m.sync
	updated.sync.itemCount++
	updated.sync.prefixItemsHash = prefixHash
	updated.sync.allItemsHash = allHash
	updated.sync.lastItemID = item.ID
	updated.sync.lastItemType = item.Type
	updated.sync.lastItemHasMsgID = item.MessageID != nil
	if item.MessageID != nil {
		updated.sync.lastItemMsgID = *item.MessageID
	} else {
		updated.sync.lastItemMsgID = ""
	}
	updated.sync.lastItemHasRunID = item.RunID != nil
	if item.RunID != nil {
		updated.sync.lastItemRunID = *item.RunID
	} else {
		updated.sync.lastItemRunID = ""
	}
	updated.sync.lastItemPlanOrSubagent = false
	updated.sync.lastItemDropped = false
	updated.sync.lastItemHasEntry = hasEntry
	if hasEntry {
		updated.sync.lastItemEntryKey = entry.Key
	} else {
		updated.sync.lastItemEntryKey = ""
	}
	return updated, true
}

func (m Model) rebuildFull(source Source) Model {
	entries, meta := buildWithMeta(source)
	updated := m.Show(source.Projection.Thread.ID, entries)
	updated.sync = meta
	return updated
}

func buildWithMeta(source Source) ([]Entry, syncState) {
	p := source.Projection
	entries, hasUnlisted := buildEntries(source)

	usedMessages := len(p.TurnItems) == 0
	state := syncState{
		valid:               true,
		threadID:            p.Thread.ID,
		root:                source.Root,
		forked:              p.Thread.ForkedFrom != nil,
		toolCallVisibility:  effectiveVisibility(source.ToolCallVisibility),
		autoResume:          source.autoResumeRun(),
		usedMessages:        usedMessages,
		hasUnlisted:         hasUnlisted,
		hasEmptyNotice:      len(entries) == 1 && entries[0].Key == "empty",
		runsHash:            hashRuns(p.Runs),
		attemptsHash:        hashAttempts(p.Attempts),
		checkpointsHash:     hashCheckpoints(p.Checkpoints),
		plansHash:           hashPlans(p.Plans),
		subagentsHash:       hashSubagents(p.Subagents),
		requestsHash:        hashRequests(p.RuntimeRequests),
		lastSyncHashedItems: metadataHashCount(p),
	}
	if usedMessages {
		state.messagesHash = hashMessages(p.Messages)
		state.lastSyncHashedItems += len(p.Messages)
		return entries, state
	}

	rawCount := len(p.TurnItems)
	state.itemCount = rawCount
	if rawCount == 0 {
		return entries, state
	}

	prefixHash := hashRawItemsRange(0, p, 0, rawCount-1)
	state.prefixItemsHash = prefixHash
	lastItem := &p.TurnItems[rawCount-1]
	state.allItemsHash = combineItemHash(prefixHash, hashSingleTurnItem(lastItem))
	state.lastSyncHashedItems += rawCount

	state.lastItemID = lastItem.ID
	state.lastItemType = lastItem.Type
	if lastItem.MessageID != nil {
		state.lastItemHasMsgID = true
		state.lastItemMsgID = *lastItem.MessageID
	}
	if lastItem.RunID != nil {
		state.lastItemHasRunID = true
		state.lastItemRunID = *lastItem.RunID
	}
	state.lastItemPlanOrSubagent = lastItem.PlanID != nil || lastItem.SubagentID != nil

	if len(entries) > 0 && !hasUnlisted {
		lastEntryKey := entries[len(entries)-1].Key
		if lastEntryKey == string(lastItem.ID) {
			state.lastItemHasEntry = true
			state.lastItemEntryKey = lastEntryKey
		}
	}

	hidden := domain.HiddenRuns(p.Runs)
	if hidden(lastItem.RunID) {
		state.lastItemDropped = true
	} else if lastItem.Type == domain.TurnItemAssistantMessage && lastItem.MessageID != nil && *lastItem.MessageID != "" && lastItem.ID == domain.AssistantMessageItemID(*lastItem.MessageID) {
		for i := range rawCount - 1 {
			it := &p.TurnItems[i]
			if it.Type == domain.TurnItemAssistantMessage && it.MessageID != nil && *it.MessageID == *lastItem.MessageID && it.ID != domain.AssistantMessageItemID(*it.MessageID) {
				state.lastItemDropped = true
				break
			}
		}
	}

	for i := rawCount - 1; i >= 0; i-- {
		it := &p.TurnItems[i]
		if it.RunID == nil || it.Type == domain.TurnItemCheckpoint || hidden(it.RunID) {
			continue
		}
		if run := findRun(p.Runs, it.RunID); run != nil {
			state.lastVisibleHasRun = true
			state.lastVisibleRunID = run.ID
			break
		}
	}

	return entries, state
}

func isTailSafeType(t domain.TurnItemType) bool {
	switch t {
	case domain.TurnItemFileRead,
		domain.TurnItemFileSearch,
		domain.TurnItemTodoList,
		domain.TurnItemProposedPlan,
		domain.TurnItemApprovalRequest,
		domain.TurnItemUserInputRequest,
		domain.TurnItemCheckpoint,
		domain.TurnItemRunInterruptResult:
		return false
	default:
		return true
	}
}

func runProducesTurnEnd(run *domain.Run) bool {
	switch run.Status {
	case domain.RunStatusCompleted, domain.RunStatusInterrupted, domain.RunStatusFailed:
		return true
	case domain.RunStatusCancelled:
		return run.StartedAt != nil
	default:
		return false
	}
}

func buildSingleTailEntry(source Source, item *domain.TurnItem, run *domain.Run) (Entry, bool) {
	b := builder{source: &source}
	if run != nil {
		b.runs = map[domain.RunID]*domain.Run{run.ID: run}
		if run.ActiveAttemptID != nil {
			if attempt := findAttempt(source.Projection.Attempts, *run.ActiveAttemptID); attempt != nil && attempt.StartedModes != nil {
				b.modes = map[domain.RunAttemptID]domain.InteractionMode{attempt.ID: attempt.StartedModes.InteractionMode}
			}
		}
	}
	block, ok := b.block(item)
	if !ok {
		return Entry{}, false
	}
	return Entry{Key: string(item.ID), MessageID: item.MessageID, Block: block}, true
}

func findRun(runs []domain.Run, id *domain.RunID) *domain.Run {
	if id == nil {
		return nil
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].ID == *id {
			return &runs[i]
		}
	}
	return nil
}

func findAttempt(attempts []domain.RunAttempt, id domain.RunAttemptID) *domain.RunAttempt {
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].ID == id {
			return &attempts[i]
		}
	}
	return nil
}

func equalMessageID(has bool, prev domain.MessageID, next *domain.MessageID) bool {
	if !has {
		return next == nil
	}
	return next != nil && *next == prev
}

func equalRunID(has bool, prev domain.RunID, next *domain.RunID) bool {
	if !has {
		return next == nil
	}
	return next != nil && *next == prev
}

func hashSingleTurnItem(item *domain.TurnItem) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	hashTurnItem(&h, item)
	return h.Sum64()
}

func combineItemHash(acc, itemHash uint64) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeUint64(&h, acc)
	writeUint64(&h, itemHash)
	return h.Sum64()
}

func hashRawItemsRange(acc uint64, p domain.ThreadProjection, start, end int) uint64 {
	for i := start; i < end; i++ {
		acc = combineItemHash(acc, hashSingleTurnItem(&p.TurnItems[i]))
	}
	return acc
}

func metadataHashCount(p domain.ThreadProjection) int {
	return len(p.Runs) + len(p.Attempts) + len(p.Checkpoints) + len(p.Plans) + len(p.Subagents) + len(p.RuntimeRequests)
}

func writeUint64(h *maphash.Hash, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func writeInt(h *maphash.Hash, v int) {
	writeUint64(h, uint64(v))
}

func writeString(h *maphash.Hash, s string) {
	n := len(s)
	if n == 0 {
		_ = h.WriteByte(0)
		return
	}
	if n < 255 {
		_ = h.WriteByte(byte(n))
	} else {
		_ = h.WriteByte(255)
		writeInt(h, n)
	}
	_, _ = h.WriteString(s)
}

func writeTimePtr(h *maphash.Hash, t *time.Time) {
	if t == nil {
		_ = h.WriteByte(0)
		return
	}
	_ = h.WriteByte(1)
	writeUint64(h, uint64(t.UnixNano()))
}

func writeIntPtr(h *maphash.Hash, v *int) {
	if v == nil {
		_ = h.WriteByte(0)
		return
	}
	_ = h.WriteByte(1)
	writeInt(h, *v)
}

func writeRunIDPtr(h *maphash.Hash, id *domain.RunID) {
	if id == nil {
		_ = h.WriteByte(0)
		return
	}
	_ = h.WriteByte(1)
	writeString(h, string(*id))
}

func writeAnswers(h *maphash.Hash, answers domain.UserInputAnswers) {
	writeInt(h, len(answers))
	if len(answers) == 0 {
		return
	}
	keys := make([]string, 0, len(answers))
	for k := range answers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		writeString(h, k)
		writeString(h, fmt.Sprint(answers[k]))
	}
}

func hashRuns(runs []domain.Run) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(runs))
	for i := range runs {
		r := &runs[i]
		writeString(&h, string(r.ID))
		writeInt(&h, r.Ordinal)
		writeString(&h, string(r.Status))
		writeString(&h, string(r.ProviderInstanceID))
		writeString(&h, r.ModelSelection.Model)
		if r.ActiveAttemptID != nil {
			_ = h.WriteByte(1)
			writeString(&h, string(*r.ActiveAttemptID))
		} else {
			_ = h.WriteByte(0)
		}
		writeTimePtr(&h, r.StartedAt)
		writeTimePtr(&h, r.CompletedAt)
	}
	return h.Sum64()
}

func hashAttempts(attempts []domain.RunAttempt) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(attempts))
	for i := range attempts {
		a := &attempts[i]
		writeString(&h, string(a.ID))
		if a.StartedModes != nil {
			_ = h.WriteByte(1)
			writeString(&h, string(a.StartedModes.InteractionMode))
		} else {
			_ = h.WriteByte(0)
		}
	}
	return h.Sum64()
}

func hashCheckpoints(checkpoints []domain.Checkpoint) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(checkpoints))
	for i := range checkpoints {
		cp := &checkpoints[i]
		writeString(&h, string(cp.ID))
		writeRunIDPtr(&h, cp.RunID)
		writeString(&h, string(cp.Status))
		if cp.FilesTotal != nil {
			_ = h.WriteByte(1)
			writeInt(&h, cp.FilesTotal.Count)
			writeInt(&h, cp.FilesTotal.Additions)
			writeInt(&h, cp.FilesTotal.Deletions)
		} else {
			_ = h.WriteByte(0)
		}
	}
	return h.Sum64()
}

func hashPlans(plans []domain.PlanArtifact) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(plans))
	for i := range plans {
		pl := &plans[i]
		writeString(&h, string(pl.ID))
		writeRunIDPtr(&h, pl.RunID)
		writeString(&h, string(pl.Kind))
		writeString(&h, pl.Markdown)
		writeString(&h, pl.Explanation)
		writeInt(&h, len(pl.Steps))
		for j := range pl.Steps {
			writeString(&h, pl.Steps[j].ID)
			writeString(&h, pl.Steps[j].Text)
			writeString(&h, pl.Steps[j].Status)
		}
	}
	return h.Sum64()
}

func hashSubagents(subagents []domain.Subagent) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(subagents))
	for i := range subagents {
		ag := &subagents[i]
		writeString(&h, string(ag.ID))
		writeRunIDPtr(&h, ag.RunID)
		writeString(&h, ag.Title)
		writeString(&h, ag.Progress)
		writeString(&h, string(ag.Status))
		writeString(&h, ag.Prompt)
		writeString(&h, ag.Result)
	}
	return h.Sum64()
}

func hashRequests(requests []domain.RuntimeRequest) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(requests))
	for i := range requests {
		req := &requests[i]
		writeString(&h, string(req.ID))
		if req.ToolItemID != nil {
			_ = h.WriteByte(1)
			writeString(&h, string(*req.ToolItemID))
		} else {
			_ = h.WriteByte(0)
		}
		if req.Decision != nil {
			_ = h.WriteByte(1)
			writeString(&h, string(*req.Decision))
		} else {
			_ = h.WriteByte(0)
		}
		writeAnswers(&h, req.Answers)
	}
	return h.Sum64()
}

func hashMessages(messages []domain.ConversationMessage) uint64 {
	var h maphash.Hash
	h.SetSeed(syncHashSeed)
	writeInt(&h, len(messages))
	for i := range messages {
		msg := &messages[i]
		writeString(&h, string(msg.ID))
		writeRunIDPtr(&h, msg.RunID)
		writeString(&h, string(msg.Role))
		writeString(&h, msg.Text)
	}
	return h.Sum64()
}

func hashTurnItem(h *maphash.Hash, item *domain.TurnItem) {
	writeString(h, string(item.ID))
	writeString(h, string(item.Type))
	writeRunIDPtr(h, item.RunID)
	writeString(h, string(item.Status))
	if item.PlanID != nil {
		_ = h.WriteByte(1)
		writeString(h, string(*item.PlanID))
	} else {
		_ = h.WriteByte(0)
	}
	if item.SubagentID != nil {
		_ = h.WriteByte(1)
		writeString(h, string(*item.SubagentID))
	} else {
		_ = h.WriteByte(0)
	}
	switch item.Type {
	case domain.TurnItemUserMessage:
		writeString(h, item.Text)
		writeString(h, string(item.InputIntent))
		writeInt(h, len(item.Attachments))
		for i := range item.Attachments {
			writeString(h, item.Attachments[i].Name)
		}
	case domain.TurnItemAssistantMessage, domain.TurnItemSendToUser:
		if item.MessageID != nil {
			_ = h.WriteByte(1)
			writeString(h, string(*item.MessageID))
		} else {
			_ = h.WriteByte(0)
		}
		writeString(h, item.Text)
	case domain.TurnItemReasoning:
		writeString(h, item.Title)
		writeString(h, item.Text)
		writeTimePtr(h, item.StartedAt)
		writeTimePtr(h, item.CompletedAt)
	case domain.TurnItemFileRead:
		writeString(h, item.FileName)
		writeString(h, item.Command)
		writeString(h, item.Title)
		writeString(h, item.Output)
	case domain.TurnItemFileSearch:
		writeString(h, item.ToolName)
		writeString(h, item.Pattern)
		writeString(h, item.Command)
		writeString(h, item.Title)
		writeString(h, item.Output)
		writeInt(h, len(item.FileResults))
		for i := range item.FileResults {
			writeString(h, item.FileResults[i].FileName)
			writeInt(h, item.FileResults[i].Line)
			writeString(h, item.FileResults[i].Preview)
		}
	case domain.TurnItemWebSearch:
		writeString(h, item.ToolName)
		writeString(h, item.Pattern)
		writeString(h, item.Command)
		writeString(h, item.Title)
		writeString(h, item.Output)
		writeInt(h, len(item.WebResults))
		for i := range item.WebResults {
			writeString(h, item.WebResults[i].Title)
			writeString(h, item.WebResults[i].URL)
		}
	case domain.TurnItemDynamicTool:
		writeString(h, item.ToolName)
		writeString(h, item.Title)
		writeString(h, item.Output)
	case domain.TurnItemCommandExecution:
		writeString(h, item.Command)
		writeString(h, item.Title)
		writeString(h, item.Output)
		writeIntPtr(h, item.ExitCode)
	case domain.TurnItemFileChange:
		writeString(h, item.ToolName)
		writeString(h, item.FileName)
		writeString(h, item.DiffStr)
		writeString(h, item.Output)
		if item.Failure != nil {
			_ = h.WriteByte(1)
			writeString(h, item.Failure.Message)
		} else {
			_ = h.WriteByte(0)
		}
		writeInt(h, len(item.Edits))
		for i := range item.Edits {
			writeString(h, item.Edits[i].Path)
			writeString(h, item.Edits[i].Old)
			writeString(h, item.Edits[i].New)
		}
		writeInt(h, len(item.FileChanges))
		for i := range item.FileChanges {
			writeString(h, item.FileChanges[i].Operation)
			writeString(h, item.FileChanges[i].Path)
		}
	case domain.TurnItemSubagent:
		writeString(h, item.Title)
		writeString(h, item.Progress)
		writeString(h, item.Prompt)
		writeString(h, item.Result)
	case domain.TurnItemProposedPlan:
		writeString(h, item.Title)
		writeString(h, item.Markdown)
		writeString(h, item.Explanation)
		writeInt(h, len(item.Steps))
		for i := range item.Steps {
			writeString(h, item.Steps[i].ID)
			writeString(h, item.Steps[i].Text)
			writeString(h, item.Steps[i].Status)
		}
	case domain.TurnItemTodoList:
		writeInt(h, len(item.Steps))
		for i := range item.Steps {
			writeString(h, item.Steps[i].ID)
			writeString(h, item.Steps[i].Text)
			writeString(h, item.Steps[i].Status)
		}
	case domain.TurnItemApprovalRequest, domain.TurnItemUserInputRequest:
		if item.RequestID != nil {
			_ = h.WriteByte(1)
			writeString(h, string(*item.RequestID))
		} else {
			_ = h.WriteByte(0)
		}
		writeString(h, item.Prompt)
		writeString(h, item.Title)
		writeInt(h, len(item.Questions))
		for i := range item.Questions {
			writeString(h, item.Questions[i].ID)
			writeString(h, item.Questions[i].Header)
			writeString(h, item.Questions[i].Question)
		}
		writeAnswers(h, item.Answers)
	case domain.TurnItemHandoff:
		writeString(h, string(item.HandoffStrategy))
		writeString(h, item.Reason)
		writeInt(h, item.HandoffTokenCap)
		writeString(h, item.Summary)
		writeString(h, item.Text)
	case domain.TurnItemFork, domain.TurnItemCompaction, domain.TurnItemSystemNotice:
		writeString(h, item.Text)
		writeString(h, item.Summary)
		writeString(h, item.Title)
	case domain.TurnItemError:
		if item.Failure != nil {
			_ = h.WriteByte(1)
			writeString(h, item.Failure.Message)
		} else {
			_ = h.WriteByte(0)
		}
		writeString(h, item.Text)
	case domain.TurnItemRunInterruptRequest:
		writeTimePtr(h, item.UnresponsiveAt)
	case domain.TurnItemCheckpoint, domain.TurnItemRunInterruptResult:
	default:
		writeString(h, item.Text)
	}
}
