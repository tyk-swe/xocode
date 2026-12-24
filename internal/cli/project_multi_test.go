package cli_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestCLIProjectAddMultiRepoTrackAndConfigFlags(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workspace := t.TempDir()
	initCLITestRepo(t, filepath.Join(workspace, "api"))
	initCLITestRepo(t, filepath.Join(workspace, "web"))
	initCLITestRepo(t, filepath.Join(workspace, "ignored-svc"))
	external := newCLIRepo(t, "shared-lib")
	customBase := filepath.Join(t.TempDir(), "wt-base")

	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}
	out := mustRunCLI(t, home, adapters,
		"project", "add", workspace,
		"--title", "Platform",
		"--track", external,
		"--ignore-repo", "ignored-svc",
		"--worktree-base", customBase,
		"--worktree-branch-template", "feat/{title}-{repo}",
		"--worktree-submodules", "init",
		"--worktree-cleanup-inactive-days", "3",
		"--json",
	)
	var addResp struct {
		Project domain.Project `json:"project"`
		Created bool           `json:"created"`
	}
	if err := json.Unmarshal([]byte(out), &addResp); err != nil {
		t.Fatalf("unmarshal add response: %v\n%s", err, out)
	}
	if !addResp.Created || addResp.Project.Title != "Platform" {
		t.Fatalf("unexpected add response: %+v", addResp)
	}
	if len(addResp.Project.Repositories) != 3 {
		t.Fatalf("expected 3 repositories (api, web, shared-lib), got %+v", addResp.Project.Repositories)
	}
	if addResp.Project.WorktreePolicy == nil ||
		addResp.Project.WorktreePolicy.BaseDir != customBase ||
		addResp.Project.WorktreePolicy.BranchTemplate != "feat/{title}-{repo}" ||
		addResp.Project.WorktreePolicy.Submodules != domain.WorktreeSubmodulesInit {
		t.Fatalf("unexpected worktree policy: %+v", addResp.Project.WorktreePolicy)
	}
	if addResp.Project.WorktreeCleanup == nil || addResp.Project.WorktreeCleanup.InactiveAfterDays == nil || *addResp.Project.WorktreeCleanup.InactiveAfterDays != 3 {
		t.Fatalf("unexpected worktree cleanup policy: %+v", addResp.Project.WorktreeCleanup)
	}

	cfgOut := mustRunCLI(t, home, adapters,
		"project", "config", string(addResp.Project.ID),
		"--untrack", external,
		"--worktree-cleanup-protect-dirty=false",
		"--json",
	)
	var cfgResp struct {
		Project domain.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(cfgOut), &cfgResp); err != nil {
		t.Fatalf("unmarshal config response: %v\n%s", err, cfgOut)
	}
	if len(cfgResp.Project.Repositories) != 2 {
		t.Fatalf("expected 2 repositories after --untrack, got %+v", cfgResp.Project.Repositories)
	}
	if cfgResp.Project.WorktreeCleanup == nil || cfgResp.Project.WorktreeCleanup.ProtectDirty == nil || *cfgResp.Project.WorktreeCleanup.ProtectDirty {
		t.Fatalf("expected protectDirty=false after config, got %+v", cfgResp.Project.WorktreeCleanup)
	}
}
