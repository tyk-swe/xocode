package app

import (
	"context"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const settlementSweepInterval = time.Minute

type settlementSweeper struct {
	store *store.Store
	auto  func(context.Context, domain.ThreadAutoSettleCommand) (domain.CommandReceipt, error)
	rules config.SettlementConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newSettlementSweeper(st *store.Store, engine *orchestrator.Engine, rules config.SettlementConfig) *settlementSweeper {
	return &settlementSweeper{store: st, auto: engine.AutoSettleThread, rules: rules}
}

func (s *settlementSweeper) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go s.loop(runCtx)
}

func (s *settlementSweeper) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *settlementSweeper) loop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(settlementSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepOnce(ctx)
		}
	}
}

func (s *settlementSweeper) sweepOnce(ctx context.Context) {
	shells, err := s.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
	if err != nil {
		return
	}
	links, err := s.store.ThreadLinks().ListPullRequestLinks(ctx)
	if err != nil {
		return
	}
	prsByThread := map[domain.ThreadID][]domain.ThreadLinkedPullRequest{}
	for _, link := range links {
		prsByThread[link.ThreadID] = append(prsByThread[link.ThreadID], link.PR)
	}
	now := time.Now().UTC()
	inactiveBefore := now.Add(-time.Duration(s.rules.EffectiveAfterDays() * float64(24*time.Hour)))
	for _, shell := range shells {
		if ctx.Err() != nil {
			return
		}
		prs := prsByThread[shell.ID]
		if shell.Settled || shell.PinnedAt != nil || shell.AutoSettleDisabled || (len(prs) == 0 && shell.UpdatedAt.After(inactiveBefore)) {
			continue
		}
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		cmd := domain.ThreadAutoSettleCommand{
			BaseCommand:                 domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: shell.ID, Type: domain.CmdThreadAutoSettle},
			InactivityDays:              s.rules.EffectiveAfterDays(),
			SettleOnPullRequestTerminal: s.rules.EffectiveSettleOnPullRequestTerminal(),
			KeepThreadsWithPullRequests: s.rules.KeepThreadsWithPullRequests,
			PullRequests:                prs,
		}
		if orchestrator.EvaluateAutoSettlement(proj, cmd, now) {
			_, _ = s.auto(ctx, cmd)
		}
	}
}
