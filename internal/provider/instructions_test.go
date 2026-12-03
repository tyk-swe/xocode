package provider

import (
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestOrchestrationSectionsFitCodexLimitAndUseXocodeNaming(t *testing.T) {
	for _, native := range []bool{true, false} {
		sections := OrchestrationSections(native)
		if len(sections) == 0 {
			t.Fatalf("expected non-empty orchestration sections")
		}
		for i, sec := range sections {
			if len(sec) >= CodexAdditionalContextValueMaxBytes {
				t.Fatalf("section %d exceeds Codex 4000-byte cap: %d bytes", i, len(sec))
			}
			if strings.Contains(sec, "t3_") || strings.Contains(sec, "T3 Code") {
				t.Fatalf("section %d leaked T3 branding: %s", i, sec)
			}
		}
	}
	runtime := BuildRuntimeInstructions(RuntimeInstructionInfo{
		Harness:            "Codex",
		Model:              "gpt-6.2-sol",
		ReasoningEffort:    "medium",
		PullRequestLinking: true,
	})
	if len(runtime) >= CodexAdditionalContextValueMaxBytes {
		t.Fatalf("runtime instructions exceed Codex 4000-byte cap: %d bytes", len(runtime))
	}
	if strings.Contains(runtime, "t3_") || strings.Contains(runtime, "T3 Code") {
		t.Fatalf("runtime instructions leaked T3 branding: %s", runtime)
	}
}

func TestACPPromptWithInstructionsSkipsSlashAndReinjectsOnModeChange(t *testing.T) {
	state := ACPInstructionState{
		InteractionMode: domain.InteractionModeDefault,
		HasMCP:          true,
		ExposureMode:    "deferred-proxy",
		ForgeAvailable:  true,
	}
	if got := ACPPromptWithInstructions("/plan do it", state, nil); got != "/plan do it" {
		t.Fatalf("expected slash command untouched, got %q", got)
	}
	first := ACPPromptWithInstructions("fix the bug", state, nil)
	if !strings.Contains(first, "<xocode_instructions>") || !strings.Contains(first, "tool_search") {
		t.Fatalf("expected wrapped instructions on first prompt, got %q", first)
	}
	second := ACPPromptWithInstructions("follow up", state, &state)
	if second != "follow up" {
		t.Fatalf("expected unchanged state to skip reinjection, got %q", second)
	}
	planState := state
	planState.InteractionMode = domain.InteractionModePlan
	third := ACPPromptWithInstructions("plan it", planState, &state)
	if !strings.Contains(third, "interaction mode: Plan") {
		t.Fatalf("expected plan mode reinjection, got %q", third)
	}
}
