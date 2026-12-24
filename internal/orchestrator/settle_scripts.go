package orchestrator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	projectScriptOutputLimit = 64 * 1024
	projectScriptTimeout     = 2 * time.Minute
)

func runProjectScript(ctx context.Context, cwd string, started domain.TurnItem) domain.TurnItem {
	runCtx, cancel := context.WithTimeout(ctx, projectScriptTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "sh", "-c", started.Command)
	cmd.Dir = cwd
	output := &proc.CappedBuffer{Limit: projectScriptOutputLimit}
	cmd.Stdout, cmd.Stderr = output, output
	runErr := proc.RunTiedToOwner(cmd)
	finished := started
	finished.Status, finished.ExitCode, finished.Output = scriptResult(output.String(), runErr, runCtx.Err())
	return finished
}

func scriptResult(output string, runErr, deadline error) (domain.TurnItemStatus, *int, string) {
	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		return domain.TurnItemStatusCompleted, new(0), output
	case errors.Is(deadline, context.DeadlineExceeded):
		return domain.TurnItemStatusFailed, nil, withLine(output, fmt.Sprintf("timed out after %s", projectScriptTimeout))
	case errors.As(runErr, &exitErr):
		return domain.TurnItemStatusFailed, new(exitErr.ExitCode()), output
	default:
		return domain.TurnItemStatusFailed, nil, withLine(output, runErr.Error())
	}
}

func withLine(output, line string) string {
	if output == "" || strings.HasSuffix(output, "\n") {
		return output + line
	}
	return output + "\n" + line
}

func (w *Workspaces) handleProjectSettleScripts(ctx context.Context, eff domain.OutboxEffect) error {
	settledMatches := func(p domain.ThreadProjection) bool {
		if p.Thread.DeletedAt != nil || !p.Thread.WorktreeOwned || p.Thread.SettledAt == nil {
			return false
		}
		return eff.Request.SettledAt == nil || p.Thread.SettledAt.Equal(*eff.Request.SettledAt)
	}
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || !settledMatches(proj) {
		return err
	}
	w.stopBackgroundProcesses(eff.ThreadID, true)
	project, found, err := w.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	shared, err := w.worktreeSharedWithAnotherThread(ctx, eff.ThreadID, proj.Thread.WorktreePath)
	if err != nil || shared {
		return err
	}

	isSettleScript := func(s domain.ProjectScript) bool {
		return s.Settle && strings.TrimSpace(s.Command) != ""
	}
	scripts, err := resolveEffectiveScripts(project, isSettleScript)
	if err != nil {
		trustFailID := domain.CommandID(fmt.Sprintf("cmd_settle_script_untrusted_%s", eff.ID))
		_, amendErr := w.amendThread(ctx, eff.ThreadID, trustFailID, domain.CmdProjectSettleScriptComplete, func(change *threadChange) error {
			if change.proj.Thread.DeletedAt != nil {
				return nil
			}
			item := domain.TurnItem{
				ID:          domain.TurnItemID(fmt.Sprintf("settle_script_untrusted_%s", eff.ID)),
				Type:        domain.TurnItemCommandExecution,
				ThreadID:    eff.ThreadID,
				Status:      domain.TurnItemStatusFailed,
				Title:       config.RepoConfigFileName,
				Output:      err.Error(),
				CompletedAt: &change.now,
				UpdatedAt:   change.now,
			}
			return change.emitItem(item)
		})
		return amendErr
	}

	for index, entry := range scripts {
		script := entry.ProjectScript
		if !isSettleScript(script) {
			continue
		}
		if index > 0 {
			latest, stillFound, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
			if err != nil || !stillFound || !settledMatches(latest) {
				return err
			}
		}
		hash := sha256.Sum256([]byte(script.Command))
		completeID := domain.CommandID(fmt.Sprintf("cmd_settle_script_%s_%d_%x", eff.ID, index, hash))
		_, recorded, err := w.store.Receipts().GetByCommandID(ctx, completeID)
		if err != nil {
			return err
		}
		if recorded {
			continue
		}
		startID := domain.CommandID(fmt.Sprintf("cmd_settle_script_start_%s_%d_%x", eff.ID, index, hash))
		started, err := w.store.Receipts().InsertIfAbsent(ctx, newThreadReceipt(startID, eff.ThreadID, domain.CmdProjectSettleScriptComplete, w.now()))
		if err != nil {
			return err
		}
		if !started {
			continue
		}

		finished := runProjectScript(ctx, cwd, domain.TurnItem{
			ID:       domain.TurnItemID(fmt.Sprintf("settle_script_%s_%d", eff.ID, index)),
			Type:     domain.TurnItemCommandExecution,
			ThreadID: eff.ThreadID,
			Title:    strings.TrimSpace(script.Name),
			Command:  script.Command,
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err = w.amendThread(ctx, eff.ThreadID, completeID, domain.CmdProjectSettleScriptComplete, func(change *threadChange) error {
			if change.proj.Thread.DeletedAt != nil {
				return nil
			}
			finished.CompletedAt, finished.UpdatedAt = &change.now, change.now
			return change.emitItem(finished)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspaces) worktreeSharedWithAnotherThread(ctx context.Context, threadID domain.ThreadID, worktreePath string) (bool, error) {
	target, err := checkpoint.CanonicalizePath(worktreePath)
	if err != nil {
		return false, err
	}
	shells, err := w.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(shells, func(shell domain.ThreadShell) bool {
		if shell.ID == threadID || strings.TrimSpace(shell.WorktreePath) == "" {
			return false
		}
		canonical, err := checkpoint.CanonicalizePath(shell.WorktreePath)
		return err == nil && canonical == target
	}), nil
}
