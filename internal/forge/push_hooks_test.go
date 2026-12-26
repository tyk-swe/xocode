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

	if _, err := forge.InspectPushHooks(t.Context(), t.TempDir()); err == nil {
		t.Fatal("expected InspectPushHooks to fail closed outside a git repository")
	}

	hooks, err := forge.InspectPushHooks(t.Context(), dir)
	if err != nil || len(hooks) != 0 {
		t.Fatalf("expected no hooks in clean repo, got %+v, err=%v", hooks, err)
	}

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

	wtDir := filepath.Join(t.TempDir(), "wt")
	runGit(t, dir, "worktree", "add", "-b", "wt-branch", wtDir)
	wtHooks, err := forge.InspectPushHooks(t.Context(), wtDir)
	if err != nil || len(wtHooks) != 2 {
		t.Fatalf("expected worktree to inherit hooks, got %+v, err=%v", wtHooks, err)
	}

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

	runGit(t, dir, "config", "hook.precommitonly.command", "gofmt -l .")
	runGit(t, dir, "config", "hook.precommitonly.event", "pre-commit")

	runGit(t, dir, "config", "hook.lint.command", "golangci-lint run")

	runGit(t, dir, "config", "hook.pushcheck.command", "go test ./...")
	runGit(t, dir, "config", "--add", "hook.pushcheck.event", "pre-commit")
	runGit(t, dir, "config", "--add", "hook.pushcheck.event", "pre-push")

	runGit(t, dir, "config", "hook.reftx.command", "audit-refs")
	runGit(t, dir, "config", "hook.reftx.event", "reference-transaction")

	runGit(t, dir, "config", "hook.guarded.command", "echo commit-only")
	runGit(t, dir, "config", "hook.guarded.event", "pre-commit")
	runGit(t, dir, "config", "hook.guarded push.command", "echo push-with-space")
	runGit(t, dir, "config", "hook.guarded push.event", "pre-push")

	runGit(t, dir, "config", "hook.only commit.command", "gofmt -l .")
	runGit(t, dir, "config", "hook.only commit.event", "pre-commit")

	runGit(t, dir, "config", "hook.multi line.command", "echo line1\necho line2")
	runGit(t, dir, "config", "hook.multi line.event", "pre-push")

	hooks, err = forge.InspectPushHooks(t.Context(), dir)
	if err != nil {
		t.Fatalf("InspectPushHooks with config hooks: %v", err)
	}
	if len(hooks) != 6 {
		t.Fatalf("expected 6 hooks (pre-push, lint, pushcheck, reftx, guarded push, multi line), got %+v", hooks)
	}
	for _, excluded := range []string{"precommitonly", "guarded", "only commit"} {
		if slices.ContainsFunc(hooks, func(h forge.LocalGitHook) bool {
			return h.Name == excluded
		}) {
			t.Fatalf("pre-commit-only hook %q should not trigger push-hook gate: %+v", excluded, hooks)
		}
	}
	for _, want := range []struct {
		name, source, command string
	}{
		{name: "lint", source: "hook.lint.command", command: "golangci-lint run"},
		{name: "pushcheck", source: "hook.pushcheck.command", command: "go test ./..."},
		{name: "reftx", source: "hook.reftx.command", command: "audit-refs"},
		{name: "guarded push", source: "hook.guarded push.command", command: "echo push-with-space"},
		{name: "multi line", source: "hook.multi line.command", command: "echo line1\necho line2"},
	} {
		if !slices.ContainsFunc(hooks, func(h forge.LocalGitHook) bool {
			return h.Name == want.name && h.Source == want.source && h.Command == want.command
		}) {
			t.Fatalf("missing %+v in %+v", want, hooks)
		}
	}
}
