package export

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
)

type Options struct {
	IncludeTools    bool
	IncludeThoughts bool
	Root            string
	Sanitize        bool
	HomeDir         string
}

func DefaultFilename(proj domain.ThreadProjection) string {
	slug := slugify(proj.Thread.Title)
	if slug == "" {
		slug = slugify(string(proj.Thread.ID))
	}
	if slug == "" {
		slug = "thread"
	}
	return slug + ".md"
}

func Markdown(proj domain.ThreadProjection, opts Options) string {
	var sections []string
	sections = append(sections, renderHeader(proj))

	items := proj.TranscriptItems()
	hidden := domain.HiddenRuns(proj.Runs)
	if len(proj.TurnItems) == 0 && len(proj.Messages) > 0 {
		items = fallbackMessageItems(proj.Messages, hidden)
	}

	claimedPlans := make(map[string]bool)
	claimPlan := func(runID *domain.RunID, markdown string) bool {
		if markdown == "" {
			return false
		}
		key := markdown
		if runID != nil {
			key = string(*runID) + "\x00" + markdown
		}
		if claimedPlans[key] {
			return false
		}
		claimedPlans[key] = true
		return true
	}

	for _, item := range items {
		if section, ok := renderItem(item, opts, claimPlan); ok {
			sections = append(sections, section)
		}
	}

	for _, plan := range proj.Plans {
		if hidden(plan.RunID) || plan.Kind != domain.PlanKindProposedPlan {
			continue
		}
		if slices.ContainsFunc(items, func(item *domain.TurnItem) bool { return item.PlanID != nil && *item.PlanID == plan.ID }) {
			continue
		}
		md := cleanMarkdown(planMarkdown(plan.Markdown, plan.Steps, plan.Explanation))
		if claimPlan(plan.RunID, md) {
			sections = append(sections, "### Plan\n\n"+md)
		}
	}

	out := strings.Join(sections, "\n\n") + "\n"
	if opts.Sanitize {
		return SanitizeText(out, opts.HomeDir)
	}
	return out
}

func renderHeader(proj domain.ThreadProjection) string {
	title := strings.TrimSpace(cleanInline(proj.Thread.Title))
	if title == "" {
		title = "Thread " + string(proj.Thread.ID)
	}
	lines := []string{
		"# " + title,
		"",
		fmt.Sprintf("- **Thread ID:** `%s`", proj.Thread.ID),
	}
	if proj.Thread.ProviderInstanceID != "" {
		providerLine := string(proj.Thread.ProviderInstanceID)
		if model := strings.TrimSpace(proj.Thread.ModelSelection.Model); model != "" {
			providerLine += fmt.Sprintf(" (`%s`)", model)
		}
		lines = append(lines, "- **Provider:** "+providerLine)
	}
	if branch := strings.TrimSpace(proj.Thread.Branch); branch != "" {
		lines = append(lines, fmt.Sprintf("- **Branch:** `%s`", branch))
	}
	if !proj.Thread.CreatedAt.IsZero() {
		lines = append(lines, "- **Created:** "+proj.Thread.CreatedAt.UTC().Format(time.RFC3339))
	}
	if !proj.Thread.UpdatedAt.IsZero() {
		lines = append(lines, "- **Updated:** "+proj.Thread.UpdatedAt.UTC().Format(time.RFC3339))
	}
	lines = append(lines, "", "---")
	return strings.Join(lines, "\n")
}

func renderItem(item *domain.TurnItem, opts Options, claimPlan func(*domain.RunID, string) bool) (string, bool) {
	if !opts.IncludeTools {
		switch item.Type {
		case domain.TurnItemCommandExecution, domain.TurnItemFileChange, domain.TurnItemFileRead,
			domain.TurnItemFileSearch, domain.TurnItemWebSearch, domain.TurnItemDynamicTool, domain.TurnItemSubagent:
			return "", false
		}
	}
	switch item.Type {
	case domain.TurnItemUserMessage:
		body := strings.TrimSpace(cleanMarkdown(item.Text))
		var parts []string
		if body != "" {
			parts = append(parts, body)
		}
		if len(item.Attachments) > 0 {
			names := make([]string, 0, len(item.Attachments))
			for _, att := range item.Attachments {
				name := strings.TrimSpace(cleanInline(cmp.Or(att.Name, att.Path)))
				if name != "" {
					names = append(names, "`"+name+"`")
				}
			}
			if len(names) > 0 {
				parts = append(parts, "Attachments: "+strings.Join(names, ", "))
			}
		}
		if len(parts) == 0 {
			return "", false
		}
		return "## User\n\n" + strings.Join(parts, "\n\n"), true

	case domain.TurnItemAssistantMessage, domain.TurnItemSendToUser:
		body := strings.TrimSpace(cleanMarkdown(item.Text))
		if body == "" {
			return "", false
		}
		return "## Assistant\n\n" + body, true

	case domain.TurnItemProposedPlan:
		if item.Status == domain.TurnItemStatusCancelled {
			return "", false
		}
		md := cleanMarkdown(planMarkdown(item.Markdown, item.Steps, item.Explanation))
		if !claimPlan(item.RunID, md) {
			return "", false
		}
		heading := "### Plan"
		if title := strings.TrimSpace(cleanInline(item.Title)); title != "" && !strings.EqualFold(title, "plan") {
			heading = "### Plan: " + title
		}
		return heading + "\n\n" + md, true

	case domain.TurnItemReasoning:
		if !opts.IncludeThoughts {
			return "", false
		}
		body := strings.TrimSpace(cleanMarkdown(item.Text))
		if body == "" {
			return "", false
		}
		summary := "Thought"
		if title := strings.TrimSpace(cleanInline(item.Title)); title != "" {
			summary = "Thought: " + title
		}
		return fmt.Sprintf("<details>\n<summary>%s</summary>\n\n%s\n\n</details>", summary, body), true

	case domain.TurnItemCommandExecution:
		return renderShellTool(item), true

	case domain.TurnItemFileChange:
		return renderFileChangeTool(item, opts.Root), true

	case domain.TurnItemFileRead, domain.TurnItemFileSearch, domain.TurnItemWebSearch, domain.TurnItemDynamicTool:
		return renderGenericTool(item, opts.Root), true

	case domain.TurnItemSubagent:
		return renderSubagent(item), true

	case domain.TurnItemError:
		msg := ""
		if item.Failure != nil {
			msg = item.Failure.Message
		}
		msg = strings.TrimSpace(cleanMarkdown(cmp.Or(msg, item.Text)))
		if msg == "" {
			return "", false
		}
		return "> **Error:** " + msg, true

	default:
		return "", false
	}
}

func renderShellTool(item *domain.TurnItem) string {
	var parts []string
	parts = append(parts, "### Tool: Shell")
	if cmd := strings.TrimSpace(cleanMarkdown(cmp.Or(item.Command, item.Title))); cmd != "" {
		parts = append(parts, codeFence("sh", cmd))
	}
	if item.ExitCode != nil && *item.ExitCode != 0 {
		parts = append(parts, fmt.Sprintf("Exit code: `%d`", *item.ExitCode))
	}
	if out := strings.TrimRight(cleanMarkdown(item.Output), "\n"); out != "" {
		parts = append(parts, codeFence("", out))
	}
	return strings.Join(parts, "\n\n")
}

func renderFileChangeTool(item *domain.TurnItem, root string) string {
	var paths []string
	for _, change := range item.FileChanges {
		paths = append(paths, relativePath(root, change.Path))
	}
	if len(paths) == 0 && item.FileName != "" {
		paths = []string{relativePath(root, item.FileName)}
	}
	heading := "### Tool: File Change"
	if len(paths) > 0 {
		heading += " (" + strings.Join(paths, ", ") + ")"
	}
	parts := []string{heading}
	if diff := strings.TrimRight(cleanMarkdown(item.DiffStr), "\n"); diff != "" {
		parts = append(parts, codeFence("diff", diff))
	}
	if item.Failure != nil && strings.TrimSpace(item.Failure.Message) != "" {
		parts = append(parts, "> **Error:** "+strings.TrimSpace(cleanMarkdown(item.Failure.Message)))
	}
	return strings.Join(parts, "\n\n")
}

func renderGenericTool(item *domain.TurnItem, root string) string {
	var title string
	switch item.Type {
	case domain.TurnItemFileRead:
		title = "Read " + relativePath(root, cmp.Or(item.FileName, item.Command, item.Title))
	case domain.TurnItemFileSearch:
		query := cleanInline(cmp.Or(item.Pattern, item.Command, item.Title))
		title = fmt.Sprintf("%s %q", cleanInline(cmp.Or(item.ToolName, "Search")), query)
	case domain.TurnItemWebSearch:
		query := cleanInline(cmp.Or(item.Pattern, item.Command, item.Title))
		title = fmt.Sprintf("%s %q", cleanInline(cmp.Or(item.ToolName, "Web search")), query)
	default:
		name := cleanInline(cmp.Or(item.ToolName, item.Title, "Tool"))
		if item.Title != "" && item.Title != name {
			name += " " + cleanInline(item.Title)
		}
		title = name
	}

	parts := []string{"### Tool: " + strings.TrimSpace(title)}
	out := strings.TrimRight(cleanMarkdown(item.Output), "\n")
	if out == "" && len(item.FileResults) > 0 {
		lines := make([]string, len(item.FileResults))
		for i, r := range item.FileResults {
			lines[i] = fmt.Sprintf("%s:%d %s", relativePath(root, r.FileName), r.Line, cleanInline(r.Preview))
		}
		out = strings.Join(lines, "\n")
	}
	if out == "" && len(item.WebResults) > 0 {
		lines := make([]string, len(item.WebResults))
		for i, r := range item.WebResults {
			lines[i] = cleanInline(r.Title + "  " + r.URL)
		}
		out = strings.Join(lines, "\n")
	}
	if out != "" {
		parts = append(parts, codeFence("", out))
	}
	return strings.Join(parts, "\n\n")
}

func renderSubagent(item *domain.TurnItem) string {
	title := cleanInline(cmp.Or(item.Title, "Subagent"))
	status := cleanInline(cmp.Or(item.Progress, string(item.Status)))
	heading := "### Subagent: " + title
	if status != "" {
		heading += " (" + status + ")"
	}
	parts := []string{heading}
	if prompt := strings.TrimSpace(cleanMarkdown(item.Prompt)); prompt != "" {
		parts = append(parts, prompt)
	}
	if result := strings.TrimSpace(cleanMarkdown(item.Result)); result != "" {
		parts = append(parts, result)
	}
	return strings.Join(parts, "\n\n")
}

func fallbackMessageItems(messages []domain.ConversationMessage, hidden func(*domain.RunID) bool) []*domain.TurnItem {
	items := make([]*domain.TurnItem, 0, len(messages))
	for i := range messages {
		message := messages[i]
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
		id := message.ID
		items = append(items, &domain.TurnItem{
			ID:        domain.TurnItemID(id),
			MessageID: &id,
			Type:      kind,
			RunID:     message.RunID,
			Text:      message.Text,
			Status:    domain.TurnItemStatusCompleted,
		})
	}
	return items
}

func planMarkdown(markdown string, steps []domain.PlanStep, explanation string) string {
	if trimmed := strings.TrimSpace(markdown); trimmed != "" {
		return trimmed
	}
	var parts []string
	if trimmed := strings.TrimSpace(explanation); trimmed != "" {
		parts = append(parts, trimmed)
	}
	for i, step := range steps {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, step.Text))
	}
	return strings.Join(parts, "\n")
}

func cleanMarkdown(s string) string {
	stripped := strings.ReplaceAll(ansi.Strip(s), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, stripped)
}

func cleanInline(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}

func relativePath(root, path string) string {
	if root = strings.TrimSuffix(root, "/"); root != "" {
		path = strings.TrimPrefix(path, root+"/")
	}
	return cleanInline(path)
}

func codeFence(lang, content string) string {
	longest := 0
	run := 0
	for _, r := range content {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + lang + "\n" + content + "\n" + fence
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
