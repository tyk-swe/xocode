package mcpserver

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

const childPRReportNext = "End your reply with: PR <full URL>, head <SHA>, checks and reviews <state>."

func (b *toolkitBuilder) registerPullRequestTools() {
	hasForge := b.backend.Forge != nil && b.scope.ForgeAvailable

	addTypedTool(b, &mcp.Tool{
		Name:        "link_pull_request",
		Description: "Link a PR to this thread. xocode shows its status and settles the thread on merge. For several PRs, use link_pull_requests.",
		Annotations: writeAnnotations(false),
	}, true, b.handleLinkPR)

	addTypedTool(b, &mcp.Tool{
		Name:        "link_pull_requests",
		Description: "Link several PRs to a thread. URLs that are not PRs come back in invalidUrls.",
		Annotations: writeAnnotations(false),
	}, true, b.handleLinkPRs)

	addTypedTool(b, &mcp.Tool{
		Name:        "unlink_pull_request",
		Description: "Remove a PR link from this thread.",
		Annotations: writeAnnotations(true),
	}, true, b.handleUnlinkPR)

	addTypedTool(b, &mcp.Tool{
		Name:        "unlink_pull_requests",
		Description: "Unlink a thread's PRs whose last known state is in states.",
		Annotations: writeAnnotations(true),
	}, true, b.handleUnlinkPRs)

	addTypedTool(b, &mcp.Tool{
		Name:        "list_thread_pull_requests",
		Description: "List a thread's PRs, with last known state and stack order.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleListThreadPRs)

	addTypedTool(b, &mcp.Tool{
		Name:        "watch_pull_request",
		Description: "Watch an open PR for this thread, linking it if needed. xocode wakes you on failed checks, passed required checks, new comments or reviews, conflicts, and merge/close.",
		Annotations: writeAnnotations(false),
	}, !b.scope.IsSubagent, b.handleWatchPR)

	addTypedTool(b, &mcp.Tool{
		Name:        "unwatch_pull_request",
		Description: "Stop watching a PR for this thread. It stays linked.",
		Annotations: writeAnnotations(false),
	}, !b.scope.IsSubagent, b.handleUnwatchPR)

	addTypedTool(b, &mcp.Tool{
		Name:        "write_pull_request_guides",
		Description: "Write review guides for up to 20 PRs. Returns once runs start. Read with read_pull_request_guide.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handleWritePRGuides)

	addTypedTool(b, &mcp.Tool{
		Name:        "read_pull_request_guide",
		Description: "Read a PR's stored review guide and run state. Never starts a run.",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handleReadPRGuide)

	addTypedTool(b, &mcp.Tool{
		Name:        "pull_request_read",
		Description: "Read a PR's state and check counts. include adds detail (body, checks, threads, comments, diff).",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handlePRRead)

	addTypedTool(b, &mcp.Tool{
		Name:        "pull_request_list",
		Description: "List PRs in this thread's repository, recently updated first.",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handlePRList)

	addHostTool(b, &mcp.Tool{
		Name:        "pull_request_create",
		Description: "Push this thread's branch, or head, then open its PR and link it.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handlePRCreate)

	addHostTool(b, &mcp.Tool{
		Name:        "pull_request_update",
		Description: "Edit a PR's title, body, labels, or reviewers, close or reopen it, or set ready.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handlePRUpdate)

	addHostTool(b, &mcp.Tool{
		Name:        "pull_request_respond",
		Description: "Reply to, resolve, or reopen a review thread. Without reviewThreadId, comment on the PR.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handlePRRespond)

	addHostTool(b, &mcp.Tool{
		Name:        "pull_request_review",
		Description: "Submit a review: approve, request_changes, or comment. Approving checks expectedHeadSha.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handlePRReview)

	addHostTool(b, &mcp.Tool{
		Name:        "pull_request_merge",
		Description: "Merge a PR. Refuses if the head moved from expectedHeadSha.",
		Annotations: openWorldAnnotations(false, true),
	}, hasForge, b.handlePRMerge)

	addTypedTool(b, &mcp.Tool{
		Name:        "ci_logs",
		Description: "Read the tail of a PR's failing check logs, or one named check's.",
		Annotations: openWorldAnnotations(true, false),
	}, hasForge, b.handleCILogs)

	addHostTool(b, &mcp.Tool{
		Name:        "ci_rerun",
		Description: "Re-run a PR's failing checks, or one named check.",
		Annotations: openWorldAnnotations(false, false),
	}, hasForge, b.handleCIRerun)
}

type prTargetInput struct {
	ThreadID   string `json:"threadId,omitempty"`
	URL        string `json:"url,omitempty"`
	Repository string `json:"repository,omitempty"`
	Number     int    `json:"number,omitempty"`
	Host       string `json:"host,omitempty"`
}

func resolvePRIdentity(in prTargetInput) (forge.PullRequestIdentity, error) {
	if in.URL != "" {
		return forge.ParsePullRequestURL(in.URL)
	}
	return forge.PullRequestIdentity{Host: in.Host, Repository: in.Repository, Number: in.Number}, nil
}

func (b *toolkitBuilder) linkedPRIdentity(ctx context.Context, tid domain.ThreadID, in prTargetInput) (forge.PullRequestIdentity, error) {
	id, err := resolvePRIdentity(in)
	if err != nil || id.Number == 0 {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, "pass a valid pull request url or repository+number")
	}
	if id.URL != "" {
		return id, nil
	}
	if b.backend.Forge == nil {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, "pass the pull request's full url")
	}
	cwd, _ := b.threadCwd(ctx, tid)
	pr, err := b.backend.Forge.ReadPR(ctx, cwd, id, nil)
	if err != nil {
		return forge.PullRequestIdentity{}, forgeFailure(err)
	}
	return pr.PullRequestIdentity, nil
}

func (b *toolkitBuilder) storedPRIdentity(ctx context.Context, tid domain.ThreadID, in prTargetInput) (forge.PullRequestIdentity, error) {
	id, err := resolvePRIdentity(in)
	if err != nil || id.Number == 0 {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, "pass a valid pull request url or repository+number")
	}
	prs, _ := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	matches := slices.DeleteFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool {
		return pr.Number != id.Number || cmp.Or(id.Repository, pr.Repository) != pr.Repository || cmp.Or(id.Host, pr.Host) != pr.Host
	})
	switch len(matches) {
	case 0:
		return id, nil
	case 1:
		return forge.PullRequestIdentity{Host: matches[0].Host, Repository: matches[0].Repository, Number: matches[0].Number, URL: matches[0].URL}, nil
	default:
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, "several linked pull requests have that number, pass the repository or full url")
	}
}

func (b *toolkitBuilder) handleLinkPR(ctx context.Context, input prTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	id, err := b.linkedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	existing, _ := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	var rec domain.ThreadLinkedPullRequest
	already := false
	for _, p := range existing {
		if p.Host == id.Host && p.Repository == id.Repository && p.Number == id.Number {
			rec = p
			already = true
			break
		}
	}
	if !already {
		rec = domain.ThreadLinkedPullRequest{
			Host:       id.Host,
			Repository: id.Repository,
			Number:     id.Number,
			Source:     "agent",
		}
	}
	if id.URL != "" {
		rec.URL = id.URL
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := b.backend.Engine.Store().ThreadLinks().UpsertPullRequest(ctx, tid, rec); err != nil {
		return nil, mapOrchestratorError(err)
	}
	res := map[string]any{
		"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
		"alreadyLinked": already,
	}
	if b.scope.IsSubagent {
		res["next"] = childPRReportNext
	}
	return res, nil
}

type linkPRsInput struct {
	ThreadID string   `json:"threadId,omitempty"`
	URLs     []string `json:"urls"`
}

func (b *toolkitBuilder) handleLinkPRs(ctx context.Context, input linkPRsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	existing, _ := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	var invalid []string
	linkedCount := 0
	for _, raw := range input.URLs {
		id, err := forge.ParsePullRequestURL(raw)
		if err != nil {
			invalid = append(invalid, raw)
			continue
		}
		rec := domain.ThreadLinkedPullRequest{
			Host:       id.Host,
			Repository: id.Repository,
			Number:     id.Number,
			Source:     "agent",
		}
		for _, p := range existing {
			if p.Host == id.Host && p.Repository == id.Repository && p.Number == id.Number {
				rec = p
				break
			}
		}
		if id.URL != "" {
			rec.URL = id.URL
		}
		rec.UpdatedAt = time.Now().UTC()
		if err := b.backend.Engine.Store().ThreadLinks().UpsertPullRequest(ctx, tid, rec); err == nil {
			linkedCount++
		}
	}
	res := map[string]any{"linkedCount": linkedCount, "invalidUrls": invalid}
	if b.scope.IsSubagent {
		res["next"] = childPRReportNext
	}
	return res, nil
}

func (b *toolkitBuilder) handleUnlinkPR(ctx context.Context, input prTargetInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	id, err := b.storedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	deleted, err := b.backend.Engine.Store().ThreadLinks().DeletePullRequest(ctx, tid, id.Host, id.Repository, id.Number)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"host": id.Host, "repository": id.Repository, "number": id.Number, "wasLinked": deleted}, nil
}

type unlinkPRsInput struct {
	ThreadID string                    `json:"threadId,omitempty"`
	States   []domain.PullRequestState `json:"states"`
}

func (b *toolkitBuilder) handleUnlinkPRs(ctx context.Context, input unlinkPRsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	prs, err := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	unlinked := 0
	for _, pr := range prs {
		if pr.State != nil && slices.Contains(input.States, *pr.State) {
			if ok, _ := b.backend.Engine.Store().ThreadLinks().DeletePullRequest(ctx, tid, pr.Host, pr.Repository, pr.Number); ok {
				unlinked++
			}
		}
	}
	return map[string]any{"unlinkedCount": unlinked, "remaining": len(prs) - unlinked}, nil
}

type listThreadPRsInput struct {
	ThreadID string                    `json:"threadId,omitempty"`
	States   []domain.PullRequestState `json:"states,omitempty"`
}

func (b *toolkitBuilder) handleListThreadPRs(ctx context.Context, input listThreadPRsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	prs, err := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	out := make([]domain.ThreadLinkedPullRequest, 0, len(prs))
	for _, pr := range prs {
		if len(input.States) > 0 && (pr.State == nil || !slices.Contains(input.States, *pr.State)) {
			continue
		}
		out = append(out, pr)
	}
	return map[string]any{"pullRequests": out, "chains": []any{}, "nextCursor": nil}, nil
}

type watchPRInput struct {
	prTargetInput
	Until domain.PullRequestWatchUntil `json:"until,omitempty"`
}

func (b *toolkitBuilder) handleWatchPR(ctx context.Context, input watchPRInput) (any, error) {
	if err := forbidSubagent(b.scope, "watch_pull_request"); err != nil {
		return nil, err
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	id, err := b.linkedPRIdentity(ctx, tid, input.prTargetInput)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	until := cmp.Or(input.Until, domain.PullRequestWatchUntilChecks)
	if err := b.backend.Engine.Store().ThreadLinks().UpsertPullRequest(ctx, tid, domain.ThreadLinkedPullRequest{
		Host:           id.Host,
		Repository:     id.Repository,
		Number:         id.Number,
		URL:            id.URL,
		Source:         "agent",
		Watching:       true,
		WatchUntil:     until,
		WatchStartedAt: &now,
		UpdatedAt:      now,
	}); err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
		"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
		"watching": true, "wasWatching": false,
	}, nil
}

func (b *toolkitBuilder) handleUnwatchPR(ctx context.Context, input prTargetInput) (any, error) {
	if err := forbidSubagent(b.scope, "unwatch_pull_request"); err != nil {
		return nil, err
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	id, err := b.storedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	prs, _ := b.backend.Engine.Store().ThreadLinks().ListPullRequests(ctx, tid)
	wasWatching := false
	for _, pr := range prs {
		if pr.Host == id.Host && pr.Repository == id.Repository && pr.Number == id.Number {
			wasWatching = pr.Watching
			pr.Watching, pr.WatchUntil = false, ""
			_ = b.backend.Engine.Store().ThreadLinks().UpsertPullRequest(ctx, tid, pr)
			break
		}
	}
	return map[string]any{
		"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
		"watching": false, "wasWatching": wasWatching,
	}, nil
}

type writePRGuidesInput struct {
	PullRequests []prTargetInput `json:"pullRequests"`
}

func (b *toolkitBuilder) handleWritePRGuides(ctx context.Context, input writePRGuidesInput) (any, error) {
	if b.backend.PRGuides == nil {
		return nil, fail(ErrCodeCapabilityDenied, "PR guides are unavailable")
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	outcomes := make([]map[string]any, 0, len(input.PullRequests))
	for _, t := range input.PullRequests {
		id, err := resolvePRIdentity(t)
		if err != nil {
			outcomes = append(outcomes, map[string]any{"outcome": "failed", "detail": err.Error()})
			continue
		}
		outcome, detail := b.backend.PRGuides.StartGuide(ctx, cwd, id)
		outcomes = append(outcomes, map[string]any{
			"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
			"outcome": outcome, "detail": detail,
		})
	}
	return map[string]any{"guides": outcomes}, nil
}

func (b *toolkitBuilder) handleReadPRGuide(ctx context.Context, input prTargetInput) (any, error) {
	if b.backend.PRGuides == nil {
		return nil, fail(ErrCodeCapabilityDenied, "PR guides are unavailable")
	}
	id, err := resolvePRIdentity(input)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	rec, headSHA, stale, err := b.backend.PRGuides.ReadGuide(ctx, cwd, id)
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{
		"host": rec.Host, "repository": rec.Repository, "number": rec.Number, "url": id.URL,
		"guide": rec.Guide, "run": rec.Run, "currentHeadSha": headSHA, "stale": stale,
	}, nil
}

type prReadInput struct {
	prTargetInput
	Include []string `json:"include,omitempty"`
}

func (b *toolkitBuilder) handlePRRead(ctx context.Context, input prReadInput) (forge.PullRequestReadResult, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return forge.PullRequestReadResult{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	res, err := b.backend.Forge.ReadPR(ctx, cwd, id, input.Include)
	if err != nil {
		return forge.PullRequestReadResult{}, forgeFailure(err)
	}
	return res, nil
}

type prListInput struct {
	State string `json:"state,omitempty"`
	Query string `json:"query,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handlePRList(ctx context.Context, input prListInput) (any, error) {
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	prs, err := b.backend.Forge.ListPRs(ctx, cwd, input.State, input.Query, clampPositiveInt(input.Limit, 30, 100))
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{"pullRequests": prs, "truncated": false, "nextCursor": nil}, nil
}

type prCreateInput struct {
	Head   string   `json:"head,omitempty"`
	Base   string   `json:"base,omitempty"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Draft  bool     `json:"draft,omitempty"`
	Labels []string `json:"labels,omitempty"`
}

func (b *toolkitBuilder) handlePRCreate(ctx context.Context, input prCreateInput) (any, error) {
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	id, created, err := b.backend.Forge.CreatePR(ctx, forge.CreatePRInput{
		Cwd: cwd, Head: input.Head, Base: input.Base, Title: input.Title, Body: input.Body, Draft: input.Draft, Labels: input.Labels,
	})
	if created && b.scope.ThreadID != "" {
		_ = b.backend.Engine.Store().ThreadLinks().UpsertPullRequest(ctx, b.scope.ThreadID, domain.ThreadLinkedPullRequest{
			Host: id.Host, Repository: id.Repository, Number: id.Number, URL: id.URL, Source: "agent", UpdatedAt: time.Now().UTC(),
		})
	}
	if err != nil && created {
		return nil, forgeFailure(fmt.Errorf("created and linked %s, then %w", id.URL, err))
	}
	if err != nil {
		return nil, forgeFailure(err)
	}
	res := map[string]any{
		"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
		"headBranch": input.Head, "created": created,
	}
	if b.scope.IsSubagent {
		res["next"] = childPRReportNext
	}
	return res, nil
}

type prUpdateInput struct {
	prTargetInput
	Title            *string  `json:"title,omitempty"`
	Body             *string  `json:"body,omitempty"`
	Ready            *bool    `json:"ready,omitempty"`
	State            string   `json:"state,omitempty"`
	AddLabels        []string `json:"addLabels,omitempty"`
	RemoveLabels     []string `json:"removeLabels,omitempty"`
	RequestReviewers []string `json:"requestReviewers,omitempty"`
}

func (b *toolkitBuilder) handlePRUpdate(ctx context.Context, input prUpdateInput) (forge.PullRequestIdentity, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	out, err := b.backend.Forge.UpdatePR(ctx, forge.UpdatePRInput{
		Cwd: cwd, Target: id, Title: input.Title, Body: input.Body, Ready: input.Ready,
		State: input.State, AddLabels: input.AddLabels, RemoveLabels: input.RemoveLabels, RequestReviewers: input.RequestReviewers,
	})
	if err != nil {
		return forge.PullRequestIdentity{}, forgeFailure(err)
	}
	return out, nil
}

type prRespondInput struct {
	prTargetInput
	ReviewThreadID string `json:"reviewThreadId,omitempty"`
	Body           string `json:"body,omitempty"`
	Resolved       *bool  `json:"resolved,omitempty"`
}

func (b *toolkitBuilder) handlePRRespond(ctx context.Context, input prRespondInput) (any, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	replied, resolved, err := b.backend.Forge.RespondPR(ctx, cwd, id, input.ReviewThreadID, input.Body, input.Resolved)
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{
		"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL,
		"replied": replied, "resolved": resolved,
	}, nil
}

type prReviewInput struct {
	prTargetInput
	Verdict         string                    `json:"verdict"`
	ExpectedHeadSHA string                    `json:"expectedHeadSha,omitempty"`
	Body            string                    `json:"body,omitempty"`
	Comments        []forge.ReviewLineComment `json:"comments,omitempty"`
}

func (b *toolkitBuilder) handlePRReview(ctx context.Context, input prReviewInput) (forge.PullRequestIdentity, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	out, err := b.backend.Forge.ReviewPR(ctx, forge.ReviewPRInput{
		Cwd: cwd, Target: id, Verdict: input.Verdict, ExpectedHeadSHA: input.ExpectedHeadSHA, Body: input.Body, Comments: input.Comments,
	})
	if err != nil {
		return forge.PullRequestIdentity{}, forgeFailure(err)
	}
	return out, nil
}

type prMergeInput struct {
	prTargetInput
	ExpectedHeadSHA string `json:"expectedHeadSha"`
	Method          string `json:"method,omitempty"`
	Auto            bool   `json:"auto,omitempty"`
}

func (b *toolkitBuilder) handlePRMerge(ctx context.Context, input prMergeInput) (any, error) {
	if !slices.Contains([]string{"", "merge", "squash", "rebase"}, input.Method) {
		return nil, fail(ErrCodeInvalidRequest, "method must be merge, squash or rebase")
	}
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	out, state, err := b.backend.Forge.MergePR(ctx, forge.MergePRInput{
		Cwd: cwd, Target: id, ExpectedHeadSHA: input.ExpectedHeadSHA, Method: input.Method, Auto: input.Auto,
	})
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{
		"host": out.Host, "repository": out.Repository, "number": out.Number, "url": out.URL,
		"state": state,
	}, nil
}

type ciLogsInput struct {
	prTargetInput
	Check     string `json:"check,omitempty"`
	TailLines int    `json:"tailLines,omitempty"`
}

func (b *toolkitBuilder) handleCILogs(ctx context.Context, input ciLogsInput) (any, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	checks, err := b.backend.Forge.CILogs(ctx, cwd, id, input.Check, clampPositiveInt(input.TailLines, 200, 2000))
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL, "checks": checks}, nil
}

type ciRerunInput struct {
	prTargetInput
	Check string `json:"check,omitempty"`
}

func (b *toolkitBuilder) handleCIRerun(ctx context.Context, input ciRerunInput) (any, error) {
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	cwd, _ := b.threadCwd(ctx, b.scope.ThreadID)
	checks, err := b.backend.Forge.CIRerun(ctx, cwd, id, input.Check)
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL, "checks": checks}, nil
}
