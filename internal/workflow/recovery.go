package workflow

import (
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const interruptedDetail = "interrupted because the xocode process ended"

func (r *Runner) RecoverOnStartup(ctx context.Context) error {
	if err := r.workflows.ReleaseAllPoolLeases(ctx); err != nil {
		return fmt.Errorf("workflow: release stale pool leases: %w", err)
	}
	r.broadcastAllPoolWakes()
	runs, err := r.workflows.ListRuns(ctx, store.WorkflowRunFilter{Status: domain.WorkflowRunRunning})
	if err != nil {
		return fmt.Errorf("workflow: list interrupted runs: %w", err)
	}
	for _, run := range runs {
		if err := r.pauseInterruptedRun(ctx, run); err != nil {
			return fmt.Errorf("workflow: pause interrupted run %s: %w", run.ID, err)
		}
	}
	if err := r.SweepTimeouts(ctx); err != nil {
		return err
	}
	r.drainPending("")
	return nil
}

func (r *Runner) pauseInterruptedRun(ctx context.Context, run domain.WorkflowRun) error {
	now := r.now()
	run.Status = domain.WorkflowRunPaused
	run.Detail = interruptedDetail + ", resume the run to continue"
	run.UpdatedAt = now
	return r.store.WithTx(ctx, func(tx *store.Tx) error {
		ws := tx.Workflows()
		steps, err := ws.ListSteps(ctx, run.ID)
		if err != nil {
			return err
		}
		for _, step := range steps {
			if step.Status != domain.WorkflowStepRunning {
				continue
			}
			finishStep(&step, domain.WorkflowStepFailed, interruptedDetail, now)
			if err := ws.UpsertStep(ctx, step); err != nil {
				return err
			}
		}
		return ws.UpsertRun(ctx, run)
	})
}
