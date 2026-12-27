package forge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"golang.org/x/sync/errgroup"
)

const (
	watchPollInterval       = 60 * time.Second
	branchLinkSource        = domain.PRLinkBranch
	maxWatchRepoConcurrency = 4
)

type WatcherOption func(*Watcher)

type PollHook func(ctx context.Context, projects []domain.Project)

func WithPollHook(fn PollHook) WatcherOption {
	return func(w *Watcher) {
		if fn != nil {
			w.pollHooks = append(w.pollHooks, fn)
		}
	}
}

type Watcher struct {
	store     *store.Store
	threads   *orchestrator.Threads
	runs      *orchestrator.Runs
	client    Client
	now       func() time.Time
	pollHooks []PollHook

	mu             sync.Mutex
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	hostCooldownTo map[string]time.Time
}

func NewWatcher(st *store.Store, threads *orchestrator.Threads, runs *orchestrator.Runs, client Client, opts ...WatcherOption) *Watcher {
	w := &Watcher{
		store:          st,
		threads:        threads,
		runs:           runs,
		client:         client,
		now:            func() time.Time { return time.Now().UTC() },
		hostCooldownTo: map[string]time.Time{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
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
	for _, hook := range w.pollHooks {
		if ctx.Err() != nil {
			return
		}
		hook(ctx, projects)
	}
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
		if l.PR.Source != domain.PRLinkAgent && (l.PR.State == nil || *l.PR.State == domain.PullRequestStateOpen) {
			linked[threadBranch{l.ThreadID, l.PR.HeadBranch}] = true
		}
	}
	byProject := map[domain.ProjectID][]domain.ThreadShell{}
	for _, s := range shells {
		if s.Branch != "" && roots[s.ProjectID] != "" && !linked[threadBranch{s.ID, s.Branch}] {
			byProject[s.ProjectID] = append(byProject[s.ProjectID], s)
		}
	}
	type projectFetch struct {
		root    string
		threads []domain.ThreadShell
		prs     []PullRequestReadResult
	}
	fetches := make([]projectFetch, 0, len(byProject))
	for projectID, threads := range byProject {
		fetches = append(fetches, projectFetch{
			root:    roots[projectID],
			threads: threads,
		})
	}
	var g errgroup.Group
	g.SetLimit(maxWatchRepoConcurrency)
	for i := range fetches {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			f := &fetches[i]
			if host := w.projectHost(ctx, f.root, f.threads, links); w.isHostRateLimited(host) {
				return nil
			}
			branches := make([]string, 0, len(f.threads))
			for _, t := range f.threads {
				branches = append(branches, t.Branch)
			}
			slices.Sort(branches)
			prs, err := w.client.ReadPRs(ctx, f.root, PullRequestBatch{HeadBranches: slices.Compact(branches)})
			if err != nil {
				var rl *RateLimitError
				if errors.As(err, &rl) && rl.Host != "" {
					w.recordHostRateLimit(rl.Host, rl.ResetAt, nil)
				}
				if len(prs) == 0 {
					return nil
				}
			}
			f.prs = prs
			return nil
		})
	}
	_ = g.Wait()
	for _, f := range fetches {
		for _, pr := range f.prs {
			for _, t := range f.threads {
				if t.Branch == pr.HeadBranch {
					w.link(ctx, t.ID, pr)
				}
			}
		}
	}
}

func (w *Watcher) projectHost(ctx context.Context, root string, threads []domain.ThreadShell, links []store.ThreadPullRequestLink) string {
	for _, t := range threads {
		for _, l := range links {
			if l.ThreadID == t.ID && l.PR.Host != "" {
				return l.PR.Host
			}
		}
	}
	if root == "" {
		return ""
	}
	raw, err := originRemote(ctx, root)
	if err != nil {
		return ""
	}
	remote, err := ParseRemote(raw)
	if err != nil {
		return ""
	}
	return remote.Host
}

func (w *Watcher) link(ctx context.Context, threadID domain.ThreadID, pr PullRequestReadResult) {
	_ = w.store.WithTx(ctx, func(tx *store.Tx) error {
		current, found, err := tx.ThreadLinks().GetPullRequest(ctx, threadID, pr.Host, pr.Repository, pr.Number)
		if err != nil || found && current.Source != domain.PRLinkAgent {
			return err
		}
		if found {
			current.Source = branchLinkSource
			return tx.ThreadLinks().UpsertPullRequest(ctx, threadID, current)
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
	type repoFetch struct {
		repo      repository
		group     []store.ThreadPullRequestLink
		prs       []PullRequestReadResult
		rateLimit *RateLimitError
	}
	fetches := make([]repoFetch, 0, len(due))
	for repo, group := range due {
		fetches = append(fetches, repoFetch{repo: repo, group: group})
	}
	var g errgroup.Group
	g.SetLimit(maxWatchRepoConcurrency)
	for i := range fetches {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			f := &fetches[i]
			if w.isHostRateLimited(f.repo.host) {
				return nil
			}
			numbers := make([]int, 0, len(f.group))
			for _, l := range f.group {
				numbers = append(numbers, l.PR.Number)
			}
			slices.Sort(numbers)
			groupCwd := ""
			for _, l := range f.group {
				if dir := cwds[l.ThreadID]; dir != "" {
					groupCwd = dir
					break
				}
			}
			known := PullRequestIdentity{Host: f.repo.host, Repository: f.repo.name, URL: f.group[0].PR.URL}
			prs, err := w.client.ReadPRs(ctx, groupCwd, PullRequestBatch{PullRequestIdentity: known, Numbers: slices.Compact(numbers)})
			f.prs = prs
			if err != nil {
				var rl *RateLimitError
				if errors.As(err, &rl) {
					w.recordHostRateLimit(cmp.Or(f.repo.host, rl.Host), rl.ResetAt, nil)
					f.rateLimit = rl
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	for _, f := range fetches {
		if f.rateLimit != nil {
			w.recordHostRateLimit(cmp.Or(f.repo.host, f.rateLimit.Host), f.rateLimit.ResetAt, f.group)
		}
		for _, l := range f.group {
			if i := slices.IndexFunc(f.prs, func(pr PullRequestReadResult) bool { return pr.Number == l.PR.Number }); i >= 0 {
				w.apply(ctx, l, f.prs[i], cwds[l.ThreadID])
			}
		}
	}
}

func (w *Watcher) isHostRateLimited(host string) bool {
	if host == "" {
		return false
	}
	key := strings.ToLower(host)
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	until, ok := w.hostCooldownTo[key]
	if ok && !now.Before(until) {
		delete(w.hostCooldownTo, key)
		return false
	}
	return ok
}

func (w *Watcher) recordHostRateLimit(host string, resetAt time.Time, group []store.ThreadPullRequestLink) {
	now := w.now()
	if host != "" && resetAt.After(now) {
		key := strings.ToLower(host)
		w.mu.Lock()
		if prev, ok := w.hostCooldownTo[key]; !ok || resetAt.After(prev) {
			w.hostCooldownTo[key] = resetAt
		}
		w.mu.Unlock()
	}
	for _, l := range group {
		_ = w.store.WithTx(context.Background(), func(tx *store.Tx) error {
			prev, found, err := tx.ThreadLinks().GetPullRequest(context.Background(), l.ThreadID, l.PR.Host, l.PR.Repository, l.PR.Number)
			if err != nil || !found {
				return err
			}
			prev.LastRateLimitedAt = &now
			return tx.ThreadLinks().UpsertPullRequest(context.Background(), l.ThreadID, prev)
		})
	}
}

func watchNotificationKey(threadID domain.ThreadID, prev domain.ThreadLinkedPullRequest, cur PullRequestReadResult) string {
	raw, _ := json.Marshal(struct {
		ThreadID             domain.ThreadID                  `json:"threadId"`
		Host                 string                           `json:"host"`
		Repository           string                           `json:"repository"`
		Number               int                              `json:"number"`
		PrevGeneration       int64                            `json:"prevGeneration"`
		WatchStartedAt       *time.Time                       `json:"watchStartedAt,omitempty"`
		PrevState            *domain.PullRequestState         `json:"prevState,omitempty"`
		PrevHead             string                           `json:"prevHead,omitempty"`
		PrevChecks           domain.PullRequestChecksState    `json:"prevChecks,omitempty"`
		PrevPending          int                              `json:"prevPending,omitempty"`
		PrevFailed           []string                         `json:"prevFailed,omitempty"`
		PrevAwaitingApproval []string                         `json:"prevAwaitingApproval,omitempty"`
		PrevMergeability     string                           `json:"prevMergeability,omitempty"`
		PrevDecision         string                           `json:"prevDecision,omitempty"`
		PrevComments         int                              `json:"prevComments,omitempty"`
		PrevReviews          int                              `json:"prevReviews,omitempty"`
		PrevRemarks          []domain.PullRequestRemarkDigest `json:"prevRemarks,omitempty"`
		CurState             domain.PullRequestState          `json:"curState"`
		CurHead              string                           `json:"curHead,omitempty"`
		CurChecks            domain.PullRequestChecksState    `json:"curChecks,omitempty"`
		CurPending           int                              `json:"curPending,omitempty"`
		CurFailed            []string                         `json:"curFailed,omitempty"`
		CurAwaitingApproval  []string                         `json:"curAwaitingApproval,omitempty"`
		CurMergeability      string                           `json:"curMergeability,omitempty"`
		CurDecision          string                           `json:"curDecision,omitempty"`
		CurComments          int                              `json:"curComments,omitempty"`
		CurReviews           int                              `json:"curReviews,omitempty"`
		CurRemarks           []domain.PullRequestRemarkDigest `json:"curRemarks,omitempty"`
	}{
		ThreadID:             threadID,
		Host:                 cur.Host,
		Repository:           cur.Repository,
		Number:               cur.Number,
		PrevGeneration:       prev.WatchGeneration,
		WatchStartedAt:       prev.WatchStartedAt,
		PrevState:            prev.State,
		PrevHead:             prev.HeadSHA,
		PrevChecks:           prev.LastChecks,
		PrevPending:          prev.LastChecksPending,
		PrevFailed:           sortedUniqueStrings(prev.LastFailedChecks),
		PrevAwaitingApproval: sortedUniqueStrings(prev.LastAwaitingApprovalChecks),
		PrevMergeability:     prev.LastMergeability,
		PrevDecision:         prev.LastReviewDecision,
		PrevComments:         prev.LastCommentCount,
		PrevReviews:          prev.LastReviewCount,
		PrevRemarks:          externalRemarks(prev.LastRemarks, cmp.Or(cur.Viewer, prev.LastViewer)),
		CurState:             cur.State,
		CurHead:              cur.HeadSHA,
		CurChecks:            checksState(cur),
		CurPending:           cur.ChecksPending,
		CurFailed:            sortedUniqueStrings(cur.ChecksFailed),
		CurAwaitingApproval:  sortedUniqueStrings(cur.ChecksAwaitingApproval),
		CurMergeability:      knownMergeability(cur.Mergeability),
		CurDecision:          cur.ReviewDecision,
		CurComments:          cur.CommentCount,
		CurReviews:           cur.ReviewCount,
		CurRemarks:           externalRemarks(cur.Remarks, cmp.Or(cur.Viewer, prev.LastViewer)),
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

func (w *Watcher) nextNotificationCommand(ctx context.Context, key string) (cmdID domain.CommandID, alreadyDelivered bool, err error) {
	for attempt := 0; ; attempt++ {
		candidate := domain.CommandID(fmt.Sprintf("cmd_prwatch_%s_%d", key, attempt))
		receipt, found, err := w.store.Receipts().GetByCommandID(ctx, candidate)
		if err != nil {
			return "", false, err
		}
		if !found {
			return candidate, false, nil
		}
		if receipt.Status == domain.ReceiptAccepted {
			return candidate, true, nil
		}
	}
}

func sameWatchVersion(a, b domain.ThreadLinkedPullRequest) bool {
	if a.WatchGeneration != b.WatchGeneration {
		return false
	}
	if (a.WatchStartedAt == nil) != (b.WatchStartedAt == nil) {
		return false
	}
	return a.WatchStartedAt == nil || a.WatchStartedAt.Equal(*b.WatchStartedAt)
}

func (w *Watcher) apply(ctx context.Context, l store.ThreadPullRequestLink, cur PullRequestReadResult, cwd string) {
	pushedHere := headMovedAfterChecks(l.PR, cur) && pushedFrom(ctx, cwd, cur)
	now := w.now()
	prev, found, err := w.store.ThreadLinks().GetPullRequest(ctx, l.ThreadID, l.PR.Host, l.PR.Repository, l.PR.Number)
	if err != nil || !found || !sameWatchVersion(prev, l.PR) {
		return
	}
	_, notify := syncedLink(prev, cur, pushedHere && headMovedAfterChecks(prev, cur), now)
	if notify {
		key := watchNotificationKey(l.ThreadID, prev, cur)
		cmdID, delivered, err := w.nextNotificationCommand(ctx, key)
		if err != nil {
			return
		}
		if !delivered {
			notice := fmt.Sprintf(
				"Watched PR %s updated: state=%s, checks passed=%d pending=%d failed=%d awaitingApproval=%d, mergeable=%s, comments=%d, reviews=%d, reviewDecision=%s.",
				cur.URL, cur.State, cur.ChecksPassed, cur.ChecksPending, len(cur.ChecksFailed), len(cur.ChecksAwaitingApproval),
				cur.Mergeability, cur.CommentCount, cur.ReviewCount, cur.ReviewDecision,
			)
			if _, err := w.runs.SendMessage(ctx, domain.MessageDispatchCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: cmdID,
					ThreadID:  l.ThreadID,
					Type:      domain.CmdMessageDispatch,
				},
				MessageID:         domain.NewMessageID(),
				Text:              notice,
				Notification:      true,
				DispatchMode:      domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
				CreatedBy:         domain.ActorSystem,
				CreationSource:    domain.CreationSourceSystem,
				PermissionCeiling: prev.WatchPermissionCeiling,
			}); err != nil {
				return
			}
		}
	}
	_ = w.store.WithTx(ctx, func(tx *store.Tx) error {
		current, ok, err := tx.ThreadLinks().GetPullRequest(ctx, l.ThreadID, l.PR.Host, l.PR.Repository, l.PR.Number)
		if err != nil || !ok || !sameWatchVersion(current, prev) {
			return err
		}
		next, stillNotify := syncedLink(current, cur, pushedHere && headMovedAfterChecks(current, cur), now)
		if stillNotify && !notify {
			return nil
		}
		return tx.ThreadLinks().UpsertPullRequest(ctx, l.ThreadID, next)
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
	case len(pr.ChecksAwaitingApproval) > 0:
		return domain.PullRequestChecksAwaitingApproval
	case pr.ChecksPending == 0 && pr.ChecksPassed > 0:
		return domain.PullRequestChecksPassed
	default:
		return domain.PullRequestChecksPending
	}
}

func allChecksFinished(pr PullRequestReadResult) bool {
	return pr.ChecksPending == 0 && len(pr.ChecksAwaitingApproval) == 0 && (pr.ChecksPassed > 0 || len(pr.ChecksFailed) > 0)
}

func sortedUniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return slices.Compact(out)
}

func normalizedRemarks(remarks []domain.PullRequestRemarkDigest) []domain.PullRequestRemarkDigest {
	if len(remarks) == 0 {
		return nil
	}
	byID := make(map[string]domain.PullRequestRemarkDigest, len(remarks))
	for _, r := range remarks {
		if r.ID == "" {
			continue
		}
		if prev, exists := byID[r.ID]; !exists || r.UpdatedAt > prev.UpdatedAt {
			byID[r.ID] = r
		}
	}
	if len(byID) == 0 {
		return nil
	}
	out := make([]domain.PullRequestRemarkDigest, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b domain.PullRequestRemarkDigest) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func externalRemarks(remarks []domain.PullRequestRemarkDigest, viewer string) []domain.PullRequestRemarkDigest {
	all := normalizedRemarks(remarks)
	if viewer == "" || len(all) == 0 {
		return all
	}
	return slices.DeleteFunc(slices.Clone(all), func(r domain.PullRequestRemarkDigest) bool {
		return strings.EqualFold(r.Author, viewer)
	})
}

func viewerRemarks(remarks []domain.PullRequestRemarkDigest, viewer string) []domain.PullRequestRemarkDigest {
	if viewer == "" || len(remarks) == 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(normalizedRemarks(remarks)), func(r domain.PullRequestRemarkDigest) bool {
		return !strings.EqualFold(r.Author, viewer)
	})
}

func hasNewOrEditedRemark(prev, cur []domain.PullRequestRemarkDigest) bool {
	if len(cur) == 0 {
		return false
	}
	prevByID := make(map[string]string, len(prev))
	for _, r := range prev {
		prevByID[r.ID] = r.UpdatedAt
	}
	for _, r := range cur {
		oldUpdated, ok := prevByID[r.ID]
		if !ok || r.UpdatedAt != oldUpdated {
			return true
		}
	}
	return false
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
	failedChecks := sortedUniqueStrings(cur.ChecksFailed)
	prevFailed := sortedUniqueStrings(prev.LastFailedChecks)
	awaitingApprovalChecks := sortedUniqueStrings(cur.ChecksAwaitingApproval)
	prevAwaitingApproval := sortedUniqueStrings(prev.LastAwaitingApprovalChecks)
	if headMoved {
		prevFailed = nil
		prevAwaitingApproval = nil
	}
	newFailures := slices.ContainsFunc(failedChecks, func(name string) bool {
		return !slices.Contains(prevFailed, name)
	})
	newAwaitingApproval := slices.ContainsFunc(awaitingApprovalChecks, func(name string) bool {
		return !slices.Contains(prevAwaitingApproval, name)
	})
	finishedNow := allChecksFinished(cur)
	checksFinishedAfterPending := finishedNow && (prev.LastChecksPending > 0 || len(prevAwaitingApproval) > 0 || prev.LastChecks == domain.PullRequestChecksPending || prev.LastChecks == domain.PullRequestChecksAwaitingApproval || headMoved)
	checksStatusChanged := checks != prev.LastChecks && checks != domain.PullRequestChecksPending
	checksNews := newFailures || newAwaitingApproval || checksStatusChanged || (checksFinishedAfterPending && checks != domain.PullRequestChecksPending)

	viewer := cmp.Or(cur.Viewer, prev.LastViewer)
	curExt := externalRemarks(cur.Remarks, viewer)
	prevExt := externalRemarks(prev.LastRemarks, viewer)
	curSelf := viewerRemarks(cur.Remarks, viewer)
	prevSelf := viewerRemarks(prev.LastRemarks, viewer)
	viewerActed := viewer != "" && ((prev.LastRemarksTracked && hasNewOrEditedRemark(prevSelf, curSelf)) ||
		(!prev.LastRemarksTracked && prev.LastPolledAt != nil && hasRemarkAfter(curSelf, *prev.LastPolledAt)))
	var remarksNews bool
	switch {
	case cur.Remarks != nil && prev.LastRemarksTracked:
		remarksNews = hasNewOrEditedRemark(prevExt, curExt)
	case cur.Remarks != nil:
		if prev.LastPolledAt != nil {
			remarksNews = hasRemarkAfter(curExt, *prev.LastPolledAt)
		} else {
			remarksNews = (cur.CommentCount != prev.LastCommentCount || cur.ReviewCount != prev.LastReviewCount) && len(curExt) > 0
		}
	default:
		remarksNews = cur.CommentCount != prev.LastCommentCount || cur.ReviewCount != prev.LastReviewCount
	}
	decisionNews := cur.ReviewDecision != prev.LastReviewDecision && !(viewerActed && !remarksNews)
	activityNews := mergeability != "" && mergeability != prev.LastMergeability ||
		remarksNews ||
		decisionNews
	firstReadNews := checks != domain.PullRequestChecksPending || mergeability == "conflicting"
	notify := watching && (cur.State != prevState || prev.LastPolledAt == nil && firstReadNews || prev.LastPolledAt != nil && (checksNews || activityNews))
	terminal := cur.State == domain.PullRequestStateMerged || cur.State == domain.PullRequestStateClosed
	checksDone := prev.WatchUntil == domain.PullRequestWatchUntilChecks && finishedNow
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
	next.LastChecksPending = cur.ChecksPending
	next.LastFailedChecks = failedChecks
	next.LastAwaitingApprovalChecks = awaitingApprovalChecks
	next.LastMergeability = cmp.Or(mergeability, prev.LastMergeability)
	next.LastCommentCount = cur.CommentCount
	next.LastReviewCount = cur.ReviewCount
	next.LastReviewDecision = cur.ReviewDecision
	if cur.Remarks != nil {
		next.LastRemarks = normalizedRemarks(cur.Remarks)
		next.LastRemarksTracked = true
	}
	if viewer != "" {
		next.LastViewer = viewer
	}
	next.LastRateLimitedAt = nil
	next.WatchGeneration = prev.WatchGeneration + 1
	next.LastPolledAt = &now
	next.ClosedAt = cur.ClosedAt
	next.MergedAt = cur.MergedAt
	next.Watching = watching && !terminal && !checksDone
	return next, notify
}

func hasRemarkAfter(remarks []domain.PullRequestRemarkDigest, after time.Time) bool {
	for _, r := range remarks {
		if t, err := time.Parse(time.RFC3339, r.UpdatedAt); err == nil && t.After(after) {
			return true
		}
	}
	return false
}

func (pr PullRequestReadResult) Watch(previous domain.ThreadLinkedPullRequest, until domain.PullRequestWatchUntil, now time.Time) domain.ThreadLinkedPullRequest {
	goal := cmp.Or(until, domain.PullRequestWatchUntilChecks)
	if previous.Watching {
		updated := previous
		updated.WatchUntil = cmp.Or(until, previous.WatchUntil)
		if updated.WatchUntil == domain.PullRequestWatchUntilChecks && allChecksFinished(pr) {
			current, _ := syncedLink(updated, pr, false, now)
			return current
		}
		updated.WatchGeneration = previous.WatchGeneration + 1
		return updated
	}
	link, _ := syncedLink(domain.ThreadLinkedPullRequest{
		Host: pr.Host, Repository: pr.Repository, Number: pr.Number, Source: cmp.Or(previous.Source, domain.PRLinkAgent), LinkedAt: previous.LinkedAt,
		Watching: true, WatchStartedAt: &now, WatchUntil: goal,
		WatchGeneration: previous.WatchGeneration,
	}, pr, false, now)
	return link
}
