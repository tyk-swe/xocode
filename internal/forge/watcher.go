package forge

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const watchPollInterval = 60 * time.Second

type Watcher struct {
	store  *store.Store
	engine *orchestrator.Engine
	client Client

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewWatcher(st *store.Store, engine *orchestrator.Engine, client Client) *Watcher {
	return &Watcher{store: st, engine: engine, client: client}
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
	watched, err := w.store.ThreadLinks().ListWatchedPullRequests(ctx)
	if err != nil {
		return
	}
	for _, entry := range watched {
		if ctx.Err() != nil {
			return
		}
		target := PullRequestIdentity{
			Host:       entry.PR.Host,
			Repository: entry.PR.Repository,
			Number:     entry.PR.Number,
			URL:        entry.PR.URL,
		}
		cur, err := w.client.ReadPR(ctx, "", target, nil)
		if err != nil {
			continue
		}
		prevState := domain.PullRequestStateOpen
		if entry.PR.State != nil {
			prevState = *entry.PR.State
		}
		curChecks := domain.PullRequestChecksPending
		if len(cur.ChecksFailed) > 0 {
			curChecks = domain.PullRequestChecksFailed
		} else if cur.ChecksPending == 0 && cur.ChecksPassed > 0 {
			curChecks = domain.PullRequestChecksPassed
		}
		stateChanged := cur.State != prevState
		checksChanged := curChecks != entry.PR.LastChecks || (cur.HeadSHA != "" && entry.PR.HeadSHA != "" && cur.HeadSHA != entry.PR.HeadSHA)
		var shouldNotify bool
		if entry.PR.LastPolledAt == nil {
			shouldNotify = stateChanged || curChecks != domain.PullRequestChecksPending || cur.Mergeability == "conflicting"
		} else {
			mergeabilityChanged := cur.Mergeability != "" && cur.Mergeability != entry.PR.LastMergeability
			commentsChanged := cur.CommentCount != entry.PR.LastCommentCount
			reviewsChanged := cur.ReviewCount != entry.PR.LastReviewCount
			decisionChanged := cur.ReviewDecision != entry.PR.LastReviewDecision
			shouldNotify = stateChanged ||
				(checksChanged && curChecks != domain.PullRequestChecksPending) ||
				mergeabilityChanged || commentsChanged || reviewsChanged || decisionChanged
		}
		now := time.Now().UTC()
		state := cur.State
		entry.PR.State = &state
		entry.PR.HeadSHA = cur.HeadSHA
		entry.PR.LastChecks = curChecks
		entry.PR.LastMergeability = cur.Mergeability
		entry.PR.LastCommentCount = cur.CommentCount
		entry.PR.LastReviewCount = cur.ReviewCount
		entry.PR.LastReviewDecision = cur.ReviewDecision
		entry.PR.LastPolledAt = &now
		entry.PR.ClosedAt = cur.ClosedAt
		entry.PR.MergedAt = cur.MergedAt
		if cur.State == domain.PullRequestStateMerged || cur.State == domain.PullRequestStateClosed {
			entry.PR.Watching = false
		} else if entry.PR.WatchUntil == domain.PullRequestWatchUntilChecks && curChecks != domain.PullRequestChecksPending {
			entry.PR.Watching = false
		}
		_ = w.store.ThreadLinks().UpsertPullRequest(ctx, entry.ThreadID, entry.PR)
		if !shouldNotify {
			continue
		}

		notice := fmt.Sprintf(
			"Watched PR %s updated: state=%s, checks passed=%d pending=%d failed=%d, mergeable=%s, comments=%d, reviews=%d, reviewDecision=%s.",
			cur.URL, cur.State, cur.ChecksPassed, cur.ChecksPending, len(cur.ChecksFailed),
			cur.Mergeability, cur.CommentCount, cur.ReviewCount, cur.ReviewDecision,
		)
		_, _ = w.engine.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  entry.ThreadID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:      domain.NewMessageID(),
			Text:           notice,
			DispatchMode:   domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
			CreatedBy:      domain.ActorSystem,
			CreationSource: domain.CreationSourceSystem,
		})
	}
}
