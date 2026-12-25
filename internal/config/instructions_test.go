package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
)

func TestResolveInstructionsLayeringFallbackAndBudget(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sub := filepath.Join(root, "packages", "api")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(root, config.RepoConfigFileName), `instructions = ["docs/*.md"]`+"\n")
	writeFile(filepath.Join(root, "docs", "style.md"), "Repo glob rule.")
	writeFile(filepath.Join(root, "AGENTS.md"), "Root AGENTS rule.")
	writeFile(filepath.Join(root, "CLAUDE.md"), "Root CLAUDE should be skipped when AGENTS.md exists.")
	writeFile(filepath.Join(root, "packages", "CLAUDE.md"), "Packages CLAUDE fallback rule.")
	writeFile(filepath.Join(sub, "AGENTS.md"), "API AGENTS rule.")
	writeFile(filepath.Join(sub, "AGENTS.override.md"), "API override rule.")

	resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot:      root,
		Cwd:                sub,
		GlobalInstructions: "Global rule.",
	})
	if err != nil {
		t.Fatalf("ResolveInstructions failed: %v", err)
	}
	if resolved.Truncated {
		t.Fatalf("expected Truncated=false, got true (%d/%d)", resolved.TotalBytes, resolved.MaxBytes)
	}

	wantOrder := []struct {
		kind    config.InstructionKind
		content string
	}{
		{config.InstructionKindGlobal, "Global rule."},
		{config.InstructionKindRepoGlob, "Repo glob rule."},
		{config.InstructionKindAgentsMD, "Root AGENTS rule."},
		{config.InstructionKindClaudeMD, "Packages CLAUDE fallback rule."},
		{config.InstructionKindAgentsMD, "API AGENTS rule."},
		{config.InstructionKindAgentsOverride, "API override rule."},
	}
	if len(resolved.Sources) != len(wantOrder) {
		t.Fatalf("got %d sources, want %d: %+v", len(resolved.Sources), len(wantOrder), resolved.Sources)
	}
	for i, want := range wantOrder {
		got := resolved.Sources[i]
		if got.Kind != want.kind || got.Content != want.content {
			t.Fatalf("source[%d] = (%s, %q), want (%s, %q)", i, got.Kind, got.Content, want.kind, want.content)
		}
	}

	truncated, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot:      root,
		Cwd:                sub,
		GlobalInstructions: "Global rule.",
		MaxBytes:           24,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions with tight budget failed: %v", err)
	}
	if !truncated.Truncated || truncated.IncludedBytes != 24 || truncated.TotalBytes <= 24 {
		t.Fatalf("expected truncation metadata, got %+v", truncated)
	}
}

func TestScaffoldProjectInstructions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte("default_model = \"test\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := config.ScaffoldProjectInstructions(dir, false)
	if err != nil {
		t.Fatalf("initial scaffold failed: %v", err)
	}
	if res.Overwritten {
		t.Fatal("expected Overwritten=false on first scaffold")
	}
	content, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("read scaffolded AGENTS.md: %v", err)
	}
	if !strings.Contains(string(content), "go test") {
		t.Fatalf("expected Go test guidance in scaffolded AGENTS.md, got:\n%s", content)
	}

	if _, err := config.ScaffoldProjectInstructions(dir, false); !errors.Is(err, config.ErrInstructionsExist) {
		t.Fatalf("expected ErrInstructionsExist without force, got %v", err)
	}

	if err := os.WriteFile(res.Path, []byte("custom"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := config.ScaffoldProjectInstructions(dir, true)
	if err != nil {
		t.Fatalf("force scaffold failed: %v", err)
	}
	if !res2.Overwritten {
		t.Fatal("expected Overwritten=true with force")
	}

	repoCfgData, err := os.ReadFile(filepath.Join(dir, config.RepoConfigFileName))
	if err != nil || string(repoCfgData) != "default_model = \"test\"\n" {
		t.Fatalf("expected xocode.toml untouched, got %q (err=%v)", repoCfgData, err)
	}
}
