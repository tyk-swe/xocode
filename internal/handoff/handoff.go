package handoff

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const DefaultMaxHandoffChars = 16000

type ResolutionStrategy string

const (
	StrategyNativeFork      ResolutionStrategy = "native_fork"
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
}

type ProviderSwitchStrategyInput struct {
	SourceProjection   *domain.ThreadProjection
	SourceInstanceID   domain.ProviderInstanceID
	TargetInstanceID   domain.ProviderInstanceID
	TargetCapabilities domain.ProviderCapabilities
	MaxChars           int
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
	domain.TurnItemFileChange:       "FileChange",
	domain.TurnItemProposedPlan:     "Plan",
	domain.TurnItemSubagent:         "Subagent",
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
		Handoff:  BuildHandoffThroughRun(input.SourceProjection, throughRunID, EffectiveBudget(input.MaxChars, input.TargetCapabilities)),
	}
}

func ResolveProviderSwitchStrategy(input ProviderSwitchStrategyInput) StrategyResolution {
	if input.SourceInstanceID == input.TargetInstanceID {
		return StrategyResolution{
			Strategy: StrategyNativeFork,
			Reason:   "same provider instance continues its conversation",
		}
	}
	return StrategyResolution{
		Strategy: StrategyPortableContext,
		Reason:   "cross-provider switch requires portable context handoff",
		Handoff:  BuildHandoff(input.SourceProjection, EffectiveBudget(input.MaxChars, input.TargetCapabilities)),
	}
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

func EffectiveBudget(requested int, caps domain.ProviderCapabilities) int {
	budget := requested
	if budget <= 0 {
		budget = DefaultMaxHandoffChars
	}
	if rec := caps.Context.MaxRecommendedHandoffChars; rec != nil && *rec > 0 {
		budget = min(budget, *rec)
	}
	return budget
}

func BuildHandoff(proj *domain.ThreadProjection, maxChars int) *domain.ContextHandoff {
	return BuildHandoffThroughRun(proj, nil, maxChars)
}

func BuildHandoffThroughRun(proj *domain.ThreadProjection, throughRunID *domain.RunID, maxChars int) *domain.ContextHandoff {
	return buildHandoff(proj, throughRunID, maxChars, domain.HandoffFullThreadSummary, "Portable conversation context handoff.\nThread", true)
}

func BuildMergeBack(fork *domain.ThreadProjection, throughRunID domain.RunID, maxChars int) *domain.ContextHandoff {
	return buildHandoff(fork, &throughRunID, maxChars, domain.HandoffForkDeltaSummary, "Work from a fork of this conversation, merged back into it.\nFork", false)
}

type historyEntry struct {
	msg        domain.HistoricalMessage
	line       string
	runOrdinal int
}

func buildHandoff(
	proj *domain.ThreadProjection,
	throughRunID *domain.RunID,
	maxChars int,
	strategy domain.ContextHandoffStrategy,
	title string,
	includeInherited bool,
) *domain.ContextHandoff {
	now := time.Now().UTC()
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

	visibleRuns := visibleRunsThrough(proj.Runs, throughRunID)
	entries, fromPTIDs, carried := collectHistory(proj, visibleRuns, includeInherited)
	coveredFrom, coveredTo := ordinalBounds(entries)

	header := buildHandoffHeader(title, proj.Thread, coveredFrom, coveredTo)
	const omittedMarker = "\n[... earlier conversation history omitted to fit context budget ...]\n"
	kept, omittedIDs, truncatedLatest := fitEntriesToBudget(entries, max(0, maxChars-len(header)-2), omittedMarker)

	histMessages := make([]domain.HistoricalMessage, len(kept))
	for i, e := range kept {
		histMessages[i] = e.msg
	}

	coverage := "full"
	switch {
	case len(entries) == 0:
		coverage = "empty"
	case len(omittedIDs) > 0 || truncatedLatest:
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
		SummaryText:           renderHandoffSummary(header, omittedMarker, kept, len(omittedIDs) > 0, maxChars),
		Attachments:           carriedAttachments(proj, visibleRuns, carried),
		History: &domain.ContextHandoffHistory{
			Messages:       histMessages,
			Coverage:       coverage,
			OmittedItems:   len(omittedIDs),
			OmittedItemIDs: omittedIDs,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func visibleRunsThrough(runs []domain.Run, throughRunID *domain.RunID) map[domain.RunID]domain.Run {
	maxOrdinal := -1
	if throughRunID != nil && *throughRunID != "" {
		for _, r := range runs {
			if r.ID == *throughRunID {
				maxOrdinal = r.Ordinal
				break
			}
		}
	}
	visible := make(map[domain.RunID]domain.Run, len(runs))
	for _, r := range runs {
		if r.Status == domain.RunStatusRolledBack || r.Status == domain.RunStatusQueued ||
			(r.Status == domain.RunStatusCancelled && r.StartedAt == nil) ||
			(maxOrdinal >= 0 && r.Ordinal > maxOrdinal) {
			continue
		}
		visible[r.ID] = r
	}
	return visible
}

func collectHistory(
	proj *domain.ThreadProjection,
	visibleRuns map[domain.RunID]domain.Run,
	includeInherited bool,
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
			return domain.Run{}, false, true
		}
		r, ok := visibleRuns[*runID]
		if !ok {
			return domain.Run{}, false, false
		}
		addPT(r.ProviderThreadID)
		return r, true, true
	}

	carried, merged := indexTransferHandoffs(proj, includeInherited)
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
		if item.MessageID != nil && *item.MessageID != "" {
			seenMessageIDs[*item.MessageID] = struct{}{}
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
		})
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

func fitEntriesToBudget(entries []historyEntry, bodyBudget int, omittedMarker string) ([]historyEntry, []domain.TurnItemID, bool) {
	if len(entries) == 0 {
		return nil, nil, false
	}
	totalLen := len(entries) - 1
	for _, e := range entries {
		totalLen += len(e.line)
	}
	if totalLen <= bodyBudget {
		return entries, nil, false
	}

	avail := max(0, bodyBudget-len(omittedMarker))
	var kept []historyEntry
	var omittedIDs []domain.TurnItemID
	truncatedLatest := false
	used := 0

	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		cost := len(e.line)
		if len(kept) > 0 {
			cost++
		}
		if used+cost <= avail {
			kept = append(kept, e)
			used += cost
			continue
		}
		if len(kept) == 0 && avail > 16 {
			truncated := e
			truncated.line = truncateUTF8(e.line, avail)
			kept = append(kept, truncated)
			truncatedLatest = true
		} else {
			omittedIDs = append(omittedIDs, e.msg.ItemID)
		}
		for j := i - 1; j >= 0; j-- {
			omittedIDs = append(omittedIDs, entries[j].msg.ItemID)
		}
		break
	}
	slices.Reverse(kept)
	slices.Reverse(omittedIDs)
	return kept, omittedIDs, truncatedLatest
}

func renderHandoffSummary(header, omittedMarker string, kept []historyEntry, hasOmitted bool, maxChars int) string {
	var b strings.Builder
	b.WriteString(header)
	if len(kept) == 0 {
		b.WriteString("\nNo prior conversation turns.")
	} else {
		if hasOmitted {
			b.WriteString(omittedMarker)
		} else {
			b.WriteByte('\n')
		}
		for i, e := range kept {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(e.line)
		}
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
	case domain.TurnItemCommandExecution, domain.TurnItemFileRead, domain.TurnItemFileSearch:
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
	case domain.TurnItemSubagent:
		res := compactSnippet(item.Result, 300)
		if res == "" && item.Title == "" {
			return "", "", false
		}
		if res != "" {
			return domain.MessageRoleAssistant, fmt.Sprintf("Subagent %q (%s): %s", item.Title, item.Status, res), true
		}
		return domain.MessageRoleAssistant, fmt.Sprintf("Subagent %q (%s)", item.Title, item.Status), true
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
	}
	if target == "" {
		return "", false
	}
	if out := compactSnippet(item.Output, 240); out != "" {
		return fmt.Sprintf("%s `%s` -> %s", verb, target, out), true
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
) []domain.ChatAttachment {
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
		for _, attachment := range handoff.Attachments {
			add(attachment)
		}
	}
	for _, message := range proj.Messages {
		if message.RunID != nil && *message.RunID != "" {
			if _, visible := visibleRuns[*message.RunID]; !visible {
				continue
			}
		}
		for _, attachment := range message.Attachments {
			add(attachment)
		}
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
			entries = append(entries, historyEntry{msg: message, line: historyLine(message.Kind, message.Text)})
		}
	}
	return entries
}

func indexTransferHandoffs(proj *domain.ThreadProjection, includeInherited bool) ([]domain.ContextHandoff, map[domain.RunID][]domain.ContextHandoff) {
	var inherited []domain.ContextHandoff
	merged := make(map[domain.RunID][]domain.ContextHandoff)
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
		}
	}
	return inherited, merged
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
	b.WriteString("Conversation history:")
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
