package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type UsageStore struct {
	exec         dbExecutor
	quotaVersion *atomic.Uint64
}

type UsageFilter struct {
	Since              time.Time
	Until              *time.Time
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
}

func (s *UsageStore) UpsertUsageRecord(ctx context.Context, rec domain.UsageRecord) error {
	if strings.TrimSpace(rec.ID) == "" {
		return fmt.Errorf("usage store upsert record: empty id")
	}
	recordedAt := nowOrUTC(rec.RecordedAt)
	total := rec.TotalTokens
	if total <= 0 {
		total = rec.InputTokens + rec.OutputTokens
	}
	var cost any
	if rec.ReportedCostUSD != nil {
		cost = *rec.ReportedCostUSD
	}
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO usage_ledger (
			id, provider_instance_id, driver, model, project_id, thread_id,
			run_id, provider_turn_id, input_tokens, cached_input_tokens,
			output_tokens, reasoning_output_tokens, total_tokens,
			reported_cost_usd, recorded_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			provider_instance_id = excluded.provider_instance_id,
			driver = excluded.driver,
			model = CASE WHEN excluded.model != '' THEN excluded.model ELSE usage_ledger.model END,
			project_id = CASE WHEN excluded.project_id != '' THEN excluded.project_id ELSE usage_ledger.project_id END,
			thread_id = CASE WHEN excluded.thread_id != '' THEN excluded.thread_id ELSE usage_ledger.thread_id END,
			run_id = COALESCE(excluded.run_id, usage_ledger.run_id),
			provider_turn_id = COALESCE(excluded.provider_turn_id, usage_ledger.provider_turn_id),
			input_tokens = MAX(usage_ledger.input_tokens, excluded.input_tokens),
			cached_input_tokens = MAX(usage_ledger.cached_input_tokens, excluded.cached_input_tokens),
			output_tokens = MAX(usage_ledger.output_tokens, excluded.output_tokens),
			reasoning_output_tokens = MAX(usage_ledger.reasoning_output_tokens, excluded.reasoning_output_tokens),
			total_tokens = MAX(usage_ledger.total_tokens, excluded.total_tokens),
			reported_cost_usd = COALESCE(excluded.reported_cost_usd, usage_ledger.reported_cost_usd),
			recorded_at = excluded.recorded_at`,
		rec.ID,
		string(rec.ProviderInstanceID),
		string(rec.Driver),
		rec.Model,
		string(rec.ProjectID),
		string(rec.ThreadID),
		nullStringPtr(rec.RunID),
		nullStringPtr(rec.ProviderTurnID),
		max(0, rec.InputTokens),
		max(0, rec.CachedInputTokens),
		max(0, rec.OutputTokens),
		max(0, rec.ReasoningOutputTokens),
		max(0, total),
		cost,
		formatTime(recordedAt),
	)
	if err != nil {
		return fmt.Errorf("usage store upsert record (%s): %w", rec.ID, err)
	}
	return nil
}

func (s *UsageStore) ListUsageRecords(ctx context.Context, filter UsageFilter) ([]domain.UsageRecord, error) {
	var conds []string
	var args []any

	if !filter.Since.IsZero() {
		conds = append(conds, "recorded_at >= ?")
		args = append(args, formatTime(filter.Since))
	}
	if filter.Until != nil && !filter.Until.IsZero() {
		conds = append(conds, "recorded_at <= ?")
		args = append(args, formatTime(*filter.Until))
	}
	if filter.ProjectID != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, string(filter.ProjectID))
	}
	if filter.ProviderInstanceID != "" {
		conds = append(conds, "provider_instance_id = ?")
		args = append(args, string(filter.ProviderInstanceID))
	}

	query := `SELECT
		id, provider_instance_id, driver, model, project_id, thread_id,
		run_id, provider_turn_id, input_tokens, cached_input_tokens,
		output_tokens, reasoning_output_tokens, total_tokens,
		reported_cost_usd, recorded_at
	FROM usage_ledger`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY recorded_at DESC, id ASC"

	return queryRows(ctx, s.exec, "usage store list records", scanUsageRecord, query, args...)
}

func (s *UsageStore) PruneUsageRecords(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := s.exec.ExecContext(ctx, "DELETE FROM usage_ledger WHERE recorded_at < ?", formatTime(olderThan))
	if err != nil {
		return 0, fmt.Errorf("usage store prune records: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *UsageStore) UpsertProviderQuota(ctx context.Context, snap domain.RateLimitSnapshot) error {
	if snap.ProviderInstanceID == "" {
		return fmt.Errorf("usage store upsert provider quota: empty provider instance id")
	}
	snap.UpdatedAt = nowOrUTC(snap.UpdatedAt)

	existing, found, err := s.GetProviderQuota(ctx, snap.ProviderInstanceID)
	if err != nil {
		return err
	}
	if found {
		snap = mergeStoredQuota(existing, snap)
	}

	windows := snap.Windows
	if windows == nil {
		windows = []domain.QuotaWindow{}
	}
	windowsJSON, err := json.Marshal(windows)
	if err != nil {
		return fmt.Errorf("usage store marshal quota windows (%s): %w", snap.ProviderInstanceID, err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO provider_quotas (
			provider_instance_id, driver, limit_id, plan_type,
			status, overage_status, windows_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider_instance_id) DO UPDATE SET
			driver = excluded.driver,
			limit_id = excluded.limit_id,
			plan_type = excluded.plan_type,
			status = excluded.status,
			overage_status = excluded.overage_status,
			windows_json = excluded.windows_json,
			updated_at = excluded.updated_at`,
		string(snap.ProviderInstanceID),
		string(snap.Driver),
		snap.LimitID,
		snap.PlanType,
		snap.Status,
		snap.OverageStatus,
		string(windowsJSON),
		formatTime(snap.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("usage store upsert provider quota (%s): %w", snap.ProviderInstanceID, err)
	}
	if s.quotaVersion != nil {
		s.quotaVersion.Add(1)
	}
	return nil
}

func (s *UsageStore) GetProviderQuota(ctx context.Context, id domain.ProviderInstanceID) (domain.RateLimitSnapshot, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("usage store get provider quota (%s)", id),
		scanProviderQuota,
		`SELECT provider_instance_id, driver, limit_id, plan_type, status, overage_status, windows_json, updated_at
		FROM provider_quotas WHERE provider_instance_id = ?`,
		string(id),
	)
}

func (s *UsageStore) ListProviderQuotas(ctx context.Context, providerInstanceID domain.ProviderInstanceID) ([]domain.RateLimitSnapshot, error) {
	query := `SELECT provider_instance_id, driver, limit_id, plan_type, status, overage_status, windows_json, updated_at FROM provider_quotas`
	var args []any
	if providerInstanceID != "" {
		query += " WHERE provider_instance_id = ?"
		args = append(args, string(providerInstanceID))
	}
	query += " ORDER BY provider_instance_id ASC"
	return queryRows(ctx, s.exec, "usage store list provider quotas", scanProviderQuota, query, args...)
}

func mergeStoredQuota(prev, upd domain.RateLimitSnapshot) domain.RateLimitSnapshot {
	merged := prev
	merged.Driver = cmp.Or(upd.Driver, prev.Driver)
	merged.LimitID = cmp.Or(upd.LimitID, prev.LimitID)
	merged.PlanType = cmp.Or(upd.PlanType, prev.PlanType)
	merged.Status = cmp.Or(upd.Status, prev.Status)
	merged.OverageStatus = cmp.Or(upd.OverageStatus, prev.OverageStatus)
	merged.UpdatedAt = upd.UpdatedAt

	if len(upd.Windows) > 0 {
		byName := make(map[string]domain.QuotaWindow, len(prev.Windows)+len(upd.Windows))
		for _, w := range prev.Windows {
			byName[w.Name] = w
		}
		for _, w := range upd.Windows {
			byName[w.Name] = w
		}
		windows := make([]domain.QuotaWindow, 0, len(byName))
		for _, w := range byName {
			windows = append(windows, w)
		}
		slices.SortFunc(windows, func(a, b domain.QuotaWindow) int {
			return strings.Compare(a.Name, b.Name)
		})
		merged.Windows = windows
	}
	return merged
}

func scanUsageRecord(rows rowScanner) (domain.UsageRecord, error) {
	var (
		rec        domain.UsageRecord
		provID     string
		driver     string
		projectID  string
		threadID   string
		runID      sql.NullString
		turnID     sql.NullString
		cost       sql.NullFloat64
		recordedAt string
	)
	if err := rows.Scan(
		&rec.ID, &provID, &driver, &rec.Model, &projectID, &threadID,
		&runID, &turnID, &rec.InputTokens, &rec.CachedInputTokens,
		&rec.OutputTokens, &rec.ReasoningOutputTokens, &rec.TotalTokens,
		&cost, &recordedAt,
	); err != nil {
		return domain.UsageRecord{}, err
	}
	rec.ProviderInstanceID = domain.ProviderInstanceID(provID)
	rec.Driver = domain.ProviderDriverKind(driver)
	rec.ProjectID = domain.ProjectID(projectID)
	rec.ThreadID = domain.ThreadID(threadID)
	if runID.Valid && runID.String != "" {
		id := domain.RunID(runID.String)
		rec.RunID = &id
	}
	if turnID.Valid && turnID.String != "" {
		id := domain.ProviderTurnID(turnID.String)
		rec.ProviderTurnID = &id
	}
	if cost.Valid {
		v := cost.Float64
		rec.ReportedCostUSD = &v
	}
	t, err := parseTime(recordedAt)
	if err != nil {
		return domain.UsageRecord{}, err
	}
	rec.RecordedAt = t
	return rec, nil
}

func scanProviderQuota(rows rowScanner) (domain.RateLimitSnapshot, error) {
	var (
		snap        domain.RateLimitSnapshot
		provID      string
		driver      string
		windowsJSON string
		updatedAt   string
	)
	if err := rows.Scan(
		&provID, &driver, &snap.LimitID, &snap.PlanType,
		&snap.Status, &snap.OverageStatus, &windowsJSON, &updatedAt,
	); err != nil {
		return domain.RateLimitSnapshot{}, err
	}
	snap.ProviderInstanceID = domain.ProviderInstanceID(provID)
	snap.Driver = domain.ProviderDriverKind(driver)
	if strings.TrimSpace(windowsJSON) != "" {
		if err := json.Unmarshal([]byte(windowsJSON), &snap.Windows); err != nil {
			return domain.RateLimitSnapshot{}, fmt.Errorf("unmarshal windows: %w", err)
		}
	}
	t, err := parseTime(updatedAt)
	if err != nil {
		return domain.RateLimitSnapshot{}, err
	}
	snap.UpdatedAt = t
	return snap, nil
}
