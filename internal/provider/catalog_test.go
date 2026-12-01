package provider_test

import (
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

func TestMergeModelCatalogDeduplicatesAndMarksCustom(t *testing.T) {
	t.Parallel()
	primary := []provider.ModelInfo{
		{
			ID:          "model-a",
			DisplayName: "Model A Live",
			IsDefault:   true,
			Options: []provider.ModelOptionDescriptor{
				{
					ID:    "effort",
					Label: "Reasoning Effort",
					Kind:  provider.ModelOptionSelect,
					Role:  "reasoning",
					Choices: []provider.ModelOptionChoice{
						{ID: "low", Label: "Low"},
						{ID: "high", Label: "High", IsDefault: true},
					},
				},
			},
		},
		{
			ID:          "model-a",
			DisplayName: "Duplicate Should Drop",
		},
	}
	fallback := []provider.ModelInfo{
		{
			ID:            "model-a",
			DisplayName:   "Model A Fallback",
			Description:   "Fallback desc",
			Aliases:       []string{"alias-a"},
			ContextWindow: 500000,
			IsDefault:     true,
		},
		{
			ID:          "model-b",
			DisplayName: "Model B",
			IsDefault:   true,
			IsLegacy:    true,
		},
	}
	configured := []string{
		"Default",
		"  ",
		"model-a",
		"custom-org/arbitrary-slug@2026",
		"custom-org/arbitrary-slug@2026",
	}

	merged := provider.MergeModelCatalog(primary, fallback, configured)
	if len(merged) != 3 {
		t.Fatalf("expected 3 unique models, got %d: %+v", len(merged), merged)
	}

	if merged[0].ID != "model-a" || merged[0].DisplayName != "Model A Live" {
		t.Fatalf("primary model should take precedence: %+v", merged[0])
	}
	if merged[0].ContextWindow != 500000 || len(merged[0].Aliases) != 1 || merged[0].Description != "Fallback desc" {
		t.Fatalf("expected missing metadata enriched from fallback: %+v", merged[0])
	}
	if merged[0].IsCustom {
		t.Fatalf("model present in primary must not be marked IsCustom: %+v", merged[0])
	}

	if merged[1].ID != "model-b" || merged[1].IsDefault || !merged[1].IsLegacy {
		t.Fatalf("fallback model should preserve legacy and clear duplicate default: %+v", merged[1])
	}

	if merged[2].ID != "custom-org/arbitrary-slug@2026" || !merged[2].IsCustom || merged[2].DisplayName != merged[2].ID {
		t.Fatalf("configured-only arbitrary slug must be kept and marked IsCustom: %+v", merged[2])
	}

	defaultCount := 0
	for _, m := range merged {
		if m.IsDefault {
			defaultCount++
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected exactly 1 default model, got %d", defaultCount)
	}

	merged[0].Aliases[0] = "mutated"
	merged[0].Options[0].Choices[0].ID = "mutated"
	if fallback[0].Aliases[0] == "mutated" || primary[0].Options[0].Choices[0].ID == "mutated" {
		t.Fatal("MergeModelCatalog must deep-copy slices to preserve immutability")
	}
}

func TestNormalizeModelSlugStripsDefaultSentinel(t *testing.T) {
	t.Parallel()
	if got := provider.NormalizeModelSlug("Default"); got != "" {
		t.Fatalf("NormalizeModelSlug(Default) = %q, want empty", got)
	}
	if got := provider.NormalizeModelSlug("  default "); got != "" {
		t.Fatalf("NormalizeModelSlug(default) = %q, want empty", got)
	}
	if got := provider.NormalizeModelSlug("  my-custom/slug:v2  "); got != "my-custom/slug:v2" {
		t.Fatalf("NormalizeModelSlug(custom) = %q, want trimmed slug", got)
	}
}

func TestTextDeltaCoalescerBatchesAndFlushes(t *testing.T) {
	t.Parallel()
	var updates []provider.TextDeltaUpdate
	c := provider.NewTextDeltaCoalescer(20*time.Millisecond, func(u provider.TextDeltaUpdate) {
		updates = append(updates, u)
	})
	defer c.Close()

	c.Append("t1", "i1", "text", "Hello ")
	c.Append("t1", "i1", "text", "world")
	got := c.Complete("t1", "i1", "text", "", false)
	if got != "Hello world" {
		t.Fatalf("Complete = %q, want %q", got, "Hello world")
	}
	if len(updates) != 1 || !updates[0].Completed || updates[0].Text != "Hello world" || updates[0].Delta != "Hello world" {
		t.Fatalf("unexpected coalescer updates: %+v", updates)
	}
}
