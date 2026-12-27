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
	store          *store.Store
	dispatch       func(context.Context, domain.Command) (domain.CommandReceipt, error)
	loadProjection func(context.Context, domain.ThreadID) (domain.ThreadProjection, bool, error)
	rules          config.SettlementConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newSettlementSweeper(st *store.Store, engine *orchestrator.Engine, rules config.SettlementConfig) *settlementSweeper {
	return &settlementSweeper{
		store:          st,
		dispatch:       engine.Dispatch,
		loadProjection: st.Projections().Get,
		rules:          rules,
	}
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
	inactivityDays := s.rules.EffectiveAfterDays()
	settleOnPRTerminal := s.rules.EffectiveSettleOnPullRequestTerminal()
	for _, shell := range shells {
		if ctx.Err() != nil {
			return
		}
		cmd := domain.ThreadAutoSettleCommand{
			InactivityDays:              inactivityDays,
			SettleOnPullRequestTerminal: settleOnPRTerminal,
			KeepThreadsWithPullRequests: s.rules.KeepThreadsWithPullRequests,
			PullRequests:                prsByThread[shell.ID],
		}
		if !orchestrator.EvaluateAutoSettlementShell(shell, cmd, now) {
			continue
		}
		proj, found, err := s.loadProjection(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		cmd.BaseCommand = domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: shell.ID, Type: domain.CmdThreadAutoSettle}
		if orchestrator.EvaluateAutoSettlement(proj, cmd, now) {
			_, _ = s.dispatch(ctx, cmd)
		}
	}
}
