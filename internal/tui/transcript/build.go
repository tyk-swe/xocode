package transcript

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

const awaited = "…"

type Source struct {
	Projection         domain.ThreadProjection
	Root               string
	ProviderName       func(domain.ProviderInstanceID) string
	ModelName          func(domain.ProviderInstanceID, string) string
	Hint               SyncHint
	ToolCallVisibility string
	RetryDisabled      bool
	Now                time.Time
}

func (s *Source) autoResumeRun() domain.RunID {
	if s.RetryDisabled {
		return ""
	}
	run, _, _ := s.Projection.AutoResume(s.Now)
	return run.ID
}

func effectiveVisibility(raw string) string {
	if vis := strings.ToLower(strings.TrimSpace(raw)); config.ValidToolCallVisibility(vis) {
		return vis
	}
	return config.ToolCallVisibilityShowAll
}

func Items(p domain.ThreadProjection) []*domain.TurnItem {
	return p.TranscriptItems()
}

func PlanMarkdown(markdown string, steps []domain.PlanStep, explanation string) string {
	if trimmed := strings.TrimSpace(markdown); trimmed != "" {
		return trimmed
	}
	var parts []string
	if trimmed := strings.TrimSpace(explanation); trimmed != "" {
		parts = append(parts, trimmed)
	}
	for i, st := range steps {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, st.Text))
	}
	return strings.Join(parts, "\n")
}

type builder struct {
	source      *Source
	runs        map[domain.RunID]*domain.Run
	modes       map[domain.RunAttemptID]domain.InteractionMode
	checkpoints map[domain.RunID]*domain.Checkpoint
	claimed     map[string]bool
	hiddenTools map[domain.RunID]int
	hidden      func(*domain.RunID) bool
}

func Build(source Source) []Entry {
	entries, _ := buildEntries(source)
	return entries
}

func buildEntries(source Source) ([]Entry, bool) {
	p := source.Projection
	b := builder{
		source:      &source,
		runs:        make(map[domain.RunID]*domain.Run, len(p.Runs)),
		modes:       make(map[domain.RunAttemptID]domain.InteractionMode, len(p.Attempts)),
		checkpoints: make(map[domain.RunID]*domain.Checkpoint, len(p.Checkpoints)),
		claimed:     make(map[string]bool),
		hiddenTools: make(map[domain.RunID]int, len(p.Runs)),
		hidden:      domain.HiddenRuns(p.Runs),
	}
	for i := range p.Runs {
		b.runs[p.Runs[i].ID] = &p.Runs[i]
	}
	for _, attempt := range p.Attempts {
		if attempt.StartedModes != nil {
			b.modes[attempt.ID] = attempt.StartedModes.InteractionMode
		}
	}
	for i := range p.Checkpoints {
		cp := &p.Checkpoints[i]
		if cp.RunID != nil && cp.Status == domain.CheckpointStatusReady && cp.FilesTotal != nil && cp.FilesTotal.Count > 0 {
			b.checkpoints[*cp.RunID] = cp
		}
	}
	items := Items(p)
	if len(p.TurnItems) == 0 {
		items = messageItems(p.Messages, b.hidden)
	}
	lastOfRun := make(map[domain.RunID]int, len(p.Runs))
	lastTodos := -1
	for i, item := range items {
		if item.RunID != nil && item.Type != domain.TurnItemCheckpoint {
			lastOfRun[*item.RunID] = i
		}
		if item.Type == domain.TurnItemTodoList {
			lastTodos = i
		}
	}

	entries := make([]Entry, 0, len(items)+len(p.Runs))
	var previous *domain.Run
	for start := 0; start < len(items); {
		end := start + 1
		for explores(items[start]) && end < len(items) && explores(items[end]) && sameRun(items[start], items[end]) {
			end++
		}
		if run := b.run(items[start]); run != nil {
			if notice, switched := b.switchNotice(previous, run); switched {
				entries = append(entries, notice)
			}
			previous = run
		}
		switch first := items[start]; {
		case end-start > 1:
			if entry, ok := b.explored(items[start:end]); ok {
				entries = append(entries, entry)
			}
		case first.Type == domain.TurnItemTodoList && start != lastTodos:
		default:
			if block, ok := b.block(first); ok {
				entries = append(entries, Entry{Key: string(first.ID), MessageID: first.MessageID, Block: block})
			}
		}
		for i := start; i < end; i++ {
			if run := b.run(items[i]); run != nil && lastOfRun[run.ID] == i {
				if turn, ended := b.turnEnd(run); ended {
					entries = append(entries, turn)
				}
			}
		}
		start = end
	}
	unlisted := b.unlisted(lastTodos >= 0, items)
	entries = append(entries, unlisted...)
	if len(entries) == 0 {
		hint := "Send a message to start the conversation."
		if p.Thread.ForkedFrom != nil {
			hint = "Send a message to continue the forked conversation."
		}
		return []Entry{{Key: "empty", Block: Notice{Text: hint}}}, false
	}
	return entries, len(unlisted) > 0
}

func messageItems(messages []domain.ConversationMessage, hidden func(*domain.RunID) bool) []*domain.TurnItem {
	items := make([]*domain.TurnItem, 0, len(messages))
	for _, message := range messages {
		if hidden(message.RunID) {
			continue
		}
		kind := domain.TurnItemSystemNotice
		switch message.Role {
		case domain.MessageRoleUser:
			kind = domain.TurnItemUserMessage
		case domain.MessageRoleAssistant:
			kind = domain.TurnItemAssistantMessage
		}
		items = append(items, &domain.TurnItem{ID: domain.TurnItemID(message.ID), MessageID: &message.ID, Type: kind, RunID: message.RunID, Text: message.Text, Status: domain.TurnItemStatusCompleted})
	}
	return items
}

func (b builder) run(item *domain.TurnItem) *domain.Run {
	if item.RunID == nil || item.Type == domain.TurnItemCheckpoint {
		return nil
	}
	return b.runs[*item.RunID]
}

func (b builder) switchNotice(previous, next *domain.Run) (Entry, bool) {
	if previous == nil || previous.ProviderInstanceID == "" || next.ProviderInstanceID == "" {
		return Entry{}, false
	}
	before, after := previous.ModelSelection.Model, next.ModelSelection.Model
	if previous.ProviderInstanceID == next.ProviderInstanceID && (before == after || before == "" || after == "") {
		return Entry{}, false
	}
	label := b.source.ProviderName(next.ProviderInstanceID)
	if after != "" {
		label += " · " + b.source.ModelName(next.ProviderInstanceID, after)
	}
	return Entry{Key: "switch-" + string(next.ID), Block: Notice{Text: "Switched to " + ui.Sanitize(label)}}, true
}

func (b builder) mode(run *domain.Run) domain.InteractionMode {
	if run.ActiveAttemptID != nil {
		if mode, ok := b.modes[*run.ActiveAttemptID]; ok {
			return mode
		}
	}
	return domain.InteractionModeDefault
}

func (b builder) turnEnd(run *domain.Run) (Entry, bool) {
	switch run.Status {
	case domain.RunStatusCompleted, domain.RunStatusInterrupted, domain.RunStatusFailed:
	case domain.RunStatusCancelled:
		if run.StartedAt == nil {
			return Entry{}, false
		}
	default:
		return Entry{}, false
	}
	turn := TurnEnd{
		Mode:        b.mode(run),
		Status:      run.Status,
		Elapsed:     elapsed(run.StartedAt, run.CompletedAt),
		HiddenTools: b.hiddenTools[run.ID],
	}
	if model := run.ModelSelection.Model; model != "" {
		turn.Model = ui.Sanitize(b.source.ModelName(run.ProviderInstanceID, model))
	}
	if cp := b.checkpoints[run.ID]; cp != nil {
		turn.Totals, turn.Checkpoint = *cp.FilesTotal, cp.ID
	}
	return Entry{Key: "turn-" + string(run.ID), Block: turn}, true
}

func elapsed(started, completed *time.Time) time.Duration {
	if started == nil || completed == nil || started.IsZero() || completed.Before(*started) {
		return 0
	}
	return completed.Sub(*started)
}

func (b builder) state(item *domain.TurnItem) State {
	switch item.Status {
	case domain.TurnItemStatusPending, domain.TurnItemStatusRunning, domain.TurnItemStatusWaiting:
		if run := b.run(item); run != nil && domain.IsRunTerminal(run.Status) {
			return Stopped
		}
		return Pending
	case domain.TurnItemStatusFailed:
		return Failed
	case domain.TurnItemStatusCancelled, domain.TurnItemStatusInterrupted:
		return Stopped
	default:
		return Done
	}
}

func explores(item *domain.TurnItem) bool {
	return item.Type == domain.TurnItemFileRead || item.Type == domain.TurnItemFileSearch
}

func sameRun(a, b *domain.TurnItem) bool {
	return a.RunID == b.RunID || a.RunID != nil && b.RunID != nil && *a.RunID == *b.RunID
}

func (b builder) visibility() string {
	return effectiveVisibility(b.source.ToolCallVisibility)
}

func (b builder) shouldHideTool(state State) bool {
	switch b.visibility() {
	case config.ToolCallVisibilityHideSuccessful:
		return state == Done
	case config.ToolCallVisibilityHideAll, config.ToolCallVisibilityZen:
		return state != Pending && state != Failed
	default:
		return false
	}
}

func (b builder) recordHiddenTool(item *domain.TurnItem) {
	if b.hiddenTools != nil && item.RunID != nil {
		b.hiddenTools[*item.RunID]++
	}
}

func (b builder) hideThoughts() bool {
	return b.visibility() == config.ToolCallVisibilityZen
}

func (b builder) explored(items []*domain.TurnItem) (Entry, bool) {
	calls := make([]Call, 0, len(items))
	itemIDs := make([]string, 0, len(items))
	for _, item := range items {
		call := b.call(item)
		if b.shouldHideTool(call.State) {
			b.recordHiddenTool(item)
			continue
		}
		calls = append(calls, call)
		itemIDs = append(itemIDs, string(item.ID))
	}
	if len(calls) == 0 {
		return Entry{}, false
	}
	return Entry{Key: "explored-" + string(items[0].ID), ItemIDs: itemIDs, Block: Explored{Calls: calls}}, true
}

func (b builder) path(p string) string { return ui.RelativePath(b.source.Root, p) }

func (b builder) call(item *domain.TurnItem) Call {
	call := Call{State: b.state(item), Output: strings.TrimRight(item.Output, "\n")}
	switch item.Type {
	case domain.TurnItemFileRead:
		call.Icon, call.Label = "→", "Read "+b.path(cmp.Or(item.FileName, item.Command, item.Title, awaited))
	case domain.TurnItemFileSearch:
		query := ui.Sanitize(cmp.Or(item.Pattern, item.Command, item.Title, awaited))
		call.Icon, call.Label = "✱", fmt.Sprintf("%s %q", ui.Sanitize(cmp.Or(item.ToolName, "Search")), query)
		if matches := len(item.FileResults); matches > 0 {
			call.Label += " (" + plural(matches, "match", "matches") + ")"
			lines := make([]string, matches)
			for i, r := range item.FileResults {
				lines[i] = ui.Sanitize(fmt.Sprintf("%s:%d %s", b.path(r.FileName), r.Line, r.Preview))
			}
			call.Output = cmp.Or(ui.SanitizeText(call.Output), strings.Join(lines, "\n"))
		}
	case domain.TurnItemWebSearch:
		query := ui.Sanitize(cmp.Or(item.Pattern, item.Command, item.Title, awaited))
		call.Icon, call.Label = "◈", fmt.Sprintf("Web search %q", query)
		if strings.Contains(strings.ToLower(item.ToolName), "fetch") {
			call.Icon, call.Label = "%", ui.Sanitize(item.ToolName)+" "+query
		}
		lines := make([]string, len(item.WebResults))
		for i, r := range item.WebResults {
			lines[i] = ui.Sanitize(r.Title + "  " + r.URL)
		}
		call.Output = cmp.Or(ui.SanitizeText(call.Output), strings.Join(lines, "\n"))
	default:
		name := cmp.Or(item.ToolName, item.Title, "Tool")
		if item.Title != "" && item.Title != name {
			name += " " + item.Title
		}
		call.Icon, call.Label = "⚙", ui.Sanitize(name)
	}
	return call
}

func makeSubagent(title, status, prompt, result string, state State) Subagent {
	return Subagent{
		Title:  ui.Sanitize(title),
		Status: ui.Sanitize(status),
		Body:   ui.SanitizeText(joinParagraphs(prompt, result)),
		State:  state,
	}
}

func (b builder) block(item *domain.TurnItem) (Block, bool) {
	switch item.Type {
	case domain.TurnItemUserMessage:
		user := User{Text: ui.SanitizeText(item.Text), Mode: domain.InteractionModeDefault}
		for _, att := range item.Attachments {
			user.Attachments = append(user.Attachments, ui.Sanitize(att.Name))
		}
		if item.InputIntent == domain.InputIntentSteer || item.InputIntent == domain.InputIntentPromotedQueuedToSteer {
			user.Tag = "steer"
		}
		if run := b.run(item); run != nil {
			user.Mode, user.Turn = b.mode(run), run.Ordinal
			if run.Status == domain.RunStatusQueued {
				user.Tag = "queued"
			}
		}
		return user, true
	case domain.TurnItemAssistantMessage, domain.TurnItemSendToUser:
		text := ui.SanitizeText(item.Text)
		return Reply{Text: text}, strings.TrimSpace(text) != ""
	case domain.TurnItemReasoning:
		if b.hideThoughts() {
			return nil, false
		}
		text := strings.TrimSpace(ui.SanitizeText(item.Text))
		first, _, _ := strings.Cut(text, "\n")
		thought := Thought{
			Title:   cmp.Or(strings.Trim(first, "#* "), ui.Sanitize(item.Title)),
			Text:    text,
			Elapsed: elapsed(item.StartedAt, item.CompletedAt),
			State:   b.state(item),
		}
		return thought, text != "" || thought.State == Pending
	case domain.TurnItemFileRead, domain.TurnItemFileSearch, domain.TurnItemWebSearch, domain.TurnItemDynamicTool:
		call := b.call(item)
		if b.shouldHideTool(call.State) {
			b.recordHiddenTool(item)
			return nil, false
		}
		return Tool{Call: call}, true
	case domain.TurnItemCommandExecution:
		shell := Shell{
			Command: ui.SanitizeText(cmp.Or(item.Command, item.Title, awaited)),
			Output:  strings.TrimRight(item.Output, "\n"),
			State:   b.state(item),
		}
		if item.ExitCode != nil && *item.ExitCode != 0 {
			shell.ExitCode, shell.State = *item.ExitCode, Failed
		}
		if b.shouldHideTool(shell.State) {
			b.recordHiddenTool(item)
			return nil, false
		}
		return shell, true
	case domain.TurnItemFileChange:
		edit := b.edit(item)
		if b.shouldHideTool(edit.State) {
			b.recordHiddenTool(item)
			return nil, false
		}
		return edit, true
	case domain.TurnItemSubagent:
		return makeSubagent(cmp.Or(item.Title, "Subagent"), cmp.Or(item.Progress, string(item.Status)), item.Prompt, item.Result, b.state(item)), true
	case domain.TurnItemProposedPlan:
		markdown := ui.SanitizeText(PlanMarkdown(item.Markdown, item.Steps, item.Explanation))
		if item.Status == domain.TurnItemStatusCancelled || !b.claimPlan(item.RunID, markdown) {
			return nil, false
		}
		return Plan{Title: ui.Sanitize(cmp.Or(item.Title, "Plan")), Markdown: markdown}, true
	case domain.TurnItemTodoList:
		return Todos{Steps: cleanSteps(item.Steps)}, len(item.Steps) > 0
	case domain.TurnItemApprovalRequest, domain.TurnItemUserInputRequest:
		return b.resolved(item)
	case domain.TurnItemHandoff:
		title := "Context handed off"
		switch {
		case item.HandoffStrategy == domain.HandoffForkDeltaSummary:
			title = "Fork merged back, sent with the next message"
		case item.Reason == domain.HandoffReasonContextOverflow:
			if item.HandoffTokenCap > 0 {
				title = fmt.Sprintf("Context overflow rollover (summarized to %s-token cap)", humanize.Comma(int64(item.HandoffTokenCap)))
			} else {
				title = "Context overflow rollover (earlier history summarized)"
			}
		}
		return Notice{Text: title, Body: ui.SanitizeText(cmp.Or(item.Summary, item.Text))}, true
	case domain.TurnItemFork, domain.TurnItemCompaction, domain.TurnItemSystemNotice:
		return Notice{Text: ui.SanitizeText(cmp.Or(item.Text, item.Summary, item.Title, string(item.Type)))}, true
	case domain.TurnItemError:
		raw := cmp.Or(failureMessage(item.Failure), item.Text, "Unknown provider error")
		block := Failure{Message: ui.SanitizeText(usererr.Format(usererr.TUI, errors.New(raw)))}
		if f := item.Failure; f != nil && f.Class == domain.FailureClassUsageLimit && f.ResetAt != nil {
			block.ResetAt = *f.ResetAt
			block.AutoResume = item.RunID != nil && *item.RunID == b.source.autoResumeRun()
		}
		return block, true
	case domain.TurnItemRunInterruptRequest:
		return Notice{Text: "The provider did not confirm the stop"}, item.UnresponsiveAt != nil
	case domain.TurnItemCheckpoint, domain.TurnItemRunInterruptResult:
		return nil, false
	default:
		return Notice{Text: ui.SanitizeText(item.Text)}, item.Text != ""
	}
}

func failureMessage(f *domain.ProviderFailure) string {
	if f == nil {
		return ""
	}
	return f.Message
}

func (b builder) edit(item *domain.TurnItem) Edit {
	edit := Edit{Verb: "Edit", Patch: item.DiffStr, Edits: item.Edits, State: b.state(item)}
	for _, change := range item.FileChanges {
		edit.Paths = append(edit.Paths, b.path(change.Path))
	}
	if len(edit.Paths) == 0 && item.FileName != "" {
		edit.Paths = []string{b.path(item.FileName)}
	}
	switch {
	case strings.Contains(strings.ToLower(item.ToolName), "write"):
		edit.Verb = "Write"
	case len(item.FileChanges) == 1 && item.FileChanges[0].Operation == "delete":
		edit.Verb = "Delete"
	}
	if edit.State == Failed {
		edit.Problem = ui.SanitizeText(cmp.Or(failureMessage(item.Failure), strings.TrimSpace(item.Output)))
	}
	return edit
}

func (b builder) resolved(item *domain.TurnItem) (Block, bool) {
	switch item.Status {
	case domain.TurnItemStatusPending, domain.TurnItemStatusRunning, domain.TurnItemStatusWaiting:
		return nil, false
	}
	if item.RequestID != nil && !b.claim("request\x00"+string(*item.RequestID)) {
		return nil, false
	}
	var request domain.RuntimeRequest
	if item.RequestID != nil {
		for _, c := range b.source.Projection.RuntimeRequests {
			if c.ID == *item.RequestID {
				request = c
			}
		}
	}
	asked := ""
	if len(item.Questions) > 0 {
		asked = item.Questions[0].Question
	}
	subject, _, _ := strings.Cut(strings.TrimSpace(cmp.Or(b.toolSubject(request.ToolItemID), item.Prompt, item.Title, asked)), "\n")
	if item.Type == domain.TurnItemUserInputRequest {
		if item.Status == domain.TurnItemStatusCancelled || cmp.Or(len(request.Answers), len(item.Answers), len(request.Attachments), len(item.Attachments)) == 0 {
			return Notice{Text: ui.Sanitize("Question dismissed: " + subject)}, true
		}
		return Notice{Text: ui.Sanitize("Answered: " + subject), Body: answerSummary(item, request)}, true
	}
	verb := "Dismissed"
	if request.Decision != nil {
		switch *request.Decision {
		case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
			return nil, false
		case domain.ApprovalDecline:
			verb = "Denied"
		}
	}
	return Notice{Text: ui.Sanitize(verb + ": " + ui.RelativeText(b.source.Root, subject))}, true
}

func (b builder) toolSubject(id *domain.TurnItemID) string {
	items := b.source.Projection.TurnItems
	i := slices.IndexFunc(items, func(item domain.TurnItem) bool { return id != nil && item.ID == *id })
	if i < 0 {
		return ""
	}
	tool := items[i]
	if tool.Command == "" && len(tool.FileChanges) > 0 {
		return tool.FileChanges[0].Path
	}
	return tool.Command
}

func answerSummary(item *domain.TurnItem, request domain.RuntimeRequest) string {
	answers := item.Answers
	if len(request.Answers) > 0 {
		answers = request.Answers
	}
	attachments := item.Attachments
	if len(request.Attachments) > 0 {
		attachments = request.Attachments
	}
	answerAttachments := item.AnswerAttachments
	if len(request.AnswerAttachments) > 0 {
		answerAttachments = request.AnswerAttachments
	}
	byID := make(map[string]domain.ChatAttachment, len(attachments))
	for _, att := range attachments {
		byID[att.ID] = att
	}
	var lines []string
	for _, question := range item.Questions {
		answer, hasText := answers[question.ID]
		text := ""
		if hasText {
			text = fmt.Sprint(answer)
			if list, isList := answer.([]any); isList {
				parts := make([]string, len(list))
				for i, part := range list {
					parts[i] = fmt.Sprint(part)
				}
				text = strings.Join(parts, ", ")
			} else if list, isList := answer.([]string); isList {
				text = strings.Join(list, ", ")
			}
		}
		var names []string
		if ids := answerAttachments[question.ID]; len(ids) > 0 {
			for _, id := range ids {
				if att, ok := byID[id]; ok {
					names = append(names, att.Name)
				}
			}
		} else if len(answerAttachments) == 0 && len(item.Questions) == 1 && len(attachments) > 0 {
			for _, att := range attachments {
				names = append(names, att.Name)
			}
		}
		if !hasText && len(names) == 0 {
			continue
		}
		summary := text
		if summary == "" {
			summary = "[Attached: " + strings.Join(names, ", ") + "]"
		} else if len(names) > 0 {
			summary += " [Attached: " + strings.Join(names, ", ") + "]"
		}
		lines = append(lines, cmp.Or(question.Header, question.Question)+": "+summary)
	}
	return ui.SanitizeText(strings.Join(lines, "\n"))
}

func (b builder) claimPlan(run *domain.RunID, markdown string) bool {
	if markdown == "" {
		return false
	}
	key := markdown
	if run != nil {
		key = string(*run) + "\x00" + markdown
	}
	return b.claim("plan\x00" + key)
}

func (b builder) claim(key string) bool {
	if b.claimed[key] {
		return false
	}
	b.claimed[key] = true
	return true
}

func (b builder) unlisted(hasTodos bool, items []*domain.TurnItem) []Entry {
	p := b.source.Projection
	var entries []Entry
	var todos *Entry
	for _, plan := range p.Plans {
		if b.hidden(plan.RunID) || slices.ContainsFunc(items, func(item *domain.TurnItem) bool { return item.PlanID != nil && *item.PlanID == plan.ID }) {
			continue
		}
		if plan.Kind != domain.PlanKindProposedPlan {
			if !hasTodos && len(plan.Steps) > 0 {
				todos = &Entry{Key: "plan-" + string(plan.ID), Block: Todos{Steps: cleanSteps(plan.Steps)}}
			}
			continue
		}
		markdown := ui.SanitizeText(PlanMarkdown(plan.Markdown, plan.Steps, plan.Explanation))
		if b.claimPlan(plan.RunID, markdown) {
			entries = append(entries, Entry{Key: "plan-" + string(plan.ID), Block: Plan{Title: "Plan", Markdown: markdown}})
		}
	}
	if todos != nil {
		entries = append(entries, *todos)
	}
	for _, agent := range p.Subagents {
		if b.hidden(agent.RunID) || slices.ContainsFunc(items, func(item *domain.TurnItem) bool { return item.SubagentID != nil && *item.SubagentID == agent.ID }) {
			continue
		}
		state := Pending
		switch agent.Status {
		case domain.SubagentStatusCompleted:
			state = Done
		case domain.SubagentStatusFailed:
			state = Failed
		case domain.SubagentStatusCancelled, domain.SubagentStatusInterrupted:
			state = Stopped
		}
		entries = append(entries, Entry{
			Key:   "agent-" + string(agent.ID),
			Block: makeSubagent(cmp.Or(agent.Title, string(agent.ID)), cmp.Or(agent.Progress, string(agent.Status)), agent.Prompt, agent.Result, state),
		})
	}
	return entries
}

func cleanSteps(steps []domain.PlanStep) []domain.PlanStep {
	clean := slices.Clone(steps)
	for i := range clean {
		clean[i].Text = ui.Sanitize(clean[i].Text)
	}
	return clean
}

func joinParagraphs(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return strings.TrimSpace(part) == "" }), "\n\n")
}
