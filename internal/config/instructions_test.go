package config_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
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

func TestScaffoldProjectInstructionsRefusesSymlink(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	existingTarget := filepath.Join(outsideDir, "bashrc")
	if err := os.WriteFile(existingTarget, []byte("original-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	agentsLink := filepath.Join(repoDir, config.AgentsFileName)
	if err := os.Symlink(existingTarget, agentsLink); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	for _, force := range []bool{false, true} {
		_, err := config.ScaffoldProjectInstructions(repoDir, force)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("force=%v: expected symlink refusal error, got %v", force, err)
		}
		if errors.Is(err, config.ErrInstructionsExist) {
			t.Fatalf("force=%v: symlink refusal must not masquerade as ErrInstructionsExist", force)
		}
		data, readErr := os.ReadFile(existingTarget)
		if readErr != nil || string(data) != "original-secret" {
			t.Fatalf("force=%v: external symlink target was modified: %q (err=%v)", force, data, readErr)
		}
	}

	danglingTarget := filepath.Join(outsideDir, "never-create")
	danglingRepo := t.TempDir()
	if err := os.Symlink(danglingTarget, filepath.Join(danglingRepo, config.AgentsFileName)); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}
	for _, force := range []bool{false, true} {
		if _, err := config.ScaffoldProjectInstructions(danglingRepo, force); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("dangling force=%v: expected symlink refusal error, got %v", force, err)
		}
		if _, statErr := os.Stat(danglingTarget); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dangling force=%v: external target should not exist, stat err=%v", force, statErr)
		}
	}
}

func TestResolveInstructionsBoundedReadGlobCapsAndBacktracking(t *testing.T) {
	t.Parallel()

	t.Run("caps per-file reads and preserves UTF-8", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		prefix := strings.Repeat("a", config.MaxInstructionFileBytes-1)
		oversized := prefix + "😀" + strings.Repeat("b", 4096)
		if err := os.WriteFile(filepath.Join(root, config.AgentsFileName), []byte(oversized), 0o644); err != nil {
			t.Fatal(err)
		}

		resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
			WorkspaceRoot: root,
			MaxBytes:      config.MaxInstructionFileBytes * 2,
		})
		if err != nil {
			t.Fatalf("ResolveInstructions failed: %v", err)
		}
		if len(resolved.Sources) != 1 {
			t.Fatalf("expected 1 source, got %d", len(resolved.Sources))
		}
		src := resolved.Sources[0]
		if src.Bytes > config.MaxInstructionFileBytes {
			t.Fatalf("expected source bytes <= %d, got %d", config.MaxInstructionFileBytes, src.Bytes)
		}
		if !utf8.ValidString(src.Content) {
			t.Fatal("expected bounded read to preserve valid UTF-8")
		}
		if !src.Truncated || !resolved.Truncated {
			t.Fatalf("expected Truncated=true on source and result, got src=%+v resolved=%+v", src, resolved)
		}
	})

	t.Run("skips heavy directories unless explicitly targeted and caps glob file count", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		skippedDirs := []string{".git", "node_modules", "vendor", "target", ".next", "dist", "build", ".venv", "__pycache__"}
		for _, dir := range skippedDirs {
			full := filepath.Join(root, dir, "rules")
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(full, "ignored.md"), []byte("rule in "+dir), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		docsDir := filepath.Join(root, "docs")
		if err := os.MkdirAll(docsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(docsDir, "keep.md"), []byte("kept doc rule"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, config.RepoConfigFileName), []byte("instructions = [\"**/*.md\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{WorkspaceRoot: root})
		if err != nil {
			t.Fatalf("ResolveInstructions failed: %v", err)
		}
		if len(resolved.Sources) != 1 || resolved.Sources[0].Label != "docs/keep.md" {
			t.Fatalf("expected only docs/keep.md matched, got %+v", resolved.Sources)
		}

		if err := os.WriteFile(filepath.Join(root, config.RepoConfigFileName), []byte("instructions = [\"vendor/rules/*.md\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		explicit, err := config.ResolveInstructions(config.ResolveInstructionsInput{WorkspaceRoot: root})
		if err != nil {
			t.Fatalf("ResolveInstructions explicit vendor prefix failed: %v", err)
		}
		if len(explicit.Sources) != 1 || explicit.Sources[0].Label != "vendor/rules/ignored.md" {
			t.Fatalf("expected explicit concrete prefix to match vendor/rules/ignored.md, got %+v", explicit.Sources)
		}

		capRoot := t.TempDir()
		capDocs := filepath.Join(capRoot, "docs")
		if err := os.MkdirAll(capDocs, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range config.MaxInstructionGlobFiles + 10 {
			name := fmt.Sprintf("rule-%03d.md", i)
			if err := os.WriteFile(filepath.Join(capDocs, name), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(capRoot, config.RepoConfigFileName), []byte("instructions = [\"**\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		capped, err := config.ResolveInstructions(config.ResolveInstructionsInput{WorkspaceRoot: capRoot})
		if err != nil {
			t.Fatalf("ResolveInstructions cap test failed: %v", err)
		}
		if len(capped.Sources) != config.MaxInstructionGlobFiles {
			t.Fatalf("expected %d capped glob sources, got %d", config.MaxInstructionGlobFiles, len(capped.Sources))
		}
		if !capped.GlobCapped || !capped.Truncated {
			t.Fatalf("expected GlobCapped=true and Truncated=true, got %+v", capped)
		}
	})

	t.Run("multiple double-star segments do not exponentially backtrack", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		deepParts := make([]string, 0, 21)
		deepParts = append(deepParts, root)
		for range 20 {
			deepParts = append(deepParts, "a")
		}
		deepDir := filepath.Join(deepParts...)
		if err := os.MkdirAll(deepDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deepDir, "file.md"), []byte("deep"), 0o644); err != nil {
			t.Fatal(err)
		}
		pattern := strings.Repeat("**/", 14) + "never.md"
		body := fmt.Sprintf("instructions = [%q]\n", pattern)
		if err := os.WriteFile(filepath.Join(root, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{WorkspaceRoot: root})
		if err != nil {
			t.Fatalf("ResolveInstructions failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("glob matching took %v, expected polynomial time", elapsed)
		}
		if len(resolved.Sources) != 0 {
			t.Fatalf("expected 0 matches, got %d", len(resolved.Sources))
		}
	})
}

func TestResolveInstructionsTruncationParityWithRenderForDriver(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, config.RepoConfigFileName), []byte("instructions = \"Short repo rule.\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, config.AgentsFileName), []byte(strings.Repeat("agent rule\n", 4000)), 0o644); err != nil {
		t.Fatal(err)
	}

	codexResolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot: root,
		Driver:        domain.DriverCodex,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions(Codex) failed: %v", err)
	}
	codexRendered := codexResolved.ToProviderBundle().RenderDetailsForDriver(domain.DriverCodex)
	if codexResolved.Truncated || codexRendered.Truncated {
		t.Fatalf("expected Codex not truncated when large AGENTS.md is native: resolved=%+v rendered=%+v", codexResolved, codexRendered)
	}
	if codexResolved.TotalBytes != codexRendered.TotalBytes || codexResolved.IncludedBytes != codexRendered.IncludedBytes {
		t.Fatalf("Codex byte parity mismatch: resolved=(%d/%d) rendered=(%d/%d)",
			codexResolved.IncludedBytes, codexResolved.TotalBytes, codexRendered.IncludedBytes, codexRendered.TotalBytes)
	}

	claudeResolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot: root,
		Driver:        domain.DriverClaude,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions(Claude) failed: %v", err)
	}
	claudeRendered := claudeResolved.ToProviderBundle().RenderDetailsForDriver(domain.DriverClaude)
	if !claudeResolved.Truncated || !claudeRendered.Truncated {
		t.Fatalf("expected Claude truncated when large AGENTS.md is injected: resolved=%+v rendered=%+v", claudeResolved, claudeRendered)
	}
	if claudeResolved.TotalBytes != claudeRendered.TotalBytes || claudeResolved.IncludedBytes != claudeRendered.IncludedBytes {
		t.Fatalf("Claude byte parity mismatch: resolved=(%d/%d) rendered=(%d/%d)",
			claudeResolved.IncludedBytes, claudeResolved.TotalBytes, claudeRendered.IncludedBytes, claudeRendered.TotalBytes)
	}

	headerRoot := t.TempDir()
	body := strings.Repeat("x", 90)
	if err := os.WriteFile(filepath.Join(headerRoot, config.AgentsFileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	boundary, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot: headerRoot,
		MaxBytes:      100,
		Driver:        domain.DriverACP,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions(boundary) failed: %v", err)
	}
	boundaryRendered := boundary.ToProviderBundle().RenderDetailsForDriver(domain.DriverACP)
	if !boundary.Truncated || !boundaryRendered.Truncated {
		t.Fatalf("expected header overhead to trigger truncation consistently: resolved=%+v rendered=%+v", boundary, boundaryRendered)
	}
}

func TestResolveInstructionsRecordsStructuredWarnings(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, config.AgentsFileName), []byte("Root AGENTS rule."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, config.ClaudeFileName), []byte("Shadowed CLAUDE rule."), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot: root,
		Cwd:           root,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions failed: %v", err)
	}
	if len(resolved.Warnings) != 1 {
		t.Fatalf("expected 1 shadowed CLAUDE.md warning, got %+v", resolved.Warnings)
	}
	if resolved.Warnings[0].Code != config.InstructionWarningShadowedClaudeMD || resolved.Warnings[0].Path != config.ClaudeFileName {
		t.Fatalf("unexpected shadowed warning: %+v", resolved.Warnings[0])
	}

	if os.Geteuid() == 0 {
		return
	}

	globRoot := t.TempDir()
	docsDir := filepath.Join(globRoot, "docs")
	blockedDir := filepath.Join(globRoot, "restricted")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(blockedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unreadableFile := filepath.Join(docsDir, "secret.md")
	if err := os.WriteFile(unreadableFile, []byte("cannot read"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableFile, 0o644) })
	if err := os.Chmod(blockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o755) })
	if err := os.WriteFile(filepath.Join(globRoot, config.RepoConfigFileName), []byte("instructions = [\"docs/*.md\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	globResolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot: globRoot,
		Cwd:           globRoot,
	})
	if err != nil {
		t.Fatalf("ResolveInstructions with unreadable paths failed: %v", err)
	}
	var sawUnreadable, sawWalkErr bool
	for _, w := range globResolved.Warnings {
		switch w.Code {
		case config.InstructionWarningUnreadableFile:
			sawUnreadable = true
		case config.InstructionWarningWalkError:
			sawWalkErr = true
		}
	}
	if !sawUnreadable || !sawWalkErr {
		t.Fatalf("expected both unreadable_file and walk_error warnings, got %+v", globResolved.Warnings)
	}
}
