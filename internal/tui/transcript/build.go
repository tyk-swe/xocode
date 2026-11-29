package transcript

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const awaited = "…"

type Source struct {
	Projection   domain.ThreadProjection
	Root         string
	ProviderName func(domain.ProviderInstanceID) string
	ModelName    func(domain.ProviderInstanceID, string) string
}

func Items(p domain.ThreadProjection) []domain.TurnItem {
	var items []domain.TurnItem
	if len(p.VisibleTurnItems) > 0 {
		items = make([]domain.TurnItem, 0, len(p.VisibleTurnItems))
		for _, v := range p.VisibleTurnItems {
			items = append(items, v.Item)
		}
	} else {
		items = slices.Clone(p.TurnItems)
	}
	mirrored := make(map[domain.MessageID]bool)
	for _, item := range items {
		if item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil && *item.MessageID != "" && item.ID != domain.AssistantMessageItemID(*item.MessageID) {
			mirrored[*item.MessageID] = true
		}
	}
	rolledBack := make(map[domain.RunID]bool)
	for _, run := range p.Runs {
		rolledBack[run.ID] = run.Status == domain.RunStatusRolledBack
	}
	return slices.DeleteFunc(items, func(item domain.TurnItem) bool {
		duplicate := item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil &&
			mirrored[*item.MessageID] && item.ID == domain.AssistantMessageItemID(*item.MessageID)
		return duplicate || item.RunID != nil && rolledBack[*item.RunID]
	})
}

func PlanMarkdown(markdown string, steps []domain.PlanStep, explanation string) string {
	if strings.TrimSpace(markdown) != "" {
		return strings.TrimSpace(markdown)
	}
	var parts []string
	if strings.TrimSpace(explanation) != "" {
		parts = append(parts, strings.TrimSpace(explanation))
	}
	for i, st := range steps {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, st.Text))
	}
	return strings.Join(parts, "\n")
}

type builder struct {
	source  Source
	runs    map[domain.RunID]domain.Run
	claimed map[string]bool
}

func Build(source Source) []Entry {
	p := source.Projection
	b := builder{source: source, runs: make(map[domain.RunID]domain.Run, len(p.Runs)), claimed: make(map[string]bool)}
	for _, run := range p.Runs {
		b.runs[run.ID] = run
	}
	items := Items(p)
	if len(items) == 0 {
		items = messageItems(p.Messages)
	}
	lastOfRun := make(map[domain.RunID]int)
	lastTodos := -1
	for i, item := range items {
		if item.RunID != nil && item.Type != domain.TurnItemCheckpoint {
			lastOfRun[*item.RunID] = i
		}
		if item.Type == domain.TurnItemTodoList {
			lastTodos = i
		}
	}

	var entries []Entry
	var previous *domain.Run
	for start := 0; start < len(items); {
		end := start + 1
		for explores(items[start]) && end < len(items) && explores(items[end]) && sameRun(items[start], items[end]) {
			end++
		}
		if run, ok := b.run(items[start]); ok {
			if notice, switched := b.switchNotice(previous, run); switched {
				entries = append(entries, notice)
			}
			previous = &run
		}
		switch first := items[start]; {
		case end-start > 1:
			entries = append(entries, b.explored(items[start:end]))
		case first.Type == domain.TurnItemTodoList && start != lastTodos:
		default:
			if block, ok := b.block(first); ok {
				entries = append(entries, Entry{Key: string(first.ID), Block: block})
			}
		}
		for i := start; i < end; i++ {
			if run, ok := b.run(items[i]); ok && lastOfRun[run.ID] == i {
				if turn, ended := b.turnEnd(run); ended {
					entries = append(entries, turn)
				}
			}
		}
		start = end
	}
	entries = append(entries, b.unlisted(lastTodos >= 0, items)...)
	if len(entries) == 0 {
		return []Entry{{Key: "empty", Block: Notice{Text: emptyHint(p.Thread)}}}
	}
	return entries
}

func emptyHint(thread domain.AppThread) string {
	if thread.ForkedFrom != nil {
		return "Send a message to continue the forked conversation."
	}
	return "Send a message to start the conversation."
}

func messageItems(messages []domain.ConversationMessage) []domain.TurnItem {
	items := make([]domain.TurnItem, len(messages))
	for i, message := range messages {
		kind := domain.TurnItemSystemNotice
		switch message.Role {
		case domain.MessageRoleUser:
			kind = domain.TurnItemUserMessage
		case domain.MessageRoleAssistant:
			kind = domain.TurnItemAssistantMessage
		}
		items[i] = domain.TurnItem{ID: domain.TurnItemID(message.ID), Type: kind, RunID: message.RunID, Text: message.Text, Status: domain.TurnItemStatusCompleted}
	}
	return items
}

func (b builder) run(item domain.TurnItem) (domain.Run, bool) {
	if item.RunID == nil || item.Type == domain.TurnItemCheckpoint {
		return domain.Run{}, false
	}
	run, ok := b.runs[*item.RunID]
	return run, ok
}

func (b builder) switchNotice(previous *domain.Run, next domain.Run) (Entry, bool) {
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

func (b builder) mode(run domain.Run) domain.InteractionMode {
	for _, attempt := range b.source.Projection.Attempts {
		if run.ActiveAttemptID != nil && attempt.ID == *run.ActiveAttemptID && attempt.StartedModes != nil {
			return attempt.StartedModes.InteractionMode
		}
	}
	return domain.InteractionModeDefault
}

func (b builder) turnEnd(run domain.Run) (Entry, bool) {
	switch run.Status {
	case domain.RunStatusCompleted, domain.RunStatusInterrupted, domain.RunStatusFailed:
	case domain.RunStatusCancelled:
		if run.StartedAt == nil {
			return Entry{}, false
		}
	default:
		return Entry{}, false
	}
	turn := TurnEnd{Mode: b.mode(run), Status: run.Status, Elapsed: elapsed(run.StartedAt, run.CompletedAt)}
	if model := run.ModelSelection.Model; model != "" {
		turn.Model = ui.Sanitize(b.source.ModelName(run.ProviderInstanceID, model))
	}
	for _, cp := range b.source.Projection.Checkpoints {
		if cp.RunID != nil && *cp.RunID == run.ID && cp.Status == domain.CheckpointStatusReady && cp.FilesTotal != nil && cp.FilesTotal.Count > 0 {
			turn.Totals, turn.Checkpoint = *cp.FilesTotal, cp.ID
		}
	}
	return Entry{Key: "turn-" + string(run.ID), Block: turn}, true
}

func elapsed(started, completed *time.Time) time.Duration {
	if started == nil || completed == nil || started.IsZero() || completed.Before(*started) {
		return 0
	}
	return completed.Sub(*started)
}

func (b builder) state(item domain.TurnItem) State {
	switch item.Status {
	case domain.TurnItemStatusPending, domain.TurnItemStatusRunning, domain.TurnItemStatusWaiting:
		if run, ok := b.run(item); ok && domain.IsRunTerminal(run.Status) {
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

func explores(item domain.TurnItem) bool {
	return item.Type == domain.TurnItemFileRead || item.Type == domain.TurnItemFileSearch
}

func sameRun(a, b domain.TurnItem) bool {
	return a.RunID == b.RunID || a.RunID != nil && b.RunID != nil && *a.RunID == *b.RunID
}

func (b builder) explored(items []domain.TurnItem) Entry {
	calls := make([]Call, len(items))
	for i, item := range items {
		calls[i] = b.call(item)
	}
	return Entry{Key: "explored-" + string(items[0].ID), Block: Explored{Calls: calls}}
}

func (b builder) path(path string) string {
	return ui.RelativePath(b.source.Root, path)
}

func (b builder) call(item domain.TurnItem) Call {
	call := Call{State: b.state(item), Output: ui.SanitizeText(strings.TrimRight(item.Output, "\n"))}
	switch item.Type {
	case domain.TurnItemFileRead:
		call.Icon, call.Label = "→", "Read "+b.path(cmp.Or(item.FileName, item.Command, item.Title, awaited))
	case domain.TurnItemFileSearch:
		query := ui.Sanitize(cmp.Or(item.Pattern, item.Command, item.Title, awaited))
		call.Icon, call.Label = "✱", fmt.Sprintf("%s %q", ui.Sanitize(cmp.Or(item.ToolName, "Search")), query)
		if matches := len(item.FileResults); matches > 0 {
			call.Label += " (" + plural(matches, "match", "matches") + ")"
			lines := make([]string, matches)
			for i, result := range item.FileResults {
				lines[i] = ui.Sanitize(fmt.Sprintf("%s:%d %s", b.path(result.FileName), result.Line, result.Preview))
			}
			call.Output = cmp.Or(call.Output, strings.Join(lines, "\n"))
		}
	case domain.TurnItemWebSearch:
		query := ui.Sanitize(cmp.Or(item.Pattern, item.Command, item.Title, awaited))
		call.Icon, call.Label = "◈", fmt.Sprintf("Web search %q", query)
		if strings.Contains(strings.ToLower(item.ToolName), "fetch") {
			call.Icon, call.Label = "%", ui.Sanitize(item.ToolName)+" "+query
		}
		lines := make([]string, len(item.WebResults))
		for i, result := range item.WebResults {
			lines[i] = ui.Sanitize(result.Title + "  " + result.URL)
		}
		call.Output = cmp.Or(call.Output, strings.Join(lines, "\n"))
	default:
		name := cmp.Or(item.ToolName, item.Title, "Tool")
		if item.Title != "" && item.Title != name {
			name += " " + item.Title
		}
		call.Icon, call.Label = "⚙", ui.Sanitize(name)
	}
	return call
}

func (b builder) block(item domain.TurnItem) (Block, bool) {
	switch item.Type {
	case domain.TurnItemUserMessage:
		user := User{Text: ui.SanitizeText(item.Text), Mode: domain.InteractionModeDefault}
		for _, attachment := range item.Attachments {
			user.Attachments = append(user.Attachments, ui.Sanitize(attachment.Name))
		}
		if item.InputIntent == domain.InputIntentSteer || item.InputIntent == domain.InputIntentPromotedQueuedToSteer {
			user.Tag = "steer"
		}
		if run, ok := b.run(item); ok {
			user.Mode, user.Turn = b.mode(run), run.Ordinal
			if run.Status == domain.RunStatusQueued {
				user.Tag = "queued"
			}
		}
		return user, true
	case domain.TurnItemAssistantMessage:
		text := ui.SanitizeText(item.Text)
		return Reply{Text: text}, strings.TrimSpace(text) != ""
	case domain.TurnItemReasoning:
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
		return Tool{Call: b.call(item)}, true
	case domain.TurnItemCommandExecution:
		shell := Shell{
			Command: ui.SanitizeText(cmp.Or(item.Command, item.Title, awaited)),
			Output:  ui.SanitizeText(strings.TrimRight(item.Output, "\n")),
			State:   b.state(item),
		}
		if item.ExitCode != nil && *item.ExitCode != 0 {
			shell.ExitCode, shell.State = *item.ExitCode, Failed
		}
		return shell, true
	case domain.TurnItemFileChange:
		return b.edit(item), true
	case domain.TurnItemSubagent:
		return Subagent{
			Title:  ui.Sanitize(cmp.Or(item.Title, "Subagent")),
			Status: ui.Sanitize(cmp.Or(item.Progress, string(item.Status))),
			Body:   ui.SanitizeText(joinParagraphs(item.Prompt, item.Result)),
			State:  b.state(item),
		}, true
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
		if item.HandoffStrategy == domain.HandoffForkDeltaSummary {
			title = "Fork merged back, sent with the next message"
		}
		return Notice{Text: title, Body: ui.SanitizeText(cmp.Or(item.Summary, item.Text))}, true
	case domain.TurnItemFork, domain.TurnItemCompaction, domain.TurnItemSystemNotice:
		return Notice{Text: ui.SanitizeText(cmp.Or(item.Text, item.Summary, item.Title, string(item.Type)))}, true
	case domain.TurnItemError:
		message := item.Text
		if item.Failure != nil {
			message = cmp.Or(item.Failure.Message, message)
		}
		return Failure{Message: ui.SanitizeText(cmp.Or(message, "Unknown provider error"))}, true
	case domain.TurnItemCheckpoint, domain.TurnItemRunInterruptRequest, domain.TurnItemRunInterruptResult:
		return nil, false
	default:
		return Notice{Text: ui.SanitizeText(item.Text)}, item.Text != ""
	}
}

func (b builder) edit(item domain.TurnItem) Edit {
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
		edit.Problem = ui.SanitizeText(strings.TrimSpace(item.Output))
		if item.Failure != nil {
			edit.Problem = ui.SanitizeText(cmp.Or(item.Failure.Message, edit.Problem))
		}
	}
	return edit
}

func (b builder) resolved(item domain.TurnItem) (Block, bool) {
	if item.Status == domain.TurnItemStatusPending || item.Status == domain.TurnItemStatusRunning || item.Status == domain.TurnItemStatusWaiting {
		return nil, false
	}
	if item.RequestID != nil && !b.claim("request\x00"+string(*item.RequestID)) {
		return nil, false
	}
	asked := ""
	if len(item.Questions) > 0 {
		asked = item.Questions[0].Question
	}
	subject, _, _ := strings.Cut(strings.TrimSpace(cmp.Or(item.Prompt, item.Title, asked)), "\n")
	var request domain.RuntimeRequest
	for _, candidate := range b.source.Projection.RuntimeRequests {
		if item.RequestID != nil && candidate.ID == *item.RequestID {
			request = candidate
		}
	}
	if item.Type == domain.TurnItemUserInputRequest {
		answers := cmp.Or(len(request.Answers), len(item.Answers))
		if item.Status == domain.TurnItemStatusCancelled || answers == 0 {
			return Notice{Text: ui.Sanitize("Question dismissed: " + subject)}, true
		}
		return Notice{Text: ui.Sanitize("Answered: " + subject), Body: answerSummary(item, request)}, true
	}
	verb := "Dismissed"
	if decision := request.Decision; decision != nil {
		switch *decision {
		case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
			return nil, false
		case domain.ApprovalDecline:
			verb = "Denied"
		}
	}
	return Notice{Text: ui.Sanitize(verb + ": " + ui.RelativeText(b.source.Root, subject))}, true
}

func answerSummary(item domain.TurnItem, request domain.RuntimeRequest) string {
	answers := item.Answers
	if len(request.Answers) > 0 {
		answers = request.Answers
	}
	var lines []string
	for _, question := range item.Questions {
		if answer, ok := answers[question.ID]; ok {
			text := fmt.Sprint(answer)
			if list, isList := answer.([]any); isList {
				parts := make([]string, len(list))
				for i, part := range list {
					parts[i] = fmt.Sprint(part)
				}
				text = strings.Join(parts, ", ")
			}
			lines = append(lines, cmp.Or(question.Header, question.Question)+": "+text)
		}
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

func (b builder) unlisted(hasTodos bool, items []domain.TurnItem) []Entry {
	p := b.source.Projection
	var entries []Entry
	var todos *Entry
	for _, plan := range p.Plans {
		listed := slices.ContainsFunc(items, func(item domain.TurnItem) bool { return item.PlanID != nil && *item.PlanID == plan.ID })
		if listed {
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
		if slices.ContainsFunc(items, func(item domain.TurnItem) bool { return item.SubagentID != nil && *item.SubagentID == agent.ID }) {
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
		entries = append(entries, Entry{Key: "agent-" + string(agent.ID), Block: Subagent{
			Title:  ui.Sanitize(cmp.Or(agent.Title, string(agent.ID))),
			Status: ui.Sanitize(cmp.Or(agent.Progress, string(agent.Status))),
			Body:   ui.SanitizeText(joinParagraphs(agent.Prompt, agent.Result)),
			State:  state,
		}})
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
