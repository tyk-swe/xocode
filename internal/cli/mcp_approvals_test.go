package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestMCPApprovalListRevokeAndResetCLI(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "approvals-cli")
	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("codex"))}

	serveTest(t, homeDir, app.WithExtraAdapters(adapters...))

	projJSON := mustRunCLI(t, homeDir, adapters, "project", "add", repoDir, "--json")
	var projRes struct {
		Project struct {
			ID domain.ProjectID `json:"id"`
		} `json:"project"`
	}
	if err := json.Unmarshal([]byte(projJSON), &projRes); err != nil || projRes.Project.ID == "" {
		t.Fatalf("project add json = %s (err=%v)", projJSON, err)
	}
	proj := projRes.Project

	st, err := store.Open(t.Context(), filepath.Join(homeDir, config.DefaultDBFileName))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	for _, g := range []domain.ProjectToolApproval{
		{ProjectID: proj.ID, ProviderInstanceID: "codex", ToolName: "delegate_task", ThreadID: "thr_a", CreatedAt: now},
		{ProjectID: proj.ID, ProviderInstanceID: "claude", ToolName: "xo_workflow", ThreadID: "thr_b", CreatedAt: now.Add(time.Second)},
	} {
		if err := st.ToolApprovals().Grant(t.Context(), g); err != nil {
			t.Fatalf("Grant(%s): %v", g.ToolName, err)
		}
	}

	// List human output.
	out := mustRunCLI(t, homeDir, adapters, "mcp", "approval", "list", "--project", repoDir)
	for _, want := range []string{"delegate_task", "codex", "xo_workflow", "claude"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list output missing %q:\n%s", want, out)
		}
	}

	// List JSON filtered by provider.
	jsonOut := mustRunCLI(t, homeDir, adapters, "mcp", "approvals", "list", "--project", repoDir, "--provider", "codex", "--json")
	var listed []domain.ProjectToolApproval
	if err := json.Unmarshal([]byte(jsonOut), &listed); err != nil || len(listed) != 1 || listed[0].ToolName != "delegate_task" {
		t.Fatalf("json list = %s (err=%v)", jsonOut, err)
	}

	// Revoke one approval.
	revokeOut := mustRunCLI(t, homeDir, adapters, "mcp", "approval", "revoke", "delegate_task", "--project", repoDir, "--provider", "codex")
	if !strings.Contains(revokeOut, "Revoked approval for delegate_task") {
		t.Fatalf("unexpected revoke output: %q", revokeOut)
	}

	// Reset remaining approvals.
	resetOut := mustRunCLI(t, homeDir, adapters, "mcp", "approval", "reset", "--project", repoDir, "--json")
	var resetRes struct {
		Revoked int64 `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(resetOut), &resetRes); err != nil || resetRes.Revoked != 1 {
		t.Fatalf("reset json = %s (err=%v)", resetOut, err)
	}

	// List after reset is empty.
	emptyOut := mustRunCLI(t, homeDir, adapters, "mcp", "approval", "list", "--project", repoDir)
	if !strings.Contains(emptyOut, "No persisted tool approvals found.") {
		t.Fatalf("expected empty list message, got %q", emptyOut)
	}
}
