package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) openPRs() (Model, tea.Cmd) {
	target := m.target()
	items := []dialog.Item[intent]{
		option("Search repository pull requests", func(m Model) (Model, tea.Cmd) {
			return m.hostSearch(func(opts forge.ListOptions) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.readPR(forge.PRRequest{Target: target, Action: "search", ListOptions: opts})
				}
			})
		}),
		option("Open by number or URL", func(m Model) (Model, tea.Cmd) {
			return m.form("Open pull request", []dialog.Field{{Label: "Number or URL", Required: true}}, func(v []string) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.readPR(forge.PRRequest{Target: target, Action: "show", PR: v[0]})
				}
			})
		}),
		option("Create pull request", func(m Model) (Model, tea.Cmd) { return m.editPR(forge.PRRequest{Target: target, Action: "create"}) }),
		option("Commit, push, and PR...", func(m Model) (Model, tea.Cmd) {
			return m.stackedGitForm(target)
		}),
		option("Check out PR into worktree", func(m Model) (Model, tea.Cmd) {
			return m.checkoutPRForm(forge.PRCheckoutRequest{Target: target})
		}),
	}
	if target.ThreadID != "" {
		items = append(items, option("Linked pull requests and stacks", func(m Model) (Model, tea.Cmd) { return m.readPR(forge.PRRequest{Target: target, Action: "linked"}) }))
	}
	return m.menu("Pull requests", m.activeWorkspaceDir(), items)
}

func (m Model) hostSearch(next func(forge.ListOptions) intent) (Model, tea.Cmd) {
	return m.form("Search", []dialog.Field{{Label: "Query"}, {Label: "State", Value: "open"}}, func(v []string) intent { return next(forge.ListOptions{Query: v[0], State: v[1]}) })
}

func (m Model) readPR(req forge.PRRequest) (Model, tea.Cmd) {
	return operation(m, "Pull requests", func(ctx context.Context, b Backend) (forge.PRResult, error) { return b.PullRequest(ctx, req) }, func(m Model, r forge.PRResult) (Model, tea.Cmd) {
		if req.Action == "diff" {
			if req.Verdict == "comment" && (r.PR.HeadSHA == "" || r.PR.HeadSHA != req.ExpectedHeadSHA) {
				return m, m.setToast(toastError, "The reviewed head changed, reopen the PR")
			}
			src := diffSource{
				kind:   diffPR,
				pr:     cmp.Or(r.PR.URL, req.PR),
				sha:    r.PR.HeadSHA,
				public: req.Verdict == "comment",
				target: req.Target,
			}
			m = m.closeDialogs()
			m.diff = &diffScreen{source: src, view: diffview.New(m.palette)}
			m.bumpDomain(domainDiff)
			m.recalculateLayout()
			return m.applyDiff(diffLoadedMsg{threadID: m.activeThreadID, source: src, diff: &checkpoint.DiffResult{Patch: r.PR.DiffPatch}})
		}
		var items []dialog.Item[intent]
		if r.Next != nil {
			next := req
			next.Cursor = *r.Next
			items = append(items, option("Next page", func(m Model) (Model, tea.Cmd) { return m.readPR(next) }))
		}
		if r.PR != nil && req.Action == "show" {
			return m.prActions(req, *r.PR, items)
		}
		if req.Action == "search" || req.Action == "linked" {
			add := func(url, title string, number int) {
				item := option(forge.PullRequestRef(url, number)+" "+title, func(m Model) (Model, tea.Cmd) {
					return m.readPR(forge.PRRequest{Target: req.Target, Action: "show", PR: url})
				})
				item.Description = url
				items = append(items, item)
			}
			for _, p := range r.Items {
				add(p.URL, p.Title, p.Number)
			}
			for _, p := range r.Linked {
				add(p.URL, p.Title, p.Number)
			}
			var note string
			for _, chain := range r.Chains {
				note += fmt.Sprintf("%s stack %v\n", chain.Repository, chain.Numbers)
			}
			if r.Truncated && r.Next == nil {
				note += "Narrow the search to see more results"
			}
			title := "Search results"
			if req.Action == "linked" {
				title = "Linked pull requests"
			}
			return m.menuWithEmpty(title, note, "No pull requests found", items)
		}
		if req.Action == "checks" {
			for _, check := range r.PR.CheckRuns {
				item := option(check.Name, func(m Model) (Model, tea.Cmd) {
					logs := req
					logs.Action, logs.Check = "logs", check.Name
					return m.readPR(logs)
				})
				item.Hint = cmp.Or(check.Conclusion, check.Status)
				items = append(items, item)
			}
			return m.menuWithEmpty("Checks · select to read logs", req.PR, "No checks reported", items)
		}
		if req.Action == "logs" {
			var text strings.Builder
			for _, log := range r.Logs {
				fmt.Fprintln(&text, log.Name)
				if log.Log != nil {
					fmt.Fprintln(&text, *log.Log)
				}
				if log.Detail != nil {
					fmt.Fprintln(&text, *log.Detail)
				}
				if log.Truncated {
					fmt.Fprintln(&text, "Log truncated")
				}
			}
			return m.details("Check logs", cmp.Or(text.String(), "No logs found")), nil
		}
		return m.details(req.Action+" "+req.PR, formatPRResult(req, r)), nil
	}, nil)
}

func (m Model) prActions(base forge.PRRequest, pr forge.PullRequestReadResult, items []dialog.Item[intent]) (Model, tea.Cmd) {
	req := func(action string) forge.PRRequest {
		return forge.PRRequest{Action: action, Target: base.Target, PR: pr.URL, ExpectedHeadSHA: pr.HeadSHA}
	}
	details := option("Details, comments and reviews", func(m Model) (Model, tea.Cmd) { return m.details(pr.Title, formatPRDetails(pr)), nil })
	details.Category = "Inspect"
	details.Description = "Read full PR metadata, comments and reviews"
	items = append(items, details)

	inspectActions := []struct{ name, description string }{
		{"diff", "Open pull request diff in the diff viewer"},
		{"public review draft", "Inspect diff and draft a public PR review"},
		{"checks", "List CI checks and inspect job logs"},
		{"logs", "Read logs from check runs"},
		{"guide", "Generate a review guide for this PR"},
	}
	for _, spec := range inspectActions {
		action := spec.name
		item := option(action, func(m Model) (Model, tea.Cmd) {
			in := req(action)
			if action == "public review draft" {
				in.Action, in.Verdict = "diff", "comment"
			}
			return m.readPR(in)
		})
		item.Category = "Inspect"
		item.Description = spec.description
		items = append(items, item)
	}

	checkoutItem := option("checkout worktree", func(m Model) (Model, tea.Cmd) {
		return m.runPRCheckout(forge.PRCheckoutRequest{Target: base.Target, PR: pr.URL})
	})
	checkoutItem.Category = "Actions"
	checkoutItem.Description = "Check out or refresh this PR in a dedicated thread worktree"
	items = append(items, checkoutItem)

	writeActions := []struct{ name, action, description string }{
		{"comment", "comment", "Post a top-level comment on the PR"},
		{"update", "update", "Edit title, state, reviewers or labels"},
		{"review", "review", "Submit a comment, approval or change request"},
		{"merge", "merge", "Merge or enable auto-merge for this PR"},
		{"merge stack", "merge-stack", "Merge this PR and every open layer below it"},
		{"rebase stack", "rebase-stack", "Rebase remote stack branches bottom-to-top in a detached worktree"},
		{"rerun", "rerun", "Rerun failed or selected CI checks"},
		{"generate", "generate", "Generate PR title and description"},
		{"link", "link", "Link this PR to the current thread"},
		{"unlink", "unlink", "Unlink this PR from the current thread"},
		{"watch", "watch", "Watch PR until checks finish or it merges"},
		{"unwatch", "unwatch", "Stop watching this PR"},
	}
	for _, spec := range writeActions {
		action := spec.action
		item := option(spec.name, func(m Model) (Model, tea.Cmd) {
			in := req(action)
			if action == "update" {
				in.Title, in.Body = &pr.Title, &pr.Body
			}
			return m.editPR(in)
		})
		item.Category = "Actions"
		item.Description = spec.description
		items = append(items, item)
	}

	for _, thread := range pr.ReviewThreads {
		label, fallback := "resolve", "Resolve this review thread"
		if thread.IsResolved {
			label, fallback = "unresolve", "Reopen this review thread"
		}
		location := prThreadLocation(thread)
		for _, spec := range []struct{ action, fallback string }{
			{"comment", "Reply to this review thread"},
			{label, fallback},
		} {
			in := req(spec.action)
			in.ReviewThread = thread.ID
			item := option(spec.action+" · "+location, func(m Model) (Model, tea.Cmd) { return m.editPR(in) })
			item.Category = "Review threads"
			if len(thread.Comments) > 0 {
				item.Description = oneLine(thread.Comments[0].Body)
			} else {
				item.Description = spec.fallback
			}
			items = append(items, item)
		}
	}
	note := pr.URL
	var meta []string
	if pr.State != "" {
		state := string(pr.State)
		if pr.IsDraft {
			state += " (draft)"
		}
		meta = append(meta, state)
	}
	if pr.HeadBranch != "" && pr.BaseBranch != "" {
		meta = append(meta, pr.HeadBranch+" -> "+pr.BaseBranch)
	}
	if len(meta) > 0 {
		if note != "" {
			note += "\n"
		}
		note += strings.Join(meta, " · ")
	}
	return m.menu(forge.PullRequestRef(pr.URL, pr.Number)+" "+pr.Title, note, items)
}

func textValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (m Model) editPR(req forge.PRRequest) (Model, tea.Cmd) {
	body := func(in forge.PRRequest) (Model, tea.Cmd) {
		return m.editBody(in.Action+" · "+cmp.Or(in.PR, m.activeWorkspaceDir()), textValue(in.Body), func(body string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := in
				next.Body = &body
				return m.confirmPR(next)
			}
		})
	}
	switch req.Action {
	case "comment":
		return body(req)
	case "create", "update":
		fields := []dialog.Field{{Label: "Title", Value: textValue(req.Title), Required: true}}
		if req.Action == "create" {
			fields = append(fields, dialog.Field{Label: "Head branch", Value: req.Head}, dialog.Field{Label: "Base branch", Value: req.Base}, dialog.Field{Label: "Draft", Value: yesNo(req.Draft), Choices: []string{"no", "yes"}, Required: true})
		} else {
			fields = append(fields, dialog.Field{Label: "State", Value: req.State, Choices: []string{"open", "closed"}}, dialog.Field{Label: "Ready or draft", Value: readyLabel(req.Ready), Choices: []string{"ready", "draft"}}, dialog.Field{Label: "Request reviewers", Value: strings.Join(req.Reviewers, ",")}, dialog.Field{Label: "Remove labels", Value: strings.Join(req.RemoveLabels, ",")})
		}
		fields = append(fields, dialog.Field{Label: "Add labels", Value: strings.Join(req.Labels, ",")})
		return m.form(req.Action+" pull request", fields, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				next.Title = &v[0]
				if req.Action == "create" {
					next.Head, next.Base, next.Draft = v[1], v[2], v[3] == "yes"
				} else {
					next.State = v[1]
					next.Ready = nil
					if v[2] != "" {
						next.Ready = new(v[2] == "ready")
					}
					next.Reviewers, next.RemoveLabels = csv(v[3]), csv(v[4])
				}
				next.Labels = csv(v[len(v)-1])
				return body(next)
			}
		})
	case "review":
		var items []dialog.Item[intent]
		for _, verdict := range []string{"comment", "approve", "request_changes"} {
			next := req
			next.Verdict = verdict
			items = append(items, option(verdict, func(m Model) (Model, tea.Cmd) {
				if verdict == "approve" {
					return m.confirmPR(next)
				}
				return body(next)
			}))
		}
		return m.menu("Review", req.PR, items)
	case "merge", "merge-stack", "watch", "rerun":
		fields := []dialog.Field{{Label: "Check name (blank for all)", Value: req.Check}}
		if req.Action == "merge" || req.Action == "merge-stack" {
			fields = []dialog.Field{{Label: "Method", Value: req.Method}, {Label: "Auto merge", Value: yesNo(req.Auto), Choices: []string{"no", "yes"}, Required: true}}
		}
		if req.Action == "watch" {
			fields = []dialog.Field{{Label: "Wait until", Value: cmp.Or(string(req.Until), "checks"), Choices: []string{"checks", "merged"}, Required: true}}
		}
		return m.form(req.Action+" "+req.PR, fields, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				switch req.Action {
				case "merge", "merge-stack":
					next.Method, next.Auto = v[0], v[1] == "yes"
				case "watch":
					if v[0] == "merged" {
						next.Until = "merged"
					} else {
						next.Until = "checks"
					}
				default:
					next.Check = v[0]
				}
				return m.confirmPR(next)
			}
		})
	}
	return m.confirmPR(req)
}

func csv(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

func (m Model) confirmPR(req forge.PRRequest) (Model, tea.Cmd) {
	title := strings.TrimSpace(req.Action + " " + req.Verdict)
	var lines []string
	if where := strings.TrimSpace(cmp.Or(req.PR, m.activeWorkspaceDir())); where != "" {
		lines = append(lines, where)
	}
	if req.Action == "create" {
		lines = append(lines, fmt.Sprintf("%s from %s into %s", textValue(req.Title), cmp.Or(req.Head, "current branch"), cmp.Or(req.Base, "default branch")))
	}
	if (req.Action == "merge" || req.Action == "merge-stack") && req.Method != "" {
		lines = append(lines, "Method: "+req.Method)
	}
	if req.Action == "merge-stack" && req.Auto {
		lines = append(lines, "Auto merge: yes")
	}
	if req.Action == "rebase-stack" {
		lines = append(lines, "Rebases remote stack branches in a detached worktree\nPushes updated refs with --force-with-lease")
	}
	if req.Action == "rerun" && req.Check != "" {
		lines = append(lines, "Check: "+req.Check)
	}
	if req.ReviewThread != "" {
		lines = append(lines, "Target: review thread")
	}
	if len(req.Comments) > 0 {
		title = "publish " + pluralize(len(req.Comments), "comment")
	}
	target := strings.Join(lines, "\n")
	return m.confirm(title, target, func(m Model) (Model, tea.Cmd) {
		return startOperationWithSpec(m, operationSpec[forge.PRResult]{
			title:      title,
			submitting: true,
			run:        func(ctx context.Context, b Backend) (forge.PRResult, error) { return b.PullRequest(ctx, req) },
			onSuccessState: func(m Model, _ forge.PRResult, _ bool) (Model, tea.Cmd) {
				if len(req.Comments) > 0 {
					m = m.clearReviewFeedback(req.PR, req.ExpectedHeadSHA)
				}
				return m, nil
			},
			onSuccessUI: func(m Model, r forge.PRResult) (Model, tea.Cmd) {
				if len(req.Comments) > 0 {
					m = m.closeDiff()
				}
				return m.details(title, formatPRResult(req, r)), nil
			},
			onFailureState: func(m Model, r forge.PRResult, _ error) (Model, tea.Cmd) {
				if len(req.Comments) > 0 {
					m = m.trimReviewFeedback(req.PR, req.ExpectedHeadSHA, r.PublishedComments)
				}
				return m, nil
			},
			onFailureUI: func(m Model, r forge.PRResult, err error) (Model, tea.Cmd) {
				if len(req.Comments) > 0 {
					return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m, nil })
				}
				if r.PublishedBody {
					vote := req
					vote.Body = nil
					return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.confirmPR(vote) })
				}
				if len(r.StackSteps) > 0 {
					formatted := formatError(err)
					body := formatPRResult(req, r) + "\n\nError: " + formatted
					m = m.details(title, body)
					toastCmd := m.setToast(toastError, formatted)
					return m, toastCmd
				}
				return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editPR(req) })
			},
			onFailureRecover: func(_ Model, r forge.PRResult, err error) *recoveryItem {
				errText := formatError(err)
				if len(req.Comments) > 0 {
					remaining := req
					if r.PublishedComments < len(req.Comments) {
						remaining.Comments = slices.Clone(req.Comments[r.PublishedComments:])
					} else {
						remaining.Comments = nil
					}
					detail := errText
					if r.PublishedComments > 0 {
						detail = fmt.Sprintf("Published %s before failing.\n\n%s", pluralize(r.PublishedComments, "comment"), errText)
					}
					item := &recoveryItem{
						kind:        recoveryKindOperation,
						title:       title,
						target:      cmp.Or(req.PR, target),
						errText:     errText,
						detail:      detail,
						actionLabel: "inspect",
					}
					if len(remaining.Comments) > 0 {
						item.actionLabel = "retry"
						item.restore = func(m Model) (Model, tea.Cmd) { return m.confirmPR(remaining) }
						item.retry = func(m Model) (Model, tea.Cmd) { return m.confirmPR(remaining) }
					}
					return item
				}
				if r.PublishedBody {
					vote := req
					vote.Body = nil
					return &recoveryItem{
						kind:        recoveryKindOperation,
						title:       title,
						target:      cmp.Or(req.PR, target),
						errText:     errText,
						detail:      "PR review body was already published.\n\n" + errText,
						actionLabel: "retry",
						restore:     func(m Model) (Model, tea.Cmd) { return m.confirmPR(vote) },
						retry:       func(m Model) (Model, tea.Cmd) { return m.confirmPR(vote) },
					}
				}
				if len(r.StackSteps) > 0 {
					body := formatPRResult(req, r) + "\n\nError: " + errText
					return &recoveryItem{
						kind:        recoveryKindOperation,
						title:       title,
						target:      cmp.Or(req.PR, target),
						errText:     errText,
						detail:      body,
						actionLabel: "inspect",
						restore:     func(m Model) (Model, tea.Cmd) { return m.details(title, body), nil },
					}
				}
				detailLines := []string{errText}
				if text := strings.TrimSpace(textValue(req.Title)); text != "" {
					detailLines = append(detailLines, "", "Title: "+text)
				}
				if text := strings.TrimSpace(textValue(req.Body)); text != "" {
					detailLines = append(detailLines, "", text)
				}
				return &recoveryItem{
					kind:        recoveryKindOperation,
					title:       title,
					target:      cmp.Or(req.PR, textValue(req.Title), target),
					errText:     errText,
					detail:      strings.Join(detailLines, "\n"),
					actionLabel: "restore",
					restore:     func(m Model) (Model, tea.Cmd) { return m.editPR(req) },
					retry:       func(m Model) (Model, tea.Cmd) { return m.confirmPR(req) },
				}
			},
		})
	})
}

func readyLabel(ready *bool) string {
	if ready == nil {
		return ""
	}
	if *ready {
		return "ready"
	}
	return "draft"
}

func stackedGitActionLabel(action forge.StackedGitAction) string {
	switch cmp.Or(action, forge.StackedActionCommitPushPR) {
	case forge.StackedActionCommitPushPR:
		return "Commit, push, and open PR"
	case forge.StackedActionCommitPush:
		return "Commit and push"
	case forge.StackedActionCommit:
		return "Commit only"
	default:
		return string(action)
	}
}

func isProtectedBaseBranchName(branch, baseBranch string) bool {
	if branch == "" {
		return false
	}
	base := strings.TrimPrefix(strings.TrimSpace(baseBranch), "origin/")
	if base != "" && branch == base {
		return true
	}
	return branch == "main" || branch == "master"
}

func (m Model) stackedGitForm(target domain.WorkspaceTarget) (Model, tea.Cmd) {
	specs := []struct {
		action      forge.StackedGitAction
		description string
	}{
		{forge.StackedActionCommitPushPR, "Stage all changes, commit, push, and open or reuse a PR"},
		{forge.StackedActionCommitPush, "Stage all changes, commit, and push the branch"},
		{forge.StackedActionCommit, "Stage all changes and create a local commit"},
	}
	items := make([]dialog.Item[intent], 0, len(specs))
	for _, spec := range specs {
		action := spec.action
		item := option(stackedGitActionLabel(action), func(m Model) (Model, tea.Cmd) {
			return m.stackedGitFormForAction(forge.StackedGitRequest{
				Target:     target,
				Action:     action,
				AutoBranch: true,
			})
		})
		item.Description = spec.description
		items = append(items, item)
	}
	return m.menu("Stacked Git action", m.activeWorkspaceDir(), items)
}

func (m Model) stackedGitFormForAction(req forge.StackedGitRequest) (Model, tea.Cmd) {
	action := cmp.Or(req.Action, forge.StackedActionCommitPushPR)
	req.Action = action
	title := "Stacked Git · " + stackedGitActionLabel(action)
	if action == forge.StackedActionCommitPushPR {
		fields := []dialog.Field{
			{Label: "Auto-branch", Value: yesNo(req.AutoBranch), Choices: []string{"yes", "no"}, Required: true},
			{Label: "Branch", Value: req.Branch},
			{Label: "Base branch", Value: req.Base},
			{Label: "Commit message", Value: req.CommitMessage},
			{Label: "PR title", Value: req.PRTitle},
			{Label: "Draft", Value: yesNo(req.Draft), Choices: []string{"no", "yes"}, Required: true},
		}
		return m.form(title, fields, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				next.AutoBranch = v[0] == "yes"
				next.Branch = strings.TrimSpace(v[1])
				next.Base = strings.TrimSpace(v[2])
				next.CommitMessage = strings.TrimSpace(v[3])
				next.PRTitle = strings.TrimSpace(v[4])
				next.Draft = v[5] == "yes"
				return m.confirmStackedGit(next)
			}
		})
	}
	fields := []dialog.Field{
		{Label: "Auto-branch", Value: yesNo(req.AutoBranch), Choices: []string{"yes", "no"}, Required: true},
		{Label: "Branch", Value: req.Branch},
		{Label: "Commit message", Value: req.CommitMessage},
	}
	return m.form(title, fields, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			next := req
			next.AutoBranch = v[0] == "yes"
			next.Branch = strings.TrimSpace(v[1])
			next.CommitMessage = strings.TrimSpace(v[2])
			next.Base = ""
			next.PRTitle = ""
			next.Draft = false
			return m.confirmStackedGit(next)
		}
	})
}

func (m Model) confirmStackedGit(req forge.StackedGitRequest) (Model, tea.Cmd) {
	action := cmp.Or(req.Action, forge.StackedActionCommitPushPR)
	req.Action = action
	lines := []string{}
	if where := strings.TrimSpace(m.activeWorkspaceDir()); where != "" {
		lines = append(lines, where)
	}
	lines = append(lines, "Action: "+stackedGitActionLabel(action))

	status := m.git.status
	var currentBranch, baseBranch string
	var detached bool
	if status != nil {
		currentBranch = status.Branch
		baseBranch = status.BaseBranch
		detached = status.DetachedHEAD
	}
	onBaseBranch := !detached && isProtectedBaseBranchName(currentBranch, cmp.Or(req.Base, baseBranch))

	if req.Branch != "" {
		lines = append(lines, "Branch: "+req.Branch)
	} else if action == forge.StackedActionCommitPushPR && (detached || onBaseBranch) {
		switch {
		case detached && !req.AutoBranch:
			lines = append(lines, "Branch: will auto-create a new branch (HEAD is detached; required for opening a PR even with Auto-branch: no)")
		case onBaseBranch && !req.AutoBranch:
			lines = append(lines, fmt.Sprintf("Branch: will auto-create a new branch from %s (required for opening a PR even with Auto-branch: no)", currentBranch))
		case detached:
			lines = append(lines, "Branch: will auto-create a new branch (HEAD is detached)")
		default:
			lines = append(lines, fmt.Sprintf("Branch: will auto-create a new branch from %s", currentBranch))
		}
	} else if req.AutoBranch {
		lines = append(lines, "Branch: auto-create if on base branch")
	} else if currentBranch != "" {
		lines = append(lines, "Branch: "+currentBranch)
	}

	if req.Base != "" {
		lines = append(lines, "Base: "+req.Base)
	}
	if req.CommitMessage != "" {
		lines = append(lines, "Commit message: "+req.CommitMessage)
	}
	if req.PRTitle != "" {
		lines = append(lines, "PR title: "+req.PRTitle)
	}
	if req.Draft {
		lines = append(lines, "Draft: yes")
	}
	if status != nil {
		if status.UncommittedFiles > 0 {
			lines = append(lines, fmt.Sprintf("Staging: %s will be staged via git add -A", pluralize(status.UncommittedFiles, "uncommitted file")))
		} else {
			lines = append(lines, "Staging: 0 uncommitted files (git add -A stages all workspace changes)")
		}
	} else {
		lines = append(lines, "Staging: all workspace changes will be staged via git add -A")
	}

	return m.confirm("Run stacked Git action", strings.Join(lines, "\n"), func(m Model) (Model, tea.Cmd) {
		return m.runStackedGit(req)
	})
}

func (m Model) runStackedGit(req forge.StackedGitRequest) (Model, tea.Cmd) {
	action := cmp.Or(req.Action, forge.StackedActionCommitPushPR)
	req.Action = action
	title := "Stacked Git · " + stackedGitActionLabel(action)
	targetLabel := strings.TrimSpace(m.activeWorkspaceDir())
	return startOperationWithSpec(m, operationSpec[forge.StackedGitResult]{
		title:      title,
		submitting: true,
		run: func(ctx context.Context, b Backend) (forge.StackedGitResult, error) {
			return b.RunStackedGitAction(ctx, req)
		},
		onSuccessUI: func(m Model, r forge.StackedGitResult) (Model, tea.Cmd) {
			return m.details(title, formatStackedGitResult(r)), nil
		},
		onFailureUI: func(m Model, r forge.StackedGitResult, err error) (Model, tea.Cmd) {
			if errors.Is(err, forge.ErrPushHooksApprovalRequired) || len(r.UnapprovedHooks) > 0 {
				var lines []string
				lines = append(lines, fmt.Sprintf("Pushing branch %s will run local Git hooks:", cmp.Or(r.Branch, "current branch")))
				for _, hook := range r.UnapprovedHooks {
					lines = append(lines, "- "+hook.Describe())
				}
				lines = append(lines, "", "Confirm to approve local push hooks and retry.")
				approved := req
				approved.AllowPushHooks = true
				return m.confirm("Approve local push hooks", strings.Join(lines, "\n"), func(m Model) (Model, tea.Cmd) {
					return m.runStackedGit(approved)
				})
			}
			if len(r.Phases) > 0 {
				formatted := formatError(err)
				body := formatStackedGitResult(r) + "\n\nError: " + formatted
				m = m.details(title, body)
				toastCmd := m.setToast(toastError, formatted)
				return m, toastCmd
			}
			return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.stackedGitFormForAction(req) })
		},
		onFailureRecover: func(_ Model, r forge.StackedGitResult, err error) *recoveryItem {
			errText := formatError(err)
			if errors.Is(err, forge.ErrPushHooksApprovalRequired) || len(r.UnapprovedHooks) > 0 {
				approved := req
				approved.AllowPushHooks = true
				return &recoveryItem{
					kind:        recoveryKindOperation,
					title:       title,
					target:      cmp.Or(r.Branch, req.Branch, targetLabel),
					errText:     errText,
					detail:      errText,
					actionLabel: "retry",
					restore:     func(m Model) (Model, tea.Cmd) { return m.confirmStackedGit(approved) },
					retry:       func(m Model) (Model, tea.Cmd) { return m.runStackedGit(approved) },
				}
			}
			if len(r.Phases) > 0 {
				body := formatStackedGitResult(r) + "\n\nError: " + errText
				return &recoveryItem{
					kind:        recoveryKindOperation,
					title:       title,
					target:      cmp.Or(r.Branch, req.Branch, targetLabel),
					errText:     errText,
					detail:      body,
					actionLabel: "inspect",
					restore:     func(m Model) (Model, tea.Cmd) { return m.details(title, body), nil },
				}
			}
			detailLines := []string{errText}
			if req.Branch != "" {
				detailLines = append(detailLines, "", "Branch: "+req.Branch)
			}
			if req.CommitMessage != "" {
				detailLines = append(detailLines, "", "Commit message: "+req.CommitMessage)
			}
			if req.PRTitle != "" {
				detailLines = append(detailLines, "", "PR title: "+req.PRTitle)
			}
			return &recoveryItem{
				kind:        recoveryKindOperation,
				title:       title,
				target:      cmp.Or(req.Branch, req.PRTitle, targetLabel),
				errText:     errText,
				detail:      strings.Join(detailLines, "\n"),
				actionLabel: "restore",
				restore:     func(m Model) (Model, tea.Cmd) { return m.stackedGitFormForAction(req) },
				retry:       func(m Model) (Model, tea.Cmd) { return m.confirmStackedGit(req) },
			}
		},
	})
}

func (m Model) checkoutPRForm(req forge.PRCheckoutRequest) (Model, tea.Cmd) {
	fields := []dialog.Field{
		{Label: "Number or URL", Value: req.PR, Required: true},
		{Label: "Branch", Value: req.Branch},
		{Label: "Thread title", Value: req.Title},
	}
	return m.form("Check out pull request", fields, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			next := req
			next.PR = strings.TrimSpace(v[0])
			next.Branch = strings.TrimSpace(v[1])
			next.Title = strings.TrimSpace(v[2])
			next.Source = domain.CreationSourceTUI
			next.ForceSync = false
			return m.runPRCheckout(next)
		}
	})
}

func (m Model) confirmPRForceSync(req forge.PRCheckoutRequest, err error) (Model, tea.Cmd) {
	forced := req
	forced.ForceSync = true
	lines := []string{
		formatError(err),
		"",
		"Force-sync will reset the clean PR worktree to the fetched remote head and discard local-only commits.",
	}
	c := dialog.NewConfirm(m.palette, "Force-sync PR worktree", ui.SanitizeText(strings.Join(lines, "\n")), dialog.Large, []dialog.ConfirmOption[intent]{
		{
			Label:  "Cancel",
			Intent: func(m Model) (Model, tea.Cmd) { return m, nil },
		},
		{
			Label:       "Force-sync worktree",
			Destructive: true,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.runPRCheckout(forced) },
		},
	})
	return m.pushDialog(c), nil
}

func (m Model) runPRCheckout(req forge.PRCheckoutRequest) (Model, tea.Cmd) {
	if req.Source == "" {
		req.Source = domain.CreationSourceTUI
	}
	title := "Check out PR · " + req.PR
	targetLabel := strings.TrimSpace(m.activeWorkspaceDir())
	return startOperationWithSpec(m, operationSpec[forge.PRCheckoutResult]{
		title:      title,
		submitting: true,
		run: func(ctx context.Context, b Backend) (forge.PRCheckoutResult, error) {
			return b.CheckoutPullRequest(ctx, req)
		},
		onSuccessUI: func(m Model, r forge.PRCheckoutResult) (Model, tea.Cmd) {
			if r.ThreadID == "" {
				return m.details(title, formatPRCheckoutResult(r)), nil
			}
			c := dialog.NewConfirm(m.palette, ui.Sanitize(title), ui.SanitizeText(formatPRCheckoutResult(r)), dialog.Large, []dialog.ConfirmOption[intent]{
				{
					Label: "Open PR thread",
					Intent: func(m Model) (Model, tea.Cmd) {
						m = m.closeDialogs()
						return m.selectThread(r.ThreadID)
					},
				},
				{
					Label:  "Stay here",
					Intent: func(m Model) (Model, tea.Cmd) { return m, nil },
				},
			})
			return m.pushDialog(c), nil
		},
		onFailureUI: func(m Model, _ forge.PRCheckoutResult, err error) (Model, tea.Cmd) {
			if errors.Is(err, forge.ErrPRForceSyncRequired) {
				return m.confirmPRForceSync(req, err)
			}
			return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.checkoutPRForm(req) })
		},
		onFailureRecover: func(_ Model, _ forge.PRCheckoutResult, err error) *recoveryItem {
			errText := formatError(err)
			if errors.Is(err, forge.ErrPRForceSyncRequired) {
				return &recoveryItem{
					kind:        recoveryKindOperation,
					title:       title,
					target:      cmp.Or(req.PR, req.Branch, targetLabel),
					errText:     errText,
					detail:      errText,
					actionLabel: "restore",
					restore:     func(m Model) (Model, tea.Cmd) { return m.checkoutPRForm(req) },
					retry:       func(m Model) (Model, tea.Cmd) { return m.confirmPRForceSync(req, err) },
				}
			}
			detailLines := []string{errText}
			if req.Branch != "" {
				detailLines = append(detailLines, "", "Branch: "+req.Branch)
			}
			if req.Title != "" {
				detailLines = append(detailLines, "", "Title: "+req.Title)
			}
			return &recoveryItem{
				kind:        recoveryKindOperation,
				title:       title,
				target:      cmp.Or(req.PR, req.Branch, targetLabel),
				errText:     errText,
				detail:      strings.Join(detailLines, "\n"),
				actionLabel: "restore",
				restore:     func(m Model) (Model, tea.Cmd) { return m.checkoutPRForm(req) },
				retry:       func(m Model) (Model, tea.Cmd) { return m.runPRCheckout(req) },
			}
		},
	})
}
