package forge_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/forge"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initGitRepoForHookTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial")
	return dir
}

func TestResolveHeadBranch(t *testing.T) {
	t.Parallel()
	dir := initGitRepoForHookTest(t)

	branch, err := forge.ResolveHeadBranch(t.Context(), dir, "")
	if err != nil || branch != "main" {
		t.Fatalf("ResolveHeadBranch = %q, %v; want main", branch, err)
	}

	runGit(t, dir, "checkout", "-b", "feature/push-hooks")
	branch, err = forge.ResolveHeadBranch(t.Context(), dir, "")
	if err != nil || branch != "feature/push-hooks" {
		t.Fatalf("ResolveHeadBranch = %q, %v; want feature/push-hooks", branch, err)
	}

	explicit, err := forge.ResolveHeadBranch(t.Context(), dir, "explicit-branch")
	if err != nil || explicit != "explicit-branch" {
		t.Fatalf("ResolveHeadBranch explicit = %q, %v; want explicit-branch", explicit, err)
	}
}

func TestInspectPushHooks(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := initGitRepoForHookTest(t)

	hooks, err := forge.InspectPushHooks(t.Context(), dir)
	if err != nil || len(hooks) != 0 {
		t.Fatalf("expected no hooks in clean repo, got %+v, err=%v", hooks, err)
	}

	// Non-executable pre-push hook should be ignored on Unix.
	hooksDir := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prePushPath := filepath.Join(hooksDir, "pre-push")
	if err := os.WriteFile(prePushPath, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		hooks, err = forge.InspectPushHooks(t.Context(), dir)
		if err != nil || len(hooks) != 0 {
			t.Fatalf("non-executable pre-push should be ignored, got %+v, err=%v", hooks, err)
		}
	}

	// Make pre-push and reference-transaction executable.
	if err := os.Chmod(prePushPath, 0o755); err != nil {
		t.Fatal(err)
	}
	refTxPath := filepath.Join(hooksDir, "reference-transaction")
	if err := os.WriteFile(refTxPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	hooks, err = forge.InspectPushHooks(t.Context(), dir)
	if err != nil {
		t.Fatalf("InspectPushHooks: %v", err)
	}
	if len(hooks) != 2 {
		t.Fatalf("expected 2 hooks, got %+v", hooks)
	}
	if !slices.ContainsFunc(hooks, func(h forge.LocalGitHook) bool {
		return h.Name == "pre-push" && strings.HasSuffix(h.Source, "pre-push")
	}) ||
		!slices.ContainsFunc(hooks, func(h forge.LocalGitHook) bool {
			return h.Name == "reference-transaction" && strings.HasSuffix(h.Source, "reference-transaction")
		}) {
		t.Fatalf("unexpected hooks: %+v", hooks)
	}

	// Linked worktree should still find the repo's hooks via git rev-parse --git-path hooks.
	wtDir := filepath.Join(t.TempDir(), "wt")
	runGit(t, dir, "worktree", "add", "-b", "wt-branch", wtDir)
	wtHooks, err := forge.InspectPushHooks(t.Context(), wtDir)
	if err != nil || len(wtHooks) != 2 {
		t.Fatalf("expected worktree to inherit hooks, got %+v, err=%v", wtHooks, err)
	}

	// Custom core.hooksPath overrides .git/hooks.
	customDir := filepath.Join(dir, ".githooks")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customPrePush := filepath.Join(customDir, "pre-push")
	if err := os.WriteFile(customPrePush, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "config", "core.hooksPath", ".githooks")
	hooks, err = forge.InspectPushHooks(t.Context(), dir)
	if err != nil || len(hooks) != 1 || hooks[0].Name != "pre-push" || !strings.Contains(hooks[0].Source, ".githooks") {
		t.Fatalf("expected single core.hooksPath pre-push hook, got %+v, err=%v", hooks, err)
	}

	// Configured hook.<name>.command is also detected.
	runGit(t, dir, "config", "hook.lint.command", "golangci-lint run")
	hooks, err = forge.InspectPushHooks(t.Context(), dir)
	if err != nil || len(hooks) != 2 {
		t.Fatalf("expected pre-push + hook.lint.command, got %+v, err=%v", hooks, err)
	}
	if !slices.ContainsFunc(hooks, func(h forge.LocalGitHook) bool {
		return h.Name == "lint" && h.Command == "golangci-lint run" && h.Source == "hook.lint.command"
	}) {
		t.Fatalf("missing hook.lint.command in %+v", hooks)
	}
}
