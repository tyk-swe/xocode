package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/client"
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
		newCheckpointRedoCmd(st),
	)
	return cmd
}

func newCheckpointListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "list <thread-id>",
		Short:             "List captured checkpoints for a thread",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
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
		Use:               "diff <thread-id>",
		Short:             "Show unified diff or file stats for a checkpoint or full thread",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				tid := proj.Thread.ID
				var res *checkpoint.DiffResult
				var err error
				if strings.TrimSpace(checkpointFlag) != "" {
					cp, cerr := resolveCheckpoint(proj.Checkpoints, checkpointFlag)
					if cerr != nil {
						return cerr
					}
					res, err = a.DiffCheckpoint(ctx, tid, cp.ID, fullFlag, statFlag)
				} else {
					if len(proj.Checkpoints) > 0 {
						res, err = a.DiffThread(ctx, tid, statFlag)
					}
					if len(proj.Checkpoints) == 0 || errors.Is(err, checkpoint.ErrCheckpointNotFound) {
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
		forceFlag     bool
		noFilesFlag   bool
		filesOnlyFlag bool
		quietFlag     bool
	)

	cmd := &cobra.Command{
		Use:               "rollback <thread-id> <checkpoint-id|ordinal>",
		Short:             "Roll back provider conversation and/or workspace files to a checkpoint",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeCheckpointRollbackArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if filesOnlyFlag && noFilesFlag {
				return fmt.Errorf("--files-only and --no-files cannot be used together")
			}
			restoreFiles := !noFilesFlag
			restoreConversation := !filesOnlyFlag
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				tid := proj.Thread.ID
				targetCP, err := resolveCheckpoint(proj.Checkpoints, args[1])
				if err != nil {
					return err
				}

				receipt, err := a.RollbackCheckpoint(ctx, tid, targetCP.ScopeID, targetCP.ID, restoreFiles, restoreConversation, forceFlag)
				if err != nil {
					return formatRollbackError(err)
				}

				st.writeStatus(cmd, quietFlag, "Waiting for rollback of thread %s to checkpoint #%d...", tid, targetCP.OrdinalWithinScope)
				drainErr := a.WaitThread(ctx, tid)
				finalProj, err := loadProjection(context.WithoutCancel(ctx), a, tid)
				if err != nil {
					return errors.Join(drainErr, err)
				}
				if finalProj.Thread.RollbackFailure != nil && finalProj.Thread.RollbackFailure.RequestID == receipt.CommandID {
					msg := finalProj.Thread.RollbackFailure.Message
					if strings.Contains(msg, checkpoint.ErrSharedWorkspace.Error()) {
						return errors.Join(drainErr, fmt.Errorf("rollback failed: %s (hint: pass --no-files to rewind only the conversation, or start threads with --worktree)", msg))
					}
					return errors.Join(drainErr, fmt.Errorf("rollback failed: %s", msg))
				}
				if drainErr != nil {
					return drainErr
				}

				summaryFmt := "Rolled back thread %s to checkpoint #%d (%s)\n"
				if filesOnlyFlag {
					summaryFmt = "Restored files for thread %s to checkpoint #%d (%s)\n"
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":            tid,
					"checkpointId":        targetCP.ID,
					"ordinal":             targetCP.OrdinalWithinScope,
					"restoreFiles":        restoreFiles,
					"restoreConversation": restoreConversation,
					"receipt":             receipt,
					"projection":          finalProj,
				}, summaryFmt, tid, targetCP.OrdinalWithinScope, targetCP.ID)
			})
		},
	}

	cmd.Flags().BoolVar(&forceFlag, "force", false, "Bypass shared-workspace isolation check")
	cmd.Flags().BoolVar(&noFilesFlag, "no-files", false, "Rewind conversation only without modifying workspace files")
	cmd.Flags().BoolVar(&filesOnlyFlag, "files-only", false, "Restore workspace files only without modifying provider conversation")
	cmd.MarkFlagsMutuallyExclusive("files-only", "no-files")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newCheckpointRedoCmd(st *rootState) *cobra.Command {
	var (
		forceFlag bool
		quietFlag bool
	)

	cmd := &cobra.Command{
		Use:               "redo <thread-id>",
		Short:             "Redo the most recent checkpoint rollback on a thread",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				tid := proj.Thread.ID
				receipt, err := a.RedoCheckpoint(ctx, tid, forceFlag)
				if err != nil {
					return formatRedoError(err)
				}

				st.writeStatus(cmd, quietFlag, "Waiting for redo on thread %s...", tid)
				drainErr := a.WaitThread(ctx, tid)
				finalProj, err := loadProjection(context.WithoutCancel(ctx), a, tid)
				if err != nil {
					return errors.Join(drainErr, err)
				}
				if finalProj.Thread.RollbackFailure != nil && finalProj.Thread.RollbackFailure.RequestID == receipt.CommandID {
					msg := finalProj.Thread.RollbackFailure.Message
					if strings.Contains(msg, checkpoint.ErrSharedWorkspace.Error()) {
						return errors.Join(drainErr, fmt.Errorf("redo failed: %s (hint: pass --force to overwrite local checkout files, or start threads with --worktree)", msg))
					}
					return errors.Join(drainErr, fmt.Errorf("redo failed: %s", msg))
				}
				if drainErr != nil {
					return drainErr
				}

				return st.writeResult(cmd, map[string]any{
					"threadId":   tid,
					"receipt":    receipt,
					"projection": finalProj,
				}, "Redid rollback for thread %s\n", tid)
			})
		},
	}

	cmd.Flags().BoolVar(&forceFlag, "force", false, "Bypass shared-workspace isolation check")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func formatRedoError(err error) error {
	if err == nil || !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		return err
	}
	return fmt.Errorf("%w (hint: pass --force to overwrite local checkout files, or start threads with --worktree)", err)
}

func formatRollbackError(err error) error {
	if err == nil || !errors.Is(err, checkpoint.ErrSharedWorkspace) {
		return err
	}
	return fmt.Errorf("%w (hint: pass --no-files to rewind only the conversation, or start threads with --worktree)", err)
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
