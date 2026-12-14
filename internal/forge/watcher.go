package forge

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	watchPollInterval = 60 * time.Second
	branchLinkSource  = "branch"
)

type Watcher struct {
	store   *store.Store
	threads *orchestrator.Threads
	runs    *orchestrator.Runs
	client  Client

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewWatcher(st *store.Store, threads *orchestrator.Threads, runs *orchestrator.Runs, client Client) *Watcher {
	return &Watcher{store: st, threads: threads, runs: runs, client: client}
}

func (w *Watcher) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.wg.Add(1)
	go w.loop(runCtx)
}

func (w *Watcher) Close() {
	w.mu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}

func (w *Watcher) loop(ctx context.Context) {
	defer w.wg.Done()
	ticker := time.NewTicker(watchPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.pollOnce(ctx)
		}
	}
}

func (w *Watcher) pollOnce(ctx context.Context) {
	shells, err := w.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
	if err != nil {
		return
	}
	links, err := w.store.ThreadLinks().ListPullRequestLinks(ctx)
	if err != nil {
		return
	}
	projects, err := w.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	roots := make(map[domain.ProjectID]string, len(projects))
	for _, p := range projects {
		roots[p.ID] = p.WorkspaceRoot
	}
	unsettled := w.syncBranches(ctx, slices.DeleteFunc(shells, func(s domain.ThreadShell) bool { return s.Settled }))
	w.refreshPullRequests(ctx, unsettled, links, roots)
	refreshed, err := w.store.ThreadLinks().ListPullRequestLinks(ctx)
	if err != nil {
		return
	}
	w.linkBranchPullRequests(ctx, unsettled, refreshed, roots)
}

func (w *Watcher) syncBranches(ctx context.Context, shells []domain.ThreadShell) []domain.ThreadShell {
	branches := map[string]string{}
	for _, s := range shells {
		if _, read := branches[s.WorktreePath]; s.WorktreePath != "" && !read {
			branch, _ := checkpoint.CurrentBranch(ctx, s.WorktreePath)
			branches[s.WorktreePath] = branch
		}
	}
	synced := make([]domain.ThreadShell, 0, len(shells))
	for _, s := range shells {
		branch := branches[s.WorktreePath]
		if branch != "" && branch != s.Branch && w.threads.SyncThreadBranch(ctx, s.ID, s.WorktreePath, s.Branch, branch) == nil {
			s.Branch = branch
		}
		synced = append(synced, s)
	}
	return synced
}

func (w *Watcher) linkBranchPullRequests(ctx context.Context, shells []domain.ThreadShell, links []store.ThreadPullRequestLink, roots map[domain.ProjectID]string) {
	type threadBranch struct {
		thread domain.ThreadID
		branch string
	}
	linked := map[threadBranch]bool{}
	for _, l := range links {
		if l.PR.State == nil || *l.PR.State == domain.PullRequestStateOpen {
			linked[threadBranch{l.ThreadID, l.PR.HeadBranch}] = true
		}
	}
	byProject := map[domain.ProjectID][]domain.ThreadShell{}
	for _, s := range shells {
		if s.Branch != "" && roots[s.ProjectID] != "" && !linked[threadBranch{s.ID, s.Branch}] {
			byProject[s.ProjectID] = append(byProject[s.ProjectID], s)
		}
	}
	for projectID, threads := range byProject {
		if ctx.Err() != nil {
			return
		}
		branches := make([]string, 0, len(threads))
		for _, t := range threads {
			branches = append(branches, t.Branch)
		}
		slices.Sort(branches)
		prs, err := w.client.ReadPRs(ctx, roots[projectID], PullRequestBatch{HeadBranches: slices.Compact(branches)})
		if err != nil {
			continue
		}
		for _, pr := range prs {
			for _, t := range threads {
				if t.Branch == pr.HeadBranch {
					w.link(ctx, t.ID, pr)
				}
			}
		}
	}
}

func (w *Watcher) link(ctx context.Context, threadID domain.ThreadID, pr PullRequestReadResult) {
	_ = w.store.WithTx(ctx, func(tx *store.Tx) error {
		_, found, err := tx.ThreadLinks().GetPullRequest(ctx, threadID, pr.Host, pr.Repository, pr.Number)
		if err != nil || found {
			return err
		}
		next, _ := syncedLink(domain.ThreadLinkedPullRequest{
			Host: pr.Host, Repository: pr.Repository, Number: pr.Number, Source: branchLinkSource,
		}, pr, false, time.Now().UTC())
		return tx.ThreadLinks().UpsertPullRequest(ctx, threadID, next)
	})
}

func (w *Watcher) refreshPullRequests(ctx context.Context, shells []domain.ThreadShell, links []store.ThreadPullRequestLink, roots map[domain.ProjectID]string) {
	cwds := make(map[domain.ThreadID]string, len(shells))
	for _, s := range shells {
		cwds[s.ID] = cmp.Or(s.WorktreePath, roots[s.ProjectID])
	}
	type repository struct{ host, name string }
	due := map[repository][]store.ThreadPullRequestLink{}
	for _, l := range links {
		_, unsettled := cwds[l.ThreadID]
		merged := l.PR.State != nil && *l.PR.State == domain.PullRequestStateMerged
		if l.PR.Repository != "" && (l.PR.Watching || unsettled && !merged) {
			key := repository{l.PR.Host, l.PR.Repository}
			due[key] = append(due[key], l)
		}
	}
	for repo, group := range due {
		if ctx.Err() != nil {
			return
		}
		numbers := make([]int, 0, len(group))
		for _, l := range group {
			numbers = append(numbers, l.PR.Number)
		}
		slices.Sort(numbers)
		known := PullRequestIdentity{Host: repo.host, Repository: repo.name, URL: group[0].PR.URL}
		prs, err := w.client.ReadPRs(ctx, "", PullRequestBatch{PullRequestIdentity: known, Numbers: slices.Compact(numbers)})
		if err != nil {
			continue
		}
		for _, l := range group {
			if i := slices.IndexFunc(prs, func(pr PullRequestReadResult) bool { return pr.Number == l.PR.Number }); i >= 0 {
				w.apply(ctx, l, prs[i], cwds[l.ThreadID])
			}
		}
	}
}

func (w *Watcher) apply(ctx context.Context, l store.ThreadPullRequestLink, cur PullRequestReadResult, cwd string) {
	pushedHere := headMovedAfterChecks(l.PR, cur) && pushedFrom(ctx, cwd, cur)
	var notify bool
	err := w.store.WithTx(ctx, func(tx *store.Tx) error {
		prev, found, err := tx.ThreadLinks().GetPullRequest(ctx, l.ThreadID, l.PR.Host, l.PR.Repository, l.PR.Number)
		if err != nil || !found {
			return err
		}
		next, wake := syncedLink(prev, cur, pushedHere && headMovedAfterChecks(prev, cur), time.Now().UTC())
		notify = wake
		return tx.ThreadLinks().UpsertPullRequest(ctx, l.ThreadID, next)
	})
	if err != nil || !notify {
		return
	}
	notice := fmt.Sprintf(
		"Watched PR %s updated: state=%s, checks passed=%d pending=%d failed=%d, mergeable=%s, comments=%d, reviews=%d, reviewDecision=%s.",
		cur.URL, cur.State, cur.ChecksPassed, cur.ChecksPending, len(cur.ChecksFailed),
		cur.Mergeability, cur.CommentCount, cur.ReviewCount, cur.ReviewDecision,
	)
	_, _ = w.runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:    domain.NewBaseCommand(l.ThreadID, domain.CmdMessageDispatch),
		MessageID:      domain.NewMessageID(),
		Text:           notice,
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
		CreatedBy:      domain.ActorSystem,
		CreationSource: domain.CreationSourceSystem,
	})
}

func pushedFrom(ctx context.Context, cwd string, pr PullRequestReadResult) bool {
	return cwd != "" && (checkpoint.RefContains(ctx, cwd, "HEAD", pr.HeadSHA) ||
		checkpoint.RefContains(ctx, cwd, "refs/heads/"+pr.HeadBranch, pr.HeadSHA))
}

func headMovedAfterChecks(prev domain.ThreadLinkedPullRequest, cur PullRequestReadResult) bool {
	return !prev.Watching && prev.WatchUntil == domain.PullRequestWatchUntilChecks &&
		cur.State == domain.PullRequestStateOpen && prev.HeadSHA != "" && cur.HeadSHA != prev.HeadSHA
}

func checksState(pr PullRequestReadResult) domain.PullRequestChecksState {
	switch {
	case len(pr.ChecksFailed) > 0:
		return domain.PullRequestChecksFailed
	case pr.ChecksPending == 0 && pr.ChecksPassed > 0:
		return domain.PullRequestChecksPassed
	default:
		return domain.PullRequestChecksPending
	}
}

func knownMergeability(mergeability string) string {
	if mergeability == "unknown" {
		return ""
	}
	return mergeability
}

func syncedLink(prev domain.ThreadLinkedPullRequest, cur PullRequestReadResult, rewatch bool, now time.Time) (domain.ThreadLinkedPullRequest, bool) {
	watching := prev.Watching || rewatch
	checks := checksState(cur)
	prevState := domain.PullRequestStateOpen
	if prev.State != nil {
		prevState = *prev.State
	}
	headMoved := cur.HeadSHA != "" && prev.HeadSHA != "" && cur.HeadSHA != prev.HeadSHA
	mergeability := knownMergeability(cur.Mergeability)
	checksNews := (checks != prev.LastChecks || headMoved) && checks != domain.PullRequestChecksPending
	activityNews := mergeability != "" && mergeability != prev.LastMergeability ||
		cur.CommentCount != prev.LastCommentCount ||
		cur.ReviewCount != prev.LastReviewCount ||
		cur.ReviewDecision != prev.LastReviewDecision
	firstReadNews := checks != domain.PullRequestChecksPending || mergeability == "conflicting"
	notify := watching && (cur.State != prevState || prev.LastPolledAt == nil && firstReadNews || prev.LastPolledAt != nil && (checksNews || activityNews))
	terminal := cur.State == domain.PullRequestStateMerged || cur.State == domain.PullRequestStateClosed
	checksDone := prev.WatchUntil == domain.PullRequestWatchUntilChecks && checks != domain.PullRequestChecksPending
	state, draft := cur.State, cur.IsDraft
	next := prev
	next.URL = cmp.Or(cur.URL, prev.URL)
	next.State = &state
	next.Title = cur.Title
	next.HeadBranch = cur.HeadBranch
	next.BaseBranch = cur.BaseBranch
	next.HeadSHA = cur.HeadSHA
	next.IsDraft = &draft
	next.LastChecks = checks
	next.LastMergeability = cmp.Or(mergeability, prev.LastMergeability)
	next.LastCommentCount = cur.CommentCount
	next.LastReviewCount = cur.ReviewCount
	next.LastReviewDecision = cur.ReviewDecision
	next.LastPolledAt = &now
	next.ClosedAt = cur.ClosedAt
	next.MergedAt = cur.MergedAt
	next.Watching = watching && !terminal && !checksDone
	return next, notify
}

func (pr PullRequestReadResult) Watch(previous domain.ThreadLinkedPullRequest, until domain.PullRequestWatchUntil, now time.Time) domain.ThreadLinkedPullRequest {
	goal := cmp.Or(until, domain.PullRequestWatchUntilChecks)
	if previous.Watching {
		updated := previous
		updated.WatchUntil = cmp.Or(until, previous.WatchUntil)
		if updated.WatchUntil == domain.PullRequestWatchUntilChecks && checksState(pr) != domain.PullRequestChecksPending {
			current, _ := syncedLink(updated, pr, false, now)
			return current
		}
		return updated
	}
	link, _ := syncedLink(domain.ThreadLinkedPullRequest{
		Host: pr.Host, Repository: pr.Repository, Number: pr.Number, Source: "agent",
		Watching: true, WatchStartedAt: &now, WatchUntil: goal,
	}, pr, false, now)
	return link
}
