package handoff

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DefaultMaxHandoffChars         = 16000
	CharsPerToken                  = 4
	MinHandoffTokenCap             = 1024
	MaxHandoffTokenCap             = 64000
	DefaultHandoffTokenCap         = DefaultMaxHandoffChars / CharsPerToken
	EnvContextHandoffTokenCap      = "XOCODE_CONTEXT_HANDOFF_TOKEN_CAP"
	ImageAttachmentTokenEstimate   = 1600
	MinFileAttachmentTokenEstimate = 256
)

type ResolutionStrategy string

const (
	StrategyNativeFork      ResolutionStrategy = "native_fork"
	StrategyNativeReattach  ResolutionStrategy = "native_reattach"
	StrategyPortableContext ResolutionStrategy = "portable_context"
)

type StrategyResolution struct {
	Strategy ResolutionStrategy
	Reason   string
	Handoff  *domain.ContextHandoff
}

type ForkStrategyInput struct {
	SourceProjection      *domain.ThreadProjection
	SourceDriver          domain.ProviderDriverKind
	SourceInstanceID      domain.ProviderInstanceID
	TargetDriver          domain.ProviderDriverKind
	TargetInstanceID      domain.ProviderInstanceID
	TargetCapabilities    domain.ProviderCapabilities
	SourceRun             *domain.Run
	SourceProviderThread  *domain.ProviderThread
	FromSpecificTurn      bool
	HasNativeTurnBoundary bool
	SourceBusy            bool
	MaxChars              int
	Now                   time.Time
}

type ProviderSwitchStrategyInput struct {
	SourceProjection      *domain.ThreadProjection
	SourceDriver          domain.ProviderDriverKind
	SourceInstanceID      domain.ProviderInstanceID
	SourceSessionStoreKey string
	SourceProviderThread  *domain.ProviderThread
	TargetDriver          domain.ProviderDriverKind
	TargetInstanceID      domain.ProviderInstanceID
	TargetSessionStoreKey string
	TargetCapabilities    domain.ProviderCapabilities
	MaxChars              int
	Now                   time.Time
}

var roleTurnItemKind = map[domain.MessageRole]domain.TurnItemType{
	domain.MessageRoleAssistant: domain.TurnItemAssistantMessage,
	domain.MessageRoleSystem:    domain.TurnItemSystemNotice,
}

var turnItemLabel = map[domain.TurnItemType]string{
	domain.TurnItemUserMessage:      "User",
	domain.TurnItemAssistantMessage: "Assistant",
	domain.TurnItemCommandExecution: "Tool",
	domain.TurnItemFileRead:         "Tool",
	domain.TurnItemFileSearch:       "Tool",
	domain.TurnItemWebSearch:        "Tool",
	domain.TurnItemDynamicTool:      "Tool",
	domain.TurnItemFileChange:       "FileChange",
	domain.TurnItemProposedPlan:     "Plan",
	domain.TurnItemTodoList:         "TodoList",
	domain.TurnItemSubagent:         "Subagent",
	domain.TurnItemError:            "Error",
}

func ResolveForkStrategy(input ForkStrategyInput) StrategyResolution {
	blocker := nativeForkBlocker(input)
	if blocker == "" {
		return StrategyResolution{
			Strategy: StrategyNativeFork,
			Reason:   "same driver and provider advertises native fork with strong thread ref",
		}
	}
	var throughRunID *domain.RunID
	if input.SourceRun != nil {
		id := input.SourceRun.ID
		throughRunID = &id
	}
	return StrategyResolution{
		Strategy: StrategyPortableContext,
		Reason:   blocker + "; using portable context handoff",
		Handoff:  BuildHandoffAt(input.SourceProjection, throughRunID, EffectiveBudget(input.MaxChars, input.TargetCapabilities), input.Now),
	}
}

func ResolveProviderSwitchStrategy(input ProviderSwitchStrategyInput) StrategyResolution {
	if input.SourceInstanceID == input.TargetInstanceID {
		return StrategyResolution{
			Strategy: StrategyNativeFork,
			Reason:   "same provider instance continues its conversation",
		}
	}
	if canNativeReattach(input) {
		return StrategyResolution{
			Strategy: StrategyNativeReattach,
			Reason:   "same driver with compatible native session store; re-attaching native thread",
		}
	}
	return StrategyResolution{
		Strategy: StrategyPortableContext,
		Reason:   "cross-provider switch requires portable context handoff",
		Handoff:  BuildHandoffAt(input.SourceProjection, nil, EffectiveBudget(input.MaxChars, input.TargetCapabilities), input.Now),
	}
}

func canNativeReattach(input ProviderSwitchStrategyInput) bool {
	return input.SourceDriver != "" &&
		input.SourceDriver == input.TargetDriver &&
		strings.TrimSpace(input.SourceSessionStoreKey) != "" &&
		strings.TrimSpace(input.SourceSessionStoreKey) == strings.TrimSpace(input.TargetSessionStoreKey) &&
		input.TargetCapabilities.Turns.SupportsNativeResume &&
		hasStrongNativeThreadRef(input.SourceProviderThread)
}

func nativeForkBlocker(input ForkStrategyInput) string {
	switch {
	case input.SourceDriver == "" || input.TargetDriver == "" || input.SourceDriver != input.TargetDriver:
		return "source and target drivers differ"
	case input.SourceInstanceID == "" || input.TargetInstanceID == "" || input.SourceInstanceID != input.TargetInstanceID:
		return "source and target provider instances differ"
	case !input.TargetCapabilities.Threads.CanForkThread:
		return "target provider does not advertise native thread fork"
	case input.FromSpecificTurn && !input.TargetCapabilities.Threads.CanForkFromTurn:
		return "target provider cannot natively fork from a specific turn"
	case input.FromSpecificTurn && !input.HasNativeTurnBoundary:
		return "the source run has no turn on the current provider thread"
	case input.TargetCapabilities.Identity.NativeThreadIDs != domain.NativeRefStrong:
		return "target provider does not expose strong native thread IDs"
	case !hasStrongNativeThreadRef(input.SourceProviderThread):
		return "source provider thread lacks a strong native thread ref"
	case input.SourceRun != nil && input.SourceRun.Status != domain.RunStatusCompleted && input.SourceRun.Status != domain.RunStatusWaiting:
		return fmt.Sprintf("source run status %q is not natively forkable", input.SourceRun.Status)
	case input.SourceBusy && !(input.TargetCapabilities.Threads.CanForkWhileSourceRunning && (input.HasNativeTurnBoundary || !input.TargetCapabilities.Turns.ExposesNativeTurnID)):
		return "source thread is busy without a forkable native turn boundary"
	default:
		return ""
	}
}

func hasStrongNativeThreadRef(pt *domain.ProviderThread) bool {
	return pt != nil &&
		pt.NativeThreadRef != nil &&
		pt.NativeThreadRef.Strength == domain.NativeRefStrong &&
		strings.TrimSpace(pt.NativeThreadRef.NativeID) != ""
}

func ClampTokenCap(tokens int) int {
	if tokens < MinHandoffTokenCap {
		return MinHandoffTokenCap
	}
	if tokens > MaxHandoffTokenCap {
		return MaxHandoffTokenCap
	}
	return tokens
}

func ResolveTokenCap(configured int, lookupEnv func(string) string) int {
	if lookupEnv != nil {
		if raw := strings.TrimSpace(lookupEnv(EnvContextHandoffTokenCap)); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				return ClampTokenCap(parsed)
			}
		}
	}
	if configured > 0 {
		return ClampTokenCap(configured)
	}
	return 0
}

func TokenCapToChars(tokens int) int {
	return ClampTokenCap(tokens) * CharsPerToken
}

func EffectiveBudget(requested int, caps domain.ProviderCapabilities, tokenCap ...int) int {
	configured := 0
	if len(tokenCap) > 0 {
		configured = tokenCap[0]
	}
	budget := requested
	if resolved := ResolveTokenCap(configured, os.Getenv); resolved > 0 {
		budget = TokenCapToChars(resolved)
	} else if budget <= 0 {
		budget = DefaultMaxHandoffChars
	}
	if rec := caps.Context.MaxRecommendedHandoffChars; rec != nil && *rec > 0 {
		budget = min(budget, *rec)
	}
	return budget
}

func EstimateTextTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	return (len(text) + CharsPerToken - 1) / CharsPerToken
}

func EstimateAttachmentTokens(attachments []domain.ChatAttachment) int {
	total := 0
	for _, att := range attachments {
		if att.Kind == domain.AttachmentKindImage {
			total += ImageAttachmentTokenEstimate
			continue
		}
		if att.Size > 0 {
			total += int((att.Size + CharsPerToken - 1) / CharsPerToken)
			continue
		}
		total += MinFileAttachmentTokenEstimate
	}
	return total
}

func EstimateTurnTokens(text string, attachments []domain.ChatAttachment, appContext []provider.AppContextNote) int {
	total := EstimateTextTokens(text) + EstimateAttachmentTokens(attachments)
	for _, note := range appContext {
		total += EstimateTextTokens(note.Text)
	}
	return total
}

func BuildHandoff(proj *domain.ThreadProjection, maxChars int) *domain.ContextHandoff {
	return BuildHandoffAt(proj, nil, maxChars, time.Time{})
}

func BuildHandoffAt(proj *domain.ThreadProjection, throughRunID *domain.RunID, maxChars int, now time.Time) *domain.ContextHandoff {
	return buildHandoff(proj, throughRunID, maxChars, domain.HandoffFullThreadSummary, "Portable conversation context handoff.\nThread", true, now)
}

func BuildMergeBackAt(fork *domain.ThreadProjection, throughRunID domain.RunID, maxChars int, now time.Time) *domain.ContextHandoff {
	return buildHandoff(fork, &throughRunID, maxChars, domain.HandoffForkDeltaSummary, "Work from a fork of this conversation, merged back into it.\nFork", false, now)
}

func BuildImportedHandoff(title, sourceLabel string, messages []domain.HistoricalMessage, maxChars int, now time.Time) *domain.ContextHandoff {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxHandoffChars
	}

	entries := make([]historyEntry, 0, len(messages))
	for _, msg := range messages {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		kind := msg.Kind
		if kind == "" {
			if msg.Role == domain.MessageRoleAssistant {
				kind = domain.TurnItemAssistantMessage
			} else {
				kind = domain.TurnItemUserMessage
			}
		}
		normalized := msg
		normalized.Text = text
		normalized.Kind = kind
		if normalized.Status == "" {
			normalized.Status = domain.TurnItemStatusCompleted
		}
		entries = append(entries, historyEntry{
			msg:  normalized,
			line: historyLine(kind, text),
		})
	}

	headerPrefix := "Imported conversation context handoff."
	if label := strings.TrimSpace(sourceLabel); label != "" {
		headerPrefix = fmt.Sprintf("Imported conversation context handoff (source: %s).", label)
	}
	header := buildHandoffHeader(headerPrefix+"\nThread", domain.AppThread{Title: strings.TrimSpace(title)}, 0, 0)
	kept, omitted, marker := fitEntriesToBudget(entries, max(0, maxChars-len(header)-1), nil, false)
	omittedIDs, omittedRefs, totalOmitted := mergeOmittedMetadata(inheritedTruncationState{}, omitted)

	histMessages := make([]domain.HistoricalMessage, len(kept))
	for i, e := range kept {
		histMessages[i] = e.msg
	}

	coverage := "full"
	switch {
	case len(entries) == 0:
		coverage = "empty"
	case totalOmitted > 0:
		coverage = "truncated"
	}

	return &domain.ContextHandoff{
		ID:          domain.NewContextHandoffID(),
		Strategy:    domain.HandoffFullThreadSummary,
		Status:      domain.ContextHandoffReady,
		SummaryText: renderHandoffSummary(header, marker, kept, maxChars),
		History: &domain.ContextHandoffHistory{
			Messages:        histMessages,
			Coverage:        coverage,
			OmittedItems:    totalOmitted,
			OmittedItemIDs:  omittedIDs,
			OmittedItemRefs: omittedRefs,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

type historyEntry struct {
	msg        domain.HistoricalMessage
	line       string
	runOrdinal int
	messageID  domain.MessageID
	handoffID  domain.ContextHandoffID
}

func buildHandoff(
	proj *domain.ThreadProjection,
	throughRunID *domain.RunID,
	maxChars int,
	strategy domain.ContextHandoffStrategy,
	title string,
	includeInherited bool,
	now time.Time,
) *domain.ContextHandoff {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxHandoffChars
	}
	if proj == nil {
		return &domain.ContextHandoff{
			ID:        domain.NewContextHandoffID(),
			Strategy:  domain.HandoffFullThreadSummary,
			Status:    domain.ContextHandoffReady,
			History:   &domain.ContextHandoffHistory{Coverage: "empty"},
			CreatedAt: now,
			UpdatedAt: now,
		}
	}

	visibleRuns, cleared := visibleRunsThrough(proj.Runs, throughRunID)
	thread := proj.Thread
	if cleared {
		thread.Title = ""
	}
	entries, fromPTIDs, carried := collectHistory(proj, visibleRuns, includeInherited, cleared)
	coveredFrom, coveredTo := ordinalBounds(entries)
	inherited := collectInheritedTruncation(carried)

	header := buildHandoffHeader(title, thread, coveredFrom, coveredTo)
	kept, newlyOmitted, marker := fitEntriesToBudget(entries, max(0, maxChars-len(header)-1), inherited.refs, inherited.truncated)

	allOmittedIDs, allOmittedRefs, totalOmitted := mergeOmittedMetadata(inherited, newlyOmitted)

	histMessages := make([]domain.HistoricalMessage, len(kept))
	for i, e := range kept {
		histMessages[i] = e.msg
	}

	coverage := "full"
	switch {
	case len(entries) == 0 && !inherited.truncated && totalOmitted == 0:
		coverage = "empty"
	case totalOmitted > 0 || inherited.truncated:
		coverage = "truncated"
	}

	return &domain.ContextHandoff{
		ID:                    domain.NewContextHandoffID(),
		ThreadID:              proj.Thread.ID,
		FromProviderThreadIDs: fromPTIDs,
		CoveredFromOrdinal:    coveredFrom,
		CoveredToOrdinal:      coveredTo,
		Strategy:              strategy,
		Status:                domain.ContextHandoffReady,
		SummaryText:           renderHandoffSummary(header, marker, kept, maxChars),
		Attachments:           carriedAttachments(proj, visibleRuns, carried, kept, len(newlyOmitted) > 0, cleared),
		History: &domain.ContextHandoffHistory{
			Messages:        histMessages,
			Coverage:        coverage,
			OmittedItems:    totalOmitted,
			OmittedItemIDs:  allOmittedIDs,
			OmittedItemRefs: allOmittedRefs,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func visibleRunsThrough(runs []domain.Run, throughRunID *domain.RunID) (map[domain.RunID]domain.Run, bool) {
	maxOrdinal := -1
	if throughRunID != nil && *throughRunID != "" {
		found := false
		for _, r := range runs {
			if r.ID == *throughRunID {
				maxOrdinal = r.Ordinal
				found = true
				break
			}
		}
		if !found {
			return map[domain.RunID]domain.Run{}, false
		}
	}
	boundary := 0
	for _, r := range runs {
		if r.Started() && r.FreshContext && !r.IsScheduledSession() && r.ProviderThreadID != nil && (maxOrdinal < 0 || r.Ordinal <= maxOrdinal) {
			boundary = max(boundary, r.Ordinal)
		}
	}
	visible := make(map[domain.RunID]domain.Run, len(runs))
	for _, r := range runs {
		if !r.Started() || r.IsScheduledSession() || r.Ordinal < boundary || maxOrdinal >= 0 && r.Ordinal > maxOrdinal {
			continue
		}
		visible[r.ID] = r
	}
	return visible, boundary > 0
}

func collectHistory(
	proj *domain.ThreadProjection,
	visibleRuns map[domain.RunID]domain.Run,
	includeInherited, cleared bool,
) ([]historyEntry, []domain.ProviderThreadID, []domain.ContextHandoff) {
	fromPTSeen := make(map[domain.ProviderThreadID]struct{})
	var fromPTIDs []domain.ProviderThreadID
	addPT := func(ptID *domain.ProviderThreadID) {
		if ptID == nil || *ptID == "" {
			return
		}
		if _, ok := fromPTSeen[*ptID]; ok {
			return
		}
		fromPTSeen[*ptID] = struct{}{}
		fromPTIDs = append(fromPTIDs, *ptID)
	}

	resolveRun := func(runID *domain.RunID) (domain.Run, bool, bool) {
		if runID == nil || *runID == "" {
			return domain.Run{}, false, !cleared
		}
		r, ok := visibleRuns[*runID]
		if !ok {
			return domain.Run{}, false, false
		}
		addPT(r.ProviderThreadID)
		return r, true, true
	}

	carried, merged, pendingMerged := indexTransferHandoffs(proj, includeInherited && !cleared)
	entries := historyEntries(carried)
	seenMessageIDs := make(map[domain.MessageID]struct{})

	for _, item := range proj.TurnItems {
		r, hasRun, ok := resolveRun(item.RunID)
		if !ok {
			continue
		}
		if hasRun {
			entries = append(entries, historyEntries(merged[r.ID])...)
			carried = append(carried, merged[r.ID]...)
			delete(merged, r.ID)
		}
		addPT(item.ProviderThreadID)

		if item.MessageID != nil && *item.MessageID != "" {
			if _, dup := seenMessageIDs[*item.MessageID]; dup {
				continue
			}
		}

		role, text, ok := summarizeTurnItem(item)
		if !ok {
			continue
		}
		var msgID domain.MessageID
		if item.MessageID != nil && *item.MessageID != "" {
			msgID = *item.MessageID
			seenMessageIDs[msgID] = struct{}{}
		}
		entries = append(entries, historyEntry{
			msg: domain.HistoricalMessage{
				Role:             role,
				Text:             text,
				RunStatus:        r.Status,
				ThreadID:         proj.Thread.ID,
				RunID:            item.RunID,
				ItemID:           item.ID,
				ProviderThreadID: item.ProviderThreadID,
				Status:           item.Status,
				Kind:             item.Type,
			},
			line:       historyLine(item.Type, text),
			runOrdinal: r.Ordinal,
			messageID:  msgID,
		})
	}

	for _, m := range proj.Messages {
		if _, dup := seenMessageIDs[m.ID]; dup {
			continue
		}
		text := withAttachmentNotes(m.Text, m.Attachments)
		if strings.TrimSpace(text) == "" {
			continue
		}
		r, _, ok := resolveRun(m.RunID)
		if !ok {
			continue
		}
		kind, ok := roleTurnItemKind[m.Role]
		if !ok {
			kind = domain.TurnItemUserMessage
		}
		entries = append(entries, historyEntry{
			msg: domain.HistoricalMessage{
				Role:      m.Role,
				Text:      text,
				RunStatus: r.Status,
				ThreadID:  proj.Thread.ID,
				RunID:     m.RunID,
				ItemID:    domain.TurnItemID("msgitem_" + string(m.ID)),
				Status:    domain.TurnItemStatusCompleted,
				Kind:      kind,
			},
			line:       historyLine(kind, text),
			runOrdinal: r.Ordinal,
			messageID:  m.ID,
		})
	}

	if includeInherited && len(pendingMerged) > 0 {
		entries = append(entries, historyEntries(pendingMerged)...)
		carried = append(carried, pendingMerged...)
	}

	if len(fromPTIDs) == 0 && proj.Thread.ActiveProviderThreadID != nil {
		addPT(proj.Thread.ActiveProviderThreadID)
	}
	return entries, fromPTIDs, carried
}

func ordinalBounds(entries []historyEntry) (int, int) {
	from, to := 0, 0
	for _, e := range entries {
		if e.runOrdinal <= 0 {
			continue
		}
		if from == 0 || e.runOrdinal < from {
			from = e.runOrdinal
		}
		to = max(to, e.runOrdinal)
	}
	return from, to
}

type inheritedTruncationState struct {
	ids       []domain.TurnItemID
	refs      []string
	anonymous int
	truncated bool
}

func collectInheritedTruncation(carried []domain.ContextHandoff) inheritedTruncationState {
	var state inheritedTruncationState
	seenID := make(map[domain.TurnItemID]struct{})
	seenRef := make(map[string]struct{})
	for _, h := range carried {
		if h.History == nil {
			continue
		}
		refByItem := make(map[domain.TurnItemID]string, len(h.History.OmittedItemRefs))
		for _, ref := range h.History.OmittedItemRefs {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				continue
			}
			state.truncated = true
			if _, itemPart, hasSlash := strings.Cut(ref, "/"); hasSlash && itemPart != "" {
				refByItem[domain.TurnItemID(itemPart)] = ref
			}
		}
		knownInHandoff := 0
		seenInHandoff := make(map[domain.TurnItemID]struct{})
		for _, id := range h.History.OmittedItemIDs {
			if id == "" {
				continue
			}
			state.truncated = true
			if _, dup := seenInHandoff[id]; !dup {
				seenInHandoff[id] = struct{}{}
				knownInHandoff++
			}
			if _, ok := seenID[id]; !ok {
				seenID[id] = struct{}{}
				state.ids = append(state.ids, id)
			}
			ref := refByItem[id]
			if ref == "" {
				if h.ThreadID != "" {
					ref = string(h.ThreadID) + "/" + string(id)
				} else {
					ref = string(id)
				}
			}
			if _, ok := seenRef[ref]; !ok {
				seenRef[ref] = struct{}{}
				state.refs = append(state.refs, ref)
			}
		}
		for _, ref := range h.History.OmittedItemRefs {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				continue
			}
			if _, ok := seenRef[ref]; !ok {
				seenRef[ref] = struct{}{}
				state.refs = append(state.refs, ref)
			}
		}
		if h.History.OmittedItems > knownInHandoff {
			state.anonymous += h.History.OmittedItems - knownInHandoff
			state.truncated = true
		}
		if h.History.Coverage != "" && h.History.Coverage != "full" && h.History.Coverage != "empty" {
			state.truncated = true
		}
	}
	return state
}

func mergeOmittedMetadata(inherited inheritedTruncationState, newlyOmitted []historyEntry) ([]domain.TurnItemID, []string, int) {
	seenID := make(map[domain.TurnItemID]struct{}, len(inherited.ids)+len(newlyOmitted))
	seenRef := make(map[string]struct{}, len(inherited.refs)+len(newlyOmitted))
	var ids []domain.TurnItemID
	var refs []string
	anonymous := inherited.anonymous

	for _, id := range inherited.ids {
		if id == "" {
			continue
		}
		if _, ok := seenID[id]; !ok {
			seenID[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for _, ref := range inherited.refs {
		if ref == "" {
			continue
		}
		if _, ok := seenRef[ref]; !ok {
			seenRef[ref] = struct{}{}
			refs = append(refs, ref)
		}
	}
	for _, entry := range newlyOmitted {
		id := entry.msg.ItemID
		if id == "" {
			anonymous++
			continue
		}
		if _, ok := seenID[id]; !ok {
			seenID[id] = struct{}{}
			ids = append(ids, id)
		}
		ref := string(id)
		if entry.msg.ThreadID != "" {
			ref = string(entry.msg.ThreadID) + "/" + string(id)
		}
		if _, ok := seenRef[ref]; !ok {
			seenRef[ref] = struct{}{}
			refs = append(refs, ref)
		}
	}
	return ids, refs, len(ids) + anonymous
}

func formatOmittedMarker(reserve int, inheritedRefs []string, omittedEntries []historyEntry) string {
	const hint = "[Omitted history. Use xo_thread_read with view=activity and threadId/itemId"
	marker := "[History shortened"
	canList := reserve >= len(hint)+2
	if canList {
		marker = hint
	}
	if canList {
		seen := make(map[string]struct{})
		for _, ref := range inheritedRefs {
			if ref == "" {
				continue
			}
			token := " " + ref
			if _, dup := seen[token]; dup {
				continue
			}
			seen[token] = struct{}{}
			if len(marker)+len(token)+2 <= reserve {
				marker += token
			}
		}
		for _, entry := range omittedEntries {
			if entry.msg.ThreadID == "" || entry.msg.ItemID == "" {
				continue
			}
			pair := " " + string(entry.msg.ThreadID) + "/" + string(entry.msg.ItemID)
			if _, dup := seen[pair]; dup {
				continue
			}
			seen[pair] = struct{}{}
			if len(marker)+len(pair)+2 <= reserve {
				marker += pair
			}
		}
	}
	return marker + "]"
}

func fitEntriesToBudget(entries []historyEntry, budget int, inheritedRefs []string, inheritedTruncated bool) ([]historyEntry, []historyEntry, string) {
	const hint = "[Omitted history. Use xo_thread_read with view=activity and threadId/itemId"
	total := 0
	for _, entry := range entries {
		total += len(entry.line) + 1
	}
	inheritedMarker := ""
	if inheritedTruncated || len(inheritedRefs) > 0 {
		inheritedMarker = formatOmittedMarker(min(budget/3, len(hint)+1024), inheritedRefs, nil)
		if total+len(inheritedMarker)+1 <= budget {
			return entries, nil, inheritedMarker
		}
	} else if total <= budget {
		return entries, nil, ""
	}

	reserve := min(budget/3, len(hint)+1024)
	remaining := budget - reserve
	chosen := make([]bool, len(entries))
	take := func(i int) {
		if i < 0 || chosen[i] {
			return
		}
		cost := len(entries[i].line) + 1
		if cost <= remaining {
			chosen[i] = true
			remaining -= cost
		}
	}
	lastOfKind := func(kind domain.TurnItemType) int {
		for i, entry := range slices.Backward(entries) {
			if entry.msg.Kind == kind {
				return i
			}
		}
		return -1
	}
	take(lastOfKind(domain.TurnItemUserMessage))
	take(slices.IndexFunc(entries, func(entry historyEntry) bool { return entry.msg.Kind == domain.TurnItemUserMessage }))
	take(lastOfKind(domain.TurnItemAssistantMessage))
	take(len(entries) - 1)
	take(lastOfKind(domain.TurnItemFileChange))
	for i := range slices.Backward(entries) {
		take(i)
	}

	var kept []historyEntry
	var omittedEntries []historyEntry
	for i, entry := range entries {
		if chosen[i] {
			kept = append(kept, entry)
			continue
		}
		omittedEntries = append(omittedEntries, entry)
	}
	if len(kept) == 0 && remaining > 16 {
		last := entries[len(entries)-1]
		last.line = truncateUTF8(last.line, remaining-1)
		last.msg.Text = truncateUTF8(last.msg.Text, remaining-1)
		kept = append(kept, last)
	}
	return kept, omittedEntries, formatOmittedMarker(reserve, inheritedRefs, omittedEntries)
}

func renderHandoffSummary(header, marker string, kept []historyEntry, maxChars int) string {
	var b strings.Builder
	b.WriteString(header)
	if marker != "" {
		b.WriteByte('\n')
		b.WriteString(marker)
	} else if len(kept) == 0 {
		b.WriteString("\nNo prior conversation turns.")
	}
	for _, entry := range kept {
		b.WriteByte('\n')
		b.WriteString(entry.line)
	}
	return truncateUTF8(b.String(), maxChars)
}

func FormatAppContextNote(h *domain.ContextHandoff) provider.AppContextNote {
	if h == nil {
		return provider.AppContextNote{Key: "context_handoff"}
	}
	updatedAt := h.UpdatedAt
	return provider.AppContextNote{
		Key:       fmt.Sprintf("context_handoff:%s", h.ID),
		Text:      h.SummaryText,
		UpdatedAt: &updatedAt,
	}
}

func summarizeTurnItem(item domain.TurnItem) (domain.MessageRole, string, bool) {
	switch item.Type {
	case domain.TurnItemUserMessage:
		text := strings.TrimSpace(withAttachmentNotes(item.Text, item.Attachments))
		return domain.MessageRoleUser, text, text != ""
	case domain.TurnItemAssistantMessage:
		text := strings.TrimSpace(item.Text)
		return domain.MessageRoleAssistant, text, text != ""
	case domain.TurnItemCommandExecution, domain.TurnItemFileRead, domain.TurnItemFileSearch, domain.TurnItemWebSearch, domain.TurnItemDynamicTool:
		text, ok := summarizeToolItem(item)
		return domain.MessageRoleAssistant, text, ok
	case domain.TurnItemFileChange:
		paths := make([]string, 0, len(item.FileChanges))
		for _, fc := range item.FileChanges {
			if fc.Path != "" {
				paths = append(paths, fc.Path)
			}
		}
		if len(paths) == 0 && item.FileName != "" {
			paths = append(paths, item.FileName)
		}
		if len(paths) == 0 {
			return "", "", false
		}
		return domain.MessageRoleAssistant, "Modified files: " + strings.Join(paths, ", "), true
	case domain.TurnItemProposedPlan:
		md := strings.TrimSpace(item.Markdown)
		return domain.MessageRoleAssistant, compactSnippet(md, 600), md != ""
	case domain.TurnItemTodoList:
		if len(item.Steps) == 0 {
			return "", "", false
		}
		parts := make([]string, 0, len(item.Steps))
		for _, step := range item.Steps {
			text := strings.TrimSpace(step.Text)
			if text == "" {
				continue
			}
			parts = append(parts, fmt.Sprintf("[%s] %s", step.Status, text))
		}
		if len(parts) == 0 {
			return "", "", false
		}
		return domain.MessageRoleAssistant, compactSnippet(strings.Join(parts, "; "), 400), true
	case domain.TurnItemSubagent:
		res := compactSnippet(item.Result, 300)
		if res == "" && item.Title == "" {
			return "", "", false
		}
		if res != "" {
			return domain.MessageRoleAssistant, fmt.Sprintf("Subagent %q (%s): %s", item.Title, item.Status, res), true
		}
		return domain.MessageRoleAssistant, fmt.Sprintf("Subagent %q (%s)", item.Title, item.Status), true
	case domain.TurnItemError:
		var msg string
		if item.Failure != nil {
			msg = strings.TrimSpace(item.Failure.Message)
		}
		if msg == "" {
			msg = strings.TrimSpace(item.Text)
		}
		if msg == "" {
			return "", "", false
		}
		return domain.MessageRoleSystem, compactSnippet(msg, 300), true
	default:
		return "", "", false
	}
}

func summarizeToolItem(item domain.TurnItem) (string, bool) {
	cmd := strings.TrimSpace(item.Command)
	if cmd == "" && item.Type == domain.TurnItemCommandExecution {
		cmd = strings.TrimSpace(item.ToolName)
	}
	verb, target := "", ""
	switch {
	case cmd != "":
		verb, target = "Command", cmd
	case item.Type == domain.TurnItemFileRead:
		verb, target = "Read", strings.TrimSpace(item.FileName)
	case item.Type == domain.TurnItemFileSearch:
		verb = "Search"
		target = strings.TrimSpace(item.Pattern)
		if fp := strings.TrimSpace(item.FileName); fp != "" {
			if target != "" {
				target += " in " + fp
			} else {
				target = fp
			}
		}
		if target == "" {
			target = strings.TrimSpace(item.Title)
		}
	case item.Type == domain.TurnItemWebSearch:
		verb = "WebSearch"
		target = strings.TrimSpace(item.Pattern)
		if target == "" {
			target = strings.TrimSpace(item.Title)
		}
		if target == "" && len(item.WebResults) > 0 {
			target = strings.TrimSpace(item.WebResults[0].Title)
		}
	case item.Type == domain.TurnItemDynamicTool:
		verb = "Tool"
		target = strings.TrimSpace(item.ToolName)
		if target == "" {
			target = strings.TrimSpace(item.Title)
		}
	}
	if target == "" {
		return "", false
	}
	if out := compactSnippet(item.Output, 240); out != "" {
		return fmt.Sprintf("%s `%s` -> %s", verb, target, out), true
	}
	if item.Type == domain.TurnItemWebSearch && len(item.WebResults) > 0 {
		titles := make([]string, 0, min(3, len(item.WebResults)))
		for _, wr := range item.WebResults[:min(3, len(item.WebResults))] {
			label := strings.TrimSpace(wr.Title)
			if label == "" {
				label = strings.TrimSpace(wr.URL)
			}
			if label != "" {
				titles = append(titles, label)
			}
		}
		if len(titles) > 0 {
			return fmt.Sprintf("%s `%s` -> %s", verb, target, compactSnippet(strings.Join(titles, "; "), 240)), true
		}
	}
	return fmt.Sprintf("%s `%s` (%s)", verb, target, item.Status), true
}

func withAttachmentNotes(text string, attachments []domain.ChatAttachment) string {
	lines := make([]string, 1, 1+len(attachments))
	lines[0] = strings.TrimSpace(text)
	for _, attachment := range attachments {
		lines = append(lines, provider.AttachmentNote(attachment))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func carriedAttachments(
	proj *domain.ThreadProjection,
	visibleRuns map[domain.RunID]domain.Run,
	inherited []domain.ContextHandoff,
	kept []historyEntry,
	hasOmitted, cleared bool,
) []domain.ChatAttachment {
	keptHandoffs := make(map[domain.ContextHandoffID]struct{})
	keptRuns := make(map[domain.RunID]struct{})
	keptMessages := make(map[domain.MessageID]struct{})
	if hasOmitted {
		for _, e := range kept {
			if e.handoffID != "" {
				keptHandoffs[e.handoffID] = struct{}{}
			}
			if e.msg.RunID != nil && *e.msg.RunID != "" {
				keptRuns[*e.msg.RunID] = struct{}{}
			}
			if e.messageID != "" {
				keptMessages[e.messageID] = struct{}{}
			}
		}
	}

	var attachments []domain.ChatAttachment
	seen := make(map[string]struct{})
	add := func(attachment domain.ChatAttachment) {
		key := string(attachment.ID)
		if key == "" {
			key = attachment.Path
		}
		if key != "" {
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
		}
		attachments = append(attachments, attachment)
	}
	for _, handoff := range inherited {
		if hasOmitted {
			if _, ok := keptHandoffs[handoff.ID]; !ok {
				continue
			}
		}
		for _, attachment := range handoff.Attachments {
			add(attachment)
		}
	}
	for _, message := range proj.Messages {
		if message.RunID != nil && *message.RunID != "" {
			if _, visible := visibleRuns[*message.RunID]; !visible {
				continue
			}
			if hasOmitted {
				_, runKept := keptRuns[*message.RunID]
				_, msgKept := keptMessages[message.ID]
				if !runKept && !msgKept {
					continue
				}
			}
		} else if cleared {
			continue
		} else if hasOmitted {
			if _, msgKept := keptMessages[message.ID]; !msgKept {
				continue
			}
		}
		for _, attachment := range message.Attachments {
			add(attachment)
		}
	}
	if len(attachments) > domain.MaxAttachmentsPerMessage {
		attachments = attachments[len(attachments)-domain.MaxAttachmentsPerMessage:]
	}
	return attachments
}

func historyEntries(handoffs []domain.ContextHandoff) []historyEntry {
	var entries []historyEntry
	for _, handoff := range handoffs {
		if handoff.History == nil {
			continue
		}
		for _, message := range handoff.History.Messages {
			entries = append(entries, historyEntry{
				msg:       message,
				line:      historyLine(message.Kind, message.Text),
				handoffID: handoff.ID,
			})
		}
	}
	return entries
}

func indexTransferHandoffs(proj *domain.ThreadProjection, includeInherited bool) ([]domain.ContextHandoff, map[domain.RunID][]domain.ContextHandoff, []domain.ContextHandoff) {
	var inherited []domain.ContextHandoff
	merged := make(map[domain.RunID][]domain.ContextHandoff)
	var pendingMerged []domain.ContextHandoff
	for _, transfer := range proj.ContextTransfers {
		if transfer.TargetThreadID != proj.Thread.ID || transfer.Resolution == nil || transfer.Resolution.ContextHandoffID == nil {
			continue
		}
		targetID := *transfer.Resolution.ContextHandoffID
		var matched []domain.ContextHandoff
		for _, h := range proj.ContextHandoffs {
			if h.ID == targetID {
				matched = append(matched, h)
			}
		}
		switch {
		case includeInherited && transfer.Type == domain.ContextTransferFork:
			inherited = append(inherited, matched...)
		case transfer.Type == domain.ContextTransferMergeBack && transfer.TargetRunID != nil:
			merged[*transfer.TargetRunID] = append(merged[*transfer.TargetRunID], matched...)
		case includeInherited && transfer.Type == domain.ContextTransferMergeBack && transfer.TargetRunID == nil &&
			transfer.ConsumedAt == nil && transfer.Status == domain.ContextTransferResolvedPortable:
			pendingMerged = append(pendingMerged, matched...)
		}
	}
	return inherited, merged, pendingMerged
}

func historyLine(kind domain.TurnItemType, text string) string {
	label, ok := turnItemLabel[kind]
	if !ok {
		label = "System"
	}
	return fmt.Sprintf("[%s]: %s", label, strings.TrimSpace(text))
}

func buildHandoffHeader(title string, thread domain.AppThread, fromOrd, toOrd int) string {
	var b strings.Builder
	if thread.Title != "" {
		fmt.Fprintf(&b, "%s: %s (%s)\n", title, thread.Title, thread.ID)
	} else {
		fmt.Fprintf(&b, "%s: %s\n", title, thread.ID)
	}
	if fromOrd > 0 && toOrd >= fromOrd {
		fmt.Fprintf(&b, "Covered runs: %d-%d\n", fromOrd, toOrd)
	}
	b.WriteString("Prior context only. Some entries may be omitted.")
	return b.String()
}

func compactSnippet(s string, maxLen int) string {
	return truncateUTF8(strings.Join(strings.Fields(s), " "), maxLen)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + ellipsis
}
