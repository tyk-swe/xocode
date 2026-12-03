package forge

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type GuideRunner struct {
	store  *store.Store
	client Client

	mu      sync.Mutex
	running map[string]bool
}

func NewGuideRunner(st *store.Store, client Client) *GuideRunner {
	return &GuideRunner{
		store:   st,
		client:  client,
		running: make(map[string]bool),
	}
}

func guideKey(id PullRequestIdentity, headSHA string) string {
	return fmt.Sprintf("%s/%s#%d@%s", id.Host, id.Repository, id.Number, headSHA)
}

func (r *GuideRunner) StartGuide(ctx context.Context, cwd string, target PullRequestIdentity) (string, string) {
	pr, err := r.client.ReadPR(ctx, cwd, target, []string{"body"})
	if err != nil {
		return "failed", err.Error()
	}
	key := guideKey(pr.PullRequestIdentity, pr.HeadSHA)
	r.mu.Lock()
	if r.running[key] {
		r.mu.Unlock()
		return "running", ""
	}
	r.running[key] = true
	r.mu.Unlock()

	now := time.Now().UTC()
	_ = r.store.PRGuides().Upsert(ctx, store.PRGuideRecord{
		Host:       pr.Host,
		Repository: pr.Repository,
		Number:     pr.Number,
		HeadSHA:    pr.HeadSHA,
		Run: &domain.PullRequestReviewGuideRun{
			Status:    "running",
			HeadSHA:   pr.HeadSHA,
			StartedAt: now,
		},
		UpdatedAt: now,
	})

	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.running, key)
			r.mu.Unlock()
		}()
		doneAt := time.Now().UTC()
		guide := &domain.PullRequestReviewGuide{
			Host:       pr.Host,
			Repository: pr.Repository,
			Number:     pr.Number,
			HeadSHA:    pr.HeadSHA,
			Summary:    fmt.Sprintf("Review guide for %s (%s -> %s): %s", pr.Title, pr.HeadBranch, pr.BaseBranch, pr.Body),
			CreatedAt:  doneAt,
		}
		_ = r.store.PRGuides().Upsert(context.Background(), store.PRGuideRecord{
			Host:       pr.Host,
			Repository: pr.Repository,
			Number:     pr.Number,
			HeadSHA:    pr.HeadSHA,
			Guide:      guide,
			Run: &domain.PullRequestReviewGuideRun{
				Status:      "completed",
				HeadSHA:     pr.HeadSHA,
				StartedAt:   now,
				CompletedAt: &doneAt,
			},
			UpdatedAt: doneAt,
		})
	}()
	return "started", ""
}

func (r *GuideRunner) ReadGuide(ctx context.Context, cwd string, target PullRequestIdentity) (store.PRGuideRecord, string, bool, error) {
	currentHead := ""
	if pr, err := r.client.ReadPR(ctx, cwd, target, nil); err == nil {
		currentHead = pr.HeadSHA
		if pr.Host != "" {
			target.Host = pr.Host
		}
		if pr.Repository != "" {
			target.Repository = pr.Repository
		}
		if pr.Number > 0 {
			target.Number = pr.Number
		}
		if pr.URL != "" {
			target.URL = pr.URL
		}
	}
	rec, found, err := r.store.PRGuides().Get(ctx, target.Host, target.Repository, target.Number)
	if err != nil {
		return store.PRGuideRecord{}, "", false, err
	}
	if !found {
		return store.PRGuideRecord{
			Host:       target.Host,
			Repository: target.Repository,
			Number:     target.Number,
		}, currentHead, false, nil
	}
	stale := rec.Guide != nil && currentHead != "" && rec.Guide.HeadSHA != currentHead
	return rec, currentHead, stale, nil
}
