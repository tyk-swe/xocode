package usage

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const DefaultRetentionDays = 92

type Window string

const (
	Window24h Window = "24h"
	Window7d  Window = "7d"
	Window30d Window = "30d"
	Window90d Window = "90d"
)

type Query struct {
	Window             Window                    `json:"window,omitempty"`
	ProjectID          domain.ProjectID          `json:"projectId,omitempty"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId,omitempty"`
}

type Totals struct {
	Turns                 int     `json:"turns"`
	InputTokens           int64   `json:"inputTokens"`
	CachedInputTokens     int64   `json:"cachedInputTokens"`
	OutputTokens          int64   `json:"outputTokens"`
	ReasoningOutputTokens int64   `json:"reasoningOutputTokens"`
	TotalTokens           int64   `json:"totalTokens"`
	ReportedCostUSD       float64 `json:"reportedCostUsd"`
	EstimatedCostUSD      float64 `json:"estimatedCostUsd"`
	EffectiveCostUSD      float64 `json:"effectiveCostUsd"`
	CacheSavingsUSD       float64 `json:"cacheSavingsUsd"`
	HasReportedCost       bool    `json:"hasReportedCost"`
	HasEstimatedCost      bool    `json:"hasEstimatedCost"`
}

type Breakdown struct {
	Key    string `json:"key"`
	Totals Totals `json:"totals"`
}

type Report struct {
	Window     Window      `json:"window"`
	Since      time.Time   `json:"since"`
	Until      time.Time   `json:"until"`
	Totals     Totals      `json:"totals"`
	ByProvider []Breakdown `json:"byProvider,omitempty"`
	ByModel    []Breakdown `json:"byModel,omitempty"`
	ByProject  []Breakdown `json:"byProject,omitempty"`
}

func ParseWindow(raw string) (Window, time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(Window7d):
		return Window7d, 7 * 24 * time.Hour, nil
	case string(Window24h):
		return Window24h, 24 * time.Hour, nil
	case string(Window30d):
		return Window30d, 30 * 24 * time.Hour, nil
	case string(Window90d):
		return Window90d, 90 * 24 * time.Hour, nil
	default:
		return "", 0, fmt.Errorf("invalid usage window %q (expected 24h, 7d, 30d, or 90d)", raw)
	}
}

func Aggregate(records []domain.UsageRecord, window Window, since, until time.Time) Report {
	report := Report{
		Window: window,
		Since:  since.UTC(),
		Until:  until.UTC(),
	}
	byProvider := make(map[string]*Totals)
	byModel := make(map[string]*Totals)
	byProject := make(map[string]*Totals)

	for _, rec := range records {
		est := EstimateCost(rec)
		addRecord(&report.Totals, rec, est)

		provKey := cmp.Or(string(rec.ProviderInstanceID), string(rec.Driver), "unknown")
		addRecord(bucket(byProvider, provKey), rec, est)

		modelKey := cmp.Or(strings.TrimSpace(rec.Model), "(unknown)")
		addRecord(bucket(byModel, modelKey), rec, est)

		if rec.ProjectID != "" {
			addRecord(bucket(byProject, string(rec.ProjectID)), rec, est)
		}
	}

	report.ByProvider = sortedBreakdowns(byProvider)
	report.ByModel = sortedBreakdowns(byModel)
	report.ByProject = sortedBreakdowns(byProject)
	return report
}

func bucket(m map[string]*Totals, key string) *Totals {
	if existing, ok := m[key]; ok {
		return existing
	}
	created := &Totals{}
	m[key] = created
	return created
}

func addRecord(dst *Totals, rec domain.UsageRecord, est CostEstimate) {
	dst.Turns++
	dst.InputTokens += int64(max(0, rec.InputTokens))
	dst.CachedInputTokens += int64(max(0, rec.CachedInputTokens))
	dst.OutputTokens += int64(max(0, rec.OutputTokens))
	dst.ReasoningOutputTokens += int64(max(0, rec.ReasoningOutputTokens))
	total := rec.TotalTokens
	if total <= 0 {
		total = rec.InputTokens + rec.OutputTokens
	}
	dst.TotalTokens += int64(max(0, total))
	dst.EstimatedCostUSD += est.EstimatedCostUSD
	dst.EffectiveCostUSD += est.EffectiveCostUSD
	dst.CacheSavingsUSD += est.CacheSavingsUSD
	if est.ReportedCostUSD != nil {
		dst.ReportedCostUSD += *est.ReportedCostUSD
		dst.HasReportedCost = true
	} else {
		dst.HasEstimatedCost = true
	}
}

func sortedBreakdowns(m map[string]*Totals) []Breakdown {
	if len(m) == 0 {
		return nil
	}
	out := make([]Breakdown, 0, len(m))
	for k, v := range m {
		out = append(out, Breakdown{Key: k, Totals: *v})
	}
	slices.SortFunc(out, func(a, b Breakdown) int {
		if a.Totals.EffectiveCostUSD != b.Totals.EffectiveCostUSD {
			if a.Totals.EffectiveCostUSD > b.Totals.EffectiveCostUSD {
				return -1
			}
			return 1
		}
		if a.Totals.TotalTokens != b.Totals.TotalTokens {
			if a.Totals.TotalTokens > b.Totals.TotalTokens {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}
