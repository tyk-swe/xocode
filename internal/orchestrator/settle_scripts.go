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
	settleScriptOutputLimit = 64 * 1024
	projectScriptTimeout    = 2 * time.Minute
)

func runProjectSettleScript(ctx context.Context, cwd, command string) (string, *int, error) {
	runCtx, cancel := context.WithTimeout(ctx, projectScriptTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "sh", "-c", command)
	cmd.Dir = cwd
	output := &proc.CappedBuffer{Limit: settleScriptOutputLimit}
	cmd.Stdout, cmd.Stderr = output, output
	runErr := proc.RunTiedToOwner(cmd)
	if runErr == nil {
		exitCode := 0
		return output.String(), &exitCode, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode := exitErr.ExitCode()
		return output.String(), &exitCode, runErr
	}
	return output.String(), nil, runErr
}

func (w *EffectWorker) handleProjectSettleScripts(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || strings.TrimSpace(proj.Thread.WorktreePath) == "" {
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
	last, err := w.lastOpenThreadInOwnedWorktree(ctx, eff.ThreadID, proj.Thread.WorktreePath)
	if err != nil || !last {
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

		output, exitCode, runErr := runProjectSettleScript(ctx, cwd, script.Command)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		status := domain.TurnItemStatusCompleted
		if runErr != nil {
			status = domain.TurnItemStatusFailed
			if exitCode == nil {
				if output != "" && !strings.HasSuffix(output, "\n") {
					output += "\n"
				}
				output += runErr.Error()
			}
		}

		itemID := domain.TurnItemID(fmt.Sprintf("settle_script_%s_%d", eff.ID, index))
		name := strings.TrimSpace(script.Name)
		_, err = w.engine.amendThread(ctx, eff.ThreadID, completeID, domain.CmdProjectSettleScriptComplete, func(change *threadChange) error {
			if change.proj.Thread.DeletedAt != nil {
				return nil
			}
			return change.emitItem(domain.TurnItem{
				ID:          itemID,
				Type:        domain.TurnItemCommandExecution,
				ThreadID:    eff.ThreadID,
				Status:      status,
				Title:       name,
				Command:     script.Command,
				Output:      output,
				ExitCode:    exitCode,
				CompletedAt: &change.now,
				UpdatedAt:   change.now,
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *EffectWorker) lastOpenThreadInOwnedWorktree(ctx context.Context, threadID domain.ThreadID, worktreePath string) (bool, error) {
	target, err := checkpoint.CanonicalizePath(worktreePath)
	if err != nil {
		return false, err
	}
	shells, err := w.engine.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return false, err
	}
	sharers := slices.DeleteFunc(shells, func(shell domain.ThreadShell) bool {
		if strings.TrimSpace(shell.WorktreePath) == "" {
			return true
		}
		canonical, err := checkpoint.CanonicalizePath(shell.WorktreePath)
		return err != nil || canonical != target
	})
	if slices.ContainsFunc(sharers, func(shell domain.ThreadShell) bool {
		return shell.ID != threadID && !shell.Settled && shell.ArchivedAt == nil
	}) {
		return false, nil
	}
	for _, shell := range sharers {
		proj, ok, err := w.engine.store.Projections().Get(ctx, shell.ID)
		if err != nil {
			return false, err
		}
		if ok && proj.Thread.WorktreeOwned {
			return true, nil
		}
	}
	return false, nil
}
