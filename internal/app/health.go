package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
)

const healthCheckInterval = 30 * time.Second

type noticeHub struct {
	mu   sync.Mutex
	subs map[chan string]struct{}
}

func newNoticeHub() *noticeHub {
	return &noticeHub{subs: make(map[chan string]struct{})}
}

func (h *noticeHub) Subscribe() (<-chan string, func()) {
	ch := make(chan string, 16)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			close(ch)
			h.mu.Unlock()
		})
	}
}

func (h *noticeHub) Broadcast(msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
		}
	}
}

type hostMonitor struct {
	homeDir   string
	store     *store.Store
	keepAwake *service.KeepAwake
	notices   *noticeHub
	sampler   func(string) service.HostHealth

	mu           sync.Mutex
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	lastHealth   service.HostHealth
	lastWarnings string
}

func newHostMonitor(homeDir string, st *store.Store, ka *service.KeepAwake, notices *noticeHub) *hostMonitor {
	return &hostMonitor{
		homeDir:   homeDir,
		store:     st,
		keepAwake: ka,
		notices:   notices,
		sampler:   service.SampleHostHealth,
	}
}

func (m *hostMonitor) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(1)
	go m.loop(runCtx)
}

func (m *hostMonitor) Close() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
	if m.keepAwake != nil {
		m.keepAwake.Close()
	}
}

func (m *hostMonitor) loop(ctx context.Context) {
	defer m.wg.Done()
	m.checkOnce(ctx)
	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.checkOnce(ctx)
		}
	}
}

func (m *hostMonitor) checkOnce(ctx context.Context) {
	health := m.sampler(m.homeDir)
	m.recordHealth(health)
	m.syncKeepAwake(ctx)
}

func (m *hostMonitor) recordHealth(health service.HostHealth) {
	var msgs []string
	for _, w := range health.Warnings {
		msgs = append(msgs, w.Message)
	}
	joined := strings.Join(msgs, "; ")
	m.mu.Lock()
	m.lastHealth = health
	changed := joined != "" && joined != m.lastWarnings
	m.lastWarnings = joined
	m.mu.Unlock()
	if changed && m.notices != nil {
		m.notices.Broadcast(joined)
	}
}

func (m *hostMonitor) syncKeepAwake(ctx context.Context) {
	if m.keepAwake == nil {
		return
	}
	active := false
	if busy, err := m.store.Projections().ListShells(ctx, store.ThreadListFilter{Busy: true, IncludeSubagents: true, Limit: 1}); err == nil && len(busy) > 0 {
		active = true
	}
	if !active {
		if links, err := m.store.ThreadLinks().ListPullRequestLinks(ctx); err == nil {
			for _, link := range links {
				if link.PR.Watching {
					active = true
					break
				}
			}
		}
	}
	m.keepAwake.SetActive(active)
}

func (m *hostMonitor) LatestHealth() service.HostHealth {
	m.mu.Lock()
	h := m.lastHealth
	m.mu.Unlock()
	if h.SampledAt.IsZero() {
		return m.sampler(m.homeDir)
	}
	return h
}

func (a *App) EmitNotice(msg string) {
	if a.notices != nil {
		a.notices.Broadcast(msg)
	}
}

func (a *App) HostHealth() service.HostHealth {
	if a.monitor != nil {
		return a.monitor.LatestHealth()
	}
	return service.SampleHostHealth(a.Config().HomeDir)
}

func (a *App) KeepAwakeActive() bool {
	if a.keepAwake == nil {
		return false
	}
	return a.keepAwake.Active()
}

func (a *App) SyncKeepAwake(ctx context.Context) {
	if a.monitor != nil {
		a.monitor.syncKeepAwake(ctx)
	}
}
