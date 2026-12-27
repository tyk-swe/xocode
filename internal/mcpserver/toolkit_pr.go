package mcpserver

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/textgen"
)

const childPRReportNext = "End your reply with: PR <full URL>, head <SHA>, checks and reviews <state>."

func (b *toolkitBuilder) registerPullRequestTools() {
	addTool(b, "link_pull_request", (*toolkitBuilder).handleLinkPR, alwaysEnabled, writeAnnotations(false),
		"Link a PR to this thread. xocode shows its status and settles the thread on merge. For several PRs, use link_pull_requests.")
	addTool(b, "link_pull_requests", (*toolkitBuilder).handleLinkPRs, alwaysEnabled, writeAnnotations(false),
		"Link several PRs to a thread. URLs that are not PRs come back in invalidUrls.")
	addTool(b, "unlink_pull_request", (*toolkitBuilder).handleUnlinkPR, alwaysEnabled, writeAnnotations(true),
		"Remove a PR link from this thread.")
	addTool(b, "unlink_pull_requests", (*toolkitBuilder).handleUnlinkPRs, alwaysEnabled, writeAnnotations(true),
		"Unlink a thread's PRs whose last known state is in states.")
	addTool(b, "list_thread_pull_requests", (*toolkitBuilder).handleListThreadPRs, alwaysEnabled, readOnlyAnnotations(),
		"List a thread's PRs, with last known state and stack order.")
	addTool(b, "watch_pull_request", (*toolkitBuilder).handleWatchPR, notSubagent, writeAnnotations(false),
		"Watch an open PR for checks (default) or until merged. If watching is false, act on the returned checks now. Otherwise xocode wakes you for changes to checks, comments, reviews, conflicts or state.")
	addTool(b, "unwatch_pull_request", (*toolkitBuilder).handleUnwatchPR, notSubagent, writeAnnotations(false),
		"Stop watching a PR for this thread. It stays linked.")
	addTool(b, "write_pull_request_guides", (*toolkitBuilder).handleWritePRGuides, hasForge, openWorldAnnotations(false, false),
		"Review up to 20 PR diffs with the current provider. Providers without text generation get a diff outline. Read the outcome with read_pull_request_guide.")
	addTool(b, "read_pull_request_guide", (*toolkitBuilder).handleReadPRGuide, hasForge, openWorldAnnotations(true, false),
		"Read a PR's stored review guide and run state. Never starts a run.")
	addTool(b, "pull_request_read", (*toolkitBuilder).handlePRRead, hasForge, openWorldAnnotations(true, false),
		"Read one PR. Request detail with include. Only unresolved review threads by default. Continue lists with cursor and diff text with diffOffset.")
	addTool(b, "pull_request_list", (*toolkitBuilder).handlePRList, hasForge, openWorldAnnotations(true, false),
		"List recent PRs in this repository. Continue with nextCursor. If truncated without a cursor, narrow the query.")
	addTool(b, "pull_request_create", (*toolkitBuilder).handlePRCreate, hasForge, openWorldAnnotations(false, false),
		"Push this thread's branch, or head, then open its PR and link it.")
	b.tools[len(b.tools)-1].hostOnly = true
	addHostTool(b, "pull_request_update", (*toolkitBuilder).handlePRUpdate, hasForge, openWorldAnnotations(false, false),
		"Edit a PR's title, body, labels, or reviewers, close or reopen it, or set ready.")
	addHostTool(b, "pull_request_respond", (*toolkitBuilder).handlePRRespond, hasForge, openWorldAnnotations(false, false),
		"Reply to, resolve, or reopen a review thread. Without reviewThreadId, comment on the PR.")
	addHostTool(b, "pull_request_review", (*toolkitBuilder).handlePRReview, hasForge, openWorldAnnotations(false, false),
		"Submit a review: approve, request_changes, or comment. Approving checks expectedHeadSha.")
	addHostTool(b, "pull_request_merge", (*toolkitBuilder).handlePRMerge, hasForge, openWorldAnnotations(false, true),
		"Merge a PR. Refuses if the head moved from expectedHeadSha.")
	addHostTool(b, "pull_request_merge_stack", (*toolkitBuilder).handlePRMergeStack, hasForge, openWorldAnnotations(false, true),
		"Merge a pull request stack bottom-to-top up to the target PR. Refuses if the head moved from expectedHeadSha.")
	addHostTool(b, "pull_request_rebase_stack", (*toolkitBuilder).handlePRRebaseStack, hasForge, openWorldAnnotations(false, true),
		"Rebase remote pull request stack branches bottom-to-top in a detached worktree and push with force-with-lease. Refuses if the head moved from expectedHeadSha.")
	addTool(b, "ci_logs", (*toolkitBuilder).handleCILogs, hasForge, openWorldAnnotations(true, false),
		"Read the tail of a PR's failing check logs, or one named check's.")
	addHostTool(b, "ci_rerun", (*toolkitBuilder).handleCIRerun, hasForge, openWorldAnnotations(false, false),
		"Re-run a PR's failing checks, or one named check.")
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

func (b *toolkitBuilder) prTarget(ctx context.Context, input prTargetInput) (string, forge.PullRequestIdentity, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return "", forge.PullRequestIdentity{}, err
	}
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return "", forge.PullRequestIdentity{}, err
	}
	id, err := resolvePRIdentity(input)
	if err != nil {
		return "", forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	return cwd, id, nil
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
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return forge.PullRequestIdentity{}, err
	}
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
	prs, err := b.backend.Store.ThreadLinks().ListPullRequests(ctx, tid)
	if err != nil {
		return forge.PullRequestIdentity{}, err
	}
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
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	id, err := b.linkedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	already, err := b.linkPullRequest(ctx, tid, id)
	if err != nil {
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

func (b *toolkitBuilder) linkPullRequest(ctx context.Context, tid domain.ThreadID, id forge.PullRequestIdentity) (bool, error) {
	return forge.LinkPR(ctx, b.backend.Store, tid, id, domain.PRLinkAgent)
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
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	invalid := []string{}
	linked, already := 0, 0
	for _, raw := range input.URLs {
		id, err := forge.ParsePullRequestURL(raw)
		if err != nil {
			invalid = append(invalid, raw)
			continue
		}
		exists, err := b.linkPullRequest(ctx, tid, id)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if exists {
			already++
		} else {
			linked++
		}
	}
	res := map[string]any{"linkedCount": linked, "alreadyLinkedCount": already, "invalidUrls": invalid}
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
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	id, err := b.storedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	deleted, err := b.backend.Store.ThreadLinks().DeletePullRequest(ctx, tid, id.Host, id.Repository, id.Number)
	return map[string]any{"host": id.Host, "repository": id.Repository, "number": id.Number, "wasLinked": deleted}, err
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
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	prs, err := b.backend.Store.ThreadLinks().ListPullRequests(ctx, tid)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	unlinked := 0
	for _, pr := range prs {
		if pr.State != nil && slices.Contains(input.States, *pr.State) {
			deleted, err := b.backend.Store.ThreadLinks().DeletePullRequest(ctx, tid, pr.Host, pr.Repository, pr.Number)
			if err != nil {
				return nil, mapOrchestratorError(err)
			}
			if deleted {
				unlinked++
			}
		}
	}
	return map[string]any{"unlinkedCount": unlinked, "remaining": len(prs) - unlinked}, nil
}

type listThreadPRsInput struct {
	Cursor   int                       `json:"cursor,omitempty"`
	Limit    int                       `json:"limit,omitempty"`
	ThreadID string                    `json:"threadId,omitempty"`
	States   []domain.PullRequestState `json:"states,omitempty"`
}

func (b *toolkitBuilder) handleListThreadPRs(ctx context.Context, input listThreadPRsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	prs, err := b.backend.Store.ThreadLinks().ListPullRequests(ctx, tid)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	allChains := forge.Chains(prs)
	out := make([]domain.ThreadLinkedPullRequest, 0, len(prs))
	for _, pr := range prs {
		state := domain.PullRequestStateOpen
		if pr.State != nil {
			state = *pr.State
		}
		if len(input.States) > 0 && !slices.Contains(input.States, state) {
			continue
		}
		out = append(out, pr)
	}
	start, end, next := pageBounds(len(out), input.Cursor, input.Limit)
	page := out[start:end]
	type prKey struct {
		host, repo string
		number     int
	}
	pageKeys := make(map[prKey]struct{}, len(page))
	for _, pr := range page {
		pageKeys[prKey{host: pr.Host, repo: pr.Repository, number: pr.Number}] = struct{}{}
	}
	chains := make([]forge.Chain, 0, len(allChains))
	for _, chain := range allChains {
		intersects := false
		for _, num := range chain.Numbers {
			if _, ok := pageKeys[prKey{host: chain.Host, repo: chain.Repository, number: num}]; ok {
				intersects = true
				break
			}
		}
		if intersects {
			chains = append(chains, chain)
		}
	}
	return map[string]any{"pullRequests": page, "chains": chains, "nextCursor": next}, nil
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
	ceiling, err := b.callerCeiling(ctx, tid)
	if err != nil {
		return nil, err
	}
	if b.backend.Forge == nil {
		return nil, fail(ErrCodeCapabilityDenied, "a watch requires a connected Git host")
	}
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil || id.Number <= 0 {
		return nil, fail(ErrCodeInvalidRequest, "pass a pull request URL or number")
	}
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return nil, err
	}
	pr, err := b.backend.Forge.ReadPR(ctx, cwd, id, nil)
	if err != nil {
		return nil, forgeFailure(err)
	}
	if pr.State != domain.PullRequestStateOpen {
		return nil, fail(ErrCodeInvalidRequest, "only an open pull request can be watched")
	}
	watch, wasWatching, err := forge.WatchPR(ctx, b.backend.Store, tid, pr, input.Until, ceiling)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
		"host": watch.Host, "repository": watch.Repository, "number": watch.Number, "url": watch.URL,
		"watching": watch.Watching, "wasWatching": wasWatching, "until": watch.WatchUntil, "checks": watch.LastChecks, "headSha": watch.HeadSHA,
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
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return nil, err
	}
	id, err := b.storedPRIdentity(ctx, tid, input)
	if err != nil {
		return nil, err
	}
	wasWatching, err := forge.UnwatchPR(ctx, b.backend.Store, tid, id)
	if err != nil {
		return nil, mapOrchestratorError(err)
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
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	cwd, err := b.threadCwd(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	var generate forge.GuideGenerator
	if b.backend.TextGen != nil {
		if b.backend.TextGen.CanGenerate(caller.Thread.ProviderInstanceID) {
			generate = func(ctx context.Context, prompt string) (string, error) {
				return b.backend.TextGen.Generate(ctx, textgen.Request{
					Feature:            textgen.FeaturePRGuide,
					Prompt:             prompt,
					FallbackInstanceID: caller.Thread.ProviderInstanceID,
					FallbackModel:      caller.Thread.ModelSelection.Model,
				})
			}
		}
	} else {
		adapter, err := b.backend.Registry.MustGet(caller.Thread.ProviderInstanceID)
		if err != nil {
			return nil, fail(ErrCodeProviderUnavailable, err.Error())
		}
		if generator, ok := adapter.(provider.TextGenerator); ok {
			generate = func(ctx context.Context, prompt string) (string, error) {
				return generator.GenerateText(ctx, provider.TextRequest{Model: caller.Thread.ModelSelection.Model, Prompt: prompt})
			}
		}
	}
	outcomes := make([]map[string]any, 0, len(input.PullRequests))
	for _, t := range input.PullRequests {
		id, err := resolvePRIdentity(t)
		if err != nil {
			outcomes = append(outcomes, map[string]any{"outcome": "failed", "detail": err.Error()})
			continue
		}
		outcome, detail := b.backend.PRGuides.StartGuide(ctx, cwd, id, generate)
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
	cwd, id, err := b.prTarget(ctx, input)
	if err != nil {
		return nil, err
	}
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
	Include         []string `json:"include,omitempty"`
	IncludeResolved bool     `json:"includeResolved,omitempty"`
	Cursor          int      `json:"cursor,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	DiffOffset      int      `json:"diffOffset,omitempty" jsonschema:"Character offset from nextDiffOffset. Include diff."`
}

type prPage struct {
	forge.PullRequestReadResult
	NextCursor     *int `json:"nextCursor"`
	NextDiffOffset *int `json:"nextDiffOffset,omitempty"`
}

func (b *toolkitBuilder) handlePRRead(ctx context.Context, input prReadInput) (prPage, error) {
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return prPage{}, err
	}
	pr, err := b.backend.Forge.ReadPR(ctx, cwd, id, input.Include)
	if err != nil {
		return prPage{}, forgeFailure(err)
	}
	if !input.IncludeResolved {
		pr.ReviewThreads = slices.DeleteFunc(slices.Clone(pr.ReviewThreads), func(t forge.PullRequestReviewThread) bool { return t.IsResolved })
	}
	start, end, next := pageBounds(max(len(pr.ReviewThreads), len(pr.Comments), len(pr.CheckRuns)), input.Cursor, input.Limit)
	pr.ReviewThreads = pr.ReviewThreads[min(start, len(pr.ReviewThreads)):min(end, len(pr.ReviewThreads))]
	pr.Comments = pr.Comments[min(start, len(pr.Comments)):min(end, len(pr.Comments))]
	pr.CheckRuns = pr.CheckRuns[min(start, len(pr.CheckRuns)):min(end, len(pr.CheckRuns))]
	patch, offset := textWindow(pr.DiffPatch, input.DiffOffset, 32000)
	pr.DiffPatch = patch
	return prPage{PullRequestReadResult: pr, NextCursor: next, NextDiffOffset: offset}, nil
}

type prListInput struct {
	Cursor int    `json:"cursor,omitempty"`
	State  string `json:"state,omitempty"`
	Query  string `json:"query,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handlePRList(ctx context.Context, input prListInput) (any, error) {
	cwd, err := b.threadCwd(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	prs, next, more, err := hostPage(input.Cursor, input.Limit, func(n int) ([]forge.PullRequestSummary, error) {
		return b.backend.Forge.ListPRs(ctx, cwd, input.State, input.Query, n)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"pullRequests": prs, "truncated": more, "nextCursor": next}, nil
}

type prCreateInput struct {
	Head   string   `json:"head,omitempty"`
	Base   string   `json:"base,omitempty"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Draft  bool     `json:"draft,omitempty"`
	Labels []string `json:"labels,omitempty"`
}

func (b *toolkitBuilder) requirePushHookApproval(ctx context.Context, cwd, head string) error {
	if b.scope.isExternal() || b.scope.ThreadID == "" || b.backend.Engine == nil {
		return nil
	}
	proj, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return err
	}
	if hasHostAccess(proj.Thread) {
		return nil
	}
	branch, err := forge.ResolveHeadBranch(ctx, cwd, head)
	if err != nil {
		return forgeFailure(err)
	}
	hooks, err := forge.InspectPushHooks(ctx, cwd)
	if err != nil {
		return forgeFailure(err)
	}
	if len(hooks) == 0 {
		return nil
	}
	descriptions := make([]string, len(hooks))
	for i, hook := range hooks {
		descriptions[i] = hook.Describe()
	}
	prompt := fmt.Sprintf("Allow pushing branch %s with local Git hooks?", branch)
	reason := fmt.Sprintf("Pushing branch %s will run local Git hooks: %s", branch, strings.Join(descriptions, "; "))
	_, resp, err := b.backend.Engine.Runtime.RequestToolApproval(ctx, b.scope.ThreadID, orchestrator.ToolApprovalSpec{
		Prompt: prompt,
		Reason: reason,
		Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow push once"},
			{Decision: domain.ApprovalDecline, Label: "Decline"},
		},
		Kind:             domain.RequestKindPermission,
		SupportsFeedback: true,
	}, 0)
	if err != nil {
		return mapOrchestratorError(err)
	}
	switch resp.Decision {
	case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
		return nil
	default:
		if feedback := strings.TrimSpace(resp.Feedback); feedback != "" {
			return failf(ErrCodeCapabilityDenied, "pull_request_create aborted: push hooks for branch %s were not approved: %s", branch, feedback)
		}
		return failf(ErrCodeCapabilityDenied, "pull_request_create aborted: push hooks for branch %s were not approved", branch)
	}
}

func (b *toolkitBuilder) handlePRCreate(ctx context.Context, input prCreateInput) (any, error) {
	if b.scope.isExternal() {
		if !b.scope.externalHasHostAccess() {
			return nil, failf(ErrCodeCapabilityDenied, "pull_request_create requires full-access scope (current scope: %s)", b.scope.ExternalScope)
		}
	} else {
		if _, err := requireFullOrDefaultCaller(ctx, b.backend, b.scope, "pull_request_create"); err != nil {
			return nil, err
		}
	}
	cwd, err := b.threadCwd(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := b.requirePushHookApproval(ctx, cwd, input.Head); err != nil {
		return nil, err
	}
	result, created, err := b.backend.Forge.CreatePR(ctx, forge.CreatePRInput{
		Cwd: cwd, Head: input.Head, Base: input.Base, Title: input.Title, Body: input.Body, Draft: input.Draft, Labels: input.Labels,
	})
	if created && b.scope.ThreadID != "" {
		if _, linkErr := forge.LinkPR(ctx, b.backend.Store, b.scope.ThreadID, result.PullRequestIdentity, domain.PRLinkCreated); linkErr != nil {
			return nil, failf(ErrCodeOrchestrationError, "created %s but linking failed: %v", result.URL, linkErr)
		}
	}
	if err != nil && created {
		return nil, forgeFailure(fmt.Errorf("created %s, then %w", result.URL, err))
	}
	if err != nil {
		return nil, forgeFailure(err)
	}
	res := map[string]any{
		"host": result.Host, "repository": result.Repository, "number": result.Number, "url": result.URL,
		"headBranch": cmp.Or(result.HeadBranch, strings.TrimSpace(input.Head)), "created": created,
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
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return forge.PullRequestIdentity{}, err
	}
	return forgeResult(b.backend.Forge.UpdatePR(ctx, forge.UpdatePRInput{
		Cwd: cwd, Target: id, Title: input.Title, Body: input.Body, Ready: input.Ready,
		State: input.State, AddLabels: input.AddLabels, RemoveLabels: input.RemoveLabels, RequestReviewers: input.RequestReviewers,
	}))
}

type prRespondInput struct {
	prTargetInput
	ReviewThreadID string `json:"reviewThreadId,omitempty"`
	Body           string `json:"body,omitempty"`
	Resolved       *bool  `json:"resolved,omitempty"`
}

func (b *toolkitBuilder) handlePRRespond(ctx context.Context, input prRespondInput) (any, error) {
	if input.Resolved != nil && input.ReviewThreadID == "" || input.Resolved == nil && strings.TrimSpace(input.Body) == "" {
		return nil, fail(ErrCodeInvalidRequest, "supply a comment or a resolution with reviewThreadId")
	}
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return nil, err
	}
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
	if input.Verdict == "approve" && strings.TrimSpace(input.ExpectedHeadSHA) == "" {
		return forge.PullRequestIdentity{}, fail(ErrCodeInvalidRequest, "approving requires expectedHeadSha from a current pull request read")
	}
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return forge.PullRequestIdentity{}, err
	}
	return forgeResult(b.backend.Forge.ReviewPR(ctx, forge.ReviewPRInput{
		Cwd: cwd, Target: id, Verdict: input.Verdict, ExpectedHeadSHA: input.ExpectedHeadSHA, Body: input.Body, Comments: input.Comments,
	}))
}

type prMergeInput struct {
	prTargetInput
	ExpectedHeadSHA string `json:"expectedHeadSha"`
	Method          string `json:"method,omitempty"`
	Auto            bool   `json:"auto,omitempty"`
}

func (b *toolkitBuilder) handlePRMerge(ctx context.Context, input prMergeInput) (any, error) {
	if strings.TrimSpace(input.ExpectedHeadSHA) == "" {
		return nil, fail(ErrCodeInvalidRequest, "expectedHeadSha is required, read the pull request first")
	}
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return nil, err
	}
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

type prMergeStackInput struct {
	prTargetInput
	ExpectedHeadSHA string `json:"expectedHeadSha"`
	Method          string `json:"method,omitempty"`
	Auto            bool   `json:"auto,omitempty"`
}

func (b *toolkitBuilder) handlePRMergeStack(ctx context.Context, input prMergeStackInput) (any, error) {
	if strings.TrimSpace(input.ExpectedHeadSHA) == "" {
		return nil, fail(ErrCodeInvalidRequest, "expectedHeadSha is required, read the pull request first")
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return nil, err
	}
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	var linked []domain.ThreadLinkedPullRequest
	if b.backend.Store != nil && tid != "" {
		linked, _ = b.backend.Store.ThreadLinks().ListPullRequests(ctx, tid)
	}
	res, err := forge.MergeStack(ctx, b.backend.Forge, forge.MergeStackInput{
		Cwd:             cwd,
		Target:          id,
		Linked:          linked,
		ExpectedHeadSHA: strings.TrimSpace(input.ExpectedHeadSHA),
		Method:          input.Method,
		Auto:            input.Auto,
	})
	if err != nil {
		return nil, stackFailure(res, err)
	}
	return map[string]any{
		"url": res.URL, "outcome": res.Outcome, "steps": res.Steps,
	}, nil
}

type prRebaseStackInput struct {
	prTargetInput
	ExpectedHeadSHA string `json:"expectedHeadSha"`
}

func (b *toolkitBuilder) handlePRRebaseStack(ctx context.Context, input prRebaseStackInput) (any, error) {
	if strings.TrimSpace(input.ExpectedHeadSHA) == "" {
		return nil, fail(ErrCodeInvalidRequest, "expectedHeadSha is required, read the pull request first")
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	cwd, err := b.threadCwd(ctx, tid)
	if err != nil {
		return nil, err
	}
	id, err := resolvePRIdentity(input.prTargetInput)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	var linked []domain.ThreadLinkedPullRequest
	if b.backend.Store != nil && tid != "" {
		linked, _ = b.backend.Store.ThreadLinks().ListPullRequests(ctx, tid)
	}
	res, err := forge.RebaseStack(ctx, b.backend.Forge, forge.RebaseStackInput{
		Cwd:             cwd,
		Target:          id,
		Linked:          linked,
		ExpectedHeadSHA: strings.TrimSpace(input.ExpectedHeadSHA),
	})
	if err != nil {
		return nil, stackFailure(res, err)
	}
	return map[string]any{
		"url": res.URL, "outcome": res.Outcome, "steps": res.Steps,
	}, nil
}

func stackFailure(res forge.StackResult, err error) error {
	f := forgeFailure(err)
	if len(res.Steps) == 0 {
		return f
	}
	if typed, ok := f.(Failure); ok {
		typed.Details = map[string]any{
			"url":     res.URL,
			"outcome": res.Outcome,
			"steps":   res.Steps,
		}
		return typed
	}
	return f
}

type ciLogsInput struct {
	prTargetInput
	Check     string `json:"check,omitempty"`
	TailLines int    `json:"tailLines,omitempty"`
}

func (b *toolkitBuilder) handleCILogs(ctx context.Context, input ciLogsInput) (any, error) {
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return nil, err
	}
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
	cwd, id, err := b.prTarget(ctx, input.prTargetInput)
	if err != nil {
		return nil, err
	}
	checks, err := b.backend.Forge.CIRerun(ctx, cwd, id, input.Check)
	if err != nil {
		return nil, forgeFailure(err)
	}
	return map[string]any{"host": id.Host, "repository": id.Repository, "number": id.Number, "url": id.URL, "checks": checks}, nil
}
