package usage

import (
	"math"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ModelPricing struct {
	InputPerMillion       float64
	CachedInputPerMillion float64
	OutputPerMillion      float64
}

type pricingRule struct {
	match   string
	pricing ModelPricing
}

var modelPricingRules = []pricingRule{
	{match: "claude-opus-4", pricing: ModelPricing{InputPerMillion: 15.0, CachedInputPerMillion: 1.5, OutputPerMillion: 75.0}},
	{match: "claude-sonnet-4", pricing: ModelPricing{InputPerMillion: 3.0, CachedInputPerMillion: 0.3, OutputPerMillion: 15.0}},
	{match: "claude-haiku-4", pricing: ModelPricing{InputPerMillion: 0.8, CachedInputPerMillion: 0.08, OutputPerMillion: 4.0}},
	{match: "claude-3-7-sonnet", pricing: ModelPricing{InputPerMillion: 3.0, CachedInputPerMillion: 0.3, OutputPerMillion: 15.0}},
	{match: "claude-3-5-sonnet", pricing: ModelPricing{InputPerMillion: 3.0, CachedInputPerMillion: 0.3, OutputPerMillion: 15.0}},
	{match: "claude-3-5-haiku", pricing: ModelPricing{InputPerMillion: 0.8, CachedInputPerMillion: 0.08, OutputPerMillion: 4.0}},
	{match: "opus", pricing: ModelPricing{InputPerMillion: 15.0, CachedInputPerMillion: 1.5, OutputPerMillion: 75.0}},
	{match: "sonnet", pricing: ModelPricing{InputPerMillion: 3.0, CachedInputPerMillion: 0.3, OutputPerMillion: 15.0}},
	{match: "haiku", pricing: ModelPricing{InputPerMillion: 0.8, CachedInputPerMillion: 0.08, OutputPerMillion: 4.0}},
	{match: "gpt-5.4-mini", pricing: ModelPricing{InputPerMillion: 0.75, CachedInputPerMillion: 0.075, OutputPerMillion: 4.5}},
	{match: "gpt-5.4", pricing: ModelPricing{InputPerMillion: 2.5, CachedInputPerMillion: 0.25, OutputPerMillion: 15.0}},
	{match: "gpt-5.3-codex", pricing: ModelPricing{InputPerMillion: 1.75, CachedInputPerMillion: 0.175, OutputPerMillion: 14.0}},
	{match: "gpt-5.2-codex", pricing: ModelPricing{InputPerMillion: 1.75, CachedInputPerMillion: 0.175, OutputPerMillion: 14.0}},
	{match: "gpt-5-codex", pricing: ModelPricing{InputPerMillion: 1.25, CachedInputPerMillion: 0.125, OutputPerMillion: 10.0}},
	{match: "gpt-5-mini", pricing: ModelPricing{InputPerMillion: 0.25, CachedInputPerMillion: 0.025, OutputPerMillion: 2.0}},
	{match: "gpt-5-nano", pricing: ModelPricing{InputPerMillion: 0.05, CachedInputPerMillion: 0.005, OutputPerMillion: 0.4}},
	{match: "gpt-5", pricing: ModelPricing{InputPerMillion: 1.25, CachedInputPerMillion: 0.125, OutputPerMillion: 10.0}},
	{match: "codex-mini", pricing: ModelPricing{InputPerMillion: 1.5, CachedInputPerMillion: 0.375, OutputPerMillion: 6.0}},
	{match: "o4-mini", pricing: ModelPricing{InputPerMillion: 1.1, CachedInputPerMillion: 0.275, OutputPerMillion: 4.4}},
	{match: "o3-mini", pricing: ModelPricing{InputPerMillion: 1.1, CachedInputPerMillion: 0.55, OutputPerMillion: 4.4}},
	{match: "o3", pricing: ModelPricing{InputPerMillion: 2.0, CachedInputPerMillion: 0.5, OutputPerMillion: 8.0}},
	{match: "gpt-4.1-mini", pricing: ModelPricing{InputPerMillion: 0.4, CachedInputPerMillion: 0.1, OutputPerMillion: 1.6}},
	{match: "gpt-4.1", pricing: ModelPricing{InputPerMillion: 2.0, CachedInputPerMillion: 0.5, OutputPerMillion: 8.0}},
	{match: "gemini-2.5-pro", pricing: ModelPricing{InputPerMillion: 1.25, CachedInputPerMillion: 0.3125, OutputPerMillion: 10.0}},
	{match: "gemini-2.5-flash", pricing: ModelPricing{InputPerMillion: 0.3, CachedInputPerMillion: 0.075, OutputPerMillion: 2.5}},
}

var defaultPricing = ModelPricing{
	InputPerMillion:       2.0,
	CachedInputPerMillion: 0.2,
	OutputPerMillion:      10.0,
}

type CostEstimate struct {
	ReportedCostUSD  *float64 `json:"reportedCostUsd,omitempty"`
	EstimatedCostUSD float64  `json:"estimatedCostUsd"`
	EffectiveCostUSD float64  `json:"effectiveCostUsd"`
	CacheSavingsUSD  float64  `json:"cacheSavingsUsd"`
	IsEstimated      bool     `json:"isEstimated"`
}

func LookupPricing(model string, driver domain.ProviderDriverKind) ModelPricing {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if normalized != "" {
		for _, rule := range modelPricingRules {
			if strings.Contains(normalized, rule.match) {
				return rule.pricing
			}
		}
	}
	switch driver {
	case domain.DriverClaude:
		return ModelPricing{InputPerMillion: 3.0, CachedInputPerMillion: 0.3, OutputPerMillion: 15.0}
	case domain.DriverCodex:
		return ModelPricing{InputPerMillion: 1.75, CachedInputPerMillion: 0.175, OutputPerMillion: 14.0}
	default:
		return defaultPricing
	}
}

func EstimateCost(rec domain.UsageRecord) CostEstimate {
	pricing := LookupPricing(rec.Model, rec.Driver)
	cached := max(0, rec.CachedInputTokens)
	uncachedInput := max(0, rec.InputTokens-cached)
	output := max(0, rec.OutputTokens)

	estimated := (float64(uncachedInput)*pricing.InputPerMillion +
		float64(cached)*pricing.CachedInputPerMillion +
		float64(output)*pricing.OutputPerMillion) / 1_000_000
	if estimated < 0 || math.IsNaN(estimated) || math.IsInf(estimated, 0) {
		estimated = 0
	}

	savingsRate := max(0.0, pricing.InputPerMillion-pricing.CachedInputPerMillion)
	savings := float64(cached) * savingsRate / 1_000_000
	if savings < 0 || math.IsNaN(savings) || math.IsInf(savings, 0) {
		savings = 0
	}

	if rec.ReportedCostUSD != nil && *rec.ReportedCostUSD >= 0 && !math.IsNaN(*rec.ReportedCostUSD) && !math.IsInf(*rec.ReportedCostUSD, 0) {
		reported := *rec.ReportedCostUSD
		return CostEstimate{
			ReportedCostUSD:  &reported,
			EstimatedCostUSD: estimated,
			EffectiveCostUSD: reported,
			CacheSavingsUSD:  savings,
			IsEstimated:      false,
		}
	}
	return CostEstimate{
		EstimatedCostUSD: estimated,
		EffectiveCostUSD: estimated,
		CacheSavingsUSD:  savings,
		IsEstimated:      true,
	}
}
