package cli_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestProjectShowSetTrustAndScriptsCLI(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "team-app")
	marker := filepath.Join(t.TempDir(), "setup-ran")

	repoTOML := `default_model = "repo-default-model"
default_use_worktree = true
default_start_from_origin = false
worktree_submodules = true

[[scripts]]
name = "bootstrap"
command = "printf ok > '` + marker + `'"
setup = true

[[scripts]]
name = "watcher"
command = "sleep 30"
setup = true
async = true
stop_on_settle = true
`
	repoConfigPath := filepath.Join(repoDir, config.RepoConfigFileName)
	if err := os.WriteFile(repoConfigPath, []byte(repoTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}

	mustRunCLI(t, homeDir, adapters, "project", "add", repoDir)

	// 1. project show --json reports repo tier values and untrusted status.
	showJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "show", repoDir)
	var shown app.ProjectShowResult
	if err := json.Unmarshal([]byte(showJSON), &shown); err != nil {
		t.Fatalf("unmarshal project show: %v\n%s", err, showJSON)
	}
	if !shown.Settings.RepoConfigFound {
		t.Fatal("expected RepoConfigFound=true")
	}
	if shown.Settings.RepoScriptsTrusted {
		t.Fatal("expected RepoScriptsTrusted=false initially")
	}
	if !shown.Settings.DefaultUseWorktree.Value || shown.Settings.DefaultUseWorktree.Source != config.TierRepo {
		t.Fatalf("expected default_use_worktree=true from repo, got %+v", shown.Settings.DefaultUseWorktree)
	}
	if shown.Settings.DefaultModelSelection.Value.Model != "repo-default-model" || shown.Settings.DefaultModelSelection.Source != config.TierRepo {
		t.Fatalf("expected repo-default-model from repo, got %+v", shown.Settings.DefaultModelSelection)
	}
	if shown.Settings.WorktreeSubmodules.Value != domain.WorktreeSubmodulesRecursive || shown.Settings.WorktreeSubmodules.Source != config.TierRepo {
		t.Fatalf("expected worktree_submodules=recursive from repo, got %+v", shown.Settings.WorktreeSubmodules)
	}
	if len(shown.Settings.Scripts) != 2 {
		t.Fatalf("expected 2 repo scripts, got %d", len(shown.Settings.Scripts))
	}

	// Text output of project show includes source tiers and script names.
	showText := mustRunCLI(t, homeDir, adapters, "project", "show", repoDir)
	for _, want := range []string{"default_use_worktree", "repo", "untrusted", "bootstrap", "watcher"} {
		if !strings.Contains(showText, want) {
			t.Fatalf("expected %q in project show output:\n%s", want, showText)
		}
	}

	// 2. project set stores local overrides in SQLite without modifying xocode.toml on disk.
	setJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "set", repoDir,
		"--use-worktree=false", "--start-from-origin=true", "--provider", string(adapter.InstanceID()), "--model", "local-model")
	var afterSet app.ProjectShowResult
	if err := json.Unmarshal([]byte(setJSON), &afterSet); err != nil {
		t.Fatalf("unmarshal project set: %v\n%s", err, setJSON)
	}
	if afterSet.Settings.DefaultUseWorktree.Value || afterSet.Settings.DefaultUseWorktree.Source != config.TierProject {
		t.Fatalf("expected project override false, got %+v", afterSet.Settings.DefaultUseWorktree)
	}
	if !afterSet.Settings.DefaultStartFromOrigin.Value || afterSet.Settings.DefaultStartFromOrigin.Source != config.TierProject {
		t.Fatalf("expected project override start_from_origin=true, got %+v", afterSet.Settings.DefaultStartFromOrigin)
	}
	if afterSet.Settings.DefaultModelSelection.Value.Model != "local-model" || afterSet.Settings.DefaultModelSelection.Source != config.TierProject {
		t.Fatalf("expected project override model, got %+v", afterSet.Settings.DefaultModelSelection)
	}
	diskAfterSet, err := os.ReadFile(repoConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskAfterSet) != repoTOML {
		t.Fatal("project set modified xocode.toml on disk")
	}

	// 3. project script add, list, remove manage local scripts via CLI.
	addJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "script", "add", repoDir,
		"--name", "personal-settle", "--command", "echo bye", "--settle")
	var addRes app.ProjectScriptAddResult
	if err := json.Unmarshal([]byte(addJSON), &addRes); err != nil {
		t.Fatalf("unmarshal script add: %v\n%s", err, addJSON)
	}
	if addRes.Script.Name != "personal-settle" || !addRes.Script.Settle {
		t.Fatalf("unexpected added script: %+v", addRes.Script)
	}

	listJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "script", "list", repoDir)
	var listed []config.ResolvedProjectScript
	if err := json.Unmarshal([]byte(listJSON), &listed); err != nil {
		t.Fatalf("unmarshal script list: %v\n%s", err, listJSON)
	}
	if len(listed) != 3 {
		t.Fatalf("expected 3 merged scripts, got %d: %+v", len(listed), listed)
	}

	// Attempting to remove a repo-only script fails clearly.
	if _, _, err := runCLI(t, homeDir, adapters, "project", "script", "remove", repoDir, "bootstrap"); err == nil || !strings.Contains(err.Error(), config.RepoConfigFileName) {
		t.Fatalf("expected error explaining bootstrap is in xocode.toml, got %v", err)
	}

	rmJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "script", "remove", repoDir, "personal-settle")
	var rmRes app.ProjectScriptRemoveResult
	if err := json.Unmarshal([]byte(rmJSON), &rmRes); err != nil {
		t.Fatalf("unmarshal script remove: %v\n%s", err, rmJSON)
	}
	if rmRes.Removed != "personal-settle" {
		t.Fatalf("expected removed personal-settle, got %+v", rmRes)
	}

	// 4. project trust & --revoke toggle SQLite trust status.
	trustJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "trust", repoDir)
	var trustRes app.ProjectTrustResult
	if err := json.Unmarshal([]byte(trustJSON), &trustRes); err != nil {
		t.Fatalf("unmarshal project trust: %v\n%s", err, trustJSON)
	}
	if !trustRes.Trusted || trustRes.ScriptCount != 2 || trustRes.ScriptsHash == "" {
		t.Fatalf("unexpected trust result: %+v", trustRes)
	}

	showTrusted := mustRunCLI(t, homeDir, adapters, "--json", "project", "show", repoDir)
	if err := json.Unmarshal([]byte(showTrusted), &shown); err != nil {
		t.Fatal(err)
	}
	if !shown.Settings.RepoScriptsTrusted {
		t.Fatal("expected RepoScriptsTrusted=true after project trust")
	}

	revokeJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "trust", repoDir, "--revoke")
	var revokeRes app.ProjectTrustResult
	if err := json.Unmarshal([]byte(revokeJSON), &revokeRes); err != nil {
		t.Fatalf("unmarshal project trust --revoke: %v\n%s", err, revokeJSON)
	}
	if revokeRes.Trusted {
		t.Fatal("expected Trusted=false after --revoke")
	}
}

func TestProjectInitAndConfigCustomInstructionsCLI(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/test\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	initJSON := mustRunCLI(t, homeDir, nil, "--json", "project", "init", repoDir)
	var initRes config.ScaffoldResult
	if err := json.Unmarshal([]byte(initJSON), &initRes); err != nil {
		t.Fatalf("unmarshal project init: %v\n%s", err, initJSON)
	}
	if initRes.Overwritten || initRes.Path != filepath.Join(repoDir, config.AgentsFileName) {
		t.Fatalf("unexpected project init result: %+v", initRes)
	}
	if _, err := os.Stat(initRes.Path); err != nil {
		t.Fatalf("expected AGENTS.md created: %v", err)
	}

	if _, _, err := runCLI(t, homeDir, nil, "project", "init", repoDir); err == nil {
		t.Fatal("expected project init without --force to refuse overwriting existing AGENTS.md")
	}

	forceJSON := mustRunCLI(t, homeDir, nil, "--json", "project", "init", "--force", repoDir)
	var forceRes config.ScaffoldResult
	if err := json.Unmarshal([]byte(forceJSON), &forceRes); err != nil {
		t.Fatalf("unmarshal project init --force: %v\n%s", err, forceJSON)
	}
	if !forceRes.Overwritten {
		t.Fatalf("expected Overwritten=true with --force, got %+v", forceRes)
	}

	mustRunCLI(t, homeDir, nil, "config", "set", "custom_instructions", "Always write concise tests.")
	showOut := mustRunCLI(t, homeDir, nil, "config", "show")
	if !strings.Contains(showOut, "Always write concise tests.") {
		t.Fatalf("expected config show to display saved custom_instructions, got:\n%s", showOut)
	}
}

func TestConfigAndProjectShowTrustLifecycleHooksCLI(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "hooks-only")

	globalTOML := `[[hooks]]
name = "global-audit"
event = "PreToolUse"
matcher = "Bash*"
timeout_seconds = 15
blocking = true
command = "echo global"
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	repoTOML := `[[hooks]]
name = "repo-stop-check"
event = "Stop"
command = "echo stop"
`
	if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(repoTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgText := mustRunCLI(t, homeDir, nil, "config", "show")
	for _, want := range []string{"Lifecycle Hooks (1):", "global-audit", "PreToolUse", "Bash*", "15s", "echo global"} {
		if !strings.Contains(cfgText, want) {
			t.Fatalf("config show missing %q:\n%s", want, cfgText)
		}
	}

	cfgJSON := mustRunCLI(t, homeDir, nil, "config", "show", "--json")
	var cfgPayload struct {
		Hooks []config.HookConfig `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(cfgJSON), &cfgPayload); err != nil {
		t.Fatalf("unmarshal config show --json: %v\n%s", err, cfgJSON)
	}
	if len(cfgPayload.Hooks) != 1 || cfgPayload.Hooks[0].Name != "global-audit" {
		t.Fatalf("expected global-audit hook in config show JSON, got %+v", cfgPayload.Hooks)
	}

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}
	mustRunCLI(t, homeDir, adapters, "project", "add", repoDir)

	untrustedText := mustRunCLI(t, homeDir, adapters, "project", "show", repoDir)
	for _, want := range []string{
		"Repo Trust:",
		"untrusted",
		"Scripts (0):",
		"Lifecycle Hooks (2):",
		"global-audit",
		"repo-stop-check",
		"Stop",
		"30s",
	} {
		if !strings.Contains(untrustedText, want) {
			t.Fatalf("project show (untrusted) missing %q:\n%s", want, untrustedText)
		}
	}

	trustText := mustRunCLI(t, homeDir, adapters, "project", "trust", repoDir)
	if !strings.Contains(trustText, "Trusted 0 repo script(s) and 1 lifecycle hook(s)") {
		t.Fatalf("expected hook count in project trust output, got:\n%s", trustText)
	}

	trustJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "trust", repoDir)
	var trustRes app.ProjectTrustResult
	if err := json.Unmarshal([]byte(trustJSON), &trustRes); err != nil {
		t.Fatalf("unmarshal project trust --json: %v\n%s", err, trustJSON)
	}
	if !trustRes.Trusted || trustRes.ScriptCount != 0 || trustRes.HookCount != 1 {
		t.Fatalf("unexpected trust result for hooks-only repo: %+v", trustRes)
	}

	trustedText := mustRunCLI(t, homeDir, adapters, "project", "show", repoDir)
	if !strings.Contains(trustedText, "Repo Trust:        trusted") {
		t.Fatalf("expected trusted status in project show:\n%s", trustedText)
	}
	if strings.Contains(trustedText, "untrusted") {
		t.Fatalf("expected no untrusted hooks after trust:\n%s", trustedText)
	}

	revokeText := mustRunCLI(t, homeDir, adapters, "project", "trust", "--revoke", repoDir)
	if !strings.Contains(revokeText, "scripts and lifecycle hooks") {
		t.Fatalf("expected revoke output to mention scripts and lifecycle hooks, got:\n%s", revokeText)
	}
}

func TestProjectSetConsolidationDeprecatedAliasHelpAndShow(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "consolidated-app")
	extraDir := newCLIRepo(t, "extra-lib")
	sparseFile := filepath.Join(t.TempDir(), "sparse-patterns")
	if err := os.WriteFile(sparseFile, []byte("src/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}

	for _, args := range [][]string{
		{"project", "--help"},
		{"project", "set", "--help"},
		{"project", "script", "add", "--help"},
	} {
		helpOut := mustRunCLI(t, homeDir, adapters, args...)
		if strings.Contains(strings.ToLower(helpOut), "sqlite") {
			t.Fatalf("unexpected SQLite reference in %v output:\n%s", args, helpOut)
		}
	}

	mustRunCLI(t, homeDir, adapters, "project", "add", repoDir)

	setJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "set", repoDir,
		"--title", "Unified App",
		"--provider", "mock",
		"--model", "mock-v2",
		"--use-worktree=true",
		"--worktree-submodules", "recursive",
		"--worktree-sparse-patterns", sparseFile,
		"--worktree-layout-hook", "echo ready",
		"--worktree-cleanup-enabled=true",
		"--worktree-cleanup-inactive-days", "5",
		"--track", extraDir,
		"--ignore-repo", "vendor-*",
	)
	var setRes app.ProjectShowResult
	if err := json.Unmarshal([]byte(setJSON), &setRes); err != nil {
		t.Fatalf("unmarshal consolidated project set: %v\n%s", err, setJSON)
	}
	if setRes.Project.Title != "Unified App" {
		t.Fatalf("expected title Unified App, got %q", setRes.Project.Title)
	}
	if setRes.Settings.DefaultModelSelection.Value.Model != "mock-v2" || setRes.Settings.DefaultModelSelection.Source != config.TierProject {
		t.Fatalf("expected project model override, got %+v", setRes.Settings.DefaultModelSelection)
	}
	if setRes.Settings.WorktreeSubmodules.Value != domain.WorktreeSubmodulesRecursive || setRes.Settings.WorktreeSubmodules.Source != config.TierProject {
		t.Fatalf("expected project worktree_submodules=recursive, got %+v", setRes.Settings.WorktreeSubmodules)
	}
	if setRes.Settings.WorktreeSparsePatterns.Value != sparseFile || setRes.Settings.WorktreeSparsePatterns.Source != config.TierProject {
		t.Fatalf("expected project sparse patterns %q, got %+v", sparseFile, setRes.Settings.WorktreeSparsePatterns)
	}
	if !setRes.Settings.WorktreeCleanup.Enabled.Value || setRes.Settings.WorktreeCleanup.Enabled.Source != config.TierProject {
		t.Fatalf("expected project cleanup enabled=true, got %+v", setRes.Settings.WorktreeCleanup.Enabled)
	}
	if setRes.Settings.WorktreeCleanup.InactiveAfterDays.Value != 5 || setRes.Settings.WorktreeCleanup.InactiveAfterDays.Source != config.TierProject {
		t.Fatalf("expected project cleanup inactive days=5, got %+v", setRes.Settings.WorktreeCleanup.InactiveAfterDays)
	}

	showText := mustRunCLI(t, homeDir, adapters, "project", "show", repoDir)
	for _, want := range []string{
		"Workflow Triggers:",
		"worktree_base_dir",
		"worktree_branch_template",
		"worktree_submodules",
		"recursive",
		"worktree_sparse_patterns_path",
		sparseFile,
		"worktree_layout_hook",
		"echo ready",
		"worktree_cleanup_enabled",
		"worktree_cleanup_inactive_days",
		"Repositories (",
		"Tracked Folders (",
		"Ignored Repos (",
		"vendor-*",
	} {
		if !strings.Contains(showText, want) {
			t.Fatalf("expected %q in project show output:\n%s", want, showText)
		}
	}

	cfgOut, cfgErr, err := runCLI(t, homeDir, adapters, "--json", "project", "config", repoDir, "--worktree-submodules", "init")
	if err != nil {
		t.Fatalf("project config alias failed: %v (stderr=%s)", err, cfgErr)
	}
	if !strings.Contains(cfgErr, "deprecated") || !strings.Contains(cfgErr, "xocode project set") {
		t.Fatalf("expected deprecation warning on stderr, got: %q", cfgErr)
	}
	var aliasRes app.ProjectShowResult
	if err := json.Unmarshal([]byte(cfgOut), &aliasRes); err != nil {
		t.Fatalf("unmarshal project config alias json: %v\n%s", err, cfgOut)
	}
	if aliasRes.Settings.WorktreeSubmodules.Value != domain.WorktreeSubmodulesInit || aliasRes.Settings.WorktreeSubmodules.Source != config.TierProject {
		t.Fatalf("expected project config alias to update worktree_submodules=init, got %+v", aliasRes.Settings.WorktreeSubmodules)
	}
}

func TestProjectShowMissingHealthAndRelocateCLI(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	oldDir := newCLIRepo(t, "movable-app")
	newDir := newCLIRepo(t, "movable-app-new")
	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}

	addOut := mustRunCLI(t, homeDir, adapters, "--json", "project", "add", oldDir)
	var added struct {
		Project domain.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal project add: %v\n%s", err, addOut)
	}

	mustRunCLI(t, homeDir, adapters, "thread", "start", "--project", string(added.Project.ID), "--provider", "mock", "--title", "Preserved thread")

	if err := os.RemoveAll(oldDir); err != nil {
		t.Fatalf("remove old project dir: %v", err)
	}

	showJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "show", string(added.Project.ID))
	var missingShow app.ProjectShowResult
	if err := json.Unmarshal([]byte(showJSON), &missingShow); err != nil {
		t.Fatalf("unmarshal missing project show: %v\n%s", err, showJSON)
	}
	if missingShow.WorkspaceHealth != app.WorkspaceHealthMissing {
		t.Fatalf("WorkspaceHealth = %q, want %q", missingShow.WorkspaceHealth, app.WorkspaceHealthMissing)
	}
	if missingShow.MissingWorkspacePath != added.Project.WorkspaceRoot {
		t.Fatalf("MissingWorkspacePath = %q, want %q", missingShow.MissingWorkspacePath, added.Project.WorkspaceRoot)
	}

	showText := mustRunCLI(t, homeDir, adapters, "project", "show", string(added.Project.ID))
	for _, want := range []string{"Workspace Health:", "missing", "xocode project relocate"} {
		if !strings.Contains(showText, want) {
			t.Fatalf("expected %q in project show output:\n%s", want, showText)
		}
	}

	_, conflictErrOut, conflictErr := runCLI(t, homeDir, adapters, "project", "relocate", string(added.Project.ID), newDir, "--expect-missing-root", filepath.Join(t.TempDir(), "wrong"))
	if conflictErr == nil {
		t.Fatal("expected conflict error for wrong --expect-missing-root")
	}
	if !strings.Contains(conflictErrOut, "does not match") && !strings.Contains(conflictErr.Error(), "does not match") {
		t.Fatalf("unexpected conflict output: err=%v stderr=%s", conflictErr, conflictErrOut)
	}

	relocJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "relocate", string(added.Project.ID), newDir, "--expect-missing-root", added.Project.WorkspaceRoot)
	var relocated app.ProjectShowResult
	if err := json.Unmarshal([]byte(relocJSON), &relocated); err != nil {
		t.Fatalf("unmarshal project relocate: %v\n%s", err, relocJSON)
	}
	if relocated.WorkspaceHealth != app.WorkspaceHealthReachable {
		t.Fatalf("WorkspaceHealth after relocate = %q, want %q", relocated.WorkspaceHealth, app.WorkspaceHealthReachable)
	}
	canonNewDir, _ := filepath.EvalSymlinks(newDir)
	if relocated.Project.WorkspaceRoot != newDir && relocated.Project.WorkspaceRoot != canonNewDir {
		t.Fatalf("WorkspaceRoot after relocate = %q, want %q", relocated.Project.WorkspaceRoot, newDir)
	}

	threadsOut := mustRunCLI(t, homeDir, adapters, "--json", "thread", "list", "--project", string(added.Project.ID))
	var threads []domain.ThreadShell
	if err := json.Unmarshal([]byte(threadsOut), &threads); err != nil {
		t.Fatalf("unmarshal thread list: %v\n%s", err, threadsOut)
	}
	if len(threads) != 1 || threads[0].Title != "Preserved thread" {
		t.Fatalf("expected preserved thread after relocate, got %+v", threads)
	}
}

func TestCLIProjectListStatusAndRelocateTrustNotice(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("XOCODE_HOME", homeDir)

	oldDir := filepath.Join(t.TempDir(), "trust-old")
	newDir := filepath.Join(t.TempDir(), "trust-new")
	for _, dir := range []string{oldDir, newDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	repoCfg := "[[scripts]]\nname = \"setup\"\ncommand = \"echo hi\"\n"
	if err := os.WriteFile(filepath.Join(oldDir, "xocode.toml"), []byte(repoCfg), 0o644); err != nil {
		t.Fatalf("write xocode.toml: %v", err)
	}

	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}
	addOut := mustRunCLI(t, homeDir, adapters, "--json", "project", "add", oldDir, "--title", "TrustedProject")
	var added struct {
		Project domain.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal project add: %v\n%s", err, addOut)
	}

	mustRunCLI(t, homeDir, adapters, "project", "trust", string(added.Project.ID))

	listReachable := mustRunCLI(t, homeDir, adapters, "project", "list")
	for _, want := range []string{"STATUS", "TrustedProject", "reachable"} {
		if !strings.Contains(listReachable, want) {
			t.Fatalf("expected %q in reachable project list:\n%s", want, listReachable)
		}
	}

	if err := os.RemoveAll(oldDir); err != nil {
		t.Fatalf("remove old dir: %v", err)
	}

	listMissing := mustRunCLI(t, homeDir, adapters, "project", "list")
	if !strings.Contains(listMissing, "missing") {
		t.Fatalf("expected missing status in project list:\n%s", listMissing)
	}
	listMissingJSON := mustRunCLI(t, homeDir, adapters, "--json", "project", "list")
	var listed []domain.Project
	var listedHealth []struct {
		WorkspaceHealth app.WorkspaceHealthStatus `json:"workspaceHealth"`
	}
	if err := errors.Join(json.Unmarshal([]byte(listMissingJSON), &listed), json.Unmarshal([]byte(listMissingJSON), &listedHealth)); err != nil {
		t.Fatalf("unmarshal project list json: %v\n%s", err, listMissingJSON)
	}
	if len(listed) != 1 || listed[0].ID != added.Project.ID || listedHealth[0].WorkspaceHealth != app.WorkspaceHealthMissing {
		t.Fatalf("unexpected project list json: %s", listMissingJSON)
	}

	_, badErrOut, badErr := runCLI(t, homeDir, adapters, "project", "relocate", string(added.Project.ID), filepath.Join(t.TempDir(), "typo-dir"))
	if badErr == nil {
		t.Fatal("expected error when relocating to nonexistent directory")
	}
	combinedBad := badErrOut + " " + badErr.Error()
	if !strings.Contains(strings.ToLower(combinedBad), "does not exist") {
		t.Fatalf("expected invalid destination message, got: %q", combinedBad)
	}
	if strings.Contains(combinedBad, "xocode project relocate") {
		t.Fatalf("invalid destination error must not give circular relocate hint: %q", combinedBad)
	}

	relocOut := mustRunCLI(t, homeDir, adapters, "project", "relocate", string(added.Project.ID), newDir)
	for _, want := range []string{
		"Relocated project TrustedProject",
		"repo script trust was cleared",
		"xocode project trust " + string(added.Project.ID),
	} {
		if !strings.Contains(relocOut, want) {
			t.Fatalf("expected %q in project relocate output:\n%s", want, relocOut)
		}
	}
}
