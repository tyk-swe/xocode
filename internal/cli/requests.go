package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

const (
	requestPollInterval    = 250 * time.Millisecond
	maxConcurrentGetThread = 8
)

func everyThread(domain.ThreadShell) bool { return true }

func threadAndSubagents(threadID domain.ThreadID) func(domain.ThreadShell) bool {
	return func(shell domain.ThreadShell) bool {
		parent, relationship := shell.Lineage.ParentThreadID, shell.Lineage.RelationshipToParent
		return shell.ID == threadID || parent != nil && *parent == threadID &&
			relationship != nil && *relationship == domain.ThreadRelationshipSubagent
	}
}

type watchOptions struct {
	relevant       func(domain.ThreadShell) bool
	progressThread domain.ThreadID
	workflowRunID  domain.WorkflowRunID
	watchWorkflow  bool
	initialSeen    map[domain.TurnItemID]domain.TurnItemStatus
	initialSteps   map[domain.WorkflowStepID]domain.WorkflowStepStatus
	showProgress   bool
	onInput        context.CancelCauseFunc
}

func (s *rootState) watchActivity(
	ctx context.Context,
	a *client.Client,
	out io.Writer,
	opts watchOptions,
) (stop func()) {
	invocation := s.invocation()
	watchCtx, cancel := context.WithCancel(ctx)
	liveCh, unsubscribe, subErr := a.Subscribe(watchCtx)
	seenProgress := make(map[domain.TurnItemID]domain.TurnItemStatus, len(opts.initialSeen))
	for id, status := range opts.initialSeen {
		seenProgress[id] = status
	}
	seenSteps := make(map[domain.WorkflowStepID]domain.WorkflowStepStatus, len(opts.initialSteps))
	for id, status := range opts.initialSteps {
		seenSteps[id] = status
	}
	var watching sync.WaitGroup
	watching.Go(func() {
		if unsubscribe != nil {
			defer unsubscribe()
		}
		var fallbackTicker *time.Ticker
		var fallbackCh <-chan time.Time
		startFallback := func() {
			if fallbackTicker != nil {
				return
			}
			fallbackTicker = time.NewTicker(requestPollInterval)
			fallbackCh = fallbackTicker.C
		}
		defer func() {
			if fallbackTicker != nil {
				fallbackTicker.Stop()
			}
		}()
		announced := map[domain.RuntimeRequestID]bool{}
		emitItemProgress := func(item domain.TurnItem) {
			if line, ok := formatProgressLine(item, seenProgress); ok {
				fmt.Fprintln(out, printable(line))
			}
		}
		emitProjectionProgress := func(proj domain.ThreadProjection) {
			if !opts.showProgress || !opts.relevant(domain.ThreadShell{ID: proj.Thread.ID, Lineage: proj.Thread.Lineage}) {
				return
			}
			for _, item := range proj.TurnItems {
				emitItemProgress(item)
			}
		}
		emitDomainEventProgress := func(ev client.Event) {
			if !opts.showProgress || len(ev.DomainEvents) == 0 {
				return
			}
			var lineage domain.ThreadLineage
			threadID := ev.ThreadID
			if ev.Shell != nil {
				if threadID == "" {
					threadID = ev.Shell.ID
				}
				lineage = ev.Shell.Lineage
			}
			if !opts.relevant(domain.ThreadShell{ID: threadID, Lineage: lineage}) {
				return
			}
			for _, de := range ev.DomainEvents {
				if de.Type != domain.EventTurnItemUpdated {
					continue
				}
				var payload orchestrator.TurnItemUpdatedPayload
				if err := json.Unmarshal(de.Payload, &payload); err != nil {
					continue
				}
				if payload.Item.ID == "" {
					var direct domain.TurnItem
					if err := json.Unmarshal(de.Payload, &direct); err == nil && direct.ID != "" {
						payload.Item = direct
					}
				}
				if payload.Item.ID != "" {
					emitItemProgress(payload.Item)
				}
			}
		}
		emitWorkflowProgress := func(runID domain.WorkflowRunID, steps []domain.WorkflowStep) {
			if !opts.showProgress || !opts.watchWorkflow {
				return
			}
			if opts.workflowRunID != "" && runID != opts.workflowRunID {
				return
			}
			for _, step := range steps {
				if line, ok := formatWorkflowStepLine(step, seenSteps); ok {
					fmt.Fprintln(out, printable(line))
				}
			}
		}
		announcePending := func(requests []domain.RuntimeRequest) bool {
			for _, request := range requests {
				if request.Status != domain.RuntimeRequestPending {
					continue
				}
				if opts.onInput != nil && !request.AnswerByMessage() {
					opts.onInput(&InputRequiredError{Request: request})
					return true
				}
				if !announced[request.ID] {
					announced[request.ID] = true
					fmt.Fprint(out, describeRequest(invocation, request))
				}
			}
			return false
		}
		reconcileOnce := func() bool {
			var progress *domain.ThreadProjection
			if opts.showProgress && opts.progressThread != "" {
				if proj, ok, err := a.GetThread(watchCtx, opts.progressThread); err == nil && ok {
					emitProjectionProgress(proj)
					progress = &proj
				}
			}
			var skipAnnounced map[domain.RuntimeRequestID]bool
			if opts.onInput == nil {
				skipAnnounced = announced
			}
			if announcePending(pendingRequests(watchCtx, a, opts.relevant, progress, skipAnnounced)) {
				return true
			}
			if opts.showProgress && opts.watchWorkflow && opts.workflowRunID != "" {
				if detail, ok, err := a.WorkflowRun(watchCtx, opts.workflowRunID); err == nil && ok {
					emitWorkflowProgress(detail.Run.ID, detail.Steps)
				}
			}
			return false
		}
		handleThreadUpdated := func(ev client.Event) bool {
			if ev.Projection != nil {
				var shell domain.ThreadShell
				if ev.Shell != nil {
					shell = *ev.Shell
				} else {
					shell = domain.BuildThreadShell(*ev.Projection)
				}
				if opts.relevant(shell) && announcePending(ev.Projection.RuntimeRequests) {
					return true
				}
				emitProjectionProgress(*ev.Projection)
				return false
			}
			emitDomainEventProgress(ev)
			if ev.Shell == nil || ev.Shell.PendingRuntimeRequest == nil || !opts.relevant(*ev.Shell) {
				return false
			}
			var updates domain.ThreadProjection
			for _, event := range ev.DomainEvents {
				if event.Type == domain.EventRuntimeRequestUpdated {
					if err := orchestrator.ApplyEvent(&updates, event); err != nil {
						return reconcileOnce()
					}
				}
			}
			if announcePending(updates.RuntimeRequests) {
				return true
			}
			if announced[ev.Shell.PendingRuntimeRequest.ID] {
				return false
			}
			if proj, ok, err := a.GetThread(watchCtx, ev.Shell.ID); err == nil && ok {
				return announcePending(proj.RuntimeRequests)
			}
			return false
		}
		if subErr != nil {
			if watchCtx.Err() != nil {
				return
			}
			startFallback()
			if reconcileOnce() {
				return
			}
		}
		for {
			select {
			case <-watchCtx.Done():
				return
			case ev, ok := <-liveCh:
				if !ok {
					liveCh = nil
					if watchCtx.Err() != nil {
						return
					}
					startFallback()
					if reconcileOnce() {
						return
					}
					continue
				}
				if ev.Workflow != nil {
					emitWorkflowProgress(ev.Workflow.Run.ID, ev.Workflow.Steps)
				}
				switch ev.Type {
				case client.EventResync:
					if reconcileOnce() {
						return
					}
				case client.EventThreadUpdated:
					if handleThreadUpdated(ev) {
						return
					}
				}
			case <-fallbackCh:
				if reconcileOnce() {
					return
				}
			}
		}
	})
	return func() {
		cancel()
		watching.Wait()
	}
}

func formatWorkflowStepLine(step domain.WorkflowStep, seen map[domain.WorkflowStepID]domain.WorkflowStepStatus) (string, bool) {
	if step.Status == domain.WorkflowStepPending {
		return "", false
	}
	if prev, had := seen[step.ID]; had && prev == step.Status {
		return "", false
	}
	seen[step.ID] = step.Status
	if step.Status == domain.WorkflowStepFailed && strings.TrimSpace(step.Detail) != "" {
		return fmt.Sprintf("> Step %s (%s): %s: %s", step.Name, step.Kind, step.Status, truncateText(step.Detail, 120)), true
	}
	return fmt.Sprintf("> Step %s (%s): %s", step.Name, step.Kind, step.Status), true
}

func snapshotSeenItems(proj domain.ThreadProjection) map[domain.TurnItemID]domain.TurnItemStatus {
	seen := make(map[domain.TurnItemID]domain.TurnItemStatus, len(proj.TurnItems))
	for _, item := range proj.TurnItems {
		seen[item.ID] = item.Status
	}
	return seen
}

func formatProgressLine(item domain.TurnItem, seen map[domain.TurnItemID]domain.TurnItemStatus) (string, bool) {
	prev, had := seen[item.ID]
	if had && prev == item.Status {
		return "", false
	}
	isFailure := item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0)
	if had && !isFailure && item.Type != domain.TurnItemSubagent {
		return "", false
	}

	line := describeProgressItem(item)
	if line == "" {
		return "", false
	}
	seen[item.ID] = item.Status
	return line, true
}

func describeProgressItem(item domain.TurnItem) string {
	switch item.Type {
	case domain.TurnItemCommandExecution:
		cmdText := truncateText(cmp.Or(item.Command, item.Title), 90)
		if cmdText == "" {
			return ""
		}
		if item.ExitCode != nil && *item.ExitCode != 0 {
			return fmt.Sprintf("> Command failed (exit %d): %s", *item.ExitCode, cmdText)
		}
		if item.Status == domain.TurnItemStatusFailed {
			return fmt.Sprintf("> Command failed: %s", cmdText)
		}
		return fmt.Sprintf("> Running: %s", cmdText)
	case domain.TurnItemFileRead:
		target := truncateText(cmp.Or(item.FileName, item.Command, item.Title), 90)
		if target == "" {
			return ""
		}
		return fmt.Sprintf("> Reading: %s", target)
	case domain.TurnItemFileChange:
		var paths []string
		for _, ch := range item.FileChanges {
			if ch.Path != "" {
				paths = append(paths, ch.Path)
			}
		}
		target := truncateText(cmp.Or(strings.Join(paths, ", "), item.FileName, item.Title), 90)
		if target == "" {
			target = "files"
		}
		if item.Status == domain.TurnItemStatusFailed {
			return fmt.Sprintf("> Edit failed: %s", target)
		}
		return fmt.Sprintf("> Editing: %s", target)
	case domain.TurnItemFileSearch:
		query := truncateText(cmp.Or(item.Pattern, item.Command, item.Title), 90)
		if query == "" {
			return ""
		}
		return fmt.Sprintf("> Searching: %s", query)
	case domain.TurnItemWebSearch:
		query := truncateText(cmp.Or(item.Pattern, item.Command, item.Title), 90)
		if query == "" {
			return ""
		}
		return fmt.Sprintf("> Web search: %s", query)
	case domain.TurnItemDynamicTool:
		name := truncateText(cmp.Or(item.ToolName, item.Title), 90)
		if name == "" {
			return ""
		}
		if item.Status == domain.TurnItemStatusFailed {
			return fmt.Sprintf("> Tool failed: %s", name)
		}
		return fmt.Sprintf("> Tool: %s", name)
	case domain.TurnItemSubagent:
		title := truncateText(cmp.Or(item.Title, item.Prompt, string(item.ID)), 70)
		return fmt.Sprintf("> Subagent [%s]: %s", item.Status, title)
	case domain.TurnItemProposedPlan:
		title := truncateText(cmp.Or(item.Title, "Proposed plan"), 80)
		return fmt.Sprintf("> Plan: %s", title)
	case domain.TurnItemError:
		msg := item.Text
		if item.Failure != nil && item.Failure.Message != "" {
			msg = item.Failure.Message
		}
		if strings.TrimSpace(msg) == "" {
			return ""
		}
		return fmt.Sprintf("> Error: %s", truncateText(msg, 120))
	default:
		return ""
	}
}

func fetchThreadsConcurrently(
	ctx context.Context,
	a *client.Client,
	threadIDs []domain.ThreadID,
) []*domain.ThreadProjection {
	if len(threadIDs) == 0 || ctx.Err() != nil {
		return nil
	}
	results := make([]*domain.ThreadProjection, len(threadIDs))
	if len(threadIDs) == 1 {
		if proj, ok, err := a.GetThread(ctx, threadIDs[0]); err == nil && ok {
			results[0] = &proj
		}
		return results
	}
	workers := min(maxConcurrentGetThread, len(threadIDs))
	jobs := make(chan int, len(threadIDs))
	for i := range threadIDs {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				if proj, ok, err := a.GetThread(ctx, threadIDs[idx]); err == nil && ok {
					results[idx] = &proj
				}
			}
		})
	}
	wg.Wait()
	return results
}

func pendingRequests(
	ctx context.Context,
	a *client.Client,
	relevant func(domain.ThreadShell) bool,
	progress *domain.ThreadProjection,
	announced map[domain.RuntimeRequestID]bool,
) []domain.RuntimeRequest {
	shells, err := a.ListThreads(ctx, app.ThreadFilter{IncludeSubagents: true})
	if err != nil {
		return nil
	}
	perShell := make([][]domain.RuntimeRequest, len(shells))
	var fetchSlots []int
	var fetchIDs []domain.ThreadID
	for i, shell := range shells {
		if shell.PendingRuntimeRequest == nil || !relevant(shell) {
			continue
		}
		if progress != nil && shell.ID == progress.Thread.ID {
			perShell[i] = progress.RuntimeRequests
			continue
		}
		if announced != nil && announced[shell.PendingRuntimeRequest.ID] {
			continue
		}
		fetchSlots = append(fetchSlots, i)
		fetchIDs = append(fetchIDs, shell.ID)
	}
	for i, proj := range fetchThreadsConcurrently(ctx, a, fetchIDs) {
		if proj != nil {
			perShell[fetchSlots[i]] = proj.RuntimeRequests
		}
	}
	var pending []domain.RuntimeRequest
	for _, requests := range perShell {
		pending = append(pending, requests...)
	}
	return pending
}

func (s *rootState) invocation() string {
	if peer := strings.TrimSpace(s.envName); peer != "" {
		return s.homeInvocation() + " --env " + shellQuote(peer)
	}
	return s.homeInvocation()
}

func (s *rootState) homeInvocation() string {
	home, err := s.effectiveHomeDir()
	if err != nil {
		return "xocode"
	}
	if absolute, err := filepath.Abs(home); err == nil {
		home = absolute
	}
	if userHome, err := os.UserHomeDir(); err == nil && home == filepath.Join(userHome, config.DefaultDirName) {
		return "xocode"
	}
	return "xocode --home " + shellQuote(home)
}

func describeRequest(invocation string, request domain.RuntimeRequest) string {
	var b strings.Builder
	target := fmt.Sprintf("%s %s", request.ThreadID, request.ID)
	wanted := "approval"
	switch {
	case request.SecretRequest != nil:
		wanted = "a secret"
	case len(request.Questions) > 0:
		wanted = "an answer"
	}
	if request.AnswerByMessage() {
		fmt.Fprintf(&b, "Question on thread %s (request %s)\n", request.ThreadID, request.ID)
	} else {
		fmt.Fprintf(&b, "Waiting for %s on thread %s (request %s)\n", wanted, request.ThreadID, request.ID)
	}
	if request.SecretRequest != nil {
		spec := request.SecretRequest
		for _, detail := range []string{spec.Label, spec.Reason, spec.URL} {
			if detail != "" {
				fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(detail, "\n", "\n  "))
			}
		}
		if len(spec.Fields) > 0 {
			answers := make([]string, 0, len(spec.Fields))
			for _, field := range spec.Fields {
				label := cmp.Or(field.Label, field.Name)
				fmt.Fprintf(&b, "  %s: %s\n", field.Name, label)
				answers = append(answers, "--answer "+shellQuote(field.Name+"=<value>"))
			}
			fmt.Fprintf(&b, "  %s thread answer %s %s\n", invocation, target, strings.Join(answers, " "))
		} else {
			fmt.Fprintf(&b, "  %s thread answer %s --answer %s\n", invocation, target, shellQuote("value=<secret>"))
		}
		fmt.Fprintf(&b, "  %s thread approve %s --decision decline\n", invocation, target)
		fmt.Fprintf(&b, "  %s thread approve %s --decision cancel\n", invocation, target)
		return printable(b.String())
	}
	for _, detail := range []string{request.Prompt, request.Reason} {
		if detail != "" {
			fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(detail, "\n", "\n  "))
		}
	}
	if len(request.Questions) > 0 {
		answers := make([]string, 0, len(request.Questions))
		for _, question := range request.Questions {
			fmt.Fprintf(&b, "  %s: %s\n", question.ID, question.Question)
			for _, option := range question.Options {
				fmt.Fprintf(&b, "    - %s\n", cmp.Or(option.Value, option.Label))
			}
			answers = append(answers, "--answer "+shellQuote(question.ID+"=<value>"))
		}
		fmt.Fprintf(&b, "  %s thread answer %s %s\n", invocation, target, strings.Join(answers, " "))
		return printable(b.String())
	}
	decisions := []domain.ApprovalDecision{domain.ApprovalAccept, domain.ApprovalDecline}
	if len(request.Options) > 0 {
		decisions = make([]domain.ApprovalDecision, 0, len(request.Options))
		for _, option := range request.Options {
			decisions = append(decisions, option.Decision)
		}
	}
	for _, decision := range decisions {
		fmt.Fprintf(&b, "  %s thread approve %s --decision %s\n", invocation, target, decision)
	}
	return printable(b.String())
}

func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return unicode.ReplacementChar
	}, strings.ReplaceAll(text, "\r\n", "\n"))
}

func shellQuote(value string) string {
	plain := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-=:@%+,", r)
	}
	if value != "" && strings.IndexFunc(value, func(r rune) bool { return !plain(r) }) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
