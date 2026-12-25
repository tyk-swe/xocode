package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestToolApprovalStoreLifecycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	projA := domain.Project{ID: domain.NewProjectID(), WorkspaceRoot: "/tmp/proj-a", Title: "A", CreatedAt: now, UpdatedAt: now}
	projB := domain.Project{ID: domain.NewProjectID(), WorkspaceRoot: "/tmp/proj-b", Title: "B", CreatedAt: now, UpdatedAt: now}
	if err := st.Projects().Upsert(ctx, projA); err != nil {
		t.Fatalf("upsert projA: %v", err)
	}
	if err := st.Projects().Upsert(ctx, projB); err != nil {
		t.Fatalf("upsert projB: %v", err)
	}

	approvals := st.ToolApprovals()
	has, err := approvals.Has(ctx, projA.ID, "codex", "delegate_task")
	if err != nil || has {
		t.Fatalf("expected missing approval, got has=%v err=%v", has, err)
	}

	grantA1 := domain.ProjectToolApproval{
		ProjectID:          projA.ID,
		ProviderInstanceID: "codex",
		ToolName:           "delegate_task",
		ThreadID:           "thr_1",
		CreatedAt:          now,
	}
	grantA2 := domain.ProjectToolApproval{
		ProjectID:          projA.ID,
		ProviderInstanceID: "claude",
		ToolName:           "xo_workflow",
		ThreadID:           "thr_2",
		CreatedAt:          now.Add(time.Second),
	}
	grantB1 := domain.ProjectToolApproval{
		ProjectID:          projB.ID,
		ProviderInstanceID: "codex",
		ToolName:           "delegate_task",
		ThreadID:           "thr_3",
		CreatedAt:          now.Add(2 * time.Second),
	}
	for _, g := range []domain.ProjectToolApproval{grantA1, grantA2, grantB1} {
		if err := approvals.Grant(ctx, g); err != nil {
			t.Fatalf("Grant(%+v): %v", g, err)
		}
	}

	has, err = approvals.Has(ctx, domain.ProjectID(" "+string(projA.ID)+" "), " codex ", " delegate_task ")
	if err != nil || !has {
		t.Fatalf("expected granted approval with trimmed keys, got has=%v err=%v", has, err)
	}

	grantA1.ThreadID = "thr_1_updated"
	grantA1.CreatedAt = now.Add(3 * time.Second)
	if err := approvals.Grant(ctx, grantA1); err != nil {
		t.Fatalf("Grant upsert: %v", err)
	}

	all, err := approvals.List(ctx, "", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("List all = %+v, err=%v", all, err)
	}
	byProjA, err := approvals.List(ctx, projA.ID, "")
	if err != nil || len(byProjA) != 2 {
		t.Fatalf("List projA = %+v, err=%v", byProjA, err)
	}
	byCodex, err := approvals.List(ctx, "", "codex")
	if err != nil || len(byCodex) != 2 {
		t.Fatalf("List codex = %+v, err=%v", byCodex, err)
	}
	byBoth, err := approvals.List(ctx, domain.ProjectID(" "+string(projA.ID)+" "), " codex ")
	if err != nil || len(byBoth) != 1 || byBoth[0].ThreadID != "thr_1_updated" {
		t.Fatalf("List projA+codex = %+v, err=%v", byBoth, err)
	}

	revoked, err := approvals.Revoke(ctx, domain.ProjectID(" "+string(projA.ID)+" "), " codex ", " delegate_task ")
	if err != nil || !revoked {
		t.Fatalf("Revoke existing = %v, %v", revoked, err)
	}
	revokedAgain, err := approvals.Revoke(ctx, projA.ID, "codex", "delegate_task")
	if err != nil || revokedAgain {
		t.Fatalf("Revoke missing = %v, %v", revokedAgain, err)
	}
	has, err = approvals.Has(ctx, projA.ID, "codex", "delegate_task")
	if err != nil || has {
		t.Fatalf("expected revoked approval to be gone, got has=%v err=%v", has, err)
	}

	count, err := approvals.ResetAll(ctx, projA.ID, "")
	if err != nil || count != 1 {
		t.Fatalf("ResetAll projA = %d, %v", count, err)
	}
	remaining, err := approvals.List(ctx, "", "")
	if err != nil || len(remaining) != 1 || remaining[0].ProjectID != projB.ID {
		t.Fatalf("remaining after projA reset = %+v, err=%v", remaining, err)
	}

	count, err = approvals.ResetAll(ctx, "", "")
	if err != nil || count != 1 {
		t.Fatalf("ResetAll everything = %d, %v", count, err)
	}
	remaining, err = approvals.List(ctx, "", "")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining after full reset = %+v, err=%v", remaining, err)
	}

	for _, g := range []domain.ProjectToolApproval{grantA1, grantB1} {
		if err := approvals.Grant(ctx, g); err != nil {
			t.Fatalf("re-grant %+v: %v", g, err)
		}
	}
	if err := st.Projects().SoftDelete(ctx, projA.ID, now.Add(4*time.Second)); err != nil {
		t.Fatalf("SoftDelete projA: %v", err)
	}
	afterDelete, err := approvals.List(ctx, "", "")
	if err != nil || len(afterDelete) != 1 || afterDelete[0].ProjectID != projB.ID {
		t.Fatalf("expected SoftDelete to clean up projA approvals only, got %+v (err=%v)", afterDelete, err)
	}
}
