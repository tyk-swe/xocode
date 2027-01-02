package tui

import (
	"math"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

type usageSummary struct {
	tokens  int
	percent *int
	cost    *float64
}

func (m Model) usageSummary() usageSummary {
	if m.activeProj == nil {
		return usageSummary{}
	}
	summary := usageSummary{cost: sessionCost(m.activeProj.ProviderThreads)}
	usage := contextUsage(m.activeProj)
	if usage == nil {
		return summary
	}
	summary.tokens = usage.UsedTokens
	if window := m.contextWindow(*usage); window > 0 && usage.UsedTokens > 0 {
		percent := int(math.Round(float64(usage.UsedTokens) * 100 / float64(window)))
		summary.percent = &percent
	}
	return summary
}

func (m Model) contextWindow(usage domain.TokenUsage) int {
	if usage.MaxTokens != nil && *usage.MaxTokens > 0 {
		return *usage.MaxTokens
	}
	thread := m.activeProj.Thread
	probe := m.findProvider(thread.ProviderInstanceID)
	if probe == nil {
		return 0
	}
	model, _ := resolveCatalogModelMatch(probe.Models, thread.ModelSelection.Model)
	return model.ContextWindow
}

func contextUsage(projection *domain.ThreadProjection) *domain.TokenUsage {
	threads := projection.ProviderThreads
	if id := projection.Thread.ActiveProviderThreadID; id != nil {
		if i := slices.IndexFunc(threads, func(t domain.ProviderThread) bool { return t.ID == *id }); i >= 0 {
			return threads[i].ContextUsage
		}
	}
	for _, thread := range slices.Backward(threads) {
		if thread.ContextUsage != nil {
			return thread.ContextUsage
		}
	}
	return nil
}

func sessionCost(threads []domain.ProviderThread) *float64 {
	var total float64
	found := false
	for _, thread := range threads {
		if thread.ContextUsage == nil || thread.ContextUsage.TotalCostUSD == nil {
			continue
		}
		total += *thread.ContextUsage.TotalCostUSD
		found = true
	}
	if !found {
		return nil
	}
	return &total
}
