package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

type OrphanCheckpointRef struct {
	ProjectID domain.ProjectID `json:"projectId"`
	RepoRoot  string           `json:"repoRoot"`
	ThreadID  string           `json:"threadId"`
	Ref       string           `json:"ref"`
}

type DoctorGitStatus struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	Error     string `json:"error,omitempty"`
}

type DoctorProviderSummary struct {
	InstanceID         domain.ProviderInstanceID    `json:"instanceId"`
	Driver             domain.ProviderDriverKind    `json:"driver"`
	DisplayName        string                       `json:"displayName"`
	Enabled            bool                         `json:"enabled"`
	Installed          bool                         `json:"installed"`
	Available          bool                         `json:"available"`
	Version            string                       `json:"version,omitempty"`
	Compatibility      provider.CompatibilityStatus `json:"compatibility,omitempty"`
	PolicyDetail       string                       `json:"policyDetail,omitempty"`
	Remediation        string                       `json:"remediation,omitempty"`
	PackageManagerHint string                       `json:"packageManagerHint,omitempty"`
	ExecutablePath     string                       `json:"executablePath,omitempty"`
	Error              string                       `json:"error,omitempty"`
}

type DoctorFixSummary struct {
	Applied                 bool  `json:"applied"`
	Vacuumed                bool  `json:"vacuumed"`
	PagesReclaimed          int64 `json:"pagesReclaimed,omitempty"`
	DeferredByWAL           bool  `json:"deferredByWal,omitempty"`
	OfflineCompactionNeeded bool  `json:"offlineCompactionNeeded,omitempty"`
	PrunedOutboxRows        int64 `json:"prunedOutboxRows"`
	PrunedCheckpointRefs    int   `json:"prunedCheckpointRefs"`
	PrunedWorktreeRepos     int   `json:"prunedWorktreeRepos"`
	PrunedAttachments       int   `json:"prunedAttachments,omitempty"`
	CleanedOrphanWorktrees  int   `json:"cleanedOrphanWorktrees,omitempty"`
	SkippedOrphanWorktrees  int   `json:"skippedOrphanWorktrees,omitempty"`
}

type DoctorTailscaleServeStatus struct {
	Enabled       bool      `json:"enabled"`
	Status        string    `json:"status,omitempty"`
	PublicURL     string    `json:"publicUrl,omitempty"`
	ServePort     int       `json:"servePort,omitempty"`
	RouteHolder   string    `json:"routeHolder,omitempty"`
	LastCheckAt   time.Time `json:"lastCheckAt,omitzero"`
	LastHealthyAt time.Time `json:"lastHealthyAt,omitzero"`
	LastError     string    `json:"lastError,omitempty"`
	LastErrorCode string    `json:"lastErrorCode,omitempty"`
}

type TailscaleServeStatusProvider func() *DoctorTailscaleServeStatus

func (a *App) SetTailscaleServeStatusProvider(provider TailscaleServeStatusProvider) {
	a.tsStatusMu.Lock()
	a.tsStatusProvider = provider
	a.tsStatusMu.Unlock()
}

func (a *App) tailscaleServeStatus() *DoctorTailscaleServeStatus {
	a.tsStatusMu.RLock()
	provider := a.tsStatusProvider
	a.tsStatusMu.RUnlock()
	if provider == nil {
		return nil
	}
	return provider()
}

type DoctorVCSRepoHealth struct {
	RepoRoot           string    `json:"repoRoot"`
	Workdirs           []string  `json:"workdirs,omitempty"`
	LastFetchAttemptAt time.Time `json:"lastFetchAttemptAt,omitzero"`
	LastFetchSuccessAt time.Time `json:"lastFetchSuccessAt,omitzero"`
	FailureStreak      int       `json:"failureStreak"`
	LastFetchError     string    `json:"lastFetchError,omitempty"`
	LastAutoPullAt     time.Time `json:"lastAutoPullAt,omitzero"`
	LastAutoPullError  string    `json:"lastAutoPullError,omitempty"`
	LastAutoPullSkip   string    `json:"lastAutoPullSkip,omitempty"`
}

type DoctorVCSStatus struct {
	FetchIntervalSeconds int                   `json:"fetchIntervalSeconds"`
	Enabled              bool                  `json:"enabled"`
	WatchedWorkspaces    int                   `json:"watchedWorkspaces"`
	TrackedRepos         int                   `json:"trackedRepos"`
	FailingRepos         int                   `json:"failingRepos"`
	Repos                []DoctorVCSRepoHealth `json:"repos"`
}

type DoctorReport struct {
	HomeDir                 string                      `json:"homeDir"`
	ConfigPath              string                      `json:"configPath"`
	DBPath                  string                      `json:"dbPath"`
	DBSizeBytes             int64                       `json:"dbSizeBytes"`
	AutoVacuum              string                      `json:"autoVacuum,omitempty"`
	FreelistBytes           int64                       `json:"freelistBytes,omitempty"`
	WALSizeBytes            int64                       `json:"walSizeBytes,omitempty"`
	OfflineCompactionNeeded bool                        `json:"offlineCompactionNeeded,omitempty"`
	IntegrityCheck          string                      `json:"integrityCheck"`
	Healthy                 bool                        `json:"healthy"`
	HealthIssues            []string                    `json:"healthIssues,omitempty"`
	Git                     DoctorGitStatus             `json:"git"`
	TailscaleServe          *DoctorTailscaleServeStatus `json:"tailscaleServe,omitempty"`
	VCS                     DoctorVCSStatus             `json:"vcs"`
	Providers               []DoctorProviderSummary     `json:"providers"`
	ProjectCount            int                         `json:"projectCount"`
	ThreadCount             int                         `json:"threadCount"`
	ArchivedThreadCount     int                         `json:"archivedThreadCount"`
	DeletedThreadCount      int                         `json:"deletedThreadCount"`
	EventCount              int64                       `json:"eventCount"`
	ReceiptCount            int64                       `json:"receiptCount"`
	OutboxCounts            map[string]int64            `json:"outboxCounts"`
	WorkflowRunCount        int64                       `json:"workflowRunCount"`
	PendingWorkflowAsks     int64                       `json:"pendingWorkflowAsks"`
	OrphanCheckpointRefs    []OrphanCheckpointRef       `json:"orphanCheckpointRefs"`
	OrphanAttachments       []string                    `json:"orphanAttachments,omitempty"`
	Host                    service.HostHealth          `json:"host"`
	Processes               service.ProcessDiagnostics  `json:"processes"`
	LastPrune               *PruneResult                `json:"lastPrune,omitempty"`
	LastWorktreeCleanup     *WorktreeCleanupReport      `json:"lastWorktreeCleanup,omitempty"`
	Fix                     DoctorFixSummary            `json:"fix"`
}

func (a *App) Doctor(ctx context.Context, fix bool) (DoctorReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	cfg := a.Config()
	dbPath := a.store.Path()
	if a.vcs != nil {
		a.vcs.syncWorkspaces(ctx)
	}
	report := DoctorReport{
		HomeDir:              cfg.HomeDir,
		ConfigPath:           config.ConfigPath(cfg.HomeDir),
		DBPath:               dbPath,
		Git:                  probeGitStatus(ctx),
		TailscaleServe:       a.tailscaleServeStatus(),
		VCS:                  a.vcsHealthSnapshot(cfg.VCS.EffectiveFetchInterval()),
		Providers:            a.doctorProviderSummaries(ctx, cfg.Providers),
		OutboxCounts:         map[string]int64{},
		OrphanCheckpointRefs: []OrphanCheckpointRef{},
		Host:                 a.HostHealth(),
		Processes:            service.SampleCurrentProcessDiagnostics(),
	}
	if a.pruner != nil {
		report.LastPrune = a.pruner.LastResult()
	}
	if a.worktreeCleanup != nil {
		report.LastWorktreeCleanup = a.worktreeCleanup.LastReport()
	}

	if fi, err := os.Stat(dbPath); err == nil {
		report.DBSizeBytes = fi.Size()
	}
	storageStats, statsErr := a.store.StorageStats(ctx)
	if statsErr == nil {
		report.AutoVacuum = storageStats.AutoVacuum.String()
		report.FreelistBytes = storageStats.FreelistBytes
		report.WALSizeBytes = storageStats.WALSizeBytes
		report.OfflineCompactionNeeded = storageStats.AutoVacuum != store.AutoVacuumIncremental
	}

	integrity, err := a.store.IntegrityCheck(ctx)
	if err != nil {
		return report, err
	}
	report.IntegrityCheck = integrity
	hasAvailableProvider := slices.ContainsFunc(report.Providers, func(p DoctorProviderSummary) bool {
		return p.Enabled && p.Available
	})
	var tsHealth usererr.TailscaleServeHealth
	if report.TailscaleServe != nil {
		tsHealth = usererr.TailscaleServeHealth{
			Enabled:   report.TailscaleServe.Enabled,
			Degraded:  strings.EqualFold(report.TailscaleServe.Status, "degraded"),
			LastError: report.TailscaleServe.LastError,
		}
	}
	report.HealthIssues = usererr.DoctorHealthIssues(integrity, report.Git.Available, hasAvailableProvider, tsHealth)
	report.Healthy = len(report.HealthIssues) == 0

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

	deletedThreads := make(map[string]struct{})
	tRows, err := db.QueryContext(ctx, "SELECT thread_id FROM thread_projections WHERE deleted_at IS NOT NULL")
	if err == nil {
		for tRows.Next() {
			var tid string
			if scanErr := tRows.Scan(&tid); scanErr == nil {
				deletedThreads[tid] = struct{}{}
			}
		}
		_ = tRows.Close()
	}

	projects, err := a.engine.Projects.ListProjects(ctx)
	if err != nil {
		return report, err
	}
	seenRepos := make(map[string]struct{})
	for _, p := range projects {
		for _, root := range projectRepoRoots(ctx, p) {
			if _, dup := seenRepos[root]; dup {
				continue
			}
			seenRepos[root] = struct{}{}

			refs, err := a.checkpoints.ListAllCheckpointRefs(ctx, root)
			if err != nil {
				continue
			}
			for _, ref := range refs {
				tid := extractThreadIDFromCheckpointRef(ref)
				if tid == "" {
					continue
				}
				if _, ok := deletedThreads[tid]; ok {
					report.OrphanCheckpointRefs = append(report.OrphanCheckpointRefs, OrphanCheckpointRef{
						ProjectID: p.ID,
						RepoRoot:  root,
						ThreadID:  tid,
						Ref:       ref,
					})
				}
			}
		}
	}

	if ids, err := a.attachments.ListIDs(); err != nil && fix {
		return report, err
	} else if err == nil && len(ids) > 0 {
		if referenced, refErr := a.store.Projections().ReferencedAttachmentIDs(ctx, ids); refErr == nil {
			for _, id := range ids {
				if _, ok := referenced[id]; !ok {
					report.OrphanAttachments = append(report.OrphanAttachments, id)
				}
			}
			slices.Sort(report.OrphanAttachments)
		}
	}

	if !fix {
		return report, nil
	}

	report.Fix.Applied = true
	for _, orphan := range report.OrphanCheckpointRefs {
		if err := a.checkpoints.DeleteRef(ctx, orphan.RepoRoot, orphan.Ref); err == nil {
			report.Fix.PrunedCheckpointRefs++
		}
	}
	for _, id := range report.OrphanAttachments {
		if err := a.attachments.Remove(id); err == nil {
			report.Fix.PrunedAttachments++
		}
	}
	if a.worktreeCleanup != nil {
		sweepReport, _ := a.SweepWorktreesOnce(ctx)
		report.Fix.CleanedOrphanWorktrees = sweepReport.OrphansCleaned
		report.Fix.SkippedOrphanWorktrees = countSkippedOrphans(sweepReport.Orphans)
		report.LastWorktreeCleanup = a.worktreeCleanup.LastReport()
	}
	for root := range seenRepos {
		if err := checkpoint.PruneWorktrees(ctx, root); err == nil {
			report.Fix.PrunedWorktreeRepos++
		}
	}
	if pruned, err := a.store.Outbox().PruneSettled(ctx, time.Now().UTC().Add(time.Second)); err == nil {
		report.Fix.PrunedOutboxRows = pruned
	}
	if statsErr == nil && storageStats.AutoVacuum == store.AutoVacuumIncremental {
		diag := cfg.Diagnostics
		vacRes, err := a.store.ReclaimIncremental(ctx, store.IncrementalVacuumOptions{
			BatchPages:      diag.EffectiveIncrementalVacuumBatchPages(),
			MaxBatches:      store.DefaultIncrementalVacuumMaxBatches,
			RestInterval:    diag.EffectiveIncrementalVacuumRestInterval(),
			MaxWALSizeBytes: diag.EffectiveIncrementalVacuumMaxWALBytes(),
		})
		if err != nil {
			return report, fmt.Errorf("doctor incremental vacuum: %w", err)
		}
		report.Fix.Vacuumed = true
		report.Fix.PagesReclaimed = vacRes.PagesReclaimed
		report.Fix.DeferredByWAL = vacRes.DeferredByWAL
		report.AutoVacuum = vacRes.AutoVacuum.String()
		report.FreelistBytes = vacRes.FreelistBytes
		report.WALSizeBytes = vacRes.WALSizeBytes
		report.OfflineCompactionNeeded = false
	} else {
		report.Fix.Vacuumed = false
		report.Fix.OfflineCompactionNeeded = true
		report.OfflineCompactionNeeded = true
	}
	if fi, err := os.Stat(dbPath); err == nil {
		report.DBSizeBytes = fi.Size()
	}

	return report, nil
}

func (a *App) SignalProcess(_ context.Context, input service.SignalProcessInput) (service.SignalProcessResult, error) {
	return service.SignalDescendantProcess(os.Getpid(), input)
}

func probeGitStatus(ctx context.Context) DoctorGitStatus {
	path, err := exec.LookPath("git")
	if err != nil {
		return DoctorGitStatus{Available: false, Error: err.Error()}
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, path, "--version").Output()
	if err != nil {
		var exitErr *exec.ExitError
		detail := err.Error()
		if errors.As(err, &exitErr) {
			detail = cmp.Or(strings.TrimSpace(string(exitErr.Stderr)), detail)
		}
		return DoctorGitStatus{Available: false, Path: path, Error: detail}
	}
	return DoctorGitStatus{
		Available: true,
		Version:   strings.TrimPrefix(strings.TrimSpace(string(out)), "git version "),
		Path:      path,
	}
}

func (a *App) doctorProviderSummaries(ctx context.Context, configured map[domain.ProviderInstanceID]config.ProviderInstanceConfig) []DoctorProviderSummary {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probes := a.registry.ProbeAll(probeCtx)

	summaries := make([]DoctorProviderSummary, 0, len(probes)+len(configured))
	seen := make(map[domain.ProviderInstanceID]struct{}, len(probes)+len(configured))
	for _, p := range probes {
		seen[p.InstanceID] = struct{}{}
		summaries = append(summaries, DoctorProviderSummary{
			InstanceID:         p.InstanceID,
			Driver:             p.Driver,
			DisplayName:        cmp.Or(strings.TrimSpace(p.DisplayName), string(p.InstanceID)),
			Enabled:            true,
			Installed:          p.Installed,
			Available:          p.Available,
			Version:            p.Version,
			Compatibility:      p.Compatibility,
			PolicyDetail:       p.PolicyDetail,
			Remediation:        p.Remediation,
			PackageManagerHint: p.PackageManagerHint,
			ExecutablePath:     p.ExecutablePath,
			Error:              p.Error,
		})
	}
	for id, cfgProv := range configured {
		if _, ok := seen[id]; ok {
			continue
		}
		summaries = append(summaries, DoctorProviderSummary{
			InstanceID:  id,
			Driver:      cfgProv.Driver,
			DisplayName: cmp.Or(strings.TrimSpace(cfgProv.DisplayName), string(id)),
			Enabled:     cfgProv.IsEnabled(),
		})
	}
	slices.SortFunc(summaries, func(a, b DoctorProviderSummary) int {
		return cmp.Compare(a.InstanceID, b.InstanceID)
	})
	return summaries
}

func extractThreadIDFromCheckpointRef(ref string) string {
	rest, ok := strings.CutPrefix(ref, checkpoint.CheckpointRefsPrefix+"/")
	if !ok {
		return ""
	}
	tid, _, found := strings.Cut(rest, "/")
	if !found {
		return ""
	}
	return tid
}

func DoctorReportForTUI(report DoctorReport) tui.DoctorReport {
	providers := make([]tui.DoctorProviderSummary, len(report.Providers))
	for i, p := range report.Providers {
		providers[i] = tui.DoctorProviderSummary{
			InstanceID:         p.InstanceID,
			Driver:             p.Driver,
			DisplayName:        p.DisplayName,
			Enabled:            p.Enabled,
			Installed:          p.Installed,
			Available:          p.Available,
			Version:            p.Version,
			Compatibility:      p.Compatibility,
			PolicyDetail:       p.PolicyDetail,
			Remediation:        p.Remediation,
			PackageManagerHint: p.PackageManagerHint,
			ExecutablePath:     p.ExecutablePath,
			Error:              p.Error,
		}
	}
	orphans := make([]tui.OrphanCheckpointRef, len(report.OrphanCheckpointRefs))
	for i, ref := range report.OrphanCheckpointRefs {
		orphans[i] = tui.OrphanCheckpointRef{
			ProjectID: ref.ProjectID,
			RepoRoot:  ref.RepoRoot,
			ThreadID:  ref.ThreadID,
			Ref:       ref.Ref,
		}
	}
	outbox := make(map[string]int64, len(report.OutboxCounts))
	for k, v := range report.OutboxCounts {
		outbox[k] = v
	}
	hostWarnings := make([]tui.DoctorResourceWarning, len(report.Host.Warnings))
	for i, w := range report.Host.Warnings {
		hostWarnings[i] = tui.DoctorResourceWarning{
			Resource: w.Resource,
			Severity: w.Severity,
			Message:  w.Message,
		}
	}
	var lastPrune *tui.DoctorPruneSummary
	if report.LastPrune != nil {
		lastPrune = &tui.DoctorPruneSummary{
			RanAt:            report.LastPrune.RanAt,
			PrunedOutboxRows: report.LastPrune.PrunedOutboxRows,
			PrunedThreads:    report.LastPrune.PrunedThreads,
			PrunedToolItems:  report.LastPrune.PrunedToolItems,
			PrunedEvents:     report.LastPrune.PrunedEvents,
			BytesSaved:       report.LastPrune.BytesSaved,
			AutoVacuum:       report.LastPrune.AutoVacuum,
			FreelistBytes:    report.LastPrune.FreelistBytes,
			WALSizeBytes:     report.LastPrune.WALSizeBytes,
			PagesReclaimed:   report.LastPrune.PagesReclaimed,
			DeferredByWAL:    report.LastPrune.DeferredByWAL,
		}
	}
	var tailscaleServe *tui.DoctorTailscaleServeStatus
	if report.TailscaleServe != nil {
		tailscaleServe = &tui.DoctorTailscaleServeStatus{
			Enabled:       report.TailscaleServe.Enabled,
			Status:        report.TailscaleServe.Status,
			PublicURL:     report.TailscaleServe.PublicURL,
			ServePort:     report.TailscaleServe.ServePort,
			RouteHolder:   report.TailscaleServe.RouteHolder,
			LastCheckAt:   report.TailscaleServe.LastCheckAt,
			LastHealthyAt: report.TailscaleServe.LastHealthyAt,
			LastError:     report.TailscaleServe.LastError,
			LastErrorCode: report.TailscaleServe.LastErrorCode,
		}
	}
	var lastWorktreeCleanup *tui.DoctorWorktreeCleanupSummary
	if report.LastWorktreeCleanup != nil {
		wtOrphans := make([]tui.DoctorOrphanWorktree, len(report.LastWorktreeCleanup.Orphans))
		for i, o := range report.LastWorktreeCleanup.Orphans {
			wtOrphans[i] = tui.DoctorOrphanWorktree{
				Path:    o.Path,
				Cleaned: o.Cleaned,
				Reason:  o.Reason,
			}
		}
		lastWorktreeCleanup = &tui.DoctorWorktreeCleanupSummary{
			RanAt:          report.LastWorktreeCleanup.RanAt,
			Evaluated:      report.LastWorktreeCleanup.Evaluated,
			Enqueued:       report.LastWorktreeCleanup.Enqueued,
			PrunedRepos:    report.LastWorktreeCleanup.PrunedRepos,
			OrphansFound:   report.LastWorktreeCleanup.OrphansFound,
			OrphansCleaned: report.LastWorktreeCleanup.OrphansCleaned,
			Orphans:        wtOrphans,
		}
	}
	vcsRepos := make([]tui.DoctorVCSRepoHealth, len(report.VCS.Repos))
	for i, r := range report.VCS.Repos {
		vcsRepos[i] = tui.DoctorVCSRepoHealth{
			RepoRoot:           r.RepoRoot,
			Workdirs:           slices.Clone(r.Workdirs),
			LastFetchAttemptAt: r.LastFetchAttemptAt,
			LastFetchSuccessAt: r.LastFetchSuccessAt,
			FailureStreak:      r.FailureStreak,
			LastFetchError:     r.LastFetchError,
			LastAutoPullAt:     r.LastAutoPullAt,
			LastAutoPullError:  r.LastAutoPullError,
			LastAutoPullSkip:   r.LastAutoPullSkip,
		}
	}
	return tui.DoctorReport{
		HomeDir:                 report.HomeDir,
		ConfigPath:              report.ConfigPath,
		DBPath:                  report.DBPath,
		DBSizeBytes:             report.DBSizeBytes,
		AutoVacuum:              report.AutoVacuum,
		FreelistBytes:           report.FreelistBytes,
		WALSizeBytes:            report.WALSizeBytes,
		OfflineCompactionNeeded: report.OfflineCompactionNeeded,
		IntegrityCheck:          report.IntegrityCheck,
		Healthy:                 report.Healthy,
		HealthIssues:            slices.Clone(report.HealthIssues),
		Git: tui.DoctorGitStatus{
			Available: report.Git.Available,
			Version:   report.Git.Version,
			Path:      report.Git.Path,
			Error:     report.Git.Error,
		},
		TailscaleServe: tailscaleServe,
		VCS: tui.DoctorVCSStatus{
			FetchIntervalSeconds: report.VCS.FetchIntervalSeconds,
			Enabled:              report.VCS.Enabled,
			WatchedWorkspaces:    report.VCS.WatchedWorkspaces,
			TrackedRepos:         report.VCS.TrackedRepos,
			FailingRepos:         report.VCS.FailingRepos,
			Repos:                vcsRepos,
		},
		Providers:            providers,
		ProjectCount:         report.ProjectCount,
		ThreadCount:          report.ThreadCount,
		ArchivedThreadCount:  report.ArchivedThreadCount,
		DeletedThreadCount:   report.DeletedThreadCount,
		EventCount:           report.EventCount,
		ReceiptCount:         report.ReceiptCount,
		OutboxCounts:         outbox,
		WorkflowRunCount:     report.WorkflowRunCount,
		PendingWorkflowAsks:  report.PendingWorkflowAsks,
		OrphanCheckpointRefs: orphans,
		OrphanAttachments:    slices.Clone(report.OrphanAttachments),
		Host: tui.DoctorHostHealth{
			SampledAt:            report.Host.SampledAt,
			CPUCores:             report.Host.CPUCores,
			CPULoad1m:            report.Host.CPULoad1m,
			MemoryTotalBytes:     report.Host.MemoryTotalBytes,
			MemoryAvailableBytes: report.Host.MemoryAvailableBytes,
			MemoryUsedPercent:    report.Host.MemoryUsedPercent,
			DiskTotalBytes:       report.Host.DiskTotalBytes,
			DiskAvailableBytes:   report.Host.DiskAvailableBytes,
			DiskUsedPercent:      report.Host.DiskUsedPercent,
			Warnings:             hostWarnings,
		},
		Processes: service.ProcessDiagnostics{
			RootPID:   report.Processes.RootPID,
			SampledAt: report.Processes.SampledAt,
			Supported: report.Processes.Supported,
			Error:     report.Processes.Error,
			Processes: slices.Clone(report.Processes.Processes),
		},
		LastPrune:           lastPrune,
		LastWorktreeCleanup: lastWorktreeCleanup,
		Fix: tui.DoctorFixSummary{
			Applied:                 report.Fix.Applied,
			Vacuumed:                report.Fix.Vacuumed,
			PagesReclaimed:          report.Fix.PagesReclaimed,
			DeferredByWAL:           report.Fix.DeferredByWAL,
			OfflineCompactionNeeded: report.Fix.OfflineCompactionNeeded,
			PrunedOutboxRows:        report.Fix.PrunedOutboxRows,
			PrunedCheckpointRefs:    report.Fix.PrunedCheckpointRefs,
			PrunedWorktreeRepos:     report.Fix.PrunedWorktreeRepos,
			PrunedAttachments:       report.Fix.PrunedAttachments,
			CleanedOrphanWorktrees:  report.Fix.CleanedOrphanWorktrees,
			SkippedOrphanWorktrees:  report.Fix.SkippedOrphanWorktrees,
		},
	}
}

func countSkippedOrphans(orphans []OrphanWorktreeReport) int {
	skipped := 0
	for _, o := range orphans {
		if !o.Cleaned {
			skipped++
		}
	}
	return skipped
}
