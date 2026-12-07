package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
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
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				return writeList(st, cmd, proj.Checkpoints,
					fmt.Sprintf("No checkpoints captured for thread %s.", proj.Thread.ID),
					"ORD\tID\tSTATUS\tCOMMIT\tFILES\tREF",
					func(w io.Writer, cp domain.Checkpoint) {
						files := "-"
						if cp.FilesTotal != nil {
							files = fmt.Sprintf("%d (+%d/-%d)", cp.FilesTotal.Count, cp.FilesTotal.Additions, cp.FilesTotal.Deletions)
						}
						fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n",
							cp.OrdinalWithinScope, cp.ID, cp.Status, shortSHA(cp.CommitSHA), files, cp.Ref)
					})
			})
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
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				tid := proj.Thread.ID
				var diffOpts []checkpoint.DiffOption
				if statFlag {
					diffOpts = append(diffOpts, checkpoint.WithStatOnly(true))
				}

				var res *checkpoint.DiffResult
				if strings.TrimSpace(checkpointFlag) != "" {
					cp, cerr := resolveCheckpoint(proj.Checkpoints, checkpointFlag)
					if cerr != nil {
						return cerr
					}
					res, err = a.Engine().DiffCheckpoint(ctx, tid, cp.ID, fullFlag, diffOpts...)
				} else {
					if len(proj.Checkpoints) == 0 {
						if st.asJSON {
							return st.writeJSON(cmd, &checkpoint.DiffResult{Files: []checkpoint.FileDiffStat{}})
						}
						fmt.Fprintf(cmd.OutOrStdout(), "No checkpoints captured yet for thread %s.\n", tid)
						return nil
					}
					res, err = a.Engine().DiffThread(ctx, tid, diffOpts...)
					if errors.Is(err, checkpoint.ErrCheckpointNotFound) {
						if st.asJSON {
							return st.writeJSON(cmd, &checkpoint.DiffResult{Files: []checkpoint.FileDiffStat{}})
						}
						fmt.Fprintf(cmd.OutOrStdout(), "No checkpoints captured yet for thread %s.\n", tid)
						return nil
					}
				}
				if err != nil {
					return err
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
			})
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
		Use:   "rollback <thread-id> <checkpoint-id|ordinal>",
		Short: "Roll back provider conversation and workspace files to a checkpoint",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				tid := proj.Thread.ID
				targetCP, err := resolveCheckpoint(proj.Checkpoints, args[1])
				if err != nil {
					return err
				}

				base := domain.NewBaseCommand(tid, domain.CmdCheckpointRollback)
				receipt, err := a.Engine().RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
					BaseCommand:  base,
					ScopeID:      targetCP.ScopeID,
					CheckpointID: targetCP.ID,
					RestoreFiles: !noFilesFlag,
				}, orchestrator.WithForceRollback(forceFlag))
				if err != nil {
					return errors.Join(err, a.Drain(ctx))
				}

				drainErr := a.Drain(ctx)
				finalProj, err := loadProjection(context.WithoutCancel(ctx), a, tid)
				if err != nil {
					return errors.Join(drainErr, err)
				}
				if finalProj.Thread.RollbackFailure != nil && finalProj.Thread.RollbackFailure.RequestID == base.CommandID {
					return errors.Join(drainErr, fmt.Errorf("rollback failed: %s", finalProj.Thread.RollbackFailure.Message))
				}
				if drainErr != nil {
					return drainErr
				}

				return st.writeResult(cmd, map[string]any{
					"threadId":     tid,
					"checkpointId": targetCP.ID,
					"ordinal":      targetCP.OrdinalWithinScope,
					"restoreFiles": !noFilesFlag,
					"receipt":      receipt,
					"projection":   finalProj,
				}, "Rolled back thread %s to checkpoint #%d (%s)\n", tid, targetCP.OrdinalWithinScope, targetCP.ID)
			})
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
	ids := make([]domain.CheckpointID, len(checkpoints))
	for i, cp := range checkpoints {
		ids[i] = cp.ID
	}
	matchedID, err := matchUniquePrefix("checkpoint", q, ids, orchestrator.ErrCheckpointNotFound)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	for _, cp := range checkpoints {
		if cp.ID == matchedID {
			return cp, nil
		}
	}
	return domain.Checkpoint{}, fmt.Errorf("%w: %s", orchestrator.ErrCheckpointNotFound, idOrOrdinal)
}
