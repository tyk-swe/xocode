package app

import (
	"context"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/store"
)

type PruneResult struct {
	RanAt            time.Time `json:"ranAt"`
	PrunedOutboxRows int64     `json:"prunedOutboxRows"`
	PrunedThreads    int       `json:"prunedThreads"`
	PrunedToolItems  int       `json:"prunedToolItems"`
	PrunedEvents     int       `json:"prunedEvents"`
	BytesSaved       int64     `json:"bytesSaved"`
	AutoVacuum       string    `json:"autoVacuum,omitempty"`
	FreelistBytes    int64     `json:"freelistBytes,omitempty"`
	WALSizeBytes     int64     `json:"walSizeBytes,omitempty"`
	PagesReclaimed   int64     `json:"pagesReclaimed,omitempty"`
	DeferredByWAL    bool      `json:"deferredByWal,omitempty"`
}

type dbPruner struct {
	store *store.Store
	cfg   func() config.DiagnosticsConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	last   *PruneResult
}

func newDBPruner(st *store.Store, cfg func() config.DiagnosticsConfig) *dbPruner {
	return &dbPruner{store: st, cfg: cfg}
}

func (p *dbPruner) Start(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.wg.Add(1)
	go p.loop(runCtx)
}

func (p *dbPruner) Close() {
	p.mu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
}

func (p *dbPruner) LastResult() *PruneResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last == nil {
		return nil
	}
	cp := *p.last
	return &cp
}

func (p *dbPruner) loop(ctx context.Context) {
	defer p.wg.Done()
	interval := p.cfg().EffectivePruneInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = p.PruneNow(ctx)
		}
	}
}

func (p *dbPruner) PruneNow(ctx context.Context) (PruneResult, error) {
	diag := p.cfg()
	now := time.Now().UTC()
	outboxCutoff := now.Add(-diag.EffectiveOutboxRetention())
	toolCutoff := now.Add(-diag.EffectiveToolPayloadRetention())

	outboxRows, err := p.store.Outbox().PruneSettled(ctx, outboxCutoff)
	if err != nil {
		return PruneResult{}, err
	}
	toolRes, err := p.store.PruneOldToolPayloads(ctx, toolCutoff, store.DefaultPruneToolPayloadMaxBytes)
	if err != nil {
		return PruneResult{}, err
	}
	vacRes, err := p.store.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
		BatchPages:      diag.EffectiveIncrementalVacuumBatchPages(),
		MaxBatches:      store.DefaultIncrementalVacuumMaxBatches,
		RestInterval:    diag.EffectiveIncrementalVacuumRestInterval(),
		MaxWALSizeBytes: diag.EffectiveIncrementalVacuumMaxWALBytes(),
	})
	if err != nil {
		return PruneResult{}, err
	}

	res := PruneResult{
		RanAt:            now,
		PrunedOutboxRows: outboxRows,
		PrunedThreads:    toolRes.PrunedThreads,
		PrunedToolItems:  toolRes.PrunedItems,
		PrunedEvents:     toolRes.PrunedEvents,
		BytesSaved:       toolRes.BytesSaved + vacRes.BytesReclaimed,
		AutoVacuum:       vacRes.AutoVacuum.String(),
		FreelistBytes:    vacRes.FreelistBytes,
		WALSizeBytes:     vacRes.WALSizeBytes,
		PagesReclaimed:   vacRes.PagesReclaimed,
		DeferredByWAL:    vacRes.DeferredByWAL,
	}
	p.mu.Lock()
	p.last = &res
	p.mu.Unlock()
	return res, nil
}

func (a *App) PruneNow(ctx context.Context) (PruneResult, error) {
	if a.pruner == nil {
		return PruneResult{}, nil
	}
	return a.pruner.PruneNow(ctx)
}
