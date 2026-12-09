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

func (w *EffectWorker) handleProjectSettleScripts(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || !proj.Thread.WorktreeOwned {
		return err
	}
	project, found, err := w.engine.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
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

	for index, script := range project.Scripts {
		if !script.Settle || strings.TrimSpace(script.Command) == "" {
			continue
		}
		completeID := domain.CommandID(fmt.Sprintf("cmd_settle_script_%s_%d_%x", eff.ID, index, sha256.Sum256([]byte(script.Command))))
		_, recorded, err := w.engine.store.Receipts().GetByCommandID(ctx, completeID)
		if err != nil {
			return err
		}
		if recorded {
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
		_, err = w.engine.amendThread(ctx, eff.ThreadID, completeID, domain.CmdProjectSettleScriptComplete, func(change *threadChange) error {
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

func (w *EffectWorker) worktreeSharedWithAnotherThread(ctx context.Context, threadID domain.ThreadID, worktreePath string) (bool, error) {
	target, err := checkpoint.CanonicalizePath(worktreePath)
	if err != nil {
		return false, err
	}
	shells, err := w.engine.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true})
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
