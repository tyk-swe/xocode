package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type threadWorkspace struct {
	branch       string
	worktreePath string
	repoDir      string
	created      *checkpoint.WorktreeInfo
}

func provisionThreadWorkspace(ctx context.Context, project domain.Project, threadID domain.ThreadID, input CreateThreadInput) (threadWorkspace, error) {
	if !input.CreateWorktree {
		return threadWorkspace{branch: input.Branch, worktreePath: input.WorktreePath}, nil
	}
	branch := cmp.Or(input.Branch, fmt.Sprintf("xocode/%s", threadID))
	path := cmp.Or(input.WorktreePath, filepath.Join(filepath.Dir(project.WorkspaceRoot), ".xocode-worktrees", string(threadID)))
	info, err := checkpoint.CreateWorktree(ctx, project.WorkspaceRoot, input.BaseBranch, branch, path)
	if err != nil {
		return threadWorkspace{}, fmt.Errorf("create thread worktree: %w", err)
	}
	return threadWorkspace{
		branch:       cmp.Or(info.Branch, branch),
		worktreePath: info.Path,
		repoDir:      project.WorkspaceRoot,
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
		for _, a := range list {
			if domain.IsAttachmentID(a.ID) {
				ids = append(ids, a.ID)
			}
		}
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

func (e *Engine) removeUnreferencedAttachments(ctx context.Context, proj domain.ThreadProjection) error {
	if e.attachments == nil {
		return nil
	}
	for _, id := range collectProjectionAttachmentIDs(proj) {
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

func (w *EffectWorker) handleThreadContentPurge(ctx context.Context, eff domain.OutboxEffect) error {
	if err := w.engine.purgeDeletedThread(ctx, eff.ThreadID); err != nil {
		return err
	}
	if w.engine.checkpoints == nil {
		return nil
	}
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	project, _, err := w.engine.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return err
	}
	for _, dir := range []string{project.WorkspaceRoot, proj.Thread.WorktreePath} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		if _, err := w.engine.checkpoints.DeleteThreadRefs(ctx, dir, string(eff.ThreadID)); err == nil {
			break
		}
	}
	return nil
}

func (e *Engine) purgeDeletedThread(ctx context.Context, threadID domain.ThreadID) error {
	unlock := e.lockThread(threadID)
	defer unlock()
	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok || proj.Thread.DeletedAt == nil {
		return err
	}
	if err := e.removeUnreferencedAttachments(ctx, proj); err != nil {
		return err
	}
	tombstone := domain.ThreadProjection{Thread: proj.Thread, UpdatedAt: proj.UpdatedAt}
	return e.store.WithTx(ctx, func(tx *store.Tx) error {
		if err := tx.Events().DeleteThreadEventsExcept(ctx, threadID, tombstoneEvents...); err != nil {
			return err
		}
		return tx.Projections().Upsert(ctx, tombstone, 0)
	})
}

var tombstoneEvents = []domain.EventType{domain.EventThreadCreated, domain.EventThreadDeleted}

func (e *Engine) purgeLeftoverDeletedThreads(ctx context.Context) error {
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
		if err := e.purgeDeletedThread(ctx, threadID); err != nil {
			return err
		}
	}
	return nil
}

func (w *EffectWorker) handleWorktreeCleanup(ctx context.Context, eff domain.OutboxEffect) error {
	path := strings.TrimSpace(eff.Request.WorktreePath)
	if path == "" {
		return nil
	}
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	project, found, err := w.engine.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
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
	shells, err := w.engine.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return err
	}
	keep := []string{project.WorkspaceRoot}
	for _, shell := range shells {
		keep = append(keep, shell.WorktreePath)
	}
	inUse := slices.ContainsFunc(keep, func(other string) bool {
		if strings.TrimSpace(other) == "" {
			return false
		}
		canonical, err := checkpoint.CanonicalizePath(other)
		return err == nil && canonical == target
	})
	if inUse {
		return nil
	}
	return checkpoint.RemoveWorktree(ctx, project.WorkspaceRoot, path, true)
}
