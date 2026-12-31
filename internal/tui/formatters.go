package tui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/store"
)

func formatPRDetails(pr forge.PullRequestReadResult) string {
	var b strings.Builder
	title := strings.TrimSpace(pr.Title)
	if pr.Number > 0 {
		fmt.Fprintf(&b, "%s %s\n", forge.PullRequestRef(pr.URL, pr.Number), title)
	} else if title != "" {
		fmt.Fprintf(&b, "%s\n", title)
	}
	status := string(pr.State)
	if pr.IsDraft {
		if status != "" {
			status += " (draft)"
		} else {
			status = "draft"
		}
	}
	writeField(&b, "Status", status)
	writeField(&b, "URL", pr.URL)
	if pr.HeadBranch != "" || pr.BaseBranch != "" {
		writeField(&b, "Branches", cmp.Or(pr.HeadBranch, "?")+" -> "+cmp.Or(pr.BaseBranch, "?"))
	}
	writeField(&b, "Author", pr.Author)
	writeField(&b, "Review", pr.ReviewDecision)
	writeField(&b, "Mergeability", pr.Mergeability)
	if pr.AutoMergeEnabled != nil {
		writeField(&b, "Auto-merge", yesNo(*pr.AutoMergeEnabled))
	}
	if checks := formatPRChecksSummary(pr); checks != "" {
		writeField(&b, "Checks", checks)
	}
	if pr.UnresolvedThreads > 0 {
		writeField(&b, "Unresolved threads", fmt.Sprintf("%d", pr.UnresolvedThreads))
	}
	if pr.MergedAt != nil {
		writeField(&b, "Merged", pr.MergedAt.Local().Format(time.RFC1123))
	} else if pr.ClosedAt != nil {
		writeField(&b, "Closed", pr.ClosedAt.Local().Format(time.RFC1123))
	}

	if body := strings.TrimSpace(pr.Body); body != "" {
		fmt.Fprintf(&b, "\nDescription\n%s\n", body)
	}

	if len(pr.Comments) > 0 {
		fmt.Fprintf(&b, "\nComments (%d)\n", len(pr.Comments))
		for _, c := range pr.Comments {
			header := cmp.Or(c.Author, "Someone")
			if c.ReviewState != "" {
				header += " (" + c.ReviewState + ")"
			}
			if c.Path != "" {
				header += " on " + c.Path
			}
			if c.CreatedAt != "" {
				header += " · " + formatTimestamp(c.CreatedAt)
			}
			fmt.Fprintf(&b, "- %s\n", header)
			if text := strings.TrimSpace(c.Body); text != "" {
				fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(text, "\n", "\n  "))
			}
		}
	}

	if len(pr.ReviewThreads) > 0 {
		fmt.Fprintf(&b, "\nReview threads (%d)\n", len(pr.ReviewThreads))
		for _, thread := range pr.ReviewThreads {
			state := "open"
			if thread.IsResolved {
				state = "resolved"
			} else if thread.IsOutdated {
				state = "outdated"
			}
			fmt.Fprintf(&b, "- %s (%s)\n", prThreadLocation(thread), state)
			for _, c := range thread.Comments {
				author := cmp.Or(c.Author, "Someone")
				fmt.Fprintf(&b, "  %s: %s\n", author, oneLine(c.Body))
			}
		}
	}

	return strings.TrimSpace(b.String())
}

func formatPRChecksSummary(pr forge.PullRequestReadResult) string {
	var parts []string
	if pr.ChecksPassed > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", pr.ChecksPassed))
	}
	if pr.ChecksPending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", pr.ChecksPending))
	}
	if len(pr.ChecksAwaitingApproval) > 0 {
		parts = append(parts, fmt.Sprintf("%d awaiting approval (%s)", len(pr.ChecksAwaitingApproval), strings.Join(pr.ChecksAwaitingApproval, ", ")))
	}
	if len(pr.ChecksFailed) > 0 {
		parts = append(parts, fmt.Sprintf("%d failed (%s)", len(pr.ChecksFailed), strings.Join(pr.ChecksFailed, ", ")))
	}
	return strings.Join(parts, ", ")
}

func prThreadLocation(thread forge.PullRequestReviewThread) string {
	path := cmp.Or(thread.Path, "General")
	if thread.Line != nil && *thread.Line > 0 {
		return fmt.Sprintf("%s:%d", path, *thread.Line)
	}
	return path
}

func formatPRResult(req forge.PRRequest, r forge.PRResult) string {
	if r.Guide != nil {
		return formatPRGuide(r.Guide, r.Stale)
	}
	var b strings.Builder
	writeField(&b, "Result", cmp.Or(r.Outcome, "Completed"))
	writeField(&b, "URL", r.URL)
	if r.PublishedComments > 0 {
		writeField(&b, "Published comments", fmt.Sprintf("%d", r.PublishedComments))
	}
	if r.PublishedBody {
		writeField(&b, "Review summary", "published")
	}
	if r.Stale {
		writeField(&b, "Note", "Pull request updated since this view was opened")
	}
	if strings.TrimSpace(r.FallbackNotice) != "" {
		writeField(&b, "Warning", r.FallbackNotice)
	}
	if len(r.Reruns) > 0 {
		fmt.Fprintf(&b, "\nRerun checks\n")
		for _, item := range r.Reruns {
			status := "skipped"
			if item.Rerun {
				status = "queued"
			}
			line := fmt.Sprintf("- %s: %s", item.Name, status)
			if item.Detail != nil && strings.TrimSpace(*item.Detail) != "" {
				line += " (" + strings.TrimSpace(*item.Detail) + ")"
			}
			fmt.Fprintln(&b, line)
		}
	}
	if len(r.StackSteps) > 0 {
		fmt.Fprintf(&b, "\nStack steps\n")
		for _, step := range r.StackSteps {
			line := "- " + forge.PullRequestRef(step.URL, step.Number)
			if step.HeadBranch != "" || step.BaseBranch != "" {
				line += fmt.Sprintf(" (%s -> %s)", step.HeadBranch, step.BaseBranch)
			}
			line += fmt.Sprintf(": %s", step.Status)
			if step.Retargeted != "" {
				line += " [retargeted to " + step.Retargeted + "]"
			}
			if strings.TrimSpace(step.Detail) != "" {
				line += " - " + strings.TrimSpace(step.Detail)
			}
			fmt.Fprintln(&b, line)
		}
	}
	if r.PR != nil {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(formatPRDetails(*r.PR))
	}
	return strings.TrimSpace(b.String())
}

func formatStackedGitResult(r forge.StackedGitResult) string {
	var b strings.Builder
	writeField(&b, "Action", string(r.Action))
	writeField(&b, "Outcome", cmp.Or(r.Outcome, "completed"))
	writeField(&b, "Branch", r.Branch)
	writeField(&b, "Base", r.BaseBranch)
	writeField(&b, "Commit", r.CommitSHA)
	writeField(&b, "PR", r.PRURL)
	if len(r.Phases) > 0 {
		fmt.Fprintf(&b, "\nPhases\n")
		for _, phase := range r.Phases {
			line := fmt.Sprintf("- %s: %s", phase.Phase, phase.Status)
			if phase.Detail != "" {
				line += " (" + phase.Detail + ")"
			}
			fmt.Fprintln(&b, line)
		}
	}
	if len(r.UnapprovedHooks) > 0 {
		fmt.Fprintf(&b, "\nUnapproved push hooks\n")
		for _, hook := range r.UnapprovedHooks {
			fmt.Fprintf(&b, "- %s\n", hook.Describe())
		}
	}
	return strings.TrimSpace(b.String())
}

func formatPRCheckoutResult(r forge.PRCheckoutResult) string {
	var b strings.Builder
	status := "Created worktree"
	if r.Refreshed {
		status = "Refreshed worktree"
	}
	writeField(&b, "Status", status)
	writeField(&b, "PR", forge.PullRequestRef(r.PRURL, r.PRNumber)+" "+r.PRURL)
	writeField(&b, "Thread", string(r.ThreadID))
	writeField(&b, "Title", r.ThreadTitle)
	writeField(&b, "Worktree", r.WorktreePath)
	writeField(&b, "Branch", r.Branch)
	writeField(&b, "Upstream", r.Upstream)
	if r.IsCrossRepository {
		writeField(&b, "Source", "cross-repository fork")
	}
	return strings.TrimSpace(b.String())
}

func formatPRGuide(rec *store.PRGuideRecord, stale bool) string {
	var b strings.Builder
	if rec.Repository != "" && rec.Number > 0 {
		fmt.Fprintf(&b, "%s #%d\n", rec.Repository, rec.Number)
	}
	if rec.Run != nil {
		writeField(&b, "Guide status", rec.Run.Status)
		writeField(&b, "Error", rec.Run.Error)
	}
	if stale {
		writeField(&b, "Note", "Guide was generated for an earlier revision")
	}
	if rec.Guide != nil {
		if summary := strings.TrimSpace(rec.Guide.Summary); summary != "" {
			fmt.Fprintf(&b, "\nSummary\n%s\n", summary)
		}
		for _, section := range rec.Guide.Sections {
			if section.Title != "" {
				fmt.Fprintf(&b, "\n%s\n", section.Title)
			}
			if summary := strings.TrimSpace(section.Summary); summary != "" {
				fmt.Fprintf(&b, "%s\n", summary)
			}
			for _, file := range section.Files {
				fmt.Fprintf(&b, "- %s\n", file)
			}
		}
	}
	if b.Len() == 0 {
		return "No review guide available yet."
	}
	return strings.TrimSpace(b.String())
}

func formatIssueDetails(issue forge.IssueItem) string {
	var b strings.Builder
	heading := strings.TrimSpace(strings.TrimSpace(issue.Key) + " " + strings.TrimSpace(issue.Title))
	if heading != "" {
		fmt.Fprintf(&b, "%s\n", heading)
	}
	writeField(&b, "Status", issue.State)
	writeField(&b, "URL", issue.URL)
	if len(issue.States) > 0 {
		writeField(&b, "Available states", strings.Join(issue.States, ", "))
	}
	if len(issue.Labels) > 0 {
		writeField(&b, "Labels", strings.Join(issue.Labels, ", "))
	}
	if len(issue.Assignees) > 0 {
		writeField(&b, "Assignees", strings.Join(issue.Assignees, ", "))
	}
	if issue.UpdatedAt != "" {
		writeField(&b, "Updated", formatTimestamp(issue.UpdatedAt))
	}
	if body := strings.TrimSpace(issue.Body); body != "" {
		fmt.Fprintf(&b, "\nDescription\n%s\n", body)
	}
	return strings.TrimSpace(b.String())
}

func formatIssueResult(req forge.IssueRequest, r forge.IssueResult) string {
	var b strings.Builder
	if r.Outcome != "" {
		writeField(&b, "Result", r.Outcome)
	}
	if r.Issue != nil {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(formatIssueDetails(*r.Issue))
	}
	if b.Len() == 0 {
		return "Completed."
	}
	return strings.TrimSpace(b.String())
}

func formatScheduleTask(task domain.ScheduledTask) string {
	var b strings.Builder
	if title := strings.TrimSpace(task.Title); title != "" {
		fmt.Fprintf(&b, "%s\n", title)
	}
	status := "Disabled"
	if task.Enabled {
		status = "Enabled"
	}
	writeField(&b, "Status", status)
	writeField(&b, "Schedule", formatSchedule(task.Schedule))
	if task.Schedule.Type == domain.ScheduleTypeWebhook && task.Schedule.Webhook != nil {
		wh := task.Schedule.Webhook
		writeField(&b, "Hook ID", wh.HookID)
		if len(wh.AllowedMethods) > 0 {
			writeField(&b, "Methods", strings.Join(wh.AllowedMethods, ", "))
		}
		if wh.HMAC != nil && wh.HMAC.SecretRef != "" {
			alg := wh.HMAC.Algorithm
			if alg == "" {
				alg = "sha256"
			}
			writeField(&b, "HMAC", fmt.Sprintf("Enabled (%s)", alg))
		}
		if wh.RateLimit != nil && wh.RateLimit.MaxRequests > 0 {
			writeField(&b, "Rate limit", fmt.Sprintf("%d req / %ds", wh.RateLimit.MaxRequests, wh.RateLimit.WindowSec))
		}
		if wh.DedupeWindowSec > 0 {
			writeField(&b, "Dedupe window", fmt.Sprintf("%ds", wh.DedupeWindowSec))
		}
		if len(wh.Filters) > 0 {
			writeField(&b, "Filters", fmt.Sprintf("%d rule(s)", len(wh.Filters)))
		}
		writeField(&b, "Prompt template", wh.PromptTemplate)
	}
	if task.NextRunAt != nil {
		writeField(&b, "Next run", task.NextRunAt.Local().Format(time.RFC1123))
	}
	if task.LastRunAt != nil {
		last := task.LastRunAt.Local().Format(time.RFC1123)
		if task.LastRunStatus != "" {
			last += " (" + string(task.LastRunStatus) + ")"
		}
		writeField(&b, "Last run", last)
	} else if task.LastRunStatus != "" && task.LastRunStatus != domain.ScheduledTaskStatusIdle {
		writeField(&b, "Last status", string(task.LastRunStatus))
	}
	writeField(&b, "Last error", task.LastRunError)
	if task.RunCount > 0 {
		writeField(&b, "Runs", fmt.Sprintf("%d", task.RunCount))
	}
	writeField(&b, "Fresh session", yesNo(task.FreshSession))
	if task.BoundThreadID != nil {
		writeField(&b, "Target", "Bound to thread")
	} else if task.UseWorktree {
		target := "Isolated worktree"
		if task.BaseBranch != "" {
			target += " from " + task.BaseBranch
		}
		writeField(&b, "Target", target)
	}
	if task.ModelSelection.Model != "" {
		writeField(&b, "Model", task.ModelSelection.Model)
	}
	writeField(&b, "Gate script", task.GateScript)
	if prompt := strings.TrimSpace(task.Prompt); prompt != "" {
		fmt.Fprintf(&b, "\nPrompt\n%s\n", prompt)
	}
	return strings.TrimSpace(b.String())
}

func formatSchedule(s domain.ScheduledTaskSchedule) string {
	switch s.Type {
	case domain.ScheduleTypeInterval:
		if s.EveryMs > 0 {
			return "Every " + (time.Duration(s.EveryMs) * time.Millisecond).String()
		}
		return "Interval"
	case domain.ScheduleTypeOnce:
		if s.RunAt != nil {
			return "Once at " + s.RunAt.Local().Format(time.RFC1123)
		}
		return "Once"
	case domain.ScheduleTypeFixedTime:
		var parts []string
		if len(s.Weekdays) > 0 {
			days := make([]string, 0, len(s.Weekdays))
			for _, d := range s.Weekdays {
				if d >= 0 && d < 7 {
					days = append(days, time.Weekday(d).String()[:3])
				}
			}
			if len(days) > 0 {
				parts = append(parts, strings.Join(days, ", "))
			}
		} else {
			parts = append(parts, "Daily")
		}
		if s.TimeOfDay != "" {
			parts = append(parts, "at "+s.TimeOfDay)
		}
		if s.TimeZone != "" {
			parts = append(parts, "("+s.TimeZone+")")
		}
		return strings.Join(parts, " ")
	case domain.ScheduleTypeWebhook:
		if s.Webhook != nil {
			var parts []string
			if len(s.Webhook.AllowedMethods) > 0 {
				parts = append(parts, strings.Join(s.Webhook.AllowedMethods, ", "))
			}
			if s.Webhook.HMAC != nil && s.Webhook.HMAC.SecretRef != "" {
				parts = append(parts, "HMAC")
			}
			if len(parts) > 0 {
				return "Webhook (" + strings.Join(parts, "; ") + ")"
			}
		}
		return "Webhook"
	default:
		return string(s.Type)
	}
}

func formatWebhookDeliveries(deliveries []domain.WebhookDelivery) string {
	if len(deliveries) == 0 {
		return "No webhook deliveries recorded."
	}
	var b strings.Builder
	for i, d := range deliveries {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s  %s  %s (%d)", d.ReceivedAt.Local().Format("Jan 2 15:04:05"), d.Method, d.Status, d.HTTPStatus)
		if d.Error != "" {
			fmt.Fprintf(&b, "  %s", d.Error)
		}
	}
	return b.String()
}

func formatScheduleInput(s domain.ScheduledTaskSchedule) string {
	switch s.Type {
	case domain.ScheduleTypeInterval:
		if s.EveryMs > 0 {
			return (time.Duration(s.EveryMs) * time.Millisecond).String()
		}
	case domain.ScheduleTypeOnce:
		if s.RunAt != nil {
			return s.RunAt.Format(time.RFC3339)
		}
	}
	data, _ := json.Marshal(s)
	return string(data)
}

func writeField(b *strings.Builder, label, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		fmt.Fprintf(b, "%s: %s\n", label, trimmed)
	}
}

func formatTimestamp(raw string) string {
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed.Local().Format("Jan 2 2006 15:04")
	}
	return raw
}
