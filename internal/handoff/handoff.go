package handoff

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// DefaultMaxHandoffChars is the default character budget for portable context handoff summaries.
const DefaultMaxHandoffChars = 16000

// ResolutionStrategy describes how a fork or provider switch transfers conversation context.
type ResolutionStrategy string

const (
	// StrategyNativeFork uses the provider's native fork RPC on the same driver/instance.
	StrategyNativeFork ResolutionStrategy = "native_fork"
	// StrategyPortableContext builds a bounded portable text handoff injected on the next turn.
	StrategyPortableContext ResolutionStrategy = "portable_context"
)

// StrategyResolution is the outcome of resolving a fork or provider switch strategy.
type StrategyResolution struct {
	Strategy ResolutionStrategy
	Reason   string
	Handoff  *domain.ContextHandoff
}

// ForkStrategyInput provides the pure inputs needed to choose native fork vs portable handoff.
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

// ProviderSwitchStrategyInput provides the pure inputs needed to choose how a mid-thread
// provider switch transfers context.
type ProviderSwitchStrategyInput struct {
	SourceProjection   *domain.ThreadProjection
	SourceInstanceID   domain.ProviderInstanceID
	TargetInstanceID   domain.ProviderInstanceID
	TargetCapabilities domain.ProviderCapabilities
	MaxChars           int
}

// ResolveForkStrategy decides whether a thread fork can use native provider forking or must
// degrade cleanly to a bounded portable context handoff.
func ResolveForkStrategy(input ForkStrategyInput) StrategyResolution {
	var throughRunID *domain.RunID
	if input.SourceRun != nil {
		id := input.SourceRun.ID
		throughRunID = &id
	}

	budget := EffectiveBudget(input.MaxChars, input.TargetCapabilities)

	if reason, ok := canUseNativeFork(input); ok {
		return StrategyResolution{
			Strategy: StrategyNativeFork,
			Reason:   reason,
		}
	} else {
		handoff := BuildHandoffThroughRun(input.SourceProjection, throughRunID, budget)
		return StrategyResolution{
			Strategy: StrategyPortableContext,
			Reason:   reason,
			Handoff:  handoff,
		}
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

func canUseNativeFork(input ForkStrategyInput) (string, bool) {
	if input.SourceDriver == "" || input.TargetDriver == "" || input.SourceDriver != input.TargetDriver {
		return "source and target drivers differ; using portable context handoff", false
	}
	if input.SourceInstanceID == "" || input.TargetInstanceID == "" || input.SourceInstanceID != input.TargetInstanceID {
		return "source and target provider instances differ; using portable context handoff", false
	}
	if !input.TargetCapabilities.Threads.CanForkThread {
		return "target provider does not advertise native thread fork; using portable context handoff", false
	}
	if input.FromSpecificTurn && !input.TargetCapabilities.Threads.CanForkFromTurn {
		return "target provider cannot natively fork from a specific turn; using portable context handoff", false
	}
	if input.FromSpecificTurn && !input.HasNativeTurnBoundary {
		return "the source run has no turn on the current provider thread; using portable context handoff", false
	}
	if input.TargetCapabilities.Identity.NativeThreadIDs != domain.NativeRefStrong {
		return "target provider does not expose strong native thread IDs; using portable context handoff", false
	}
	if !hasStrongNativeThreadRef(input.SourceProviderThread) {
		return "source provider thread lacks a strong native thread ref; using portable context handoff", false
	}
	if input.SourceRun != nil {
		if input.SourceRun.Status != domain.RunStatusCompleted && input.SourceRun.Status != domain.RunStatusWaiting {
			return fmt.Sprintf("source run status %q is not natively forkable; using portable context handoff", input.SourceRun.Status), false
		}
	}
	if input.SourceBusy {
		canForkBusy := input.TargetCapabilities.Threads.CanForkWhileSourceRunning &&
			(input.HasNativeTurnBoundary || !input.TargetCapabilities.Turns.ExposesNativeTurnID)
		if !canForkBusy {
			return "source thread is busy without a forkable native turn boundary; using portable context handoff", false
		}
	}
	return "same driver and provider advertises native fork with strong thread ref", true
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
	if caps.Context.MaxRecommendedHandoffChars != nil && *caps.Context.MaxRecommendedHandoffChars > 0 {
		if *caps.Context.MaxRecommendedHandoffChars < budget {
			budget = *caps.Context.MaxRecommendedHandoffChars
		}
	}
	return budget
}

// BuildHandoff constructs a bounded portable ContextHandoff from the visible conversation
// history of proj, excluding rolled-back runs and cancelled queued messages.
func BuildHandoff(proj *domain.ThreadProjection, maxChars int) *domain.ContextHandoff {
	return BuildHandoffThroughRun(proj, nil, maxChars)
}

// BuildHandoffThroughRun constructs a bounded portable ContextHandoff from proj up to and
// including throughRunID (or the entire visible thread when throughRunID is nil).
func BuildHandoffThroughRun(
	proj *domain.ThreadProjection,
	throughRunID *domain.RunID,
	maxChars int,
) *domain.ContextHandoff {
	return buildHandoff(proj, throughRunID, maxChars, handoffOrigin{
		strategy:  domain.HandoffFullThreadSummary,
		title:     "Portable conversation context handoff.\nThread",
		inherited: inheritedHandoffs(proj),
	})
}

func BuildMergeBack(fork *domain.ThreadProjection, throughRunID domain.RunID, maxChars int) *domain.ContextHandoff {
	return buildHandoff(fork, &throughRunID, maxChars, handoffOrigin{
		strategy: domain.HandoffForkDeltaSummary,
		title:    "Work from a fork of this conversation, merged back into it.\nFork",
	})
}

type handoffOrigin struct {
	strategy  domain.ContextHandoffStrategy
	title     string
	inherited []domain.ContextHandoff
}

func buildHandoff(
	proj *domain.ThreadProjection,
	throughRunID *domain.RunID,
	maxChars int,
	origin handoffOrigin,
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

	// Determine cutoff ordinal if throughRunID is specified.
	maxOrdinal := -1
	if throughRunID != nil && *throughRunID != "" {
		for _, r := range proj.Runs {
			if r.ID == *throughRunID {
				maxOrdinal = r.Ordinal
				break
			}
		}
	}

	// Map visible (non-rolled-back, non-cancelled-queued) runs.
	visibleRuns := make(map[domain.RunID]domain.Run, len(proj.Runs))
	for _, r := range proj.Runs {
		if r.Status == domain.RunStatusRolledBack || r.Status == domain.RunStatusQueued {
			continue
		}
		if r.Status == domain.RunStatusCancelled && r.StartedAt == nil {
			continue
		}
		if maxOrdinal >= 0 && r.Ordinal > maxOrdinal {
			continue
		}
		visibleRuns[r.ID] = r
	}

	// Collect provider thread IDs that contributed to visible runs.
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

	carried := origin.inherited
	entries := historyEntries(carried)
	merged := mergedHandoffs(proj)
	seenMessageIDs := make(map[domain.MessageID]struct{})

	for _, item := range proj.TurnItems {
		runOrdinal := 0
		var runStatus domain.RunStatus
		if item.RunID != nil && *item.RunID != "" {
			r, ok := visibleRuns[*item.RunID]
			if !ok {
				continue
			}
			runOrdinal = r.Ordinal
			runStatus = r.Status
			addPT(r.ProviderThreadID)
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

		entry, ok := buildHistoryEntryFromTurnItem(proj.Thread.ID, item, runOrdinal, runStatus)
		if !ok {
			continue
		}
		if item.MessageID != nil && *item.MessageID != "" {
			seenMessageIDs[*item.MessageID] = struct{}{}
		}
		entries = append(entries, entry)
	}

	// Fall back to proj.Messages for any messages not already represented as TurnItems.
	for _, m := range proj.Messages {
		if _, dup := seenMessageIDs[m.ID]; dup {
			continue
		}
		text := withAttachmentNotes(m.Text, m.Attachments)
		if strings.TrimSpace(text) == "" {
			continue
		}
		runOrdinal := 0
		var runStatus domain.RunStatus
		if m.RunID != nil && *m.RunID != "" {
			r, ok := visibleRuns[*m.RunID]
			if !ok {
				continue
			}
			runOrdinal = r.Ordinal
			runStatus = r.Status
			addPT(r.ProviderThreadID)
		}
		kind := domain.TurnItemUserMessage
		if m.Role == domain.MessageRoleAssistant {
			kind = domain.TurnItemAssistantMessage
		} else if m.Role == domain.MessageRoleSystem {
			kind = domain.TurnItemSystemNotice
		}
		itemID := domain.TurnItemID("msgitem_" + string(m.ID))
		entries = append(entries, historyEntry{
			msg: domain.HistoricalMessage{
				Role:      m.Role,
				Text:      text,
				RunStatus: runStatus,
				ThreadID:  proj.Thread.ID,
				RunID:     m.RunID,
				ItemID:    itemID,
				Status:    domain.TurnItemStatusCompleted,
				Kind:      kind,
			},
			line:       historyLine(kind, text),
			runOrdinal: runOrdinal,
		})
	}

	if len(fromPTIDs) == 0 && proj.Thread.ActiveProviderThreadID != nil {
		addPT(proj.Thread.ActiveProviderThreadID)
	}

	// Compute run ordinal coverage across all candidate entries.
	coveredFrom, coveredTo := 0, 0
	for _, e := range entries {
		if e.runOrdinal <= 0 {
			continue
		}
		if coveredFrom == 0 || e.runOrdinal < coveredFrom {
			coveredFrom = e.runOrdinal
		}
		if e.runOrdinal > coveredTo {
			coveredTo = e.runOrdinal
		}
	}

	// Build header and reserve budget so final SummaryText NEVER exceeds maxChars.
	header := buildHandoffHeader(origin.title, proj.Thread, coveredFrom, coveredTo)
	omittedMarker := "\n[... earlier conversation history omitted to fit context budget ...]\n"

	var kept []historyEntry
	var omittedIDs []domain.TurnItemID
	truncatedLatest := false

	if len(entries) > 0 {
		bodyBudget := maxChars - len(header) - 2
		if bodyBudget < 0 {
			bodyBudget = 0
		}

		totalLen := 0
		for i, e := range entries {
			totalLen += len(e.line)
			if i > 0 {
				totalLen++
			}
		}

		if totalLen <= bodyBudget {
			kept = entries
		} else {
			avail := bodyBudget - len(omittedMarker)
			if avail < 0 {
				avail = 0
			}
			var rev []historyEntry
			used := 0
			for i := len(entries) - 1; i >= 0; i-- {
				e := entries[i]
				cost := len(e.line)
				if len(rev) > 0 {
					cost++
				}
				if used+cost <= avail {
					rev = append(rev, e)
					used += cost
					continue
				}
				if len(rev) == 0 && avail > 16 {
					truncated := e
					truncated.line = truncateUTF8(e.line, avail)
					rev = append(rev, truncated)
					used += len(truncated.line)
					truncatedLatest = true
				} else {
					omittedIDs = append(omittedIDs, e.msg.ItemID)
				}
				for j := i - 1; j >= 0; j-- {
					omittedIDs = append(omittedIDs, entries[j].msg.ItemID)
				}
				break
			}
			kept = make([]historyEntry, len(rev))
			for i := range rev {
				kept[i] = rev[len(rev)-1-i]
			}
			for i, j := 0, len(omittedIDs)-1; i < j; i, j = i+1, j-1 {
				omittedIDs[i], omittedIDs[j] = omittedIDs[j], omittedIDs[i]
			}
		}
	}

	var b strings.Builder
	b.WriteString(header)
	if len(kept) == 0 {
		b.WriteString("\nNo prior conversation turns.")
	} else {
		if len(omittedIDs) > 0 {
			b.WriteString(omittedMarker)
		} else {
			b.WriteString("\n")
		}
		for i, e := range kept {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(e.line)
		}
	}

	summary := b.String()
	if len(summary) > maxChars {
		summary = truncateUTF8(summary, maxChars)
	}

	histMessages := make([]domain.HistoricalMessage, 0, len(kept))
	for _, e := range kept {
		histMessages = append(histMessages, e.msg)
	}

	coverage := "full"
	if len(entries) == 0 {
		coverage = "empty"
	} else if len(omittedIDs) > 0 || truncatedLatest {
		coverage = "truncated"
	}

	return &domain.ContextHandoff{
		ID:                    domain.NewContextHandoffID(),
		ThreadID:              proj.Thread.ID,
		FromProviderThreadIDs: fromPTIDs,
		CoveredFromOrdinal:    coveredFrom,
		CoveredToOrdinal:      coveredTo,
		Strategy:              origin.strategy,
		Status:                domain.ContextHandoffReady,
		SummaryText:           summary,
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

// FormatAppContextNote wraps a ContextHandoff as a provider.AppContextNote for injection
// into a target provider's StartTurnInput.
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

type historyEntry struct {
	msg        domain.HistoricalMessage
	line       string
	runOrdinal int
}

func buildHistoryEntryFromTurnItem(
	threadID domain.ThreadID,
	item domain.TurnItem,
	runOrdinal int,
	runStatus domain.RunStatus,
) (historyEntry, bool) {
	var zero historyEntry
	var role domain.MessageRole
	var text string

	switch item.Type {
	case domain.TurnItemUserMessage:
		text = strings.TrimSpace(withAttachmentNotes(item.Text, item.Attachments))
		if text == "" {
			return zero, false
		}
		role = domain.MessageRoleUser
	case domain.TurnItemAssistantMessage:
		text = strings.TrimSpace(item.Text)
		if text == "" {
			return zero, false
		}
		role = domain.MessageRoleAssistant
	case domain.TurnItemCommandExecution, domain.TurnItemFileRead, domain.TurnItemFileSearch:
		cmd := strings.TrimSpace(item.Command)
		if cmd == "" && item.Type == domain.TurnItemCommandExecution {
			cmd = strings.TrimSpace(item.ToolName)
		}
		role = domain.MessageRoleAssistant
		out := compactSnippet(item.Output, 240)
		switch {
		case cmd != "":
			if out != "" {
				text = fmt.Sprintf("Command `%s` -> %s", cmd, out)
			} else {
				text = fmt.Sprintf("Command `%s` (%s)", cmd, item.Status)
			}
		case item.Type == domain.TurnItemFileRead:
			target := strings.TrimSpace(item.FileName)
			if target == "" {
				return zero, false
			}
			if out != "" {
				text = fmt.Sprintf("Read `%s` -> %s", target, out)
			} else {
				text = fmt.Sprintf("Read `%s` (%s)", target, item.Status)
			}
		case item.Type == domain.TurnItemFileSearch:
			target := strings.TrimSpace(item.Pattern)
			if fp := strings.TrimSpace(item.FileName); fp != "" {
				if target != "" {
					target = target + " in " + fp
				} else {
					target = fp
				}
			}
			if target == "" {
				target = strings.TrimSpace(item.Title)
			}
			if target == "" {
				return zero, false
			}
			if out != "" {
				text = fmt.Sprintf("Search `%s` -> %s", target, out)
			} else {
				text = fmt.Sprintf("Search `%s` (%s)", target, item.Status)
			}
		default:
			return zero, false
		}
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
			return zero, false
		}
		role = domain.MessageRoleAssistant
		text = fmt.Sprintf("Modified files: %s", strings.Join(paths, ", "))
	case domain.TurnItemProposedPlan:
		md := strings.TrimSpace(item.Markdown)
		if md == "" {
			return zero, false
		}
		role = domain.MessageRoleAssistant
		text = compactSnippet(md, 600)
	case domain.TurnItemSubagent:
		res := compactSnippet(item.Result, 300)
		if res == "" && item.Title == "" {
			return zero, false
		}
		role = domain.MessageRoleAssistant
		if res != "" {
			text = fmt.Sprintf("Subagent %q (%s): %s", item.Title, item.Status, res)
		} else {
			text = fmt.Sprintf("Subagent %q (%s)", item.Title, item.Status)
		}
	default:
		return zero, false
	}

	return historyEntry{
		msg: domain.HistoricalMessage{
			Role:             role,
			Text:             text,
			RunStatus:        runStatus,
			ThreadID:         threadID,
			RunID:            item.RunID,
			ItemID:           item.ID,
			ProviderThreadID: item.ProviderThreadID,
			Status:           item.Status,
			Kind:             item.Type,
		},
		line:       historyLine(item.Type, text),
		runOrdinal: runOrdinal,
	}, true
}

func withAttachmentNotes(text string, attachments []domain.ChatAttachment) string {
	lines := []string{strings.TrimSpace(text)}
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

func inheritedHandoffs(proj *domain.ThreadProjection) []domain.ContextHandoff {
	var handoffs []domain.ContextHandoff
	for _, transfer := range proj.ContextTransfers {
		if transfer.Type != domain.ContextTransferFork || transfer.TargetThreadID != proj.Thread.ID {
			continue
		}
		handoffs = append(handoffs, handoffsOf(proj, transfer)...)
	}
	return handoffs
}

func mergedHandoffs(proj *domain.ThreadProjection) map[domain.RunID][]domain.ContextHandoff {
	handoffs := make(map[domain.RunID][]domain.ContextHandoff)
	for _, transfer := range proj.ContextTransfers {
		if transfer.Type != domain.ContextTransferMergeBack || transfer.TargetThreadID != proj.Thread.ID || transfer.TargetRunID == nil {
			continue
		}
		handoffs[*transfer.TargetRunID] = append(handoffs[*transfer.TargetRunID], handoffsOf(proj, transfer)...)
	}
	return handoffs
}

func handoffsOf(proj *domain.ThreadProjection, transfer domain.ContextTransfer) []domain.ContextHandoff {
	if transfer.Resolution == nil || transfer.Resolution.ContextHandoffID == nil {
		return nil
	}
	targetID := *transfer.Resolution.ContextHandoffID
	var matched []domain.ContextHandoff
	for _, h := range proj.ContextHandoffs {
		if h.ID == targetID {
			matched = append(matched, h)
		}
	}
	return matched
}

func historyLine(kind domain.TurnItemType, text string) string {
	label := "System"
	switch kind {
	case domain.TurnItemUserMessage:
		label = "User"
	case domain.TurnItemAssistantMessage:
		label = "Assistant"
	case domain.TurnItemCommandExecution, domain.TurnItemFileRead, domain.TurnItemFileSearch:
		label = "Tool"
	case domain.TurnItemFileChange:
		label = "FileChange"
	case domain.TurnItemProposedPlan:
		label = "Plan"
	case domain.TurnItemSubagent:
		label = "Subagent"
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
	fields := strings.Fields(s)
	compacted := strings.Join(fields, " ")
	if len(compacted) <= maxLen {
		return compacted
	}
	return truncateUTF8(compacted, maxLen)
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
