package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/textgen"
)

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (a *App) PullRequest(ctx context.Context, in forge.PRRequest) (forge.PRResult, error) {
	w, err := a.workspace(ctx, in.Target)
	if err != nil {
		return forge.PRResult{}, err
	}
	client, tid := a.forgeClient, w.thread.ID
	switch in.Action {
	case "linked", "link", "unlink", "watch", "unwatch":
		if tid == "" {
			return forge.PRResult{}, fmt.Errorf("%s requires a thread", in.Action)
		}
	case "search":
		prs, next, more, err := forge.Page(in.Cursor, in.Limit, func(n int) ([]forge.PullRequestSummary, error) {
			return client.ListPRs(ctx, w.dir, in.State, in.Query, n)
		})
		return forge.PRResult{Items: prs, Next: next, Truncated: more}, err
	case "create":
		title := value(in.Title)
		body := value(in.Body)
		if in.Generate && (strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "") {
			generated, genErr := a.generatePRCopyForWorkspace(ctx, w, in.Base, in.Head)
			if genErr != nil {
				return forge.PRResult{}, genErr
			}
			if strings.TrimSpace(title) == "" {
				title = generated.Title
			}
			if strings.TrimSpace(body) == "" {
				body = generated.Body
			}
		}
		if strings.TrimSpace(title) == "" {
			return forge.PRResult{}, fmt.Errorf("provide a PR title")
		}
		pr, created, err := client.CreatePR(ctx, forge.CreatePRInput{Cwd: w.dir, Head: in.Head, Base: in.Base, Title: title, Body: body, Draft: in.Draft, Labels: in.Labels})
		if created && tid != "" {
			if _, fail := forge.LinkPR(ctx, a.store, tid, pr.PullRequestIdentity, domain.PRLinkCreated); fail != nil {
				err = errors.Join(err, fmt.Errorf("link failed: %w", fail))
			}
		}
		if created && err != nil {
			return forge.PRResult{}, fmt.Errorf("created %s but follow-up failed: %w", pr.URL, err)
		}
		if created {
			return forge.PRResult{URL: pr.URL, Outcome: "created"}, nil
		}
		return forge.PRResult{URL: pr.URL, Outcome: "existing"}, err
	}
	if in.Action == "linked" {
		prs, err := a.store.ThreadLinks().ListPullRequests(ctx, tid)
		return forge.PRResult{Linked: prs, Chains: forge.Chains(prs)}, err
	}
	if in.Action == "review" && in.Verdict == "approve" || in.Action == "merge" || in.Action == "merge-stack" || in.Action == "rebase-stack" || len(in.Comments) > 0 {
		if strings.TrimSpace(in.ExpectedHeadSHA) == "" {
			return forge.PRResult{}, fmt.Errorf("supply --head-sha from the reviewed pull request")
		}
	}
	id, err := a.prIdentity(ctx, w, in.PR)
	if err != nil {
		return forge.PRResult{}, err
	}
	result := forge.PRResult{URL: id.URL, Outcome: in.Action}
	switch in.Action {
	case "show", "checks", "diff":
		include := in.Include
		if in.Action == "diff" {
			include = []string{"diff"}
		} else if in.Action == "show" && len(include) == 0 {
			include = []string{"body", "comments", "threads"}
		}
		pr, err := client.ReadPR(ctx, w.dir, id, include)
		if err != nil {
			return forge.PRResult{}, err
		}
		start := max(0, in.Cursor)
		count := max(len(pr.Comments), len(pr.ReviewThreads), len(pr.CheckRuns))
		size := in.Limit
		if size <= 0 {
			size = 30
		}
		end := min(count, min(start, count)+min(size, 100))
		if end < count {
			result.Next = &end
		}
		pr.Comments = pr.Comments[min(start, len(pr.Comments)):min(end, len(pr.Comments))]
		pr.ReviewThreads = pr.ReviewThreads[min(start, len(pr.ReviewThreads)):min(end, len(pr.ReviewThreads))]
		pr.CheckRuns = pr.CheckRuns[min(start, len(pr.CheckRuns)):min(end, len(pr.CheckRuns))]
		result.PR = &pr
	case "update":
		if in.State != "" && in.State != "open" && in.State != "closed" {
			return result, fmt.Errorf("PR state must be open or closed")
		}
		var base *string
		if strings.TrimSpace(in.Base) != "" {
			trimmed := strings.TrimSpace(in.Base)
			base = &trimmed
		}
		if in.Title == nil && in.Body == nil && base == nil && in.Ready == nil && in.State == "" && len(in.Labels)+len(in.Reviewers)+len(in.RemoveLabels) == 0 {
			return result, fmt.Errorf("specify a pull request change")
		}
		_, err = client.UpdatePR(ctx, forge.UpdatePRInput{Cwd: w.dir, Target: id, Title: in.Title, Body: in.Body, Base: base, State: in.State, Ready: in.Ready, AddLabels: in.Labels, RemoveLabels: in.RemoveLabels, RequestReviewers: in.Reviewers})
	case "comment", "resolve", "unresolve":
		var resolve *bool
		if in.Action != "comment" {
			if in.ReviewThread == "" {
				return result, fmt.Errorf("specify a review thread ID")
			}
			resolve = new(in.Action == "resolve")
		} else if strings.TrimSpace(value(in.Body)) == "" {
			return result, fmt.Errorf("comment body is required")
		}
		replied, _, fail := client.RespondPR(ctx, w.dir, id, in.ReviewThread, value(in.Body), resolve)
		if replied && fail != nil {
			return result, fmt.Errorf("posted comment but resolution failed: %w", fail)
		}
		err = fail
	case "review", "merge":
		if in.Action == "review" && in.Verdict == "comment" && strings.TrimSpace(value(in.Body)) == "" && len(in.Comments) == 0 {
			return result, fmt.Errorf("provide review text or inline comments")
		}
		if in.ExpectedHeadSHA != "" {
			current, fail := client.ReadPR(ctx, w.dir, id, nil)
			if fail != nil {
				return result, fail
			}
			if current.HeadSHA != in.ExpectedHeadSHA {
				return result, fmt.Errorf("reviewed head %s is stale, current head is %s", in.ExpectedHeadSHA, current.HeadSHA)
			}
		}
		if in.Action == "review" {
			if !slices.Contains([]string{"comment", "approve", "request_changes"}, in.Verdict) {
				return result, fmt.Errorf("choose approve, request_changes or comment")
			}
			_, err = client.ReviewPR(ctx, forge.ReviewPRInput{Cwd: w.dir, Target: id, Verdict: in.Verdict, ExpectedHeadSHA: in.ExpectedHeadSHA, Body: value(in.Body), Comments: in.Comments})
			var partial *forge.PartialReviewError
			if errors.As(err, &partial) {
				result.Outcome = "partial"
				result.PublishedComments, result.PublishedBody = partial.PublishedComments, partial.PublishedBody
			}
		} else {
			_, state, fail := client.MergePR(ctx, forge.MergePRInput{Cwd: w.dir, Target: id, Method: in.Method, Auto: in.Auto, ExpectedHeadSHA: in.ExpectedHeadSHA})
			if state != nil {
				result.Outcome = string(*state)
			}
			err = fail
		}
	case "merge-stack":
		var linked []domain.ThreadLinkedPullRequest
		if tid != "" {
			linked, _ = a.store.ThreadLinks().ListPullRequests(ctx, tid)
		}
		stackRes, fail := forge.MergeStack(ctx, client, forge.MergeStackInput{
			Cwd:             w.dir,
			Target:          id,
			Linked:          linked,
			ExpectedHeadSHA: strings.TrimSpace(in.ExpectedHeadSHA),
			Method:          in.Method,
			Auto:            in.Auto,
		})
		if stackRes.URL != "" {
			result.URL = stackRes.URL
		}
		if stackRes.Outcome != "" {
			result.Outcome = stackRes.Outcome
		}
		result.StackSteps = stackRes.Steps
		err = fail
	case "rebase-stack":
		var linked []domain.ThreadLinkedPullRequest
		if tid != "" {
			linked, _ = a.store.ThreadLinks().ListPullRequests(ctx, tid)
		}
		stackRes, fail := forge.RebaseStack(ctx, client, forge.RebaseStackInput{
			Cwd:             w.dir,
			Target:          id,
			Linked:          linked,
			ExpectedHeadSHA: strings.TrimSpace(in.ExpectedHeadSHA),
		})
		if stackRes.URL != "" {
			result.URL = stackRes.URL
		}
		if stackRes.Outcome != "" {
			result.Outcome = stackRes.Outcome
		}
		result.StackSteps = stackRes.Steps
		err = fail
	case "logs":
		tail := in.Tail
		if tail <= 0 {
			tail = 200
		}
		result.Logs, err = client.CILogs(ctx, w.dir, id, in.Check, min(tail, 2000))
	case "rerun":
		result.Reruns, err = client.CIRerun(ctx, w.dir, id, in.Check)
	case "link":
		already, fail := forge.LinkPR(ctx, a.store, tid, id, domain.PRLinkUser)
		if already {
			result.Outcome = "already linked"
		}
		err = fail
	case "unlink":
		removed, fail := a.store.ThreadLinks().DeletePullRequest(ctx, tid, id.Host, id.Repository, id.Number)
		if !removed {
			result.Outcome = "not linked"
		}
		err = fail
	case "watch":
		if in.Until != "" && in.Until != domain.PullRequestWatchUntilChecks && in.Until != domain.PullRequestWatchUntilMerged {
			return result, fmt.Errorf("watch until checks or merged")
		}
		pr, fail := client.ReadPR(ctx, w.dir, id, nil)
		if fail != nil {
			return result, fail
		}
		if pr.State != domain.PullRequestStateOpen {
			return result, fmt.Errorf("only open PRs can be watched")
		}
		watch, _, fail := forge.WatchPR(ctx, a.store, tid, pr, in.Until, nil)
		result.Linked, err = []domain.ThreadLinkedPullRequest{watch}, fail
	case "unwatch":
		_, err = forge.UnwatchPR(ctx, a.store, tid, id)
	case "guide":
		rec, head, stale, fail := a.prGuides.ReadGuide(ctx, w.dir, id)
		result.Guide, result.Head, result.Stale, err = &rec, head, stale, fail
	case "generate":
		var generate forge.GuideGenerator
		selection := w.thread.ModelSelection
		if tid == "" {
			resolved, fallback, selErr := a.resolveSelectionWithFallback(ctx, &w.project, domain.ModelSelection{})
			if selErr != nil {
				return result, selErr
			}
			selection = resolved
			result.FallbackNotice = fallback.Notice()
		}
		if a.textGen.CanGenerate(selection.InstanceID) {
			generate = func(ctx context.Context, text string) (string, error) {
				return a.textGen.Generate(ctx, textgen.Request{
					Feature:            textgen.FeaturePRGuide,
					Prompt:             text,
					FallbackInstanceID: selection.InstanceID,
					FallbackModel:      selection.Model,
				})
			}
		}
		status, detail := a.prGuides.StartGuide(ctx, w.dir, id, generate)
		if status == "failed" {
			return result, errors.New(detail)
		}
		result.Outcome = status
	default:
		return result, fmt.Errorf("unknown PR operation %q", in.Action)
	}
	return result, err
}

func (a *App) Issue(ctx context.Context, in forge.IssueRequest) (forge.IssueResult, error) {
	w, err := a.workspace(ctx, in.Target)
	if err != nil {
		return forge.IssueResult{}, err
	}
	tid := w.thread.ID
	if in.Action == "link" || in.Action == "unlink" || in.Action == "linked" {
		if tid == "" {
			return forge.IssueResult{}, fmt.Errorf("%s requires a thread", in.Action)
		}
		if in.Action != "link" {
			links, err := a.store.ThreadLinks().ListIssues(ctx, tid)
			if err != nil || in.Action == "linked" {
				return forge.IssueResult{Linked: links}, err
			}
			matches := slices.DeleteFunc(links, func(l domain.ThreadLinkedIssue) bool { return l.Key != in.Issue && l.URL != in.Issue })
			if len(matches) != 1 {
				return forge.IssueResult{}, fmt.Errorf("found %d linked issues, specify a unique URL", len(matches))
			}
			l := matches[0]
			_, err = a.store.ThreadLinks().DeleteIssue(ctx, tid, l.Host, l.Scope, l.Key)
			return forge.IssueResult{Outcome: "unlinked"}, err
		}
	}
	if in.Action == "link" {
		link := forge.IssueLink(in.Issue, "")
		if link.Host != "" {
			return a.linkIssue(ctx, tid, link)
		}
	}
	var gitHost forge.IssueTracker
	if a.forgeClient != nil {
		gitHost = a.forgeClient
	}
	resolver := forge.NewProjectIssueResolver(w.project, gitHost, func(ctx context.Context, cfg domain.IssueTracker) (forge.IssueTracker, error) {
		return a.openTracker(ctx, cfg)
	})
	var item forge.IssueItem
	var tracker forge.IssueTracker
	switch in.Action {
	case "search":
		items, next, more, err := forge.Page(in.Cursor, in.Limit, func(n int) ([]forge.IssueItem, error) {
			return resolver.ListIssues(ctx, w.dir, in.State, in.Query, n, in.Tracker, in.Scope)
		})
		return forge.IssueResult{Items: items, Next: next, Truncated: more}, err
	case "show", "link":
		tracker, err = resolver.ResolveForIssue(ctx, in.Issue, in.Tracker, in.Scope)
		if err != nil {
			return forge.IssueResult{}, err
		}
		item, err = tracker.ReadIssue(ctx, w.dir, in.Issue)
		if err == nil && in.Action == "link" {
			return a.linkIssue(ctx, tid, domain.ThreadLinkedIssue{Key: item.Key, URL: item.URL, Host: item.Host, Scope: item.Scope})
		}
	case "create":
		if strings.TrimSpace(in.Title) == "" {
			return forge.IssueResult{}, fmt.Errorf("provide an issue title")
		}
		tracker, err = resolver.ResolveForCreate(ctx, in.Tracker, in.Scope)
		if err != nil {
			return forge.IssueResult{}, err
		}
		item, err = tracker.CreateIssue(ctx, w.dir, in.Title, in.Body, in.Labels, in.Assignees)
	case "edit", "update":
		update := issueUpdateFromRequest(in)
		if update.Empty() {
			return forge.IssueResult{}, fmt.Errorf("specify an issue change")
		}
		tracker, err = resolver.ResolveForIssue(ctx, in.Issue, in.Tracker, in.Scope)
		if err != nil {
			return forge.IssueResult{}, err
		}
		item, err = tracker.UpdateIssue(ctx, w.dir, in.Issue, update)
	case "comment":
		if strings.TrimSpace(in.Body) == "" {
			return forge.IssueResult{}, fmt.Errorf("comment body is required")
		}
		tracker, err = resolver.ResolveForIssue(ctx, in.Issue, in.Tracker, in.Scope)
		if err != nil {
			return forge.IssueResult{}, err
		}
		item, err = tracker.CommentIssue(ctx, w.dir, in.Issue, in.Body, in.Internal)
	case "transition":
		if in.State == "" {
			return forge.IssueResult{}, fmt.Errorf("provide the target state")
		}
		tracker, err = resolver.ResolveForIssue(ctx, in.Issue, in.Tracker, in.Scope)
		if err != nil {
			return forge.IssueResult{}, err
		}
		item, err = tracker.SetIssueState(ctx, w.dir, in.Issue, in.State)
	default:
		return forge.IssueResult{}, fmt.Errorf("unknown issue operation %q", in.Action)
	}
	return forge.IssueResult{Issue: &item}, err
}

func issueUpdateFromRequest(in forge.IssueRequest) forge.UpdateIssueInput {
	if in.Update != nil {
		return *in.Update
	}
	var out forge.UpdateIssueInput
	if in.Title != "" {
		title := in.Title
		out.Title = &title
	}
	if in.Body != "" {
		body := in.Body
		out.Body = &body
	}
	if in.Labels != nil {
		labels := slices.Clone(in.Labels)
		out.Labels = &labels
	}
	if in.Assignees != nil {
		assignees := slices.Clone(in.Assignees)
		out.Assignees = &assignees
	}
	return out
}

func (a *App) linkIssue(ctx context.Context, tid domain.ThreadID, link domain.ThreadLinkedIssue) (forge.IssueResult, error) {
	entry := link
	entry.Source = "user"
	linked, err := forge.LinkIssue(ctx, a.store, tid, entry)
	if linked {
		return forge.IssueResult{Outcome: "already linked"}, err
	}
	return forge.IssueResult{Linked: []domain.ThreadLinkedIssue{entry}, Outcome: "linked"}, err
}
