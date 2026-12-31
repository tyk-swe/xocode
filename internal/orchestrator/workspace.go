package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type createdRepoWorktree struct {
	repoDir string
	info    checkpoint.WorktreeInfo
}

type threadWorkspace struct {
	branch        string
	worktreePath  string
	owned         bool
	repoDir       string
	repoWorktrees []domain.ThreadRepoWorktree
	policy        *domain.WorktreePolicy
	cache         *checkpoint.WorktreeCheckoutCache
	created       *checkpoint.WorktreeInfo
	createdRepos  []createdRepoWorktree
}

func provisionThreadWorkspace(ctx context.Context, cache *checkpoint.WorktreeCheckoutCache, project domain.Project, threadID domain.ThreadID, input CreateThreadInput) (threadWorkspace, error) {
	if !input.CreateWorktree {
		return threadWorkspace{branch: input.Branch, worktreePath: input.WorktreePath}, nil
	}
	repos, err := checkpoint.DiscoverRepositories(ctx, project.WorkspaceRoot, project.TrackedFolders, project.IgnoredRepos)
	if err != nil {
		return threadWorkspace{}, err
	}
	if len(repos) == 0 {
		return threadWorkspace{}, fmt.Errorf("%w: worktrees require a Git repository. Open a repository inside %s or start without a worktree", ErrCommandRejected, project.WorkspaceRoot)
	}
	return plannedWorktreeWithRepos(project, threadID, input, repos, cache).create(ctx, input.BaseBranch)
}

func provisionDerivedWorkspace(
	ctx context.Context,
	cache *checkpoint.WorktreeCheckoutCache,
	project domain.Project,
	source domain.ThreadProjection,
	sourceCwd string,
	targetThreadID domain.ThreadID,
	input CreateThreadInput,
) (threadWorkspace, error) {
	repos, err := checkpoint.DiscoverRepositories(ctx, project.WorkspaceRoot, project.TrackedFolders, project.IgnoredRepos)
	if err != nil {
		return threadWorkspace{}, err
	}
	if len(repos) == 0 {
		return threadWorkspace{}, fmt.Errorf("%w: worktrees require a Git repository. Open a repository inside %s or start without a worktree", ErrCommandRejected, project.WorkspaceRoot)
	}
	planned := plannedWorktreeWithRepos(project, targetThreadID, input, repos, cache)
	baseRef := strings.TrimSpace(input.BaseBranch)
	if len(planned.repoWorktrees) == 0 {
		if baseRef == "" {
			head, err := checkpoint.HeadCommit(ctx, sourceCwd)
			if err != nil {
				return threadWorkspace{}, err
			}
			baseRef = head
		}
		return planned.create(ctx, baseRef)
	}
	repoBaseRefs := make(map[string]string, len(planned.repoWorktrees))
	if baseRef == "" {
		for _, rw := range source.Thread.RepoWorktrees {
			if strings.TrimSpace(rw.WorktreePath) == "" {
				continue
			}
			head, err := checkpoint.HeadCommit(ctx, rw.WorktreePath)
			if err != nil {
				return threadWorkspace{}, fmt.Errorf("resolve head for source repo worktree %s: %w", rw.WorktreePath, err)
			}
			if head != "" {
				repoBaseRefs[canonicalDirPath(rw.RepoPath)] = head
			}
		}
	}
	return planned.createWithRepoBases(ctx, baseRef, repoBaseRefs)
}

func launchWorkspace(ctx context.Context, cache *checkpoint.WorktreeCheckoutCache, project domain.Project, threadID domain.ThreadID, input CreateThreadInput) (threadWorkspace, *domain.RunPreparation, error) {
	if !input.CreateWorktree {
		return threadWorkspace{branch: input.Branch, worktreePath: input.WorktreePath, repoWorktrees: input.RepoWorktrees}, nil, nil
	}
	repos, err := checkpoint.DiscoverRepositories(ctx, project.WorkspaceRoot, project.TrackedFolders, project.IgnoredRepos)
	if err != nil {
		return threadWorkspace{}, nil, err
	}
	if len(repos) == 0 {
		return threadWorkspace{}, nil, fmt.Errorf("%w: worktrees require a Git repository. Open a repository inside %s or start without a worktree", ErrCommandRejected, project.WorkspaceRoot)
	}
	planned := plannedWorktreeWithRepos(project, threadID, input, repos, cache)
	base := input.BaseBranch
	if cache != nil {
		if len(planned.repoWorktrees) == 0 {
			cache.Prepare(ctx, planned.repoDir, planned.worktreePath, base)
		} else {
			for _, target := range planned.repoWorktrees {
				cache.Prepare(ctx, target.RepoPath, target.WorktreePath, base)
			}
		}
	}
	if input.StartFromOrigin && len(planned.repoWorktrees) == 0 {
		commit, err := checkpoint.FetchWorktreeBase(ctx, planned.repoDir, base)
		if err != nil {
			if cache != nil {
				cache.CancelPrepared(planned.worktreePath)
			}
			return threadWorkspace{}, nil, err
		}
		base = commit
	}
	if startsRun(input.InitialMessage) {
		return planned, &domain.RunPreparation{
			Phase: domain.PreparationPhaseWorktree, WorktreePath: planned.worktreePath,
			BaseRef: base, RunSetup: input.RunSetupScripts,
		}, nil
	}
	ws, err := planned.create(ctx, base)
	return ws, &domain.RunPreparation{Phase: domain.PreparationPhaseSetup, RunSetup: input.RunSetupScripts}, err
}

func startsRun(initial *domain.InitialMessageInput) bool {
	return initial != nil && (strings.TrimSpace(initial.Text) != "" || len(initial.Attachments) > 0)
}

func ResolveWorktreeBaseDir(project domain.Project) string {
	if project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.BaseDir) != "" {
		base := strings.TrimSpace(project.WorktreePolicy.BaseDir)
		if base == "~" || strings.HasPrefix(base, "~/") || strings.HasPrefix(base, "~\\") {
			if home, err := os.UserHomeDir(); err == nil {
				if base == "~" {
					base = home
				} else {
					base = filepath.Join(home, base[2:])
				}
			}
		} else if !filepath.IsAbs(base) {
			base = filepath.Join(project.WorkspaceRoot, base)
		}
		return filepath.Clean(base)
	}
	return filepath.Join(filepath.Dir(project.WorkspaceRoot), ".xocode-worktrees")
}

func resolveWorktreeBranch(project domain.Project, threadID domain.ThreadID, input CreateThreadInput, repoName string) string {
	if b := strings.TrimSpace(input.Branch); b != "" {
		return b
	}
	if project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.BranchTemplate) != "" {
		rendered := renderBranchTemplate(project.WorktreePolicy.BranchTemplate, threadID, input.Title, repoName)
		if rendered != "" {
			return rendered
		}
	}
	return fmt.Sprintf("xocode/%s", threadID)
}

func renderBranchTemplate(tmpl string, threadID domain.ThreadID, title, repoName string) string {
	slug := slugifyBranchSegment(title)
	if slug == "" || slug == "new-thread" {
		slug = string(threadID)
	}
	short := string(threadID)
	if len(short) > 8 {
		short = short[len(short)-8:]
	}
	repoSlug := slugifyBranchSegment(repoName)
	r := strings.NewReplacer(
		"{{id}}", string(threadID),
		"{id}", string(threadID),
		"{{thread}}", string(threadID),
		"{thread}", string(threadID),
		"{{threadId}}", string(threadID),
		"{threadId}", string(threadID),
		"{{short}}", short,
		"{short}", short,
		"{{slug}}", slug,
		"{slug}", slug,
		"{{title}}", slug,
		"{title}", slug,
		"{{repo}}", repoSlug,
		"{repo}", repoSlug,
	)
	out := strings.TrimSpace(r.Replace(tmpl))
	out = strings.Trim(out, "/.-")
	for strings.Contains(out, "//") {
		out = strings.ReplaceAll(out, "//", "/")
	}
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "-")
	}
	return out
}

func slugifyBranchSegment(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func plannedWorktree(project domain.Project, threadID domain.ThreadID, input CreateThreadInput) threadWorkspace {
	return threadWorkspace{
		branch:       resolveWorktreeBranch(project, threadID, input, ""),
		worktreePath: cmp.Or(input.WorktreePath, filepath.Join(ResolveWorktreeBaseDir(project), string(threadID))),
		repoDir:      project.WorkspaceRoot,
		policy:       project.WorktreePolicy,
	}
}

func plannedWorktreeWithRepos(project domain.Project, threadID domain.ThreadID, input CreateThreadInput, repos []checkpoint.DiscoveredRepo, cache *checkpoint.WorktreeCheckoutCache) threadWorkspace {
	ws := plannedWorktree(project, threadID, input)
	ws.cache = cache
	canonRoot := canonicalDirPath(project.WorkspaceRoot)
	if len(repos) == 1 && !repos[0].Tracked && checkpoint.PathContains(canonicalDirPath(repos[0].Path), canonRoot) {
		ws.repoDir = repos[0].Path
		ws.branch = resolveWorktreeBranch(project, threadID, input, repos[0].Name)
		return ws
	}
	repoWTs := make([]domain.ThreadRepoWorktree, 0, len(repos))
	for _, repo := range repos {
		repoWTs = append(repoWTs, domain.ThreadRepoWorktree{
			Name:         repo.Name,
			RepoPath:     repo.Path,
			WorktreePath: filepath.Join(ws.worktreePath, filepath.FromSlash(repo.Name)),
			Branch:       resolveWorktreeBranch(project, threadID, input, repo.Name),
			Owned:        true,
		})
	}
	ws.repoWorktrees = repoWTs
	return ws
}

func plannedWorkspaceFromThread(project domain.Project, thread domain.AppThread, cache *checkpoint.WorktreeCheckoutCache) threadWorkspace {
	return threadWorkspace{
		branch:        thread.Branch,
		worktreePath:  thread.WorktreePath,
		repoDir:       project.WorkspaceRoot,
		repoWorktrees: slices.Clone(thread.RepoWorktrees),
		policy:        project.WorktreePolicy,
		cache:         cache,
	}
}

func worktreeOptionsFromResolved(repoDir string, resolved config.ResolvedProjectSettings) []checkpoint.WorktreeOption {
	var opts []checkpoint.WorktreeOption
	if resolved.WorktreeSubmodules.Value != "" {
		opts = append(opts, checkpoint.WithWorktreeSubmodules(string(resolved.WorktreeSubmodules.Value)))
	}
	if sparse := strings.TrimSpace(resolved.WorktreeSparsePatterns.Value); sparse != "" {
		if resolved.WorktreeSparsePatterns.Source == config.TierRepo && !filepath.IsAbs(sparse) {
			sparse = filepath.Join(repoDir, sparse)
		}
		opts = append(opts, checkpoint.WithWorktreeSparsePatternsPath(sparse))
	}
	if hook := strings.TrimSpace(resolved.WorktreeLayoutHook.Value); hook != "" {
		opts = append(opts, checkpoint.WithWorktreeLayoutHook(hook))
	}
	return opts
}

func (w threadWorkspace) create(ctx context.Context, baseRef string) (threadWorkspace, error) {
	return w.createWithRepoBases(ctx, baseRef, nil)
}

func (w threadWorkspace) createWithRepoBases(ctx context.Context, baseRef string, repoBaseRefs map[string]string) (threadWorkspace, error) {
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(w.repoDir)
	if err != nil {
		return threadWorkspace{}, fmt.Errorf("create thread worktree: %w", err)
	}
	resolved := config.ResolveProjectSettings(
		config.Config{},
		domain.Project{WorkspaceRoot: w.repoDir, WorktreePolicy: w.policy},
		repoCfg,
		repoHash,
		repoFound,
	)
	opts := worktreeOptionsFromResolved(w.repoDir, resolved)
	if w.cache != nil {
		opts = append(opts, checkpoint.WithWorktreeCache(w.cache))
	}
	if len(w.repoWorktrees) == 0 {
		info, err := checkpoint.CreateWorktree(ctx, w.repoDir, baseRef, w.branch, w.worktreePath, opts...)
		if err != nil {
			return threadWorkspace{}, fmt.Errorf("create thread worktree: %w", err)
		}
		return threadWorkspace{
			branch:       cmp.Or(info.Branch, w.branch),
			worktreePath: info.Path,
			owned:        true,
			repoDir:      w.repoDir,
			policy:       w.policy,
			created:      info,
		}, nil
	}

	if err := os.MkdirAll(w.worktreePath, 0o755); err != nil {
		return threadWorkspace{}, fmt.Errorf("create multi-repo worktree root: %w", err)
	}
	created := make([]createdRepoWorktree, 0, len(w.repoWorktrees))
	actual := make([]domain.ThreadRepoWorktree, 0, len(w.repoWorktrees))
	for _, target := range w.repoWorktrees {
		branch := cmp.Or(target.Branch, w.branch)
		targetBase := cmp.Or(repoBaseRefs[canonicalDirPath(target.RepoPath)], baseRef)
		info, err := checkpoint.CreateWorktree(ctx, target.RepoPath, targetBase, branch, target.WorktreePath, opts...)
		if err != nil {
			partial := threadWorkspace{worktreePath: w.worktreePath, createdRepos: created}
			_ = partial.discard(ctx)
			return threadWorkspace{}, fmt.Errorf("create repo worktree %q: %w", target.Name, err)
		}
		created = append(created, createdRepoWorktree{repoDir: target.RepoPath, info: *info})
		actual = append(actual, domain.ThreadRepoWorktree{
			Name:         target.Name,
			RepoPath:     target.RepoPath,
			WorktreePath: info.Path,
			Branch:       cmp.Or(info.Branch, branch),
			Owned:        true,
		})
	}
	rootPath, err := checkpoint.CanonicalizePath(w.worktreePath)
	if err != nil {
		rootPath = w.worktreePath
	}
	return threadWorkspace{
		branch:        w.branch,
		worktreePath:  rootPath,
		owned:         true,
		repoDir:       w.repoDir,
		repoWorktrees: actual,
		policy:        w.policy,
		createdRepos:  created,
	}, nil
}

func (w threadWorkspace) discard(ctx context.Context) error {
	var errs []error
	bg := context.WithoutCancel(ctx)
	if w.created != nil {
		errs = append(errs, checkpoint.DiscardWorktree(bg, w.repoDir, *w.created))
	}
	for _, item := range w.createdRepos {
		errs = append(errs, checkpoint.DiscardWorktree(bg, item.repoDir, item.info))
	}
	if len(w.createdRepos) > 0 && strings.TrimSpace(w.worktreePath) != "" {
		_ = os.RemoveAll(w.worktreePath)
	}
	return errors.Join(errs...)
}

type AttachmentRemover interface {
	Remove(ids ...string) error
}

func collectProjectionAttachmentIDs(proj domain.ThreadProjection) []string {
	return domain.ProjectionAttachmentIDs(proj)
}

func (e *Workspaces) RemoveUnreferencedAttachments(ctx context.Context, ids ...string) error {
	if e.attachments == nil || len(ids) == 0 {
		return nil
	}
	candidates := make([]string, 0, len(ids))
	for _, id := range ids {
		if domain.IsAttachmentID(id) {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)

	referenced, err := e.store.Projections().ReferencedAttachmentIDs(ctx, candidates)
	if err != nil {
		return err
	}
	for _, id := range candidates {
		if _, ok := referenced[id]; ok {
			continue
		}
		if err := e.attachments.Remove(id); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspaces) handleThreadContentPurge(ctx context.Context, eff domain.OutboxEffect) error {
	if err := w.deleteThreadCheckpointRefs(ctx, eff.ThreadID); err != nil {
		return err
	}
	if err := w.purgeDeletedThread(ctx, eff.ThreadID); err != nil {
		return err
	}
	return w.store.TruncateWAL(ctx)
}

func (w *Workspaces) deleteThreadCheckpointRefs(ctx context.Context, threadID domain.ThreadID) error {
	if w.checkpoints == nil {
		return nil
	}
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, threadID)
	if err != nil || !ok {
		return err
	}
	project, _, err := w.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return err
	}
	candidates := []string{project.WorkspaceRoot, proj.Thread.WorktreePath}
	for _, repo := range project.Repositories {
		candidates = append(candidates, repo.Path)
	}
	for _, rw := range proj.Thread.RepoWorktrees {
		candidates = append(candidates, rw.RepoPath, rw.WorktreePath)
	}
	for _, sc := range proj.CheckpointScopes {
		candidates = append(candidates, sc.Cwd)
	}
	seenRoots := make(map[string]struct{}, len(candidates))
	for _, dir := range candidates {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		key := canonicalLeasePath(dir)
		if root, err := checkpoint.RepoRoot(ctx, dir); err == nil && root != "" {
			key = canonicalLeasePath(root)
		}
		if _, done := seenRoots[key]; done {
			continue
		}
		seenRoots[key] = struct{}{}
		if _, err := w.checkpoints.DeleteThreadRefs(ctx, dir, string(threadID)); err != nil &&
			!errors.Is(err, checkpoint.ErrNotGitRepo) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (e *Workspaces) purgeDeletedThread(ctx context.Context, threadID domain.ThreadID) error {
	unlock := e.lockThread(threadID)
	defer unlock()
	e.evictCachedProjections(threadID)
	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok || proj.Thread.DeletedAt == nil {
		return err
	}
	if err := e.RemoveUnreferencedAttachments(ctx, collectProjectionAttachmentIDs(proj)...); err != nil {
		return err
	}
	thread := domain.AppThread{
		ID:           proj.Thread.ID,
		ProjectID:    proj.Thread.ProjectID,
		WorktreePath: proj.Thread.WorktreePath,
		Lineage:      proj.Thread.Lineage,
		CreatedAt:    proj.Thread.CreatedAt,
		UpdatedAt:    proj.Thread.UpdatedAt,
		DeletedAt:    proj.Thread.DeletedAt,
	}
	created, err := json.Marshal(thread)
	if err != nil {
		return fmt.Errorf("encode tombstone of %s: %w", threadID, err)
	}
	return e.store.WithTx(ctx, func(tx *store.Tx) error {
		if err := tx.Events().DeleteThreadEventsExcept(ctx, threadID, tombstoneEvents...); err != nil {
			return err
		}
		if err := tx.Events().ReplaceThreadEventPayloads(ctx, threadID, domain.EventThreadCreated, created); err != nil {
			return err
		}
		if err := tx.Outbox().DeleteSettledForThread(ctx, threadID); err != nil {
			return err
		}
		return tx.Projections().Upsert(ctx, domain.ThreadProjection{Thread: thread, UpdatedAt: proj.UpdatedAt}, 0)
	})
}

var tombstoneEvents = []domain.EventType{domain.EventThreadCreated, domain.EventThreadDeleted}

func (e *Workspaces) enqueueLeftoverPurges(ctx context.Context) error {
	threadIDs, err := e.store.Projections().ListDeletedThreadIDsWithEventsBesides(ctx, tombstoneEvents...)
	if err != nil {
		return err
	}
	enqueued := false
	for _, threadID := range threadIDs {
		pending, err := e.store.Outbox().HasUnsettled(ctx, &threadID)
		if err != nil {
			return err
		}
		if pending {
			continue
		}
		if err := e.store.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectThreadContentPurge},
		}}); err != nil {
			return err
		}
		enqueued = true
	}
	if enqueued && e.worker != nil {
		e.worker.Wake()
	}
	return nil
}

type WorktreeCleanupRule struct {
	Enabled           bool
	InactiveAfterDays float64
	CleanSettled      bool
	CleanMergedPR     bool
	ProtectDirty      bool
}

func hasMergedPullRequest(prs []domain.ThreadLinkedPullRequest) bool {
	return slices.ContainsFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool {
		return pr.State != nil && *pr.State == domain.PullRequestStateMerged
	})
}

func MayBeEligibleForWorktreeCleanup(
	shell domain.ThreadShell,
	prs []domain.ThreadLinkedPullRequest,
	rule WorktreeCleanupRule,
	now time.Time,
) bool {
	if !rule.Enabled {
		return false
	}
	if shell.DeletedAt != nil || shell.PinnedAt != nil || !shell.WorktreeOwned || shell.WorktreeCleanedAt != nil {
		return false
	}
	if strings.TrimSpace(shell.WorktreePath) == "" && len(shell.RepoWorktrees) == 0 {
		return false
	}
	if shell.Goal.IsActive() ||
		shell.ActiveRunID != nil ||
		shell.RunningTaskCount > 0 ||
		shell.RunningNativeCount > 0 ||
		shell.QueuedRunCount > 0 ||
		shell.PendingRuntimeRequest != nil ||
		shell.ActiveBackgroundWaitCount > 0 {
		return false
	}
	if rule.CleanMergedPR && len(prs) > 0 {
		if _, ok := pullRequestsTerminalAt(prs); ok && hasMergedPullRequest(prs) {
			return true
		}
	}
	if rule.CleanSettled && shell.SettledAt != nil {
		return true
	}
	if rule.InactiveAfterDays > 0 {
		inactiveAfter := time.Duration(rule.InactiveAfterDays * float64(24*time.Hour))
		if shell.ActivityAt.Add(inactiveAfter).Before(now) {
			return true
		}
	}
	return false
}

func EvaluateWorktreeCleanup(
	proj domain.ThreadProjection,
	prs []domain.ThreadLinkedPullRequest,
	rule WorktreeCleanupRule,
	now time.Time,
) (string, bool) {
	if !rule.Enabled {
		return "", false
	}
	thread := proj.Thread
	if thread.DeletedAt != nil || thread.PinnedAt != nil || !thread.WorktreeOwned || thread.WorktreeCleanedAt != nil {
		return "", false
	}
	if strings.TrimSpace(thread.WorktreePath) == "" && len(thread.RepoWorktrees) == 0 {
		return "", false
	}
	if thread.Goal.IsActive() || busyReason(&proj) != "" ||
		slices.ContainsFunc(proj.Runs, isQueued) ||
		slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) ||
		slices.ContainsFunc(thread.BackgroundWaits, func(wait domain.BackgroundWaitTask) bool { return wait.Awaited }) {
		return "", false
	}
	if rule.CleanMergedPR && len(prs) > 0 {
		if terminalAt, ok := pullRequestsTerminalAt(prs); ok && !terminalAt.Before(proj.UserActivityAt()) && hasMergedPullRequest(prs) {
			return "merged_pr", true
		}
	}
	if rule.CleanSettled && thread.SettledAt != nil {
		return "settled", true
	}
	if rule.InactiveAfterDays > 0 {
		inactiveAfter := time.Duration(rule.InactiveAfterDays * float64(24*time.Hour))
		if proj.ActivityAt().Add(inactiveAfter).Before(now) {
			return "inactive", true
		}
	}
	return "", false
}

func (w *Workspaces) EnqueueWorktreeCleanup(ctx context.Context, threadID domain.ThreadID, protectDirty bool, reason string) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, threadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || !proj.Thread.WorktreeOwned {
		return err
	}
	if strings.TrimSpace(proj.Thread.WorktreePath) == "" && len(proj.Thread.RepoWorktrees) == 0 {
		return nil
	}
	pending, err := w.store.Outbox().HasUnsettled(ctx, &threadID)
	if err != nil || pending {
		return err
	}
	if err := w.store.Outbox().Enqueue(ctx, []domain.PendingOutboxEffect{{
		CommandID: domain.NewCommandID(),
		ThreadID:  threadID,
		Request: domain.OutboxEffectRequest{
			Type:          domain.EffectWorktreeCleanup,
			WorktreePath:  proj.Thread.WorktreePath,
			RepoWorktrees: slices.Clone(proj.Thread.RepoWorktrees),
			ProtectDirty:  protectDirty,
			Reason:        reason,
		},
	}}); err != nil {
		return err
	}
	if w.worker != nil {
		w.worker.Wake()
	}
	return nil
}

func (w *Workspaces) handleWorktreeCleanup(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	if proj.Thread.DeletedAt == nil && busyReason(&proj) != "" {
		return nil
	}
	project, found, err := w.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return err
	}
	if !found || strings.TrimSpace(project.WorkspaceRoot) == "" {
		return nil
	}

	type cleanupTarget struct {
		repoPath     string
		worktreePath string
	}
	var targets []cleanupTarget
	repoWTs := eff.Request.RepoWorktrees
	if len(repoWTs) == 0 {
		repoWTs = proj.Thread.RepoWorktrees
	}
	if len(repoWTs) > 0 {
		for _, rw := range repoWTs {
			if strings.TrimSpace(rw.RepoPath) == "" || strings.TrimSpace(rw.WorktreePath) == "" {
				continue
			}
			targets = append(targets, cleanupTarget{repoPath: rw.RepoPath, worktreePath: rw.WorktreePath})
		}
	} else if path := strings.TrimSpace(eff.Request.WorktreePath); path != "" {
		targets = append(targets, cleanupTarget{repoPath: project.WorkspaceRoot, worktreePath: path})
	}
	if len(targets) == 0 {
		return nil
	}

	shells, err := w.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return err
	}
	projects, err := w.store.Projects().List(ctx, false)
	if err != nil {
		return err
	}
	protectedRoots := []string{project.WorkspaceRoot}
	for _, repo := range project.Repositories {
		protectedRoots = append(protectedRoots, repo.Path)
	}
	for _, p := range projects {
		protectedRoots = append(protectedRoots, p.WorkspaceRoot)
		for _, repo := range p.Repositories {
			protectedRoots = append(protectedRoots, repo.Path)
		}
	}
	var activeWorktrees []string
	for _, shell := range shells {
		if shell.ID == eff.ThreadID {
			continue
		}
		activeWorktrees = append(activeWorktrees, shell.WorktreePath)
		for _, rw := range shell.RepoWorktrees {
			activeWorktrees = append(activeWorktrees, rw.WorktreePath)
		}
	}

	isInUse := func(rawPath string) (bool, error) {
		target, err := checkpoint.CanonicalizePath(rawPath)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(protectedRoots, func(root string) bool {
			if strings.TrimSpace(root) == "" {
				return false
			}
			canonical, err := checkpoint.CanonicalizePath(root)
			return err == nil && checkpoint.PathContains(target, canonical)
		}) {
			return true, nil
		}
		return slices.ContainsFunc(activeWorktrees, func(other string) bool {
			if strings.TrimSpace(other) == "" {
				return false
			}
			canonical, err := checkpoint.CanonicalizePath(other)
			return err == nil && leasePathsOverlap(canonical, target)
		}), nil
	}

	hasDirty := false
	for _, t := range targets {
		inUse, err := isInUse(t.worktreePath)
		if err != nil {
			return err
		}
		if inUse {
			return nil
		}
		if eff.Request.ProtectDirty {
			dirty, err := checkpoint.IsWorktreeDirty(ctx, t.worktreePath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if dirty.Dirty() {
				hasDirty = true
			}
		}
	}
	if hasDirty {
		for _, t := range targets {
			release, ok := w.TryAcquireCacheReclaimLease(t.worktreePath)
			if !ok {
				continue
			}
			_, _ = checkpoint.ReclaimRebuildableWorktreeCaches(ctx, t.worktreePath, 0)
			release()
		}
		return nil
	}

	w.stopBackgroundProcesses(eff.ThreadID, false)
	prunedRepos := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		if err := checkpoint.RemoveWorktree(ctx, t.repoPath, t.worktreePath, !eff.Request.ProtectDirty); err != nil {
			return err
		}
		if _, done := prunedRepos[t.repoPath]; !done {
			prunedRepos[t.repoPath] = struct{}{}
			_ = checkpoint.PruneWorktrees(ctx, t.repoPath)
		}
	}
	if len(repoWTs) > 0 {
		if container := strings.TrimSpace(cmp.Or(eff.Request.WorktreePath, proj.Thread.WorktreePath)); container != "" {
			if inUse, err := isInUse(container); err == nil && !inUse {
				_ = removeEmptyDirTree(container)
			}
		}
	}
	if proj.Thread.DeletedAt == nil {
		cleanedAt := w.now()
		_, err := w.amendLiveThread(ctx, eff.ThreadID, domain.CommandID("cmd_wt_cleaned_"+string(eff.ID)), domain.CmdThreadMetadataUpdate, func(change *threadChange) error {
			return change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
				ClearWorktree:     true,
				WorktreeCleanedAt: &cleanedAt,
			}, nil, nil)
		})
		return err
	}
	return nil
}

func removeEmptyDirTree(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			_ = removeEmptyDirTree(filepath.Join(root, entry.Name()))
		}
	}
	return os.Remove(root)
}
