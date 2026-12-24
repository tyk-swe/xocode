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

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type threadWorkspace struct {
	branch       string
	worktreePath string
	owned        bool
	repoDir      string
	created      *checkpoint.WorktreeInfo
}

func provisionThreadWorkspace(ctx context.Context, project domain.Project, threadID domain.ThreadID, input CreateThreadInput) (threadWorkspace, error) {
	if !input.CreateWorktree {
		return threadWorkspace{branch: input.Branch, worktreePath: input.WorktreePath}, nil
	}
	return plannedWorktree(project, threadID, input).create(ctx, input.BaseBranch)
}

func launchWorkspace(ctx context.Context, project domain.Project, threadID domain.ThreadID, input CreateThreadInput) (threadWorkspace, *domain.RunPreparation, error) {
	if !input.CreateWorktree {
		return threadWorkspace{branch: input.Branch, worktreePath: input.WorktreePath}, nil, nil
	}
	if _, err := checkpoint.RepoRoot(ctx, project.WorkspaceRoot); errors.Is(err, checkpoint.ErrNotGitRepo) {
		return threadWorkspace{}, nil, fmt.Errorf("%w: worktrees require a Git repository. Open a repository inside %s or start without a worktree", ErrCommandRejected, project.WorkspaceRoot)
	} else if err != nil {
		return threadWorkspace{}, nil, err
	}
	base := input.BaseBranch
	if input.StartFromOrigin {
		commit, err := checkpoint.FetchWorktreeBase(ctx, project.WorkspaceRoot, base)
		if err != nil {
			return threadWorkspace{}, nil, err
		}
		base = commit
	}
	planned := plannedWorktree(project, threadID, input)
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

func plannedWorktree(project domain.Project, threadID domain.ThreadID, input CreateThreadInput) threadWorkspace {
	return threadWorkspace{
		branch:       cmp.Or(input.Branch, fmt.Sprintf("xocode/%s", threadID)),
		worktreePath: cmp.Or(input.WorktreePath, filepath.Join(filepath.Dir(project.WorkspaceRoot), ".xocode-worktrees", string(threadID))),
		repoDir:      project.WorkspaceRoot,
	}
}

func (w threadWorkspace) create(ctx context.Context, baseRef string) (threadWorkspace, error) {
	var opts checkpoint.WorktreeOptions
	if repoCfg, _, found, err := config.LoadRepoConfig(w.repoDir); err != nil {
		return threadWorkspace{}, fmt.Errorf("create thread worktree: %w", err)
	} else if found {
		if repoCfg.WorktreeSubmodules != nil {
			opts.Submodules = *repoCfg.WorktreeSubmodules
		}
		opts.SparsePatternsPath = repoCfg.WorktreeSparsePatterns
	}
	info, err := checkpoint.CreateWorktreeWithOptions(ctx, w.repoDir, baseRef, w.branch, w.worktreePath, opts)
	if err != nil {
		return threadWorkspace{}, fmt.Errorf("create thread worktree: %w", err)
	}
	return threadWorkspace{
		branch:       cmp.Or(info.Branch, w.branch),
		worktreePath: info.Path,
		owned:        true,
		repoDir:      w.repoDir,
		created:      info,
	}, nil
}

func (w threadWorkspace) discard(ctx context.Context) error {
	if w.created == nil {
		return nil
	}
	return checkpoint.DiscardWorktree(context.WithoutCancel(ctx), w.repoDir, *w.created)
}

type AttachmentRemover interface {
	Remove(ids ...string) error
}

func collectProjectionAttachmentIDs(proj domain.ThreadProjection) []string {
	var ids []string
	addAttachments := func(list []domain.ChatAttachment) {
		ids = append(ids, domain.AttachmentIDsOf(list)...)
	}
	for _, m := range proj.Messages {
		addAttachments(m.Attachments)
	}
	for _, it := range proj.TurnItems {
		addAttachments(it.Attachments)
	}
	for _, h := range proj.ContextHandoffs {
		addAttachments(h.Attachments)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (e *Workspaces) RemoveUnreferencedAttachments(ctx context.Context, ids ...string) error {
	if e.attachments == nil {
		return nil
	}
	for _, id := range ids {
		if !domain.IsAttachmentID(id) {
			continue
		}
		referenced, err := e.store.Projections().ReferencedByLiveThread(ctx, id)
		if err != nil {
			return err
		}
		if referenced {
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
	}
	return nil
}

func (w *Workspaces) handleWorktreeCleanup(ctx context.Context, eff domain.OutboxEffect) error {
	w.stopBackgroundProcesses(eff.ThreadID, false)
	path := strings.TrimSpace(eff.Request.WorktreePath)
	if path == "" {
		return nil
	}
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	project, found, err := w.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return err
	}
	if !found || strings.TrimSpace(project.WorkspaceRoot) == "" {
		return nil
	}
	target, err := checkpoint.CanonicalizePath(path)
	if err != nil {
		return err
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
	keep := []string{project.WorkspaceRoot}
	for _, p := range projects {
		keep = append(keep, p.WorkspaceRoot)
	}
	for _, shell := range shells {
		keep = append(keep, shell.WorktreePath)
	}
	inUse := slices.ContainsFunc(keep, func(other string) bool {
		if strings.TrimSpace(other) == "" {
			return false
		}
		canonical, err := checkpoint.CanonicalizePath(other)
		return err == nil && leasePathsOverlap(canonical, target)
	})
	if inUse {
		return nil
	}
	return checkpoint.RemoveWorktree(ctx, project.WorkspaceRoot, path, true)
}
