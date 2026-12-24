package app

import (
	"context"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/usage"
)

func (a *App) UsageLimits(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error) {
	return a.store.Usage().ListProviderQuotas(ctx, providerInstanceID)
}

func (a *App) UsageReport(ctx context.Context, query usage.Query) (usage.Report, error) {
	win, dur, err := usage.ParseWindow(string(query.Window))
	if err != nil {
		return usage.Report{}, err
	}
	now := time.Now().UTC()
	since := now.Add(-dur)
	records, err := a.store.Usage().ListUsageRecords(ctx, store.UsageFilter{
		Since:              since,
		Until:              &now,
		ProjectID:          query.ProjectID,
		ProviderInstanceID: query.ProviderInstanceID,
	})
	if err != nil {
		return usage.Report{}, err
	}
	return usage.Aggregate(records, win, since, now), nil
}
