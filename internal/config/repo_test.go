package config_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestLoadRepoConfigValidAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("missing file returns not found", func(t *testing.T) {
		t.Parallel()
		_, hash, found, err := config.LoadRepoConfig(t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if found || hash != "" {
			t.Fatalf("expected found=false hash=\"\", got found=%v hash=%q", found, hash)
		}
	})

	t.Run("valid xocode.toml parses all fields and hashes scripts deterministically", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		content := `
default_provider = "codex"
default_model = "gpt-6.2-sol"
default_use_worktree = true
default_start_from_origin = true
worktree_submodules = true
worktree_sparse_patterns_path = ".xocode-sparse"

[[scripts]]
name = "install"
command = "npm ci"
setup = true

[[scripts]]
name = "dev"
command = "npm run dev"
setup = true
async = true
stop_on_settle = true

[[scripts]]
name = "cleanup"
command = "rm -rf .cache"
settle = true
`
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, hash1, found, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatalf("LoadRepoConfig failed: %v", err)
		}
		if !found {
			t.Fatal("expected found=true")
		}
		if cfg.DefaultProvider != "codex" || cfg.DefaultModel != "gpt-6.2-sol" {
			t.Fatalf("unexpected provider/model: %+v", cfg)
		}
		if cfg.DefaultUseWorktree == nil || !*cfg.DefaultUseWorktree {
			t.Fatalf("expected default_use_worktree=true, got %v", cfg.DefaultUseWorktree)
		}
		if cfg.DefaultStartFromOrigin == nil || !*cfg.DefaultStartFromOrigin {
			t.Fatalf("expected default_start_from_origin=true, got %v", cfg.DefaultStartFromOrigin)
		}
		if cfg.WorktreeSubmodules == nil || !*cfg.WorktreeSubmodules {
			t.Fatalf("expected worktree_submodules=true, got %v", cfg.WorktreeSubmodules)
		}
		if cfg.WorktreeSparsePatterns != ".xocode-sparse" {
			t.Fatalf("unexpected sparse path: %q", cfg.WorktreeSparsePatterns)
		}
		if len(cfg.Scripts) != 3 {
			t.Fatalf("expected 3 scripts, got %d", len(cfg.Scripts))
		}
		scripts := cfg.ToProjectScripts()
		if !scripts[1].Async || !scripts[1].StopOnSettle || !scripts[1].Setup {
			t.Fatalf("expected async+stopOnSettle+setup on dev script, got %+v", scripts[1])
		}
		if hash1 == "" {
			t.Fatal("expected non-empty script hash")
		}

		// Modifying a non-script field keeps the script hash stable.
		content2 := strings.Replace(content, "default_use_worktree = true", "default_use_worktree = false", 1)
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(content2), 0o644); err != nil {
			t.Fatal(err)
		}
		_, hash2, _, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatalf("LoadRepoConfig second read failed: %v", err)
		}
		if hash1 != hash2 {
			t.Fatalf("expected identical script hash when scripts unchanged: %s != %s", hash1, hash2)
		}

		// Modifying a script command changes the script hash.
		content3 := strings.Replace(content, "npm ci", "npm install", 1)
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(content3), 0o644); err != nil {
			t.Fatal(err)
		}
		_, hash3, _, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatalf("LoadRepoConfig third read failed: %v", err)
		}
		if hash1 == hash3 {
			t.Fatal("expected different script hash when script command changed")
		}
	})

	t.Run("rejects unknown keys", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte("bogus_key = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := config.LoadRepoConfig(dir); err == nil || !strings.Contains(err.Error(), "unknown keys") {
			t.Fatalf("expected unknown keys error, got %v", err)
		}
	})

	t.Run("enforces 50 script cap", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var b strings.Builder
		for i := range config.MaxRepoScripts + 1 {
			fmt.Fprintf(&b, "[[scripts]]\nname = \"s%d\"\ncommand = \"true\"\n\n", i)
		}
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := config.LoadRepoConfig(dir); err == nil || !strings.Contains(err.Error(), "exceeding the maximum of 50") {
			t.Fatalf("expected 50 script cap error, got %v", err)
		}
	})

	t.Run("rejects sparse patterns path escaping repository", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"../outside", "/etc/passwd"} {
			dir := t.TempDir()
			body := fmt.Sprintf("worktree_sparse_patterns_path = %q\n", bad)
			if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := config.LoadRepoConfig(dir); err == nil {
				t.Fatalf("expected error for sparse path %q", bad)
			}
		}
	})
}

func TestResolveProjectSettingsFourTierInheritance(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	globalDefault, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir missing: %v", err)
	}

	repoCfg := config.RepoConfig{
		DefaultProvider:        "codex",
		DefaultModel:           "repo-model",
		DefaultUseWorktree:     new(true),
		DefaultStartFromOrigin: new(true),
		WorktreeSubmodules:     new(true),
		WorktreeSparsePatterns: ".sparse",
		Scripts: []config.RepoScriptConfig{
			{Name: "setup", Command: "echo repo-setup", Setup: true},
			{Name: "watch", Command: "echo repo-watch", Setup: true, Async: true, StopOnSettle: true},
		},
	}
	repoHash, err := config.RepoScriptsHash(repoCfg.ToProjectScripts())
	if err != nil {
		t.Fatal(err)
	}

	// Tier 4 (default) when no repo, no global overrides, no project overrides.
	projEmpty := domain.Project{ID: "prj_1", WorkspaceRoot: "/tmp/repo"}
	rDefault := config.ResolveProjectSettings(globalDefault, projEmpty, config.RepoConfig{}, "", false)
	if rDefault.DefaultUseWorktree.Value || rDefault.DefaultUseWorktree.Source != config.TierDefault {
		t.Fatalf("expected default false, got %+v", rDefault.DefaultUseWorktree)
	}
	if rDefault.DefaultStartFromOrigin.Value || rDefault.DefaultStartFromOrigin.Source != config.TierDefault {
		t.Fatalf("expected default false, got %+v", rDefault.DefaultStartFromOrigin)
	}
	if rDefault.DefaultModelSelection.Source != config.TierDefault {
		t.Fatalf("expected default model source, got %+v", rDefault.DefaultModelSelection)
	}

	// Tier 3 (repo) beats Tier 4 (default) when global config has no explicit overrides.
	rRepo := config.ResolveProjectSettings(globalDefault, projEmpty, repoCfg, repoHash, true)
	if !rRepo.DefaultUseWorktree.Value || rRepo.DefaultUseWorktree.Source != config.TierRepo {
		t.Fatalf("expected repo true, got %+v", rRepo.DefaultUseWorktree)
	}
	if !rRepo.DefaultStartFromOrigin.Value || rRepo.DefaultStartFromOrigin.Source != config.TierRepo {
		t.Fatalf("expected repo true, got %+v", rRepo.DefaultStartFromOrigin)
	}
	if rRepo.DefaultModelSelection.Value.Model != "repo-model" || rRepo.DefaultModelSelection.Source != config.TierRepo {
		t.Fatalf("expected repo model, got %+v", rRepo.DefaultModelSelection)
	}
	if rRepo.RepoScriptsTrusted {
		t.Fatal("expected repo scripts untrusted before approval")
	}

	// Tier 2 (global) beats Tier 3 (repo) when explicitly set in ~/.xocode/config.toml.
	globalTOML := `
new_worktrees_start_from_origin = false

[defaults]
provider = "claude"
model = "global-model"
use_worktree = false
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	globalExplicit, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir explicit: %v", err)
	}
	rGlobal := config.ResolveProjectSettings(globalExplicit, projEmpty, repoCfg, repoHash, true)
	if rGlobal.DefaultUseWorktree.Value || rGlobal.DefaultUseWorktree.Source != config.TierGlobal {
		t.Fatalf("expected global false overriding repo true, got %+v", rGlobal.DefaultUseWorktree)
	}
	if rGlobal.DefaultStartFromOrigin.Value || rGlobal.DefaultStartFromOrigin.Source != config.TierGlobal {
		t.Fatalf("expected global false overriding repo true, got %+v", rGlobal.DefaultStartFromOrigin)
	}
	if rGlobal.DefaultModelSelection.Value.Model != "global-model" || rGlobal.DefaultModelSelection.Source != config.TierGlobal {
		t.Fatalf("expected global model overriding repo model, got %+v", rGlobal.DefaultModelSelection)
	}

	// Tier 1 (project) beats Tier 2 (global) and Tier 3 (repo), and merges scripts with local override.
	projOverride := domain.Project{
		ID:                         "prj_1",
		WorkspaceRoot:              "/tmp/repo",
		DefaultModelSelection:      &domain.ModelSelection{InstanceID: "codex", Model: "project-model"},
		DefaultUseWorktree:         true,
		DefaultUseWorktreeOverride: new(true),
		DefaultStartFromOrigin:     new(true),
		TrustedRepoScripts:         &domain.RepoScriptTrust{ScriptsHash: repoHash, TrustedAt: time.Now().UTC()},
		Scripts: []domain.ProjectScript{
			{Name: "setup", Command: "echo local-setup", Setup: true},
			{Name: "personal", Command: "echo local-settle", Settle: true},
		},
	}
	rProj := config.ResolveProjectSettings(globalExplicit, projOverride, repoCfg, repoHash, true)
	if !rProj.DefaultUseWorktree.Value || rProj.DefaultUseWorktree.Source != config.TierProject {
		t.Fatalf("expected project true, got %+v", rProj.DefaultUseWorktree)
	}
	if !rProj.DefaultStartFromOrigin.Value || rProj.DefaultStartFromOrigin.Source != config.TierProject {
		t.Fatalf("expected project true, got %+v", rProj.DefaultStartFromOrigin)
	}
	if rProj.DefaultModelSelection.Value.Model != "project-model" || rProj.DefaultModelSelection.Source != config.TierProject {
		t.Fatalf("expected project model, got %+v", rProj.DefaultModelSelection)
	}
	if !rProj.RepoScriptsTrusted {
		t.Fatal("expected repo scripts trusted when hash matches")
	}
	if len(rProj.Scripts) != 3 {
		t.Fatalf("expected 3 merged scripts, got %d: %+v", len(rProj.Scripts), rProj.Scripts)
	}
	if rProj.Scripts[0].Name != "setup" || rProj.Scripts[0].Command != "echo local-setup" || rProj.Scripts[0].Source != config.TierProject {
		t.Fatalf("expected local override for setup script, got %+v", rProj.Scripts[0])
	}
	if rProj.Scripts[1].Name != "watch" || rProj.Scripts[1].Source != config.TierRepo {
		t.Fatalf("expected repo watch script, got %+v", rProj.Scripts[1])
	}
	if rProj.Scripts[2].Name != "personal" || rProj.Scripts[2].Source != config.TierProject {
		t.Fatalf("expected local personal script, got %+v", rProj.Scripts[2])
	}
}

func TestResolveProjectSettingsWorktreePolicyAndCleanup(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	globalDefault, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir default: %v", err)
	}

	repoCfg := config.RepoConfig{
		WorktreeSubmodules:     new(true),
		WorktreeSparsePatterns: ".repo-sparse",
	}
	projEmpty := domain.Project{ID: "prj_wt", WorkspaceRoot: "/tmp/workspace/app"}

	rDefault := config.ResolveProjectSettings(globalDefault, projEmpty, config.RepoConfig{}, "", false)
	if rDefault.WorktreeSubmodules.Value != domain.WorktreeSubmodulesNone || rDefault.WorktreeSubmodules.Source != config.TierDefault {
		t.Fatalf("expected default submodules=none, got %+v", rDefault.WorktreeSubmodules)
	}
	if rDefault.WorktreeSparsePatterns.Value != "" || rDefault.WorktreeSparsePatterns.Source != config.TierDefault {
		t.Fatalf("expected default sparse empty, got %+v", rDefault.WorktreeSparsePatterns)
	}
	if rDefault.WorktreeBaseDir.Value != filepath.Join("/tmp/workspace", ".xocode-worktrees") || rDefault.WorktreeBaseDir.Source != config.TierDefault {
		t.Fatalf("expected default base dir, got %+v", rDefault.WorktreeBaseDir)
	}
	if rDefault.WorktreeBranchTemplate.Value != "xocode/{thread}" || rDefault.WorktreeBranchTemplate.Source != config.TierDefault {
		t.Fatalf("expected default branch template, got %+v", rDefault.WorktreeBranchTemplate)
	}
	if rDefault.WorktreeLayoutHook.Value != "" || rDefault.WorktreeLayoutHook.Source != config.TierDefault {
		t.Fatalf("expected default layout hook empty, got %+v", rDefault.WorktreeLayoutHook)
	}
	if rDefault.WorktreeCleanup.Enabled.Value || rDefault.WorktreeCleanup.Enabled.Source != config.TierDefault {
		t.Fatalf("expected default cleanup enabled=false, got %+v", rDefault.WorktreeCleanup.Enabled)
	}
	if rDefault.WorktreeCleanup.InactiveAfterDays.Value != 7 || rDefault.WorktreeCleanup.InactiveAfterDays.Source != config.TierDefault {
		t.Fatalf("expected default cleanup inactive days=7, got %+v", rDefault.WorktreeCleanup.InactiveAfterDays)
	}

	rRepo := config.ResolveProjectSettings(globalDefault, projEmpty, repoCfg, "", true)
	if rRepo.WorktreeSubmodules.Value != domain.WorktreeSubmodulesRecursive || rRepo.WorktreeSubmodules.Source != config.TierRepo {
		t.Fatalf("expected repo submodules=recursive, got %+v", rRepo.WorktreeSubmodules)
	}
	if rRepo.WorktreeSparsePatterns.Value != ".repo-sparse" || rRepo.WorktreeSparsePatterns.Source != config.TierRepo {
		t.Fatalf("expected repo sparse patterns, got %+v", rRepo.WorktreeSparsePatterns)
	}

	globalTOML := `
[worktree_cleanup]
enabled = true
inactive_after_days = 14
protect_dirty = false
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	globalExplicit, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir explicit: %v", err)
	}
	rGlobal := config.ResolveProjectSettings(globalExplicit, projEmpty, repoCfg, "", true)
	if !rGlobal.WorktreeCleanup.Enabled.Value || rGlobal.WorktreeCleanup.Enabled.Source != config.TierGlobal {
		t.Fatalf("expected global cleanup enabled=true, got %+v", rGlobal.WorktreeCleanup.Enabled)
	}
	if rGlobal.WorktreeCleanup.InactiveAfterDays.Value != 14 || rGlobal.WorktreeCleanup.InactiveAfterDays.Source != config.TierGlobal {
		t.Fatalf("expected global cleanup inactive days=14, got %+v", rGlobal.WorktreeCleanup.InactiveAfterDays)
	}
	if rGlobal.WorktreeCleanup.ProtectDirty.Value || rGlobal.WorktreeCleanup.ProtectDirty.Source != config.TierGlobal {
		t.Fatalf("expected global protect_dirty=false, got %+v", rGlobal.WorktreeCleanup.ProtectDirty)
	}
	if !rGlobal.WorktreeCleanup.CleanSettled.Value || rGlobal.WorktreeCleanup.CleanSettled.Source != config.TierDefault {
		t.Fatalf("expected default clean_settled=true, got %+v", rGlobal.WorktreeCleanup.CleanSettled)
	}

	projOverride := domain.Project{
		ID:            "prj_wt",
		WorkspaceRoot: "/tmp/workspace/app",
		WorktreePolicy: &domain.WorktreePolicy{
			BaseDir:            "/custom/wt",
			BranchTemplate:     "feat/{title}",
			Submodules:         domain.WorktreeSubmodulesInit,
			SparsePatternsPath: "/custom/sparse",
			LayoutHook:         "echo hi",
		},
		WorktreeCleanup: &domain.WorktreeCleanupPolicy{
			Enabled:           new(false),
			InactiveAfterDays: new(3.5),
			CleanSettled:      new(false),
			CleanMergedPR:     new(false),
			ProtectDirty:      new(true),
		},
	}
	rProj := config.ResolveProjectSettings(globalExplicit, projOverride, repoCfg, "", true)
	if rProj.WorktreeBaseDir.Value != "/custom/wt" || rProj.WorktreeBaseDir.Source != config.TierProject {
		t.Fatalf("expected project base dir, got %+v", rProj.WorktreeBaseDir)
	}
	if rProj.WorktreeBranchTemplate.Value != "feat/{title}" || rProj.WorktreeBranchTemplate.Source != config.TierProject {
		t.Fatalf("expected project branch template, got %+v", rProj.WorktreeBranchTemplate)
	}
	if rProj.WorktreeSubmodules.Value != domain.WorktreeSubmodulesInit || rProj.WorktreeSubmodules.Source != config.TierProject {
		t.Fatalf("expected project submodules=init overriding repo, got %+v", rProj.WorktreeSubmodules)
	}
	if rProj.WorktreeSparsePatterns.Value != "/custom/sparse" || rProj.WorktreeSparsePatterns.Source != config.TierProject {
		t.Fatalf("expected project sparse patterns overriding repo, got %+v", rProj.WorktreeSparsePatterns)
	}
	if rProj.WorktreeLayoutHook.Value != "echo hi" || rProj.WorktreeLayoutHook.Source != config.TierProject {
		t.Fatalf("expected project layout hook, got %+v", rProj.WorktreeLayoutHook)
	}
	if rProj.WorktreeCleanup.Enabled.Value || rProj.WorktreeCleanup.Enabled.Source != config.TierProject {
		t.Fatalf("expected project cleanup enabled=false, got %+v", rProj.WorktreeCleanup.Enabled)
	}
	if rProj.WorktreeCleanup.InactiveAfterDays.Value != 3.5 || rProj.WorktreeCleanup.InactiveAfterDays.Source != config.TierProject {
		t.Fatalf("expected project cleanup inactive days=3.5, got %+v", rProj.WorktreeCleanup.InactiveAfterDays)
	}
	if rProj.WorktreeCleanup.CleanSettled.Value || rProj.WorktreeCleanup.CleanSettled.Source != config.TierProject {
		t.Fatalf("expected project clean_settled=false, got %+v", rProj.WorktreeCleanup.CleanSettled)
	}
	if rProj.WorktreeCleanup.CleanMergedPR.Value || rProj.WorktreeCleanup.CleanMergedPR.Source != config.TierProject {
		t.Fatalf("expected project clean_merged_pr=false, got %+v", rProj.WorktreeCleanup.CleanMergedPR)
	}
	if !rProj.WorktreeCleanup.ProtectDirty.Value || rProj.WorktreeCleanup.ProtectDirty.Source != config.TierProject {
		t.Fatalf("expected project protect_dirty=true, got %+v", rProj.WorktreeCleanup.ProtectDirty)
	}
}

func TestLoadRepoConfigInstructionsValidation(t *testing.T) {
	t.Parallel()

	t.Run("parses inline instructions and resolves in project settings", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		body := "instructions = \"Always run go test before committing.\"\n"
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, hash, found, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatalf("LoadRepoConfig failed: %v", err)
		}
		if !found || cfg.Instructions.Inline != "Always run go test before committing." || len(cfg.Instructions.Globs) != 0 {
			t.Fatalf("unexpected inline instructions: %+v", cfg.Instructions)
		}
		resolved := config.ResolveProjectSettings(config.DefaultConfig(t.TempDir()), domain.Project{WorkspaceRoot: dir}, cfg, hash, found)
		if resolved.Instructions.Source != config.TierRepo || resolved.Instructions.Value.Inline != cfg.Instructions.Inline {
			t.Fatalf("unexpected resolved instructions: %+v", resolved.Instructions)
		}
	})

	t.Run("parses glob array instructions without unknown-key error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "docs", "rules.md"), []byte("Use table-driven tests."), 0o644); err != nil {
			t.Fatal(err)
		}
		body := "instructions = [\"docs/*.md\"]\n"
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, _, found, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatalf("LoadRepoConfig failed: %v", err)
		}
		if !found || len(cfg.Instructions.Globs) != 1 || cfg.Instructions.Globs[0] != "docs/*.md" {
			t.Fatalf("unexpected glob instructions: %+v", cfg.Instructions)
		}
	})

	t.Run("rejects escaping or invalid instruction patterns statically and defers symlink checks to resolution", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{
			`instructions = ["../outside.md"]`,
			`instructions = ["/etc/passwd"]`,
			`instructions = ["~/secret.md"]`,
			`instructions = ["C:\\secret.md"]`,
			`instructions = ["[unclosed"]`,
			`instructions = "../outside.md"`,
		} {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(raw+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := config.LoadRepoConfig(dir); err == nil {
				t.Fatalf("expected validation error for %s", raw)
			}
		}

		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "secret.md")
		if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		repoDir := t.TempDir()
		if err := os.Symlink(outsideFile, filepath.Join(repoDir, "leak.md")); err != nil {
			t.Skipf("symlink creation unsupported: %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("instructions = [\"*.md\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, found, err := config.LoadRepoConfig(repoDir); err != nil || !found {
			t.Fatalf("LoadRepoConfig should validate glob syntax statically without walking repo, got found=%v err=%v", found, err)
		}
		if _, err := config.ResolveInstructions(config.ResolveInstructionsInput{WorkspaceRoot: repoDir}); err == nil || !strings.Contains(err.Error(), "escaping") {
			t.Fatalf("expected symlink escape error during ResolveInstructions, got %v", err)
		}
	})

	t.Run("distinguishes inline text from instruction paths", func(t *testing.T) {
		t.Parallel()
		for _, inline := range []string{
			"https://example.com/style.md",
			"Why?",
			"[strict]",
			"*important*",
			"~10ms",
		} {
			dir := t.TempDir()
			body := fmt.Sprintf("instructions = %q\n", inline)
			if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, _, found, err := config.LoadRepoConfig(dir)
			if err != nil || !found {
				t.Fatalf("LoadRepoConfig(%q) failed: found=%v err=%v", inline, found, err)
			}
			if cfg.Instructions.Inline != inline || len(cfg.Instructions.Globs) != 0 {
				t.Fatalf("expected %q to parse as inline text, got %+v", inline, cfg.Instructions)
			}
		}

		for _, glob := range []string{
			"STYLE.md",
			"docs/*.md",
			"docs/rules",
			"*.txt",
		} {
			dir := t.TempDir()
			body := fmt.Sprintf("instructions = %q\n", glob)
			if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, _, found, err := config.LoadRepoConfig(dir)
			if err != nil || !found {
				t.Fatalf("LoadRepoConfig(%q) failed: found=%v err=%v", glob, found, err)
			}
			if cfg.Instructions.Inline != "" || !slices.Equal(cfg.Instructions.Globs, []string{glob}) {
				t.Fatalf("expected %q to parse as glob, got %+v", glob, cfg.Instructions)
			}
		}
	})

	t.Run("round-trips RepoInstructions through TOML encoding", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			in   config.RepoConfig
		}{
			{
				name: "empty instructions omitted",
				in:   config.RepoConfig{DefaultModel: "test-model"},
			},
			{
				name: "inline instructions",
				in: config.RepoConfig{
					DefaultModel: "test-model",
					Instructions: config.RepoInstructions{Inline: "Keep diffs small.\nRun go test."},
				},
			},
			{
				name: "single glob instructions",
				in: config.RepoConfig{
					Instructions: config.RepoInstructions{Globs: []string{"docs/*.md"}},
				},
			},
			{
				name: "multiple glob instructions",
				in: config.RepoConfig{
					Instructions: config.RepoInstructions{Globs: []string{"docs/*.md", "STYLE.md"}},
				},
			},
		}

		for _, tc := range cases {
			var buf bytes.Buffer
			if err := toml.NewEncoder(&buf).Encode(tc.in); err != nil {
				t.Fatalf("%s: encode failed: %v", tc.name, err)
			}
			if tc.in.Instructions.IsEmpty() && strings.Contains(buf.String(), "instructions") {
				t.Fatalf("%s: expected empty instructions omitted, got:\n%s", tc.name, buf.String())
			}
			var decoded config.RepoConfig
			if _, err := toml.Decode(buf.String(), &decoded); err != nil {
				t.Fatalf("%s: decode failed: %v\n%s", tc.name, err, buf.String())
			}
			if decoded.Instructions.Inline != tc.in.Instructions.Inline || !slices.Equal(decoded.Instructions.Globs, tc.in.Instructions.Globs) {
				t.Fatalf("%s: round-trip mismatch: got %+v, want %+v\nTOML:\n%s", tc.name, decoded.Instructions, tc.in.Instructions, buf.String())
			}
		}
	})
}

func TestLifecycleHooksConfigValidationAndTrustHash(t *testing.T) {
	t.Parallel()

	t.Run("parses hooks in config.toml and xocode.toml and includes hooks in trust hash", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		globalTOML := `
[[hooks]]
name = "audit-tools"
event = "PreToolUse"
command = "cat >/dev/null"
matcher = "Bash*"
timeout_seconds = 15
`
		if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		globalCfg, err := config.LoadFromDir(homeDir)
		if err != nil {
			t.Fatalf("LoadFromDir with hooks: %v", err)
		}
		if len(globalCfg.Hooks) != 1 || globalCfg.Hooks[0].Event != domain.HookEventPreToolUse || globalCfg.Hooks[0].TimeoutSeconds != 15 {
			t.Fatalf("unexpected global hooks: %+v", globalCfg.Hooks)
		}

		repoDir := t.TempDir()
		repoTOML := `
[[hooks]]
name = "fmt"
event = "PostToolUse"
command = "gofmt -w ."
matcher = "file_change"

[[hooks]]
name = "lint"
event = "Stop"
command = "go vet ./..."
timeout_seconds = 45
blocking = true
`
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(repoTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		repoCfg, hash1, found, err := config.LoadRepoConfig(repoDir)
		if err != nil || !found {
			t.Fatalf("LoadRepoConfig with hooks: found=%v err=%v", found, err)
		}
		if len(repoCfg.Hooks) != 2 || hash1 == "" {
			t.Fatalf("expected 2 hooks and non-empty trust hash, got hooks=%d hash=%q", len(repoCfg.Hooks), hash1)
		}
		if !repoCfg.Hooks[1].Blocking || repoCfg.Hooks[1].EffectiveTimeout() != 45*time.Second {
			t.Fatalf("unexpected stop hook config: %+v", repoCfg.Hooks[1])
		}

		proj := domain.Project{ID: "prj_hooks", WorkspaceRoot: repoDir}
		untrusted := config.ResolveProjectSettings(globalCfg, proj, repoCfg, hash1, true)
		if untrusted.RepoScriptsTrusted {
			t.Fatal("expected repo hooks untrusted before approval")
		}
		if len(untrusted.Hooks) != 3 || untrusted.Hooks[0].Source != config.TierGlobal || untrusted.Hooks[1].Source != config.TierRepo {
			t.Fatalf("expected merged global + repo hooks, got %+v", untrusted.Hooks)
		}

		proj.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: hash1, TrustedAt: time.Now().UTC()}
		trusted := config.ResolveProjectSettings(globalCfg, proj, repoCfg, hash1, true)
		if !trusted.RepoScriptsTrusted {
			t.Fatal("expected repo hooks trusted when hash matches")
		}

		modified := strings.Replace(repoTOML, "go vet ./...", "golangci-lint run", 1)
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(modified), 0o644); err != nil {
			t.Fatal(err)
		}
		_, hash2, _, err := config.LoadRepoConfig(repoDir)
		if err != nil {
			t.Fatalf("LoadRepoConfig modified: %v", err)
		}
		if hash1 == hash2 {
			t.Fatal("expected trust hash to change when a hook command changes")
		}
	})

	t.Run("rejects invalid hook definitions in xocode.toml and config.toml", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			toml    string
			wantErr string
		}{
			{
				name:    "invalid event",
				toml:    "[[hooks]]\nname = \"bad\"\nevent = \"SessionEnd\"\ncommand = \"true\"\n",
				wantErr: "invalid event",
			},
			{
				name:    "empty command",
				toml:    "[[hooks]]\nname = \"empty\"\nevent = \"Stop\"\ncommand = \"   \"\n",
				wantErr: "non-empty name and command",
			},
			{
				name:    "duplicate name",
				toml:    "[[hooks]]\nname = \"dup\"\nevent = \"Stop\"\ncommand = \"true\"\n[[hooks]]\nname = \"dup\"\nevent = \"PreToolUse\"\ncommand = \"true\"\n",
				wantErr: "duplicate hook name",
			},
			{
				name:    "invalid glob matcher",
				toml:    "[[hooks]]\nname = \"badglob\"\nevent = \"PostToolUse\"\ncommand = \"true\"\nmatcher = \"[unclosed\"\n",
				wantErr: "invalid matcher",
			},
			{
				name:    "timeout exceeds maximum",
				toml:    "[[hooks]]\nname = \"slow\"\nevent = \"Stop\"\ncommand = \"true\"\ntimeout_seconds = 999\n",
				wantErr: "timeout_seconds",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repoDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(tc.toml), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := config.LoadRepoConfig(repoDir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadRepoConfig: expected error containing %q, got %v", tc.wantErr, err)
				}

				homeDir := t.TempDir()
				if err := os.WriteFile(config.ConfigPath(homeDir), []byte(tc.toml), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := config.LoadFromDir(homeDir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadFromDir: expected error containing %q, got %v", tc.wantErr, err)
				}
			})
		}
	})

	t.Run("enforces hook count cap", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var b strings.Builder
		for i := range config.MaxHooks + 1 {
			fmt.Fprintf(&b, "[[hooks]]\nname = \"h%d\"\nevent = \"Stop\"\ncommand = \"true\"\n\n", i)
		}
		if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := config.LoadRepoConfig(dir); err == nil || !strings.Contains(err.Error(), "exceeding the maximum of 50") {
			t.Fatalf("expected hook cap error, got %v", err)
		}
	})

	t.Run("Validate and Save reject invalid hooks and Clone copies hooks independently", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			hooks   []config.HookConfig
			wantErr string
		}{
			{
				name:    "invalid event",
				hooks:   []config.HookConfig{{Name: "bad", Event: "SessionEnd", Command: "true"}},
				wantErr: "invalid event",
			},
			{
				name:    "empty command",
				hooks:   []config.HookConfig{{Name: "empty", Event: domain.HookEventStop, Command: "  "}},
				wantErr: "non-empty name and command",
			},
			{
				name: "duplicate name",
				hooks: []config.HookConfig{
					{Name: "dup", Event: domain.HookEventStop, Command: "true"},
					{Name: "dup", Event: domain.HookEventPreToolUse, Command: "true"},
				},
				wantErr: "duplicate hook name",
			},
			{
				name:    "invalid matcher",
				hooks:   []config.HookConfig{{Name: "glob", Event: domain.HookEventPostToolUse, Command: "true", Matcher: "[bad"}},
				wantErr: "invalid matcher",
			},
			{
				name:    "timeout exceeds maximum",
				hooks:   []config.HookConfig{{Name: "slow", Event: domain.HookEventStop, Command: "true", TimeoutSeconds: config.MaxHookTimeoutSeconds + 1}},
				wantErr: "timeout_seconds",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				homeDir := t.TempDir()
				cfg := config.DefaultConfig(homeDir)
				cfg.Hooks = tc.hooks
				if err := config.Validate(cfg); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Validate: expected error containing %q, got %v", tc.wantErr, err)
				}
				if err := config.Save(cfg); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Save: expected error containing %q, got %v", tc.wantErr, err)
				}
				if _, err := os.Stat(config.ConfigPath(homeDir)); !os.IsNotExist(err) {
					t.Fatalf("Save must not write invalid config.toml, stat err=%v", err)
				}
			})
		}

		orig := config.DefaultConfig(t.TempDir())
		orig.Hooks = []config.HookConfig{{Name: "audit", Event: domain.HookEventPreToolUse, Command: "true"}}
		cloned := orig.Clone()
		cloned.Hooks[0].Name = "mutated"
		if orig.Hooks[0].Name != "audit" {
			t.Fatalf("Clone aliased Hooks slice: got %q", orig.Hooks[0].Name)
		}
	})
}

func TestRepoConfigGitHubAccount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte("github_account = \"  work-dev  \"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, hash1, found, err := config.LoadRepoConfig(dir)
	if err != nil {
		t.Fatalf("LoadRepoConfig: %v", err)
	}
	if !found || cfg.GitHubAccount != "work-dev" {
		t.Fatalf("got found=%v github_account=%q, want true / work-dev", found, cfg.GitHubAccount)
	}
	if hash1 == "" {
		t.Fatal("github_account must produce a non-empty trust hash")
	}

	globalCfg := config.DefaultConfig(t.TempDir())
	proj := domain.Project{ID: "prj_gh", WorkspaceRoot: dir}
	untrusted := config.ResolveProjectSettings(globalCfg, proj, cfg, hash1, true)
	if untrusted.RepoScriptsTrusted {
		t.Fatal("expected repo with github_account to be untrusted before approval")
	}
	proj.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: hash1, TrustedAt: time.Now().UTC()}
	trusted := config.ResolveProjectSettings(globalCfg, proj, cfg, hash1, true)
	if !trusted.RepoScriptsTrusted {
		t.Fatal("expected repo with github_account to be trusted when hash matches")
	}

	if err := os.WriteFile(filepath.Join(dir, config.RepoConfigFileName), []byte("github_account = \"other-dev\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, hash2, _, err := config.LoadRepoConfig(dir)
	if err != nil {
		t.Fatalf("LoadRepoConfig modified: %v", err)
	}
	if hash1 == hash2 {
		t.Fatal("expected trust hash to change when github_account changes")
	}

	scripts := []domain.ProjectScript{{Name: "setup", Command: "echo hi", Setup: true}}
	scriptsOnlyHash, err := config.RepoScriptsHash(scripts)
	if err != nil {
		t.Fatal(err)
	}
	trustScriptsOnlyHash, err := config.RepoTrustHash(scripts, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if trustScriptsOnlyHash != scriptsOnlyHash {
		t.Fatalf("RepoTrustHash without github_account drifted from RepoScriptsHash: %s != %s", trustScriptsOnlyHash, scriptsOnlyHash)
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, config.RepoConfigFileName), []byte("github_account = \"--bad\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := config.LoadRepoConfig(badDir); err == nil || !strings.Contains(err.Error(), "github_account") {
		t.Fatalf("expected invalid github_account error, got %v", err)
	}
}

func TestPermissionRulesLoadValidateAndRepoTrust(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	globalTOML := `
[[permission_rules]]
name = "allow-go-test"
action = "allow"
kind = "command"
command_prefix = "go test"

[[permission_rules]]
name = "deny-rm-rf"
action = "deny"
kind = "command"
command_prefix = "rm -rf"
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	globalCfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if len(globalCfg.PermissionRules) != 2 {
		t.Fatalf("expected 2 global permission rules, got %d", len(globalCfg.PermissionRules))
	}

	repoDir := t.TempDir()
	repoTOML := `
[[permission_rules]]
name = "repo-allow-lint"
action = "allow"
kind = "command"
command_prefix = "make lint"

[[permission_rules]]
name = "repo-deny-push-force"
action = "deny"
kind = "command"
command_prefix = "git push --force"

[[permission_rules]]
name = "repo-ask-deploy"
action = "ask"
kind = "command"
command_prefix = "make deploy"
`
	if err := os.WriteFile(config.RepoConfigPath(repoDir), []byte(repoTOML), 0o600); err != nil {
		t.Fatalf("write xocode.toml: %v", err)
	}
	repoCfg, repoHash, found, err := config.LoadRepoConfig(repoDir)
	if err != nil || !found {
		t.Fatalf("LoadRepoConfig: found=%v err=%v", found, err)
	}
	if repoHash == "" {
		t.Fatal("expected non-empty trust hash when xocode.toml defines allow rules")
	}

	proj := domain.Project{ID: "prj_rules", WorkspaceRoot: repoDir}
	untrusted := config.ResolveProjectSettings(globalCfg, proj, repoCfg, repoHash, true)
	if untrusted.RepoScriptsTrusted {
		t.Fatal("expected untrusted repo config when allow rules are present and not trusted")
	}

	byName := make(map[string]domain.ResolvedPermissionRule, len(untrusted.PermissionRules))
	for _, rr := range untrusted.PermissionRules {
		byName[rr.Rule.Name] = rr
	}
	if r := byName["repo-allow-lint"]; r.Active || !r.Untrusted || r.Tier != domain.PermissionRuleTierRepo {
		t.Fatalf("expected untrusted repo allow rule to be inactive, got %+v", r)
	}
	if r := byName["repo-deny-push-force"]; !r.Active || r.Untrusted {
		t.Fatalf("expected repo deny rule to apply immediately without trust, got %+v", r)
	}
	if r := byName["repo-ask-deploy"]; !r.Active || r.Untrusted {
		t.Fatalf("expected repo ask rule to apply immediately without trust, got %+v", r)
	}

	proj.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: repoHash, TrustedAt: time.Now().UTC()}
	trusted := config.ResolveProjectSettings(globalCfg, proj, repoCfg, repoHash, true)
	if !trusted.RepoScriptsTrusted {
		t.Fatal("expected trusted repo config once hash matches")
	}
	for _, rr := range trusted.PermissionRules {
		if !rr.Active || rr.Untrusted {
			t.Fatalf("expected all rules active after trusting repo config hash, got %+v", rr)
		}
	}

	badRepoDir := t.TempDir()
	badTOML := `
[[permission_rules]]
action = "allow"
command_prefix = "go test && rm -rf /tmp"
`
	if err := os.WriteFile(config.RepoConfigPath(badRepoDir), []byte(badTOML), 0o600); err != nil {
		t.Fatalf("write bad xocode.toml: %v", err)
	}
	if _, _, _, err := config.LoadRepoConfig(badRepoDir); err == nil {
		t.Fatal("expected invalid command_prefix syntax in xocode.toml to fail validation")
	}

	unknownKeyDir := t.TempDir()
	unknownKeyTOML := `
[[permission_rules]]
action = "allow"
command_prefix = "go test"
bogus_key = true
`
	if err := os.WriteFile(config.RepoConfigPath(unknownKeyDir), []byte(unknownKeyTOML), 0o600); err != nil {
		t.Fatalf("write unknown-key xocode.toml: %v", err)
	}
	if _, _, _, err := config.LoadRepoConfig(unknownKeyDir); err == nil {
		t.Fatal("expected unknown key in xocode.toml permission_rules to fail")
	}
}

func TestRepoTrustHashUnifiedSurface(t *testing.T) {
	t.Parallel()

	scripts := []domain.ProjectScript{{Name: "setup", Command: "echo setup", Setup: true}}
	hooks := []config.HookConfig{{Name: "guard", Event: domain.HookEventPermissionRequest, Command: "echo ok"}}
	denyAndAsk := []domain.PermissionRule{
		{Name: "deny-force", Action: domain.PermissionRuleDeny, Kind: domain.RequestKindCommand, CommandPrefix: "git push --force"},
		{Name: "ask-deploy", Action: domain.PermissionRuleAsk, Kind: domain.RequestKindCommand, CommandPrefix: "make deploy"},
	}
	allowRule := domain.PermissionRule{Name: "allow-lint", Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "make lint"}

	scriptsOnlyHash, err := config.RepoScriptsHash(scripts)
	if err != nil {
		t.Fatalf("RepoScriptsHash: %v", err)
	}
	unifiedScriptsOnly, err := config.RepoTrustHash(scripts, nil, "", nil)
	if err != nil {
		t.Fatalf("RepoTrustHash scripts only: %v", err)
	}
	if unifiedScriptsOnly != scriptsOnlyHash {
		t.Fatalf("scripts-only RepoTrustHash drifted from RepoScriptsHash: %s != %s", unifiedScriptsOnly, scriptsOnlyHash)
	}
	scriptsWithDenyAsk, err := config.RepoTrustHash(scripts, nil, "", denyAndAsk)
	if err != nil {
		t.Fatalf("RepoTrustHash scripts + deny/ask: %v", err)
	}
	if scriptsWithDenyAsk != scriptsOnlyHash {
		t.Fatalf("deny/ask rules must not alter scripts-only RepoTrustHash: %s != %s", scriptsWithDenyAsk, scriptsOnlyHash)
	}

	withoutAllow, err := config.RepoTrustHash(scripts, hooks, "work-dev", nil)
	if err != nil {
		t.Fatalf("RepoTrustHash without allow rules: %v", err)
	}
	withDenyAskOnly, err := config.RepoTrustHash(scripts, hooks, "work-dev", denyAndAsk)
	if err != nil {
		t.Fatalf("RepoTrustHash with deny/ask only: %v", err)
	}
	if withDenyAskOnly != withoutAllow {
		t.Fatalf("deny/ask rules must not alter hooks+github_account RepoTrustHash: %s != %s", withDenyAskOnly, withoutAllow)
	}

	withAllFour, err := config.RepoTrustHash(scripts, hooks, "work-dev", append(append([]domain.PermissionRule(nil), denyAndAsk...), allowRule))
	if err != nil {
		t.Fatalf("RepoTrustHash with all four surfaces: %v", err)
	}
	if withAllFour == "" || withAllFour == withoutAllow {
		t.Fatalf("adding allow rule must change RepoTrustHash: before=%q after=%q", withoutAllow, withAllFour)
	}

	repoDir := t.TempDir()
	repoTOML := `
github_account = "work-dev"

[[scripts]]
name = "setup"
command = "echo setup"
setup = true

[[hooks]]
name = "guard"
event = "PermissionRequest"
command = "echo ok"

[[permission_rules]]
name = "deny-force"
action = "deny"
kind = "command"
command_prefix = "git push --force"

[[permission_rules]]
name = "ask-deploy"
action = "ask"
kind = "command"
command_prefix = "make deploy"

[[permission_rules]]
name = "allow-lint"
action = "allow"
kind = "command"
command_prefix = "make lint"
`
	if err := os.WriteFile(config.RepoConfigPath(repoDir), []byte(repoTOML), 0o600); err != nil {
		t.Fatalf("write xocode.toml: %v", err)
	}
	repoCfg, loadedHash, found, err := config.LoadRepoConfig(repoDir)
	if err != nil || !found {
		t.Fatalf("LoadRepoConfig: found=%v err=%v", found, err)
	}
	if loadedHash != withAllFour {
		t.Fatalf("LoadRepoConfig hash %q != expected unified hash %q", loadedHash, withAllFour)
	}

	globalCfg := config.DefaultConfig(t.TempDir())
	proj := domain.Project{
		ID:                 "prj_unified_trust",
		WorkspaceRoot:      repoDir,
		TrustedRepoScripts: &domain.RepoScriptTrust{ScriptsHash: withoutAllow, TrustedAt: time.Now().UTC()},
	}
	stale := config.ResolveProjectSettings(globalCfg, proj, repoCfg, loadedHash, true)
	if stale.RepoScriptsTrusted {
		t.Fatal("expected stale trust hash without allow rule to be rejected")
	}

	proj.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: loadedHash, TrustedAt: time.Now().UTC()}
	trusted := config.ResolveProjectSettings(globalCfg, proj, repoCfg, loadedHash, true)
	if !trusted.RepoScriptsTrusted {
		t.Fatal("expected unified trust hash to trust scripts, hooks, github_account, and allow rules together")
	}
	for _, rr := range trusted.PermissionRules {
		if !rr.Active || rr.Untrusted {
			t.Fatalf("expected all permission rules active once unified trust hash matches, got %+v", rr)
		}
	}
}

func TestSaveLoadRoundTripPreservesImplicitAndExplicitWorktreeDefaults(t *testing.T) {
	t.Parallel()

	repoCfg := config.RepoConfig{
		DefaultUseWorktree:     new(true),
		DefaultStartFromOrigin: new(true),
	}
	proj := domain.Project{ID: "prj_rt", WorkspaceRoot: "/tmp/repo"}

	t.Run("saving config without explicit worktree defaults preserves repo true", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if _, err := config.Init(home, false); err != nil {
			t.Fatalf("Init: %v", err)
		}
		loaded, err := config.LoadFromDir(home)
		if err != nil {
			t.Fatalf("LoadFromDir after Init: %v", err)
		}
		if loaded.Explicit.UseWorktree || loaded.Explicit.StartFromOrigin {
			t.Fatalf("expected implicit worktree flags after Init, got %+v", loaded.Explicit)
		}
		updated, err := config.Update(home, func(cfg *config.Config) error {
			cfg.Defaults.Theme = config.ThemeDark
			return nil
		})
		if err != nil {
			t.Fatalf("Update unrelated field: %v", err)
		}
		raw, err := os.ReadFile(config.ConfigPath(home))
		if err != nil {
			t.Fatalf("read config.toml: %v", err)
		}
		if strings.Contains(string(raw), "use_worktree") {
			t.Fatalf("config.toml unexpectedly encoded implicit use_worktree:\n%s", raw)
		}
		if strings.Contains(string(raw), "new_worktrees_start_from_origin") {
			t.Fatalf("config.toml unexpectedly encoded implicit new_worktrees_start_from_origin:\n%s", raw)
		}
		resolved := config.ResolveProjectSettings(updated, proj, repoCfg, "", true)
		if !resolved.DefaultUseWorktree.Value || resolved.DefaultUseWorktree.Source != config.TierRepo {
			t.Fatalf("expected repo default_use_worktree=true after Save->Load, got %+v", resolved.DefaultUseWorktree)
		}
		if !resolved.DefaultStartFromOrigin.Value || resolved.DefaultStartFromOrigin.Source != config.TierRepo {
			t.Fatalf("expected repo default_start_from_origin=true after Save->Load, got %+v", resolved.DefaultStartFromOrigin)
		}
	})

	t.Run("saving config with explicit false preserves global override over repo true", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		initial := "new_worktrees_start_from_origin = false\n\n[defaults]\nuse_worktree = false\n"
		if err := os.WriteFile(config.ConfigPath(home), []byte(initial), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		loaded, err := config.LoadFromDir(home)
		if err != nil {
			t.Fatalf("LoadFromDir: %v", err)
		}
		if err := config.Save(loaded); err != nil {
			t.Fatalf("Save: %v", err)
		}
		reloaded, err := config.LoadFromDir(home)
		if err != nil {
			t.Fatalf("LoadFromDir after Save: %v", err)
		}
		if !reloaded.Explicit.UseWorktree || reloaded.Defaults.UseWorktree {
			t.Fatalf("expected explicit use_worktree=false after round-trip, got explicit=%+v val=%v", reloaded.Explicit, reloaded.Defaults.UseWorktree)
		}
		if !reloaded.Explicit.StartFromOrigin || reloaded.NewWorktreesStartFromOrigin {
			t.Fatalf("expected explicit new_worktrees_start_from_origin=false after round-trip, got explicit=%+v val=%v", reloaded.Explicit, reloaded.NewWorktreesStartFromOrigin)
		}
		resolved := config.ResolveProjectSettings(reloaded, proj, repoCfg, "", true)
		if resolved.DefaultUseWorktree.Value || resolved.DefaultUseWorktree.Source != config.TierGlobal {
			t.Fatalf("expected global use_worktree=false overriding repo true, got %+v", resolved.DefaultUseWorktree)
		}
		if resolved.DefaultStartFromOrigin.Value || resolved.DefaultStartFromOrigin.Source != config.TierGlobal {
			t.Fatalf("expected global new_worktrees_start_from_origin=false overriding repo true, got %+v", resolved.DefaultStartFromOrigin)
		}
	})

	t.Run("Update toggling worktree booleans persists explicit values", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if _, err := config.Init(home, false); err != nil {
			t.Fatalf("Init: %v", err)
		}
		setTrue, err := config.Update(home, func(cfg *config.Config) error {
			cfg.Defaults.UseWorktree = true
			cfg.NewWorktreesStartFromOrigin = true
			return nil
		})
		if err != nil {
			t.Fatalf("Update true: %v", err)
		}
		if !setTrue.Defaults.UseWorktree || !setTrue.Explicit.UseWorktree || !setTrue.NewWorktreesStartFromOrigin || !setTrue.Explicit.StartFromOrigin {
			t.Fatalf("expected explicit true values after Update, got %+v explicit=%+v", setTrue.Defaults, setTrue.Explicit)
		}
		setFalse, err := config.Update(home, func(cfg *config.Config) error {
			cfg.Defaults.UseWorktree = false
			cfg.NewWorktreesStartFromOrigin = false
			return nil
		})
		if err != nil {
			t.Fatalf("Update false: %v", err)
		}
		if setFalse.Defaults.UseWorktree || !setFalse.Explicit.UseWorktree || setFalse.NewWorktreesStartFromOrigin || !setFalse.Explicit.StartFromOrigin {
			t.Fatalf("expected explicit false values after toggling back, got %+v explicit=%+v", setFalse.Defaults, setFalse.Explicit)
		}
	})
}

func TestDefaultAutoPullAndVCSConfig(t *testing.T) {
	t.Parallel()

	globalCfg := config.DefaultConfig(t.TempDir())
	if got := globalCfg.VCS.EffectiveFetchInterval(); got != 60*time.Second {
		t.Fatalf("default EffectiveFetchInterval = %v, want 60s", got)
	}

	proj := domain.Project{ID: "p1", WorkspaceRoot: t.TempDir()}
	rDefault := config.ResolveProjectSettings(globalCfg, proj, config.RepoConfig{}, "", false)
	if rDefault.DefaultAutoPull.Value || rDefault.DefaultAutoPull.Source != config.TierDefault {
		t.Fatalf("expected defaultAutoPull=false from default tier, got %+v", rDefault.DefaultAutoPull)
	}

	proj.DefaultAutoPull = new(true)
	rProj := config.ResolveProjectSettings(globalCfg, proj, config.RepoConfig{}, "", false)
	if !rProj.DefaultAutoPull.Value || rProj.DefaultAutoPull.Source != config.TierProject {
		t.Fatalf("expected defaultAutoPull=true from project tier, got %+v", rProj.DefaultAutoPull)
	}

	parsed, err := config.Parse(t.TempDir(), []byte("[vcs]\nfetch_interval_seconds = 15\n"))
	if err != nil {
		t.Fatalf("Parse valid vcs config: %v", err)
	}
	if got := parsed.VCS.EffectiveFetchInterval(); got != 15*time.Second {
		t.Fatalf("parsed EffectiveFetchInterval = %v, want 15s", got)
	}

	disabled, err := config.Parse(t.TempDir(), []byte("[vcs]\nfetch_interval_seconds = 0\n"))
	if err != nil {
		t.Fatalf("Parse disabled vcs config: %v", err)
	}
	if got := disabled.VCS.EffectiveFetchInterval(); got != 0 {
		t.Fatalf("disabled EffectiveFetchInterval = %v, want 0", got)
	}

	if _, err := config.Parse(t.TempDir(), []byte("[vcs]\nfetch_interval_seconds = -5\n")); err == nil {
		t.Fatalf("expected error for negative vcs.fetch_interval_seconds")
	}
}
