package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestMultiRepoProjectAndThreadWorktreeMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Truncate(time.Second)
	days := 3.5
	protect := true
	proj := domain.Project{
		ID:            domain.NewProjectID(),
		Title:         "MultiRepo",
		WorkspaceRoot: "/tmp/workspace",
		Repositories: []domain.ProjectRepository{
			{Name: "api", Path: "/tmp/workspace/api"},
			{Name: "shared", Path: "/tmp/shared", Tracked: true},
		},
		TrackedFolders: []string{"/tmp/shared"},
		IgnoredRepos:   []string{"legacy-*"},
		WorktreePolicy: &domain.WorktreePolicy{
			BaseDir:        "/tmp/wt-base",
			BranchTemplate: "feat/{title}-{repo}",
			Submodules:     domain.WorktreeSubmodulesInit,
		},
		WorktreeCleanup: &domain.WorktreeCleanupPolicy{
			InactiveAfterDays: &days,
			ProtectDirty:      &protect,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := st.Projects().Upsert(ctx, proj); err != nil {
		t.Fatalf("Projects.Upsert: %v", err)
	}

	loaded, ok, err := st.Projects().Get(ctx, proj.ID, false)
	if err != nil || !ok {
		t.Fatalf("Projects.Get: ok=%v err=%v", ok, err)
	}
	if len(loaded.Repositories) != 2 || loaded.WorktreePolicy == nil || loaded.WorktreePolicy.Submodules != domain.WorktreeSubmodulesInit {
		t.Fatalf("unexpected loaded project: %+v", loaded)
	}

	var repoCount int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM project_repositories WHERE project_id = ?", proj.ID).Scan(&repoCount); err != nil {
		t.Fatalf("query project_repositories: %v", err)
	}
	if repoCount != 2 {
		t.Fatalf("expected 2 rows in project_repositories, got %d", repoCount)
	}

	threadID := domain.NewThreadID()
	tp := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:            threadID,
			ProjectID:     proj.ID,
			Title:         "Multi-repo work",
			WorktreePath:  "/tmp/wt-base/thr/api",
			WorktreeOwned: true,
			RepoWorktrees: []domain.ThreadRepoWorktree{
				{Name: "api", RepoPath: "/tmp/workspace/api", WorktreePath: "/tmp/wt-base/thr/api", Branch: "feat/work-api", Owned: true},
				{Name: "shared", RepoPath: "/tmp/shared", WorktreePath: "/tmp/wt-base/thr/shared", Branch: "feat/work-shared", Owned: true},
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
	}
	if err := st.Projections().Upsert(ctx, tp, 1); err != nil {
		t.Fatalf("Projections.Upsert: %v", err)
	}

	var wtCount int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_worktrees WHERE thread_id = ?", threadID).Scan(&wtCount); err != nil {
		t.Fatalf("query thread_worktrees: %v", err)
	}
	if wtCount != 2 {
		t.Fatalf("expected 2 rows in thread_worktrees, got %d", wtCount)
	}

	shells, err := st.Projections().ListShells(ctx, ThreadListFilter{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ListShells: %v", err)
	}
	if len(shells) != 1 || len(shells[0].RepoWorktrees) != 2 || !shells[0].WorktreeOwned {
		t.Fatalf("unexpected thread shell: %+v", shells)
	}
}
