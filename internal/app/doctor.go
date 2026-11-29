package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

// OrphanCheckpointRef describes a hidden Git checkpoint ref whose thread is missing or deleted.
type OrphanCheckpointRef struct {
	ProjectID domain.ProjectID `json:"projectId"`
	RepoRoot  string           `json:"repoRoot"`
	ThreadID  string           `json:"threadId"`
	Ref       string           `json:"ref"`
}

// DoctorFixSummary reports repairs performed when Doctor is invoked with fix=true.
type DoctorFixSummary struct {
	Applied              bool  `json:"applied"`
	Vacuumed             bool  `json:"vacuumed"`
	PrunedOutboxRows     int64 `json:"prunedOutboxRows"`
	PrunedCheckpointRefs int   `json:"prunedCheckpointRefs"`
	PrunedWorktreeRepos  int   `json:"prunedWorktreeRepos"`
}

// DoctorReport contains diagnostic health metrics for the xocode database and Git workspaces.
type DoctorReport struct {
	HomeDir              string                `json:"homeDir"`
	ConfigPath           string                `json:"configPath"`
	DBPath               string                `json:"dbPath"`
	DBSizeBytes          int64                 `json:"dbSizeBytes"`
	IntegrityCheck       string                `json:"integrityCheck"`
	Healthy              bool                  `json:"healthy"`
	ProjectCount         int                   `json:"projectCount"`
	ThreadCount          int                   `json:"threadCount"`
	ArchivedThreadCount  int                   `json:"archivedThreadCount"`
	DeletedThreadCount   int                   `json:"deletedThreadCount"`
	EventCount           int64                 `json:"eventCount"`
	ReceiptCount         int64                 `json:"receiptCount"`
	OutboxCounts         map[string]int64      `json:"outboxCounts"`
	WorkflowRunCount     int64                 `json:"workflowRunCount"`
	PendingWorkflowAsks  int64                 `json:"pendingWorkflowAsks"`
	OrphanCheckpointRefs []OrphanCheckpointRef `json:"orphanCheckpointRefs"`
	Fix                  DoctorFixSummary      `json:"fix"`
}

// Doctor inspects SQLite integrity, table counts, and orphan hidden Git checkpoint refs,
// optionally repairing issues (VACUUM, pruning settled outbox rows, pruning orphan refs and stale worktrees).
func (a *App) Doctor(ctx context.Context, fix bool) (DoctorReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	dbPath := a.store.Path()
	report := DoctorReport{
		HomeDir:              a.cfg.HomeDir,
		ConfigPath:           config.ConfigPath(a.cfg.HomeDir),
		DBPath:               dbPath,
		OutboxCounts:         map[string]int64{},
		OrphanCheckpointRefs: []OrphanCheckpointRef{},
	}

	if fi, err := os.Stat(dbPath); err == nil {
		report.DBSizeBytes = fi.Size()
	}

	integrity, err := a.store.IntegrityCheck(ctx)
	if err != nil {
		return report, err
	}
	report.IntegrityCheck = integrity
	report.Healthy = strings.EqualFold(strings.TrimSpace(integrity), "ok")

	db := a.store.DB()
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE deleted_at IS NULL").Scan(&report.ProjectCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_projections WHERE deleted_at IS NULL AND archived_at IS NULL").Scan(&report.ThreadCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_projections WHERE deleted_at IS NULL AND archived_at IS NOT NULL").Scan(&report.ArchivedThreadCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_projections WHERE deleted_at IS NOT NULL").Scan(&report.DeletedThreadCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events").Scan(&report.EventCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM command_receipts").Scan(&report.ReceiptCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_runs").Scan(&report.WorkflowRunCount)
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_asks WHERE status = 'pending'").Scan(&report.PendingWorkflowAsks)

	rows, err := db.QueryContext(ctx, "SELECT status, COUNT(*) FROM outbox_effects GROUP BY status")
	if err == nil {
		for rows.Next() {
			var status string
			var cnt int64
			if scanErr := rows.Scan(&status, &cnt); scanErr == nil {
				report.OutboxCounts[status] = cnt
			}
		}
		_ = rows.Close()
	}

	// Build set of active (non-deleted) thread IDs.
	liveThreads := make(map[string]struct{})
	tRows, err := db.QueryContext(ctx, "SELECT thread_id FROM thread_projections WHERE deleted_at IS NULL")
	if err == nil {
		for tRows.Next() {
			var tid string
			if scanErr := tRows.Scan(&tid); scanErr == nil {
				liveThreads[tid] = struct{}{}
			}
		}
		_ = tRows.Close()
	}

	// Scan registered Git projects for orphan refs under refs/xocode/checkpoints/.
	projects, err := a.engine.ListProjects(ctx)
	if err != nil {
		return report, err
	}
	seenRepos := make(map[string]struct{})
	for _, p := range projects {
		if strings.TrimSpace(p.WorkspaceRoot) == "" {
			continue
		}
		root, err := checkpoint.RepoRoot(ctx, p.WorkspaceRoot)
		if err != nil {
			continue
		}
		if _, dup := seenRepos[root]; dup {
			continue
		}
		seenRepos[root] = struct{}{}

		refs, err := listAllHiddenCheckpointRefs(ctx, root)
		if err != nil {
			continue
		}
		for _, ref := range refs {
			tid := extractThreadIDFromCheckpointRef(ref)
			if tid == "" {
				continue
			}
			if _, ok := liveThreads[tid]; !ok {
				report.OrphanCheckpointRefs = append(report.OrphanCheckpointRefs, OrphanCheckpointRef{
					ProjectID: p.ID,
					RepoRoot:  root,
					ThreadID:  tid,
					Ref:       ref,
				})
			}
		}
	}

	if fix {
		report.Fix.Applied = true

		// 1. Prune orphan hidden checkpoint refs.
		for _, orphan := range report.OrphanCheckpointRefs {
			if err := a.checkpoints.DeleteRef(ctx, orphan.RepoRoot, orphan.Ref); err == nil {
				report.Fix.PrunedCheckpointRefs++
			}
		}

		// 2. Prune stale Git worktree admin metadata across registered Git repos.
		for root := range seenRepos {
			if err := checkpoint.PruneWorktrees(ctx, root); err == nil {
				report.Fix.PrunedWorktreeRepos++
			}
		}

		// 3. Prune completed/cancelled outbox rows.
		if pruned, err := a.store.Outbox().PruneSettled(ctx, time.Now().UTC().Add(time.Second)); err == nil {
			report.Fix.PrunedOutboxRows = pruned
		}

		// 4. Compact SQLite database via VACUUM.
		if _, err := db.ExecContext(ctx, "VACUUM;"); err != nil {
			return report, fmt.Errorf("doctor vacuum: %w", err)
		}
		report.Fix.Vacuumed = true
		if fi, err := os.Stat(dbPath); err == nil {
			report.DBSizeBytes = fi.Size()
		}
	}

	return report, nil
}

func listAllHiddenCheckpointRefs(ctx context.Context, repoRoot string) ([]string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "for-each-ref", "--format=%(refname)", checkpoint.CheckpointRefsPrefix)
	cmd.Dir = repoRoot
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var refs []string
	for _, line := range strings.Split(out.String(), "\n") {
		if ref := strings.TrimSpace(line); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func extractThreadIDFromCheckpointRef(ref string) string {
	prefix := checkpoint.CheckpointRefsPrefix + "/"
	if !strings.HasPrefix(ref, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(ref, prefix)
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return ""
	}
	return rest[:slash]
}
