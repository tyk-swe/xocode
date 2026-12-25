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

func TestInstructionBundleDeduplicatesByDriverAndTruncates(t *testing.T) {
	bundle := InstructionBundle{
		Sources: []InstructionSource{
			{Tier: "global", Kind: InstructionKindGlobal, Label: "config.toml", Content: "Global rule."},
			{Tier: "repo", Kind: InstructionKindRepoGlob, Label: "docs/style.md", Content: "Glob rule."},
			{Tier: "repo", Kind: InstructionKindAgentsMD, Label: "AGENTS.md", Content: "Agents rule."},
			{Tier: "repo", Kind: InstructionKindAgentsOverride, Label: "AGENTS.override.md", Content: "Agents override."},
			{Tier: "repo", Kind: InstructionKindClaudeMD, Label: "packages/CLAUDE.md", Content: "Claude fallback rule."},
		},
	}

	claudeOut := bundle.RenderForDriver(domain.DriverClaude)
	for _, want := range []string{"Global rule.", "Glob rule.", "Agents rule.", "Agents override."} {
		if !strings.Contains(claudeOut, want) {
			t.Fatalf("Claude render missing %q:\n%s", want, claudeOut)
		}
	}
	if strings.Contains(claudeOut, "Claude fallback rule.") {
		t.Fatalf("Claude render should skip native CLAUDE.md:\n%s", claudeOut)
	}

	codexOut := bundle.RenderForDriver(domain.DriverCodex)
	for _, want := range []string{"Global rule.", "Glob rule.", "Claude fallback rule."} {
		if !strings.Contains(codexOut, want) {
			t.Fatalf("Codex render missing %q:\n%s", want, codexOut)
		}
	}
	for _, unwanted := range []string{"Agents rule.", "Agents override."} {
		if strings.Contains(codexOut, unwanted) {
			t.Fatalf("Codex render should skip native %q:\n%s", unwanted, codexOut)
		}
	}

	acpOut := bundle.RenderForDriver(domain.DriverACP)
	for _, want := range []string{"Global rule.", "Glob rule.", "Agents rule.", "Agents override.", "Claude fallback rule."} {
		if !strings.Contains(acpOut, want) {
			t.Fatalf("ACP render missing %q:\n%s", want, acpOut)
		}
	}

	tight := InstructionBundle{
		Sources: []InstructionSource{
			{Tier: "repo", Kind: InstructionKindAgentsMD, Label: "AGENTS.md", Content: strings.Repeat("rule ", 100)},
		},
		MaxBytes: 120,
	}
	rendered := tight.RenderForDriver(domain.DriverACP)
	if len(rendered) > 120 {
		t.Fatalf("expected truncated render <= 120 bytes, got %d", len(rendered))
	}
	if !strings.Contains(rendered, "Instructions truncated at 120 bytes") {
		t.Fatalf("expected explicit truncation notice, got:\n%s", rendered)
	}

	tiny := InstructionBundle{
		Sources: []InstructionSource{
			{Tier: "repo", Kind: InstructionKindAgentsMD, Label: "AGENTS.md", Content: "Always run tests."},
		},
		MaxBytes: 24,
	}
	tinyDetails := tiny.RenderDetailsForDriver(domain.DriverACP)
	if !tinyDetails.Truncated || len(tinyDetails.Text) > 24 || tinyDetails.IncludedBytes != len(tinyDetails.Text) {
		t.Fatalf("expected tiny budget <= 24 bytes, got %+v", tinyDetails)
	}

	preTruncated := InstructionBundle{
		Sources: []InstructionSource{
			{Tier: "repo", Kind: InstructionKindAgentsMD, Label: "AGENTS.md", Content: "partial", Truncated: true},
		},
		MaxBytes: 1024,
	}
	if !preTruncated.RenderDetailsForDriver(domain.DriverClaude).Truncated {
		t.Fatal("expected pre-truncated injected source to keep Truncated=true")
	}
	if preTruncated.RenderDetailsForDriver(domain.DriverCodex).Truncated {
		t.Fatal("expected pre-truncated native source skipped by Codex not to mark Truncated=true")
	}
}
