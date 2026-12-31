package app

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type ProviderAutoUpdateEntry struct {
	InstanceID      domain.ProviderInstanceID `json:"instanceId"`
	Driver          domain.ProviderDriverKind `json:"driver"`
	PreviousVersion string                    `json:"previousVersion,omitempty"`
	Version         string                    `json:"version,omitempty"`
	Upgraded        bool                      `json:"upgraded"`
	SkippedReason   string                    `json:"skippedReason,omitempty"`
	Error           string                    `json:"error,omitempty"`
}

type ProviderAutoUpdateResult struct {
	RanAt   time.Time                 `json:"ranAt"`
	Entries []ProviderAutoUpdateEntry `json:"entries,omitempty"`
}

type providerAutoUpdater struct {
	app         *App
	coordinator *provider.UpgradeCoordinator
	now         func() time.Time

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	last   *ProviderAutoUpdateResult
}

func newProviderAutoUpdater(a *App, coord *provider.UpgradeCoordinator) *providerAutoUpdater {
	if coord == nil {
		coord = provider.NewUpgradeCoordinator(a.Config().HomeDir, a.acpRegistry.HTTP)
	}
	if coord.ActiveTurns == nil {
		coord.ActiveTurns = func(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) (bool, error) {
			return a.HasActiveProviderTurns(ctx, id, driver), nil
		}
	}
	nowFn := coord.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &providerAutoUpdater{
		app:         a,
		coordinator: coord,
		now:         nowFn,
	}
}

func (u *providerAutoUpdater) Start(ctx context.Context) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	u.cancel = cancel
	u.wg.Add(1)
	go u.loop(runCtx)
}

func (u *providerAutoUpdater) Close() {
	u.mu.Lock()
	cancel := u.cancel
	u.cancel = nil
	u.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	u.wg.Wait()
}

func (u *providerAutoUpdater) loop(ctx context.Context) {
	defer u.wg.Done()
	interval := u.app.Config().ProviderUpdates.EffectiveCheckInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			u.SweepNow(ctx)
		}
	}
}

func (u *providerAutoUpdater) SweepNow(ctx context.Context) ProviderAutoUpdateResult {
	cfg := u.app.Config()
	now := u.now()
	result := ProviderAutoUpdateResult{RanAt: now}
	if !cfg.ProviderUpdates.AutoUpdate {
		return result
	}
	soakWindow := cfg.ProviderUpdates.EffectiveSoakWindow()

	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		pcfg := cfg.Providers[id]
		if !pcfg.IsEnabled() {
			continue
		}
		spec, ok := provider.VendorCLISpecByDriver(pcfg.Driver)
		if !ok {
			continue
		}
		req := provider.VendorLifecycleRequest{
			InstanceID:     id,
			Spec:           spec,
			Binary:         cmp.Or(strings.TrimSpace(pcfg.Command), spec.Binary),
			ExtraArgs:      slices.Clone(pcfg.Args),
			UpgradeCommand: slices.Clone(pcfg.UpgradeCommand),
		}
		status := u.coordinator.CheckUpdate(ctx, req)
		if !status.Installed {
			continue
		}
		if status.CheckError != "" {
			result.Entries = append(result.Entries, ProviderAutoUpdateEntry{
				InstanceID:      id,
				Driver:          pcfg.Driver,
				PreviousVersion: status.InstalledVersion,
				Error:           status.CheckError,
			})
			continue
		}
		var publishedAt time.Time
		if status.LatestPublishedAt != nil {
			publishedAt = *status.LatestPublishedAt
		}
		decision := provider.ShouldAutoUpdate(provider.AutoUpdateDecisionInput{
			Enabled:          cfg.ProviderUpdates.AutoUpdate,
			Driver:           pcfg.Driver,
			ExecutablePath:   status.ExecutablePath,
			InstalledVersion: status.InstalledVersion,
			Candidate: provider.ReleaseInfo{
				Version:     status.LatestVersion,
				PublishedAt: publishedAt,
			},
			HasActiveTurns: u.app.HasActiveProviderTurns(ctx, id, pcfg.Driver),
			SoakWindow:     soakWindow,
			Now:            now,
		})
		if !decision.Allow {
			result.Entries = append(result.Entries, ProviderAutoUpdateEntry{
				InstanceID:      id,
				Driver:          pcfg.Driver,
				PreviousVersion: status.InstalledVersion,
				Version:         status.LatestVersion,
				SkippedReason:   decision.Reason,
			})
			continue
		}
		req.TargetVersion = status.LatestVersion
		upgraded, err := u.coordinator.Upgrade(ctx, req)
		if err != nil {
			result.Entries = append(result.Entries, ProviderAutoUpdateEntry{
				InstanceID:      id,
				Driver:          pcfg.Driver,
				PreviousVersion: status.InstalledVersion,
				Version:         status.LatestVersion,
				Error:           err.Error(),
			})
			continue
		}
		if upgraded.Upgraded {
			u.app.probeCacheMu.Lock()
			delete(u.app.probeCache, id)
			u.app.probeCacheMu.Unlock()
		}
		result.Entries = append(result.Entries, ProviderAutoUpdateEntry{
			InstanceID:      id,
			Driver:          pcfg.Driver,
			PreviousVersion: upgraded.PreviousVersion,
			Version:         upgraded.Version,
			Upgraded:        upgraded.Upgraded,
		})
	}

	u.mu.Lock()
	u.last = &result
	u.mu.Unlock()
	return result
}

func (a *App) HasActiveProviderTurns(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) bool {
	if a == nil {
		return false
	}
	if a.engine != nil && a.engine.HasActiveProvider(id, driver) {
		return true
	}
	if a.store == nil {
		return false
	}
	var count int
	if id != "" {
		if err := a.store.DB().QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM thread_projections WHERE deleted_at IS NULL AND active_run_id IS NOT NULL AND provider_instance_id = ?",
			string(id),
		).Scan(&count); err == nil && count > 0 {
			return true
		}
	}
	if driver != "" {
		cfg := a.Config()
		for provID, pcfg := range cfg.Providers {
			if pcfg.Driver != driver || provID == id {
				continue
			}
			if err := a.store.DB().QueryRowContext(
				ctx,
				"SELECT COUNT(*) FROM thread_projections WHERE deleted_at IS NULL AND active_run_id IS NOT NULL AND provider_instance_id = ?",
				string(provID),
			).Scan(&count); err == nil && count > 0 {
				return true
			}
		}
	}
	return false
}

func (a *App) SweepProviderAutoUpdates(ctx context.Context) ProviderAutoUpdateResult {
	if a == nil || a.autoUpdater == nil {
		return ProviderAutoUpdateResult{}
	}
	return a.autoUpdater.SweepNow(ctx)
}

func WithVendorUpgradeCoordinator(coord *provider.UpgradeCoordinator) Option {
	return func(c *openConfig) {
		c.vendorUpgrader = coord
	}
}

var _ config.ProviderUpdatesConfig
