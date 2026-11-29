package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func newCheckpointCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "checkpoint",
		Short: "Inspect, diff, and roll back hidden-ref Git checkpoints",
	}

	cmd.AddCommand(
		newCheckpointListCmd(st),
		newCheckpointDiffCmd(st),
		newCheckpointRollbackCmd(st),
	)
	return cmd
}

func newCheckpointListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "list <thread-id>",
		Short: "List captured checkpoints for a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
			}

			cps := proj.Checkpoints
			if cps == nil {
				cps = []domain.Checkpoint{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, cps)
			}
			if len(cps) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "No checkpoints captured for thread %s.\n", tid)
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ORD\tID\tSTATUS\tCOMMIT\tFILES\tREF")
			for _, cp := range cps {
				sha := cp.CommitSHA
				if len(sha) > 10 {
					sha = sha[:10]
				}
				files := "-"
				if cp.FilesTotal != nil {
					files = fmt.Sprintf("%d (+%d/-%d)", cp.FilesTotal.Count, cp.FilesTotal.Additions, cp.FilesTotal.Deletions)
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n",
					cp.OrdinalWithinScope, cp.ID, cp.Status, sha, files, cp.Ref)
			}
			return tw.Flush()
		},
	}
}

func newCheckpointDiffCmd(st *rootState) *cobra.Command {
	var (
		checkpointFlag string
		fullFlag       bool
		statFlag       bool
	)

	cmd := &cobra.Command{
		Use:   "diff <thread-id>",
		Short: "Show unified diff or file stats for a checkpoint or full thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			var diffOpts []checkpoint.DiffOption
			if statFlag {
				diffOpts = append(diffOpts, checkpoint.WithStatOnly(true))
			}

			var res *checkpoint.DiffResult
			if strings.TrimSpace(checkpointFlag) != "" {
				proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
				}
				cp, err := resolveCheckpoint(proj.Checkpoints, checkpointFlag)
				if err != nil {
					return err
				}
				fromOrd := cp.OrdinalWithinScope - 1
				if fullFlag || fromOrd < 0 {
					fromOrd = 0
				}
				res, err = a.Engine().DiffCheckpoint(ctx, tid, fromOrd, cp.OrdinalWithinScope, diffOpts...)
				if err != nil {
					return err
				}
			} else {
				res, err = a.Engine().DiffThread(ctx, tid, diffOpts...)
				if err != nil {
					return err
				}
			}

			if st.asJSON {
				return st.writeJSON(cmd, res)
			}

			out := cmd.OutOrStdout()
			if len(res.Files) == 0 {
				fmt.Fprintln(out, "No changes.")
				return nil
			}
			if statFlag || strings.TrimSpace(res.Patch) == "" {
				tw := newTabWriter(out)
				fmt.Fprintln(tw, "STATUS\tPATH\tCHANGES")
				for _, f := range res.Files {
					changes := fmt.Sprintf("+%d/-%d", f.Insertions, f.Deletions)
					if f.Binary {
						changes = "binary"
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\n", f.Status, f.Path, changes)
				}
				_ = tw.Flush()
				fmt.Fprintf(out, "\n%d file(s) changed, +%d insertions, -%d deletions\n",
					len(res.Files), res.TotalInsertions, res.TotalDeletions)
				return nil
			}

			fmt.Fprint(out, res.Patch)
			if !strings.HasSuffix(res.Patch, "\n") {
				fmt.Fprintln(out)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&checkpointFlag, "checkpoint", "", "Checkpoint ID or ordinal to diff (default: full thread baseline..latest)")
	cmd.Flags().BoolVar(&fullFlag, "full", false, "Diff from baseline (ordinal 0) instead of previous checkpoint")
	cmd.Flags().BoolVar(&statFlag, "stat", false, "Show per-file diff statistics only")
	return cmd
}

func newCheckpointRollbackCmd(st *rootState) *cobra.Command {
	var (
		forceFlag   bool
		noFilesFlag bool
	)

	cmd := &cobra.Command{
		Use:   "rollback <thread-id> <checkpoint-id>",
		Short: "Roll back provider conversation and workspace files to a checkpoint",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
			}

			targetCP, err := resolveCheckpoint(proj.Checkpoints, args[1])
			if err != nil {
				return err
			}

			cmdID := domain.NewCommandID()
			receipt, err := a.Engine().RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: cmdID,
					ThreadID:  tid,
					Type:      domain.CmdCheckpointRollback,
				},
				ScopeID:      targetCP.ScopeID,
				CheckpointID: targetCP.ID,
				RestoreFiles: !noFilesFlag,
			}, orchestrator.WithForceRollback(forceFlag))
			if err != nil {
				return errors.Join(err, st.drain(ctx, a, cmd.ErrOrStderr()))
			}

			drainErr := st.drain(ctx, a, cmd.ErrOrStderr())
			finalProj, found, err := a.Engine().GetThreadProjection(context.WithoutCancel(ctx), tid)
			if err != nil || !found {
				return errors.Join(drainErr, cmp.Or(err, orchestrator.ErrThreadNotFound))
			}
			if finalProj.Thread.RollbackFailure != nil && finalProj.Thread.RollbackFailure.RequestID == cmdID {
				return errors.Join(drainErr, fmt.Errorf("rollback failed: %s", finalProj.Thread.RollbackFailure.Message))
			}
			if drainErr != nil {
				return drainErr
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId":     tid,
					"checkpointId": targetCP.ID,
					"ordinal":      targetCP.OrdinalWithinScope,
					"restoreFiles": !noFilesFlag,
					"receipt":      receipt,
					"projection":   finalProj,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Rolled back thread %s to checkpoint #%d (%s)\n",
				tid, targetCP.OrdinalWithinScope, targetCP.ID)
			return nil
		},
	}

	cmd.Flags().BoolVar(&forceFlag, "force", false, "Bypass shared-workspace isolation check (still enforces provider rollback capability)")
	cmd.Flags().BoolVar(&noFilesFlag, "no-files", false, "Rewind conversation only without modifying workspace files")
	return cmd
}

func resolveCheckpoint(checkpoints []domain.Checkpoint, idOrOrdinal string) (domain.Checkpoint, error) {
	q := strings.TrimSpace(idOrOrdinal)
	for _, cp := range checkpoints {
		if string(cp.ID) == q {
			return cp, nil
		}
	}
	if ord, err := strconv.Atoi(strings.TrimPrefix(q, "#")); err == nil {
		for _, cp := range checkpoints {
			if cp.OrdinalWithinScope == ord {
				return cp, nil
			}
		}
	}
	return domain.Checkpoint{}, fmt.Errorf("%w: %s", orchestrator.ErrCheckpointNotFound, idOrOrdinal)
}
